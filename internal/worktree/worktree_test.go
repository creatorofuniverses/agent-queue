package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fixture struct {
	t                *testing.T
	root, repo, proc string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	f := fixture{t, root, filepath.Join(root, "repo"), filepath.Join(root, "proc")}
	if err := os.Mkdir(f.proc, 0700); err != nil {
		t.Fatal(err)
	}
	f.git(root, "init", "-b", "main", f.repo)
	f.git(f.repo, "config", "user.name", "Worktree Test")
	f.git(f.repo, "config", "user.email", "test@example.invalid")
	f.write(filepath.Join(f.repo, "tracked"), "initial\n")
	f.git(f.repo, "add", "tracked")
	f.git(f.repo, "commit", "-m", "initial")
	return f
}

func (f fixture) write(path, data string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func (f fixture) add(name, branch string) string {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	f.git(f.repo, "worktree", "add", "-b", branch, path)
	return path
}

func (f fixture) opts() ScanOptions {
	return ScanOptions{RepoFilter: f.repo, Home: f.root, ProcRoot: f.proc,
		StrictProc: true, Now: func() time.Time { return time.Now().Add(14 * 24 * time.Hour) }}
}

func (f fixture) scan(opts ScanOptions) Report {
	f.t.Helper()
	r, err := Scan(context.Background(), opts)
	if err != nil || !r.Complete {
		f.t.Fatalf("scan: %+v, %v", r, err)
	}
	return r
}

func itemAt(t *testing.T, r Report, path string, state State) Item {
	t.Helper()
	for _, item := range r.Items {
		if item.Path == path {
			if item.State != state {
				t.Fatalf("%s: got %s (%s), want %s", path, item.State, item.Detail, state)
			}
			return item
		}
	}
	t.Fatalf("no item at %q in %+v", path, r.Items)
	return Item{}
}

func TestTargetedPrunableRemoval(t *testing.T) {
	f := newFixture(t)
	first := f.add("first", "feature/first")
	second := f.add("second", "feature/second")
	for _, path := range []string{first, second} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	opts := f.opts()
	r := f.scan(opts)
	itemAt(t, r, first, StatePrunable)
	itemAt(t, r, second, StatePrunable)
	p, err := BuildPlan(r, PlanRequest{Paths: []string{first}}, false)
	if err != nil || len(p.Targets) != 1 {
		t.Fatalf("plan %+v: %v", p, err)
	}
	result, err := Execute(context.Background(), opts, ExecuteRequest{Targets: p.Targets})
	if err != nil || len(result.Removed) != 1 || !result.Removed[0].Pruned {
		t.Fatalf("result %+v: %v", result, err)
	}
	r = f.scan(opts)
	itemAt(t, r, second, StatePrunable)
	if len(r.Items) != 1 {
		t.Fatalf("unexpected registry: %+v", r.Items)
	}
}

func TestDiscovery(t *testing.T) {
	f := newFixture(t)
	named := f.add("walk tree\twith\nnewline", "feature/name")
	opts := f.opts()
	opts.RepoFilter = ""
	opts.SeedPaths = []string{named, f.repo, filepath.Join(named, "subdir")}
	f.write(filepath.Join(named, "subdir", "file"), "untracked\n")
	r := f.scan(opts)
	if !slices.Equal(r.Repos, []string{f.repo}) || len(r.Items) != 1 {
		t.Fatalf("seed discovery: %+v", r)
	}
	itemAt(t, r, named, StateDirty)

	t.Run("agent and configured roots", func(t *testing.T) {
		opts.SeedPaths = nil
		for i, root := range []string{
			".t3/worktrees/project", ".codex/worktrees/hash", ".local/share/opencode/worktree/hash",
			".claude/worktrees", "configured/level",
		} {
			if err := os.MkdirAll(filepath.Join(f.root, root), 0700); err != nil {
				t.Fatal(err)
			}
			path := f.add(filepath.Join(root, "agent"), fmt.Sprintf("agent/%d", i))
			if i == 4 {
				opts.ScanRoots = []string{"~/configured"}
			}
			itemAt(t, f.scan(opts), path, StateStale)
			opts.ScanRoots = nil
			f.git(f.repo, "worktree", "remove", path)
		}
		hiddenRoot := filepath.Join(f.root, "configured", "node_modules")
		if err := os.MkdirAll(hiddenRoot, 0700); err != nil {
			t.Fatal(err)
		}
		f.add(filepath.Join("configured", "node_modules", "hidden"), "hidden")
		opts.ScanRoots = []string{"~/configured"}
		if report := f.scan(opts); len(report.Items) != 0 {
			t.Fatalf("ignored directory seeded discovery: %+v", report)
		}
	})
	t.Run("repo fast path", func(t *testing.T) {
		opts.RepoFilter = "~/repo"
		opts.SeedPaths = []string{"/definitely/missing"}
		itemAt(t, f.scan(opts), named, StateDirty)
		opts.RepoFilter, opts.Home = "~", f.repo
		itemAt(t, f.scan(opts), named, StateDirty)
		for _, bad := range []string{"~someone/repo", filepath.Join(f.root, "missing"), f.root} {
			opts.RepoFilter = bad
			if _, err := Scan(t.Context(), opts); !errors.Is(err, ErrBadRequest) {
				t.Fatalf("repo filter %q: %v", bad, err)
			}
		}
	})
	t.Run("foreign ownership", func(t *testing.T) {
		foreign := f.repo
		if os.Getuid() == 0 {
			if err := os.Chown(f.repo, 65534, 65534); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chown(f.repo, 0, 0) })
		} else {
			foreign = filepath.Join(f.root, "foreign-gitdir")
			if err := os.Mkdir(foreign, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/proc", filepath.Join(foreign, ".git")); err != nil {
				t.Fatal(err)
			}
		}
		opts = f.opts()
		opts.RepoFilter, opts.SeedPaths = "", []string{foreign}
		if report := f.scan(opts); len(report.Repos) != 0 {
			t.Fatalf("foreign repo discovered: %+v", report)
		}
		opts.RepoFilter = foreign
		if _, err := Scan(t.Context(), opts); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("foreign repo filter: %v", err)
		}
	})
}

func TestBareAndSeparateGitDirectory(t *testing.T) {
	f := newFixture(t)
	t.Run("bare", func(t *testing.T) {
		bare := filepath.Join(f.root, "bare.git")
		f.git(f.root, "clone", "--bare", f.repo, bare)
		f.git(bare, "config", "user.name", "Worktree Test")
		f.git(bare, "config", "user.email", "test@example.invalid")
		path := filepath.Join(f.root, "bare-linked")
		f.git(bare, "worktree", "add", "-b", "bare/linked", path)
		opts := f.opts()
		opts.RepoFilter = bare
		r := f.scan(opts)
		if !slices.Equal(r.Repos, []string{bare}) || len(r.Items) != 1 {
			t.Fatalf("bare inventory: %+v", r)
		}
		itemAt(t, r, path, StateStale)
		f.write(filepath.Join(path, "tracked"), "stash from bare-linked\n")
		f.git(path, "stash", "push", "-m", "bare-backed stash")
		if item := itemAt(t, f.scan(opts), path, StateDirty); !item.Stashed {
			t.Fatal("stash was missed")
		}
	})
	t.Run("separate git dir", func(t *testing.T) {
		main := filepath.Join(f.root, "separate-main")
		common := filepath.Join(f.root, "separate-metadata")
		f.git(f.root, "clone", "--separate-git-dir", common, f.repo, main)
		path := filepath.Join(f.root, "separate-linked")
		f.git(main, "worktree", "add", "-b", "separate/linked", path)
		opts := f.opts()
		opts.RepoFilter = path
		r := f.scan(opts)
		if item := itemAt(t, r, path, StateStale); item.CommonDir != common || item.Repo != common {
			t.Fatalf("wrong Git-reported repository identity: %+v", item)
		}
		opts.RepoFilter = main
		r = f.scan(opts)
		if item := itemAt(t, r, path, StateStale); item.CommonDir != common || item.Repo != main {
			t.Fatalf("wrong repository identity: %+v", item)
		}
		p, err := BuildPlan(r, PlanRequest{Stale: true}, false)
		if err != nil || len(p.Targets) != 1 {
			t.Fatalf("plan %+v: %v", p, err)
		}
		if out, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets}); err != nil || len(out.Removed) != 1 {
			t.Fatalf("separate git dir cleanup: %+v, %v", out, err)
		}
	})
}

func TestExplicitMissingDiscovery(t *testing.T) {
	f := newFixture(t)
	path := f.add("missing", "feature/missing")
	opts := f.opts()
	opts.RepoFilter = ""
	opts.ExplicitPaths = []string{path}
	r := f.scan(opts)
	itemAt(t, r, path, StateStale)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	opts.SeedPaths = []string{f.repo}
	r = f.scan(opts)
	itemAt(t, r, path, StatePrunable)
	req := PlanRequest{Paths: []string{path}}
	plan, err := BuildPlan(r, req, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("missing explicit path planning: %+v, %v", plan, err)
	}
	r.Complete = false
	plan, err = BuildPlan(r, req, false)
	if err != nil || len(plan.Targets) != 0 || len(plan.Skipped) != 1 || plan.Skipped[0].State != StateUnknown {
		t.Fatalf("incomplete missing path planning: %+v, %v", plan, err)
	}
	if _, err := BuildPlan(r, PlanRequest{Prunable: true}, false); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("incomplete bulk plan: %v", err)
	}
	other := filepath.Join(f.root, "other")
	f.git(f.root, "clone", f.repo, other)
	f.git(other, "worktree", "add", "-b", "other-missing", path)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	opts.SeedPaths = append(opts.SeedPaths, other)
	r = f.scan(opts)
	plan, err = BuildPlan(r, req, false)
	if err != nil || len(plan.Targets) != 0 || len(plan.Skipped) != 1 || plan.Skipped[0].State != StateUnknown {
		t.Fatalf("ambiguous missing path planning: %+v, %v", plan, err)
	}
	opts.RepoFilter = f.repo
	r = f.scan(opts)
	req.Repo = f.repo
	plan, err = BuildPlan(r, req, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("scoped missing path planning: %+v, %v", plan, err)
	}
}

func TestStateAndStructure(t *testing.T) {
	f := newFixture(t)
	opts := f.opts()
	path := f.add("states", "states")
	state := func(want State) Item { return itemAt(t, f.scan(opts), path, want) }
	state(StateStale)
	opts.Now = time.Now
	state(StateRecent)
	opts.Now = f.opts().Now
	f.write(filepath.Join(path, "tracked"), "changed\n")
	state(StateDirty)
	f.git(path, "restore", "tracked")
	for _, flag := range []string{"assume-unchanged", "skip-worktree"} {
		f.git(path, "update-index", "--"+flag, "tracked")
		if got := state(StateDirty); !strings.Contains(got.Detail, flag) {
			t.Fatalf("wrong index detail: %+v", got)
		}
		f.git(path, "update-index", "--no-"+flag, "tracked")
	}
	clean := state(StateStale)
	admin := filepath.Join(clean.CommonDir, "worktrees", clean.AdminID)
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer"} {
		f.write(filepath.Join(admin, marker), clean.Head+"\n")
		if item := state(StateDirty); !item.InProgressOp {
			t.Fatalf("operation not recorded: %+v", item)
		}
		if err := os.Remove(filepath.Join(admin, marker)); err != nil {
			t.Fatal(err)
		}
	}
	f.write(filepath.Join(f.repo, ".git", "info", "exclude"), "/ignored/\n")
	nested := filepath.Join(path, "ignored", "nested")
	f.git(path, "init", "--bare", nested)
	if got := state(StateUnknown); got.Detail != errNested.Error() {
		t.Fatalf("unexpected nested detail: %+v", got)
	}
	plan, err := BuildPlan(f.scan(opts), PlanRequest{Paths: []string{path}, Force: true}, false)
	if err != nil || len(plan.Targets) != 0 {
		t.Fatalf("nested bare repo was selected: %+v, %v", plan, err)
	}
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	f.git(path, "init", nested)
	state(StateUnknown)
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}

	f.write(filepath.Join(f.proc, "self", "mountinfo"), fmt.Sprintf("31 1 0:7 / %s rw - tmpfs tmpfs rw\n", filepath.Join(path, "mountpoint")))
	state(StateUnknown)
	f.write(filepath.Join(f.proc, "self", "mountinfo"), "")
	opts.MeasureSize = true
	if got := state(StateStale); !got.Sized || got.Bytes == 0 {
		t.Fatalf("missing size: %+v", got)
	}
}

func TestSubmoduleIsExcludedAndBlocksRemoval(t *testing.T) {
	f := newFixture(t)
	source := filepath.Join(f.root, "submodule-source")
	f.git(f.root, "clone", f.repo, source)
	path := f.add("with-submodule", "with-submodule")
	f.git(path, "-c", "protocol.file.allow=always", "submodule", "add", source, "module")
	f.git(path, "commit", "-m", "add submodule")
	submodule := filepath.Join(path, "module")
	opts := f.opts()
	if got := itemAt(t, f.scan(opts), path, StateUnknown); got.Detail != errNested.Error() {
		t.Fatalf("populated submodule: %+v", got)
	}
	opts.RepoFilter = submodule
	if _, err := Scan(t.Context(), opts); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("submodule resolved as a repository: %v", err)
	}
	opts.RepoFilter, opts.SeedPaths = "", []string{submodule}
	if r := f.scan(opts); len(r.Repos) != 0 || len(r.Items) != 0 {
		t.Fatalf("submodule seeded discovery: %+v", r)
	}
	// A populated gitlink remains unsafe even when its gitfile is gone.
	if err := os.Remove(filepath.Join(submodule, ".git")); err != nil {
		t.Fatal(err)
	}
	opts = f.opts()
	if got := itemAt(t, f.scan(opts), path, StateUnknown); got.Detail != errNested.Error() {
		t.Fatalf("populated gitlink: %+v", got)
	}
}

func TestMissingPrivateState(t *testing.T) {
	f := newFixture(t)
	opts := f.opts()
	t.Run("locked", func(t *testing.T) {
		path := f.add("locked", "locked")
		f.git(f.repo, "worktree", "lock", "--reason", "external drive", path)
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		r := f.scan(opts)
		item := itemAt(t, r, path, StateLocked)
		if item.Dev != 0 || item.Ino != 0 || item.LockReason != "external drive" {
			t.Fatalf("bad locked-missing identity: %+v", item)
		}
		plan, err := BuildPlan(r, PlanRequest{Paths: []string{path}, Force: true}, false)
		if err != nil || len(plan.Targets) != 1 {
			t.Fatalf("plan %+v: %v", plan, err)
		}
		result, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
		if err != nil || len(result.Removed) != 1 || !result.Removed[0].Pruned {
			t.Fatalf("double-force for locked missing worktree: %+v, %v", result, err)
		}
	})
	t.Run("staged", func(t *testing.T) {
		path := f.add("staged", "staged")
		f.write(filepath.Join(path, "tracked"), "staged private data\n")
		f.git(path, "add", "tracked")
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		itemAt(t, f.scan(opts), path, StateUnknown)
	})
	t.Run("detached unreachable", func(t *testing.T) {
		path := filepath.Join(f.root, "detached-lost")
		f.git(f.repo, "worktree", "add", "--detach", path)
		f.git(path, "commit", "--allow-empty", "-m", "only in detached reflog")
		itemAt(t, f.scan(opts), path, StateUnpushed)
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		itemAt(t, f.scan(opts), path, StateUnknown)
	})
}

func TestStashAttribution(t *testing.T) {
	f := newFixture(t)
	opts := f.opts()
	slash := f.add("slash", "feat/a/b")
	unrelated := f.add("unrelated", "unrelated")
	f.git(slash, "commit", "--allow-empty", "-m", "branch tip")
	f.git(f.repo, "merge", "--ff-only", "feat/a/b")
	f.write(filepath.Join(slash, "tracked"), "slashed stash\n")
	f.git(slash, "stash", "push", "-m", "branch stash")
	f.git(slash, "commit", "--allow-empty", "-m", "move beyond stash parent")
	r := f.scan(opts)
	if !itemAt(t, r, slash, StateDirty).Stashed {
		t.Fatal("slash stash was not attributed by branch")
	}
	itemAt(t, r, unrelated, StateStale)
	detached := filepath.Join(f.root, "detached")
	f.git(f.repo, "worktree", "add", "--detach", detached, "main")
	f.write(filepath.Join(detached, "tracked"), "detached stash\n")
	f.git(detached, "stash", "push", "-m", "detached")
	if !itemAt(t, f.scan(opts), detached, StateDirty).Stashed {
		t.Fatal("detached stash was not attributed by first parent")
	}
	// A reflog entry with neither a standard subject nor a parent is ambiguous.
	root := f.git(f.repo, "rev-list", "--max-parents=0", "HEAD")
	f.git(f.repo, "update-ref", "-m", "custom stash without parent", "refs/stash", root)
	if got := itemAt(t, f.scan(opts), unrelated, StateUnknown); got.Detail != "unattributed stash" {
		t.Fatalf("ambiguous stash detail: %+v", got)
	}
}

func TestIntegrationAndUnborn(t *testing.T) {
	t.Run("linked main cannot merge into itself", func(t *testing.T) {
		f := newFixture(t)
		f.git(f.repo, "switch", "-c", "feature-home")
		path := filepath.Join(f.root, "linked-main")
		f.git(f.repo, "worktree", "add", path, "main")
		r := f.scan(f.opts())
		item := itemAt(t, r, path, StateUnpushed)
		if item.Merged {
			t.Fatalf("local main was used as its own witness: %+v", item)
		}
		f.git(f.repo, "update-ref", "refs/remotes/origin/main", "refs/heads/main")
		r = f.scan(f.opts())
		itemAt(t, r, path, StateStale)
		p, err := BuildPlan(r, PlanRequest{Stale: true}, true)
		if err != nil || len(p.Targets) != 1 || p.Targets[0].DeleteBranch {
			t.Fatalf("local main proposed for deletion: %+v, %v", p, err)
		}
	})
	t.Run("feature in main worktree and squash merge", func(t *testing.T) {
		f := newFixture(t)
		path := f.add("squashed", "feature/squashed")
		f.write(filepath.Join(path, "tracked"), "squashed change\n")
		f.git(path, "commit", "-am", "feature commit")
		f.git(f.repo, "merge", "--squash", "feature/squashed")
		f.git(f.repo, "commit", "-m", "squash commit")
		f.git(f.repo, "switch", "--ignore-other-worktrees", "feature/squashed")
		r := f.scan(f.opts())
		itemAt(t, r, path, StateUnpushed)
		plan, err := BuildPlan(r, PlanRequest{Paths: []string{path}, Force: true}, true)
		if err != nil || len(plan.Targets) != 1 || plan.Targets[0].DeleteBranch {
			t.Fatalf("a squash merge was treated as commit ancestry: %+v, %v", plan, err)
		}
	})
	t.Run("unborn", func(t *testing.T) {
		f := newFixture(t)
		path := f.add("unborn", "before-orphan")
		f.git(path, "switch", "--orphan", "new-root")
		item := itemAt(t, f.scan(f.opts()), path, StateUnpushed)
		if !item.Unpushed || item.Detail != "unborn branch" {
			t.Fatalf("unexpected unborn item: %+v", item)
		}
	})
}

func TestConsumerEvidence(t *testing.T) {
	f := newFixture(t)
	path := f.add("active", "active")
	opts := f.opts()
	opts.ActivePaths = []string{f.root, path + "-other"}
	itemAt(t, f.scan(opts), path, StateStale)
	opts.ActivePaths = []string{filepath.Join(path, "sub")}
	if !itemAt(t, f.scan(opts), path, StateInUse).ActiveTask {
		t.Fatal("active task not recorded")
	}
	opts.ActivePaths = nil
	for _, source := range []string{f.root, path, filepath.Join(path, "sub")} {
		opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
			return []DockerMount{{Container: "test-container", Source: source}}, nil
		}
		if item := itemAt(t, f.scan(opts), path, StateInUse); !slices.Equal(item.DockerContainers, []string{"test-container"}) {
			t.Fatalf("Docker consumer not recorded for %q: %+v", source, item)
		}
	}
	opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
		return []DockerMount{{Container: "sibling", Source: path + "-other"}}, nil
	}
	itemAt(t, f.scan(opts), path, StateStale)
	opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
		return nil, errors.New("socket unavailable")
	}
	if _, err := Scan(t.Context(), opts); err == nil {
		t.Fatal("strict scan accepted incomplete Docker evidence")
	}
	opts.DockerMounts = nil
	for i, source := range []string{"cwd", "fd", "maps"} {
		pid := 100 + i
		proc := filepath.Join(f.proc, fmt.Sprint(pid))
		f.write(filepath.Join(proc, "status"), fmt.Sprintf("Uid:\t%d\nCapPrm:\t0\n", os.Getuid()))
		if err := os.Mkdir(filepath.Join(proc, "fd"), 0700); err != nil {
			t.Fatal(err)
		}
		cwd := f.root
		if source == "cwd" {
			cwd = filepath.Join(path, "unfinished")
		}
		if err := os.Symlink(cwd, filepath.Join(proc, "cwd")); err != nil {
			t.Fatal(err)
		}
		f.write(filepath.Join(proc, "maps"), "")
		if source == "fd" {
			if err := os.Symlink(filepath.Join(path, "tracked")+" (deleted)", filepath.Join(proc, "fd", "3")); err != nil {
				t.Fatal(err)
			}
		}
		if source == "maps" {
			f.write(filepath.Join(proc, "maps"), fmt.Sprintf("100-200 r--p 000000 00:00 1 %s/image with spaces\n", path))
		}
		item := itemAt(t, f.scan(opts), path, StateInUse)
		if !slices.Equal(item.PIDs, []int{pid}) {
			t.Fatalf("process %s was not recorded: %+v", source, item)
		}
		if err := os.RemoveAll(proc); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStrictProcFailClosedAndLive(t *testing.T) {
	f := newFixture(t)
	path := f.add("proc-worktree", "proc")
	opts := f.opts()
	process := filepath.Join(f.proc, "881")
	f.write(filepath.Join(process, "status"), fmt.Sprintf("Uid:\t%d\nCapPrm:\t0\n", os.Getuid()))
	f.write(filepath.Join(process, "maps"), "")
	if err := os.Symlink(f.root, filepath.Join(process, "cwd")); err != nil {
		t.Fatal(err)
	}
	for _, evidence := range []string{"fd directory", "cwd link", "maps file"} {
		t.Run(evidence, func(t *testing.T) {
			switch evidence {
			case "fd directory":
				f.write(filepath.Join(process, "fd"), "must be a directory")
				t.Cleanup(func() {
					_ = os.Remove(filepath.Join(process, "fd"))
					_ = os.Mkdir(filepath.Join(process, "fd"), 0700)
				})
			case "cwd link":
				_ = os.Remove(filepath.Join(process, "cwd"))
				f.write(filepath.Join(process, "cwd"), "must be a symlink")
				t.Cleanup(func() {
					_ = os.Remove(filepath.Join(process, "cwd"))
					_ = os.Symlink(f.root, filepath.Join(process, "cwd"))
				})
			case "maps file":
				_ = os.Remove(filepath.Join(process, "maps"))
				if err := os.Mkdir(filepath.Join(process, "maps"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Scan(t.Context(), opts); err == nil {
				t.Fatalf("strict scan accepted unreadable %s", evidence)
			}
			nonStrict := opts
			nonStrict.StrictProc = false
			itemAt(t, f.scan(nonStrict), path, StateStale)
		})
	}
	t.Run("live procfs open file", func(t *testing.T) {
		fd, err := os.Open(filepath.Join(path, "tracked"))
		if err != nil {
			t.Fatal(err)
		}
		defer fd.Close()
		opts.ProcRoot = "/proc"
		item := itemAt(t, f.scan(opts), path, StateInUse)
		if !slices.Contains(item.PIDs, os.Getpid()) {
			t.Fatalf("live fd was not observed: %+v", item)
		}
	})
}

func TestExecuteRechecksChanges(t *testing.T) {
	for _, change := range []string{"dirty bulk", "dirty locked", "sequencer locked", "new commit", "new branch",
		"inode swap", "mount", "Docker", "reciprocal registration"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			path := f.add("recheck", "recheck")
			opts := f.opts()
			req := PlanRequest{Stale: true, Force: true}
			if strings.Contains(change, "locked") {
				f.git(f.repo, "worktree", "lock", path)
				req.Stale, req.Paths = false, []string{path}
			}
			r := f.scan(opts)
			p, err := BuildPlan(r, req, false)
			if err != nil || len(p.Targets) != 1 {
				t.Fatalf("plan %+v: %v", p, err)
			}
			target := p.Targets[0]
			if target.AllowForce != strings.Contains(change, "locked") {
				t.Fatalf("unexpected force authorization: %+v", target)
			}
			switch change {
			case "dirty bulk", "dirty locked":
				f.write(filepath.Join(path, "tracked"), "new edits\n")
			case "sequencer locked":
				f.write(filepath.Join(target.CommonDir, "worktrees", target.AdminID, "sequencer", "todo"), "pending")
			case "new commit":
				f.git(path, "commit", "--allow-empty", "-m", "new commit")
			case "new branch":
				f.git(path, "switch", "-c", "different-name")
			case "inode swap":
				if err := os.Rename(path, path+"-old"); err != nil {
					t.Fatal(err)
				}
				gitfile, err := os.ReadFile(filepath.Join(path+"-old", ".git"))
				if err != nil {
					t.Fatal(err)
				}
				f.write(filepath.Join(path, ".git"), string(gitfile))
				f.write(filepath.Join(path, "tracked"), "initial\n")
				if err := os.Chtimes(path, target.LastActive, target.LastActive); err != nil {
					t.Fatal(err)
				}
			case "mount":
				f.write(filepath.Join(f.proc, "self", "mountinfo"), fmt.Sprintf("31 1 0:7 / %s rw - tmpfs tmpfs rw\n", path))
			case "Docker":
				opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
					return []DockerMount{{Container: "just-started", Source: f.root}}, nil
				}
			case "reciprocal registration":
				f.write(filepath.Join(path, ".git"), "gitdir: "+target.CommonDir+"\n")
			}
			result, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets})
			if err != nil || len(result.Skipped) != 1 || len(result.Removed) != 0 || !mightExist(path) {
				t.Fatalf("mutation was not blocked: %+v, %v", result, err)
			}
		})
	}
}

func TestExecuteRefreshesEvidencePerTarget(t *testing.T) {
	f := newFixture(t)
	first := f.add("first", "first")
	second := f.add("second", "second")
	opts := f.opts()
	p, err := BuildPlan(f.scan(opts), PlanRequest{Stale: true}, false)
	if err != nil || len(p.Targets) != 2 {
		t.Fatalf("plan %+v: %v", p, err)
	}
	calls := 0
	opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
		calls++
		if calls == 1 {
			return nil, nil
		}
		return []DockerMount{{Container: "just-started", Source: second}}, nil
	}
	result, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets})
	if err != nil || calls != 2 || len(result.Removed) != 1 || result.Removed[0].Path != first ||
		len(result.Skipped) != 1 || result.Skipped[0].Path != second || result.Skipped[0].State != StateInUse {
		t.Fatalf("consumer evidence was not refreshed: %+v, %v, %d calls", result, err, calls)
	}
}

func TestBranchDeletion(t *testing.T) {
	f := newFixture(t)
	opts := f.opts()
	merged := f.add("merged", "feature/merged")
	pushed := f.add("pushed", "feature/pushed")
	f.git(pushed, "commit", "--allow-empty", "-m", "remote-only feature")
	f.git(f.repo, "config", "remote.origin.url", f.repo)
	f.git(f.repo, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	f.git(f.repo, "update-ref", "refs/remotes/origin/feature/pushed", "refs/heads/feature/pushed")
	f.git(pushed, "branch", "--set-upstream-to", "origin/feature/pushed")
	p, err := BuildPlan(f.scan(opts), PlanRequest{Stale: true}, true)
	if err != nil || len(p.Targets) != 2 {
		t.Fatalf("plan %+v: %v", p, err)
	}
	for i, target := range p.Targets {
		if target.DeleteBranch != (target.Path == merged) {
			t.Fatalf("wrong branch authorization: %+v", target)
		}
		if target.Path == pushed {
			// A client can request branch deletion, but it cannot supply the ancestry proof.
			p.Targets[i].DeleteBranch = true
		}
	}
	result, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets})
	if err != nil || len(result.Removed) != 2 {
		t.Fatalf("result %+v: %v", result, err)
	}
	for _, removed := range result.Removed {
		if removed.BranchDeleted != (removed.Path == merged) {
			t.Fatalf("wrong branch deletion result: %+v", removed)
		}
	}
	if branches := f.git(f.repo, "branch", "--format=%(refname:short)"); strings.Contains(branches, "feature/merged") ||
		!strings.Contains(branches, "feature/pushed") {
		t.Fatalf("wrong remaining branches: %s", branches)
	}
}

func TestRemovalPartialFailure(t *testing.T) {
	f := newFixture(t)
	path := f.add("partial", "partial")
	opts := f.opts()
	p, err := BuildPlan(f.scan(opts), PlanRequest{Stale: true}, true)
	if err != nil || len(p.Targets) != 1 || !p.Targets[0].DeleteBranch {
		t.Fatalf("plan %+v: %v", p, err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.root, "bin", "git")
	f.write(wrapper, fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
    if [ "$arg" = remove ]; then
        rm -rf -- %q
        printf 'forced removal failure\n' >&2
        exit 1
    fi
done
exec %q "$@"
`, path, realGit))
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+":"+os.Getenv("PATH"))
	result, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets})
	if err != nil || len(result.PartialFailures) != 1 || len(result.Removed) != 0 || len(result.Skipped) != 0 {
		t.Fatalf("result %+v: %v", result, err)
	}
	fail := result.PartialFailures[0]
	if fail.DirExists || !fail.AdminExists || !strings.Contains(fail.Error, "forced removal failure") {
		t.Fatalf("partial failure did not reflect the filesystem: %+v", fail)
	}
	if branch := f.git(f.repo, "branch", "--list", "partial"); !strings.Contains(branch, "partial") {
		t.Fatal("branch was deleted after a partial failure")
	}
}

func TestExecuteRequestValidationAndWire(t *testing.T) {
	f := newFixture(t)
	f.add("target", "target")
	p, err := BuildPlan(f.scan(f.opts()), PlanRequest{Stale: true}, false)
	if err != nil || len(p.Targets) != 1 {
		t.Fatalf("plan %+v: %v", p, err)
	}
	original := p.Targets[0]
	opts := f.opts()
	called := false
	opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
		called = true
		return nil, nil
	}
	for name, mutate := range map[string]func(*Target){
		"relative path":       func(t *Target) { t.Path = "relative" },
		"no common dir":       func(t *Target) { t.CommonDir = "" },
		"no admin ID":         func(t *Target) { t.AdminID = "" },
		"escaping admin ID":   func(t *Target) { t.AdminID = "../named" },
		"unknown":             func(t *Target) { t.State = StateUnknown },
		"in use":              func(t *Target) { t.State = StateInUse },
		"unknown state value": func(t *Target) { t.State = "forged" },
		"recent bulk":         func(t *Target) { t.State = StateRecent },
		"dirty bulk":          func(t *Target) { t.State, t.AllowForce = StateDirty, true },
		"unforced unpushed":   func(t *Target) { t.State, t.Explicit = StateUnpushed, true },
		"unforced locked":     func(t *Target) { t.State, t.Explicit = StateLocked, true },
		"forced stale":        func(t *Target) { t.Explicit, t.AllowForce = true, true },
		"forced prunable":     func(t *Target) { t.State, t.Explicit, t.AllowForce, t.Dev, t.Ino = StatePrunable, true, true, 0, 0 },
		"device only":         func(t *Target) { t.Ino = 0 },
		"inode only":          func(t *Target) { t.Dev = 0 },
		"missing stale":       func(t *Target) { t.Dev, t.Ino = 0, 0 },
		"existing prunable":   func(t *Target) { t.State = StatePrunable },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := original
			mutate(&invalid)
			if _, err := Execute(t.Context(), opts, ExecuteRequest{Targets: []Target{original, invalid}}); !errors.Is(err, ErrBadRequest) || called {
				t.Fatalf("invalid request reached inspection: %v, called=%v", err, called)
			}
		})
	}
	if _, err := Execute(t.Context(), opts, ExecuteRequest{}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("empty execute request: %v", err)
	}
	if _, err := BuildPlan(Report{}, PlanRequest{}, false); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("empty plan request: %v", err)
	}
	for _, entry := range []struct {
		value  any
		arrays []string
	}{
		{Report{}, []string{"repos", "items"}},
		{Plan{}, []string{"targets", "skipped"}},
		{Result{}, []string{"removed", "skipped", "partial_failures"}},
	} {
		data, err := json.Marshal(entry.value)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range entry.arrays {
			if !strings.Contains(string(data), `"`+key+`":[]`) {
				t.Fatalf("%s missing empty array %s", data, key)
			}
		}
	}
}

func TestGitExecutionSanitizesOverrides(t *testing.T) {
	f := newFixture(t)
	path := f.add("sanitized", "sanitized")
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_SUPER_PREFIX",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_EXTERNAL_DIFF", "GIT_SSH", "GIT_SSH_COMMAND"} {
		t.Setenv(key, "/nonexistent")
	}
	itemAt(t, f.scan(f.opts()), path, StateStale)
}

func TestScanScaleConcurrentAndCancelled(t *testing.T) {
	f := newFixture(t)
	const count = 20
	for i := range count {
		f.add(fmt.Sprintf("scale-%02d", i), fmt.Sprintf("scale/%02d", i))
	}
	opts := f.opts()
	for range 2 {
		if r := f.scan(opts); len(r.Items) != count || r.StaleCount != count {
			t.Fatalf("scale scan: %d items, %d stale", len(r.Items), r.StaleCount)
		}
	}
	var scans sync.WaitGroup
	for range 4 {
		scans.Go(func() {
			r, err := Scan(t.Context(), opts)
			if err != nil || len(r.Items) != count || !r.Complete {
				t.Errorf("concurrent scan: %d items, complete=%v, err=%v", len(r.Items), r.Complete, err)
			}
		})
	}
	scans.Wait()

	started := make(chan struct{})
	opts.DockerMounts = func(ctx context.Context) ([]DockerMount, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, err := Scan(ctx, opts)
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("scan never reached consumer inspection")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: %v", err)
	}

	opts.ScanBudget = 25 * time.Millisecond
	opts.DockerMounts = func(ctx context.Context) ([]DockerMount, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r, err := Scan(t.Context(), opts)
	if err != nil || r.Complete || r.IncompleteReason != "scan budget exceeded" {
		t.Fatalf("budget result: %+v, %v", r, err)
	}
}

func TestPtraceCapabilityException(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can open the unreadable process directory")
	}
	f := newFixture(t)
	path := f.add("capabilities", "capabilities")
	opts := f.opts()
	dir := filepath.Join(f.proc, "889")
	status := filepath.Join(dir, "status")
	f.write(status, fmt.Sprintf("Uid:\t%d\nCapPrm:\t0000008000000000\n", os.Getuid()))
	f.write(filepath.Join(dir, "maps"), "")
	if err := os.Symlink(f.root, filepath.Join(dir, "cwd")); err != nil {
		t.Fatal(err)
	}
	fd := filepath.Join(dir, "fd")
	if err := os.Mkdir(fd, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(fd, 0700) })
	itemAt(t, f.scan(opts), path, StateStale)
	f.write(filepath.Join(f.proc, "self", "status"), fmt.Sprintf("Uid:\t%d\nCapPrm:\t0000008000000000\n", os.Getuid()))
	if _, err := Scan(t.Context(), opts); err == nil {
		t.Fatal("a process with no extra capabilities was exempted")
	}
}

func TestProtectedDefaultBranchAndOtherCheckout(t *testing.T) {
	f := newFixture(t)
	path := f.add("deletable", "release/current")
	head := f.git(path, "rev-parse", "HEAD")
	f.git(f.repo, "update-ref", "refs/remotes/origin/release/current", head)
	f.git(f.repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/release/current")
	opts := f.opts()
	req := PlanRequest{Paths: []string{path}}
	checkProtected := func() {
		t.Helper()
		p, err := BuildPlan(f.scan(opts), req, true)
		if err != nil || len(p.Targets) != 1 || p.Targets[0].DeleteBranch {
			t.Fatalf("protected branch could be deleted: %+v, %v", p, err)
		}
	}
	checkProtected()
	f.git(f.repo, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	f.git(f.repo, "switch", "--ignore-other-worktrees", "release/current")
	checkProtected()
}

func TestMountInfoFailurePreventsExecution(t *testing.T) {
	f := newFixture(t)
	path := f.add("mountinfo", "mountinfo")
	opts := f.opts()
	p, err := BuildPlan(f.scan(opts), PlanRequest{Stale: true}, false)
	if err != nil || len(p.Targets) != 1 {
		t.Fatalf("plan %+v: %v", p, err)
	}
	if err := os.MkdirAll(filepath.Join(f.proc, "self", "mountinfo"), 0700); err != nil {
		t.Fatal(err)
	}
	if res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets}); err == nil || len(res.Removed) != 0 || !mightExist(path) {
		t.Fatalf("cleanup passed without mount evidence: %+v, %v", res, err)
	}
}

func TestGitProcessBounds(t *testing.T) {
	f := newFixture(t)
	wrapper := filepath.Join(f.root, "bin", "git")
	f.write(wrapper, `#!/bin/sh
for arg in "$@"; do
    case "$arg" in
      stdout) head -c 9000000 /dev/zero ;;
      stderr) head -c 9000000 /dev/zero >&2 ;;
      timeout) sleep 60 ;;
    esac
done
`)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+":"+os.Getenv("PATH"))
	for _, output := range []string{"stdout", "stderr"} {
		if _, err := runGit(t.Context(), queryTimeout, "", output); !errors.Is(err, errGitOutput) {
			t.Fatalf("uncapped %s: %v", output, err)
		}
	}
	started := time.Now()
	if _, err := runGit(t.Context(), 50*time.Millisecond, "", "timeout"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("Git child outlived its deadline by %v", elapsed)
	}
}

func TestExecuteRefreshesActiveConsumersPerTarget(t *testing.T) {
	t.Run("becomes active mid-batch", func(t *testing.T) {
		f := newFixture(t)
		first := f.add("first", "feature/first")
		second := f.add("second", "feature/second")
		opts := f.opts()
		var calls int
		opts.ActivePathsFunc = func(context.Context) ([]string, error) {
			calls++
			// Call 1: BuildPlan scan. Call 2: verify first target. Call 3+: second target is now active.
			if calls >= 3 {
				return []string{second}, nil
			}
			return nil, nil
		}
		plan, err := BuildPlan(f.scan(opts), PlanRequest{Paths: []string{first, second}}, false)
		if err != nil || len(plan.Targets) != 2 {
			t.Fatalf("plan %+v: %v", plan, err)
		}
		res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		if len(res.Removed) != 1 || res.Removed[0].Path != first {
			t.Fatalf("expected only first target removed, got %+v", res)
		}
		if len(res.Skipped) != 1 || res.Skipped[0].Path != second || res.Skipped[0].State != StateInUse {
			t.Fatalf("expected second target skipped as in_use, got %+v", res)
		}
		if !mightExist(second) {
			t.Fatal("active second worktree was removed")
		}
	})

	t.Run("query error fails closed", func(t *testing.T) {
		f := newFixture(t)
		first := f.add("first", "feature/first")
		second := f.add("second", "feature/second")
		opts := f.opts()
		var calls int
		opts.ActivePathsFunc = func(context.Context) ([]string, error) {
			calls++
			if calls >= 3 {
				return nil, errors.New("store unavailable")
			}
			return nil, nil
		}
		plan, err := BuildPlan(f.scan(opts), PlanRequest{Paths: []string{first, second}}, false)
		if err != nil || len(plan.Targets) != 2 {
			t.Fatalf("plan %+v: %v", plan, err)
		}
		res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		if len(res.Removed) != 1 || res.Removed[0].Path != first {
			t.Fatalf("expected only first target removed, got %+v", res)
		}
		if len(res.Skipped) != 1 || res.Skipped[0].Path != second || !strings.Contains(res.Skipped[0].Reason, "store unavailable") {
			t.Fatalf("expected second target skipped on query error, got %+v", res)
		}
		if !mightExist(second) {
			t.Fatal("second worktree was removed after active query error")
		}
	})
}

func TestStrictProcRejectsInvalidDockerBindSource(t *testing.T) {
	f := newFixture(t)
	_ = f.add("wt", "feature/docker")
	for _, src := range []string{"", "relative/path"} {
		t.Run(fmt.Sprintf("source=%q", src), func(t *testing.T) {
			opts := f.opts()
			opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
				return []DockerMount{{Container: "c1", Source: src}}, nil
			}
			if _, err := Scan(t.Context(), opts); err == nil {
				t.Fatalf("expected strict scan to fail on bind source %q", src)
			}
		})
	}
}

func TestSymbolicIntegrationRefCannotSelfAuthorize(t *testing.T) {
	f := newFixture(t)
	feat := f.add("feat", "feat")
	f.write(filepath.Join(feat, "work"), "unique\n")
	f.git(feat, "add", "work")
	f.git(feat, "commit", "-m", "unique commit")
	// Point main symbolically at feat; feat must not authorize itself as merged.
	f.git(f.repo, "symbolic-ref", "refs/heads/main", "refs/heads/feat")

	opts := f.opts()
	r := f.scan(opts)
	item := itemAt(t, r, feat, StateUnpushed)
	if item.Merged {
		t.Fatalf("branch authorized itself via symbolic main ref: %+v", item)
	}

	// Even when pushed to a remote and forced, delete_branch must stay off and
	// deleteMergedBranch must refuse to delete a branch aliased by main.
	head := f.git(feat, "rev-parse", "HEAD")
	f.git(f.repo, "update-ref", "refs/remotes/origin/feat", head)
	r = f.scan(opts)
	item = itemAt(t, r, feat, StateStale)
	if item.Merged {
		t.Fatalf("pushed branch still authorized itself via symbolic main ref: %+v", item)
	}
	plan, err := BuildPlan(r, PlanRequest{Paths: []string{feat}}, true)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	if plan.Targets[0].DeleteBranch {
		t.Fatalf("symbolic-main target was authorized for branch deletion: %+v", plan.Targets[0])
	}
	// Direct RPC attempting DeleteBranch=true must also be refused by deleteMergedBranch.
	plan.Targets[0].DeleteBranch = true
	res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil || len(res.Removed) != 1 || res.Removed[0].BranchDeleted {
		t.Fatalf("expected branch preserved when aliased by symbolic main: %+v, %v", res, err)
	}
	if got := f.git(f.repo, "rev-parse", "--verify", "refs/heads/feat"); got != head {
		t.Fatalf("branch feat was deleted or altered: %q", got)
	}
}

func TestSeedPathsFuncHonorsScanBudget(t *testing.T) {
	f := newFixture(t)
	opts := ScanOptions{
		Home:       f.root,
		ProcRoot:   f.proc,
		ScanBudget: 50 * time.Millisecond,
		SeedPathsFunc: func(ctx context.Context) ([]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	r, err := Scan(t.Context(), opts)
	if err != nil || r.Complete || r.IncompleteReason != "scan budget exceeded" {
		t.Fatalf("expected budget timeout from SeedPathsFunc, got %+v, %v", r, err)
	}
}

func TestSymlinkDotDotSelectsTrueTarget(t *testing.T) {
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	other := filepath.Join(root, "other")
	proc := filepath.Join(root, "proc")
	for _, dir := range []string{projects, other, proc} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	initRepo := func(dir string) {
		f := fixture{t: t}
		f.git(filepath.Dir(dir), "init", "-b", "main", dir)
		f.git(dir, "config", "user.name", "Worktree Test")
		f.git(dir, "config", "user.email", "test@example.invalid")
		f.write(filepath.Join(dir, "tracked"), "initial\n")
		f.git(dir, "add", "tracked")
		f.git(dir, "commit", "-m", "initial")
	}
	projRepo := filepath.Join(projects, "repo")
	otherRepo := filepath.Join(other, "repo")
	initRepo(projRepo)
	initRepo(otherRepo)

	f := fixture{t: t}
	projWT := filepath.Join(projects, "wt")
	otherWT := filepath.Join(other, "wt")
	f.git(projRepo, "worktree", "add", "-b", "proj-wt", projWT)
	f.git(otherRepo, "worktree", "add", "-b", "other-wt", otherWT)
	// Make projWT dirty so accidental force removal would be catastrophic,
	// while otherWT is stale.
	f.write(filepath.Join(projWT, "tracked"), "precious\n")

	link := filepath.Join(projects, "link")
	if err := os.Symlink(otherRepo, link); err != nil {
		t.Fatal(err)
	}

	opts := ScanOptions{
		Home:       projects,
		ProcRoot:   proc,
		ScanRoots:  []string{projects, other},
		StrictProc: true,
		Now:        func() time.Time { return time.Now().Add(14 * 24 * time.Hour) },
	}

	// 1. Ambiguous missing/../wt must be rejected rather than selecting projects/wt.
	missingDotDot := projects + "/missing/../wt"
	opts.ExplicitPaths = []string{missingDotDot}
	r, err := Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	p, err := BuildPlan(r, PlanRequest{Paths: []string{missingDotDot}, Force: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Targets) != 0 || len(p.Skipped) != 1 || p.Skipped[0].State != StateUnknown {
		t.Fatalf("missing/.. was not rejected safely: %+v", p)
	}

	// 2. --repo via symlink/.. must resolve to other/repo, not projects/repo.
	repoViaLink := link + "/../repo"
	repoOpts := opts
	repoOpts.ExplicitPaths = nil
	repoOpts.RepoFilter = repoViaLink
	rr, err := Scan(t.Context(), repoOpts)
	if err != nil || !rr.Complete || len(rr.Repos) != 1 || rr.Repos[0] != otherRepo || len(rr.Items) != 1 || rr.Items[0].Path != otherWT {
		t.Fatalf("--repo via symlink/.. resolved wrong repo: %+v, %v", rr, err)
	}

	// 3. Explicit path via ~/link/../wt must plan and remove ONLY other/wt, leaving projects/wt intact.
	tildeViaLink := "~/link/../wt"
	opts.ExplicitPaths = []string{tildeViaLink}
	r, err = Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	p, err = BuildPlan(r, PlanRequest{Paths: []string{tildeViaLink}, Force: true}, false)
	if err != nil || len(p.Targets) != 1 || p.Targets[0].Path != otherWT {
		t.Fatalf("symlink/.. selected wrong target: %+v, %v", p, err)
	}
	res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: p.Targets})
	if err != nil || len(res.Removed) != 1 || res.Removed[0].Path != otherWT {
		t.Fatalf("execute symlink/..: %+v, %v", res, err)
	}
	if mightExist(otherWT) || !mightExist(projWT) {
		t.Fatalf("wrong worktree removed: otherExists=%v projExists=%v", mightExist(otherWT), mightExist(projWT))
	}
}

func TestStrictConsumerCanonicalizationErrors(t *testing.T) {
	f := newFixture(t)
	wt := f.add("wt", "feature/strict-canon")

	// Symlink loop (ELOOP).
	loopA := filepath.Join(f.root, "loop-a")
	loopB := filepath.Join(f.root, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	// Inaccessible directory (EACCES), skipped when running as root.
	lockedDir := filepath.Join(f.root, "locked-dir")
	if err := os.Mkdir(lockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	lockedChild := filepath.Join(lockedDir, "child")
	if err := os.Mkdir(lockedChild, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0700) })

	// Plan once cleanly for execution checks.
	baseOpts := f.opts()
	plan, err := BuildPlan(f.scan(baseOpts), PlanRequest{Paths: []string{wt}}, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("clean plan: %+v, %v", plan, err)
	}

	// Genuinely missing trailing component must still succeed.
	missingOpts := baseOpts
	missingOpts.ActivePaths = []string{filepath.Join(f.root, "nonexistent", "sub")}
	missingOpts.DockerMounts = func(context.Context) ([]DockerMount, error) {
		return []DockerMount{{Container: "c", Source: filepath.Join(f.root, "gone", "dir")}}, nil
	}
	itemAt(t, f.scan(missingOpts), wt, StateStale)

	cases := []struct {
		name string
		path string
		root bool
	}{
		{"eloop", loopA, false},
		{"inaccessible", lockedChild, true},
	}
	for _, tc := range cases {
		if tc.root && os.Getuid() == 0 {
			continue
		}
		for _, kind := range []string{"docker", "active"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				opts := baseOpts
				if kind == "docker" {
					opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
						return []DockerMount{{Container: "c", Source: tc.path}}, nil
					}
				} else {
					opts.ActivePaths = []string{tc.path}
				}
				if _, err := Scan(t.Context(), opts); err == nil {
					t.Fatalf("expected strict Scan to fail on %s %s path", tc.name, kind)
				}
				res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
				if err != nil {
					t.Fatalf("execute returned unexpected top-level error: %v", err)
				}
				if len(res.Removed) != 0 || len(res.Skipped) != 1 || !mightExist(wt) {
					t.Fatalf("expected Execute to fail closed and preserve worktree: %+v", res)
				}
			})
		}
	}
}

func TestExecuteSingleTargetActiveDuringVerification(t *testing.T) {
	f := newFixture(t)
	wt := f.add("wt", "feature/mid-verify")
	baseOpts := f.opts()
	plan, err := BuildPlan(f.scan(baseOpts), PlanRequest{Paths: []string{wt}}, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("plan %+v: %v", plan, err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.root, "status-ran")
	wrapper := filepath.Join(f.root, "bin", "git")
	f.write(wrapper, fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "status" ]; then
    : > %q
    break
  fi
done
exec %q "$@"
`, marker, realGit))
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+":"+os.Getenv("PATH"))

	execOpts := baseOpts
	execOpts.ActivePathsFunc = func(context.Context) ([]string, error) {
		if _, err := os.Stat(marker); err == nil {
			return []string{wt}, nil
		}
		return nil, nil
	}
	res, err := Execute(t.Context(), execOpts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(res.Removed) != 0 || len(res.Skipped) != 1 || res.Skipped[0].State != StateInUse || !mightExist(wt) {
		t.Fatalf("expected single target activated during git status to be skipped as in_use, got %+v", res)
	}
}

func TestInaccessibleParentTraversalFailsClosed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses mode-000 directory traversal checks")
	}
	f := newFixture(t)
	wt := f.add("wt", "feature/denied-dotdot")
	denied := filepath.Join(f.root, "denied")
	if err := os.Mkdir(denied, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(denied, 0700) })

	traversal := denied + "/../wt"
	baseOpts := f.opts()
	r := f.scan(baseOpts)
	p, err := BuildPlan(r, PlanRequest{Paths: []string{traversal}, Force: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Targets) != 0 || len(p.Skipped) != 1 || p.Skipped[0].State != StateUnknown {
		t.Fatalf("explicit denied/.. was not rejected: %+v", p)
	}

	cleanPlan, err := BuildPlan(r, PlanRequest{Paths: []string{wt}}, false)
	if err != nil || len(cleanPlan.Targets) != 1 {
		t.Fatalf("clean plan: %+v, %v", cleanPlan, err)
	}
	for _, kind := range []string{"docker", "active"} {
		t.Run(kind, func(t *testing.T) {
			opts := baseOpts
			if kind == "docker" {
				opts.DockerMounts = func(context.Context) ([]DockerMount, error) {
					return []DockerMount{{Container: "c", Source: traversal}}, nil
				}
			} else {
				opts.ActivePaths = []string{traversal}
			}
			if _, err := Scan(t.Context(), opts); err == nil {
				t.Fatalf("strict Scan accepted inaccessible %s traversal %q", kind, traversal)
			}
			res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: cleanPlan.Targets})
			if err != nil {
				t.Fatalf("execute error: %v", err)
			}
			if len(res.Removed) != 0 || len(res.Skipped) != 1 || !mightExist(wt) {
				t.Fatalf("Execute did not fail closed on inaccessible %s traversal: %+v", kind, res)
			}
		})
	}
}

func TestScanTimeoutBeforeConsumersBlocksExplicitPlan(t *testing.T) {
	f := newFixture(t)
	wt := f.add("wt", "feature/timeout-consumers")
	opts := f.opts()
	opts.ScanBudget = 200 * time.Millisecond
	opts.DockerMounts = func(ctx context.Context) ([]DockerMount, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r, err := Scan(t.Context(), opts)
	if err != nil || r.Complete || r.IncompleteReason != "scan budget exceeded" {
		t.Fatalf("expected budget timeout report, got %+v, %v", r, err)
	}
	item := itemAt(t, r, wt, StateUnknown)
	if item.Detail != "consumer inspection incomplete" {
		t.Fatalf("unexpected item detail on incomplete consumer scan: %+v", item)
	}
	p, err := BuildPlan(r, PlanRequest{Paths: []string{wt}, Force: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Targets) != 0 || len(p.Skipped) != 1 || p.Skipped[0].State != StateUnknown {
		t.Fatalf("timed-out scan authorized explicit target without consumer check: %+v", p)
	}
}

func TestInventoryTimeoutPreservesScannedStates(t *testing.T) {
	f1 := newFixture(t)
	wt1 := f1.add("wt1", "feature/fast")
	f2 := newFixture(t)
	wt2 := f2.add("wt2", "feature/slow")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f1.root, "bin", "git")
	// Make the second repo's worktree status stall past the scan budget while
	// the first repo finishes cleanly.
	f1.write(wrapper, fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = %q ]; then
    sleep 5
    break
  fi
done
exec %q "$@"
`, wt2, realGit))
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(wrapper)+":"+os.Getenv("PATH"))

	opts := ScanOptions{
		Home:       f1.root,
		ProcRoot:   f1.proc,
		SeedPaths:  []string{f1.repo, f2.repo},
		StrictProc: false,
		ScanBudget: 350 * time.Millisecond,
		Now:        func() time.Time { return time.Now().Add(14 * 24 * time.Hour) },
	}
	r, err := Scan(t.Context(), opts)
	if err != nil || r.Complete || r.IncompleteReason != "scan budget exceeded" {
		t.Fatalf("expected incomplete budget report, got %+v, %v", r, err)
	}
	itemAt(t, r, wt1, StateStale)
	if r.StaleCount != 1 {
		t.Fatalf("expected stale count 1 for scanned item, got %+v", r)
	}
}

func TestExecuteRemovesReadOnlyOwnedDirectoriesWithoutTouchingSymlinkTargets(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses 0500 directory write restrictions")
	}
	f := newFixture(t)
	f.write(filepath.Join(f.repo, ".gitignore"), "artifacts/\noutside-link\n")
	f.git(f.repo, "add", ".gitignore")
	f.git(f.repo, "commit", "-m", "ignore artifacts")

	wt := f.add("ro-wt", "feature/ro-dirs")
	outer := filepath.Join(wt, "artifacts", "bundle")
	inner := filepath.Join(outer, "inputs")
	file := filepath.Join(inner, "data.txt")
	f.write(file, "readonly\n")
	if err := os.Chmod(file, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(inner, 0o511); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outer, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(outer, 0o700)
		_ = os.Chmod(inner, 0o700)
	})

	// A symlink inside the worktree pointing to an external 0500 directory must
	// never be followed or have its target permissions altered.
	outside := filepath.Join(f.root, "outside-ro")
	if err := os.Mkdir(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	if err := os.Symlink(outside, filepath.Join(wt, "outside-link")); err != nil {
		t.Fatal(err)
	}

	opts := f.opts()
	r := f.scan(opts)
	itemAt(t, r, wt, StateStale)
	plan, err := BuildPlan(r, PlanRequest{Stale: true}, false)
	if err != nil || len(plan.Targets) != 1 {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	res, err := Execute(t.Context(), opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(res.Removed) != 1 || len(res.PartialFailures) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("expected clean removal of read-only owned dirs, got %+v", res)
	}
	if !res.Sized || res.FreedBytes == 0 || !res.Removed[0].Sized || res.Removed[0].Bytes != res.FreedBytes {
		t.Fatalf("expected freed bytes reported for removed worktree, got %+v", res)
	}
	if mightExist(wt) {
		t.Fatal("worktree directory still exists after removal")
	}
	info, err := os.Lstat(outside)
	if err != nil {
		t.Fatalf("external symlink target was affected: %v", err)
	}
	if info.Mode().Perm() != 0o500 {
		t.Fatalf("external symlink target permissions changed to %#o, want 0500", info.Mode().Perm())
	}
}
