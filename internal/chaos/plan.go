// Package chaos injects faults into a distributed ShotOpt run and checks that
// the queue's invariants survived them.
//
// The design goal is that a chaos run is reproducible. A seed fixes the fault
// schedule completely: which worker is hit, with what, and when. That makes a
// failure debuggable -- rerun the same seed -- and it makes "20 seeded runs
// pass" a claim that someone else can check rather than take on trust.
//
// What the faults are, and what each is meant to break:
//
//	kill     SIGKILL a worker. It cannot clean up, so its lease stays in the
//	         table until the reaper takes it. Breaks: lease recovery.
//	pause    SIGSTOP a worker for longer than its lease, then SIGCONT. It wakes
//	         up believing it still holds a job that has been reassigned.
//	         Breaks: stale commits. This is the fence's whole reason to exist.
//	dbrestart
//	         Take Postgres down and bring it back. Every in-flight query fails
//	         and every new one is refused until it returns. Breaks: the
//	         assumption that the queue is always reachable.
package chaos

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"time"
)

// Fault kinds.
const (
	FaultKill      = "kill"
	FaultPause     = "pause"
	FaultDBRestart = "dbrestart"
)

// Fault is one scheduled injection.
type Fault struct {
	// At is how long after the workers start the fault fires.
	At time.Duration `json:"at_ns"`
	// Kind is one of the Fault* constants.
	Kind string `json:"kind"`
	// Worker is the 1-based index of the victim, or 0 for a fault that does
	// not target a worker.
	Worker int `json:"worker,omitempty"`
	// Hold is how long a pause lasts, or how long Postgres stays down. Zero
	// for a dbrestart means a plain restart, which on this project's setup
	// completes in under a second and so usually misses every query.
	Hold time.Duration `json:"hold_ns,omitempty"`
}

func (f Fault) String() string {
	switch f.Kind {
	case FaultPause:
		return fmt.Sprintf("%6.1fs pause w%d for %.1fs", f.At.Seconds(), f.Worker, f.Hold.Seconds())
	case FaultDBRestart:
		if f.Hold > 0 {
			return fmt.Sprintf("%6.1fs postgres down for %.1fs", f.At.Seconds(), f.Hold.Seconds())
		}
		return fmt.Sprintf("%6.1fs restart postgres", f.At.Seconds())
	default:
		return fmt.Sprintf("%6.1fs %s w%d", f.At.Seconds(), f.Kind, f.Worker)
	}
}

// PlanOptions controls how a schedule is drawn.
type PlanOptions struct {
	// Workers is how many worker processes the run starts.
	Workers int
	// Lease is the worker lease. A pause must outlast it to be a real test,
	// so the hold is drawn relative to this.
	Lease time.Duration
	// Window is the span over which faults are scheduled. Faults are drawn
	// inside it; if the run finishes first, the remaining ones are skipped
	// and the driver reports how many landed.
	Window time.Duration
	// Kills, Pauses and DBRestarts are how many of each to schedule.
	Kills      int
	Pauses     int
	DBRestarts int
	// DBDownFor is how long Postgres stays down for a restart fault. Zero
	// means a plain restart. A outage shorter than the reap interval can
	// complete without a single query having been in flight, which makes the
	// run look robust when it was only lucky, so the batch sets this longer
	// than one reap interval.
	DBDownFor time.Duration
}

// Plan is a seeded fault schedule.
type Plan struct {
	Seed    int64         `json:"seed"`
	Workers int           `json:"workers"`
	Lease   time.Duration `json:"lease_ns"`
	Faults  []Fault       `json:"faults"`
}

// Survivors is how many workers the plan never kills.
//
// At least one must survive, or the run cannot finish and a failed invariant
// would say nothing about the queue. The driver refuses a plan that kills
// everyone, rather than reporting a hang as a bug.
func (p Plan) Survivors() int {
	killed := map[int]bool{}
	for _, f := range p.Faults {
		if f.Kind == FaultKill {
			killed[f.Worker] = true
		}
	}
	return p.Workers - len(killed)
}

func (p Plan) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d, %d workers, %s lease, %d faults\n", p.Seed, p.Workers, p.Lease, len(p.Faults))
	for _, f := range p.Faults {
		fmt.Fprintf(&b, "  %s\n", f)
	}
	return b.String()
}

// BuildPlan draws a fault schedule from a seed.
//
// The same seed and options always give the same schedule, down to the
// millisecond. Faults are sorted by time so the driver can walk them with one
// timer rather than one goroutine each.
//
// Two rules constrain the draw, and both exist because breaking them produces
// a run that proves nothing:
//
//  1. At least one worker is never killed. Otherwise nothing is left to
//     recover the work and the run hangs by construction.
//  2. A kill never fires in the first lease period. A worker killed before it
//     has claimed anything is not a test of recovery, it is a test of
//     starting with fewer workers.
func BuildPlan(seed int64, o PlanOptions) (Plan, error) {
	if o.Workers < 2 {
		return Plan{}, fmt.Errorf("chaos needs at least 2 workers so one can survive, got %d", o.Workers)
	}
	if o.Lease <= 0 {
		return Plan{}, fmt.Errorf("lease must be positive, got %s", o.Lease)
	}
	if o.Window <= 0 {
		return Plan{}, fmt.Errorf("fault window must be positive, got %s", o.Window)
	}
	if o.Kills >= o.Workers {
		return Plan{}, fmt.Errorf("plan would kill all %d workers; leave at least one alive", o.Workers)
	}
	if o.Kills < 0 || o.Pauses < 0 || o.DBRestarts < 0 {
		return Plan{}, fmt.Errorf("fault counts must not be negative")
	}

	rnd := rand.New(rand.NewSource(seed))
	p := Plan{Seed: seed, Workers: o.Workers, Lease: o.Lease}

	// Victims are drawn without replacement from a shuffled order, so the
	// same worker is never killed twice and the choice still varies with the
	// seed. Worker 1 is as eligible as any other: the Phase 4 bug was that
	// one designated worker held the reaper, and a plan that spared w1 would
	// have hidden it.
	order := rnd.Perm(o.Workers)
	for i := 0; i < o.Kills; i++ {
		p.Faults = append(p.Faults, Fault{
			At:     o.Lease + jitter(rnd, o.Window-o.Lease),
			Kind:   FaultKill,
			Worker: order[i] + 1,
		})
	}

	// A paused worker may be one that is killed later; that is a legitimate
	// sequence and worth exercising. It is drawn from the tail of the same
	// shuffle so the choice stays seeded.
	for i := 0; i < o.Pauses; i++ {
		victim := order[(o.Kills+i)%o.Workers] + 1
		p.Faults = append(p.Faults, Fault{
			// Held back past the first lease, like a kill: freezing a worker
			// that has not claimed anything yet tests nothing, because there
			// is no lease for the fence to refuse on the way out.
			At:   o.Lease + jitter(rnd, o.Window-o.Lease),
			Kind: FaultPause,
			// Long enough that the lease certainly expires while the worker
			// is frozen: one and a half leases plus up to another half.
			Hold:   o.Lease*3/2 + jitter(rnd, o.Lease/2),
			Worker: victim,
		})
	}

	// A restart is held back past the first lease for the same reason a kill
	// is: restarting a database that nothing is querying yet exercises the
	// pool's reconnect and nothing else. Measured on this project's setup a
	// restart completes in under a second, so one fired early lands while the
	// workers are still probing tool versions and never touches a query.
	for i := 0; i < o.DBRestarts; i++ {
		p.Faults = append(p.Faults, Fault{
			At:   o.Lease + jitter(rnd, o.Window-o.Lease),
			Kind: FaultDBRestart,
			Hold: o.DBDownFor,
		})
	}

	sort.SliceStable(p.Faults, func(i, j int) bool { return p.Faults[i].At < p.Faults[j].At })

	if p.Survivors() < 1 {
		return Plan{}, fmt.Errorf("plan leaves no surviving worker")
	}
	return p, nil
}

// jitter returns a duration in [0, span), to millisecond resolution.
//
// Millisecond resolution rather than nanosecond is deliberate: it keeps a
// printed schedule readable and comparable between runs, and nothing in the
// system reacts faster than that anyway.
func jitter(rnd *rand.Rand, span time.Duration) time.Duration {
	ms := span.Milliseconds()
	if ms <= 0 {
		return 0
	}
	return time.Duration(rnd.Int63n(ms)) * time.Millisecond
}
