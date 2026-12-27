// Package grid runs the Phase 2 encode-and-score search: every shot at every
// (resolution, CRF) point, cached so a rerun does no work.
package grid

import (
	"fmt"
	"time"
)

// RecordSchema versions the stored result format. Bumping it invalidates no
// cache (keys are derived from inputs), but a reader can refuse an unknown one.
const RecordSchema = "shotopt.grid.record/1"

// Record is everything measured about one (shot, resolution, CRF) point.
//
// It stores facts, not conclusions: bytes and frames and seconds as observed,
// with the exact commands and tool versions that produced them. The optimizer
// in Phase 3 derives rate and quality from these; nothing here is pre-averaged
// or rounded, so a mistake in the analysis can be corrected without re-running
// the search.
type Record struct {
	Schema string `json:"schema"`

	// Identity of the work unit.
	ShotIndex  int     `json:"shot_index"`
	StartFrame int     `json:"start_frame"`
	EndFrame   int     `json:"end_frame"` // exclusive
	Frames     int     `json:"frames"`
	Fraction   float64 `json:"fraction"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	CRF        int     `json:"crf"`

	// Source geometry, so a record is interpretable on its own.
	SourcePath   string `json:"source_path"`
	SourceSHA256 string `json:"source_sha256"`
	SourceWidth  int    `json:"source_width"`
	SourceHeight int    `json:"source_height"`
	FPSNum       int    `json:"fps_num"`
	FPSDen       int    `json:"fps_den"`

	// Measured encode facts.
	Bytes         int64   `json:"bytes"`
	EncodedFrames int     `json:"encoded_frames"`
	DurationSec   float64 `json:"duration_sec"`
	BitrateKbps   float64 `json:"bitrate_kbps"`
	EncodeSeconds float64 `json:"encode_seconds"`
	EncodePath    string  `json:"encode_path"`

	// Measured quality facts, taken from libvmaf's own pooled metrics.
	VMAFMean     float64 `json:"vmaf_mean"`
	VMAFMin      float64 `json:"vmaf_min"`
	VMAFMax      float64 `json:"vmaf_max"`
	VMAFHarmonic float64 `json:"vmaf_harmonic_mean"`
	VMAFFrames   int     `json:"vmaf_frames"`
	ScoreSeconds float64 `json:"score_seconds"`
	VMAFLogPath  string  `json:"vmaf_log_path"`

	// Provenance. The canonical strings are the exact text the keys were hashed
	// from, kept so an unexpected cache miss can be diffed instead of guessed at.
	EncodeKey       string            `json:"encode_key"`
	ScoreKey        string            `json:"score_key"`
	EncodeCanonical string            `json:"encode_canonical"`
	ScoreCanonical  string            `json:"score_canonical"`
	ToolVersions    map[string]string `json:"tool_versions"`
	EncodeCommand   string            `json:"encode_command"`
	ScoreCommand    string            `json:"score_command"`
	CreatedAt       time.Time         `json:"created_at"`
}

// BitsPerFrame is the rate measure the optimizer uses. Frame count rather than
// wall duration is the denominator because shots differ in length and the
// optimizer weights quality by frame count; using both keeps rate and quality
// on the same footing.
func (r Record) BitsPerFrame() float64 {
	if r.Frames == 0 {
		return 0
	}
	return float64(r.Bytes) * 8 / float64(r.Frames)
}

// Validate rejects a record that cannot be a real measurement. A corrupt or
// half-written record that still parses as JSON would otherwise be served from
// the cache forever and quietly poison every number downstream.
func (r Record) Validate() error {
	if r.Schema != RecordSchema {
		return fmt.Errorf("record schema %q, want %q", r.Schema, RecordSchema)
	}
	if r.Frames <= 0 {
		return fmt.Errorf("shot %d: frames is %d", r.ShotIndex, r.Frames)
	}
	if r.EndFrame-r.StartFrame != r.Frames {
		return fmt.Errorf("shot %d: range [%d,%d) spans %d frames but frames is %d",
			r.ShotIndex, r.StartFrame, r.EndFrame, r.EndFrame-r.StartFrame, r.Frames)
	}
	if r.Width <= 0 || r.Height <= 0 {
		return fmt.Errorf("shot %d: output size %dx%d", r.ShotIndex, r.Width, r.Height)
	}
	if r.Width > r.SourceWidth || r.Height > r.SourceHeight {
		return fmt.Errorf("shot %d: output %dx%d exceeds source %dx%d; the score would measure the upscaler",
			r.ShotIndex, r.Width, r.Height, r.SourceWidth, r.SourceHeight)
	}
	if r.Bytes <= 0 {
		return fmt.Errorf("shot %d: %d bytes", r.ShotIndex, r.Bytes)
	}
	// Frame-count agreement is the alignment guarantee: VMAF compared exactly
	// the frames this shot contains, no more and no fewer.
	if r.EncodedFrames != r.Frames {
		return fmt.Errorf("shot %d: encode has %d frames, shot has %d", r.ShotIndex, r.EncodedFrames, r.Frames)
	}
	if r.VMAFFrames != r.Frames {
		return fmt.Errorf("shot %d: vmaf scored %d frames, shot has %d", r.ShotIndex, r.VMAFFrames, r.Frames)
	}
	if r.VMAFMean < 0 || r.VMAFMean > 100 {
		return fmt.Errorf("shot %d: vmaf mean %g outside 0..100", r.ShotIndex, r.VMAFMean)
	}
	if r.VMAFMin < 0 || r.VMAFMax > 100 || r.VMAFMin > r.VMAFMax {
		return fmt.Errorf("shot %d: vmaf range [%g,%g] is not a valid score range", r.ShotIndex, r.VMAFMin, r.VMAFMax)
	}
	if r.VMAFMean < r.VMAFMin || r.VMAFMean > r.VMAFMax {
		return fmt.Errorf("shot %d: vmaf mean %g outside its own [%g,%g] range", r.ShotIndex, r.VMAFMean, r.VMAFMin, r.VMAFMax)
	}
	if r.EncodeKey == "" || r.ScoreKey == "" {
		return fmt.Errorf("shot %d: record has no cache keys", r.ShotIndex)
	}
	if r.SourceSHA256 == "" {
		return fmt.Errorf("shot %d: record has no source hash", r.ShotIndex)
	}
	return nil
}
