// Package opt chooses one encode per shot from the measured grid.
//
// Nothing here encodes or measures anything. It reads the records Phase 2
// produced and decides which of them to keep, so the optimizer can be tested
// exhaustively against brute force on synthetic inputs without touching ffmpeg.
package opt

import (
	"fmt"
	"sort"

	"github.com/RishiNatarajan05/shotopt/internal/grid"
)

// Candidate is one encode a shot could use.
//
// Bits is the whole encode's size in bits and Quality is its VMAF mean. Rate
// is kept as total bits rather than a bitrate because the objective sums bits
// across shots, and a sum of bitrates would silently weight short shots as
// heavily as long ones.
type Candidate struct {
	ShotIndex  int
	StartFrame int
	EndFrame   int
	Frames     int
	Bits       float64
	Quality    float64

	Width    int
	Height   int
	CRF      int
	Fraction float64

	EncodePath string
	ScoreKey   string
}

// WeightedQuality is this candidate's contribution to the frame-weighted mean
// VMAF. Weighting by frame count is what makes a two-second shot count twice as
// much as a one-second shot, rather than every shot counting alike.
func (c Candidate) WeightedQuality() float64 { return c.Quality * float64(c.Frames) }

// ShotCandidates is every measured option for one shot, plus its hull.
type ShotCandidates struct {
	ShotIndex int
	Frames    int
	All       []Candidate
	Hull      []Candidate
}

// FromRecords groups grid records into per-shot candidate sets and computes
// each shot's upper convex hull. It fails on an incomplete set rather than
// optimizing over a grid with holes, because a missing point is indisting-
// uishable from a point that was measured and found bad.
func FromRecords(recs []grid.Record, pointsPerShot int) ([]ShotCandidates, error) {
	if len(recs) == 0 {
		return nil, fmt.Errorf("no grid records")
	}
	byShot := map[int][]Candidate{}
	frames := map[int]int{}
	for _, r := range recs {
		if err := r.Validate(); err != nil {
			return nil, err
		}
		if n, ok := frames[r.ShotIndex]; ok && n != r.Frames {
			return nil, fmt.Errorf("shot %d appears with %d frames and with %d", r.ShotIndex, n, r.Frames)
		}
		frames[r.ShotIndex] = r.Frames
		byShot[r.ShotIndex] = append(byShot[r.ShotIndex], Candidate{
			ShotIndex:  r.ShotIndex,
			StartFrame: r.StartFrame,
			EndFrame:   r.EndFrame,
			Frames:     r.Frames,
			Bits:       float64(r.Bytes) * 8,
			Quality:    r.VMAFMean,
			Width:      r.Width,
			Height:     r.Height,
			CRF:        r.CRF,
			Fraction:   r.Fraction,

			EncodePath: r.EncodePath,
			ScoreKey:   r.ScoreKey,
		})
	}

	idxs := make([]int, 0, len(byShot))
	for i := range byShot {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)

	out := make([]ShotCandidates, 0, len(idxs))
	for _, i := range idxs {
		cs := byShot[i]
		if pointsPerShot > 0 && len(cs) != pointsPerShot {
			return nil, fmt.Errorf("shot %d has %d measured points, expected %d; the grid has holes", i, len(cs), pointsPerShot)
		}
		sortCandidates(cs)
		out = append(out, ShotCandidates{
			ShotIndex: i,
			Frames:    frames[i],
			All:       cs,
			Hull:      UpperHull(cs),
		})
	}
	return out, nil
}

// sortCandidates puts candidates in a deterministic order: cheapest first, and
// among equal-cost candidates the better one first. Every later step depends on
// this order for reproducibility.
func sortCandidates(cs []Candidate) {
	sort.Slice(cs, func(a, b int) bool {
		if cs[a].Bits != cs[b].Bits {
			return cs[a].Bits < cs[b].Bits
		}
		if cs[a].Quality != cs[b].Quality {
			return cs[a].Quality > cs[b].Quality
		}
		if cs[a].Height != cs[b].Height {
			return cs[a].Height > cs[b].Height
		}
		return cs[a].CRF < cs[b].CRF
	})
}

// UpperHull returns the upper convex hull of (Bits, Quality), cheapest first.
//
// Two kinds of point are removed. A dominated point costs at least as much as
// another and scores no better, so nothing would ever choose it. An interior
// point lies below the straight line between two others, which means some mix
// of those two beats it; a Lagrangian search can never select it at any
// multiplier, because the multiplier is a slope and an interior point is never
// the best trade at any slope.
//
// That second removal is exactly the limitation the optimizer inherits: see
// DESIGN.md on the duality gap. Interior points are kept in ShotCandidates.All
// so brute force can still consider them.
func UpperHull(sorted []Candidate) []Candidate {
	if len(sorted) == 0 {
		return nil
	}
	var hull []Candidate
	for _, c := range sorted {
		// Same cost, no better quality: never worth choosing.
		if n := len(hull); n > 0 && c.Bits == hull[n-1].Bits {
			if c.Quality <= hull[n-1].Quality {
				continue
			}
			hull = hull[:n-1]
		}
		// Costs more but scores no better than something already kept.
		if n := len(hull); n > 0 && c.Quality <= hull[n-1].Quality {
			continue
		}
		// Drop points the new one makes interior.
		for len(hull) >= 2 {
			a, b := hull[len(hull)-2], hull[len(hull)-1]
			if slope(a, b) <= slope(b, c) {
				hull = hull[:len(hull)-1]
				continue
			}
			break
		}
		hull = append(hull, c)
	}
	return hull
}

// slope is the quality gained per bit spent between two candidates. It is the
// units the Lagrange multiplier is measured in.
func slope(a, b Candidate) float64 {
	db := b.Bits - a.Bits
	if db == 0 {
		return 0
	}
	return (b.Quality - a.Quality) / db
}
