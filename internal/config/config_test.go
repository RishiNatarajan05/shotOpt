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
		"empty fractions":          func(c *Config) { c.Grid.Fractions = nil },
		"empty crfs":               func(c *Config) { c.Grid.CRFs = nil },
		"fraction above 1":         func(c *Config) { c.Grid.Fractions = []float64{1.5} },
		"fraction at zero":         func(c *Config) { c.Grid.Fractions = []float64{0} },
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

func TestResolveGridIsDeterministicAndNeverUpscales(t *testing.T) {
	cfg := Default()
	cfg.Grid.Fractions = []float64{0.5, 1.0, 2.0 / 3.0}
	cfg.Grid.CRFs = []int{30, 20}

	// 1920x800 is this project's test clip: scope aspect, below 1080 tall.
	pts, err := cfg.ResolveGrid(1920, 800)
	if err != nil {
		t.Fatalf("ResolveGrid: %v", err)
	}
	want := []GridPoint{
		{Fraction: 1.0, Width: 1920, Height: 800, CRF: 20},
		{Fraction: 1.0, Width: 1920, Height: 800, CRF: 30},
		{Fraction: 2.0 / 3.0, Width: 1276, Height: 532, CRF: 20},
		{Fraction: 2.0 / 3.0, Width: 1276, Height: 532, CRF: 30},
		{Fraction: 0.5, Width: 960, Height: 400, CRF: 20},
		{Fraction: 0.5, Width: 960, Height: 400, CRF: 30},
	}
	if len(pts) != len(want) {
		t.Fatalf("got %d points, want %d: %+v", len(pts), len(want), pts)
	}
	for i := range want {
		if pts[i] != want[i] {
			t.Errorf("point %d = %+v, want %+v", i, pts[i], want[i])
		}
	}
	for _, p := range pts {
		if p.Width%2 != 0 || p.Height%2 != 0 {
			t.Errorf("%+v has an odd dimension; yuv420p requires both even", p)
		}
		if p.Height > 800 || p.Width > 1920 {
			t.Errorf("%+v is above the source: scoring would measure the upscaler", p)
		}
	}
}

func TestResolveGridDropsDuplicateRungs(t *testing.T) {
	cfg := Default()
	// On a 10-pixel-tall source these three fractions all round to height 6 or
	// 10; the duplicates must collapse rather than be encoded twice.
	cfg.Grid.Fractions = []float64{1.0, 0.99, 0.66, 0.65}
	cfg.Grid.CRFs = []int{30}

	pts, err := cfg.ResolveGrid(20, 10)
	if err != nil {
		t.Fatalf("ResolveGrid: %v", err)
	}
	seen := map[int]bool{}
	for _, p := range pts {
		if seen[p.Height] {
			t.Fatalf("height %d appears twice in %+v", p.Height, pts)
		}
		seen[p.Height] = true
	}
}

func TestResolveGridRejectsUnusableSource(t *testing.T) {
	cfg := Default()
	if _, err := cfg.ResolveGrid(0, 0); err == nil {
		t.Error("ResolveGrid accepted a 0x0 source")
	}
	cfg.Grid.Fractions = []float64{0.01}
	if _, err := cfg.ResolveGrid(20, 10); err == nil {
		t.Error("ResolveGrid accepted a fraction that rounds to zero height")
	}
}

func TestGridSizeIsNominal(t *testing.T) {
	cfg := Default()
	if n, want := cfg.GridSize(), len(cfg.Grid.Fractions)*len(cfg.Grid.CRFs); n != want {
		t.Errorf("GridSize = %d, want %d", n, want)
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
