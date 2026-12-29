#!/usr/bin/env python3
"""Summarize a Phase 5 chaos batch: invariant verdicts and recovery times.

Reads the JSON report that `shotopt chaos` writes and produces the recovery
time distribution the phase asks for, as a table and, when matplotlib is
available, as a plot.

This script computes no measurement of its own. Every number here is read from
the report, which in turn holds only what the driver observed while the batch
ran. The one thing it does compute is order statistics over those observations,
and the method is stated next to each: nearest-rank percentiles over the raw
samples, with no interpolation and no fitted distribution. With a few dozen
samples a fit would invent precision the data does not have.

What counts as a recovery sample, and why it matters:

    Only a SIGKILL that caught the victim holding at least one lease. A kill
    that landed between jobs returns to a clean queue instantly, and counting
    those would drag the distribution toward zero while measuring nothing
    except how lucky the timing was. The report records both, so the share
    that landed is printed alongside.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import sys

CHECK_NAMES = [
    ("every_job_terminal", "every job reaches a terminal state"),
    ("at_most_one_result_per_job", "each job has at most one committed result"),
    ("no_corrupt_artifact", "no artifact is corrupt"),
    ("selections_match_clean_run", "final selections match a clean run"),
]


def load(path):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)


def percentile(sorted_vals, p):
    """Nearest-rank percentile, no interpolation.

    Interpolating between two samples would report a recovery time that was
    never observed. With this many samples the honest answer is one of the
    numbers actually measured.
    """
    if not sorted_vals:
        return None
    i = int(p * (len(sorted_vals) - 1))
    return sorted_vals[max(0, min(i, len(sorted_vals) - 1))]


def _in_bound(recovery, lease_left, outage, reap):
    """Whether one recovery sample falls where the settings say it must.

    max(0, lease_left) at BOTH ends: a lease that had already expired when the
    worker died is reaped at the reaper's next tick, so the wait is between
    nothing and one interval -- not a negative amount of time.

    An outage costs its own length plus one more reap interval. The reaper
    ticks on a fixed ticker whether or not the database is reachable, so every
    tick during an outage fails and only the first tick afterwards can do the
    work. Seed 11 of the first twenty-run batch is why this term is here: it
    reported 29.10 s against a 27.02 s ceiling because the ceiling assumed the
    reaper resumed instantly.
    """
    lo = max(0.0, lease_left)
    hi = lo + reap + outage
    if outage > 0:
        hi += reap
    return lo <= recovery <= hi


def recovery_samples(report):
    """Recovery times in seconds, one per kill that caught a held lease."""
    return [s[0] for s in recovery_pairs(report)]


def recovery_pairs(report):
    """(recovery, lease_left, outage_overlap) in seconds, per landed kill.

    The lease that was left when the worker died is carried alongside, because
    it is what bounds that sample: a killed worker is noticed when its lease
    expires, so recovery is however much of it remained plus up to one reap
    interval. That is usually close to a full lease, but a worker that could
    not heartbeat through a database outage can be holding a nearly expired
    lease at the moment it is killed, and then recovery is legitimately much
    faster. Checking each sample against a single batch-wide window would file
    those as anomalies instead of explaining them.

    The outage overlap is carried for the opposite case. The reaper is a
    query, so nothing can be reclaimed while Postgres is down however long ago
    the lease expired, and an outage that straddles a lease expiry stretches
    that recovery by its own length. One real run recovered in 23.8 s with
    11.8 s of lease left because an 8.8 s outage sat across the expiry.
    """
    out = []
    for run in report.get("runs", []):
        for fault in run.get("result", {}).get("faults", []):
            if not fault.get("fired"):
                continue
            if fault.get("fault", {}).get("kind") != "kill":
                continue
            if fault.get("held_at_fault", 0) <= 0:
                continue
            if not fault.get("recovered"):
                continue
            out.append((fault.get("recovery_ns", 0) / 1e9,
                        fault.get("lease_left_at_fault_ns", 0) / 1e9,
                        fault.get("outage_overlap_ns", 0) / 1e9))
    return out


def fault_census(report):
    """Count faults by kind, and how many kills actually caught a lease."""
    fired = {}
    planned = {}
    landed = 0
    missed = 0
    for run in report.get("runs", []):
        for fault in run.get("result", {}).get("faults", []):
            kind = fault.get("fault", {}).get("kind", "?")
            planned[kind] = planned.get(kind, 0) + 1
            if fault.get("fired"):
                fired[kind] = fired.get(kind, 0) + 1
                if kind == "kill":
                    if fault.get("held_at_fault", 0) > 0:
                        landed += 1
                    else:
                        missed += 1
    return planned, fired, landed, missed


def summarize(report, out=None):
    # Not `out=sys.stdout` as a default: Python binds default arguments once,
    # at import, so that form captures the original stream and ignores any
    # later redirection. Resolving it per call is what makes the summary
    # testable.
    out = out if out is not None else sys.stdout
    runs = report.get("runs", [])
    passed = sum(1 for r in runs if r.get("passed"))

    # Nanoseconds: Go's time.Duration marshals as an integer count of them,
    # whatever the JSON field name suggests.
    lease_s = report.get("lease_ns", 0) / 1e9
    heartbeat_s = lease_s / 3
    reap_s = lease_s / 4

    print("chaos batch", file=out)
    print("  host      : %s" % report.get("host", "?"), file=out)
    print("  started   : %s" % report.get("started_at", "?"), file=out)
    print("  config    : %s" % report.get("config", "?"), file=out)
    print("  dag       : %d jobs" % report.get("jobs_in_dag", 0), file=out)
    print("  workers   : %d per run, lease %.0fs" % (report.get("workers", 0), lease_s), file=out)
    print("  runs      : %d of %d passed every invariant" % (passed, len(runs)), file=out)
    print("  batch wall: %.1f s" % (report.get("wall_ns", 0) / 1e9), file=out)
    print(file=out)

    print("invariants, over all runs", file=out)
    for key, label in CHECK_NAMES:
        ok = sum(1 for r in runs if r.get("checks", {}).get(key, {}).get("ok"))
        mark = "ok  " if ok == len(runs) else "FAIL"
        print("  %s %-44s %d/%d" % (mark, label, ok, len(runs)), file=out)
    print(file=out)

    planned, fired, landed, missed = fault_census(report)
    print("faults", file=out)
    for kind in sorted(planned):
        print("  %-10s %3d scheduled, %3d fired" % (kind, planned[kind], fired.get(kind, 0)), file=out)
    if landed or missed:
        print("  of the kills that fired, %d caught the victim mid-job and %d caught it idle"
              % (landed, missed), file=out)

    stale = sum(r.get("result", {}).get("stale_commits_refused", 0) for r in runs)
    outages = sum(r.get("result", {}).get("outages_ridden_out", 0) for r in runs)
    leaked = sum(r.get("artifacts", {}).get("leaked_temp_files", 0) for r in runs)
    print("  %d stale commits refused by the fence" % stale, file=out)
    print("  %d queue outages ridden out by a worker" % outages, file=out)
    print("  %d temp files left behind (garbage, not corruption: nothing reads a .tmp- path)"
          % leaked, file=out)
    print(file=out)

    samples = sorted(recovery_samples(report))
    print("recovery time, kill to lease reclaimed", file=out)
    if not samples:
        print("  no kill caught a held lease, so there is nothing to report", file=out)
        return passed == len(runs)

    mean = sum(samples) / len(samples)
    var = sum((s - mean) ** 2 for s in samples) / len(samples)
    print("  n         : %d" % len(samples), file=out)
    print("  min       : %.2f s" % samples[0], file=out)
    print("  p50       : %.2f s" % percentile(samples, 0.50), file=out)
    print("  p90       : %.2f s" % percentile(samples, 0.90), file=out)
    print("  p99       : %.2f s" % percentile(samples, 0.99), file=out)
    print("  max       : %.2f s" % samples[-1], file=out)
    print("  mean      : %.2f s  (sd %.2f)" % (mean, math.sqrt(var)), file=out)
    print(file=out)

    # Each sample gets its own bound, derived from the lease it had left. A
    # single batch-wide window would be wrong whenever a worker could not
    # heartbeat before it died.
    pairs = recovery_pairs(report)
    lefts = [p[1] for p in pairs]
    stretched = [p for p in pairs if p[2] > 0]
    print("  bound, per sample: the lease it had left, plus one reap interval,", file=out)
    print("  plus any outage and one more reap interval to resume after it", file=out)
    print("    lease left at the kill ranged %.2f..%.2f s (a full lease is %.0f s)"
          % (min(lefts), max(lefts), lease_s), file=out)
    print("    reap interval %.2f s; heartbeat %.2f s" % (reap_s, heartbeat_s), file=out)
    if stretched:
        print("    %d of %d samples overlapped an outage, %.2f s in total"
              % (len(stretched), len(pairs), sum(p[2] for p in stretched)), file=out)
    outside = [(r, left, over) for r, left, over in pairs
               if not _in_bound(r, left, over, reap_s)]
    if outside:
        # Capped: when this fires it usually fires for many samples at once,
        # and a flooded report is a report nobody reads. The count is the
        # headline; a handful of examples is enough to see the pattern.
        shown = outside[:8]
        tail = "" if len(outside) == len(shown) else ", and %d more" % (len(outside) - len(shown))
        print("    %d of %d fall outside their own bound: %s%s"
              % (len(outside), len(pairs),
                 "; ".join("%.2f s with %.2f s of lease left and %.2f s of outage" % (r, l, o)
                           for r, l, o in shown),
                 tail),
              file=out)
    else:
        print("    all %d samples fall inside their own bound" % len(pairs), file=out)
    print(file=out)

    print("  histogram, 1 s buckets", file=out)
    lo_b, hi_b = int(math.floor(samples[0])), int(math.ceil(samples[-1]))
    for b in range(lo_b, hi_b + 1):
        n = sum(1 for s in samples if b <= s < b + 1)
        if n or (lo_b <= b <= hi_b):
            print("    %2d-%2ds  %-30s %d" % (b, b + 1, "#" * n, n), file=out)

    return passed == len(runs)


def plot(report, path):
    """Write the recovery distribution as a figure. Optional: a missing
    matplotlib is not an error, because every number is already in the table
    above and the plot adds nothing the table does not say."""
    try:
        import matplotlib
        matplotlib.use("Agg")
        import matplotlib.pyplot as plt
    except ImportError:
        print("matplotlib not installed; skipping the plot", file=sys.stderr)
        return False

    samples = sorted(recovery_samples(report))
    if not samples:
        print("no recovery samples to plot", file=sys.stderr)
        return False

    lease_s = report.get("lease_ns", 0) / 1e9
    reap_s = lease_s / 4
    pairs = recovery_pairs(report)
    lefts = [p[1] for p in pairs]
    lo = max(0.0, min(lefts))
    hi = max(0.0, max(lefts)) + reap_s + max(p[2] for p in pairs)

    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(8, 7), height_ratios=[2, 1])

    ax1.hist(samples, bins=max(8, int(math.sqrt(len(samples)) * 2)),
             color="#4c72b0", edgecolor="white")
    ax1.axvspan(lo, hi, color="#55a868", alpha=0.15,
                label="bound from lease left + reap (%.1f-%.1f s)" % (lo, hi))
    ax1.axvline(percentile(samples, 0.50), color="#c44e52", linestyle="--",
                label="p50 = %.2f s" % percentile(samples, 0.50))
    ax1.set_xlabel("recovery time: SIGKILL to lease reclaimed (s)")
    ax1.set_ylabel("kills")
    ax1.set_title("Recovery from a killed worker, n=%d over %d chaos runs"
                  % (len(samples), len(report.get("runs", []))))
    ax1.legend(loc="upper left", fontsize=8)

    # The empirical CDF carries what a histogram's bucket choice can hide.
    ys = [(i + 1) / len(samples) for i in range(len(samples))]
    ax2.step(samples, ys, where="post", color="#4c72b0")
    ax2.axvspan(lo, hi, color="#55a868", alpha=0.15)
    ax2.set_xlabel("recovery time (s)")
    ax2.set_ylabel("fraction at or below")
    ax2.set_ylim(0, 1.02)
    ax2.grid(alpha=0.3)

    fig.tight_layout()
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    fig.savefig(path, dpi=140)
    plt.close(fig)
    print("plot      : %s" % path)
    return True


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--report", default="work/chaos/chaos-report.json",
                    help="JSON report written by 'shotopt chaos'")
    ap.add_argument("--plot", default="",
                    help="also write the distribution as a figure at this path")
    args = ap.parse_args(argv)

    if not os.path.exists(args.report):
        print("no report at %s; run 'make chaos' first" % args.report, file=sys.stderr)
        return 2

    report = load(args.report)
    all_passed = summarize(report)
    if args.plot:
        plot(report, args.plot)
    return 0 if all_passed else 1


if __name__ == "__main__":
    sys.exit(main())
