// Package worktree inventories Git linked worktrees and verifies cleanup plans.
package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var ErrBadRequest = errors.New("invalid worktree request")

type State string

const (
	StateInUse    State = "in_use"
	StateUnknown  State = "unknown"
	StateLocked   State = "locked"
	StatePrunable State = "prunable"
	StateDirty    State = "dirty"
	StateUnpushed State = "unpushed"
	StateRecent   State = "recent"
	StateStale    State = "stale"
)

type DockerMount struct {
	Container string
	Source    string
}

type ScanOptions struct {
	Home, ProcRoot, RepoFilter string
	SeedPaths, ScanRoots       []string
	ActivePaths, ExplicitPaths []string
	SeedPathsFunc              func(context.Context) ([]string, error)
	ActivePathsFunc            func(context.Context) ([]string, error)
	// DiscoverAll also scans the usual roots when explicit paths are combined with bulk selectors.
	DiscoverAll  bool
	StrictProc   bool
	MeasureSize  bool
	StaleAfter   time.Duration
	ScanBudget   time.Duration
	Now          func() time.Time
	DockerMounts func(context.Context) ([]DockerMount, error)
}

type Item struct {
	Path             string    `json:"path"`
	Repo             string    `json:"repo"`
	CommonDir        string    `json:"common_dir"`
	AdminID          string    `json:"admin_id"`
	Branch           string    `json:"branch,omitempty"`
	Head             string    `json:"head,omitempty"`
	Detached         bool      `json:"detached,omitempty"`
	Locked           bool      `json:"locked,omitempty"`
	LockReason       string    `json:"lock_reason,omitempty"`
	Prunable         bool      `json:"prunable,omitempty"`
	Dirty            bool      `json:"dirty,omitempty"`
	Stashed          bool      `json:"stashed,omitempty"`
	Unpushed         bool      `json:"unpushed,omitempty"`
	Merged           bool      `json:"merged,omitempty"`
	State            State     `json:"state"`
	Detail           string    `json:"detail,omitempty"`
	LastActive       time.Time `json:"last_active,omitzero"`
	PIDs             []int     `json:"pids,omitempty"`
	ActiveTask       bool      `json:"active_task,omitempty"`
	DockerContainers []string  `json:"docker_containers,omitempty"`
	Bytes            uint64    `json:"bytes,omitempty"`
	Sized            bool      `json:"sized,omitempty"`
	Partial          bool      `json:"partial,omitempty"`
	Dev              uint64    `json:"dev,omitempty"`
	Ino              uint64    `json:"ino,omitempty"`
	InProgressOp     bool      `json:"-"`
}

type Report struct {
	At               time.Time `json:"scanned_at"`
	Repos            []string  `json:"repos"`
	Items            []Item    `json:"items"`
	Complete         bool      `json:"complete"`
	IncompleteReason string    `json:"incomplete_reason,omitempty"`
	StaleCount       int       `json:"stale_count"`
	PrunableCount    int       `json:"prunable_count"`
	StaleBytes       uint64    `json:"stale_bytes,omitempty"`
	Sized            bool      `json:"sized,omitempty"`

	home, repoFilter string
	repositories     map[string]branchPolicy
}

type PlanRequest struct {
	Stale        bool     `json:"stale"`
	Prunable     bool     `json:"prunable"`
	Paths        []string `json:"paths"`
	Repo         string   `json:"repo"`
	Force        bool     `json:"force"`
	DeleteBranch *bool    `json:"delete_branch"`
}

type Target struct {
	Path         string    `json:"path"`
	Repo         string    `json:"repo"`
	CommonDir    string    `json:"common_dir"`
	AdminID      string    `json:"admin_id"`
	Branch       string    `json:"branch,omitempty"`
	Head         string    `json:"head,omitempty"`
	State        State     `json:"state"`
	Dirty        bool      `json:"dirty,omitempty"`
	Stashed      bool      `json:"stashed,omitempty"`
	Unpushed     bool      `json:"unpushed,omitempty"`
	Locked       bool      `json:"locked,omitempty"`
	InProgressOp bool      `json:"in_progress_op,omitempty"`
	LastActive   time.Time `json:"last_active,omitzero"`
	Bytes        uint64    `json:"bytes,omitempty"`
	Sized        bool      `json:"sized,omitempty"`
	Dev          uint64    `json:"dev,omitempty"`
	Ino          uint64    `json:"ino,omitempty"`
	Explicit     bool      `json:"explicit,omitempty"`
	AllowForce   bool      `json:"allow_force,omitempty"`
	DeleteBranch bool      `json:"delete_branch,omitempty"`
}

type Skipped struct {
	Path   string `json:"path"`
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch,omitempty"`
	State  State  `json:"state,omitempty"`
	Reason string `json:"reason"`
}

type Plan struct {
	At           time.Time `json:"scanned_at"`
	Targets      []Target  `json:"targets"`
	Skipped      []Skipped `json:"skipped"`
	DeleteBranch bool      `json:"delete_branch"`
	TotalBytes   uint64    `json:"total_bytes,omitempty"`
	Sized        bool      `json:"sized,omitempty"`
}

type ExecuteRequest struct {
	Targets []Target `json:"targets"`
}

type Removed struct {
	Path          string `json:"path"`
	Repo          string `json:"repo"`
	Branch        string `json:"branch,omitempty"`
	BranchDeleted bool   `json:"branch_deleted,omitempty"`
	Pruned        bool   `json:"pruned,omitempty"`
	Bytes         uint64 `json:"bytes,omitempty"`
	Sized         bool   `json:"sized,omitempty"`
}

type PartialFailure struct {
	Path        string `json:"path"`
	Repo        string `json:"repo"`
	Branch      string `json:"branch,omitempty"`
	Error       string `json:"error"`
	DirExists   bool   `json:"dir_exists"`
	AdminExists bool   `json:"admin_exists"`
}

type Result struct {
	Removed         []Removed        `json:"removed"`
	Skipped         []Skipped        `json:"skipped"`
	PartialFailures []PartialFailure `json:"partial_failures"`
	FreedBytes      uint64           `json:"freed_bytes,omitempty"`
	Sized           bool             `json:"sized,omitempty"`
}

func array[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func (r Report) MarshalJSON() ([]byte, error) {
	type wire Report
	r.Repos, r.Items = array(r.Repos), array(r.Items)
	return json.Marshal(wire(r))
}

func (p Plan) MarshalJSON() ([]byte, error) {
	type wire Plan
	p.Targets, p.Skipped = array(p.Targets), array(p.Skipped)
	return json.Marshal(wire(p))
}

func (r Result) MarshalJSON() ([]byte, error) {
	type wire Result
	r.Removed, r.Skipped, r.PartialFailures = array(r.Removed), array(r.Skipped), array(r.PartialFailures)
	return json.Marshal(wire(r))
}
