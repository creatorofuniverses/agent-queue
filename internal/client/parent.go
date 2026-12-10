package client

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/creatorofuniverses/agent-queue/internal/agentsess"
	"github.com/creatorofuniverses/agent-queue/internal/config"
	"github.com/creatorofuniverses/agent-queue/internal/platform"
)

// Parent finds the agent process aq was started from and resolves the identity
// from it. The zero value looks at nothing: identity then comes from the
// environment alone, as before agents were looked up up the process tree.
type Parent struct {
	ProcRoot string           // defaults to /proc
	Self     int              // the aq process; 0 is os.Getpid()
	Names    []string         // agent process names: stats.agent_processes
	Sessions agentsess.Reader // the agent's session file
	Off      bool             // AQ_NO_PARENT_SESSION is set
}

// ParentFrom builds the lookup from the config and the environment aq runs in.
func ParentFrom(cfg config.Config, env func(string) string) Parent {
	runtimeDir := config.RuntimeDirFor(env("AQ_RUNTIME_DIR"), env("XDG_RUNTIME_DIR"))
	return Parent{
		Names:    cfg.Stats.AgentProcesses,
		Sessions: agentsess.NewReader(env("HOME"), runtimeDir),
		Off:      env("AQ_NO_PARENT_SESSION") != "",
	}
}

func (p Parent) procRoot() string {
	if p.ProcRoot == "" {
		return "/proc"
	}
	return p.ProcRoot
}

// nearestAgent walks up from aq's parent and returns the nearest agent: processes
// outside Names are skipped, whatever session file sits on their pid. The walk
// covers at most 64 levels and stops at a parent that is gone (PPid 0) or init.
func (p Parent) nearestAgent() (int, bool) {
	if p.Off || len(p.Names) == 0 {
		return 0, false
	}
	self := p.Self
	if self == 0 {
		self = os.Getpid()
	}
	pid := parentPID(p.procRoot(), self)
	for depth := 0; depth < 64 && pid > 1; depth++ {
		dir := filepath.Join(p.procRoot(), strconv.Itoa(pid))
		comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
		cmdline, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		if platform.AgentIndex(p.Names, string(comm), string(cmdline)) >= 0 {
			return pid, true
		}
		pid = parentPID(p.procRoot(), pid)
	}
	return 0, false
}

// hasOuterAgent reports whether another agent in Names sits above pid before any
// T3 Code host process (t3). Stopping at t3 keeps a provider started by a T3
// instance inside another agent's shell (e.g. codex -> t3 -> agy -> aq) hosted
// by that T3 instance rather than misclassified as a manually nested agent.
func (p Parent) hasOuterAgent(pid int) bool {
	if p.Off || len(p.Names) == 0 {
		return false
	}
	cur := parentPID(p.procRoot(), pid)
	for depth := 0; depth < 64 && cur > 1; depth++ {
		dir := filepath.Join(p.procRoot(), strconv.Itoa(cur))
		comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
		cmdline, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		if platform.AgentIndex([]string{"t3"}, string(comm), string(cmdline)) >= 0 {
			return false
		}
		if platform.AgentIndex(p.Names, string(comm), string(cmdline)) >= 0 {
			return true
		}
		cur = parentPID(p.procRoot(), cur)
	}
	return false
}

// identity resolves the session of the nearest agent ancestor: its T3 Code host thread
// when hosted by T3 Code, else its own identity variable, else its verified session file, else cli.
func (p Parent) identity(pid int, agents []config.AgentConfig, env func(string) string, flagSession string) (Identity, error) {
	id := Identity{ClientType: "cli", SessionID: flagSession}
	// /proc shows the environment a process was started with. A variable the agent
	// itself received from an outer agent is not its own session; when the
	// environment cannot be read no variable is trusted with identity.
	agentEnv, readable := execEnv(filepath.Join(p.procRoot(), strconv.Itoa(pid), "environ"))
	var own []config.AgentConfig
	for _, a := range agents {
		if v := env(a.IdentityEnv); v != "" && readable && agentEnv[a.IdentityEnv] != v {
			own = append(own, a)
		}
	}
	// T3 Code hosts agents in two ways: shared provider daemons (like codex app-server)
	// receive T3CODE_THREAD_ID per shell/MCP call (so it differs from agentEnv), while
	// per-thread providers (like agy acp, pi, claude) receive it in their start environ.
	// In the second case, no outer agent ancestor sits above pid; a standalone agent
	// started manually inside a T3 agent's shell has that outer agent above it and keeps
	// its own identity instead of borrowing the outer T3 thread.
	if t3, ok := uniqueT3Adapter(agents); ok && readable {
		if t3Val := env(t3.IdentityEnv); t3Val != "" && (agentEnv[t3.IdentityEnv] != t3Val || !p.hasOuterAgent(pid)) {
			inner := 0
			for _, a := range own {
				if a.IdentityEnv != config.T3IdentityEnv {
					inner++
				}
			}
			if inner > 1 {
				return Identity{}, ambiguous(own)
			}
			id.ClientType = t3.Name
			if id.SessionID == "" {
				id.SessionID = t3Val
			}
			return id, nil
		}
	}
	switch {
	case len(own) > 1:
		return Identity{}, ambiguous(own)
	case len(own) == 1:
		id.ClientType = own[0].Name
		if id.SessionID == "" {
			id.SessionID = env(own[0].IdentityEnv)
		}
		if isCodex(own[0]) {
			id.SessionID = codexRootThread(env, id.SessionID)
		}
	default:
		// Claude writes its session file under the home it was started with: a
		// command without HOME (env -i, unset) or with another one still finds it
		// there, after the command's own home.
		sessions := p.Sessions
		if home := agentEnv["HOME"]; home != "" && home != env("HOME") {
			sessions.Sources = slices.Concat(sessions.Sources, agentsess.Sources(home))
		}
		src, info, ok := sessions.Lookup(pid)
		if !ok || info.SessionID == "" {
			return id, nil
		}
		var matches []config.AgentConfig
		for _, a := range agents {
			if a.IdentityEnv == src.IdentityEnv {
				matches = append(matches, a)
			}
		}
		if len(matches) == 1 { // two adapters sharing one variable give no identity
			id.ClientType = matches[0].Name
			if id.SessionID == "" {
				id.SessionID = info.SessionID
			}
		}
	}
	return id, nil
}

// parentPID reads PPid from /proc/<pid>/status; 0 when the process is gone.
func parentPID(procRoot string, pid int) int {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "PPid:")))
			return n
		}
	}
	return 0
}

// execEnv is the environment a process was started with, as /proc shows it.
func execEnv(path string) (map[string]string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	m := make(map[string]string)
	for _, kv := range strings.Split(string(b), "\x00") {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m, true
}
