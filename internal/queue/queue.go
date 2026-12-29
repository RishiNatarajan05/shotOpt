// Package queue is the Postgres-backed job queue that replaces Phase 2's
// in-process worker pool.
//
// The queue makes three guarantees, and the tests in this package exist to
// check them rather than to exercise the happy path:
//
//   - At most one committed result per job. A worker whose lease expired
//     cannot commit, even if it wakes up holding a finished result.
//   - Every job reaches a terminal state. A job that exhausts its attempts
//     goes dead, and so do the jobs waiting on it, so nothing waits forever.
//   - A crash loses only the work in flight on that worker.
package queue

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

// Job states. A job is terminal in Done or Dead and in no other state.
const (
	StatePending = "pending"
	StateReady   = "ready"
	StateRunning = "running"
	StateDone    = "done"
	StateDead    = "dead"
)

// Job kinds, in DAG order.
//
// Phase 2 ran encode and score as one unit. They are separate here because
// scoring was measured at 51% of the search's wall time (DESIGN.md section 7),
// so leaving it welded to encoding would cap what distributing the work can
// buy.
const (
	KindExtract  = "extract"
	KindEncode   = "encode"
	KindScore    = "score"
	KindOptimize = "optimize"
	KindPackage  = "package"
)

// ErrStaleFence is returned when a worker tries to commit a job it no longer
// holds. It is an expected outcome under chaos, not a failure of the system:
// it means the fencing worked.
var ErrStaleFence = errors.New("stale fence: this job was reassigned")

// Queue is a handle on the job tables.
type Queue struct {
	Pool *pgxpool.Pool

	// Now is the clock, injectable so lease expiry can be tested without
	// sleeping. Postgres's now() is still the authority for anything the
	// database decides on its own; this is for what Go computes.
	Now func() time.Time
}

// Open connects and verifies the connection. It does not migrate.
func Open(ctx context.Context, url string) (*Queue, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Queue{Pool: pool, Now: time.Now}, nil
}

func (q *Queue) Close() {
	if q.Pool != nil {
		q.Pool.Close()
	}
}

func (q *Queue) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

// Migrate applies the schema. Every statement is idempotent, so this is safe
// to run on every start rather than tracked as a migration history, which this
// project is too small to need.
func (q *Queue) Migrate(ctx context.Context) error {
	if _, err := q.Pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// Reset drops everything. Used by tests and by `shotopt run -fresh`.
func (q *Queue) Reset(ctx context.Context) error {
	_, err := q.Pool.Exec(ctx, `drop table if exists job_commits, job_deps, jobs, runs cascade`)
	if err != nil {
		return fmt.Errorf("reset: %w", err)
	}
	return q.Migrate(ctx)
}

// Spec describes one job to enqueue. Deps names other jobs in the same batch
// by their Ref, so a caller can build the DAG without knowing database ids.
type Spec struct {
	Kind        string
	Key         string
	Payload     any
	Deps        []string
	MaxAttempts int
}

// Ref is a job's identity within a run: the pair that the unique constraint
// covers.
func (s Spec) Ref() string { return s.Kind + "/" + s.Key }

// EnsureRun creates the run row if it is not already there.
func (q *Queue) EnsureRun(ctx context.Context, runID, source, configKey string) error {
	_, err := q.Pool.Exec(ctx, `
		insert into runs (id, source, config_key) values ($1, $2, $3)
		on conflict (id) do nothing`, runID, source, configKey)
	if err != nil {
		return fmt.Errorf("ensure run: %w", err)
	}
	return nil
}

// Enqueue inserts a batch of jobs and their edges in one transaction.
//
// It is idempotent: re-enqueueing a plan that is already present inserts
// nothing and disturbs no running job. That is what lets a scheduler be
// restarted mid-run without a bespoke recovery path.
//
// Jobs are inserted pending, then promoted to ready if they have no
// outstanding dependency. Doing it in that order means a job is never visible
// as claimable before its edges exist, which would let a worker start it too
// early.
func (q *Queue) Enqueue(ctx context.Context, runID string, specs []Spec) (inserted int, err error) {
	if len(specs) == 0 {
		return 0, nil
	}
	byRef := make(map[string]Spec, len(specs))
	for _, s := range specs {
		if s.Kind == "" || s.Key == "" {
			return 0, fmt.Errorf("job with empty kind or key: %+v", s)
		}
		if _, dup := byRef[s.Ref()]; dup {
			return 0, fmt.Errorf("duplicate job %s in the same batch", s.Ref())
		}
		byRef[s.Ref()] = s
	}
	for _, s := range specs {
		for _, d := range s.Deps {
			if _, ok := byRef[d]; !ok {
				return 0, fmt.Errorf("job %s depends on %s, which is not in the batch", s.Ref(), d)
			}
		}
	}

	tx, err := q.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ids := make(map[string]int64, len(specs))
	for _, s := range specs {
		payload := s.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		max := s.MaxAttempts
		if max < 1 {
			max = 1
		}
		var id int64
		err := tx.QueryRow(ctx, `
			insert into jobs (run_id, kind, key, state, max_attempts, payload)
			values ($1, $2, $3, 'pending', $4, $5)
			on conflict (run_id, kind, key) do nothing
			returning id`, runID, s.Kind, s.Key, max, payload).Scan(&id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// Already present from an earlier enqueue. Look up its id so that
			// edges from new jobs can still point at it, but leave its state
			// alone: it may be running right now.
			if err := tx.QueryRow(ctx,
				`select id from jobs where run_id=$1 and kind=$2 and key=$3`,
				runID, s.Kind, s.Key).Scan(&id); err != nil {
				return 0, fmt.Errorf("look up existing job %s: %w", s.Ref(), err)
			}
			ids[s.Ref()] = id
			continue
		case err != nil:
			return 0, fmt.Errorf("insert job %s: %w", s.Ref(), err)
		}
		ids[s.Ref()] = id
		inserted++
	}

	for _, s := range specs {
		for _, d := range s.Deps {
			if _, err := tx.Exec(ctx, `
				insert into job_deps (job_id, depends_on) values ($1, $2)
				on conflict do nothing`, ids[s.Ref()], ids[d]); err != nil {
				return 0, fmt.Errorf("insert edge %s -> %s: %w", s.Ref(), d, err)
			}
		}
	}

	// Count only dependencies that have not already finished. A plan enqueued
	// on top of a half-finished run must not wait on jobs that are already
	// done, or the run would deadlock on its own history.
	if _, err := tx.Exec(ctx, `
		update jobs j set
			deps_remaining = sub.n,
			state = case when sub.n = 0 then 'ready' else 'pending' end
		from (
			select j2.id, count(d.depends_on) filter (
				where dep.state not in ('done')
			) as n
			from jobs j2
			left join job_deps d on d.job_id = j2.id
			left join jobs dep on dep.id = d.depends_on
			where j2.run_id = $1
			group by j2.id
		) sub
		where j.id = sub.id and j.state in ('pending', 'ready')`, runID); err != nil {
		return 0, fmt.Errorf("resolve dependencies: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return inserted, nil
}

// Lease is a claimed job. The Fence is the authority to commit it: a worker
// presents it on every heartbeat and on the final write, and loses the job the
// moment the queue issues a higher one.
type Lease struct {
	ID       int64
	RunID    string
	Kind     string
	Key      string
	Payload  []byte
	Attempt  int
	Fence    int64
	WorkerID string
	Expires  time.Time
}

// Claim takes the oldest claimable job, skipping any row another worker has
// locked.
//
// FOR UPDATE SKIP LOCKED is what makes this scale: two workers claiming at the
// same instant take different rows instead of one waiting for the other. The
// alternative, a lock or a counter, would serialise exactly the operation that
// has to be concurrent.
//
// kinds restricts what this worker will take; empty means anything.
func (q *Queue) Claim(ctx context.Context, runID, workerID string, kinds []string, lease time.Duration) (*Lease, bool, error) {
	if lease <= 0 {
		return nil, false, fmt.Errorf("lease duration must be positive, got %s", lease)
	}
	var l Lease
	err := q.Pool.QueryRow(ctx, `
		with candidate as (
			select id from jobs
			where run_id = $1
			  and state = 'ready'
			  and run_after <= now()
			  and ($2::text[] is null or kind = any($2))
			order by run_after, id
			for update skip locked
			limit 1
		)
		update jobs j set
			state            = 'running',
			worker_id        = $3,
			attempts         = j.attempts + 1,
			fence            = j.fence + 1,
			lease_expires_at = now() + $4::interval,
			updated_at       = now()
		from candidate c
		where j.id = c.id
		returning j.id, j.run_id, j.kind, j.key, j.payload, j.attempts, j.fence, j.lease_expires_at`,
		runID, nullableKinds(kinds), workerID, lease.String(),
	).Scan(&l.ID, &l.RunID, &l.Kind, &l.Key, &l.Payload, &l.Attempt, &l.Fence, &l.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("claim: %w", err)
	}
	l.WorkerID = workerID
	return &l, true, nil
}

func nullableKinds(kinds []string) any {
	if len(kinds) == 0 {
		return nil
	}
	return kinds
}

// Heartbeat extends a lease, and fails if the job has moved on.
//
// A worker that cannot renew has lost the job. It must stop work rather than
// finish and commit, because its result would be the second one.
func (q *Queue) Heartbeat(ctx context.Context, l *Lease, lease time.Duration) error {
	tag, err := q.Pool.Exec(ctx, `
		update jobs set lease_expires_at = now() + $1::interval, updated_at = now()
		where id = $2 and fence = $3 and state = 'running'`,
		lease.String(), l.ID, l.Fence)
	if err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleFence
	}
	l.Expires = q.now().Add(lease)
	return nil
}

// Complete commits a result and releases every job that was waiting on it.
//
// The fence check and the dependent promotion happen in one transaction, so a
// dependent can never become ready on the strength of a result that was
// rejected.
func (q *Queue) Complete(ctx context.Context, l *Lease, result any) error {
	if result == nil {
		result = map[string]any{}
	}
	tx, err := q.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		update jobs set
			state = 'done', result = $1, error = null,
			worker_id = null, lease_expires_at = null, updated_at = now()
		where id = $2 and fence = $3 and state = 'running'`, result, l.ID, l.Fence)
	if err != nil {
		return fmt.Errorf("complete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleFence
	}

	if err := recordCommit(ctx, tx, l, "done"); err != nil {
		return err
	}
	if err := promoteDependents(ctx, tx, l.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// recordCommit appends to the audit trail, in the caller's transaction.
//
// It is deliberately not tolerant of a conflict: the unique index allows one
// 'done' row per job, so a second accepted completion aborts the transaction
// here rather than overwriting a result. The fence check above should make
// that unreachable; this is what turns "should" into "cannot".
func recordCommit(ctx context.Context, tx pgx.Tx, l *Lease, outcome string) error {
	_, err := tx.Exec(ctx, `
		insert into job_commits (job_id, run_id, fence, worker_id, attempt, outcome)
		values ($1, $2, $3, $4, $5, $6)`,
		l.ID, l.RunID, l.Fence, l.WorkerID, l.Attempt, outcome)
	if err != nil {
		return fmt.Errorf("record %s commit for job %d: %w", outcome, l.ID, err)
	}
	return nil
}

// promoteDependents decrements the waiting count of everything downstream and
// makes ready whatever has nothing left to wait for.
func promoteDependents(ctx context.Context, tx pgx.Tx, doneID int64) error {
	_, err := tx.Exec(ctx, `
		update jobs j set
			deps_remaining = greatest(j.deps_remaining - 1, 0),
			state = case
				when j.state = 'pending' and j.deps_remaining - 1 <= 0 then 'ready'
				else j.state
			end,
			updated_at = now()
		from job_deps d
		where d.depends_on = $1 and j.id = d.job_id and j.state = 'pending'`, doneID)
	if err != nil {
		return fmt.Errorf("promote dependents of %d: %w", doneID, err)
	}
	return nil
}

// Fail records an attempt that did not succeed.
//
// Under the retry limit the job goes back to ready behind a backoff. At the
// limit it goes dead, and so does everything downstream of it: a job whose
// input will never exist must not sit pending forever, because "every job
// reaches a terminal state" is the invariant Phase 5 checks.
func (q *Queue) Fail(ctx context.Context, l *Lease, cause error, backoff time.Duration) (dead bool, err error) {
	tx, err := q.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	var state string
	err = tx.QueryRow(ctx, `
		update jobs set
			state = case when attempts >= max_attempts then 'dead' else 'ready' end,
			error = $1,
			worker_id = null,
			lease_expires_at = null,
			run_after = now() + $2::interval,
			updated_at = now()
		where id = $3 and fence = $4 and state = 'running'
		returning state`, msg, backoff.String(), l.ID, l.Fence).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrStaleFence
	}
	if err != nil {
		return false, fmt.Errorf("fail: %w", err)
	}

	outcome := "failed"
	if state == StateDead {
		outcome = "dead"
	}
	if err := recordCommit(ctx, tx, l, outcome); err != nil {
		return false, err
	}

	if state == StateDead {
		if err := killDownstream(ctx, tx, l.ID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return state == StateDead, nil
}

// killDownstream marks every job transitively downstream of a dead job dead.
//
// A running dependent is left alone: it already has its input, so it may well
// succeed, and killing it would create exactly the stale-result race the fence
// exists to prevent.
func killDownstream(ctx context.Context, tx pgx.Tx, deadID int64) error {
	_, err := tx.Exec(ctx, `
		with recursive downstream as (
			select d.job_id as id from job_deps d where d.depends_on = $1
			union
			select d.job_id from job_deps d join downstream x on d.depends_on = x.id
		)
		update jobs j set
			state = 'dead',
			error = coalesce(j.error, 'dependency failed'),
			worker_id = null,
			lease_expires_at = null,
			updated_at = now()
		from downstream x
		where j.id = x.id and j.state in ('pending', 'ready')`, deadID)
	if err != nil {
		return fmt.Errorf("kill downstream of %d: %w", deadID, err)
	}
	return nil
}

// Reap returns jobs whose lease has expired to the queue.
//
// The fence bump is the point of this function. The job becomes claimable by
// someone else, and the worker that lost it is now holding a fence one lower
// than the row, so its commit will be refused. A worker that was merely slow
// and is still alive discovers this at its next heartbeat.
//
// Returns how many were requeued and how many were declared dead.
func (q *Queue) Reap(ctx context.Context) (requeued, dead int, err error) {
	tx, err := q.Pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		update jobs set
			state = case when attempts >= max_attempts then 'dead' else 'ready' end,
			fence = fence + 1,
			worker_id = null,
			lease_expires_at = null,
			error = 'lease expired',
			run_after = now(),
			updated_at = now()
		where state = 'running' and lease_expires_at < now()
		returning id, state`)
	if err != nil {
		return 0, 0, fmt.Errorf("reap: %w", err)
	}
	var deadIDs []int64
	for rows.Next() {
		var id int64
		var state string
		if err := rows.Scan(&id, &state); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if state == StateDead {
			deadIDs = append(deadIDs, id)
			dead++
		} else {
			requeued++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	for _, id := range deadIDs {
		if err := killDownstream(ctx, tx, id); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return requeued, dead, nil
}

// Backoff is capped exponential with jitter.
//
// Jitter matters here because a Postgres restart fails every in-flight job at
// once; without it they would all retry in the same instant and do it again.
func Backoff(attempt int, base, cap time.Duration, rnd *rand.Rand) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if base <= 0 {
		base = time.Second
	}
	// Exponent is clamped before the shift so a large attempt count cannot
	// overflow the duration into something negative.
	exp := math.Min(float64(attempt-1), 20)
	d := time.Duration(float64(base) * math.Pow(2, exp))
	if cap > 0 && (d > cap || d <= 0) {
		d = cap
	}
	if rnd != nil {
		d = time.Duration(float64(d) * (0.5 + 0.5*rnd.Float64()))
	}
	return d
}

// IsUnavailable reports whether an error means the queue could not be reached,
// as opposed to the queue having answered and said no.
//
// The distinction decides whether a worker may retry. A connection refused
// while Postgres restarts is transient and retrying is correct; a constraint
// violation or a syntax error is the database answering, and retrying it would
// loop forever on a bug.
//
// Postgres answers during its own shutdown and startup with a handful of codes
// that mean "not now" rather than "not ever", so those count as unavailable
// too. Anything else that carries a SQLSTATE came from a server that was
// reachable and is therefore a real answer.
//
// Phase 5 added this. Before it, a worker treated an unreachable queue as
// fatal: an eight-second Postgres outage made every worker exit at its next
// claim and left the run with no one to finish it. See DESIGN.md D52.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrStaleFence) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P01", // admin_shutdown: the server is going down under us
			"57P02", // crash_shutdown
			"57P03", // cannot_connect_now: still starting up
			"08000", // connection_exception
			"08003", // connection_does_not_exist
			"08006", // connection_failure
			"08001", // sqlclient_unable_to_establish_sqlconnection
			"08004", // sqlserver_rejected_establishment_of_sqlconnection
			"53300": // too_many_connections
			return true
		}
		// The server was reachable and gave a real answer.
		return false
	}
	// No SQLSTATE: a dial failure, a reset socket, an EOF mid-query. Those
	// are all the pool failing to reach a server.
	return true
}
