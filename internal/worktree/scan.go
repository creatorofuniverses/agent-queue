package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

func (opts *ScanOptions) defaults() {
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	if opts.ProcRoot == "" {
		opts.ProcRoot = "/proc"
	}
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = 7 * 24 * time.Hour
	}
	if opts.ScanBudget <= 0 {
		opts.ScanBudget = 60 * time.Second
		if opts.MeasureSize {
			opts.ScanBudget = 2 * time.Minute
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
}

func scanWorkers() int {
	return min(max(runtime.GOMAXPROCS(0), 4), 16)
}

func (r *Report) incomplete(reason string) {
	r.Complete = false
	if r.IncompleteReason == "" {
		r.IncompleteReason = reason
	}
}

// Scan inventories linked worktrees under the configured discovery sources.
func Scan(ctx context.Context, opts ScanOptions) (Report, error) {
	return scan(ctx, opts, "", nil)
}

func scan(parent context.Context, opts ScanOptions, onlyPath string, scope *repository) (Report, error) {
	opts.defaults()
	report := Report{At: opts.Now(), Repos: []string{}, Items: []Item{}, Complete: true,
		Sized: opts.MeasureSize, home: opts.Home, repositories: map[string]branchPolicy{}}
	ctx, cancel := context.WithTimeout(parent, opts.ScanBudget)
	defer cancel()
	err := scanRepos(parent, ctx, opts, onlyPath, scope, &report)
	switch {
	case parent.Err() != nil:
		report.incomplete("scan cancelled")
		return report, parent.Err()
	case ctx.Err() != nil:
		report.Complete = false
		report.IncompleteReason = "scan budget exceeded"
		return report, nil
	default:
		return report, err
	}
}

func scanRepos(parent, ctx context.Context, opts ScanOptions, onlyPath string, scope *repository, report *Report) error {
	var repos []repository
	if scope != nil {
		repos = []repository{*scope}
	} else {
		var err error
		repos, err = discover(ctx, opts, report)
		if err != nil || len(repos) == 0 {
			return err
		}
	}
	var mounts map[string]bool
	var err error
	if opts.StrictProc || opts.MeasureSize {
		mounts, err = tmpscan.MountPoints(opts.ProcRoot, "/")
		if err != nil {
			report.incomplete("mount inspection failed")
			return err
		}
	}
	consumersApplied := false
	defer func() {
		if !consumersApplied {
			for i := range report.Items {
				report.Items[i].State = StateUnknown
				report.Items[i].Detail = "consumer inspection incomplete"
			}
		}
	}()
	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		entries, err := listWorktrees(ctx, repo.common)
		if err != nil {
			report.incomplete(fmt.Sprintf("cannot list worktrees in %q", repo.path))
			continue
		}
		repo.path = entries[0].Path
		if repo.main != "" {
			repo.path = repo.main
		}
		report.Repos = append(report.Repos, repo.path)
		var candidates []registryEntry
		for _, entry := range entries[1:] {
			if !entry.bare && (onlyPath == "" || entry.Path == onlyPath) {
				candidates = append(candidates, entry)
			}
		}
		registry, err := adminRegistrations(ctx, repo.common)
		if err != nil {
			report.incomplete(fmt.Sprintf("cannot fully inspect worktree registry in %q", repo.path))
		}
		m := readMetadata(ctx, repo.common, entries, candidates)
		report.repositories[repo.common] = m.policy
		items := scanItems(ctx, candidates, inspection{
			opts: opts, at: report.At, repo: repo, registry: registry, metadata: m,
			mounts: mounts,
		})
		report.Items = append(report.Items, items...)
	}
	consumerCtx := ctx
	var cancelConsumers context.CancelFunc
	if err := ctx.Err(); err != nil {
		// Strict scans (clean planning/execution) fail closed on budget expiry.
		// Read-only inventory still tags already-scanned worktrees with live
		// consumers using a short bounded reserve so a partial timeout does not
		// hide real states behind "unknown".
		if opts.StrictProc || parent.Err() != nil || len(report.Items) == 0 {
			return err
		}
		consumerCtx, cancelConsumers = context.WithTimeout(parent, 5*time.Second)
		defer cancelConsumers()
	}
	// Read consumer evidence after Git and structural inspection so verification
	// sees processes, mounts and aq tasks started during the walk.
	c, err := readConsumers(consumerCtx, opts)
	if err != nil {
		report.incomplete("consumer inspection failed")
		return err
	}
	for i := range report.Items {
		if c.apply(&report.Items[i]) {
			report.Items[i].State = StateInUse
			report.Items[i].Detail = ""
		}
		switch report.Items[i].State {
		case StateStale:
			report.StaleCount++
			report.StaleBytes += report.Items[i].Bytes
		case StatePrunable:
			report.PrunableCount++
		}
	}
	consumersApplied = true
	slices.Sort(report.Repos)
	slices.SortFunc(report.Items, func(a, b Item) int {
		if cmp := strings.Compare(a.Path, b.Path); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.CommonDir, b.CommonDir)
	})
	return ctx.Err()
}

type inspection struct {
	opts     ScanOptions
	at       time.Time
	repo     repository
	registry map[string][]string
	metadata repoMetadata
	mounts   map[string]bool
}

func scanItems(ctx context.Context, entries []registryEntry, inspect inspection) []Item {
	items := make([]Item, len(entries))
	var workers sync.WaitGroup
	jobs := make(chan int)
	for range min(scanWorkers(), len(entries)) {
		workers.Go(func() {
			for i := range jobs {
				items[i] = inspect.item(ctx, entries[i].Item)
			}
		})
	}
dispatch:
	for i := range entries {
		select {
		case <-ctx.Done():
			break dispatch
		case jobs <- i:
		}
	}
	close(jobs)
	workers.Wait()
	return slices.DeleteFunc(items, func(item Item) bool { return item.Path == "" })
}

func (s inspection) item(ctx context.Context, item Item) Item {
	item.Repo, item.CommonDir = s.repo.path, s.repo.common
	unknown := func(reason string) Item {
		item.State, item.Detail = StateUnknown, reason
		return item
	}

	ids := s.registry[item.Path]
	if len(ids) != 1 {
		return unknown("worktree registration is missing or ambiguous")
	}
	item.AdminID = ids[0]
	admin := filepath.Join(s.repo.common, "worktrees", item.AdminID)
	if err := verifyCommon(admin, s.repo.common); err != nil {
		return unknown("worktree registration has invalid common directory")
	}
	if cleaned, err := canonicalPath(item.Path); err != nil || cleaned != item.Path {
		return unknown("cannot verify canonical worktree path")
	}
	info, err := os.Lstat(item.Path)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case err != nil && !missing:
		return unknown("cannot inspect worktree directory")
	case !missing:
		if !info.IsDir() || !owned(info) || !verifyGitfile(item.Path, admin) {
			return unknown("worktree is untrusted or has no reciprocal registration")
		}
		stat := info.Sys().(*syscall.Stat_t)
		item.Dev, item.Ino = uint64(stat.Dev), uint64(stat.Ino)
		item.LastActive = info.ModTime()
	}

	item.LastActive = latest(item.LastActive, s.metadata.commits[item.Head])
	for _, name := range []string{"HEAD", "index"} {
		info, err := os.Lstat(filepath.Join(admin, name))
		switch {
		case name == "index" && errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil || !info.Mode().IsRegular() || !owned(info):
			return unknown("cannot trust worktree HEAD or index")
		default:
			item.LastActive = latest(item.LastActive, info.ModTime())
		}
	}

	item.InProgressOp, err = inProgress(admin)
	if err != nil {
		return unknown("cannot inspect Git operations")
	}
	if s.metadata.stashErr != "" {
		return unknown(s.metadata.stashErr)
	}
	item.Stashed = s.metadata.stashNames[item.Branch] || s.metadata.stashHeads[item.Head]
	reach := s.metadata.reach[item.Head]
	switch {
	case unborn(item.Head):
		item.Unpushed = true
	case !oid(item.Head) || reach.err != nil || s.metadata.commitErr != nil:
		return unknown("cannot verify commit metadata or reachability")
	case item.Detached:
		item.Unpushed = !reach.durable
	default:
		item.Merged = reach.merged(item.Branch)
		item.Unpushed = !item.Merged && !reach.remote
	}

	if missing {
		if item.InProgressOp || item.Detached && item.Unpushed || !cleanPrivateIndex(ctx, item, admin) {
			return unknown("missing worktree has recoverable or unverifiable Git state")
		}
		if item.Locked {
			item.State = StateLocked
		} else if item.Prunable {
			item.State = StatePrunable
		} else {
			return unknown("directory is missing but Git did not mark it prunable")
		}
		return item
	}

	flags, links, err := indexFlags(ctx, item.Path)
	if err != nil {
		return unknown("git ls-files failed")
	}
	if hasMount(item.Path, s.mounts) {
		return unknown(errMount.Error())
	}
	status, err := runGit(ctx, queryTimeout, "", "-C", item.Path, "status", "--porcelain=v1",
		"--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return unknown("git status failed")
	}
	if s.opts.StrictProc || s.opts.MeasureSize {
		err := inspectStructure(ctx, &item, links, s.mounts, s.opts.MeasureSize)
		if err != nil {
			item.Partial = errors.Is(err, errStructure)
			return unknown(err.Error())
		}
	}
	item.Dirty = status != "" || flags || item.InProgressOp || item.Stashed
	switch {
	case item.Locked:
		item.State = StateLocked
	case item.Dirty:
		item.State = StateDirty
		switch {
		case item.InProgressOp:
			item.Detail = "git operation in progress"
		case flags:
			item.Detail = "index has assume-unchanged or skip-worktree entries"
		case item.Stashed:
			item.Detail = "stashed changes"
		}
	case item.Unpushed:
		item.State = StateUnpushed
		if unborn(item.Head) {
			item.Detail = "unborn branch"
		} else if item.Detached {
			item.Detail = "unreachable detached HEAD"
		}
	case item.LastActive.IsZero() || s.at.Sub(item.LastActive) < s.opts.StaleAfter:
		item.State = StateRecent
	default:
		item.State = StateStale
	}
	return item
}

func verifyCommon(admin, common string) error {
	path := filepath.Join(admin, "commondir")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return errors.New("invalid commondir file")
	}
	value, err := readSmall(path)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(gitPath(admin, value))
	if err != nil || resolved != common {
		return errors.New("commondir mismatch")
	}
	return nil
}

func verifyGitfile(path, admin string) bool {
	marker := filepath.Join(path, ".git")
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return false
	}
	value, err := readSmall(marker)
	if err != nil {
		return false
	}
	value, ok := strings.CutPrefix(value, "gitdir: ")
	if !ok {
		return false
	}
	resolved, err := filepath.EvalSymlinks(gitPath(path, value))
	return err == nil && resolved == admin
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func inProgress(admin string) (bool, error) {
	for _, name := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"BISECT_LOG", "rebase-merge", "rebase-apply", "sequencer"} {
		_, err := os.Lstat(filepath.Join(admin, name))
		if !errors.Is(err, fs.ErrNotExist) {
			return err == nil, err
		}
	}
	return false, nil
}

func cleanPrivateIndex(ctx context.Context, item Item, admin string) bool {
	index := filepath.Join(admin, "index")
	if _, err := os.Lstat(index); errors.Is(err, fs.ErrNotExist) {
		return true
	} else if err != nil || unborn(item.Head) {
		return false
	}
	_, err := runGit(ctx, queryTimeout, index, "--git-dir", item.CommonDir,
		"diff-index", "--cached", "--quiet", item.Head, "--")
	return err == nil
}

func indexFlags(ctx context.Context, path string) (bool, map[string]bool, error) {
	out, err := runGit(ctx, queryTimeout, "", "-C", path, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return false, nil, err
	}
	flags := false
	var links map[string]bool
	for record := range strings.SplitSeq(out, "\x00") {
		if len(record) < 2 {
			continue
		}
		tag := record[0]
		flags = flags || tag == 'S' || tag >= 'a' && tag <= 'z'
		if strings.HasPrefix(record[2:], "160000 ") {
			_, rel, ok := strings.Cut(record, "\t")
			if ok && filepath.IsLocal(rel) {
				if links == nil {
					links = make(map[string]bool)
				}
				links[filepath.Join(path, rel)] = true
			}
		}
	}
	return flags, links, nil
}
