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

**Resolved in Phase 2 by D21**: the grid is expressed as fractions of the
source height, not as absolute heights.

### D15. Detection signal from FFmpeg, decisions from this project

Shot detection reads FFmpeg's `scdet` filter, run as
`scdet=threshold=0:sc_pass=1`, which emits a mean absolute frame difference
(MAFD) for **every** frame rather than only for the frames it judges to be
cuts. Everything downstream of that array -- where a cut is, how short a shot
may be, how a long shot is divided, and the guarantee that the shots tile the
source exactly -- is implemented in `python/detect_shots.py`.

The alternative considered was PySceneDetect. It was rejected: it would add a
substantial dependency plus OpenCV, and it would replace only the thresholding,
while the part carrying the correctness guarantee (length enforcement and
coverage) would still have to be written here. Keeping the whole decision path
in this repo also makes it testable on synthetic signals, with no video and no
FFmpeg, which is why the detector's 40 unit tests run in 0.09 s in CI.

*Tradeoff:* gradual transitions (dissolves, fades) produce a low broad bump
rather than a spike and are not detected as cuts. They are not silently
mishandled -- see D17 -- but they are not handled either.

### D16. Adaptive rolling-median threshold, not a global one

A frame is a cut candidate when it clears two tests at once:

1. an absolute MAFD floor, so a quiet scene's small fluctuations never qualify
   however exceptional they look in relative terms, and
2. a ratio against the **median** of a rolling window around it, excluding
   itself.

The median rather than the mean: a cut is by definition an outlier, and a mean
over a window containing it is dragged towards it, making a real cut look less
exceptional than it is. Excluding the index under test removes that
contamination entirely. A `median_floor` keeps the ratio meaningful in a static
shot, where a local median near zero would otherwise make any ratio pass.

The purpose of the ratio test is sustained high motion: a handheld action
sequence sits above any sensible absolute floor for hundreds of frames, and a
global threshold reads that as a continuous run of cuts. The ratio asks whether
a frame is exceptional *for its neighbourhood*, which is the question that
actually distinguishes a cut.

Measured on the test clip, the parameter choice barely matters -- window 15 to
48 and ratio 3.0 to 4.0 all produce the same 24 boundaries. That is a property
of this content, not evidence the design is unnecessary; Phase 6's other
content types are where it has to earn its place, and that is where it will be
re-measured.

### D17. Two signals, and disagreement is reported rather than resolved

Alongside the adaptive rule, `scdet`'s own `score` (which subtracts a running
MAFD level) is thresholded independently. The union of the two is taken as the
boundary set, and each boundary records whether both signals fired (`high`) or
only one (`low`).

There is no ground truth here, so agreement between two independently derived
verdicts is the only confidence signal available without hand-labelling. It is
written into the manifest and surfaced by `shotopt shots` and by
`make contact-sheet-review`, which renders only the disputed cuts. A dissolve
that one signal catches weakly is therefore flagged for the eye rather than
quietly accepted or quietly dropped.

On the test clip the two signals agreed on all 24 cuts and disagreed on none.
Reported here because it is the honest result: on this content the adaptive
rule buys nothing over `scdet`'s built-in score. Its claim is
content-independence, which this clip does not test.

### D18. Asymmetric cost of detection errors

A **missed** cut is expensive: a shot spanning two scenes receives one encode
setting, and the premise of per-shot optimisation breaks for that shot. A
**spurious** cut is cheap: two adjacent segments are optimised separately,
costing one extra keyframe. Detection is therefore tuned for recall, and the
false positives it admits are paid for in Phase 2's measured bitrate rather
than hidden.

### D19. Length enforcement is deterministic and recorded

A shot shorter than `min_frames` is removed by dropping one of the two
boundaries enclosing it -- the weaker of the two by detection strength, with
ties broken towards the later boundary. The shot merges into whichever side it
is less clearly separated from. Frame 0 is not a droppable boundary, so a short
first shot can only merge forward.

A shot longer than `max_frames` is divided into equal parts. The part count is
reduced if an even division would produce a piece below `min_frames`, because
honouring `max_frames` is not worth violating `min_frames`; in that case
`max_frames` is left exceeded rather than silently satisfied.

Inserted boundaries are marked `max_split` in the manifest, so a consumer can
always tell a detected scene change from a subdivision this program chose. On
the test clip 4 of the 28 shots start at a `max_split` boundary, and the
contact sheet confirms those four pairs are visually continuous while the
detected cuts are not.

### D20. The tiling invariant is checked twice, in two languages

`shots.json` must satisfy: ordered, contiguous, first shot starts at frame 0,
last shot ends at the source frame count, no gap, no overlap, and the frame
counts sum to the source total. Phase 2 encodes each shot independently and
Phase 3 concatenates the chosen encodes, so a gap drops frames from the output
and an overlap duplicates them.

It is asserted in Python when the manifest is written, and verified again in Go
by `internal/shots.Validate` when it is loaded. The duplication is deliberate:
a bug in the detector's own assertion would otherwise go unnoticed, and the Go
side is a consumer that did not write the file and has no reason to trust it.
`shotopt detect` fails if the manifest it just produced does not validate.

The Python side additionally carries a property test: 200 random signals with
random `min_frames` and `max_frames`, each asserting the invariant on the
output. Unknown JSON fields are rejected on load, so a manifest from a
different detector version fails loudly instead of being partly understood.

---

### D21. Grid rungs are fractions of the source height

`grid.fractions` holds `[1, 2/3, 1/2, 1/3]` and each is resolved against a
specific source. On the 1920x800 test clip that is 1920x800, 1276x532, 960x400
and 638x266; on a 1080p source it is exactly the conventional 1080/720/540/360
ladder.

Three options were considered for the problem D14 raised. Clamping the absolute
ladder to the source height gives 800/720/540/360 here, which works but leaves
the top two rungs 80 pixels apart, so the expensive end of the grid is nearly
duplicated. Dropping rungs above the source gives 720/540/360, which loses the
native rung entirely -- and with it the hull's high-quality anchor, shrinking
the quality range over which Phase 3 can compute BD-rate at all. Fractions keep
a native rung on every source, never upscale, and let one config file serve the
three content types Phase 6 measures.

The cost is that a rung's name is no longer a familiar number: "0.667 of
source" is less recognisable than "720p". Records store the resolved width and
height as well as the fraction, so a plot or a table can show either.

`ResolveGrid` rounds each height down to an even number (yuv420p needs both
dimensions even) and drops a fraction that collides with an earlier one on a
particular source, rather than encoding the same rung twice under two names.

### D22. The output resolution is decided here, not by ffmpeg

`scale=-2:H` asks ffmpeg to derive the width from the source aspect and round it
to an even number. That is convenient, but it makes the resolution of every
encode in the study a property of the ffmpeg build rather than of this
repository, and the rounding rule is not something this project controls or
pins.

`EncodeSpec` therefore carries an explicit `Width`, computed by `ResolveGrid`,
and the encoder is given `scale=W:H`. `Encode` re-probes its own output and
fails if the geometry is not what was asked for, because a silently resized
encode would be compared against a differently-shaped reference and every VMAF
number for it would be wrong without being obviously wrong.

An ffmpeg-tagged test asks for 158x90 from a 320x180 source -- deliberately not
the aspect-preserving 160 -- so the test fails if the width argument is ever
ignored in favour of `-2`.

### D23. Each shot is extracted once to a lossless clip

The source is a 2.4 GB lossless FFV1 file, and trimming is by frame number
through the `select` filter, which means decoding from frame zero to reach the
range. Done per grid point, each of the 24 points for a shot would pay that
twice -- once as the encoder's input, once as VMAF's reference -- so the search
would spend most of its time seeking rather than encoding.

Every shot is therefore extracted once to its own lossless FFV1 clip under
`work/artifacts/mezz/`, and all 24 grid points read that small file. The cost
becomes linear in shots instead of in grid jobs.

Losslessness is what makes this safe rather than merely fast: the clip decodes
to bit-identical pictures, so using it as VMAF's reference measures the same
thing as using the original. An ffmpeg-tagged test proves that by comparing
per-frame picture checksums (`framemd5`) of the extracted clip against the same
range of the source. Only the checksum column is compared -- an extracted clip
carries its own timebase, so the timestamps differ even when every picture is
identical, and pictures are what VMAF compares.

The extraction also happens to produce exactly the per-shot input artifact
Phase 4's workers need, so it is not scaffolding that gets thrown away.

### D24. Two cache levels: encode key, then score key

The encode key covers everything that can change the encoded bytes: source
hash, frame range, resolution, CRF, preset, pixel format, thread count, the
SVT-AV1 parameter string, frame rate and the pinned tool versions. The score
key is the encode key plus the VMAF model path, the upscaler flags and the
reference geometry.

Chaining them this way means changing the VMAF model or the scaler re-scores
the existing encodes instead of re-encoding them -- which matters, because
scoring and encoding cost about the same here (section 6) and re-encoding
everything to answer a scoring question would double the bill. It also means a
changed encoder setting changes the score key too, so a stale score can never be
paired with a freshly produced encode.

The encode thread count **is** in the key: SVT-AV1's parallelism affects its
rate-control decisions, so two thread counts can produce different bytes at the
same requested quality.

The VMAF thread count is **not** in the key. libvmaf splits frames across
threads but pools the per-frame scores identically either way, so including it
would throw away every cached score the moment Phase 4 changes a worker's
threading. That is a claim about somebody else's library, so it is checked
against the library: an ffmpeg-tagged test scores the same encode at
`n_threads=1` and `n_threads=4` and fails if the means differ. If it ever stops
holding, the test says so and the field goes into the key.

A reflection-driven unit test mutates every field of every key struct in turn
and requires the key to change. A field added later and forgotten in
`Canonical()` fails that test instead of silently serving stale results.

### D25. One result file per job, named by its score key

Results are not appended to a shared file. Each completed job writes
`work/artifacts/grid/<score_key>.json`, and the rolled-up `grid.json` is
regenerated from those at the end of a full run.

This is a Phase 4 decision made early. Eight workers committing to one combined
file would need a read-modify-write under a lock; separate files keyed by
content make a commit a single atomic rename with no coordination at all, and a
job re-run after a crash produces the same key and overwrites itself with the
same answer.

Each record also stores the exact canonical strings its two keys were hashed
from. A cache miss that should have been a hit is then diagnosed by diffing two
canonical strings field by field (`cache.Diff`) rather than by guessing which
input moved.

### D26. A cached artifact is re-probed; a corrupt record is an error

Presence of a file at a cache path is not proof of a usable result. A cached
encode is re-probed for frame count and geometry before it is reused, and a
record that is present but fails validation is reported as an error rather than
treated as a miss.

The distinction matters: silently re-running over a corrupt record would hide
whatever corrupted it, and the run would appear to succeed. Record validation
rejects an impossible measurement outright -- zero bytes, a VMAF mean outside
0..100 or outside its own min/max range, a frame range that disagrees with the
frame count, an output resolution above the source, a score covering a different
number of frames than the shot contains.

That last check is the alignment guarantee carried forward from D7: a stored
record asserts that VMAF compared exactly the frames the shot contains, no more
and no fewer, and the store refuses to write one that does not.

### D27. A partial run never writes the grid index

`shotopt grid -shots 3` is how a single shot is re-run or the cost of the full
search is measured on a sample. Such a run writes its per-job records, which are
content-addressed and therefore always safe, but deliberately does not write
`grid.json`. A partial index would look exactly like a completed search to the
optimizer and to the plotting script, and nothing downstream would have any way
to tell.

`plot_rq.py` independently refuses to plot a shot with fewer records than the
index's own `grid_points`, because a shot missing points would render as a
shorter curve and be misread as a narrower operating range rather than as
missing data.

### D28. Bitrate comes from the frame count, not the container duration

`bitrate_kbps` is computed from the shot's frame count and the source frame
rate, not from the duration the container reports. Muxers round timestamps, and
a shot 132 frames long at 24/1 has a duration this project knows exactly; taking
it from Matroska instead would let a timestamp rounding shift a published rate
number.

For the same reason the optimizer's rate measure is bits per frame rather than
kbps. Shots differ in length, quality is weighted by frame count in Phase 3, and
bits per frame keeps rate and quality on the same footing.

### D29. The fixed-ladder baseline is a declared list of rungs

A BD-rate number is only as meaningful as what it is measured against, so both
baselines are defined explicitly rather than left implicit in the code.

The fixed ladder is a list of (resolution fraction, CRF) rungs in the config,
applied to any content: 1.0 at CRF 26, 2/3 at 32, 1/2 at 38, 1/3 at 44. Each
rung is one point on its curve, which is what a ladder is -- a client picks a
rung and gets that quality at that rate.

Two other definitions were considered. Encoding only at native resolution and
sweeping CRF is content-independent too, but it has no resolution adaptation at
all, so it would flatter this project's result. Taking all 24 whole-video
points unhulled makes the fixed ladder and the per-title baseline differ only
by the hulling step, which is a weak notion of "fixed".

The CRF assigned to each rung is a judgment call. It was made before looking at
any measurement, with equal CRF steps between adjacent rungs, and it lives in
the config so its effect can be measured rather than argued about. BD-rate
against this baseline is sensitive to that choice, which is why the per-title
comparison in D30 carries more weight and why both are always reported
together.

### D30. Per-title is the baseline that matters

Per-title is the upper convex hull of every whole-video point: still one
setting for the entire video, but the best such setting for this content at
each rate. No single fixed setting can beat it.

The gap between it and the per-shot curve is therefore attributable to per-shot
adaptation alone. Beating the fixed ladder partly just means having measured
the content; beating per-title means the per-shot freedom itself paid for
something, which is the claim this project actually makes.

Picking one setting for the whole video is a selection the per-shot method is
free to make, so the per-shot curve can never sit below the per-title curve.
That is a checkable invariant, not a hope, and TestPerShotCurveDominatesPerTitle
checks it against the real measured grid.

### D31. One multiplier, because the objective separates

The optimizer maximises

	sum_i [ frames_i * vmaf_i  -  lambda * bits_i ]

Each shot's term depends only on that shot's own choice, so maximising the sum
is the same as maximising each term independently. One number coordinates all
28 shots with no joint search. That separability is the entire reason the
method scales; without it the search space is 24^28.

Quality is weighted by frame count, so a nine-second shot counts nine times as
much as a one-second shot. The resulting frame-weighted mean is **exact, not an
approximation**: libvmaf's mean is the arithmetic mean over frames, so the
frame-weighted mean of per-shot means equals the mean over every frame of the
video.

Bisection on lambda is valid only because both aggregate quantities are
monotone in it: raising lambda moves every shot toward cheaper, worse options,
so total bits and mean VMAF can only fall. That is a property of the candidate
sets rather than an assumption, so it is tested on random sets and on the real
grid at 2001 multipliers.

### D32. Ties at a hull slope are broken deterministically

When lambda exactly equals the slope between two adjacent hull vertices, both
are worth the same and the choice is arbitrary. This is not a rare edge case:
bisection converges precisely onto those slopes.

The rule is fewer bits first, then the taller encode. Without a fixed rule the
same target would produce different output from run to run, and a cached
result could not be compared against a fresh one.

### D33. The duality gap, measured rather than excused

A Lagrangian search can only ever return a hull vertex. An interior point lies
below the line joining two hull points, so it loses to one of them at every
multiplier. The reachable set of total-bit values is therefore discrete, and a
target that falls between two of them is not reachable at all.

Three measurements bound what that costs.

On random three-shot cases with four points each, 95 of 200 showed a gap, the
worst 4.57 VMAF. That sounds alarming, and it is the honest number for a
problem that small.

The gap shrinks as shots are added, because each shot multiplies the
combinations and the reachable set gets dense:

| shots | mean gap | worst gap |
|---|---|---|
| 2 | 0.5307 | 6.2373 |
| 4 | 0.4952 | 4.2276 |
| 6 | 0.3218 | 2.7512 |
| 8 | 0.2955 | 2.4921 |

That trend, not an assertion about small cases, is the argument for using the
method on 28 shots. On four shots taken from the real grid with their real 24
measured points each, exhaustive search beat the Lagrangian solution by at most
**0.3179 VMAF** across nine budgets.

On all 28 real shots, sweeping 105 quality targets, the solution overshoots its
target by at most **0.95 VMAF** and costs at most **6.92%** more than the
curve's interpolated value at that quality. Brute force cannot be run at this
size -- 24^28 combinations -- which is exactly why the gap had to be
characterised on cases where it can.

### D34. The per-shot curve comes from breakpoints, not a target sweep

Between two adjacent hull vertices of one shot, the multiplier at which they
are worth the same is the weighted slope between them. Collecting those across
all shots gives every multiplier at which the overall selection can change;
between consecutive breakpoints the selection is constant. Evaluating at and
between them yields every operating point the method can reach -- 239 of them
on this grid, spanning the full quality range.

The first version of this swept six arbitrary quality targets instead, and
BD-rate against per-title came out at **+1.97%**: the per-shot method appearing
*worse* than a baseline it provably dominates. The curve was mixing the
method's real performance with the duality gap at those particular targets, and
six sparse points conditioned the cubic fit badly. With the exact curve the same
comparison is -8.54%.

The quality sweep is still reported, as operating points with their achieved
values and gaps, because "aim for VMAF 93 and see what you get" is the question
a user actually asks. It is just not what the curve is built from.

### D35. HLS with a per-segment init segment and explicit discontinuities

Consecutive shots can be at different resolutions -- that is the point of
per-shot encoding, and it is what makes packaging awkward. Concatenating
encodes of different sizes into one track either fails to mux or silently
rescales.

Each shot therefore becomes one fragmented-MP4 segment with its own
initialisation segment, referenced by EXT-X-MAP, and a resolution change is
marked EXT-X-DISCONTINUITY so the player reconfigures its decoder. This is
valid only because Phase 2 encoded each shot as a closed GOP starting on a
keyframe with no references across shot boundaries (D5), so every segment is
independently decodable -- which is also what EXT-X-INDEPENDENT-SEGMENTS
promises.

Initialisation segments are deduplicated by content hash, so shots at the same
resolution share one file and EXT-X-MAP changes only where the geometry
actually does. On the headline selection that is 1 init segment for 28 shots;
on a lower-quality selection that mixes three resolutions it is 3 init
segments and 18 discontinuities.

### D36. Packaging never re-encodes

Segments are produced with a stream copy. The bitstream in the segment is
byte-for-byte the one Phase 2 measured, so the VMAF score attached to a shot
still describes what a viewer receives. Re-encoding at packaging time would
quietly invalidate every number in the report, which is the kind of error that
does not announce itself. An ffmpeg-tagged test extracts the AV1 elementary
stream from the packaged segment and compares it byte for byte with the
original encode.

### D37. Segments are placed on a shared timeline after muxing

ffmpeg rebases every output it writes to decode time zero, and does so once per
invocation. Since each shot is muxed by its own invocation, every segment
claims to begin where the previous one began. Neither -output_ts_offset nor
-copyts changes what lands in the file's timing boxes; both were tried and the
boxes still read zero.

Measured consequence: a two-segment playlist of a 28-frame shot followed by a
132-frame shot decoded to **132 frames**. The first segment was discarded
because the second announced an earlier decode time. The full 28-shot stream
decoded to 796 of 2880 frames.

internal/pack/fmp4.go rewrites two fields per segment after muxing:
baseMediaDecodeTime in the track fragment decode time box, and
earliest_presentation_time in the segment index. Each segment's start is the
previous segment's start plus the previous segment's own measured duration,
read from its segment index, so the timeline has no gaps and no overlaps even
when a duration is not a whole number of ticks. The two-segment case then
decodes to 160, and the full stream to 2880.

This is what a CMAF packager does. It is done here rather than delegated
because ffmpeg has no option that does it across separate invocations, and the
alternative -- marking every segment a discontinuity and hoping players cope --
would have made the stream unverifiable with the tools available.

### D38. BD-rate is integrated over the overlapping quality range only

Outside the overlap one of the curves has no measurements, and integrating
there would be extrapolation presented as measurement. The overlap is printed
with every result so a narrow one is visible rather than buried.

Two interpolations are reported. The cubic polynomial fit is the classic
Bjontegaard formulation and is the headline number; piecewise-linear
interpolation in log-rate is reported beside it, because a cubic through four
points can overshoot between them. Where the two disagree materially the curves
are too sparse for the headline figure to carry weight, and showing both says
so instead of hiding it behind one number.

Quality is rescaled to [-1, 1] across the integration range before the cubic is
fitted. VMAF values near 100 raised to the sixth power in the normal equations
lose most of their precision otherwise; a test checks that a curve with every
rate halved still comes out at exactly -50% even when its VMAF values sit
between 95 and 99.5.

### D39. pgx/v5, the project's first non-stdlib Go dependency

Phases 0 to 3 are stdlib-only, including a hand-written comment stripper rather
than a YAML library (D8). A Postgres client is not something to hand-write, so
the rule gives way here.

pgx/v5 over lib/pq because lib/pq is in maintenance mode, and over the
database/sql adapter because the native interface gives a connection pool and
real Postgres types without a second abstraction in the way. Five modules
arrive in total (pgx, puddle, pgpassfile, pgservicefile, x/text, x/sync), all
small and all from the same maintainer.

Nothing in the queue uses a Postgres extension. The schema is plain SQL, so
the fallback if pgx were ever a problem is a different driver, not a different
design.

### D40. Encode and score are separate DAG stages

Phase 2 ran them as one unit, which was right for a single machine: the encode
was already in memory and on disk when scoring began.

Distributing changes the arithmetic. Section 7 measured scoring at 51% of the
search's wall time, and scoring is flat across resolutions because every
encode is upscaled to source before VMAF. Keeping them fused would make the
smallest schedulable unit an encode-plus-score, capping what more workers can
buy at about half the hardware.

The cost is that an encode becomes an artifact one worker writes and another
reads. The score handler therefore re-probes the encode's geometry and frame
count rather than trusting the path, since the process that wrote it may have
been killed partway. Phase 2's atomic rename (D21) is what makes that check
sufficient: a file at a cache path is either complete or absent.

### D41. Workers are processes, not goroutines

Phase 5 kills workers with SIGKILL at random points. A signal cannot target a
goroutine, and a panicking goroutine runs deferred cleanup that a killed
process does not.

A goroutine pool would have let the fault-injection harness test only the
failures it chose to simulate. Separate processes mean the failure is real:
the operating system destroys the worker mid-syscall with its ffmpeg child
still running, and the queue has to cope with what is actually left behind.

`shotopt run` starts and supervises the pool; `shotopt worker` is one worker
and can be started by hand or by a chaos script.

### D42. Fencing tokens, not just leases

A lease alone does not prevent a double commit. A worker can be paused past
its lease -- by SIGSTOP, by swap, by a long GC pause -- have its job given to
someone else, and then wake up and write its result. The queue would accept
both.

Every claim increments the job's fence, and the reaper increments it again
when it requeues an expired lease. A worker carries the fence it was issued
and presents it on every heartbeat and on the final write, which is
conditional on it:

    where id = $1 and fence = $2 and state = 'running'

A worker that lost its job matches zero rows and is told so. Under the
concurrent-expiry test -- six workers, 25 jobs, leases of 20 to 80 ms, a
reaper running every 10 ms -- 25 commits were accepted for 25 jobs, with the
losers' commits all rejected.

The same condition guards Fail and Complete. A stale failure must not consume
an attempt from the worker that now holds the job, and a stale completion must
not release the job's dependents: a dependent made ready on the strength of a
rejected result would be reading an artifact nobody committed.

### D43. Every worker reaps, on its own ticker

This was wrong twice before it was right, and both mistakes are worth
recording because both produced a hang rather than an error.

The first version ran the reaper in one designated worker. Killing that worker
left nobody to return expired leases. A run with four jobs outstanding sat
with two rows in 'running' whose leases were ten minutes past expiry, and it
would have sat there forever.

The second version ran the reaper inside the claim loop, so it fired only
between jobs. A worker busy on a long encode reaped nothing for the length of
that encode -- which is exactly when another worker is most likely to have
died.

Now every worker runs a reaper in its own goroutine on a ticker at a quarter
of the lease. Reaping is an UPDATE whose WHERE clause matches only genuinely
expired rows, so several workers doing it concurrently is cheap and correct,
and there is no single point of failure. Recovery time is bounded by the lease
plus the reap interval rather than by whatever job happens to be running.

### D44. A dead job kills everything downstream of it

Phase 5's first invariant is that every job reaches a terminal state. A job
whose input will never exist would otherwise sit pending forever, and a chaos
run would hang instead of failing -- the worst outcome, because a hang looks
the same as slow progress.

When a job exhausts its attempts, every job transitively downstream of it is
marked dead in the same transaction, with the reason recorded. A dependent
that is already running is spared: it has its input already, it may well
succeed, and killing it would create exactly the stale-result race the fence
exists to prevent.

### D45. Claiming uses FOR UPDATE SKIP LOCKED

Two workers claiming at the same instant must take different jobs. A plain
SELECT then UPDATE hands the same row to both. A lock or a counter makes them
queue behind each other, serialising the one operation that has to be
concurrent.

SKIP LOCKED makes the second claimer step over the row the first has locked
and take the next one. The test starts eight workers against 40 jobs and
asserts no job is ever handed out twice; it was written to fail against the
naive version.

### D46. The run id is a hash of what makes runs comparable

Source content, encode identity, shot count, grid size and target. Two
invocations that agree on all of those join the same run and share its
progress, so a scheduler can be restarted mid-run and simply re-enqueue.
Change any of them and the id changes, so a new run starts rather than mixing
results computed under different settings into one grid.

Enqueue is idempotent on top of that: jobs are unique on (run, kind, key),
inserts conflict-do-nothing, and dependency counts are recomputed against
what has already finished rather than from scratch. Re-enqueueing a plan whose
first stage is done does not resurrect it, and does not leave the run waiting
on its own history.

### D47. Job keys are the Phase 2 cache keys

An encode job is keyed by its encode cache key and a score job by its score
key, so job identity and artifact identity are the same thing. A job that runs
twice writes the same path with the same content, and a worker's result is
reproducible by anyone who can rebuild the plan.

Payloads carry identity, not parameters. A worker rebuilds the plan from the
manifest and config and looks the job up, so a payload cannot drift out of
step with the configuration the way a copy of the parameters could. A key the
worker cannot resolve is a hard error naming the likely cause -- the worker's
config or manifest differs from the scheduler's -- rather than a skipped job.

### D48. The distributed and single-machine paths share their code

Phase 4's acceptance is that a distributed run produces the same selection as
a single-machine one. That comparison means very little if the two paths are
two implementations that happen to agree today.

So the worker does not reimplement anything. `grid.EncodeOne`, `grid.ScoreOne`
and `grid.ExtractOne` were factored out of the Phase 2 runner and are called
by both; `grid.BuildIndex` builds grid.json for both; `opt.BuildSelection` was
factored out of the optimize command and is called by both. The refactor was
checked by rerunning the Phase 3 command and confirming the output was
unchanged before any worker existed.

### D49. Workers honour the Phase 2 cache

A score already in the store was computed from the same inputs under the same
tool versions, so recomputing it yields the same number at full cost. Without
the check a rerun would re-score the whole grid: 672 jobs and about 28 minutes
of work to reproduce numbers already on disk.

`shotopt run -force` bypasses it. Scaling measurements must use it, because a
cached run measures the cache rather than the workers.

### D50. Encoder threads stay fixed regardless of worker count

`encode.threads` is per encode and does not change with the number of workers.
Letting it vary would mean a 1-worker run and an 8-worker run were using
different amounts of CPU per job, and the speedup curve would be measuring two
things at once. Phase 6 reports the fixed value alongside the numbers.

### D51. An append-only commit log, with the one-result rule in an index

Phase 5 must check that "each job has at most one committed result". The jobs
table cannot answer that: it holds only the latest result, so a second commit
that overwrote the first would leave no trace at all. `job_commits` is an
append-only row per accepted commit, written in the same transaction as the
state change it describes, so the log can never disagree with the table.

A partial unique index, `job_commits (job_id) where outcome = 'done'`, then
moves the rule from something the code promises to something the database
enforces. The fence check in `Complete` is still the mechanism that prevents a
second commit; the index is what happens if that mechanism ever has a bug. A
second accepted completion would abort its own transaction instead of silently
replacing a result.

`outcome = 'failed'` rows are deliberately not covered by the index: a job may
fail, retry and then succeed, and that sequence must stay legal.

Cost: one insert per job state change, on a table with no reads on the hot
path. Measured: no change in batch wall time that is distinguishable from
run-to-run variance.

### D52. A worker waits out an unreachable queue instead of exiting

**This was a real bug, found by the Postgres-restart fault.**

Before Phase 5, every queue call in the worker treated any error as fatal. The
first chaos run with an eight-second Postgres outage ended like this:

```
shotopt: claim: claim: failed to connect to `user=shotopt database=shotopt`:
	127.0.0.1:5434 (localhost): dial error: dial tcp 127.0.0.1:5434: connect: connection refused
FAIL  every_job_terminal   134 jobs never reached a terminal state
FAIL  selections_match_clean_run   chaos run selection: no such file or directory
```

All four workers exited at their next claim. 134 jobs sat in `ready` with
nobody to take them, and the run produced no selection at all. Every invariant
the queue satisfies is worthless if the thing that reads the queue dies
whenever the database blinks.

The fix needs a distinction the code did not have: between the queue being
unreachable and the queue answering "no". `queue.IsUnavailable` draws it from
the error. A `pgconn.PgError` means a server was reachable and gave a real
answer, so it is final -- except for the handful of SQLSTATEs Postgres uses
during its own shutdown and startup (`57P01`, `57P03`, `08006` and
neighbours), which mean "not now". No SQLSTATE at all means the pool never got
to a server: a dial failure, a reset socket, an EOF mid-query. Those are
retryable.

An unrecognised error is treated as retryable. That default is deliberate: the
cost of waiting out something that was not an outage is a bounded delay, and
the cost of exiting on something that was is a run with no workers left.

Four call sites changed:

| Call | Before | After |
|---|---|---|
| `Claim` | exit | retry within the grace window |
| `CountsByState` | exit | retry within the grace window |
| `Heartbeat` | treat as a lost lease, discard the work | keep working while the lease has time left |
| `Complete` / `Fail` | exit, losing a finished encode | retry |

The heartbeat change matters more than it looks. Treating an unreachable
database as a lost lease was *safe* -- the fence would have refused the commit
anyway -- but it threw away every in-flight encode on every outage. The lease
in the table is still valid until it expires, and the reaper cannot take it
while it cannot reach the table either, so waiting is both safe and free.
Once `time.Now()` passes the lease's last known expiry the worker does give
up, because by then the lease really has expired.

The grace window is bounded (two minutes) rather than infinite, so a database
that is genuinely gone still ends the run instead of leaving workers spinning.
Retries use the queue's own capped exponential backoff with jitter, which is
not decoration: an outage fails every worker at the same instant, and
un-jittered retries would all return together and stampede the recovering
server.

`Stats.QueueOutages` and `QueueWaitSeconds` count what was ridden out, so a run
that survived an outage says so rather than looking identical to one that
never saw it.

### D53. Chaos runs on a smaller clip and grid, confirmed once on the full one

A chaos run has to redo real encode work. With the cache warm, a job finishes
in milliseconds and a SIGKILL lands between jobs rather than inside one, so
every run would pass without testing anything. Every chaos run therefore uses
`-force`.

That makes the workload the binding constraint. The full 672-point grid takes
about 40 minutes forced, so twenty runs would be roughly thirteen hours, with a
40-minute debug cycle for every failed invariant. `configs/chaos.json` and a
20-second clip give 177 jobs and runs of about 150 seconds instead.

What is identical: encoder, preset, SVT parameters, VMAF model, scaler, thread
counts, the queue, the scheduler, the worker, and all four invariant checks.
What differs: four CRFs fewer and a shorter source. The chaos config writes to
its own artifact root, so it shares no cache with the study's runs.

CRFs were trimmed rather than resolutions because BD-rate's cubic fit needs at
least four ladder rungs, and dropping a resolution would leave the ladder
baseline unbuildable. No BD-rate number from this config is reported anywhere;
the batch compares selection bytes, and both sides of that comparison use the
same ladder.

What this does **not** establish is anything about scale. The fault-tolerance
claim is confirmed once on the full grid afterwards, reported separately in
section 10, and the distinction is kept in the README rather than glossed.

### D54. Faults come from a seed, and are held back past the first lease

A seed fixes the whole schedule to the millisecond: which worker is hit, with
what, and when. That is what makes "20 seeded runs pass" a claim someone else
can check, and what makes a failure reproducible with `-runs 1 -seed N` rather
than by waiting for it to happen again.

Three rules constrain the draw, and each exists because breaking it produces a
run that proves nothing:

1. **At least one worker is never killed.** Otherwise nothing is left to
   recover the work and the run hangs by construction, which would be reported
   as a broken invariant rather than as a plan that could not succeed.
2. **No fault lands inside the first lease period.** A worker killed before it
   has claimed anything is a test of starting with fewer workers. A worker
   frozen before it holds a lease gives the fence nothing to refuse. A database
   restarted before any query is in flight tests the connection pool's
   reconnect and nothing else -- the first version of the batch did exactly
   that, firing a restart at t=1.2s, and passed while proving nothing.
3. **A pause outlasts the lease.** A pause shorter than the lease is survived by
   the heartbeat, and the stale-commit path is never reached.

Worker 1 is as eligible as any other. The Phase 4 bug was a reaper living in
one designated worker, and a generator that quietly spared the first worker
would have hidden it. `TestWorkerOneIsEligibleToBeKilled` pins that.

A database outage holds the container down rather than restarting it. A plain
`docker compose restart` of `postgres:17-alpine` completes in about 0.8 seconds
on this machine, which is short enough that workers spend the whole outage
inside ffmpeg and no query ever fails. Measured: two such restarts in one run
produced zero failed attempts and zero ridden-out outages. Holding it down for
longer than one reap interval guarantees that heartbeats, reaps and claims all
hit a closed socket.

### D55. Recovery is timed against the fence, not the worker id

Recovery time is measured by sampling the leases a worker holds immediately
before it is killed, then polling until none of them is still held *at the
fence it was sampled at*.

Keying on the fence rather than on the worker id matters because a job can be
reclaimed by the same worker id -- a restarted worker reuses it. Keying on the
id would then miss the reclaim and keep waiting. Keying on the fence counts a
job as recovered once it has moved on, whatever it moved to: reaped back to
ready, claimed by someone else, finished, or dead.

Polling rather than listening is also deliberate. It reports the recovery the
system actually delivers, including the reaper's own tick, instead of the
instant a row changed. The 100 ms sampling interval is the measurement's
resolution and is reported with the numbers.

Only kills that caught the victim holding at least one lease count as samples.
A kill that landed between jobs returns to a clean queue instantly; including
those would drag the distribution toward zero while measuring nothing but
timing luck. The report states how many of each occurred.

A kill whose recovery timed out is excluded from the distribution too -- but
its run then fails the terminal-state invariant, so it is reported as a
failure rather than quietly dropped.

**The bound is per sample, not per batch.** The first version printed one
window for the whole batch -- lease minus heartbeat to lease plus reap -- and
measurement immediately contradicted it in both directions:

| Observed | Why the batch-wide window was wrong |
|---|---|
| 6.2 s against a 15 s lease | The worker could not heartbeat through a database outage, so it died holding a lease that was nearly expired. It was reaped almost at once. |
| 23.8 s against a 15 s lease | The worker was killed with 11.8 s of lease left; Postgres then went down for 8.8 s across the moment that lease expired. The reaper is a query, so nothing could be reclaimed until the database came back. |

Both are the system behaving correctly, and a fixed window reports both as
violations. Each sample therefore carries what bounds it: the lease it had
left when its holder died, and how much of its recovery window the database
was unreachable for. The bound is

    max(0, lease left)  <=  recovery  <=  max(0, lease left) + reap + outage overlap

The clamp at zero matters at both ends. A lease that had already expired is
reaped at the reaper's next tick, so the wait is between nothing and one
interval -- without the clamp the upper bound went negative and every such
sample was reported as out of bounds.

This is why the measurement is reported against a derived bound rather than a
remembered one. The two surprises above were found by checking, not by
reasoning.

### D56. Leaked temp files are counted, not failed

Every artifact write is a hidden `.tmp-` sibling followed by `rename(2)`. A
worker SIGKILLed between the two leaves the temp file behind.

That is garbage, not corruption, and the invariant check says so: nothing in
the system reads a path beginning with `.tmp-`, so a leaked temp cannot be
served to anything. Failing the run for it would make every chaos run fail for
a reason that is by design, and the one thing worse than a missing check is a
check that always fires.

The count is reported, because silently ignoring the files would be the other
failure mode. What *is* checked as corruption: a record that does not parse, a
record whose fields contradict each other, a record filed under a score key
that is not its own, a record pointing at a missing encode, and an encode whose
size on disk disagrees with the byte count its record claims. The last is
precisely what a torn write would produce if the rename discipline were not
there.

### D57. A kill takes the whole process group

Workers are started with `Setpgid`, and a kill signals the group. A SIGKILL
therefore reaches the worker and the ffmpeg it is running.

This models the fault that matters -- a machine or a container going away --
rather than a parent dying while its child keeps burning four cores. It is also
a measurement decision: orphaned ffmpeg processes would steal CPU from every
later run in the batch and make the wall times incomparable.

The pause fault does not have this property in the same way. SIGSTOP reaches
the group, so the ffmpeg freezes too, which is what makes the lease expire
while real work is suspended.

### D58. Invariant 4 is a byte comparison, not a tolerance

`selection.json` carries no timestamps and no wall times -- a Phase 3 decision
(D31) -- so two runs that made the same decisions produce identical bytes.
Invariant 4 compares sha256, not VMAF values within an epsilon.

A tolerance would hide exactly the bug worth finding. If a stale worker's
result were ever committed, the selection would differ in one shot's chosen CRF
and the bitrate would move by a fraction of a percent, which any sensible
tolerance would absorb. The byte comparison makes that a failure.

The previous run's `selection.json` is deleted before each chaos run, so a run
that never got far enough to write one fails invariant 4 rather than passing it
against a stale file.

### D59. The fault injector does not depend on the database

**This was a bug in the harness, and it is worth recording because it made the
test weaker while the report said it was stronger.**

A kill fault sampled the victim's leases first, so the recovery could be
timed, and returned early if that query failed. The query is a query, so a
kill scheduled inside a database outage found it unreachable and returned --
without killing the worker. The run then reported four faults fired while only
three had happened:

```
  plan      39.2s kill w4
    37.2s stopping postgres for 8.0s
    40.9s SIGSTOP w2 ...
    46.0s postgres accepting connections again after 8.88s
```

No SIGKILL for w4 anywhere, and `faults: 4 fired`.

The sampling is now best-effort and the signal is sent regardless. A fault
whose measurement could not be taken is recorded with `sample_error` and
contributes no recovery sample, but it still happened and the invariants are
still checked against it. An injector that cannot inject while the database is
down is useless at exactly the moment the test is hardest.

The general rule this is an instance of: **the thing doing the breaking must
not share a dependency with the thing being broken.** The driver still reads
the queue to time recovery and to check invariants afterwards, and both of
those are allowed to fail; only the injection itself must not.

### D60. Faults fire on independent timers

Faults are scheduled independently, so they fire independently: one goroutine
and one timer each, rather than one loop that sleeps to each in turn.

The sequential version was wrong in a way that was easy to miss, because the
log looked right. A database outage holds the container down for eight
seconds, and while the loop was blocked there every later fault waited. A kill
drawn for 39 s actually landed at 46 s -- and the log printed the *planned*
time, so it read as though it had fired on schedule.

Two changes came out of that. Faults each get a goroutine, and every log line
reports elapsed time measured from the start of the run rather than the time
the plan asked for. `FaultOutcome.FiredAt` records the same thing, so the
report can be checked against the plan instead of restating it.

The fault log is mutex-guarded as a consequence: several goroutines write to a
writer the caller chose, and an unsynchronised writer would be a data race.

### D61. A timed-out run is not a result, and must prove it was not a stall

The harness stops a run at a deadline so a hang cannot block the batch
forever. The first full-grid attempt then failed like this:

```
  FAIL    every_job_terminal           211 jobs never reached a terminal state
  FAIL    selections_match_clean_run   chaos run selection: no such file or directory
  wall 1800.0s
```

`1800.0` is exactly the 30-minute default. The deadline was not reachable from
the command line, the full grid forced with two of four workers killed needs
longer than that, and the harness killed the remaining workers itself -- `w3`
and `w4` exited with `signal: killed` while the plan had only killed `w1` and
`w2`. 1163 of 1374 jobs had committed, and the rest were left `pending` and
`ready` because nothing was alive to take them.

Two things were wrong, and the second is the interesting one.

**The deadline is now a flag.** `-deadline` defaults to 1800 s, which suits the
small chaos config, and the full-grid run passes 7200.

**A timed-out run is reported as not-a-result, but is not excused.** The
temptation is to treat a timeout as a harness problem and move on. That cannot
be right, because a genuine hang -- the exact failure this phase exists to
catch -- also reaches the deadline and also leaves jobs unfinished. The two are
indistinguishable from the final state alone.

So the driver samples the terminal-job count every 5 seconds, and
`Result.Advanced(window)` reports how many jobs finished in the run's last
window. On a timeout:

| Jobs finished in the last 60 s | Reading |
|---|---|
| more than zero | the workload outran the deadline; raise it and rerun |
| zero | the run stalled, which is a real failure |
| too few samples to say | reported as "no verdict", not as zero -- "no evidence" and "no progress" are different answers |

The console says which before printing the verdicts, so they are not read as
something the queue did.

This is the fourth defect of the phase that was in the harness rather than the
system (with D59, D60, and the duration-unit mix-up in D51). They are recorded
with the same weight as the one real bug on purpose: a test rig that reports a
failure it caused itself costs exactly as much debugging time as a real one,
and a rig that reports success it did not earn costs far more.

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

## 6. Phase 1 measurements

**Test source:** the Phase 0 clip -- Tears of Steel frames 4800-7679, FFV1
lossless, 1920x800, 24 fps, 2880 frames.

Reproduce with `make detect && make shots && make contact-sheet`.

| measurement | value |
|---|---|
| MAFD values extracted | 2880 (one per frame, one decode pass) |
| adaptive rule candidates | 24 |
| `scdet` score candidates | 24 |
| candidates both signals agreed on | 24 |
| candidates only one signal found | 0 |
| boundaries dropped for `min_frames` | 1 |
| boundaries added for `max_frames` | 4 |
| **shots** | **28, covering all 2880 frames** |
| shot length min / median / max | 24 / 98 / 228 frames (1.00 / 4.08 / 9.50 s) |
| detector wall time | 95.5 s |
| contact sheet (27 boundaries) | 14.7 s |

The dropped boundary is a cut detected on frame 2879, the final frame of the
clip, which would have left a 1-frame shot. The 4 added boundaries subdivide
one 759-frame stretch that exceeds `max_frames`.

MAFD distribution on this clip, which is what the thresholds were set against:
median 2.55, p90 8.70, p99 13.17, max 23.31. Detected cuts sit at 16.2 to 23.3.

The 95.5 s is dominated by three full decode passes of a 2.4 GB lossless file
(frame count, scdet, and the SHA-256 read), not by the detection logic. It is
left unoptimised because Phase 4 runs detection once per source as a single DAG
node, where it is not the bottleneck; `--no-hash` removes one pass for runs that
do not need a Phase 2 cache key.

**One false-positive mode observed and handled:** frame 375 carries MAFD 17.3,
high enough to look like a cut, two frames after the genuine cut at 373. It is
the new shot's second frame still differing sharply from the old one. Neighbour
suppression over a 24-frame window keeps only the strongest frame of such a run,
and 375 is correctly discarded.

## 7. Phase 2 measurements

Machine: Apple M4, 10 logical cores, 24 GB RAM, macOS 15.7.3 arm64.
Tools: ffmpeg 7.1.1, SVT-AV1 3.1.0, libvmaf 3.0.0, model `vmaf_v0.6.1.json`.
Source: `work/sources/tos_png_f4800+2880.mkv`, 1920x800, 24/1 fps, 2880 frames,
lossless FFV1 cut from Tears of Steel (CC BY 3.0).
Grid: 4 fractions x 6 CRFs = 24 points. 28 shots x 24 = **672 jobs**.

Reproduce with `make detect && make grid && make grid-status && make plots`.

### Cost of the full search

```
make grid            # 672 jobs, -jobs 2
extract  : 26 shots extracted in 342.0s, 2 reused, 2.29 GiB of lossless mezzanines
cache    : 48 of 672 jobs served from cache, 0 re-scored from an existing encode
work     : 624 encodes (1506.1s), 624 scores (1587.1s)
wall     : 2110.8s with -jobs 2
index    : work/artifacts/grid.json (672 records)
```

Totals over all 672 records: **1585 s encoding + 1668 s scoring = 0.90
core-hours** of search for 2 minutes of video. Wall time was 35.2 minutes.
Artifacts: 2.4 GB of lossless per-shot clips, 551 MB of encodes, 36 MB of VMAF
logs, 2.6 MB of result records.

### Scoring does not get cheaper at lower resolutions

| rung | jobs | encode s | score s | encodes GiB |
|---|---|---|---|---|
| 1920x800 (1.00) | 168 | 616 | 418 | 0.238 |
| 1276x532 (0.67) | 168 | 394 | 422 | 0.132 |
| 960x400 (0.50) | 168 | 320 | 415 | 0.082 |
| 638x266 (0.33) | 168 | 255 | 413 | 0.047 |

Encoding cost falls by 2.4x from the native rung to the smallest, as expected.
Scoring cost is **flat within 2%**, because D6 upscales every encode back to
1920x800 before comparing: VMAF always does the same amount of work whatever
the encode's resolution.

The consequence is that scoring is 51% of the search and does not shrink as the
grid reaches down. Phase 4 therefore has to distribute score jobs, not just
encode jobs -- scheduling only the encodes would leave more than half the work
on one machine.

### Local parallelism flattens at 2

One shot (shot 3, 91 frames, all 24 points), re-run with `-force` at each
setting:

| `-jobs` | wall | speedup |
|---|---|---|
| 1 | 78.4 s | 1.00x |
| 2 | 50.8 s | 1.54x |
| 4 | 47.2 s | 1.66x |

`-jobs 1` already averages about 6.3 cores of the 10 available: ffmpeg threads
internally and libvmaf runs at `n_threads=4`. Beyond 2 concurrent jobs the
machine is oversubscribed, and the per-job times confirm it -- total encode time
across the same 24 jobs rises from 27.2 s at `-jobs 1` to 70.1 s at `-jobs 4`
while wall time barely moves.

This is a local-pool measurement, not a Phase 4 number. It is recorded here
because it sets the expectation for where Phase 4's 1-to-8 worker scaling should
flatten on this hardware, and because it is why `make grid` defaults to
`-jobs 2`.

### Cache behaviour

A rerun of the completed search:

```
make grid-dry
cached   : 672 of 672 jobs (100.0%)
todo     : 0 jobs, 0 shot extractions
status   : every job is cached; a rerun would do no encoding or scoring

make grid
cache    : 672 of 672 jobs served from cache, 0 re-scored from an existing encode
work     : 0 encodes (0.0s), 0 scores (0.0s)
wall     : 0.0s with -jobs 2
```

All 672 records have distinct score keys, and every one has
`frames == encoded_frames == vmaf_frames`, so each score covered exactly the
frames its shot contains.

The first attempt at this rerun took **81.5 s** despite doing no encoding or
scoring. All of it was `ffprobe -count_frames` re-verifying the 28 lossless
clips, which means fully decoding 2.3 GB to re-establish something Extract had
already verified before renaming each file into place. Matroska carries no
`nb_frames` for an FFV1 stream, so there was nothing cheap to read back. The
fix was the sidecar described in D23/`MezzMeta`: the verified frame count is
written next to the clip when it is produced, and reuse checks the sidecar plus
the clip's size on disk. That took the rerun to **0.0 s**.

### What the grid shows about the premise

Per-shot optimization can only beat a fixed ladder if shots differ. They do,
by a lot. Interpolating along each shot's upper hull:

- at **VMAF 90**, all 28 shots are reachable, and the bitrate they need spans
  12,535 to 274,188 bits per frame -- a **21.9x spread** (cheapest: shot 15,
  dearest: shot 6).
- at **VMAF 95**, 26 of 28 shots are reachable, spanning
  16,223 to 492,630 bits per frame -- a **30.4x spread**.

Two shots (6 and 12, both high motion) do not reach VMAF 95 anywhere on the
grid, even at native resolution and CRF 20. Phase 3's BD-rate must therefore be
computed over the overlapping quality range only, which was already the plan,
and this is the concrete reason it matters here.

The resolution axis earns its place too: across all 28 shots the upper hulls
use 165 native-resolution points and **101 points from the three smaller
rungs**, and every one of the 28 shots has at least one sub-native point on its
hull. A CRF-only search on one resolution would have missed those.

`work/artifacts/plots/rq_overview.png` shows all 28 hulls on one pair of axes;
the per-shot plots show each rung separately with its CRF labels.

## 8. Phase 3 measurements

Same machine, tools and source as section 7. Everything below comes from the
672 measured grid points; Phase 3 encodes nothing new.

Reproduce with `make results` (optimize, package, BD-rate table, plots).

### Hulls

```
hulls     : 672 measured points reduce to 266 hull vertices (60% dominated or interior)
```

60% of the measured grid can never be selected at any multiplier. Those points
were still worth measuring -- which ones are dominated is not knowable in
advance -- but it bounds how much a cleverer search could save in Phase 6.

### The headline operating point

```
target    : vmaf 93.00
achieved  : vmaf 93.073, 1271.4 kbps, lambda 0.000117986 (60 bisection steps)
gap       : 0.0729 in the target's units
```

At VMAF 93 every shot chooses native 1920x800 and only CRF varies: 1 shot at
CRF 26, 5 at 32, 13 at 38, 8 at 44, 1 at 50. Resolution adaptation appears at
lower targets, where the bit budget makes downscaling worthwhile:

| target VMAF | 1920x800 | 1276x532 | 960x400 |
|---|---|---|---|
| 80 | 6 | 15 | 7 |
| 85 | 21 | 6 | 1 |
| 90 | 27 | 1 | 0 |
| 93 | 28 | 0 | 0 |

### BD-rate

```
  baseline            cubic   piecewise     overlap (VMAF)
  fixed-ladder      -22.93%     -24.61%    63.52 to 97.16
  per-title          -8.54%      -5.07%    57.34 to 98.04
```

Per-shot needs about 23% fewer bits than the fixed ladder for the same VMAF,
and about 5-9% fewer than per-title. The second number is the honest one: most
of the 23% is simply the benefit of looking at the content at all, which
per-title also gets.

The two interpolations differ by 3.5 points against per-title because that
curve has only 9 points. Both are negative and the direction is not in doubt;
the magnitude is good to a few points, not to a decimal.

At the extremes the three curves meet, because at the cheapest and dearest
settings there is no freedom left to exploit -- visible in
`work/artifacts/plots/bdrate_curves.png`.

### Packaging

```
segments  : 28, 119.98 s, 18.18 MiB
init segs : 1 distinct
disconts  : 0 resolution changes
verify    : 2880 frames, matching the source exactly
```

At a lower target the resolution-switching path is exercised properly:

```
make optimize TARGET_VMAF=80 && make package
segments  : 28, 119.98 s, 6.12 MiB
sizes     : 1276x532 x15, 1920x800 x6, 960x400 x7
init segs : 3 distinct (one per resolution, shared between shots)
disconts  : 18 resolution changes marked with EXT-X-DISCONTINUITY
verify    : 2880 frames, matching the source exactly
```

Both streams decode end to end to exactly the source's frame count, across 18
mid-stream resolution changes in the second case.

**What "verified" means here**: a full decode of the playlist by ffmpeg. That
proves a decoder walks every segment, crosses every resolution change, and
recovers every frame. It does **not** prove a browser plays it. Browser
playback has not been checked.

The packaged duration is 119.98 s against a true 120.00 s, a drift of 0.017%.
The cause is traceable: Phase 2 writes encodes into Matroska, whose default
timebase is 1 ms, so 24 fps frame durations quantise to 41 and 42 ms. The
timeline built from those durations is self-consistent and gap-free, but it is
0.02 s short. Fixing it means writing the encodes with a finer timebase, which
would invalidate the whole Phase 2 cache; it is recorded here rather than done.

## 9. Phase 4 measurements

Same machine, tools and source as sections 7 and 8. Postgres 17 in Docker;
encode and score still run natively on the host (D3).

### The DAG

```
make run-fresh WORKERS=4
dag       : 1374 jobs
            extract   28
            encode    672
            score     672
            optimize  1
            package   1
```

### Acceptance 1: the distributed run reproduces the single-machine run

Both `work/artifacts/grid.json` and `work/artifacts/selection.json` came out
**byte-for-byte identical** to the Phase 3 single-machine artifacts.

That first comparison was on a fully cached run, which only proves the cache
was honoured. To test the compute path, the records for shots 3 and 11 were
deleted and the run repeated on 6 workers, recomputing 48 grid points for
real (165.5 s wall, 780% CPU):

```
compared 48 regenerated records against the originals
mismatches in measured fields: 0
```

Every VMAF mean matched to six decimal places and every byte count exactly;
only `created_at` and the wall-time fields differ, as they must. The selection
remained byte-identical.

### Acceptance 2: lease expiry and stale commits

23 integration tests against a real Postgres (`make db-up && make
test-postgres`). Stock Postgres semantics are what is under test, so a fake
would test nothing worth testing.

The ones that carry the safety argument:

| test | what it establishes |
|---|---|
| `TestConcurrentClaimsNeverHandOutTheSameJobTwice` | 8 workers, 40 jobs, no job claimed twice |
| `TestAnExpiredLeaseIsReturnedToTheQueue` | reaped job is reclaimable, with a higher fence |
| `TestAStaleWorkerCannotCommitAfterItsJobWasReassigned` | the slow worker's commit is refused; the result on disk is the live holder's |
| `TestHeartbeatFailsOnceTheLeaseHasBeenReassigned` | a worker learns it lost the job instead of finishing it |
| `TestAStaleCompletionDoesNotReleaseDependents` | a rejected result does not start downstream work |
| `TestADeadJobKillsEverythingDownstreamOfIt` | 4 of 4 jobs terminal after one unrecoverable failure |
| `TestNoJobCommitsTwiceUnderConcurrentExpiry` | 6 workers, 25 jobs, 20-80 ms leases, reaper every 10 ms |

The last one is the closest thing here to Phase 5:

```
25 jobs, 25 accepted commits, final states map[done:25]
```

### Acceptance 3: live progress

```
  stage     pending   ready running    done    dead   total  progress
  extract         0       0       0      28       0      28  [########################] 100%
  encode          0     240       0     432       0     672  [###############.........]  64%
  score         240       0       4     428       0     672  [###############.........]  64%
  optimize        1       0       0       0       0       1  [........................]   0%
  package         1       0       0       0       0       1  [........................]   0%

  total         242     240       4     888       0    1374  [###############.........]  65%

  workers holding a lease:
    w1                       1 job(s), lease to 19:18:44
```

`make watch` refreshes it. The query takes no locks, so polling does not slow
the run.

### Killing workers for real

Not the Phase 5 harness, which is 20 seeded runs with a recovery-time
distribution. This is one manual demonstration that the design survives a real
SIGKILL before that work starts.

Two of four workers SIGKILLed mid-run, 15 s lease:

```
lease     : 15s, reaped every 3s by every worker
[w4] reaped 1 expired leases, 0 dead
[w4] done: 430 claimed, 430 completed, 0 failed, 0 lost to a stale lease
[w2] done: 425 claimed, 425 completed, 0 failed, 0 lost to a stale lease
[w3] done: 428 claimed, 428 completed, 0 failed, 0 lost to a stale lease

  state   : FINISHED, all 1374 jobs done
wall      : 113.0 s with 4 workers
```

The surviving workers finished the run, the one in-flight job the killed
workers held was reaped and redone, and the selection stayed byte-identical.

**This demonstration found a real bug.** The first attempt hung. The reaper
then lived in one designated worker and ran only between claims; that worker
was one of the two killed, so expired leases were never returned. Four jobs
sat in `running` with leases ten minutes past expiry. D43 records the fix --
every worker reaps, on its own ticker -- and the rerun above is after it.

No throughput or speedup numbers are reported here. Measuring scaling needs
`-force` runs at 1, 2, 4 and 8 workers with repetitions, which is Phase 6.

## 10. Phase 5 measurements

Machine and toolchain as section 5. Every number below comes from
`work/chaos/chaos-report.json`, written by the command in the header, and can
be re-derived from it with `make chaos-report`.

```
make chaos-all
# or, to reproduce the batch alone against an existing baseline:
make chaos CHAOS_RUNS=20 CHAOS_SEED=1
```

### Setup

| | |
|---|---|
| source | `work/sources/chaos_f0+480.mkv`, 1920x800, 24 fps, 480 frames (20 s) |
| shots | 7, covering all 480 frames |
| grid | 4 fractions x 3 CRFs = 12 points per shot |
| DAG | **177 jobs**: 7 extract, 84 encode, 84 score, 1 optimize, 1 package |
| workers | 4 processes per run, `encode.threads` 4, lease 15 s, reaped every 3.75 s, heartbeat every 5 s |
| cache | every run forced, so all 84 grid points are recomputed each time |
| baseline | one clean run with no faults; its `selection.json` is what every chaos run must reproduce |

### The batch

```
runs      : 20 passed, 0 failed
faults    : 80 fired, 37 kills caught a worker mid-job
batch wall: 3018.6 s
```

| | |
|---|---|
| seeds | 1 to 20 |
| run wall | min 139.0 s, median 150.3 s, max 165.3 s |
| worker processes started | 80 (20 runs x 4) |
| worker exits | 40 killed by the plan, 40 exited 0, **0 crashed or gave up** |
| runs that hit the deadline | 0 |

### Invariants

| Invariant | Result |
|---|---|
| every job reaches a terminal state | **20/20** |
| each job has at most one committed result | **20/20** |
| no artifact is corrupt | **20/20** |
| final selections match a clean run | **20/20** |

Across the whole batch: **3540 jobs enqueued, 3540 accepted completions, 0
failed, 0 dead.** 3540 is exactly 20 x 177, so no job was left behind and none
committed twice. Invariant 3 checked 84 records and 84 encodes per run and
found **0 leaked temp files**, which is more than expected -- a worker killed
between writing a temp file and renaming it should sometimes leave one, and
across 40 kills none did.

**"0 failed" does not mean nothing went wrong.** It means nothing *reported* a
failure, and that is a different claim worth spelling out:

- A reaped lease is not a worker-reported failure. The reaper returns the job
  to `ready` and bumps the fence; no worker wrote an audit row, because no
  worker was alive to write one.
- A refused stale commit writes nothing at all. The worker discovers at its
  heartbeat that it has lost the lease, discards its finished work, and never
  reaches `Complete`.

So the audit trail reads as a perfectly clean run, while 40 workers were
SIGKILLed and 20 stale commits were refused. The evidence that the faults
landed is elsewhere, and is reported alongside:

| Evidence | Count | What it proves |
|---|---|---|
| kills that caught a worker mid-job | 37 of 40 | the SIGKILLs hit work in progress, not idle gaps |
| stale commits refused by the fence | **20** (one per run) | the pause fault reached the stale-commit path every single run, and the fence held |
| queue outages ridden out by a worker | **45** | workers survived the Postgres outage instead of exiting -- see D52 |

The three kills that caught an idle worker are reported, not discarded. They
contribute no recovery sample, because a kill that caught nothing measures
timing luck rather than recovery.

### Recovery time

37 samples, one per kill that caught the victim holding at least one lease.
Sampled every 100 ms, so each figure carries that much quantisation.

| | |
|---|---|
| n | 37 |
| min | 8.60 s |
| p50 | **15.70 s** |
| p90 | 18.10 s |
| p99 | 29.10 s |
| max | 29.10 s |
| mean | 15.98 s (sd 3.25) |

```
  histogram, 1 s buckets
     8- 9s  #                              1
    11-12s  ##                             2
    13-14s  ###                            3
    14-15s  ########                       8
    15-16s  #######                        7
    16-17s  ######                         6
    17-18s  ####                           4
    18-19s  ####                           4
    23-24s  #                              1
    29-30s  #                              1
```

The bulk sits between 13 and 19 seconds, which is where a 15 s lease reaped
every 3.75 s should put it. The tail is not noise, and neither end is:

- **8.60 s, below a full lease.** The worker could not heartbeat through a
  database outage, so it died holding a lease that was already nearly expired.
  Lease left at the kill ranged 5.36 s to 14.98 s across the batch, not 15 s
  flat, and that is why.
- **23.80 s and 29.10 s, above lease plus reap.** An outage sat across the
  moment the lease expired. The reaper is a query; nothing can be reclaimed
  while Postgres is down. 9 of the 37 samples overlapped an outage, 79.62 s in
  total.

Every sample is therefore checked against its own bound rather than one window
for the batch:

    max(0, lease left)  <=  recovery  <=  max(0, lease left) + reap + outage + (reap if outage else 0)

**All 37 fall inside it.** That statement is worth less than it looks without
the next paragraph, because the bound was wrong twice before it was right, and
both corrections came from measurement rather than from thinking harder.

| Version of the bound | What contradicted it |
|---|---|
| `lease - heartbeat` to `lease + reap`, one window for the batch | 6.2 s against a 15 s lease: a worker that could not heartbeat died holding a nearly expired lease |
| per sample, `lease left + reap`, clamped at zero | 23.8 s: an 8.8 s outage sat across the lease expiry, and the reaper could not run |
| per sample, plus the outage | **29.10 s (seed 11)**: the lease expired 3.1 s before the outage began, less than one 3.75 s tick, so no tick had yet had the chance to notice; only the first tick after the database returned could do the work |

The last term -- one more reap interval when an outage is involved -- is the
reaper's ticker resuming, and it is granted once rather than per failed tick.
`TestADatabaseOutageWidensTheRecoveryBound` pins both directions, including
that an outage does not become a blank cheque.

### What was fixed because of this phase

| | Found by | Recorded as |
|---|---|---|
| A worker exited on any queue error, so an 8 s Postgres outage left 134 jobs stranded with no workers | the first database-outage fault | D52 |
| The fault injector read the victim's leases before killing it and gave up if that query failed, so a kill inside an outage killed nothing while the report counted it as fired | seed 2, inspecting why a SIGKILL had no log line | D59 |
| Faults fired from one loop, so a blocking fault delayed every later one and the log printed scheduled rather than actual times | seed 2, a kill logged at 39.2 s that landed at 46 s | D60 |
| `lease_ms` was written with `.Milliseconds()` while every other duration field was a raw `time.Duration`, so the Python summary read the lease as 0 and declared every sample out of bounds | running the summary on a real report | D51 note, pinned by `DurationUnitsTest` |

The first is a bug in the system. The rest are bugs in the harness, and they
are listed with the same weight on purpose: a harness that silently fails to
inject a fault is worse than no harness, because it reports success.

### Full-grid confirmation

The batch above runs on a 20-second clip and a 12-point grid (D53). To check
that the result is not an artifact of the smaller workload, one chaos run was
done on the study's own configuration: the 2-minute clip, the 24-point grid,
and the full 1374-job DAG, forced.

**The first attempt did not produce a result.** It reached the harness's
30-minute deadline with 1163 of 1374 jobs committed, and the harness killed the
surviving workers itself. The two invariants it failed were caused by that, not
by the system. D61 records the fix -- a configurable deadline, and progress
sampling so a slow run can be told from a stalled one -- and the rerun below
uses a deadline that fits the workload.

That attempt still said something, and it is worth keeping rather than
discarding as a failed run:

| | |
|---|---|
| jobs committed before the deadline | 1163 of 1374, **0 dead** |
| at most one result per job | **ok** over 1163 commits |
| no corrupt artifact | **ok** over 672 records and 672 encodes |
| stale commits refused | 4 |
| queue outages ridden out | 3 |
| leaked temp files | **4** |

The leaked temp files are the first the project has seen, and they are the
expected behaviour rather than a defect: a worker SIGKILLed between creating
its temp file and renaming it leaves the temp behind, and nothing reads a
`.tmp-` path (D56). They are recorded because 40 kills in the small batch had
produced none, leaving it unproven that the check could see one at all.

Four workers were SIGKILLed in that run -- `w1` and `w2` by the plan, `w3` and
`w4` by the harness's own deadline cleanup, the latter two while holding
leases on long encodes. Four temps were left. Which kill produced which temp
is not recorded, so the match in count is not evidence of a one-to-one
relationship; what it does show is that a kill landing inside a write leaves
exactly the artefact the atomic-rename discipline predicts. The rerun below
killed two workers, neither mid-write, and leaked none.

### The confirmation run

```
shotopt chaos -config configs/default.json -runs 1 -seed 1   -workers 4 -lease 20 -kills 2 -pauses 1 -db-restarts 1 -db-down 10   -window 900 -deadline 7200
```

```
    93.9s SIGKILL w1, holding 1 lease(s) with 19.9s left
    93.9s w1 recovered in 21.20s
   257.2s stopping postgres for 10.0s
   268.1s postgres accepting connections again after 10.89s
   269.8s SIGSTOP w3 for 36.1s (lease is 20.0s), holding 1 lease(s)
   305.9s SIGCONT w3; its lease expired while it was frozen
   867.3s SIGKILL w2, holding 1 lease(s) with 15.8s left
   867.3s w2 recovered in 17.80s
  ok      every_job_terminal           no job left pending, ready or running
  ok      at_most_one_result_per_job   the commit trail holds one accepted completion per job
  ok      no_corrupt_artifact          672 records parse and agree with 672 encodes on disk
  ok      selections_match_clean_run   selection.json is byte-identical to the clean run (sha256 2d1e7306ade0)
  wall 1541.6s, recovery 21.20s, 17.80s, 1 stale commits refused, 3 queue outages ridden out
```

| | |
|---|---|
| DAG | **1374 jobs**: 28 extract, 672 encode, 672 score, 1 optimize, 1 package |
| grid | 4 fractions x 6 CRFs = 24 points per shot, over 28 shots, all forced |
| final states | **done 1374**, 0 pending, 0 ready, 0 running, **0 dead** |
| commit trail | **1374 accepted completions**, 0 failed, 0 dead |
| worker exits | `w1`, `w2` killed by the plan; `w3`, `w4` exited 0 |
| leaked temp files | 0 |
| wall | 1541.6 s with 2 of 4 workers killed |
| all four invariants | **pass** |

`selection.json` is byte-identical to the baseline, and that baseline is the
artifact Phase 3 produced on one machine and four Phase 4 distributed runs
reproduced. So the chain is: single machine, distributed, and now distributed
while two workers are killed, Postgres is taken away for eleven seconds, and a
third worker is frozen past its lease -- all producing the same bytes.

Recoveries of 21.20 s and 17.80 s against a 20 s lease reaped every 5 s, with
19.9 s and 15.8 s of lease left respectively. Both inside their bounds.

**One number here should not be compared with the timed-out attempt.** That run
committed 1163 jobs in 1800 s; this one committed 1374 in 1541.6 s, around 38%
faster per job. The runs are not comparable, because the machine was not quiet
during the first: this session was compiling and running the test suite
repeatedly while it ran. That is not proven retrospectively -- no CPU
measurement was taken at the time -- which is itself the point. It costs
nothing here, because Phase 5 is about correctness and both runs agree on
every invariant they reached. It would invalidate a throughput measurement
completely, and Phase 6 is a throughput measurement.

## 11. Phase status

| Phase | Scope | Status |
|---|---|---|
| 0 | environment, repo, CI, source fetch, sample encode+score | complete |
| 1 | shot detection with a frame-exact manifest | complete |
| 2 | encode grid, VMAF scoring, content-addressed cache | complete |
| 3 | convex hull, Lagrangian optimiser, HLS packaging, BD-rate | complete |
| 4 | Postgres job DAG, leases, fencing, retries | complete |
| 5 | chaos testing and invariant checks | complete |
| 6 | benchmarks across content types, README | not started |

## 12. Known limitations (carried forward, not hidden)

- VMAF is one metric and a model; it does not capture banding or temporal
  artifacts well. Results are stated as VMAF results, not as "quality" results.
- Only one encoder (SVT-AV1) is studied. Conclusions do not transfer to other
  encoders without re-measuring.
- Per-shot encoding forces a keyframe per shot; very short shots pay
  disproportionately for it.
- Dissolves and fades are not detected as shot boundaries. A gradual transition
  becomes part of whichever shot it falls in, which costs bitrate on that shot.
- Shot detection has no ground truth here. Correctness is argued from the tiling
  invariant (proved), agreement between two independent signals (measured), and
  visual review of every cut (the contact sheet) -- not from a labelled dataset.
- The search itself is expensive: 0.90 core-hours for 2 minutes of video
  (section 7). Phase 6 reports this alongside the savings it finds, because
  savings without the cost is half a result.
- VMAF scoring does not get cheaper at lower resolutions, because every encode
  is upscaled to source resolution first. That is required for a fair
  comparison (D6), but it means the grid cannot be made cheap by reaching
  further down in resolution.
- The grid is a fixed sweep, not a search. Nothing here tries fewer encodes by
  predicting where the interesting part of a shot's curve is; 24 points per
  shot are always measured. A smarter search is possible and is not attempted.
- `-jobs` above 2 does not help on this machine (section 7), so the Phase 2
  numbers come from a lightly parallel run. Phase 4 measures scaling properly.
- Browser playback of the HLS stream is not verified. The automated check is a
  full decode by ffmpeg, which is a weaker claim than "it plays in Safari".
- The packaged stream is 0.017% short in duration, inherited from Matroska's
  1 ms timebase in the Phase 2 encodes (section 8).
- The stream has one variant. This project optimises a single rendition per
  shot; it does not build an ABR ladder of renditions, so there is no bitrate
  switching for a player to do.
- BD-rate against the fixed ladder depends on which CRF was assigned to which
  rung (D29). That choice was made blind, but a different blind choice would
  give a different number.
- Recovery from a killed worker is detected only by its lease expiring, so it
  is bounded below by whatever was left of that lease. Measured over 37 kills:
  median 15.7 s at a 15 s lease (section 10). A worker that shut down cleanly
  could release its job immediately; none does yet, so a planned shutdown costs
  the same as a crash.
- The SIGKILL demonstration in section 9 is one manual run. Phase 5 replaces it
  with seeded chaos runs and a measured recovery distribution (section 10).
- A score job may run on a worker that did not produce its encode. On one
  machine every worker shares the disk, so this costs nothing. On real
  separate machines the encode would have to move, and the storage interface
  exists for that but has only a local-disk implementation.
- No scaling numbers yet. Phase 4 establishes that distributed output is
  correct; Phase 6 measures what it buys.
- Only one source is measured so far. Every Phase 3 figure is for one
  two-minute animated clip; Phase 6 adds live action and high motion, and the
  numbers may not survive the change of content.
- The chaos batch runs on a 20-second clip and a 12-point grid, not the study's
  2-minute clip and 24-point grid (D53). The code under test is identical, but
  the batch says nothing about behaviour at scale; that rests on the single
  full-grid confirmation run in section 10.
- Fault coverage is three fault kinds: process death, a process frozen past its
  lease, and the database going away. Not covered: a disk filling up, a
  corrupted artifact already on disk, clock skew between workers, a partitioned
  network where Postgres is reachable from one worker and not another, or a
  worker that is slow rather than dead for reasons other than SIGSTOP.
- Invariant 3 checks that a record parses, is self-consistent, is filed under
  its own key, and agrees in size with its encode. It does not decode the
  encode to verify the bitstream. A file that is the right length but
  internally corrupt would pass, and only the atomic-rename discipline argues
  that cannot happen.
- The chaos driver and the workers run on one machine, so a "killed worker" is
  a killed process. A killed *machine* would also take its local artifacts
  with it, which the local-disk storage implementation does not model.
- `QueueGrace` is two minutes. An outage longer than that still ends the run.
  Nothing has measured where the useful ceiling is; the value was chosen to be
  comfortably longer than any outage the batch injects, not derived.
- Recovery is sampled every 100 ms, so each measurement carries that much
  quantisation. At recoveries of 10 to 18 seconds that is under 1%, but the
  figures are not more precise than the sampling.
- Benchmarks must run on a quiet machine. The timed-out full-grid attempt and
  its rerun differ by about 38% in throughput per job, most likely because
  this session was compiling and running tests during the first (section 10).
  No CPU measurement was taken at the time, so that is an explanation rather
  than a finding -- and Phase 6 must record load alongside every timing, not
  reconstruct it afterwards.
