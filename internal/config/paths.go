package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/creatorofuniverses/agent-queue/internal/model"
)

type Paths struct {
	StateDir, RuntimeDir, ConfigFile string
	// SliceLockDir holds the per-slice daemon lock; it does not follow AQ_RUNTIME_DIR,
	// so daemons with different runtime dirs still exclude each other on one slice.
	SliceLockDir string
	// TmpRoot is the private dir holding task temp dirs (e.g. /tmp/aq-1000 on
	// tmpfs), resolved by the daemon at start; empty means StateDir/tmp.
	TmpRoot string
}

// SliceLockDirFor is xdgRuntimeDir, or /run/user/<uid> when it is unset.
func SliceLockDirFor(xdgRuntimeDir string) string {
	if xdgRuntimeDir != "" {
		return xdgRuntimeDir
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// RuntimeDirFor resolves the daemon socket directory, or "" when neither
// AQ_RUNTIME_DIR nor XDG_RUNTIME_DIR is set.
func RuntimeDirFor(aqRuntimeDir, xdgRuntimeDir string) string {
	if aqRuntimeDir != "" {
		return aqRuntimeDir
	}
	if xdgRuntimeDir != "" {
		return filepath.Join(xdgRuntimeDir, "agent-queue")
	}
	return ""
}

// DefaultPaths resolves directories, honoring AQ_STATE_DIR, AQ_RUNTIME_DIR, AQ_CONFIG.
func DefaultPaths() (Paths, error) {
	var p Paths
	p.StateDir = os.Getenv("AQ_STATE_DIR")
	p.RuntimeDir = RuntimeDirFor(os.Getenv("AQ_RUNTIME_DIR"), os.Getenv("XDG_RUNTIME_DIR"))
	p.ConfigFile = os.Getenv("AQ_CONFIG")

	if p.StateDir == "" || p.ConfigFile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, err
		}
		if p.StateDir == "" {
			p.StateDir = filepath.Join(home, ".local", "state", "agent-queue")
		}
		if p.ConfigFile == "" {
			p.ConfigFile = filepath.Join(home, ".config", "agent-queue", "config.toml")
		}
	}
	p.SliceLockDir = SliceLockDirFor(os.Getenv("XDG_RUNTIME_DIR"))
	if p.RuntimeDir == "" {
		return Paths{}, errors.New("XDG_RUNTIME_DIR is not set; set AQ_RUNTIME_DIR")
	}
	return p, nil
}

func (p Paths) DB() string     { return filepath.Join(p.StateDir, "aq.db") }
func (p Paths) Socket() string { return filepath.Join(p.RuntimeDir, "aq.sock") }
func (p Paths) Lock() string   { return filepath.Join(p.RuntimeDir, "daemon.lock") }

// Dashboard is the snapshot the daemon keeps for panels (aq dashboard); the runtime dir is tmpfs.
func (p Paths) Dashboard() string { return filepath.Join(p.RuntimeDir, "dashboard.json") }

func (p Paths) SliceLock(slice string) string {
	return filepath.Join(p.SliceLockDir, "agent-queue."+slice+".lock")
}

func (p Paths) JobDir(id model.ItemID) string { return filepath.Join(p.StateDir, "jobs", string(id)) }
func (p Paths) TmpDir(id model.ItemID) string { return filepath.Join(p.TmpBase(), string(id)) }

// TmpBase is the directory holding all temp dirs: TmpRoot, or StateDir/tmp.
func (p Paths) TmpBase() string {
	if p.TmpRoot != "" {
		return p.TmpRoot
	}
	return filepath.Join(p.StateDir, "tmp")
}

// TeardownScript is the daemon's copy of a reservation's teardown script.
func (p Paths) TeardownScript(id model.ItemID) string {
	return filepath.Join(p.JobDir(id), "teardown.sh")
}

// TeardownDir holds logs and result.json of one teardown attempt (attempt starts at 1).
func (p Paths) TeardownDir(id model.ItemID, attempt int) string {
	return filepath.Join(p.JobDir(id), fmt.Sprintf("teardown-%d", attempt))
}

// TeardownTmpDir is the per-attempt temporary directory, removed after the attempt ends.
func (p Paths) TeardownTmpDir(id model.ItemID, attempt int) string {
	return filepath.Join(p.TmpBase(), fmt.Sprintf("teardown-%s-%d", id, attempt))
}
