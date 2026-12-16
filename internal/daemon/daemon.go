// Package daemon wires the store, scheduler and socket server into the aq daemon.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	osexec "os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/creatorofuniverses/agent-queue/internal/agentsess"
	"github.com/creatorofuniverses/agent-queue/internal/config"
	"github.com/creatorofuniverses/agent-queue/internal/diskacct"
	"github.com/creatorofuniverses/agent-queue/internal/model"
	"github.com/creatorofuniverses/agent-queue/internal/notify"
	"github.com/creatorofuniverses/agent-queue/internal/platform"
	"github.com/creatorofuniverses/agent-queue/internal/protocol"
	"github.com/creatorofuniverses/agent-queue/internal/scheduler"
	"github.com/creatorofuniverses/agent-queue/internal/store"
	"github.com/creatorofuniverses/agent-queue/internal/tmpscan"
	"github.com/creatorofuniverses/agent-queue/internal/worktree"
)

// Version is reported by ping and aq version; release builds set it from git
// (see the justfile's build recipe).
var Version = "0.1.0-dev"

// Run starts the daemon and blocks until ctx ends (returning nil) or startup
// or serving fails. A recovery error is fatal: admission must not open on
// unreconciled state.
type Options struct {
	Usage    platform.UsageMeter
	OOMKills platform.OOMKillLog
	// Snapshot names who holds memory when the host guard engages; nil: not recorded.
	Snapshot func() (platform.MemorySnapshot, error)
	// Disk reads the disk-write counters the stats sampler accounts; nil: not sampled.
	Disk platform.DiskMeter
}

func Run(ctx context.Context, paths config.Paths, cfg config.Config, exec platform.Executor, host platform.HostMetrics, meter platform.StandMeter, opts Options) error {
	if err := os.MkdirAll(paths.RuntimeDir, 0o700); err != nil {
		return err
	}
	if err := privateDir(paths.StateDir); err != nil {
		return err
	}
	lock, err := flock(paths.Lock())
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return fmt.Errorf("daemon already running (lock %s held)", paths.Lock())
		}
		return err
	}
	defer lock.Close() // closing releases the flock

	mem, err := host.Memory()
	if err != nil {
		return fmt.Errorf("read host memory: %w", err)
	}
	if err := cfg.Validate(mem.Total, host.NumCPU()); err != nil {
		return err
	}
	tmp := PlanTmpRoot(cfg, os.Getuid(), host.FSUsage, true)
	paths.TmpRoot = tmp.Root
	switch {
	case tmp.Root == "":
		slog.Warn("task temp dirs stay in the state dir", "reason", tmp.Reason)
	case tmp.Reason != "":
		slog.Warn("task temp root not made yet; the temp gate holds and launches retry", "root", tmp.Root, "reason", tmp.Reason)
	}
	// A daemon with other state/runtime dirs on the same slice would stop this
	// one's units as orphans, so each slice (tasks and teardown) gets its own lock
	// at a fixed place.
	if paths.SliceLockDir == "" {
		return errors.New("slice lock directory is not set")
	}
	taskSlices := []string{cfg.SliceName, cfg.TeardownSliceName()}
	for _, slice := range taskSlices {
		l, err := lockSlice(paths, slice)
		if err != nil {
			return err
		}
		defer l.Close()
	}
	st, err := store.Open(paths.DB())
	if err != nil {
		return err
	}
	defer st.Close()
	if err := exec.EnsureSlice(ctx, cfg.PoolMemory); err != nil {
		return fmt.Errorf("ensure slice: %w", err)
	}
	if err := exec.EnsureTeardownSlice(ctx, teardownSliceMax(cfg)); err != nil {
		return fmt.Errorf("ensure teardown slice: %w", err)
	}

	router := notify.NewRouter(cfg)
	deliverers := map[model.Channel]notify.Deliverer{}
	for _, a := range cfg.Agents {
		if a.Delivery == config.DeliveryPush {
			deliverers[model.ExecChannel(a.Name)] = notify.NewExecDeliverer(a, osexec.LookPath)
		}
	}
	if cfg.Webhook.URL != "" {
		deliverers[model.ChannelWebhook] = notify.NewWebhookDeliverer(cfg.Webhook, nil)
	}
	outbox := notify.NewOutbox(st, cfg, paths, router, deliverers, time.Now)
	sched := scheduler.New(scheduler.Deps{Store: st, Exec: exec, Host: host, Meter: meter, Cfg: cfg, Paths: paths, Route: router.Route, OnEvents: outbox.Kick})
	if opts.Usage != nil {
		opts.Usage = &boundedUsage{inner: opts.Usage}
	}
	initialUsageDone := make(chan struct{})
	home, _ := os.UserHomeDir()
	d := &server{
		host: host, opts: opts, sched: sched, st: st, paths: paths, tmp: tmp, router: router, outbox: outbox, cfg: cfg, initialUsageDone: initialUsageDone,
		home:          home,
		lastDisk:      &atomic.Pointer[DiskRate]{},
		sessionReader: agentsess.NewReader(home, paths.RuntimeDir),
		lastSessions:  &atomic.Pointer[[]agentsess.Session]{},
		lastTmp:       &atomic.Pointer[tmpscan.Report]{},
		alerts:        newAlertSet(cfg),
	}
	d.tmpCache = newTmpCache(d.lastTmp)
	d.recovering.Store(true)
	if err := sched.Recover(ctx); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	started := time.Now().UTC()
	startRuntime(ctx, st, sched, router, started)
	d.recovering.Store(false)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.wtCtx = runCtx
	if mounts, ok := meter.(interface {
		RunningBindMounts(context.Context) ([]platform.BindMount, error)
	}); ok {
		d.wtDockerMounts = func(ctx context.Context) ([]worktree.DockerMount, error) {
			binds, err := mounts.RunningBindMounts(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]worktree.DockerMount, 0, len(binds))
			for _, bind := range binds {
				out = append(out, worktree.DockerMount(bind))
			}
			return out, nil
		}
	}
	const tmpRoot = "/tmp"
	emit := operatorEmitter(st, router, outbox.Kick)
	tmpOpts := tmpscan.Options{Root: tmpRoot, ProcRoot: "/proc", UID: os.Getuid(),
		OrphanAfter: cfg.TmpScan.OrphanAfter, Agents: cfg.Stats.AgentProcesses, TaskSlices: taskSlices}
	d.tmpOpts = tmpOpts
	watch := newTmpWatch(runCtx, d.lastTmp, d.alerts, func(ctx context.Context) (tmpscan.Report, error) {
		return tmpscan.Scan(ctx, tmpOpts)
	}, emit)
	watch.cache = d.tmpCache
	watch.auto = newTmpAutoClean(cfg.TmpScan.AutoClean, d.autoCleanTmp)
	d.rescan = watch.rescan

	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(runCtx)
	}()
	var loops sync.WaitGroup
	loops.Add(1)
	go func() { defer loops.Done(); outbox.Run(runCtx) }()
	if meter != nil {
		loops.Add(1)
		go func() {
			defer loops.Done()
			meter.Run(runCtx)
		}()
	}
	loops.Add(6)
	go func() { defer loops.Done(); runDashboard(runCtx, d, paths.Dashboard()) }()
	go func() { defer loops.Done(); RunRetention(runCtx, st, paths, cfg, 10*time.Minute) }()
	go func() { defer loops.Done(); watch.run(cfg.TmpScan.ScanInterval) }()
	go func() {
		defer loops.Done()
		RunStatsSampler(runCtx, SamplerDeps{Host: host, Usage: opts.Usage, Store: st, Pass: sched.LastPass, Pressure: sched.Pressure, Agents: cfg.Stats.AgentProcesses,
			Disk: opts.Disk, Acct: diskacct.New(), Alarm: diskacct.NewAlarm(cfg.Disk.AlertRate, cfg.Disk.AlertWindow),
			Emit: emit, LastDisk: d.lastDisk, Home: home, initialUsageDone: initialUsageDone,
			Sessions:     d.sessionReader,
			LastSessions: d.lastSessions, Alerts: d.alerts, TmpRoot: tmpRoot, LastTmp: d.lastTmp,
		}, cfg.Stats.SampleInterval)
	}()
	var engaged func()
	if opts.Snapshot != nil {
		r := &culpritRecorder{st: st, snapshot: opts.Snapshot}
		engaged = func() { r.engaged(runCtx) }
	}
	go func() {
		defer loops.Done()
		RunGuard(runCtx, exec, host, cfg, sched.SetGuardActive, sched.SetGuardCeiling, engaged, time.Second)
	}()
	go func() {
		defer loops.Done()
		RunIncidents(runCtx, host, st, sched.Pressure, func() (uint64, error) {
			a, e := exec.SliceOOMKills()
			if e != nil {
				return 0, e
			}
			b, e := exec.TeardownSliceOOMKills()
			if e != nil {
				return 0, e
			}
			return a + b, nil
		}, exec.OtherOOMKills, opts.OOMKills, 10*time.Second)
	}()

	err = protocol.Serve(runCtx, paths.Socket(), d.handle)
	cancel()
	<-schedDone
	loops.Wait()
	d.waitWorktreeShutdown(5 * time.Second)
	if ctx.Err() != nil {
		// A clean stop (systemctl restart, say): keep what lives only in memory.
		stopRuntime(st, sched, started, time.Now().UTC())
		return nil
	}
	return err
}

type server struct {
	host          platform.HostMetrics
	opts          Options
	router        *notify.Router
	outbox        *notify.Outbox
	cfg           config.Config
	sched         *scheduler.Scheduler
	st            *store.Store
	paths         config.Paths
	tmp           TmpPlan
	lastDisk      *atomic.Pointer[DiskRate]
	sessionReader agentsess.Reader
	lastSessions  *atomic.Pointer[[]agentsess.Session]
	lastTmp       *atomic.Pointer[tmpscan.Report]
	tmpCache      *tmpCache
	tmpOpts       tmpscan.Options
	cleanMu       ctxMutex
	alerts        *alertSet
	rescan        func(context.Context) (tmpscan.Report, error)
	recovering    atomic.Bool

	home           string
	wtCtx          context.Context
	wtCache        worktreeCache
	wtFlight       *worktreePass
	wtWG           sync.WaitGroup
	wtProcRoot     string
	wtDockerMounts func(context.Context) ([]worktree.DockerMount, error)
	wtScanFunc     func(context.Context, worktree.ScanOptions) (worktree.Report, error)

	initialUsageDone <-chan struct{}
}

func lockSlice(paths config.Paths, slice string) (*os.File, error) {
	f, err := flock(paths.SliceLock(slice))
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, fmt.Errorf("another aq daemon already manages slice %s (lock %s held)", slice, paths.SliceLock(slice))
	}
	return f, err
}

// teardownSliceMax is teardown_concurrency × teardown_memory, saturating.
func teardownSliceMax(cfg config.Config) uint64 {
	r := cfg.Reservations
	n := uint64(max(r.TeardownConcurrency, 1))
	if r.TeardownMemory > math.MaxUint64/n {
		return math.MaxUint64
	}
	return n * r.TeardownMemory
}

// flock opens (creating) path and takes an exclusive non-blocking lock on it.
func flock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// privateDir creates dir 0700, or makes an existing one of ours 0700: it holds
// the database and job logs. A directory owned by someone else is refused.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if st.Mode().Perm() == 0o700 {
		return nil
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("state dir %s is not owned by this user", dir)
	}
	return os.Chmod(dir, 0o700)
}
