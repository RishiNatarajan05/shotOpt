package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/ffx"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
	"github.com/RishiNatarajan05/shotopt/internal/sched"
	"github.com/RishiNatarajan05/shotopt/internal/shots"
	"github.com/RishiNatarajan05/shotopt/internal/toolver"
)

// setup is everything a scheduler or a worker needs to agree on. Both build it
// the same way from the same config and manifest, which is what lets a worker
// resolve a job key to the identical grid job the scheduler enqueued.
type setup struct {
	Cfg      config.Config
	Manifest *shots.Manifest
	Plan     *grid.Plan
	Index    *sched.Index
	Store    *grid.Store
	FFX      ffx.Runner
	RunID    string
}

// loadSetup builds the plan and derives the run id.
//
// The run id is a hash of the things that would make two runs incomparable:
// the source content, the encode identity, the grid and the target. Two
// invocations that agree on all of those join the same run and share its
// cached progress; change any of them and you get a new run rather than a
// silently mixed one.
func loadSetup(ctx context.Context, cfgPath, manifestPath string) (*setup, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	path := manifestPath
	if path == "" {
		path = filepath.Join(cfg.Paths.Artifacts, "shots.json")
	}
	m, err := shots.Load(path)
	if err != nil {
		return nil, err
	}
	versions, err := toolver.Detect(ctx, cfg.Tools.FFmpeg)
	if err != nil {
		return nil, fmt.Errorf("detect tool versions: %w", err)
	}
	plan, err := grid.NewPlan(cfg, m, versions, cfg.Paths.Artifacts)
	if err != nil {
		return nil, err
	}
	plan.ManifestPath = path
	store, err := grid.NewStore(plan.RecordDir)
	if err != nil {
		return nil, err
	}

	h := sha256.New()
	fmt.Fprintf(h, "source=%s\n", m.Source.SHA256)
	fmt.Fprintf(h, "encode=%s\n", cfg.EncodeKey())
	fmt.Fprintf(h, "shots=%d\n", len(m.Shots))
	fmt.Fprintf(h, "points=%d\n", len(plan.Points))
	fmt.Fprintf(h, "target=%.4f\n", cfg.Opt.TargetVMAF)
	runID := "run-" + hex.EncodeToString(h.Sum(nil))[:16]

	return &setup{
		Cfg: cfg, Manifest: m, Plan: plan, Index: sched.NewIndex(plan), Store: store,
		FFX:   ffx.Runner{FFmpeg: cfg.Tools.FFmpeg, FFprobe: cfg.Tools.FFprobe},
		RunID: runID,
	}, nil
}

func openQueue(ctx context.Context, cfg config.Config, dbURL string) (*queue.Queue, error) {
	url := dbURL
	if url == "" {
		url = cfg.Workers.DatabaseURL
	}
	q, err := queue.Open(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("%w\n\nIs Postgres up? Try: make db-up", err)
	}
	return q, nil
}

// ---------------------------------------------------------------- run

// cmdRun enqueues the DAG and supervises a pool of worker processes.
//
// Workers are separate processes, not goroutines. Phase 5 kills them with
// SIGKILL at random points, and a signal cannot target a goroutine: the
// fault-tolerance claim this project makes is only testable if a worker is a
// thing the operating system can destroy.
func cmdRun(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	dbURL := fs.String("db", "", "Postgres URL (default workers.database_url)")
	workers := fs.Int("workers", 0, "worker processes to start (default workers.count)")
	fresh := fs.Bool("fresh", false, "drop the job tables before enqueueing")
	enqueueOnly := fs.Bool("enqueue-only", false, "write the DAG and exit without starting workers")
	noWorkers := fs.Bool("no-workers", false, "do not start workers; wait for external ones")
	force := fs.Bool("force", false, "redo work that is already cached; use this for scaling measurements")
	leaseSec := fs.Int("lease", 0, "lease seconds (default workers.lease_seconds); shorter means faster recovery from a killed worker")
	quiet := fs.Bool("quiet", false, "suppress the per-job worker log")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	s, err := loadSetup(ctx, *cfgPath, *manifestPath)
	if err != nil {
		return err
	}
	q, err := openQueue(ctx, s.Cfg, *dbURL)
	if err != nil {
		return err
	}
	defer q.Close()

	if *fresh {
		if err := q.Reset(ctx); err != nil {
			return err
		}
	} else if err := q.Migrate(ctx); err != nil {
		return err
	}
	if err := q.EnsureRun(ctx, s.RunID, s.Manifest.Source.Path, s.Cfg.EncodeKey()); err != nil {
		return err
	}

	specs, err := sched.BuildDAG(s.Plan, s.Cfg)
	if err != nil {
		return err
	}
	inserted, err := q.Enqueue(ctx, s.RunID, specs)
	if err != nil {
		return err
	}

	n := *workers
	if n <= 0 {
		n = s.Cfg.Workers.Count
	}
	if n < 1 {
		n = 1
	}

	fmt.Printf("run       : %s\n", s.RunID)
	fmt.Printf("source    : %s (%dx%d, %d frames)\n",
		s.Manifest.Source.Path, s.Manifest.Source.Width, s.Manifest.Source.Height, s.Manifest.Source.Frames)
	fmt.Printf("dag       : %d jobs (%d newly enqueued, %d already present)\n",
		len(specs), inserted, len(specs)-inserted)
	byKind := map[string]int{}
	for _, sp := range specs {
		byKind[sp.Kind]++
	}
	for _, k := range []string{queue.KindExtract, queue.KindEncode, queue.KindScore, queue.KindOptimize, queue.KindPackage} {
		if byKind[k] > 0 {
			fmt.Printf("            %-9s %d\n", k, byKind[k])
		}
	}
	leaseShown := s.Cfg.Workers.LeaseSeconds
	if *leaseSec > 0 {
		leaseShown = *leaseSec
	}
	fmt.Printf("threads   : %d per encode, fixed regardless of worker count\n", s.Cfg.Encode.Threads)
	fmt.Printf("lease     : %ds, reaped every %ds by every worker\n", leaseShown, leaseShown/4)

	if *enqueueOnly {
		fmt.Println("\nenqueued only; start workers with 'shotopt worker'")
		return nil
	}

	started := time.Now()
	if !*noWorkers {
		fmt.Printf("workers   : starting %d processes\n\n", n)
		if err := superviseWorkers(ctx, n, *cfgPath, *manifestPath, *dbURL, *quiet, *force, *leaseSec); err != nil {
			return err
		}
	} else {
		fmt.Printf("workers   : none started; waiting for external workers\n\n")
		if err := waitForRun(ctx, q, s.RunID); err != nil {
			return err
		}
	}
	wall := time.Since(started)

	st, err := q.Status(ctx, s.RunID)
	if err != nil {
		return err
	}
	fmt.Println()
	printStatus(st)
	fmt.Printf("\nwall      : %.1f s with %d workers\n", wall.Seconds(), n)

	t := st.Totals()
	if t.Dead > 0 {
		return fmt.Errorf("%d jobs are dead; the run did not complete", t.Dead)
	}
	if !st.Finished() {
		return fmt.Errorf("workers exited with %d jobs still unfinished", t.Pending+t.Ready+t.Running)
	}
	fmt.Printf("selection : %s\n", filepath.Join(s.Cfg.Paths.Artifacts, "selection.json"))
	fmt.Printf("stream    : %s\n", filepath.Join(s.Cfg.Paths.Artifacts, "hls", "master.m3u8"))
	return nil
}

// superviseWorkers starts n worker processes and waits for all of them.
//
// A worker that exits non-zero does not abort the others: the queue, not the
// supervisor, is what decides whether the run succeeded, and a crashed worker
// is a condition the queue is built to survive. The supervisor reports it and
// lets the remaining workers finish the job.
func superviseWorkers(ctx context.Context, n int, cfgPath, manifestPath, dbURL string, quiet, force bool, leaseSec int) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate this binary to start workers: %w", err)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		args := []string{"worker", "-config", cfgPath, "-id", fmt.Sprintf("w%d", i+1)}
		if manifestPath != "" {
			args = append(args, "-manifest", manifestPath)
		}
		if dbURL != "" {
			args = append(args, "-db", dbURL)
		}
		if quiet {
			args = append(args, "-quiet")
		}
		if force {
			args = append(args, "-force")
		}
		if leaseSec > 0 {
			args = append(args, "-lease", fmt.Sprint(leaseSec))
		}
		cmd := exec.Command(self, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start worker %d: %w", i+1, err)
		}
		wg.Add(1)
		go func(i int, cmd *exec.Cmd) {
			defer wg.Done()
			errs[i] = cmd.Wait()
		}(i, cmd)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			fmt.Fprintf(os.Stderr, "worker w%d exited: %v\n", i+1, err)
		}
	}
	return nil
}

// waitForRun polls until every job is terminal.
func waitForRun(ctx context.Context, q *queue.Queue, runID string) error {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		st, err := q.Status(ctx, runID)
		if err != nil {
			return err
		}
		if st.Finished() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// ---------------------------------------------------------------- worker

func cmdWorker(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	dbURL := fs.String("db", "", "Postgres URL (default workers.database_url)")
	id := fs.String("id", "", "worker id (default host-pid)")
	kinds := fs.String("kinds", "", "comma-separated job kinds to take (default: any)")
	noReap := fs.Bool("no-reap", false, "do not return expired leases to the queue (every worker reaps by default)")
	quiet := fs.Bool("quiet", false, "suppress the per-job log")
	force := fs.Bool("force", false, "redo work that is already cached")
	leaseSec := fs.Int("lease", 0, "lease seconds (default workers.lease_seconds)")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	s, err := loadSetup(ctx, *cfgPath, *manifestPath)
	if err != nil {
		return err
	}
	q, err := openQueue(ctx, s.Cfg, *dbURL)
	if err != nil {
		return err
	}
	defer q.Close()

	workerID := *id
	if workerID == "" {
		host, _ := os.Hostname()
		workerID = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	lease := time.Duration(s.Cfg.Workers.LeaseSeconds) * time.Second
	if *leaseSec > 0 {
		lease = time.Duration(*leaseSec) * time.Second
	}

	var kindList []string
	if *kinds != "" {
		kindList = strings.Split(*kinds, ",")
	}

	var log *os.File
	if !*quiet {
		log = os.Stdout
	}
	w := &sched.Worker{
		ID: workerID, RunID: s.RunID, Q: q, Cfg: s.Cfg, FFX: s.FFX,
		Plan: s.Plan, Index: s.Index, Store: s.Store,
		Lease: lease, Heartbeat: lease / 3, Kinds: kindList, NoReap: *noReap, Force: *force,
		IndexPath: s.Plan.IndexPath,
	}
	if log != nil {
		w.Log = log
	}

	st, err := w.Run(ctx)
	// The summary is printed even when Run failed: a worker that gave up
	// because the queue stayed unreachable did real work first, and losing
	// that count would make a chaos run harder to explain than it needs to be.
	if !*quiet {
		fmt.Printf("[%s] done: %d claimed, %d completed, %d failed, %d lost to a stale lease\n",
			workerID, st.Claimed, st.Completed, st.Failed, st.Stale)
		if st.QueueOutages > 0 {
			fmt.Printf("[%s]   rode out %d queue outage(s), %.1f s waiting\n",
				workerID, st.QueueOutages, st.QueueWaitSeconds)
		}
		for _, k := range sortedKeys(st.ByKind) {
			fmt.Printf("[%s]   %-9s %4d jobs  %8.1f s\n", workerID, k, st.ByKind[k], st.Seconds[k])
		}
	}
	return err
}

// ---------------------------------------------------------------- status

func cmdStatus(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	dbURL := fs.String("db", "", "Postgres URL (default workers.database_url)")
	watch := fs.Duration("watch", 0, "refresh at this interval until the run finishes, e.g. 2s")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	s, err := loadSetup(ctx, *cfgPath, *manifestPath)
	if err != nil {
		return err
	}
	q, err := openQueue(ctx, s.Cfg, *dbURL)
	if err != nil {
		return err
	}
	defer q.Close()

	for {
		st, err := q.Status(ctx, s.RunID)
		if err != nil {
			return err
		}
		if *watch > 0 {
			// Clear and home, so a watched status stays in place instead of
			// scrolling. Plain ANSI, no dependency.
			fmt.Print("\033[H\033[2J")
		}
		printStatus(st)
		if *watch <= 0 || st.Finished() {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*watch):
		}
	}
}

func printStatus(st *queue.Status) {
	fmt.Printf("run       : %s\n", st.RunID)
	fmt.Printf("source    : %s\n", st.Source)
	fmt.Printf("started   : %s (%s ago)\n",
		st.CreatedAt.Local().Format("15:04:05"), time.Since(st.CreatedAt).Round(time.Second))
	fmt.Println()
	fmt.Printf("  %-9s %7s %7s %7s %7s %7s %7s  %s\n",
		"stage", "pending", "ready", "running", "done", "dead", "total", "progress")
	for _, k := range st.Kinds {
		printKindRow(k.Kind, k)
	}
	t := st.Totals()
	fmt.Printf("  %-9s %7s %7s %7s %7s %7s %7s\n", "", "", "", "", "", "", "")
	printKindRow("total", t)

	if len(st.Workers) > 0 {
		fmt.Println()
		fmt.Println("  workers holding a lease:")
		for _, w := range st.Workers {
			fmt.Printf("    %-24s %d job(s), lease to %s\n",
				w.WorkerID, w.Running, w.Expires.Local().Format("15:04:05"))
		}
	}
	if len(st.DeadJobs) > 0 {
		fmt.Println()
		fmt.Printf("  dead jobs (%d shown):\n", len(st.DeadJobs))
		for _, d := range st.DeadJobs {
			msg := d.Error
			if len(msg) > 70 {
				msg = msg[:70] + "..."
			}
			fmt.Printf("    %-9s %-14s %d attempts: %s\n", d.Kind, short12(d.Key), d.Attempts, msg)
		}
	}
	fmt.Println()
	if st.Finished() {
		if t.Dead > 0 {
			fmt.Printf("  state   : FINISHED with %d dead jobs\n", t.Dead)
		} else {
			fmt.Printf("  state   : FINISHED, all %d jobs done\n", t.Done)
		}
	} else {
		fmt.Printf("  state   : running, %d of %d jobs terminal\n", t.Terminal(), t.Total())
	}
}

func printKindRow(name string, k queue.KindStatus) {
	total := k.Total()
	bar := ""
	if total > 0 {
		const width = 24
		filled := k.Done * width / total
		dead := k.Dead * width / total
		bar = strings.Repeat("#", filled) + strings.Repeat("!", dead) +
			strings.Repeat(".", width-filled-dead)
		bar = fmt.Sprintf("[%s] %3.0f%%", bar, 100*float64(k.Done)/float64(total))
	}
	fmt.Printf("  %-9s %7d %7d %7d %7d %7d %7d  %s\n",
		name, k.Pending, k.Ready, k.Running, k.Done, k.Dead, total, bar)
}

func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
