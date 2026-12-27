package grid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// MezzMetaSchema versions the sidecar written next to each extracted clip.
const MezzMetaSchema = "shotopt.mezz/1"

// MezzMeta records what was verified about an extracted clip at the moment it
// was produced.
//
// It exists because the frame count cannot be read back cheaply. Matroska
// carries no nb_frames for an FFV1 stream, only a rounded duration, and D28 is
// explicit that a muxer-rounded duration is not a number this project derives
// facts from. The alternative, re-counting by decoding, costs a full pass over
// 2.3 GB of lossless video -- about 80 seconds, which was the entire wall time
// of a fully cached rerun that did no encoding or scoring at all.
//
// The sidecar is written only after Extract has verified the count by decoding,
// and the clip itself is renamed into place only after the same check, so the
// pair is produced by a path that has already established the fact. Reuse then
// confirms the sidecar matches what this plan expects and that the clip's size
// is unchanged, which catches a truncated or replaced file. Anything that does
// not line up falls back to counting frames the expensive way rather than
// assuming.
type MezzMeta struct {
	Schema     string `json:"schema"`
	Key        string `json:"key"`
	ShotIndex  int    `json:"shot_index"`
	StartFrame int    `json:"start_frame"`
	EndFrame   int    `json:"end_frame"`
	Frames     int    `json:"frames"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Bytes      int64  `json:"bytes"`
	Codec      string `json:"codec"`
}

// MetaPath is where an extracted clip's sidecar lives.
func (s Shot) MetaPath() string { return s.Path + ".json" }

// WriteMeta stores the sidecar atomically.
func WriteMeta(path string, m MezzMeta) error {
	b, err := json.MarshalIndent(m, "", "  ")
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

// ReadMeta loads a sidecar. A missing one is not an error: it means the clip
// predates the sidecar, or was produced some other way, and the caller should
// verify the clip itself instead.
func ReadMeta(path string) (*MezzMeta, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var m MezzMeta
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", path, err)
	}
	if m.Schema != MezzMetaSchema {
		return nil, false, fmt.Errorf("%s has schema %q, want %q", path, m.Schema, MezzMetaSchema)
	}
	return &m, true, nil
}

// Matches reports whether a sidecar describes the clip this plan expects, at
// the size the clip currently has on disk.
func (m MezzMeta) Matches(s Shot, width, height int, size int64) bool {
	return m.Key == s.Key &&
		m.ShotIndex == s.Shot.Index &&
		m.StartFrame == s.Shot.StartFrame &&
		m.EndFrame == s.Shot.EndFrame &&
		m.Frames == s.Shot.Frames &&
		m.Width == width && m.Height == height &&
		m.Bytes == size
}
