package grid

import (
	"fmt"
	"path/filepath"

	"github.com/RishiNatarajan05/shotopt/internal/cache"
	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/shots"
	"github.com/RishiNatarajan05/shotopt/internal/toolver"
)

// keyChars is how much of a key goes into a filename: enough that a collision
// is not a practical concern, short enough that paths stay readable. The full
// key is always stored inside the record.
const keyChars = 12

// MezzanineCodec is the lossless intermediate every shot is extracted to.
// FFV1 is lossless and widely supported, so the per-shot reference is bit-exact
// with the source and VMAF scores are unaffected by the extraction.
const MezzanineCodec = "ffv1"

// Shot is one shot's extraction unit: the lossless clip every grid point for
// that shot reads, both as the encoder's input and as VMAF's reference.
//
// Without it each of the 24 grid points for a shot would decode the whole
// multi-gigabyte lossless source from frame zero twice, once to encode and
// once to score, so the search would spend most of its time seeking. Extracting
// once per shot makes that cost linear in shots rather than in grid points, and
// it produces exactly the per-shot input artifact Phase 4's workers need.
type Shot struct {
	Shot shots.Shot
	Key  string
	Path string
}

// Job is one (shot, resolution, CRF) point, with its cache keys and output
// paths already derived. Planning is pure: it touches no files, so the job list
// can be printed, counted or diffed without running anything.
type Job struct {
	Shot  shots.Shot
	Point config.GridPoint
	Mezz  Shot

	Encode cache.Encode
	Score  cache.Score

	EncodeKey   string
	ScoreKey    string
	EncodePath  string
	VMAFLogPath string
}

// Label names a job in logs: shot, resolution and CRF.
func (j Job) Label() string {
	return fmt.Sprintf("shot %03d %dx%d crf %d", j.Shot.Index, j.Point.Width, j.Point.Height, j.Point.CRF)
}

// Plan is the full search for one source: the per-shot extractions and every
// grid job, in a deterministic order.
type Plan struct {
	Manifest   *shots.Manifest
	Tools      toolver.Versions
	Points     []config.GridPoint
	Mezzanines []Shot
	Jobs       []Job

	ManifestPath string

	// Partial is set when the plan covers only some shots, so the runner knows
	// not to write a grid index that would look like a finished search.
	Partial bool

	MezzDir      string
	EncodeDir    string
	VMAFDir      string
	RecordDir    string
	IndexPath    string
	ArtifactRoot string
}

// NewPlan enumerates the search. It fails rather than guessing if the manifest
// is missing the source hash, since every cache key depends on it.
func NewPlan(cfg config.Config, m *shots.Manifest, tools toolver.Versions, artifactRoot string) (*Plan, error) {
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("shot manifest: %w", err)
	}
	if m.Source.SHA256 == "" {
		return nil, fmt.Errorf("shot manifest has no source sha256; cache keys would not identify the content")
	}
	points, err := cfg.ResolveGrid(m.Source.Width, m.Source.Height)
	if err != nil {
		return nil, err
	}

	p := &Plan{
		Manifest:     m,
		Tools:        tools,
		Points:       points,
		ArtifactRoot: artifactRoot,
		MezzDir:      filepath.Join(artifactRoot, "mezz"),
		EncodeDir:    filepath.Join(artifactRoot, "encodes"),
		VMAFDir:      filepath.Join(artifactRoot, "vmaf"),
		RecordDir:    filepath.Join(artifactRoot, "grid"),
		IndexPath:    filepath.Join(artifactRoot, "grid.json"),
	}

	tk := tools.Key()
	for _, sh := range m.Shots {
		mz := cache.Mezzanine{
			SourceSHA256: m.Source.SHA256,
			StartFrame:   sh.StartFrame,
			EndFrame:     sh.EndFrame,
			Codec:        MezzanineCodec,
			Tools:        tk,
		}
		mzKey := mz.Key()
		mezz := Shot{
			Shot: sh,
			Key:  mzKey,
			Path: filepath.Join(p.MezzDir, fmt.Sprintf("shot_%03d_%s.mkv", sh.Index, cache.Short(mzKey, keyChars))),
		}
		p.Mezzanines = append(p.Mezzanines, mezz)

		for _, pt := range points {
			enc := cache.Encode{
				SourceSHA256: m.Source.SHA256,
				StartFrame:   sh.StartFrame,
				EndFrame:     sh.EndFrame,
				Width:        pt.Width,
				Height:       pt.Height,
				CRF:          pt.CRF,
				Preset:       cfg.Encode.Preset,
				Encoder:      cfg.Encode.Encoder,
				PixFmt:       cfg.Encode.PixFmt,
				Threads:      cfg.Encode.Threads,
				SvtParms:     cfg.Encode.GOPExtra,
				FPSNum:       m.Source.FPSNum,
				FPSDen:       m.Source.FPSDen,
				Tools:        tk,
			}
			encKey := enc.Key()
			sc := cache.Score{
				EncodeKey:    encKey,
				SourceSHA256: m.Source.SHA256,
				StartFrame:   sh.StartFrame,
				EndFrame:     sh.EndFrame,
				RefWidth:     m.Source.Width,
				RefHeight:    m.Source.Height,
				UpscaleFlags: cfg.VMAF.UpscaleFlags,
				ModelPath:    cfg.VMAF.ModelPath,
			}
			scKey := sc.Key()

			shotDir := fmt.Sprintf("shot_%03d", sh.Index)
			p.Jobs = append(p.Jobs, Job{
				Shot:   sh,
				Point:  pt,
				Mezz:   mezz,
				Encode: enc,
				Score:  sc,

				EncodeKey:   encKey,
				ScoreKey:    scKey,
				EncodePath:  filepath.Join(p.EncodeDir, shotDir, fmt.Sprintf("%s_%s.mkv", pt.Label(), cache.Short(encKey, keyChars))),
				VMAFLogPath: filepath.Join(p.VMAFDir, shotDir, fmt.Sprintf("%s_%s.json", pt.Label(), cache.Short(scKey, keyChars))),
			})
		}
	}
	return p, nil
}

// TotalFrames is the number of source frames the search will encode, summed
// over every grid point. It is the honest unit of search cost, and what the
// README's "total compute cost of the search" is reported against.
func (p *Plan) TotalFrames() int {
	return p.Manifest.TotalFrames() * len(p.Points)
}

// Restrict narrows a plan to the named shot indices, keeping only those shots'
// extractions and grid jobs. It exists so the cost of the full search can be
// measured on a sample rather than estimated, and so a single suspect shot can
// be re-run without touching the rest.
//
// A restricted plan does not write the index: a partial grid.json would look
// like a completed search to anything reading it later.
func (p *Plan) Restrict(indices []int) error {
	keep := make(map[int]bool, len(indices))
	known := make(map[int]bool, len(p.Manifest.Shots))
	for _, s := range p.Manifest.Shots {
		known[s.Index] = true
	}
	for _, i := range indices {
		if !known[i] {
			return fmt.Errorf("shot %d is not in the manifest (it has %d shots)", i, len(p.Manifest.Shots))
		}
		keep[i] = true
	}
	if len(keep) == 0 {
		return fmt.Errorf("no shots selected")
	}

	jobs := p.Jobs[:0:0]
	for _, j := range p.Jobs {
		if keep[j.Shot.Index] {
			jobs = append(jobs, j)
		}
	}
	mezz := p.Mezzanines[:0:0]
	for _, m := range p.Mezzanines {
		if keep[m.Shot.Index] {
			mezz = append(mezz, m)
		}
	}
	p.Jobs, p.Mezzanines, p.Partial = jobs, mezz, true
	return nil
}
