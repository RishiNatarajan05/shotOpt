package grid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// IndexSchema versions the rolled-up grid.json that analysis reads.
const IndexSchema = "shotopt.grid/1"

// Store holds one JSON record per completed (shot, resolution, CRF) point,
// named by its score key. Presence of a valid record is the cache hit: the
// record carries the measurements, so a hit needs no re-probe of the artifact.
//
// One file per record rather than one combined file is deliberate. Phase 4 has
// eight workers committing concurrently, and separate files keyed by content
// make a commit an atomic rename with no read-modify-write and no lock.
type Store struct {
	Dir string
}

// NewStore creates the directory the records live in.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{Dir: dir}, nil
}

// Path is where the record for a score key lives.
func (s *Store) Path(scoreKey string) string {
	return filepath.Join(s.Dir, scoreKey+".json")
}

// Get returns the stored record for a score key. A record that is present but
// invalid is reported as an error rather than as a miss: silently re-running
// over a corrupt record would hide whatever corrupted it.
func (s *Store) Get(scoreKey string) (*Record, bool, error) {
	b, err := os.ReadFile(s.Path(scoreKey))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var rec Record
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return nil, false, fmt.Errorf("parse cached record %s: %w", s.Path(scoreKey), err)
	}
	if err := rec.Validate(); err != nil {
		return nil, false, fmt.Errorf("cached record %s is not a valid measurement: %w", s.Path(scoreKey), err)
	}
	if rec.ScoreKey != scoreKey {
		return nil, false, fmt.Errorf("cached record %s holds score key %s", s.Path(scoreKey), rec.ScoreKey)
	}
	return &rec, true, nil
}

// Put writes a record atomically: a killed process leaves either the old record
// or the new one, never a truncated file that parses as neither.
func (s *Store) Put(rec Record) error {
	if err := rec.Validate(); err != nil {
		return fmt.Errorf("refusing to store an invalid record: %w", err)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := s.Path(rec.ScoreKey)
	tmp := filepath.Join(s.Dir, ".tmp-"+rec.ScoreKey+".json")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// All returns every stored record, in a deterministic order (shot, then height
// descending, then CRF ascending) so reports and plots are stable run to run.
func (s *Store) All() ([]Record, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	var recs []Record
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".json" || name[0] == '.' {
			continue
		}
		rec, ok, err := s.Get(name[:len(name)-len(".json")])
		if err != nil {
			return nil, err
		}
		if ok {
			recs = append(recs, *rec)
		}
	}
	SortRecords(recs)
	return recs, nil
}

// SortRecords puts records in the canonical reporting order.
func SortRecords(recs []Record) {
	sort.Slice(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.ShotIndex != b.ShotIndex {
			return a.ShotIndex < b.ShotIndex
		}
		if a.Height != b.Height {
			return a.Height > b.Height
		}
		return a.CRF < b.CRF
	})
}

// Index is the rolled-up view of a completed search, written to grid.json for
// the optimizer and the plotting scripts to read.
type Index struct {
	Schema       string            `json:"schema"`
	Manifest     string            `json:"manifest"`
	SourcePath   string            `json:"source_path"`
	SourceSHA256 string            `json:"source_sha256"`
	SourceWidth  int               `json:"source_width"`
	SourceHeight int               `json:"source_height"`
	FPSNum       int               `json:"fps_num"`
	FPSDen       int               `json:"fps_den"`
	Shots        int               `json:"shots"`
	GridPoints   int               `json:"grid_points"`
	EncodeKey    string            `json:"encode_key"`
	ToolVersions map[string]string `json:"tool_versions"`
	Records      []Record          `json:"records"`
}

// WriteIndex writes the rollup atomically.
func WriteIndex(path string, idx Index) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(idx, "", "  ")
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

// LoadIndex reads a rollup back, rejecting an unknown schema.
func LoadIndex(path string) (*Index, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var idx Index
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if idx.Schema != IndexSchema {
		return nil, fmt.Errorf("%s has schema %q, want %q", path, idx.Schema, IndexSchema)
	}
	return &idx, nil
}
