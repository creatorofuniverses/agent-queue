package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

var worktreeStateOrder = []worktree.State{
	worktree.StateStale, worktree.StatePrunable, worktree.StateDirty, worktree.StateUnpushed,
	worktree.StateRecent, worktree.StateLocked, worktree.StateUnknown, worktree.StateInUse,
}

func cmdWorktrees(c *cmdCtx, args []string) error {
	if len(args) > 0 && args[0] == "clean" {
		return cmdWorktreesClean(c, args[1:])
	}
	fs := c.newFlagSet("worktrees")
	var repoPath string
	fs.Func("repo", "show worktrees belonging to this repository path", func(value string) error {
		var err error
		repoPath, err = worktreePath(value)
		return err
	})
	withSize := fs.Bool("size", false, "measure disk usage")
	rescan := fs.Bool("rescan", false, "request a fresh scan")
	all := fs.Bool("all", false, "show every entry instead of the first 30")
	asJSON := fs.Bool("json", false, "print the untruncated report as JSON")
	var state worktree.State
	fs.Func("state", "filter by state (stale, prunable, recent, dirty, unpushed, locked, unknown, in_use)", func(value string) error {
		state = worktree.State(value)
		if !slices.Contains(worktreeStateOrder, state) {
			return fmt.Errorf("invalid state %q", value)
		}
		return nil
	})
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("worktrees: unexpected arguments")
	}
	req := struct {
		Repo   string `json:"repo"`
		Size   bool   `json:"size"`
		Rescan bool   `json:"rescan"`
	}{Repo: repoPath, Size: *withSize, Rescan: *rescan}
	var report worktree.Report
	if err := c.call(c.ctx, "worktrees", req, &report); err != nil {
		return err
	}
	if state != "" {
		filterWorktreeReport(&report, state)
	}
	if *asJSON {
		return printJSON(c, report)
	}
	printWorktreeReport(c, report, *all)
	return nil
}

func worktreePath(path string) (string, error) {
	switch {
	case path == "" || strings.ContainsRune(path, 0):
		return "", usagef("worktrees: invalid path %q", path)
	case path == "~" || strings.HasPrefix(path, "~/"):
		return path, nil // The daemon expands paths against its home directory.
	case strings.HasPrefix(path, "~"):
		return "", usagef("worktrees: named home directories are unsupported: %q", path)
	}
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if cwd == "/" {
			path = "/" + path
		} else {
			path = strings.TrimRight(cwd, "/") + "/" + path
		}
	}
	// Preserve ".." segments so symlinks are resolved before parent traversal.
	if slices.Contains(strings.Split(path, "/"), "..") {
		return path, nil
	}
	return filepath.Clean(path), nil
}

func filterWorktreeReport(report *worktree.Report, state worktree.State) {
	report.Items = slices.DeleteFunc(report.Items, func(item worktree.Item) bool { return item.State != state })
	report.StaleCount, report.PrunableCount, report.StaleBytes = 0, 0, 0
	switch state {
	case worktree.StateStale:
		report.StaleCount = len(report.Items)
		for _, item := range report.Items {
			report.StaleBytes += item.Bytes
		}
	case worktree.StatePrunable:
		report.PrunableCount = len(report.Items)
	}
}

func printWorktreeReport(c *cmdCtx, report worktree.Report, all bool) {
	fmt.Fprintf(c.stdout, "worktrees: %d across %d repos; stale %d, prunable %d",
		len(report.Items), len(report.Repos), report.StaleCount, report.PrunableCount)
	if report.Sized {
		fmt.Fprintf(c.stdout, " (%s)", size(report.StaleBytes))
	} else {
		fmt.Fprint(c.stdout, " (use --size for disk usage)")
	}
	if !report.Complete {
		fmt.Fprintf(c.stdout, "; incomplete: %s", worktreeCell(report.IncompleteReason))
	}
	fmt.Fprintln(c.stdout)

	counts := make(map[worktree.State]int)
	for _, item := range report.Items {
		counts[item.State]++
	}
	slices.SortStableFunc(report.Items, func(a, b worktree.Item) int {
		if order := cmp.Compare(slices.Index(worktreeStateOrder, a.State), slices.Index(worktreeStateOrder, b.State)); order != 0 {
			return order
		}
		return a.LastActive.Compare(b.LastActive)
	})
	now := time.Now()
	t := table{head: []string{"PATH", "REPO", "BRANCH"}}
	if report.Sized {
		t.head = append(t.head, "SIZE")
		t.right = map[int]bool{3: true}
	}
	t.head = append(t.head, "LAST ACTIVE", "STATE")
	shown := worktreeShown(len(report.Items), 30, all)
	partial := false
	for _, item := range report.Items[:shown] {
		row := []string{worktreeCell(item.Path), worktreeCell(filepath.Base(item.Repo)), worktreeBranch(item.Branch, item.Head, item.Detached)}
		if report.Sized {
			formattedSize := worktreeSize(item.Bytes, item.Sized)
			if item.Partial {
				formattedSize += "*"
				partial = true
			}
			row = append(row, formattedSize)
		}
		t.add(append(row, tmpAge(now, item.LastActive), string(item.State))...)
	}
	t.write(c.ui, c.stdout)
	if partial {
		fmt.Fprintln(c.stdout, "* partial scan; size may be underestimated")
	}
	var totals []string
	for _, state := range []worktree.State{
		worktree.StateStale, worktree.StatePrunable, worktree.StateRecent, worktree.StateDirty,
		worktree.StateUnpushed, worktree.StateLocked, worktree.StateUnknown, worktree.StateInUse,
	} {
		totals = append(totals, fmt.Sprintf("%s %d", state, counts[state]))
	}
	fmt.Fprintln(c.stdout, "states: "+strings.Join(totals, ", "))
	printWorktreeMore(c, len(report.Items)-shown)
}

func worktreeBranch(branch, head string, detached bool) string {
	switch {
	case detached && head != "":
		return "(detached " + head[:min(len(head), 7)] + ")"
	case detached:
		return "(detached)"
	case branch != "":
		return worktreeCell(branch)
	default:
		return "-"
	}
}

// Quote paths and Git messages that would otherwise break the text table.
func worktreeCell(value string) string {
	if strings.ContainsFunc(value, unicode.IsControl) {
		return strconv.Quote(value)
	}
	return value
}

func worktreeSize(bytes uint64, measured bool) string {
	if !measured {
		return "-"
	}
	return size(bytes)
}

func worktreeShown(count, limit int, all bool) int {
	if all {
		return count
	}
	return min(count, limit)
}

func printWorktreeMore(c *cmdCtx, more int) {
	if more > 0 {
		fmt.Fprintf(c.stdout, "… and %d more (use --all)\n", more)
	}
}

const (
	worktreesCleanPreviewLimit = 20
	worktreesCleanRequestLimit = 768 << 10
	worktreesCleanOp           = "worktrees_clean"
	worktreesIgnoredFilesNote  = "note: removing a worktree also deletes git-ignored files inside it (e.g. .env, build/venv caches)"
)

func cmdWorktreesClean(c *cmdCtx, args []string) error {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if isHelpArg(arg) {
			c.helpAsked = true
			break
		}
	}
	fs := c.newFlagSet("worktrees clean")
	stale := fs.Bool("stale", false, "select worktrees in state stale")
	prunable := fs.Bool("prunable", false, "select worktrees in state prunable")
	var repoPath string
	fs.Func("repo", "limit cleanup to this repository path", func(value string) error {
		var err error
		repoPath, err = worktreePath(value)
		return err
	})
	deleteBranch := fs.Bool("delete-branch", false, "delete eligible merged branches (default from config)")
	force := fs.Bool("force", false, "allow explicitly named dirty, unpushed or locked worktrees")
	dryRun := fs.Bool("dry-run", false, "show the cleanup plan without removing anything")
	yes := fs.Bool("yes", false, "remove without interactive confirmation")
	all := fs.Bool("all", false, "show every planned, skipped and partially failed entry")
	asJSON := fs.Bool("json", false, "print the plan or result as JSON (requires --yes or --dry-run)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if !*stale && !*prunable && len(pos) == 0 {
		return usagef("worktrees clean: specify --stale, --prunable or one or more paths")
	}
	if *asJSON && !*dryRun && !*yes {
		return usagef("worktrees clean: --json requires --yes or --dry-run")
	}
	req := worktree.PlanRequest{Stale: *stale, Prunable: *prunable, Repo: repoPath, Force: *force, Paths: make([]string, len(pos))}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "delete-branch" {
			req.DeleteBranch = deleteBranch
		}
	})
	for i, path := range pos {
		req.Paths[i], err = worktreePath(path)
		if err != nil {
			return err
		}
	}
	var plan worktree.Plan
	if err := c.call(c.ctx, "worktrees_clean_plan", req, &plan); err != nil {
		return err
	}
	if *dryRun {
		if *asJSON {
			return printWorktreeDryRunJSON(c, plan)
		}
		printWorktreePlan(c, plan, *all, *force)
		return nil
	}
	result := worktree.Result{Skipped: plan.Skipped}
	if len(plan.Targets) == 0 {
		if *asJSON {
			return printJSON(c, result)
		}
		fmt.Fprint(c.stdout, "nothing to clean")
		if len(plan.Skipped) > 0 {
			fmt.Fprintf(c.stdout, "; skipped %d", len(plan.Skipped))
		}
		fmt.Fprintln(c.stdout)
		printWorktreeSkipped(c, plan.Skipped, *all, *force)
		return nil
	}
	if !*yes {
		printWorktreePlan(c, plan, *all, *force)
		if !confirmWorktreeClean(c, plan) {
			fmt.Fprintln(c.stdout, "aborted")
			return nil
		}
	}
	batches, err := worktreeCleanBatches(plan.Targets)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		var reply worktree.Result
		err = c.call(c.ctx, worktreesCleanOp, worktree.ExecuteRequest{Targets: batch}, &reply)
		if err != nil {
			break
		}
		result.Removed = append(result.Removed, reply.Removed...)
		result.Skipped = append(result.Skipped, reply.Skipped...)
		result.PartialFailures = append(result.PartialFailures, reply.PartialFailures...)
		result.FreedBytes += reply.FreedBytes
		result.Sized = result.Sized || reply.Sized
	}
	if *asJSON {
		if printErr := printJSON(c, result); printErr != nil && err == nil {
			err = printErr
		}
	} else {
		printWorktreeCleanResult(c, result, *all, *force)
	}
	if err != nil {
		return err
	}
	if len(result.PartialFailures) > 0 {
		return &exitError{code: exitFailed}
	}
	return nil
}

func worktreeCleanBatches(targets []worktree.Target) ([][]worktree.Target, error) {
	empty, err := json.Marshal(protocol.Request{
		V: protocol.Version, Op: worktreesCleanOp, Args: json.RawMessage(`{"targets":[]}`),
	})
	if err != nil {
		return nil, err
	}
	baseSize := len(empty) + 1 // Include the trailing newline.
	var batches [][]worktree.Target
	start, used := 0, baseSize
	for i, target := range targets {
		encoded, err := json.Marshal(target)
		if err != nil {
			return nil, err
		}
		if baseSize+len(encoded) > worktreesCleanRequestLimit {
			return nil, fmt.Errorf("worktrees clean: target %q exceeds the cleanup request size limit", target.Path)
		}
		if i > start {
			if used+1+len(encoded) > worktreesCleanRequestLimit {
				batches = append(batches, targets[start:i])
				start, used = i, baseSize
			} else {
				used++ // Comma between targets.
			}
		}
		used += len(encoded)
	}
	if start < len(targets) {
		batches = append(batches, targets[start:])
	}
	return batches, nil
}

func printWorktreeDryRunJSON(c *cmdCtx, plan worktree.Plan) error {
	fmt.Fprintln(c.stderr, worktreesIgnoredFilesNote)
	if plan.Targets == nil {
		plan.Targets = []worktree.Target{}
	}
	if plan.Skipped == nil {
		plan.Skipped = []worktree.Skipped{}
	}
	// Embed the fields without inheriting Plan.MarshalJSON, which would omit dry_run.
	type planFields worktree.Plan
	return printJSON(c, struct {
		DryRun bool `json:"dry_run"`
		planFields
	}{DryRun: true, planFields: planFields(plan)})
}

func confirmWorktreeClean(c *cmdCtx, plan worktree.Plan) bool {
	fmt.Fprintf(c.stdout, "Remove %d %s", len(plan.Targets), pluralItem(len(plan.Targets)))
	if plan.Sized {
		fmt.Fprintf(c.stdout, " (%s)", size(plan.TotalBytes))
	}
	fmt.Fprint(c.stdout, "? [y/N] ")
	if c.stdin == nil {
		return false
	}
	line, _ := bufio.NewReader(c.stdin).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func printWorktreePlan(c *cmdCtx, plan worktree.Plan, all, force bool) {
	fmt.Fprintf(c.stdout, "plan: %d %s to remove", len(plan.Targets), pluralItem(len(plan.Targets)))
	if plan.Sized {
		fmt.Fprintf(c.stdout, " (%s)", size(plan.TotalBytes))
	}
	if len(plan.Skipped) > 0 {
		fmt.Fprintf(c.stdout, "; skipped %d", len(plan.Skipped))
	}
	fmt.Fprintln(c.stdout)
	fmt.Fprintln(c.stdout, worktreesIgnoredFilesNote)
	if len(plan.Targets) > 0 {
		t := table{head: []string{"PATH", "BRANCH", "STATE", "DELETE BRANCH"}}
		shown := worktreeShown(len(plan.Targets), worktreesCleanPreviewLimit, all)
		for _, target := range plan.Targets[:shown] {
			t.add(worktreeCell(target.Path), worktreeBranch(target.Branch, target.Head, target.Branch == "" && target.Head != ""),
				string(target.State), worktreeYesNo(target.DeleteBranch))
		}
		t.write(c.ui, c.stdout)
		printWorktreeMore(c, len(plan.Targets)-shown)
	}
	printWorktreeSkipped(c, plan.Skipped, all, force)
}

func printWorktreeCleanResult(c *cmdCtx, result worktree.Result, all, force bool) {
	pruned, branches := 0, 0
	for _, item := range result.Removed {
		if item.Pruned {
			pruned++
		}
		if item.BranchDeleted {
			branches++
		}
	}
	fmt.Fprintf(c.stdout, "removed %d, pruned %d, deleted branches %d", len(result.Removed)-pruned, pruned, branches)
	if result.Sized || result.FreedBytes > 0 {
		fmt.Fprintf(c.stdout, ", freed %s", size(result.FreedBytes))
	}
	if len(result.Skipped) > 0 {
		fmt.Fprintf(c.stdout, "; skipped %d", len(result.Skipped))
	}
	fmt.Fprintln(c.stdout)
	printWorktreeSkipped(c, result.Skipped, all, force)
	if len(result.PartialFailures) > 0 {
		fmt.Fprintf(c.stdout, "\npartial failures (%d):\n", len(result.PartialFailures))
		t := table{head: []string{"PATH", "DIR EXISTS", "ADMIN EXISTS", "ERROR"}}
		shown := worktreeShown(len(result.PartialFailures), worktreesCleanPreviewLimit, all)
		for _, failure := range result.PartialFailures[:shown] {
			t.add(worktreeCell(failure.Path), worktreeYesNo(failure.DirExists), worktreeYesNo(failure.AdminExists), worktreeCell(failure.Error))
		}
		t.write(c.ui, c.stdout)
		printWorktreeMore(c, len(result.PartialFailures)-shown)
	}
}

func printWorktreeSkipped(c *cmdCtx, skipped []worktree.Skipped, all, force bool) {
	if len(skipped) == 0 {
		return
	}
	fmt.Fprintf(c.stdout, "\nskipped (%d):\n", len(skipped))
	t := table{head: []string{"PATH", "STATE", "REASON"}}
	shown := worktreeShown(len(skipped), worktreesCleanPreviewLimit, all)
	for _, item := range skipped[:shown] {
		t.add(worktreeCell(item.Path), string(item.State), worktreeCell(item.Reason))
	}
	t.write(c.ui, c.stdout)
	printWorktreeMore(c, len(skipped)-shown)
	if !force && slices.ContainsFunc(skipped, func(item worktree.Skipped) bool {
		return item.State == worktree.StateDirty || item.State == worktree.StateUnpushed || item.State == worktree.StateLocked
	}) {
		fmt.Fprintln(c.stdout, "hint: pass explicit paths with --force to include eligible skipped worktrees")
	}
}

func worktreeYesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
