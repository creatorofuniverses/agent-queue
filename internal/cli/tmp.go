package cli

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/daemon"
	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/tmpclean"
	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

func cmdTmp(c *cmdCtx, args []string) error {
	if len(args) > 0 && args[0] == "clean" {
		return cmdTmpClean(c, args[1:])
	}
	fs := c.newFlagSet("tmp")
	asJSON := fs.Bool("json", false, "show the scan report as JSON")
	rescan := fs.Bool("rescan", false, "join a running scan or refresh a report at least one minute old")
	all := fs.Bool("all", false, "show every entry in the inventory")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef("tmp: unexpected arguments")
	}
	request := struct {
		Rescan bool `json:"rescan"`
	}{*rescan}
	var raw json.RawMessage
	if err := c.call(c.ctx, "tmp", request, &raw); err != nil {
		var pe *protocol.Error
		if errors.As(err, &pe) && pe.Code == protocol.CodeUnavailable && pe.Message == "no /tmp scan available yet" {
			return &exitError{code: exitUnavailable, msg: "no /tmp scan yet; try again in a minute or use --rescan"}
		}
		return err
	}
	if *asJSON {
		_, err := fmt.Fprintln(c.stdout, string(raw))
		return err
	}
	var report daemon.TmpResponse
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	printTmp(c, report, *all)
	return nil
}

func printTmp(c *cmdCtx, report daemon.TmpResponse, all bool) {
	now := time.Now()
	occupancy := "filesystem usage unavailable"
	if fs := report.FS; fs != nil {
		used, total := tmpSizes(fs.Size-min(fs.Free, fs.Size), fs.Size)
		_, unit, _ := strings.Cut(total, " ")
		occupancy = strings.TrimSuffix(used, " "+unit) + " of " + total
	}
	orphans, candidates := tmpSizes(report.OrphanBytes, report.CandidateBytes)
	fmt.Fprintf(c.stdout, "tmp: %s; orphans %s; candidates %s; scanned %s; partial items: %d",
		occupancy, orphans, candidates, tmpAge(now, report.At), report.PartialItems)
	if !report.Complete {
		fmt.Fprint(c.stdout, "; incomplete pass: tmp_orphans paused")
	}
	fmt.Fprintln(c.stdout)

	t := table{head: []string{"PATH", "SIZE", "LAST WRITE", "OWNER", "TYPE", "STATE"}, right: map[int]bool{1: true}}
	slices.SortStableFunc(report.Items, func(a, b tmpscan.Item) int {
		return cmp.Compare(b.Bytes, a.Bytes)
	})
	shown := len(report.Items)
	if !all {
		shown = min(shown, 30)
	}
	partial := false
	for _, item := range report.Items[:shown] {
		formattedSize := size(item.Bytes)
		if item.Partial {
			formattedSize += "*"
			partial = true
		}
		t.add(item.Path, formattedSize, tmpAge(now, item.LastWrite), tmpOwner(item.Owner), string(item.Kind), string(item.State))
	}
	t.write(c.ui, c.stdout)
	if partial {
		fmt.Fprintln(c.stdout, "* partial scan; size may be underestimated")
	}
	printTmpStateTotals(c, report.Items)
	if more := len(report.Items) - shown; more > 0 {
		fmt.Fprintf(c.stdout, "… and %d more (use --all)\n", more)
	}
}

func printTmpStateTotals(c *cmdCtx, items []tmpscan.Item) {
	type total struct {
		count int
		bytes uint64
	}
	byState := make(map[tmpscan.State]total)
	for _, item := range items {
		t := byState[item.State]
		t.count++
		t.bytes += item.Bytes
		byState[item.State] = t
	}
	var parts []string
	for _, state := range []tmpscan.State{"aq_task", "in_use", "live", "candidate", "orphan", "recent"} {
		t := byState[state]
		parts = append(parts, fmt.Sprintf("%s %d (%s)", state, t.count, size(t.bytes)))
	}
	fmt.Fprintln(c.stdout, "states: "+strings.Join(parts, ", "))
}

func tmpAge(now, at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return fmtDur(now.Sub(at).Round(time.Second)) + " ago"
}

func tmpOwner(owner tmpscan.Owner) string {
	switch owner.Kind {
	case "process":
		return fmt.Sprintf("pid %d", owner.PID)
	case "claude_project":
		if owner.Session == "" {
			return owner.Project
		}
		return owner.Project + "/" + owner.Session
	case "":
		return "unknown"
	default:
		return owner.Kind
	}
}

// Keep the same unit for related GiB totals, including sub-GiB amounts.
func tmpSizes(a, b uint64) (string, string) {
	const gibibyte = 1 << 30
	if max(a, b) >= gibibyte && min(a, b) < gibibyte && max(a, b) < 1<<40 {
		return fmt.Sprintf("%.1f GiB", float64(a)/gibibyte), fmt.Sprintf("%.1f GiB", float64(b)/gibibyte)
	}
	return size(a), size(b)
}

const tmpCleanPreviewLimit = 20

type tmpCleanDryRunJSON struct {
	DryRun bool `json:"dry_run"`
	tmpclean.Plan
}

type tmpCleanResultJSON struct {
	Removed     []tmpclean.Removed `json:"removed"`
	Skipped     []tmpclean.Skipped `json:"skipped"`
	FreedBytes  uint64             `json:"freed_bytes"`
	FreedInodes uint64             `json:"freed_inodes"`
}

func cmdTmpClean(c *cmdCtx, args []string) error {
	for _, a := range args {
		if isHelpArg(a) {
			c.helpAsked = true
			break
		}
	}
	fs := c.newFlagSet("tmp clean")
	orphans := fs.Bool("orphans", false, "select all entries in state orphan")
	forceGit := fs.Bool("force-git", false, "include git repositories and worktrees with uncommitted or unpublished changes")
	dryRun := fs.Bool("dry-run", false, "show what would be removed without deleting anything")
	yes := fs.Bool("yes", false, "delete without interactive confirmation")
	all := fs.Bool("all", false, "show every planned and skipped entry instead of the 20 largest")
	asJSON := fs.Bool("json", false, "print the plan or result as JSON (requires --yes or --dry-run)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if !*orphans && len(pos) == 0 {
		return usagef("tmp clean: specify --orphans or one or more paths")
	}
	if *asJSON && !*dryRun && !*yes {
		return usagef("tmp clean: --json requires --yes or --dry-run")
	}

	absPaths := make([]string, len(pos))
	for i, p := range pos {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		absPaths[i] = abs
	}

	var plan tmpclean.Plan
	planReq := tmpclean.PlanRequest{Orphans: *orphans, Paths: absPaths, ForceGit: *forceGit}
	if err := c.call(c.ctx, "tmp_clean_plan", planReq, &plan); err != nil {
		return err
	}

	if *dryRun {
		if *asJSON {
			return printJSON(c, tmpCleanDryRunJSON{DryRun: true, Plan: plan})
		}
		printTmpCleanPlan(c, plan, *all, *forceGit)
		return nil
	}

	if len(plan.Targets) == 0 {
		if *asJSON {
			skipped := plan.Skipped
			if skipped == nil {
				skipped = []tmpclean.Skipped{}
			}
			return printJSON(c, tmpCleanResultJSON{Removed: []tmpclean.Removed{}, Skipped: skipped})
		}
		printTmpCleanNothing(c, plan.Skipped, *all, *forceGit)
		return nil
	}

	if !*yes {
		printTmpCleanPlan(c, plan, *all, *forceGit)
		if !confirmTmpClean(c, len(plan.Targets), plan.TotalBytes) {
			fmt.Fprintln(c.stdout, "aborted")
			return nil
		}
	}

	var res tmpclean.Result
	execReq := tmpclean.ExecuteRequest{Targets: plan.Targets, ForceGit: *forceGit}
	if err := c.call(c.ctx, "tmp_clean", execReq, &res); err != nil {
		return err
	}
	allSkipped := make([]tmpclean.Skipped, 0, len(plan.Skipped)+len(res.Skipped))
	allSkipped = append(allSkipped, plan.Skipped...)
	allSkipped = append(allSkipped, res.Skipped...)
	removed := res.Removed
	if removed == nil {
		removed = []tmpclean.Removed{}
	}

	if *asJSON {
		return printJSON(c, tmpCleanResultJSON{
			Removed:     removed,
			Skipped:     allSkipped,
			FreedBytes:  res.FreedBytes,
			FreedInodes: res.FreedInodes,
		})
	}
	printTmpCleanResult(c, removed, allSkipped, res.FreedBytes, res.FreedInodes, *all, *forceGit)
	return nil
}

func confirmTmpClean(c *cmdCtx, count int, totalBytes uint64) bool {
	fmt.Fprintf(c.stdout, "Delete %d %s (%s)? [y/N] ", count, pluralItem(count), size(totalBytes))
	if c.stdin == nil {
		return false
	}
	line, _ := bufio.NewReader(c.stdin).ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func printTmpCleanPlan(c *cmdCtx, plan tmpclean.Plan, all, forceGit bool) {
	now := time.Now()
	fmt.Fprintf(c.stdout, "plan: %d %s to delete (%s, %d inodes)",
		len(plan.Targets), pluralItem(len(plan.Targets)), size(plan.TotalBytes), plan.TotalInodes)
	if len(plan.Skipped) > 0 {
		fmt.Fprintf(c.stdout, "; skipped %d", len(plan.Skipped))
	}
	fmt.Fprintln(c.stdout)
	if len(plan.Targets) > 0 {
		printTmpCleanKindTotals(c, plan.Targets)
		t := table{head: []string{"PATH", "SIZE", "LAST WRITE", "TYPE", "STATE"}, right: map[int]bool{1: true}}
		shown := len(plan.Targets)
		if !all {
			shown = min(shown, tmpCleanPreviewLimit)
		}
		for _, target := range plan.Targets[:shown] {
			t.add(target.Path, size(target.Bytes), tmpAge(now, target.LastWrite), string(target.Kind), string(target.State))
		}
		t.write(c.ui, c.stdout)
		if more := len(plan.Targets) - shown; more > 0 {
			fmt.Fprintf(c.stdout, "… and %d more (use --all)\n", more)
		}
	}
	printTmpSkipped(c, plan.Skipped, all, forceGit)
}

func printTmpCleanKindTotals(c *cmdCtx, targets []tmpclean.Target) {
	type total struct {
		count int
		bytes uint64
	}
	byKind := make(map[tmpscan.Kind]total)
	for _, tg := range targets {
		t := byKind[tg.Kind]
		t.count++
		t.bytes += tg.Bytes
		byKind[tg.Kind] = t
	}
	var parts []string
	for _, kind := range []tmpscan.Kind{"other", "git", "gocache", "venv", "claude_scratchpad"} {
		if t, ok := byKind[kind]; ok && t.count > 0 {
			parts = append(parts, fmt.Sprintf("%s %d (%s)", kind, t.count, size(t.bytes)))
		}
	}
	if len(parts) > 0 {
		fmt.Fprintln(c.stdout, "types: "+strings.Join(parts, ", "))
	}
}

func printTmpCleanNothing(c *cmdCtx, skipped []tmpclean.Skipped, all, forceGit bool) {
	if len(skipped) == 0 {
		fmt.Fprintln(c.stdout, "nothing to clean")
		return
	}
	fmt.Fprintf(c.stdout, "nothing to clean; skipped %d\n", len(skipped))
	printTmpSkipped(c, skipped, all, forceGit)
}

func printTmpCleanResult(c *cmdCtx, removed []tmpclean.Removed, skipped []tmpclean.Skipped, freedBytes, freedInodes uint64, all, forceGit bool) {
	fmt.Fprintf(c.stdout, "removed %d %s (%s, %d inodes)", len(removed), pluralItem(len(removed)), size(freedBytes), freedInodes)
	if len(skipped) > 0 {
		fmt.Fprintf(c.stdout, "; skipped %d", len(skipped))
	}
	fmt.Fprintln(c.stdout)
	printTmpSkipped(c, skipped, all, forceGit)
}

func printTmpSkipped(c *cmdCtx, skipped []tmpclean.Skipped, all, forceGit bool) {
	if len(skipped) == 0 {
		return
	}
	fmt.Fprintf(c.stdout, "\nskipped (%d):\n", len(skipped))
	t := table{head: []string{"PATH", "SIZE", "REASON"}, right: map[int]bool{1: true}}
	shown := len(skipped)
	if !all {
		shown = min(shown, tmpCleanPreviewLimit)
	}
	gitSkipped := false
	for _, s := range skipped {
		if strings.HasPrefix(s.Reason, "git (") {
			gitSkipped = true
		}
	}
	for _, s := range skipped[:shown] {
		t.add(s.Path, size(s.Bytes), s.Reason)
	}
	t.write(c.ui, c.stdout)
	if more := len(skipped) - shown; more > 0 {
		fmt.Fprintf(c.stdout, "… and %d more (use --all)\n", more)
	}
	if gitSkipped && !forceGit {
		fmt.Fprintln(c.stdout, "hint: re-run with --force-git to include skipped git repositories")
	}
}

func pluralItem(n int) string {
	if n == 1 {
		return "item"
	}
	return "items"
}
