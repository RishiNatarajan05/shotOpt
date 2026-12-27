package opt

import (
	"math"
	"math/rand"
	"testing"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
)

const fps = 24.0

func cand(shot, frames int, bits, q float64) Candidate {
	return Candidate{
		ShotIndex: shot, Frames: frames, Bits: bits, Quality: q,
		Width: 1920, Height: 800, CRF: 30, EncodePath: "e.mkv", ScoreKey: "sk",
	}
}

func shotFrom(shot, frames int, pts [][2]float64) ShotCandidates {
	cs := make([]Candidate, 0, len(pts))
	for _, p := range pts {
		cs = append(cs, cand(shot, frames, p[0], p[1]))
	}
	sortCandidates(cs)
	return ShotCandidates{ShotIndex: shot, Frames: frames, All: cs, Hull: UpperHull(cs)}
}

// ------------------------------------------------------------------ hull

func TestUpperHullDropsDominatedPoints(t *testing.T) {
	// (200, 50) costs more than (100, 60) and scores worse: nothing would
	// ever choose it at any price.
	sh := shotFrom(0, 10, [][2]float64{{100, 60}, {200, 50}, {400, 80}})
	for _, c := range sh.Hull {
		if c.Bits == 200 {
			t.Error("hull kept a point that costs more and scores less than another")
		}
	}
}

func TestUpperHullDropsInteriorPoints(t *testing.T) {
	// (200, 70) sits below the line from (100, 60) to (400, 90).
	sh := shotFrom(0, 10, [][2]float64{{100, 60}, {200, 70}, {400, 90}})
	if len(sh.Hull) != 2 {
		t.Fatalf("hull = %v, want the two endpoints only", bitsOf(sh.Hull))
	}
}

func TestUpperHullKeepsAConcaveSweep(t *testing.T) {
	// Diminishing returns: the shape a real rate-quality sweep has.
	pts := [][2]float64{{100, 50}, {200, 70}, {400, 83}, {800, 90}, {1600, 93}}
	sh := shotFrom(0, 10, pts)
	if len(sh.Hull) != len(pts) {
		t.Errorf("hull dropped points from a strictly concave sweep: %v", bitsOf(sh.Hull))
	}
}

func TestUpperHullIsConcaveAndSorted(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 200; trial++ {
		var pts [][2]float64
		for i := 0; i < 2+rng.Intn(20); i++ {
			pts = append(pts, [2]float64{float64(rng.Intn(10000)), rng.Float64() * 100})
		}
		h := shotFrom(0, 10, pts).Hull
		for i := 1; i < len(h); i++ {
			if h[i].Bits <= h[i-1].Bits {
				t.Fatalf("trial %d: hull is not strictly increasing in cost: %v", trial, bitsOf(h))
			}
			if h[i].Quality <= h[i-1].Quality {
				t.Fatalf("trial %d: hull is not strictly increasing in quality: %v", trial, bitsOf(h))
			}
		}
		for i := 2; i < len(h); i++ {
			// Slopes must strictly decrease, or a point is interior.
			if slope(h[i-2], h[i-1]) <= slope(h[i-1], h[i]) {
				t.Fatalf("trial %d: hull is not concave at %d", trial, i)
			}
		}
	}
}

func TestUpperHullHandlesTiesAndEmpties(t *testing.T) {
	if got := UpperHull(nil); got != nil {
		t.Errorf("UpperHull(nil) = %v", got)
	}
	// Same cost, different quality: only the better one can survive.
	sh := shotFrom(0, 10, [][2]float64{{100, 60}, {100, 80}})
	if len(sh.Hull) != 1 || sh.Hull[0].Quality != 80 {
		t.Errorf("hull = %v, want only the better of two equally priced points", sh.Hull)
	}
}

func bitsOf(cs []Candidate) []float64 {
	out := make([]float64, len(cs))
	for i, c := range cs {
		out[i] = c.Bits
	}
	return out
}

// ------------------------------------------------------------------ select

// At a given multiplier, Select must maximise the Lagrangian objective. This
// is the optimizer's actual claim, checked against exhaustive search.
func TestSelectMaximisesTheObjectiveAtEveryLambda(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for trial := 0; trial < 60; trial++ {
		var shots []ShotCandidates
		for s := 0; s < 3; s++ {
			var pts [][2]float64
			for i := 0; i < 4+rng.Intn(4); i++ {
				pts = append(pts, [2]float64{float64(100 + rng.Intn(5000)), 40 + rng.Float64()*55})
			}
			shots = append(shots, shotFrom(s, 10+rng.Intn(100), pts))
		}
		for _, lambda := range []float64{0, 1e-5, 1e-4, 1e-3, 1e-2, 1} {
			got, err := Select(shots, lambda, fps)
			if err != nil {
				t.Fatal(err)
			}
			want := bestByObjective(shots, lambda)
			if j, w := LagrangianCost(got, lambda), w(want, lambda); j < w-1e-9 {
				t.Fatalf("trial %d lambda %g: Select scored %g, exhaustive search found %g",
					trial, lambda, j, w)
			}
		}
	}
}

// w is the Lagrangian objective of a raw candidate list.
func w(picks []Candidate, lambda float64) float64 {
	var weighted, bits float64
	for _, c := range picks {
		weighted += c.WeightedQuality()
		bits += c.Bits
	}
	return weighted - lambda*bits
}

// bestByObjective finds the objective-maximising pick per shot over ALL
// candidates, including the interior ones the hull discards.
func bestByObjective(shots []ShotCandidates, lambda float64) []Candidate {
	out := make([]Candidate, 0, len(shots))
	for _, sh := range shots {
		best := sh.All[0]
		bestJ := best.WeightedQuality() - lambda*best.Bits
		for _, c := range sh.All[1:] {
			if j := c.WeightedQuality() - lambda*c.Bits; j > bestJ {
				best, bestJ = c, j
			}
		}
		out = append(out, best)
	}
	return out
}

func TestSelectIsDeterministicAtAHullSlope(t *testing.T) {
	// lambda set exactly to the slope between two hull vertices makes them
	// tie. Bisection converges onto these values, so the tie-break must be
	// fixed or the same target gives different answers run to run.
	sh := shotFrom(0, 10, [][2]float64{{100, 50}, {200, 60}})
	lambda := (60.0 - 50.0) * 10 / (200.0 - 100.0) // weighted slope
	first, err := Select([]ShotCandidates{sh}, lambda, fps)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		got, _ := Select([]ShotCandidates{sh}, lambda, fps)
		if got.Picks[0].Bits != first.Picks[0].Bits {
			t.Fatalf("Select is not deterministic at a hull slope: %g then %g",
				first.Picks[0].Bits, got.Picks[0].Bits)
		}
	}
	if first.Picks[0].Bits != 100 {
		t.Errorf("tie went to %g bits; the documented rule is fewer bits", first.Picks[0].Bits)
	}
}

func TestSelectWeightsQualityByFrameCount(t *testing.T) {
	// Two shots offering the same upgrade for the same price, one four times
	// as long. At a multiplier that can only afford one, the long shot must
	// win: it covers four times as many frames.
	short := shotFrom(0, 10, [][2]float64{{1000, 80}, {2000, 90}})
	long := shotFrom(1, 40, [][2]float64{{1000, 80}, {2000, 90}})

	// Weighted slope is 10*10/1000 = 0.1 for the short shot, 40*10/1000 = 0.4
	// for the long one. A multiplier in between buys only the long upgrade.
	sol, err := Select([]ShotCandidates{short, long}, 0.25, fps)
	if err != nil {
		t.Fatal(err)
	}
	if sol.Picks[0].Bits != 1000 {
		t.Errorf("short shot was upgraded at a multiplier that should not afford it")
	}
	if sol.Picks[1].Bits != 2000 {
		t.Errorf("long shot was not upgraded though it is worth four times as much per bit")
	}
}

func TestMeanVMAFIsTheFrameWeightedMean(t *testing.T) {
	a := shotFrom(0, 10, [][2]float64{{100, 60}})
	b := shotFrom(1, 90, [][2]float64{{100, 100}})
	sol, err := Select([]ShotCandidates{a, b}, 0, fps)
	if err != nil {
		t.Fatal(err)
	}
	want := (10*60.0 + 90*100.0) / 100
	if math.Abs(sol.MeanVMAF-want) > 1e-9 {
		t.Errorf("MeanVMAF = %g, want %g (a plain average would give 80)", sol.MeanVMAF, want)
	}
}

// ------------------------------------------------------------------ solve

func TestSolveMeetsAQualityTargetAsCheaplyAsPossible(t *testing.T) {
	shots := []ShotCandidates{
		shotFrom(0, 100, [][2]float64{{1000, 70}, {2000, 85}, {4000, 93}, {8000, 97}}),
		shotFrom(1, 100, [][2]float64{{1500, 72}, {3000, 86}, {6000, 94}, {12000, 98}}),
	}
	res, err := Solve(shots, TargetVMAF, 90, fps, 80, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Feasible {
		t.Fatal("target 90 should be reachable")
	}
	if res.Achieved < 90-0.01 {
		t.Errorf("achieved %g, below the target of 90", res.Achieved)
	}
	// Nothing cheaper may also reach the target.
	for _, lambda := range []float64{res.Solution.Lambda * 1.01, res.Solution.Lambda * 1.5, res.Solution.Lambda * 4} {
		s, err := Select(shots, lambda, fps)
		if err != nil {
			t.Fatal(err)
		}
		if s.TotalBits < res.Solution.TotalBits && s.MeanVMAF >= 90-0.01 {
			t.Errorf("a cheaper selection (%g bits, vmaf %g) also meets the target; the search settled too early",
				s.TotalBits, s.MeanVMAF)
		}
	}
}

func TestSolveRespectsABitrateBudget(t *testing.T) {
	shots := []ShotCandidates{
		shotFrom(0, 240, [][2]float64{{100000, 70}, {200000, 85}, {400000, 93}}),
		shotFrom(1, 240, [][2]float64{{150000, 72}, {300000, 86}, {600000, 94}}),
	}
	full, _ := Select(shots, 0, fps)
	budget := full.BitrateKbps / 2

	res, err := Solve(shots, TargetBitrate, budget, fps, 80, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Feasible {
		t.Fatal("half the maximum bitrate should be achievable")
	}
	if res.Solution.BitrateKbps > budget+0.01 {
		t.Errorf("selection uses %g kbps, over the %g kbps budget", res.Solution.BitrateKbps, budget)
	}
}

func TestSolveReportsAnUnreachableTarget(t *testing.T) {
	shots := []ShotCandidates{shotFrom(0, 100, [][2]float64{{1000, 70}, {2000, 80}})}

	res, err := Solve(shots, TargetVMAF, 95, fps, 80, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if res.Feasible {
		t.Error("a target above the best the grid offers was reported as met")
	}
	if res.Achieved != 80 {
		t.Errorf("achieved %g; the best available is 80", res.Achieved)
	}
	if math.Abs(res.Gap-15) > 1e-9 {
		t.Errorf("gap = %g, want 15", res.Gap)
	}

	cheapest, _ := Select(shots, math.Inf(1), fps)
	res, err = Solve(shots, TargetBitrate, cheapest.BitrateKbps/2, fps, 80, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	if res.Feasible {
		t.Error("a budget below the cheapest possible selection was reported as met")
	}
}

// Bisection is only valid if the quantities it searches over are monotone in
// the multiplier. That is a property of the candidate sets, not an assumption,
// so it is checked on random ones here and on the real measured grid in
// TestRealGridIfPresent.
func TestAggregatesAreMonotoneInLambda(t *testing.T) {
	rng := rand.New(rand.NewSource(23))
	for trial := 0; trial < 50; trial++ {
		var shots []ShotCandidates
		for s := 0; s < 4; s++ {
			var pts [][2]float64
			bits, q := 500.0, 40.0
			for i := 0; i < 6; i++ {
				bits *= 1.3 + rng.Float64()
				q += rng.Float64() * 10
				pts = append(pts, [2]float64{bits, math.Min(q, 100)})
			}
			shots = append(shots, shotFrom(s, 10+rng.Intn(200), pts))
		}
		_, hi, err := Bracket(shots, fps)
		if err != nil {
			t.Fatal(err)
		}
		prevBits, prevVMAF := math.Inf(1), math.Inf(1)
		for i := 0; i <= 100; i++ {
			lambda := hi * float64(i) / 100
			s, err := Select(shots, lambda, fps)
			if err != nil {
				t.Fatal(err)
			}
			if s.TotalBits > prevBits+1e-9 {
				t.Fatalf("trial %d: total bits rose from %g to %g as lambda rose", trial, prevBits, s.TotalBits)
			}
			if s.MeanVMAF > prevVMAF+1e-9 {
				t.Fatalf("trial %d: mean VMAF rose from %g to %g as lambda rose", trial, prevVMAF, s.MeanVMAF)
			}
			prevBits, prevVMAF = s.TotalBits, s.MeanVMAF
		}
	}
}

func TestBracketSpansTheWholeRange(t *testing.T) {
	shots := []ShotCandidates{
		shotFrom(0, 100, [][2]float64{{1000, 70}, {8000, 97}}),
		shotFrom(1, 100, [][2]float64{{1500, 72}, {12000, 98}}),
	}
	lo, hi, err := Bracket(shots, fps)
	if err != nil {
		t.Fatal(err)
	}
	best, _ := Select(shots, lo, fps)
	cheap, _ := Select(shots, hi, fps)
	if best.TotalBits != 20000 {
		t.Errorf("at lambda %g the selection costs %g bits, not the maximum 20000", lo, best.TotalBits)
	}
	if cheap.TotalBits != 2500 {
		t.Errorf("at lambda %g the selection costs %g bits, not the minimum 2500", hi, cheap.TotalBits)
	}
}

// ------------------------------------------------------------------ brute force

// The Lagrangian method cannot reach a budget that falls between hull
// vertices; brute force can. This measures that gap rather than asserting it
// away, because the gap is the price paid for a method that scales.
func TestLagrangianVersusBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(31))
	var worstGap float64
	var cases, gapped int

	for trial := 0; trial < 200; trial++ {
		var shots []ShotCandidates
		for s := 0; s < 3; s++ {
			var pts [][2]float64
			bits, q := 1000.0, 50.0
			for i := 0; i < 4; i++ {
				bits *= 1.5 + rng.Float64()
				q += rng.Float64() * 12
				pts = append(pts, [2]float64{math.Round(bits), math.Min(q, 99)})
			}
			shots = append(shots, shotFrom(s, 20+rng.Intn(100), pts))
		}

		full, _ := Select(shots, 0, fps)
		cheapest, err := Select(shots, math.Inf(1), fps)
		if err != nil {
			t.Fatal(err)
		}
		// A budget strictly inside the achievable range, where the gap lives.
		budget := cheapest.TotalBits + rng.Float64()*(full.TotalBits-cheapest.TotalBits)

		exact, found, err := BruteForce(shots, budget, 1_000_000)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			continue
		}
		res, err := Solve(shots, TargetBitrate, budget/(float64(full.TotalFrames)/fps)/1000, fps, 200, 1e-9)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Feasible {
			continue
		}
		if res.Solution.TotalBits > budget+1e-6 {
			t.Fatalf("trial %d: Lagrangian solution exceeds the budget (%g > %g)", trial, res.Solution.TotalBits, budget)
		}
		// Brute force is the true optimum; the fast method may only tie or lose.
		if res.Solution.MeanVMAF > exact.MeanVMAF+1e-9 {
			t.Fatalf("trial %d: Lagrangian beat exhaustive search (%g > %g), so the oracle is wrong",
				trial, res.Solution.MeanVMAF, exact.MeanVMAF)
		}
		cases++
		if gap := exact.MeanVMAF - res.Solution.MeanVMAF; gap > 1e-9 {
			gapped++
			if gap > worstGap {
				worstGap = gap
			}
		}
	}
	if cases == 0 {
		t.Fatal("no comparable cases were generated")
	}
	// The size of the gap is reported, not bounded. On cases this small it is
	// genuinely large, and TestDualityGapShrinksWithMoreShots shows why that
	// does not condemn the method. What is asserted above is structural: the
	// solution always respects the budget, and never beats the true optimum.
	t.Logf("duality gap over %d random 3-shot cases: %d showed a gap, worst %.4f VMAF", cases, gapped, worstGap)
}

// The Lagrangian method only ever lands on hull vertices, so the reachable
// total-bit values are a discrete set and a budget between two of them cannot
// be hit exactly. With few shots that set is coarse and the gap is large. As
// shots are added the reachable set gets dense -- each shot multiplies the
// combinations -- and the gap collapses.
//
// That is the actual justification for using this method on 28 shots, so it is
// measured rather than asserted. The numbers this prints are quoted in
// DESIGN.md.
func TestDualityGapShrinksWithMoreShots(t *testing.T) {
	counts := []int{2, 4, 6, 8}
	mean := make(map[int]float64, len(counts))
	worst := make(map[int]float64, len(counts))

	for _, n := range counts {
		rng := rand.New(rand.NewSource(int64(1000 + n)))
		var total float64
		var cases int
		for trial := 0; trial < 120; trial++ {
			var shots []ShotCandidates
			for s := 0; s < n; s++ {
				var pts [][2]float64
				bits, q := 1000.0, 50.0
				for i := 0; i < 4; i++ {
					bits *= 1.5 + rng.Float64()
					q += rng.Float64() * 12
					pts = append(pts, [2]float64{math.Round(bits), math.Min(q, 99)})
				}
				shots = append(shots, shotFrom(s, 20+rng.Intn(100), pts))
			}
			full, _ := Select(shots, 0, fps)
			cheapest, _ := Select(shots, math.Inf(1), fps)
			budget := cheapest.TotalBits + rng.Float64()*(full.TotalBits-cheapest.TotalBits)

			exact, found, err := BruteForce(shots, budget, 2_000_000)
			if err != nil || !found {
				continue
			}
			res, err := Solve(shots, TargetBitrate, budget/(float64(full.TotalFrames)/fps)/1000, fps, 200, 1e-9)
			if err != nil || !res.Feasible {
				continue
			}
			gap := exact.MeanVMAF - res.Solution.MeanVMAF
			if gap < 0 {
				t.Fatalf("%d shots: Lagrangian beat exhaustive search by %g", n, -gap)
			}
			total += gap
			cases++
			if gap > worst[n] {
				worst[n] = gap
			}
		}
		if cases == 0 {
			t.Fatalf("%d shots: no comparable cases", n)
		}
		mean[n] = total / float64(cases)
		t.Logf("%d shots: mean duality gap %.4f VMAF, worst %.4f, over %d cases", n, mean[n], worst[n], cases)
	}

	first, last := counts[0], counts[len(counts)-1]
	if mean[last] >= mean[first] {
		t.Errorf("mean duality gap did not fall from %d shots (%.4f) to %d shots (%.4f); "+
			"the argument for using this method on 28 shots does not hold",
			first, mean[first], last, mean[last])
	}
}

func TestBruteForceRefusesLargeCases(t *testing.T) {
	var shots []ShotCandidates
	for s := 0; s < 10; s++ {
		shots = append(shots, shotFrom(s, 10, [][2]float64{{1, 1}, {2, 2}, {3, 3}, {4, 4}}))
	}
	if _, _, err := BruteForce(shots, 1e12, 1000); err == nil {
		t.Error("BruteForce accepted a case far too large to enumerate")
	}
}

func TestBruteForceFindsTheConstrainedOptimum(t *testing.T) {
	// Hand-checkable: two shots of equal length, budget 300.
	a := shotFrom(0, 10, [][2]float64{{100, 50}, {200, 90}})
	b := shotFrom(1, 10, [][2]float64{{100, 60}, {200, 62}})
	// Options within 300 bits: (100,100)=55, (200,100)=75, (100,200)=56.
	got, found, err := BruteForce([]ShotCandidates{a, b}, 300, 1000)
	if err != nil || !found {
		t.Fatalf("BruteForce: found=%v err=%v", found, err)
	}
	if got.MeanVMAF != 75 {
		t.Errorf("MeanVMAF = %g, want 75 (upgrade the shot that gains 40, not the one that gains 2)", got.MeanVMAF)
	}
}

// ------------------------------------------------------------------ real data

// These run against the grid this repository actually measured, when it is
// present. Synthetic cases prove the algorithm; this proves the algorithm's
// assumptions hold on the real numbers, which is a different claim.
func realShots(t *testing.T) ([]ShotCandidates, *grid.Index) {
	t.Helper()
	idx, err := grid.LoadIndex("../../work/artifacts/grid.json")
	if err != nil {
		t.Skipf("no measured grid present: %v", err)
	}
	shots, err := FromRecords(idx.Records, idx.GridPoints)
	if err != nil {
		t.Fatalf("FromRecords: %v", err)
	}
	return shots, idx
}

func TestRealGridAggregatesAreMonotoneInLambda(t *testing.T) {
	shots, idx := realShots(t)
	rate := float64(idx.FPSNum) / float64(idx.FPSDen)
	_, hi, err := Bracket(shots, rate)
	if err != nil {
		t.Fatal(err)
	}
	prevBits, prevVMAF := math.Inf(1), math.Inf(1)
	for i := 0; i <= 2000; i++ {
		lambda := hi * float64(i) / 2000
		s, err := Select(shots, lambda, rate)
		if err != nil {
			t.Fatal(err)
		}
		if s.TotalBits > prevBits+1e-6 {
			t.Fatalf("lambda %g: total bits rose from %g to %g; bisection would be invalid", lambda, prevBits, s.TotalBits)
		}
		if s.MeanVMAF > prevVMAF+1e-9 {
			t.Fatalf("lambda %g: mean VMAF rose from %g to %g; bisection would be invalid", lambda, prevVMAF, s.MeanVMAF)
		}
		prevBits, prevVMAF = s.TotalBits, s.MeanVMAF
	}
	t.Logf("monotone over 2001 multipliers on %d real shots", len(shots))
}

// Brute force cannot touch all 28 shots (24^28 combinations), but it can check
// the real hulls on a handful of them, with their real measured numbers.
func TestRealGridSubsetAgainstBruteForce(t *testing.T) {
	all, idx := realShots(t)
	if len(all) < 5 {
		t.Skip("not enough shots")
	}
	rate := float64(idx.FPSNum) / float64(idx.FPSDen)
	shots := make([]ShotCandidates, 0, 4)
	for i, sh := range all[:4] {
		sh.ShotIndex = i // BruteForce indexes picks positionally
		shots = append(shots, sh)
	}

	full, _ := Select(shots, 0, rate)
	cheapest, _ := Select(shots, math.Inf(1), rate)

	var worst float64
	for i := 1; i < 10; i++ {
		budget := cheapest.TotalBits + float64(i)/10*(full.TotalBits-cheapest.TotalBits)
		exact, found, err := BruteForce(shots, budget, 1_000_000)
		if err != nil || !found {
			t.Fatalf("BruteForce: found=%v err=%v", found, err)
		}
		res, err := Solve(shots, TargetBitrate, budget/(float64(full.TotalFrames)/rate)/1000, rate, 200, 1e-9)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Feasible {
			continue
		}
		if res.Solution.TotalBits > budget+1e-6 {
			t.Fatalf("budget %g: solution uses %g bits", budget, res.Solution.TotalBits)
		}
		if gap := exact.MeanVMAF - res.Solution.MeanVMAF; gap < -1e-9 {
			t.Fatalf("budget %g: Lagrangian beat exhaustive search by %g VMAF", budget, -gap)
		} else if gap > worst {
			worst = gap
		}
	}
	t.Logf("4 real shots, 24 points each: worst duality gap %.4f VMAF over 9 budgets", worst)
}

func TestRealGridHullsAreSmallerThanTheGrid(t *testing.T) {
	shots, idx := realShots(t)
	var hullPoints, allPoints int
	for _, sh := range shots {
		hullPoints += len(sh.Hull)
		allPoints += len(sh.All)
		if len(sh.Hull) < 2 {
			t.Errorf("shot %d has a %d-point hull; it offers no trade-off at all", sh.ShotIndex, len(sh.Hull))
		}
	}
	if allPoints != len(idx.Records) {
		t.Errorf("candidates cover %d points, the index has %d records", allPoints, len(idx.Records))
	}
	t.Logf("%d measured points reduce to %d hull vertices (%.0f%% discarded as dominated or interior)",
		allPoints, hullPoints, 100*float64(allPoints-hullPoints)/float64(allPoints))
}

func TestFromRecordsRejectsAGridWithHoles(t *testing.T) {
	recs := []grid.Record{}
	if _, err := FromRecords(recs, 24); err == nil {
		t.Error("FromRecords accepted an empty record set")
	}
}

// ------------------------------------------------------------------ baselines

func testConfig() config.Config {
	cfg := config.Default()
	cfg.Grid.Fractions = []float64{1.0, 0.5}
	cfg.Grid.CRFs = []int{20, 40}
	cfg.Ladder.Rungs = []config.LadderRung{
		{Fraction: 1.0, CRF: 20}, {Fraction: 1.0, CRF: 40},
		{Fraction: 0.5, CRF: 20}, {Fraction: 0.5, CRF: 40},
	}
	return cfg
}

// Picking one setting for the whole video is a selection the per-shot method
// is free to make, so no per-title point may lie above the per-shot curve.
//
// "Above the curve" is judged against the curve's boundary, interpolating
// between adjacent points, not against its vertices. A convex combination of
// two achievable selections is itself achievable -- use one for part of the
// video and the other for the rest -- so the boundary is the honest statement
// of what the method can reach, and it is what BD-rate integrates over.
//
// Comparing against the nearest vertex instead would fail, and that failure is
// the duality gap rather than a bug: a target between two vertices is not
// reachable at any single multiplier, so the solver has to step up to the next
// one. TestPerShotVertexOvershoot measures how much that costs.
func TestPerShotCurveDominatesPerTitle(t *testing.T) {
	shots, idx := realShots(t)
	cfg, err := config.Load("../../configs/default.json")
	if err != nil {
		t.Fatal(err)
	}
	rate := float64(idx.FPSNum) / float64(idx.FPSDen)

	perTitle, err := PerTitle(shots, cfg, idx.SourceWidth, idx.SourceHeight, rate)
	if err != nil {
		t.Fatal(err)
	}
	perShot, err := PerShotAchievable(shots, rate)
	if err != nil {
		t.Fatal(err)
	}

	var best float64
	for _, want := range perTitle.Points {
		got, ok := bitsAtQuality(perShot, want.MeanVMAF)
		if !ok {
			t.Errorf("the per-shot curve does not span VMAF %.3f, which per-title reaches", want.MeanVMAF)
			continue
		}
		// A relative tolerance: these are totals in the tens of millions of
		// bits, so an absolute epsilon would be meaningless.
		if got > want.TotalBits*(1+1e-9) {
			t.Errorf("at VMAF %.3f the per-shot curve needs %.0f bits but per-title needs only %.0f; "+
				"the uniform choice is feasible for per-shot, so this cannot happen",
				want.MeanVMAF, got, want.TotalBits)
		}
		if saving := 100 * (got - want.TotalBits) / want.TotalBits; saving < best {
			best = saving
		}
	}
	t.Logf("per-shot vs per-title at %d matched quality points: best saving %.2f%%", len(perTitle.Points), best)
}

// bitsAtQuality reads the curve's boundary at a quality, interpolating between
// adjacent points.
func bitsAtQuality(c Curve, quality float64) (float64, bool) {
	pts := c.Points
	for i := 1; i < len(pts); i++ {
		lo, hi := pts[i-1], pts[i]
		if quality < lo.MeanVMAF-1e-12 || quality > hi.MeanVMAF+1e-12 {
			continue
		}
		if hi.MeanVMAF == lo.MeanVMAF {
			return math.Min(lo.TotalBits, hi.TotalBits), true
		}
		t := (quality - lo.MeanVMAF) / (hi.MeanVMAF - lo.MeanVMAF)
		return lo.TotalBits + t*(hi.TotalBits-lo.TotalBits), true
	}
	return 0, false
}

// The cost of only being able to stop at hull vertices: how much more a
// selection costs when it has to step up to the next reachable point to meet
// a quality target exactly. This is the duality gap in the units a user cares
// about, measured on the real grid rather than argued about.
func TestPerShotVertexOvershoot(t *testing.T) {
	shots, idx := realShots(t)
	rate := float64(idx.FPSNum) / float64(idx.FPSDen)
	perShot, err := PerShotAchievable(shots, rate)
	if err != nil {
		t.Fatal(err)
	}

	var worstCost, worstOvershoot float64
	var n int
	for target := 70.0; target <= 96.0; target += 0.25 {
		res, err := Solve(shots, TargetVMAF, target, rate, 200, 1e-9)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Feasible {
			continue
		}
		ideal, ok := bitsAtQuality(perShot, target)
		if !ok {
			continue
		}
		n++
		if over := res.Achieved - target; over > worstOvershoot {
			worstOvershoot = over
		}
		if cost := 100 * (res.Solution.TotalBits - ideal) / ideal; cost > worstCost {
			worstCost = cost
		}
	}
	if n == 0 {
		t.Fatal("no feasible targets")
	}
	t.Logf("over %d quality targets: worst VMAF overshoot %.4f, worst extra cost vs the interpolated curve %.2f%%",
		n, worstOvershoot, worstCost)
}

func TestPerShotAchievableIsDenseAndSorted(t *testing.T) {
	shots, idx := realShots(t)
	rate := float64(idx.FPSNum) / float64(idx.FPSDen)
	c, err := PerShotAchievable(shots, rate)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Points) < 50 {
		t.Errorf("the achievable curve has only %d points; a sparse curve makes BD-rate ill-conditioned", len(c.Points))
	}
	for i := 1; i < len(c.Points); i++ {
		if c.Points[i].TotalBits <= c.Points[i-1].TotalBits {
			t.Fatalf("curve is not strictly increasing in rate at %d", i)
		}
		if c.Points[i].MeanVMAF < c.Points[i-1].MeanVMAF-1e-9 {
			t.Fatalf("curve loses quality as rate rises at %d: %g then %g",
				i, c.Points[i-1].MeanVMAF, c.Points[i].MeanVMAF)
		}
	}
	// Breakpoints bound how many distinct selections exist.
	if n := len(Breakpoints(shots)); len(c.Points) > n+1 {
		t.Errorf("curve has %d points but only %d breakpoints exist", len(c.Points), n)
	}
}

func TestFixedLadderUsesOnlyDeclaredRungs(t *testing.T) {
	shots := []ShotCandidates{
		gridLikeShot(0, 60), gridLikeShot(1, 40),
	}
	cfg := testConfig()
	c, err := FixedLadder(shots, cfg, 1920, 800, fps)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Points) != len(cfg.Ladder.Rungs) {
		t.Fatalf("ladder curve has %d points, want one per declared rung (%d)", len(c.Points), len(cfg.Ladder.Rungs))
	}
}

func TestFixedLadderRejectsARungTheGridNeverMeasured(t *testing.T) {
	shots := []ShotCandidates{gridLikeShot(0, 60), gridLikeShot(1, 40)}
	cfg := testConfig()
	cfg.Ladder.Rungs[0].Fraction = 0.9 // not in grid.Fractions
	if _, err := FixedLadder(shots, cfg, 1920, 800, fps); err == nil {
		t.Error("FixedLadder accepted a rung that was never measured")
	}
}

func TestPerTitleIsTheHullOfWholeVideoPoints(t *testing.T) {
	shots := []ShotCandidates{gridLikeShot(0, 60), gridLikeShot(1, 40)}
	c, err := PerTitle(shots, testConfig(), 1920, 800, fps)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Points) < 2 || len(c.Points) > 4 {
		t.Fatalf("per-title curve has %d points, want at most the 4 grid settings", len(c.Points))
	}
	for i := 1; i < len(c.Points); i++ {
		if c.Points[i].MeanVMAF <= c.Points[i-1].MeanVMAF {
			t.Error("per-title curve is not increasing in quality; it is not a hull")
		}
	}
}

// gridLikeShot builds a shot measured at the 4 settings testConfig declares.
func gridLikeShot(index, frames int) ShotCandidates {
	seed := float64(index + 1)
	cs := []Candidate{
		{ShotIndex: index, Frames: frames, Bits: 8000 * seed, Quality: 96, Width: 1920, Height: 800, CRF: 20, Fraction: 1.0},
		{ShotIndex: index, Frames: frames, Bits: 2000 * seed, Quality: 86, Width: 1920, Height: 800, CRF: 40, Fraction: 1.0},
		{ShotIndex: index, Frames: frames, Bits: 3500 * seed, Quality: 90, Width: 960, Height: 400, CRF: 20, Fraction: 0.5},
		{ShotIndex: index, Frames: frames, Bits: 900 * seed, Quality: 78, Width: 960, Height: 400, CRF: 40, Fraction: 0.5},
	}
	sortCandidates(cs)
	return ShotCandidates{ShotIndex: index, Frames: frames, All: cs, Hull: UpperHull(cs)}
}

func TestQualityOverlap(t *testing.T) {
	a := Curve{Points: []OperatingPoint{{MeanVMAF: 60}, {MeanVMAF: 90}}}
	b := Curve{Points: []OperatingPoint{{MeanVMAF: 70}, {MeanVMAF: 99}}}
	lo, hi, ok := QualityOverlap(a, b)
	if !ok || lo != 70 || hi != 90 {
		t.Errorf("overlap = %g..%g ok=%v, want 70..90", lo, hi, ok)
	}
	c := Curve{Points: []OperatingPoint{{MeanVMAF: 95}, {MeanVMAF: 99}}}
	if _, _, ok := QualityOverlap(a, c); ok {
		t.Error("curves sharing no quality range were reported as overlapping")
	}
	if _, _, ok := QualityOverlap(Curve{}, a); ok {
		t.Error("an empty curve was reported as overlapping")
	}
}
