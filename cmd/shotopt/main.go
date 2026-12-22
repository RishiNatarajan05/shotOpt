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
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/ffx"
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
	fmt.Printf("grid       : heights %v x crfs %v = %d points per shot\n",
		cfg.Grid.Heights, cfg.Grid.CRFs, cfg.GridSize())
	fmt.Printf("shots      : %d-%d frames, threshold %.1f\n",
		cfg.Shots.MinFrames, cfg.Shots.MaxFrames, cfg.Shots.Threshold)
	fmt.Printf("vmaf       : %s, %d threads, upscale %s\n",
		cfg.VMAF.ModelPath, cfg.VMAF.Threads, cfg.VMAF.UpscaleFlags)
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
			"grid_points": fmt.Sprintf("%d (%d heights x %d CRFs)", cfg.GridSize(), len(cfg.Grid.Heights), len(cfg.Grid.CRFs)),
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
