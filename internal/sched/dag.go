// Package sched turns a Phase 2 search plan into a job DAG, and runs the jobs
// as a worker.
//
// The design rule that governs this package: a worker must execute the same
// code the single-machine runner executes. Every handler here calls into
// internal/grid rather than reimplementing encode, score or extraction, so the
// distributed path cannot quietly drift from the measurements in DESIGN.md.
// Acceptance for Phase 4 is a byte comparison of the resulting selection, and
// that comparison is only meaningful because the two paths share their code.
package sched

import (
	"encoding/json"
	"fmt"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// Payload identifies the unit of work inside a job's kind.
//
// It deliberately carries identity, not parameters: a worker rebuilds the plan
// from the manifest and config and looks the job up. Planning is pure, so every
// worker derives identical paths and cache keys, and a payload cannot drift out
// of step with the configuration the way a copy of the parameters could.
type Payload struct {
	ShotIndex int `json:"shot_index,omitempty"`
	Width     int `json:"width,omitempty"`
	Height    int `json:"height,omitempty"`
	CRF       int `json:"crf,omitempty"`

	// TargetVMAF is carried on the optimize job, which has no grid point.
	TargetVMAF float64 `json:"target_vmaf,omitempty"`
}

// SingletonKey names the one-of-a-kind stages. They are keyed by the target
// they were planned for, so changing the target enqueues a new job rather than
// silently reusing the old one's result.
func SingletonKey(target float64) string { return fmt.Sprintf("target-vmaf-%.4f", target) }

// pointKey identifies a grid point within a shot, for the rare case where two
// jobs of a kind would otherwise collide. Cache keys are used where they exist.
func pointKey(shot, w, h, crf int) string {
	return fmt.Sprintf("s%03d-%dx%d-crf%d", shot, w, h, crf)
}

// BuildDAG enumerates the jobs for a plan.
//
//	extract(shot) -> encode(shot, point) -> score(shot, point) -> optimize -> package
//
// Encode and score are separate stages. Phase 2 fused them, but scoring was
// measured at 51% of the search's wall time (DESIGN.md section 7), so fusing
// them would cap the speedup at roughly half of what the hardware can give.
// The cost of splitting is that an encode becomes an artifact one worker writes
// and another reads, which is why the score handler re-probes it rather than
// trusting the path.
func BuildDAG(p *grid.Plan, cfg config.Config) ([]queue.Spec, error) {
	if p == nil {
		return nil, fmt.Errorf("nil plan")
	}
	if p.Partial {
		return nil, fmt.Errorf(
			"refusing to build a DAG from a partial plan: the optimize stage would " +
				"run on a subset of shots and produce a selection that does not cover the video")
	}
	if len(p.Jobs) == 0 {
		return nil, fmt.Errorf("plan has no jobs")
	}

	retries := cfg.Workers.MaxRetries
	// max_attempts counts attempts, not retries, so one attempt plus the
	// configured retries.
	attempts := retries + 1

	specs := make([]queue.Spec, 0, len(p.Jobs)*2+len(p.Mezzanines)+2)

	extractRef := map[int]string{}
	for _, mz := range p.Mezzanines {
		s := queue.Spec{
			Kind:        queue.KindExtract,
			Key:         mz.Key,
			MaxAttempts: attempts,
			Payload:     Payload{ShotIndex: mz.Shot.Index},
		}
		specs = append(specs, s)
		extractRef[mz.Shot.Index] = s.Ref()
	}

	var scoreRefs []string
	for _, j := range p.Jobs {
		dep, ok := extractRef[j.Shot.Index]
		if !ok {
			return nil, fmt.Errorf("grid job for shot %d has no extraction in the plan", j.Shot.Index)
		}
		pl := Payload{ShotIndex: j.Shot.Index, Width: j.Point.Width, Height: j.Point.Height, CRF: j.Point.CRF}

		enc := queue.Spec{
			Kind:        queue.KindEncode,
			Key:         j.EncodeKey,
			MaxAttempts: attempts,
			Payload:     pl,
			Deps:        []string{dep},
		}
		sc := queue.Spec{
			Kind:        queue.KindScore,
			Key:         j.ScoreKey,
			MaxAttempts: attempts,
			Payload:     pl,
			// Scoring needs both the encode and the lossless reference, so it
			// depends on the extraction too rather than inheriting it
			// transitively. The edge is explicit because a transitive
			// dependency is not a dependency the queue can see.
			Deps: []string{enc.Ref(), dep},
		}
		specs = append(specs, enc, sc)
		scoreRefs = append(scoreRefs, sc.Ref())
	}

	target := cfg.Opt.TargetVMAF
	opt := queue.Spec{
		Kind:        queue.KindOptimize,
		Key:         SingletonKey(target),
		MaxAttempts: attempts,
		Payload:     Payload{TargetVMAF: target},
		// The optimizer needs the whole grid: a hull built from a subset would
		// be a different hull, not a partial one.
		Deps: scoreRefs,
	}
	pkg := queue.Spec{
		Kind:        queue.KindPackage,
		Key:         SingletonKey(target),
		MaxAttempts: attempts,
		Payload:     Payload{TargetVMAF: target},
		Deps:        []string{opt.Ref()},
	}
	specs = append(specs, opt, pkg)

	if err := checkAcyclic(specs); err != nil {
		return nil, err
	}
	return specs, nil
}

// checkAcyclic refuses a DAG with a cycle before anything is written.
//
// A cycle would show up at run time as a set of jobs stuck pending forever,
// which is both the hardest failure to diagnose and indistinguishable from a
// stalled worker. Catching it here costs one traversal.
func checkAcyclic(specs []queue.Spec) error {
	deps := make(map[string][]string, len(specs))
	for _, s := range specs {
		deps[s.Ref()] = s.Deps
	}
	const (
		white = 0
		grey  = 1
		black = 2
	)
	colour := make(map[string]int, len(specs))
	var visit func(string, []string) error
	visit = func(ref string, path []string) error {
		switch colour[ref] {
		case black:
			return nil
		case grey:
			return fmt.Errorf("dependency cycle: %v -> %s", path, ref)
		}
		colour[ref] = grey
		for _, d := range deps[ref] {
			if err := visit(d, append(path, ref)); err != nil {
				return err
			}
		}
		colour[ref] = black
		return nil
	}
	for _, s := range specs {
		if err := visit(s.Ref(), nil); err != nil {
			return err
		}
	}
	return nil
}

// Index lets a worker find the plan entry a job refers to.
type Index struct {
	Plan     *grid.Plan
	byEncode map[string]grid.Job
	byScore  map[string]grid.Job
	byMezz   map[string]grid.Shot
}

// NewIndex builds the lookup tables for a plan.
func NewIndex(p *grid.Plan) *Index {
	ix := &Index{
		Plan:     p,
		byEncode: make(map[string]grid.Job, len(p.Jobs)),
		byScore:  make(map[string]grid.Job, len(p.Jobs)),
		byMezz:   make(map[string]grid.Shot, len(p.Mezzanines)),
	}
	for _, j := range p.Jobs {
		ix.byEncode[j.EncodeKey] = j
		ix.byScore[j.ScoreKey] = j
	}
	for _, m := range p.Mezzanines {
		ix.byMezz[m.Key] = m
	}
	return ix
}

// Job finds the plan entry for a queue job.
//
// A miss is a hard error rather than a skip: it means the worker's plan differs
// from the scheduler's, so its config or manifest differs, and anything it
// produced would be measuring something other than what was asked for.
func (ix *Index) Job(kind, key string) (grid.Job, error) {
	var m map[string]grid.Job
	switch kind {
	case queue.KindEncode:
		m = ix.byEncode
	case queue.KindScore:
		m = ix.byScore
	default:
		return grid.Job{}, fmt.Errorf("kind %q has no grid job", kind)
	}
	j, ok := m[key]
	if !ok {
		return grid.Job{}, fmt.Errorf(
			"no %s job with key %s in this worker's plan; the worker's config or shot manifest "+
				"differs from the scheduler's", kind, key)
	}
	return j, nil
}

// Mezzanine finds the extraction for a key.
func (ix *Index) Mezzanine(key string) (grid.Shot, error) {
	m, ok := ix.byMezz[key]
	if !ok {
		return grid.Shot{}, fmt.Errorf(
			"no extraction with key %s in this worker's plan; the worker's config or shot "+
				"manifest differs from the scheduler's", key)
	}
	return m, nil
}

func decodePayload(b []byte) (Payload, error) {
	var p Payload
	if len(b) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("decode payload: %w", err)
	}
	return p, nil
}
