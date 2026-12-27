# ShotOpt

A per-shot video encoding optimizer. ShotOpt splits a video into shots, encodes
every shot across a grid of resolutions and CRFs, scores each encode with VMAF,
and then chooses one encode per shot so that total bitrate is minimised at a
target quality. Encode and score work runs on a fault-tolerant worker pool.

**Status: Phases 0-2 of 6 complete.** No BD-rate or worker-scaling results exist
yet. Measurements so far are in DESIGN.md
([Phase 0](DESIGN.md#5-phase-0-measurements), [Phase 1](DESIGN.md#6-phase-1-measurements),
[Phase 2](DESIGN.md#7-phase-2-measurements)).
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
make venv && make plots   # rate-quality plot per shot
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

## Layout

```
cmd/shotopt/         CLI
internal/config/     run configuration (everything that can move a number)
internal/ffx/        every FFmpeg command line the project issues
internal/shots/      shot manifest loading and the tiling invariant
internal/cache/      content-addressed cache keys for encode and score jobs
internal/grid/       the encode-and-score search: plan, run, store results
internal/toolver/    exact tool versions, used in cache keys
scripts/             source fetch
configs/             default run configuration
python/              shot detection, contact sheets, rate-quality plots, tests
work/                downloaded sources and generated artifacts (gitignored)
```

## Roadmap

| Phase | Scope | Status |
|---|---|---|
| 0 | environment, repo, CI, source fetch, sample encode + score | done |
| 1 | shot detection with a frame-exact manifest | done |
| 2 | encode grid, VMAF scoring, content-addressed cache | done |
| 3 | convex hull + Lagrangian optimiser, HLS packaging, BD-rate | next |
| 4 | Postgres job DAG, leases, fencing tokens, retries | |
| 5 | chaos testing and invariant checks | |
| 6 | benchmarks across content types, full results | |

## License

Project code: MIT (see [LICENSE](LICENSE)).
Test video is not part of this project and remains under its own license; see
ATTRIBUTION.md.
