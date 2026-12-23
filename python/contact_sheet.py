#!/usr/bin/env python3
"""Render a contact sheet so shot boundaries can be checked by eye.

For every boundary the detector found, the sheet shows the LAST frame of the
outgoing shot beside the FIRST frame of the incoming one. A correct cut shows
two visibly different images; a false positive shows two nearly identical ones;
a missed cut shows up as a pair that looks continuous where a scene change
plainly happened.

Each pair is labelled with the boundary frame, the shot indices, the detection
confidence and why the boundary exists, so a suspicious pair can be traced back
to its manifest entry.

Usage:
    python3 contact_sheet.py --manifest shots.json --output sheet.png
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile

# Matches the constants in detect_shots.py and internal/shots.
REASON_START = "start"
REASON_MAX_SPLIT = "max_split"


def extract_frames(ffmpeg: str, src: str, frames: list[int], out_dir: str,
                   width: int) -> dict[int, str]:
    """Extract every requested frame in a single decode pass.

    Frames are selected by index rather than timestamp, matching how the rest of
    the project addresses frames; a timestamp seek could land on a neighbouring
    frame and make a correct cut look wrong.

    One pass matters here: extracting frames one at a time re-decodes the source
    from the beginning for each, which on a 2880 frame lossless clip costs
    minutes. A single ``select`` over all wanted frames costs one pass, and the
    image2 muxer writes them in decode order, which is sorted frame order.
    """
    wanted = sorted(set(frames))
    expr = "+".join(f"eq(n\\,{f})" for f in wanted)
    pattern = os.path.join(out_dir, "tile_%05d.png")
    cmd = [
        ffmpeg, "-hide_banner", "-v", "error", "-nostdin", "-y",
        "-i", src,
        "-vf", f"select='{expr}',scale={width}:-2:flags=lanczos",
        "-fps_mode", "passthrough", "-start_number", "0",
        pattern,
    ]
    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(
            f"frame extraction failed\ncommand: {' '.join(cmd)}\n{proc.stderr.strip()}"
        )

    produced = sorted(f for f in os.listdir(out_dir) if f.startswith("tile_"))
    if len(produced) != len(wanted):
        # A count mismatch means the mapping from output file to source frame is
        # no longer trustworthy, and a mislabelled contact sheet is worse than
        # none at all.
        raise RuntimeError(
            f"asked for {len(wanted)} frames but ffmpeg wrote {len(produced)}; "
            "refusing to label frames that may be misaligned"
        )
    return {frame: os.path.join(out_dir, name)
            for frame, name in zip(wanted, produced)}


def build_sheet(ffmpeg: str, tiles: list[str], labels: list[str], out: str,
                columns: int, font: str) -> list[str]:
    """Tile the extracted frames into one image with a label on each.

    Returns the command that was run, so it can be reported and rerun.
    """
    cmd = [ffmpeg, "-hide_banner", "-v", "error", "-nostdin", "-y"]
    for t in tiles:
        cmd += ["-i", t]

    rows = (len(tiles) + columns - 1) // columns
    parts = []
    for i, label in enumerate(labels):
        text = label.replace("\\", "").replace(":", "\\:").replace("'", "")
        draw = (
            f"drawtext=fontfile={font}:text='{text}':x=6:y=6:fontsize=16:"
            f"fontcolor=white:box=1:boxcolor=black@0.65:boxborderw=4"
        )
        parts.append(f"[{i}:v]{draw}[t{i}]")
    concat_inputs = "".join(f"[t{i}]" for i in range(len(tiles)))
    # A 2px border between tiles keeps the pair boundary visible when two
    # adjacent frames happen to have similar edges.
    parts.append(
        f"{concat_inputs}concat=n={len(tiles)}:v=1:a=0[seq];"
        f"[seq]tile={columns}x{rows}:margin=4:padding=2:color=0x202020[out]"
    )
    cmd += ["-filter_complex", ";".join(parts), "-map", "[out]",
            "-frames:v", "1", "-update", "1", out]

    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(
            f"contact sheet failed\ncommand: {' '.join(cmd)}\n{proc.stderr.strip()}"
        )
    return cmd


def main(argv=None) -> int:
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--manifest", required=True, help="shots.json from detect_shots.py")
    p.add_argument("--output", required=True, help="PNG to write")
    p.add_argument("--source", default="",
                   help="override the source path recorded in the manifest")
    p.add_argument("--width", type=int, default=320, help="thumbnail width")
    p.add_argument("--max-boundaries", type=int, default=0,
                   help="render only the first N boundaries (0 = all)")
    p.add_argument("--low-confidence-only", action="store_true",
                   help="only boundaries the two detection signals disagreed on")
    p.add_argument("--ffmpeg", default="ffmpeg")
    p.add_argument("--font", default="/System/Library/Fonts/Supplemental/Arial.ttf")
    args = p.parse_args(argv)

    if shutil.which(args.ffmpeg) is None:
        print(f"contact_sheet: {args.ffmpeg} not found on PATH", file=sys.stderr)
        return 1
    if not os.path.exists(args.font):
        print(f"contact_sheet: font not found: {args.font}", file=sys.stderr)
        return 1

    with open(args.manifest) as fh:
        manifest = json.load(fh)
    src = args.source or manifest["source"]["path"]
    if not os.path.isfile(src):
        print(f"contact_sheet: source not found: {src}", file=sys.stderr)
        return 1

    shots = manifest["shots"]
    boundaries = [s for s in shots if s["start_reason"] != REASON_START]
    if args.low_confidence_only:
        boundaries = [s for s in boundaries if s["confidence"] == "low"]
    if args.max_boundaries > 0:
        boundaries = boundaries[: args.max_boundaries]

    if not boundaries:
        print("contact_sheet: no boundaries to render "
              "(a single-shot manifest, or no low-confidence cuts)")
        return 0

    print(f"rendering {len(boundaries)} boundaries from {src}")

    with tempfile.TemporaryDirectory() as td:
        # Collect every frame the sheet needs, then decode once.
        needed: list[int] = []
        for s_ in boundaries:
            needed.extend((s_["start_frame"] - 1, s_["start_frame"]))
        frame_files = extract_frames(args.ffmpeg, src, needed, td, args.width)

        tiles: list[str] = []
        labels: list[str] = []
        for s_ in boundaries:
            cut = s_["start_frame"]
            prev = shots[s_["index"] - 1]
            before, after = cut - 1, cut

            tiles.append(frame_files[before])
            tiles.append(frame_files[after])

            tag = "SPLIT" if s_["start_reason"] == REASON_MAX_SPLIT else s_["confidence"].upper()
            labels.append(f"shot {prev['index']} ends f{before}")
            labels.append(f"shot {s_['index']} starts f{after} [{tag}]")
            print(f"  cut at frame {cut:5d}: shot {prev['index']} -> {s_['index']} "
                  f"({tag}, mafd {s_['mafd']})")

        os.makedirs(os.path.dirname(os.path.abspath(args.output)) or ".", exist_ok=True)
        cmd = build_sheet(args.ffmpeg, tiles, labels, args.output,
                          columns=2, font=args.font)

    size = os.path.getsize(args.output)
    print()
    print(f"sheet    : {args.output} ({size} bytes)")
    print(f"layout   : 2 columns x {len(boundaries)} rows "
          "(left = last frame before the cut, right = first frame after)")
    print(f"command  : {' '.join(cmd[:14])} ... {args.output}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
