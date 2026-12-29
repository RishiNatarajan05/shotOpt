package queue

import (
	"context"
	"fmt"
	"time"
)

// This file holds the queries Phase 5's invariant checks run against a
// finished run. They are read-only and take no locks, so they are safe to run
// against a run that is still in progress -- the chaos driver does exactly
// that while timing recovery.

// JobState is one row of the jobs table, reduced to what an invariant check
// needs to say which job broke and why.
type JobState struct {
	ID       int64
	Kind     string
	Key      string
	State    string
	Attempts int
	Fence    int64
	WorkerID string
	Error    string
}

func (j JobState) Ref() string { return j.Kind + "/" + j.Key }

// NonTerminal returns every job that is neither done nor dead.
//
// Invariant 1 of Phase 5 -- "every job reaches a terminal state" -- is the
// claim that this is empty once the workers have exited. A hang shows up here
// as a job stuck in running or ready; a dependency that was never released
// shows up as one stuck in pending.
func (q *Queue) NonTerminal(ctx context.Context, runID string) ([]JobState, error) {
	rows, err := q.Pool.Query(ctx, `
		select id, kind, key, state, attempts, fence,
		       coalesce(worker_id, ''), coalesce(error, '')
		from jobs
		where run_id = $1 and state not in ('done', 'dead')
		order by kind, key`, runID)
	if err != nil {
		return nil, fmt.Errorf("non-terminal jobs: %w", err)
	}
	defer rows.Close()

	var out []JobState
	for rows.Next() {
		var j JobState
		if err := rows.Scan(&j.ID, &j.Kind, &j.Key, &j.State, &j.Attempts, &j.Fence, &j.WorkerID, &j.Error); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// DoubleCommits returns jobs with more than one accepted completion.
//
// Invariant 2. The unique index on job_commits means a second completion
// aborts its own transaction, so a non-empty result here would mean the index
// is missing rather than that the fence failed -- which is worth catching too,
// because a schema that silently lost the index would make every later run's
// evidence worthless.
func (q *Queue) DoubleCommits(ctx context.Context, runID string) (map[int64]int, error) {
	rows, err := q.Pool.Query(ctx, `
		select job_id, count(*) from job_commits
		where run_id = $1 and outcome = 'done'
		group by job_id having count(*) > 1`, runID)
	if err != nil {
		return nil, fmt.Errorf("double commits: %w", err)
	}
	defer rows.Close()

	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// CommitTrail counts the audit rows of a run by outcome.
//
// The interesting number is 'failed': it is how many attempts the run lost to
// the faults that were injected, and it is what separates a chaos run that
// actually hurt from one where the kills happened to miss.
func (q *Queue) CommitTrail(ctx context.Context, runID string) (map[string]int, error) {
	rows, err := q.Pool.Query(ctx, `
		select outcome, count(*) from job_commits where run_id = $1 group by outcome`, runID)
	if err != nil {
		return nil, fmt.Errorf("commit trail: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var outcome string
		var n int
		if err := rows.Scan(&outcome, &n); err != nil {
			return nil, err
		}
		out[outcome] = n
	}
	return out, rows.Err()
}

// HeldLease is a lease a particular worker holds right now.
type HeldLease struct {
	ID      int64
	Fence   int64
	Expires time.Time
}

// LeasesHeldBy returns the jobs a worker currently has leased.
//
// This is how recovery is timed: sample it the instant before a worker is
// killed, then poll until every one of those jobs has either moved to another
// worker or left the running state. The gap is the recovery time, and it is
// measured rather than inferred from the lease setting.
func (q *Queue) LeasesHeldBy(ctx context.Context, runID, workerID string) ([]HeldLease, error) {
	rows, err := q.Pool.Query(ctx, `
		select id, fence, lease_expires_at from jobs
		where run_id = $1 and state = 'running' and worker_id = $2
		order by id`, runID, workerID)
	if err != nil {
		return nil, fmt.Errorf("leases held by %s: %w", workerID, err)
	}
	defer rows.Close()

	var out []HeldLease
	for rows.Next() {
		var h HeldLease
		if err := rows.Scan(&h.ID, &h.Fence, &h.Expires); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// StillHeldAt reports which of the given jobs are still leased at the fence
// they were leased at when they were sampled.
//
// A job counts as recovered once it has moved on from that fence, whatever it
// moved to: reaped back to ready, claimed by someone else, finished, or dead.
// Keying on the fence rather than on the worker id matters, because a job can
// be reclaimed by the same worker id after a restart.
func (q *Queue) StillHeldAt(ctx context.Context, held []HeldLease) (int, error) {
	if len(held) == 0 {
		return 0, nil
	}
	ids := make([]int64, len(held))
	fences := make([]int64, len(held))
	for i, h := range held {
		ids[i] = h.ID
		fences[i] = h.Fence
	}
	var n int
	err := q.Pool.QueryRow(ctx, `
		select count(*) from jobs j
		join unnest($1::bigint[], $2::bigint[]) as s(id, fence) on j.id = s.id
		where j.state = 'running' and j.fence = s.fence`, ids, fences).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("check held leases: %w", err)
	}
	return n, nil
}
