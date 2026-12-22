//go:build ffmpeg

// These tests shell out to a real FFmpeg with libsvtav1 and libvmaf, so they are
// behind a build tag: CI runners carry no such build, and a skipped test that
// looks green is worse than one that is explicitly not run.
//
//	go test -tags ffmpeg ./internal/ffx/
package ffx

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func runner(t *testing.T) Runner {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	return Runner{FFmpeg: "ffmpeg", FFprobe: "ffprobe"}
}

// synthClip writes a lossless synthetic clip to act as a source.
func synthClip(t *testing.T, dir string, w, h, frames int) string {
	t.Helper()
	path := filepath.Join(dir, "syn.mkv")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-y",
		"-f", "lavfi", "-i",
		"testsrc2=size="+strconv.Itoa(w)+"x"+strconv.Itoa(h)+":rate=24:duration="+strconv.Itoa(frames/24+1),
		"-frames:v", strconv.Itoa(frames),
		"-c:v", "ffv1", "-level", "3", "-g", "1", "-pix_fmt", "yuv420p", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build synthetic source: %v\n%s", err, out)
	}
	return path
}

func TestProbeCountsFramesExactly(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 48)

	info, err := r.Probe(context.Background(), src, true)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.NumFrames != 48 {
		t.Errorf("NumFrames = %d, want 48", info.NumFrames)
	}
	if info.Width != 320 || info.Height != 180 {
		t.Errorf("size = %dx%d, want 320x180", info.Width, info.Height)
	}
	if info.FrameRateNum != 24 || info.FrameRateDen != 1 {
		t.Errorf("rate = %d/%d, want 24/1", info.FrameRateNum, info.FrameRateDen)
	}
}

func TestEncodeProducesRequestedFrameRangeAndSize(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 640, 360, 72)

	res, err := r.Encode(context.Background(), EncodeSpec{
		Input: src, Output: filepath.Join(dir, "out.mkv"),
		StartFrame: 10, NumFrames: 24,
		Height: 180, CRF: 40, Preset: 10,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 2,
		SvtParms: "scd=0:keyint=-1:irefresh-type=2",
		FPSNum:   24, FPSDen: 1,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if res.Frames != 24 {
		t.Errorf("encoded %d frames, want the 24 that were requested", res.Frames)
	}
	if res.Height != 180 || res.Width != 320 {
		t.Errorf("encode size = %dx%d, want 320x180", res.Width, res.Height)
	}
	if res.Bytes <= 0 {
		t.Errorf("Bytes = %d, want a measured file size", res.Bytes)
	}
	if res.BitrateKbps <= 0 {
		t.Errorf("BitrateKbps = %v, want a value derived from real bytes and duration", res.BitrateKbps)
	}
	// The partial file must not survive a successful encode.
	if _, err := exec.Command("test", "-e", tempSibling(res.OutputPath)).Output(); err == nil {
		t.Error("temp file still present after a successful encode")
	}
}

func TestVMAFScoresUpscaledEncode(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 640, 360, 48)

	enc, err := r.Encode(context.Background(), EncodeSpec{
		Input: src, Output: filepath.Join(dir, "out.mkv"),
		StartFrame: 0, NumFrames: 48,
		Height: 180, CRF: 30, Preset: 10,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 2,
		FPSNum: 24, FPSDen: 1,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	res, err := r.VMAF(context.Background(), VMAFSpec{
		Distorted: enc.OutputPath, Reference: src,
		StartFrame: 0, NumFrames: 48,
		Width: 640, Height: 360, UpscaleFlags: "flags=bicubic",
		ModelPath: "/opt/homebrew/share/libvmaf/model/vmaf_v0.6.1.json",
		Threads:   2, LogPath: filepath.Join(dir, "v.json"),
	})
	if err != nil {
		t.Fatalf("VMAF: %v", err)
	}
	if res.Frames != 48 {
		t.Errorf("scored %d frames, want 48", res.Frames)
	}
	if res.Mean <= 0 || res.Mean > 100 {
		t.Errorf("mean VMAF = %v, outside 0..100", res.Mean)
	}
	if res.Min > res.Mean || res.Mean > res.Max {
		t.Errorf("pooled metrics inconsistent: min %v mean %v max %v", res.Min, res.Mean, res.Max)
	}
}

func TestVMAFRefusesMismatchedFrameCount(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 48)

	enc, err := r.Encode(context.Background(), EncodeSpec{
		Input: src, Output: filepath.Join(dir, "out.mkv"),
		StartFrame: 0, NumFrames: 24,
		Height: 180, CRF: 40, Preset: 10,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 2,
		FPSNum: 24, FPSDen: 1,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// Claim 48 frames for a 24-frame encode. Scoring this would silently compare
	// misaligned frames, so it must fail instead.
	_, err = r.VMAF(context.Background(), VMAFSpec{
		Distorted: enc.OutputPath, Reference: src,
		StartFrame: 0, NumFrames: 48,
		Width: 320, Height: 180, UpscaleFlags: "flags=bicubic",
		ModelPath: "/opt/homebrew/share/libvmaf/model/vmaf_v0.6.1.json",
		Threads:   2, LogPath: filepath.Join(dir, "v.json"),
	})
	if err == nil {
		t.Fatal("VMAF scored a frame-count mismatch instead of refusing")
	}
}
