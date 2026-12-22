# ShotOpt - design and decisions

ShotOpt splits a video into shots, encodes every shot across a grid of
resolutions and CRFs, scores each encode with VMAF, and then picks one encode
per shot so that total bitrate is minimised at a target quality. The encode and
score work runs on a fault-tolerant worker pool backed by Postgres.

This document records architecture, data flow, and the decisions behind them.
It is written as the project is built; each phase appends to the decision log
rather than rewriting history.

---

## 1. Why per-shot

A fixed bitrate ladder gives every part of a video the same treatment. Real
content is not uniform: a static dialogue shot reaches VMAF 95 at a fraction of
the bitrate a handheld action shot needs. Encoding each shot at its own
resolution and CRF lets the cheap shots give their bits back to the expensive
ones.

The question this project answers with measurements, not claims, is how much
that is worth against two honest baselines (a fixed ladder, and a per-title
optimum), and what it costs to search for it.

## 2. Architecture

```
                         ┌──────────────┐
  source video  ───────▶ │   detect     │  shot boundaries → shots.json
                         └──────┬───────┘
                                │ one job per (shot × height × CRF)
                         ┌──────▼───────┐
                         │   encode     │  SVT-AV1, fixed preset  → .mkv + bytes, time
                         └──────┬───────┘
                                │
                         ┌──────▼───────┐
                         │    score     │  decode, upscale, libvmaf → VMAF per encode
                         └──────┬───────┘
                                │ rate-quality points, one set per shot
                         ┌──────▼───────┐
                         │   optimize   │  convex hull per shot + Lagrangian sweep
                         └──────┬───────┘
                                │ one chosen (height, CRF) per shot
                         ┌──────▼───────┐
                         │   package    │  HLS with mid-stream resolution changes
                         └──────────────┘
```

Each box is a job type in one DAG. From Phase 4 on, the DAG lives in Postgres
and workers claim jobs from it; before that the same stages run in-process so
that the distributed version has a single-machine result to be checked against.

### Components

| Component | Language | Responsibility |
|---|---|---|
| `cmd/shotopt` | Go | CLI: `config`, `doctor`, `sample`, and later `detect`, `grid`, `optimize`, `package`, `worker`, `status` |
| `internal/config` | Go | the run configuration; everything that can move a number |
| `internal/ffx` | Go | every FFmpeg command line the project issues |
| `internal/toolver` | Go | exact tool identity, for cache keys and for the README |
| `python/` | Python | shot detection, analysis, plots (no role in encoding or scoring) |
| Postgres | - | job state, leases, results (Phase 4) |

## 3. Data flow and identity

A measurement is only meaningful if it can be traced to the exact inputs that
produced it. Every encode is identified by a hash over:

- source file content hash
- frame range `[start, start+count)`
- target height and CRF
- the constant encode settings (`Config.EncodeKey`: encoder, preset, pixel
  format, SVT-AV1 parameters, VMAF model path, upscale filter)
- tool versions (`toolver.Versions.Key`: ffmpeg, libsvtav1, libvmaf, and the
  internal libav* versions)

Tool versions are in the key because an encoder upgrade changes output bits and
a libvmaf upgrade changes scores. A cached result from a different toolchain is
not the same measurement and must not be reused (Phase 2).

Frames, not seconds, are the unit everywhere inside the system. Seconds appear
only at the CLI boundary, because `24000/1001` content cannot survive a round
trip through a float duration without drifting a frame.

## 4. Decision log

### D1. Go for the pipeline, Python only for analysis

The scheduler needs long-lived processes, real concurrency, signal handling and
a single static binary to run as a worker. Go fits that. Python is kept to shot
detection and plotting, where the libraries are better and nothing it does can
affect a measured number.

*Tradeoff:* two languages in one repo. Accepted because the boundary is sharp:
Python never touches encode or score paths.

### D2. Postgres as the queue, not a message broker

`SELECT ... FOR UPDATE SKIP LOCKED` gives exactly-once job claiming, and the
transactional store means job state and results commit together. A broker would
need a second store for results anyway, and then the two can disagree after a
crash. One store keeps the Phase 5 invariant ("at most one committed result per
job") checkable with a single query.

*Tradeoff:* lower ceiling on job throughput than a dedicated broker. Irrelevant
here: jobs take seconds to minutes, so the queue is never the bottleneck.

### D3. Postgres in Docker, FFmpeg on the host

Compose runs only the database. Encodes run natively.

Two reasons. Building an FFmpeg image with libsvtav1 and libvmaf on arm64 is a
slow, fragile part of the build that adds nothing to the result. More
importantly, Phase 6 reports throughput against worker count; container CPU
accounting would sit between the scheduler and that number, and the honest
measurement is of the scheduler on known hardware.

*Tradeoff:* the repo is not "docker compose up and everything runs". `make
doctor` exists so that a fresh clone fails loudly and specifically when the host
toolchain is missing, instead of producing wrong numbers.

### D4. SVT-AV1 at a frozen preset

Preset is fixed in config and never varied. It is the single largest lever on
both speed and quality, so letting it drift would make every comparison
meaningless. Preset 6 is the starting point: fast enough that a full grid over
a 2-minute clip finishes on one machine, slow enough to be a plausible
production setting. Both baselines in Phase 3 use the same encoder and preset,
so the comparison isolates the per-shot decision.

### D5. One keyframe per shot, closed GOP

Every encode runs with `scd=0:keyint=-1:irefresh-type=2`: no encoder-side scene
detection, a keyframe only at the start of the segment, and a closed GOP.

Shot boundaries come from Phase 1, not from the encoder, and a shot has to be
independently decodable for the chosen encodes to be concatenated into a stream.
A frame referencing across a shot boundary would make the per-shot selection
unrealisable.

*Tradeoff:* forcing a keyframe per shot costs bits, and short shots pay that
cost proportionally more. This is a real cost of per-shot encoding, not an
artifact, and the baselines pay it too wherever they segment.

### D6. VMAF scored at source resolution with a fixed scaler

A 540p encode cannot be compared to a 1080p reference directly. Each encode is
decoded and upscaled back to source resolution with one scaler
(`flags=bicubic`), held constant everywhere. The scaler choice shifts scores by
more than some of the differences being measured, so it is configuration, not a
detail.

The fixed-point model `vmaf_v0.6.1.json` is pinned by path rather than the float
models, because the fixed-point path is deterministic across machines.

*Tradeoff:* VMAF is a model of perceived quality, not perception. It is used
because it is the standard metric for this exact comparison, and its known
weaknesses are a stated limitation rather than a hidden one.

### D7. Frame counts verified before scoring

`ffx.VMAF` probes the distorted file and refuses to score when its frame count
does not match the expected range. An off-by-one between the reference window
and the encode would silently compare mismatched frames and produce a plausible
but wrong score; every downstream hull, slope and BD-rate figure would inherit
it. Refusing is the cheap correctness check.

### D8. Frame-accurate trimming via `select`, not `-ss`

Cuts use `select=gte(n\,A)*lt(n\,B)` with `setpts`, so boundaries are exact
frame indices. Seeking by timestamp lands on keyframes or needs decode-accurate
seeks whose behaviour varies by container, and shot boundaries must be exact for
"every frame covered exactly once" to be testable.

*Tradeoff:* trimming decodes from the start of the file rather than seeking.
Acceptable on a 2-minute clip; if it becomes the bottleneck it will be measured
before being optimised.

### D9. Lossless FFV1 mezzanine from a lossless source

The test clip is assembled from Xiph's lossless PNG frame sequence of *Tears of
Steel* and stored as FFV1 level 3, which is mathematically lossless. The VMAF
reference therefore carries no compression of the project's own. A `webm` mode
exists as a fast path for smoke tests and is marked in the output filename,
because its results are not comparable to PNG-mode results.

*Tradeoff:* a 2-minute 1920x800 lossless clip is gigabytes on disk and takes
thousands of HTTP requests to fetch. Disk is cheap; a compressed reference
quietly biasing every VMAF score is not.

### D10. Atomic artifact writes

Every artifact is written to `<path>.tmp` and renamed into place only after the
process exits successfully. `rename(2)` within a filesystem is atomic, so a
worker killed mid-encode leaves no partial file that a later run would mistake
for a finished one. This is in `ffx` from Phase 0 so that the single-machine and
distributed paths share one discipline.

### D11. JSON config with line comments, no third-party parser

Configuration is JSON, loaded with the standard library over a defaults struct,
with unknown fields rejected so a typo fails loudly. A 40-line scanner strips
`//` comments, which buys the annotation that made YAML attractive without a
dependency. `configs/default.json` is a commented mirror of
`internal/config.Default()`; a config file only has to state what a run changes.

*Tradeoff:* a hand-written comment stripper is code to maintain and test rather
than a library. It is small enough to read in full and is unit-tested, including
the case of `//` inside a string literal.

### D12. Measurements come from the tools, never from the program

Bytes come from `stat` on the finished file. Frame counts come from decoding with
`-count_frames`. VMAF comes from libvmaf's own pooled metrics in its JSON log.
Timings come from a wall clock around the child process. Nothing is estimated,
interpolated or derived from an assumed bitrate. Every report prints the exact
command lines that produced it, so any number can be rerun by hand.

### D13. Cache keys are over inputs, never over output file hashes

Two runs of the same encode produce byte-identical AV1 bitstreams but different
`.mkv` file hashes, because Matroska embeds a segment UID and muxing metadata.
Measured in Phase 0:

| | run 1 | run 2 |
|---|---|---|
| encoded bytes | 225488 | 225488 |
| VMAF mean | 88.452922 | 88.452922 |
| raw AV1 OBU sha256 | `50944dff…1b9a86d5` | `50944dff…1b9a86d5` |
| `.mkv` file sha256 | `5f9516f5…5b55b423` | `91c83cf1…ecb83a44` |

So the Phase 2 cache is keyed on the inputs that determine a result (source
hash, frame range, encode parameters, tool versions) and not on the hash of the
file it produced. Content-addressing the container file would miss on every
rerun. Reproduced with:

```
./bin/shotopt sample -input work/sources/tos_png_f4800+2880.mkv \
  -out work/artifacts/det1 -seconds 2 -start-frame 600 -crf 38 -height 540 -json
```

### D14. Grid heights must be clamped to the source height

The default grid is `[1080, 720, 540, 360]`, but the Tears of Steel source is
1920x800 (a 2.40:1 frame, 800 pixels tall). Encoding it at height 1080 would
upscale, which is not a ladder rung any sane encoder ladder contains and would
make the top of the grid measure the scaler rather than the encoder.

Phase 2 therefore clamps the grid to the source height and reports which rungs
were dropped, rather than silently encoding upscaled video. Unresolved question
carried into Phase 2: whether to clamp, or to express the grid as fractions of
the source height (1.0, 0.67, 0.5, 0.33) so that it adapts to any aspect ratio.

---

## 5. Phase 0 measurements

All figures below come from commands in this repo, on the machine described.
Nothing here is an estimate.

**Machine:** Apple M4, 10 logical cores, 24 GB RAM, macOS 15.7.3 (arm64)
**Toolchain:** ffmpeg 7.1.1, svt-av1 3.1.0, libvmaf 3.0.0

**Test source:** *Tears of Steel* frames 4800-7679 (0-indexed), assembled from
Xiph's lossless PNG sequence into FFV1, 1920x800, 24 fps, 2880 frames,
2,466,063,774 bytes, sha256 `5b2335e9…96149bbd`. Frame count verified by
decoding, not by container metadata.

**Sample encode + score** (`make sample`): SVT-AV1 preset 6, CRF 32, 1920x800,
120 frames.

| measurement | value |
|---|---|
| encoded size | 863,244 bytes |
| bitrate | 1381.2 kbps |
| encode wall time | 14.45 s |
| VMAF mean | 94.0014 |
| VMAF min / max | 88.8542 / 99.3257 |
| VMAF harmonic mean | 93.9463 |
| scoring wall time | 13.65 s |

Scoring costs about as much wall time as encoding at this preset and resolution.
That ratio is the reason the grid in Phase 2 needs a cache and the reason Phase 4
distributes score jobs as well as encode jobs.

---

## 6. Phase status

| Phase | Scope | Status |
|---|---|---|
| 0 | environment, repo, CI, source fetch, sample encode+score | complete |
| 1 | shot detection with a frame-exact manifest | not started |
| 2 | encode grid, VMAF scoring, content-addressed cache | not started |
| 3 | convex hull, Lagrangian optimiser, HLS packaging, BD-rate | not started |
| 4 | Postgres job DAG, leases, fencing, retries | not started |
| 5 | chaos testing and invariant checks | not started |
| 6 | benchmarks across content types, README | not started |

## 7. Known limitations (carried forward, not hidden)

- VMAF is one metric and a model; it does not capture banding or temporal
  artifacts well. Results are stated as VMAF results, not as "quality" results.
- Only one encoder (SVT-AV1) is studied. Conclusions do not transfer to other
  encoders without re-measuring.
- Per-shot encoding forces a keyframe per shot; very short shots pay
  disproportionately for it.
- The search itself is expensive. Phase 6 reports the total compute cost of the
  grid alongside the savings it finds, because savings without that cost is half
  a result.
