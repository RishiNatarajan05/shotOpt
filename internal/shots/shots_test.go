package shots

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// valid builds a manifest that tiles 300 frames with three shots. Tests mutate
// a copy of it to produce exactly one defect each.
func valid() *Manifest {
	return &Manifest{
		Schema: Schema,
		Source: Source{
			Path: "src.mkv", SHA256: "abc", Width: 1920, Height: 800,
			FPSNum: 24, FPSDen: 1, Frames: 300, PixFmt: "yuv420p", CodecName: "ffv1",
		},
		Detector: Detector{Name: "scdet-adaptive"},
		Shots: []Shot{
			{Index: 0, StartFrame: 0, EndFrame: 100, Frames: 100, StartReason: ReasonStart, Confidence: ConfNA},
			{Index: 1, StartFrame: 100, EndFrame: 200, Frames: 100, StartReason: ReasonCut, Confidence: ConfHigh},
			{Index: 2, StartFrame: 200, EndFrame: 300, Frames: 100, StartReason: ReasonMaxSplit, Confidence: ConfNA},
		},
	}
}

func TestValidateAcceptsATilingManifest(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatalf("Validate rejected a valid manifest: %v", err)
	}
}

// Each case introduces one defect. The coverage guarantee is the whole point of
// this package, so every way of breaking it is tested explicitly.
func TestValidateRejectsBrokenCoverage(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Manifest)
		wantMsg string
	}{
		{"gap between shots", func(m *Manifest) {
			m.Shots[1].StartFrame = 110
			m.Shots[1].Frames = 90
		}, "gap"},
		{"overlap between shots", func(m *Manifest) {
			m.Shots[1].StartFrame = 90
			m.Shots[1].Frames = 110
		}, "overlap"},
		{"does not start at frame zero", func(m *Manifest) {
			m.Shots[0].StartFrame = 5
			m.Shots[0].Frames = 95
		}, "want 0"},
		{"does not reach the last frame", func(m *Manifest) {
			m.Shots[2].EndFrame = 290
			m.Shots[2].Frames = 90
		}, "source has 300 frames"},
		{"frame count disagrees with range", func(m *Manifest) {
			m.Shots[0].Frames = 999
		}, "reports 999 frames"},
		{"empty shot", func(m *Manifest) {
			m.Shots[1].EndFrame = 100
			m.Shots[1].Frames = 0
		}, "empty or inverted"},
		{"inverted shot", func(m *Manifest) {
			m.Shots[1].StartFrame = 200
			m.Shots[1].EndFrame = 100
			m.Shots[1].Frames = -100
		}, "empty or inverted"},
		{"out of order", func(m *Manifest) {
			m.Shots[0], m.Shots[1] = m.Shots[1], m.Shots[0]
		}, "not ordered"},
		{"index does not match position", func(m *Manifest) {
			m.Shots[1].Index = 7
		}, "has index 7"},
		{"no shots", func(m *Manifest) {
			m.Shots = nil
		}, "no shots"},
		{"wrong schema", func(m *Manifest) {
			m.Schema = "shotopt.shots/999"
		}, "schema"},
		{"zero source frames", func(m *Manifest) {
			m.Source.Frames = 0
		}, "source.frames"},
		{"zero dimensions", func(m *Manifest) {
			m.Source.Width = 0
		}, "positive dimensions"},
		{"unusable frame rate", func(m *Manifest) {
			m.Source.FPSDen = 0
		}, "frame rate"},
		{"unknown start reason", func(m *Manifest) {
			m.Shots[1].StartReason = "vibes"
		}, "unknown start_reason"},
		{"unknown confidence", func(m *Manifest) {
			m.Shots[1].Confidence = "probably"
		}, "unknown confidence"},
		{"first shot not marked as start", func(m *Manifest) {
			m.Shots[0].StartReason = ReasonCut
		}, "want \"start\""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := valid()
			c.mutate(m)
			err := m.Validate()
			if err == nil {
				t.Fatalf("Validate accepted a manifest with: %s", c.name)
			}
			if !strings.Contains(err.Error(), c.wantMsg) {
				t.Errorf("error %q does not mention %q", err, c.wantMsg)
			}
		})
	}
}

// A manifest whose shots are individually consistent and contiguous but whose
// total does not match the source would slip past the pairwise checks, so the
// sum is verified separately.
func TestValidateCatchesCoverageSumMismatch(t *testing.T) {
	m := valid()
	m.Source.Frames = 400
	if err := m.Validate(); err == nil {
		t.Fatal("Validate accepted shots covering 300 frames of a 400 frame source")
	}
}

func TestLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shots.json")
	b, err := json.Marshal(valid())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(m.Shots) != 3 || m.Source.Frames != 300 {
		t.Errorf("round trip lost data: %+v", m.Source)
	}
}

func TestLoadRejectsInvalidManifest(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shots.json")
	m := valid()
	m.Shots[1].StartFrame = 150 // gap
	m.Shots[1].Frames = 50
	b, _ := json.Marshal(m)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("Load accepted a manifest with a gap")
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shots.json")
	// A field this package does not know about means the manifest came from a
	// different detector version; silently ignoring it would let a semantic
	// change pass unnoticed.
	if err := os.WriteFile(p, []byte(`{"schema":"shotopt.shots/1","surprise":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("Load accepted a manifest with an unknown field")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatal("expected an error for a missing manifest")
	}
}

func TestHelpers(t *testing.T) {
	m := valid()
	m.Shots[1].Confidence = ConfLow

	if got := m.TotalFrames(); got != 300 {
		t.Errorf("TotalFrames = %d, want 300", got)
	}
	lo, mid, hi := m.LengthStats()
	if lo != 100 || mid != 100 || hi != 100 {
		t.Errorf("LengthStats = %d/%d/%d, want 100/100/100", lo, mid, hi)
	}
	reasons := m.CountByReason()
	if reasons[ReasonCut] != 1 || reasons[ReasonStart] != 1 || reasons[ReasonMaxSplit] != 1 {
		t.Errorf("CountByReason = %v", reasons)
	}
	if low := m.LowConfidence(); len(low) != 1 || low[0].Index != 1 {
		t.Errorf("LowConfidence = %+v, want shot 1", low)
	}
	if got := m.EncodeJobCount(24); got != 72 {
		t.Errorf("EncodeJobCount(24) = %d, want 72 (3 shots x 24 grid points)", got)
	}
}

func TestShotDuration(t *testing.T) {
	m := valid()
	if got := m.Shots[0].DurationSec(m.Source); got < 4.16 || got > 4.17 {
		t.Errorf("DurationSec = %v, want ~4.1667 (100 frames at 24 fps)", got)
	}
	// A manifest with an unusable rate must not divide by zero.
	if got := (Shot{Frames: 10}).DurationSec(Source{FPSNum: 24, FPSDen: 0}); got != 0 {
		t.Errorf("DurationSec with zero denominator = %v, want 0", got)
	}
}

// The real manifest produced by the detector must load and validate. Skipped
// when it has not been generated, so the test suite stays runnable on a clone.
func TestRealManifestIfPresent(t *testing.T) {
	const p = "../../work/artifacts/shots.json"
	if _, err := os.Stat(p); err != nil {
		t.Skip("no generated manifest; run 'make detect' first")
	}
	m, err := Load(p)
	if err != nil {
		t.Fatalf("the detector produced a manifest this package rejects: %v", err)
	}
	if m.TotalFrames() != m.Source.Frames {
		t.Errorf("coverage %d != source frames %d", m.TotalFrames(), m.Source.Frames)
	}
	t.Logf("validated %d shots covering %d frames", len(m.Shots), m.TotalFrames())
}
