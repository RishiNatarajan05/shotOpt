#!/usr/bin/env python3
"""Detect shot boundaries and write a frame-exact shot manifest.

The signal comes from FFmpeg's ``scdet`` filter, which reports a mean absolute
frame difference (MAFD) for every frame. The decisions made on top of that
signal -- where a cut is, how short a shot may be, how a long shot is split, and
the guarantee that the shots tile the video exactly -- are implemented here and
unit tested on synthetic signals, because those decisions are what Phase 2
depends on.

Two independent verdicts are computed per frame:

* an adaptive rolling-median rule over the raw MAFD (this module's own), and
* ``scdet``'s built-in ``score``, which subtracts a running MAFD level.

Where they disagree the boundary is marked low confidence rather than silently
trusted. See DESIGN.md D15-D18.

Usage:
    python3 detect_shots.py --input SRC --output shots.json [options]
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass, asdict, field

# Boundary reasons recorded in the manifest, so a consumer can tell a detected
# cut from a boundary this program inserted for its own reasons.
REASON_START = "start"            # frame 0; always a boundary
REASON_CUT = "cut"                # detected scene change
REASON_MAX_SPLIT = "max_split"    # inserted to honour max_frames

CONF_HIGH = "high"                # both signals agree
CONF_LOW = "low"                  # only one signal fired
CONF_NA = "n/a"                   # not a detected cut (start, or a forced split)


@dataclass
class Shot:
    index: int
    start_frame: int
    end_frame: int          # exclusive
    frames: int
    start_reason: str
    confidence: str
    mafd: float             # MAFD at start_frame
    scdet_score: float      # scdet's own score at start_frame


@dataclass
class Boundary:
    """An interior cut candidate: the first frame of a new shot."""
    frame: int
    mafd: float
    score: float
    reason: str = REASON_CUT
    confidence: str = CONF_NA
    strength: float = 0.0   # used to decide which boundary to drop first


# --------------------------------------------------------------------------
# Signal extraction
# --------------------------------------------------------------------------

def parse_scdet_metadata(lines) -> tuple[list[float], list[float]]:
    """Parse ``metadata=print`` output from the scdet filter.

    Returns (mafd, score), one entry per frame in decode order. Frames are
    indexed by position, not by the ``frame:N`` label, because the label counts
    frames the filter saw and we require a dense array; a missing entry is an
    error rather than something to interpolate over.
    """
    mafd: list[float] = []
    score: list[float] = []
    seen_frames = 0
    for raw in lines:
        line = raw.strip()
        if line.startswith("frame:"):
            seen_frames += 1
        elif line.startswith("lavfi.scd.mafd="):
            mafd.append(float(line.split("=", 1)[1]))
        elif line.startswith("lavfi.scd.score="):
            score.append(float(line.split("=", 1)[1]))
    if len(mafd) != len(score):
        raise ValueError(
            f"scdet produced {len(mafd)} mafd values but {len(score)} score "
            "values; the signal is not usable"
        )
    if seen_frames and seen_frames != len(mafd):
        raise ValueError(
            f"scdet reported {seen_frames} frames but {len(mafd)} mafd values; "
            "refusing to detect on a sparse signal"
        )
    return mafd, score


def extract_signal(ffmpeg: str, src: str) -> tuple[list[float], list[float]]:
    """Run one decode pass and return the per-frame MAFD and scdet score.

    ``threshold=0`` with ``sc_pass=1`` makes scdet emit metadata for every
    frame instead of only for the ones it considers cuts, which is what an
    independent thresholding rule needs.
    """
    with tempfile.TemporaryDirectory() as td:
        meta = os.path.join(td, "scdet.txt")
        cmd = [
            ffmpeg, "-hide_banner", "-v", "error", "-nostdin",
            "-i", src,
            "-vf", f"scdet=threshold=0:sc_pass=1,metadata=print:file={meta}",
            "-an", "-sn", "-dn", "-f", "null", "-",
        ]
        proc = subprocess.run(cmd, capture_output=True, text=True)
        if proc.returncode != 0:
            raise RuntimeError(
                f"scdet pass failed\ncommand: {' '.join(cmd)}\n{proc.stderr.strip()}"
            )
        with open(meta, "r") as fh:
            return parse_scdet_metadata(fh)


# --------------------------------------------------------------------------
# Thresholding
# --------------------------------------------------------------------------

def rolling_median(signal: list[float], index: int, window: int) -> float:
    """Median of signal around index, excluding index itself.

    The median rather than the mean: the value being judged is by definition an
    outlier when it is a cut, and a mean over a window containing it is dragged
    towards it, which makes a real cut look less exceptional than it is.
    Excluding the index removes that contamination entirely.
    """
    lo = max(1, index - window)
    hi = min(len(signal), index + window + 1)
    neighbours = [signal[j] for j in range(lo, hi) if j != index]
    if not neighbours:
        return 0.0
    return statistics.median(neighbours)


def adaptive_candidates(
    mafd: list[float], window: int, ratio: float, floor: float, median_floor: float
) -> list[int]:
    """Frames whose MAFD stands out against their local neighbourhood.

    A frame is a candidate when it clears both tests:

    * an absolute floor, so a quiet scene's tiny fluctuations never qualify
      however exceptional they look in relative terms, and
    * a ratio against the local rolling median, so a sustained high-motion
      stretch does not read as a continuous run of cuts.

    ``median_floor`` keeps the ratio test meaningful when the local median is
    near zero (a static shot), where any ratio would otherwise be satisfied.
    """
    out = []
    for i in range(1, len(mafd)):
        if mafd[i] < floor:
            continue
        med = max(rolling_median(mafd, i, window), median_floor)
        if mafd[i] >= ratio * med:
            out.append(i)
    return out


def suppress_neighbours(candidates: list[int], signal: list[float], min_gap: int) -> list[int]:
    """Collapse candidates closer together than min_gap, keeping the strongest.

    A hard cut can set off the frames immediately after it, since the new shot's
    first frames also differ sharply from the old shot. Only the strongest frame
    of such a run is the cut.
    """
    kept: list[int] = []
    for c in candidates:
        if kept and c - kept[-1] < min_gap:
            if signal[c] > signal[kept[-1]]:
                kept[-1] = c
            continue
        kept.append(c)
    return kept


# --------------------------------------------------------------------------
# Length enforcement
# --------------------------------------------------------------------------

def enforce_min_length(
    boundaries: list[Boundary], total_frames: int, min_frames: int
) -> list[Boundary]:
    """Drop boundaries until no shot is shorter than min_frames.

    When a shot is too short, one of the two boundaries enclosing it has to go.
    The weaker one is dropped: the shot is merged into whichever side it is less
    clearly separated from. Ties break towards the later boundary so the result
    is deterministic.

    The first shot starts at frame 0, which is not a droppable boundary, so a
    too-short first shot is merged forward by dropping the boundary that ends it.
    """
    bounds = sorted(boundaries, key=lambda b: b.frame)
    while bounds:
        starts = [0] + [b.frame for b in bounds]
        ends = [b.frame for b in bounds] + [total_frames]
        lengths = [e - s for s, e in zip(starts, ends)]

        short = next((i for i, n in enumerate(lengths) if n < min_frames), None)
        if short is None:
            break

        # bounds[i-1] opens shot i, bounds[i] closes it. Shot 0 has no opening
        # boundary, and the last shot has no closing one.
        left = bounds[short - 1] if short > 0 else None
        right = bounds[short] if short < len(bounds) else None
        if left is None and right is None:
            break
        if left is None:
            victim = right
        elif right is None:
            victim = left
        else:
            victim = left if left.strength < right.strength else right
        bounds.remove(victim)
    return bounds


def enforce_max_length(
    boundaries: list[Boundary], total_frames: int, max_frames: int, min_frames: int
) -> list[Boundary]:
    """Insert boundaries so no shot is longer than max_frames.

    A long shot is divided into equal parts rather than cut at arbitrary points,
    so the pieces are comparable in Phase 2. The number of parts is reduced if an
    even division would create a piece below min_frames, because honouring
    max_frames is not worth violating min_frames.

    Inserted boundaries are marked ``max_split``: they are not detected cuts, and
    a consumer that cares about real scene changes must be able to tell.
    """
    bounds = sorted(boundaries, key=lambda b: b.frame)
    starts = [0] + [b.frame for b in bounds]
    ends = [b.frame for b in bounds] + [total_frames]

    inserted: list[Boundary] = []
    for s, e in zip(starts, ends):
        length = e - s
        if length <= max_frames:
            continue
        parts = math.ceil(length / max_frames)
        while parts > 1 and length // parts < min_frames:
            parts -= 1
        if parts < 2:
            continue
        for p in range(1, parts):
            frame = s + (length * p) // parts
            if frame <= s or frame >= e:
                continue
            inserted.append(
                Boundary(frame=frame, mafd=0.0, score=0.0,
                         reason=REASON_MAX_SPLIT, confidence=CONF_NA, strength=0.0)
            )
    return sorted(bounds + inserted, key=lambda b: b.frame)


# --------------------------------------------------------------------------
# Manifest assembly
# --------------------------------------------------------------------------

def build_shots(boundaries: list[Boundary], total_frames: int,
                mafd: list[float], score: list[float]) -> list[Shot]:
    """Turn interior boundaries into contiguous [start, end) shots."""
    frames_at = sorted(b.frame for b in boundaries)
    by_frame = {b.frame: b for b in boundaries}

    starts = [0] + frames_at
    ends = frames_at + [total_frames]

    shots: list[Shot] = []
    for i, (s, e) in enumerate(zip(starts, ends)):
        b = by_frame.get(s)
        shots.append(Shot(
            index=i,
            start_frame=s,
            end_frame=e,
            frames=e - s,
            start_reason=b.reason if b else REASON_START,
            confidence=b.confidence if b else CONF_NA,
            mafd=round(mafd[s], 4) if s < len(mafd) else 0.0,
            scdet_score=round(score[s], 4) if s < len(score) else 0.0,
        ))
    return shots


def assert_tiling(shots: list[Shot], total_frames: int) -> None:
    """Verify the shots cover every frame exactly once.

    This is the invariant Phase 2 and Phase 3 rest on: each shot is encoded
    independently and the selected encodes are concatenated, so a gap drops
    frames from the output and an overlap duplicates them. Checked here, and
    again in Go when the manifest is loaded.
    """
    if not shots:
        raise AssertionError("manifest contains no shots")
    if shots[0].start_frame != 0:
        raise AssertionError(f"first shot starts at {shots[0].start_frame}, not 0")
    if shots[-1].end_frame != total_frames:
        raise AssertionError(
            f"last shot ends at {shots[-1].end_frame}, not {total_frames}"
        )
    for i, sh in enumerate(shots):
        if sh.index != i:
            raise AssertionError(f"shot at position {i} has index {sh.index}")
        if sh.end_frame <= sh.start_frame:
            raise AssertionError(
                f"shot {i} is empty or inverted: [{sh.start_frame}, {sh.end_frame})"
            )
        if sh.frames != sh.end_frame - sh.start_frame:
            raise AssertionError(
                f"shot {i} frames={sh.frames} disagrees with its range "
                f"[{sh.start_frame}, {sh.end_frame})"
            )
    for prev, nxt in zip(shots, shots[1:]):
        if nxt.start_frame != prev.end_frame:
            raise AssertionError(
                f"shot {prev.index} ends at {prev.end_frame} but shot "
                f"{nxt.index} starts at {nxt.start_frame}: "
                f"{'gap' if nxt.start_frame > prev.end_frame else 'overlap'}"
            )
    covered = sum(sh.frames for sh in shots)
    if covered != total_frames:
        raise AssertionError(
            f"shots cover {covered} frames but the source has {total_frames}"
        )


def detect(mafd: list[float], score: list[float], total_frames: int,
           window: int, ratio: float, floor: float, median_floor: float,
           score_threshold: float, min_frames: int, max_frames: int,
           suppress_gap: int) -> tuple[list[Shot], dict]:
    """Run the full detection pipeline over an already-extracted signal.

    Kept separate from I/O so it can be tested on synthetic signals.
    """
    adaptive = suppress_neighbours(
        adaptive_candidates(mafd, window, ratio, floor, median_floor),
        mafd, suppress_gap)
    builtin = suppress_neighbours(
        [i for i in range(1, len(score)) if score[i] >= score_threshold],
        score, suppress_gap)

    adaptive_set, builtin_set = set(adaptive), set(builtin)
    union = sorted(adaptive_set | builtin_set)

    boundaries = [
        Boundary(
            frame=i,
            mafd=mafd[i],
            score=score[i],
            reason=REASON_CUT,
            # Agreement between two independently derived verdicts is the only
            # confidence signal available without ground truth, so it is
            # reported rather than resolved.
            confidence=CONF_HIGH if i in adaptive_set and i in builtin_set else CONF_LOW,
            strength=max(mafd[i], score[i]),
        )
        for i in union
    ]

    after_min = enforce_min_length(boundaries, total_frames, min_frames)
    final = enforce_max_length(after_min, total_frames, max_frames, min_frames)
    shots = build_shots(final, total_frames, mafd, score)
    assert_tiling(shots, total_frames)

    stats = {
        "candidates_adaptive": len(adaptive),
        "candidates_scdet_score": len(builtin),
        "candidates_agreed": len(adaptive_set & builtin_set),
        "candidates_adaptive_only": len(adaptive_set - builtin_set),
        "candidates_scdet_only": len(builtin_set - adaptive_set),
        "boundaries_dropped_by_min_length": len(boundaries) - len(after_min),
        "boundaries_added_by_max_length": len(final) - len(after_min),
        "shots": len(shots),
        "shots_low_confidence": sum(1 for s in shots if s.confidence == CONF_LOW),
        "shots_from_max_split": sum(1 for s in shots if s.start_reason == REASON_MAX_SPLIT),
    }
    lengths = [s.frames for s in shots]
    stats.update({
        "shot_frames_min": min(lengths),
        "shot_frames_median": int(statistics.median(lengths)),
        "shot_frames_max": max(lengths),
        "shot_frames_mean": round(statistics.mean(lengths), 2),
    })
    return shots, stats


# --------------------------------------------------------------------------
# Source inspection
# --------------------------------------------------------------------------

def probe_source(ffprobe: str, src: str) -> dict:
    """Read width, height, frame rate and an exact frame count.

    The frame count comes from decoding (``-count_frames``) rather than from
    container metadata, which is frequently absent or wrong and cannot be the
    basis of a coverage guarantee.
    """
    cmd = [
        ffprobe, "-hide_banner", "-v", "error",
        "-select_streams", "v:0", "-count_frames",
        "-show_entries",
        "stream=width,height,r_frame_rate,nb_read_frames,pix_fmt,codec_name",
        "-of", "json", src,
    ]
    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(f"ffprobe failed: {proc.stderr.strip()}")
    st = json.loads(proc.stdout)["streams"][0]
    num, _, den = st["r_frame_rate"].partition("/")
    return {
        "width": int(st["width"]),
        "height": int(st["height"]),
        "fps_num": int(num),
        "fps_den": int(den or 1),
        "frames": int(st["nb_read_frames"]),
        "pix_fmt": st.get("pix_fmt", ""),
        "codec_name": st.get("codec_name", ""),
    }


def sha256_file(path: str, chunk: int = 1 << 22) -> str:
    """Content hash of the source, which becomes part of Phase 2's cache key."""
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for block in iter(lambda: fh.read(chunk), b""):
            h.update(block)
    return h.hexdigest()


def tool_versions(ffmpeg: str) -> dict:
    proc = subprocess.run([ffmpeg, "-hide_banner", "-version"],
                          capture_output=True, text=True)
    first = proc.stdout.splitlines()[0] if proc.stdout else ""
    version = first.split()[2] if len(first.split()) > 2 else "unknown"
    return {"ffmpeg": version}


# --------------------------------------------------------------------------
# CLI
# --------------------------------------------------------------------------

def main(argv=None) -> int:
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--input", required=True, help="source video")
    p.add_argument("--output", required=True, help="path to write shots.json")
    p.add_argument("--min-frames", type=int, default=24)
    p.add_argument("--max-frames", type=int, default=240)
    p.add_argument("--window", type=int, default=15,
                   help="rolling median half-window, in frames")
    p.add_argument("--ratio", type=float, default=3.0,
                   help="how far above the local median a cut must stand")
    p.add_argument("--floor", type=float, default=8.0,
                   help="absolute MAFD floor for a cut candidate")
    p.add_argument("--median-floor", type=float, default=0.5,
                   help="lower bound on the local median used in the ratio test")
    p.add_argument("--score-threshold", type=float, default=10.0,
                   help="threshold on scdet's own score, the cross-check signal")
    p.add_argument("--suppress-gap", type=int, default=24,
                   help="collapse candidates closer together than this")
    p.add_argument("--ffmpeg", default="ffmpeg")
    p.add_argument("--ffprobe", default="ffprobe")
    p.add_argument("--no-hash", action="store_true",
                   help="skip the source content hash (faster, but the manifest "
                        "cannot key a Phase 2 cache)")
    args = p.parse_args(argv)

    for tool in (args.ffmpeg, args.ffprobe):
        if shutil.which(tool) is None:
            print(f"detect_shots: {tool} not found on PATH", file=sys.stderr)
            return 1
    if not os.path.isfile(args.input):
        print(f"detect_shots: no such file: {args.input}", file=sys.stderr)
        return 1

    started = time.time()
    source = probe_source(args.ffprobe, args.input)
    mafd, score = extract_signal(args.ffmpeg, args.input)

    if len(mafd) != source["frames"]:
        print(
            f"detect_shots: scdet saw {len(mafd)} frames but the source decodes "
            f"to {source['frames']}; refusing to build a manifest that cannot "
            "cover every frame",
            file=sys.stderr,
        )
        return 1

    shots, stats = detect(
        mafd, score, source["frames"],
        window=args.window, ratio=args.ratio, floor=args.floor,
        median_floor=args.median_floor, score_threshold=args.score_threshold,
        min_frames=args.min_frames, max_frames=args.max_frames,
        suppress_gap=args.suppress_gap,
    )

    manifest = {
        "schema": "shotopt.shots/1",
        "source": {
            "path": args.input,
            "sha256": "" if args.no_hash else sha256_file(args.input),
            **source,
        },
        "detector": {
            "name": "scdet-adaptive",
            "params": {
                "window": args.window,
                "ratio": args.ratio,
                "floor": args.floor,
                "median_floor": args.median_floor,
                "score_threshold": args.score_threshold,
                "suppress_gap": args.suppress_gap,
                "min_frames": args.min_frames,
                "max_frames": args.max_frames,
            },
            "tool_versions": tool_versions(args.ffmpeg),
            "wall_seconds": round(time.time() - started, 2),
        },
        "stats": stats,
        "shots": [asdict(s) for s in shots],
    }

    os.makedirs(os.path.dirname(os.path.abspath(args.output)) or ".", exist_ok=True)
    tmp = os.path.join(os.path.dirname(os.path.abspath(args.output)),
                       ".tmp-" + os.path.basename(args.output))
    with open(tmp, "w") as fh:
        json.dump(manifest, fh, indent=2)
        fh.write("\n")
    os.replace(tmp, args.output)

    print(f"source  : {args.input}")
    print(f"          {source['width']}x{source['height']}, "
          f"{source['fps_num']}/{source['fps_den']} fps, {source['frames']} frames")
    print(f"signal  : {len(mafd)} MAFD values from one scdet pass")
    print(f"cuts    : adaptive {stats['candidates_adaptive']}, "
          f"scdet score {stats['candidates_scdet_score']}, "
          f"agreed {stats['candidates_agreed']}")
    print(f"length  : dropped {stats['boundaries_dropped_by_min_length']} for min_frames, "
          f"added {stats['boundaries_added_by_max_length']} for max_frames")
    print(f"shots   : {stats['shots']} covering all {source['frames']} frames "
          f"(min {stats['shot_frames_min']}, median {stats['shot_frames_median']}, "
          f"max {stats['shot_frames_max']})")
    print(f"manifest: {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
