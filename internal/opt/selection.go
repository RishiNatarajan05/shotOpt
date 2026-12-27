package opt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// SelectionSchema versions the optimizer's output.
const SelectionSchema = "shotopt.selection/1"

// Selection is the optimizer's answer: which encode each shot uses, at the
// headline operating point, plus the curves the BD-rate report is built from.
//
// It is the handoff to packaging and to analysis, so it carries enough to be
// read on its own: the source identity, the multiplier, what was targeted and
// what was actually achieved.
type Selection struct {
	Schema string `json:"schema"`

	GridIndex    string `json:"grid_index"`
	SourcePath   string `json:"source_path"`
	SourceSHA256 string `json:"source_sha256"`
	SourceWidth  int    `json:"source_width"`
	SourceHeight int    `json:"source_height"`
	FPSNum       int    `json:"fps_num"`
	FPSDen       int    `json:"fps_den"`
	Frames       int    `json:"frames"`

	Target   TargetKind `json:"target_kind"`
	TargetAt float64    `json:"target"`
	Result   Result     `json:"result"`

	Curves    []Curve           `json:"curves"`
	Ladder    []string          `json:"ladder_rungs"`
	Sweep     []Result          `json:"sweep"`
	EncodeKey string            `json:"encode_key"`
	Tools     map[string]string `json:"tool_versions"`
}

// Validate rejects a selection that could not be a real answer. The shot
// coverage check is the important one: packaging concatenates these picks, so
// a missing or duplicated shot would produce a stream that is quietly the
// wrong length.
func (s *Selection) Validate() error {
	if s.Schema != SelectionSchema {
		return fmt.Errorf("selection schema %q, want %q", s.Schema, SelectionSchema)
	}
	picks := s.Result.Solution.Picks
	if len(picks) == 0 {
		return fmt.Errorf("selection has no picks")
	}
	var frames int
	for i, p := range picks {
		if p.ShotIndex != i {
			return fmt.Errorf("pick %d is for shot %d; picks must be one per shot in order", i, p.ShotIndex)
		}
		if p.Frames <= 0 {
			return fmt.Errorf("shot %d: %d frames", p.ShotIndex, p.Frames)
		}
		if p.EncodePath == "" {
			return fmt.Errorf("shot %d: pick has no encode path", p.ShotIndex)
		}
		if p.Width <= 0 || p.Height <= 0 {
			return fmt.Errorf("shot %d: pick is %dx%d", p.ShotIndex, p.Width, p.Height)
		}
		if p.Quality < 0 || p.Quality > 100 {
			return fmt.Errorf("shot %d: vmaf %g outside 0..100", p.ShotIndex, p.Quality)
		}
		frames += p.Frames
	}
	if s.Frames > 0 && frames != s.Frames {
		return fmt.Errorf("picks cover %d frames, the source has %d", frames, s.Frames)
	}
	if s.SourceSHA256 == "" {
		return fmt.Errorf("selection has no source hash")
	}
	return nil
}

// FPS returns the source frame rate.
func (s *Selection) FPS() float64 {
	if s.FPSDen == 0 {
		return 0
	}
	return float64(s.FPSNum) / float64(s.FPSDen)
}

// Write stores the selection atomically.
func Write(path string, s Selection) error {
	if err := s.Validate(); err != nil {
		return fmt.Errorf("refusing to write an invalid selection: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir, base := filepath.Split(path)
	tmp := filepath.Join(dir, ".tmp-"+base)
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Load reads a selection back, rejecting unknown fields and an unknown schema.
func Load(path string) (*Selection, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Selection
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &s, nil
}
