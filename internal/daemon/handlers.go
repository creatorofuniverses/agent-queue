package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/config"
	"github.com/creatorofuniverses/agent-queue/internal/model"
	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/scheduler"
	"github.com/creatorofuniverses/agent-queue/internal/store"
	"github.com/creatorofuniverses/agent-queue/internal/tmpclean"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

// SubmitArgs is the submit request. Sizes are bytes.
type SubmitArgs struct {
	Profile        string            `json:"profile"`
	ProfileDerived bool              `json:"profile_derived"`
	NoNotify       bool              `json:"no_notify"`
	Name           string            `json:"name"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Limit          uint64            `json:"limit"`
	Expected       uint64            `json:"expected"`
	CPUs           int               `json:"cpus"`
	TimeoutSeconds int64             `json:"timeout_seconds"`
	Priority       string            `json:"priority"`
	SessionID      string            `json:"session_id"`
	ClientType     string            `json:"client_type"`
	Project        string            `json:"project"`
	IdemKey        string            `json:"idem_key"`
	GitRev         string            `json:"git_rev"`
	GitDirty       bool              `json:"git_dirty"`
	Within         model.ItemID      `json:"within"`
}

// ReserveArgs is the reserve request. Sizes are bytes; Teardown is the script's content.
type ReserveArgs struct {
	NoNotify      bool              `json:"no_notify"`
	Name          string            `json:"name"`
	Profile       string            `json:"profile,omitempty"` // <repo root>:<name>, the key of its history
	Cwd           string            `json:"cwd"`
	Env           map[string]string `json:"env"`
	Memory        uint64            `json:"memory"`
	CPUs          int               `json:"cpus"`
	TaskMemory    uint64            `json:"task_memory"`
	TaskCPUs      int               `json:"task_cpus"`
	TTLSeconds    int64             `json:"ttl_seconds"`
	Teardown      string            `json:"teardown"`
	DockerProject string            `json:"docker_project"`
	Priority      string            `json:"priority"`
	SessionID     string            `json:"session_id"`
	ClientType    string            `json:"client_type"`
	Project       string            `json:"project"`
	IdemKey       string            `json:"idem_key"`
}

type releaseArgs struct {
	ID    model.ItemID `json:"id"`
	Force bool         `json:"force"`
}

type extendArgs struct {
	ID         model.ItemID `json:"id"`
	TTLSeconds int64        `json:"ttl_seconds"`
}

type idArgs struct {
	ID model.ItemID `json:"id"`
}

type cancelArgs struct {
	ID     model.ItemID `json:"id"`
	Reason string       `json:"reason"`
}

type listArgs struct {
	SessionID string `json:"session_id"`
	All       bool   `json:"all"`
}

// LogsArgs selects a log stream; Tail 0 means from the beginning.
type LogsArgs struct {
	ID     model.ItemID `json:"id"`
	Stream string       `json:"stream"`
	Tail   int          `json:"tail"`
	Follow bool         `json:"follow"`
	// MaxBytes, when positive, bounds a non-follow read to the newest bytes, even mid-line.
	MaxBytes int64 `json:"max_bytes,omitempty"`
}

// LogLines is both the logs result and the follow stream message.
type LogLines struct {
	Pruned    bool     `json:"pruned,omitempty"`
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated,omitempty"` // MaxBytes cut older output
}

type pingResult struct {
	Adapters      []AdapterStatus `json:"adapters"`
	Webhook       WebhookStatus   `json:"webhook"`
	PendingEvents int             `json:"pending_events"`
	Version       string          `json:"version"`
	PID           int             `json:"pid"`
	Recovering    bool            `json:"recovering"`
}

const followPoll = 200 * time.Millisecond

func badRequest(format string, a ...any) error {
	return &protocol.Error{Code: protocol.CodeBadRequest, Message: fmt.Sprintf(format, a...)}
}

func decode(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("bad args: %v", err)
	}
	return nil
}

// mapErr turns domain errors into protocol errors.
func mapErr(err error) error {
	var pe *protocol.Error
	switch {
	case err == nil, errors.As(err, &pe):
		return err
	case errors.Is(err, store.ErrNotFound):
		return &protocol.Error{Code: protocol.CodeNotFound, Message: "item not found"}
	case errors.Is(err, store.ErrIdempotencyConflict):
		return &protocol.Error{Code: protocol.CodeIdempotencyConflict, Message: err.Error()}
	case errors.Is(err, scheduler.ErrRejected):
		return &protocol.Error{Code: protocol.CodeRejected, Message: err.Error()}
	case errors.Is(err, scheduler.ErrBadRequest), errors.Is(err, tmpclean.ErrBadRequest), errors.Is(err, worktree.ErrBadRequest):
		return badRequest("%s", err)
	case errors.Is(err, scheduler.ErrBadState):
		return &protocol.Error{Code: protocol.CodeBadState, Message: err.Error()}
	}
	return err
}

func (d *server) handle(ctx context.Context, op string, args json.RawMessage, w protocol.StreamWriter) (any, error) {
	res, err := d.dispatch(ctx, op, args, w)
	if err != nil && ctx.Err() != nil {
		// Shutdown cut the request short (a wait, say): tell the client to retry.
		return nil, &protocol.Error{Code: protocol.CodeUnavailable, Message: "daemon is shutting down"}
	}
	return res, mapErr(err)
}

func (d *server) dispatch(ctx context.Context, op string, args json.RawMessage, w protocol.StreamWriter) (any, error) {
	switch op {
	case "stats":
		return d.stats(ctx, args)
	case "stats_export":
		return d.statsExport(ctx, args, w)
	case "dashboard":
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return d.dashboard(ctx, time.Now())
	case "top":
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return d.top(ctx)
	case "tmp":
		var a struct {
			Rescan bool `json:"rescan"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.tmpReport(ctx, a.Rescan)
	case "tmp_clean_plan":
		var a tmpclean.PlanRequest
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.tmpCleanPlan(ctx, a)
	case "tmp_clean":
		var a tmpclean.ExecuteRequest
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.tmpClean(ctx, a)
	case "worktrees":
		var a worktreesRequest
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.worktreesReport(ctx, a)
	case "worktrees_clean_plan":
		var a worktree.PlanRequest
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.worktreesCleanPlan(ctx, a)
	case "worktrees_clean":
		var a worktree.ExecuteRequest
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return d.worktreesClean(ctx, a)
	case "estimate":
		return d.estimate(ctx, args)
	case "profile_show":
		return d.profileShow(ctx, args)
	case "profile_list":
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return d.profileList(ctx)
	case "ping":
		return d.ping(ctx)
	case "submit":
		return d.submit(ctx, args)
	case "reserve":
		return d.reserve(ctx, args)
	case "release":
		var a releaseArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.sched.Release(ctx, a.ID, a.Force)
		if err != nil {
			return nil, err
		}
		return d.view(it, time.Now()), nil
	case "extend":
		var a extendArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.sched.Extend(ctx, a.ID, time.Duration(a.TTLSeconds)*time.Second)
		if err != nil {
			return nil, err
		}
		return d.view(it, time.Now()), nil
	case "teardown_retry":
		var a idArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.sched.RetryTeardown(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		return d.view(it, time.Now()), nil
	case "status", "result":
		var a idArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.st.Get(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		return d.itemResult(ctx, op == "result", it)
	case "list":
		return d.list(ctx, args)
	case "cancel":
		var a cancelArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.sched.Cancel(ctx, a.ID, a.Reason)
		if err != nil {
			return nil, err
		}
		return d.view(it, time.Now()), nil
	case "ack":
		var a struct {
			EventID string `json:"event_id"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		e, err := d.st.Ack(ctx, a.EventID, time.Now())
		if err != nil {
			return nil, err
		}
		return eventView(e), nil
	case "wait":
		var a struct {
			ID    model.ItemID        `json:"id"`
			Until scheduler.WaitUntil `json:"until"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		it, err := d.sched.Wait(ctx, a.ID, a.Until)
		if err != nil {
			return nil, err
		}
		kinds := []model.EventKind{model.EventTaskFinished}
		if it.IsReservation() {
			kinds = []model.EventKind{model.EventReservationGranted}
		}
		if a.Until == scheduler.WaitExpiring {
			kinds = []model.EventKind{model.EventReservationExpiring, model.EventStandOverDeclared, model.EventReservationIdle}
		}
		evs, err := d.st.MarkClientWaitSent(ctx, it.ID, kinds, time.Now())
		if err != nil {
			return nil, err
		}
		v := d.view(it, time.Now())
		v.StderrTail = d.stderrTail(it)
		for _, e := range evs {
			v.Events = append(v.Events, eventView(e))
		}
		return v, nil
	case "logs":
		return d.logs(ctx, args, w)
	}
	return nil, badRequest("unknown op %q", op)
}

func (d *server) itemResult(ctx context.Context, full bool, it *model.Item) (any, error) {
	v := d.view(it, time.Now())
	if it.State == model.StateQueued && it.ParentID == "" {
		pos, err := d.queuePositions(ctx)
		if err != nil {
			return nil, err
		}
		d.markQueued(&v, it, pos)
	}
	if !full {
		return v, nil
	}
	v.StderrTail = d.stderrTail(it)
	rv := ResultView{ItemView: v, LogsTruncated: it.LogsTruncated}
	if dir := d.logDir(it); dir != "" {
		rv.StdoutPath, rv.StderrPath = filepath.Join(dir, "stdout.log"), filepath.Join(dir, "stderr.log")
	}
	return rv, nil
}

// logDir is where the item's logs live: the job directory of a task, the latest
// teardown attempt's directory of a reservation ("" before the first attempt).
func (d *server) logDir(it *model.Item) string {
	if it.LogsPruned {
		return ""
	}
	if !it.IsReservation() {
		return d.paths.JobDir(it.ID)
	}
	if it.TeardownAttempt == 0 {
		return ""
	}
	return d.paths.TeardownDir(it.ID, it.TeardownAttempt)
}

// view is viewOf plus the stand measurement of a reservation.
func (d *server) view(it *model.Item, now time.Time) ItemView {
	v := viewOf(it, now)
	if cur, ok := d.sched.MemoryCurrent(it.ID); ok && !it.State.Terminal() {
		v.MemoryCurrent = &cur
	}
	if it.IsReservation() {
		if used, ok := d.sched.StandUsage(it.ID); ok {
			v.StandMeasured = &used
		}
	}
	return v
}

func (d *server) reserve(ctx context.Context, raw json.RawMessage) (any, error) {
	var a ReserveArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if err := d.router.CheckClient(a.ClientType, a.SessionID, a.NoNotify, exec.LookPath); err != nil {
		return nil, &protocol.Error{Code: protocol.CodeRejected, Message: err.Error()}
	}
	prio, err := model.ParsePriority(a.Priority)
	if err != nil {
		return nil, badRequest("%v", err)
	}
	it, err := d.sched.Reserve(ctx, scheduler.ReserveRequest{
		NoNotify: a.NoNotify, Name: a.Name, Profile: a.Profile, Cwd: a.Cwd, Env: a.Env, Memory: a.Memory, CPUs: a.CPUs,
		TaskMemory: a.TaskMemory, TaskCPUs: a.TaskCPUs, TTL: time.Duration(a.TTLSeconds) * time.Second,
		Teardown: []byte(a.Teardown), DockerProject: a.DockerProject, Priority: prio,
		SessionID: a.SessionID, ClientType: a.ClientType, Project: a.Project, IdemKey: a.IdemKey,
	})
	if err != nil {
		return nil, err
	}
	return d.afterPassView(ctx, it)
}

// afterPassView answers a submit or reserve after the nearest finished admission
// pass: started or granted, or queued with its position and blocker. The item is
// stored either way, so if ctx ends first it is still the answer.
func (d *server) afterPassView(ctx context.Context, it *model.Item) (ItemView, error) {
	if err := d.sched.AfterNextPass(ctx); err != nil {
		ctx = context.WithoutCancel(ctx)
	}
	it, err := d.st.Get(ctx, it.ID)
	if err != nil {
		return ItemView{}, err
	}
	v := d.view(it, time.Now())
	if it.State == model.StateQueued {
		pos, err := d.queuePositions(ctx)
		if err != nil {
			return ItemView{}, err
		}
		d.markQueued(&v, it, pos)
	}
	return v, nil
}

// queuePositions numbers the queued items in admission order, over all sessions.
// Nested tasks start outside the queue and take no position.
func (d *server) queuePositions(ctx context.Context) (map[model.ItemID]int, error) {
	active, err := d.st.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	pos := map[model.ItemID]int{}
	for _, it := range active {
		if it.State == model.StateQueued && it.ParentID == "" {
			pos[it.ID] = len(pos) + 1
		}
	}
	return pos, nil
}

func (d *server) markQueued(v *ItemView, it *model.Item, pos map[model.ItemID]int) {
	v.Position = pos[it.ID]
	if at, ok := d.sched.ExpectedStart(it.ID); ok {
		v.ExpectedStart = optTime(at)
	}
	if dec, ok := d.sched.Blocked(it.ID); ok {
		v.BlockedBy, v.BlockedDetail = dec.Blocker, dec.Detail
	}
}

func (d *server) submit(ctx context.Context, raw json.RawMessage) (any, error) {
	var a SubmitArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	if err := d.router.CheckClient(a.ClientType, a.SessionID, a.NoNotify, exec.LookPath); err != nil {
		return nil, &protocol.Error{Code: protocol.CodeRejected, Message: err.Error()}
	}
	prio, err := model.ParsePriority(a.Priority)
	if err != nil {
		return nil, badRequest("%v", err)
	}
	it, err := d.sched.Submit(ctx, scheduler.SubmitRequest{
		Profile: a.Profile, ProfileDerived: a.ProfileDerived, NoNotify: a.NoNotify, Name: a.Name, Argv: a.Argv, Cwd: a.Cwd, Env: a.Env, Limit: a.Limit, Expected: a.Expected, CPUs: a.CPUs,
		Timeout:  time.Duration(a.TimeoutSeconds) * time.Second,
		Priority: prio, SessionID: a.SessionID, ClientType: a.ClientType, Project: a.Project,
		IdemKey: a.IdemKey, GitRev: a.GitRev, GitDirty: a.GitDirty, ParentID: a.Within,
	})
	if err != nil {
		return nil, err
	}
	v, err := d.afterPassView(ctx, it)
	if err != nil {
		return nil, err
	}
	v.KnownNames = d.knownNames(ctx, it.Profile)
	v.CPUHint = cpuHint(it.Argv, it.CPUs, d.host.NumCPU())
	return v, nil
}

// knownNames lists, most recent first, up to five task names of profile's repo
// that have history, when profile itself has none: a run-specific name (a wave,
// a ticket, a version) starts an empty history the next run cannot use.
func (d *server) knownNames(ctx context.Context, profile string) []string {
	root, _, ok := cutLast(profile, ":")
	if !ok {
		return nil
	}
	ps, err := d.st.Profiles(ctx)
	if err != nil {
		return nil
	}
	var same []store.ProfileInfo
	for _, p := range ps {
		if p.Name == profile {
			return nil
		}
		if r, _, ok := cutLast(p.Name, ":"); ok && r == root && p.Runs > 0 {
			same = append(same, p)
		}
	}
	slices.SortFunc(same, func(a, b store.ProfileInfo) int { return b.LastEnded.Compare(a.LastEnded) })
	var out []string
	for _, p := range same[:min(len(same), 5)] {
		out = append(out, p.Name[len(root)+1:])
	}
	return out
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func (d *server) list(ctx context.Context, raw json.RawMessage) (any, error) {
	var a listArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	items, err := d.st.List(ctx, store.ListFilter{SessionID: a.SessionID, IncludeTerminal: a.All, WithUnacked: a.SessionID != ""})
	if err != nil {
		return nil, err
	}
	pos, err := d.queuePositions(ctx)
	if err != nil {
		return nil, err
	}
	byItem := map[model.ItemID][]EventView{}
	if a.SessionID != "" {
		evs, err := d.st.UnackedSessionEvents(ctx, a.SessionID)
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			byItem[e.ItemID] = append(byItem[e.ItemID], eventView(e))
		}
	}
	now := time.Now()
	views := make([]ItemView, 0, len(items))
	for _, it := range items {
		v := d.view(it, now)
		if it.State == model.StateQueued {
			d.markQueued(&v, it, pos)
		}
		v.Events = byItem[it.ID]
		views = append(views, v)
	}
	return views, nil
}

func (d *server) logs(ctx context.Context, raw json.RawMessage, w protocol.StreamWriter) (any, error) {
	var a LogsArgs
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	var name string
	switch a.Stream {
	case "", "stdout":
		name = "stdout.log"
	case "stderr":
		name = "stderr.log"
	default:
		return nil, badRequest("stream must be stdout or stderr")
	}
	if a.Tail < 0 {
		return nil, badRequest("tail must not be negative")
	}
	it, err := d.st.Get(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	if it.LogsPruned {
		v := LogLines{Lines: []string{}, Pruned: true}
		if a.Follow {
			if err := w.Send(v); err != nil {
				return nil, err
			}
		}
		return v, nil
	}
	path := ""
	if dir := d.logDir(it); dir != "" {
		path = filepath.Join(dir, name)
	}

	f, err := os.Open(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var size, off int64
	if f != nil {
		defer f.Close()
		if fi, err := f.Stat(); err == nil {
			size = fi.Size()
		}
		if a.Tail > 0 {
			off, err = tailStart(f, size, a.Tail)
			if err != nil {
				return nil, err
			}
		}
	}
	if !a.Follow {
		if f == nil {
			return LogLines{Lines: []string{}}, nil
		}
		truncated := a.MaxBytes > 0 && size-off > a.MaxBytes
		if truncated {
			off = size - a.MaxBytes
		}
		buf := make([]byte, size-off)
		if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
			return nil, err
		}
		return LogLines{Lines: splitLines(string(buf)), Truncated: truncated}, nil
	}
	return LogLines{}, d.follow(ctx, a.ID, path, off, followDone(it), w)
}

// followDone says when a follow of it's logs is over (once the file is drained):
// a task at a terminal state, a reservation once it is not tearing down or its
// attempt changed.
func followDone(it *model.Item) func(*model.Item) bool {
	if !it.IsReservation() {
		return func(x *model.Item) bool { return x.State.Terminal() }
	}
	attempt := it.TeardownAttempt
	return func(x *model.Item) bool {
		return x.State != model.StateTearingDown || x.TeardownAttempt != attempt
	}
}

// follow streams complete lines appended from off until done(item) and the file is drained.
func (d *server) follow(ctx context.Context, id model.ItemID, path string, off int64, done func(*model.Item) bool, w protocol.StreamWriter) error {
	var pending []byte
	for {
		// Sample the state first: whatever was written before it went terminal is read below.
		it, err := d.st.Get(ctx, id)
		if err != nil {
			return err
		}
		terminal := done(it)
		chunk, err := readFrom(path, off)
		if err != nil {
			return err
		}
		off += int64(len(chunk))
		pending = append(pending, chunk...)
		var lines []string
		if i := bytes.LastIndexByte(pending, '\n'); i >= 0 {
			lines = splitLines(string(pending[:i+1]))
			pending = append([]byte(nil), pending[i+1:]...)
		}
		if terminal && len(chunk) == 0 && len(pending) > 0 {
			lines = append(lines, string(pending))
			pending = nil
		}
		if len(lines) > 0 {
			if err := w.Send(LogLines{Lines: lines}); err != nil {
				return err
			}
		}
		if terminal && len(chunk) == 0 {
			return nil
		}
		if len(chunk) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(followPoll):
		}
	}
}

func readFrom(path string, off int64) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() <= off {
		return nil, nil
	}
	buf := make([]byte, min(fi.Size()-off, 1<<20))
	n, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return []string{}
	}
	return strings.Split(s, "\n")
}

// stderrTailLines is how much of a failed task's stderr wait and result show:
// enough for the error, so the agent needs no aq logs call for it.
const stderrTailLines = 5

// stderrTail is the last lines of a failed task's stderr.log, each cut to 300
// bytes; nil for anything else or when the log cannot be read.
func (d *server) stderrTail(it *model.Item) []string {
	dir := d.logDir(it)
	if it.IsReservation() || it.State != model.StateFailed || dir == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(dir, "stderr.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	off, err := tailStart(f, fi.Size(), stderrTailLines)
	if err != nil {
		return nil
	}
	buf := make([]byte, min(fi.Size()-off, 64<<10))
	n, _ := f.ReadAt(buf, off)
	lines := splitLines(string(buf[:n]))
	for i, l := range lines {
		if len(l) > 300 {
			lines[i] = l[:300] + "…"
		}
	}
	return lines
}

// tailStart returns the offset where the last n lines of f (size bytes) begin.
func tailStart(f *os.File, size int64, n int) (int64, error) {
	const chunk = 64 << 10
	end := size
	buf := make([]byte, chunk)
	first := true
	count := 0
	for end > 0 {
		start := max(end-chunk, 0)
		b := buf[:end-start]
		if _, err := f.ReadAt(b, start); err != nil && err != io.EOF {
			return 0, err
		}
		for i := len(b) - 1; i >= 0; i-- {
			if b[i] != '\n' {
				first = false
				continue
			}
			// A newline ending the file terminates the last line rather than starting a new one.
			if first && start+int64(i) == size-1 {
				first = false
				continue
			}
			first = false
			if count++; count == n {
				return start + int64(i) + 1, nil
			}
		}
		end = start
	}
	return 0, nil
}

func (d *server) ping(ctx context.Context) (pingResult, error) {
	p := pingResult{Version: Version, PID: os.Getpid(), Recovering: d.recovering.Load(), Webhook: WebhookStatus{Configured: d.cfg.Webhook.URL != ""}}
	for _, a := range d.cfg.Agents {
		v := AdapterStatus{Name: a.Name, Delivery: a.Delivery, OK: true, Detail: "client-wait: delivered by aq wait"}
		if a.Delivery == config.DeliveryPush {
			if _, err := exec.LookPath(a.Command[0]); err != nil {
				v.OK = false
				v.Detail = a.Command[0] + " not found in daemon PATH"
			} else {
				v.Detail = a.Command[0] + " available in daemon PATH"
			}
		}
		p.Adapters = append(p.Adapters, v)
	}
	var err error
	p.PendingEvents, err = d.st.CountPending(ctx)
	if err != nil {
		return p, err
	}
	p.Webhook.LastError, err = d.st.LastDeliveryError(ctx, model.ChannelWebhook)
	return p, err
}
