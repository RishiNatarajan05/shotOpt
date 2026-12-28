package opt

import (
	"fmt"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
)

// BuildSelection turns a finished grid index into a Selection: the per-shot
// choice at the requested target, plus the two baseline curves and the
// per-shot curve that BD-rate is computed from.
//
// This exists so the `optimize` command and the Phase 4 optimize worker run
// identical code. Phase 4's acceptance is that a distributed run produces the
// same selection as a single-machine one, and that comparison would mean very
// little if the two were computed by two copies of this logic.
func BuildSelection(idx *grid.Index, cfg config.Config, indexPath string, kind TargetKind, target float64) (Selection, error) {
	var sel Selection
	if idx == nil {
		return sel, fmt.Errorf("nil grid index")
	}
	shots, err := FromRecords(idx.Records, idx.GridPoints)
	if err != nil {
		return sel, err
	}
	fps := float64(idx.FPSNum) / float64(idx.FPSDen)

	res, err := Solve(shots, kind, target, fps, cfg.Opt.BisectIterations, cfg.Opt.Tolerance)
	if err != nil {
		return sel, err
	}
	ladder, err := FixedLadder(shots, cfg, idx.SourceWidth, idx.SourceHeight, fps)
	if err != nil {
		return sel, err
	}
	perTitle, err := PerTitle(shots, cfg, idx.SourceWidth, idx.SourceHeight, fps)
	if err != nil {
		return sel, err
	}
	perShot, err := PerShotAchievable(shots, fps)
	if err != nil {
		return sel, err
	}
	// The quality sweep is kept as reported operating points, not as the
	// curve: each entry says how close the search got to a requested target,
	// which is the duality gap in the units a user asked in.
	_, sweep, err := PerShot(shots, cfg, fps)
	if err != nil {
		return sel, err
	}

	rungs := make([]string, 0, len(cfg.Ladder.Rungs))
	for _, r := range cfg.Ladder.Rungs {
		rungs = append(rungs, fmt.Sprintf("%.4f of source at crf %d", r.Fraction, r.CRF))
	}

	return Selection{
		Schema:       SelectionSchema,
		GridIndex:    indexPath,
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
		Curves:       []Curve{ladder, perTitle, perShot},
		Ladder:       rungs,
		Sweep:        sweep,
		EncodeKey:    idx.EncodeKey,
		Tools:        idx.ToolVersions,
	}, nil
}

// Shots is the hull-reduced candidate set, exposed for callers that want the
// reduction statistics without redoing the work.
func Shots(idx *grid.Index) ([]ShotCandidates, error) {
	return FromRecords(idx.Records, idx.GridPoints)
}
