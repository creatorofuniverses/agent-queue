// Package tmpclean plans and safely executes cleanup of /tmp inventory items.
package tmpclean

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
)

// ErrBadRequest marks invalid caller arguments (empty selection, paths outside the scan root).
var ErrBadRequest = errors.New("bad tmp clean request")

// PlanRequest selects which /tmp inventory items to plan for removal.
type PlanRequest struct {
	Orphans  bool     `json:"orphans,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	ForceGit bool     `json:"force_git,omitempty"`
}

// Target identifies a scanned /tmp item bound to its filesystem identity and freshness.
type Target struct {
	Path      string        `json:"path"`
	Dev       uint64        `json:"dev"`
	Ino       uint64        `json:"ino"`
	Bytes     uint64        `json:"bytes"`
	Inodes    uint64        `json:"inodes"`
	LastWrite time.Time     `json:"last_write"`
	Kind      tmpscan.Kind  `json:"type"`
	State     tmpscan.State `json:"state"`
	Explicit  bool          `json:"explicit,omitempty"`
}

// Skipped records an item that was not removed and why.
type Skipped struct {
	Path   string        `json:"path"`
	Bytes  uint64        `json:"bytes"`
	Inodes uint64        `json:"inodes"`
	Kind   tmpscan.Kind  `json:"type,omitempty"`
	State  tmpscan.State `json:"state,omitempty"`
	Reason string        `json:"reason"`
}

// Plan is the preview shown before confirmation or returned by --dry-run.
type Plan struct {
	ScannedAt   time.Time `json:"scanned_at"`
	Root        string    `json:"root"`
	Targets     []Target  `json:"targets"`
	Skipped     []Skipped `json:"skipped"`
	TotalBytes  uint64    `json:"total_bytes"`
	TotalInodes uint64    `json:"total_inodes"`
}

// ExecuteRequest carries the confirmed targets to remove.
type ExecuteRequest struct {
	Targets  []Target `json:"targets"`
	ForceGit bool     `json:"force_git,omitempty"`
}

// Removed records an item that was successfully deleted.
type Removed struct {
	Path   string `json:"path"`
	Bytes  uint64 `json:"bytes"`
	Inodes uint64 `json:"inodes"`
}

// Result summarizes what Execute removed and what it skipped on re-verification.
type Result struct {
	Removed     []Removed `json:"removed"`
	Skipped     []Skipped `json:"skipped"`
	FreedBytes  uint64    `json:"freed_bytes"`
	FreedInodes uint64    `json:"freed_inodes"`
}

// BuildPlan filters a fresh scan report into deletable targets and skipped items.
func BuildPlan(ctx context.Context, report tmpscan.Report, req PlanRequest) (Plan, error) {
	if !req.Orphans && len(req.Paths) == 0 {
		return Plan{}, fmt.Errorf("%w: specify --orphans or one or more paths", ErrBadRequest)
	}
	root := filepath.Clean(report.Root)
	rootPrefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)

	byPath := make(map[string]tmpscan.Item, len(report.Items))
	for _, it := range report.Items {
		byPath[it.Path] = it
	}

	explicit := make(map[string]bool, len(req.Paths))
	var explicitOrder []string
	for _, raw := range req.Paths {
		if raw == "" || !filepath.IsAbs(raw) {
			return Plan{}, fmt.Errorf("%w: path must be absolute: %q", ErrBadRequest, raw)
		}
		p := filepath.Clean(raw)
		if p == root || !strings.HasPrefix(p, rootPrefix) {
			return Plan{}, fmt.Errorf("%w: path %s is outside %s", ErrBadRequest, p, root)
		}
		if !explicit[p] {
			explicit[p] = true
			explicitOrder = append(explicitOrder, p)
		}
	}

	plan := Plan{
		ScannedAt: report.At,
		Root:      root,
		Targets:   []Target{},
		Skipped:   []Skipped{},
	}

	seen := make(map[string]bool)
	evaluate := func(item tmpscan.Item, isExplicit bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason := stateBlockReason(item, isExplicit); reason != "" {
			plan.Skipped = append(plan.Skipped, skippedFromItem(item, reason))
			return nil
		}
		if !req.ForceGit {
			if reason := checkItemGits(ctx, item.Path, item.Gits); reason != "" {
				plan.Skipped = append(plan.Skipped, skippedFromItem(item, reason))
				return nil
			}
		}
		plan.Targets = append(plan.Targets, Target{
			Path:      item.Path,
			Dev:       item.Dev,
			Ino:       item.Ino,
			Bytes:     item.Bytes,
			Inodes:    item.Inodes,
			LastWrite: item.LastWrite,
			Kind:      item.Kind,
			State:     item.State,
			Explicit:  isExplicit,
		})
		plan.TotalBytes += item.Bytes
		plan.TotalInodes += item.Inodes
		return nil
	}

	// Preserve report size ordering for items found in the inventory.
	for _, item := range report.Items {
		isExp := explicit[item.Path]
		if !isExp && (!req.Orphans || item.State != "orphan") {
			continue
		}
		seen[item.Path] = true
		if err := evaluate(item, isExp); err != nil {
			return Plan{}, err
		}
	}

	// Any explicitly requested path absent from the inventory is reported as skipped.
	for _, p := range explicitOrder {
		if seen[p] {
			continue
		}
		plan.Skipped = append(plan.Skipped, Skipped{
			Path:   p,
			Reason: "not found in inventory (missing, owned by another user, or not a top-level item)",
		})
	}

	return plan, nil
}

// Execute re-scans, re-verifies each target immediately before deletion, and removes it safely.
func Execute(ctx context.Context, scanOpts tmpscan.Options, req ExecuteRequest) (Result, error) {
	res := Result{
		Removed: []Removed{},
		Skipped: []Skipped{},
	}
	if len(req.Targets) == 0 {
		return res, nil
	}
	// Before deleting anything, inspect every same-UID process (not only agent/task
	// trees) so open files held by ordinary processes outside /tmp are protected.
	scanOpts.AllProcesses = true
	report, err := tmpscan.Scan(ctx, scanOpts)
	if err != nil {
		return Result{}, err
	}
	root := filepath.Clean(report.Root)
	rootPrefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
	mounts, err := tmpscan.MountPoints(scanOpts.ProcRoot, root)
	if err != nil {
		return Result{}, err
	}

	byPath := make(map[string]tmpscan.Item, len(report.Items))
	for _, it := range report.Items {
		byPath[it.Path] = it
	}

	seen := make(map[string]bool, len(req.Targets))
	for _, target := range req.Targets {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		p := filepath.Clean(target.Path)
		if seen[p] {
			continue
		}
		seen[p] = true
		if !filepath.IsAbs(p) || p == root || !strings.HasPrefix(p, rootPrefix) {
			res.Skipped = append(res.Skipped, Skipped{
				Path: target.Path, Bytes: target.Bytes, Inodes: target.Inodes,
				Kind: target.Kind, State: target.State,
				Reason: fmt.Sprintf("path is outside %s", root),
			})
			continue
		}

		item, ok := byPath[p]
		if !ok {
			res.Skipped = append(res.Skipped, Skipped{
				Path: p, Bytes: target.Bytes, Inodes: target.Inodes,
				Kind: target.Kind, State: target.State,
				Reason: "no longer present in inventory",
			})
			continue
		}
		if item.Dev != target.Dev || item.Ino != target.Ino {
			res.Skipped = append(res.Skipped, skippedFromItem(item, "replaced since confirmation"))
			continue
		}
		if item.LastWrite.After(target.LastWrite) {
			res.Skipped = append(res.Skipped, skippedFromItem(item, "modified since confirmation"))
			continue
		}
		if reason := stateBlockReason(item, target.Explicit); reason != "" {
			res.Skipped = append(res.Skipped, skippedFromItem(item, reason))
			continue
		}
		if !req.ForceGit {
			if reason := checkItemGits(ctx, item.Path, item.Gits); reason != "" {
				res.Skipped = append(res.Skipped, skippedFromItem(item, reason))
				continue
			}
		}

		if hasMountConflict(root, p, mounts) {
			res.Skipped = append(res.Skipped, skippedFromItem(item, "mount point on or inside path"))
			continue
		}

		if err := removeTarget(ctx, root, scanOpts.UID, target, item.Gits, req.ForceGit, mounts); err != nil {
			res.Skipped = append(res.Skipped, skippedFromItem(item, err.Error()))
			continue
		}
		res.Removed = append(res.Removed, Removed{
			Path:   p,
			Bytes:  item.Bytes,
			Inodes: item.Inodes,
		})
		res.FreedBytes += item.Bytes
		res.FreedInodes += item.Inodes
	}
	return res, nil
}

func stateBlockReason(item tmpscan.Item, explicit bool) string {
	switch item.State {
	case "aq_task":
		return "managed by aq task"
	case "in_use":
		if item.Partial {
			return "partial scan (treated as in_use)"
		}
		if len(item.PIDs) > 0 {
			pids := make([]string, len(item.PIDs))
			for i, pid := range item.PIDs {
				pids[i] = fmt.Sprintf("%d", pid)
			}
			return "in use by process (pid " + strings.Join(pids, ", ") + ")"
		}
		return "in use (active socket)"
	case "live":
		return "live Claude project scratchpad"
	case "orphan":
		return ""
	case "candidate", "recent":
		if explicit {
			return ""
		}
		return fmt.Sprintf("no longer orphan (state: %s)", item.State)
	default:
		return fmt.Sprintf("unsupported state: %s", item.State)
	}
}

func skippedFromItem(item tmpscan.Item, reason string) Skipped {
	return Skipped{
		Path:   item.Path,
		Bytes:  item.Bytes,
		Inodes: item.Inodes,
		Kind:   item.Kind,
		State:  item.State,
		Reason: reason,
	}
}

// hasMountConflict reports whether path itself, any descendant of path, or any
// ancestor strictly between scanRoot and path is an active mount point.
func hasMountConflict(scanRoot, path string, mounts map[string]bool) bool {
	if len(mounts) == 0 {
		return false
	}
	for cur := filepath.Clean(path); cur != scanRoot && strings.HasPrefix(cur, strings.TrimSuffix(scanRoot, string(filepath.Separator))+string(filepath.Separator)); cur = filepath.Dir(cur) {
		if mounts[cur] {
			return true
		}
	}
	prefix := strings.TrimSuffix(path, string(filepath.Separator)) + string(filepath.Separator)
	for mp := range mounts {
		if strings.HasPrefix(mp, prefix) {
			return true
		}
	}
	return false
}

// removeTarget validates filesystem identity through open directory descriptors
// and removes the target without following symlinks, crossing mounts, or escaping the scan root.
func removeTarget(ctx context.Context, scanRoot string, uid int, target Target, gits []string, forceGit bool, mounts map[string]bool) error {
	rel, err := filepath.Rel(scanRoot, target.Path)
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}
	parts := strings.Split(rel, string(filepath.Separator))

	rootDir, err := os.OpenRoot(scanRoot)
	if err != nil {
		return fmt.Errorf("open scan root: %w", err)
	}
	defer rootDir.Close()

	var parentRoot *os.Root
	var entryName string
	var cleanupEmptyParent func()

	switch {
	case len(parts) == 1 && parts[0] != "" && parts[0] != "." && parts[0] != "..":
		parentRoot = rootDir
		entryName = parts[0]
	case len(parts) == 3 && parts[0] == fmt.Sprintf("claude-%d", uid):
		claudeRoot, err := openOwnedDir(rootDir, parts[0], uid)
		if err != nil {
			return err
		}
		defer claudeRoot.Close()
		projRoot, err := openDirNoSymlink(claudeRoot, parts[1])
		if err != nil {
			return err
		}
		defer projRoot.Close()
		parentRoot = projRoot
		entryName = parts[2]
		projectName := parts[1]
		cleanupEmptyParent = func() { _ = claudeRoot.Remove(projectName) }
	default:
		return fmt.Errorf("unsupported target path: %s", target.Path)
	}

	st, err := verifyEntry(parentRoot, entryName, target.Dev, target.Ino, uid)
	if err != nil {
		return err
	}

	if !st.IsDir() {
		if err := parentRoot.Remove(entryName); err != nil {
			return fmt.Errorf("remove entry: %w", err)
		}
		return nil
	}

	// Collect external main repositories for any linked worktrees before removal.
	rootMainRepo, nestedMainRepos := collectLinkedWorktrees(ctx, target.Path, gits)

	if rootMainRepo != "" {
		// Try git worktree remove first so the main repository drops its worktree record.
		if err := gitWorktreeRemove(ctx, rootMainRepo, target.Path, forceGit); err == nil {
			if _, statErr := parentRoot.Lstat(entryName); errors.Is(statErr, fs.ErrNotExist) {
				if cleanupEmptyParent != nil {
					cleanupEmptyParent()
				}
				return nil
			}
		} else {
			// Restore u+rwx inside the verified directory and retry once before falling back.
			if rerr := restoreOwnedPerms(parentRoot, entryName, target.Dev, target.Ino, uid, target.Path, mounts); rerr == nil {
				if err := gitWorktreeRemove(ctx, rootMainRepo, target.Path, forceGit); err == nil {
					if _, statErr := parentRoot.Lstat(entryName); errors.Is(statErr, fs.ErrNotExist) {
						if cleanupEmptyParent != nil {
							cleanupEmptyParent()
						}
						return nil
					}
				}
			}
			// If git could not remove it (e.g. unregistered worktree), record for prune and remove via fd.
			if !slices.Contains(nestedMainRepos, rootMainRepo) {
				nestedMainRepos = append(nestedMainRepos, rootMainRepo)
			}
		}
	}

	if err := removeDirFD(parentRoot, entryName, target.Dev, target.Ino, uid, target.Path, mounts); err != nil {
		return err
	}
	for _, repo := range nestedMainRepos {
		_ = gitWorktreePrune(ctx, repo)
	}
	if cleanupEmptyParent != nil {
		cleanupEmptyParent()
	}
	return nil
}

func verifyEntry(parent *os.Root, name string, wantDev, wantIno uint64, uid int) (fs.FileInfo, error) {
	st, err := parent.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("already removed")
		}
		return nil, fmt.Errorf("stat entry: %w", err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("cannot read entry ownership")
	}
	if uint64(sys.Dev) != wantDev || uint64(sys.Ino) != wantIno {
		return nil, errors.New("replaced before removal")
	}
	if int(sys.Uid) != uid {
		return nil, errors.New("not owned by current user")
	}
	return st, nil
}

func openOwnedDir(parent *os.Root, name string, uid int) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 || !before.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", name)
	}
	sys, ok := before.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != uid {
		return nil, fmt.Errorf("%s is owned by another user", name)
	}
	r, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := r.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		r.Close()
		return nil, fmt.Errorf("%s changed while opening", name)
	}
	return r, nil
}

func openDirNoSymlink(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode()&fs.ModeSymlink != 0 || !before.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", name)
	}
	r, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := r.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		r.Close()
		return nil, fmt.Errorf("%s changed while opening", name)
	}
	return r, nil
}

func openVerifiedDir(parent *os.Root, name string, wantDev, wantIno uint64, uid int) (*os.Root, fs.FileInfo, error) {
	st, err := verifyEntry(parent, name, wantDev, wantIno, uid)
	if err != nil {
		return nil, nil, err
	}
	if !st.IsDir() {
		return nil, nil, errors.New("replaced by non-directory")
	}
	r, err := parent.OpenRoot(name)
	if errors.Is(err, fs.ErrPermission) {
		if _, verr := verifyEntry(parent, name, wantDev, wantIno, uid); verr != nil {
			return nil, nil, verr
		}
		if cerr := parent.Chmod(name, st.Mode().Perm()|0o700); cerr != nil {
			return nil, nil, fmt.Errorf("chmod directory: %w", cerr)
		}
		r, err = parent.OpenRoot(name)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open directory: %w", err)
	}
	after, err := r.Stat(".")
	if err != nil {
		r.Close()
		return nil, nil, fmt.Errorf("stat opened directory: %w", err)
	}
	sys, ok := after.Sys().(*syscall.Stat_t)
	if !ok || !os.SameFile(st, after) || uint64(sys.Dev) != wantDev || uint64(sys.Ino) != wantIno || int(sys.Uid) != uid {
		r.Close()
		return nil, nil, errors.New("replaced while opening")
	}
	return r, after, nil
}

func restoreOwnedPerms(parent *os.Root, name string, wantDev, wantIno uint64, uid int, absPath string, mounts map[string]bool) error {
	r, after, err := openVerifiedDir(parent, name, wantDev, wantIno, uid)
	if err != nil {
		return err
	}
	defer r.Close()
	if after.Mode().Perm()&0o700 != 0o700 {
		_ = r.Chmod(".", after.Mode().Perm()|0o700)
	}
	return chmodTree(r, ".", wantDev, uid, absPath, mounts)
}

// removeDirFD empties the verified directory through its own fd without crossing
// mount boundaries, then unlinks the empty directory.
func removeDirFD(parent *os.Root, name string, wantDev, wantIno uint64, uid int, absPath string, mounts map[string]bool) error {
	if mounts[absPath] {
		return fmt.Errorf("nested mount point at %s", absPath)
	}
	r, after, err := openVerifiedDir(parent, name, wantDev, wantIno, uid)
	if err != nil {
		return err
	}
	if after.Mode().Perm()&0o700 != 0o700 {
		_ = r.Chmod(".", after.Mode().Perm()|0o700)
	}
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		r.Close()
		return fmt.Errorf("read directory: %w", err)
	}
	for _, entry := range entries {
		if err := removeTreeNoCrossMount(r, entry.Name(), wantDev, uid, absPath, mounts); err != nil {
			r.Close()
			return fmt.Errorf("remove %s: %w", entry.Name(), err)
		}
	}
	if err := r.Close(); err != nil {
		return err
	}
	if _, err := verifyEntry(parent, name, wantDev, wantIno, uid); err != nil {
		return err
	}
	if err := parent.Remove(name); err != nil {
		return fmt.Errorf("remove directory: %w", err)
	}
	return nil
}

// removeTreeNoCrossMount recursively removes rel inside r without descending into
// symlinks, cross-device mounts, or same-device bind mounts listed in mounts.
func removeTreeNoCrossMount(r *os.Root, rel string, wantDev uint64, uid int, absParent string, mounts map[string]bool) error {
	info, err := r.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read device for %s", rel)
	}
	absPath := filepath.Join(absParent, rel)
	if uint64(sys.Dev) != wantDev || mounts[absPath] {
		return fmt.Errorf("nested mount point at %s", absPath)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return r.Remove(rel)
	}
	if int(sys.Uid) == uid && info.Mode().Perm()&0o700 != 0o700 {
		_ = r.Chmod(rel, info.Mode().Perm()|0o700)
	}
	sub, err := r.OpenRoot(rel)
	if err != nil {
		return err
	}
	subInfo, err := sub.Stat(".")
	if err != nil {
		sub.Close()
		return err
	}
	subSys, ok := subInfo.Sys().(*syscall.Stat_t)
	if !ok || !os.SameFile(info, subInfo) || uint64(subSys.Dev) != wantDev {
		sub.Close()
		return fmt.Errorf("replaced or mounted while opening %s", absPath)
	}
	entries, err := fs.ReadDir(sub.FS(), ".")
	if err != nil {
		sub.Close()
		return err
	}
	for _, entry := range entries {
		if err := removeTreeNoCrossMount(sub, entry.Name(), wantDev, uid, absPath, mounts); err != nil {
			sub.Close()
			return err
		}
	}
	if err := sub.Close(); err != nil {
		return err
	}
	return r.Remove(rel)
}

func chmodTree(r *os.Root, path string, wantDev uint64, uid int, absBase string, mounts map[string]bool) error {
	return fs.WalkDir(r.FS(), path, func(p string, de fs.DirEntry, werr error) error {
		if de == nil || !de.IsDir() {
			return nil
		}
		absPath := absBase
		if p != "." {
			absPath = filepath.Join(absBase, filepath.FromSlash(p))
		}
		if mounts[absPath] {
			return fs.SkipDir
		}
		info, ierr := de.Info()
		if ierr != nil {
			return nil
		}
		sys, ok := info.Sys().(*syscall.Stat_t)
		if !ok || uint64(sys.Dev) != wantDev {
			return fs.SkipDir
		}
		if int(sys.Uid) == uid && info.Mode().Perm()&0o700 != 0o700 {
			_ = r.Chmod(p, info.Mode().Perm()|0o700)
			if werr != nil && p != path {
				_ = chmodTree(r, p, wantDev, uid, absBase, mounts)
				return fs.SkipDir
			}
		}
		return nil
	})
}
