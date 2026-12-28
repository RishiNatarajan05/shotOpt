package queue

import (
	"math/rand"
	"testing"
	"time"
)

// Backoff is pure, so it is tested without a database. The properties that
// matter are that it grows, that it is bounded, and that it cannot be made to
// return a negative or absurd duration by a large attempt count.
func TestBackoffGrowsWithAttempts(t *testing.T) {
	var prev time.Duration
	for attempt := 1; attempt <= 5; attempt++ {
		d := Backoff(attempt, time.Second, time.Hour, nil)
		if d <= prev {
			t.Errorf("attempt %d backs off %s, not more than the previous %s", attempt, d, prev)
		}
		prev = d
	}
}

func TestBackoffIsCapped(t *testing.T) {
	cap := 30 * time.Second
	for _, attempt := range []int{1, 5, 10, 40, 1000, 1 << 20} {
		d := Backoff(attempt, time.Second, cap, nil)
		if d > cap {
			t.Errorf("attempt %d backs off %s, above the cap %s", attempt, d, cap)
		}
		if d <= 0 {
			t.Errorf("attempt %d backs off %s, which is not a usable delay", attempt, d)
		}
	}
}

// A Postgres restart fails every in-flight job at the same instant. Without
// jitter they would all retry together and do it again.
func TestBackoffJitterSpreadsRetriesOut(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	base := Backoff(4, time.Second, time.Minute, nil)
	seen := map[time.Duration]bool{}
	for i := 0; i < 50; i++ {
		d := Backoff(4, time.Second, time.Minute, rnd)
		if d > base {
			t.Fatalf("jitter produced %s, above the unjittered %s", d, base)
		}
		if d < base/2 {
			t.Fatalf("jitter produced %s, below half the unjittered %s", d, base)
		}
		seen[d] = true
	}
	if len(seen) < 25 {
		t.Errorf("50 jittered backoffs produced only %d distinct delays", len(seen))
	}
}

func TestBackoffHandlesDegenerateInput(t *testing.T) {
	if d := Backoff(0, time.Second, time.Minute, nil); d != time.Second {
		t.Errorf("attempt 0 backs off %s, want it treated as the first attempt", d)
	}
	if d := Backoff(1, 0, time.Minute, nil); d <= 0 {
		t.Errorf("a zero base produced %s, want a usable default", d)
	}
}

func TestKindStatusArithmetic(t *testing.T) {
	k := KindStatus{Pending: 1, Ready: 2, Running: 3, Done: 4, Dead: 5}
	if k.Total() != 15 {
		t.Errorf("Total is %d, want 15", k.Total())
	}
	if k.Terminal() != 9 {
		t.Errorf("Terminal is %d, want 9 (done + dead)", k.Terminal())
	}
}

// Finished must mean "nothing will change again", which includes dead jobs.
// A run with dead jobs is finished and unsuccessful, not unfinished.
func TestStatusFinishedCountsDeadAsTerminal(t *testing.T) {
	cases := []struct {
		name string
		s    Status
		want bool
	}{
		{"empty is not finished", Status{}, false},
		{"all done", Status{Kinds: []KindStatus{{Done: 3}}}, true},
		{"done and dead", Status{Kinds: []KindStatus{{Done: 2, Dead: 1}}}, true},
		{"one still running", Status{Kinds: []KindStatus{{Done: 2, Running: 1}}}, false},
		{"one still pending", Status{Kinds: []KindStatus{{Done: 2, Pending: 1}}}, false},
		{"one still ready", Status{Kinds: []KindStatus{{Done: 2, Ready: 1}}}, false},
		{"mixed stages", Status{Kinds: []KindStatus{{Done: 2}, {Done: 1, Ready: 1}}}, false},
	}
	for _, c := range cases {
		if got := c.s.Finished(); got != c.want {
			t.Errorf("%s: Finished() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSpecRefIsKindAndKey(t *testing.T) {
	s := Spec{Kind: KindEncode, Key: "abc123"}
	if s.Ref() != "encode/abc123" {
		t.Errorf("Ref is %q, want encode/abc123", s.Ref())
	}
}
