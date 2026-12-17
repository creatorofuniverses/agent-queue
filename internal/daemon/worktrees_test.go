package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/tmpclean"
	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

func worktreeRPC[T any](t *testing.T, d *server, op string, req any) T {
	t.Helper()
	args, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := d.handle(t.Context(), op, args, nil)
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return out.(T)
}

func TestWorktreesReportCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		d := &server{
			wtCtx: t.Context(),
			wtScanFunc: func(_ context.Context, opts worktree.ScanOptions) (worktree.Report, error) {
				calls.Add(1)
				return worktree.Report{At: time.Now(), Sized: opts.MeasureSize, Repos: []string{opts.RepoFilter}}, nil
			},
		}
		report := func(req worktreesRequest) worktree.Report {
			return worktreeRPC[worktree.Report](t, d, "worktrees", req)
		}
		first := report(worktreesRequest{})
		time.Sleep(59 * time.Second)
		if got := report(worktreesRequest{}); got.At != first.At || calls.Load() != 1 {
			t.Fatalf("expected cache hit, got %v after %d scans", got.At, calls.Load())
		}
		time.Sleep(time.Second)
		expired := report(worktreesRequest{})
		if !expired.At.After(first.At) || calls.Load() != 2 {
			t.Fatalf("expected cache to expire at 60s, got %v after %d scans", expired.At, calls.Load())
		}
		time.Sleep(time.Second)
		rescanned := report(worktreesRequest{Rescan: true})
		if !rescanned.At.After(expired.At) || calls.Load() != 3 {
			t.Fatalf("expected fresh rescan, got %v after %d scans", rescanned.At, calls.Load())
		}
		time.Sleep(time.Second)
		if got := report(worktreesRequest{Repo: "/repo"}); len(got.Repos) != 1 || got.Repos[0] != "/repo" {
			t.Fatalf("expected filtered scan, got %+v", got)
		}
		if got := report(worktreesRequest{Size: true}); !got.Sized {
			t.Fatalf("expected sized scan, got %+v", got)
		}
		if got := report(worktreesRequest{}); got.At != rescanned.At || got.Sized || calls.Load() != 5 {
			t.Fatalf("expected unfiltered cache to survive scoped scans, got %+v after %d scans", got, calls.Load())
		}
	})
}

func TestWorktreesReportCoalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		finish := make(chan struct{})
		d := &server{
			wtCtx: t.Context(),
			wtScanFunc: func(ctx context.Context, _ worktree.ScanOptions) (worktree.Report, error) {
				calls.Add(1)
				select {
				case <-finish:
					return worktree.Report{At: time.Now(), Complete: true}, nil
				case <-ctx.Done():
					return worktree.Report{}, ctx.Err()
				}
			},
		}
		type reply struct {
			report any
			err    error
		}
		request := func(ctx context.Context, args string) <-chan reply {
			done := make(chan reply, 1)
			go func() {
				r, err := d.handle(ctx, "worktrees", json.RawMessage(args), nil)
				done <- reply{r, err}
			}()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := request(ctx, "{}")
		synctest.Wait()
		second := request(t.Context(), "{}")
		rescan := request(t.Context(), `{"rescan":true}`)
		synctest.Wait()
		cancel()
		abandoned := <-first
		close(finish)
		direct, forced := <-second, <-rescan
		if abandoned.err == nil || direct.err != nil || forced.err != nil || calls.Load() != 1 {
			t.Fatalf("expected one scan to survive the first caller: first=%+v default=%+v rescan=%+v calls=%d",
				abandoned, direct, forced, calls.Load())
		}
		if !direct.report.(worktree.Report).Complete || direct.report.(worktree.Report).At != forced.report.(worktree.Report).At {
			t.Fatalf("expected both callers to get the shared report: %+v, %+v", direct, forced)
		}
	})
}

func TestWorktreesReportRejectsScanStartedBeforeInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		firstStarted := make(chan struct{})
		finishFirst := make(chan struct{})
		finishSecond := make(chan struct{})
		d := &server{
			wtCtx: t.Context(),
			wtScanFunc: func(context.Context, worktree.ScanOptions) (worktree.Report, error) {
				n := calls.Add(1)
				if n == 1 {
					close(firstStarted)
					<-finishFirst
					return worktree.Report{At: time.Now(), Repos: []string{"/stale"}}, nil
				}
				<-finishSecond
				return worktree.Report{At: time.Now(), Repos: []string{"/fresh"}}, nil
			},
		}
		firstDone := make(chan worktree.Report, 1)
		go func() {
			r, err := d.handle(t.Context(), "worktrees", nil, nil)
			if err != nil {
				t.Errorf("first scan: %v", err)
				return
			}
			firstDone <- r.(worktree.Report)
		}()
		<-firstStarted
		time.Sleep(time.Second)
		d.wtCache.invalidate()

		// A second caller arriving after invalidation while pass 1 is still
		// blocked must start a fresh pass instead of joining pass 1.
		secondDone := make(chan worktree.Report, 1)
		go func() {
			r, err := d.handle(t.Context(), "worktrees", nil, nil)
			if err != nil {
				t.Errorf("second scan: %v", err)
				return
			}
			secondDone <- r.(worktree.Report)
		}()
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("expected post-invalidation caller to start pass 2 immediately, got %d scans", calls.Load())
		}
		close(finishSecond)
		gotSecond := <-secondDone
		if len(gotSecond.Repos) != 1 || gotSecond.Repos[0] != "/fresh" {
			t.Fatalf("second caller got stale report: %+v", gotSecond)
		}

		// When pass 1 finishes later, it must not overwrite the cached fresh report.
		close(finishFirst)
		<-firstDone
		synctest.Wait()
		cached := worktreeRPC[worktree.Report](t, d, "worktrees", worktreesRequest{})
		if calls.Load() != 2 || len(cached.Repos) != 1 || cached.Repos[0] != "/fresh" {
			t.Fatalf("expected cached fresh report after pass 1 finished, got %+v (%d scans)", cached, calls.Load())
		}
	})
}

func TestWorktreesShutdownWaitsAndBoundsInFlightScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		release := make(chan struct{})
		d := &server{
			wtCtx: ctx,
			wtScanFunc: func(context.Context, worktree.ScanOptions) (worktree.Report, error) {
				close(started)
				<-release
				return worktree.Report{At: time.Now()}, nil
			},
		}
		reqCtx, reqCancel := context.WithCancel(t.Context())
		go func() {
			_, _ = d.handle(reqCtx, "worktrees", nil, nil)
		}()
		<-started
		reqCancel()
		cancel()

		done := make(chan struct{})
		go func() {
			d.waitWorktreeShutdown(5 * time.Second)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("shutdown returned before timeout while scan was still running")
		default:
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("shutdown did not honor its 5s bound")
		}
		close(release)
		d.wtWG.Wait()
	})
}

func TestWorktreesCleanSkipsHistoricalSeeds(t *testing.T) {
	d, repo, path := worktreeRPCFixture(t)
	opts := d.worktreeScanOpts("", nil, false, true, false, false)
	if opts.SeedPathsFunc != nil || len(opts.SeedPaths) != 0 {
		t.Fatalf("expected execution opts to skip historical seeds: %+v", opts)
	}
	opts = d.worktreeScanOpts(repo, nil, false, false, false, false)
	if opts.SeedPathsFunc != nil {
		t.Fatalf("expected repo-scoped opts to skip historical seeds: %+v", opts)
	}
	_ = path
}

func TestWorktreesRPCBadRequests(t *testing.T) {
	d := &server{home: t.TempDir(), wtProcRoot: t.TempDir()}
	for _, tc := range []struct {
		op, args string
	}{
		{"worktrees", `{"repo":"~other/repo"}`},
		{"worktrees", `{"size":"true"}`},
		{"worktrees_clean_plan", "{}"},
		{"worktrees_clean_plan", `{"paths":["~other/checkout"]}`},
		{"worktrees_clean", "{}"},
		{"worktrees_clean", `{"targets":[{"path":"relative","state":"recent","explicit":true}]}`},
	} {
		t.Run(tc.op+tc.args, func(t *testing.T) {
			_, err := d.handle(t.Context(), tc.op, json.RawMessage(tc.args), nil)
			var pe *protocol.Error
			if !errors.As(err, &pe) || pe.Code != protocol.CodeBadRequest {
				t.Fatalf("expected CodeBadRequest, got %v", err)
			}
		})
	}
}

func worktreeTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
}

func worktreeRPCFixture(t *testing.T) (d *server, repo, path string) {
	t.Helper()
	root := t.TempDir()
	repo, path = filepath.Join(root, "repo"), filepath.Join(root, "checkout")
	worktreeTestGit(t, root, "init", "-q", "-b", "main", repo)
	worktreeTestGit(t, repo, "-c", "user.name=Worktree Test", "-c", "user.email=test@example.invalid",
		"commit", "-qm", "initial", "--allow-empty")
	worktreeTestGit(t, repo, "worktree", "add", "-qb", "feature", path)
	d = &server{
		home:       t.TempDir(),
		wtCtx:      t.Context(),
		wtProcRoot: t.TempDir(),
		lastTmp:    &atomic.Pointer[tmpscan.Report]{},
	}
	d.cfg.Worktrees.ScanRoots = []string{repo}
	d.tmpCache = newTmpCache(d.lastTmp)
	return d, repo, path
}

func TestWorktreesCleanRPC(t *testing.T) {
	d, repo, path := worktreeRPCFixture(t)
	selection := worktree.PlanRequest{Paths: []string{path}, Repo: repo}
	plan := func(wantDelete bool) worktree.Plan {
		p := worktreeRPC[worktree.Plan](t, d, "worktrees_clean_plan", selection)
		if len(p.Targets) != 1 || p.Targets[0].Path != path || len(p.Skipped) != 0 ||
			p.DeleteBranch != wantDelete || p.Targets[0].DeleteBranch != wantDelete {
			t.Fatalf("expected target %q with delete_branch=%v, got %+v", path, wantDelete, p)
		}
		return p
	}
	plan(false)
	d.cfg.Worktrees.DeleteMergedBranches = true
	plan(true)
	keepBranch := false
	selection.DeleteBranch = &keepBranch
	p := plan(false)

	r := worktreeRPC[worktree.Report](t, d, "worktrees", worktreesRequest{})
	if len(r.Items) != 1 || r.Items[0].Path != path {
		t.Fatalf("expected worktree in report, got %+v", r)
	}
	d.storeTmpReport(tmpscan.Report{At: time.Now()})
	res := worktreeRPC[worktree.Result](t, d, "worktrees_clean", worktree.ExecuteRequest{Targets: p.Targets})
	if len(res.Removed) != 1 || res.Removed[0].Path != path || res.Removed[0].BranchDeleted ||
		len(res.Skipped) != 0 || len(res.PartialFailures) != 0 || !res.Sized || res.FreedBytes == 0 || !p.Sized || p.TotalBytes == 0 {
		t.Fatalf("expected worktree removed with freed space reported, plan=%+v res=%+v", p, res)
	}
	worktreeTestGit(t, repo, "show-ref", "--verify", "refs/heads/feature")
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory removed, stat returned %v", err)
	}
	if d.lastTmp.Load() != nil {
		t.Fatal("expected tmp cache invalidation")
	}
	r = worktreeRPC[worktree.Report](t, d, "worktrees", worktreesRequest{})
	if len(r.Items) != 0 {
		t.Fatalf("expected a fresh report after removal, got %+v", r)
	}
}

func TestWorktreesPlanChecksDockerConsumers(t *testing.T) {
	d, repo, path := worktreeRPCFixture(t)
	selection := worktree.PlanRequest{Paths: []string{path}, Repo: repo}
	d.wtDockerMounts = func(context.Context) ([]worktree.DockerMount, error) {
		return []worktree.DockerMount{{Container: "test", Source: filepath.Dir(path)}}, nil
	}
	p := worktreeRPC[worktree.Plan](t, d, "worktrees_clean_plan", selection)
	if len(p.Targets) != 0 || len(p.Skipped) != 1 || p.Skipped[0].State != worktree.StateInUse {
		t.Fatalf("expected parent bind mount to block cleanup, got %+v", p)
	}

	d.wtDockerMounts = func(context.Context) ([]worktree.DockerMount, error) {
		return nil, errors.New("Docker unavailable")
	}
	args, err := json.Marshal(selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.handle(t.Context(), "worktrees_clean_plan", args, nil); err == nil ||
		!strings.Contains(err.Error(), "Docker unavailable") {
		t.Fatalf("expected cleanup planning to fail closed, got %v", err)
	}
}

func TestWorktreesPlanCombinesExplicitAndBulkSelection(t *testing.T) {
	d, _, explicit := worktreeRPCFixture(t)
	_, otherRepo, missing := worktreeRPCFixture(t)
	d.cfg.Worktrees.ScanRoots = append(d.cfg.Worktrees.ScanRoots, otherRepo)
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}
	p := worktreeRPC[worktree.Plan](t, d, "worktrees_clean_plan",
		worktree.PlanRequest{Paths: []string{explicit}, Prunable: true})
	if len(p.Targets) != 2 || len(p.Skipped) != 0 ||
		p.Targets[0].Path != explicit || !p.Targets[0].Explicit ||
		p.Targets[1].Path != missing || p.Targets[1].Explicit || p.Targets[1].State != worktree.StatePrunable {
		t.Fatalf("expected explicit target plus prunable target from another repository, got %+v", p)
	}
}

func TestWorktreesCleanAndTmpCleanShareLock(t *testing.T) {
	d, repo, path := worktreeRPCFixture(t)
	d.tmpOpts.Root = t.TempDir()
	plan := worktreeRPC[worktree.Plan](t, d, "worktrees_clean_plan", worktree.PlanRequest{Paths: []string{path}, Repo: repo})
	if len(plan.Targets) != 1 {
		t.Fatalf("expected a single cleanup target, got %+v", plan)
	}
	args, err := json.Marshal(worktree.ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.wtDockerMounts = func(ctx context.Context) ([]worktree.DockerMount, error) {
		close(started)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.handle(ctx, "worktrees_clean", args, nil)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("worktree cleanup finished before checking Docker: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("worktree cleanup never reached the Docker check")
	}

	for _, op := range []string{"tmp_clean", "worktrees_clean"} {
		waitCtx, stopWaiting := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := d.handle(waitCtx, op, nil, nil)
		waitErr := waitCtx.Err()
		stopWaiting()
		var pe *protocol.Error
		if !errors.Is(waitErr, context.DeadlineExceeded) || !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable {
			t.Fatalf("expected %s to wait for the shared lock and honor cancellation, got %v", op, err)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTmpCleanupInvalidatesWorktreeReport(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "manual"
		if automatic {
			name = "automatic"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "orphan")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(48 * time.Hour)
			d := &server{
				wtCtx: t.Context(),
				wtScanFunc: func(context.Context, worktree.ScanOptions) (worktree.Report, error) {
					return worktree.Report{At: time.Now()}, nil
				},
				tmpOpts: tmpscan.Options{
					Root: root, ProcRoot: t.TempDir(), UID: os.Getuid(), OrphanAfter: 24 * time.Hour,
					Now: func() time.Time { return now },
				},
			}
			first := worktreeRPC[worktree.Report](t, d, "worktrees", nil)
			if automatic {
				r, err := tmpscan.Scan(t.Context(), d.tmpOpts)
				if err != nil {
					t.Fatal(err)
				}
				if out := d.autoCleanTmp(t.Context(), r, "test", false); !out.cleaned {
					t.Fatalf("expected automatic cleanup to remove the directory, got %+v", out)
				}
			} else {
				p := worktreeRPC[tmpclean.Plan](t, d, "tmp_clean_plan", tmpclean.PlanRequest{Orphans: true})
				r := worktreeRPC[tmpclean.Result](t, d, "tmp_clean", tmpclean.ExecuteRequest{Targets: p.Targets})
				if len(r.Removed) != 1 {
					t.Fatalf("expected manual cleanup to remove the directory, got %+v", r)
				}
			}
			if got := worktreeRPC[worktree.Report](t, d, "worktrees", nil); !got.At.After(first.At) {
				t.Fatalf("expected fresh worktree inventory after %s tmp cleanup", name)
			}
		})
	}
}
