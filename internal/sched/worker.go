package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/ffx"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/opt"
	"github.com/RishiNatarajan05/shotopt/internal/pack"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// Worker claims jobs and runs them until the run finishes or it is stopped.
type Worker struct {
	ID    string
	RunID string

	Q     *queue.Queue
	Cfg   config.Config
	FFX   ffx.Runner
	Plan  *grid.Plan
	Index *Index
	Store *grid.Store

	// Lease is how long a claim is good for, and Heartbeat how often it is
	// renewed. Heartbeat must be comfortably shorter than Lease or a worker
	// that is merely busy will be reaped as dead.
	Lease     time.Duration
	Heartbeat time.Duration

	// Poll is how long to wait before asking again when the queue had nothing.
	Poll time.Duration

	// Kinds restricts what this worker will take. Empty means anything.
	Kinds []string

	// Force redoes work that is already cached. Scaling measurements use it:
	// a cached run measures the cache, not the workers.
	Force bool

	// NoReap disables this worker's lease reaper.
	//
	// Every worker reaps by default, and that default was arrived at the hard
	// way. An earlier version ran the reaper in one designated worker, inside
	// the claim loop. Killing that worker left nobody to return expired
	// leases, and a run with 4 jobs outstanding hung indefinitely: the two
	// SIGKILLed workers' rows stayed 'running' with leases ten minutes past
	// expiry. Reaping is an UPDATE that touches only genuinely expired rows,
	// so every worker doing it is cheap and has no single point of failure.
	NoReap bool

	// ReapEvery is how often the reaper runs. It must be well under the lease
	// or a dead worker's job sits idle for most of the interval.
	ReapEvery time.Duration

	// QueueGrace is how long a worker keeps retrying an unreachable queue
	// before it gives up and exits.
	//
	// Phase 5 added this. Before it, any error from a queue call was fatal,
	// so an eight-second Postgres outage made all four workers exit at their
	// next claim and left 134 jobs 'ready' with nobody to take them. Every
	// invariant about the queue is worthless if the thing that reads it dies
	// whenever the database blinks. The grace is bounded rather than infinite
	// so that a database that is genuinely gone still ends the run instead of
	// leaving workers spinning forever.
	QueueGrace time.Duration

	Log io.Writer
	Rnd *rand.Rand

	// IndexPath is where the optimize stage reads the grid index from and the
	// grid stage writes it to.
	IndexPath string
}

// Stats counts what one worker did. Everything here is counted, not sampled.
type Stats struct {
	Claimed   int
	Completed int
	Failed    int
	Stale     int
	Idle      int

	// QueueOutages counts how many times this worker found the queue
	// unreachable and waited it out, and QueueWaitSeconds how long it spent
	// waiting. Both are reported so a run that rode out an outage says so
	// rather than looking indistinguishable from one that never saw it.
	QueueOutages     int
	QueueWaitSeconds float64

	ByKind  map[string]int
	Seconds map[string]float64
}

func (w *Worker) logf(format string, a ...any) {
	if w.Log == nil {
		return
	}
	fmt.Fprintf(w.Log, format+"\n", a...)
}

func (w *Worker) rnd() *rand.Rand {
	if w.Rnd == nil {
		w.Rnd = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return w.Rnd
}

// Run is the worker loop.
//
// It exits when the context is cancelled, or when the run has no work left
// that this worker could ever take. It does not exit merely because the queue
// was empty this instant: another worker may be about to make a job ready.
func (w *Worker) Run(ctx context.Context) (Stats, error) {
	st := Stats{ByKind: map[string]int{}, Seconds: map[string]float64{}}
	if w.Lease <= 0 {
		return st, fmt.Errorf("lease must be positive")
	}
	if w.Heartbeat <= 0 {
		w.Heartbeat = w.Lease / 3
	}
	if w.Heartbeat >= w.Lease {
		return st, fmt.Errorf(
			"heartbeat %s is not shorter than lease %s; a busy worker would be reaped while still working",
			w.Heartbeat, w.Lease)
	}
	if w.Poll <= 0 {
		w.Poll = 250 * time.Millisecond
	}
	if w.ReapEvery <= 0 {
		w.ReapEvery = w.Lease / 4
	}
	if w.QueueGrace <= 0 {
		w.QueueGrace = 2 * time.Minute
	}

	// The reaper runs on its own ticker, not in the claim loop.
	//
	// In the claim loop it only ran between jobs, so a worker busy on a long
	// encode reaped nothing for the length of that encode -- which is exactly
	// when another worker is most likely to have died. A separate goroutine
	// keeps recovery time bounded by the lease rather than by whatever job
	// this worker happens to be running.
	if !w.NoReap {
		stop := make(chan struct{})
		defer close(stop)
		go w.reapLoop(ctx, stop)
	}

	for {
		if err := ctx.Err(); err != nil {
			return st, nil
		}
		var lease *queue.Lease
		var ok bool
		err := w.retrying(ctx, "claim", &st, func(ctx context.Context) error {
			var err error
			lease, ok, err = w.Q.Claim(ctx, w.RunID, w.ID, w.Kinds, w.Lease)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return st, nil
			}
			return st, fmt.Errorf("claim: %w", err)
		}
		if !ok {
			st.Idle++
			var done bool
			err := w.retrying(ctx, "count states", &st, func(ctx context.Context) error {
				var err error
				done, err = w.runFinished(ctx)
				return err
			})
			if err != nil {
				if ctx.Err() != nil {
					return st, nil
				}
				return st, err
			}
			if done {
				return st, nil
			}
			select {
			case <-ctx.Done():
				return st, nil
			case <-time.After(w.Poll):
			}
			continue
		}

		st.Claimed++
		start := time.Now()
		err = w.execute(ctx, lease, &st)
		elapsed := time.Since(start).Seconds()
		st.ByKind[lease.Kind]++
		st.Seconds[lease.Kind] += elapsed

		switch {
		case err == nil:
			st.Completed++
		case errors.Is(err, queue.ErrStaleFence):
			// Not an error in the system: this worker lost the job while
			// working on it, and the fence stopped it writing a second result.
			st.Stale++
			w.logf("[%s] %s %s: lease lost, result discarded (%.1fs wasted)",
				w.ID, lease.Kind, short(lease.Key), elapsed)
		default:
			st.Failed++
			w.logf("[%s] %s %s FAILED after %.1fs: %v", w.ID, lease.Kind, short(lease.Key), elapsed, err)
		}
	}
}

// retrying runs a queue call, waiting out an unreachable queue.
//
// It retries only while queue.IsUnavailable says the database could not be
// reached. An error the database itself returned -- a constraint violation, a
// stale fence -- comes straight back, because retrying an answer would loop on
// a bug rather than ride out an outage.
//
// The grace window is measured from the first failure and reset by any
// success, so a worker tolerates any number of brief outages but still exits
// if the database is gone for good. Backoff is the queue's own capped
// exponential with jitter, which matters because an outage fails every worker
// at the same instant and un-jittered retries would all return together.
func (w *Worker) retrying(ctx context.Context, what string, st *Stats, fn func(context.Context) error) error {
	var firstFailure time.Time
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil {
			if !firstFailure.IsZero() {
				w.logf("[%s] %s: queue reachable again after %.1fs", w.ID, what, time.Since(firstFailure).Seconds())
				st.QueueOutages++
				st.QueueWaitSeconds += time.Since(firstFailure).Seconds()
			}
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if !queue.IsUnavailable(err) {
			return err
		}
		if firstFailure.IsZero() {
			firstFailure = time.Now()
			w.logf("[%s] %s: queue unreachable, retrying for up to %s: %v", w.ID, what, w.QueueGrace, err)
		}
		if time.Since(firstFailure) > w.QueueGrace {
			return fmt.Errorf("%s: queue unreachable for %s: %w", what, w.QueueGrace, err)
		}
		wait := queue.Backoff(attempt, 100*time.Millisecond, 2*time.Second, w.rnd())
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// reapLoop returns expired leases to the queue until the worker stops.
func (w *Worker) reapLoop(ctx context.Context, stop <-chan struct{}) {
	t := time.NewTicker(w.ReapEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
			requeued, dead, err := w.Q.Reap(ctx)
			if err != nil {
				// An unreachable queue is logged by whichever call noticed
				// first; the reaper ticking against a closed socket every
				// few seconds would bury that in noise.
				if ctx.Err() == nil && !queue.IsUnavailable(err) {
					w.logf("[%s] reaper: %v", w.ID, err)
				}
				continue
			}
			if requeued > 0 || dead > 0 {
				w.logf("[%s] reaped %d expired leases, %d dead", w.ID, requeued, dead)
			}
		}
	}
}

// runFinished reports whether every job in the run has reached a terminal
// state. A worker that finds nothing to claim asks this before exiting, so it
// does not quit while another worker is still producing its dependencies.
func (w *Worker) runFinished(ctx context.Context) (bool, error) {
	counts, err := w.Q.CountsByState(ctx, w.RunID)
	if err != nil {
		return false, err
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total == 0 {
		return false, nil
	}
	return counts[queue.StatePending]+counts[queue.StateReady]+counts[queue.StateRunning] == 0, nil
}

// execute runs one job under a heartbeat, and commits or fails it.
//
// The heartbeat cancels the work's context if the lease is lost. That is the
// point: a worker that has been declared dead should stop burning CPU on a
// result it will not be allowed to commit.
func (w *Worker) execute(ctx context.Context, l *queue.Lease, stats *Stats) error {
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	hbDone := make(chan struct{})
	var hbErr error
	go func() {
		defer close(hbDone)
		t := time.NewTicker(w.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-t.C:
				err := w.Q.Heartbeat(workCtx, l, w.Lease)
				if err == nil {
					continue
				}
				// An unreachable queue is not a lost lease. The lease in the
				// table is still valid until it expires, and the reaper
				// cannot take it while it cannot reach the table either, so
				// the right move is to keep working and try again. Giving up
				// here used to throw away every in-flight encode whenever
				// Postgres restarted.
				if queue.IsUnavailable(err) && workCtx.Err() == nil && time.Now().Before(l.Expires) {
					w.logf("[%s] heartbeat unreachable, %.1fs of lease left: %v",
						w.ID, time.Until(l.Expires).Seconds(), err)
					continue
				}
				if workCtx.Err() == nil {
					hbErr = err
					cancel()
				}
				return
			}
		}
	}()

	result, err := w.handle(workCtx, l)
	cancel()
	<-hbDone

	// A lost lease takes priority over whatever the handler reported, because
	// the handler very likely failed only because its context was cancelled.
	if hbErr != nil {
		return fmt.Errorf("%w: %v", queue.ErrStaleFence, hbErr)
	}
	if err != nil {
		// Do not retry work the operator cancelled: leave the lease to expire
		// so the job is reaped rather than burning an attempt on a shutdown.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		backoff := queue.Backoff(l.Attempt, time.Second, 30*time.Second, w.rnd())
		var dead bool
		ferr := w.retrying(ctx, "fail", stats, func(ctx context.Context) error {
			var e error
			dead, e = w.Q.Fail(ctx, l, err, backoff)
			return e
		})
		if ferr != nil {
			return ferr
		}
		if dead {
			w.logf("[%s] %s %s is dead after %d attempts", w.ID, l.Kind, short(l.Key), l.Attempt)
		}
		return err
	}
	// Committing is worth retrying hard: the work is done and paid for, and
	// an outage here would otherwise discard a finished encode and make
	// another worker redo it.
	return w.retrying(ctx, "commit", stats, func(ctx context.Context) error {
		return w.Q.Complete(ctx, l, result)
	})
}

func short(key string) string {
	if len(key) > 12 {
		return key[:12]
	}
	return key
}

// EncodeResult is what an encode job commits. The score job downstream reads
// the wall time from here rather than re-measuring it, so a distributed run's
// encode-time total means what a local run's does.
type EncodeResult struct {
	Bytes       int64   `json:"bytes"`
	Frames      int     `json:"frames"`
	WallSeconds float64 `json:"wall_seconds"`
	Reused      bool    `json:"reused"`
	Path        string  `json:"path"`
}

// ScoreResult is what a score job commits.
type ScoreResult struct {
	VMAFMean    float64 `json:"vmaf_mean"`
	BitrateKbps float64 `json:"bitrate_kbps"`
	WallSeconds float64 `json:"wall_seconds"`
	ScoreKey    string  `json:"score_key"`
	Cached      bool    `json:"cached,omitempty"`
}

// handle dispatches a job to its stage.
func (w *Worker) handle(ctx context.Context, l *queue.Lease) (any, error) {
	pl, err := decodePayload(l.Payload)
	if err != nil {
		return nil, err
	}
	switch l.Kind {
	case queue.KindExtract:
		return w.doExtract(ctx, l)
	case queue.KindEncode:
		return w.doEncode(ctx, l)
	case queue.KindScore:
		return w.doScore(ctx, l)
	case queue.KindOptimize:
		return w.doOptimize(ctx, pl)
	case queue.KindPackage:
		return w.doPackage(ctx, pl)
	default:
		return nil, fmt.Errorf("unknown job kind %q", l.Kind)
	}
}

func (w *Worker) runner() *grid.Runner {
	return &grid.Runner{FFX: w.FFX, Cfg: w.Cfg, Store: w.Store, Force: w.Force}
}

func (w *Worker) doExtract(ctx context.Context, l *queue.Lease) (any, error) {
	mz, err := w.Index.Mezzanine(l.Key)
	if err != nil {
		return nil, err
	}
	reused, res, err := w.runner().ExtractOne(ctx, w.Plan, mz)
	if err != nil {
		return nil, err
	}
	if reused {
		fi, err := os.Stat(mz.Path)
		if err != nil {
			return nil, err
		}
		return EncodeResult{Bytes: fi.Size(), Frames: mz.Shot.Frames, Reused: true, Path: mz.Path}, nil
	}
	return EncodeResult{
		Bytes: res.Bytes, Frames: res.Frames, WallSeconds: res.WallSeconds, Path: mz.Path,
	}, nil
}

func (w *Worker) doEncode(ctx context.Context, l *queue.Lease) (any, error) {
	j, err := w.Index.Job(queue.KindEncode, l.Key)
	if err != nil {
		return nil, err
	}
	res, reused, err := w.runner().EncodeOne(ctx, j)
	if err != nil {
		return nil, err
	}
	return EncodeResult{
		Bytes: res.Bytes, Frames: res.Frames, WallSeconds: res.WallSeconds,
		Reused: reused, Path: j.EncodePath,
	}, nil
}

// doScore scores an encode another worker may have produced.
//
// It re-probes the encode rather than trusting the path. The path contains a
// content key, but the file was written by a different process, possibly one
// that was killed, so its geometry and frame count are checked before it is
// used as the thing a quality number will be attached to.
func (w *Worker) doScore(ctx context.Context, l *queue.Lease) (any, error) {
	j, err := w.Index.Job(queue.KindScore, l.Key)
	if err != nil {
		return nil, err
	}
	// Honour the Phase 2 cache, exactly as the single-machine runner does. A
	// score already in the store was computed from the same inputs under the
	// same tool versions, so recomputing it would produce the same number at
	// full cost. Without this a rerun would re-score the whole grid.
	if !w.Force {
		if rec, ok, err := w.Store.Get(j.ScoreKey); err != nil {
			return nil, err
		} else if ok {
			return ScoreResult{
				VMAFMean: rec.VMAFMean, BitrateKbps: rec.BitrateKbps,
				ScoreKey: rec.ScoreKey, Cached: true,
			}, nil
		}
	}
	encRes, ok, err := w.runner().ProbeEncode(ctx, j)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf(
			"encode %s is missing; its job reported success but the artifact is not on disk",
			j.EncodePath)
	}
	// Recover the encode's measured wall time from the upstream job, since
	// probing a finished file cannot tell how long it took to make.
	if res, err := w.Q.Results(ctx, w.RunID, queue.KindEncode); err == nil {
		if raw, ok := res[j.EncodeKey]; ok {
			var er EncodeResult
			if json.Unmarshal(raw, &er) == nil {
				encRes.WallSeconds = er.WallSeconds
			}
		}
	}

	rec, scoreSeconds, err := w.runner().ScoreOne(ctx, w.Plan, j, encRes)
	if err != nil {
		return nil, err
	}
	return ScoreResult{
		VMAFMean: rec.VMAFMean, BitrateKbps: rec.BitrateKbps,
		WallSeconds: scoreSeconds, ScoreKey: rec.ScoreKey,
	}, nil
}

// doOptimize rolls the finished records into the grid index, then picks one
// encode per shot. It runs the same opt.BuildSelection the CLI does.
func (w *Worker) doOptimize(ctx context.Context, pl Payload) (any, error) {
	recs, err := w.Store.All()
	if err != nil {
		return nil, err
	}
	want := len(w.Plan.Jobs)
	if len(recs) < want {
		return nil, fmt.Errorf(
			"optimize needs all %d grid records but the store has %d; "+
				"a score job committed without writing its record", want, len(recs))
	}
	grid.SortRecords(recs)

	idx := grid.BuildIndex(w.Plan, w.Cfg, recs)
	indexPath := w.IndexPath
	if indexPath == "" {
		indexPath = w.Plan.IndexPath
	}
	if err := grid.WriteIndex(indexPath, idx); err != nil {
		return nil, err
	}

	target := pl.TargetVMAF
	if target <= 0 {
		target = w.Cfg.Opt.TargetVMAF
	}
	sel, err := opt.BuildSelection(&idx, w.Cfg, indexPath, opt.TargetVMAF, target)
	if err != nil {
		return nil, err
	}
	out := filepath.Join(w.Cfg.Paths.Artifacts, "selection.json")
	if err := opt.Write(out, sel); err != nil {
		return nil, err
	}
	return map[string]any{
		"selection":    out,
		"grid_index":   indexPath,
		"mean_vmaf":    sel.Result.Solution.MeanVMAF,
		"bitrate_kbps": sel.Result.Solution.BitrateKbps,
		"records":      len(recs),
	}, nil
}

func (w *Worker) doPackage(ctx context.Context, pl Payload) (any, error) {
	selPath := filepath.Join(w.Cfg.Paths.Artifacts, "selection.json")
	sel, err := opt.Load(selPath)
	if err != nil {
		return nil, err
	}
	out := filepath.Join(w.Cfg.Paths.Artifacts, "hls")
	p := &pack.Packager{FFX: w.FFX}
	rep, err := p.Package(ctx, sel, out)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"master":   filepath.Join(out, rep.Master),
		"segments": len(rep.Segments),
		"frames":   rep.TotalFrames,
		"bytes":    rep.TotalBytes,
	}, nil
}
