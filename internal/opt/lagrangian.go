package opt

import (
	"fmt"
	"math"
)

// Solution is one complete choice of encode per shot, with what it costs and
// what it scores. Every figure is derived from measured records; nothing here
// is modelled or interpolated.
type Solution struct {
	// Lambda is the Lagrange multiplier that produced this choice: quality
	// points gained per bit spent, at the margin. A larger lambda values bits
	// more highly and so buys less quality.
	Lambda float64 `json:"lambda"`

	Picks []Candidate `json:"picks"`

	TotalBits   float64 `json:"total_bits"`
	TotalFrames int     `json:"total_frames"`

	// MeanVMAF is the frame-weighted mean of the per-shot VMAF means. This is
	// exact, not an approximation: libvmaf's mean is the arithmetic mean over
	// frames, so weighting per-shot means by frame count reproduces the mean
	// over every frame of the video.
	MeanVMAF    float64 `json:"mean_vmaf"`
	BitrateKbps float64 `json:"bitrate_kbps"`
}

// Select picks the best candidate for each shot at a given multiplier.
//
// The objective is separable: maximising
//
//	sum_i [ frames_i * vmaf_i  -  lambda * bits_i ]
//
// over all combinations is the same as maximising each shot's own term, which
// is why one number can coordinate every shot without any joint search. That
// separability is the whole reason this scales.
//
// Only hull vertices are considered. An interior point is below the line
// joining two hull points, so it loses to one of them at every lambda; no
// multiplier can select it. See DESIGN.md on the duality gap.
//
// Ties are broken toward fewer bits, then toward the taller encode. A tie
// happens whenever lambda equals the exact slope between two adjacent hull
// vertices, which is not a rare edge case here: bisection converges onto those
// slopes. Without a fixed rule the same target would select differently from
// run to run.
func Select(shots []ShotCandidates, lambda float64, fps float64) (Solution, error) {
	if len(shots) == 0 {
		return Solution{}, fmt.Errorf("no shots to optimize")
	}
	sol := Solution{Lambda: lambda, Picks: make([]Candidate, 0, len(shots))}
	var weighted float64

	for _, sh := range shots {
		if len(sh.Hull) == 0 {
			return Solution{}, fmt.Errorf("shot %d has no candidates", sh.ShotIndex)
		}
		best := sh.Hull[0]
		bestJ := best.WeightedQuality() - lambda*best.Bits
		for _, c := range sh.Hull[1:] {
			j := c.WeightedQuality() - lambda*c.Bits
			switch {
			case j > bestJ:
				best, bestJ = c, j
			case j == bestJ:
				if c.Bits < best.Bits || (c.Bits == best.Bits && c.Height > best.Height) {
					best = c
				}
			}
		}
		sol.Picks = append(sol.Picks, best)
		sol.TotalBits += best.Bits
		sol.TotalFrames += best.Frames
		weighted += best.WeightedQuality()
	}

	if sol.TotalFrames > 0 {
		sol.MeanVMAF = weighted / float64(sol.TotalFrames)
	}
	if fps > 0 && sol.TotalFrames > 0 {
		sol.BitrateKbps = sol.TotalBits / (float64(sol.TotalFrames) / fps) / 1000
	}
	return sol, nil
}

// Bracket returns multipliers that span the whole useful range: lo selects the
// highest-quality option for every shot, hi the cheapest.
//
// hi is found by doubling until the selection stops changing, rather than by
// picking a large constant. The right magnitude depends on the units of bits
// and quality in the data, and a constant that happens to work on one source
// would silently clip the search on another.
func Bracket(shots []ShotCandidates, fps float64) (lo, hi float64, err error) {
	minBits := 0.0
	for _, sh := range shots {
		if len(sh.Hull) == 0 {
			return 0, 0, fmt.Errorf("shot %d has no candidates", sh.ShotIndex)
		}
		minBits += sh.Hull[0].Bits // hull is sorted cheapest first
	}
	hi = 1e-9
	for i := 0; i < 200; i++ {
		s, err := Select(shots, hi, fps)
		if err != nil {
			return 0, 0, err
		}
		if s.TotalBits <= minBits {
			return 0, hi, nil
		}
		hi *= 2
	}
	return 0, 0, fmt.Errorf("could not bracket the multiplier; the candidate set is not behaving monotonically")
}

// TargetKind says which quantity a search is aiming at.
type TargetKind string

const (
	// TargetVMAF asks for the cheapest selection whose frame-weighted mean
	// VMAF is at least the target.
	TargetVMAF TargetKind = "vmaf"
	// TargetBitrate asks for the best-quality selection whose average bitrate
	// is at most the target.
	TargetBitrate TargetKind = "bitrate"
)

// Result is a completed search: the solution, and an honest account of how
// close to the requested target it actually landed.
type Result struct {
	Kind   TargetKind `json:"kind"`
	Target float64    `json:"target"`

	Solution Solution `json:"solution"`

	// Achieved is the value of the targeted quantity in Solution.
	Achieved float64 `json:"achieved"`
	// Feasible is false when no selection can meet the target at all: the
	// target is above the best quality the grid offers, or below the cheapest
	// selection's bitrate. The solution returned is then the closest the grid
	// can get, and saying so is better than reporting a number that silently
	// means something else.
	Feasible bool `json:"feasible"`
	// Gap is how far short of the target the achieved value falls, in the
	// target's own units. It is non-zero whenever the target lies between two
	// hull vertices, which no multiplier can reach.
	Gap float64 `json:"gap"`

	Iterations int `json:"iterations"`
}

// Solve finds the multiplier that comes closest to a target, by bisection.
//
// Both aggregate quantities are monotone in lambda -- raising it moves every
// shot toward cheaper, worse options, so total bits and mean VMAF can only
// fall. That monotonicity is what makes bisection valid rather than merely
// convenient, and TestAggregatesAreMonotoneInLambda checks it against the real
// measured grid instead of taking it on faith.
//
// The search always returns the *feasible* side of the crossing: a selection
// that meets or beats a quality target, or that stays within a bitrate budget.
// Returning the infeasible side would be cheaper or higher-scoring but would
// not answer the question asked.
func Solve(shots []ShotCandidates, kind TargetKind, target, fps float64, iterations int, tolerance float64) (Result, error) {
	if iterations < 1 {
		return Result{}, fmt.Errorf("iterations must be >= 1")
	}
	lo, hi, err := Bracket(shots, fps)
	if err != nil {
		return Result{}, err
	}
	res := Result{Kind: kind, Target: target}

	// value reports the targeted quantity, and met reports whether a solution
	// satisfies the target. Both are non-increasing in lambda.
	var value func(Solution) float64
	var met func(Solution) bool
	switch kind {
	case TargetVMAF:
		value = func(s Solution) float64 { return s.MeanVMAF }
		met = func(s Solution) bool { return s.MeanVMAF >= target-tolerance }
	case TargetBitrate:
		value = func(s Solution) float64 { return s.BitrateKbps }
		met = func(s Solution) bool { return s.BitrateKbps <= target+tolerance }
	default:
		return Result{}, fmt.Errorf("unknown target kind %q", kind)
	}

	best, err := Select(shots, lo, fps)
	if err != nil {
		return Result{}, err
	}
	cheapest, err := Select(shots, hi, fps)
	if err != nil {
		return Result{}, err
	}

	// A quality target above what the grid can reach, or a bitrate budget
	// below its cheapest selection, has no feasible answer at any multiplier.
	switch kind {
	case TargetVMAF:
		if !met(best) {
			res.Solution, res.Achieved, res.Feasible = best, value(best), false
			res.Gap = target - value(best)
			return res, nil
		}
	case TargetBitrate:
		if !met(cheapest) {
			res.Solution, res.Achieved, res.Feasible = cheapest, value(cheapest), false
			res.Gap = value(cheapest) - target
			return res, nil
		}
	}

	// Invariant: lo always satisfies the target, hi never does (for a quality
	// target), and the reverse for a budget. Bisection preserves it.
	feasible := best
	if kind == TargetBitrate {
		feasible = cheapest
		lo, hi = hi, lo
	}
	for i := 0; i < iterations; i++ {
		mid := (lo + hi) / 2
		if mid == lo || mid == hi { // float precision exhausted
			res.Iterations = i
			break
		}
		s, err := Select(shots, mid, fps)
		if err != nil {
			return Result{}, err
		}
		if met(s) {
			feasible, lo = s, mid
		} else {
			hi = mid
		}
		res.Iterations = i + 1
	}

	res.Solution = feasible
	res.Achieved = value(feasible)
	res.Feasible = true
	res.Gap = math.Abs(res.Achieved - target)
	return res, nil
}
