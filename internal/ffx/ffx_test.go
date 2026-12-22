package ffx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRational(t *testing.T) {
	cases := []struct {
		in       string
		num, den int
		wantErr  bool
	}{
		{"24/1", 24, 1, false},
		{"24000/1001", 24000, 1001, false},
		{"30", 30, 1, false},
		{"0/0", 0, 0, true},
		{"abc", 0, 0, true},
	}
	for _, c := range cases {
		num, den, err := ParseRational(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseRational(%q) err = %v, wantErr %v", c.in, err, c.wantErr)
			continue
		}
		if err == nil && (num != c.num || den != c.den) {
			t.Errorf("ParseRational(%q) = %d/%d, want %d/%d", c.in, num, den, c.num, c.den)
		}
	}
}

func TestFPSKeepsFractionalRates(t *testing.T) {
	s := StreamInfo{FrameRateNum: 24000, FrameRateDen: 1001}
	if got := s.FPS(); got < 23.976 || got > 23.9761 {
		t.Errorf("FPS = %v, want ~23.976", got)
	}
	if got := (StreamInfo{}).FPS(); got != 0 {
		t.Errorf("FPS with zero denominator = %v, want 0", got)
	}
}

func TestEvenWidthForHeight(t *testing.T) {
	cases := []struct{ sw, sh, th, want int }{
		{1920, 800, 800, 1920},
		{1920, 800, 400, 960},
		{1920, 1080, 540, 960},
		{1920, 1080, 360, 640},
		{1919, 1080, 360, 640}, // odd source width still yields an even target
		{1920, 0, 360, 0},      // degenerate source height
	}
	for _, c := range cases {
		got := EvenWidthForHeight(c.sw, c.sh, c.th)
		if got != c.want {
			t.Errorf("EvenWidthForHeight(%d,%d,%d) = %d, want %d", c.sw, c.sh, c.th, got, c.want)
		}
		if got%2 != 0 {
			t.Errorf("EvenWidthForHeight(%d,%d,%d) = %d is odd; yuv420p requires even", c.sw, c.sh, c.th, got)
		}
	}
}

func TestParseVMAFLog(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "v.json")
	body := `{
      "frames": [
        {"frameNum": 0, "metrics": {"vmaf": 90.0}},
        {"frameNum": 1, "metrics": {"vmaf": 94.0}}
      ],
      "pooled_metrics": {
        "vmaf": {"min": 90.0, "max": 94.0, "mean": 92.0, "harmonic_mean": 91.9}
      }
    }`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ParseVMAFLog(p)
	if err != nil {
		t.Fatalf("ParseVMAFLog: %v", err)
	}
	if res.Mean != 92.0 || res.Min != 90.0 || res.Max != 94.0 || res.HarmonicMean != 91.9 {
		t.Errorf("pooled metrics parsed wrong: %+v", res)
	}
	if res.Frames != 2 {
		t.Errorf("Frames = %d, want 2", res.Frames)
	}
}

func TestParseVMAFLogRejectsEmpty(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "v.json")
	if err := os.WriteFile(p, []byte(`{"frames": [], "pooled_metrics": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// A log with no frames means nothing was compared. Returning a 0 score here
	// would look like a real measurement, so it must be an error instead.
	if _, err := ParseVMAFLog(p); err == nil {
		t.Error("expected an error for a log with no frames")
	}
}

func TestParseVMAFLogMissingFile(t *testing.T) {
	if _, err := ParseVMAFLog(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Error("expected an error for a missing log")
	}
}

func TestCommandStringIsPasteable(t *testing.T) {
	got := CommandString("ffmpeg", []string{"-vf", "select=gte(n\\,10),scale=-2:720", "out file.mkv"})
	if !strings.Contains(got, "'out file.mkv'") {
		t.Errorf("paths with spaces must be quoted: %s", got)
	}
	if !strings.Contains(got, "'select=gte(n") {
		t.Errorf("filtergraphs with shell metacharacters must be quoted: %s", got)
	}
}

func TestEscapeFilterValueProtectsPaths(t *testing.T) {
	got := escapeFilterValue("/opt/homebrew/share/libvmaf/model/vmaf_v0.6.1.json")
	if strings.Contains(got, ":") && !strings.Contains(got, `\:`) {
		t.Errorf("unescaped colon would terminate the filter option: %s", got)
	}
	if esc := escapeFilterValue("a:b,c"); esc != `a\:b\,c` {
		t.Errorf("escapeFilterValue(\"a:b,c\") = %q", esc)
	}
}

func TestTempSiblingKeepsExtensionAndDirectory(t *testing.T) {
	got := tempSibling("/a/b/shot_0007_h720_crf32.mkv")
	if filepath.Dir(got) != "/a/b" {
		// A temp file in another directory would make the rename non-atomic.
		t.Errorf("temp file left its destination directory: %s", got)
	}
	if filepath.Ext(got) != ".mkv" {
		// FFmpeg chooses its muxer from the filename extension.
		t.Errorf("temp file lost its extension: %s", got)
	}
	if !strings.HasPrefix(filepath.Base(got), ".") {
		t.Errorf("temp file should be hidden: %s", got)
	}
	if got == "/a/b/shot_0007_h720_crf32.mkv" {
		t.Error("temp path must differ from the destination")
	}
}
