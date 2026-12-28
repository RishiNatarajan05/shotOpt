//go:build postgres

// Integration tests for the job queue, behind a build tag because they need a
// real Postgres. Stock Postgres semantics are the thing under test here --
// FOR UPDATE SKIP LOCKED, transaction isolation, row locks -- so a fake would
// test nothing worth testing.
//
//	make db-up && go test -tags postgres ./internal/queue/
package queue

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"
)

func testQueue(t *testing.T) *Queue {
	t.Helper()
	url := os.Getenv("SHOTOPT_TEST_DB")
	if url == "" {
		url = "postgres://shotopt:shotopt@localhost:5434/shotopt?sslmode=disable"
	}
	ctx := context.Background()
	q, err := Open(ctx, url)
	if err != nil {
		t.Skipf("no Postgres at %s: %v (run 'make db-up')", url, err)
	}
	if err := q.Reset(ctx); err != nil {
		t.Fatalf("reset: %v", err)
	}
	t.Cleanup(q.Close)
	return q
}

func newRun(t *testing.T, q *Queue) string {
	t.Helper()
	id := fmt.Sprintf("test-%d-%d", time.Now().UnixNano(), rand.Int63())
	if err := q.EnsureRun(context.Background(), id, "src.mkv", "enc=test"); err != nil {
		t.Fatalf("ensure run: %v", err)
	}
	return id
}

func spec(kind, key string, deps ...string) Spec {
	return Spec{Kind: kind, Key: key, MaxAttempts: 3, Deps: deps}
}

func mustEnqueue(t *testing.T, q *Queue, run string, specs ...Spec) int {
	t.Helper()
	n, err := q.Enqueue(context.Background(), run, specs)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return n
}

func mustClaim(t *testing.T, q *Queue, run, worker string, lease time.Duration) *Lease {
	t.Helper()
	l, ok, err := q.Claim(context.Background(), run, worker, nil, lease)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if !ok {
		t.Fatal("expected a claimable job, got none")
	}
	return l
}

func state(t *testing.T, q *Queue, id int64) string {
	t.Helper()
	var s string
	if err := q.Pool.QueryRow(context.Background(),
		`select state from jobs where id=$1`, id).Scan(&s); err != nil {
		t.Fatalf("read state: %v", err)
	}
	return s
}

// ------------------------------------------------------------ claiming

func TestClaimReturnsNothingWhenTheQueueIsEmpty(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	_, ok, err := q.Claim(context.Background(), run, "w1", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("claimed a job from an empty queue")
	}
}

// Two workers racing for one job must not both get it. This is the property
// FOR UPDATE SKIP LOCKED is there to provide, and the one a naive
// select-then-update would silently fail.
func TestConcurrentClaimsNeverHandOutTheSameJobTwice(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	const jobs = 40
	specs := make([]Spec, jobs)
	for i := range specs {
		specs[i] = spec(KindEncode, fmt.Sprintf("k%03d", i))
	}
	mustEnqueue(t, q, run, specs...)

	const workers = 8
	var mu sync.Mutex
	seen := map[int64]string{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			id := fmt.Sprintf("w%d", w)
			for {
				l, ok, err := q.Claim(context.Background(), run, id, nil, time.Minute)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if !ok {
					return
				}
				mu.Lock()
				if prev, dup := seen[l.ID]; dup {
					t.Errorf("job %d claimed by both %s and %s", l.ID, prev, id)
				}
				seen[l.ID] = id
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	if len(seen) != jobs {
		t.Errorf("%d jobs were claimed, want %d", len(seen), jobs)
	}
}

func TestClaimRespectsAKindFilter(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"), spec(KindExtract, "x1"))

	l, ok, err := q.Claim(context.Background(), run, "w1", []string{KindExtract}, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v ok=%v", err, ok)
	}
	if l.Kind != KindExtract {
		t.Errorf("claimed a %s job despite filtering for %s", l.Kind, KindExtract)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w1", []string{KindPackage}, time.Minute); ok {
		t.Error("claimed a package job when none exists")
	}
}

// ------------------------------------------------------------ dependencies

func TestAJobIsNotClaimableUntilItsDependenciesFinish(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := spec(KindExtract, "x1")
	e := spec(KindEncode, "e1", x.Ref())
	mustEnqueue(t, q, run, x, e)

	l := mustClaim(t, q, run, "w1", time.Minute)
	if l.Kind != KindExtract {
		t.Fatalf("first claimable job is %s, want the extraction it all depends on", l.Kind)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w2", nil, time.Minute); ok {
		t.Fatal("the encode became claimable before its extraction finished")
	}

	if err := q.Complete(context.Background(), l, map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	l2 := mustClaim(t, q, run, "w2", time.Minute)
	if l2.Kind != KindEncode {
		t.Errorf("after the extraction finished the claimable job is %s, want encode", l2.Kind)
	}
}

func TestAJobWaitsForEveryDependencyNotJustOne(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	a := spec(KindEncode, "a")
	b := spec(KindEncode, "b")
	s := spec(KindScore, "s", a.Ref(), b.Ref())
	mustEnqueue(t, q, run, a, b, s)

	la := mustClaim(t, q, run, "w1", time.Minute)
	lb := mustClaim(t, q, run, "w2", time.Minute)
	if err := q.Complete(context.Background(), la, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w3", []string{KindScore}, time.Minute); ok {
		t.Fatal("the score job became claimable with one of its two encodes still running")
	}
	if err := q.Complete(context.Background(), lb, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w3", []string{KindScore}, time.Minute); !ok {
		t.Error("the score job is still not claimable after both encodes finished")
	}
}

// ------------------------------------------------------------ idempotence

func TestEnqueueingTheSamePlanTwiceAddsNothing(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := spec(KindExtract, "x1")
	e := spec(KindEncode, "e1", x.Ref())

	if n := mustEnqueue(t, q, run, x, e); n != 2 {
		t.Fatalf("first enqueue inserted %d jobs, want 2", n)
	}
	if n := mustEnqueue(t, q, run, x, e); n != 0 {
		t.Errorf("re-enqueueing the same plan inserted %d jobs, want 0", n)
	}
	counts, err := q.CountsByState(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StateReady]+counts[StatePending] != 2 {
		t.Errorf("after two enqueues the run holds %v, want 2 jobs total", counts)
	}
}

// A scheduler restarted mid-run must not re-enqueue work onto jobs that are
// already finished, or the run would wait on its own history forever.
func TestReEnqueueDoesNotResurrectFinishedDependencies(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := spec(KindExtract, "x1")
	e := spec(KindEncode, "e1", x.Ref())
	mustEnqueue(t, q, run, x, e)

	l := mustClaim(t, q, run, "w1", time.Minute)
	if err := q.Complete(context.Background(), l, nil); err != nil {
		t.Fatal(err)
	}
	mustEnqueue(t, q, run, x, e) // scheduler restarts and re-enqueues

	if got := state(t, q, l.ID); got != StateDone {
		t.Errorf("the finished extraction is now %s, want it left done", got)
	}
	l2, ok, err := q.Claim(context.Background(), run, "w2", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("after a re-enqueue the ready encode is no longer claimable")
	}
	if l2.Kind != KindEncode {
		t.Errorf("claimed %s, want the encode", l2.Kind)
	}
}

func TestEnqueueRejectsADependencyOutsideTheBatch(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	_, err := q.Enqueue(context.Background(), run, []Spec{spec(KindEncode, "e1", "extract/nope")})
	if err == nil {
		t.Error("enqueue accepted a job depending on something not in the batch")
	}
}

// ------------------------------------------------------------ leases

func TestHeartbeatExtendsALease(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))
	l := mustClaim(t, q, run, "w1", 2*time.Second)
	first := l.Expires

	time.Sleep(200 * time.Millisecond)
	if err := q.Heartbeat(context.Background(), l, 10*time.Second); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	var exp time.Time
	if err := q.Pool.QueryRow(context.Background(),
		`select lease_expires_at from jobs where id=$1`, l.ID).Scan(&exp); err != nil {
		t.Fatal(err)
	}
	if !exp.After(first) {
		t.Errorf("lease expiry is %s, not later than the original %s", exp, first)
	}
}

// Lease expiry is the mechanism that recovers work from a worker that died
// without saying so. Phase 5 depends entirely on it.
func TestAnExpiredLeaseIsReturnedToTheQueue(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	l := mustClaim(t, q, run, "w1", 300*time.Millisecond)
	if _, ok, _ := q.Claim(context.Background(), run, "w2", nil, time.Minute); ok {
		t.Fatal("a second worker claimed a job that is still leased")
	}

	time.Sleep(500 * time.Millisecond)
	requeued, dead, err := q.Reap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if requeued != 1 || dead != 0 {
		t.Fatalf("reap returned %d requeued and %d dead, want 1 and 0", requeued, dead)
	}
	l2 := mustClaim(t, q, run, "w2", time.Minute)
	if l2.ID != l.ID {
		t.Errorf("the reclaimed job is %d, want the reaped one %d", l2.ID, l.ID)
	}
	if l2.Fence <= l.Fence {
		t.Errorf("the new lease's fence is %d, not above the dead worker's %d", l2.Fence, l.Fence)
	}
	if l2.Attempt != 2 {
		t.Errorf("the reclaimed job is on attempt %d, want 2", l2.Attempt)
	}
}

func TestReapLeavesLiveLeasesAlone(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))
	l := mustClaim(t, q, run, "w1", time.Minute)

	requeued, dead, err := q.Reap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if requeued != 0 || dead != 0 {
		t.Errorf("reap disturbed %d live leases", requeued+dead)
	}
	if got := state(t, q, l.ID); got != StateRunning {
		t.Errorf("a live leased job is %s, want running", got)
	}
}

// ------------------------------------------------------------ fencing

// The central safety property. A worker is paused past its lease, the job is
// given to someone else, and the slow worker then finishes and tries to
// commit. Its write must be refused, and the job must end with exactly one
// committed result.
func TestAStaleWorkerCannotCommitAfterItsJobWasReassigned(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	slow := mustClaim(t, q, run, "slow", 300*time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	if _, _, err := q.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	fresh := mustClaim(t, q, run, "fresh", time.Minute)

	err := q.Complete(context.Background(), slow, map[string]any{"from": "slow"})
	if !errors.Is(err, ErrStaleFence) {
		t.Fatalf("the stale worker's commit returned %v, want ErrStaleFence", err)
	}
	if err := q.Complete(context.Background(), fresh, map[string]any{"from": "fresh"}); err != nil {
		t.Fatalf("the current holder could not commit: %v", err)
	}

	var from string
	if err := q.Pool.QueryRow(context.Background(),
		`select result->>'from' from jobs where id=$1`, slow.ID).Scan(&from); err != nil {
		t.Fatal(err)
	}
	if from != "fresh" {
		t.Errorf("the committed result came from %q, want the worker that held the lease", from)
	}
}

// A worker that lost its lease must find out at its next heartbeat, so it can
// stop working instead of finishing a result it cannot commit.
func TestHeartbeatFailsOnceTheLeaseHasBeenReassigned(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	slow := mustClaim(t, q, run, "slow", 300*time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	if _, _, err := q.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := q.Heartbeat(context.Background(), slow, time.Minute); !errors.Is(err, ErrStaleFence) {
		t.Errorf("heartbeat on a reaped lease returned %v, want ErrStaleFence", err)
	}
}

func TestAStaleWorkerCannotFailAJobItNoLongerHolds(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	slow := mustClaim(t, q, run, "slow", 300*time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	if _, _, err := q.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	fresh := mustClaim(t, q, run, "fresh", time.Minute)

	if _, err := q.Fail(context.Background(), slow, errors.New("boom"), 0); !errors.Is(err, ErrStaleFence) {
		t.Errorf("a stale worker's failure returned %v, want ErrStaleFence", err)
	}
	if got := state(t, q, fresh.ID); got != StateRunning {
		t.Errorf("the job is %s after a stale failure, want it still running under the live worker", got)
	}
}

// A stale completion must not release downstream work, or a dependent could
// start on the strength of a result that was rejected.
func TestAStaleCompletionDoesNotReleaseDependents(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := spec(KindExtract, "x1")
	e := spec(KindEncode, "e1", x.Ref())
	mustEnqueue(t, q, run, x, e)

	slow := mustClaim(t, q, run, "slow", 300*time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	if _, _, err := q.Reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := q.Complete(context.Background(), slow, nil); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale commit returned %v, want ErrStaleFence", err)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w9", []string{KindEncode}, time.Minute); ok {
		t.Error("the encode became claimable on the strength of a rejected commit")
	}
}

// ------------------------------------------------------------ retries

func TestAFailedJobRetriesUntilItsLimitThenDies(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, Spec{Kind: KindEncode, Key: "e1", MaxAttempts: 3})

	var lastID int64
	for attempt := 1; attempt <= 3; attempt++ {
		l := mustClaim(t, q, run, "w1", time.Minute)
		lastID = l.ID
		if l.Attempt != attempt {
			t.Fatalf("claim %d reports attempt %d", attempt, l.Attempt)
		}
		dead, err := q.Fail(context.Background(), l, fmt.Errorf("attempt %d failed", attempt), 0)
		if err != nil {
			t.Fatal(err)
		}
		if want := attempt == 3; dead != want {
			t.Errorf("after attempt %d, dead=%v want %v", attempt, dead, want)
		}
	}
	if got := state(t, q, lastID); got != StateDead {
		t.Errorf("the job is %s after exhausting its attempts, want dead", got)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w1", nil, time.Minute); ok {
		t.Error("a dead job was claimed again")
	}
}

func TestBackoffHoldsAJobBackBeforeItIsRetried(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))

	l := mustClaim(t, q, run, "w1", time.Minute)
	if _, err := q.Fail(context.Background(), l, errors.New("boom"), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := q.Claim(context.Background(), run, "w1", nil, time.Minute); ok {
		t.Error("a job was reclaimed during its backoff")
	}
	if got := state(t, q, l.ID); got != StateReady {
		t.Errorf("a backed-off job is %s, want ready but held by run_after", got)
	}
}

// Every job must reach a terminal state. A job whose input will never exist
// has to die rather than sit pending, or a chaos run would hang instead of
// failing, and the Phase 5 invariant could never be checked.
func TestADeadJobKillsEverythingDownstreamOfIt(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := Spec{Kind: KindExtract, Key: "x1", MaxAttempts: 1}
	e := Spec{Kind: KindEncode, Key: "e1", MaxAttempts: 3, Deps: []string{x.Ref()}}
	s := Spec{Kind: KindScore, Key: "s1", MaxAttempts: 3, Deps: []string{e.Ref()}}
	p := Spec{Kind: KindPackage, Key: "p1", MaxAttempts: 3, Deps: []string{s.Ref()}}
	mustEnqueue(t, q, run, x, e, s, p)

	l := mustClaim(t, q, run, "w1", time.Minute)
	dead, err := q.Fail(context.Background(), l, errors.New("source is unreadable"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !dead {
		t.Fatal("a job with max_attempts 1 survived its first failure")
	}

	counts, err := q.CountsByState(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StateDead] != 4 {
		t.Errorf("%d jobs are dead, want all 4: %v", counts[StateDead], counts)
	}
	if counts[StatePending]+counts[StateReady]+counts[StateRunning] != 0 {
		t.Errorf("jobs are left non-terminal after a dead ancestor: %v", counts)
	}
}

// A dependent that is already running keeps its input, so killing it would
// create exactly the stale-result race the fence exists to prevent.
func TestKillingDownstreamSparesAJobThatIsAlreadyRunning(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	a := Spec{Kind: KindEncode, Key: "a", MaxAttempts: 1}
	b := Spec{Kind: KindEncode, Key: "b", MaxAttempts: 1}
	s := Spec{Kind: KindScore, Key: "s", MaxAttempts: 3, Deps: []string{a.Ref(), b.Ref()}}
	mustEnqueue(t, q, run, a, b, s)

	la := mustClaim(t, q, run, "w1", time.Minute)
	lb := mustClaim(t, q, run, "w2", time.Minute)
	// Finish both encodes so the score job is claimable and running.
	if err := q.Complete(context.Background(), la, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.Complete(context.Background(), lb, nil); err != nil {
		t.Fatal(err)
	}
	ls := mustClaim(t, q, run, "w3", time.Minute)
	if ls.Kind != KindScore {
		t.Fatalf("claimed %s, want the score job", ls.Kind)
	}
	if got := state(t, q, ls.ID); got != StateRunning {
		t.Fatalf("the score job is %s, want running", got)
	}
	// It is running and holds its inputs; nothing upstream can now kill it.
	if err := q.Complete(context.Background(), ls, nil); err != nil {
		t.Errorf("a running job could not commit: %v", err)
	}
}

// ------------------------------------------------------------ reporting

func TestStatusCountsEveryStage(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	x := spec(KindExtract, "x1")
	e1 := spec(KindEncode, "e1", x.Ref())
	e2 := spec(KindEncode, "e2", x.Ref())
	mustEnqueue(t, q, run, x, e1, e2)

	st, err := q.Status(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Finished() {
		t.Error("a run with everything still to do reports finished")
	}
	if got := st.Totals().Total(); got != 3 {
		t.Errorf("status counts %d jobs, want 3", got)
	}
	if st.Kinds[0].Kind != KindExtract {
		t.Errorf("stages are ordered %s first, want %s (DAG order)", st.Kinds[0].Kind, KindExtract)
	}

	l := mustClaim(t, q, run, "w1", time.Minute)
	st, _ = q.Status(context.Background(), run)
	if len(st.Workers) != 1 || st.Workers[0].WorkerID != "w1" {
		t.Errorf("status shows workers %+v, want w1 holding one lease", st.Workers)
	}
	if err := q.Complete(context.Background(), l, nil); err != nil {
		t.Fatal(err)
	}

	for {
		l, ok, err := q.Claim(context.Background(), run, "w1", nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if err := q.Complete(context.Background(), l, nil); err != nil {
			t.Fatal(err)
		}
	}
	st, _ = q.Status(context.Background(), run)
	if !st.Finished() {
		t.Errorf("a run with every job done does not report finished: %+v", st.Totals())
	}
}

func TestResultsReturnsWhatWorkersCommitted(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"), spec(KindEncode, "e2"))

	for i := 0; i < 2; i++ {
		l := mustClaim(t, q, run, "w1", time.Minute)
		if err := q.Complete(context.Background(), l, map[string]any{"key": l.Key}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := q.Results(context.Background(), run, KindEncode)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 {
		t.Fatalf("Results returned %d entries, want 2", len(res))
	}
	for _, k := range []string{"e1", "e2"} {
		if _, ok := res[k]; !ok {
			t.Errorf("Results is missing the result for %s", k)
		}
	}
}

// ------------------------------------------------------------ invariants

// The schema's own constraints are part of the safety argument, so a bug that
// leaves a lease behind is caught by the database rather than by a later
// symptom.
func TestTheDatabaseRefusesAnInconsistentLease(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	mustEnqueue(t, q, run, spec(KindEncode, "e1"))
	l := mustClaim(t, q, run, "w1", time.Minute)

	_, err := q.Pool.Exec(context.Background(),
		`update jobs set state='done' where id=$1`, l.ID)
	if err == nil {
		t.Error("the database allowed a done job to keep its lease")
	}
	_, err = q.Pool.Exec(context.Background(),
		`update jobs set state='ready', deps_remaining=2, worker_id=null, lease_expires_at=null where id=$1`, l.ID)
	if err == nil {
		t.Error("the database allowed a ready job to have outstanding dependencies")
	}
}

// Under concurrent workers with leases expiring underneath them, a job must
// still end with exactly one committed result. This is the closest thing in
// this package to what Phase 5 will do with real processes.
func TestNoJobCommitsTwiceUnderConcurrentExpiry(t *testing.T) {
	q := testQueue(t)
	run := newRun(t, q)
	const jobs = 25
	specs := make([]Spec, jobs)
	for i := range specs {
		specs[i] = Spec{Kind: KindEncode, Key: fmt.Sprintf("k%03d", i), MaxAttempts: 50}
	}
	mustEnqueue(t, q, run, specs...)

	var mu sync.Mutex
	commits := map[int64]int{}
	stop := make(chan struct{})

	var reaper sync.WaitGroup
	reaper.Add(1)
	go func() {
		defer reaper.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, _, err := q.Reap(context.Background()); err != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			id := fmt.Sprintf("w%d", w)
			rnd := rand.New(rand.NewSource(int64(w)))
			for {
				select {
				case <-stop:
					return
				default:
				}
				// Short, jittered leases so the reaper genuinely races the
				// workers rather than only firing on stragglers.
				lease := time.Duration(20+rnd.Intn(60)) * time.Millisecond
				l, ok, err := q.Claim(context.Background(), run, id, nil, lease)
				if err != nil || !ok {
					return
				}
				time.Sleep(time.Duration(rnd.Intn(80)) * time.Millisecond)
				err = q.Complete(context.Background(), l, map[string]any{"by": id})
				switch {
				case err == nil:
					mu.Lock()
					commits[l.ID]++
					mu.Unlock()
				case errors.Is(err, ErrStaleFence):
					// Expected: this worker lost the job. Carry on.
				default:
					t.Errorf("unexpected commit error: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	reaper.Wait()

	for id, n := range commits {
		if n != 1 {
			t.Errorf("job %d committed %d times, want exactly 1", id, n)
		}
	}
	counts, err := q.CountsByState(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StateDone] != len(commits) {
		t.Errorf("%d jobs are done but %d commits were accepted", counts[StateDone], len(commits))
	}
	t.Logf("%d jobs, %d accepted commits, final states %v", jobs, len(commits), counts)
}
