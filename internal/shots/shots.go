// Package shots loads and validates the shot manifest produced by
// python/detect_shots.py.
//
// The manifest is written by another program, so this package does not trust
// it. Phase 2 encodes each shot independently and Phase 3 concatenates the
// chosen encodes, which means a gap in the manifest drops frames from the final
// stream and an overlap duplicates them. The detector asserts the tiling
// invariant when it writes the file; Validate checks it again on load, because
// the file may have been edited, truncated, or produced by a different version
// of the detector.
package shots

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// Schema is the manifest version this package understands.
const Schema = "shotopt.shots/1"

// Start reasons recorded by the detector.
const (
	ReasonStart    = "start"     // frame 0
	ReasonCut      = "cut"       // a detected scene change
	ReasonMaxSplit = "max_split" // inserted to honour max_frames
)

// Confidence levels recorded by the detector.
const (
	ConfHigh = "high" // both detection signals agreed
	ConfLow  = "low"  // only one signal fired
	ConfNA   = "n/a"  // not a detected cut
)

// Manifest is a full shot manifest.
type Manifest struct {
	Schema   string         `json:"schema"`
	Source   Source         `json:"source"`
	Detector Detector       `json:"detector"`
	Stats    map[string]any `json:"stats"`
	Shots    []Shot         `json:"shots"`
}

// Source identifies the video the shots were detected in. The content hash and
// a frame range together are what make a Phase 2 cache entry addressable.
type Source struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	FPSNum    int    `json:"fps_num"`
	FPSDen    int    `json:"fps_den"`
	Frames    int    `json:"frames"`
	PixFmt    string `json:"pix_fmt"`
	CodecName string `json:"codec_name"`
}

// FPS returns the frame rate as a float. The rational form is authoritative;
// this is for display and duration estimates only.
func (s Source) FPS() float64 {
	if s.FPSDen == 0 {
		return 0
	}
	return float64(s.FPSNum) / float64(s.FPSDen)
}

// Detector records how the manifest was produced, so a manifest made with
// different settings is never mistaken for a comparable one.
type Detector struct {
	Name         string         `json:"name"`
	Params       map[string]any `json:"params"`
	ToolVersions map[string]any `json:"tool_versions"`
	WallSeconds  float64        `json:"wall_seconds"`
}

// Shot is one contiguous frame range. EndFrame is exclusive.
type Shot struct {
	Index       int     `json:"index"`
	StartFrame  int     `json:"start_frame"`
	EndFrame    int     `json:"end_frame"`
	Frames      int     `json:"frames"`
	StartReason string  `json:"start_reason"`
	Confidence  string  `json:"confidence"`
	MAFD        float64 `json:"mafd"`
	ScdetScore  float64 `json:"scdet_score"`
}

// DurationSec is the shot's length in seconds at the source frame rate.
func (s Shot) DurationSec(src Source) float64 {
	if fps := src.FPS(); fps > 0 {
		return float64(s.Frames) / fps
	}
	return 0
}

// Load reads and validates a manifest.
func Load(path string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

// Validate checks the manifest is internally consistent and that its shots tile
// the source exactly: ordered, contiguous, starting at frame 0, ending at the
// source frame count, with no gap and no overlap.
func (m *Manifest) Validate() error {
	if m.Schema != Schema {
		return fmt.Errorf("schema is %q, want %q", m.Schema, Schema)
	}
	if m.Source.Frames <= 0 {
		return fmt.Errorf("source.frames is %d, want a positive frame count", m.Source.Frames)
	}
	if m.Source.Width <= 0 || m.Source.Height <= 0 {
		return fmt.Errorf("source is %dx%d, want positive dimensions",
			m.Source.Width, m.Source.Height)
	}
	if m.Source.FPSDen == 0 || m.Source.FPSNum <= 0 {
		return fmt.Errorf("source frame rate %d/%d is not usable",
			m.Source.FPSNum, m.Source.FPSDen)
	}
	if len(m.Shots) == 0 {
		return fmt.Errorf("manifest contains no shots")
	}

	// Shots must already be in order; sorting them here would hide a detector
	// bug that every later phase would then inherit.
	if !sort.SliceIsSorted(m.Shots, func(i, j int) bool {
		return m.Shots[i].StartFrame < m.Shots[j].StartFrame
	}) {
		return fmt.Errorf("shots are not ordered by start_frame")
	}

	for i, s := range m.Shots {
		if s.Index != i {
			return fmt.Errorf("shot at position %d has index %d", i, s.Index)
		}
		if s.EndFrame <= s.StartFrame {
			return fmt.Errorf("shot %d is empty or inverted: [%d, %d)",
				i, s.StartFrame, s.EndFrame)
		}
		if s.Frames != s.EndFrame-s.StartFrame {
			return fmt.Errorf("shot %d reports %d frames but spans [%d, %d)",
				i, s.Frames, s.StartFrame, s.EndFrame)
		}
		switch s.StartReason {
		case ReasonStart, ReasonCut, ReasonMaxSplit:
		default:
			return fmt.Errorf("shot %d has unknown start_reason %q", i, s.StartReason)
		}
		switch s.Confidence {
		case ConfHigh, ConfLow, ConfNA:
		default:
			return fmt.Errorf("shot %d has unknown confidence %q", i, s.Confidence)
		}
	}

	if first := m.Shots[0]; first.StartFrame != 0 {
		return fmt.Errorf("first shot starts at frame %d, want 0", first.StartFrame)
	}
	if m.Shots[0].StartReason != ReasonStart {
		return fmt.Errorf("first shot has start_reason %q, want %q",
			m.Shots[0].StartReason, ReasonStart)
	}
	if last := m.Shots[len(m.Shots)-1]; last.EndFrame != m.Source.Frames {
		return fmt.Errorf("last shot ends at frame %d but the source has %d frames",
			last.EndFrame, m.Source.Frames)
	}

	for i := 1; i < len(m.Shots); i++ {
		prev, cur := m.Shots[i-1], m.Shots[i]
		if cur.StartFrame != prev.EndFrame {
			kind := "overlap"
			if cur.StartFrame > prev.EndFrame {
				kind = "gap"
			}
			return fmt.Errorf("%s between shot %d (ends %d) and shot %d (starts %d)",
				kind, prev.Index, prev.EndFrame, cur.Index, cur.StartFrame)
		}
	}

	var covered int
	for _, s := range m.Shots {
		covered += s.Frames
	}
	if covered != m.Source.Frames {
		return fmt.Errorf("shots cover %d frames but the source has %d",
			covered, m.Source.Frames)
	}
	return nil
}

// TotalFrames is the number of frames the manifest covers.
func (m *Manifest) TotalFrames() int {
	var n int
	for _, s := range m.Shots {
		n += s.Frames
	}
	return n
}

// LengthStats summarizes shot lengths in frames.
func (m *Manifest) LengthStats() (minFrames, medianFrames, maxFrames int) {
	if len(m.Shots) == 0 {
		return 0, 0, 0
	}
	lens := make([]int, 0, len(m.Shots))
	for _, s := range m.Shots {
		lens = append(lens, s.Frames)
	}
	sort.Ints(lens)
	return lens[0], lens[len(lens)/2], lens[len(lens)-1]
}

// CountByReason tallies shots by what caused their start boundary.
func (m *Manifest) CountByReason() map[string]int {
	out := map[string]int{}
	for _, s := range m.Shots {
		out[s.StartReason]++
	}
	return out
}

// LowConfidence returns the shots whose start boundary only one detection
// signal agreed with. These are the cuts worth checking by eye first.
func (m *Manifest) LowConfidence() []Shot {
	var out []Shot
	for _, s := range m.Shots {
		if s.Confidence == ConfLow {
			out = append(out, s)
		}
	}
	return out
}

// EncodeJobCount is how many encode jobs this manifest implies for a grid of
// the given size: one per shot per grid point.
func (m *Manifest) EncodeJobCount(gridPoints int) int { return len(m.Shots) * gridPoints }
