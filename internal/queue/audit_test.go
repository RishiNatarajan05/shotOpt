//go:build postgres

package queue

import (
	"context"
	"errors"
	"testing"
	"time"
)

// These tests cover the audit trail Phase 5's invariant checks read. They
// need a real Postgres because the point of most of them is a constraint the
// database enforces, which no fake would reproduce.

func trail(t *testing.T, q *Queue, run string) map[string]int {
	t.Helper()
	got, err := q.CommitTrail(context.Background(), run)
	if err != nil {
		t.Fatalf("CommitTrail: %v", err)
	}
	return got
}

func TestACommittedJobLeavesOneAuditRow(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	l := mustClaim(t, q, run, "w1", time.Minute)
	if err := q.Complete(ctx, l, map[string]any{"bytes": 10}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	got := trail(t, q, run)
	if got["done"] != 1 || got["failed"] != 0 || got["dead"] != 0 {
		t.Fatalf("trail is %v, want exactly one done row", got)
	}
	dupes, err := q.DoubleCommits(ctx, run)
	if err != nil {
		t.Fatalf("DoubleCommits: %v", err)
	}
	if len(dupes) != 0 {
		t.Errorf("DoubleCommits found %v on a single commit", dupes)
	}
}

// The fence rejects the stale worker's commit; this asserts the trail agrees.
// If a rejected commit still wrote an audit row, invariant 2 would report a
// double commit on every chaos run and the evidence would be worthless.
func TestAStaleCommitLeavesNoAuditRow(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	stale := mustClaim(t, q, run, "w1", 50*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	if _, _, err := q.Reap(ctx); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	fresh := mustClaim(t, q, run, "w2", time.Minute)

	if err := q.Complete(ctx, stale, map[string]any{"from": "the dead"}); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale Complete returned %v, want ErrStaleFence", err)
	}
	if got := trail(t, q, run); len(got) != 0 {
		t.Fatalf("a rejected commit wrote %v", got)
	}

	if err := q.Complete(ctx, fresh, map[string]any{"from": "the living"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	got := trail(t, q, run)
	if got["done"] != 1 {
		t.Fatalf("trail is %v, want one done row from w2 only", got)
	}
}

// Defence in depth behind the fence. If a bug ever let two commits through
// the fence check, this index aborts the second transaction rather than
// letting it overwrite the first result.
func TestTheDatabaseItselfRefusesASecondCompletion(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	l := mustClaim(t, q, run, "w1", time.Minute)
	if err := q.Complete(ctx, l, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// Forge the row a second accepted commit would have written.
	_, err := q.Pool.Exec(ctx, `
		insert into job_commits (job_id, run_id, fence, worker_id, attempt, outcome)
		values ($1, $2, $3, 'w2', 1, 'done')`, l.ID, run, l.Fence+1)
	if err == nil {
		t.Fatal("the database accepted a second 'done' row for one job")
	}
	t.Logf("second completion refused by Postgres: %v", err)

	// A 'failed' row for the same job is legitimate -- a job may fail, retry
	// and then succeed -- so the index must not forbid that.
	_, err = q.Pool.Exec(ctx, `
		insert into job_commits (job_id, run_id, fence, worker_id, attempt, outcome)
		values ($1, $2, $3, 'w2', 1, 'failed')`, l.ID, run, l.Fence+1)
	if err != nil {
		t.Errorf("the index wrongly forbids a failed attempt alongside a completion: %v", err)
	}
}

func TestEveryFailedAttemptIsRecordedAndTheLastOneSaysDead(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	s := spec(KindEncode, "e1")
	s.MaxAttempts = 3
	mustEnqueue(t, q, run, s)

	for i := 1; i <= 3; i++ {
		l := mustClaim(t, q, run, "w1", time.Minute)
		dead, err := q.Fail(ctx, l, errors.New("ffmpeg exploded"), 0)
		if err != nil {
			t.Fatalf("attempt %d: Fail: %v", i, err)
		}
		if want := i == 3; dead != want {
			t.Fatalf("attempt %d: dead=%v, want %v", i, dead, want)
		}
	}

	got := trail(t, q, run)
	if got["failed"] != 2 || got["dead"] != 1 || got["done"] != 0 {
		t.Fatalf("trail is %v, want 2 failed, 1 dead, 0 done", got)
	}
}

func TestNonTerminalFindsAJobLeftRunning(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q,
		run,
		spec(KindEncode, "done-one"),
		spec(KindEncode, "stuck-one"),
		spec(KindScore, "waiting", KindEncode+"/stuck-one"),
	)

	done := mustClaim(t, q, run, "w1", time.Minute)
	if err := q.Complete(ctx, done, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	stuck := mustClaim(t, q, run, "w2", time.Hour) // a worker that will never report back

	got, err := q.NonTerminal(ctx, run)
	if err != nil {
		t.Fatalf("NonTerminal: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("NonTerminal returned %d jobs, want the running one and its pending dependent: %+v", len(got), got)
	}
	byState := map[string]JobState{}
	for _, j := range got {
		byState[j.State] = j
	}
	if r, ok := byState["running"]; !ok || r.ID != stuck.ID || r.WorkerID != "w2" {
		t.Errorf("running job is %+v, want job %d held by w2", r, stuck.ID)
	}
	if p, ok := byState["pending"]; !ok || p.Ref() != KindScore+"/waiting" {
		t.Errorf("pending job is %+v, want score/waiting", p)
	}
}

func TestNonTerminalIsEmptyOnceEveryJobHasFinished(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "a"), spec(KindEncode, "b"))

	for i := 0; i < 2; i++ {
		l := mustClaim(t, q, run, "w1", time.Minute)
		if err := q.Complete(ctx, l, nil); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	got, err := q.NonTerminal(ctx, run)
	if err != nil {
		t.Fatalf("NonTerminal: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("NonTerminal returned %+v after every job finished", got)
	}
}

// A dead job satisfies invariant 1. The queue made a decision and recorded
// it; what the invariant forbids is a job left in limbo.
func TestADeadJobAndItsDownstreamCountAsTerminal(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	s := spec(KindEncode, "doomed")
	s.MaxAttempts = 1
	mustEnqueue(t, q, run, s, spec(KindScore, "orphan", KindEncode+"/doomed"))

	l := mustClaim(t, q, run, "w1", time.Minute)
	dead, err := q.Fail(ctx, l, errors.New("no"), 0)
	if err != nil || !dead {
		t.Fatalf("Fail: dead=%v err=%v", dead, err)
	}
	got, err := q.NonTerminal(ctx, run)
	if err != nil {
		t.Fatalf("NonTerminal: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("a dead job left %+v non-terminal", got)
	}
}

func TestLeasesHeldByReportsOnlyThatWorkersJobs(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "a"), spec(KindEncode, "b"), spec(KindEncode, "c"))

	one := mustClaim(t, q, run, "w1", time.Minute)
	two := mustClaim(t, q, run, "w1", time.Minute)
	other := mustClaim(t, q, run, "w2", time.Minute)

	held, err := q.LeasesHeldBy(ctx, run, "w1")
	if err != nil {
		t.Fatalf("LeasesHeldBy: %v", err)
	}
	if len(held) != 2 {
		t.Fatalf("w1 holds %d leases, want 2", len(held))
	}
	ids := map[int64]bool{held[0].ID: true, held[1].ID: true}
	if !ids[one.ID] || !ids[two.ID] || ids[other.ID] {
		t.Errorf("LeasesHeldBy returned %v, want jobs %d and %d", ids, one.ID, two.ID)
	}

	none, err := q.LeasesHeldBy(ctx, run, "w9")
	if err != nil {
		t.Fatalf("LeasesHeldBy: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("a worker that claimed nothing holds %d leases", len(none))
	}
}

// Recovery is measured by watching sampled leases leave the fence they were
// sampled at. This asserts the primitive that measurement rests on: a
// reassigned job no longer counts as held, even though it is running again.
func TestStillHeldAtStopsCountingAJobOnceItMovesOn(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "a"), spec(KindEncode, "b"))

	mustClaim(t, q, run, "w1", 50*time.Millisecond)
	mustClaim(t, q, run, "w1", time.Hour)

	held, err := q.LeasesHeldBy(ctx, run, "w1")
	if err != nil {
		t.Fatalf("LeasesHeldBy: %v", err)
	}
	if len(held) != 2 {
		t.Fatalf("w1 holds %d leases, want 2", len(held))
	}
	n, err := q.StillHeldAt(ctx, held)
	if err != nil {
		t.Fatalf("StillHeldAt: %v", err)
	}
	if n != 2 {
		t.Fatalf("StillHeldAt = %d immediately after sampling, want 2", n)
	}

	time.Sleep(120 * time.Millisecond)
	if _, _, err := q.Reap(ctx); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	// The short-leased job was requeued, so its fence moved. The other is
	// untouched.
	if n, err = q.StillHeldAt(ctx, held); err != nil {
		t.Fatalf("StillHeldAt: %v", err)
	} else if n != 1 {
		t.Fatalf("StillHeldAt = %d after one lease was reaped, want 1", n)
	}

	// Reclaimed by the same worker id: still recovered, because the fence
	// moved. Keying recovery on the worker id instead would have missed this.
	again := mustClaim(t, q, run, "w1", time.Minute)
	if again.Fence <= held[0].Fence {
		t.Errorf("reclaim did not advance the fence: %d then %d", held[0].Fence, again.Fence)
	}
	if n, err = q.StillHeldAt(ctx, held); err != nil {
		t.Fatalf("StillHeldAt: %v", err)
	} else if n != 1 {
		t.Errorf("StillHeldAt = %d after a reclaim by the same worker id, want 1", n)
	}
}

func TestStillHeldAtOnNoLeasesIsZeroNotAnError(t *testing.T) {
	q := testQueue(t)
	n, err := q.StillHeldAt(context.Background(), nil)
	if err != nil {
		t.Fatalf("StillHeldAt(nil): %v", err)
	}
	if n != 0 {
		t.Errorf("StillHeldAt(nil) = %d", n)
	}
}

func TestResetClearsTheAuditTrailWithEverythingElse(t *testing.T) {
	q := testQueue(t)
	ctx := context.Background()
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))
	l := mustClaim(t, q, run, "w1", time.Minute)
	if err := q.Complete(ctx, l, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got := trail(t, q, run); got["done"] != 1 {
		t.Fatalf("trail is %v before the reset", got)
	}

	if err := q.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	var n int
	if err := q.Pool.QueryRow(ctx, `select count(*) from job_commits`).Scan(&n); err != nil {
		t.Fatalf("count job_commits after reset: %v", err)
	}
	if n != 0 {
		t.Errorf("%d audit rows survived the reset", n)
	}
}
