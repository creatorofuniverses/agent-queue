package daemon

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/creatorofuniverses/agent-queue/internal/units"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

type worktreesRequest struct {
	Repo   string `json:"repo"`
	Size   bool   `json:"size"`
	Rescan bool   `json:"rescan"`
}

const worktreeReportTTL = time.Minute

// The cache lock also protects server.wtFlight so looking up a report and
// joining or starting a scan are atomic.
type worktreeCache struct {
	mu     sync.Mutex
	report *worktree.Report
	gen    uint64
}

func (c *worktreeCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.report = nil
}

type worktreePass struct {
	gen    uint64
	done   chan struct{}
	report worktree.Report
	err    error
}

func (d *server) worktreeScanOpts(repoFilter string, explicitPaths []string, discoverAll, strictProc, measureSize, includeSeeds bool) worktree.ScanOptions {
	procRoot := d.wtProcRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	opts := worktree.ScanOptions{
		Home: d.home, ProcRoot: procRoot, StaleAfter: d.cfg.Worktrees.StaleAfter,
		ScanRoots: d.cfg.Worktrees.ScanRoots, RepoFilter: repoFilter, ExplicitPaths: explicitPaths,
		DiscoverAll: discoverAll, StrictProc: strictProc, MeasureSize: measureSize, DockerMounts: d.wtDockerMounts,
	}
	if d.st != nil {
		opts.ActivePathsFunc = d.st.ActiveProjectPaths
		if includeSeeds {
			opts.SeedPathsFunc = d.st.KnownProjectPaths
		}
	}
	if includeSeeds && d.lastSessions != nil {
		if sessions := d.lastSessions.Load(); sessions != nil {
			for _, session := range *sessions {
				if session.Cwd != "" {
					opts.SeedPaths = append(opts.SeedPaths, session.Cwd)
				}
			}
		}
	}
	return opts
}

func (d *server) scanWorktrees(ctx context.Context, opts worktree.ScanOptions) (worktree.Report, error) {
	if d.wtScanFunc != nil {
		return d.wtScanFunc(ctx, opts)
	}
	return worktree.Scan(ctx, opts)
}

func (d *server) scanWorktreeReport(ctx context.Context, req worktreesRequest) (worktree.Report, error) {
	opts := d.worktreeScanOpts(req.Repo, nil, false, false, req.Size, req.Repo == "")
	return d.scanWorktrees(ctx, opts)
}

func (d *server) worktreesReport(ctx context.Context, req worktreesRequest) (worktree.Report, error) {
	if req.Repo != "" || req.Size {
		return d.scanWorktreeReport(ctx, req)
	}
	if err := ctx.Err(); err != nil {
		return worktree.Report{}, err
	}

	cache := &d.wtCache
	cache.mu.Lock()
	if r := cache.report; !req.Rescan && r != nil && time.Since(r.At) < worktreeReportTTL {
		cache.mu.Unlock()
		return *r, nil
	}
	pass := d.wtFlight
	if pass == nil || pass.gen != cache.gen {
		scanCtx := d.wtCtx
		if scanCtx == nil {
			scanCtx = context.WithoutCancel(ctx)
		}
		if err := scanCtx.Err(); err != nil {
			cache.mu.Unlock()
			return worktree.Report{}, err
		}
		pass = &worktreePass{gen: cache.gen, done: make(chan struct{})}
		d.wtFlight = pass
		d.wtWG.Add(1)
		go d.runWorktreePass(scanCtx, pass)
	}
	cache.mu.Unlock()

	// A disconnected caller can leave while the daemon finishes the shared scan.
	select {
	case <-ctx.Done():
		return worktree.Report{}, ctx.Err()
	case <-pass.done:
		return pass.report, pass.err
	}
}

func (d *server) runWorktreePass(ctx context.Context, pass *worktreePass) {
	defer d.wtWG.Done()
	pass.report, pass.err = d.scanWorktreeReport(ctx, worktreesRequest{})
	cache := &d.wtCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if pass.err == nil && ctx.Err() == nil && pass.gen == cache.gen {
		cache.report = &pass.report
	}
	if d.wtFlight == pass {
		d.wtFlight = nil
	}
	close(pass.done)
}

func (d *server) waitWorktreeShutdown(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		d.wtWG.Wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

func (d *server) worktreesCleanPlan(ctx context.Context, req worktree.PlanRequest) (worktree.Plan, error) {
	if !req.Stale && !req.Prunable && len(req.Paths) == 0 {
		return worktree.Plan{}, badRequest("select worktrees by path, --stale, or --prunable")
	}
	opts := d.worktreeScanOpts(req.Repo, req.Paths, req.Stale || req.Prunable, true, true, req.Repo == "")
	report, err := d.scanWorktrees(ctx, opts)
	if err != nil {
		return worktree.Plan{}, err
	}
	return worktree.BuildPlan(report, req, d.cfg.Worktrees.DeleteMergedBranches)
}

func (d *server) worktreesClean(ctx context.Context, req worktree.ExecuteRequest) (worktree.Result, error) {
	if err := d.cleanMu.lock(ctx); err != nil {
		return worktree.Result{}, err
	}
	defer d.cleanMu.unlock()

	opts := d.worktreeScanOpts("", nil, false, true, false, false)
	res, err := worktree.Execute(ctx, opts, req)
	if len(res.Removed) > 0 || len(res.PartialFailures) > 0 {
		at := time.Now()
		d.wtCache.invalidate()
		d.invalidateTmpReport(at)
		slog.Info("worktrees clean",
			"removed", len(res.Removed),
			"skipped", len(res.Skipped),
			"partial_failures", len(res.PartialFailures),
			"freed", units.FormatSize(res.FreedBytes),
		)
		if len(res.PartialFailures) > 0 {
			slog.Warn("worktrees clean partially failed", "targets", res.PartialFailures)
		}
	}
	return res, err
}
