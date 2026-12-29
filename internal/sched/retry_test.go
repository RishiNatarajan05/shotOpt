package sched

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/queue"
	"github.com/jackc/pgx/v5/pgconn"
)

// These cover the control flow of the Phase 5 fix: a worker waiting out an
// unreachable queue instead of exiting. No database is needed, because the
// thing under test is the loop, and the classification it depends on is
// covered in internal/queue.

func retryWorker(grace time.Duration, log io.Writer) *Worker {
	return &Worker{
		ID:         "w1",
		QueueGrace: grace,
		Log:        log,
		Rnd:        rand.New(rand.NewSource(1)),
	}
}

func unreachable() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

func TestACallThatSucceedsFirstTimeIsNotRetried(t *testing.T) {
	w := retryWorker(time.Second, nil)
	var st Stats
	calls := 0
	err := w.retrying(context.Background(), "claim", &st, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("retrying: %v", err)
	}
	if calls != 1 {
		t.Errorf("called %d times, want 1", calls)
	}
	if st.QueueOutages != 0 {
		t.Errorf("a call that never failed recorded %d outages", st.QueueOutages)
	}
}

func TestAnUnreachableQueueIsWaitedOutAndThenSucceeds(t *testing.T) {
	var log strings.Builder
	w := retryWorker(10*time.Second, &log)
	var st Stats
	calls := 0
	err := w.retrying(context.Background(), "claim", &st, func(context.Context) error {
		calls++
		if calls < 4 {
			return unreachable()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retrying gave up: %v", err)
	}
	if calls != 4 {
		t.Errorf("called %d times, want 4", calls)
	}
	if st.QueueOutages != 1 {
		t.Errorf("recorded %d outages, want 1", st.QueueOutages)
	}
	if st.QueueWaitSeconds <= 0 {
		t.Errorf("recorded %.3f s of waiting, want more than zero", st.QueueWaitSeconds)
	}
	// The log is the evidence a chaos run reads back, so it must say both
	// that the queue went away and that it came back.
	for _, want := range []string{"queue unreachable", "queue reachable again after"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log does not contain %q:\n%s", want, log.String())
		}
	}
}

// Logging once per outage rather than once per attempt. A worker retrying a
// closed socket every 100 ms for two minutes would otherwise bury the run.
func TestAnOutageIsLoggedOnceNotOncePerAttempt(t *testing.T) {
	var log strings.Builder
	w := retryWorker(10*time.Second, &log)
	var st Stats
	calls := 0
	_ = w.retrying(context.Background(), "claim", &st, func(context.Context) error {
		calls++
		if calls < 6 {
			return unreachable()
		}
		return nil
	})
	if n := strings.Count(log.String(), "queue unreachable"); n != 1 {
		t.Errorf("logged the outage %d times, want once", n)
	}
}

// An error the database itself returned is an answer, not an outage. Retrying
// it would loop on a bug for the whole grace window instead of surfacing it.
func TestAnAnswerFromTheDatabaseComesBackImmediately(t *testing.T) {
	w := retryWorker(time.Minute, nil)
	var st Stats
	want := &pgconn.PgError{Code: "23505", ConstraintName: "job_commits_one_done_per_job"}
	calls := 0
	start := time.Now()
	err := w.retrying(context.Background(), "commit", &st, func(context.Context) error {
		calls++
		return want
	})
	if !errors.Is(err, error(want)) {
		t.Fatalf("retrying returned %v, want the constraint violation unchanged", err)
	}
	if calls != 1 {
		t.Errorf("retried a constraint violation %d times", calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %s to return an answer the database already gave", elapsed)
	}
}

func TestALostLeaseComesBackImmediately(t *testing.T) {
	w := retryWorker(time.Minute, nil)
	var st Stats
	calls := 0
	err := w.retrying(context.Background(), "commit", &st, func(context.Context) error {
		calls++
		return queue.ErrStaleFence
	})
	if !errors.Is(err, queue.ErrStaleFence) {
		t.Fatalf("retrying returned %v, want ErrStaleFence", err)
	}
	if calls != 1 {
		t.Errorf("retried a lost lease %d times", calls)
	}
}

// The grace window is bounded so a database that is genuinely gone ends the
// run rather than leaving workers spinning forever.
func TestAQueueThatNeverComesBackEndsTheWorker(t *testing.T) {
	w := retryWorker(300*time.Millisecond, nil)
	var st Stats
	calls := 0
	err := w.retrying(context.Background(), "claim", &st, func(context.Context) error {
		calls++
		return unreachable()
	})
	if err == nil {
		t.Fatal("retrying gave up without an error")
	}
	if !strings.Contains(err.Error(), "queue unreachable for") {
		t.Errorf("error does not explain why it gave up: %v", err)
	}
	if !strings.Contains(err.Error(), "claim") {
		t.Errorf("error does not name the call that failed: %v", err)
	}
	if calls < 2 {
		t.Errorf("gave up after %d attempts without retrying at all", calls)
	}
	if st.QueueOutages != 0 {
		t.Errorf("an outage that never ended was counted as ridden out")
	}
}

// Cancellation is the operator stopping the worker. Retrying would ignore a
// shutdown and hold the process open for the whole grace window.
func TestACancelledContextStopsTheRetryLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := retryWorker(time.Minute, nil)
	var st Stats
	calls := 0
	start := time.Now()
	err := w.retrying(ctx, "claim", &st, func(context.Context) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return unreachable()
	})
	if err == nil {
		t.Fatal("retrying returned no error after cancellation")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %s to notice cancellation", elapsed)
	}
	if calls > 3 {
		t.Errorf("kept retrying after cancellation: %d attempts", calls)
	}
}

// Two separate outages in one call count as two, because the window resets on
// success. A worker that rode out several restarts should say so.
func TestTheGraceWindowResetsAfterEachSuccess(t *testing.T) {
	w := retryWorker(400*time.Millisecond, nil)
	var st Stats
	for round := 0; round < 3; round++ {
		calls := 0
		err := w.retrying(context.Background(), "claim", &st, func(context.Context) error {
			calls++
			if calls < 3 {
				return unreachable()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("round %d gave up: %v", round, err)
		}
	}
	if st.QueueOutages != 3 {
		t.Errorf("recorded %d outages over three separate ones", st.QueueOutages)
	}
}

// Backoff must grow, or a worker retrying a closed socket becomes a busy loop
// against a server that is trying to come back up.
func TestRetriesBackOffRatherThanSpinning(t *testing.T) {
	w := retryWorker(5*time.Second, nil)
	var st Stats
	var at []time.Time
	_ = w.retrying(context.Background(), "claim", &st, func(context.Context) error {
		at = append(at, time.Now())
		if len(at) < 6 {
			return unreachable()
		}
		return nil
	})
	if len(at) < 6 {
		t.Fatalf("only %d attempts", len(at))
	}
	first := at[1].Sub(at[0])
	last := at[len(at)-1].Sub(at[len(at)-2])
	if last <= first {
		t.Errorf("gap did not grow: first %s, last %s", first, last)
	}
	// Jitter is half the delay, so even the shortest gap is a real pause and
	// not a spin.
	if first < 10*time.Millisecond {
		t.Errorf("first retry came after %s, which is a busy loop", first)
	}
}
