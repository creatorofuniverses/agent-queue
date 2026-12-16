package tmpscan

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
	"time"
	"unicode/utf16"

	"github.com/creatorofuniverses/agent-queue/internal/platform"
)

const claudeProjectLimit = 200

// ClaudeProject encodes a working directory before Claude's length limit and
// hash suffix are applied. The replacement works on UTF-16 code units.
func ClaudeProject(dir string) string {
	var encoded strings.Builder
	encoded.Grow(len(dir))
	for _, r := range dir {
		switch {
		case 'A' <= r && r <= 'Z', 'a' <= r && r <= 'z', '0' <= r && r <= '9':
			encoded.WriteByte(byte(r))
		case utf16.RuneLen(r) == 2:
			encoded.WriteString("--")
		default:
			encoded.WriteByte('-')
		}
	}
	return encoded.String()
}

type projectUsage struct {
	alive         map[string]bool
	prefixes      map[string]bool
	cwdUnreadable bool
}

func (p projectUsage) isAlive(name string) bool {
	return p.cwdUnreadable || p.alive[name] ||
		len(name) > claudeProjectLimit && name[claudeProjectLimit] == '-' && p.prefixes[name[:claudeProjectLimit]]
}

type scanProcess struct {
	pid int
	dir string
	cwd string
}

func scanOwners(ctx context.Context, o Options, items []Item) (projectUsage, error) {
	projects := projectUsage{alive: make(map[string]bool), prefixes: make(map[string]bool)}
	entries, err := os.ReadDir(o.ProcRoot)
	if err != nil {
		return projects, err
	}
	var procs []scanProcess
	var treeRoots []int
	children := make(map[int][]int)
	cwds := make(map[string]bool)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return projects, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(o.ProcRoot, entry.Name())
		uid, ppid := processIDs(dir)
		if uid < 0 {
			continue
		}
		children[ppid] = append(children[ppid], pid)
		if inAgentOrTask(dir, o.Agents, o.TaskSlices) {
			treeRoots = append(treeRoots, pid)
		}
		if uid != o.UID {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(dir, "cwd"))
		switch {
		case err == nil:
			cwd = procPath(cwd)
			if cwd != "" {
				cwds[cwd] = true
			}
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			if _, err := os.ReadFile(filepath.Join(dir, "stat")); err != nil {
				continue
			}
			projects.cwdUnreadable = true
		}
		procs = append(procs, scanProcess{pid: pid, dir: dir, cwd: cwd})
	}

	for cwd := range cwds {
		for dir := cwd; ; dir = filepath.Dir(dir) {
			name := ClaudeProject(dir)
			if len(name) > claudeProjectLimit {
				// Any hash suffix could belong to this live working directory.
				projects.prefixes[name[:claudeProjectLimit]] = true
			} else {
				projects.alive[name] = true
			}
			if dir == "/" {
				break
			}
		}
	}

	selected := make(map[int]bool)
	for len(treeRoots) != 0 {
		pid := treeRoots[0]
		treeRoots = treeRoots[1:]
		if selected[pid] {
			continue
		}
		selected[pid] = true
		treeRoots = append(treeRoots, children[pid]...)
	}

	byPath := make(map[string]*Item, len(items))
	for i := range items {
		byPath[items[i].Path] = &items[i]
	}
	rootPrefix := strings.TrimSuffix(o.Root, "/") + "/"
	findItem := func(path string) *Item {
		for dir := path; dir != o.Root && strings.HasPrefix(dir, rootPrefix); dir = filepath.Dir(dir) {
			if item := byPath[dir]; item != nil {
				return item
			}
		}
		return nil
	}
	// Keep the first five PIDs in numeric order regardless of procfs order.
	slices.SortFunc(procs, func(a, b scanProcess) int { return a.pid - b.pid })
	for _, p := range procs {
		if err := ctx.Err(); err != nil {
			return projects, err
		}
		record := func(path string) {
			item := findItem(path)
			if item != nil && len(item.PIDs) < 5 && !slices.Contains(item.PIDs, p.pid) {
				item.PIDs = append(item.PIDs, p.pid)
				if item.Owner.Kind == "unknown" {
					item.Owner = Owner{Kind: "process", PID: p.pid}
				}
			}
		}
		record(p.cwd)
		if o.AllProcesses || selected[p.pid] || p.cwd == o.Root || strings.HasPrefix(p.cwd, rootPrefix) {
			if err := readProcessPaths(o.ProcRoot, p.dir, o.UID, o.AllProcesses, record); err != nil {
				return projects, fmt.Errorf("inspect pid %d: %w", p.pid, err)
			}
		}
	}
	// Process fds expose socket inodes. The namespace's socket table supplies bound paths.
	readProcPaths(filepath.Join(o.ProcRoot, "net", "unix"), 7, func(path string) {
		if filepath.IsAbs(path) {
			if item := findItem(filepath.Clean(path)); item != nil {
				item.socketInUse = true
			}
		}
	})
	return projects, ctx.Err()
}

func processIDs(procDir string) (uid, ppid int) {
	uid = -1
	status, err := os.ReadFile(filepath.Join(procDir, "status"))
	if err != nil {
		return uid, ppid
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || key != "Uid" && key != "PPid" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		if key == "Uid" {
			uid = n
		} else {
			ppid = n
		}
	}
	return uid, ppid
}

func inAgentOrTask(procDir string, agents, taskSlices []string) bool {
	comm, err := os.ReadFile(filepath.Join(procDir, "comm"))
	if err == nil {
		cmdline, _ := os.ReadFile(filepath.Join(procDir, "cmdline"))
		if platform.AgentIndex(agents, string(comm), string(cmdline)) >= 0 {
			return true
		}
	}
	cgroup, _ := os.ReadFile(filepath.Join(procDir, "cgroup"))
	for line := range strings.SplitSeq(string(cgroup), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			for component := range strings.SplitSeq(path, "/") {
				if slices.Contains(taskSlices, component) {
					return true
				}
			}
		}
	}
	return false
}

func readProcessPaths(procRoot, procDir string, uid int, strict bool, record func(string)) error {
	fds := filepath.Join(procDir, "fd")
	entries, err := os.ReadDir(fds)
	if err != nil {
		if strict && !isVanishedProcErr(err) {
			if !errors.Is(err, fs.ErrPermission) || !isPtraceRestrictedProc(procRoot, procDir, fds, uid) {
				if _, serr := os.Stat(procDir); serr == nil || !isVanishedProcErr(serr) {
					return err
				}
			}
		}
	} else {
		for _, entry := range entries {
			fdPath := filepath.Join(fds, entry.Name())
			path, rerr := os.Readlink(fdPath)
			if rerr != nil {
				if strict && !isVanishedProcErr(rerr) {
					if errors.Is(rerr, fs.ErrPermission) && isPtraceRestrictedProc(procRoot, procDir, fds, uid) {
						// Processes with extra permitted capabilities (e.g. systemd --user)
						// deny readlink on all fd entries via kernel ptrace_may_access.
						break
					}
					if _, serr := os.Stat(procDir); serr == nil {
						return rerr
					}
				}
				continue
			}
			record(procPath(path))
		}
	}
	readProcPaths(filepath.Join(procDir, "maps"), 5, func(path string) {
		record(procPath(path))
	})
	return nil
}

// isPtraceRestrictedProc reports whether Linux kernel ptrace_may_access
// legitimately denies inspecting /proc/PID/fd for this same-UID process:
//   - /proc/PID/fd is owned by another UID (PR_SET_DUMPABLE=0 daemons such as
//     sshd-session or (sd-pam)), or
//   - the process holds permitted capabilities beyond our own (such as
//     systemd --user with CAP_BPF / CAP_CHECKPOINT_RESTORE).
func isPtraceRestrictedProc(procRoot, procDir, fds string, uid int) bool {
	if info, err := os.Stat(fds); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
			return true
		}
	}
	targetCaps, ok := processCapPrm(procDir)
	if !ok {
		return false
	}
	selfCaps, _ := processCapPrm(filepath.Join(procRoot, "self"))
	return targetCaps&^selfCaps != 0
}

func processCapPrm(procDir string) (uint64, bool) {
	status, err := os.ReadFile(filepath.Join(procDir, "status"))
	if err != nil {
		return 0, false
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if rest, ok := strings.CutPrefix(line, "CapPrm:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0, false
			}
			v, err := strconv.ParseUint(fields[0], 16, 64)
			if err != nil {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

func isVanishedProcErr(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func readProcPaths(file string, fields int, record func(string)) {
	f, err := os.Open(file)
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		path := s.Text()
		// The pathname follows the fixed fields and can include spaces.
		for range fields {
			i := strings.IndexAny(path, " \t")
			if i < 0 {
				path = ""
				break
			}
			path = strings.TrimLeft(path[i:], " \t")
		}
		record(path)
	}
}

func procPath(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	if original, deleted := strings.CutSuffix(path, " (deleted)"); deleted {
		// Procfs appends this suffix to unlinked paths. It can also be
		// part of a real filename.
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			path = original
		}
	}
	return filepath.Clean(path)
}

func itemState(item Item, projects projectUsage, cutoff time.Time) State {
	recent := !item.LastWrite.Before(cutoff)
	switch {
	case item.Owner.Kind == "aq_task":
		return "aq_task"
	case item.Partial || item.socketInUse || len(item.PIDs) != 0:
		return "in_use"
	case item.Owner.Kind == "claude_project" && projects.isAlive(item.Owner.Project):
		if recent {
			return "live"
		}
		return "candidate"
	case recent:
		return "recent"
	default:
		return "orphan"
	}
}
