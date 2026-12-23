"""Tests for the shot detector.

These run on synthetic signals, not video: the decisions under test are pure
functions over an array of per-frame differences, and keeping them testable
without FFmpeg is why they are written that way.
"""

import os
import random
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from detect_shots import (  # noqa: E402
    Boundary,
    CONF_HIGH,
    CONF_LOW,
    REASON_CUT,
    REASON_MAX_SPLIT,
    REASON_START,
    adaptive_candidates,
    assert_tiling,
    build_shots,
    detect,
    enforce_max_length,
    enforce_min_length,
    parse_scdet_metadata,
    rolling_median,
    suppress_neighbours,
)


def flat_signal(n, level=2.0, spikes=()):
    """A quiet signal with sharp spikes at the given frames."""
    sig = [level] * n
    for f, v in spikes:
        sig[f] = v
    return sig


class TestParseMetadata(unittest.TestCase):
    def test_parses_frames_in_order(self):
        text = """frame:0    pts:0       pts_time:0
lavfi.scd.mafd=0.000
lavfi.scd.score=0.000
lavfi.scd.time=0
frame:1    pts:42      pts_time:0.042
lavfi.scd.mafd=0.989
lavfi.scd.score=0.989
lavfi.scd.time=0.042
""".splitlines()
        mafd, score = parse_scdet_metadata(text)
        self.assertEqual(mafd, [0.0, 0.989])
        self.assertEqual(score, [0.0, 0.989])

    def test_rejects_sparse_signal(self):
        # A frame label with no mafd line means scdet did not report every
        # frame; interpolating would invent a signal we never measured.
        text = """frame:0
lavfi.scd.mafd=1.0
lavfi.scd.score=1.0
frame:1
frame:2
lavfi.scd.mafd=2.0
lavfi.scd.score=2.0
""".splitlines()
        with self.assertRaises(ValueError):
            parse_scdet_metadata(text)

    def test_rejects_unequal_series(self):
        text = """lavfi.scd.mafd=1.0
lavfi.scd.mafd=2.0
lavfi.scd.score=1.0
""".splitlines()
        with self.assertRaises(ValueError):
            parse_scdet_metadata(text)


class TestRollingMedian(unittest.TestCase):
    def test_excludes_the_index_under_test(self):
        sig = [0.0] + [1.0] * 20
        sig[10] = 99.0
        # If index 10 were included the median would be pulled up by the spike.
        self.assertEqual(rolling_median(sig, 10, 5), 1.0)

    def test_handles_window_at_edges(self):
        sig = [0.0, 5.0, 5.0, 5.0]
        self.assertEqual(rolling_median(sig, 1, 10), 5.0)

    def test_returns_zero_with_no_neighbours(self):
        self.assertEqual(rolling_median([0.0, 1.0], 1, 0), 0.0)


class TestAdaptiveCandidates(unittest.TestCase):
    def test_finds_isolated_spikes(self):
        sig = flat_signal(200, 2.0, [(50, 20.0), (120, 18.0)])
        got = adaptive_candidates(sig, window=15, ratio=3.0, floor=8.0, median_floor=0.5)
        self.assertEqual(got, [50, 120])

    def test_absolute_floor_rejects_relative_outliers_in_quiet_content(self):
        # 1.0 against a local median of 0.01 is a 100x ratio, but it is not a cut
        # in any meaningful sense; the floor is what says so.
        sig = flat_signal(100, 0.01, [(50, 1.0)])
        got = adaptive_candidates(sig, window=15, ratio=3.0, floor=8.0, median_floor=0.5)
        self.assertEqual(got, [])

    def test_ratio_rejects_sustained_high_motion(self):
        # Every frame is above the absolute floor, but nothing stands out
        # locally, so nothing is a cut. This is the handheld-action case.
        sig = flat_signal(200, 12.0)
        got = adaptive_candidates(sig, window=15, ratio=3.0, floor=8.0, median_floor=0.5)
        self.assertEqual(got, [])

    def test_finds_a_cut_inside_high_motion(self):
        sig = flat_signal(200, 12.0, [(100, 60.0)])
        got = adaptive_candidates(sig, window=15, ratio=3.0, floor=8.0, median_floor=0.5)
        self.assertEqual(got, [100])

    def test_median_floor_guards_against_a_static_shot(self):
        # With a local median of exactly 0, any ratio test passes; median_floor
        # is what stops a tiny flicker in a frozen frame reading as a cut.
        sig = flat_signal(100, 0.0, [(50, 9.0)])
        loose = adaptive_candidates(sig, 15, 3.0, 8.0, median_floor=0.0)
        tight = adaptive_candidates(sig, 15, 3.0, 8.0, median_floor=5.0)
        self.assertEqual(loose, [50])
        self.assertEqual(tight, [])


class TestSuppressNeighbours(unittest.TestCase):
    def test_keeps_only_the_strongest_of_a_run(self):
        sig = flat_signal(200, 2.0, [(50, 15.0), (52, 20.0), (54, 11.0)])
        self.assertEqual(suppress_neighbours([50, 52, 54], sig, min_gap=24), [52])

    def test_keeps_candidates_further_apart_than_the_gap(self):
        sig = flat_signal(200, 2.0, [(50, 15.0), (100, 20.0)])
        self.assertEqual(suppress_neighbours([50, 100], sig, min_gap=24), [50, 100])

    def test_chains_do_not_collapse_across_the_whole_signal(self):
        # 50 and 80 are each 30 apart, so both survive a gap of 24 even though
        # a naive implementation that compares to the first kept index would
        # drop the second.
        sig = flat_signal(200, 2.0, [(50, 15.0), (80, 12.0)])
        self.assertEqual(suppress_neighbours([50, 80], sig, min_gap=24), [50, 80])


class TestEnforceMinLength(unittest.TestCase):
    def _bounds(self, spec):
        return [Boundary(frame=f, mafd=s, score=s, strength=s) for f, s in spec]

    def test_drops_the_weaker_of_two_enclosing_boundaries(self):
        # Shot [100,110) is 10 frames. Its opening boundary (strength 5) is
        # weaker than its closing one (strength 20), so 100 goes and the short
        # stretch merges backwards.
        bounds = self._bounds([(100, 5.0), (110, 20.0)])
        got = enforce_min_length(bounds, total_frames=300, min_frames=24)
        self.assertEqual([b.frame for b in got], [110])

    def test_drops_the_closing_boundary_when_it_is_weaker(self):
        bounds = self._bounds([(100, 20.0), (110, 5.0)])
        got = enforce_min_length(bounds, total_frames=300, min_frames=24)
        self.assertEqual([b.frame for b in got], [100])

    def test_handles_a_short_first_shot(self):
        # Frame 0 is not a droppable boundary, so a 5-frame opening shot can
        # only be fixed by dropping the boundary that closes it.
        bounds = self._bounds([(5, 20.0), (100, 10.0)])
        got = enforce_min_length(bounds, total_frames=300, min_frames=24)
        self.assertEqual([b.frame for b in got], [100])

    def test_handles_a_short_final_shot(self):
        # The boundary at 299 would leave a 1-frame tail; this is the real case
        # seen on the test clip, where a cut is detected on the last frame.
        bounds = self._bounds([(100, 20.0), (299, 18.0)])
        got = enforce_min_length(bounds, total_frames=300, min_frames=24)
        self.assertEqual([b.frame for b in got], [100])

    def test_collapses_to_a_single_shot_when_the_source_is_too_short(self):
        bounds = self._bounds([(5, 20.0), (10, 20.0)])
        got = enforce_min_length(bounds, total_frames=20, min_frames=24)
        self.assertEqual(got, [])

    def test_leaves_conforming_boundaries_alone(self):
        bounds = self._bounds([(100, 20.0), (200, 20.0)])
        got = enforce_min_length(bounds, total_frames=300, min_frames=24)
        self.assertEqual([b.frame for b in got], [100, 200])


class TestEnforceMaxLength(unittest.TestCase):
    def test_splits_a_long_shot_into_equal_parts(self):
        got = enforce_max_length([], total_frames=1000, max_frames=240, min_frames=24)
        frames = [b.frame for b in got]
        self.assertEqual(frames, [200, 400, 600, 800])
        for b in got:
            self.assertEqual(b.reason, REASON_MAX_SPLIT)

    def test_does_not_split_a_conforming_shot(self):
        self.assertEqual(enforce_max_length([], 240, 240, 24), [])

    def test_reduces_parts_rather_than_violating_min_frames(self):
        # 100 frames with max 40 wants 3 parts of 33, but min_frames is 50, so
        # it settles for 2 parts of 50 and leaves max_frames exceeded.
        got = enforce_max_length([], total_frames=100, max_frames=40, min_frames=50)
        self.assertEqual([b.frame for b in got], [50])

    def test_refuses_to_split_when_no_division_satisfies_min_frames(self):
        got = enforce_max_length([], total_frames=100, max_frames=40, min_frames=90)
        self.assertEqual(got, [])

    def test_splits_each_long_shot_independently(self):
        bounds = [Boundary(frame=500, mafd=20.0, score=20.0, strength=20.0)]
        got = enforce_max_length(bounds, total_frames=1000, max_frames=240, min_frames=24)
        frames = [b.frame for b in got]
        self.assertIn(500, frames)
        # Each 500-frame half splits into three ~167-frame parts.
        self.assertEqual(frames, [166, 333, 500, 666, 833])


class TestTilingInvariant(unittest.TestCase):
    """The guarantee Phase 2 rests on: every frame in exactly one shot."""

    def test_accepts_a_contiguous_manifest(self):
        shots = build_shots(
            [Boundary(frame=100, mafd=1.0, score=1.0)],
            300, [0.0] * 300, [0.0] * 300)
        assert_tiling(shots, 300)
        self.assertEqual([(s.start_frame, s.end_frame) for s in shots],
                         [(0, 100), (100, 300)])

    def test_build_shots_marks_frame_zero_as_the_start(self):
        shots = build_shots([Boundary(frame=50, mafd=1.0, score=1.0)],
                            100, [0.0] * 100, [0.0] * 100)
        self.assertEqual(shots[0].start_reason, REASON_START)
        self.assertEqual(shots[1].start_reason, REASON_CUT)

    def test_rejects_a_gap(self):
        shots = build_shots([Boundary(frame=100, mafd=1.0, score=1.0)],
                            300, [0.0] * 300, [0.0] * 300)
        shots[1].start_frame = 110
        shots[1].frames = shots[1].end_frame - shots[1].start_frame
        with self.assertRaises(AssertionError) as cm:
            assert_tiling(shots, 300)
        self.assertIn("gap", str(cm.exception))

    def test_rejects_an_overlap(self):
        shots = build_shots([Boundary(frame=100, mafd=1.0, score=1.0)],
                            300, [0.0] * 300, [0.0] * 300)
        shots[1].start_frame = 90
        shots[1].frames = shots[1].end_frame - shots[1].start_frame
        with self.assertRaises(AssertionError) as cm:
            assert_tiling(shots, 300)
        self.assertIn("overlap", str(cm.exception))

    def test_rejects_a_short_final_shot_that_misses_the_end(self):
        shots = build_shots([Boundary(frame=100, mafd=1.0, score=1.0)],
                            300, [0.0] * 300, [0.0] * 300)
        shots[-1].end_frame = 290
        shots[-1].frames = 190
        with self.assertRaises(AssertionError):
            assert_tiling(shots, 300)

    def test_rejects_an_inconsistent_frame_count(self):
        shots = build_shots([Boundary(frame=100, mafd=1.0, score=1.0)],
                            300, [0.0] * 300, [0.0] * 300)
        shots[0].frames = 999
        with self.assertRaises(AssertionError):
            assert_tiling(shots, 300)

    def test_rejects_an_empty_manifest(self):
        with self.assertRaises(AssertionError):
            assert_tiling([], 300)


class TestDetectEndToEnd(unittest.TestCase):
    """The pipeline as a whole, on synthetic signals."""

    def _run(self, mafd, score=None, total=None, **kw):
        score = score if score is not None else mafd
        total = total if total is not None else len(mafd)
        params = dict(window=15, ratio=3.0, floor=8.0, median_floor=0.5,
                      score_threshold=10.0, min_frames=24, max_frames=240,
                      suppress_gap=24)
        params.update(kw)
        return detect(mafd, score, total, **params)

    def test_tiles_a_simple_signal(self):
        # max_frames is raised past the source length so this test isolates
        # detection and tiling; max splitting has its own test below.
        mafd = flat_signal(600, 2.0, [(100, 20.0), (300, 20.0)])
        shots, stats = self._run(mafd, max_frames=600)
        assert_tiling(shots, 600)
        self.assertEqual([(s.start_frame, s.end_frame) for s in shots],
                         [(0, 100), (100, 300), (300, 600)])
        self.assertEqual(stats["shots"], 3)

    def test_marks_disagreement_as_low_confidence(self):
        # The spike is in MAFD only; scdet's score stays flat, so the boundary
        # is reported but flagged.
        mafd = flat_signal(600, 2.0, [(200, 20.0)])
        score = flat_signal(600, 2.0)
        shots, stats = self._run(mafd, score, max_frames=600)
        self.assertEqual(stats["candidates_agreed"], 0)
        self.assertEqual(stats["candidates_adaptive_only"], 1)
        self.assertEqual(shots[1].confidence, CONF_LOW)

    def test_marks_agreement_as_high_confidence(self):
        mafd = flat_signal(600, 2.0, [(200, 20.0)])
        shots, stats = self._run(mafd, max_frames=600)
        self.assertEqual(stats["candidates_agreed"], 1)
        self.assertEqual(shots[1].confidence, CONF_HIGH)

    def test_max_frames_is_enforced(self):
        shots, stats = self._run(flat_signal(1000, 2.0), max_frames=240)
        assert_tiling(shots, 1000)
        self.assertTrue(all(s.frames <= 240 for s in shots))
        self.assertEqual(stats["boundaries_added_by_max_length"], 4)
        self.assertEqual(stats["shots_from_max_split"], 4)

    def test_min_frames_is_enforced(self):
        # Three cuts packed closer than min_frames apart, far enough to survive
        # neighbour suppression.
        mafd = flat_signal(600, 2.0, [(100, 20.0), (130, 12.0), (160, 20.0)])
        shots, _ = self._run(mafd, min_frames=50, max_frames=600, suppress_gap=1)
        assert_tiling(shots, 600)
        self.assertTrue(all(s.frames >= 50 for s in shots),
                        [s.frames for s in shots])

    def test_a_source_shorter_than_min_frames_is_one_shot(self):
        shots, _ = self._run(flat_signal(10, 2.0, [(5, 30.0)]), min_frames=24)
        assert_tiling(shots, 10)
        self.assertEqual(len(shots), 1)
        self.assertEqual(shots[0].frames, 10)

    def test_quiet_source_is_a_single_shot_when_short_enough(self):
        shots, _ = self._run(flat_signal(200, 1.0), max_frames=600)
        self.assertEqual(len(shots), 1)
        self.assertEqual((shots[0].start_frame, shots[0].end_frame), (0, 200))

    def test_invariant_holds_on_random_signals(self):
        """Property check: whatever the signal, the output must tile exactly."""
        rng = random.Random(1234)
        for trial in range(200):
            n = rng.randint(1, 900)
            mafd = [rng.choice([rng.uniform(0, 3), rng.uniform(0, 30)])
                    for _ in range(n)]
            score = [rng.uniform(0, 30) for _ in range(n)]
            min_f = rng.randint(1, 60)
            max_f = rng.randint(min_f, 400)
            with self.subTest(trial=trial, n=n, min_f=min_f, max_f=max_f):
                shots, _ = self._run(mafd, score, n, min_frames=min_f, max_frames=max_f)
                assert_tiling(shots, n)
                if len(shots) > 1:
                    # min_frames is only guaranteed when boundaries can be
                    # dropped at all, which needs more than one shot.
                    self.assertTrue(all(s.frames >= min_f for s in shots),
                                    [s.frames for s in shots])


if __name__ == "__main__":
    unittest.main()
