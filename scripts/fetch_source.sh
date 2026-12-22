#!/usr/bin/env bash
# Fetch a Creative Commons test source and cut a frame-accurate clip from it.
#
# Default source: "Tears of Steel" (Blender Foundation, Mango open movie project),
# CC-BY 3.0, hosted by Xiph.org as a lossless 1920x800 24fps PNG frame sequence.
# The PNG sequence is used rather than the distributed webm so that the reference
# for VMAF is not itself a compressed file. The webm mode is available as a fast
# path for smoke tests; results from it are not comparable to PNG-mode results and
# the output filename records which was used.
#
# Everything this script downloads is recorded in ATTRIBUTION.md with its license.
set -euo pipefail

MODE="png"
START_FRAME=4800      # ~00:03:20 at 24 fps; a dialogue+action stretch with several cuts
NUM_FRAMES=2880       # 120 s at 24 fps
JOBS=8
OUT_DIR="work/sources"
KEEP_FRAMES=0

BASE="https://media.xiph.org/tearsofsteel"
PNG_DIR="$BASE/tearsofsteel-1080-png"
PNG_PATTERN="graded_edit_final_%05d.png"
WEBM_URL="$BASE/tears_of_steel_1080p.webm"
SRC_FPS_NUM=24
SRC_FPS_DEN=1
SRC_TOTAL_FRAMES=17620
TITLE="Tears of Steel"
AUTHOR="Blender Foundation"
LICENSE="Creative Commons Attribution 3.0 Unported (CC BY 3.0)"
LICENSE_URL="https://creativecommons.org/licenses/by/3.0/"
PROJECT_URL="https://mango.blender.org/"

usage() {
  cat <<EOF
usage: $0 [options]

  --mode png|webm     png = lossless PNG frames (default, large download)
                      webm = compressed distribution file (fast, lossy reference)
  --start-frame N     first source frame of the clip (default $START_FRAME)
  --frames N          clip length in frames (default $NUM_FRAMES = 120 s at 24 fps)
  --jobs N            parallel downloads in png mode (default $JOBS)
  --out DIR           output directory (default $OUT_DIR)
  --keep-frames       keep the downloaded PNG frames after assembly
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) MODE="$2"; shift 2 ;;
    --start-frame) START_FRAME="$2"; shift 2 ;;
    --frames) NUM_FRAMES="$2"; shift 2 ;;
    --jobs) JOBS="$2"; shift 2 ;;
    --out) OUT_DIR="$2"; shift 2 ;;
    --keep-frames) KEEP_FRAMES=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage; exit 2 ;;
  esac
done

command -v ffmpeg >/dev/null || { echo "ffmpeg not found" >&2; exit 1; }
command -v curl   >/dev/null || { echo "curl not found" >&2; exit 1; }

END_FRAME=$((START_FRAME + NUM_FRAMES))
if (( END_FRAME > SRC_TOTAL_FRAMES )); then
  echo "requested frames [$START_FRAME,$END_FRAME) exceed the source's $SRC_TOTAL_FRAMES frames" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"
CLIP="$OUT_DIR/tos_${MODE}_f${START_FRAME}+${NUM_FRAMES}.mkv"
# Written to a hidden sibling and renamed on success, so an interrupted run
# leaves no partial clip that looks finished. The temp name keeps the .mkv
# extension because FFmpeg picks its muxer from the filename.
CLIP_TMP="$OUT_DIR/.tmp-tos_${MODE}_f${START_FRAME}+${NUM_FRAMES}.mkv"

if [[ -f "$CLIP" ]]; then
  echo "clip already present: $CLIP"
  echo "delete it to re-cut"
  exit 0
fi

fetch_png() {
  local frames_dir="$OUT_DIR/.frames_f${START_FRAME}+${NUM_FRAMES}"
  mkdir -p "$frames_dir"

  local attempt=0 got=0
  # Several passes rather than one: a single transient HTTP failure makes xargs
  # exit non-zero, and with `set -e` that would abandon thousands of frames that
  # downloaded fine. Each pass skips frames already on disk, so a retry is cheap.
  # The authoritative gate is the frame count, checked after the last pass.
  while (( attempt < 3 )); do
    attempt=$((attempt + 1))
    got=$(find "$frames_dir" -name '*.png' -size +0 | wc -l | tr -d ' ')
    if (( got == NUM_FRAMES )); then break; fi
    echo "pass $attempt: have $got/$NUM_FRAMES frames, downloading from $PNG_DIR (jobs=$JOBS)"
    seq "$((START_FRAME + 1))" "$END_FRAME" \
    | xargs -P "$JOBS" -I{} bash -c '
        n="$1"; dir="$2"; url_dir="$3"; pat="$4"
        name=$(printf "$pat" "$n")
        dest="$dir/$name"
        # Resume-safe: a frame already fully downloaded is not fetched again.
        if [[ -s "$dest" ]]; then exit 0; fi
        curl -fsS --retry 5 --retry-delay 2 --retry-all-errors --max-time 120 \
             -o "$dest.part" "$url_dir/$name" || { echo "FAILED $name" >&2; exit 1; }
        mv "$dest.part" "$dest"
      ' _ {} "$frames_dir" "$PNG_DIR" "$PNG_PATTERN" || true
  done

  got=$(find "$frames_dir" -name '*.png' -size +0 | wc -l | tr -d ' ')
  if [[ "$got" != "$NUM_FRAMES" ]]; then
    echo "downloaded $got of $NUM_FRAMES frames after $attempt passes; aborting rather than cutting a short clip" >&2
    exit 1
  fi
  echo "assembling $got frames into a lossless FFV1 clip"
  # FFV1 is mathematically lossless, so the VMAF reference carries no extra
  # compression of our own. -start_number selects the first PNG of the range.
  ffmpeg -hide_banner -v error -y \
    -framerate "$SRC_FPS_NUM/$SRC_FPS_DEN" \
    -start_number "$((START_FRAME + 1))" \
    -i "$frames_dir/$PNG_PATTERN" \
    -frames:v "$NUM_FRAMES" \
    -an -sn -dn \
    -c:v ffv1 -level 3 -g 1 -pix_fmt yuv420p \
    "$CLIP_TMP"
  mv "$CLIP_TMP" "$CLIP"

  if [[ "$KEEP_FRAMES" == "0" ]]; then
    rm -rf "$frames_dir"
  fi
}

fetch_webm() {
  local full="$OUT_DIR/tears_of_steel_1080p.webm"
  if [[ ! -s "$full" ]]; then
    echo "downloading $WEBM_URL"
    curl -fL --retry 5 --retry-delay 2 --retry-all-errors -C - -o "$full.part" "$WEBM_URL"
    mv "$full.part" "$full"
  fi
  echo "cutting frames [$START_FRAME,$END_FRAME) losslessly into FFV1"
  # Cut by frame number so the clip boundaries do not depend on keyframe
  # placement in the source.
  ffmpeg -hide_banner -v error -y \
    -i "$full" \
    -vf "select=gte(n\,$START_FRAME)*lt(n\,$END_FRAME),setpts=N/FRAME_RATE/TB" \
    -frames:v "$NUM_FRAMES" \
    -an -sn -dn \
    -c:v ffv1 -level 3 -g 1 -pix_fmt yuv420p \
    -r "$SRC_FPS_NUM/$SRC_FPS_DEN" \
    "$CLIP_TMP"
  mv "$CLIP_TMP" "$CLIP"
}

case "$MODE" in
  png)  fetch_png ;;
  webm) fetch_webm ;;
  *) echo "unknown mode: $MODE (expected png or webm)" >&2; exit 2 ;;
esac

# Verify the clip has exactly the frames that were asked for. A short clip would
# silently shift every frame range downstream.
ACTUAL=$(ffprobe -hide_banner -v error -select_streams v:0 -count_frames \
         -show_entries stream=nb_read_frames -of csv=p=0 "$CLIP" | tr -d ' \n,')
if [[ "$ACTUAL" != "$NUM_FRAMES" ]]; then
  echo "clip has $ACTUAL frames, expected $NUM_FRAMES" >&2
  exit 1
fi

SHA=$(shasum -a 256 "$CLIP" | awk '{print $1}')
BYTES=$(wc -c < "$CLIP" | tr -d ' ')

cat > ATTRIBUTION.md <<EOF
# Source attribution

Test content used by this repository is not original work. It is redistributed
under the license below, and no source file is committed to git.

## $TITLE

- Author: $AUTHOR ($PROJECT_URL)
- License: $LICENSE
- License text: $LICENSE_URL
- Obtained from: Xiph.org media archive, <$BASE/>
- Mode used: \`$MODE\`
$(if [[ "$MODE" == "png" ]]; then
    echo "- Exact files: \`$PNG_DIR/$PNG_PATTERN\`, frames $((START_FRAME + 1)) to $END_FRAME"
  else
    echo "- Exact file: \`$WEBM_URL\`"
  fi)

### Clip derived for this project

| field | value |
|---|---|
| path | \`$CLIP\` |
| source frame range | \`[$START_FRAME, $END_FRAME)\` (0-indexed) |
| frames | $NUM_FRAMES |
| frame rate | $SRC_FPS_NUM/$SRC_FPS_DEN |
| container / codec | Matroska / FFV1 level 3 (mathematically lossless) |
| pixel format | yuv420p |
| size on disk | $BYTES bytes |
| sha256 | \`$SHA\` |

Reproduce with:

\`\`\`
./scripts/fetch_source.sh --mode $MODE --start-frame $START_FRAME --frames $NUM_FRAMES
\`\`\`

Attribution required by CC BY 3.0: "$TITLE" by $AUTHOR, licensed under
CC BY 3.0. Changes made: a $NUM_FRAMES frame excerpt was extracted and stored
losslessly; no audio is retained.
EOF

echo
echo "clip     : $CLIP"
echo "frames   : $ACTUAL (verified by decoding)"
echo "bytes    : $BYTES"
echo "sha256   : $SHA"
echo "license  : $LICENSE -> ATTRIBUTION.md"
