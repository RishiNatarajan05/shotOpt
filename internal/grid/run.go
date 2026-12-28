package grid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/ffx"
)

// Runner executes a Plan.
//
// Parallelism here is a bounded pool over local goroutines, not a scheduler:
// Phase 4 replaces it with the Postgres-backed queue. What it does share with
// Phase 4 is the discipline that makes replacement safe — every artifact is
// written to a temp path and renamed, every result is a content-addressed file,
// and a job re-run after a crash produces the same key and overwrites itself.
type Runner struct {
	FFX   ffx.Runner
	Cfg   config.Config
	Store *Store

	// Jobs is the number of grid points worked on at once. The per-encode
	// thread count stays fixed at cfg.Encode.Threads whatever this is, so a
	// Phase 4 scaling number is never confounded by a varying thread pool.
	Jobs int

	// Force ignores cached records and redoes the work, for checking that a
	// cached number still reproduces.
	Force bool

	// Log receives one line per job. nil discards.
	Log io.Writer
}

// Stats summarizes a run. Every field is counted, not estimated.
type Stats struct {
	Jobs          int
	CacheHits     int
	Encoded       int
	Scored        int
	EncodeReused  int
	MezzExtracted int
	MezzReused    int

	EncodeSeconds  float64
	ScoreSeconds   float64
	MezzSeconds    float64
	WallSeconds    float64
	EncodedBytes   int64
	MezzanineBytes int64
}

func (r *Runner) logf(format string, a ...any) {
	if r.Log == nil {
		return
	}
	fmt.Fprintf(r.Log, format+"\n", a...)
}

// Run executes every job in the plan, reusing cached results, and writes the
// rolled-up index. It returns the records for the whole plan, cached or fresh,
// so a run that did no work still yields the same answer as one that did.
func (r *Runner) Run(ctx context.Context, p *Plan) ([]Record, Stats, error) {
	start := time.Now()
	var st Stats
	st.Jobs = len(p.Jobs)

	// Extractions run first and in order. They are large sequential reads of
	// one file, so doing them concurrently would contend on the same disk for
	// no gain, and every grid job depends on one of them.
	if err := r.extractAll(ctx, p, &st); err != nil {
		return nil, st, err
	}

	var (
		mu       sync.Mutex
		records  = make([]Record, len(p.Jobs))
		done     atomic.Int64
		firstErr error
		errOnce  sync.Once
	)

	workers := r.Jobs
	if workers < 1 {
		workers = 1
	}
	ch := make(chan int)
	var wg sync.WaitGroup
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				rec, js, err := r.one(runCtx, p, p.Jobs[i])
				n := done.Add(1)
				if err != nil {
					// Cancel the rest: continuing would spend hours producing
					// a partial grid whose gaps are easy to miss later.
					errOnce.Do(func() {
						firstErr = fmt.Errorf("%s: %w", p.Jobs[i].Label(), err)
						cancel()
					})
					return
				}
				mu.Lock()
				records[i] = *rec
				st.CacheHits += js.CacheHits
				st.Encoded += js.Encoded
				st.Scored += js.Scored
				st.EncodeReused += js.EncodeReused
				st.EncodeSeconds += js.EncodeSeconds
				st.ScoreSeconds += js.ScoreSeconds
				st.EncodedBytes += js.EncodedBytes
				mu.Unlock()

				status := "done"
				switch {
				case js.CacheHits > 0:
					status = "cached"
				case js.EncodeReused > 0:
					status = "rescored"
				}
				r.logf("[%4d/%4d] %-10s %s  %8.1f kbps  vmaf %6.2f",
					n, len(p.Jobs), status, p.Jobs[i].Label(), rec.BitrateKbps, rec.VMAFMean)
			}
		}()
	}
	for i := range p.Jobs {
		select {
		case ch <- i:
		case <-runCtx.Done():
		}
	}
	close(ch)
	wg.Wait()

	if firstErr != nil {
		return nil, st, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, st, err
	}

	SortRecords(records)
	st.WallSeconds = time.Since(start).Seconds()

	// Writing grid.json for a restricted run would publish a partial search
	// under the name the optimizer reads. The caller reports this.
	if p.Partial {
		return records, st, nil
	}

	idx := BuildIndex(p, r.Cfg, records)
	if err := WriteIndex(p.IndexPath, idx); err != nil {
		return nil, st, err
	}
	return records, st, nil
}

// jobStats is one job's contribution to the run totals.
type jobStats struct {
	CacheHits     int
	Encoded       int
	Scored        int
	EncodeReused  int
	EncodeSeconds float64
	ScoreSeconds  float64
	EncodedBytes  int64
}

// one executes a single grid point.
func (r *Runner) one(ctx context.Context, p *Plan, j Job) (*Record, jobStats, error) {
	var js jobStats

	if !r.Force {
		if rec, ok, err := r.Store.Get(j.ScoreKey); err != nil {
			return nil, js, err
		} else if ok {
			js.CacheHits = 1
			return rec, js, nil
		}
	}

	// The encode is reusable independently of the score: changing the VMAF
	// model or the upscaler means re-scoring, not re-encoding.
	encRes, reused, err := r.EncodeOne(ctx, j)
	if err != nil {
		return nil, js, err
	}
	if reused {
		js.EncodeReused = 1
	} else {
		js.Encoded = 1
		js.EncodeSeconds = encRes.WallSeconds
	}
	js.EncodedBytes = encRes.Bytes

	rec, scoreSeconds, err := r.ScoreOne(ctx, p, j, encRes)
	if err != nil {
		return nil, js, err
	}
	js.Scored = 1
	js.ScoreSeconds = scoreSeconds
	return rec, js, nil
}

// EncodeOne produces the encode for one grid point, or reuses the one already
// on disk. It is exported because the Phase 4 worker runs exactly this, so the
// distributed path cannot drift from the single-machine path that produced the
// measurements in DESIGN.md.
//
// Returns whether the encode was reused rather than produced, since a reused
// encode contributes no wall time and must not be counted as if it did.
func (r *Runner) EncodeOne(ctx context.Context, j Job) (ffx.EncodeResult, bool, error) {
	return r.encodeOrReuse(ctx, j)
}

// ProbeEncode re-reads an encode already on disk and checks its geometry and
// frame count. A score job that did not do its own encode calls this: it is
// both how the worker learns the encode's size and a corruption check on an
// artifact written by another process.
func (r *Runner) ProbeEncode(ctx context.Context, j Job) (ffx.EncodeResult, bool, error) {
	return r.probeExistingEncode(ctx, j)
}

// ExtractOne produces one shot's lossless clip, or reports that a usable one is
// already there. Separated from extractAll so a worker can take a single
// extraction as a job.
func (r *Runner) ExtractOne(ctx context.Context, p *Plan, mz Shot) (reused bool, res ffx.EncodeResult, err error) {
	src := p.Manifest.Source
	if ok, err := r.mezzanineUsable(ctx, mz, src.Width, src.Height); err != nil {
		return false, res, err
	} else if ok {
		return true, res, nil
	}
	res, err = r.FFX.Extract(ctx, ffx.ExtractSpec{
		Input:      src.Path,
		Output:     mz.Path,
		StartFrame: mz.Shot.StartFrame,
		NumFrames:  mz.Shot.Frames,
		Codec:      MezzanineCodec,
		PixFmt:     src.PixFmt,
		FPSNum:     src.FPSNum,
		FPSDen:     src.FPSDen,
	})
	if err != nil {
		return false, res, fmt.Errorf("extract shot %d: %w", mz.Shot.Index, err)
	}
	if err := WriteMeta(mz.MetaPath(), MezzMeta{
		Schema:     MezzMetaSchema,
		Key:        mz.Key,
		ShotIndex:  mz.Shot.Index,
		StartFrame: mz.Shot.StartFrame,
		EndFrame:   mz.Shot.EndFrame,
		Frames:     res.Frames,
		Width:      res.Width,
		Height:     res.Height,
		Bytes:      res.Bytes,
		Codec:      MezzanineCodec,
	}); err != nil {
		return false, res, fmt.Errorf("record shot %d extraction: %w", mz.Shot.Index, err)
	}
	return false, res, nil
}

// ScoreOne scores an encode against its shot's lossless clip and writes the
// finished record to the store.
//
// encRes carries the encode's measured facts. When a different worker produced
// the encode, its wall time comes back through the queue rather than being
// re-measured or invented, so the encode-time totals in a distributed run mean
// the same thing as in a local one.
func (r *Runner) ScoreOne(ctx context.Context, p *Plan, j Job, encRes ffx.EncodeResult) (*Record, float64, error) {
	src := p.Manifest.Source

	vmafRes, err := r.FFX.VMAF(ctx, ffx.VMAFSpec{
		Distorted: j.EncodePath,
		// The per-shot lossless clip is the reference, and it starts at frame
		// zero, so no range selection is needed on it.
		Reference:    j.Mezz.Path,
		StartFrame:   0,
		NumFrames:    j.Shot.Frames,
		Width:        src.Width,
		Height:       src.Height,
		UpscaleFlags: r.Cfg.VMAF.UpscaleFlags,
		ModelPath:    r.Cfg.VMAF.ModelPath,
		Threads:      r.Cfg.VMAF.Threads,
		LogPath:      j.VMAFLogPath,
	})
	if err != nil {
		return nil, 0, err
	}

	fps := src.FPS()
	durationSec := 0.0
	if fps > 0 {
		durationSec = float64(j.Shot.Frames) / fps
	}

	rec := Record{
		Schema:     RecordSchema,
		ShotIndex:  j.Shot.Index,
		StartFrame: j.Shot.StartFrame,
		EndFrame:   j.Shot.EndFrame,
		Frames:     j.Shot.Frames,
		Fraction:   j.Point.Fraction,
		Width:      j.Point.Width,
		Height:     j.Point.Height,
		CRF:        j.Point.CRF,

		SourcePath:   src.Path,
		SourceSHA256: src.SHA256,
		SourceWidth:  src.Width,
		SourceHeight: src.Height,
		FPSNum:       src.FPSNum,
		FPSDen:       src.FPSDen,

		Bytes:         encRes.Bytes,
		EncodedFrames: encRes.Frames,
		DurationSec:   durationSec,
		EncodeSeconds: encRes.WallSeconds,
		EncodePath:    j.EncodePath,

		VMAFMean:     vmafRes.Mean,
		VMAFMin:      vmafRes.Min,
		VMAFMax:      vmafRes.Max,
		VMAFHarmonic: vmafRes.HarmonicMean,
		VMAFFrames:   vmafRes.Frames,
		ScoreSeconds: vmafRes.WallSeconds,
		VMAFLogPath:  j.VMAFLogPath,

		EncodeKey:       j.EncodeKey,
		ScoreKey:        j.ScoreKey,
		EncodeCanonical: j.Encode.Canonical(),
		ScoreCanonical:  j.Score.Canonical(),
		ToolVersions:    toolMap(p),
		EncodeCommand:   encRes.CommandLine,
		ScoreCommand:    vmafRes.CommandLine,
		CreatedAt:       time.Now().UTC(),
	}
	// Bitrate is derived from the shot's own frame count and frame rate rather
	// than from the container's duration, so a muxer's timestamp rounding
	// cannot shift a rate number.
	if durationSec > 0 {
		rec.BitrateKbps = float64(encRes.Bytes) * 8 / durationSec / 1000
	}

	if err := r.Store.Put(rec); err != nil {
		return nil, vmafRes.WallSeconds, err
	}
	return &rec, vmafRes.WallSeconds, nil
}

// encodeOrReuse returns facts about the encode at j.EncodePath, producing it if
// it is not already there. A pre-existing file is only trusted after its frame
// count and geometry are re-probed: the path contains a cache key, but a
// truncated file would still sit at that path if it were written non-atomically
// by some earlier version of this code.
func (r *Runner) encodeOrReuse(ctx context.Context, j Job) (ffx.EncodeResult, bool, error) {
	if !r.Force {
		if res, ok, err := r.probeExistingEncode(ctx, j); err != nil {
			return ffx.EncodeResult{}, false, err
		} else if ok {
			return res, true, nil
		}
	}
	res, err := r.FFX.Encode(ctx, ffx.EncodeSpec{
		Input:  j.Mezz.Path,
		Output: j.EncodePath,
		// The mezzanine is exactly this shot, so the whole file is encoded.
		StartFrame: 0,
		NumFrames:  j.Shot.Frames,
		Width:      j.Point.Width,
		Height:     j.Point.Height,
		CRF:        j.Point.CRF,
		Preset:     r.Cfg.Encode.Preset,
		Encoder:    r.Cfg.Encode.Encoder,
		PixFmt:     r.Cfg.Encode.PixFmt,
		Threads:    r.Cfg.Encode.Threads,
		SvtParms:   r.Cfg.Encode.GOPExtra,
		FPSNum:     j.Encode.FPSNum,
		FPSDen:     j.Encode.FPSDen,
	})
	return res, false, err
}

func (r *Runner) probeExistingEncode(ctx context.Context, j Job) (ffx.EncodeResult, bool, error) {
	fi, err := os.Stat(j.EncodePath)
	if errors.Is(err, os.ErrNotExist) {
		return ffx.EncodeResult{}, false, nil
	}
	if err != nil {
		return ffx.EncodeResult{}, false, err
	}
	info, err := r.FFX.Probe(ctx, j.EncodePath, true)
	if err != nil {
		// An unreadable file at a cache path is a corrupt artifact, not a miss.
		return ffx.EncodeResult{}, false, fmt.Errorf("cached encode %s is unreadable: %w", j.EncodePath, err)
	}
	if info.NumFrames != j.Shot.Frames || info.Width != j.Point.Width || info.Height != j.Point.Height {
		return ffx.EncodeResult{}, false, fmt.Errorf(
			"cached encode %s is %dx%d with %d frames, expected %dx%d with %d",
			j.EncodePath, info.Width, info.Height, info.NumFrames,
			j.Point.Width, j.Point.Height, j.Shot.Frames)
	}
	return ffx.EncodeResult{
		OutputPath: j.EncodePath,
		Bytes:      fi.Size(),
		Frames:     info.NumFrames,
		Width:      info.Width,
		Height:     info.Height,
		// Wall time is left at zero: this encode was not run now, and inventing
		// a number here would corrupt the measured encode-time totals.
		WallSeconds: 0,
		CommandLine: "(reused existing encode)",
	}, true, nil
}

// extractAll produces each shot's lossless clip, reusing one already on disk
// whose frame count and geometry check out.
func (r *Runner) extractAll(ctx context.Context, p *Plan, st *Stats) error {
	for i, mz := range p.Mezzanines {
		if err := ctx.Err(); err != nil {
			return err
		}
		reused, res, err := r.ExtractOne(ctx, p, mz)
		if err != nil {
			return err
		}
		if reused {
			if fi, err := os.Stat(mz.Path); err == nil {
				st.MezzanineBytes += fi.Size()
			}
			st.MezzReused++
			continue
		}
		st.MezzExtracted++
		st.MezzSeconds += res.WallSeconds
		st.MezzanineBytes += res.Bytes
		r.logf("[mezz %2d/%2d] shot %03d frames %d-%d  %.1fs  %.1f MiB",
			i+1, len(p.Mezzanines), mz.Shot.Index, mz.Shot.StartFrame, mz.Shot.EndFrame-1,
			res.WallSeconds, float64(res.Bytes)/(1<<20))
	}
	return nil
}

// mezzanineUsable reports whether the clip already on disk can be reused.
//
// The frame count is read from the container rather than by decoding. A full
// -count_frames pass over 28 lossless clips costs about 80 seconds, which is
// most of the wall time of an otherwise fully cached rerun, and it re-checks
// something already established: Extract counts frames by decoding and only
// then renames the file into place, so a file at this path has already passed
// that check. The container's own count is therefore a cross-check on a file
// this project wrote, not the primary guarantee. If the container reports no
// count at all, the expensive count is still run rather than skipped.
func (r *Runner) mezzanineUsable(ctx context.Context, mz Shot, w, h int) (bool, error) {
	fi, err := os.Stat(mz.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	// The sidecar carries the frame count that was verified by decoding when
	// this clip was produced. See MezzMeta for why it is not re-derived here.
	if meta, ok, err := ReadMeta(mz.MetaPath()); err != nil {
		return false, err
	} else if ok {
		if meta.Matches(mz, w, h, fi.Size()) {
			return true, nil
		}
		return false, fmt.Errorf(
			"existing mezzanine %s does not match what shot %d needs: recorded %d frames of %dx%d at %d bytes, expected %d frames of %dx%d at %d bytes",
			mz.Path, mz.Shot.Index, meta.Frames, meta.Width, meta.Height, meta.Bytes,
			mz.Shot.Frames, w, h, fi.Size())
	}
	// No sidecar: count the frames by decoding rather than assume.
	info, err := r.FFX.Probe(ctx, mz.Path, true)
	if err != nil {
		return false, fmt.Errorf("existing mezzanine %s is unreadable: %w", mz.Path, err)
	}
	if info.NumFrames != mz.Shot.Frames {
		return false, fmt.Errorf("existing mezzanine %s has %d frames, shot %d has %d",
			mz.Path, info.NumFrames, mz.Shot.Index, mz.Shot.Frames)
	}
	if info.Width != w || info.Height != h {
		return false, fmt.Errorf("existing mezzanine %s is %dx%d, source is %dx%d",
			mz.Path, info.Width, info.Height, w, h)
	}
	// Record what was just verified, so a clip that predates the sidecar pays
	// the decoding pass once rather than on every run.
	if err := WriteMeta(mz.MetaPath(), MezzMeta{
		Schema:     MezzMetaSchema,
		Key:        mz.Key,
		ShotIndex:  mz.Shot.Index,
		StartFrame: mz.Shot.StartFrame,
		EndFrame:   mz.Shot.EndFrame,
		Frames:     info.NumFrames,
		Width:      info.Width,
		Height:     info.Height,
		Bytes:      fi.Size(),
		Codec:      MezzanineCodec,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// BuildIndex assembles the rolled-up grid.json contents from a plan and the
// records of a finished search.
//
// Exported because the Phase 4 optimize worker writes the same file from
// records gathered off the queue. Having one constructor is what keeps a
// distributed grid.json byte-identical to a single-machine one, which is how
// Phase 4's acceptance check is able to be a file comparison.
func BuildIndex(p *Plan, cfg config.Config, records []Record) Index {
	return Index{
		Schema:       IndexSchema,
		Manifest:     p.ManifestPath,
		SourcePath:   p.Manifest.Source.Path,
		SourceSHA256: p.Manifest.Source.SHA256,
		SourceWidth:  p.Manifest.Source.Width,
		SourceHeight: p.Manifest.Source.Height,
		FPSNum:       p.Manifest.Source.FPSNum,
		FPSDen:       p.Manifest.Source.FPSDen,
		Shots:        len(p.Manifest.Shots),
		GridPoints:   len(p.Points),
		EncodeKey:    cfg.EncodeKey(),
		ToolVersions: toolMap(p),
		Records:      records,
	}
}

func toolMap(p *Plan) map[string]string {
	return map[string]string{
		"ffmpeg":    p.Tools.FFmpeg,
		"svt_av1":   p.Tools.SvtAv1,
		"libvmaf":   p.Tools.Libvmaf,
		"libraries": p.Tools.Libraries,
	}
}
