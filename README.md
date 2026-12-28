# ShotOpt

A per-shot video encoding optimizer. ShotOpt splits a video into shots, encodes
every shot across a grid of resolutions and CRFs, scores each encode with VMAF,
and then chooses one encode per shot so that total bitrate is minimised at a
target quality. Encode and score work runs on a fault-tolerant worker pool.

**Status: Phases 0-4 of 6 complete.** No worker-scaling numbers exist yet, the
fault-tolerance evidence is one manual kill rather than a distribution, and
only one source has been measured. Measurements so far
are in DESIGN.md ([Phase 0](DESIGN.md#5-phase-0-measurements),
[Phase 1](DESIGN.md#6-phase-1-measurements),
[Phase 2](DESIGN.md#7-phase-2-measurements),
[Phase 3](DESIGN.md#8-phase-3-measurements),
[Phase 4](DESIGN.md#9-phase-4-measurements)).

Current result, on one 2-minute animated clip (Tears of Steel, 1920x800):
per-shot selection needs **22.9% fewer bits than a fixed ladder** and **8.5%
fewer than a per-title hull** at equal VMAF, measured over the overlapping
quality range. The second figure is the meaningful one -- most of the first is
just the benefit of measuring the content, which per-title also gets.
Every number this repo reports comes with the command that produced it; nothing
is estimated.

Design and decisions: [DESIGN.md](DESIGN.md).
Test content licensing: [ATTRIBUTION.md](ATTRIBUTION.md) (written by the fetch script).

## Requirements

- Go 1.26+
- FFmpeg built with `--enable-libsvtav1` and `--enable-libvmaf`
- A libvmaf model file (path set in `configs/default.json`)
- Docker (only for Postgres, from Phase 4 on)
- Python 3.11+ (only for analysis and plots)

On macOS: `brew install ffmpeg go` provides all of the above.

`make doctor` verifies the toolchain and fails loudly if anything is missing,
rather than producing wrong numbers.

## Quick start

```bash
make doctor          # check machine and toolchain
make source          # download the CC-BY source and cut a 2-minute lossless clip
make sample          # encode 5 s with SVT-AV1 and print its measured VMAF
make detect          # find shot boundaries -> work/artifacts/shots.json
make shots           # validate the manifest and summarize it
make contact-sheet   # render every cut side by side for visual review
make grid            # encode and score every shot at every grid point
make grid-status     # summarize the search: cost, and each shot's RQ span
make venv            # Python virtualenv, for the plots only
make results         # choose per shot, package HLS, BD-rate table and plots
make test lint       # Go + Python unit tests, gofmt and go vet
```

### The encode grid

`make grid` encodes every shot at every point of the grid and scores each with
VMAF. The grid is defined in `configs/default.json` as fractions of the source
height, so no rung ever upscales
([D21](DESIGN.md#d21-grid-rungs-are-fractions-of-the-source-height)):

```json
"grid": { "fractions": [1.0, 0.667, 0.5, 0.333], "crfs": [20, 26, 32, 38, 44, 50] }
```

Every result is cached under a hash of its inputs -- source hash, frame range,
resolution, CRF, encoder settings and tool versions -- so a rerun does no work:

```bash
make grid-dry        # report how much of the search is already cached
make grid            # rerun: every job served from cache
```

Useful flags:

```bash
./bin/shotopt grid -shots 3          # one shot only; does not write grid.json
./bin/shotopt grid -jobs 2           # grid points in flight at once
./bin/shotopt grid -force            # redo cached work and check it reproduces
```

`-jobs` does not change the per-encode thread count, so a Phase 4 scaling number
is never confounded by a varying thread pool.

### Checking the shot detection by eye

`make contact-sheet` writes a PNG with one row per boundary: the last frame of
the outgoing shot on the left, the first frame of the incoming shot on the
right. A correct cut shows two visibly different images; a false positive shows
two nearly identical ones. Boundaries inserted to honour `max_frames` are
labelled `SPLIT` and should look continuous.

`make contact-sheet-review` renders only the boundaries the two detection
signals disagreed on, which are the ones worth checking first.

`make source` downloads ~4 GB of lossless PNG frames; see
[D9 in DESIGN.md](DESIGN.md#d9-lossless-ffv1-mezzanine-from-a-lossless-source)
for why the reference is not a compressed file. For a fast smoke test instead:

```bash
make source SOURCE_MODE=webm
make sample SOURCE_MODE=webm
```

### Choosing and packaging

`make results` runs the whole of Phase 3 in one command: it picks one encode
per shot, writes a playable HLS stream, and prints the BD-rate table with its
plots.

```bash
make optimize                      # choose per shot at configs' target_vmaf
make optimize TARGET_VMAF=80       # a lower target, which mixes resolutions
make optimize-list                 # ...and show the encode chosen for each shot
make package                       # write work/artifacts/hls/master.m3u8
make bdrate                        # BD-rate against both baselines
make serve                         # http://localhost:8000/hls/master.m3u8
```

The optimizer finds one Lagrange multiplier across all shots by bisection, so
a shot only gets more bits where they buy more quality per bit than anywhere
else in the video. Quality is weighted by frame count.

Three curves are compared, all built from the same 672 measured encodes:

| curve | what it is |
|---|---|
| fixed-ladder | rungs declared in advance, applied to any content |
| per-title | the best single setting for this whole video at each rate |
| per-shot | one multiplier across all shots; each shot picks its own setting |

### Resolution changes inside one stream

Shots can be at different resolutions, so each becomes one fragmented-MP4
segment with its own `EXT-X-MAP` initialisation segment, and every resolution
change is marked `EXT-X-DISCONTINUITY`. This works because each shot was
encoded as a closed GOP starting on a keyframe, with no references across shot
boundaries, so every segment decodes independently.

`make package` verifies the result by decoding the finished playlist end to
end and checking it yields exactly the source's frame count -- 2880, across 18
mid-stream resolution changes at `TARGET_VMAF=80`. That is a full decode by
ffmpeg, **not** a check that a browser plays it; browser playback is
unverified.

### Running it distributed

The same work, as a DAG on a Postgres-backed queue:

```bash
make db-up                      # Postgres 17 in Docker
make run-fresh WORKERS=4        # enqueue 1374 jobs and run them
make watch                      # live progress, refreshed
```

```
dag       : 1374 jobs
            extract   28
            encode    672
            score     672
            optimize  1
            package   1
```

Encode and score are separate stages because scoring was measured at 51% of
the search's wall time; fusing them would cap the speedup at about half the
hardware.

Workers are separate processes, not goroutines, so Phase 5 can SIGKILL them
for real. Jobs are claimed with `FOR UPDATE SKIP LOCKED`, held under a lease,
and renewed by heartbeat. Every claim bumps a **fencing token** that the
worker must present to commit, so a worker paused past its lease cannot write
a result after its job was reassigned. Every worker runs the reaper on its own
ticker, so there is no single point of failure.

A distributed run produces **byte-identical** `grid.json` and `selection.json`
to the single-machine run. That holds because the worker calls the same
`grid.EncodeOne`, `grid.ScoreOne` and `opt.BuildSelection` the local path
does, rather than reimplementing them.

```bash
make test-postgres              # 23 queue integration tests against real Postgres
make run-force WORKERS=8        # ignore the cache; what scaling runs will use
```

## Layout

```
cmd/shotopt/         CLI
internal/config/     run configuration (everything that can move a number)
internal/ffx/        every FFmpeg command line the project issues
internal/shots/      shot manifest loading and the tiling invariant
internal/cache/      content-addressed cache keys for encode and score jobs
internal/grid/       the encode-and-score search: plan, run, store results
internal/opt/        hulls, the Lagrangian optimizer, baselines, brute force
internal/pack/       HLS packaging, including fMP4 timeline placement
internal/queue/      Postgres job queue: claims, leases, fences, reaper
internal/sched/      the job DAG and the worker that executes it
internal/toolver/    exact tool versions, used in cache keys
scripts/             source fetch
configs/             default run configuration
python/              shot detection, contact sheets, plots, BD-rate, tests
work/                downloaded sources and generated artifacts (gitignored)
```

## Roadmap

| Phase | Scope | Status |
|---|---|---|
| 0 | environment, repo, CI, source fetch, sample encode + score | done |
| 1 | shot detection with a frame-exact manifest | done |
| 2 | encode grid, VMAF scoring, content-addressed cache | done |
| 3 | convex hull + Lagrangian optimiser, HLS packaging, BD-rate | done |
| 4 | Postgres job DAG, leases, fencing tokens, retries | done |
| 5 | chaos testing and invariant checks | next |
| 6 | benchmarks across content types, full results | |

## License

Project code: MIT (see [LICENSE](LICENSE)).
Test video is not part of this project and remains under its own license; see
ATTRIBUTION.md.
