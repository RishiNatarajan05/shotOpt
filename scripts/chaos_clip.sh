#!/usr/bin/env bash
# Cut the short clip the Phase 5 chaos batch runs on.
#
# Why a separate, shorter clip at all: a chaos run has to redo real encode work,
# or a SIGKILL lands between jobs and tests nothing. The full 672-point grid
# takes about 40 minutes forced, so twenty runs of it would take most of a day
# and every failed invariant would cost 40 minutes to reproduce. A smaller clip
# with a smaller grid gives runs of a few minutes against exactly the same
# queue, scheduler, worker and invariants. What it does NOT prove is anything
# about scale; the fault-tolerance claim is confirmed once on the full grid
# afterwards, and that is recorded separately.
#
# The cut is taken from the clip that already exists rather than re-downloading
# the PNG sequence. The source is FFV1, which is mathematically lossless, so a
# re-encode to FFV1 is bit-exact on the decoded frames and the chaos clip is as
# good a VMAF reference as the full one.
set -euo pipefail

SRC="${SRC:-work/sources/tos_png_f4800+2880.mkv}"
START_FRAME="${START_FRAME:-0}"
NUM_FRAMES="${NUM_FRAMES:-480}"
OUT_DIR="${OUT_DIR:-work/sources}"
FPS_NUM="${FPS_NUM:-24}"
FPS_DEN="${FPS_DEN:-1}"

usage() {
  cat <<EOF
usage: $0 [options]

Cuts a short lossless clip out of an existing ShotOpt source clip, for the
Phase 5 chaos batch.

  --src PATH         source clip (default $SRC)
  --start-frame N    first frame of the cut, relative to the source (default $START_FRAME)
  --frames N         how many frames to cut (default $NUM_FRAMES = 20 s at 24 fps)
  --out-dir DIR      where to write (default $OUT_DIR)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --src) SRC="$2"; shift 2 ;;
    --start-frame) START_FRAME="$2"; shift 2 ;;
    --frames) NUM_FRAMES="$2"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage; exit 2 ;;
  esac
done

command -v ffmpeg >/dev/null || { echo "ffmpeg not found" >&2; exit 1; }
command -v ffprobe >/dev/null || { echo "ffprobe not found" >&2; exit 1; }
[[ -s "$SRC" ]] || { echo "source clip not found: $SRC (run: make source)" >&2; exit 1; }

END_FRAME=$((START_FRAME + NUM_FRAMES))
OUT="$OUT_DIR/chaos_f${START_FRAME}+${NUM_FRAMES}.mkv"
TMP="$OUT_DIR/.tmp-$(basename "$OUT")"

mkdir -p "$OUT_DIR"
echo "cutting frames [$START_FRAME,$END_FRAME) from $SRC"

# Selecting by frame number rather than by timestamp: the clip boundaries must
# not depend on where keyframes happen to fall, because every frame range
# downstream is counted from frame zero of this file.
ffmpeg -hide_banner -v error -y \
  -i "$SRC" \
  -vf "select=gte(n\,$START_FRAME)*lt(n\,$END_FRAME),setpts=N/FRAME_RATE/TB" \
  -frames:v "$NUM_FRAMES" \
  -an -sn -dn \
  -c:v ffv1 -level 3 -g 1 -pix_fmt yuv420p \
  -r "$FPS_NUM/$FPS_DEN" \
  "$TMP"
mv "$TMP" "$OUT"

# A short clip would silently shift every frame range downstream, so this is
# checked rather than assumed.
ACTUAL=$(ffprobe -hide_banner -v error -select_streams v:0 -count_frames \
         -show_entries stream=nb_read_frames -of csv=p=0 "$OUT" | tr -d ' \n,')
if [[ "$ACTUAL" != "$NUM_FRAMES" ]]; then
  echo "clip has $ACTUAL frames, expected $NUM_FRAMES" >&2
  exit 1
fi

SHA=$(shasum -a 256 "$OUT" | awk '{print $1}')
printf 'clip      : %s\nframes    : %s\nsha256    : %s\nbytes     : %s\n' \
  "$OUT" "$ACTUAL" "$SHA" "$(wc -c < "$OUT" | tr -d ' ')"
