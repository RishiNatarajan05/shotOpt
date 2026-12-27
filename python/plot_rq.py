#!/usr/bin/env python3
"""Plot rate against quality for every shot in a completed grid search.

Reads the grid index written by `shotopt grid` and renders one rate-quality
curve set per shot, plus an overview that puts every shot on one pair of axes.

The point of the per-shot plots is to make the premise of this whole project
visible: if every shot had the same rate-quality curve, per-shot optimization
could not beat a fixed ladder, and the plots would all look alike. Where the
curves differ is exactly where the savings come from.

Axes are chosen to match how the optimizer reasons, not to look tidy:

  x  bits per frame, log scale. Rate is compared as a ratio (half the bitrate,
     twice the bitrate), so equal ratios should be equal distances. Using bits
     per frame rather than kbps keeps shots of different lengths comparable.
  y  VMAF mean, linear. VMAF is already perceptually scaled.

Nothing here recomputes a measurement. Every point is read from the record the
encode and the VMAF run produced.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from collections import OrderedDict

SCHEMA = "shotopt.grid/1"


def load_index(path):
    """Read the grid index, refusing a schema this script was not written for."""
    with open(path, "r", encoding="utf-8") as fh:
        idx = json.load(fh)
    if idx.get("schema") != SCHEMA:
        raise SystemExit(
            f"{path}: schema is {idx.get('schema')!r}, expected {SCHEMA!r}"
        )
    if not idx.get("records"):
        raise SystemExit(f"{path}: no records")
    return idx


def group_by_shot(records):
    """Group records by shot index, preserving the index's deterministic order."""
    shots = OrderedDict()
    for rec in records:
        shots.setdefault(rec["shot_index"], []).append(rec)
    return shots


def group_by_rung(records):
    """Group one shot's records by output resolution, tallest first."""
    rungs = {}
    for rec in records:
        rungs.setdefault((rec["height"], rec["width"]), []).append(rec)
    for key in rungs:
        rungs[key].sort(key=lambda r: r["crf"])
    return OrderedDict(sorted(rungs.items(), key=lambda kv: -kv[0][0]))


def bits_per_frame(rec):
    """Rate in bits per frame, derived the same way the optimizer derives it."""
    return rec["bytes"] * 8 / rec["frames"]


def upper_hull(points):
    """Upper convex hull of (rate, quality), rate ascending.

    This is drawn only as context for the per-shot plots; Phase 3 computes the
    hull the optimizer actually uses, independently and in Go, so a bug in this
    plotting helper cannot reach a published number.
    """
    pts = sorted(set(points))
    if len(pts) < 3:
        return pts
    hull = []
    for p in pts:
        # Keep only left turns, so the chain stays an upper boundary.
        while len(hull) >= 2:
            (x1, y1), (x2, y2) = hull[-2], hull[-1]
            cross = (x2 - x1) * (p[1] - y1) - (y2 - y1) * (p[0] - x1)
            if cross >= 0:
                hull.pop()
            else:
                break
        hull.append(p)
    return hull


def plot_shot(plt, shot_index, records, out_path, source_height):
    fig, ax = plt.subplots(figsize=(7, 5))
    rungs = group_by_rung(records)

    for (height, width), recs in rungs.items():
        xs = [bits_per_frame(r) for r in recs]
        ys = [r["vmaf_mean"] for r in recs]
        frac = recs[0]["fraction"]
        ax.plot(
            xs, ys, marker="o", markersize=4, linewidth=1.4,
            label=f"{width}x{height} ({frac:.2f}x)",
        )
        for r, x, y in zip(recs, xs, ys):
            ax.annotate(
                str(r["crf"]), (x, y), textcoords="offset points",
                xytext=(4, -8), fontsize=6, alpha=0.65,
            )

    hull = upper_hull([(bits_per_frame(r), r["vmaf_mean"]) for r in records])
    if len(hull) >= 2:
        ax.plot(
            [p[0] for p in hull], [p[1] for p in hull],
            linestyle="--", linewidth=1.0, color="black", alpha=0.55,
            label="upper hull (context only)",
        )

    frames = records[0]["frames"]
    start, end = records[0]["start_frame"], records[0]["end_frame"]
    ax.set_xscale("log")
    ax.set_xlabel("bits per frame (log scale)")
    ax.set_ylabel("VMAF mean")
    ax.set_title(
        f"shot {shot_index}: frames {start}-{end - 1} ({frames} frames), "
        f"source height {source_height}"
    )
    ax.grid(True, which="both", alpha=0.25, linewidth=0.5)
    ax.legend(fontsize=7, loc="lower right")
    fig.tight_layout()
    fig.savefig(out_path, dpi=130)
    plt.close(fig)


def plot_overview(plt, shots, out_path, label):
    """Every shot's hull on one pair of axes.

    The spread between these curves is the headroom per-shot optimization has
    to work with. A tight bundle would mean one setting suits the whole video.
    """
    fig, ax = plt.subplots(figsize=(8, 5.5))
    for shot_index, records in shots.items():
        hull = upper_hull([(bits_per_frame(r), r["vmaf_mean"]) for r in records])
        if len(hull) < 2:
            continue
        ax.plot(
            [p[0] for p in hull], [p[1] for p in hull],
            linewidth=1.1, alpha=0.8, marker="o", markersize=2.5,
        )
        ax.annotate(
            str(shot_index), hull[-1], textcoords="offset points",
            xytext=(3, 0), fontsize=6, alpha=0.8,
        )
    ax.set_xscale("log")
    ax.set_xlabel("bits per frame (log scale)")
    ax.set_ylabel("VMAF mean")
    ax.set_title(f"per-shot rate-quality hulls: {label}")
    ax.grid(True, which="both", alpha=0.25, linewidth=0.5)
    fig.tight_layout()
    fig.savefig(out_path, dpi=130)
    plt.close(fig)


def write_atomic_png(render, path):
    """Render to a hidden sibling, then rename, so no half-written PNG appears."""
    directory, base = os.path.split(path)
    tmp = os.path.join(directory, ".tmp-" + base)
    render(tmp)
    os.replace(tmp, path)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--index", default="work/artifacts/grid.json",
                    help="grid index written by `shotopt grid`")
    ap.add_argument("--out", default="work/artifacts/plots",
                    help="directory for the PNGs")
    ap.add_argument("--shots", default="",
                    help="comma-separated shot indices (default: all)")
    args = ap.parse_args(argv)

    try:
        import matplotlib
    except ImportError:
        raise SystemExit(
            "matplotlib is not installed. Run `make venv` and use "
            ".venv/bin/python, or install python/requirements.txt."
        )
    matplotlib.use("Agg")  # no display on a worker or in CI
    import matplotlib.pyplot as plt

    idx = load_index(args.index)
    shots = group_by_shot(idx["records"])

    if args.shots:
        wanted = {int(s) for s in args.shots.split(",") if s.strip()}
        missing = wanted - set(shots)
        if missing:
            raise SystemExit(f"no records for shot(s): {sorted(missing)}")
        shots = OrderedDict((k, v) for k, v in shots.items() if k in wanted)

    expected = idx["grid_points"]
    for shot_index, records in shots.items():
        if len(records) != expected:
            # A shot with missing points would be plotted as a shorter curve
            # and quietly misread as a narrower operating range.
            raise SystemExit(
                f"shot {shot_index} has {len(records)} records, expected "
                f"{expected}; the grid has holes"
            )

    os.makedirs(args.out, exist_ok=True)
    for shot_index, records in shots.items():
        path = os.path.join(args.out, f"rq_shot_{shot_index:03d}.png")
        write_atomic_png(
            lambda p, i=shot_index, r=records: plot_shot(
                plt, i, r, p, idx["source_height"]
            ),
            path,
        )

    label = f"{len(shots)} shots, {expected} points each, {os.path.basename(idx['source_path'])}"
    overview = os.path.join(args.out, "rq_overview.png")
    write_atomic_png(lambda p: plot_overview(plt, shots, p, label), overview)

    print(f"plots  : {len(shots)} per-shot + 1 overview in {args.out}")
    print(f"overview: {overview}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
