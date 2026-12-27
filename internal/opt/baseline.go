package opt

import (
	"fmt"
	"math"
	"sort"

	"github.com/RishiNatarajan05/shotopt/internal/config"
)

// OperatingPoint is one (rate, quality) pair on a method's curve.
type OperatingPoint struct {
	Label       string  `json:"label"`
	BitrateKbps float64 `json:"bitrate_kbps"`
	MeanVMAF    float64 `json:"mean_vmaf"`
	TotalBits   float64 `json:"total_bits"`

	// Target and Achieved are set for the per-shot curve, where each point
	// comes from aiming at a quality target and landing somewhere near it.
	Target   float64 `json:"target,omitempty"`
	Feasible bool    `json:"feasible"`
}

// Curve is one method's rate-quality curve, sorted by increasing rate.
type Curve struct {
	Method string           `json:"method"`
	Note   string           `json:"note"`
	Points []OperatingPoint `json:"points"`
}

// wholeVideoPoint applies one (height, CRF) setting to every shot and totals
// the result. This is what "one setting for the whole video" means in a
// per-shot world: the same encode parameters everywhere, measured by summing
// the per-shot measurements that already exist.
func wholeVideoPoint(shots []ShotCandidates, height, crf int, fps float64, label string) (OperatingPoint, error) {
	var bits, weighted float64
	var frames int
	for _, sh := range shots {
		var hit *Candidate
		for i := range sh.All {
			if sh.All[i].Height == height && sh.All[i].CRF == crf {
				hit = &sh.All[i]
				break
			}
		}
		if hit == nil {
			return OperatingPoint{}, fmt.Errorf("shot %d was never measured at %dp crf %d", sh.ShotIndex, height, crf)
		}
		bits += hit.Bits
		weighted += hit.WeightedQuality()
		frames += hit.Frames
	}
	if frames == 0 {
		return OperatingPoint{}, fmt.Errorf("no frames")
	}
	op := OperatingPoint{
		Label: label, TotalBits: bits,
		MeanVMAF: weighted / float64(frames), Feasible: true,
	}
	if fps > 0 {
		op.BitrateKbps = bits / (float64(frames) / fps) / 1000
	}
	return op, nil
}

// FixedLadder is the content-independent baseline: a list of rungs decided in
// advance, each rung applied to the whole video.
//
// This is the weakest of the three methods by construction, and that is the
// point: it is what a pipeline does when it does not look at the content at
// all. Which CRF sits on which rung is a judgment call (see config.Ladder);
// BD-rate against this baseline is sensitive to it, which is why the rungs are
// reported alongside the number and why the per-title comparison matters more.
func FixedLadder(shots []ShotCandidates, cfg config.Config, srcW, srcH int, fps float64) (Curve, error) {
	curve := Curve{
		Method: "fixed-ladder",
		Note:   "one (resolution, CRF) rung per operating point, chosen in advance without reference to the content",
	}
	grid, err := cfg.ResolveGrid(srcW, srcH)
	if err != nil {
		return curve, err
	}
	for _, rung := range cfg.Ladder.Rungs {
		height := 0
		for _, g := range grid {
			if g.Fraction == rung.Fraction {
				height = g.Height
				break
			}
		}
		if height == 0 {
			return curve, fmt.Errorf("ladder rung at fraction %g is not in the measured grid", rung.Fraction)
		}
		op, err := wholeVideoPoint(shots, height, rung.CRF, fps,
			fmt.Sprintf("%dp crf %d", height, rung.CRF))
		if err != nil {
			return curve, fmt.Errorf("ladder rung %g: %w", rung.Fraction, err)
		}
		curve.Points = append(curve.Points, op)
	}
	sortCurve(&curve)
	return curve, nil
}

// PerTitle is the stronger baseline: still one setting for the whole video,
// but the best such setting for this particular content at each rate.
//
// Its curve is the upper convex hull of every whole-video point, so it cannot
// be beaten by any single fixed setting. The difference between it and the
// per-shot curve is therefore attributable to per-shot adaptation alone, with
// no credit for simply having measured the content -- which is why it is the
// comparison this project leans on.
func PerTitle(shots []ShotCandidates, cfg config.Config, srcW, srcH int, fps float64) (Curve, error) {
	curve := Curve{
		Method: "per-title",
		Note:   "the best single (resolution, CRF) for this whole video at each rate: the upper hull of all whole-video points",
	}
	grid, err := cfg.ResolveGrid(srcW, srcH)
	if err != nil {
		return curve, err
	}
	var all []Candidate
	for _, g := range grid {
		op, err := wholeVideoPoint(shots, g.Height, g.CRF, fps, fmt.Sprintf("%dp crf %d", g.Height, g.CRF))
		if err != nil {
			return curve, err
		}
		all = append(all, Candidate{
			Bits: op.TotalBits, Quality: op.MeanVMAF, Frames: 1,
			Height: g.Height, CRF: g.CRF, Fraction: g.Fraction,
		})
	}
	sortCandidates(all)
	for _, c := range UpperHull(all) {
		op := OperatingPoint{
			Label:     fmt.Sprintf("%dp crf %d", c.Height, c.CRF),
			TotalBits: c.Bits, MeanVMAF: c.Quality, Feasible: true,
		}
		if fps > 0 {
			var frames int
			for _, sh := range shots {
				frames += sh.Frames
			}
			op.BitrateKbps = c.Bits / (float64(frames) / fps) / 1000
		}
		curve.Points = append(curve.Points, op)
	}
	sortCurve(&curve)
	return curve, nil
}

// PerShot sweeps quality targets and runs the Lagrangian search at each,
// producing this project's own curve.
func PerShot(shots []ShotCandidates, cfg config.Config, fps float64) (Curve, []Result, error) {
	curve := Curve{
		Method: "per-shot",
		Note:   "one Lagrange multiplier across all shots per operating point; each shot free to use its own resolution and CRF",
	}
	var results []Result
	for _, target := range cfg.Opt.SweepVMAF {
		res, err := Solve(shots, TargetVMAF, target, fps, cfg.Opt.BisectIterations, cfg.Opt.Tolerance)
		if err != nil {
			return curve, nil, err
		}
		results = append(results, res)
		if !res.Feasible {
			// A target the grid cannot reach is reported, not plotted: putting
			// it on the curve would claim a quality the encodes never achieved.
			continue
		}
		curve.Points = append(curve.Points, OperatingPoint{
			Label:       fmt.Sprintf("target vmaf %.0f", target),
			BitrateKbps: res.Solution.BitrateKbps,
			MeanVMAF:    res.Solution.MeanVMAF,
			TotalBits:   res.Solution.TotalBits,
			Target:      target,
			Feasible:    true,
		})
	}
	sortCurve(&curve)
	return curve, results, nil
}

// sortCurve orders points by rate and drops exact duplicates, which arise when
// two quality targets land on the same hull vertex.
func sortCurve(c *Curve) {
	sort.Slice(c.Points, func(i, j int) bool {
		if c.Points[i].TotalBits != c.Points[j].TotalBits {
			return c.Points[i].TotalBits < c.Points[j].TotalBits
		}
		return c.Points[i].MeanVMAF < c.Points[j].MeanVMAF
	})
	out := c.Points[:0]
	for i, p := range c.Points {
		if i > 0 && p.TotalBits == c.Points[i-1].TotalBits && p.MeanVMAF == c.Points[i-1].MeanVMAF {
			continue
		}
		out = append(out, p)
	}
	c.Points = out
}

// QualityOverlap is the quality range two curves share. BD-rate outside it
// would be extrapolation dressed up as measurement, so it is computed here and
// carried into the report rather than left implicit.
func QualityOverlap(a, b Curve) (lo, hi float64, ok bool) {
	if len(a.Points) == 0 || len(b.Points) == 0 {
		return 0, 0, false
	}
	aLo, aHi := math.Inf(1), math.Inf(-1)
	for _, p := range a.Points {
		aLo, aHi = math.Min(aLo, p.MeanVMAF), math.Max(aHi, p.MeanVMAF)
	}
	bLo, bHi := math.Inf(1), math.Inf(-1)
	for _, p := range b.Points {
		bLo, bHi = math.Min(bLo, p.MeanVMAF), math.Max(bHi, p.MeanVMAF)
	}
	lo, hi = math.Max(aLo, bLo), math.Min(aHi, bHi)
	return lo, hi, hi > lo
}

// Breakpoints returns every multiplier at which some shot changes its choice.
//
// Between two adjacent hull vertices of one shot, the multiplier at which the
// two are worth the same is the weighted slope between them. Below it the
// dearer vertex wins, above it the cheaper one. Collecting these across all
// shots gives the complete list of multipliers at which the overall selection
// can change; between consecutive breakpoints the selection is constant.
//
// This is what makes the per-shot curve exact rather than sampled. A sweep of
// arbitrary quality targets produces whatever points the targets happen to
// land near, and comparing such a curve against a baseline mixes the method's
// real performance with the duality gap at those particular targets.
func Breakpoints(shots []ShotCandidates) []float64 {
	var out []float64
	for _, sh := range shots {
		f := float64(sh.Frames)
		for i := 1; i < len(sh.Hull); i++ {
			a, b := sh.Hull[i-1], sh.Hull[i]
			if db := b.Bits - a.Bits; db > 0 {
				out = append(out, (b.Quality-a.Quality)*f/db)
			}
		}
	}
	sort.Float64s(out)
	return out
}

// PerShotAchievable is the exact rate-quality curve the per-shot method can
// reach: the solution at every distinct multiplier, with duplicates removed.
//
// Each point is a real selection of real measured encodes, so every rate and
// quality on this curve is achievable by actually packaging that selection.
// Nothing is interpolated here; interpolation happens only inside BD-rate,
// and only between these measured points.
func PerShotAchievable(shots []ShotCandidates, fps float64) (Curve, error) {
	curve := Curve{
		Method: "per-shot",
		Note:   "every selection the Lagrangian method can reach: one multiplier across all shots, each shot free to use its own resolution and CRF",
	}
	bps := Breakpoints(shots)
	if len(bps) == 0 {
		return curve, fmt.Errorf("no breakpoints; every shot offers a single option")
	}

	// Evaluate on both sides of every breakpoint. Exactly at one, two vertices
	// tie and the tie-break picks the cheaper; sampling just below it is what
	// surfaces the dearer selection as its own operating point.
	lambdas := make([]float64, 0, 2*len(bps)+2)
	lambdas = append(lambdas, 0)
	for i, b := range bps {
		lambdas = append(lambdas, b)
		var next float64
		if i+1 < len(bps) {
			next = (b + bps[i+1]) / 2
		} else {
			next = b * 2
		}
		if next > b {
			lambdas = append(lambdas, next)
		}
	}

	seen := map[float64]bool{}
	for _, lambda := range lambdas {
		s, err := Select(shots, lambda, fps)
		if err != nil {
			return curve, err
		}
		if seen[s.TotalBits] {
			continue
		}
		seen[s.TotalBits] = true
		curve.Points = append(curve.Points, OperatingPoint{
			Label:       fmt.Sprintf("lambda %.6g", lambda),
			BitrateKbps: s.BitrateKbps,
			MeanVMAF:    s.MeanVMAF,
			TotalBits:   s.TotalBits,
			Feasible:    true,
		})
	}
	sortCurve(&curve)
	return curve, nil
}
