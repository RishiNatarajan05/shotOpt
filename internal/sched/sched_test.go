package sched

import (
	"fmt"
	"strings"
	"testing"

	"github.com/RishiNatarajan05/shotopt/internal/cache"
	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
	"github.com/RishiNatarajan05/shotopt/internal/shots"
)

// testPlan builds a plan by hand rather than through grid.NewPlan, so the DAG
// tests do not depend on the encoder configuration or on any file existing.
func testPlan(nShots, nPoints int) *grid.Plan {
	p := &grid.Plan{
		Manifest: &shots.Manifest{},
		Points:   make([]config.GridPoint, nPoints),
	}
	for i := 0; i < nPoints; i++ {
		p.Points[i] = config.GridPoint{Width: 1920, Height: 800, CRF: 20 + i*6}
	}
	for s := 0; s < nShots; s++ {
		sh := shots.Shot{Index: s, StartFrame: s * 100, EndFrame: (s + 1) * 100, Frames: 100}
		mz := grid.Shot{Shot: sh, Key: fmt.Sprintf("mezz%03d", s)}
		p.Mezzanines = append(p.Mezzanines, mz)
		p.Manifest.Shots = append(p.Manifest.Shots, sh)
		for _, pt := range p.Points {
			p.Jobs = append(p.Jobs, grid.Job{
				Shot: sh, Point: pt, Mezz: mz,
				EncodeKey: fmt.Sprintf("enc%03d-%d", s, pt.CRF),
				ScoreKey:  fmt.Sprintf("sco%03d-%d", s, pt.CRF),
				Encode:    cache.Encode{}, Score: cache.Score{},
			})
		}
	}
	return p
}

func testCfg() config.Config {
	c := config.Default()
	c.Workers.MaxRetries = 2
	c.Opt.TargetVMAF = 93
	return c
}

func byKind(specs []queue.Spec) map[string]int {
	m := map[string]int{}
	for _, s := range specs {
		m[s.Kind]++
	}
	return m
}

func refs(specs []queue.Spec) map[string]queue.Spec {
	m := map[string]queue.Spec{}
	for _, s := range specs {
		m[s.Ref()] = s
	}
	return m
}

func TestBuildDAGHasOneJobPerStagePerUnit(t *testing.T) {
	p := testPlan(3, 4)
	specs, err := BuildDAG(p, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	got := byKind(specs)
	want := map[string]int{
		queue.KindExtract:  3,
		queue.KindEncode:   12,
		queue.KindScore:    12,
		queue.KindOptimize: 1,
		queue.KindPackage:  1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s: %d jobs, want %d", k, got[k], n)
		}
	}
	if len(specs) != 29 {
		t.Errorf("the DAG has %d jobs, want 29", len(specs))
	}
}

// Encode and score must be separate stages. Scoring was 51% of the Phase 2
// search's wall time, so fusing them would cap the achievable speedup at
// roughly half of the hardware.
func TestEncodeAndScoreAreSeparateStages(t *testing.T) {
	specs, err := BuildDAG(testPlan(2, 3), testCfg())
	if err != nil {
		t.Fatal(err)
	}
	m := byKind(specs)
	if m[queue.KindEncode] == 0 || m[queue.KindScore] == 0 {
		t.Fatalf("encode and score are not both present: %v", m)
	}
	if m[queue.KindEncode] != m[queue.KindScore] {
		t.Errorf("%d encode jobs but %d score jobs; they should pair up",
			m[queue.KindEncode], m[queue.KindScore])
	}
}

func TestEveryEncodeWaitsForItsExtraction(t *testing.T) {
	p := testPlan(3, 4)
	specs, err := BuildDAG(p, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	all := refs(specs)
	for _, s := range specs {
		if s.Kind != queue.KindEncode {
			continue
		}
		if len(s.Deps) != 1 {
			t.Errorf("%s has %d dependencies, want exactly its extraction", s.Ref(), len(s.Deps))
			continue
		}
		dep, ok := all[s.Deps[0]]
		if !ok || dep.Kind != queue.KindExtract {
			t.Errorf("%s depends on %s, which is not an extraction", s.Ref(), s.Deps[0])
		}
	}
}

// A score job needs the lossless reference as well as the encode, so the edge
// to the extraction is explicit. A transitive dependency is not one the queue
// can see.
func TestEveryScoreWaitsForBothItsEncodeAndItsExtraction(t *testing.T) {
	specs, err := BuildDAG(testPlan(2, 3), testCfg())
	if err != nil {
		t.Fatal(err)
	}
	all := refs(specs)
	for _, s := range specs {
		if s.Kind != queue.KindScore {
			continue
		}
		kinds := map[string]bool{}
		for _, d := range s.Deps {
			kinds[all[d].Kind] = true
		}
		if !kinds[queue.KindEncode] {
			t.Errorf("%s does not depend on an encode", s.Ref())
		}
		if !kinds[queue.KindExtract] {
			t.Errorf("%s does not depend on its extraction, so it could run without its reference", s.Ref())
		}
	}
}

// A hull built from a subset of shots is a different hull, not a partial one,
// so the optimizer must wait for every score.
func TestOptimizeWaitsForEveryScore(t *testing.T) {
	p := testPlan(3, 4)
	specs, err := BuildDAG(p, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	all := refs(specs)
	var opt queue.Spec
	for _, s := range specs {
		if s.Kind == queue.KindOptimize {
			opt = s
		}
	}
	if len(opt.Deps) != 12 {
		t.Fatalf("optimize waits on %d jobs, want all 12 scores", len(opt.Deps))
	}
	for _, d := range opt.Deps {
		if all[d].Kind != queue.KindScore {
			t.Errorf("optimize depends on %s, which is a %s not a score", d, all[d].Kind)
		}
	}
}

func TestPackageWaitsForOptimize(t *testing.T) {
	specs, err := BuildDAG(testPlan(2, 2), testCfg())
	if err != nil {
		t.Fatal(err)
	}
	all := refs(specs)
	for _, s := range specs {
		if s.Kind != queue.KindPackage {
			continue
		}
		if len(s.Deps) != 1 || all[s.Deps[0]].Kind != queue.KindOptimize {
			t.Errorf("package depends on %v, want exactly the optimize job", s.Deps)
		}
	}
}

func TestMaxAttemptsIsRetriesPlusTheFirstTry(t *testing.T) {
	cfg := testCfg()
	cfg.Workers.MaxRetries = 3
	specs, err := BuildDAG(testPlan(1, 1), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if s.MaxAttempts != 4 {
			t.Errorf("%s allows %d attempts, want 4 (3 retries plus the first try)", s.Ref(), s.MaxAttempts)
		}
	}
}

// A partial plan would produce a selection that does not cover the video, so
// it must be refused at build time rather than discovered afterwards.
func TestBuildDAGRefusesAPartialPlan(t *testing.T) {
	p := testPlan(2, 2)
	p.Partial = true
	if _, err := BuildDAG(p, testCfg()); err == nil {
		t.Error("BuildDAG accepted a partial plan")
	} else if !strings.Contains(err.Error(), "partial") {
		t.Errorf("error does not explain the problem: %v", err)
	}
}

func TestBuildDAGRefusesAnEmptyPlan(t *testing.T) {
	if _, err := BuildDAG(testPlan(0, 0), testCfg()); err == nil {
		t.Error("BuildDAG accepted a plan with no jobs")
	}
	if _, err := BuildDAG(nil, testCfg()); err == nil {
		t.Error("BuildDAG accepted a nil plan")
	}
}

// A cycle shows up at run time as jobs stuck pending forever, which is
// indistinguishable from a stalled worker. Catching it costs one traversal.
func TestCheckAcyclicFindsACycle(t *testing.T) {
	specs := []queue.Spec{
		{Kind: "a", Key: "1", Deps: []string{"b/1"}},
		{Kind: "b", Key: "1", Deps: []string{"c/1"}},
		{Kind: "c", Key: "1", Deps: []string{"a/1"}},
	}
	err := checkAcyclic(specs)
	if err == nil {
		t.Fatal("checkAcyclic accepted a three-node cycle")
	}
	if !strings.Contains(err.Error(), "cycle") {
		t.Errorf("error does not say it is a cycle: %v", err)
	}
}

func TestCheckAcyclicAcceptsADiamond(t *testing.T) {
	specs := []queue.Spec{
		{Kind: "a", Key: "1"},
		{Kind: "b", Key: "1", Deps: []string{"a/1"}},
		{Kind: "c", Key: "1", Deps: []string{"a/1"}},
		{Kind: "d", Key: "1", Deps: []string{"b/1", "c/1"}},
	}
	if err := checkAcyclic(specs); err != nil {
		t.Errorf("checkAcyclic rejected a diamond, which is a legal DAG: %v", err)
	}
}

func TestTheRealDAGIsAcyclic(t *testing.T) {
	specs, err := BuildDAG(testPlan(4, 6), testCfg())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAcyclic(specs); err != nil {
		t.Errorf("the DAG this project builds has a cycle: %v", err)
	}
}

// Keys are the Phase 2 cache keys, so two runs of the same plan produce the
// same job identities and the queue's uniqueness constraint makes re-enqueue
// a no-op.
func TestJobKeysAreTheContentAddressedCacheKeys(t *testing.T) {
	p := testPlan(2, 3)
	specs, err := BuildDAG(p, testCfg())
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, s := range specs {
		if keys[s.Ref()] {
			t.Errorf("duplicate job identity %s", s.Ref())
		}
		keys[s.Ref()] = true
	}
	for _, j := range p.Jobs {
		if !keys[queue.KindEncode+"/"+j.EncodeKey] {
			t.Errorf("no encode job keyed by the cache key %s", j.EncodeKey)
		}
		if !keys[queue.KindScore+"/"+j.ScoreKey] {
			t.Errorf("no score job keyed by the cache key %s", j.ScoreKey)
		}
	}
}

// Building the DAG twice from the same plan must give the same jobs in the
// same order, or a re-enqueue would not be recognised as the same work.
func TestBuildDAGIsDeterministic(t *testing.T) {
	p := testPlan(3, 4)
	cfg := testCfg()
	a, err := BuildDAG(p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildDAG(p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) {
		t.Fatalf("two builds produced %d and %d jobs", len(a), len(b))
	}
	for i := range a {
		if a[i].Ref() != b[i].Ref() {
			t.Fatalf("job %d is %s in one build and %s in the other", i, a[i].Ref(), b[i].Ref())
		}
	}
}

// Changing the target must produce a different optimize job, or a run at a new
// target would reuse the old one's committed result.
func TestTheTargetIsPartOfTheSingletonKey(t *testing.T) {
	p := testPlan(1, 2)
	cfg := testCfg()
	cfg.Opt.TargetVMAF = 93
	a, _ := BuildDAG(p, cfg)
	cfg.Opt.TargetVMAF = 80
	b, _ := BuildDAG(p, cfg)

	find := func(specs []queue.Spec, kind string) string {
		for _, s := range specs {
			if s.Kind == kind {
				return s.Key
			}
		}
		return ""
	}
	if find(a, queue.KindOptimize) == find(b, queue.KindOptimize) {
		t.Error("optimize jobs at VMAF 93 and 80 share a key, so the second would reuse the first's result")
	}
}

// ------------------------------------------------------------ index

func TestIndexResolvesJobsByKey(t *testing.T) {
	p := testPlan(2, 3)
	ix := NewIndex(p)
	for _, j := range p.Jobs {
		got, err := ix.Job(queue.KindEncode, j.EncodeKey)
		if err != nil {
			t.Fatalf("encode %s: %v", j.EncodeKey, err)
		}
		if got.Point.CRF != j.Point.CRF || got.Shot.Index != j.Shot.Index {
			t.Errorf("encode %s resolved to shot %d crf %d, want shot %d crf %d",
				j.EncodeKey, got.Shot.Index, got.Point.CRF, j.Shot.Index, j.Point.CRF)
		}
		if _, err := ix.Job(queue.KindScore, j.ScoreKey); err != nil {
			t.Errorf("score %s: %v", j.ScoreKey, err)
		}
	}
	for _, m := range p.Mezzanines {
		if _, err := ix.Mezzanine(m.Key); err != nil {
			t.Errorf("mezzanine %s: %v", m.Key, err)
		}
	}
}

// A worker whose plan differs from the scheduler's would be computing
// something other than what was asked for, so a miss must be a hard error.
func TestIndexRefusesAnUnknownKey(t *testing.T) {
	ix := NewIndex(testPlan(1, 1))
	if _, err := ix.Job(queue.KindEncode, "not-a-key"); err == nil {
		t.Error("the index resolved a key that is not in the plan")
	} else if !strings.Contains(err.Error(), "differs from the scheduler") {
		t.Errorf("the error does not explain the likely cause: %v", err)
	}
	if _, err := ix.Mezzanine("not-a-key"); err == nil {
		t.Error("the index resolved a mezzanine key that is not in the plan")
	}
	if _, err := ix.Job(queue.KindOptimize, "x"); err == nil {
		t.Error("the index returned a grid job for a stage that has none")
	}
}

func TestPayloadRoundTrips(t *testing.T) {
	specs, err := BuildDAG(testPlan(2, 2), testCfg())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		pl, ok := s.Payload.(Payload)
		if !ok {
			t.Fatalf("%s carries a %T payload", s.Ref(), s.Payload)
		}
		switch s.Kind {
		case queue.KindEncode, queue.KindScore:
			if pl.Width == 0 || pl.Height == 0 {
				t.Errorf("%s carries no geometry", s.Ref())
			}
		case queue.KindOptimize, queue.KindPackage:
			if pl.TargetVMAF <= 0 {
				t.Errorf("%s carries no target", s.Ref())
			}
		}
	}
}

func TestDecodePayloadHandlesEmptyInput(t *testing.T) {
	p, err := decodePayload(nil)
	if err != nil {
		t.Fatalf("decoding an empty payload failed: %v", err)
	}
	if p != (Payload{}) {
		t.Errorf("an empty payload decoded to %+v, want the zero value", p)
	}
	if _, err := decodePayload([]byte("{not json")); err == nil {
		t.Error("decodePayload accepted malformed JSON")
	}
}
