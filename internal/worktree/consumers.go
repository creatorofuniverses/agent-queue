package worktree

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type consumers struct {
	pids   map[string][]int
	active map[string]bool
	mounts []DockerMount
}

func readConsumers(ctx context.Context, opts ScanOptions) (consumers, error) {
	c := consumers{pids: map[string][]int{}, active: map[string]bool{}}
	if err := scanProc(ctx, opts, c.pids); err != nil {
		return c, err
	}
	if opts.DockerMounts != nil {
		mounts, err := opts.DockerMounts(ctx)
		if err != nil && opts.StrictProc {
			return c, fmt.Errorf("inspect Docker bind mounts: %w", err)
		}
		for _, mount := range mounts {
			path, err := consumerPath(mount.Source)
			if err != nil {
				if opts.StrictProc {
					return c, fmt.Errorf("inspect Docker bind mounts: %w", err)
				}
				if filepath.IsAbs(mount.Source) {
					path = filepath.Clean(mount.Source)
				} else {
					continue
				}
			}
			c.mounts = append(c.mounts, DockerMount{Container: mount.Container, Source: path})
		}
	}
	// Refresh active aq tasks/reservations last so queued work accepted during
	// process and Docker inspection is still observed.
	activePaths := opts.ActivePaths
	if opts.ActivePathsFunc != nil {
		live, err := opts.ActivePathsFunc(ctx)
		if err != nil {
			return c, fmt.Errorf("read active project paths: %w", err)
		}
		if len(activePaths) == 0 {
			activePaths = live
		} else {
			activePaths = append(slices.Clone(activePaths), live...)
		}
	}
	for _, path := range activePaths {
		resolved, err := consumerPath(path)
		if err != nil {
			if opts.StrictProc {
				return c, fmt.Errorf("canonicalize active project path %q: %w", path, err)
			}
			if filepath.IsAbs(path) {
				resolved = filepath.Clean(path)
			} else {
				continue
			}
		}
		visitParents(resolved, func(parent string) { c.active[parent] = true })
	}
	return c, ctx.Err()
}

func consumerPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid consumer path %q", path)
	}
	return canonicalPath(path)
}

func visitParents(path string, visit func(string)) {
	for {
		visit(path)
		parent := filepath.Dir(path)
		if path == parent {
			return
		}
		path = parent
	}
}

func (c consumers) apply(item *Item) bool {
	path, err := consumerPath(item.Path)
	if err != nil {
		path = item.Path
	}
	item.PIDs = c.pids[path]
	item.ActiveTask = c.active[path]
	for _, mount := range c.mounts {
		if within(path, mount.Source) || within(mount.Source, path) {
			item.DockerContainers = append(item.DockerContainers, mount.Container)
		}
	}
	slices.Sort(item.DockerContainers)
	item.DockerContainers = slices.Compact(item.DockerContainers)
	return len(item.PIDs) != 0 || item.ActiveTask || len(item.DockerContainers) != 0
}

type processStatus struct {
	uid  int
	caps uint64
}

func procStatus(dir string) (processStatus, error) {
	status := processStatus{uid: -1}
	out, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return status, err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		name, value, _ := strings.Cut(line, ":")
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		switch name {
		case "Uid":
			if uid, err := strconv.Atoi(fields[0]); err == nil {
				status.uid = uid
			}
		case "CapPrm":
			status.caps, _ = strconv.ParseUint(fields[0], 16, 64)
		}
	}
	if status.uid < 0 {
		return status, errors.New("process status has no UID")
	}
	return status, nil
}

func scanProc(ctx context.Context, opts ScanOptions, pids map[string][]int) error {
	entries, err := os.ReadDir(opts.ProcRoot)
	if err != nil {
		if opts.StrictProc {
			return fmt.Errorf("inspect processes: %w", err)
		}
		return nil
	}
	self, _ := procStatus(filepath.Join(opts.ProcRoot, "self"))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(opts.ProcRoot, entry.Name())
		status, err := procStatus(dir)
		if err != nil {
			info, statErr := os.Stat(dir)
			if opts.StrictProc && !vanished(statErr) && (statErr != nil || owned(info)) {
				return fmt.Errorf("inspect pid %d status: %w", pid, err)
			}
			continue
		}
		if status.uid != os.Getuid() {
			continue
		}
		record := func(path string) {
			if !filepath.IsAbs(path) {
				return
			}
			if original, deleted := strings.CutSuffix(path, " (deleted)"); deleted {
				if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
					path = original
				}
			}
			visitParents(filepath.Clean(path), func(parent string) {
				pids[parent] = appendPID(pids[parent], pid)
			})
		}
		restricted := status.caps&^self.caps != 0
		fds := filepath.Join(dir, "fd")
		if info, err := os.Stat(fds); err == nil {
			// A nondumpable same-UID process exposes root-owned procfs links.
			restricted = restricted || info.Sys().(*syscall.Stat_t).Uid == 0 && os.Getuid() != 0
		}
		tolerate := func(err error) bool {
			if err == nil || !opts.StrictProc || errors.Is(err, syscall.ESRCH) || restricted && errors.Is(err, fs.ErrPermission) {
				return true
			}
			_, statErr := os.Stat(dir)
			return vanished(statErr)
		}
		cwdLink := filepath.Join(dir, "cwd")
		cwd, err := os.Readlink(cwdLink)
		if errors.Is(err, fs.ErrNotExist) {
			// A zombie's cwd link still exists, but the kernel has no path to return.
			if _, linkErr := os.Lstat(cwdLink); linkErr == nil {
				err = nil
			}
		}
		if !tolerate(err) {
			return fmt.Errorf("inspect pid %d cwd: %w", pid, err)
		}
		if err == nil {
			record(cwd)
		}
		err = readFDs(ctx, fds, record, tolerate)
		if err != nil {
			return fmt.Errorf("inspect pid %d fd: %w", pid, err)
		}
		err = readMaps(ctx, filepath.Join(dir, "maps"), record)
		if !tolerate(err) {
			return fmt.Errorf("inspect pid %d maps: %w", pid, err)
		}
	}
	return ctx.Err()
}

func appendPID(pids []int, pid int) []int {
	if len(pids) < 5 && !slices.Contains(pids, pid) {
		return append(pids, pid)
	}
	return pids
}

func vanished(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func readFDs(ctx context.Context, dir string, record func(string), tolerate func(error) bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if tolerate(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, err := os.Readlink(filepath.Join(dir, entry.Name()))
		if !vanished(err) && !tolerate(err) {
			return err
		}
		if err == nil {
			record(path)
		}
	}
	return nil
}

func readMaps(ctx context.Context, path string, record func(string)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := scanner.Text()
		for range 5 {
			i := strings.IndexAny(name, " \t")
			if i < 0 {
				name = ""
				break
			}
			name = strings.TrimLeft(name[i:], " \t")
		}
		record(name)
		if strings.Contains(name, "\\012") {
			record(strings.ReplaceAll(name, "\\012", "\n"))
		}
	}
	return scanner.Err()
}
