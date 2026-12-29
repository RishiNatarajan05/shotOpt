// The chaos driver: starting a pool of workers, firing a fault plan at them,
// and reporting what happened. The invariant verdicts are the caller's job,
// which is what keeps this file free of any opinion about what counts as a
// pass.

package chaos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// Driver runs one chaos run: it starts workers, injects a seeded fault
// schedule, times recovery, and leaves the invariant checks to the caller.
type Driver struct {
	// Bin is the shotopt binary the workers are started from.
	Bin string
	// ConfigPath and ManifestPath are passed through to each worker, so a
	// chaos run uses exactly the config a normal run would.
	ConfigPath   string
	ManifestPath string
	DBURL        string

	RunID   string
	Workers int
	Lease   time.Duration

	// Force makes workers redo cached work. Without it a chaos run finishes
	// before most faults fire, and a kill that lands between jobs tests
	// nothing. Every chaos run sets this.
	Force bool

	// ComposeService is the docker compose service to restart for a dbrestart
	// fault. Empty disables those faults with an error rather than silently
	// skipping them.
	ComposeService string

	Q   *queue.Queue
	Log io.Writer

	// PollInterval is how often recovery is sampled. Defaults to 100ms.
	PollInterval time.Duration
	// RecoveryTimeout bounds how long a kill's recovery is waited for before
	// it is recorded as unrecovered. Defaults to 10 leases.
	RecoveryTimeout time.Duration
	// Deadline bounds the whole run. Defaults to 30 minutes.
	//
	// A run that reaches it is reported as timed out and its invariant
	// verdicts are not a statement about the system: the harness stopped the
	// workers, so of course jobs were left unfinished. The default suits the
	// small chaos config; the full grid needs more, and the first full-grid
	// attempt died at exactly 1800.0 s with 1163 of 1374 jobs done because
	// this was not configurable from the command line.
	Deadline time.Duration

	// startedAt anchors the elapsed times in the log, so a logged time is
	// when something happened rather than when it was scheduled to.
	startedAt time.Time

	// ProgressEvery is how often the done-count is sampled. Defaults to 5s.
	//
	// The samples exist to tell a slow run from a stuck one. Both hit the
	// deadline, and without evidence of progress there is no way to say which
	// happened -- which would make every timeout ambiguous, including a real
	// hang.
	ProgressEvery time.Duration

	// logMu serialises the fault log, which several fault goroutines write to.
	logMu sync.Mutex

	// outageMu guards outages, the windows during which Postgres was down.
	//
	// Recovery from a killed worker needs these. A dead worker's lease is
	// returned by the reaper, and the reaper is a query: while the database
	// is down, nothing can be reaped however long ago the lease expired. One
	// early run showed this plainly -- w1 was killed with 11.8 s of lease
	// left, its lease expired at about 36.9 s, Postgres went down at 37.2 s
	// for 8.8 s, and the job was reclaimed only once the database was back,
	// 23.8 s after the kill. That is the system behaving correctly, and it
	// is only explicable if the outage windows are recorded.
	outageMu sync.Mutex
	outages  []outageWindow
}

// elapsed is how long into the run a moment was, for the log.
func (d *Driver) elapsed(at time.Time) float64 {
	if d.startedAt.IsZero() {
		return 0
	}
	return at.Sub(d.startedAt).Seconds()
}

// FaultOutcome is what happened when one scheduled fault fired.
type FaultOutcome struct {
	Fault Fault `json:"fault"`
	// Fired is false when the run finished before the fault was due. A plan
	// that mostly does not fire is a plan whose window is too wide for the
	// workload, and the report says so rather than claiming 20 clean runs.
	Fired bool `json:"fired"`
	// FiredAt is when the fault actually fired, measured from the start of
	// the run. It can differ from Fault.At: faults are scheduled
	// independently but the machine is not instantaneous. The plan's time is
	// what was asked for; this is what happened.
	FiredAt time.Duration `json:"fired_at_ns"`
	// HeldAtFault is how many jobs the victim had leased when it was hit.
	// A kill that caught the victim idle recovers instantly and says nothing
	// about recovery, so this is reported alongside the time.
	HeldAtFault int `json:"held_at_fault"`
	// LeaseLeftAtFault is how long the victim's soonest-expiring lease still
	// had to run when it was hit, which is what bounds the recovery below.
	// It is normally close to a full lease, but after a database outage a
	// worker may not have been able to heartbeat and the lease can be nearly
	// expired, or already expired, at the moment of the kill. Recording it
	// turns a suspiciously fast recovery into an explained one.
	LeaseLeftAtFault time.Duration `json:"lease_left_at_fault_ns"`
	// Recovery is how long until every lease the victim held had moved on.
	// Only meaningful for kill faults that caught at least one lease.
	Recovery time.Duration `json:"recovery_ns"`
	// OutageOverlap is how much of the recovery window was spent with
	// Postgres unreachable. The reaper is a query, so nothing can be
	// reclaimed during an outage and that time is not the queue being slow.
	OutageOverlap time.Duration `json:"outage_overlap_ns,omitempty"`
	// Recovered is false if the timeout was hit first.
	Recovered bool `json:"recovered"`
	// SampleErr records that the victim's leases could not be read before it
	// was hit, which happens when the fault lands inside a database outage.
	// The fault still fires; only the measurement is lost.
	SampleErr string `json:"sample_error,omitempty"`
	Err       error  `json:"-"`
	ErrText   string `json:"error,omitempty"`
}

// Result is one chaos run's raw observations. The invariant verdicts are
// added by the caller, which is what keeps the driver free of any opinion
// about what counts as a pass.
type Result struct {
	Seed     int64             `json:"seed"`
	RunID    string            `json:"run_id"`
	Workers  int               `json:"workers"`
	Lease    time.Duration     `json:"lease_ns"`
	Wall     time.Duration     `json:"wall_ns"`
	Faults   []FaultOutcome    `json:"faults"`
	Exits    map[string]string `json:"worker_exits"`
	Trail    map[string]int    `json:"commit_trail"`
	Counts   map[string]int    `json:"final_states"`
	TimedOut bool              `json:"timed_out"`

	// Progress is the done-count sampled over the run. On a run that reached
	// the deadline it is the only thing that distinguishes a workload that
	// was merely too big from a system that stopped making progress.
	Progress []ProgressSample `json:"progress,omitempty"`

	// OutagesRidden counts how many times a worker found the queue
	// unreachable and waited it out instead of exiting. Before the Phase 5
	// fix this was structurally zero, because a worker exited on the first
	// failed call. See DESIGN.md D52.
	OutagesRidden int `json:"outages_ridden_out"`

	// StaleRefused counts how many times a worker discovered it had lost a
	// lease and threw its finished work away rather than committing it. That
	// is the fence doing its job, and it is what a pause fault is for: with
	// no refusals, invariant 2 passed because nothing ever tried to commit
	// twice, not because the guard held.
	StaleRefused int `json:"stale_commits_refused"`

	// Logs is each worker's own output, kept so a failed run can be explained
	// without rerunning it.
	Logs map[string]string `json:"worker_logs,omitempty"`
}

// ProgressSample is how many jobs were terminal at a moment in the run.
type ProgressSample struct {
	At   time.Duration `json:"at_ns"`
	Done int           `json:"done"`
}

// Advanced reports how many jobs finished in the last window of the run.
//
// This is what separates a run that was merely too big for its deadline from
// one that stopped making progress. Both reach the deadline and both leave
// jobs unfinished, so without it every timeout is ambiguous -- including a
// real hang, which is the thing this whole phase exists to catch.
//
// Returns false when there are too few samples to say anything, rather than
// zero, because "no evidence" and "no progress" are different answers.
func (r Result) Advanced(window time.Duration) (int, bool) {
	if len(r.Progress) < 2 {
		return 0, false
	}
	last := r.Progress[len(r.Progress)-1]
	for i := len(r.Progress) - 1; i >= 0; i-- {
		if last.At-r.Progress[i].At >= window {
			return last.Done - r.Progress[i].Done, true
		}
	}
	return last.Done - r.Progress[0].Done, true
}

type workerProc struct {
	id  string
	cmd *exec.Cmd
	// out collects the worker's own log. It is kept rather than discarded
	// because it is where a worker says it rode out a queue outage, and that
	// is the single most interesting thing a chaos run can report.
	out *lockedBuffer
	// done is closed once the process has been waited for; exitErr is then
	// safe to read, the close being the happens-before edge.
	done    chan struct{}
	exitErr error
	// killed records that the driver killed it deliberately, so a non-zero
	// exit is expected rather than reported as a crash.
	killed bool
	paused bool
	mu     sync.Mutex
}

// logf writes one line of the fault log.
//
// Guarded, because faults fire on independent goroutines and all of them log.
// Writing to a shared io.Writer from several goroutines is a data race for any
// writer that is not itself synchronised, and the caller chooses the writer.
func (d *Driver) logf(format string, a ...any) {
	if d.Log == nil {
		return
	}
	d.logMu.Lock()
	defer d.logMu.Unlock()
	fmt.Fprintf(d.Log, format, a...)
}

func (d *Driver) defaults() {
	if d.PollInterval <= 0 {
		d.PollInterval = 100 * time.Millisecond
	}
	if d.RecoveryTimeout <= 0 {
		d.RecoveryTimeout = 10 * d.Lease
	}
	if d.Deadline <= 0 {
		d.Deadline = 30 * time.Minute
	}
	if d.ProgressEvery <= 0 {
		d.ProgressEvery = 5 * time.Second
	}
}

// Run executes one chaos run and returns what it observed.
//
// It returns an error only when the harness itself failed -- a worker that
// would not start, a database that never came back. A run whose invariants
// broke is a successful Run with a Result the caller judges.
func (d *Driver) Run(ctx context.Context, plan Plan) (*Result, error) {
	d.defaults()
	if plan.Workers != d.Workers {
		return nil, fmt.Errorf("plan is for %d workers, driver has %d", plan.Workers, d.Workers)
	}
	for _, f := range plan.Faults {
		if f.Kind == FaultDBRestart && d.ComposeService == "" {
			return nil, errors.New("plan restarts postgres but no compose service is configured")
		}
	}

	ctx, cancel := context.WithTimeout(ctx, d.Deadline)
	defer cancel()

	procs, err := d.startWorkers(ctx)
	if err != nil {
		return nil, err
	}

	res := &Result{
		Seed:    plan.Seed,
		RunID:   d.RunID,
		Workers: d.Workers,
		Lease:   d.Lease,
		Exits:   map[string]string{},
	}

	started := time.Now()
	d.startedAt = started
	allDone := make(chan struct{})
	go func() {
		for _, p := range procs {
			<-p.done
		}
		close(allDone)
	}()

	progressDone := make(chan struct{})
	go d.sampleProgress(ctx, started, allDone, progressDone, res)

	res.Faults = d.injectFaults(ctx, plan, procs, started, allDone)

	// Workers exit on their own once nothing is claimable. Wait for them, but
	// not past the deadline: a run that hangs is a result, not a crash.
	select {
	case <-allDone:
	case <-ctx.Done():
		res.TimedOut = true
		d.logf("  ! deadline reached with workers still running; stopping them\n")
		d.stopAll(procs)
		<-allDone
	}
	<-progressDone
	res.Wall = time.Since(started)

	res.Logs = map[string]string{}
	for _, p := range procs {
		res.Exits[p.id] = exitText(p)
		log := p.out.String()
		res.Logs[p.id] = log
		res.OutagesRidden += strings.Count(log, "queue reachable again after")
		res.StaleRefused += strings.Count(log, "lease lost, result discarded")
	}

	// The invariant queries run against a database that may have just been
	// restarted, so they get their own short-lived context.
	qctx, qcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer qcancel()
	if trail, err := d.Q.CommitTrail(qctx, d.RunID); err == nil {
		res.Trail = trail
	}
	if counts, err := d.Q.CountsByState(qctx, d.RunID); err == nil {
		res.Counts = counts
	}
	return res, nil
}

// sampleProgress records how many jobs are terminal, periodically.
//
// It writes into res.Progress and finishes before Run reads it, the handshake
// being the progressDone channel; no lock is needed because the two never run
// at once.
func (d *Driver) sampleProgress(ctx context.Context, started time.Time, allDone <-chan struct{}, finished chan<- struct{}, res *Result) {
	defer close(finished)
	t := time.NewTicker(d.ProgressEvery)
	defer t.Stop()
	for {
		select {
		case <-allDone:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			counts, err := d.Q.CountsByState(ctx, d.RunID)
			if err != nil {
				// An outage is expected; a gap in the samples is honest.
				continue
			}
			res.Progress = append(res.Progress, ProgressSample{
				At:   time.Since(started),
				Done: counts[queue.StateDone] + counts[queue.StateDead],
			})
		}
	}
}

// startWorkers launches the worker processes.
//
// Each goes into its own process group. A SIGKILL then reaches the worker and
// the ffmpeg it is running, which is the fault being modelled: a machine or a
// container going away, not a parent dying while its child keeps burning a
// core. Orphaning the ffmpeg would also skew the wall time of every later
// chaos run in the batch, so the choice is about measurement as much as
// fidelity.
func (d *Driver) startWorkers(ctx context.Context) ([]*workerProc, error) {
	procs := make([]*workerProc, 0, d.Workers)
	for i := 1; i <= d.Workers; i++ {
		id := fmt.Sprintf("w%d", i)
		// Deliberately not -quiet: the worker log is captured, not printed,
		// and it carries the evidence that an outage was ridden out.
		args := []string{"worker",
			"-config", d.ConfigPath,
			"-id", id,
			"-lease", fmt.Sprint(int(d.Lease.Seconds())),
		}
		if d.ManifestPath != "" {
			args = append(args, "-manifest", d.ManifestPath)
		}
		if d.DBURL != "" {
			args = append(args, "-db", d.DBURL)
		}
		if d.Force {
			args = append(args, "-force")
		}
		buf := &lockedBuffer{}
		cmd := exec.Command(d.Bin, args...)
		cmd.Stdout = buf
		cmd.Stderr = buf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			for _, p := range procs {
				_ = killGroup(p.cmd)
			}
			return nil, fmt.Errorf("start worker %s: %w", id, err)
		}
		p := &workerProc{id: id, cmd: cmd, out: buf, done: make(chan struct{})}
		go func(p *workerProc) {
			p.exitErr = p.cmd.Wait()
			close(p.done)
		}(p)
		procs = append(procs, p)
	}
	d.logf("  started %d workers, lease %s\n", d.Workers, d.Lease)
	return procs, nil
}

func (d *Driver) stopAll(procs []*workerProc) {
	for _, p := range procs {
		p.mu.Lock()
		paused := p.paused
		p.mu.Unlock()
		if paused {
			_ = signalGroup(p.cmd, syscall.SIGCONT)
		}
		_ = killGroup(p.cmd)
	}
}

func exitText(p *workerProc) string {
	select {
	case <-p.done:
	default:
		return "still running"
	}
	p.mu.Lock()
	killed := p.killed
	p.mu.Unlock()
	if killed {
		return "killed by the chaos plan"
	}
	if p.exitErr == nil {
		return "exited 0"
	}
	return p.exitErr.Error()
}

// lockedBuffer is a bytes.Buffer that several goroutines may write to.
//
// exec.Cmd writes the child's stdout and stderr from two goroutines when both
// are set to the same writer, so an unguarded buffer here is a data race that
// the race detector would find and a chaos run would deserve.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
