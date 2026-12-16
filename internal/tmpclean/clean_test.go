package tmpclean

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

func testScanOpts(t *testing.T, root string, now time.Time) tmpscan.Options {
	t.Helper()
	return tmpscan.Options{
		Root:        root,
		ProcRoot:    t.TempDir(),
		UID:         os.Getuid(),
		OrphanAfter: 24 * time.Hour,
		Now:         func() time.Time { return now },
	}
}

func makeOld(t *testing.T, path string, age time.Duration, now time.Time) {
	t.Helper()
	ts := now.Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func TestBuildPlanValidation(t *testing.T) {
	ctx := context.Background()
	report := tmpscan.Report{Root: "/tmp", Items: []tmpscan.Item{}}

	if _, err := BuildPlan(ctx, report, PlanRequest{}); err == nil {
		t.Fatal("expected error for empty selection")
	}
	if _, err := BuildPlan(ctx, report, PlanRequest{Paths: []string{"relative/path"}}); err == nil {
		t.Fatal("expected error for relative path")
	}
	if _, err := BuildPlan(ctx, report, PlanRequest{Paths: []string{"/etc/passwd"}}); err == nil {
		t.Fatal("expected error for path outside root")
	}
	if _, err := BuildPlan(ctx, report, PlanRequest{Paths: []string{"/tmp"}}); err == nil {
		t.Fatal("expected error for scan root itself")
	}
}

func TestBuildPlanSelectionAndStates(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	report := tmpscan.Report{
		At:   now,
		Root: "/tmp",
		Items: []tmpscan.Item{
			{Path: "/tmp/orphan1", Dev: 1, Ino: 10, Bytes: 500, Inodes: 2, State: "orphan", Kind: "other"},
			{Path: "/tmp/cand1", Dev: 1, Ino: 11, Bytes: 400, Inodes: 2, State: "candidate", Kind: "claude_scratchpad"},
			{Path: "/tmp/recent1", Dev: 1, Ino: 12, Bytes: 300, Inodes: 1, State: "recent", Kind: "other"},
			{Path: "/tmp/inuse1", Dev: 1, Ino: 13, Bytes: 200, Inodes: 1, State: "in_use", PIDs: []int{42}},
			{Path: "/tmp/live1", Dev: 1, Ino: 14, Bytes: 150, Inodes: 1, State: "live", Kind: "claude_scratchpad"},
			{Path: "/tmp/aq-1000-aq", Dev: 1, Ino: 15, Bytes: 100, Inodes: 1, State: "aq_task", Owner: tmpscan.Owner{Kind: "aq_task"}},
		},
	}

	// --orphans selects only orphan items.
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0].Path != "/tmp/orphan1" || plan.Targets[0].Explicit {
		t.Fatalf("unexpected --orphans targets: %+v", plan.Targets)
	}
	if len(plan.Skipped) != 0 || plan.TotalBytes != 500 || plan.TotalInodes != 2 {
		t.Fatalf("unexpected --orphans totals/skipped: %+v", plan)
	}

	// Explicit paths allow orphan/candidate/recent and skip aq_task/in_use/live/missing.
	plan, err = BuildPlan(ctx, report, PlanRequest{
		Orphans: true,
		Paths: []string{
			"/tmp/orphan1/", // trailing slash + overlap with --orphans
			"/tmp/cand1",
			"/tmp/recent1",
			"/tmp/inuse1",
			"/tmp/live1",
			"/tmp/aq-1000-aq",
			"/tmp/missing",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 3 {
		t.Fatalf("want 3 targets, got %+v", plan.Targets)
	}
	if !plan.Targets[0].Explicit || plan.Targets[0].Path != "/tmp/orphan1" {
		t.Fatalf("overlapped target should be marked explicit: %+v", plan.Targets[0])
	}
	if len(plan.Skipped) != 4 {
		t.Fatalf("want 4 skipped, got %+v", plan.Skipped)
	}
	wantReasons := map[string]string{
		"/tmp/inuse1":     "pid 42",
		"/tmp/live1":      "live Claude",
		"/tmp/aq-1000-aq": "aq task",
		"/tmp/missing":    "not found",
	}
	for _, s := range plan.Skipped {
		want, ok := wantReasons[s.Path]
		if !ok || !strings.Contains(s.Reason, want) {
			t.Fatalf("unexpected skipped entry: %+v", s)
		}
	}
}

func TestExecuteFilesSymlinksReadOnlyAndScratchpads(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outside := t.TempDir()
	keepFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Regular file
	regFile := filepath.Join(root, "old.log")
	if err := os.WriteFile(regFile, []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Symlink to outside directory — must unlink symlink without touching target.
	symPath := filepath.Join(root, "link-out")
	if err := os.Symlink(outside, symPath); err != nil {
		t.Fatal(err)
	}

	// Directory with read-only nested dir and read-only root dir.
	roDir := filepath.Join(root, "readonly-tree")
	roSub := filepath.Join(roDir, "sub")
	if err := os.MkdirAll(roSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roSub, "data"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roSub, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0o700)
		_ = os.Chmod(roSub, 0o700)
	})

	// Claude scratchpad in a dead project (empty project dir should also be removed).
	claudeProj := filepath.Join(root, fmt.Sprintf("claude-%d", os.Getuid()), "-dead-proj")
	scratch := filepath.Join(claudeProj, "sess-1")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "note"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Advance scan clock past 24h so everything created just now is classified as orphan.
	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)

	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 4 {
		t.Fatalf("want 4 orphan targets, got %+v (skipped: %+v)", plan.Targets, plan.Skipped)
	}

	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 4 || len(res.Skipped) != 0 {
		t.Fatalf("want 4 removed and 0 skipped, got removed=%+v skipped=%+v", res.Removed, res.Skipped)
	}
	for _, p := range []string{regFile, symPath, roDir, scratch, claudeProj} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err=%v", p, err)
		}
	}
	if data, err := os.ReadFile(keepFile); err != nil || string(data) != "precious" {
		t.Fatalf("symlink target outside root was affected: err=%v data=%q", err, data)
	}
}

func TestExecuteSkipsReplacedAndModifiedItems(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	replaced := filepath.Join(root, "replaced")
	modified := filepath.Join(root, "modified")
	keep := filepath.Join(root, "ok")
	for _, d := range []string{replaced, modified, keep} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 3 {
		t.Fatalf("want 3 targets, got %d", len(plan.Targets))
	}

	// Replace `replaced` with a new directory (different inode).
	if err := os.RemoveAll(replaced); err != nil {
		t.Fatal(err)
	}
	// Create a throwaway dir first so the filesystem doesn't immediately reuse the freed inode.
	decoy := filepath.Join(root, "decoy")
	if err := os.MkdirAll(decoy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(replaced, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write a new file into `modified` so its LastWrite advances.
	time.Sleep(15 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(modified, "fresh"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Path != keep {
		t.Fatalf("want only %s removed, got %+v", keep, res.Removed)
	}
	if len(res.Skipped) != 2 {
		t.Fatalf("want 2 skipped, got %+v", res.Skipped)
	}
	byPath := map[string]string{}
	for _, s := range res.Skipped {
		byPath[s.Path] = s.Reason
	}
	if !strings.Contains(byPath[replaced], "replaced") && !strings.Contains(byPath[replaced], "modified") {
		t.Fatalf("unexpected reason for replaced: %q", byPath[replaced])
	}
	if !strings.Contains(byPath[modified], "modified") {
		t.Fatalf("unexpected reason for modified: %q", byPath[modified])
	}
	if _, err := os.Stat(replaced); err != nil {
		t.Fatalf("replaced dir should still exist: %v", err)
	}
	if _, err := os.Stat(modified); err != nil {
		t.Fatalf("modified dir should still exist: %v", err)
	}
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func initOriginAndClone(t *testing.T, bareDir, cloneDir string) {
	t.Helper()
	if err := os.MkdirAll(bareDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, bareDir, "init", "--bare", "-b", "main")
	if err := os.MkdirAll(cloneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, cloneDir, "init", "-b", "main")
	runGitTest(t, cloneDir, "remote", "add", "origin", bareDir)
	if err := os.WriteFile(filepath.Join(cloneDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, ".gitignore"), []byte("*.ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, cloneDir, "add", ".")
	runGitTest(t, cloneDir, "commit", "-m", "initial")
	runGitTest(t, cloneDir, "push", "-u", "origin", "main")
}

func TestGitChecksAndWorktreeRemoval(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root := t.TempDir()
	outside := t.TempDir()

	bareDir := filepath.Join(outside, "origin.git")
	mainRepo := filepath.Join(outside, "main-repo")
	initOriginAndClone(t, bareDir, mainRepo)

	// 1. Clean standalone repo (with an ignored file, which must be allowed).
	cleanRepo := filepath.Join(root, "clean-repo")
	runGitTest(t, outside, "clone", bareDir, cleanRepo)
	if err := os.WriteFile(filepath.Join(cleanRepo, "temp.ignored"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Dirty standalone repo (untracked non-ignored file).
	dirtyRepo := filepath.Join(root, "dirty-repo")
	runGitTest(t, outside, "clone", bareDir, dirtyRepo)
	if err := os.WriteFile(filepath.Join(dirtyRepo, "untracked.txt"), []byte("wip"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Standalone repo with unpublished commit on a secondary local branch.
	unpushedRepo := filepath.Join(root, "unpushed-repo")
	runGitTest(t, outside, "clone", bareDir, unpushedRepo)
	runGitTest(t, unpushedRepo, "checkout", "-b", "local-only")
	if err := os.WriteFile(filepath.Join(unpushedRepo, "wip.txt"), []byte("wip"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, unpushedRepo, "add", ".")
	runGitTest(t, unpushedRepo, "commit", "-m", "local commit")
	runGitTest(t, unpushedRepo, "checkout", "main") // HEAD is pushed, but local-only branch is not!

	// 4. Standalone repo with no remote.
	noRemote := filepath.Join(root, "no-remote")
	if err := os.MkdirAll(noRemote, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, noRemote, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(noRemote, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, noRemote, "add", ".")
	runGitTest(t, noRemote, "commit", "-m", "init")

	// 5. Clean linked worktree at root.
	cleanWT := filepath.Join(root, "clean-wt")
	runGitTest(t, mainRepo, "worktree", "add", "--detach", cleanWT, "origin/main")

	// 6. Nested dirty linked worktree inside a plain parent directory.
	nestedParent := filepath.Join(root, "nested-parent")
	nestedWT := filepath.Join(nestedParent, "sub", "wt")
	if err := os.MkdirAll(filepath.Dir(nestedWT), 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, mainRepo, "worktree", "add", "--detach", nestedWT, "origin/main")
	if err := os.WriteFile(filepath.Join(nestedWT, "dirty.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 7. Nested clean linked worktree inside a plain parent directory.
	nestedCleanParent := filepath.Join(root, "nested-clean-parent")
	nestedCleanWT := filepath.Join(nestedCleanParent, "wt")
	if err := os.MkdirAll(nestedCleanParent, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, mainRepo, "worktree", "add", "--detach", nestedCleanWT, "origin/main")

	// 8. Dangling linked worktree (.git points to missing path).
	dangling := filepath.Join(root, "dangling-wt")
	if err := os.MkdirAll(dangling, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dangling, ".git"), []byte("gitdir: /nonexistent/worktrees/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	// First pass: default git safety enabled (ForceGit: false).
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	gotTargets := map[string]bool{}
	for _, tg := range plan.Targets {
		gotTargets[tg.Path] = true
	}
	if len(plan.Targets) != 3 || !gotTargets[cleanRepo] || !gotTargets[cleanWT] || !gotTargets[nestedCleanParent] {
		t.Fatalf("want cleanRepo, cleanWT, nestedCleanParent as targets, got targets=%+v skipped=%+v", plan.Targets, plan.Skipped)
	}
	if len(plan.Skipped) != 5 {
		t.Fatalf("want 5 skipped git items, got %+v", plan.Skipped)
	}

	// Execute safe targets: cleanWT should be removed via git worktree remove, nestedCleanWT pruned.
	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 3 || len(res.Skipped) != 0 {
		t.Fatalf("want 3 removed, got removed=%+v skipped=%+v", res.Removed, res.Skipped)
	}
	wtList := runGitTest(t, mainRepo, "worktree", "list", "--porcelain")
	if strings.Contains(wtList, cleanWT) || strings.Contains(wtList, nestedCleanWT) {
		t.Fatalf("expected removed worktrees to be deregistered/pruned, got:\n%s", wtList)
	}
	if !strings.Contains(wtList, nestedWT) {
		t.Fatalf("expected dirty nested worktree to remain registered, got:\n%s", wtList)
	}

	// Second pass: ForceGit: true cleans the remaining 5 git items and prunes nestedWT.
	report2, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan2, err := BuildPlan(ctx, report2, PlanRequest{Orphans: true, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan2.Targets) != 5 || len(plan2.Skipped) != 0 {
		t.Fatalf("want 5 targets with ForceGit, got targets=%+v skipped=%+v", plan2.Targets, plan2.Skipped)
	}
	res2, err := Execute(ctx, opts, ExecuteRequest{Targets: plan2.Targets, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Removed) != 5 || len(res2.Skipped) != 0 {
		t.Fatalf("want 5 removed with ForceGit, got removed=%+v skipped=%+v", res2.Removed, res2.Skipped)
	}
	wtList2 := runGitTest(t, mainRepo, "worktree", "list", "--porcelain")
	if strings.Contains(wtList2, nestedWT) {
		t.Fatalf("expected forced nested worktree to be pruned, got:\n%s", wtList2)
	}
}

func TestExecuteSkipsRevivedClaudeProjectUnlessExplicit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	procRoot := t.TempDir()

	projDir := "/tmp/fake-live-proj"
	encodedProj := tmpscan.ClaudeProject(projDir)
	claudeProj := filepath.Join(root, fmt.Sprintf("claude-%d", os.Getuid()), encodedProj)
	s1 := filepath.Join(claudeProj, "sess-orphan")
	s2 := filepath.Join(claudeProj, "sess-explicit")
	for _, d := range []string{s1, s2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	future := time.Now().Add(48 * time.Hour)
	opts := tmpscan.Options{
		Root:        root,
		ProcRoot:    procRoot,
		UID:         os.Getuid(),
		OrphanAfter: 24 * time.Hour,
		Now:         func() time.Time { return future },
	}
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true, Paths: []string{s2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 2 {
		t.Fatalf("want 2 targets, got %+v", plan.Targets)
	}

	// Simulate a same-UID process starting in projDir between Plan and Execute:
	// both scratchpads become "candidate" instead of "orphan".
	procDir := filepath.Join(procRoot, "12345")
	if err := os.MkdirAll(procDir, 0o700); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\nPPid:\t1\n", os.Getuid(), os.Getuid(), os.Getuid(), os.Getuid())
	if err := os.WriteFile(filepath.Join(procDir, "status"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(projDir, filepath.Join(procDir, "cwd")); err != nil {
		t.Fatal(err)
	}

	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Path != s2 {
		t.Fatalf("want only explicit %s removed, got %+v", s2, res.Removed)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Path != s1 || !strings.Contains(res.Skipped[0].Reason, "no longer orphan") {
		t.Fatalf("want non-explicit %s skipped as no longer orphan, got %+v", s1, res.Skipped)
	}
}

func TestGitStashBlocksUnlessForced(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root := t.TempDir()
	outside := t.TempDir()

	bareDir := filepath.Join(outside, "origin.git")
	mainRepo := filepath.Join(outside, "main-repo")
	initOriginAndClone(t, bareDir, mainRepo)

	stashed := filepath.Join(root, "stashed-repo")
	runGitTest(t, outside, "clone", bareDir, stashed)
	if err := os.WriteFile(filepath.Join(stashed, "README.md"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, stashed, "stash", "push", "-m", "wip")

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 0 || len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0].Reason, "stashed") {
		t.Fatalf("expected stash to block removal, got targets=%+v skipped=%+v", plan.Targets, plan.Skipped)
	}
}

func TestExecuteProtectsOrdinaryProcessOutsideTmp(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	heldDir := filepath.Join(root, "held-by-ordinary-proc")
	heldFile := filepath.Join(heldDir, "lock.db")
	if err := os.MkdirAll(heldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(heldFile, []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)

	// Fake an ordinary same-UID process working outside /tmp that holds an open fd to heldFile.
	procDir := filepath.Join(opts.ProcRoot, "4242")
	if err := os.MkdirAll(filepath.Join(procDir, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	if err := os.WriteFile(filepath.Join(procDir, "status"),
		[]byte(fmt.Sprintf("PPid:\t1\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "comm"), []byte("python3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/var/empty", filepath.Join(procDir, "cwd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(heldFile, filepath.Join(procDir, "fd", "7")); err != nil {
		t.Fatal(err)
	}

	// Simulate a periodic scan (AllProcesses=false) that classified heldDir as orphan.
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 {
		t.Fatalf("expected periodic scan plan to contain heldDir before Execute re-check, got %+v", plan)
	}

	// Execute enables AllProcesses=true and must refuse to delete heldDir.
	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "4242") {
		t.Fatalf("expected heldDir skipped due to pid 4242, got removed=%+v skipped=%+v", res.Removed, res.Skipped)
	}
	if _, err := os.Lstat(heldFile); err != nil {
		t.Fatalf("heldFile was deleted despite open fd: %v", err)
	}
}

func TestExecuteProtectsNestedBindMountAndProtectedStatesWithForceGit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dirWithMount := filepath.Join(root, "has-mount")
	mountedSub := filepath.Join(dirWithMount, "mnt")
	mountedFile := filepath.Join(mountedSub, "keep.txt")
	if err := os.MkdirAll(mountedSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mountedFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)

	// First scan without mountinfo so we can build a target, then mount appears before Execute.
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 {
		t.Fatalf("want 1 target, got %+v", plan)
	}

	// Mount appears in <procRoot>/self/mountinfo before Execute.
	if err := os.MkdirAll(filepath.Join(opts.ProcRoot, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	mountLine := fmt.Sprintf("100 50 0:52 /src %s rw,relatime - tmpfs tmpfs rw\n", mountedSub)
	if err := os.WriteFile(filepath.Join(opts.ProcRoot, "self", "mountinfo"), []byte(mountLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// Execute must skip the item and leave mountedFile untouched (even with ForceGit=true).
	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("expected nested mount item skipped, got removed=%+v skipped=%+v", res.Removed, res.Skipped)
	}
	if _, err := os.Lstat(mountedFile); err != nil {
		t.Fatalf("mountedFile was touched: %v", err)
	}

	// Also verify removeDirFD itself refuses to cross a nested mount if called directly.
	parentRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer parentRoot.Close()
	err = removeDirFD(parentRoot, "has-mount", plan.Targets[0].Dev, plan.Targets[0].Ino, os.Getuid(),
		dirWithMount, map[string]bool{mountedSub: true})
	if err == nil || !strings.Contains(err.Error(), "nested mount point") {
		t.Fatalf("expected removeDirFD to refuse nested mount, got %v", err)
	}
	if _, err := os.Lstat(mountedFile); err != nil {
		t.Fatalf("removeDirFD deleted mountedFile across mount boundary: %v", err)
	}
}

func TestExecuteProtectsMountedAncestor(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	uid := os.Getuid()
	projDir := filepath.Join(root, fmt.Sprintf("claude-%d", uid), "-proj-mounted")
	sessDir := filepath.Join(projDir, "sess-1")
	sessFile := filepath.Join(sessDir, "keep.md")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(48 * time.Hour)
	opts := testScanOpts(t, root, future)

	// Plan before mount appears so we have a valid target for sessDir.
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan(ctx, report, PlanRequest{Orphans: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0].Path != sessDir {
		t.Fatalf("expected target %s, got %+v", sessDir, plan.Targets)
	}

	// Now projDir (ancestor of sessDir) becomes a bind mount before Execute.
	if err := os.MkdirAll(filepath.Join(opts.ProcRoot, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	mountLine := fmt.Sprintf("101 50 0:52 /ext %s rw,relatime - tmpfs tmpfs rw\n", projDir)
	if err := os.WriteFile(filepath.Join(opts.ProcRoot, "self", "mountinfo"), []byte(mountLine), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Execute(ctx, opts, ExecuteRequest{Targets: plan.Targets, ForceGit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("expected mounted ancestor session skipped, got removed=%+v skipped=%+v", res.Removed, res.Skipped)
	}
	if _, err := os.Lstat(sessFile); err != nil {
		t.Fatalf("sessFile under mounted ancestor was removed: %v", err)
	}
}
