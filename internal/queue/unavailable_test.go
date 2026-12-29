package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// IsUnavailable decides whether a worker may retry a queue call. Getting it
// wrong in either direction is bad in a different way: too strict and a brief
// Postgres restart kills the whole worker pool, which is the bug Phase 5
// found; too loose and a worker retries a constraint violation for its whole
// grace period instead of failing the job.
//
// No Postgres needed -- these are all errors constructed by hand, which is
// the point: the predicate must be decidable from the error alone.

func TestAnUnreachableServerIsRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"connection refused while postgres restarts",
			&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{"socket reset mid-query",
			&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		{"server closed the connection", io.ErrUnexpectedEOF},
		{"connection closed under a wrapped error",
			fmt.Errorf("claim: %w", io.ErrUnexpectedEOF)},
		{"pool exhausted with a dial failure beneath it",
			fmt.Errorf("heartbeat: %w", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH})},
		// Postgres answers during its own shutdown and startup with codes
		// that mean "not now", not "not ever".
		{"admin shutdown", &pgconn.PgError{Code: "57P01", Message: "terminating connection due to administrator command"}},
		{"crash shutdown", &pgconn.PgError{Code: "57P02"}},
		{"still starting up", &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}},
		{"connection failure", &pgconn.PgError{Code: "08006"}},
		{"too many connections", &pgconn.PgError{Code: "53300"}},
		{"wrapped admin shutdown",
			fmt.Errorf("reap: %w", &pgconn.PgError{Code: "57P01"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !IsUnavailable(c.err) {
				t.Errorf("IsUnavailable(%v) = false; a worker would exit instead of waiting it out", c.err)
			}
		})
	}
}

func TestAnAnswerFromTheServerIsNotRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		// The whole point of the audit index: a second completion must fail
		// loudly, not be retried until the grace period runs out.
		{"unique violation", &pgconn.PgError{Code: "23505", ConstraintName: "job_commits_one_done_per_job"}},
		{"check violation", &pgconn.PgError{Code: "23514", ConstraintName: "jobs_lease_consistent"}},
		{"foreign key violation", &pgconn.PgError{Code: "23503"}},
		{"syntax error", &pgconn.PgError{Code: "42601"}},
		{"undefined table", &pgconn.PgError{Code: "42P01"}},
		{"serialization failure", &pgconn.PgError{Code: "40001"}},
		{"wrapped unique violation",
			fmt.Errorf("complete: %w", &pgconn.PgError{Code: "23505"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if IsUnavailable(c.err) {
				t.Errorf("IsUnavailable(%v) = true; a worker would retry a bug for its whole grace period", c.err)
			}
		})
	}
}

// A lost lease is the system working as designed, not an outage. Retrying it
// would have the worker try to commit a result that was already reassigned.
func TestAStaleFenceIsNotRetryable(t *testing.T) {
	if IsUnavailable(ErrStaleFence) {
		t.Error("ErrStaleFence reported as unavailable")
	}
	if IsUnavailable(fmt.Errorf("commit: %w", ErrStaleFence)) {
		t.Error("a wrapped ErrStaleFence reported as unavailable")
	}
}

// A cancelled context means the operator stopped the worker. Retrying would
// ignore a shutdown.
func TestACancelledContextIsNotRetryable(t *testing.T) {
	for _, err := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		fmt.Errorf("claim: %w", context.Canceled),
		fmt.Errorf("reap: %w", context.DeadlineExceeded),
	} {
		if IsUnavailable(err) {
			t.Errorf("IsUnavailable(%v) = true", err)
		}
	}
}

func TestNoErrorIsNotAnOutage(t *testing.T) {
	if IsUnavailable(nil) {
		t.Error("IsUnavailable(nil) = true")
	}
}

// pgx.ErrNoRows carries no SQLSTATE, so the fallback would call it an outage.
// In this package every call site converts it to a real value or to
// ErrStaleFence before a worker sees it, so this test pins the behaviour and
// documents why it is not a problem rather than claiming it is handled.
func TestErrNoRowsIsClassifiedByTheFallbackAndNeverReachesAWorker(t *testing.T) {
	if !IsUnavailable(pgx.ErrNoRows) {
		t.Skip("pgx.ErrNoRows is no longer classified by the fallback; this test can be removed")
	}
	t.Log("pgx.ErrNoRows has no SQLSTATE and so falls through to the retryable branch; " +
		"Claim turns it into (nil, false, nil) and Fail turns it into ErrStaleFence, " +
		"so no worker ever passes it to IsUnavailable")
}

// A bare error with no structure at all is treated as an outage. That is the
// deliberate default: the cost of waiting out something that was not an
// outage is a bounded delay, and the cost of exiting on something that was is
// a run with no workers left.
func TestAnUnrecognisedErrorIsTreatedAsAnOutage(t *testing.T) {
	if !IsUnavailable(errors.New("something went wrong")) {
		t.Error("an unstructured error was treated as a final answer")
	}
}
