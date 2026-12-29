package chaos

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// goodRecord builds a record that passes grid.Record.Validate, so a test can
// corrupt exactly one thing and know that is what the checker caught.
func goodRecord(key string) grid.Record {
	return grid.Record{
		Schema:        grid.RecordSchema,
		ShotIndex:     0,
		StartFrame:    0,
		EndFrame:      48,
		Frames:        48,
		Fraction:      0.5,
		Width:         960,
		Height:        540,
		CRF:           32,
		SourcePath:    "work/sources/clip.mkv",
		SourceSHA256:  "deadbeef",
		SourceWidth:   1920,
		SourceHeight:  1080,
		FPSNum:        24,
		FPSDen:        1,
		Bytes:         1000,
		EncodedFrames: 48,
		DurationSec:   2,
		BitrateKbps:   4,
		EncodeSeconds: 1,
		VMAFMean:      93.5,
		VMAFMin:       90,
		VMAFMax:       96,
		VMAFHarmonic:  93.4,
		VMAFFrames:    48,
		ScoreSeconds:  1,
		EncodeKey:     "enc-" + key,
		ScoreKey:      key,
		CreatedAt:     time.Unix(0, 0).UTC(),
	}
}

// artifactTree lays out an artifact root the way a real run does: records in
// <root>/grid named by score key, encodes wherever the record points.
func artifactTree(t *testing.T, recs map[string]grid.Record) string {
	t.Helper()
	root := t.TempDir()
	gridDir := filepath.Join(root, "grid")
	encDir := filepath.Join(root, "encodes")
	for _, d := range []string{gridDir, encDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for key, rec := range recs {
		if rec.EncodePath == "" && rec.Bytes > 0 {
			rec.EncodePath = filepath.Join(encDir, key+".mkv")
			if err := os.WriteFile(rec.EncodePath, make([]byte, rec.Bytes), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gridDir, key+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestArtifactCheckPassesOnACleanTree(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{
		"aaa": goodRecord("aaa"),
		"bbb": goodRecord("bbb"),
	})
	chk, rep := CheckArtifacts(root)
	if !chk.OK {
		t.Fatalf("clean tree failed: %s %v", chk.Detail, chk.Offends)
	}
	if rep.Records != 2 || rep.Encodes != 2 {
		t.Errorf("counted %d records and %d encodes, want 2 and 2", rep.Records, rep.Encodes)
	}
	if rep.LeakedTmp != 0 {
		t.Errorf("found %d temp files in a clean tree", rep.LeakedTmp)
	}
}

func TestArtifactCheckCatchesARecordThatDoesNotParse(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{"aaa": goodRecord("aaa")})
	// A record truncated mid-write is what a non-atomic Put would leave.
	if err := os.WriteFile(filepath.Join(root, "grid", "trunc.json"), []byte(`{"schema":"shot`), 0o644); err != nil {
		t.Fatal(err)
	}
	chk, _ := CheckArtifacts(root)
	if chk.OK {
		t.Fatal("a truncated record passed")
	}
	if !strings.Contains(strings.Join(chk.Offends, " "), "does not parse") {
		t.Errorf("offenders do not name the parse failure: %v", chk.Offends)
	}
}

func TestArtifactCheckCatchesARecordThatContradictsItself(t *testing.T) {
	rec := goodRecord("aaa")
	rec.VMAFFrames = 12 // scored fewer frames than the shot has
	root := artifactTree(t, map[string]grid.Record{"aaa": rec})
	chk, _ := CheckArtifacts(root)
	if chk.OK {
		t.Fatal("a record whose VMAF covered the wrong frames passed")
	}
	if !strings.Contains(strings.Join(chk.Offends, " "), "vmaf scored 12 frames") {
		t.Errorf("offenders do not explain the contradiction: %v", chk.Offends)
	}
}

func TestArtifactCheckCatchesAnEncodeThatIsTheWrongSize(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{"aaa": goodRecord("aaa")})
	// Truncating the encode is what a torn write would leave: the record
	// still parses and still validates, and only the bytes on disk disagree.
	enc := filepath.Join(root, "encodes", "aaa.mkv")
	if err := os.WriteFile(enc, make([]byte, 400), 0o644); err != nil {
		t.Fatal(err)
	}
	chk, _ := CheckArtifacts(root)
	if chk.OK {
		t.Fatal("a truncated encode passed")
	}
	joined := strings.Join(chk.Offends, " ")
	if !strings.Contains(joined, "400 bytes on disk") || !strings.Contains(joined, "says 1000") {
		t.Errorf("offenders do not report both sizes: %v", chk.Offends)
	}
}

func TestArtifactCheckCatchesAMissingEncode(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{"aaa": goodRecord("aaa")})
	if err := os.Remove(filepath.Join(root, "encodes", "aaa.mkv")); err != nil {
		t.Fatal(err)
	}
	chk, _ := CheckArtifacts(root)
	if chk.OK {
		t.Fatal("a record pointing at a missing encode passed")
	}
	if !strings.Contains(strings.Join(chk.Offends, " "), "encode missing") {
		t.Errorf("offenders do not name the missing encode: %v", chk.Offends)
	}
}

// A record at the wrong filename means a rename landed somewhere unintended.
// The cache looks records up by path, so this would serve one grid point's
// measurement for another's.
func TestArtifactCheckCatchesARecordFiledUnderTheWrongKey(t *testing.T) {
	rec := goodRecord("aaa")
	rec.ScoreKey = "bbb"
	root := artifactTree(t, map[string]grid.Record{"aaa": rec})
	chk, _ := CheckArtifacts(root)
	if chk.OK {
		t.Fatal("a misfiled record passed")
	}
	if !strings.Contains(strings.Join(chk.Offends, " "), "holds score key bbb") {
		t.Errorf("offenders do not name the mismatch: %v", chk.Offends)
	}
}

// A SIGKILL between creating a temp file and renaming it leaves the temp
// behind. That is garbage, not corruption, and the checker must count it
// without failing: nothing reads a ".tmp-" path, and calling it a failure
// would make every chaos run fail for a reason that is by design.
func TestLeakedTempFilesAreCountedButDoNotFailTheCheck(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{"aaa": goodRecord("aaa")})
	writeTmp := func(parts ...string) {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("half written"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTmp("grid", ".tmp-aaa.json")
	writeTmp("encodes", ".tmp-bbb.mkv")
	writeTmp("hls", "shot0", ".tmp-seg.m4s")

	chk, rep := CheckArtifacts(root)
	if !chk.OK {
		t.Fatalf("leaked temp files failed the check: %s %v", chk.Detail, chk.Offends)
	}
	if rep.LeakedTmp != 3 {
		t.Errorf("counted %d leaked temp files, want 3", rep.LeakedTmp)
	}
	if rep.Records != 1 {
		t.Errorf("a temp file was counted as a record: %d records", rep.Records)
	}
}

func TestALeakedTempDirectoryCountsOnceNotPerFileInside(t *testing.T) {
	root := artifactTree(t, map[string]grid.Record{"aaa": goodRecord("aaa")})
	dir := filepath.Join(root, "hls", ".tmp-shot3")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a.m4s", "b.m4s", "c.m4s"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, rep := CheckArtifacts(root)
	if rep.LeakedTmp != 1 {
		t.Errorf("counted %d, want the directory counted once", rep.LeakedTmp)
	}
}

func TestArtifactCheckOnAnEmptyTreeReportsNothingRatherThanFailing(t *testing.T) {
	chk, rep := CheckArtifacts(t.TempDir())
	if !chk.OK {
		t.Fatalf("an empty tree failed: %s", chk.Detail)
	}
	if rep.Records != 0 {
		t.Errorf("counted %d records in an empty tree", rep.Records)
	}
}

func TestSelectionCheckPassesOnIdenticalBytes(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.json")
	b := filepath.Join(dir, "b.json")
	body := []byte(`{"schema":"shotopt.selection/1","shots":[]}`)
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	chk := CheckSelections(a, b)
	if !chk.OK {
		t.Fatalf("identical files failed: %s %v", chk.Detail, chk.Offends)
	}
	if !strings.Contains(chk.Detail, "byte-identical") {
		t.Errorf("detail does not say what was compared: %q", chk.Detail)
	}
}

func TestSelectionCheckFailsOnOneDifferentByte(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.json")
	b := filepath.Join(dir, "b.json")
	if err := os.WriteFile(a, []byte(`{"crf":32}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte(`{"crf":33}`), 0o644); err != nil {
		t.Fatal(err)
	}
	chk := CheckSelections(a, b)
	if chk.OK {
		t.Fatal("a different selection passed")
	}
	if len(chk.Offends) != 2 {
		t.Errorf("want both hashes reported, got %v", chk.Offends)
	}
}

// A chaos run that never got far enough to write a selection must fail
// invariant 4, not pass it by comparing nothing.
func TestSelectionCheckFailsWhenTheChaosRunWroteNothing(t *testing.T) {
	dir := t.TempDir()
	b := filepath.Join(dir, "b.json")
	if err := os.WriteFile(b, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	chk := CheckSelections(filepath.Join(dir, "missing.json"), b)
	if chk.OK {
		t.Fatal("a missing selection passed")
	}
	if !strings.Contains(chk.Detail, "chaos run selection") {
		t.Errorf("detail does not say which side was missing: %q", chk.Detail)
	}
}

func TestChecksAggregateIntoOneVerdict(t *testing.T) {
	pass := Check{Name: "x", OK: true}
	fail := Check{Name: "y"}
	all := Checks{Terminal: pass, OneResult: pass, Artifacts: pass, Selections: pass}
	if !all.OK() {
		t.Error("four passing checks did not aggregate to a pass")
	}
	if got := all.Failed(); len(got) != 0 {
		t.Errorf("Failed() returned %v on a clean run", got)
	}

	all.Artifacts = Check{Name: "no_corrupt_artifact"}
	all.Selections = fail
	if all.OK() {
		t.Error("a broken invariant aggregated to a pass")
	}
	got := all.Failed()
	if len(got) != 2 || got[0] != "no_corrupt_artifact" || got[1] != "y" {
		t.Errorf("Failed() = %v, want both broken checks in order", got)
	}
}

func TestOffenderListsAreCappedButSayHowMuchWasLeftOut(t *testing.T) {
	in := make([]string, 57)
	for i := range in {
		in[i] = "offender"
	}
	got := capped(in, 20)
	if len(got) != 21 {
		t.Fatalf("got %d entries, want 20 plus a tail line", len(got))
	}
	if got[20] != "... and 37 more" {
		t.Errorf("tail line is %q", got[20])
	}
	short := []string{"a", "b"}
	if out := capped(short, 20); len(out) != 2 {
		t.Errorf("a short list was altered: %v", out)
	}
}

func TestRecoveriesCountOnlyKillsThatCaughtALease(t *testing.T) {
	r := Result{Faults: []FaultOutcome{
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 2, Recovery: 18 * time.Second, Recovered: true},
		// Caught the worker idle: measures scheduling luck, not recovery.
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 0, Recovery: time.Millisecond, Recovered: true},
		// Never fired, because the run finished first.
		{Fault: Fault{Kind: FaultKill}, HeldAtFault: 3, Recovery: 5 * time.Second, Recovered: true},
		// Timed out: reporting it as a recovery time would understate nothing
		// and overstate the success rate, so it is excluded and the run fails
		// its terminal-state invariant instead.
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 1, Recovery: 99 * time.Second},
		// A pause is not a recovery measurement.
		{Fault: Fault{Kind: FaultPause}, Fired: true, HeldAtFault: 1, Recovered: true},
		{Fault: Fault{Kind: FaultDBRestart}, Fired: true, Recovery: 3 * time.Second, Recovered: true},
	}}
	got := r.Recoveries()
	if len(got) != 1 || got[0] != 18*time.Second {
		t.Errorf("Recoveries() = %v, want just the one kill that caught a lease", got)
	}
}

func TestARecoverySampleIsBoundedByTheLeaseItHadLeft(t *testing.T) {
	reap := 3750 * time.Millisecond
	cases := []struct {
		name      string
		recovery  time.Duration
		leaseLeft time.Duration
		want      bool
	}{
		{"a full lease left, reaped at the first tick after expiry",
			15 * time.Second, 14 * time.Second, true},
		{"reaped the instant the lease expired",
			14 * time.Second, 14 * time.Second, true},
		{"reaped a whole reap interval after expiry",
			17750 * time.Millisecond, 14 * time.Second, true},
		{"faster than the lease it had left is impossible",
			9 * time.Second, 14 * time.Second, false},
		{"slower than lease plus a reap interval needs explaining",
			25 * time.Second, 14 * time.Second, false},

		// The case that motivated carrying the lease per sample: a worker
		// that could not heartbeat through a database outage dies holding a
		// nearly expired lease, so it recovers far faster than a full lease
		// would allow. A single batch-wide window called this a violation.
		{"a nearly expired lease explains a fast recovery",
			6200 * time.Millisecond, 4 * time.Second, true},

		// An already expired lease clamps at both ends. Before the clamp the
		// upper bound went negative and every such sample was reported as
		// out of bounds.
		{"an already expired lease is reaped within one interval",
			2 * time.Second, -3 * time.Second, true},
		{"an already expired lease reaped immediately",
			0, -3 * time.Second, true},
		{"an already expired lease taking longer than an interval",
			5 * time.Second, -3 * time.Second, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := RecoverySample{Recovery: c.recovery, LeaseLeft: c.leaseLeft}
			if got := s.InBound(reap); got != c.want {
				t.Errorf("InBound(%s) = %v for recovery %s with %s of lease left, want %v",
					reap, got, c.recovery, c.leaseLeft, c.want)
			}
		})
	}
}

func TestRecoverySamplesCarryTheLeaseThatBoundsThem(t *testing.T) {
	r := Result{Faults: []FaultOutcome{
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 1,
			LeaseLeftAtFault: 14 * time.Second, Recovery: 15 * time.Second, Recovered: true},
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 2,
			LeaseLeftAtFault: 4 * time.Second, Recovery: 6 * time.Second, Recovered: true},
		{Fault: Fault{Kind: FaultKill}, Fired: true, HeldAtFault: 0,
			Recovery: time.Millisecond, Recovered: true},
	}}
	got := r.RecoverySamples()
	if len(got) != 2 {
		t.Fatalf("got %d samples, want the two kills that caught a lease: %+v", len(got), got)
	}
	if got[0].LeaseLeft != 14*time.Second || got[1].LeaseLeft != 4*time.Second {
		t.Errorf("samples lost their lease context: %+v", got)
	}
	// The compact form must agree with the detailed one.
	times := r.Recoveries()
	if len(times) != 2 || times[0] != got[0].Recovery || times[1] != got[1].Recovery {
		t.Errorf("Recoveries() = %v disagrees with RecoverySamples() = %+v", times, got)
	}
}

func TestSoonestExpiryPicksTheLeaseThatGoesFirst(t *testing.T) {
	now := time.Now()
	got := soonestExpiry([]queue.HeldLease{
		{ID: 1, Expires: now.Add(20 * time.Second)},
		{ID: 2, Expires: now.Add(3 * time.Second)},
		{ID: 3, Expires: now.Add(11 * time.Second)},
	})
	// The reaper takes the first one to expire, so that is what bounds
	// recovery. Allow a little slack for the clock reading.
	if got < 2500*time.Millisecond || got > 3500*time.Millisecond {
		t.Errorf("soonestExpiry = %s, want about 3s", got)
	}
	if got := soonestExpiry(nil); got != 0 {
		t.Errorf("soonestExpiry(nil) = %s, want 0", got)
	}
}

func TestSoonestExpiryGoesNegativeForAnAlreadyExpiredLease(t *testing.T) {
	// A worker that could not heartbeat holds a lease the table already
	// considers expired. Reporting that as zero would hide why its recovery
	// was fast.
	got := soonestExpiry([]queue.HeldLease{{ID: 1, Expires: time.Now().Add(-5 * time.Second)}})
	if got > -4500*time.Millisecond {
		t.Errorf("soonestExpiry = %s, want about -5s", got)
	}
}

// A database outage inside the recovery window widens the bound, because the
// reaper is a query: nothing can be reclaimed while Postgres is down, however
// long ago the lease expired.
//
// This came from a real run. w1 was killed with 11.8 s of lease left, its
// lease expired at about 36.9 s, Postgres went down at 37.2 s for 8.8 s, and
// the job was reclaimed 23.8 s after the kill -- well past lease plus reap.
// Without the overlap the bound reports that correct behaviour as a violation.
func TestADatabaseOutageWidensTheRecoveryBound(t *testing.T) {
	reap := 3750 * time.Millisecond
	cases := []struct {
		name   string
		sample RecoverySample
		want   bool
	}{
		{"the run that motivated this: 23.8s with 8.8s of outage",
			RecoverySample{Recovery: 23800 * time.Millisecond,
				LeaseLeft: 11800 * time.Millisecond, OutageOverlap: 8800 * time.Millisecond}, true},

		// Seed 11 of the first twenty-run batch. The reaper's tick interval
		// is 3.75 s and the lease expired 3.1 s before the outage began, so
		// no tick had yet had the chance to notice; only the first tick after
		// the database returned could do the work. The ceiling has to allow
		// for that extra interval, and the first version did not: it reported
		// 27.02 s and this sample was 29.10 s.
		{"seed 11: the reaper had no tick before the outage began",
			RecoverySample{Recovery: 29100 * time.Millisecond,
				LeaseLeft: 14460 * time.Millisecond, OutageOverlap: 8810 * time.Millisecond}, true},
		{"seed 11 would have failed the ceiling that omitted the resume interval",
			RecoverySample{Recovery: 29100 * time.Millisecond,
				LeaseLeft: 14460 * time.Millisecond, OutageOverlap: 8810*time.Millisecond - 1}, true},
		{"the same sample with no outage recorded would be a violation",
			RecoverySample{Recovery: 23800 * time.Millisecond,
				LeaseLeft: 11800 * time.Millisecond}, false},
		{"an outage does not excuse an unbounded wait",
			RecoverySample{Recovery: 90 * time.Second,
				LeaseLeft: 11800 * time.Millisecond, OutageOverlap: 8800 * time.Millisecond}, false},
		// The resume interval is granted once, not per failed tick: an outage
		// must not become a blank cheque.
		{"one resume interval, not many",
			RecoverySample{Recovery: 11800*time.Millisecond + 8800*time.Millisecond + 3*3750*time.Millisecond,
				LeaseLeft: 11800 * time.Millisecond, OutageOverlap: 8800 * time.Millisecond}, false},
		// With no outage the ceiling stays tight: lease left plus one
		// interval, and nothing more.
		{"no outage means no resume interval",
			RecoverySample{Recovery: 14 * time.Second,
				LeaseLeft: 9 * time.Second}, false},
		{"an outage never lowers the floor",
			RecoverySample{Recovery: 2 * time.Second,
				LeaseLeft: 11800 * time.Millisecond, OutageOverlap: 8800 * time.Millisecond}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.sample.InBound(reap); got != c.want {
				t.Errorf("InBound = %v, want %v for %+v", got, c.want, c.sample)
			}
		})
	}
}

func TestOutageOverlapMeasuresOnlyTheIntersection(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(d) }

	d := &Driver{outages: []outageWindow{
		{Start: at(10 * time.Second), End: at(18 * time.Second)},
		{Start: at(40 * time.Second), End: at(45 * time.Second)},
	}}

	cases := []struct {
		name     string
		from, to time.Duration
		want     time.Duration
	}{
		{"a window entirely before any outage", 0, 5 * time.Second, 0},
		{"a window entirely between two outages", 20 * time.Second, 30 * time.Second, 0},
		{"a window containing one outage whole", 5 * time.Second, 25 * time.Second, 8 * time.Second},
		{"a window overlapping the start of an outage", 5 * time.Second, 14 * time.Second, 4 * time.Second},
		{"a window overlapping the end of an outage", 15 * time.Second, 25 * time.Second, 3 * time.Second},
		{"a window inside an outage", 12 * time.Second, 16 * time.Second, 4 * time.Second},
		{"a window spanning both outages", 0, 60 * time.Second, 13 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := d.outageOverlap(at(c.from), at(c.to))
			if got != c.want {
				t.Errorf("outageOverlap = %s, want %s", got, c.want)
			}
		})
	}
}

// An outage that has not finished is treated as running to the end of the
// window being asked about. It has not ended, so every moment after it began
// was spent unable to reach the queue.
func TestAnOngoingOutageCountsUpToTheEndOfTheWindow(t *testing.T) {
	now := time.Now()
	d := &Driver{outages: []outageWindow{{Start: now.Add(10 * time.Second)}}}
	got := d.outageOverlap(now, now.Add(25*time.Second))
	if got != 15*time.Second {
		t.Errorf("outageOverlap = %s, want 15s", got)
	}
}

func TestNoOutagesMeansNoOverlap(t *testing.T) {
	now := time.Now()
	d := &Driver{}
	if got := d.outageOverlap(now, now.Add(time.Minute)); got != 0 {
		t.Errorf("outageOverlap = %s with no outages recorded", got)
	}
}

func TestBeginOutageRecordsAWindowThatCloses(t *testing.T) {
	d := &Driver{}
	start := time.Now()
	end := d.beginOutage()
	time.Sleep(20 * time.Millisecond)
	end()

	if len(d.outages) != 1 {
		t.Fatalf("recorded %d outages, want 1", len(d.outages))
	}
	w := d.outages[0]
	if w.End.IsZero() {
		t.Error("the outage window was never closed")
	}
	if !w.Start.After(start.Add(-time.Second)) || w.End.Before(w.Start) {
		t.Errorf("window %v..%v is not a sane interval", w.Start, w.End)
	}
	if got := d.outageOverlap(start, time.Now()); got < 15*time.Millisecond {
		t.Errorf("overlap %s does not cover the recorded outage", got)
	}
}

// A kill whose victim's leases could not be read still counts as a fault that
// fired -- the worker really was killed -- but it yields no recovery sample,
// because nothing is known about what it was holding. Reporting it as a
// zero-second recovery would be the worst of both worlds.
func TestAKillWhoseLeasesCouldNotBeReadYieldsNoSample(t *testing.T) {
	r := Result{Faults: []FaultOutcome{
		{Fault: Fault{Kind: FaultKill}, Fired: true, Recovered: true,
			SampleErr: "dial tcp 127.0.0.1:5434: connect: connection refused"},
		{Fault: Fault{Kind: FaultKill}, Fired: true, Recovered: true,
			HeldAtFault: 1, LeaseLeftAtFault: 12 * time.Second, Recovery: 14 * time.Second},
	}}
	got := r.RecoverySamples()
	if len(got) != 1 {
		t.Fatalf("got %d samples, want only the one that was measured: %+v", len(got), got)
	}
	if got[0].Recovery != 14*time.Second {
		t.Errorf("kept the wrong sample: %+v", got[0])
	}
}

// Advanced is what separates a run that outran its deadline from one that
// stalled. Both reach the deadline and both leave jobs unfinished, so a
// timeout with no progress evidence is ambiguous -- including a real hang,
// which is the thing the phase exists to catch.
func TestAdvancedSeparatesASlowRunFromAStalledOne(t *testing.T) {
	sample := func(at time.Duration, done int) ProgressSample {
		return ProgressSample{At: at, Done: done}
	}

	t.Run("a run still finishing jobs", func(t *testing.T) {
		r := Result{Progress: []ProgressSample{
			sample(30*time.Second, 100), sample(60*time.Second, 200),
			sample(90*time.Second, 310), sample(120*time.Second, 420),
		}}
		got, ok := r.Advanced(60 * time.Second)
		if !ok {
			t.Fatal("no verdict from four samples")
		}
		if got != 220 {
			t.Errorf("advanced %d in the last 60s, want 220", got)
		}
	})

	t.Run("a run that stopped making progress", func(t *testing.T) {
		r := Result{Progress: []ProgressSample{
			sample(30*time.Second, 100), sample(60*time.Second, 500),
			sample(90*time.Second, 500), sample(120*time.Second, 500),
		}}
		got, ok := r.Advanced(60 * time.Second)
		if !ok {
			t.Fatal("no verdict from four samples")
		}
		if got != 0 {
			t.Errorf("advanced %d, want 0 for a stalled run", got)
		}
	})

	t.Run("too few samples gives no verdict rather than zero", func(t *testing.T) {
		// "no evidence" and "no progress" are different answers, and
		// reporting the first as the second would call a short run a stall.
		for _, p := range [][]ProgressSample{nil, {sample(5*time.Second, 10)}} {
			if _, ok := (Result{Progress: p}).Advanced(60 * time.Second); ok {
				t.Errorf("got a verdict from %d samples", len(p))
			}
		}
	})

	t.Run("a window longer than the run uses everything there is", func(t *testing.T) {
		r := Result{Progress: []ProgressSample{
			sample(5*time.Second, 10), sample(10*time.Second, 40),
		}}
		got, ok := r.Advanced(time.Hour)
		if !ok || got != 30 {
			t.Errorf("Advanced = %d, %v; want 30, true", got, ok)
		}
	})
}
