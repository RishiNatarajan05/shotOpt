"""Tests for the BD-rate math in python/bdrate.py.

matplotlib is imported inside the plotting helper, so all of this runs on the
standard library alone.
"""

import math
import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import bdrate  # noqa: E402


def curve(method, pts):
    """pts is a list of (vmaf, total_bits)."""
    return {
        "method": method,
        "points": [{"mean_vmaf": q, "total_bits": b, "bitrate_kbps": b / 1000} for q, b in pts],
    }


BASE = [(70.0, 1.0e6), (80.0, 2.0e6), (88.0, 4.0e6), (94.0, 8.0e6)]


class TestLinearAlgebra(unittest.TestCase):
    def test_solves_a_known_system(self):
        # 2x + y = 5, x - y = 1  ->  x = 2, y = 1
        got = bdrate.solve_linear([[2.0, 1.0], [1.0, -1.0]], [5.0, 1.0])
        self.assertAlmostEqual(got[0], 2.0)
        self.assertAlmostEqual(got[1], 1.0)

    def test_pivots_past_a_zero_on_the_diagonal(self):
        # Without partial pivoting this divides by zero on the first step.
        got = bdrate.solve_linear([[0.0, 1.0], [1.0, 0.0]], [2.0, 3.0])
        self.assertAlmostEqual(got[0], 3.0)
        self.assertAlmostEqual(got[1], 2.0)

    def test_raises_on_a_singular_system(self):
        with self.assertRaises(ValueError):
            bdrate.solve_linear([[1.0, 2.0], [2.0, 4.0]], [1.0, 2.0])


class TestPolynomials(unittest.TestCase):
    def test_recovers_an_exact_cubic(self):
        want = [1.0, -2.0, 0.5, 3.0]  # 1 - 2x + 0.5x^2 + 3x^3
        xs = [-1.0, -0.3, 0.2, 0.7, 1.0]
        ys = [bdrate.polyval(want, x) for x in xs]
        got = bdrate.polyfit(xs, ys, 3)
        for g, wv in zip(got, want):
            self.assertAlmostEqual(g, wv, places=8)

    def test_refuses_an_underdetermined_fit(self):
        with self.assertRaises(ValueError):
            bdrate.polyfit([0.0, 1.0, 2.0], [0.0, 1.0, 2.0], 3)

    def test_definite_integral_of_a_known_polynomial(self):
        # integral of x^2 from 0 to 3 is 9
        self.assertAlmostEqual(bdrate.polyint_definite([0.0, 0.0, 1.0], 0.0, 3.0), 9.0)

    def test_integral_of_a_constant_is_the_rectangle(self):
        self.assertAlmostEqual(bdrate.polyint_definite([2.0], -1.0, 1.0), 4.0)


class TestCurvePoints(unittest.TestCase):
    def test_sorts_and_converts_to_log_rate(self):
        c = curve("x", [(88.0, 4.0e6), (70.0, 1.0e6)])
        pts = bdrate.curve_points(c)
        self.assertEqual([p[0] for p in pts], [70.0, 88.0])
        self.assertAlmostEqual(pts[0][1], math.log10(1.0e6))

    def test_rejects_a_nonpositive_rate(self):
        with self.assertRaises(ValueError):
            bdrate.curve_points(curve("x", [(80.0, 0.0)]))

    def test_drops_duplicate_quality_values(self):
        c = curve("x", [(80.0, 1.0e6), (80.0, 2.0e6), (90.0, 4.0e6)])
        self.assertEqual(len(bdrate.curve_points(c)), 2)


class TestOverlap(unittest.TestCase):
    def test_is_the_shared_range(self):
        a = bdrate.curve_points(curve("a", BASE))
        b = bdrate.curve_points(curve("b", [(75.0, 1e6), (85.0, 2e6), (90.0, 4e6), (99.0, 8e6)]))
        lo, hi = bdrate.overlap(a, b)
        self.assertEqual((lo, hi), (75.0, 94.0))


class TestBDRate(unittest.TestCase):
    def test_a_curve_against_itself_is_zero(self):
        c = curve("x", BASE)
        for method in ("cubic", "linear"):
            value, lo, hi = bdrate.bd_rate(c, c, method)
            self.assertAlmostEqual(value, 0.0, places=6, msg=method)
            self.assertEqual((lo, hi), (70.0, 94.0))

    def test_halving_every_rate_is_minus_fifty_percent(self):
        # A constant factor in rate is a constant offset in log space, which
        # both interpolations represent exactly. This is the one case where
        # BD-rate has an analytic answer, so it pins the whole pipeline.
        ref = curve("ref", BASE)
        test = curve("test", [(q, b / 2) for q, b in BASE])
        for method in ("cubic", "linear"):
            value, _, _ = bdrate.bd_rate(test, ref, method)
            self.assertAlmostEqual(value, -50.0, places=6, msg=method)

    def test_doubling_every_rate_is_plus_one_hundred_percent(self):
        ref = curve("ref", BASE)
        test = curve("test", [(q, b * 2) for q, b in BASE])
        for method in ("cubic", "linear"):
            value, _, _ = bdrate.bd_rate(test, ref, method)
            self.assertAlmostEqual(value, 100.0, places=6, msg=method)

    def test_sign_is_negative_for_a_better_curve(self):
        ref = curve("ref", BASE)
        better = curve("better", [(q, b * 0.8) for q, b in BASE])
        value, _, _ = bdrate.bd_rate(better, ref, "cubic")
        self.assertLess(value, 0)

    def test_is_computed_only_over_the_overlap(self):
        # `test` extends well past `ref` at the top, and is wildly expensive
        # there. If the integral strayed outside the overlap the result would
        # be dominated by that region; it must not be.
        ref = curve("ref", BASE)
        test = curve("test", [(q, b) for q, b in BASE] + [(99.0, 1.0e9)])
        value, lo, hi = bdrate.bd_rate(test, ref, "linear")
        self.assertEqual((lo, hi), (70.0, 94.0))
        self.assertAlmostEqual(value, 0.0, places=6)

    def test_rejects_curves_that_do_not_overlap(self):
        a = curve("a", [(50.0, 1e6), (55.0, 2e6), (60.0, 4e6), (65.0, 8e6)])
        b = curve("b", [(80.0, 1e6), (85.0, 2e6), (90.0, 4e6), (95.0, 8e6)])
        with self.assertRaises(ValueError):
            bdrate.bd_rate(a, b, "cubic")

    def test_rescaling_keeps_the_cubic_fit_usable_at_high_vmaf(self):
        # VMAF values near 100 raised to the sixth power in the normal
        # equations lose precision badly without the change of variable in
        # cubic_integral. A halved curve must still come out at exactly -50%.
        pts = [(95.0, 1e6), (97.0, 2e6), (98.5, 4e6), (99.5, 8e6)]
        ref = curve("ref", pts)
        test = curve("test", [(q, b / 2) for q, b in pts])
        value, _, _ = bdrate.bd_rate(test, ref, "cubic")
        self.assertAlmostEqual(value, -50.0, places=6)


class TestPiecewiseIntegral(unittest.TestCase):
    def test_clips_segments_to_the_interval(self):
        pts = [(0.0, 0.0), (10.0, 10.0)]
        # Mean value of a straight line from 2 to 4 is 3, over a width of 2.
        self.assertAlmostEqual(bdrate.piecewise_linear_integral(pts, 2.0, 4.0), 6.0)

    def test_ignores_segments_outside_the_interval(self):
        pts = [(0.0, 100.0), (1.0, 100.0), (2.0, 1.0), (3.0, 1.0)]
        self.assertAlmostEqual(bdrate.piecewise_linear_integral(pts, 2.0, 3.0), 1.0)


if __name__ == "__main__":
    unittest.main()
