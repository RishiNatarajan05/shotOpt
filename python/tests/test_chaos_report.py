"""Tests for the chaos batch summary.

The summary is how Phase 5's recovery distribution gets reported, so the
things worth testing are the ones that would make it overstate the result:
counting a kill that caught nothing, interpolating a percentile that was
never measured, or calling a batch clean when a run broke an invariant.
"""

import io
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import chaos_report  # noqa: E402

NS = 1_000_000_000


def kill(recovery_s, held=1, fired=True, recovered=True, lease_left_s=14.0, outage_s=0.0):
    return {
        "fault": {"kind": "kill", "worker": 1, "at_ns": 20 * NS},
        "fired": fired,
        "fired_at_ns": 20 * NS,
        "held_at_fault": held,
        "lease_left_at_fault_ns": int(lease_left_s * NS),
        "outage_overlap_ns": int(outage_s * NS),
        "recovery_ns": int(recovery_s * NS),
        "recovered": recovered,
    }


def run(seed, recoveries, passed=True, checks=None, stale=0, outages=0, leaked=0):
    base = {k: {"name": k, "ok": passed} for k, _ in chaos_report.CHECK_NAMES}
    if checks:
        base.update(checks)
    return {
        "seed": seed,
        "passed": passed,
        "checks": base,
        "artifacts": {"records": 84, "encodes_checked": 84, "leaked_temp_files": leaked},
        "result": {
            "wall_ns": 150 * NS,
            "faults": [kill(r) for r in recoveries],
            "stale_commits_refused": stale,
            "outages_ridden_out": outages,
        },
    }


def report(runs, lease_s=15):
    return {
        "schema": "shotopt.chaos.batch/1",
        "started_at": "2026-12-29T00:00:00Z",
        "host": "testhost",
        "config": "configs/chaos.json",
        "workers": 4,
        "lease_ns": int(lease_s * NS),
        "jobs_in_dag": 177,
        "wall_ns": 3000 * NS,
        "runs": runs,
    }


class RecoverySamplesTest(unittest.TestCase):
    def test_a_kill_that_caught_a_lease_is_a_sample(self):
        got = chaos_report.recovery_samples(report([run(1, [12.0, 14.5])]))
        self.assertEqual(sorted(got), [12.0, 14.5])

    def test_a_kill_that_caught_an_idle_worker_is_not_a_sample(self):
        # It recovers instantly because there was nothing to recover, and
        # counting it would drag the distribution toward zero.
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [kill(0.01, held=0)]
        self.assertEqual(chaos_report.recovery_samples(r), [])

    def test_a_fault_that_never_fired_is_not_a_sample(self):
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [kill(5.0, fired=False)]
        self.assertEqual(chaos_report.recovery_samples(r), [])

    def test_a_kill_that_never_recovered_is_not_a_sample(self):
        # Its run fails the terminal-state invariant instead; reporting the
        # timeout as a recovery time would be reporting a failure as a result.
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [kill(150.0, recovered=False)]
        self.assertEqual(chaos_report.recovery_samples(r), [])

    def test_pauses_and_database_outages_are_not_recovery_samples(self):
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [
            {"fault": {"kind": "pause"}, "fired": True, "held_at_fault": 1,
             "recovery_ns": 0, "recovered": True},
            {"fault": {"kind": "dbrestart"}, "fired": True, "held_at_fault": 0,
             "recovery_ns": 9 * NS, "recovered": True},
        ]
        self.assertEqual(chaos_report.recovery_samples(r), [])

    def test_samples_are_gathered_across_every_run(self):
        got = chaos_report.recovery_samples(
            report([run(1, [11.0]), run(2, [12.0, 13.0]), run(3, [14.0])]))
        self.assertEqual(sorted(got), [11.0, 12.0, 13.0, 14.0])


class RecoveryPairsTest(unittest.TestCase):
    def test_each_sample_carries_the_lease_it_had_left(self):
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [
            kill(12.0, lease_left_s=11.0),
            kill(6.2, lease_left_s=4.0),
        ]
        self.assertEqual(sorted(chaos_report.recovery_pairs(r)),
                         [(6.2, 4.0, 0.0), (12.0, 11.0, 0.0)])

    def test_the_pairs_and_the_bare_samples_agree(self):
        r = report([run(1, [11.0]), run(2, [12.0, 13.0])])
        pairs = [p[0] for p in chaos_report.recovery_pairs(r)]
        self.assertEqual(sorted(pairs), sorted(chaos_report.recovery_samples(r)))


class PercentileTest(unittest.TestCase):
    def test_a_percentile_is_always_a_value_that_was_measured(self):
        vals = [10.0, 11.0, 12.0, 13.0]
        for p in (0.0, 0.25, 0.5, 0.75, 0.9, 0.99, 1.0):
            self.assertIn(chaos_report.percentile(vals, p), vals,
                          "p%g interpolated a value nothing measured" % (p * 100))

    def test_the_extremes_are_the_extremes(self):
        vals = [1.0, 2.0, 3.0, 4.0, 5.0]
        self.assertEqual(chaos_report.percentile(vals, 0.0), 1.0)
        self.assertEqual(chaos_report.percentile(vals, 1.0), 5.0)

    def test_one_sample_is_every_percentile(self):
        self.assertEqual(chaos_report.percentile([7.5], 0.5), 7.5)
        self.assertEqual(chaos_report.percentile([7.5], 0.99), 7.5)

    def test_no_samples_gives_nothing_rather_than_zero(self):
        self.assertIsNone(chaos_report.percentile([], 0.5))


class FaultCensusTest(unittest.TestCase):
    def test_it_separates_kills_that_landed_from_kills_that_missed(self):
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [
            kill(12.0, held=2),
            kill(0.01, held=0),
            kill(5.0, fired=False),
            {"fault": {"kind": "pause"}, "fired": True, "held_at_fault": 1},
        ]
        planned, fired, landed, missed = chaos_report.fault_census(r)
        self.assertEqual(planned["kill"], 3)
        self.assertEqual(fired["kill"], 2)
        self.assertEqual(planned["pause"], 1)
        self.assertEqual(landed, 1)
        self.assertEqual(missed, 1)


class SummaryTest(unittest.TestCase):
    def summary(self, rep):
        buf = io.StringIO()
        ok = chaos_report.summarize(rep, out=buf)
        return ok, buf.getvalue()

    def test_a_clean_batch_reports_a_pass(self):
        ok, text = self.summary(report([run(i, [12.0 + i * 0.1]) for i in range(20)]))
        self.assertTrue(ok)
        self.assertIn("20 of 20 passed every invariant", text)
        for _, label in chaos_report.CHECK_NAMES:
            self.assertIn(label, text)
        self.assertNotIn("FAIL", text)

    def test_one_broken_invariant_fails_the_batch(self):
        runs = [run(i, [12.0]) for i in range(5)]
        runs[2] = run(2, [12.0], passed=False,
                      checks={"every_job_terminal": {"name": "every_job_terminal", "ok": False}})
        ok, text = self.summary(report(runs))
        self.assertFalse(ok)
        self.assertIn("FAIL", text)
        self.assertIn("4/5", text)

    def test_a_sample_inside_its_own_bound_is_reported_as_such(self):
        # 14 s of lease left, reap 3.75 s -> bound 14.00..17.75; 15.0 is inside
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(15.0, lease_left_s=14.0)]
        _, text = self.summary(r)
        self.assertIn("all 1 samples fall inside their own bound", text)

    def test_a_sample_outside_its_own_bound_is_called_out_not_hidden(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(41.0, lease_left_s=14.0)]
        _, text = self.summary(r)
        self.assertIn("1 of 1 fall outside their own bound", text)
        self.assertIn("41.00", text)

    # The case that motivated the per-sample bound: a worker that could not
    # heartbeat through a database outage dies holding a nearly expired lease,
    # and recovers far faster than a full lease would allow. A batch-wide
    # window would have called this a violation.
    def test_a_fast_recovery_is_explained_by_a_nearly_expired_lease(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(6.2, lease_left_s=4.0)]
        _, text = self.summary(r)
        self.assertIn("all 1 samples fall inside their own bound", text)
        self.assertIn("4.00", text)

    def test_an_already_expired_lease_bounds_recovery_below_at_zero(self):
        # A negative lease-left must not make the lower bound negative.
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(2.0, lease_left_s=-3.0)]
        _, text = self.summary(r)
        self.assertIn("all 1 samples fall inside their own bound", text)

    def test_the_reap_interval_tracks_the_lease(self):
        _, text = self.summary(report([run(1, [50.0])], lease_s=60))
        self.assertIn("reap interval 15.00 s", text)
        self.assertIn("heartbeat 20.00 s", text)

    def test_a_batch_with_no_landed_kills_says_so_instead_of_inventing_stats(self):
        r = report([run(1, [])])
        r["runs"][0]["result"]["faults"] = [kill(0.01, held=0)]
        ok, text = self.summary(r)
        self.assertTrue(ok)
        self.assertIn("nothing to report", text)
        self.assertNotIn("p50", text)

    def test_the_evidence_counters_are_reported(self):
        _, text = self.summary(report([run(1, [12.0], stale=3, outages=4, leaked=2)]))
        self.assertIn("3 stale commits refused", text)
        self.assertIn("4 queue outages ridden out", text)
        self.assertIn("2 temp files left behind", text)

    def test_leaked_temp_files_are_described_as_garbage_not_corruption(self):
        _, text = self.summary(report([run(1, [12.0], leaked=5)]))
        self.assertIn("garbage, not corruption", text)


class MainTest(unittest.TestCase):
    def test_a_missing_report_exits_with_a_hint_rather_than_a_traceback(self):
        err = io.StringIO()
        real = sys.stderr
        sys.stderr = err
        try:
            code = chaos_report.main(["--report", "/nonexistent/report.json"])
        finally:
            sys.stderr = real
        self.assertEqual(code, 2)
        self.assertIn("make chaos", err.getvalue())

    def test_a_clean_batch_exits_zero_and_a_broken_one_does_not(self):
        with tempfile.TemporaryDirectory() as d:
            clean = os.path.join(d, "clean.json")
            with open(clean, "w", encoding="utf-8") as fh:
                json.dump(report([run(1, [12.0])]), fh)

            broken = os.path.join(d, "broken.json")
            with open(broken, "w", encoding="utf-8") as fh:
                json.dump(report([run(1, [12.0], passed=False)]), fh)

            out = io.StringIO()
            real = sys.stdout
            sys.stdout = out
            try:
                self.assertEqual(chaos_report.main(["--report", clean]), 0)
                self.assertEqual(chaos_report.main(["--report", broken]), 1)
            finally:
                sys.stdout = real


if __name__ == "__main__":
    unittest.main()


class OutOfBoundReportingTest(unittest.TestCase):
    def summary(self, rep):
        buf = io.StringIO()
        chaos_report.summarize(rep, out=buf)
        return buf.getvalue()

    def test_a_flood_of_violations_is_capped_but_counted(self):
        # When this check fires it usually fires for many samples at once, so
        # the count has to survive even when the examples are trimmed.
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [
            kill(40.0 + i, lease_left_s=14.0) for i in range(30)
        ]
        text = self.summary(r)
        self.assertIn("30 of 30 fall outside their own bound", text)
        self.assertIn("and 22 more", text)

    def test_a_few_violations_are_all_shown(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [
            kill(40.0, lease_left_s=14.0), kill(50.0, lease_left_s=14.0),
        ]
        text = self.summary(r)
        self.assertIn("2 of 2 fall outside", text)
        self.assertNotIn("more", text.split("fall outside")[1].split("\n")[0])


class OutageOverlapTest(unittest.TestCase):
    def summary(self, rep):
        buf = io.StringIO()
        chaos_report.summarize(rep, out=buf)
        return buf.getvalue()

    # The real run that motivated carrying the overlap: a kill with 11.8 s of
    # lease left took 23.8 s to recover because an 8.8 s outage sat across the
    # moment its lease expired. The reaper is a query; it could not run.
    def test_an_outage_across_the_expiry_explains_a_slow_recovery(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [
            kill(23.8, lease_left_s=11.8, outage_s=8.8)
        ]
        text = self.summary(r)
        self.assertIn("all 1 samples fall inside their own bound", text)
        self.assertIn("1 of 1 samples overlapped an outage", text)

    def test_the_same_recovery_without_an_outage_is_a_violation(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(23.8, lease_left_s=11.8)]
        text = self.summary(r)
        self.assertIn("1 of 1 fall outside their own bound", text)

    def test_an_outage_does_not_excuse_an_unbounded_wait(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [kill(90.0, lease_left_s=11.8, outage_s=8.8)]
        text = self.summary(r)
        self.assertIn("1 of 1 fall outside their own bound", text)
        self.assertIn("8.80 s of outage", text)

    def test_runs_without_outages_say_nothing_about_them(self):
        text = self.summary(report([run(1, [12.0])], lease_s=15))
        self.assertNotIn("overlapped an outage", text)


class DurationUnitsTest(unittest.TestCase):
    """Every duration in the report is a Go time.Duration, so nanoseconds.

    The first version of the report wrote `lease_ms` with Go's
    `.Milliseconds()` while every other field was a raw Duration. The summary
    divided them all by 1e9 and printed a lease of 0 s, a reap interval of
    0.00 s, and then declared every sample out of bounds. These pin the units.
    """

    def summary(self, rep):
        buf = io.StringIO()
        chaos_report.summarize(rep, out=buf)
        return buf.getvalue()

    def test_the_lease_is_reported_in_seconds_not_scaled_to_zero(self):
        text = self.summary(report([run(1, [12.0])], lease_s=15))
        self.assertIn("lease 15s", text)
        self.assertIn("a full lease is 15 s", text)
        self.assertNotIn("a full lease is 0 s", text)

    def test_the_derived_intervals_are_non_zero(self):
        text = self.summary(report([run(1, [12.0])], lease_s=15))
        self.assertIn("reap interval 3.75 s", text)
        self.assertIn("heartbeat 5.00 s", text)
        self.assertNotIn("reap interval 0.00 s", text)

    def test_the_batch_wall_time_is_in_seconds(self):
        text = self.summary(report([run(1, [12.0])]))
        self.assertIn("batch wall: 3000.0 s", text)


class ReaperResumeIntervalTest(unittest.TestCase):
    """An outage costs its length plus one more reap interval.

    The reaper ticks on a fixed ticker whether or not the database is up, so
    every tick during an outage fails and only the first tick afterwards can
    reclaim anything. Seed 11 of the first twenty-run batch is why: it
    recovered in 29.10 s against a ceiling of 27.02 s that assumed the reaper
    resumed instantly. The behaviour was right and the ceiling was short.
    """

    def summary(self, rep):
        buf = io.StringIO()
        chaos_report.summarize(rep, out=buf)
        return buf.getvalue()

    def test_seed_eleven_falls_inside_the_corrected_bound(self):
        r = report([run(1, [])], lease_s=15)
        r["runs"][0]["result"]["faults"] = [
            kill(29.10, lease_left_s=14.46, outage_s=8.81)
        ]
        self.assertIn("all 1 samples fall inside their own bound", self.summary(r))

    def test_the_resume_interval_is_granted_once_not_per_failed_tick(self):
        r = report([run(1, [])], lease_s=15)
        # lease left 14.46 + outage 8.81 + reap 3.75 + resume 3.75 = 30.77
        r["runs"][0]["result"]["faults"] = [
            kill(40.0, lease_left_s=14.46, outage_s=8.81)
        ]
        self.assertIn("1 of 1 fall outside their own bound", self.summary(r))

    def test_without_an_outage_the_ceiling_stays_tight(self):
        r = report([run(1, [])], lease_s=15)
        # 9 s of lease left + 3.75 s reap = 12.75 s; 14 s is over it.
        r["runs"][0]["result"]["faults"] = [kill(14.0, lease_left_s=9.0)]
        self.assertIn("1 of 1 fall outside their own bound", self.summary(r))

    def test_the_go_and_python_bounds_agree(self):
        # Same arithmetic as RecoverySample.InBound. If one is changed the
        # other must be too, and these cases are copied from its table.
        reap = 3.75
        cases = [
            (23.80, 11.80, 8.80, True),
            (29.10, 14.46, 8.81, True),
            (90.00, 11.80, 8.80, False),
            (2.00, 11.80, 8.80, False),
            (2.00, -3.00, 0.00, True),
            (5.00, -3.00, 0.00, False),
            (14.00, 9.00, 0.00, False),
        ]
        for recovery, left, outage, want in cases:
            self.assertEqual(
                chaos_report._in_bound(recovery, left, outage, reap), want,
                "recovery %.2f, lease left %.2f, outage %.2f" % (recovery, left, outage))
