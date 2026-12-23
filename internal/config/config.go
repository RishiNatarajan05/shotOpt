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
	"os"
	"sort"
)

// Config is the whole run configuration.
type Config struct {
	Tools   Tools   `json:"tools"`
	Encode  Encode  `json:"encode"`
	VMAF    VMAF    `json:"vmaf"`
	Grid    Grid    `json:"grid"`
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
type Grid struct {
	Heights []int `json:"heights"` // output heights; width derives from source AR
	CRFs    []int `json:"crfs"`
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
			Heights: []int{1080, 720, 540, 360},
			CRFs:    []int{20, 26, 32, 38, 44, 50},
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
	if len(c.Grid.Heights) == 0 {
		return fmt.Errorf("grid.heights is empty")
	}
	if len(c.Grid.CRFs) == 0 {
		return fmt.Errorf("grid.crfs is empty")
	}
	for _, h := range c.Grid.Heights {
		if h <= 0 || h%2 != 0 {
			return fmt.Errorf("grid.heights: %d must be positive and even", h)
		}
	}
	for _, q := range c.Grid.CRFs {
		if q < 0 || q > 63 {
			return fmt.Errorf("grid.crfs: %d out of SVT-AV1 range 0..63", q)
		}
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

// GridSize is the number of (height, CRF) points per shot.
func (c Config) GridSize() int { return len(c.Grid.Heights) * len(c.Grid.CRFs) }

// EncodeKey summarizes the settings that are held constant across the study.
// It goes into cache keys alongside tool versions and the per-job parameters.
func (c Config) EncodeKey() string {
	return fmt.Sprintf("encoder=%s;preset=%d;pix=%s;params=%s;vmaf_model=%s;upscale=%s",
		c.Encode.Encoder, c.Encode.Preset, c.Encode.PixFmt, c.Encode.GOPExtra,
		c.VMAF.ModelPath, c.VMAF.UpscaleFlags)
}

// SortedGrid returns grid points in a deterministic order (height desc, CRF asc)
// so job identifiers and plots are stable between runs.
func (c Config) SortedGrid() [][2]int {
	hs := append([]int(nil), c.Grid.Heights...)
	qs := append([]int(nil), c.Grid.CRFs...)
	sort.Sort(sort.Reverse(sort.IntSlice(hs)))
	sort.Ints(qs)
	pts := make([][2]int, 0, len(hs)*len(qs))
	for _, h := range hs {
		for _, q := range qs {
			pts = append(pts, [2]int{h, q})
		}
	}
	return pts
}
