// Fault injection: firing a scheduled plan at a running pool of workers.
//
// The rule this file exists to keep is that the thing doing the breaking must
// not share a dependency with the thing being broken. Sampling the queue to
// time a recovery is allowed to fail; sending the signal is not allowed to
// depend on it.

package chaos

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// injectFaults fires every scheduled fault on its own timer.
//
// One goroutine per fault, rather than one loop that sleeps to each in turn.
// The sequential version was wrong in a way that was easy to miss: a fault
// that blocks -- a database outage holds the container down for seconds --
// delayed every fault after it, so a kill scheduled for 39s actually landed
// at 46s while the log still said 39s. Faults are drawn independently and
// must fire independently.
//
// If the workers all exit before a fault is due it is recorded as not fired.
// That is information rather than an error: it says the workload was too
// short for the fault window.
func (d *Driver) injectFaults(ctx context.Context, plan Plan, procs []*workerProc, started time.Time, allDone <-chan struct{}) []FaultOutcome {
	out := make([]FaultOutcome, len(plan.Faults))
	var wg sync.WaitGroup
	for i, f := range plan.Faults {
		wg.Add(1)
		go func(i int, f Fault) {
			defer wg.Done()
			out[i] = FaultOutcome{Fault: f}

			if wait := time.Until(started.Add(f.At)); wait > 0 {
				t := time.NewTimer(wait)
				defer t.Stop()
				select {
				case <-t.C:
				case <-allDone:
					return
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-allDone:
				return
			case <-ctx.Done():
				return
			default:
			}
			o := d.inject(ctx, f, procs)
			if o.Fired {
				o.FiredAt = time.Since(started)
			}
			out[i] = o
		}(i, f)
	}
	wg.Wait()
	return out
}

func (d *Driver) inject(ctx context.Context, f Fault, procs []*workerProc) FaultOutcome {
	o := FaultOutcome{Fault: f, Fired: true}
	switch f.Kind {
	case FaultKill:
		p := procs[f.Worker-1]

		// Sampling the victim's leases is best-effort, and the kill happens
		// whether or not it works.
		//
		// It used to be fatal, and that was a bug in the harness rather than
		// in the system: a kill scheduled inside a database outage found
		// LeasesHeldBy unreachable, returned early, and never killed the
		// worker at all. The fault silently did not happen while the report
		// counted it as fired. An injector that cannot inject when the
		// database is down is useless precisely when the test is hardest.
		held, err := d.Q.LeasesHeldBy(ctx, d.RunID, p.id)
		if err != nil {
			o.SampleErr = err.Error()
			d.logf("  %6.1fs could not read %s's leases before killing it (%v); "+
				"killing anyway, recovery not measurable\n", d.elapsed(time.Now()), p.id, err)
			held = nil
		} else {
			o.HeldAtFault = len(held)
			o.LeaseLeftAtFault = soonestExpiry(held)
		}
		p.mu.Lock()
		p.killed = true
		p.mu.Unlock()
		at := time.Now()
		if err := killGroup(p.cmd); err != nil {
			o.Err = err
			o.ErrText = err.Error()
			return o
		}
		if o.SampleErr == "" {
			d.logf("  %6.1fs SIGKILL %s, holding %d lease(s) with %.1fs left\n",
				d.elapsed(at), p.id, len(held), o.LeaseLeftAtFault.Seconds())
		} else {
			d.logf("  %6.1fs SIGKILL %s\n", d.elapsed(at), p.id)
		}
		if len(held) == 0 {
			// Either it was genuinely idle, or its leases could not be read.
			// Neither yields a recovery sample; RecoverySamples filters on
			// HeldAtFault for exactly this reason.
			o.Recovered = true
			return o
		}
		o.Recovery, o.Recovered = d.awaitRecovery(ctx, held, at)
		o.OutageOverlap = d.outageOverlap(at, at.Add(o.Recovery))
		if o.Recovered {
			if o.OutageOverlap > 0 {
				d.logf("  %6.1fs %s recovered in %.2fs, of which %.2fs with postgres down\n",
					d.elapsed(at), p.id, o.Recovery.Seconds(), o.OutageOverlap.Seconds())
			} else {
				d.logf("  %6.1fs %s recovered in %.2fs\n", d.elapsed(at), p.id, o.Recovery.Seconds())
			}
		} else {
			d.logf("  %6.1fs %s NOT recovered within %s\n", d.elapsed(at), p.id, d.RecoveryTimeout)
		}

	case FaultPause:
		p := procs[f.Worker-1]
		held, err := d.Q.LeasesHeldBy(ctx, d.RunID, p.id)
		if err == nil {
			o.HeldAtFault = len(held)
		} else {
			o.SampleErr = err.Error()
		}
		p.mu.Lock()
		alreadyGone := p.killed
		p.paused = true
		p.mu.Unlock()
		if alreadyGone {
			// The schedule paused a worker that an earlier fault killed.
			// Nothing to freeze; say so rather than signalling a dead pid.
			o.Fired = false
			return o
		}
		if err := signalGroup(p.cmd, syscall.SIGSTOP); err != nil {
			o.Err = err
			o.ErrText = err.Error()
			return o
		}
		d.logf("  %6.1fs SIGSTOP %s for %.1fs (lease is %.1fs), holding %d lease(s)\n",
			d.elapsed(time.Now()), p.id, f.Hold.Seconds(), d.Lease.Seconds(), o.HeldAtFault)
		select {
		case <-time.After(f.Hold):
		case <-ctx.Done():
		}
		if err := signalGroup(p.cmd, syscall.SIGCONT); err != nil {
			o.Err = err
			o.ErrText = err.Error()
			return o
		}
		p.mu.Lock()
		p.paused = false
		p.mu.Unlock()
		d.logf("  %6.1fs SIGCONT %s; its lease expired while it was frozen\n", d.elapsed(time.Now()), p.id)
		o.Recovered = true

	case FaultDBRestart:
		if f.Hold > 0 {
			d.logf("  %6.1fs stopping postgres for %.1fs\n", d.elapsed(time.Now()), f.Hold.Seconds())
		} else {
			d.logf("  %6.1fs restarting postgres\n", d.elapsed(time.Now()))
		}
		at := time.Now()
		endOutage := d.beginOutage()
		err := d.restartDB(ctx, f.Hold)
		endOutage()
		if err != nil {
			o.Err = err
			o.ErrText = err.Error()
			return o
		}
		o.Recovery = time.Since(at)
		o.Recovered = true
		d.logf("  %6.1fs postgres accepting connections again after %.2fs\n", d.elapsed(time.Now()), o.Recovery.Seconds())
	}
	return o
}

// restartDB takes Postgres down and brings it back, then waits for it to
// accept connections again.
//
// down > 0 stops the container, holds it down, and starts it. That is the
// test worth running: a plain `docker compose restart` of this image finishes
// in well under a second, which is short enough that a batch of chaos runs
// can pass without a single query ever having failed. Holding it down longer
// than the reap interval guarantees that heartbeats, reaps and claims all hit
// a closed socket.
func (d *Driver) restartDB(ctx context.Context, down time.Duration) error {
	if down > 0 {
		stop := exec.CommandContext(ctx, "docker", "compose", "stop", "-t", "0", d.ComposeService)
		if out, err := stop.CombinedOutput(); err != nil {
			return fmt.Errorf("stop %s: %w: %s", d.ComposeService, err, out)
		}
		select {
		case <-time.After(down):
		case <-ctx.Done():
			return ctx.Err()
		}
		start := exec.CommandContext(ctx, "docker", "compose", "start", d.ComposeService)
		if out, err := start.CombinedOutput(); err != nil {
			return fmt.Errorf("start %s: %w: %s", d.ComposeService, err, out)
		}
	} else {
		cmd := exec.CommandContext(ctx, "docker", "compose", "restart", d.ComposeService)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("restart %s: %w: %s", d.ComposeService, err, out)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		ping, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := d.Q.Pool.Ping(ping)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgres did not accept connections within 60s of restart: %w", err)
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// signalGroup sends a signal to the worker's whole process group.
func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return errors.New("process was never started")
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil // already gone
		}
		return err
	}
	return nil
}

func killGroup(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGKILL) }
