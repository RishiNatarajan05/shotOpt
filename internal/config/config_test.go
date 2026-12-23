package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("default config must be valid: %v", err)
	}
}

func TestLoadOverlaysDefaults(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	// Only preset is set; everything else must retain its default.
	if err := os.WriteFile(p, []byte(`{"encode":{"preset":4}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Encode.Preset != 4 {
		t.Errorf("preset = %d, want 4", cfg.Encode.Preset)
	}
	if cfg.Encode.Encoder != Default().Encode.Encoder {
		t.Errorf("encoder = %q, want default %q", cfg.Encode.Encoder, Default().Encode.Encoder)
	}
	if len(cfg.Grid.CRFs) != len(Default().Grid.CRFs) {
		t.Errorf("grid.crfs = %v, want default %v", cfg.Grid.CRFs, Default().Grid.CRFs)
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	if err := os.WriteFile(p, []byte(`{"encode":{"prest":4}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("a misspelled field must be an error, not a silent default")
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	cases := map[string]func(*Config){
		"preset too high":          func(c *Config) { c.Encode.Preset = 99 },
		"zero threads":             func(c *Config) { c.Encode.Threads = 0 },
		"empty heights":            func(c *Config) { c.Grid.Heights = nil },
		"empty crfs":               func(c *Config) { c.Grid.CRFs = nil },
		"odd height":               func(c *Config) { c.Grid.Heights = []int{1081} },
		"crf out of range":         func(c *Config) { c.Grid.CRFs = []int{64} },
		"max below min":            func(c *Config) { c.Shots.MaxFrames = c.Shots.MinFrames - 1 },
		"zero lease":               func(c *Config) { c.Workers.LeaseSeconds = 0 },
		"zero window":              func(c *Config) { c.Shots.Window = 0 },
		"ratio of one":             func(c *Config) { c.Shots.Ratio = 1.0 },
		"negative floor":           func(c *Config) { c.Shots.Floor = -1 },
		"zero median floor":        func(c *Config) { c.Shots.MedianFloor = 0 },
		"negative score threshold": func(c *Config) { c.Shots.ScoreThreshold = -1 },
		"zero suppress gap":        func(c *Config) { c.Shots.SuppressGap = 0 },
		"negative retries":         func(c *Config) { c.Workers.MaxRetries = -1 },
		"no encoder":               func(c *Config) { c.Encode.Encoder = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := Default()
			mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate accepted invalid config (%s)", name)
			}
		})
	}
}

func TestSortedGridIsDeterministic(t *testing.T) {
	cfg := Default()
	cfg.Grid.Heights = []int{540, 1080, 720}
	cfg.Grid.CRFs = []int{32, 20}
	got := cfg.SortedGrid()
	want := [][2]int{{1080, 20}, {1080, 32}, {720, 20}, {720, 32}, {540, 20}, {540, 32}}
	if len(got) != len(want) {
		t.Fatalf("got %d points, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("point %d = %v, want %v", i, got[i], want[i])
		}
	}
	if n := cfg.GridSize(); n != len(want) {
		t.Errorf("GridSize = %d, want %d", n, len(want))
	}
}

func TestEncodeKeyChangesWithSettings(t *testing.T) {
	a := Default()
	b := Default()
	b.Encode.Preset = 8
	if a.EncodeKey() == b.EncodeKey() {
		t.Error("EncodeKey must change when preset changes, or caches would be reused across presets")
	}
}

func TestStripLineComments(t *testing.T) {
	in := []byte(`{
  // a comment
  "a": 1, // trailing
  "url": "http://example.com/x" // not stripped inside the string
}`)
	out := string(stripLineComments(in))
	if strings.Contains(out, "a comment") || strings.Contains(out, "trailing") {
		t.Errorf("comments not stripped: %s", out)
	}
	if !strings.Contains(out, "http://example.com/x") {
		t.Errorf("stripped a // inside a string literal: %s", out)
	}
}

func TestLoadAcceptsCommentedConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	body := "{\n  // frozen for the whole study\n  \"encode\": {\"preset\": 6}\n}\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load commented config: %v", err)
	}
	if cfg.Encode.Preset != 6 {
		t.Errorf("preset = %d, want 6", cfg.Encode.Preset)
	}
}

func TestLoadEmptyPathReturnsDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\"): %v", err)
	}
	if cfg.Encode.Preset != Default().Encode.Preset {
		t.Error("Load(\"\") must return defaults unchanged")
	}
}
