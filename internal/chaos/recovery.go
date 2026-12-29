// Recovery measurement: how long a killed worker's jobs took to come back,
// and what bounds that number.
//
// The bound is the reason this is its own file. A recovery time on its own is
// uncheckable -- it is just a number the harness printed. Paired with the
// lease the dead worker had left and with any time the database was
// unreachable, it becomes a number that either follows from the settings or
// does not, and a batch can say which.

package chaos

import (
	"context"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// RecoverySample is one measured recovery together with what bounds it.
//
// The bound is per sample, not per batch. A killed worker is noticed when its
// lease expires, so recovery is however much of that lease was left plus up to
// one reap interval. How much was left is usually close to a full lease, but
// after a database outage a worker may have been unable to heartbeat, and then
// the lease is nearly or already expired when the kill lands -- which is why
// one early run showed a 6.2 s recovery against a lease of 15 s. Carrying the
// remaining lease with each sample explains those instead of filing them as
// anomalies.
type RecoverySample struct {
	Recovery  time.Duration `json:"recovery_ns"`
	LeaseLeft time.Duration `json:"lease_left_ns"`
	// OutageOverlap is time inside the recovery window during which the
	// database was down, so no reaper could run. It widens the bound,
	// because it is time the system could not have done anything.
	OutageOverlap time.Duration `json:"outage_overlap_ns"`
}

// InBound reports whether the sample falls where the settings say it must.
//
// The job is reaped at the first reaper tick after its lease expires, and
// ticks come one reap interval apart, so the floor is the lease that was left
// and the ceiling is that plus one interval. A lease that had already expired
// when the worker died -- which happens when the worker could not heartbeat --
// clamps to zero at both ends: the reaper takes it at its next tick, so the
// wait is between nothing and one interval, not a negative amount of time.
//
// A database outage inside the window costs its own length plus ONE MORE reap
// interval. The reaper ticks on a fixed ticker whether or not the database is
// reachable, so every tick during an outage fails, and only the first tick
// after the database returns can do the work. That is an extra interval, not
// an extra instant.
//
// Getting this wrong is how it was found. The first version added the outage
// once and assumed the reaper resumed immediately. Seed 11 of the twenty-run
// batch then reported 29.10 s against a 27.02 s ceiling: w4 was killed with
// 14.46 s of lease left, its lease expired at about 64.3 s, and the outage
// began at 67.4 s -- 3.1 s later, which is less than the 3.75 s tick interval,
// so the reaper had not yet had a tick to notice. Postgres returned at 76.2 s
// and the job was reclaimed shortly after. The behaviour was correct; the
// ceiling was short by exactly the interval this term adds.
func (s RecoverySample) InBound(reap time.Duration) bool {
	lo := s.LeaseLeft
	if lo < 0 {
		lo = 0
	}
	hi := lo + reap + s.OutageOverlap
	if s.OutageOverlap > 0 {
		hi += reap
	}
	return s.Recovery >= lo && s.Recovery <= hi
}

// RecoverySamples returns the measured recoveries of kills that actually
// caught a lease. Those are the only ones the distribution should include: a
// kill that hit an idle worker measures scheduling luck, not recovery.
func (r Result) RecoverySamples() []RecoverySample {
	var out []RecoverySample
	for _, f := range r.Faults {
		if f.Fired && f.Fault.Kind == FaultKill && f.HeldAtFault > 0 && f.Recovered {
			out = append(out, RecoverySample{
				Recovery:      f.Recovery,
				LeaseLeft:     f.LeaseLeftAtFault,
				OutageOverlap: f.OutageOverlap,
			})
		}
	}
	return out
}

// Recoveries returns just the times, for a compact one-line report.
func (r Result) Recoveries() []time.Duration {
	samples := r.RecoverySamples()
	out := make([]time.Duration, 0, len(samples))
	for _, s := range samples {
		out = append(out, s.Recovery)
	}
	return out
}

// soonestExpiry is how long the nearest of these leases has left to run.
// Negative when a lease has already expired, which happens when a worker was
// unable to heartbeat -- during a database outage, for instance.
func soonestExpiry(held []queue.HeldLease) time.Duration {
	if len(held) == 0 {
		return 0
	}
	soonest := held[0].Expires
	for _, h := range held[1:] {
		if h.Expires.Before(soonest) {
			soonest = h.Expires
		}
	}
	return time.Until(soonest)
}

// outageWindow is a period during which Postgres was unreachable. End is zero
// while the outage is still in progress.
type outageWindow struct {
	Start time.Time
	End   time.Time
}

// beginOutage records the start of an outage and returns a function that
// records its end.
func (d *Driver) beginOutage() func() {
	d.outageMu.Lock()
	d.outages = append(d.outages, outageWindow{Start: time.Now()})
	i := len(d.outages) - 1
	d.outageMu.Unlock()
	return func() {
		d.outageMu.Lock()
		d.outages[i].End = time.Now()
		d.outageMu.Unlock()
	}
}

// outageOverlap is how much of [from, to] fell inside a database outage.
//
// An outage still in progress is treated as running up to `to`, which is the
// only honest reading: it has not ended yet, so every moment of the window
// after it started was spent unable to reach the queue.
func (d *Driver) outageOverlap(from, to time.Time) time.Duration {
	d.outageMu.Lock()
	defer d.outageMu.Unlock()

	var total time.Duration
	for _, w := range d.outages {
		end := w.End
		if end.IsZero() || end.After(to) {
			end = to
		}
		start := w.Start
		if start.Before(from) {
			start = from
		}
		if d := end.Sub(start); d > 0 {
			total += d
		}
	}
	return total
}

// awaitRecovery polls until none of the sampled leases is still held at the
// fence it was sampled at.
//
// Polling rather than listening is the honest choice here: it reports the
// recovery the system actually delivers, including the reaper's own tick
// interval, instead of the instant the row changed. The sampling interval is
// the measurement's resolution and is reported with the numbers.
func (d *Driver) awaitRecovery(ctx context.Context, held []queue.HeldLease, at time.Time) (time.Duration, bool) {
	deadline := time.Now().Add(d.RecoveryTimeout)
	t := time.NewTicker(d.PollInterval)
	defer t.Stop()
	for {
		n, err := d.Q.StillHeldAt(ctx, held)
		if err == nil && n == 0 {
			return time.Since(at), true
		}
		if time.Now().After(deadline) {
			return time.Since(at), false
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return time.Since(at), false
		}
	}
}
