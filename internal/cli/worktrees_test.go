package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

func TestWorktreesInventory(t *testing.T) {
	h := newHarness(t)
	repo := filepath.Join(h.cwd, "repo")
	now := time.Now()
	report := worktree.Report{
		At: now, Repos: []string{repo}, Sized: true, IncompleteReason: "scan deadline reached",
		StaleCount: 2, PrunableCount: 1, StaleBytes: 3 << 20,
		Items: []worktree.Item{
			{Path: "/wt/dirty", Repo: repo, Branch: "feature", State: worktree.StateDirty},
			{Path: "/wt/newer", Repo: repo, State: worktree.StateStale, LastActive: now.Add(-time.Hour), Sized: true, Bytes: 2 << 20},
			{Path: "/wt/oldest", Repo: repo, State: worktree.StateStale, LastActive: now.Add(-3 * time.Hour), Sized: true, Partial: true, Bytes: 1 << 20, Detached: true, Head: "0123456789abcdef"},
			{Path: "/wt/missing", Repo: repo, State: worktree.StatePrunable},
		},
	}
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		want := fmt.Sprintf(`{"repo":%q,"size":true,"rescan":true}`, repo)
		if op != "worktrees" || string(args) != want {
			return nil, fmt.Errorf("unexpected request %s %s", op, args)
		}
		return report, nil
	})
	for _, command := range []string{"worktrees", "wt"} {
		code, out, stderr := h.run(command, "--repo", "./repo", "--size", "--rescan")
		requireWorktreeOutput(t, code, out, stderr, 0,
			"worktrees: 4 across 1 repos; stale 2, prunable 1 (3 MiB); incomplete: scan deadline reached",
			"/wt/oldest", "(detached 0123456)", "1 MiB*", "3h ago", "/wt/dirty", "feature",
			"states: stale 2, prunable 1, recent 0, dirty 1, unpushed 0, locked 0, unknown 0, in_use 0")
		if !slices.IsSorted([]int{strings.Index(out, "/wt/oldest"), strings.Index(out, "/wt/newer"), strings.Index(out, "/wt/missing"), strings.Index(out, "/wt/dirty")}) {
			t.Fatalf("inventory is out of order: %s", out)
		}
		lines := strings.Split(out, "\n")
		if got := strings.Join(strings.Fields(lines[1]), " "); got != "PATH REPO BRANCH SIZE LAST ACTIVE STATE" {
			t.Fatalf("unexpected columns: %s", got)
		}
		if strings.Index(lines[2], "MiB*")+len("MiB*") != strings.Index(lines[3], "MiB")+len("MiB") {
			t.Fatalf("sizes are not right-aligned: %s", out)
		}
	}
	for _, tt := range []struct {
		state        string
		stale, prune int
		bytes        uint64
	}{
		{"stale", 2, 0, 3 << 20},
		{"prunable", 0, 1, 0},
		{"recent", 0, 0, 0},
	} {
		code, out, stderr := h.run("wt", "--repo", "repo", "--size", "--rescan", "--state", tt.state, "--json")
		requireWorktreeOutput(t, code, out, stderr, 0)
		var got worktree.Report
		decodeWorktreeJSON(t, out, &got)
		if got.Items == nil || !slices.Equal(got.Repos, report.Repos) || got.StaleCount != tt.stale ||
			got.PrunableCount != tt.prune || got.StaleBytes != tt.bytes || len(got.Items) != tt.stale+tt.prune {
			t.Fatalf("%s filter: %+v", tt.state, got)
		}
		for _, item := range got.Items {
			if string(item.State) != tt.state {
				t.Fatalf("%s filter included %+v", tt.state, item)
			}
		}
	}
	code, out, stderr := h.run("wt", "--repo", "repo", "--size", "--rescan", "--state", "dirty")
	requireWorktreeOutput(t, code, out, stderr, 0, "worktrees: 1 across 1 repos; stale 0, prunable 0", "/wt/dirty")
	if strings.Contains(out, "/wt/oldest") {
		t.Fatalf("text filter included other states: %s", out)
	}
}

func TestWorktreesInventoryLimit(t *testing.T) {
	h := newHarness(t)
	report := worktree.Report{Complete: true, Repos: []string{"/repo"}}
	for i := range 32 {
		report.Items = append(report.Items, worktree.Item{Path: fmt.Sprintf("/wt/item-%02d", i), Repo: "/repo", State: worktree.StateRecent})
	}
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		if op != "worktrees" || string(args) != `{"repo":"~/repo","size":false,"rescan":false}` {
			return nil, fmt.Errorf("unexpected request %s %s", op, args)
		}
		return report, nil
	})
	code, out, stderr := h.run("wt", "--repo", "~/repo")
	requireWorktreeOutput(t, code, out, stderr, 0, " (use --size for disk usage)", "recent 32", "… and 2 more (use --all)")
	if strings.Count(out, "/wt/item-") != 30 || strings.Contains(out, "SIZE") {
		t.Fatalf("unexpected default table: %s", out)
	}
	code, out, stderr = h.run("wt", "--repo", "~/repo", "--all")
	requireWorktreeOutput(t, code, out, stderr, 0)
	if strings.Count(out, "/wt/item-") != 32 || strings.Contains(out, "more (use --all)") {
		t.Fatalf("unexpected full table: %s", out)
	}
	code, out, stderr = h.run("wt", "--repo", "~/repo", "--json")
	requireWorktreeOutput(t, code, out, stderr, 0)
	var got worktree.Report
	decodeWorktreeJSON(t, out, &got)
	if !reflect.DeepEqual(got, report) {
		t.Fatalf("JSON report: %+v", got)
	}
}

func TestWorktreesUsageAndHelp(t *testing.T) {
	h := newHarness(t)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"wt", "--state", "bogus"}, "invalid state"},
		{[]string{"wt", "--state="}, "invalid state"},
		{[]string{"wt", "--repo", ""}, "invalid path"},
		{[]string{"wt", "--repo="}, "invalid path"},
		{[]string{"wt", "clean", "--repo", "", "--stale", "--yes"}, "invalid path"},
		{[]string{"wt", "clean", "--repo=", "--stale", "--yes"}, "invalid path"},
		{[]string{"wt", "path"}, "unexpected arguments"},
		{[]string{"wt", "clean"}, "--stale, --prunable"},
		{[]string{"worktrees", "clean", "--stale", "--json"}, "--json requires --yes or --dry-run"},
	} {
		code, out, stderr := h.run(tt.args...)
		if code != exitUsage || out != "" || !strings.Contains(stderr, tt.want) {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", tt.args, code, out, stderr)
		}
	}
	code, out, stderr := h.run("help")
	requireWorktreeOutput(t, code, out, stderr, 0, "Planning and insight", "worktrees")
	for _, command := range []string{"worktrees", "wt"} {
		for _, args := range [][]string{{"help", command}, {command, "--help"}} {
			code, out, stderr := h.run(args...)
			requireWorktreeOutput(t, code, out, stderr, 0, "--state", "--rescan")
		}
		for _, args := range [][]string{{"help", command, "clean"}, {command, "clean", "--help"}} {
			code, out, stderr := h.run(args...)
			requireWorktreeOutput(t, code, out, stderr, 0, "aq worktrees clean", "--delete-branch", "--force", "--dry-run")
		}
	}
}

func TestWorktreesCleanPreviewAndConfirm(t *testing.T) {
	h := newHarness(t)
	plan := worktree.Plan{
		Targets: []worktree.Target{
			{Path: "/wt/old", Branch: "old", State: worktree.StateStale, Ino: 42, DeleteBranch: true, Sized: true, Bytes: 2 << 20},
			{Path: "/wt/missing", State: worktree.StatePrunable},
		},
		Skipped:      []worktree.Skipped{{Path: "/wt/dirty", State: worktree.StateDirty, Reason: "uncommitted changes"}},
		DeleteBranch: true, Sized: true, TotalBytes: 2 << 20,
	}
	var execCalls atomic.Int32
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		switch op {
		case "worktrees_clean_plan":
			return plan, nil
		case "worktrees_clean":
			execCalls.Add(1)
			var req worktree.ExecuteRequest
			if err := json.Unmarshal(args, &req); err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(req.Targets, plan.Targets) {
				return nil, fmt.Errorf("targets differ from plan: %+v", req.Targets)
			}
			return worktree.Result{
				Removed:    []worktree.Removed{{Path: "/wt/old", BranchDeleted: true, Bytes: 2 << 20, Sized: true}, {Path: "/wt/missing", Pruned: true}},
				Skipped:    []worktree.Skipped{{Path: "/wt/changed", State: worktree.StateInUse, Reason: "now active"}},
				FreedBytes: 2 << 20,
				Sized:      true,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected op %s", op)
		}
	})

	const notice = "note: removing a worktree also deletes git-ignored files inside it (e.g. .env, build/venv caches)"
	code, out, stderr := h.run("worktrees", "clean", "--stale", "--prunable", "--dry-run")
	requireWorktreeOutput(t, code, out, stderr, 0, notice, "DELETE BRANCH", "/wt/dirty", "uncommitted changes", "--force")
	preview := strings.Join(strings.Fields(out), " ")
	if !strings.Contains(preview, "/wt/old old stale yes /wt/missing - prunable no") {
		t.Fatalf("unexpected branch deletion preview: %s", out)
	}
	code, out, stderr = h.run("wt", "clean", "--stale", "--dry-run", "--force")
	requireWorktreeOutput(t, code, out, stderr, 0, notice)
	if strings.Contains(out, "hint:") {
		t.Fatalf("unexpected force hint: %s", out)
	}
	code, out, stderr = h.run("wt", "clean", "--stale", "--dry-run", "--json")
	if code != 0 || stderr != notice+"\n" {
		t.Fatalf("dry-run JSON: exit %d, stderr %q", code, stderr)
	}
	var dry struct {
		DryRun bool `json:"dry_run"`
		worktree.Plan
	}
	decodeWorktreeJSON(t, out, &dry)
	if !dry.DryRun || !reflect.DeepEqual(dry.Plan, plan) {
		t.Fatalf("dry-run plan %+v", dry)
	}
	code, out, stderr = h.runWithInput("n\n", "wt", "clean", "--stale")
	requireWorktreeOutput(t, code, out, stderr, 0, notice, "[y/N]", "aborted")
	if execCalls.Load() != 0 {
		t.Fatal("dry run or abort executed cleanup")
	}
	code, out, stderr = h.runWithInput("y\n", "worktrees", "clean", "--stale")
	requireWorktreeOutput(t, code, out, stderr, 0, notice, "[y/N]", "removed 1, pruned 1, deleted branches 1, freed 2 MiB; skipped 2", "/wt/dirty", "/wt/changed")
	code, out, stderr = h.run("wt", "clean", "--stale", "--yes", "--json")
	requireWorktreeOutput(t, code, out, stderr, 0)
	var res worktree.Result
	decodeWorktreeJSON(t, out, &res)
	if execCalls.Load() != 2 || len(res.Removed) != 2 || len(res.Skipped) != 2 || res.PartialFailures == nil || res.FreedBytes != 2<<20 || !res.Sized {
		t.Fatalf("confirmed cleanup: %d calls, result %+v", execCalls.Load(), res)
	}
}

func TestWorktreesCleanPreviewLimit(t *testing.T) {
	h := newHarness(t)
	plan := worktree.Plan{}
	for i := range 22 {
		plan.Targets = append(plan.Targets, worktree.Target{Path: fmt.Sprintf("/target/%02d", i), State: worktree.StateStale})
		plan.Skipped = append(plan.Skipped, worktree.Skipped{Path: fmt.Sprintf("/skipped/%02d", i), State: worktree.StateUnknown, Reason: "unknown"})
	}
	stubMulti(t, h, func(op string, _ json.RawMessage) (any, error) {
		if op != "worktrees_clean_plan" {
			return nil, fmt.Errorf("unexpected op %s", op)
		}
		return plan, nil
	})
	for _, all := range []bool{false, true} {
		args := []string{"wt", "clean", "--stale", "--dry-run"}
		wantRows, wantMore := 20, 2
		if all {
			args = append(args, "--all")
			wantRows, wantMore = 22, 0
		}
		code, out, stderr := h.run(args...)
		requireWorktreeOutput(t, code, out, stderr, 0)
		if strings.Count(out, "/target/") != wantRows || strings.Count(out, "/skipped/") != wantRows ||
			strings.Count(out, "… and 2 more (use --all)") != wantMore {
			t.Fatalf("unexpected preview with all=%v: %s", all, out)
		}
	}
}

func TestWorktreesCleanPlanRequest(t *testing.T) {
	for _, tt := range []struct {
		name, flag, want string
	}{
		{"default", "", "null"},
		{"on", "--delete-branch", "true"},
		{"off", "--delete-branch=false", "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			want := fmt.Sprintf(`{"stale":true,"prunable":true,"paths":[%q,"~/worktree"],"repo":%q,"force":true,"delete_branch":%s}`,
				filepath.Join(h.cwd, "relative/worktree"), filepath.Join(h.cwd, "repo"), tt.want)
			stubInsight(t, h, "worktrees_clean_plan", want, json.RawMessage(`{"targets":[],"skipped":[]}`), nil)
			args := []string{"wt", "clean", "--stale", "relative/worktree", "--repo", "repo", "--yes", "--json", "--force", "--prunable", "~/worktree"}
			if tt.flag != "" {
				args = append(args, tt.flag)
			}
			code, out, stderr := h.run(args...)
			requireWorktreeOutput(t, code, out, stderr, 0)
			var res worktree.Result
			decodeWorktreeJSON(t, out, &res)
			if res.Removed == nil || res.Skipped == nil || res.PartialFailures == nil {
				t.Fatalf("expected empty arrays: %s", out)
			}
		})
	}
}

func TestWorktreesCleanBatchesAndPartialFailures(t *testing.T) {
	h := newHarness(t)
	plan := worktree.Plan{Skipped: []worktree.Skipped{{Path: "/wt/unplanned", Reason: "no plan"}}}
	// Escaping makes the encoded targets much larger than their source strings.
	middle := strings.Repeat("<&", 1800)
	for i := range 115 {
		path := fmt.Sprintf("/wt/%s/%03d", middle, i)
		plan.Targets = append(plan.Targets, worktree.Target{Path: path, Repo: "/repo", AdminID: fmt.Sprint(i), State: worktree.StateStale})
	}
	var batchCount atomic.Int32
	var targetCount atomic.Int32
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		switch op {
		case "worktrees_clean_plan":
			return plan, nil
		case "worktrees_clean":
			line, err := json.Marshal(protocol.Request{V: protocol.Version, Op: op, Args: args})
			if err != nil {
				return nil, err
			}
			if len(line)+1 > 768<<10 {
				return nil, fmt.Errorf("oversized request line: %d bytes", len(line)+1)
			}
			var req worktree.ExecuteRequest
			if err := json.Unmarshal(args, &req); err != nil {
				return nil, err
			}
			end := int(targetCount.Add(int32(len(req.Targets))))
			start := end - len(req.Targets)
			if len(req.Targets) == 0 || end > len(plan.Targets) || !reflect.DeepEqual(req.Targets, plan.Targets[start:end]) {
				return nil, fmt.Errorf("wrong targets in batch %d..%d", start, end)
			}
			n := batchCount.Add(1)
			return worktree.Result{
				Removed:         []worktree.Removed{{Path: fmt.Sprintf("/removed/%d", n), Bytes: 1 << 20, Sized: true}},
				Skipped:         []worktree.Skipped{{Path: fmt.Sprintf("/skipped/%d", n), Reason: "changed"}},
				PartialFailures: []worktree.PartialFailure{{Path: fmt.Sprintf("/partial/%d", n), Error: "Git removal failed", AdminExists: true}},
				FreedBytes:      1 << 20,
				Sized:           true,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected op %s", op)
		}
	})
	code, out, stderr := h.run("wt", "clean", "--stale", "--yes", "--json")
	requireWorktreeOutput(t, code, out, stderr, exitFailed)
	var result worktree.Result
	decodeWorktreeJSON(t, out, &result)
	batches := int(batchCount.Load())
	if batches < 2 || int(targetCount.Load()) != len(plan.Targets) || len(result.Removed) != batches ||
		len(result.Skipped) != batches+1 || result.Skipped[0].Path != "/wt/unplanned" || len(result.PartialFailures) != batches ||
		!result.Sized || result.FreedBytes != uint64(batches)*(1<<20) {
		t.Fatalf("executed %d targets in %d batches, result %+v", targetCount.Load(), batches, result)
	}
}

func TestWorktreesCleanPartialFailureText(t *testing.T) {
	h := newHarness(t)
	stubMulti(t, h, func(op string, _ json.RawMessage) (any, error) {
		switch op {
		case "worktrees_clean_plan":
			return worktree.Plan{Targets: []worktree.Target{{Path: "/wt/broken"}}}, nil
		case "worktrees_clean":
			return worktree.Result{PartialFailures: []worktree.PartialFailure{
				{Path: "/wt/broken\npath", Error: "Git removal failed\npermission denied", DirExists: true},
			}}, nil
		default:
			return nil, errors.New("unexpected request")
		}
	})
	code, out, stderr := h.run("worktrees", "clean", "--prunable", "--yes")
	requireWorktreeOutput(t, code, out, stderr, exitFailed, "partial failures (1)", "/wt/broken\\npath", "Git removal failed\\npermission denied", "DIR EXISTS", "ADMIN EXISTS")
	if strings.Contains(out, "[y/N]") {
		t.Fatalf("unexpected prompt: %s", out)
	}
}

func TestWorktreesCleanTerminatorPreservesPositionals(t *testing.T) {
	h := newHarness(t)
	var gotReq worktree.PlanRequest
	var execCalls atomic.Int32
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		switch op {
		case "worktrees_clean_plan":
			if err := json.Unmarshal(args, &gotReq); err != nil {
				return nil, err
			}
			return worktree.Plan{Targets: []worktree.Target{{Path: filepath.Join(h.cwd, "checkout"), State: worktree.StateRecent}}}, nil
		case "worktrees_clean":
			execCalls.Add(1)
			return worktree.Result{}, nil
		default:
			return nil, fmt.Errorf("unexpected op %s", op)
		}
	})
	code, out, stderr := h.runWithInput("n\n", "wt", "clean", "--", "checkout", "--force", "--yes", "--stale", "--prunable")
	requireWorktreeOutput(t, code, out, stderr, 0, "[y/N]", "aborted")
	wantPaths := []string{
		filepath.Join(h.cwd, "checkout"),
		filepath.Join(h.cwd, "--force"),
		filepath.Join(h.cwd, "--yes"),
		filepath.Join(h.cwd, "--stale"),
		filepath.Join(h.cwd, "--prunable"),
	}
	if execCalls.Load() != 0 || gotReq.Force || gotReq.Stale || gotReq.Prunable || !reflect.DeepEqual(gotReq.Paths, wantPaths) {
		t.Fatalf("arguments after -- were parsed as flags: req=%+v execCalls=%d", gotReq, execCalls.Load())
	}

	// "--" as the value of --repo must not terminate flag parsing prematurely,
	// while a subsequent standalone "--" still terminates flag parsing.
	gotReq = worktree.PlanRequest{}
	code, out, stderr = h.run("wt", "clean", "--repo", "--", "--stale", "--dry-run", "--", "checkout", "--force")
	requireWorktreeOutput(t, code, out, stderr, 0, worktreesIgnoredFilesNote)
	if gotReq.Repo != filepath.Join(h.cwd, "--") || !gotReq.Stale || gotReq.Force ||
		!reflect.DeepEqual(gotReq.Paths, []string{filepath.Join(h.cwd, "checkout"), filepath.Join(h.cwd, "--force")}) {
		t.Fatalf("flag value '--' mishandled: req=%+v", gotReq)
	}
}

func TestWorktreesCleanEmptyPreviewShowsIgnoredNotice(t *testing.T) {
	h := newHarness(t)
	stubMulti(t, h, func(op string, _ json.RawMessage) (any, error) {
		if op != "worktrees_clean_plan" {
			return nil, fmt.Errorf("unexpected op %s", op)
		}
		return worktree.Plan{Skipped: []worktree.Skipped{{Path: "/wt/dirty", State: worktree.StateDirty, Reason: "uncommitted changes"}}}, nil
	})
	code, out, stderr := h.run("wt", "clean", "--stale", "--dry-run")
	requireWorktreeOutput(t, code, out, stderr, 0, "plan: 0 items to remove; skipped 1", worktreesIgnoredFilesNote)

	code, out, stderr = h.run("wt", "clean", "--stale", "--dry-run", "--json")
	if code != 0 || stderr != worktreesIgnoredFilesNote+"\n" {
		t.Fatalf("empty dry-run JSON: exit %d, stderr %q", code, stderr)
	}
	var dry struct {
		DryRun bool `json:"dry_run"`
		worktree.Plan
	}
	decodeWorktreeJSON(t, out, &dry)
	if !dry.DryRun || len(dry.Targets) != 0 || len(dry.Skipped) != 1 {
		t.Fatalf("empty dry-run JSON plan: %+v", dry)
	}
}

func TestWorktreesPathPreservesDotDotForSymlinkResolution(t *testing.T) {
	h := newHarness(t)
	var gotPlan worktree.PlanRequest
	var gotRepo string
	stubMulti(t, h, func(op string, args json.RawMessage) (any, error) {
		switch op {
		case "worktrees":
			var req struct {
				Repo string `json:"repo"`
			}
			if err := json.Unmarshal(args, &req); err != nil {
				return nil, err
			}
			gotRepo = req.Repo
			return worktree.Report{Complete: true}, nil
		case "worktrees_clean_plan":
			if err := json.Unmarshal(args, &gotPlan); err != nil {
				return nil, err
			}
			return worktree.Plan{}, nil
		default:
			return nil, fmt.Errorf("unexpected op %s", op)
		}
	})

	code, out, stderr := h.run("wt", "--repo", "/projects/link/../repo")
	requireWorktreeOutput(t, code, out, stderr, 0)
	if gotRepo != "/projects/link/../repo" {
		t.Fatalf("CLI collapsed .. in --repo: got %q", gotRepo)
	}

	code, out, stderr = h.run("wt", "clean", "--dry-run", "--repo", "link/../repo", "/projects/link/../wt", "rel/link/../wt", "~/link/../wt")
	requireWorktreeOutput(t, code, out, stderr, 0, worktreesIgnoredFilesNote)
	wantRepo := h.cwd + "/link/../repo"
	wantPaths := []string{"/projects/link/../wt", h.cwd + "/rel/link/../wt", "~/link/../wt"}
	if gotPlan.Repo != wantRepo || !reflect.DeepEqual(gotPlan.Paths, wantPaths) {
		t.Fatalf("CLI collapsed .. segments: repo=%q (want %q), paths=%v (want %v)", gotPlan.Repo, wantRepo, gotPlan.Paths, wantPaths)
	}
}

func requireWorktreeOutput(t *testing.T, code int, out, stderr string, wantCode int, fragments ...string) {
	t.Helper()
	if code != wantCode || stderr != "" {
		t.Fatalf("want exit %d and empty stderr, got exit %d, stdout %q, stderr %q", wantCode, code, out, stderr)
	}
	for _, fragment := range fragments {
		if !strings.Contains(out, fragment) {
			t.Fatalf("stdout missing %q: %s", fragment, out)
		}
	}
}

func decodeWorktreeJSON(t *testing.T, out string, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), target); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
}
