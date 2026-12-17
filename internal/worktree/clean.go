package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

// BuildPlan selects targets from a cleanup scan. Callers must acquire the
// consumer and structural evidence by scanning with StrictProc enabled.
func BuildPlan(report Report, req PlanRequest, defaultDeleteBranch bool) (Plan, error) {
	plan := Plan{At: report.At, DeleteBranch: defaultDeleteBranch, Sized: report.Sized,
		Targets: []Target{}, Skipped: []Skipped{}}
	if req.DeleteBranch != nil {
		plan.DeleteBranch = *req.DeleteBranch
	}
	if !req.Stale && !req.Prunable && len(req.Paths) == 0 {
		return plan, fmt.Errorf("%w: select worktrees by path, --stale, or --prunable", ErrBadRequest)
	}
	if (req.Stale || req.Prunable) && !report.Complete {
		return plan, fmt.Errorf("%w: bulk cleanup requires a complete scan", ErrBadRequest)
	}
	var filter string
	if req.Repo != "" {
		raw, err := expandPath(req.Repo, report.home)
		if err != nil {
			return plan, err
		}
		filter, err = canonicalPath(raw)
		if err != nil {
			return plan, fmt.Errorf("%w: cannot resolve repository path %q: %v", ErrBadRequest, req.Repo, err)
		}
		if report.repoFilter != "" && report.repoFilter != filter {
			return plan, fmt.Errorf("%w: repository filter does not match the scan", ErrBadRequest)
		}
	}
	inScope := func(item Item) bool {
		return filter == "" || report.repoFilter == filter || item.Repo == filter || item.CommonDir == filter
	}
	matches := map[string][]Item{}
	for _, item := range report.Items {
		if inScope(item) {
			matches[item.Path] = append(matches[item.Path], item)
		}
	}

	selected := map[string]bool{}
	selectItem := func(item Item, explicit bool) {
		selected[item.Path] = true
		if item.AdminID == "" || item.Path == item.Repo {
			plan.Skipped = append(plan.Skipped, skip(item, "worktree registration could not be verified"))
			return
		}
		force := explicit && req.Force && forceState(item.State)
		if item.State != StateStale && item.State != StatePrunable &&
			!(item.State == StateRecent && explicit) && !force {
			reason := item.Detail
			if reason == "" {
				reason = string(item.State)
			}
			if explicit && forceState(item.State) {
				reason += "; explicit --force is required"
			}
			plan.Skipped = append(plan.Skipped, skip(item, reason))
			return
		}
		policy, havePolicy := report.repositories[item.CommonDir]
		deleteBranch := plan.DeleteBranch && havePolicy && item.Branch != "" && item.Merged &&
			!policy.protected[item.Branch] && policy.checkouts[item.Branch] == 1
		plan.Targets = append(plan.Targets, Target{
			Path: item.Path, Repo: item.Repo, CommonDir: item.CommonDir, AdminID: item.AdminID,
			Branch: item.Branch, Head: item.Head, State: item.State, Dirty: item.Dirty,
			Stashed: item.Stashed, Unpushed: item.Unpushed, Locked: item.Locked, InProgressOp: item.InProgressOp,
			LastActive: item.LastActive, Bytes: item.Bytes, Sized: item.Sized, Dev: item.Dev, Ino: item.Ino,
			Explicit: explicit, AllowForce: force, DeleteBranch: deleteBranch,
		})
		plan.TotalBytes += item.Bytes
	}
	for _, path := range req.Paths {
		raw, err := expandPath(path, report.home)
		if err != nil {
			return plan, err
		}
		canonical, canonicalErr := canonicalPath(raw)
		if canonicalErr == nil {
			path = canonical
		} else {
			path = raw
		}
		if selected[path] {
			continue
		}
		items := matches[path]
		switch {
		case canonicalErr != nil:
			plan.Skipped = append(plan.Skipped, Skipped{Path: path, State: StateUnknown, Reason: "cannot canonicalize worktree path"})
		case len(items) > 1:
			plan.Skipped = append(plan.Skipped, Skipped{Path: path, State: StateUnknown, Reason: "ambiguous worktree registration"})
		case len(items) == 0:
			plan.Skipped = append(plan.Skipped, Skipped{Path: path, State: StateUnknown, Reason: "no verified linked worktree at this path"})
		case items[0].Dev == 0 && items[0].Ino == 0 && !report.Complete && filter == "" && report.repoFilter == "":
			plan.Skipped = append(plan.Skipped, Skipped{Path: path, State: StateUnknown, Reason: "missing path cannot be resolved from an incomplete scan"})
		default:
			selectItem(items[0], true)
		}
		selected[path] = true
	}
	for _, item := range report.Items {
		if !inScope(item) || selected[item.Path] || !(req.Stale && item.State == StateStale || req.Prunable && item.State == StatePrunable) {
			continue
		}
		if len(matches[item.Path]) > 1 {
			item.State = StateUnknown
			plan.Skipped = append(plan.Skipped, skip(item, "ambiguous worktree registration"))
			selected[item.Path] = true
			continue
		}
		selectItem(item, false)
	}
	return plan, nil
}

func skip(item Item, reason string) Skipped {
	return Skipped{Path: item.Path, Repo: item.Repo, Branch: item.Branch, State: item.State, Reason: reason}
}

func forceState(state State) bool {
	return state == StateDirty || state == StateUnpushed || state == StateLocked
}

func validateExecute(req ExecuteRequest) error {
	if len(req.Targets) == 0 {
		return fmt.Errorf("%w: no cleanup targets", ErrBadRequest)
	}
	for _, t := range req.Targets {
		if !cleanAbsolute(t.Path) || !cleanAbsolute(t.CommonDir) || !filepath.IsLocal(t.AdminID) ||
			t.AdminID != filepath.Base(t.AdminID) || strings.ContainsRune(t.AdminID, 0) {
			return fmt.Errorf("%w: invalid worktree identity for %q", ErrBadRequest, t.Path)
		}
		switch t.State {
		case StateRecent:
			if !t.Explicit {
				return fmt.Errorf("%w: recent worktrees must be selected explicitly", ErrBadRequest)
			}
		case StateDirty, StateUnpushed, StateLocked:
			if !t.Explicit || !t.AllowForce {
				return fmt.Errorf("%w: %s worktrees require explicit force", ErrBadRequest, t.State)
			}
		case StateStale, StatePrunable:
		default:
			return fmt.Errorf("%w: cannot remove worktree in state %q", ErrBadRequest, t.State)
		}
		if t.AllowForce && (!t.Explicit || !forceState(t.State)) {
			return fmt.Errorf("%w: force is invalid for this target", ErrBadRequest)
		}
		missing := t.Dev == 0 && t.Ino == 0
		if (t.Dev == 0) != (t.Ino == 0) || t.State == StatePrunable && !missing ||
			t.State != StatePrunable && t.State != StateLocked && missing {
			return fmt.Errorf("%w: invalid device and inode for %q", ErrBadRequest, t.Path)
		}
	}
	return nil
}

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsRune(path, 0)
}

// Execute rechecks each target before invoking Git. The daemon serializes this
// call with other cleanup operations.
func Execute(ctx context.Context, opts ScanOptions, req ExecuteRequest) (Result, error) {
	result := Result{Removed: []Removed{}, Skipped: []Skipped{}, PartialFailures: []PartialFailure{}}
	if err := validateExecute(req); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	opts.StrictProc, opts.MeasureSize = true, true
	if _, err := tmpscan.MountPoints(opts.ProcRoot, "/"); err != nil {
		return result, err
	}
	for _, target := range req.Targets {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		current, mounts, err := verifyTarget(ctx, opts, target)
		if err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			fallback := Item{Path: target.Path, Repo: target.Repo, Branch: target.Branch, State: StateUnknown}
			if current.Path != "" {
				fallback = current
			}
			result.Skipped = append(result.Skipped, skip(fallback, err.Error()))
			continue
		}

		if err := ctx.Err(); err != nil {
			return result, err
		}
		if target.Dev != 0 {
			if err := makeDirsWritable(ctx, current.Path, target.Dev, target.Ino, mounts); err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				result.Skipped = append(result.Skipped, skip(current, err.Error()))
				continue
			}
		}
		args := []string{"--git-dir", current.CommonDir, "worktree", "remove"}
		if target.AllowForce {
			args = append(args, "--force")
			if target.Locked {
				args = append(args, "--force")
			}
		}
		admin := filepath.Join(current.CommonDir, "worktrees", current.AdminID)
		_, err = runGit(ctx, removeTimeout, "", append(args, "--", current.Path)...)
		dirExists, adminExists := mightExist(current.Path), mightExist(admin)
		if err != nil || dirExists || adminExists {
			if err == nil {
				err = errors.New("Git returned success but the worktree directory or registration remains")
			}
			result.PartialFailures = append(result.PartialFailures, PartialFailure{
				Path: current.Path, Repo: current.Repo, Branch: current.Branch, Error: err.Error(),
				DirExists: dirExists, AdminExists: adminExists,
			})
			continue
		}
		removed := Removed{
			Path: current.Path, Repo: current.Repo, Branch: current.Branch,
			Pruned: target.Dev == 0, Bytes: current.Bytes, Sized: current.Sized,
		}
		if target.DeleteBranch {
			removed.BranchDeleted = deleteMergedBranch(ctx, target)
		}
		if current.Sized {
			result.FreedBytes += current.Bytes
			result.Sized = true
		}
		result.Removed = append(result.Removed, removed)
	}
	return result, ctx.Err()
}

func mightExist(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func verifyTarget(ctx context.Context, opts ScanOptions, t Target) (Item, map[string]bool, error) {
	dir, err := filepath.EvalSymlinks(t.CommonDir)
	if err != nil || dir != t.CommonDir || !ownedDir(dir) {
		return Item{}, nil, errors.New("repository common directory changed or is untrusted")
	}
	out, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || strings.TrimSuffix(out, "\n") != dir {
		return Item{}, nil, errors.New("cannot verify repository common directory")
	}
	repo := repository{path: dir, common: dir}
	// Git may display the common directory for a separate-git-dir checkout.
	// Keep the plan's display path only when its gitfile still points there.
	if cleanAbsolute(t.Repo) && ownedDir(t.Repo) && verifyGitfile(t.Repo, dir) {
		repo.main = t.Repo
	}
	report, err := scan(ctx, opts, t.Path, &repo)
	if err != nil {
		return Item{}, nil, err
	}
	if !report.Complete {
		return Item{}, nil, errors.New(report.IncompleteReason)
	}
	if len(report.Items) != 1 {
		return Item{}, nil, errors.New("worktree registration changed or disappeared")
	}
	current := report.Items[0]
	if current.State == StateUnknown || current.State == StateInUse {
		if current.Detail != "" {
			return current, nil, errors.New(current.Detail)
		}
		return current, nil, fmt.Errorf("worktree is %s", current.State)
	}
	if current.CommonDir != t.CommonDir || current.AdminID != t.AdminID ||
		current.State != t.State || current.Dirty != t.Dirty || current.Stashed != t.Stashed ||
		current.Unpushed != t.Unpushed || current.Locked != t.Locked || current.InProgressOp != t.InProgressOp ||
		current.Branch != t.Branch || current.Head != t.Head || current.LastActive.After(t.LastActive) {
		return current, nil, errors.New("worktree changed since planning")
	}
	info, err := os.Lstat(t.Path)
	if t.Dev == 0 {
		if !errors.Is(err, fs.ErrNotExist) {
			return current, nil, errors.New("worktree directory is no longer missing")
		}
	} else {
		if err != nil || !info.IsDir() || !owned(info) {
			return current, nil, errors.New("worktree directory changed or is untrusted")
		}
		st := info.Sys().(*syscall.Stat_t)
		if current.Dev != t.Dev || current.Ino != t.Ino || uint64(st.Dev) != t.Dev || uint64(st.Ino) != t.Ino {
			return current, nil, errors.New("worktree directory identity changed")
		}
	}
	mounts, err := tmpscan.MountPoints(opts.ProcRoot, "/")
	if err != nil {
		return current, nil, err
	}
	if hasMount(t.Path, mounts) {
		return current, nil, errMount
	}
	return current, mounts, nil
}

func deleteMergedBranch(ctx context.Context, t Target) bool {
	if t.Branch == "" || !oid(t.Head) || unborn(t.Head) || !ownedDir(t.CommonDir) {
		return false
	}
	refs, protected, err := integrationRefs(ctx, t.CommonDir)
	if err != nil || protected[t.Branch] {
		return false
	}
	branchRef := "refs/heads/" + t.Branch
	if _, err := git(ctx, t.CommonDir, "symbolic-ref", "--quiet", branchRef); err == nil || !gitExit(err, 1) {
		return false
	}
	branch, err := git(ctx, t.CommonDir, "rev-parse", "--verify", branchRef)
	if err != nil || strings.TrimSuffix(branch, "\n") != t.Head {
		return false
	}
	witnesses, err := ancestry(ctx, t.CommonDir, t.Head, refs)
	if err != nil || !(reachability{witnesses: witnesses}).merged(t.Branch) {
		return false
	}
	entries, err := listWorktrees(ctx, t.CommonDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Branch == t.Branch {
			return false
		}
	}
	_, err = git(ctx, t.CommonDir, "branch", "-d", "--", t.Branch)
	return err == nil
}
