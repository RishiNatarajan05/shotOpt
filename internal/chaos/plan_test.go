package chaos

import (
	"strings"
	"testing"
	"time"
)

func opts() PlanOptions {
	return PlanOptions{
		Workers:    4,
		Lease:      15 * time.Second,
		Window:     90 * time.Second,
		Kills:      2,
		Pauses:     1,
		DBRestarts: 1,
	}
}

func mustPlan(t *testing.T, seed int64, o PlanOptions) Plan {
	t.Helper()
	p, err := BuildPlan(seed, o)
	if err != nil {
		t.Fatalf("BuildPlan(%d): %v", seed, err)
	}
	return p
}

// The whole claim "20 seeded runs pass" rests on a seed reproducing its run.
// If the schedule drifted between two builds of the same seed, a failure
// could not be reproduced and the batch would be theatre.
func TestTheSameSeedAlwaysDrawsTheSameSchedule(t *testing.T) {
	a := mustPlan(t, 7, opts())
	b := mustPlan(t, 7, opts())
	if len(a.Faults) != len(b.Faults) {
		t.Fatalf("same seed gave %d and %d faults", len(a.Faults), len(b.Faults))
	}
	for i := range a.Faults {
		if a.Faults[i] != b.Faults[i] {
			t.Errorf("fault %d differs:\n  %+v\n  %+v", i, a.Faults[i], b.Faults[i])
		}
	}
}

func TestDifferentSeedsDrawDifferentSchedules(t *testing.T) {
	seen := map[string]int64{}
	for seed := int64(1); seed <= 20; seed++ {
		p := mustPlan(t, seed, opts())
		key := p.String()
		// The time fields are millisecond-resolution draws over a 90s window,
		// so a collision between two of twenty seeds would mean the seed is
		// not reaching the generator.
		if prev, ok := seen[key]; ok {
			t.Fatalf("seeds %d and %d drew an identical schedule", prev, seed)
		}
		seen[key] = seed
	}
}

func TestEveryPlanLeavesAWorkerAlive(t *testing.T) {
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, opts())
		if got := p.Survivors(); got < 1 {
			t.Fatalf("seed %d leaves %d survivors", seed, got)
		}
	}
}

func TestAPlanNeverKillsTheSameWorkerTwice(t *testing.T) {
	o := opts()
	o.Workers = 8
	o.Kills = 5
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		seen := map[int]bool{}
		for _, f := range p.Faults {
			if f.Kind != FaultKill {
				continue
			}
			if seen[f.Worker] {
				t.Fatalf("seed %d kills w%d twice", seed, f.Worker)
			}
			seen[f.Worker] = true
		}
		if len(seen) != o.Kills {
			t.Fatalf("seed %d scheduled %d kills, wanted %d", seed, len(seen), o.Kills)
		}
	}
}

// A kill inside the first lease period hits a worker that has barely claimed
// anything. That measures starting with fewer workers, not recovering from
// losing one, so the generator must not draw it.
func TestNoKillLandsBeforeTheFirstLeaseHasElapsed(t *testing.T) {
	o := opts()
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		for _, f := range p.Faults {
			if f.Kind == FaultKill && f.At < o.Lease {
				t.Fatalf("seed %d kills w%d at %s, inside the %s lease", seed, f.Worker, f.At, o.Lease)
			}
		}
	}
}

// A database restart in the first second lands while the workers are still
// starting up and no query is in flight, so it tests the connection pool's
// reconnect and nothing about the queue. It is held back for the same reason
// a kill is.
func TestNoDatabaseRestartLandsBeforeTheFirstLeaseHasElapsed(t *testing.T) {
	o := opts()
	o.DBRestarts = 2
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		n := 0
		for _, f := range p.Faults {
			if f.Kind != FaultDBRestart {
				continue
			}
			n++
			if f.At < o.Lease {
				t.Fatalf("seed %d restarts postgres at %s, inside the %s lease", seed, f.At, o.Lease)
			}
		}
		if n != o.DBRestarts {
			t.Fatalf("seed %d scheduled %d restarts, wanted %d", seed, n, o.DBRestarts)
		}
	}
}

// A pause that ends before the lease does proves nothing: the worker renews
// its heartbeat and carries on, and the fence is never tested.
func TestNoPauseLandsBeforeTheFirstLeaseHasElapsed(t *testing.T) {
	o := opts()
	o.Pauses = 2
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		for _, f := range p.Faults {
			if f.Kind == FaultPause && f.At < o.Lease {
				t.Fatalf("seed %d freezes w%d at %s, before it can hold a lease for the fence to refuse",
					seed, f.Worker, f.At)
			}
		}
	}
}

func TestEveryPauseOutlastsTheLease(t *testing.T) {
	o := opts()
	o.Pauses = 3
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		n := 0
		for _, f := range p.Faults {
			if f.Kind != FaultPause {
				continue
			}
			n++
			if f.Hold <= o.Lease {
				t.Fatalf("seed %d pauses w%d for %s, which the %s lease outlives",
					seed, f.Worker, f.Hold, o.Lease)
			}
		}
		if n != o.Pauses {
			t.Fatalf("seed %d scheduled %d pauses, wanted %d", seed, n, o.Pauses)
		}
	}
}

func TestFaultsComeOutInTimeOrder(t *testing.T) {
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, opts())
		for i := 1; i < len(p.Faults); i++ {
			if p.Faults[i].At < p.Faults[i-1].At {
				t.Fatalf("seed %d: fault %d at %s precedes fault %d at %s",
					seed, i, p.Faults[i].At, i-1, p.Faults[i-1].At)
			}
		}
	}
}

func TestEveryFaultLandsInsideTheWindow(t *testing.T) {
	o := opts()
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, o)
		for _, f := range p.Faults {
			if f.At < 0 || f.At >= o.Window {
				t.Fatalf("seed %d scheduled %s outside [0, %s)", seed, f, o.Window)
			}
		}
	}
}

func TestPlanCountsMatchWhatWasAskedFor(t *testing.T) {
	o := opts()
	p := mustPlan(t, 3, o)
	got := map[string]int{}
	for _, f := range p.Faults {
		got[f.Kind]++
	}
	for kind, want := range map[string]int{
		FaultKill: o.Kills, FaultPause: o.Pauses, FaultDBRestart: o.DBRestarts,
	} {
		if got[kind] != want {
			t.Errorf("%s: got %d, want %d", kind, got[kind], want)
		}
	}
}

func TestBuildPlanRejectsPlansThatCouldNotProveAnything(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*PlanOptions)
		want string
	}{
		{"a single worker", func(o *PlanOptions) { o.Workers = 1 }, "at least 2 workers"},
		{"killing everyone", func(o *PlanOptions) { o.Kills = 4 }, "all 4 workers"},
		{"more kills than workers", func(o *PlanOptions) { o.Kills = 9 }, "leave at least one alive"},
		{"no lease", func(o *PlanOptions) { o.Lease = 0 }, "lease must be positive"},
		{"no window", func(o *PlanOptions) { o.Window = 0 }, "window must be positive"},
		{"negative counts", func(o *PlanOptions) { o.Pauses = -1 }, "must not be negative"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := opts()
			c.mut(&o)
			_, err := BuildPlan(1, o)
			if err == nil {
				t.Fatalf("BuildPlan accepted %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestAPlanWithNoFaultsIsLegal(t *testing.T) {
	o := opts()
	o.Kills, o.Pauses, o.DBRestarts = 0, 0, 0
	p := mustPlan(t, 1, o)
	if len(p.Faults) != 0 {
		t.Fatalf("got %d faults, want none", len(p.Faults))
	}
	if p.Survivors() != o.Workers {
		t.Errorf("survivors %d, want %d", p.Survivors(), o.Workers)
	}
}

// Worker 1 must be as killable as any other. The Phase 4 bug was a reaper
// that lived in one designated worker, and a generator that quietly spared
// the first worker would have hidden it.
func TestWorkerOneIsEligibleToBeKilled(t *testing.T) {
	for seed := int64(1); seed <= 50; seed++ {
		p := mustPlan(t, seed, opts())
		for _, f := range p.Faults {
			if f.Kind == FaultKill && f.Worker == 1 {
				return
			}
		}
	}
	t.Fatal("no seed in 1..50 ever kills w1")
}

func TestFaultStringNamesTheVictimAndTheTiming(t *testing.T) {
	cases := []struct {
		f    Fault
		want []string
	}{
		{Fault{At: 20 * time.Second, Kind: FaultKill, Worker: 3}, []string{"20.0s", "kill", "w3"}},
		{Fault{At: 5 * time.Second, Kind: FaultPause, Worker: 2, Hold: 22 * time.Second},
			[]string{"5.0s", "pause", "w2", "22.0s"}},
		{Fault{At: 9 * time.Second, Kind: FaultDBRestart}, []string{"9.0s", "postgres"}},
	}
	for _, c := range cases {
		got := c.f.String()
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%q does not contain %q", got, want)
			}
		}
	}
}

func TestJitterStaysInRangeAndHandlesZero(t *testing.T) {
	o := opts()
	o.Window = time.Millisecond // smaller than the lease
	o.Kills = 1
	o.Pauses = 0
	o.DBRestarts = 0
	// Window below the lease makes the kill's span non-positive; the draw
	// must degrade to zero jitter rather than panic on Int63n.
	p, err := BuildPlan(1, o)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if len(p.Faults) != 1 {
		t.Fatalf("got %d faults", len(p.Faults))
	}
	if p.Faults[0].At != o.Lease {
		t.Errorf("kill at %s, want exactly the lease %s", p.Faults[0].At, o.Lease)
	}
}
