// Package config loads ShotOpt's run configuration.
//
// Config is plain JSON so the project carries no third-party dependency for
// something this small; the tradeoff (no comments in the file) is noted in
// DESIGN.md. Every field that can change a measured number lives here, so a
// config file plus a source hash fully describes a run.
package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
)

// Config is the whole run configuration.
type Config struct {
	Tools   Tools   `json:"tools"`
	Encode  Encode  `json:"encode"`
	VMAF    VMAF    `json:"vmaf"`
	Grid    Grid    `json:"grid"`
	Ladder  Ladder  `json:"ladder"`
	Opt     Opt     `json:"optimize"`
	Shots   Shots   `json:"shots"`
	Paths   Paths   `json:"paths"`
	Workers Workers `json:"workers"`
}

// Tools holds executable paths, so a run can pin a specific build.
type Tools struct {
	FFmpeg  string `json:"ffmpeg"`
	FFprobe string `json:"ffprobe"`
}

// Encode holds encoder settings held constant across the entire study.
// Preset in particular must never vary between arms of a comparison.
type Encode struct {
	Encoder  string `json:"encoder"`   // libsvtav1
	Preset   int    `json:"preset"`    // SVT-AV1 preset, frozen for all runs
	PixFmt   string `json:"pix_fmt"`   // yuv420p
	Threads  int    `json:"threads"`   // per-encode thread cap; fixed so worker scaling is fair
	GOPExtra string `json:"gop_extra"` // extra -svtav1-params, applied to every encode
}

// VMAF holds scoring settings. The model is pinned by path: the default
// fixed-point model is deterministic across machines, unlike the float models.
type VMAF struct {
	ModelPath string `json:"model_path"`
	Threads   int    `json:"threads"`
	// Scaler used to bring a decoded encode back to source resolution before
	// scoring. Must be identical for every comparison, or the scaler becomes a
	// hidden variable in the results.
	UpscaleFlags string `json:"upscale_flags"`
}

// Grid is the encode search space (Phase 2).
//
// Rungs are stored as fractions of the source height rather than absolute
// heights. An absolute ladder silently upscales whenever a rung exceeds the
// source (this project's test clip is 1920x800 scope, so a 1080 rung would
// measure the scaler, not the encoder), and the same config could not be
// reused across sources of different sizes in Phase 6.
type Grid struct {
	Fractions []float64 `json:"fractions"` // of source height; 1.0 is native
	CRFs      []int     `json:"crfs"`
}

// GridPoint is one resolved rung: a concrete output size for a concrete source.
type GridPoint struct {
	Fraction float64 `json:"fraction"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	CRF      int     `json:"crf"`
}

// Label is a short, stable, filesystem-safe name for a grid point.
func (p GridPoint) Label() string {
	return fmt.Sprintf("h%04d_crf%02d", p.Height, p.CRF)
}

// ResolveGrid turns the configured fractions into concrete output sizes for a
// specific source, in a deterministic order (height descending, CRF ascending).
//
// Two fractions can resolve to the same even height on a small source; the
// duplicate rung is dropped rather than encoded twice under two names.
// Heights are computed here and passed to the scaler explicitly, so the output
// resolution is a property of this repository and not of ffmpeg's rounding.
func (c Config) ResolveGrid(srcW, srcH int) ([]GridPoint, error) {
	if srcW <= 0 || srcH <= 0 {
		return nil, fmt.Errorf("source dimensions %dx%d are not usable", srcW, srcH)
	}
	fracs := append([]float64(nil), c.Grid.Fractions...)
	sort.Sort(sort.Reverse(sort.Float64Slice(fracs)))
	crfs := append([]int(nil), c.Grid.CRFs...)
	sort.Ints(crfs)

	seen := map[int]bool{}
	pts := make([]GridPoint, 0, len(fracs)*len(crfs))
	for _, f := range fracs {
		h := evenDown(int(math.Round(float64(srcH) * f)))
		w := evenDown(int(math.Round(float64(srcW) * float64(h) / float64(srcH))))
		if h < 2 || w < 2 {
			return nil, fmt.Errorf("grid fraction %g resolves to %dx%d on a %dx%d source, which is too small", f, w, h, srcW, srcH)
		}
		if h > srcH || w > srcW {
			return nil, fmt.Errorf("grid fraction %g resolves to %dx%d, above the %dx%d source: scoring would measure the upscaler", f, w, h, srcW, srcH)
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		for _, q := range crfs {
			pts = append(pts, GridPoint{Fraction: f, Width: w, Height: h, CRF: q})
		}
	}
	if len(pts) == 0 {
		return nil, fmt.Errorf("grid resolved to no points")
	}
	return pts, nil
}

// evenDown rounds down to the nearest even number, which yuv420p requires of
// both dimensions. Rounding down never pushes a rung above the source.
func evenDown(v int) int { return v - v%2 }

// Ladder is the fixed-ladder baseline (Phase 3): a list of rungs chosen in
// advance and applied to any content, the way a conventional streaming ladder
// is. Each rung is one point on the baseline's rate-quality curve.
//
// The pairing of a CRF to each resolution is a judgment call. It was made
// before looking at any measurement, with equal CRF steps between adjacent
// rungs, because the point of this baseline is to be content-independent. It
// is in the config so the sensitivity of BD-rate to that choice can be
// measured rather than argued about.
type Ladder struct {
	Rungs []LadderRung `json:"rungs"`
}

// LadderRung is one fixed rung: a resolution and the CRF always used at it.
type LadderRung struct {
	Fraction float64 `json:"fraction"`
	CRF      int     `json:"crf"`
}

// Opt configures the per-shot optimizer (Phase 3).
type Opt struct {
	// TargetVMAF is the headline operating point: the frame-weighted mean VMAF
	// the Lagrangian search aims for.
	TargetVMAF float64 `json:"target_vmaf"`

	// SweepVMAF are the operating points the BD-rate curve is built from.
	// Sweeping quality rather than rate matches how BD-rate is defined -- the
	// rate needed at equal quality -- so the overlapping-quality-range rule
	// falls out of the sweep instead of being reconstructed afterwards.
	SweepVMAF []float64 `json:"sweep_vmaf"`

	// BisectIterations bounds the search for the Lagrange multiplier. Each
	// iteration halves the bracket, so this is a precision setting, not a
	// termination risk: the loop always ends.
	BisectIterations int `json:"bisect_iterations"`

	// Tolerance is how close to the target counts as hitting it. A target
	// between two hull vertices is not exactly reachable at any multiplier
	// (see DESIGN.md on the duality gap), so the optimizer reports what it
	// actually achieved rather than pretending to have hit the target.
	Tolerance float64 `json:"tolerance"`
}

// Shots configures shot detection (Phase 1). These are passed straight through
// to python/detect_shots.py, so the manifest's recorded params and this struct
// cannot drift apart.
type Shots struct {
	MinFrames int `json:"min_frames"`
	MaxFrames int `json:"max_frames"`

	// Window is the rolling-median half-window, in frames, that each frame's
	// MAFD is judged against.
	Window int `json:"window"`
	// Ratio is how far above its local median a frame must sit to be a cut.
	Ratio float64 `json:"ratio"`
	// Floor is an absolute MAFD minimum, so a quiet scene's tiny fluctuations
	// never qualify however exceptional they look in relative terms.
	Floor float64 `json:"floor"`
	// MedianFloor bounds the local median from below, keeping the ratio test
	// meaningful in a static shot where the median is near zero.
	MedianFloor float64 `json:"median_floor"`
	// ScoreThreshold applies to scdet's own score, the cross-check signal.
	ScoreThreshold float64 `json:"score_threshold"`
	// SuppressGap collapses candidates closer together than this many frames,
	// keeping only the strongest; a hard cut sets off the frames after it.
	SuppressGap int `json:"suppress_gap"`
}

// Paths are filesystem locations, all relative to the repo unless absolute.
type Paths struct {
	Work      string `json:"work"`      // scratch + artifacts root
	Sources   string `json:"sources"`   // downloaded + cut sources
	Artifacts string `json:"artifacts"` // encodes, scores, packaged output
}

// Workers configures the distributed executor (Phase 4).
type Workers struct {
	Count        int    `json:"count"`
	LeaseSeconds int    `json:"lease_seconds"`
	MaxRetries   int    `json:"max_retries"`
	DatabaseURL  string `json:"database_url"`
}

// Default returns the built-in configuration. configs/default.json is generated
// from this, so the two can never silently diverge.
func Default() Config {
	return Config{
		Tools: Tools{FFmpeg: "ffmpeg", FFprobe: "ffprobe"},
		Encode: Encode{
			Encoder: "libsvtav1",
			Preset:  6,
			PixFmt:  "yuv420p",
			Threads: 4,
			// Closed GOP with a keyframe only at the start: each shot is encoded
			// as its own independent segment, so no frame references another
			// shot and shots can be recombined freely.
			GOPExtra: "scd=0:keyint=-1:irefresh-type=2",
		},
		VMAF: VMAF{
			ModelPath:    "/opt/homebrew/share/libvmaf/model/vmaf_v0.6.1.json",
			Threads:      4,
			UpscaleFlags: "flags=bicubic",
		},
		Grid: Grid{
			// 1, 2/3, 1/2 and 1/3 of the source height: the conventional
			// 1080/720/540/360 ladder expressed so it holds on any source.
			Fractions: []float64{1.0, 2.0 / 3.0, 0.5, 1.0 / 3.0},
			CRFs:      []int{20, 26, 32, 38, 44, 50},
		},
		Ladder: Ladder{
			// Equal CRF steps down the ladder, top rung at a conventional
			// default quality. Chosen without reference to any measurement.
			Rungs: []LadderRung{
				{Fraction: 1.0, CRF: 26},
				{Fraction: 2.0 / 3.0, CRF: 32},
				{Fraction: 0.5, CRF: 38},
				{Fraction: 1.0 / 3.0, CRF: 44},
			},
		},
		Opt: Opt{
			TargetVMAF:       93.0,
			SweepVMAF:        []float64{75, 80, 85, 90, 93, 95},
			BisectIterations: 80,
			Tolerance:        0.01,
		},
		Shots: Shots{
			MinFrames: 24, MaxFrames: 240,
			Window: 15, Ratio: 3.0, Floor: 8.0, MedianFloor: 0.5,
			ScoreThreshold: 10.0, SuppressGap: 24,
		},
		Paths: Paths{
			Work:      "work",
			Sources:   "work/sources",
			Artifacts: "work/artifacts",
		},
		Workers: Workers{
			Count:        1,
			LeaseSeconds: 60,
			MaxRetries:   3,
			DatabaseURL:  "postgres://shotopt:shotopt@localhost:5434/shotopt?sslmode=disable",
		},
	}
}

// Load reads a config file over the defaults. Fields absent from the file keep
// their default, so configs stay small and diffs show only what a run changed.
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	dec := json.NewDecoder(newTrimReader(b))
	dec.DisallowUnknownFields() // typo in a config must fail loudly, not silently
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate rejects configurations that would produce meaningless measurements.
func (c Config) Validate() error {
	if c.Encode.Encoder == "" {
		return fmt.Errorf("encode.encoder must be set")
	}
	if c.Encode.Preset < 0 || c.Encode.Preset > 13 {
		return fmt.Errorf("encode.preset %d out of range 0..13", c.Encode.Preset)
	}
	if c.Encode.Threads < 1 {
		return fmt.Errorf("encode.threads must be >= 1 (fixed thread count keeps worker scaling fair)")
	}
	if len(c.Grid.Fractions) == 0 {
		return fmt.Errorf("grid.fractions is empty")
	}
	if len(c.Grid.CRFs) == 0 {
		return fmt.Errorf("grid.crfs is empty")
	}
	for _, f := range c.Grid.Fractions {
		if f <= 0 || f > 1 {
			return fmt.Errorf("grid.fractions: %g must be in (0, 1]; above 1 would upscale and measure the scaler", f)
		}
	}
	for _, q := range c.Grid.CRFs {
		if q < 0 || q > 63 {
			return fmt.Errorf("grid.crfs: %d out of SVT-AV1 range 0..63", q)
		}
	}
	if len(c.Ladder.Rungs) < 4 {
		return fmt.Errorf("ladder.rungs has %d entries; BD-rate's cubic fit needs at least 4 points", len(c.Ladder.Rungs))
	}
	seenRung := map[float64]bool{}
	for _, r := range c.Ladder.Rungs {
		if r.Fraction <= 0 || r.Fraction > 1 {
			return fmt.Errorf("ladder.rungs: fraction %g must be in (0, 1]", r.Fraction)
		}
		if r.CRF < 0 || r.CRF > 63 {
			return fmt.Errorf("ladder.rungs: crf %d out of SVT-AV1 range 0..63", r.CRF)
		}
		if seenRung[r.Fraction] {
			return fmt.Errorf("ladder.rungs: fraction %g appears twice; a ladder has one CRF per rung", r.Fraction)
		}
		seenRung[r.Fraction] = true
	}
	if c.Opt.TargetVMAF <= 0 || c.Opt.TargetVMAF > 100 {
		return fmt.Errorf("optimize.target_vmaf %g outside 0..100", c.Opt.TargetVMAF)
	}
	if len(c.Opt.SweepVMAF) < 4 {
		return fmt.Errorf("optimize.sweep_vmaf has %d points; BD-rate's cubic fit needs at least 4", len(c.Opt.SweepVMAF))
	}
	for i, v := range c.Opt.SweepVMAF {
		if v <= 0 || v > 100 {
			return fmt.Errorf("optimize.sweep_vmaf[%d] = %g outside 0..100", i, v)
		}
		if i > 0 && v <= c.Opt.SweepVMAF[i-1] {
			return fmt.Errorf("optimize.sweep_vmaf must increase; %g follows %g", v, c.Opt.SweepVMAF[i-1])
		}
	}
	if c.Opt.BisectIterations < 1 {
		return fmt.Errorf("optimize.bisect_iterations must be >= 1")
	}
	if c.Opt.Tolerance <= 0 {
		return fmt.Errorf("optimize.tolerance must be > 0")
	}
	if c.Shots.MinFrames < 1 {
		return fmt.Errorf("shots.min_frames must be >= 1")
	}
	if c.Shots.MaxFrames < c.Shots.MinFrames {
		return fmt.Errorf("shots.max_frames (%d) < shots.min_frames (%d)", c.Shots.MaxFrames, c.Shots.MinFrames)
	}
	if c.Shots.Window < 1 {
		return fmt.Errorf("shots.window must be >= 1")
	}
	if c.Shots.Ratio <= 1 {
		return fmt.Errorf("shots.ratio must be > 1; at or below 1 every frame is a cut")
	}
	if c.Shots.Floor < 0 {
		return fmt.Errorf("shots.floor must be >= 0")
	}
	if c.Shots.MedianFloor <= 0 {
		return fmt.Errorf("shots.median_floor must be > 0, or the ratio test divides by zero in a static shot")
	}
	if c.Shots.ScoreThreshold < 0 {
		return fmt.Errorf("shots.score_threshold must be >= 0")
	}
	if c.Shots.SuppressGap < 1 {
		return fmt.Errorf("shots.suppress_gap must be >= 1")
	}
	if c.Workers.LeaseSeconds < 1 {
		return fmt.Errorf("workers.lease_seconds must be >= 1")
	}
	if c.Workers.MaxRetries < 0 {
		return fmt.Errorf("workers.max_retries must be >= 0")
	}
	return nil
}

// GridSize is the nominal number of points per shot, before duplicate rungs are
// dropped for a particular source. Use len(ResolveGrid(...)) for the real count.
func (c Config) GridSize() int { return len(c.Grid.Fractions) * len(c.Grid.CRFs) }

// EncodeKey summarizes the settings that are held constant across the study.
// It goes into cache keys alongside tool versions and the per-job parameters.
func (c Config) EncodeKey() string {
	return fmt.Sprintf("encoder=%s;preset=%d;pix=%s;params=%s;vmaf_model=%s;upscale=%s",
		c.Encode.Encoder, c.Encode.Preset, c.Encode.PixFmt, c.Encode.GOPExtra,
		c.VMAF.ModelPath, c.VMAF.UpscaleFlags)
}
