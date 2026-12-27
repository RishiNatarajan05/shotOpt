// Package ffx wraps the FFmpeg command lines this project depends on.
//
// Everything that produces a number lives behind one of these functions, so the
// exact command used for a measurement can be printed, logged and rerun by hand.
// No function here estimates anything: encode size comes from the file on disk,
// VMAF comes from libvmaf's own JSON output, and timings come from a clock
// around the process.
package ffx

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Runner executes FFmpeg tools.
type Runner struct {
	FFmpeg  string
	FFprobe string
	// Verbose echoes every command line to stderr before running it.
	Verbose bool
}

// StreamInfo is the subset of ffprobe output this project relies on.
type StreamInfo struct {
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	NumFrames    int     `json:"num_frames"`
	FrameRateNum int     `json:"frame_rate_num"`
	FrameRateDen int     `json:"frame_rate_den"`
	DurationSec  float64 `json:"duration_sec"`
	CodecName    string  `json:"codec_name"`
	PixFmt       string  `json:"pix_fmt"`
}

// FPS returns the frame rate as a float. Rate is stored as a rational because
// 24000/1001 content must not be rounded before frame arithmetic.
func (s StreamInfo) FPS() float64 {
	if s.FrameRateDen == 0 {
		return 0
	}
	return float64(s.FrameRateNum) / float64(s.FrameRateDen)
}

type probeOutput struct {
	Streams []struct {
		Width      int    `json:"width"`
		Height     int    `json:"height"`
		CodecName  string `json:"codec_name"`
		PixFmt     string `json:"pix_fmt"`
		RFrameRate string `json:"r_frame_rate"`
		NbFrames   string `json:"nb_frames"`
		Duration   string `json:"duration"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// Probe reads stream properties. countFrames forces an exact frame count by
// decoding the file; container metadata is often absent or wrong, and Phase 1's
// "every frame covered exactly once" check cannot be built on a guess.
func (r Runner) Probe(ctx context.Context, path string, countFrames bool) (StreamInfo, error) {
	args := []string{
		"-hide_banner", "-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,codec_name,pix_fmt,r_frame_rate,nb_frames,duration",
		"-show_entries", "format=duration",
		"-of", "json",
	}
	if countFrames {
		args = append(args, "-count_frames", "-show_entries", "stream=nb_read_frames")
	}
	args = append(args, path)

	out, err := r.run(ctx, r.FFprobe, args)
	if err != nil {
		return StreamInfo{}, err
	}

	var po probeOutput
	if err := json.Unmarshal(out, &po); err != nil {
		return StreamInfo{}, fmt.Errorf("parse ffprobe json: %w", err)
	}
	if len(po.Streams) == 0 {
		return StreamInfo{}, fmt.Errorf("%s: no video stream", path)
	}
	s := po.Streams[0]

	info := StreamInfo{
		Width:     s.Width,
		Height:    s.Height,
		CodecName: s.CodecName,
		PixFmt:    s.PixFmt,
	}
	num, den, err := ParseRational(s.RFrameRate)
	if err != nil {
		return StreamInfo{}, fmt.Errorf("%s: frame rate %q: %w", path, s.RFrameRate, err)
	}
	info.FrameRateNum, info.FrameRateDen = num, den

	if d := firstNonEmpty(s.Duration, po.Format.Duration); d != "" {
		info.DurationSec, _ = strconv.ParseFloat(d, 64)
	}
	if countFrames {
		// -count_frames writes nb_read_frames; re-parse with a struct that has it.
		var counted struct {
			Streams []struct {
				NbReadFrames string `json:"nb_read_frames"`
			} `json:"streams"`
		}
		if err := json.Unmarshal(out, &counted); err == nil && len(counted.Streams) > 0 {
			info.NumFrames, _ = strconv.Atoi(counted.Streams[0].NbReadFrames)
		}
	}
	if info.NumFrames == 0 {
		info.NumFrames, _ = strconv.Atoi(s.NbFrames)
	}
	return info, nil
}

// ParseRational parses ffprobe's "num/den" rate strings.
func ParseRational(s string) (num, den int, err error) {
	parts := strings.SplitN(strings.TrimSpace(s), "/", 2)
	num, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, err
	}
	den = 1
	if len(parts) == 2 {
		den, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, 0, err
		}
	}
	if den == 0 {
		return 0, 0, fmt.Errorf("zero denominator")
	}
	return num, den, nil
}

// EncodeSpec describes one encode job.
type EncodeSpec struct {
	Input  string
	Output string

	// Frame range [StartFrame, StartFrame+NumFrames) of the input, in source
	// frames. NumFrames == 0 means "to end of input".
	StartFrame int
	NumFrames  int

	// Height is the target height. Width, when set, is used verbatim; leaving
	// it zero lets the scaler derive it from the source aspect ratio. Callers
	// that need a reproducible output size should set both, so the resolution
	// is decided by this repository and not by ffmpeg's rounding rules.
	Width    int
	Height   int
	CRF      int
	Preset   int
	Encoder  string
	PixFmt   string
	Threads  int
	SvtParms string
	FPSNum   int
	FPSDen   int
}

// EncodeResult reports measured facts about a completed encode.
type EncodeResult struct {
	OutputPath  string  `json:"output_path"`
	Bytes       int64   `json:"bytes"`
	Frames      int     `json:"frames"`
	WallSeconds float64 `json:"wall_seconds"`
	BitrateKbps float64 `json:"bitrate_kbps"`
	DurationSec float64 `json:"duration_sec"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	CommandLine string  `json:"command_line"`
}

// Encode runs one encode and measures it. The output is written to a temp file
// in the destination directory and renamed into place only on success, so a
// killed process can never leave a partial artifact that looks complete. This is
// the same atomic-rename discipline the distributed workers use in Phase 4.
func (r Runner) Encode(ctx context.Context, spec EncodeSpec) (EncodeResult, error) {
	if err := os.MkdirAll(filepath.Dir(spec.Output), 0o755); err != nil {
		return EncodeResult{}, err
	}
	// The temp file keeps the real extension: FFmpeg picks its muxer from the
	// output filename, and a ".tmp" suffix makes it fail to choose one. The
	// leading dot keeps the partial file out of ordinary directory listings,
	// and staying in the destination directory keeps the rename atomic.
	tmp := tempSibling(spec.Output)

	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-y"}
	// Trim by frame number, not timestamp: select/-vf keeps the cut frame
	// accurate regardless of where keyframes happen to land in the source.
	args = append(args, "-i", spec.Input)

	vf := []string{}
	if spec.NumFrames > 0 || spec.StartFrame > 0 {
		end := "n"
		if spec.NumFrames > 0 {
			end = fmt.Sprintf("lt(n\\,%d)", spec.StartFrame+spec.NumFrames)
		} else {
			end = "1"
		}
		vf = append(vf, fmt.Sprintf("select=gte(n\\,%d)*%s", spec.StartFrame, end))
		vf = append(vf, "setpts=N/FRAME_RATE/TB")
	}
	if spec.Height > 0 {
		w := "-2" // -2 keeps the source aspect and forces an even width for yuv420p
		if spec.Width > 0 {
			w = strconv.Itoa(spec.Width)
		}
		vf = append(vf, fmt.Sprintf("scale=%s:%d:flags=lanczos", w, spec.Height))
	}
	if len(vf) > 0 {
		args = append(args, "-vf", strings.Join(vf, ","))
	}

	args = append(args,
		"-an", "-sn", "-dn",
		"-c:v", spec.Encoder,
		"-crf", strconv.Itoa(spec.CRF),
		"-preset", strconv.Itoa(spec.Preset),
		"-pix_fmt", spec.PixFmt,
	)
	if spec.Threads > 0 {
		args = append(args, "-threads", strconv.Itoa(spec.Threads))
	}
	if spec.SvtParms != "" {
		args = append(args, "-svtav1-params", spec.SvtParms)
	}
	if spec.FPSNum > 0 && spec.FPSDen > 0 {
		args = append(args, "-r", fmt.Sprintf("%d/%d", spec.FPSNum, spec.FPSDen))
	}
	args = append(args, tmp)

	start := time.Now()
	if _, err := r.run(ctx, r.FFmpeg, args); err != nil {
		os.Remove(tmp)
		return EncodeResult{}, err
	}
	wall := time.Since(start).Seconds()

	st, err := os.Stat(tmp)
	if err != nil {
		return EncodeResult{}, err
	}
	info, err := r.Probe(ctx, tmp, true)
	if err != nil {
		return EncodeResult{}, err
	}
	// A size that does not match what was asked for means the scaler or the
	// encoder silently changed the geometry; every downstream VMAF comparison
	// would then be against a differently-shaped picture.
	if spec.Width > 0 && (info.Width != spec.Width || info.Height != spec.Height) {
		os.Remove(tmp)
		return EncodeResult{}, fmt.Errorf("encode produced %dx%d, asked for %dx%d",
			info.Width, info.Height, spec.Width, spec.Height)
	}
	if spec.NumFrames > 0 && info.NumFrames != spec.NumFrames {
		os.Remove(tmp)
		return EncodeResult{}, fmt.Errorf("encode produced %d frames, asked for %d",
			info.NumFrames, spec.NumFrames)
	}
	if err := os.Rename(tmp, spec.Output); err != nil {
		return EncodeResult{}, err
	}

	res := EncodeResult{
		OutputPath:  spec.Output,
		Bytes:       st.Size(),
		Frames:      info.NumFrames,
		WallSeconds: wall,
		Width:       info.Width,
		Height:      info.Height,
		CommandLine: CommandString(r.FFmpeg, args),
	}
	if fps := info.FPS(); fps > 0 && info.NumFrames > 0 {
		res.DurationSec = float64(info.NumFrames) / fps
		res.BitrateKbps = float64(st.Size()) * 8 / res.DurationSec / 1000
	}
	return res, nil
}

// VMAFSpec describes one scoring job.
type VMAFSpec struct {
	// Distorted is the encode under test; Reference is the source it came from.
	Distorted string
	Reference string

	// Frame range of Reference that Distorted corresponds to.
	StartFrame int
	NumFrames  int

	// Width/Height of Reference; the distorted input is upscaled to this size
	// with UpscaleFlags before comparison.
	Width        int
	Height       int
	UpscaleFlags string

	ModelPath string
	Threads   int
	LogPath   string
}

// VMAFResult holds libvmaf's own reported figures, unmodified.
type VMAFResult struct {
	Mean         float64 `json:"mean"`
	Min          float64 `json:"min"`
	Max          float64 `json:"max"`
	HarmonicMean float64 `json:"harmonic_mean"`
	Frames       int     `json:"frames"`
	WallSeconds  float64 `json:"wall_seconds"`
	CommandLine  string  `json:"command_line"`
	LogPath      string  `json:"log_path"`
}

// VMAF scores Distorted against Reference. The distorted input is decoded and
// upscaled to the reference resolution with a fixed scaler, because comparing a
// 540p encode to a 1080p reference requires putting both on the same grid, and
// the choice of scaler shifts scores by more than the differences being
// measured. Frame counts are verified before scoring: a silent off-by-one in
// the reference range would corrupt every number downstream.
func (r Runner) VMAF(ctx context.Context, spec VMAFSpec) (VMAFResult, error) {
	distInfo, err := r.Probe(ctx, spec.Distorted, true)
	if err != nil {
		return VMAFResult{}, err
	}
	if spec.NumFrames > 0 && distInfo.NumFrames != spec.NumFrames {
		return VMAFResult{}, fmt.Errorf(
			"frame count mismatch: %s has %d frames, expected %d; refusing to score misaligned inputs",
			spec.Distorted, distInfo.NumFrames, spec.NumFrames)
	}
	if err := os.MkdirAll(filepath.Dir(spec.LogPath), 0o755); err != nil {
		return VMAFResult{}, err
	}

	refFilter := []string{}
	if spec.NumFrames > 0 || spec.StartFrame > 0 {
		refFilter = append(refFilter,
			fmt.Sprintf("select=gte(n\\,%d)*lt(n\\,%d)", spec.StartFrame, spec.StartFrame+spec.NumFrames),
			"setpts=N/FRAME_RATE/TB")
	}
	refChain := "[1:v]" + joinFilters(append(refFilter, "format=yuv420p")) + "[ref]"
	distChain := fmt.Sprintf("[0:v]scale=%d:%d:%s,format=yuv420p[dist]",
		spec.Width, spec.Height, spec.UpscaleFlags)

	libvmaf := fmt.Sprintf("libvmaf=model=path=%s:n_threads=%d:log_fmt=json:log_path=%s",
		escapeFilterValue(spec.ModelPath), spec.Threads, escapeFilterValue(spec.LogPath))

	fc := strings.Join([]string{distChain, refChain, "[dist][ref]" + libvmaf}, ";")

	args := []string{
		"-hide_banner", "-v", "error", "-nostdin",
		"-i", spec.Distorted,
		"-i", spec.Reference,
		"-filter_complex", fc,
		"-f", "null", "-",
	}

	start := time.Now()
	if _, err := r.run(ctx, r.FFmpeg, args); err != nil {
		return VMAFResult{}, err
	}
	wall := time.Since(start).Seconds()

	res, err := ParseVMAFLog(spec.LogPath)
	if err != nil {
		return VMAFResult{}, err
	}
	res.WallSeconds = wall
	res.CommandLine = CommandString(r.FFmpeg, args)
	res.LogPath = spec.LogPath
	return res, nil
}

type vmafLog struct {
	Frames []struct {
		FrameNum int `json:"frameNum"`
	} `json:"frames"`
	PooledMetrics struct {
		VMAF struct {
			Min          float64 `json:"min"`
			Max          float64 `json:"max"`
			Mean         float64 `json:"mean"`
			HarmonicMean float64 `json:"harmonic_mean"`
		} `json:"vmaf"`
	} `json:"pooled_metrics"`
}

// ParseVMAFLog reads libvmaf's JSON output. Scores are taken from libvmaf's own
// pooled metrics rather than recomputed here.
func ParseVMAFLog(path string) (VMAFResult, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return VMAFResult{}, fmt.Errorf("read vmaf log: %w", err)
	}
	var l vmafLog
	if err := json.Unmarshal(b, &l); err != nil {
		return VMAFResult{}, fmt.Errorf("parse vmaf log %s: %w", path, err)
	}
	if len(l.Frames) == 0 {
		return VMAFResult{}, fmt.Errorf("vmaf log %s contains no frames", path)
	}
	return VMAFResult{
		Mean:         l.PooledMetrics.VMAF.Mean,
		Min:          l.PooledMetrics.VMAF.Min,
		Max:          l.PooledMetrics.VMAF.Max,
		HarmonicMean: l.PooledMetrics.VMAF.HarmonicMean,
		Frames:       len(l.Frames),
	}, nil
}

func (r Runner) run(ctx context.Context, bin string, args []string) ([]byte, error) {
	if r.Verbose {
		fmt.Fprintln(os.Stderr, "+ "+CommandString(bin, args))
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w\ncommand: %s\nstderr: %s",
			filepath.Base(bin), err, CommandString(bin, args), strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// CommandString renders a command line that can be pasted into a shell.
func CommandString(bin string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuote(bin))
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n*?[]$`\"\\|&;()<>!'") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// escapeFilterValue escapes characters that terminate a filtergraph option.
func escapeFilterValue(s string) string {
	rep := strings.NewReplacer(`\`, `\\`, `:`, `\:`, `,`, `\,`, `[`, `\[`, `]`, `\]`, `'`, `\'`)
	return rep.Replace(s)
}

func joinFilters(f []string) string {
	if len(f) == 0 {
		return "null"
	}
	return strings.Join(f, ",")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" && v != "N/A" {
			return v
		}
	}
	return ""
}

// EvenWidthForHeight returns the width that preserves srcW:srcH at the target
// height, rounded to an even number as yuv420p requires.
func EvenWidthForHeight(srcW, srcH, targetH int) int {
	if srcH == 0 {
		return 0
	}
	w := int(float64(srcW) * float64(targetH) / float64(srcH))
	if w%2 != 0 {
		w++
	}
	return w
}

// tempSibling returns a hidden temp path next to dst, preserving its extension.
func tempSibling(dst string) string {
	dir, base := filepath.Split(dst)
	return filepath.Join(dir, ".tmp-"+base)
}

// Capability returns the output of an ffmpeg introspection flag such as
// "-encoders" or "-filters", used by `shotopt doctor` to confirm that this
// ffmpeg build actually contains the encoder and metric the project needs.
func (r Runner) Capability(ctx context.Context, listFlag string) (string, error) {
	cmd := exec.CommandContext(ctx, r.FFmpeg, "-hide_banner", listFlag)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", r.FFmpeg, listFlag, err)
	}
	return string(out), nil
}

// ExtractSpec describes a lossless extraction of one frame range.
type ExtractSpec struct {
	Input      string
	Output     string
	StartFrame int
	NumFrames  int
	Codec      string // ffv1
	PixFmt     string // must match the source to stay lossless
	FPSNum     int
	FPSDen     int
}

// Extract copies a frame range losslessly into its own file.
//
// The point is to pay the cost of seeking into a large source once per range
// rather than once per job that needs it. Losslessness is what makes this safe:
// the extracted clip is bit-identical to those source frames, so using it as
// VMAF's reference measures the same thing as using the original.
//
// Trimming is by frame number through the select filter, never by -ss, so the
// range is exact regardless of where keyframes land in the source. The frame
// count is verified before the file is renamed into place: an extraction that
// came up short would otherwise become a reference that silently misaligns
// every score computed against it.
func (r Runner) Extract(ctx context.Context, spec ExtractSpec) (EncodeResult, error) {
	if spec.NumFrames <= 0 {
		return EncodeResult{}, fmt.Errorf("extract: num_frames must be > 0")
	}
	if err := os.MkdirAll(filepath.Dir(spec.Output), 0o755); err != nil {
		return EncodeResult{}, err
	}
	tmp := tempSibling(spec.Output)

	vf := strings.Join([]string{
		fmt.Sprintf("select=gte(n\\,%d)*lt(n\\,%d)", spec.StartFrame, spec.StartFrame+spec.NumFrames),
		"setpts=N/FRAME_RATE/TB",
	}, ",")

	args := []string{
		"-hide_banner", "-v", "error", "-nostdin", "-y",
		"-i", spec.Input,
		"-vf", vf,
		"-an", "-sn", "-dn",
		"-c:v", firstNonEmpty(spec.Codec, "ffv1"),
		"-level", "3",
	}
	if spec.PixFmt != "" {
		args = append(args, "-pix_fmt", spec.PixFmt)
	}
	if spec.FPSNum > 0 && spec.FPSDen > 0 {
		args = append(args, "-r", fmt.Sprintf("%d/%d", spec.FPSNum, spec.FPSDen))
	}
	args = append(args, tmp)

	start := time.Now()
	if _, err := r.run(ctx, r.FFmpeg, args); err != nil {
		os.Remove(tmp)
		return EncodeResult{}, err
	}
	wall := time.Since(start).Seconds()

	st, err := os.Stat(tmp)
	if err != nil {
		return EncodeResult{}, err
	}
	info, err := r.Probe(ctx, tmp, true)
	if err != nil {
		return EncodeResult{}, err
	}
	if info.NumFrames != spec.NumFrames {
		os.Remove(tmp)
		return EncodeResult{}, fmt.Errorf("extract produced %d frames, asked for %d (range [%d,%d) of %s)",
			info.NumFrames, spec.NumFrames, spec.StartFrame, spec.StartFrame+spec.NumFrames, spec.Input)
	}
	if err := os.Rename(tmp, spec.Output); err != nil {
		return EncodeResult{}, err
	}
	return EncodeResult{
		OutputPath:  spec.Output,
		Bytes:       st.Size(),
		Frames:      info.NumFrames,
		WallSeconds: wall,
		Width:       info.Width,
		Height:      info.Height,
		CommandLine: CommandString(r.FFmpeg, args),
	}, nil
}

// FMP4Spec describes remuxing one encode into a fragmented-MP4 HLS segment.
type FMP4Spec struct {
	Input string
	// Dir receives init.mp4, seg_0.m4s and a throwaway playlist describing
	// them. The caller renames them into their final places.
	Dir string
}

// SegmentFMP4 remuxes an encode into a single fragmented-MP4 segment with its
// own initialisation segment, using ffmpeg's HLS muxer.
//
// The video is copied, never re-encoded: the bitstream in the segment is the
// one that was measured, so the VMAF score attached to it still describes what
// a viewer receives.
//
// The muxer is asked for one segment per call with a very long segment time.
// A shot is the unit the optimizer reasons about, and letting the muxer split
// it further would place a segment boundary where no keyframe was planned,
// since Phase 2 puts exactly one keyframe at the start of each shot.
func (r Runner) SegmentFMP4(ctx context.Context, spec FMP4Spec) (playlist string, err error) {
	if err := os.MkdirAll(spec.Dir, 0o755); err != nil {
		return "", err
	}
	playlist = filepath.Join(spec.Dir, "s.m3u8")
	args := []string{
		"-hide_banner", "-v", "error", "-nostdin", "-y",
		"-i", spec.Input,
		"-c:v", "copy", "-an", "-sn", "-dn",
		"-f", "hls",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_list_size", "0",
		"-hls_time", "99999",
		"-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(spec.Dir, "seg_%d.m4s"),
		playlist,
	}
	// The muxer rebases every output it writes to decode time zero, and no
	// option changes that across separate invocations. internal/pack places
	// the finished segments on a shared timeline afterwards; see fmp4.go.
	if _, err := r.run(ctx, r.FFmpeg, args); err != nil {
		return "", err
	}
	return playlist, nil
}
