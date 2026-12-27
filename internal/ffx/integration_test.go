//go:build ffmpeg

// These tests shell out to a real FFmpeg with libsvtav1 and libvmaf, so they are
// behind a build tag: CI runners carry no such build, and a skipped test that
// looks green is worse than one that is explicitly not run.
//
//	go test -tags ffmpeg ./internal/ffx/
package ffx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// vmafModel returns the pinned fixed-point model, skipping if this machine does
// not have it: the model path is a config value and varies by install.
func vmafModel(t *testing.T) string {
	t.Helper()
	const path = "/opt/homebrew/share/libvmaf/model/vmaf_v0.6.1.json"
	if _, err := os.Stat(path); err != nil {
		t.Skipf("vmaf model not found at %s", path)
	}
	return path
}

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

// framesMD5 returns the per-frame picture checksums of a decoded frame range,
// one per line. Comparing these proves two files decode to identical pictures,
// which file hashes cannot show: Matroska embeds a random segment UID, so two
// bit-identical video streams land in containers with different hashes.
//
// Only the checksum column is kept. framemd5 also prints each frame's dts, pts
// and duration, and an extracted clip carries its own timebase, so the
// timestamps differ even when every picture is identical. Pictures are what
// VMAF compares frame by frame, so pictures are what this checks.
func framesMD5(t *testing.T, path string, startFrame, numFrames int) string {
	t.Helper()
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-i", path}
	if numFrames > 0 || startFrame > 0 {
		args = append(args, "-vf",
			"select=gte(n\\,"+strconv.Itoa(startFrame)+")*lt(n\\,"+strconv.Itoa(startFrame+numFrames)+"),setpts=N/FRAME_RATE/TB")
	}
	args = append(args, "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", args...).Output()
	if err != nil {
		t.Fatalf("framemd5 %s: %v", path, err)
	}
	var body []string
	for _, line := range strings.Split(string(out), "\n") {
		// Header comments carry file-specific metadata, not picture data.
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		body = append(body, strings.TrimSpace(fields[len(fields)-1]))
	}
	if len(body) == 0 {
		t.Fatalf("framemd5 %s produced no frames", path)
	}
	return strings.Join(body, "\n")
}

// Extract must be lossless, because the extracted clip is used as VMAF's
// reference in place of the original source. If it were not bit-exact, every
// score in the search would be measured against the wrong pictures.
func TestExtractIsLosslessAndFrameExact(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 72)

	out := filepath.Join(dir, "shot.mkv")
	res, err := r.Extract(context.Background(), ExtractSpec{
		Input: src, Output: out, StartFrame: 24, NumFrames: 30,
		Codec: "ffv1", PixFmt: "yuv420p", FPSNum: 24, FPSDen: 1,
	})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.Frames != 30 {
		t.Fatalf("extracted %d frames, want 30", res.Frames)
	}
	if got, want := framesMD5(t, out, 0, 0), framesMD5(t, src, 24, 30); got != want {
		t.Error("the extracted clip does not decode to the same pictures as that range of the source; it is not a usable VMAF reference")
	}
}

func TestExtractRejectsAnEmptyRange(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 24)
	_, err := r.Extract(context.Background(), ExtractSpec{
		Input: src, Output: filepath.Join(dir, "x.mkv"), NumFrames: 0,
	})
	if err == nil {
		t.Error("Extract accepted a zero-length range")
	}
}

// internal/cache deliberately leaves the VMAF thread count out of the score
// key, on the grounds that libvmaf pools per-frame scores identically however
// many threads it splits them across. That is a claim about the library, so it
// is checked against the library rather than assumed. If it ever stops holding,
// this fails and the thread count has to go into the key.
func TestVMAFScoreIsIndependentOfThreadCount(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 48)
	model := vmafModel(t)

	enc := filepath.Join(dir, "enc.mkv")
	if _, err := r.Encode(context.Background(), EncodeSpec{
		Input: src, Output: enc, NumFrames: 48,
		Width: 160, Height: 90, CRF: 40, Preset: 10,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 2,
		FPSNum: 24, FPSDen: 1,
	}); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	score := func(threads int) float64 {
		t.Helper()
		res, err := r.VMAF(context.Background(), VMAFSpec{
			Distorted: enc, Reference: src, StartFrame: 0, NumFrames: 48,
			Width: 320, Height: 180, UpscaleFlags: "flags=bicubic",
			ModelPath: model, Threads: threads,
			LogPath: filepath.Join(dir, "vmaf"+strconv.Itoa(threads)+".json"),
		})
		if err != nil {
			t.Fatalf("VMAF with %d threads: %v", threads, err)
		}
		return res.Mean
	}

	one, four := score(1), score(4)
	if one != four {
		t.Errorf("VMAF mean is %v at n_threads=1 but %v at n_threads=4; the thread count affects the score and must be part of the score cache key", one, four)
	}
}

// Encode must produce exactly the geometry it was asked for, so that a record's
// stored resolution is the resolution VMAF actually compared.
func TestEncodeHonoursAnExplicitWidth(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := synthClip(t, dir, 320, 180, 24)

	out := filepath.Join(dir, "e.mkv")
	res, err := r.Encode(context.Background(), EncodeSpec{
		Input: src, Output: out, NumFrames: 24,
		Width: 158, Height: 90, CRF: 40, Preset: 10,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 2, FPSNum: 24, FPSDen: 1,
	})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// 158x90 is deliberately not the aspect-preserving width (160), so this
	// fails if the width argument is ignored in favour of ffmpeg's own -2.
	if res.Width != 158 || res.Height != 90 {
		t.Errorf("encode is %dx%d, asked for 158x90", res.Width, res.Height)
	}
}
