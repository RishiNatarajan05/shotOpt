package queue

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// KindStatus is one DAG stage's progress.
type KindStatus struct {
	Kind    string
	Pending int
	Ready   int
	Running int
	Done    int
	Dead    int
}

func (k KindStatus) Total() int { return k.Pending + k.Ready + k.Running + k.Done + k.Dead }

// Terminal counts jobs that will not change again.
func (k KindStatus) Terminal() int { return k.Done + k.Dead }

// Status is a whole run's progress, as of one instant.
type Status struct {
	RunID     string
	Source    string
	CreatedAt time.Time
	Kinds     []KindStatus
	Workers   []WorkerStatus
	DeadJobs  []DeadJob
	Oldest    time.Duration // age of the oldest running lease
}

// WorkerStatus is what one worker currently holds.
type WorkerStatus struct {
	WorkerID string
	Running  int
	Expires  time.Time
}

// DeadJob is a job that exhausted its attempts, kept for the status report
// because a silent dead job is the failure mode that wastes the most time.
type DeadJob struct {
	Kind     string
	Key      string
	Attempts int
	Error    string
}

// Totals rolls the per-kind counts into one.
func (s Status) Totals() KindStatus {
	var t KindStatus
	t.Kind = "total"
	for _, k := range s.Kinds {
		t.Pending += k.Pending
		t.Ready += k.Ready
		t.Running += k.Running
		t.Done += k.Done
		t.Dead += k.Dead
	}
	return t
}

// Finished reports whether every job has reached a terminal state. This is the
// condition `shotopt run` waits on, and the first invariant Phase 5 checks.
func (s Status) Finished() bool {
	t := s.Totals()
	return t.Total() > 0 && t.Pending == 0 && t.Ready == 0 && t.Running == 0
}

// kindOrder is DAG order, so a status table reads top to bottom as the work
// flows rather than alphabetically.
var kindOrder = map[string]int{
	KindExtract: 0, KindEncode: 1, KindScore: 2, KindOptimize: 3, KindPackage: 4,
}

// Status reads one run's progress.
//
// It is a single query over the jobs table and takes no locks, so polling it
// while the run is going does not slow the run down.
func (q *Queue) Status(ctx context.Context, runID string) (*Status, error) {
	st := &Status{RunID: runID}

	err := q.Pool.QueryRow(ctx,
		`select source, created_at from runs where id = $1`, runID).
		Scan(&st.Source, &st.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("run %q: %w", runID, err)
	}

	rows, err := q.Pool.Query(ctx, `
		select kind,
		       count(*) filter (where state = 'pending') as pending,
		       count(*) filter (where state = 'ready')   as ready,
		       count(*) filter (where state = 'running') as running,
		       count(*) filter (where state = 'done')    as done,
		       count(*) filter (where state = 'dead')    as dead
		from jobs where run_id = $1 group by kind`, runID)
	if err != nil {
		return nil, fmt.Errorf("status counts: %w", err)
	}
	for rows.Next() {
		var k KindStatus
		if err := rows.Scan(&k.Kind, &k.Pending, &k.Ready, &k.Running, &k.Done, &k.Dead); err != nil {
			rows.Close()
			return nil, err
		}
		st.Kinds = append(st.Kinds, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(st.Kinds, func(i, j int) bool {
		oi, iok := kindOrder[st.Kinds[i].Kind]
		oj, jok := kindOrder[st.Kinds[j].Kind]
		if iok && jok {
			return oi < oj
		}
		return st.Kinds[i].Kind < st.Kinds[j].Kind
	})

	wrows, err := q.Pool.Query(ctx, `
		select worker_id, count(*), max(lease_expires_at)
		from jobs where run_id = $1 and state = 'running' and worker_id is not null
		group by worker_id order by worker_id`, runID)
	if err != nil {
		return nil, fmt.Errorf("status workers: %w", err)
	}
	for wrows.Next() {
		var w WorkerStatus
		if err := wrows.Scan(&w.WorkerID, &w.Running, &w.Expires); err != nil {
			wrows.Close()
			return nil, err
		}
		st.Workers = append(st.Workers, w)
	}
	wrows.Close()
	if err := wrows.Err(); err != nil {
		return nil, err
	}

	drows, err := q.Pool.Query(ctx, `
		select kind, key, attempts, coalesce(error, '')
		from jobs where run_id = $1 and state = 'dead'
		order by kind, key limit 20`, runID)
	if err != nil {
		return nil, fmt.Errorf("status dead: %w", err)
	}
	for drows.Next() {
		var d DeadJob
		if err := drows.Scan(&d.Kind, &d.Key, &d.Attempts, &d.Error); err != nil {
			drows.Close()
			return nil, err
		}
		st.DeadJobs = append(st.DeadJobs, d)
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return nil, err
	}

	var oldest *time.Duration
	var secs *float64
	if err := q.Pool.QueryRow(ctx, `
		select extract(epoch from max(now() - (lease_expires_at - interval '0 second')))
		from jobs where run_id = $1 and state = 'running'`, runID).Scan(&secs); err == nil && secs != nil {
		d := time.Duration(*secs * float64(time.Second))
		oldest = &d
	}
	if oldest != nil {
		st.Oldest = *oldest
	}
	return st, nil
}

// Results returns every committed result for one kind, keyed by job key. The
// optimize stage uses it to gather what the score jobs produced.
func (q *Queue) Results(ctx context.Context, runID, kind string) (map[string][]byte, error) {
	rows, err := q.Pool.Query(ctx,
		`select key, result from jobs where run_id=$1 and kind=$2 and state='done'`, runID, kind)
	if err != nil {
		return nil, fmt.Errorf("results for %s: %w", kind, err)
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var k string
		var r []byte
		if err := rows.Scan(&k, &r); err != nil {
			return nil, err
		}
		out[k] = r
	}
	return out, rows.Err()
}

// CountsByState is a compact view used by tests and the chaos harness.
func (q *Queue) CountsByState(ctx context.Context, runID string) (map[string]int, error) {
	rows, err := q.Pool.Query(ctx,
		`select state, count(*) from jobs where run_id=$1 group by state`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}
