package grid

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/config"
	"github.com/RishiNatarajan05/shotopt/internal/shots"
	"github.com/RishiNatarajan05/shotopt/internal/toolver"
)

func manifest(t *testing.T) *shots.Manifest {
	t.Helper()
	return &shots.Manifest{
		Schema: shots.Schema,
		Source: shots.Source{
			Path: "work/sources/clip.mkv", SHA256: "deadbeef",
			Width: 1920, Height: 800, FPSNum: 24, FPSDen: 1, Frames: 300,
			PixFmt: "yuv420p", CodecName: "ffv1",
		},
		Detector: shots.Detector{Name: "scdet-adaptive"},
		Shots: []shots.Shot{
			{Index: 0, StartFrame: 0, EndFrame: 120, Frames: 120, StartReason: "start", Confidence: "n/a"},
			{Index: 1, StartFrame: 120, EndFrame: 300, Frames: 180, StartReason: "cut", Confidence: "high"},
		},
	}
}

func testCfg() config.Config {
	cfg := config.Default()
	cfg.Grid.Fractions = []float64{1.0, 0.5}
	cfg.Grid.CRFs = []int{20, 40}
	return cfg
}

func tools() toolver.Versions {
	return toolver.Versions{FFmpeg: "7.1.1", SvtAv1: "3.1.0", Libvmaf: "3.0.0", Libraries: "x=1"}
}

func TestPlanEnumeratesEveryShotAtEveryPoint(t *testing.T) {
	p, err := NewPlan(testCfg(), manifest(t), tools(), "art")
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	if got, want := len(p.Points), 4; got != want {
		t.Fatalf("resolved %d points, want %d", got, want)
	}
	if got, want := len(p.Jobs), 2*4; got != want {
		t.Fatalf("planned %d jobs, want %d", got, want)
	}
	if got, want := len(p.Mezzanines), 2; got != want {
		t.Fatalf("planned %d extractions, want one per shot (%d)", got, want)
	}
	// Every shot must appear at every point exactly once: a missing combination
	// is a hole in the search that the optimizer would not notice.
	seen := map[[4]int]int{}
	for _, j := range p.Jobs {
		seen[[4]int{j.Shot.Index, j.Point.Width, j.Point.Height, j.Point.CRF}]++
	}
	if len(seen) != len(p.Jobs) {
		t.Errorf("job list contains duplicates: %d distinct of %d", len(seen), len(p.Jobs))
	}
	for _, sh := range manifest(t).Shots {
		for _, pt := range p.Points {
			if seen[[4]int{sh.Index, pt.Width, pt.Height, pt.CRF}] != 1 {
				t.Errorf("shot %d is missing point %dx%d crf %d", sh.Index, pt.Width, pt.Height, pt.CRF)
			}
		}
	}
	if got, want := p.TotalFrames(), 300*4; got != want {
		t.Errorf("TotalFrames = %d, want %d", got, want)
	}
}

func TestPlanIsDeterministic(t *testing.T) {
	a, err := NewPlan(testCfg(), manifest(t), tools(), "art")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewPlan(testCfg(), manifest(t), tools(), "art")
	if err != nil {
		t.Fatal(err)
	}
	for i := range a.Jobs {
		if a.Jobs[i].ScoreKey != b.Jobs[i].ScoreKey || a.Jobs[i].EncodePath != b.Jobs[i].EncodePath {
			t.Fatalf("job %d differs between two plans of the same inputs", i)
		}
	}
}

func TestPlanKeysSeparateEveryJob(t *testing.T) {
	p, _ := NewPlan(testCfg(), manifest(t), tools(), "art")
	enc, sc, paths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, j := range p.Jobs {
		if enc[j.EncodeKey] {
			t.Errorf("%s shares an encode key with an earlier job", j.Label())
		}
		if sc[j.ScoreKey] {
			t.Errorf("%s shares a score key with an earlier job", j.Label())
		}
		if paths[j.EncodePath] {
			t.Errorf("%s would overwrite another job's encode", j.Label())
		}
		enc[j.EncodeKey], sc[j.ScoreKey], paths[j.EncodePath] = true, true, true
	}
	// Two shots of different lengths must not share an extraction.
	if p.Mezzanines[0].Key == p.Mezzanines[1].Key {
		t.Error("two shots share one extraction key")
	}
}

func TestPlanRejectsManifestWithoutSourceHash(t *testing.T) {
	m := manifest(t)
	m.Source.SHA256 = ""
	if _, err := NewPlan(testCfg(), m, tools(), "art"); err == nil {
		t.Error("NewPlan accepted a manifest with no source hash; cache keys would not identify the content")
	}
}

func TestPlanRejectsInvalidManifest(t *testing.T) {
	m := manifest(t)
	m.Shots[1].StartFrame = 121 // leaves a one-frame gap
	if _, err := NewPlan(testCfg(), m, tools(), "art"); err == nil {
		t.Error("NewPlan accepted a manifest whose shots do not tile the source")
	}
}

// A changed encoder setting must not be served a stale score.
func TestPlanKeysTrackConfigChanges(t *testing.T) {
	base, _ := NewPlan(testCfg(), manifest(t), tools(), "art")

	cfg := testCfg()
	cfg.Encode.Preset = 8
	preset, _ := NewPlan(cfg, manifest(t), tools(), "art")
	if preset.Jobs[0].EncodeKey == base.Jobs[0].EncodeKey {
		t.Error("changing the preset did not change the encode key")
	}
	if preset.Jobs[0].ScoreKey == base.Jobs[0].ScoreKey {
		t.Error("changing the preset did not change the score key; a stale score could be paired with a new encode")
	}

	cfg = testCfg()
	cfg.VMAF.UpscaleFlags = "flags=lanczos"
	up, _ := NewPlan(cfg, manifest(t), tools(), "art")
	if up.Jobs[0].ScoreKey == base.Jobs[0].ScoreKey {
		t.Error("changing the upscaler did not change the score key")
	}
	if up.Jobs[0].EncodeKey != base.Jobs[0].EncodeKey {
		t.Error("changing the upscaler changed the encode key; re-scoring should not force re-encoding")
	}

	newer := tools()
	newer.FFmpeg = "8.0"
	tv, _ := NewPlan(testCfg(), manifest(t), newer, "art")
	if tv.Jobs[0].EncodeKey == base.Jobs[0].EncodeKey {
		t.Error("a different ffmpeg version did not change the encode key")
	}
}

func record() Record {
	return Record{
		Schema: RecordSchema, ShotIndex: 0,
		StartFrame: 0, EndFrame: 120, Frames: 120,
		Fraction: 1.0, Width: 1920, Height: 800, CRF: 20,
		SourcePath: "s.mkv", SourceSHA256: "deadbeef", SourceWidth: 1920, SourceHeight: 800,
		FPSNum: 24, FPSDen: 1,
		Bytes: 200000, EncodedFrames: 120, DurationSec: 5, BitrateKbps: 320,
		EncodeSeconds: 10, EncodePath: "e.mkv",
		VMAFMean: 95.5, VMAFMin: 80, VMAFMax: 99, VMAFHarmonic: 95, VMAFFrames: 120,
		ScoreSeconds: 9, VMAFLogPath: "v.json",
		EncodeKey: "ek", ScoreKey: "sk", EncodeCanonical: "a=b\n", ScoreCanonical: "c=d\n",
		ToolVersions: map[string]string{"ffmpeg": "7.1.1"},
		CreatedAt:    time.Now().UTC(),
	}
}

func TestRecordValidateRejectsEachDefect(t *testing.T) {
	cases := map[string]func(*Record){
		"wrong schema":        func(r *Record) { r.Schema = "other/1" },
		"zero frames":         func(r *Record) { r.Frames = 0 },
		"range disagrees":     func(r *Record) { r.EndFrame = 119 },
		"zero size":           func(r *Record) { r.Height = 0 },
		"upscaled output":     func(r *Record) { r.Height = 1080; r.Width = 2592 },
		"empty file":          func(r *Record) { r.Bytes = 0 },
		"short encode":        func(r *Record) { r.EncodedFrames = 119 },
		"short score":         func(r *Record) { r.VMAFFrames = 119 },
		"vmaf above 100":      func(r *Record) { r.VMAFMean = 101; r.VMAFMax = 101 },
		"vmaf below 0":        func(r *Record) { r.VMAFMean = -1; r.VMAFMin = -1 },
		"inverted vmaf range": func(r *Record) { r.VMAFMin = 99; r.VMAFMax = 80 },
		"mean outside range":  func(r *Record) { r.VMAFMean = 99.9 },
		"no encode key":       func(r *Record) { r.EncodeKey = "" },
		"no score key":        func(r *Record) { r.ScoreKey = "" },
		"no source hash":      func(r *Record) { r.SourceSHA256 = "" },
	}
	if err := record().Validate(); err != nil {
		t.Fatalf("the clean fixture must validate: %v", err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := record()
			mutate(&r)
			if err := r.Validate(); err == nil {
				t.Errorf("Validate accepted a record with %s", name)
			}
		})
	}
}

func TestBitsPerFrame(t *testing.T) {
	r := record()
	if got, want := r.BitsPerFrame(), 200000.0*8/120; got != want {
		t.Errorf("BitsPerFrame = %g, want %g", got, want)
	}
	r.Frames = 0
	if got := r.BitsPerFrame(); got != 0 {
		t.Errorf("BitsPerFrame with no frames = %g, want 0", got)
	}
}

func TestStoreRoundTripAndCacheHit(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("sk"); err != nil || ok {
		t.Fatalf("empty store reported hit=%v err=%v", ok, err)
	}
	rec := record()
	if err := s.Put(rec); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Get("sk")
	if err != nil || !ok {
		t.Fatalf("after Put: hit=%v err=%v", ok, err)
	}
	if got.VMAFMean != rec.VMAFMean || got.Bytes != rec.Bytes || got.EncodeCanonical != rec.EncodeCanonical {
		t.Errorf("record did not survive the round trip: %+v", got)
	}
}

func TestStoreRefusesToWriteAnInvalidRecord(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	bad := record()
	bad.VMAFFrames = 1
	if err := s.Put(bad); err == nil {
		t.Error("Put stored a record whose score covered the wrong number of frames")
	}
	if _, err := os.Stat(s.Path(bad.ScoreKey)); err == nil {
		t.Error("Put left a file behind after refusing the record")
	}
}

// A record that is present but not a valid measurement must be an error, not a
// miss: re-running over it would hide whatever corrupted it.
func TestStoreReportsCorruptRecordRatherThanMissing(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	if err := os.WriteFile(s.Path("sk"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("sk"); err == nil || ok {
		t.Errorf("Get on unparseable record returned hit=%v err=%v", ok, err)
	}

	rec := record()
	rec.VMAFMean = 150
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(s.Path("sk2"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("sk2"); err == nil || ok {
		t.Errorf("Get on an impossible score returned hit=%v err=%v", ok, err)
	}
}

func TestStoreRejectsRecordFiledUnderTheWrongKey(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	rec := record()
	b, _ := json.Marshal(rec) // ScoreKey "sk"
	if err := os.WriteFile(s.Path("other"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.Get("other")
	if err == nil || !strings.Contains(err.Error(), "score key") {
		t.Errorf("Get = %v, want a complaint about the key mismatch", err)
	}
}

func TestStoreAllIsSortedAndSkipsTempFiles(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	for i, spec := range [][3]int{{1, 800, 20}, {0, 400, 20}, {0, 800, 40}, {0, 800, 20}} {
		r := record()
		r.ShotIndex, r.Height, r.CRF = spec[0], spec[1], spec[2]
		r.Width = r.Height * 1920 / 800
		r.ScoreKey = string(rune('a' + i))
		if err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	// A partial write in progress must not be read back as a result.
	if err := os.WriteFile(filepath.Join(s.Dir, ".tmp-x.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	recs, err := s.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("All returned %d records, want 4", len(recs))
	}
	want := [][3]int{{0, 800, 20}, {0, 800, 40}, {0, 400, 20}, {1, 800, 20}}
	for i, w := range want {
		if got := [3]int{recs[i].ShotIndex, recs[i].Height, recs[i].CRF}; got != w {
			t.Errorf("record %d = %v, want %v", i, got, w)
		}
	}
}

func TestIndexRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "grid.json")
	idx := Index{
		Schema: IndexSchema, Manifest: "shots.json", SourcePath: "s.mkv", SourceSHA256: "deadbeef",
		SourceWidth: 1920, SourceHeight: 800, FPSNum: 24, FPSDen: 1,
		Shots: 2, GridPoints: 4, EncodeKey: "ek",
		ToolVersions: map[string]string{"ffmpeg": "7.1.1"},
		Records:      []Record{record()},
	}
	if err := WriteIndex(path, idx); err != nil {
		t.Fatal(err)
	}
	got, err := LoadIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Shots != 2 || got.GridPoints != 4 || len(got.Records) != 1 || got.Records[0].VMAFMean != 95.5 {
		t.Errorf("index did not survive the round trip: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".tmp-grid.json")); err == nil {
		t.Error("WriteIndex left its temp file behind")
	}
}

func TestLoadIndexRejectsUnknownSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grid.json")
	if err := os.WriteFile(path, []byte(`{"schema":"other/1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIndex(path); err == nil {
		t.Error("LoadIndex accepted an unknown schema")
	}
}

func mezzShot() Shot {
	return Shot{
		Shot: shots.Shot{Index: 3, StartFrame: 208, EndFrame: 299, Frames: 91},
		Key:  "mk", Path: filepath.Join("mezz", "shot_003_mk.mkv"),
	}
}

func mezzMeta(s Shot) MezzMeta {
	return MezzMeta{
		Schema: MezzMetaSchema, Key: s.Key, ShotIndex: s.Shot.Index,
		StartFrame: s.Shot.StartFrame, EndFrame: s.Shot.EndFrame, Frames: s.Shot.Frames,
		Width: 1920, Height: 800, Bytes: 12345, Codec: MezzanineCodec,
	}
}

func TestMezzMetaRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.mkv.json")
	want := mezzMeta(mezzShot())
	if err := WriteMeta(path, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadMeta(path)
	if err != nil || !ok {
		t.Fatalf("ReadMeta: ok=%v err=%v", ok, err)
	}
	if *got != want {
		t.Errorf("sidecar did not survive the round trip: %+v", got)
	}
}

// A missing sidecar is not an error: the clip may predate it, and the caller
// must fall back to counting frames rather than refusing to run.
func TestReadMetaTreatsAMissingSidecarAsAbsent(t *testing.T) {
	_, ok, err := ReadMeta(filepath.Join(t.TempDir(), "nope.json"))
	if ok || err != nil {
		t.Errorf("ReadMeta on a missing file: ok=%v err=%v", ok, err)
	}
}

func TestReadMetaRejectsCorruptOrForeignSidecars(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadMeta(bad); err == nil || ok {
		t.Errorf("ReadMeta on unparseable sidecar: ok=%v err=%v", ok, err)
	}
	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, []byte(`{"schema":"other/1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadMeta(other); err == nil || ok {
		t.Errorf("ReadMeta accepted an unknown schema: ok=%v err=%v", ok, err)
	}
}

// Matches is what decides whether a multi-gigabyte decode is skipped, so every
// field it guards must be able to reject.
func TestMezzMetaMatchesRejectsEachMismatch(t *testing.T) {
	s := mezzShot()
	if !mezzMeta(s).Matches(s, 1920, 800, 12345) {
		t.Fatal("the clean fixture must match")
	}
	cases := map[string]func(*MezzMeta){
		"different key":         func(m *MezzMeta) { m.Key = "other" },
		"different shot":        func(m *MezzMeta) { m.ShotIndex = 4 },
		"different start":       func(m *MezzMeta) { m.StartFrame = 207 },
		"different end":         func(m *MezzMeta) { m.EndFrame = 300 },
		"different frame count": func(m *MezzMeta) { m.Frames = 90 },
		"different width":       func(m *MezzMeta) { m.Width = 1918 },
		"different height":      func(m *MezzMeta) { m.Height = 798 },
		"different size":        func(m *MezzMeta) { m.Bytes = 12346 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := mezzMeta(s)
			mutate(&m)
			if m.Matches(s, 1920, 800, 12345) {
				t.Errorf("Matches accepted a sidecar with a %s", name)
			}
		})
	}
	// A clip that has changed size on disk since the sidecar was written must
	// not be trusted, even if every recorded field is right.
	if mezzMeta(s).Matches(s, 1920, 800, 999) {
		t.Error("Matches accepted a clip whose size on disk no longer matches the sidecar")
	}
}

func TestMetaPathSitsBesideTheClip(t *testing.T) {
	s := mezzShot()
	if got, want := s.MetaPath(), s.Path+".json"; got != want {
		t.Errorf("MetaPath = %q, want %q", got, want)
	}
}
