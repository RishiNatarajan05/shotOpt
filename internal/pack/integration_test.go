//go:build ffmpeg

// Packaging tests that need a real FFmpeg with libsvtav1, behind a build tag
// for the same reason as internal/ffx's: CI runners carry no such build, and a
// skipped test that looks green is worse than one that is explicitly not run.
//
//	go test -tags ffmpeg ./internal/pack/
package pack

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/RishiNatarajan05/shotopt/internal/ffx"
	"github.com/RishiNatarajan05/shotopt/internal/opt"
)

func runner(t *testing.T) ffx.Runner {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	return ffx.Runner{FFmpeg: "ffmpeg", FFprobe: "ffprobe"}
}

// encodeShot produces one AV1 clip with the same keyframe discipline Phase 2
// uses: one keyframe at the start, closed GOP, no scene detection. Without
// that a segment would not be independently decodable and the whole packaging
// scheme would not be valid.
func encodeShot(t *testing.T, dir string, name string, w, h, frames int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	cmd := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size="+strconv.Itoa(w)+"x"+strconv.Itoa(h)+":rate=24:duration=10",
		"-frames:v", strconv.Itoa(frames),
		"-c:v", "libsvtav1", "-crf", "45", "-preset", "11", "-pix_fmt", "yuv420p",
		"-svtav1-params", "scd=0:keyint=-1:irefresh-type=2",
		"-r", "24/1", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("encode %s: %v\n%s", name, err, out)
	}
	return path
}

func selectionOf(t *testing.T, picks []opt.Candidate) *opt.Selection {
	t.Helper()
	var frames int
	for _, p := range picks {
		frames += p.Frames
	}
	return &opt.Selection{
		Schema: opt.SelectionSchema, SourceSHA256: "deadbeef",
		SourceWidth: 1920, SourceHeight: 800, FPSNum: 24, FPSDen: 1, Frames: frames,
		Target: opt.TargetVMAF, TargetAt: 90,
		Result: opt.Result{Feasible: true, Solution: opt.Solution{Picks: picks, TotalFrames: frames}},
	}
}

func decodedFrames(t *testing.T, r ffx.Runner, path string) int {
	t.Helper()
	info, err := r.Probe(context.Background(), path, true)
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	return info.NumFrames
}

// The regression this guards: ffmpeg rebases every output it writes to decode
// time zero, so without the retiming in fmp4.go a multi-segment playlist
// decodes to the length of its last segment instead of the whole stream.
func TestPackagedStreamDecodesToEveryFrame(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	a := encodeShot(t, dir, "a.mkv", 320, 180, 28)
	b := encodeShot(t, dir, "b.mkv", 320, 180, 48)

	sel := selectionOf(t, []opt.Candidate{
		{ShotIndex: 0, StartFrame: 0, EndFrame: 28, Frames: 28, Width: 320, Height: 180, CRF: 45, EncodePath: a, Quality: 90},
		{ShotIndex: 1, StartFrame: 28, EndFrame: 76, Frames: 48, Width: 320, Height: 180, CRF: 45, EncodePath: b, Quality: 90},
	})

	p := &Packager{FFX: r}
	out := filepath.Join(dir, "hls")
	rep, err := p.Package(context.Background(), sel, out)
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	if rep.TotalFrames != 76 {
		t.Errorf("report counts %d frames, want 76", rep.TotalFrames)
	}
	if got := decodedFrames(t, r, filepath.Join(out, rep.Master)); got != 76 {
		t.Errorf("the packaged stream decodes to %d frames, want 76; the segments are not on one timeline", got)
	}
}

// The case per-shot encoding exists for: consecutive shots at different
// resolutions, in one playlist, still decoding to every frame.
func TestPackagedStreamHandlesResolutionChanges(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	big := encodeShot(t, dir, "big.mkv", 320, 180, 24)
	small := encodeShot(t, dir, "small.mkv", 160, 90, 24)

	sel := selectionOf(t, []opt.Candidate{
		{ShotIndex: 0, StartFrame: 0, EndFrame: 24, Frames: 24, Width: 320, Height: 180, CRF: 45, EncodePath: big, Quality: 90},
		{ShotIndex: 1, StartFrame: 24, EndFrame: 48, Frames: 24, Width: 160, Height: 90, CRF: 45, EncodePath: small, Quality: 90},
		{ShotIndex: 2, StartFrame: 48, EndFrame: 72, Frames: 24, Width: 320, Height: 180, CRF: 45, EncodePath: big, Quality: 90},
	})

	p := &Packager{FFX: r}
	out := filepath.Join(dir, "hls")
	rep, err := p.Package(context.Background(), sel, out)
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	if rep.Discontinuities != 2 {
		t.Errorf("report counts %d resolution changes, want 2", rep.Discontinuities)
	}
	// Two distinct geometries means two initialisation segments, and the
	// third shot must reuse the first one's rather than write a third.
	if rep.InitSegments != 2 {
		t.Errorf("report counts %d init segments, want 2 (one per resolution)", rep.InitSegments)
	}
	if got := decodedFrames(t, r, filepath.Join(out, rep.Master)); got != 72 {
		t.Errorf("the mixed-resolution stream decodes to %d frames, want 72", got)
	}
	if rep.MaxWidth != 320 || rep.MaxHeight != 180 {
		t.Errorf("report advertises %dx%d, want the largest frame 320x180", rep.MaxWidth, rep.MaxHeight)
	}
}

// A packaged segment must contain the same bitstream that was measured. If
// packaging re-encoded, every VMAF number attached to the stream would be
// describing different pictures than the ones a viewer receives.
func TestPackagingDoesNotReEncode(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	src := encodeShot(t, dir, "a.mkv", 320, 180, 24)

	sel := selectionOf(t, []opt.Candidate{
		{ShotIndex: 0, StartFrame: 0, EndFrame: 24, Frames: 24, Width: 320, Height: 180, CRF: 45, EncodePath: src, Quality: 90},
	})
	out := filepath.Join(dir, "hls")
	p := &Packager{FFX: r}
	if _, err := p.Package(context.Background(), sel, out); err != nil {
		t.Fatalf("Package: %v", err)
	}

	// Compare the raw AV1 bitstreams, not the files: the containers differ by
	// design, so only the elementary streams can be compared.
	obu := func(in string) []byte {
		t.Helper()
		o := filepath.Join(dir, filepath.Base(in)+".obu")
		cmd := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-y", "-i", in, "-c:v", "copy", "-f", "obu", o)
		if outB, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("extract obu from %s: %v\n%s", in, err, outB)
		}
		b, err := os.ReadFile(o)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := obu(src)
	after := obu(filepath.Join(out, "stream.m3u8"))
	if len(before) != len(after) {
		t.Fatalf("the packaged bitstream is %d bytes, the measured encode was %d; packaging re-encoded",
			len(after), len(before))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("the packaged bitstream differs from the measured encode at byte %d", i)
		}
	}
}

// A selection whose picks do not cover every shot would produce a stream that
// is quietly the wrong length, so it must be refused before anything is written.
func TestPackageRefusesAnInvalidSelection(t *testing.T) {
	r := runner(t)
	dir := t.TempDir()
	sel := selectionOf(t, []opt.Candidate{
		{ShotIndex: 1, Frames: 24, Width: 320, Height: 180, EncodePath: "x.mkv", Quality: 90},
	})
	p := &Packager{FFX: r}
	if _, err := p.Package(context.Background(), sel, filepath.Join(dir, "hls")); err == nil {
		t.Error("Package accepted a selection whose first pick is not shot 0")
	}
}
