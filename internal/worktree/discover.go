package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var errNotRepo = errors.New("not a same-UID Git repository")

func owned(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

func expandPath(path, home string) (string, error) {
	switch {
	case path == "" || strings.ContainsRune(path, 0):
		return "", fmt.Errorf("%w: invalid path", ErrBadRequest)
	case path == "~":
		if home == "" {
			return "", fmt.Errorf("%w: home directory is unavailable", ErrBadRequest)
		}
		return home, nil
	case strings.HasPrefix(path, "~/"):
		if home == "" {
			return "", fmt.Errorf("%w: home directory is unavailable", ErrBadRequest)
		}
		rest := strings.TrimPrefix(path, "~/")
		if rest == "" {
			return home, nil
		}
		return joinRaw(home, rest), nil
	case strings.HasPrefix(path, "~"):
		return "", fmt.Errorf("%w: named home directories are unsupported", ErrBadRequest)
	case filepath.IsAbs(path):
		return path, nil
	default:
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return joinRaw(cwd, path), nil
	}
}

// joinRaw joins base and rel without lexically cleaning ".." segments so
// symlinks are resolved before parent traversal.
func joinRaw(base, rel string) string {
	if base == "/" {
		return "/" + rel
	}
	return strings.TrimRight(base, "/") + "/" + rel
}

// canonicalPath resolves symlinks component-by-component before handling "..",
// preserving trailing nonexistent components only when no ".." follows them.
func canonicalPath(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("cannot canonicalize %q", path)
	}
	const maxLinks = 40
	cur := "/"
	isDir := true
	missing := false
	links := 0
	rem := strings.Split(path[1:], "/")
	for len(rem) > 0 {
		comp := rem[0]
		rem = rem[1:]
		switch comp {
		case "":
			continue
		case ".":
			if !missing {
				if !isDir {
					return "", syscall.ENOTDIR
				}
				if _, err := os.Lstat(joinRaw(cur, ".")); err != nil {
					return "", err
				}
			}
			continue
		case "..":
			if missing {
				return "", fmt.Errorf("cannot resolve '..' after missing path %q", cur)
			}
			if !isDir {
				return "", syscall.ENOTDIR
			}
			if _, err := os.Lstat(joinRaw(cur, "..")); err != nil {
				return "", err
			}
			cur = filepath.Dir(cur)
			isDir = true
			continue
		}
		if missing {
			cur = filepath.Join(cur, comp)
			continue
		}
		if !isDir {
			return "", syscall.ENOTDIR
		}
		next := filepath.Join(cur, comp)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			missing = true
			cur = next
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > maxLinks {
				return "", syscall.ELOOP
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if target == "" {
				return "", fmt.Errorf("empty symlink target at %q", next)
			}
			var parts []string
			if filepath.IsAbs(target) {
				cur = "/"
				isDir = true
				parts = strings.Split(target[1:], "/")
			} else {
				parts = strings.Split(target, "/")
			}
			nextRem := make([]string, len(parts)+len(rem))
			copy(nextRem, parts)
			copy(nextRem[len(parts):], rem)
			rem = nextRem
			continue
		}
		cur = next
		isDir = info.IsDir()
	}
	return cur, nil
}

func readSmall(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("non-regular Git metadata %q", path)
	}
	const limit = 64 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(b) > limit {
		return "", fmt.Errorf("Git metadata too large: %q", path)
	}
	return string(b), err
}

func gitPath(base, value string) string {
	value = strings.TrimSuffix(value, "\n")
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	return filepath.Clean(value)
}

func bareMarker(path string) bool {
	info, err := os.Lstat(filepath.Join(path, "HEAD"))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	for _, name := range []string{"objects", "refs"} {
		info, err := os.Stat(filepath.Join(path, name))
		if err != nil || !info.IsDir() {
			return false
		}
	}
	head, err := readSmall(filepath.Join(path, "HEAD"))
	return err == nil && validBareHead(head)
}

func validBareHead(head string) bool {
	head = strings.TrimSuffix(head, "\n")
	return oid(head) || strings.HasPrefix(head, "ref: ") && len(head) > len("ref: ")
}

func ownedDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir() && owned(info)
}

// preflight finds and checks the Git directory before invoking Git on a seed.
func preflight(start string) (gitDir, common string, err error) {
	for path := start; ; path = filepath.Dir(path) {
		if !ownedDir(path) {
			return "", "", errNotRepo
		}
		dotGit := filepath.Join(path, ".git")
		info, err := os.Lstat(dotGit)
		switch {
		case err == nil:
			if !owned(info) {
				return "", "", errNotRepo
			}
			targetInfo, err := os.Stat(dotGit)
			if err != nil {
				return "", "", err
			}
			if !owned(targetInfo) {
				return "", "", errNotRepo
			}
			if targetInfo.IsDir() {
				gitDir = dotGit
			} else if targetInfo.Mode().IsRegular() {
				value, err := readSmall(dotGit)
				if err != nil {
					return "", "", err
				}
				value, ok := strings.CutPrefix(value, "gitdir: ")
				if !ok || value == "" || value == "\n" {
					return "", "", fmt.Errorf("invalid gitfile %q", dotGit)
				}
				gitDir = gitPath(path, value)
			} else {
				return "", "", errNotRepo
			}
		case !errors.Is(err, fs.ErrNotExist):
			return "", "", err
		case bareMarker(path):
			gitDir = path
		}
		if gitDir != "" {
			break
		}
		if filepath.Dir(path) == path {
			return "", "", errNotRepo
		}
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return "", "", err
	}
	if !ownedDir(gitDir) {
		return "", "", errNotRepo
	}
	common = gitDir
	value, err := readSmall(filepath.Join(gitDir, "commondir"))
	if err == nil {
		common, err = filepath.EvalSymlinks(gitPath(gitDir, value))
	}
	if err != nil && (!errors.Is(err, fs.ErrNotExist) || common == "") {
		return "", "", err
	}
	if !ownedDir(common) || strings.Contains(common, "/.git/modules/") {
		return "", "", errNotRepo
	}
	// A parent's common dir can also be stored outside its working tree.
	for parent := common; filepath.Dir(parent) != parent; parent = filepath.Dir(parent) {
		if filepath.Base(parent) != "modules" {
			continue
		}
		gitRoot := filepath.Dir(parent)
		registry := filepath.Dir(gitRoot)
		if bareMarker(gitRoot) || filepath.Base(registry) == "worktrees" && bareMarker(filepath.Dir(registry)) {
			return "", "", errNotRepo
		}
	}
	return gitDir, common, nil
}

type repository struct {
	path, common, main string
}

func resolveRepo(ctx context.Context, path string) (repository, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return repository{}, err
	}
	gitDir, common, err := preflight(path)
	if err != nil {
		return repository{}, err
	}
	out, err := runGit(ctx, queryTimeout, "", "-C", path, "rev-parse", "--path-format=absolute",
		"--git-dir", "--git-common-dir", "--is-bare-repository")
	if err != nil {
		return repository{}, err
	}
	paths, bare, ok := cutLastLine(strings.TrimSuffix(out, "\n"))
	if !ok || (bare != "true" && bare != "false") || !matchesGitPaths(paths, gitDir, common) {
		return repository{}, fmt.Errorf("unexpected Git directory identity for %q", path)
	}
	repo := repository{path: path, common: common}
	if bare == "false" {
		top, err := runGit(ctx, queryTimeout, "", "-C", path, "rev-parse", "--show-toplevel")
		if err != nil {
			return repository{}, err
		}
		if top, err = filepath.EvalSymlinks(strings.TrimSuffix(top, "\n")); err != nil || !ownedDir(top) {
			return repository{}, errNotRepo
		}
		if gitDir == common {
			repo.main = top
		}
	}
	return repo, nil
}

func cutLastLine(s string) (string, string, bool) {
	i := strings.LastIndexByte(s, '\n')
	if i < 0 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// rev-parse prints raw paths, which can themselves contain newlines.
func matchesGitPaths(output, wantDir, wantCommon string) bool {
	for offset := 0; offset < len(output); {
		i := strings.IndexByte(output[offset:], '\n')
		if i < 0 {
			break
		}
		i += offset
		first, second := output[:i], output[i+1:]
		if filepath.IsAbs(first) && filepath.IsAbs(second) {
			dir, dirErr := filepath.EvalSymlinks(first)
			common, commonErr := filepath.EvalSymlinks(second)
			if dirErr == nil && commonErr == nil && dir == wantDir && common == wantCommon {
				return true
			}
		}
		offset = i + 1
	}
	return false
}

func discover(ctx context.Context, opts ScanOptions, report *Report) ([]repository, error) {
	if opts.RepoFilter != "" {
		raw, err := expandPath(opts.RepoFilter, opts.Home)
		if err != nil {
			return nil, err
		}
		path, err := canonicalPath(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: cannot resolve repository path %q: %v", ErrBadRequest, opts.RepoFilter, err)
		}
		repo, err := resolveRepo(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %q does not resolve to a trusted Git repository: %v", ErrBadRequest, path, err)
		}
		report.repoFilter = path
		return []repository{repo}, nil
	}

	var repos []repository
	seenPaths := map[string]bool{}
	seenRepos := map[string]int{}
	add := func(path string) {
		raw, err := expandPath(path, opts.Home)
		if err != nil || ctx.Err() != nil {
			return
		}
		path, err = canonicalPath(raw)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report.incomplete(fmt.Sprintf("cannot inspect repository candidate %q", raw))
			}
			return
		}
		if seenPaths[path] {
			return
		}
		seenPaths[path] = true
		repo, err := resolveRepo(ctx, path)
		if err != nil {
			if !errors.Is(err, errNotRepo) && !errors.Is(err, fs.ErrNotExist) {
				report.incomplete(fmt.Sprintf("cannot inspect repository candidate %q", path))
			}
			return
		}
		if index, seen := seenRepos[repo.common]; seen {
			if repos[index].main == "" && repo.main != "" {
				repos[index].main = repo.main
			}
			return
		}
		seenRepos[repo.common] = len(repos)
		repos = append(repos, repo)
	}
	general := len(opts.ExplicitPaths) == 0 || opts.DiscoverAll
	for _, path := range opts.ExplicitPaths {
		raw, err := expandPath(path, opts.Home)
		if err != nil {
			return nil, err
		}
		expanded, err := canonicalPath(raw)
		if err != nil {
			continue
		}
		if _, err := os.Lstat(expanded); errors.Is(err, fs.ErrNotExist) {
			general = true
		} else if err == nil {
			add(expanded)
		}
	}
	if general {
		if opts.SeedPathsFunc != nil {
			seeds, err := opts.SeedPathsFunc(ctx)
			if err != nil {
				return nil, fmt.Errorf("read known project paths: %w", err)
			}
			for _, path := range seeds {
				add(path)
			}
		}
		for _, path := range opts.SeedPaths {
			add(path)
		}
		for _, root := range []struct {
			path  string
			depth int
		}{
			{"~/.t3/worktrees", 2}, {"~/.codex/worktrees", 2},
			{"~/.local/share/opencode/worktree", 2}, {"~/.claude/worktrees", 1},
		} {
			discoverRoot(ctx, opts.Home, root.path, root.depth, add, report)
		}
		for _, root := range opts.ScanRoots {
			discoverRoot(ctx, opts.Home, root, 2, add, report)
		}
	}
	return repos, nil
}

func discoverRoot(ctx context.Context, home, root string, depth int, add func(string), report *Report) {
	raw, err := expandPath(root, home)
	if err != nil {
		return
	}
	path, err := canonicalPath(raw)
	if err != nil {
		report.incomplete(fmt.Sprintf("cannot inspect scan root %q", raw))
		return
	}
	var walk func(string, int)
	walk = func(path string, depth int) {
		if ctx.Err() != nil {
			return
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			report.incomplete(fmt.Sprintf("cannot inspect scan root %q", path))
			return
		}
		if !info.IsDir() || !owned(info) {
			return
		}
		if _, err := os.Lstat(filepath.Join(path, ".git")); !errors.Is(err, fs.ErrNotExist) || bareMarker(path) {
			add(path)
		}
		if depth == 0 {
			return
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			report.incomplete(fmt.Sprintf("cannot read scan root %q", path))
			return
		}
		for _, entry := range entries {
			switch entry.Name() {
			case ".git", "node_modules", ".venv", "venv", "target":
				continue
			}
			if entry.IsDir() {
				walk(filepath.Join(path, entry.Name()), depth-1)
			}
		}
	}
	walk(path, depth)
}

type registryEntry struct {
	Item
	bare bool
}

func listWorktrees(ctx context.Context, common string) ([]registryEntry, error) {
	if !ownedDir(common) {
		return nil, errNotRepo
	}
	out, err := git(ctx, common, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var entries []registryEntry
	var entry registryEntry
	for field := range strings.SplitSeq(out, "\x00") {
		key, value, _ := strings.Cut(field, " ")
		switch key {
		case "":
			if entry.Path != "" {
				entries = append(entries, entry)
			}
			entry = registryEntry{}
		case "worktree":
			if entry.Path != "" || !filepath.IsAbs(value) {
				return nil, errors.New("invalid Git worktree listing")
			}
			entry.Path = filepath.Clean(value)
		case "HEAD":
			entry.Head = value
		case "branch":
			entry.Branch, _ = strings.CutPrefix(value, "refs/heads/")
		case "detached":
			entry.Detached = true
		case "locked":
			entry.Locked, entry.LockReason = true, value
		case "prunable":
			entry.Prunable = true
		case "bare":
			entry.bare = true
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("empty Git worktree listing")
	}
	return entries, nil
}

func adminRegistrations(ctx context.Context, common string) (map[string][]string, error) {
	root := filepath.Join(common, "worktrees")
	paths := map[string][]string{}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return paths, nil
	}
	if err != nil || !info.IsDir() || !owned(info) {
		return paths, fmt.Errorf("cannot trust worktree registry %q", root)
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return paths, err
	}
	var incomplete error
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return paths, err
		}
		if !dir.IsDir() {
			continue
		}
		admin := filepath.Join(root, dir.Name())
		info, err := dir.Info()
		if err != nil || !owned(info) {
			incomplete = fmt.Errorf("cannot trust worktree registration %q", admin)
			continue
		}
		gitFile := filepath.Join(admin, "gitdir")
		info, err = os.Lstat(gitFile)
		if err != nil || !info.Mode().IsRegular() || !owned(info) {
			incomplete = fmt.Errorf("cannot trust registration link %q", gitFile)
			continue
		}
		value, err := readSmall(gitFile)
		path := gitPath(admin, value)
		if err != nil || filepath.Base(path) != ".git" {
			incomplete = fmt.Errorf("invalid registration link %q", gitFile)
			continue
		}
		path = filepath.Dir(path)
		paths[path] = append(paths[path], dir.Name())
	}
	return paths, incomplete
}
