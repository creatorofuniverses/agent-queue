package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/config"
	"github.com/creatorofuniverses/agent-queue/internal/cron"
	"github.com/creatorofuniverses/agent-queue/internal/model"
	"github.com/creatorofuniverses/agent-queue/internal/platform"
	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/tmpclean"
	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
	"github.com/creatorofuniverses/agent-queue/internal/units"
)

// errAutoCleanRefresh marks a pass whose deletion succeeded but whose post-clean
// refresh scan failed; autoCleanTmp already logged the underlying error.
var errAutoCleanRefresh = errors.New("post-clean /tmp refresh failed")

// TmpResponse carries the inventory and current usage of its filesystem.
type TmpResponse struct {
	tmpscan.Report
	FS *platform.FSUsage `json:"fs"`
}

func (d *server) tmpReport(ctx context.Context, rescan bool) (TmpResponse, error) {
	if rescan && d.rescan != nil {
		report, err := d.rescan(ctx)
		if err != nil {
			return TmpResponse{}, err
		}
		return TmpResponse{Report: report, FS: d.scanFilesystem(report.Root)}, nil
	}
	if d.lastTmp != nil {
		if report := d.lastTmp.Load(); report != nil {
			return TmpResponse{Report: *report, FS: d.scanFilesystem(report.Root)}, nil
		}
	}
	return TmpResponse{}, &protocol.Error{Code: protocol.CodeUnavailable, Message: "no /tmp scan available yet"}
}

func (d *server) scanFilesystem(root string) *platform.FSUsage {
	if root == "" {
		return nil
	}
	fs, err := d.host.FSUsage(root)
	if err != nil {
		return nil
	}
	return &fs
}

// ctxMutex is a zero-value-usable mutual exclusion lock whose acquisition
// honors context cancellation so shutdown and disconnected RPCs never hang.
type ctxMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *ctxMutex) init() { m.ch = make(chan struct{}, 1) }

func (m *ctxMutex) lock(ctx context.Context) error {
	m.once.Do(m.init)
	select {
	case m.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ctxMutex) unlock() { <-m.ch }

// tmpCache coordinates all writers to the cached /tmp scan report so an older
// scan can neither overwrite a newer refresh nor repopulate an invalidated cache.
type tmpCache struct {
	mu   sync.Mutex
	ptr  *atomic.Pointer[tmpscan.Report]
	high time.Time
}

func newTmpCache(ptr *atomic.Pointer[tmpscan.Report]) *tmpCache {
	return &tmpCache{ptr: ptr}
}

func (c *tmpCache) store(r tmpscan.Report) {
	if c == nil || c.ptr == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.high.IsZero() && r.At.Before(c.high) {
		return
	}
	c.high = r.At
	cp := r
	c.ptr.Store(&cp)
}

func (c *tmpCache) invalidate(at time.Time) {
	if c == nil || c.ptr == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.After(c.high) {
		c.high = at
	}
	c.ptr.Store(nil)
}

func (d *server) storeTmpReport(r tmpscan.Report) {
	if d.tmpCache != nil {
		d.tmpCache.store(r)
		return
	}
	if d.lastTmp != nil {
		cp := r
		d.lastTmp.Store(&cp)
	}
}

func (d *server) invalidateTmpReport(at time.Time) {
	if d.tmpCache != nil {
		d.tmpCache.invalidate(at)
		return
	}
	if d.lastTmp != nil {
		d.lastTmp.Store(nil)
	}
}

func (d *server) tmpCleanPlan(ctx context.Context, req tmpclean.PlanRequest) (tmpclean.Plan, error) {
	if d.tmpOpts.Root == "" {
		return tmpclean.Plan{}, &protocol.Error{Code: protocol.CodeUnavailable, Message: "tmp cleanup is not available"}
	}
	if !req.Orphans && len(req.Paths) == 0 {
		return tmpclean.Plan{}, badRequest("specify --orphans or one or more paths")
	}
	opts := d.tmpOpts
	opts.AllProcesses = true
	report, err := tmpscan.Scan(ctx, opts)
	if err != nil {
		return tmpclean.Plan{}, err
	}
	d.storeTmpReport(report)
	return tmpclean.BuildPlan(ctx, report, req)
}

func (d *server) tmpClean(ctx context.Context, req tmpclean.ExecuteRequest) (tmpclean.Result, error) {
	if d.tmpOpts.Root == "" {
		return tmpclean.Result{}, &protocol.Error{Code: protocol.CodeUnavailable, Message: "tmp cleanup is not available"}
	}
	if err := d.cleanMu.lock(ctx); err != nil {
		return tmpclean.Result{}, err
	}
	defer d.cleanMu.unlock()

	res, err := tmpclean.Execute(ctx, d.tmpOpts, req)
	if err != nil {
		return tmpclean.Result{}, err
	}
	if len(res.Removed) > 0 {
		// Refresh the cached inventory so aq tmp, aq top and dashboard.json reflect freed space right away.
		if report, serr := tmpscan.Scan(ctx, d.tmpOpts); serr == nil {
			d.storeTmpReport(report)
		} else {
			if ctx.Err() == nil {
				slog.Warn("tmp clean: refresh scan", "err", serr)
			}
			d.invalidateTmpReport(time.Now())
		}
	}
	return res, nil
}

type autoCleanOutcome struct {
	cleaned   bool // at least one item was removed
	refreshed bool // post-clean scan succeeded and report is fresh
	report    tmpscan.Report
}

func (d *server) autoCleanTmp(ctx context.Context, report tmpscan.Report, trigger string, forceGit bool) autoCleanOutcome {
	if d.tmpOpts.Root == "" {
		return autoCleanOutcome{}
	}
	hasOrphan := false
	for _, it := range report.Items {
		if it.State == "orphan" {
			hasOrphan = true
			break
		}
	}
	if !hasOrphan {
		return autoCleanOutcome{}
	}

	if err := d.cleanMu.lock(ctx); err != nil {
		return autoCleanOutcome{}
	}
	defer d.cleanMu.unlock()

	plan, err := tmpclean.BuildPlan(ctx, report, tmpclean.PlanRequest{Orphans: true, ForceGit: forceGit})
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("tmp auto-clean: plan", "trigger", trigger, "err", err)
		}
		return autoCleanOutcome{}
	}
	if len(plan.Targets) == 0 {
		return autoCleanOutcome{}
	}

	res, err := tmpclean.Execute(ctx, d.tmpOpts, tmpclean.ExecuteRequest{Targets: plan.Targets, ForceGit: forceGit})
	if err != nil && ctx.Err() == nil {
		slog.Warn("tmp auto-clean: execute", "trigger", trigger, "err", err)
	}
	if len(res.Removed) == 0 {
		return autoCleanOutcome{}
	}
	slog.Info("tmp auto-clean",
		"trigger", trigger,
		"removed", len(res.Removed),
		"skipped", len(plan.Skipped)+len(res.Skipped),
		"freed", units.FormatSize(res.FreedBytes),
		"inodes", res.FreedInodes,
	)
	fresh, serr := tmpscan.Scan(ctx, d.tmpOpts)
	if serr != nil {
		if ctx.Err() == nil {
			slog.Warn("tmp auto-clean: refresh scan", "trigger", trigger, "err", serr)
		}
		return autoCleanOutcome{cleaned: true, refreshed: false}
	}
	return autoCleanOutcome{cleaned: true, refreshed: true, report: fresh}
}

type tmpAutoClean struct {
	cfg      config.TmpAutoCleanConfig
	schedule *cron.Schedule
	run      func(ctx context.Context, report tmpscan.Report, trigger string, forceGit bool) autoCleanOutcome
}

func newTmpAutoClean(cfg config.TmpAutoCleanConfig, run func(ctx context.Context, report tmpscan.Report, trigger string, forceGit bool) autoCleanOutcome) *tmpAutoClean {
	if !cfg.Enabled || run == nil {
		return nil
	}
	ac := &tmpAutoClean{cfg: cfg, run: run}
	if cfg.Cron != "" {
		sched, err := cron.Parse(cfg.Cron)
		if err != nil {
			slog.Warn("tmp auto-clean: invalid cron", "cron", cfg.Cron, "err", err)
		} else {
			ac.schedule = sched
		}
	}
	if ac.schedule == nil && ac.cfg.MinOrphans == 0 {
		return nil
	}
	return ac
}

type tmpPassMode uint8

const (
	tmpPassManual tmpPassMode = iota
	tmpPassScheduled
	tmpPassCron
)

type tmpWatch struct {
	ctx    context.Context
	last   *atomic.Pointer[tmpscan.Report]
	cache  *tmpCache
	alerts *alertSet
	scan   func(context.Context) (tmpscan.Report, error)
	emit   func(context.Context, model.Event)
	auto   *tmpAutoClean

	mu      sync.Mutex
	current *tmpPass
}

type tmpPass struct {
	done    chan struct{}
	started time.Time
	report  tmpscan.Report
	err     error
}

func newTmpWatch(ctx context.Context, last *atomic.Pointer[tmpscan.Report], alerts *alertSet,
	scan func(context.Context) (tmpscan.Report, error), emit func(context.Context, model.Event),
) *tmpWatch {
	return &tmpWatch{ctx: ctx, last: last, cache: newTmpCache(last), alerts: alerts, scan: scan, emit: emit}
}

func (w *tmpWatch) storeReport(r tmpscan.Report) {
	if w.cache != nil {
		w.cache.store(r)
	}
}

func (w *tmpWatch) invalidateReport() {
	if w.cache != nil {
		w.cache.invalidate(time.Now())
	}
}

// run takes an initial inventory and allows an interval between automatic scans.
// When automatic cleanup is enabled with a cron schedule, it also runs scheduled
// orphan cleanups on that cron schedule inside tracked passes.
func (w *tmpWatch) run(every time.Duration) {
	t := time.NewTimer(0)
	defer t.Stop()
	var cronTimer *time.Timer
	var cronCh <-chan time.Time
	var nextCron time.Time
	if w.auto != nil && w.auto.schedule != nil {
		nextCron = w.auto.schedule.Next(time.Now())
		if !nextCron.IsZero() {
			cronTimer = time.NewTimer(time.Until(nextCron))
			defer cronTimer.Stop()
			cronCh = cronTimer.C
		}
	}
	defer w.waitForShutdown()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-t.C:
			w.mu.Lock()
			pass := w.startScanLocked(tmpPassScheduled)
			w.mu.Unlock()
			if pass == nil {
				return
			}
			w.waitScheduled(pass, every)
			t.Reset(every)
		case <-cronCh:
			if now := time.Now(); now.Before(nextCron) {
				// Wall clock stepped backwards before the scheduled minute; wait again.
				cronTimer.Reset(time.Until(nextCron))
				continue
			}
			// Wait for any in-flight scan to finish, then run a dedicated tracked cron pass
			// so cleanup and refresh stay covered by waitForShutdown and rescan coalescing.
			for w.ctx.Err() == nil {
				w.mu.Lock()
				if w.current != nil {
					existing := w.current
					w.mu.Unlock()
					w.waitScheduled(existing, every)
					continue
				}
				pass := w.startScanLocked(tmpPassCron)
				w.mu.Unlock()
				if pass == nil {
					return
				}
				w.waitScheduled(pass, every)
				break
			}
			if w.ctx.Err() != nil {
				return
			}
			base := time.Now()
			if base.Before(nextCron) {
				base = nextCron
			}
			nextCron = w.auto.schedule.Next(base)
			if nextCron.IsZero() {
				cronCh = nil
			} else {
				cronTimer.Reset(time.Until(nextCron))
			}
		}
	}
}

func (w *tmpWatch) waitScheduled(pass *tmpPass, every time.Duration) {
	t := time.NewTimer(time.Until(pass.started.Add(every).Add(every)))
	defer t.Stop()
	warn := t.C
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-pass.done:
			if pass.err != nil && !errors.Is(pass.err, errAutoCleanRefresh) && w.ctx.Err() == nil {
				slog.Warn("scan /tmp", "err", pass.err)
			}
			return
		case <-warn:
			warn = nil
			select {
			case <-w.ctx.Done():
			case <-pass.done:
			default:
				slog.Warn("scan /tmp still running", "elapsed", time.Since(pass.started))
			}
		}
	}
}

func (w *tmpWatch) waitForShutdown() {
	w.mu.Lock()
	pass := w.current // The pass may have been started by a socket request or cron tick.
	w.mu.Unlock()
	if pass == nil {
		return
	}
	// A /proc read or cleanup I/O can block in the kernel even after cancellation.
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case <-pass.done:
	case <-t.C:
	}
}

// startScanLocked shares the current pass with callers. Joining a manual pass
// from the scheduler does not turn it into an alarm observation.
func (w *tmpWatch) startScanLocked(mode tmpPassMode) *tmpPass {
	if w.ctx.Err() != nil {
		return nil
	}
	if w.current == nil {
		pass := &tmpPass{done: make(chan struct{}), started: time.Now()}
		w.current = pass
		go w.scanOnce(pass, mode)
	}
	return w.current
}

func (w *tmpWatch) rescan(ctx context.Context) (tmpscan.Report, error) {
	w.mu.Lock()
	if w.current == nil {
		if last := w.last.Load(); last != nil && time.Since(last.At) < time.Minute {
			w.mu.Unlock()
			return *last, nil
		}
	}
	pass := w.startScanLocked(tmpPassManual)
	w.mu.Unlock()
	if pass == nil {
		return tmpscan.Report{}, w.ctx.Err()
	}

	// One caller leaving does not cancel the inventory shared by the others.
	select {
	case <-ctx.Done():
		return tmpscan.Report{}, ctx.Err()
	case <-pass.done:
		return pass.report, pass.err
	}
}

func (w *tmpWatch) scanOnce(pass *tmpPass, mode tmpPassMode) {
	report, err := w.scan(w.ctx)
	pass.err = err
	if err == nil && w.ctx.Err() == nil {
		pass.report = report
		w.storeReport(report)
		switch mode {
		case tmpPassScheduled:
			cleanedWithoutRefresh := false
			if w.auto != nil && w.auto.cfg.MinOrphans > 0 &&
				report.Complete && report.OrphanBytes >= w.auto.cfg.MinOrphans {
				out := w.auto.run(w.ctx, report, "size", w.auto.cfg.ForceGit)
				if w.ctx.Err() == nil && out.cleaned {
					if out.refreshed {
						report = out.report
						pass.report = report
						w.storeReport(report)
					} else {
						cleanedWithoutRefresh = true
						pass.err = errAutoCleanRefresh
						w.invalidateReport()
					}
				}
			}
			if !cleanedWithoutRefresh && w.alerts != nil && w.ctx.Err() == nil {
				if ev, fired := w.alerts.observeOrphans(report); fired && w.emit != nil {
					emitAlert(w.ctx, w.emit, model.EventTmpOrphans, report.At, ev, tmpAlertDetails(&report))
				}
			}
		case tmpPassCron:
			if w.auto != nil {
				out := w.auto.run(w.ctx, report, "cron", w.auto.cfg.ForceGit)
				if w.ctx.Err() == nil && out.cleaned {
					if out.refreshed {
						report = out.report
						pass.report = report
						w.storeReport(report)
					} else {
						pass.err = errAutoCleanRefresh
						w.invalidateReport()
					}
				}
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.current = nil
	close(pass.done)
}
