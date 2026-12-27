package opt

import "fmt"

// BruteForce exhaustively finds the best-quality selection whose total bits do
// not exceed a budget, considering every candidate including the ones the hull
// discards.
//
// This is the reference the Lagrangian search is checked against. It is
// exponential -- the full Phase 2 grid has 24^28 combinations, which is why
// the Lagrangian method exists -- so it refuses anything but a small case
// rather than appearing to hang.
//
// It also answers a question the Lagrangian method cannot: what the true
// constrained optimum is. The gap between the two is the duality gap, and
// measuring it is how this project justifies using the fast method.
func BruteForce(shots []ShotCandidates, budgetBits float64, maxCombinations int) (Solution, bool, error) {
	if len(shots) == 0 {
		return Solution{}, false, fmt.Errorf("no shots")
	}
	combos := 1
	for _, sh := range shots {
		if len(sh.All) == 0 {
			return Solution{}, false, fmt.Errorf("shot %d has no candidates", sh.ShotIndex)
		}
		combos *= len(sh.All)
		if combos > maxCombinations {
			return Solution{}, false, fmt.Errorf(
				"brute force would need more than %d combinations; it is a test oracle for small cases, not a solver",
				maxCombinations)
		}
	}

	pick := make([]int, len(shots))
	var bestSol Solution
	found := false

	var walk func(i int, bits float64, weighted float64, frames int)
	walk = func(i int, bits, weighted float64, frames int) {
		if bits > budgetBits {
			// Every remaining choice only adds bits, so this branch is dead.
			return
		}
		if i == len(shots) {
			mean := 0.0
			if frames > 0 {
				mean = weighted / float64(frames)
			}
			// Tie-break on fewer bits so the oracle is deterministic too.
			if !found || mean > bestSol.MeanVMAF || (mean == bestSol.MeanVMAF && bits < bestSol.TotalBits) {
				picks := make([]Candidate, len(shots))
				for k, j := range pick {
					picks[k] = shots[k].All[j]
				}
				bestSol = Solution{
					Picks: picks, TotalBits: bits, TotalFrames: frames, MeanVMAF: mean,
				}
				found = true
			}
			return
		}
		for j, c := range shots[i].All {
			pick[i] = j
			walk(i+1, bits+c.Bits, weighted+c.WeightedQuality(), frames+c.Frames)
		}
	}
	walk(0, 0, 0, 0)
	return bestSol, found, nil
}

// LagrangianCost is the objective the multiplier search maximises. Comparing
// it between two selections is how the optimizer's own claim is checked: at a
// given lambda, nothing may beat what Select returned.
func LagrangianCost(sol Solution, lambda float64) float64 {
	var weighted float64
	for _, c := range sol.Picks {
		weighted += c.WeightedQuality()
	}
	return weighted - lambda*sol.TotalBits
}
