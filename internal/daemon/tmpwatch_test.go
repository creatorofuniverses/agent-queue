package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/config"
	"github.com/creatorofuniverses/agent-queue/internal/cron"
	"github.com/creatorofuniverses/agent-queue/internal/model"
	"github.com/creatorofuniverses/agent-queue/internal/platform"
	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/tmpclean"
	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

func TestTmpWatchShutdownBoundsStuckScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release) // Release the context-insensitive scan only after the assertion.
		watch := newTmpWatch(ctx, &atomic.Pointer[tmpscan.Report]{}, nil, func(context.Context) (tmpscan.Report, error) {
			close(entered)
			<-release
			return tmpscan.Report{}, nil
		}, nil)
		done := make(chan struct{})
		go func() {
			watch.run(time.Minute)
			close(done)
		}()

		<-entered
		cancel()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("scan loop still running 5s after cancellation")
		}
	})
}

func TestTmpWatchDiscardsLateReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		alerts := newAlertSet(config.Default())
		entered, release := make(chan struct{}), make(chan struct{})
		var events []model.Event
		first := tmpscan.Report{At: time.Now(), OrphanBytes: 3 * gib, Complete: true}
		calls := 0
		watch := newTmpWatch(ctx, last, alerts, func(context.Context) (tmpscan.Report, error) {
			calls++
			if calls == 1 {
				return first, nil
			}
			close(entered)
			<-release
			late := first
			late.At = time.Now()
			return late, nil
		}, func(_ context.Context, ev model.Event) { events = append(events, ev) })

		go watch.run(time.Minute)
		time.Sleep(time.Minute)
		<-entered
		cancel()
		time.Sleep(6 * time.Second)
		close(release)
		synctest.Wait()
		if got := last.Load(); got == nil || !got.At.Equal(first.At) {
			t.Errorf("late scan replaced cached report: %+v", got)
		}
		if active := alerts.Active(); len(active) != 0 || len(events) != 0 {
			t.Errorf("late scan fed orphan alarm: active %+v, events %+v", active, events)
		}
	})
}

func TestTmpWatchRunInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		scans := make(chan time.Time, 2)
		watch := newTmpWatch(ctx, &atomic.Pointer[tmpscan.Report]{}, nil, func(context.Context) (tmpscan.Report, error) {
			scans <- time.Now()
			return tmpscan.Report{}, nil
		}, nil)
		start := time.Now()
		go watch.run(time.Minute)
		synctest.Wait()
		if len(scans) != 1 {
			t.Fatalf("got %d initial scans, want one", len(scans))
		}
		if got := <-scans; !got.Equal(start) {
			t.Fatalf("initial scan at %v, want %v", got, start)
		}
		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		if len(scans) != 0 {
			t.Fatal("extra scan before one interval elapsed")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(scans) != 1 {
			t.Fatalf("got %d scans after one interval, want one", len(scans))
		}
		if got, want := <-scans, start.Add(time.Minute); !got.Equal(want) {
			t.Fatalf("second scan at %v, want %v", got, want)
		}
	})
}

type tmpWatchLogLines chan string

func (lines tmpWatchLogLines) Write(p []byte) (int, error) {
	select {
	case lines <- string(p):
	default:
	}
	return len(p), nil
}

func TestTmpWatchWarnsOncePerStuckPass(t *testing.T) {
	logs := make(tmpWatchLogLines, 8)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(previous)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		calls := 0
		watch := newTmpWatch(ctx, &atomic.Pointer[tmpscan.Report]{}, nil, func(context.Context) (tmpscan.Report, error) {
			calls++
			if calls > 1 {
				<-release
			}
			return tmpscan.Report{At: time.Now()}, nil
		}, nil)
		go watch.run(2 * time.Minute)
		time.Sleep(time.Minute)
		go func() { _, _ = watch.rescan(ctx) }()

		time.Sleep(4*time.Minute - time.Second)
		synctest.Wait()
		if len(logs) != 0 {
			t.Fatalf("warning before two intervals elapsed: %s", <-logs)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(logs) != 1 {
			t.Fatalf("got %d warnings after two intervals, want one", len(logs))
		}
		if line := <-logs; !strings.Contains(line, "level=WARN") {
			t.Fatalf("want WARN level, got %s", line)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if len(logs) != 0 {
			t.Fatalf("repeated warning for the same pass: %s", <-logs)
		}
	})
}

func TestTmpWatchOrphansAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		alerts := newAlertSet(config.Default())
		start := time.Now()
		high := tmpscan.Report{OrphanBytes: 3 * gib / 2, CandidateBytes: 3 * gib / 2, Complete: true, Items: []tmpscan.Item{
			{Path: "/tmp/live", State: "in_use", Bytes: 4 * gib},
			{Path: "/tmp/large", State: "orphan", Bytes: gib},
			{Path: "/tmp/next", State: "candidate", Bytes: gib / 2},
			{Path: "/tmp/third", State: "orphan", Bytes: gib / 4},
			{Path: "/tmp/fourth", State: "candidate", Bytes: gib / 8},
			{Path: "/tmp/fifth", State: "orphan", Bytes: gib / 16},
			{Path: "/tmp/tiny", State: "orphan", Bytes: 1},
		}}
		partial := tmpscan.Report{PartialItems: 1}
		low := tmpscan.Report{Complete: true}
		reports := []tmpscan.Report{high, partial, high, low, partial, low}
		emitted := make(chan model.Event, len(reports))
		watch := newTmpWatch(ctx, last, alerts, func(context.Context) (tmpscan.Report, error) {
			r := reports[0]
			reports = reports[1:]
			r.At = time.Now()
			return r, nil
		}, func(_ context.Context, ev model.Event) { emitted <- ev })

		go watch.run(time.Minute)
		var events []model.Event
		for i, want := range []int{0, 0, 1, 1, 1, 2} {
			if i > 0 {
				time.Sleep(time.Minute)
			}
			synctest.Wait()
			for len(emitted) > 0 {
				events = append(events, <-emitted)
			}
			at := start.Add(time.Duration(i) * time.Minute)
			if got := last.Load(); got == nil || !got.At.Equal(at) || len(events) != want {
				t.Fatalf("pass %d: cached %+v, events %+v, want report at %v and %d events", i, got, events, at, want)
			}
			if i == 2 {
				active := alerts.Active()
				if len(active) != 1 || active[0].Name != "tmp_orphans" || !active[0].Since.Equal(at) || active[0].Value != float64(3*gib) {
					t.Fatalf("active after second complete high pass: %+v", active)
				}
			}
		}
		ev := events[0]
		if ev.Kind != model.EventTmpOrphans || ev.Audience != model.AudienceOperator {
			t.Fatalf("unexpected orphan alarm event: %+v", ev)
		}
		for _, want := range []string{"3.0 GiB", "/tmp/large", "/tmp/next", "/tmp/third", "/tmp/fourth", "/tmp/fifth", "aq tmp"} {
			if !strings.Contains(ev.Detail, want) {
				t.Errorf("orphan detail missing %q: %s", want, ev.Detail)
			}
		}
		if strings.Contains(ev.Detail, "/tmp/live") || strings.Contains(ev.Detail, "/tmp/tiny") ||
			strings.Index(ev.Detail, "/tmp/large") > strings.Index(ev.Detail, "/tmp/next") {
			t.Errorf("orphan detail should list five largest orphan/candidate items: %s", ev.Detail)
		}
		if events[1].Kind != model.EventTmpOrphansNormal || len(alerts.Active()) != 0 {
			t.Fatalf("no all-clear after two complete low passes: %+v", events)
		}
	})
}

func TestTmpOpRescan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		d := server{lastTmp: &atomic.Pointer[tmpscan.Report]{}, host: pathFSHost{}}
		entered, release := make(chan struct{}, 2), make(chan struct{})
		want := tmpscan.Report{At: time.Now(), Root: root, Complete: true}
		calls := 0
		watch := newTmpWatch(t.Context(), d.lastTmp, nil, func(ctx context.Context) (tmpscan.Report, error) {
			calls++
			select {
			case entered <- struct{}{}:
			case <-ctx.Done():
				return tmpscan.Report{}, ctx.Err()
			}
			select {
			case <-release:
				return want, nil
			case <-ctx.Done():
				return tmpscan.Report{}, ctx.Err()
			}
		}, nil)
		d.rescan = watch.rescan

		if _, err := d.handle(t.Context(), "tmp", nil, nil); err == nil {
			t.Fatal("tmp succeeded before first scan")
		} else if pe := new(protocol.Error); !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable {
			t.Fatalf("tmp before first scan: %v", err)
		}

		type result struct {
			value any
			err   error
		}
		rescan := func(ctx context.Context) <-chan result {
			done := make(chan result, 1)
			go func() {
				value, err := d.handle(ctx, "tmp", json.RawMessage(`{"rescan":true}`), nil)
				done <- result{value, err}
			}()
			return done
		}
		first := rescan(t.Context())
		<-entered
		second := rescan(t.Context())
		synctest.Wait()
		close(release)
		check := func(value any, err error) {
			t.Helper()
			got, ok := value.(TmpResponse)
			if err != nil || !ok || !got.At.Equal(want.At) || got.Root != want.Root || !got.Complete {
				t.Fatalf("tmp returned %+v, %v, want %+v", value, err, want)
			}
		}
		for _, done := range []<-chan result{first, second} {
			r := <-done
			check(r.value, r.err)
		}
		check(d.handle(t.Context(), "tmp", nil, nil))
		if calls != 1 {
			t.Fatalf("concurrent rescans started %d scans, want one", calls)
		}
	})
}

type pathFSHost struct {
	platform.HostMetrics
	filesystems map[string]platform.FSUsage
}

func (h pathFSHost) FSUsage(path string) (platform.FSUsage, error) {
	if fs, ok := h.filesystems[path]; ok {
		return fs, nil
	}
	return platform.FSUsage{}, errors.New("unexpected filesystem path: " + path)
}

func TestTmpOpIncludesScanFilesystem(t *testing.T) {
	root := t.TempDir()
	fs := platform.FSUsage{Size: 100, Free: 36, Inodes: 25, InodesFree: 9, Tmpfs: true}
	report := tmpscan.Report{Root: root, Complete: true, OrphanBytes: 17}
	d := server{
		host:    pathFSHost{filesystems: map[string]platform.FSUsage{root: fs}},
		lastTmp: &atomic.Pointer[tmpscan.Report]{},
		rescan:  func(context.Context) (tmpscan.Report, error) { return report, nil },
	}
	d.lastTmp.Store(&report)
	for _, args := range []string{`{}`, `{"rescan":true}`} {
		got, err := d.handle(t.Context(), "tmp", json.RawMessage(args), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			tmpscan.Report
			FS *platform.FSUsage `json:"fs"`
		}
		if err := json.Unmarshal(b, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Root != root || reply.OrphanBytes != 17 || reply.FS == nil || *reply.FS != fs {
			t.Errorf("tmp %s: want a full report with scan-root fs %+v, got %s", args, fs, b)
		}
	}
}

func TestTmpOpRescanUsesRecentReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := server{lastTmp: &atomic.Pointer[tmpscan.Report]{}}
		watch := newTmpWatch(t.Context(), d.lastTmp, nil, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), Complete: true}, nil
		}, nil)
		d.rescan = watch.rescan
		at := time.Now()
		d.lastTmp.Store(&tmpscan.Report{At: at, Complete: true})
		rescanAt := func() time.Time {
			t.Helper()
			got, err := d.handle(t.Context(), "tmp", json.RawMessage(`{"rescan":true}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			return got.(TmpResponse).At
		}
		time.Sleep(time.Minute - time.Second)
		if got := rescanAt(); !got.Equal(at) {
			t.Errorf("--rescan at 59s returned report at %v, want cached report at %v", got, at)
		}
		time.Sleep(time.Second)
		if got := rescanAt(); !got.Equal(at.Add(time.Minute)) {
			t.Errorf("--rescan at 60s returned report at %v, want a fresh pass", got)
		}
	})
}

func TestTmpWatchRescansDoNotFeedOrphans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		alerts := newAlertSet(config.Default())
		events := make(chan model.Event, 3)
		watch := newTmpWatch(ctx, last, alerts, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), OrphanBytes: 3 * gib, Complete: true}, nil
		}, func(_ context.Context, ev model.Event) { events <- ev })
		go watch.run(2 * time.Minute)
		synctest.Wait()
		time.Sleep(time.Minute)
		manual, err := watch.rescan(ctx)
		if cached := last.Load(); err != nil || !manual.At.Equal(time.Now()) || cached == nil || !cached.At.Equal(manual.At) {
			t.Fatalf("manual scan did not update the cache: %+v, %v", manual, err)
		}
		if active := alerts.Active(); len(active) != 0 || len(events) != 0 {
			t.Errorf("manual scan opened the alarm: active %+v, %d events", active, len(events))
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(events) != 1 {
			t.Fatalf("want one alert from the second scheduled pass, got %d", len(events))
		}
		event := <-events
		if event.Kind != model.EventTmpOrphans || !event.CreatedAt.Equal(time.Now()) {
			t.Errorf("want an alert from the second scheduled pass, got %+v", event)
		}
	})
}

func TestTmpWatchRescanJoinsPassWithRecentCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		last.Store(&tmpscan.Report{At: time.Now(), OrphanBytes: 1})
		release := make(chan struct{})
		watch := newTmpWatch(ctx, last, nil, func(ctx context.Context) (tmpscan.Report, error) {
			select {
			case <-release:
				return tmpscan.Report{At: time.Now(), OrphanBytes: 2}, nil
			case <-ctx.Done():
				return tmpscan.Report{}, ctx.Err()
			}
		}, nil)
		go watch.run(30 * time.Second)
		synctest.Wait()

		done := make(chan tmpscan.Report, 1)
		go func() {
			report, _ := watch.rescan(ctx)
			done <- report
		}()
		synctest.Wait()
		select {
		case report := <-done:
			t.Fatalf("rescan returned before the active pass completed: %+v", report)
		default:
		}
		close(release)
		if report := <-done; report.OrphanBytes != 2 {
			t.Fatalf("rescan got %+v, want report from the active pass", report)
		}
	})
}

func TestTmpCleanRPC(t *testing.T) {
	root := t.TempDir()
	orphan := filepath.Join(root, "stale-dir")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "data"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(48 * time.Hour)
	d := server{
		lastTmp: &atomic.Pointer[tmpscan.Report]{},
		host:    pathFSHost{},
		tmpOpts: tmpscan.Options{
			Root:        root,
			ProcRoot:    t.TempDir(),
			UID:         os.Getuid(),
			OrphanAfter: 24 * time.Hour,
			Now:         func() time.Time { return future },
		},
	}

	// Empty selection returns CodeBadRequest.
	if _, err := d.handle(t.Context(), "tmp_clean_plan", json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("expected bad request for empty selection")
	} else if pe := new(protocol.Error); !errors.As(err, &pe) || pe.Code != protocol.CodeBadRequest {
		t.Fatalf("expected CodeBadRequest, got %v", err)
	}

	// Plan orphans.
	val, err := d.handle(t.Context(), "tmp_clean_plan", json.RawMessage(`{"orphans":true}`), nil)
	if err != nil {
		t.Fatalf("tmp_clean_plan failed: %v", err)
	}
	plan, ok := val.(tmpclean.Plan)
	if !ok || len(plan.Targets) != 1 || plan.Targets[0].Path != orphan {
		t.Fatalf("unexpected plan: %+v", val)
	}
	if cached := d.lastTmp.Load(); cached == nil || len(cached.Items) != 1 {
		t.Fatalf("expected plan to refresh cached report, got %+v", cached)
	}

	// Execute plan.
	execArgs, err := json.Marshal(tmpclean.ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}
	val, err = d.handle(t.Context(), "tmp_clean", execArgs, nil)
	if err != nil {
		t.Fatalf("tmp_clean failed: %v", err)
	}
	res, ok := val.(tmpclean.Result)
	if !ok || len(res.Removed) != 1 || res.Removed[0].Path != orphan || len(res.Skipped) != 0 {
		t.Fatalf("unexpected result: %+v", val)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted, stat err=%v", orphan, err)
	}
	// Cached report must reflect the deletion immediately.
	if cached := d.lastTmp.Load(); cached == nil || len(cached.Items) != 0 || cached.OrphanBytes != 0 {
		t.Fatalf("expected post-clean scan refresh, got %+v", cached)
	}
}

func TestTmpWatchAutoCleanBySize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		cfg := config.Default()
		cfg.TmpScan.AlertOrphans = 2 * gib
		alerts := newAlertSet(cfg)

		below := tmpscan.Report{OrphanBytes: gib, Complete: true}
		incomplete := tmpscan.Report{OrphanBytes: 3 * gib, Complete: false, PartialItems: 1}
		highCleanable := tmpscan.Report{OrphanBytes: 3 * gib, Complete: true}
		highStuck := tmpscan.Report{OrphanBytes: 3 * gib, Complete: true}
		reports := []tmpscan.Report{below, incomplete, highCleanable, highStuck, highStuck}
		idx := 0

		type cleanCall struct {
			trigger  string
			forceGit bool
		}
		calls := make(chan cleanCall, 8)
		var callCount atomic.Int32
		emitted := make(chan model.Event, 4)

		watch := newTmpWatch(ctx, last, alerts, func(context.Context) (tmpscan.Report, error) {
			r := reports[idx]
			idx++
			r.At = time.Now()
			return r, nil
		}, func(_ context.Context, ev model.Event) { emitted <- ev })
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       "",
			MinOrphans: 2 * gib,
			ForceGit:   true,
		}, func(_ context.Context, report tmpscan.Report, trigger string, forceGit bool) autoCleanOutcome {
			n := callCount.Add(1)
			calls <- cleanCall{trigger, forceGit}
			if n == 1 {
				// First clean succeeds and clears orphans.
				return autoCleanOutcome{
					cleaned:   true,
					refreshed: true,
					report:    tmpscan.Report{At: report.At, Complete: true, OrphanBytes: 0},
				}
			}
			// Subsequent cleans find nothing removable (e.g. skipped dirty git repos).
			return autoCleanOutcome{}
		})

		go watch.run(time.Minute)
		synctest.Wait() // pass 0: below threshold
		if len(calls) != 0 {
			t.Fatalf("cleaned below threshold: %+v", <-calls)
		}

		time.Sleep(time.Minute)
		synctest.Wait() // pass 1: incomplete report above threshold
		if len(calls) != 0 {
			t.Fatalf("cleaned on incomplete scan: %+v", <-calls)
		}

		time.Sleep(time.Minute)
		synctest.Wait() // pass 2: complete >= 2 GiB, cleaned -> alert suppressed
		if len(calls) != 1 {
			t.Fatalf("want 1 clean call after pass 2, got %d", len(calls))
		}
		first := <-calls
		if first.trigger != "size" || !first.forceGit {
			t.Fatalf("unexpected clean call after pass 2: %+v", first)
		}
		if got := last.Load(); got == nil || got.OrphanBytes != 0 {
			t.Fatalf("cached report not refreshed after auto-clean: %+v", got)
		}
		if len(emitted) != 0 || len(alerts.Active()) != 0 {
			t.Fatalf("expected no alert when auto-clean cleared orphans, active=%+v", alerts.Active())
		}

		// Two consecutive passes where auto-clean cannot free the orphans still fire the alert.
		time.Sleep(time.Minute)
		synctest.Wait() // pass 3: stuck
		time.Sleep(time.Minute)
		synctest.Wait() // pass 4: stuck again -> tmp_orphans fires
		if len(calls) != 2 {
			t.Fatalf("want 2 more clean attempts, got %d", len(calls))
		}
		if len(emitted) != 1 {
			t.Fatalf("want tmp_orphans alert when orphans remain after auto-clean, got %d events", len(emitted))
		}
		if ev := <-emitted; ev.Kind != model.EventTmpOrphans {
			t.Fatalf("unexpected event kind: %+v", ev)
		}
	})
}

func TestTmpWatchAutoCleanByCron(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		cronHits := make(chan time.Time, 4)
		// Model persistent deletion so a simultaneous periodic scan (e.g. under UTC)
		// does not resurrect deleted bytes in the fake scanner.
		var orphanSize atomic.Uint64
		orphanSize.Store(100 << 20)

		const expr = "0 4 * * *"
		sched, err := cron.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}

		watch := newTmpWatch(ctx, last, nil, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: orphanSize.Load()}, nil
		}, nil)
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       expr,
			MinOrphans: 0,
			ForceGit:   false,
		}, func(_ context.Context, report tmpscan.Report, trigger string, forceGit bool) autoCleanOutcome {
			if trigger != "cron" || forceGit {
				t.Errorf("unexpected cron clean args: trigger=%q forceGit=%v", trigger, forceGit)
			}
			cronHits <- time.Now()
			orphanSize.Store(0)
			return autoCleanOutcome{
				cleaned:   true,
				refreshed: true,
				report:    tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: 0},
			}
		})

		firstWant := sched.Next(time.Now())
		secondWant := sched.Next(firstWant)

		go watch.run(2 * time.Hour)
		synctest.Wait()
		if len(cronHits) != 0 {
			t.Fatalf("cron clean fired on initial scan: %v", <-cronHits)
		}

		// One minute before scheduled time: must not have fired.
		time.Sleep(time.Until(firstWant) - time.Minute)
		synctest.Wait()
		if len(cronHits) != 0 {
			t.Fatalf("cron clean fired early: %v", <-cronHits)
		}

		// Exact scheduled minute: first cron run fires and refreshes cached report.
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(cronHits) != 1 {
			t.Fatalf("want 1 cron hit at %v, got %d", firstWant, len(cronHits))
		}
		if hit := <-cronHits; !hit.Equal(firstWant) {
			t.Fatalf("first cron hit = %v, want %v", hit, firstWant)
		}
		if got := last.Load(); got == nil || got.OrphanBytes != 0 {
			t.Fatalf("cached report not updated by cron clean: %+v", got)
		}

		// Five minutes later: must not double-fire.
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if len(cronHits) != 0 {
			t.Fatalf("cron clean double-fired: %v", <-cronHits)
		}

		// Next scheduled occurrence: second cron run fires.
		orphanSize.Store(50 << 20)
		time.Sleep(time.Until(secondWant))
		synctest.Wait()
		if len(cronHits) != 1 {
			t.Fatalf("want second cron hit at %v, got %d", secondWant, len(cronHits))
		}
		if hit := <-cronHits; !hit.Equal(secondWant) {
			t.Fatalf("second cron hit = %v, want %v", hit, secondWant)
		}
	})
}

func TestTmpWatchAutoCleanDualTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		var orphanSize atomic.Uint64
		orphanSize.Store(100 << 20)

		// Schedule cron 3 hours from start in local time so the size trigger fires before it.
		start := time.Now()
		cronTarget := start.Add(3 * time.Hour)
		expr := cronTarget.Format("4 15 * * *")
		sched, err := cron.Parse(expr)
		if err != nil {
			t.Fatal(err)
		}
		firstCron := sched.Next(start)

		triggers := make(chan string, 4)
		watch := newTmpWatch(ctx, last, nil, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: orphanSize.Load()}, nil
		}, nil)
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       expr,
			MinOrphans: 2 * gib,
			ForceGit:   false,
		}, func(_ context.Context, report tmpscan.Report, trigger string, _ bool) autoCleanOutcome {
			triggers <- trigger
			orphanSize.Store(0)
			return autoCleanOutcome{
				cleaned:   true,
				refreshed: true,
				report:    tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: 0},
			}
		})

		go watch.run(time.Hour)
		synctest.Wait() // initial scan: 100 MiB -> no clean
		if len(triggers) != 0 {
			t.Fatalf("unexpected early trigger: %s", <-triggers)
		}

		// Orphans spike before cron: size trigger cleans on the +1h scan.
		orphanSize.Store(3 * gib)
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(triggers) != 1 {
			t.Fatalf("want 1 trigger at +1h, got %d", len(triggers))
		}
		if got := <-triggers; got != "size" {
			t.Fatalf("want size trigger at +1h, got %q", got)
		}

		// Smaller orphans accumulate later: cron trigger sweeps them at firstCron.
		orphanSize.Store(200 << 20)
		time.Sleep(time.Until(firstCron))
		synctest.Wait()
		if len(triggers) != 1 {
			t.Fatalf("want cron trigger at %v, got %d", firstCron, len(triggers))
		}
		if got := <-triggers; got != "cron" {
			t.Fatalf("want cron trigger at %v, got %q", firstCron, got)
		}
	})
}

func TestTmpWatchCronShutdownBoundsBlockedCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)

		start := time.Now()
		cronAt := start.Add(time.Hour)
		expr := cronAt.Format("4 15 * * *")

		watch := newTmpWatch(ctx, last, nil, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: 50 << 20}, nil
		}, nil)
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       expr,
			MinOrphans: 0,
		}, func(context.Context, tmpscan.Report, string, bool) autoCleanOutcome {
			close(entered)
			<-release // Simulate blocked cleanup / contended mutex.
			return autoCleanOutcome{}
		})

		done := make(chan struct{})
		go func() {
			watch.run(2 * time.Hour)
			close(done)
		}()

		time.Sleep(time.Hour)
		<-entered
		cancel()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("tmpWatch.run did not exit within 5s shutdown bound during blocked cron cleanup")
		}
	})
}

func TestTmpWatchAutoCleanFailedRefreshInvalidatesCacheAndSuppressesAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		cfg := config.Default()
		cfg.TmpScan.AlertOrphans = 2 * gib
		alerts := newAlertSet(cfg)
		emitted := make(chan model.Event, 4)

		watch := newTmpWatch(ctx, last, alerts, func(context.Context) (tmpscan.Report, error) {
			return tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: 3 * gib}, nil
		}, func(_ context.Context, ev model.Event) { emitted <- ev })
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       "",
			MinOrphans: 2 * gib,
		}, func(context.Context, tmpscan.Report, string, bool) autoCleanOutcome {
			// Deletion succeeded, but post-clean refresh scan failed.
			return autoCleanOutcome{cleaned: true, refreshed: false}
		})

		go watch.run(time.Minute)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()

		if got := last.Load(); got != nil {
			t.Fatalf("expected stale cache invalidated after failed refresh, got %+v", got)
		}
		if len(emitted) != 0 || len(alerts.Active()) != 0 {
			t.Fatalf("expected false tmp_orphans alert suppressed when refresh failed, active=%+v", alerts.Active())
		}
	})
}

func TestTmpWatchRescanCoalescesWithCronCleanupAndIncompleteCronScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := &atomic.Pointer[tmpscan.Report]{}
		inClean, release := make(chan struct{}), make(chan struct{})

		start := time.Now()
		cronAt := start.Add(time.Hour)
		expr := cronAt.Format("4 15 * * *")

		watch := newTmpWatch(ctx, last, nil, func(context.Context) (tmpscan.Report, error) {
			// Incomplete report (one unrelated dir timed out) still has orphan bytes to sweep on cron.
			return tmpscan.Report{At: time.Now(), Complete: false, PartialItems: 1, OrphanBytes: 500 << 20}, nil
		}, nil)
		watch.auto = newTmpAutoClean(config.TmpAutoCleanConfig{
			Enabled:    true,
			Cron:       expr,
			MinOrphans: 0,
		}, func(_ context.Context, _ tmpscan.Report, trigger string, _ bool) autoCleanOutcome {
			if trigger != "cron" {
				t.Errorf("want cron trigger, got %q", trigger)
			}
			close(inClean)
			<-release
			return autoCleanOutcome{
				cleaned:   true,
				refreshed: true,
				report:    tmpscan.Report{At: time.Now(), Complete: true, OrphanBytes: 0},
			}
		})

		go watch.run(2 * time.Hour)
		time.Sleep(time.Hour)
		<-inClean

		// Concurrent rescan while cron cleanup is in progress must wait and get post-clean report.
		rescanDone := make(chan tmpscan.Report, 1)
		go func() {
			r, err := watch.rescan(ctx)
			if err != nil {
				t.Errorf("rescan during cron cleanup: %v", err)
			}
			rescanDone <- r
		}()
		synctest.Wait()
		select {
		case r := <-rescanDone:
			t.Fatalf("rescan returned pre-clean report while cron cleanup was running: %+v", r)
		default:
		}

		close(release)
		got := <-rescanDone
		if got.OrphanBytes != 0 {
			t.Fatalf("rescan got %d orphan bytes, want 0 post-clean", got.OrphanBytes)
		}
		if cached := last.Load(); cached == nil || cached.OrphanBytes != 0 {
			t.Fatalf("cached report = %+v, want 0 orphan bytes", cached)
		}
	})
}

func TestServerAutoCleanTmpAndForceGit(t *testing.T) {
	root := t.TempDir()
	plainOrphan := filepath.Join(root, "plain-orphan")
	if err := os.MkdirAll(plainOrphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainOrphan, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	dirtyRepo := filepath.Join(root, "dirty-repo")
	if err := os.MkdirAll(dirtyRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", dirtyRepo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(dirtyRepo, "untracked.txt"), []byte("wip"), 0o600); err != nil {
		t.Fatal(err)
	}

	recentDir := filepath.Join(root, "recent-dir")
	if err := os.MkdirAll(recentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldTime := now.Add(-48 * time.Hour)
	for _, p := range []string{plainOrphan, filepath.Join(plainOrphan, "a.txt"), dirtyRepo, filepath.Join(dirtyRepo, "untracked.txt")} {
		_ = os.Chtimes(p, oldTime, oldTime)
	}
	// Walk dirtyRepo to age .git files too so LastWrite reflects oldTime.
	_ = filepath.Walk(dirtyRepo, func(path string, _ os.FileInfo, err error) error {
		if err == nil {
			_ = os.Chtimes(path, oldTime, oldTime)
		}
		return nil
	})
	// Note: ctime cannot be backdated without root, so evaluate scan with a future Now
	// while touching recentDir at future - 1h.
	future := now.Add(48 * time.Hour)
	recentTime := future.Add(-time.Hour)
	_ = os.Chtimes(recentDir, recentTime, recentTime)

	d := server{
		lastTmp: &atomic.Pointer[tmpscan.Report]{},
		host:    pathFSHost{},
		tmpOpts: tmpscan.Options{
			Root:        root,
			ProcRoot:    t.TempDir(),
			UID:         os.Getuid(),
			OrphanAfter: 24 * time.Hour,
			Now:         func() time.Time { return future },
		},
	}

	report, err := tmpscan.Scan(t.Context(), d.tmpOpts)
	if err != nil {
		t.Fatal(err)
	}

	// force_git = false: removes plainOrphan, skips dirtyRepo, keeps recentDir.
	outSafe := d.autoCleanTmp(t.Context(), report, "size", false)
	if !outSafe.cleaned || !outSafe.refreshed {
		t.Fatalf("expected plain orphan removed and refreshed with force_git=false, got %+v", outSafe)
	}
	if _, err := os.Lstat(plainOrphan); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed, err=%v", plainOrphan, err)
	}
	if _, err := os.Lstat(dirtyRepo); err != nil {
		t.Fatalf("expected %s kept with force_git=false, err=%v", dirtyRepo, err)
	}
	if _, err := os.Lstat(recentDir); err != nil {
		t.Fatalf("expected %s kept, err=%v", recentDir, err)
	}

	// Second call with force_git = false: nothing removable, returns cleaned=false.
	if outNoop := d.autoCleanTmp(t.Context(), outSafe.report, "size", false); outNoop.cleaned {
		t.Fatalf("expected second safe clean to do nothing while only dirty git repo remains, got %+v", outNoop)
	}

	// force_git = true: removes dirtyRepo too, keeps recentDir.
	outForce := d.autoCleanTmp(t.Context(), outSafe.report, "cron", true)
	if !outForce.cleaned || !outForce.refreshed {
		t.Fatalf("expected dirty repo removed and refreshed with force_git=true, got %+v", outForce)
	}
	if _, err := os.Lstat(dirtyRepo); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed with force_git=true, err=%v", dirtyRepo, err)
	}
	if _, err := os.Lstat(recentDir); err != nil {
		t.Fatalf("expected %s still kept, err=%v", recentDir, err)
	}
	if outForce.report.OrphanBytes != 0 {
		t.Fatalf("expected 0 orphan bytes remaining, got %d", outForce.report.OrphanBytes)
	}
}

func TestTmpCleanRPCUnblocksOnContextCancelWhenCleanLockHeld(t *testing.T) {
	d := server{
		lastTmp: &atomic.Pointer[tmpscan.Report]{},
		host:    pathFSHost{},
		tmpOpts: tmpscan.Options{Root: t.TempDir()},
	}
	if err := d.cleanMu.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer d.cleanMu.unlock()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := d.tmpClean(ctx, tmpclean.ExecuteRequest{})
		done <- err
	}()

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tmpClean RPC hung on cleanMu after context cancellation")
	}
}

func TestTmpCachePreventsStaleOverwriteAndPostInvalidationResurrection(t *testing.T) {
	ptr := &atomic.Pointer[tmpscan.Report]{}
	cache := newTmpCache(ptr)
	t1 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)

	cache.store(tmpscan.Report{At: t2, OrphanBytes: 10})
	// Older scan cannot overwrite newer report.
	cache.store(tmpscan.Report{At: t1, OrphanBytes: 999})
	if got := ptr.Load(); got == nil || got.OrphanBytes != 10 {
		t.Fatalf("older scan overwrote newer report: %+v", got)
	}

	// Invalidation at t2 blocks pre-invalidation scan from repopulating cache.
	cache.invalidate(t2)
	cache.store(tmpscan.Report{At: t1, OrphanBytes: 999})
	if got := ptr.Load(); got != nil {
		t.Fatalf("stale scan repopulated invalidated cache: %+v", got)
	}

	// Newer scan at t3 succeeds.
	cache.store(tmpscan.Report{At: t3, OrphanBytes: 5})
	if got := ptr.Load(); got == nil || got.OrphanBytes != 5 {
		t.Fatalf("newer scan after invalidation not stored: %+v", got)
	}
}
