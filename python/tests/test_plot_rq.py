"""Tests for the pure parts of python/plot_rq.py.

matplotlib is imported inside main(), so these run with the standard library
alone and CI needs no plotting stack to check the logic.
"""

import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import plot_rq  # noqa: E402


def rec(shot=0, height=800, width=1920, crf=20, nbytes=100000, frames=100,
        vmaf=95.0, fraction=1.0):
    return {
        "shot_index": shot, "height": height, "width": width, "crf": crf,
        "bytes": nbytes, "frames": frames, "vmaf_mean": vmaf,
        "fraction": fraction, "start_frame": 0, "end_frame": frames,
    }


class TestBitsPerFrame(unittest.TestCase):
    def test_matches_the_definition(self):
        self.assertEqual(plot_rq.bits_per_frame(rec(nbytes=1000, frames=8)), 1000.0)

    def test_is_independent_of_shot_length(self):
        # Two shots at the same quality and the same bytes-per-frame must land
        # on the same x, or long and short shots are not comparable.
        a = plot_rq.bits_per_frame(rec(nbytes=1000, frames=100))
        b = plot_rq.bits_per_frame(rec(nbytes=2000, frames=200))
        self.assertEqual(a, b)


class TestUpperHull(unittest.TestCase):
    def test_drops_a_dominated_point(self):
        # (2, 50) costs more than (1, 60) and scores worse: no sane optimizer
        # would ever choose it, so it must not be on the hull.
        pts = [(1.0, 60.0), (2.0, 50.0), (4.0, 80.0)]
        hull = plot_rq.upper_hull(pts)
        self.assertNotIn((2.0, 50.0), hull)
        self.assertIn((1.0, 60.0), hull)
        self.assertIn((4.0, 80.0), hull)

    def test_drops_a_point_below_the_chord(self):
        # (2, 70) is below the straight line from (1, 60) to (4, 90), so a mix
        # of those two beats it; it is interior to the hull.
        pts = [(1.0, 60.0), (2.0, 70.0), (4.0, 90.0)]
        self.assertEqual(plot_rq.upper_hull(pts), [(1.0, 60.0), (4.0, 90.0)])

    def test_keeps_a_point_above_the_chord(self):
        pts = [(1.0, 60.0), (2.0, 85.0), (4.0, 90.0)]
        self.assertEqual(
            plot_rq.upper_hull(pts), [(1.0, 60.0), (2.0, 85.0), (4.0, 90.0)]
        )

    def test_is_sorted_by_rate(self):
        pts = [(4.0, 90.0), (1.0, 60.0), (2.0, 85.0)]
        hull = plot_rq.upper_hull(pts)
        self.assertEqual(hull, sorted(hull))

    def test_handles_degenerate_inputs(self):
        self.assertEqual(plot_rq.upper_hull([]), [])
        self.assertEqual(plot_rq.upper_hull([(1.0, 2.0)]), [(1.0, 2.0)])
        self.assertEqual(
            plot_rq.upper_hull([(1.0, 2.0), (1.0, 2.0)]), [(1.0, 2.0)]
        )

    def test_a_concave_sweep_keeps_every_point(self):
        # A diminishing-returns curve is exactly concave, which is the shape a
        # real rate-quality sweep has; no point should be discarded.
        pts = [(1.0, 50.0), (2.0, 70.0), (4.0, 83.0), (8.0, 90.0), (16.0, 93.0)]
        self.assertEqual(plot_rq.upper_hull(pts), pts)


class TestGrouping(unittest.TestCase):
    def test_groups_by_shot_in_order(self):
        recs = [rec(shot=0), rec(shot=1, crf=26), rec(shot=0, crf=26)]
        shots = plot_rq.group_by_shot(recs)
        self.assertEqual(list(shots), [0, 1])
        self.assertEqual(len(shots[0]), 2)

    def test_groups_by_rung_tallest_first_and_sorts_by_crf(self):
        recs = [
            rec(height=400, width=960, crf=32),
            rec(height=800, crf=32),
            rec(height=400, width=960, crf=20),
            rec(height=800, crf=20),
        ]
        rungs = plot_rq.group_by_rung(recs)
        self.assertEqual([k[0] for k in rungs], [800, 400])
        for recs_for_rung in rungs.values():
            crfs = [r["crf"] for r in recs_for_rung]
            self.assertEqual(crfs, sorted(crfs))


class TestLoadIndex(unittest.TestCase):
    def _write(self, obj):
        fd, path = tempfile.mkstemp(suffix=".json")
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(obj, fh)
        self.addCleanup(os.remove, path)
        return path

    def test_accepts_the_current_schema(self):
        path = self._write({"schema": plot_rq.SCHEMA, "records": [rec()]})
        self.assertEqual(len(plot_rq.load_index(path)["records"]), 1)

    def test_rejects_an_unknown_schema(self):
        path = self._write({"schema": "other/1", "records": [rec()]})
        with self.assertRaises(SystemExit):
            plot_rq.load_index(path)

    def test_rejects_an_empty_search(self):
        path = self._write({"schema": plot_rq.SCHEMA, "records": []})
        with self.assertRaises(SystemExit):
            plot_rq.load_index(path)


if __name__ == "__main__":
    unittest.main()
