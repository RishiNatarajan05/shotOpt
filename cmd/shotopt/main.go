// Command shotopt is the CLI for the ShotOpt per-shot encoding optimizer.
//
// Phase 0 ships two subcommands:
//
//	doctor  - report the machine and toolchain this repo's numbers depend on
//	sample  - encode a short clip with SVT-AV1 and score it with VMAF
//
// Later phases add detect, grid, optimize, package, worker and status.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/ffx"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/opt"
	"github.com/RishiNatarajan05/shotopt/internal/pack"
	"github.com/RishiNatarajan05/shotopt/internal/shots"
	"github.com/RishiNatarajan05/shotopt/internal/toolver"
)

// version is overridden at build time via -ldflags.
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	// Ctrl-C must tear down the ffmpeg child process, not orphan it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "doctor":
		err = cmdDoctor(ctx, os.Args[2:])
	case "sample":
		err = cmdSample(ctx, os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "detect":
		err = cmdDetect(ctx, os.Args[2:])
	case "shots":
		err = cmdShots(os.Args[2:])
	case "grid":
		err = cmdGrid(ctx, os.Args[2:])
	case "grid-status":
		err = cmdGridStatus(os.Args[2:])
	case "optimize":
		err = cmdOptimize(os.Args[2:])
	case "package":
		err = cmdPackage(ctx, os.Args[2:])
	case "version":
		fmt.Printf("shotopt %s (%s/%s, %s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "shotopt: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `shotopt - per-shot video encoding optimizer

usage: shotopt <command> [flags]

commands:
  config    validate a config file and print the effective settings
  doctor    check machine and toolchain support (SVT-AV1, libvmaf, models)
  detect    find shot boundaries and write a frame-exact shot manifest
  shots     validate a shot manifest and summarize it
  grid      encode and score every shot at every grid point, with caching
  grid-status  summarize a completed grid search
  optimize  choose one encode per shot and write the selection
  package   write the chosen shots as a playable HLS stream
  sample    encode a short clip with SVT-AV1 and print its measured VMAF
  version   print version

run 'shotopt <command> -h' for flags
`)
}

// ---------------------------------------------------------------- config

// cmdConfig validates a config file and prints what the run would actually use.
// It touches no external tool, so CI can run it to catch a committed config the
// loader would reject, on a runner with no ffmpeg installed.
func cmdConfig(argv []string) error {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	asJSON := fs.Bool("json", false, "emit the effective config as JSON")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(os.Stdout, cfg)
	}
	src := *cfgPath
	if src == "" {
		src = "(built-in defaults)"
	}
	fmt.Printf("config     : %s\n", src)
	fmt.Printf("encoder    : %s preset %d, %s, %d threads per encode\n",
		cfg.Encode.Encoder, cfg.Encode.Preset, cfg.Encode.PixFmt, cfg.Encode.Threads)
	fmt.Printf("svt params : %s\n", cfg.Encode.GOPExtra)
	fmt.Printf("grid       : fractions %v x crfs %v = %d points per shot\n",
		cfg.Grid.Fractions, cfg.Grid.CRFs, cfg.GridSize())
	fmt.Printf("shots      : %d-%d frames, window %d, ratio %.1f, floor %.1f, score>=%.1f\n",
		cfg.Shots.MinFrames, cfg.Shots.MaxFrames, cfg.Shots.Window,
		cfg.Shots.Ratio, cfg.Shots.Floor, cfg.Shots.ScoreThreshold)
	fmt.Printf("vmaf       : %s, %d threads, upscale %s\n",
		cfg.VMAF.ModelPath, cfg.VMAF.Threads, cfg.VMAF.UpscaleFlags)
	rungs := make([]string, 0, len(cfg.Ladder.Rungs))
	for _, r := range cfg.Ladder.Rungs {
		rungs = append(rungs, fmt.Sprintf("%.4gx@crf%d", r.Fraction, r.CRF))
	}
	fmt.Printf("ladder     : %s (fixed baseline, content-independent)\n", strings.Join(rungs, " "))
	fmt.Printf("optimize   : target vmaf %.2f, sweep %v, %d bisection steps, tolerance %g\n",
		cfg.Opt.TargetVMAF, cfg.Opt.SweepVMAF, cfg.Opt.BisectIterations, cfg.Opt.Tolerance)
	fmt.Printf("workers    : %d, lease %ds, max retries %d\n",
		cfg.Workers.Count, cfg.Workers.LeaseSeconds, cfg.Workers.MaxRetries)
	fmt.Printf("encode key : %s\n", cfg.EncodeKey())
	return nil
}

// ---------------------------------------------------------------- doctor

type doctorReport struct {
	OS         string            `json:"os"`
	Arch       string            `json:"arch"`
	LogicalCPU int               `json:"logical_cpus"`
	Versions   toolver.Versions  `json:"versions"`
	Checks     []doctorCheck     `json:"checks"`
	Config     map[string]string `json:"config_summary"`
	OK         bool              `json:"ok"`
}

type doctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func cmdDoctor(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	asJSON := fs.Bool("json", false, "emit the report as JSON")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	run := ffx.Runner{FFmpeg: cfg.Tools.FFmpeg, FFprobe: cfg.Tools.FFprobe}

	rep := doctorReport{
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		LogicalCPU: runtime.NumCPU(),
		Config: map[string]string{
			"encoder":     cfg.Encode.Encoder,
			"preset":      fmt.Sprint(cfg.Encode.Preset),
			"grid_points": fmt.Sprintf("%d (%d fractions x %d CRFs)", cfg.GridSize(), len(cfg.Grid.Fractions), len(cfg.Grid.CRFs)),
			"vmaf_model":  cfg.VMAF.ModelPath,
			"encode_key":  cfg.EncodeKey(),
		},
	}

	add := func(name string, ok bool, format string, a ...any) {
		rep.Checks = append(rep.Checks, doctorCheck{Name: name, OK: ok, Detail: fmt.Sprintf(format, a...)})
	}

	vers, err := toolver.Detect(ctx, cfg.Tools.FFmpeg)
	if err != nil {
		add("ffmpeg", false, "%v", err)
	} else {
		rep.Versions = vers
		add("ffmpeg", true, "version %s", vers.FFmpeg)
		add("svt-av1", vers.SvtAv1 != "", "%s", orUnknown(vers.SvtAv1))
		add("libvmaf", vers.Libvmaf != "", "%s", orUnknown(vers.Libvmaf))
	}

	enc, err := hasEncoder(ctx, run, cfg.Encode.Encoder)
	add("encoder "+cfg.Encode.Encoder, enc, "%s", boolDetail(enc, err, "available in ffmpeg -encoders", "not built into this ffmpeg"))

	flt, err := hasFilter(ctx, run, "libvmaf")
	add("filter libvmaf", flt, "%s", boolDetail(flt, err, "available in ffmpeg -filters", "not built into this ffmpeg"))

	_, statErr := os.Stat(cfg.VMAF.ModelPath)
	add("vmaf model", statErr == nil, "%s", boolDetail(statErr == nil, statErr, cfg.VMAF.ModelPath, "missing: "+cfg.VMAF.ModelPath))

	rep.OK = true
	for _, c := range rep.Checks {
		if !c.OK {
			rep.OK = false
		}
	}

	if *asJSON {
		return writeJSON(os.Stdout, rep)
	}
	fmt.Printf("machine : %s/%s, %d logical CPUs\n", rep.OS, rep.Arch, rep.LogicalCPU)
	fmt.Printf("ffmpeg  : %s\n", orUnknown(rep.Versions.FFmpeg))
	fmt.Printf("svt-av1 : %s\n", orUnknown(rep.Versions.SvtAv1))
	fmt.Printf("libvmaf : %s\n", orUnknown(rep.Versions.Libvmaf))
	fmt.Println("checks  :")
	for _, c := range rep.Checks {
		fmt.Printf("  %s %-22s %s\n", mark(c.OK), c.Name, c.Detail)
	}
	fmt.Printf("config  : preset %d, %s, model %s\n",
		cfg.Encode.Preset, rep.Config["grid_points"], filepath.Base(cfg.VMAF.ModelPath))
	if !rep.OK {
		return fmt.Errorf("one or more checks failed")
	}
	fmt.Println("result  : ready")
	return nil
}

// ---------------------------------------------------------------- detect

// cmdDetect runs the Python detector with the settings from config, then loads
// the manifest back through internal/shots.
//
// Validating here, in a different language from the one that wrote the file, is
// deliberate: the coverage guarantee is the thing every later phase depends on,
// and a bug in the detector's own assertion would otherwise go unnoticed. The
// command fails if the manifest it just produced does not validate.
func cmdDetect(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("detect", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	input := fs.String("input", "", "source video (required)")
	output := fs.String("output", "", "manifest path (default <paths.artifacts>/shots.json)")
	python := fs.String("python", "python3", "python interpreter")
	script := fs.String("script", "python/detect_shots.py", "path to the detector")
	noHash := fs.Bool("no-hash", false, "skip the source content hash (faster, but the manifest cannot key a Phase 2 cache)")
	verbose := fs.Bool("v", false, "echo the detector command line")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *input == "" {
		return fmt.Errorf("-input is required")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	out := *output
	if out == "" {
		out = filepath.Join(cfg.Paths.Artifacts, "shots.json")
	}

	args := []string{
		*script,
		"--input", *input,
		"--output", out,
		"--min-frames", strconv.Itoa(cfg.Shots.MinFrames),
		"--max-frames", strconv.Itoa(cfg.Shots.MaxFrames),
		"--window", strconv.Itoa(cfg.Shots.Window),
		"--ratio", formatFloat(cfg.Shots.Ratio),
		"--floor", formatFloat(cfg.Shots.Floor),
		"--median-floor", formatFloat(cfg.Shots.MedianFloor),
		"--score-threshold", formatFloat(cfg.Shots.ScoreThreshold),
		"--suppress-gap", strconv.Itoa(cfg.Shots.SuppressGap),
		"--ffmpeg", cfg.Tools.FFmpeg,
		"--ffprobe", cfg.Tools.FFprobe,
	}
	if *noHash {
		args = append(args, "--no-hash")
	}

	if *verbose {
		fmt.Fprintln(os.Stderr, "+ "+ffx.CommandString(*python, args))
	}
	cmd := exec.CommandContext(ctx, *python, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("detector: %w", err)
	}

	m, err := shots.Load(out)
	if err != nil {
		return fmt.Errorf("the detector wrote a manifest that failed validation: %w", err)
	}
	fmt.Printf("validated: %d shots tile all %d frames with no gap or overlap\n",
		len(m.Shots), m.TotalFrames())
	return nil
}

// ---------------------------------------------------------------- shots

func cmdShots(argv []string) error {
	fs := flag.NewFlagSet("shots", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifest := fs.String("manifest", "", "manifest path (default <paths.artifacts>/shots.json)")
	asJSON := fs.Bool("json", false, "emit the manifest as JSON after validating it")
	list := fs.Bool("list", false, "list every shot")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	path := *manifest
	if path == "" {
		path = filepath.Join(cfg.Paths.Artifacts, "shots.json")
	}

	m, err := shots.Load(path)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(os.Stdout, m)
	}

	lo, mid, hi := m.LengthStats()
	reasons := m.CountByReason()
	fps := m.Source.FPS()

	fmt.Printf("manifest : %s (%s)\n", path, m.Schema)
	fmt.Printf("source   : %s\n", m.Source.Path)
	fmt.Printf("           %dx%d, %d/%d fps, %d frames, sha256 %s\n",
		m.Source.Width, m.Source.Height, m.Source.FPSNum, m.Source.FPSDen,
		m.Source.Frames, shortHash(m.Source.SHA256))
	fmt.Printf("detector : %s, %.1fs\n", m.Detector.Name, m.Detector.WallSeconds)
	fmt.Printf("shots    : %d, covering all %d frames with no gap or overlap\n",
		len(m.Shots), m.TotalFrames())
	fmt.Printf("lengths  : min %d, median %d, max %d frames", lo, mid, hi)
	if fps > 0 {
		fmt.Printf(" (%.2fs / %.2fs / %.2fs)", float64(lo)/fps, float64(mid)/fps, float64(hi)/fps)
	}
	fmt.Println()
	fmt.Printf("starts   : %d detected cuts, %d forced by max_frames, %d at frame 0\n",
		reasons[shots.ReasonCut], reasons[shots.ReasonMaxSplit], reasons[shots.ReasonStart])

	if low := m.LowConfidence(); len(low) > 0 {
		fmt.Printf("review   : %d boundaries only one signal agreed with:", len(low))
		for _, s := range low {
			fmt.Printf(" f%d", s.StartFrame)
		}
		fmt.Println()
	} else {
		fmt.Println("review   : no low-confidence boundaries; both signals agreed on every cut")
	}
	fmt.Printf("phase 2  : %d encode jobs at the configured grid of %d points\n",
		m.EncodeJobCount(cfg.GridSize()), cfg.GridSize())

	if *list {
		fmt.Println()
		fmt.Printf("  %-4s %-8s %-8s %-7s %-7s %-10s %-6s %s\n",
			"idx", "start", "end", "frames", "sec", "reason", "conf", "mafd")
		for _, s := range m.Shots {
			fmt.Printf("  %-4d %-8d %-8d %-7d %-7.2f %-10s %-6s %.2f\n",
				s.Index, s.StartFrame, s.EndFrame, s.Frames,
				s.DurationSec(m.Source), s.StartReason, s.Confidence, s.MAFD)
		}
	}
	return nil
}

func shortHash(h string) string {
	if len(h) < 12 {
		if h == "" {
			return "(not computed)"
		}
		return h
	}
	return h[:12] + "..."
}

// formatFloat renders a config float for the detector's command line without
// scientific notation or a trailing ".0" that argparse would still accept but
// that makes the echoed command harder to read.
func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// ---------------------------------------------------------------- sample

// sampleReport is the Phase 0 acceptance artifact: a measured encode plus its
// measured VMAF, with the exact commands that produced both.
type sampleReport struct {
	Source   sampleSource     `json:"source"`
	Encode   ffx.EncodeResult `json:"encode"`
	VMAF     ffx.VMAFResult   `json:"vmaf"`
	Settings map[string]any   `json:"settings"`
	Versions toolver.Versions `json:"versions"`
	Measured time.Time        `json:"measured_at"`
}

type sampleSource struct {
	Path       string  `json:"path"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	FPS        float64 `json:"fps"`
	Frames     int     `json:"frames"`
	StartFrame int     `json:"start_frame"`
	NumFrames  int     `json:"num_frames"`
}

func cmdSample(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	input := fs.String("input", "", "source video (required)")
	outDir := fs.String("out", "", "output directory (default <paths.artifacts>/sample)")
	seconds := fs.Float64("seconds", 5, "clip length in seconds")
	startFrame := fs.Int("start-frame", 0, "first source frame of the clip")
	height := fs.Int("height", 0, "encode height (default: source height)")
	crf := fs.Int("crf", 32, "SVT-AV1 CRF")
	asJSON := fs.Bool("json", false, "emit the report as JSON")
	verbose := fs.Bool("v", false, "echo every ffmpeg command line")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *input == "" {
		return fmt.Errorf("-input is required")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	run := ffx.Runner{FFmpeg: cfg.Tools.FFmpeg, FFprobe: cfg.Tools.FFprobe, Verbose: *verbose}

	vers, err := toolver.Detect(ctx, cfg.Tools.FFmpeg)
	if err != nil {
		return err
	}

	src, err := run.Probe(ctx, *input, true)
	if err != nil {
		return err
	}
	if src.FPS() <= 0 {
		return fmt.Errorf("%s: could not determine frame rate", *input)
	}

	// Clip length in frames, clamped to what the source actually has. Frames are
	// the unit throughout: seconds are a convenience at the CLI boundary only.
	numFrames := int(*seconds * src.FPS())
	if src.NumFrames > 0 {
		if *startFrame >= src.NumFrames {
			return fmt.Errorf("-start-frame %d is beyond the source's %d frames", *startFrame, src.NumFrames)
		}
		if avail := src.NumFrames - *startFrame; numFrames > avail {
			numFrames = avail
		}
	}
	if numFrames < 1 {
		return fmt.Errorf("clip length resolved to %d frames", numFrames)
	}

	encHeight := *height
	if encHeight == 0 {
		encHeight = src.Height
	}

	dir := *outDir
	if dir == "" {
		dir = filepath.Join(cfg.Paths.Artifacts, "sample")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	stem := fmt.Sprintf("%s_f%d+%d_h%d_crf%d",
		strings.TrimSuffix(filepath.Base(*input), filepath.Ext(*input)), *startFrame, numFrames, encHeight, *crf)

	encRes, err := run.Encode(ctx, ffx.EncodeSpec{
		Input:      *input,
		Output:     filepath.Join(dir, stem+".mkv"),
		StartFrame: *startFrame,
		NumFrames:  numFrames,
		Height:     encHeight,
		CRF:        *crf,
		Preset:     cfg.Encode.Preset,
		Encoder:    cfg.Encode.Encoder,
		PixFmt:     cfg.Encode.PixFmt,
		Threads:    cfg.Encode.Threads,
		SvtParms:   cfg.Encode.GOPExtra,
		FPSNum:     src.FrameRateNum,
		FPSDen:     src.FrameRateDen,
	})
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}

	vmafRes, err := run.VMAF(ctx, ffx.VMAFSpec{
		Distorted:    encRes.OutputPath,
		Reference:    *input,
		StartFrame:   *startFrame,
		NumFrames:    numFrames,
		Width:        src.Width,
		Height:       src.Height,
		UpscaleFlags: cfg.VMAF.UpscaleFlags,
		ModelPath:    cfg.VMAF.ModelPath,
		Threads:      cfg.VMAF.Threads,
		LogPath:      filepath.Join(dir, stem+".vmaf.json"),
	})
	if err != nil {
		return fmt.Errorf("vmaf: %w", err)
	}

	rep := sampleReport{
		Source: sampleSource{
			Path: *input, Width: src.Width, Height: src.Height,
			FPS: src.FPS(), Frames: src.NumFrames,
			StartFrame: *startFrame, NumFrames: numFrames,
		},
		Encode: encRes,
		VMAF:   vmafRes,
		Settings: map[string]any{
			"encoder":        cfg.Encode.Encoder,
			"preset":         cfg.Encode.Preset,
			"crf":            *crf,
			"encode_threads": cfg.Encode.Threads,
			"svtav1_params":  cfg.Encode.GOPExtra,
			"vmaf_model":     cfg.VMAF.ModelPath,
			"upscale_flags":  cfg.VMAF.UpscaleFlags,
		},
		Versions: vers,
		Measured: time.Now().UTC(),
	}

	if *asJSON {
		return writeJSON(os.Stdout, rep)
	}

	fmt.Printf("source     : %s\n", rep.Source.Path)
	fmt.Printf("             %dx%d @ %.3f fps, %d frames total\n", src.Width, src.Height, src.FPS(), src.NumFrames)
	fmt.Printf("clip       : frames [%d, %d) = %d frames (%.3f s)\n",
		*startFrame, *startFrame+numFrames, numFrames, float64(numFrames)/src.FPS())
	fmt.Printf("encode     : %s preset %d crf %d -> %dx%d\n",
		cfg.Encode.Encoder, cfg.Encode.Preset, *crf, encRes.Width, encRes.Height)
	fmt.Printf("             %d bytes, %d frames, %.1f kbps, %.2f s wall\n",
		encRes.Bytes, encRes.Frames, encRes.BitrateKbps, encRes.WallSeconds)
	fmt.Printf("vmaf       : mean %.4f  min %.4f  max %.4f  harmonic %.4f  (%d frames, %.2f s wall)\n",
		vmafRes.Mean, vmafRes.Min, vmafRes.Max, vmafRes.HarmonicMean, vmafRes.Frames, vmafRes.WallSeconds)
	fmt.Printf("artifacts  : %s\n             %s\n", encRes.OutputPath, vmafRes.LogPath)
	fmt.Printf("versions   : ffmpeg %s, svt-av1 %s, libvmaf %s\n",
		orUnknown(vers.FFmpeg), orUnknown(vers.SvtAv1), orUnknown(vers.Libvmaf))
	fmt.Println("commands   :")
	fmt.Printf("  %s\n", encRes.CommandLine)
	fmt.Printf("  %s\n", vmafRes.CommandLine)
	return nil
}

// ---------------------------------------------------------------- helpers

func hasEncoder(ctx context.Context, r ffx.Runner, name string) (bool, error) {
	return ffmpegListContains(ctx, r, "-encoders", name)
}

func hasFilter(ctx context.Context, r ffx.Runner, name string) (bool, error) {
	return ffmpegListContains(ctx, r, "-filters", name)
}

func ffmpegListContains(ctx context.Context, r ffx.Runner, listFlag, name string) (bool, error) {
	out, err := r.Capability(ctx, listFlag)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			return true, nil
		}
	}
	return false, nil
}

func defaultConfigPath() string {
	if p := os.Getenv("SHOTOPT_CONFIG"); p != "" {
		return p
	}
	if _, err := os.Stat("configs/default.json"); err == nil {
		return "configs/default.json"
	}
	return ""
}

func writeJSON(f *os.File, v any) error {
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func mark(ok bool) string {
	if ok {
		return "[ok]  "
	}
	return "[FAIL]"
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func boolDetail(ok bool, err error, okMsg, failMsg string) string {
	if err != nil {
		return err.Error()
	}
	if ok {
		return okMsg
	}
	return failMsg
}

// ---------------------------------------------------------------- grid

// cmdGrid runs the Phase 2 search: every shot at every (resolution, CRF) point,
// encoded and scored, with results cached by a hash of their inputs.
func cmdGrid(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("grid", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	manifestPath := fs.String("manifest", "", "shot manifest (default <paths.artifacts>/shots.json)")
	jobs := fs.Int("jobs", 1, "grid points to work on at once; the per-encode thread count stays fixed")
	force := fs.Bool("force", false, "redo work that is already cached")
	dryRun := fs.Bool("dry-run", false, "enumerate the search and report what is cached, without running anything")
	quiet := fs.Bool("quiet", false, "suppress the per-job log")
	only := fs.String("shots", "", "comma-separated shot indices to run (default: all); a partial run does not write the grid index")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	path := *manifestPath
	if path == "" {
		path = filepath.Join(cfg.Paths.Artifacts, "shots.json")
	}
	m, err := shots.Load(path)
	if err != nil {
		return err
	}

	runner := ffx.Runner{FFmpeg: cfg.Tools.FFmpeg, FFprobe: cfg.Tools.FFprobe}
	versions, err := toolver.Detect(ctx, cfg.Tools.FFmpeg)
	if err != nil {
		return fmt.Errorf("detect tool versions: %w", err)
	}

	plan, err := grid.NewPlan(cfg, m, versions, cfg.Paths.Artifacts)
	if err != nil {
		return err
	}
	plan.ManifestPath = path
	if *only != "" {
		idxs, err := parseIntList(*only)
		if err != nil {
			return fmt.Errorf("-shots: %w", err)
		}
		if err := plan.Restrict(idxs); err != nil {
			return err
		}
	}

	store, err := grid.NewStore(plan.RecordDir)
	if err != nil {
		return err
	}

	fmt.Printf("source   : %s\n", m.Source.Path)
	fmt.Printf("           %dx%d, %d/%d fps, %d frames\n",
		m.Source.Width, m.Source.Height, m.Source.FPSNum, m.Source.FPSDen, m.Source.Frames)
	fmt.Printf("grid     : %d points per shot\n", len(plan.Points))
	for _, h := range distinctRungs(plan.Points) {
		fmt.Printf("           %s\n", h)
	}
	if plan.Partial {
		fmt.Printf("search   : %d of %d shots x %d points = %d jobs (restricted run)\n",
			len(plan.Mezzanines), len(m.Shots), len(plan.Points), len(plan.Jobs))
	} else {
		fmt.Printf("search   : %d shots x %d points = %d jobs, %d source frames to encode\n",
			len(m.Shots), len(plan.Points), len(plan.Jobs), plan.TotalFrames())
	}
	fmt.Printf("tools    : %s\n", versions.Key())

	if *dryRun {
		return gridDryRun(plan, store)
	}

	var logw io.Writer = os.Stdout
	if *quiet {
		logw = nil
	}
	r := &grid.Runner{FFX: runner, Cfg: cfg, Store: store, Jobs: *jobs, Force: *force, Log: logw}

	records, st, err := r.Run(ctx, plan)
	if err != nil {
		return err
	}

	fmt.Println()
	fmt.Printf("extract  : %d shots extracted in %.1fs, %d reused, %.2f GiB of lossless mezzanines\n",
		st.MezzExtracted, st.MezzSeconds, st.MezzReused, float64(st.MezzanineBytes)/(1<<30))
	fmt.Printf("cache    : %d of %d jobs served from cache, %d re-scored from an existing encode\n",
		st.CacheHits, st.Jobs, st.EncodeReused)
	fmt.Printf("work     : %d encodes (%.1fs), %d scores (%.1fs)\n",
		st.Encoded, st.EncodeSeconds, st.Scored, st.ScoreSeconds)
	fmt.Printf("wall     : %.1fs with -jobs %d\n", st.WallSeconds, *jobs)
	if plan.Partial {
		fmt.Printf("index    : not written; %s still reflects only a full run\n", plan.IndexPath)
		fmt.Printf("records  : %d, stored under %s\n", len(records), plan.RecordDir)
	} else {
		fmt.Printf("index    : %s (%d records)\n", plan.IndexPath, len(records))
	}
	return nil
}

// gridDryRun reports what the search would do without doing it. This is how the
// cost of a run is estimated before committing hours to it, and how the
// acceptance check that "a rerun hits the cache for every job" is verified
// without re-running anything.
func gridDryRun(plan *grid.Plan, store *grid.Store) error {
	hits := 0
	for _, j := range plan.Jobs {
		_, ok, err := store.Get(j.ScoreKey)
		if err != nil {
			return err
		}
		if ok {
			hits++
		}
	}
	missing := 0
	for _, mz := range plan.Mezzanines {
		if _, err := os.Stat(mz.Path); err != nil {
			missing++
		}
	}
	fmt.Println()
	fmt.Printf("cached   : %d of %d jobs (%.1f%%)\n", hits, len(plan.Jobs),
		100*float64(hits)/float64(len(plan.Jobs)))
	fmt.Printf("todo     : %d jobs, %d shot extractions\n", len(plan.Jobs)-hits, missing)
	if hits == len(plan.Jobs) {
		fmt.Println("status   : every job is cached; a rerun would do no encoding or scoring")
	}
	return nil
}

// parseIntList parses a comma-separated list of shot indices.
func parseIntList(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not a shot index", f)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no indices given")
	}
	return out, nil
}

// distinctRungs describes each resolution in the resolved grid once.
func distinctRungs(points []config.GridPoint) []string {
	var out []string
	seen := map[int]bool{}
	for _, p := range points {
		if seen[p.Height] {
			continue
		}
		seen[p.Height] = true
		var crfs []string
		for _, q := range points {
			if q.Height == p.Height {
				crfs = append(crfs, strconv.Itoa(q.CRF))
			}
		}
		out = append(out, fmt.Sprintf("%dx%d (%.4f of source) at crf %s",
			p.Width, p.Height, p.Fraction, strings.Join(crfs, ", ")))
	}
	return out
}

// cmdGridStatus summarizes a completed search: what was measured, what it cost,
// and the rate-quality span of each shot.
func cmdGridStatus(argv []string) error {
	fs := flag.NewFlagSet("grid-status", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	indexPath := fs.String("index", "", "grid index (default <paths.artifacts>/grid.json)")
	list := fs.Bool("list", false, "print every measured point")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	path := *indexPath
	if path == "" {
		path = filepath.Join(cfg.Paths.Artifacts, "grid.json")
	}
	idx, err := grid.LoadIndex(path)
	if err != nil {
		return err
	}

	var bytes int64
	var encodeSec, scoreSec float64
	byShot := map[int][]grid.Record{}
	for _, r := range idx.Records {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		bytes += r.Bytes
		encodeSec += r.EncodeSeconds
		scoreSec += r.ScoreSeconds
		byShot[r.ShotIndex] = append(byShot[r.ShotIndex], r)
	}

	fmt.Printf("index    : %s (%s)\n", path, idx.Schema)
	fmt.Printf("source   : %s, %dx%d, %d/%d fps\n", idx.SourcePath,
		idx.SourceWidth, idx.SourceHeight, idx.FPSNum, idx.FPSDen)
	fmt.Printf("search   : %d shots x %d points = %d records\n",
		idx.Shots, idx.GridPoints, len(idx.Records))
	if want := idx.Shots * idx.GridPoints; len(idx.Records) != want {
		fmt.Printf("WARNING  : expected %d records; the grid has holes\n", want)
	}
	fmt.Printf("tools    : ffmpeg %s, svt-av1 %s, libvmaf %s\n",
		idx.ToolVersions["ffmpeg"], idx.ToolVersions["svt_av1"], idx.ToolVersions["libvmaf"])
	fmt.Printf("encodes  : %.2f GiB total\n", float64(bytes)/(1<<30))
	fmt.Printf("cost     : %.0fs encoding + %.0fs scoring = %.2f core-hours of search\n",
		encodeSec, scoreSec, (encodeSec+scoreSec)/3600)

	shotIdx := make([]int, 0, len(byShot))
	for i := range byShot {
		shotIdx = append(shotIdx, i)
	}
	sort.Ints(shotIdx)

	fmt.Println()
	fmt.Printf("  %-5s %-7s %-9s %-9s %-7s %-7s\n",
		"shot", "frames", "kbps lo", "kbps hi", "vmaf lo", "vmaf hi")
	for _, i := range shotIdx {
		recs := byShot[i]
		loR, hiR := recs[0].BitrateKbps, recs[0].BitrateKbps
		loV, hiV := recs[0].VMAFMean, recs[0].VMAFMean
		for _, r := range recs {
			loR, hiR = min(loR, r.BitrateKbps), max(hiR, r.BitrateKbps)
			loV, hiV = min(loV, r.VMAFMean), max(hiV, r.VMAFMean)
		}
		fmt.Printf("  %-5d %-7d %-9.0f %-9.0f %-7.2f %-7.2f\n",
			i, recs[0].Frames, loR, hiR, loV, hiV)
	}

	if *list {
		fmt.Println()
		fmt.Printf("  %-5s %-10s %-5s %-10s %-9s %-7s %-7s\n",
			"shot", "size", "crf", "kbps", "bytes", "vmaf", "enc s")
		for _, r := range idx.Records {
			fmt.Printf("  %-5d %-10s %-5d %-10.0f %-9d %-7.2f %-7.1f\n",
				r.ShotIndex, fmt.Sprintf("%dx%d", r.Width, r.Height), r.CRF,
				r.BitrateKbps, r.Bytes, r.VMAFMean, r.EncodeSeconds)
		}
	}
	return nil
}

// ---------------------------------------------------------------- optimize

// cmdOptimize chooses one encode per shot and writes the selection, together
// with the baseline curves the BD-rate report is computed from.
func cmdOptimize(argv []string) error {
	fs := flag.NewFlagSet("optimize", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	indexPath := fs.String("index", "", "grid index (default <paths.artifacts>/grid.json)")
	outPath := fs.String("out", "", "selection output (default <paths.artifacts>/selection.json)")
	targetVMAF := fs.Float64("target-vmaf", 0, "target frame-weighted mean VMAF (default optimize.target_vmaf)")
	targetKbps := fs.Float64("target-kbps", 0, "target average bitrate in kbps; overrides -target-vmaf")
	list := fs.Bool("list", false, "print the chosen encode for every shot")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	idxPath := *indexPath
	if idxPath == "" {
		idxPath = filepath.Join(cfg.Paths.Artifacts, "grid.json")
	}
	idx, err := grid.LoadIndex(idxPath)
	if err != nil {
		return err
	}
	shots, err := opt.FromRecords(idx.Records, idx.GridPoints)
	if err != nil {
		return err
	}
	fps := float64(idx.FPSNum) / float64(idx.FPSDen)

	kind, target := opt.TargetVMAF, cfg.Opt.TargetVMAF
	if *targetVMAF > 0 {
		target = *targetVMAF
	}
	if *targetKbps > 0 {
		kind, target = opt.TargetBitrate, *targetKbps
	}

	res, err := opt.Solve(shots, kind, target, fps, cfg.Opt.BisectIterations, cfg.Opt.Tolerance)
	if err != nil {
		return err
	}

	ladder, err := opt.FixedLadder(shots, cfg, idx.SourceWidth, idx.SourceHeight, fps)
	if err != nil {
		return err
	}
	perTitle, err := opt.PerTitle(shots, cfg, idx.SourceWidth, idx.SourceHeight, fps)
	if err != nil {
		return err
	}
	perShot, err := opt.PerShotAchievable(shots, fps)
	if err != nil {
		return err
	}
	// The quality sweep is kept as reported operating points, not as the
	// curve: each entry says how close the search got to a requested target,
	// which is the duality gap in the units a user asked in.
	_, sweep, err := opt.PerShot(shots, cfg, fps)
	if err != nil {
		return err
	}

	var rungs []string
	for _, r := range cfg.Ladder.Rungs {
		rungs = append(rungs, fmt.Sprintf("%.4f of source at crf %d", r.Fraction, r.CRF))
	}

	sel := opt.Selection{
		Schema:       opt.SelectionSchema,
		GridIndex:    idxPath,
		SourcePath:   idx.SourcePath,
		SourceSHA256: idx.SourceSHA256,
		SourceWidth:  idx.SourceWidth,
		SourceHeight: idx.SourceHeight,
		FPSNum:       idx.FPSNum,
		FPSDen:       idx.FPSDen,
		Frames:       res.Solution.TotalFrames,
		Target:       kind,
		TargetAt:     target,
		Result:       res,
		Curves:       []opt.Curve{ladder, perTitle, perShot},
		Ladder:       rungs,
		Sweep:        sweep,
		EncodeKey:    idx.EncodeKey,
		Tools:        idx.ToolVersions,
	}
	out := *outPath
	if out == "" {
		out = filepath.Join(cfg.Paths.Artifacts, "selection.json")
	}
	if err := opt.Write(out, sel); err != nil {
		return err
	}

	fmt.Printf("grid      : %s (%d shots x %d points)\n", idxPath, idx.Shots, idx.GridPoints)
	var hullPts, allPts int
	for _, sh := range shots {
		hullPts += len(sh.Hull)
		allPts += len(sh.All)
	}
	fmt.Printf("hulls     : %d measured points reduce to %d hull vertices (%.0f%% dominated or interior)\n",
		allPts, hullPts, 100*float64(allPts-hullPts)/float64(allPts))
	fmt.Printf("target    : %s %.2f\n", kind, target)
	if res.Feasible {
		fmt.Printf("achieved  : vmaf %.3f, %.1f kbps, lambda %.6g (%d bisection steps)\n",
			res.Solution.MeanVMAF, res.Solution.BitrateKbps, res.Solution.Lambda, res.Iterations)
		fmt.Printf("gap       : %.4f in the target's units; no multiplier reaches a point between hull vertices\n", res.Gap)
	} else {
		fmt.Printf("achieved  : %.3f - TARGET NOT REACHABLE on this grid, short by %.3f\n", res.Achieved, res.Gap)
	}

	fmt.Println()
	fmt.Println("resolutions chosen at this operating point:")
	byRes := map[string]int{}
	byCRF := map[int]int{}
	for _, p := range res.Solution.Picks {
		byRes[fmt.Sprintf("%dx%d", p.Width, p.Height)]++
		byCRF[p.CRF]++
	}
	for _, k := range sortedKeys(byRes) {
		fmt.Printf("  %-12s %d shots\n", k, byRes[k])
	}
	fmt.Println("crfs chosen:")
	for _, k := range sortedIntKeys(byCRF) {
		fmt.Printf("  crf %-8d %d shots\n", k, byCRF[k])
	}

	fmt.Println()
	fmt.Printf("  %-14s %-7s %s\n", "curve", "points", "rate range (kbps) / vmaf range")
	for _, c := range sel.Curves {
		if len(c.Points) == 0 {
			fmt.Printf("  %-14s %-7d (empty)\n", c.Method, 0)
			continue
		}
		fmt.Printf("  %-14s %-7d %.0f-%.0f / %.2f-%.2f\n", c.Method, len(c.Points),
			c.Points[0].BitrateKbps, c.Points[len(c.Points)-1].BitrateKbps,
			c.Points[0].MeanVMAF, c.Points[len(c.Points)-1].MeanVMAF)
	}
	for _, base := range sel.Curves[:2] {
		lo, hi, ok := opt.QualityOverlap(base, perShot)
		if !ok {
			fmt.Printf("  overlap with %s: none; BD-rate cannot be computed\n", base.Method)
			continue
		}
		fmt.Printf("  overlap per-shot vs %-14s vmaf %.2f to %.2f\n", base.Method, lo, hi)
	}

	if *list {
		fmt.Println()
		fmt.Printf("  %-5s %-7s %-11s %-5s %-9s %s\n", "shot", "frames", "size", "crf", "kbps", "vmaf")
		for _, p := range res.Solution.Picks {
			kbps := 0.0
			if fps > 0 && p.Frames > 0 {
				kbps = p.Bits / (float64(p.Frames) / fps) / 1000
			}
			fmt.Printf("  %-5d %-7d %-11s %-5d %-9.0f %.2f\n",
				p.ShotIndex, p.Frames, fmt.Sprintf("%dx%d", p.Width, p.Height), p.CRF, kbps, p.Quality)
		}
	}

	fmt.Println()
	fmt.Printf("selection : %s\n", out)
	return nil
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedIntKeys(m map[int]int) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// ---------------------------------------------------------------- package

// cmdPackage writes the chosen shots as an HLS stream and verifies it decodes.
func cmdPackage(ctx context.Context, argv []string) error {
	fs := flag.NewFlagSet("package", flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to config JSON")
	selPath := fs.String("selection", "", "selection JSON (default <paths.artifacts>/selection.json)")
	outDir := fs.String("out", "", "output directory (default <paths.artifacts>/hls)")
	skipVerify := fs.Bool("skip-verify", false, "do not decode the finished stream back")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	sp := *selPath
	if sp == "" {
		sp = filepath.Join(cfg.Paths.Artifacts, "selection.json")
	}
	sel, err := opt.Load(sp)
	if err != nil {
		return err
	}
	out := *outDir
	if out == "" {
		out = filepath.Join(cfg.Paths.Artifacts, "hls")
	}

	runner := ffx.Runner{FFmpeg: cfg.Tools.FFmpeg, FFprobe: cfg.Tools.FFprobe}
	pk := &pack.Packager{FFX: runner, Log: os.Stdout}

	fmt.Printf("selection : %s\n", sp)
	fmt.Printf("target    : %s %.2f, achieved vmaf %.3f at %.1f kbps\n",
		sel.Target, sel.TargetAt, sel.Result.Solution.MeanVMAF, sel.Result.Solution.BitrateKbps)
	fmt.Printf("packaging : %d shots\n", len(sel.Result.Solution.Picks))

	rep, err := pk.Package(ctx, sel, out)
	if err != nil {
		return err
	}

	fmt.Println()
	fmt.Printf("stream    : %s\n", filepath.Join(out, rep.Master))
	fmt.Printf("segments  : %d, %.2f s, %.2f MiB\n",
		len(rep.Segments), rep.DurationSec, float64(rep.TotalBytes)/(1<<20))
	fmt.Printf("sizes     : %s\n", strings.Join(rep.Resolutions(), ", "))
	fmt.Printf("init segs : %d distinct (one per resolution, shared between shots)\n", rep.InitSegments)
	fmt.Printf("disconts  : %d resolution changes marked with EXT-X-DISCONTINUITY\n", rep.Discontinuities)
	fmt.Printf("codecs    : %s, advertised bandwidth %d bps\n", rep.Codecs, rep.BandwidthBps)

	if *skipVerify {
		return nil
	}

	// Decoding the finished playlist end to end is the check that matters:
	// it proves a decoder walks every segment, crosses every resolution
	// change, and gets back exactly the number of frames the source had.
	// It does not prove a browser plays it, which is stated rather than
	// glossed over.
	master := filepath.Join(out, rep.Master)
	info, err := runner.Probe(ctx, master, true)
	if err != nil {
		return fmt.Errorf("the packaged stream does not decode: %w", err)
	}
	fmt.Println()
	fmt.Printf("verify    : decoded %s end to end\n", master)
	if info.NumFrames != sel.Frames {
		return fmt.Errorf("the stream decodes to %d frames, the source has %d", info.NumFrames, sel.Frames)
	}
	fmt.Printf("            %d frames, matching the source exactly\n", info.NumFrames)
	fmt.Printf("            decoder reports %dx%d (the largest segment)\n", info.Width, info.Height)
	fmt.Printf("note      : automated playback verification is a full decode only.\n")
	fmt.Printf("            Browser playback is not checked here; open %s in Safari to confirm.\n", master)
	return nil
}
