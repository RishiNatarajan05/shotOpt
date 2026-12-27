#!/usr/bin/env python3
"""Bjontegaard-Delta rate between the curves in a ShotOpt selection.

BD-rate answers one question: at equal quality, how much more or less bitrate
does method A need than method B? A result of -20% means A needs 20% fewer
bits for the same VMAF.

Implementation notes that matter for trusting the number:

* The integral is taken over the **overlapping quality range only**. Outside
  it one of the curves has no measurements, and integrating there would be
  extrapolation presented as measurement. The overlap is printed with every
  result so a narrow one is visible rather than buried.

* Rate is integrated in log space, which is what makes the result a
  percentage: equal ratios are equal distances.

* Two interpolations are reported. The cubic polynomial fit is the classic
  Bjontegaard formulation and is what the headline number uses. Piecewise
  linear interpolation in log-rate is reported beside it as a robustness
  check, because a cubic through four points can overshoot between them. When
  the two disagree materially, the curves are too sparse for the headline
  number to carry much weight, and seeing both says so.

No third-party dependency: the least-squares fit and the integration are a few
dozen lines of standard library, so CI runs these tests without numpy. The
plots at the end need matplotlib and are optional.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import sys

SCHEMA = "shotopt.selection/1"


# ------------------------------------------------------------------ linear algebra


def solve_linear(matrix, rhs):
    """Solve a small dense system by Gaussian elimination with partial pivoting.

    Partial pivoting is not optional here: without it a zero or tiny pivot on
    the diagonal makes the result silently garbage rather than raising.
    """
    n = len(rhs)
    a = [row[:] + [rhs[i]] for i, row in enumerate(matrix)]
    for col in range(n):
        pivot = max(range(col, n), key=lambda r: abs(a[r][col]))
        if abs(a[pivot][col]) < 1e-12:
            raise ValueError("singular system; the fit is not determined")
        a[col], a[pivot] = a[pivot], a[col]
        for r in range(col + 1, n):
            factor = a[r][col] / a[col][col]
            for c in range(col, n + 1):
                a[r][c] -= factor * a[col][c]
    out = [0.0] * n
    for r in range(n - 1, -1, -1):
        total = a[r][n] - sum(a[r][c] * out[c] for c in range(r + 1, n))
        out[r] = total / a[r][r]
    return out


def polyfit(xs, ys, degree):
    """Least-squares polynomial fit, returned lowest-order coefficient first."""
    if len(xs) != len(ys):
        raise ValueError("polyfit: mismatched lengths")
    if len(xs) < degree + 1:
        raise ValueError(f"polyfit: {len(xs)} points cannot determine a degree-{degree} fit")
    n = degree + 1
    # Normal equations: (V^T V) c = V^T y, with V the Vandermonde matrix.
    powers = [[x ** p for p in range(2 * degree + 1)] for x in xs]
    sums = [sum(row[p] for row in powers) for p in range(2 * degree + 1)]
    matrix = [[sums[r + c] for c in range(n)] for r in range(n)]
    rhs = [sum(y * (x ** r) for x, y in zip(xs, ys)) for r in range(n)]
    return solve_linear(matrix, rhs)


def polyval(coeffs, x):
    return sum(c * x ** i for i, c in enumerate(coeffs))


def polyint_definite(coeffs, lo, hi):
    """Definite integral of a polynomial given lowest-order coefficient first."""
    def anti(x):
        return sum(c * x ** (i + 1) / (i + 1) for i, c in enumerate(coeffs))
    return anti(hi) - anti(lo)


# ------------------------------------------------------------------ curves


def curve_points(curve):
    """(quality, log10 rate) pairs, sorted by quality, duplicates removed.

    Rate is taken from total_bits rather than from bitrate_kbps so the value is
    exactly what was measured; the two differ only by a constant factor, which
    cancels in BD-rate anyway, but there is no reason to introduce a rounding.
    """
    pts = []
    for p in curve["points"]:
        bits = p["total_bits"]
        if bits <= 0:
            raise ValueError(f"{curve['method']}: a point has {bits} bits")
        pts.append((p["mean_vmaf"], math.log10(bits)))
    pts.sort()
    out = []
    for q, r in pts:
        if out and abs(q - out[-1][0]) < 1e-12:
            continue
        out.append((q, r))
    return out


def overlap(a, b):
    """The quality range both curves cover."""
    lo = max(a[0][0], b[0][0])
    hi = min(a[-1][0], b[-1][0])
    return lo, hi


def piecewise_linear_integral(points, lo, hi):
    """Integral of log-rate over [lo, hi] using straight segments.

    Segments are clipped to the interval, so no part of the integral comes from
    outside the measured range.
    """
    total = 0.0
    for (q0, r0), (q1, r1) in zip(points, points[1:]):
        left, right = max(q0, lo), min(q1, hi)
        if right <= left:
            continue
        # Linear interpolation of log-rate across the clipped sub-segment.
        def at(q):
            t = (q - q0) / (q1 - q0)
            return r0 + t * (r1 - r0)
        total += (at(left) + at(right)) / 2 * (right - left)
    return total


def cubic_integral(points, lo, hi):
    """Integral of a cubic fit of log-rate against quality, over [lo, hi].

    Quality is rescaled to [-1, 1] across the integration range before fitting.
    VMAF values near 100 raised to the sixth power in the normal equations lose
    most of their precision otherwise; rescaling keeps the system well
    conditioned, and the change of variable is exact.
    """
    mid, half = (lo + hi) / 2, (hi - lo) / 2
    if half <= 0:
        raise ValueError("empty integration range")
    us = [(q - mid) / half for q, _ in points]
    rs = [r for _, r in points]
    coeffs = polyfit(us, rs, 3)
    return half * polyint_definite(coeffs, -1.0, 1.0)


def bd_rate(test, reference, method="cubic"):
    """BD-rate of `test` against `reference`, as a percentage.

    Negative means `test` needs fewer bits for the same quality.
    """
    a, b = curve_points(reference), curve_points(test)
    lo, hi = overlap(a, b)
    if hi - lo <= 0:
        raise ValueError("the two curves share no quality range")
    integrate = cubic_integral if method == "cubic" else piecewise_linear_integral
    int_ref = integrate(a, lo, hi)
    int_test = integrate(b, lo, hi)
    avg_log_diff = (int_test - int_ref) / (hi - lo)
    return (10 ** avg_log_diff - 1) * 100, lo, hi


# ------------------------------------------------------------------ report


def load_selection(path):
    with open(path, "r", encoding="utf-8") as fh:
        sel = json.load(fh)
    if sel.get("schema") != SCHEMA:
        raise SystemExit(f"{path}: schema is {sel.get('schema')!r}, expected {SCHEMA!r}")
    return sel


def find_curve(sel, method):
    for c in sel["curves"]:
        if c["method"] == method:
            return c
    raise SystemExit(f"selection has no {method!r} curve")


def plot_curves(curves, out_path, title):
    import matplotlib
    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    fig, ax = plt.subplots(figsize=(8, 5.5))
    styles = {"fixed-ladder": ("o--", 1.3), "per-title": ("s-.", 1.4), "per-shot": ("D-", 2.0)}
    for c in curves:
        pts = sorted((p["bitrate_kbps"], p["mean_vmaf"]) for p in c["points"])
        if not pts:
            continue
        style, width = styles.get(c["method"], ("o-", 1.4))
        ax.plot([p[0] for p in pts], [p[1] for p in pts], style,
                linewidth=width, markersize=5, label=c["method"])
    ax.set_xscale("log")
    ax.set_xlabel("average bitrate, kbps (log scale)")
    ax.set_ylabel("frame-weighted mean VMAF")
    ax.set_title(title)
    ax.grid(True, which="both", alpha=0.25, linewidth=0.5)
    ax.legend(fontsize=9, loc="lower right")
    fig.tight_layout()
    directory, base = os.path.split(out_path)
    tmp = os.path.join(directory, ".tmp-" + base)
    fig.savefig(tmp, dpi=130)
    plt.close(fig)
    os.replace(tmp, out_path)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--selection", default="work/artifacts/selection.json")
    ap.add_argument("--out", default="work/artifacts/plots",
                    help="directory for the comparison plot")
    ap.add_argument("--no-plot", action="store_true")
    args = ap.parse_args(argv)

    sel = load_selection(args.selection)
    per_shot = find_curve(sel, "per-shot")

    print(f"selection : {args.selection}")
    print(f"source    : {sel['source_path']}")
    print(f"           {sel['source_width']}x{sel['source_height']}, "
          f"{sel['fps_num']}/{sel['fps_den']} fps, {sel['frames']} frames")
    print(f"encoder   : {sel['encode_key']}")
    print("ladder    : " + "; ".join(sel["ladder_rungs"]))
    print()
    print("curves (every point is a measured encode, not a model):")
    for c in sel["curves"]:
        pts = sorted((p["mean_vmaf"], p["bitrate_kbps"]) for p in c["points"])
        print(f"  {c['method']:<14} {len(pts):>2} points  "
              f"vmaf {pts[0][0]:.2f}-{pts[-1][0]:.2f}  "
              f"{min(p[1] for p in pts):.0f}-{max(p[1] for p in pts):.0f} kbps")
        print(f"                 {c['note']}")
    print()

    print(f"BD-rate of per-shot against each baseline")
    print(f"  negative means per-shot needs fewer bits for the same VMAF")
    print()
    print(f"  {'baseline':<14} {'cubic':>10} {'piecewise':>11} {'overlap (VMAF)':>18}")
    rows = []
    for method in ("fixed-ladder", "per-title"):
        base = find_curve(sel, method)
        try:
            cubic, lo, hi = bd_rate(per_shot, base, "cubic")
            linear, _, _ = bd_rate(per_shot, base, "linear")
        except ValueError as exc:
            print(f"  {method:<14} not computable: {exc}")
            continue
        rows.append((method, cubic, linear, lo, hi))
        print(f"  {method:<14} {cubic:>9.2f}% {linear:>10.2f}% {lo:>8.2f} to {hi:<6.2f}")

    print()
    for method, cubic, linear, lo, hi in rows:
        if abs(cubic - linear) > 5:
            print(f"  note: the two interpolations differ by {abs(cubic - linear):.1f} points for "
                  f"{method}; the curves are sparse over VMAF {lo:.1f}-{hi:.1f}, so treat the "
                  f"headline figure as indicative rather than precise.")

    if not args.no_plot:
        os.makedirs(args.out, exist_ok=True)
        path = os.path.join(args.out, "bdrate_curves.png")
        try:
            plot_curves(sel["curves"], path,
                        f"rate-quality by method: {os.path.basename(sel['source_path'])}")
        except ImportError:
            print("\nmatplotlib not installed; skipping the plot (run `make venv`)")
        else:
            print(f"\nplot      : {path}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
