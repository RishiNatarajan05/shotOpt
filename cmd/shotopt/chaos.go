package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/chaos"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
	"github.com/RishiNatarajan05/shotopt/internal/sched"
)

// runReport is one seeded chaos run: the plan, what the driver observed, and
// the invariant verdicts. The batch writes these as JSON so the Python side
// can summarise the recovery distribution without touching Postgres.
type runReport struct {
	Seed     int64                `json:"seed"`
	Plan     chaos.Plan           `json:"plan"`
	Result   *chaos.Result        `json:"result"`
	Checks   chaos.Checks         `json:"checks"`
	Artifact chaos.ArtifactReport `json:"artifacts"`
	Passed   bool                 `json:"passed"`
}

type batchReport struct {
	Schema    string    `json:"schema"`
	StartedAt time.Time `json:"started_at"`
	Host      string    `json:"host"`
	Config    string    `json:"config"`
	RunID     string    `json:"run_id"`
	Workers   int       `json:"workers"`
	// Durations are Go time.Durations, which marshal as an integer count of
	// nanoseconds. The field names say so, because the first version called
	// them _ms while writing nanoseconds into most of them and real
	// milliseconds into this one, and the Python summary read the lease as
	// zero.
	Lease    time.Duration `json:"lease_ns"`
	Poll     time.Duration `json:"poll_interval_ns"`
	Jobs     int           `json:"jobs_in_dag"`
	Baseline string        `json:"baseline_selection"`
	Report   string        `json:"report_path"`
	Runs     []runReport   `json:"runs"`
	Passed   int           `json:"passed"`
	Failed   int           `json:"failed"`
	Wall     time.Duration `json:"wall_ns"`
}

// cmdChaos runs a batch of seeded chaos runs and checks the Phase 5
// invariants after each one.
//
// The shape of a run is: reset the queue, enqueue the same DAG a normal run
// would, start workers, inject the seed's fault schedule, wait, then check.
// Resetting between runs is deliberate -- a run that inherited the previous
// run's finished jobs would have almost nothing left to be killed during.
//
// The encode cache on disk is NOT reset, and workers run with -force, so each
// run redoes the same real work. That keeps every run comparable and keeps
// the kills landing mid-encode rather than between jobs.
func cmdChaos(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("chaos", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	dbURL := fs.String("db", "", "Postgres URL (default workers.database_url)")
	runs := fs.Int("runs", 20, "how many seeded chaos runs to do")
	seed0 := fs.Int64("seed", 1, "first seed; run n uses seed+n-1, so a batch is reproducible")
	workers := fs.Int("workers", 4, "worker processes per run")
	leaseSec := fs.Int("lease", 15, "lease seconds; recovery cannot beat this plus a quarter of it")
	kills := fs.Int("kills", 2, "SIGKILLed workers per run")
	pauses := fs.Int("pauses", 1, "workers paused past their lease per run")
	dbRestarts := fs.Int("db-restarts", 0, "Postgres outages per run")
	dbDownSec := fs.Int("db-down", 8, "seconds Postgres stays down per outage; 0 means a plain restart, which is usually too quick to hit any query")
	windowSec := fs.Int("window", 90, "seconds over which faults are scheduled")
	baseline := fs.String("baseline", "", "clean-run selection.json to compare against (default <artifacts>/baseline/selection.json)")
	out := fs.String("out", "", "write the JSON report here (default <artifacts>/chaos/report.json)")
	compose := fs.String("compose-service", "postgres", "docker compose service to restart for a db fault")
	keepGoing := fs.Bool("keep-going", false, "do every run even after one fails its invariants")
	deadlineSec := fs.Int("deadline", 1800, "seconds before the harness stops a run; must exceed how long the forced workload takes, or the run is reported as timed out rather than as a result")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *runs < 1 {
		return fmt.Errorf("runs must be at least 1, got %d", *runs)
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

	specs, err := sched.BuildDAG(s.Plan, s.Cfg)
	if err != nil {
		return err
	}

	selectionPath := filepath.Join(s.Cfg.Paths.Artifacts, "selection.json")
	basePath := *baseline
	if basePath == "" {
		basePath = filepath.Join(s.Cfg.Paths.Artifacts, "baseline", "selection.json")
	}
	if _, err := os.Stat(basePath); err != nil {
		return fmt.Errorf("no clean baseline to compare against at %s.\n"+
			"Make one first with:  shotopt chaos-baseline -config %s\n"+
			"Invariant 4 is 'final selections match a clean run', so the batch\n"+
			"refuses to run without the clean run to match: %w", basePath, *cfgPath, err)
	}

	outPath := *out
	if outPath == "" {
		outPath = filepath.Join(s.Cfg.Paths.Artifacts, "chaos-report.json")
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate this binary to start workers: %w", err)
	}
	host, _ := os.Hostname()
	lease := time.Duration(*leaseSec) * time.Second

	rep := batchReport{
		Schema:    "shotopt.chaos.batch/1",
		StartedAt: time.Now(),
		Host:      host,
		Config:    *cfgPath,
		RunID:     s.RunID,
		Workers:   *workers,
		Lease:     lease,
		Poll:      100 * time.Millisecond,
		Jobs:      len(specs),
		Baseline:  basePath,
		Report:    outPath,
	}

	fmt.Printf("chaos     : %d runs, seeds %d..%d\n", *runs, *seed0, *seed0+int64(*runs)-1)
	fmt.Printf("run       : %s, %d jobs\n", s.RunID, len(specs))
	fmt.Printf("workers   : %d, lease %s, reaped every %s by every worker\n", *workers, lease, lease/4)
	fmt.Printf("faults    : %d kills, %d pauses, %d db outages of %ds, over a %ds window\n",
		*kills, *pauses, *dbRestarts, *dbDownSec, *windowSec)
	fmt.Printf("deadline  : %ds per run\n", *deadlineSec)
	fmt.Printf("baseline  : %s\n", basePath)
	fmt.Printf("report    : %s\n\n", outPath)

	batchStart := time.Now()

	for i := 0; i < *runs; i++ {
		seed := *seed0 + int64(i)
		plan, err := chaos.BuildPlan(seed, chaos.PlanOptions{
			Workers:    *workers,
			Lease:      lease,
			Window:     time.Duration(*windowSec) * time.Second,
			Kills:      *kills,
			Pauses:     *pauses,
			DBRestarts: *dbRestarts,
			DBDownFor:  time.Duration(*dbDownSec) * time.Second,
		})
		if err != nil {
			return fmt.Errorf("seed %d: %w", seed, err)
		}

		fmt.Printf("run %2d/%d  seed %d\n", i+1, *runs, seed)
		for _, f := range plan.Faults {
			fmt.Printf("  plan    %s\n", f)
		}

		rr, err := oneChaosRun(ctx, q, s, specs, plan, chaosOpts{
			Bin:            self,
			ConfigPath:     *cfgPath,
			ManifestPath:   *manifestPath,
			DBURL:          *dbURL,
			ComposeService: *compose,
			Lease:          lease,
			Deadline:       time.Duration(*deadlineSec) * time.Second,
			SelectionPath:  selectionPath,
			BaselinePath:   basePath,
		})
		if err != nil {
			return fmt.Errorf("seed %d: %w", seed, err)
		}
		rep.Runs = append(rep.Runs, *rr)
		if rr.Passed {
			rep.Passed++
		} else {
			rep.Failed++
		}

		printRunVerdict(rr)
		if !rr.Passed {
			for _, id := range sortedWorkerIDs(rr.Result.Logs) {
				fmt.Printf("  --- %s said ---\n", id)
				for _, line := range strings.Split(strings.TrimRight(rr.Result.Logs[id], "\n"), "\n") {
					if line != "" {
						fmt.Printf("  %s\n", line)
					}
				}
			}
		}
		if !rr.Passed && !*keepGoing {
			rep.Wall = time.Since(batchStart)
			if werr := writeReport(outPath, rep); werr != nil {
				fmt.Fprintf(os.Stderr, "warning: could not write the report: %v\n", werr)
			}
			if rr.Result.TimedOut {
				return fmt.Errorf("seed %d reached the %s harness deadline with the verdicts above; "+
					"that is not a result. Rerun with a larger -deadline",
					rr.Seed, rr.Result.Wall.Round(time.Second))
			}
			return fmt.Errorf("seed %d broke %v; stopping. Rerun just this one with -runs 1 -seed %d, "+
				"or pass -keep-going to finish the batch", rr.Seed, rr.Checks.Failed(), rr.Seed)
		}
	}
	rep.Wall = time.Since(batchStart)

	if err := writeReport(outPath, rep); err != nil {
		return err
	}
	printBatchSummary(rep, lease)
	if rep.Failed > 0 {
		return fmt.Errorf("%d of %d chaos runs broke an invariant", rep.Failed, len(rep.Runs))
	}
	return nil
}

type chaosOpts struct {
	Bin            string
	Deadline       time.Duration
	ConfigPath     string
	ManifestPath   string
	DBURL          string
	ComposeService string
	Lease          time.Duration
	SelectionPath  string
	BaselinePath   string
}

// oneChaosRun resets the queue, runs the plan, and checks the invariants.
func oneChaosRun(ctx context.Context, q *queue.Queue, s *setup, specs []queue.Spec, plan chaos.Plan, o chaosOpts) (*runReport, error) {
	if err := q.Reset(ctx); err != nil {
		return nil, err
	}
	if err := q.EnsureRun(ctx, s.RunID, s.Manifest.Source.Path, s.Cfg.EncodeKey()); err != nil {
		return nil, err
	}
	if _, err := q.Enqueue(ctx, s.RunID, specs); err != nil {
		return nil, err
	}
	// The selection is the artifact invariant 4 compares. Removing it first
	// means a stale file from the previous run cannot pass the check for a
	// run that never got far enough to write one.
	if err := os.Remove(o.SelectionPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("clear the previous selection: %w", err)
	}

	d := &chaos.Driver{
		Bin:            o.Bin,
		ConfigPath:     o.ConfigPath,
		ManifestPath:   o.ManifestPath,
		DBURL:          o.DBURL,
		RunID:          s.RunID,
		Workers:        plan.Workers,
		Lease:          o.Lease,
		Force:          true,
		Deadline:       o.Deadline,
		ComposeService: o.ComposeService,
		Q:              q,
		Log:            os.Stdout,
	}
	res, err := d.Run(ctx, plan)
	if err != nil {
		return nil, err
	}

	artCheck, artRep := chaos.CheckArtifacts(s.Cfg.Paths.Artifacts)
	checks := chaos.Checks{
		Terminal:   chaos.CheckTerminal(ctx, q, s.RunID),
		OneResult:  chaos.CheckOneResult(ctx, q, s.RunID),
		Artifacts:  artCheck,
		Selections: chaos.CheckSelections(o.SelectionPath, o.BaselinePath),
	}
	return &runReport{
		Seed: plan.Seed, Plan: plan, Result: res,
		Checks: checks, Artifact: artRep, Passed: checks.OK(),
	}, nil
}

func printRunVerdict(rr *runReport) {
	// A timed-out run's invariant verdicts are not a statement about the
	// system: the harness stopped the workers, so jobs were left unfinished
	// by construction. Saying so before the verdicts keeps them from being
	// read as a failure the queue caused.
	//
	// A genuine hang reaches the deadline too, so the timeout is not excused.
	// What separates the two is whether jobs were still finishing, which the
	// progress samples answer.
	if rr.Result.TimedOut {
		fmt.Printf("  TIMED OUT after %.1fs: the harness stopped the workers, "+
			"so the verdicts below are not a result\n", rr.Result.Wall.Seconds())
		if advanced, ok := rr.Result.Advanced(60 * time.Second); ok {
			if advanced > 0 {
				fmt.Printf("  the run was still finishing jobs when it was stopped "+
					"(%d in its last 60s), so the workload outran the deadline rather than stalling;\n"+
					"  rerun with a larger -deadline\n", advanced)
			} else {
				fmt.Printf("  NO jobs finished in the run's last 60s, so this is a stall " +
					"rather than a workload that outran the deadline\n")
			}
		}
	}
	for _, c := range rr.Checks.All() {
		mark := "ok  "
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Printf("  %s    %-28s %s\n", mark, c.Name, c.Detail)
		for _, o := range c.Offends {
			fmt.Printf("          %s\n", o)
		}
	}
	rec := rr.Result.Recoveries()
	line := fmt.Sprintf("  wall %.1fs", rr.Result.Wall.Seconds())
	if len(rec) > 0 {
		line += fmt.Sprintf(", recovery %s", joinSeconds(rec))
	}
	if n := rr.Result.Trail["failed"]; n > 0 {
		line += fmt.Sprintf(", %d attempts lost", n)
	}
	if rr.Result.StaleRefused > 0 {
		line += fmt.Sprintf(", %d stale commits refused", rr.Result.StaleRefused)
	}
	if rr.Result.OutagesRidden > 0 {
		line += fmt.Sprintf(", %d queue outages ridden out", rr.Result.OutagesRidden)
	}
	if rr.Artifact.LeakedTmp > 0 {
		line += fmt.Sprintf(", %d temp files left behind", rr.Artifact.LeakedTmp)
	}
	fmt.Println(line)
	fmt.Println()
}

func printBatchSummary(rep batchReport, lease time.Duration) {
	var all []time.Duration
	var samples []chaos.RecoverySample
	fired, landed := 0, 0
	for _, r := range rep.Runs {
		all = append(all, r.Result.Recoveries()...)
		samples = append(samples, r.Result.RecoverySamples()...)
		for _, f := range r.Result.Faults {
			if f.Fired {
				fired++
				if f.Fault.Kind == chaos.FaultKill && f.HeldAtFault > 0 {
					landed++
				}
			}
		}
	}

	fmt.Println("---------------------------------------------------------------")
	timedOut := 0
	for _, r := range rep.Runs {
		if r.Result.TimedOut {
			timedOut++
		}
	}
	fmt.Printf("runs      : %d passed, %d failed\n", rep.Passed, rep.Failed)
	if timedOut > 0 {
		fmt.Printf("            %d of those reached the harness deadline, so their verdicts\n", timedOut)
		fmt.Printf("            are not results; raise -deadline and rerun them\n")
	}
	fmt.Printf("faults    : %d fired, %d kills caught a worker mid-job\n", fired, landed)
	fmt.Printf("batch wall: %.1f s\n", rep.Wall.Seconds())
	if len(all) == 0 {
		fmt.Println("recovery  : no kill caught a lease, so there is nothing to report")
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	fmt.Printf("recovery  : n=%d  min %.2fs  p50 %.2fs  p90 %.2fs  max %.2fs\n",
		len(all), all[0].Seconds(), pct(all, 0.50).Seconds(), pct(all, 0.90).Seconds(), all[len(all)-1].Seconds())

	// Each sample is checked against its own bound rather than a single
	// batch-wide window. A killed worker is noticed when its lease expires,
	// so recovery is whatever was left of that lease plus up to one reap
	// interval -- and how much was left is recorded per kill, because a
	// worker that could not heartbeat through a database outage can be
	// holding a nearly expired lease when it dies.
	reap := lease / 4
	out := 0
	for _, s := range samples {
		if !s.InBound(reap) {
			out++
		}
	}
	fmt.Printf("            each sample is bounded by the lease it had left (%.1fs..%.1fs observed) plus one reap interval (%.2fs),\n",
		minLeaseLeft(samples).Seconds(), maxLeaseLeft(samples).Seconds(), reap.Seconds())
	stretched, overlap := 0, time.Duration(0)
	for _, s := range samples {
		if s.OutageOverlap > 0 {
			stretched++
			overlap += s.OutageOverlap
		}
	}
	fmt.Printf("            widened by any time the database was down: %d of %d samples, %.1fs in total\n",
		stretched, len(samples), overlap.Seconds())
	if out > 0 {
		fmt.Printf("            %d of %d fall outside their own bound and need explaining\n", out, len(samples))
	} else {
		fmt.Printf("            all %d fall inside their own bound\n", len(samples))
	}
	fmt.Printf("report    : %s\n", rep.Report)
}

// pct returns the p-th percentile of a sorted slice, nearest rank.
func pct(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(p * float64(len(sorted)-1))
	if i < 0 {
		i = 0
	}
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}

func joinSeconds(ds []time.Duration) string {
	out := ""
	for i, d := range ds {
		if i > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%.2fs", d.Seconds())
	}
	return out
}

func writeReport(path string, rep batchReport) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), ".tmp-"+filepath.Base(path))
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cmdChaosBaseline produces the clean run that invariant 4 compares against.
//
// It is a normal forced distributed run with no faults, whose selection.json
// is copied aside. Keeping it a separate command rather than the batch's
// first run is deliberate: the baseline must be the output of a run that
// nothing interfered with, and that is easier to believe when it is produced
// by the ordinary code path.
func cmdChaosBaseline(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("chaos-baseline", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	dbURL := fs.String("db", "", "Postgres URL (default workers.database_url)")
	workers := fs.Int("workers", 4, "worker processes")
	leaseSec := fs.Int("lease", 15, "lease seconds")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	s, err := loadSetup(ctx, *cfgPath, *manifestPath)
	if err != nil {
		return err
	}
	args := []string{"-config", *cfgPath, "-fresh", "-force", "-quiet",
		"-workers", fmt.Sprint(*workers), "-lease", fmt.Sprint(*leaseSec)}
	if *manifestPath != "" {
		args = append(args, "-manifest", *manifestPath)
	}
	if *dbURL != "" {
		args = append(args, "-db", *dbURL)
	}
	fmt.Println("clean baseline run, no faults injected")
	if err := cmdRun(ctx, args); err != nil {
		return fmt.Errorf("the clean baseline run must succeed before any chaos run: %w", err)
	}

	src := filepath.Join(s.Cfg.Paths.Artifacts, "selection.json")
	dstDir := filepath.Join(s.Cfg.Paths.Artifacts, "baseline")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(dstDir, "selection.json")
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		return err
	}
	fmt.Printf("\nbaseline  : %s (%d bytes)\n", dst, len(raw))
	return nil
}

// sortedWorkerIDs orders worker log keys so a failure report reads w1..wN
// rather than in map order.
func sortedWorkerIDs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := strconv.Atoi(strings.TrimPrefix(out[i], "w"))
		b, _ := strconv.Atoi(strings.TrimPrefix(out[j], "w"))
		if a != b {
			return a < b
		}
		return out[i] < out[j]
	})
	return out
}

func minLeaseLeft(s []chaos.RecoverySample) time.Duration {
	if len(s) == 0 {
		return 0
	}
	m := s[0].LeaseLeft
	for _, x := range s[1:] {
		if x.LeaseLeft < m {
			m = x.LeaseLeft
		}
	}
	return m
}

func maxLeaseLeft(s []chaos.RecoverySample) time.Duration {
	if len(s) == 0 {
		return 0
	}
	m := s[0].LeaseLeft
	for _, x := range s[1:] {
		if x.LeaseLeft > m {
			m = x.LeaseLeft
		}
	}
	return m
}
