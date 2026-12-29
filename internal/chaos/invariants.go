package chaos

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/RishiNatarajan05/shotopt/internal/grid"
	"github.com/RishiNatarajan05/shotopt/internal/queue"
)

// The four invariants Phase 5 checks after every chaos run. Each is a
// separate function so a failure names which one broke, and each returns the
// evidence rather than a bool, so a failure can be debugged from the report
// without rerunning.

// Check is one invariant's result.
type Check struct {
	Name    string   `json:"name"`
	OK      bool     `json:"ok"`
	Detail  string   `json:"detail"`
	Offends []string `json:"offenders,omitempty"`
}

// Checks is the full set, in the order Phase 5 lists them.
type Checks struct {
	Terminal   Check `json:"every_job_terminal"`
	OneResult  Check `json:"at_most_one_result_per_job"`
	Artifacts  Check `json:"no_corrupt_artifact"`
	Selections Check `json:"selections_match_clean_run"`
}

func (c Checks) All() []Check {
	return []Check{c.Terminal, c.OneResult, c.Artifacts, c.Selections}
}

// OK is true only when every invariant held.
func (c Checks) OK() bool {
	for _, chk := range c.All() {
		if !chk.OK {
			return false
		}
	}
	return true
}

// Failed names the invariants that broke.
func (c Checks) Failed() []string {
	var out []string
	for _, chk := range c.All() {
		if !chk.OK {
			out = append(out, chk.Name)
		}
	}
	return out
}

// CheckTerminal asserts invariant 1: every job reached done or dead.
//
// Note what this does *not* require: it does not require that no job died. A
// run where a job exhausted its retries and took its dependents down with it
// still satisfies this invariant -- the queue made a decision and recorded it.
// What the invariant forbids is a job left in limbo, which is what a hang, a
// lost lease, or a dependency counter that never reached zero would produce.
// The driver reports dead jobs separately, because on a clean source they
// should not happen and are worth seeing.
func CheckTerminal(ctx context.Context, q *queue.Queue, runID string) Check {
	stuck, err := q.NonTerminal(ctx, runID)
	if err != nil {
		return Check{Name: "every_job_terminal", Detail: "query failed: " + err.Error()}
	}
	if len(stuck) == 0 {
		return Check{Name: "every_job_terminal", OK: true, Detail: "no job left pending, ready or running"}
	}
	offs := make([]string, 0, len(stuck))
	for _, j := range stuck {
		offs = append(offs, fmt.Sprintf("job %d %s state=%s attempts=%d fence=%d worker=%q err=%q",
			j.ID, j.Ref(), j.State, j.Attempts, j.Fence, j.WorkerID, j.Error))
	}
	return Check{
		Name:    "every_job_terminal",
		Detail:  fmt.Sprintf("%d jobs never reached a terminal state", len(stuck)),
		Offends: capped(offs, 20),
	}
}

// CheckOneResult asserts invariant 2: no job has two accepted completions.
//
// The audit trail, not the jobs table, is what makes this checkable. The jobs
// table only ever holds the latest result, so a second commit that overwrote
// the first would leave no trace in it at all.
func CheckOneResult(ctx context.Context, q *queue.Queue, runID string) Check {
	dupes, err := q.DoubleCommits(ctx, runID)
	if err != nil {
		return Check{Name: "at_most_one_result_per_job", Detail: "query failed: " + err.Error()}
	}
	if len(dupes) == 0 {
		return Check{Name: "at_most_one_result_per_job", OK: true,
			Detail: "the commit trail holds one accepted completion per job"}
	}
	offs := make([]string, 0, len(dupes))
	for id, n := range dupes {
		offs = append(offs, fmt.Sprintf("job %d has %d accepted completions", id, n))
	}
	sort.Strings(offs)
	return Check{
		Name:    "at_most_one_result_per_job",
		Detail:  fmt.Sprintf("%d jobs committed more than once", len(dupes)),
		Offends: capped(offs, 20),
	}
}

// ArtifactReport is what the artifact check measured, kept so the driver can
// report leaked temp files without calling them a failure.
type ArtifactReport struct {
	Records   int `json:"records"`
	Encodes   int `json:"encodes_checked"`
	LeakedTmp int `json:"leaked_temp_files"`
}

// CheckArtifacts asserts invariant 3: no artifact on disk is corrupt.
//
// "Corrupt" means something a reader would trust and should not: a record that
// does not parse, a record whose fields contradict each other, a record whose
// encode is missing, or an encode whose size on disk disagrees with the byte
// count the record reports. The last of those is the one a SIGKILL during a
// write would produce if the write were not atomic, which is exactly the thing
// being tested.
//
// Leaked temp files are counted, not failed. A worker killed between creating
// its temp file and renaming it leaves one behind by design -- the hidden
// sibling is what makes the rename atomic. It is garbage, not corruption,
// because nothing reads a path starting with ".tmp-". Reporting the count
// keeps that distinction honest instead of quietly ignoring the files.
func CheckArtifacts(artifactRoot string) (Check, ArtifactReport) {
	const name = "no_corrupt_artifact"
	var rep ArtifactReport
	var offs []string

	recordDir := filepath.Join(artifactRoot, "grid")
	entries, err := os.ReadDir(recordDir)
	if err != nil && !os.IsNotExist(err) {
		return Check{Name: name, Detail: "read record dir: " + err.Error()}, rep
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		base := e.Name()
		if strings.HasPrefix(base, ".tmp-") {
			rep.LeakedTmp++
			continue
		}
		if !strings.HasSuffix(base, ".json") {
			continue
		}
		rep.Records++

		path := filepath.Join(recordDir, base)
		raw, err := os.ReadFile(path)
		if err != nil {
			offs = append(offs, fmt.Sprintf("%s: unreadable: %v", base, err))
			continue
		}
		var rec grid.Record
		if err := json.Unmarshal(raw, &rec); err != nil {
			offs = append(offs, fmt.Sprintf("%s: does not parse: %v", base, err))
			continue
		}
		if err := rec.Validate(); err != nil {
			offs = append(offs, fmt.Sprintf("%s: invalid: %v", base, err))
			continue
		}
		// The record file is named by its score key; a mismatch means a
		// rename landed a record at the wrong path.
		if want := strings.TrimSuffix(base, ".json"); rec.ScoreKey != want {
			offs = append(offs, fmt.Sprintf("%s: holds score key %s", base, rec.ScoreKey))
			continue
		}
		if rec.EncodePath == "" {
			continue
		}
		st, err := os.Stat(rec.EncodePath)
		if err != nil {
			offs = append(offs, fmt.Sprintf("%s: encode missing: %v", base, err))
			continue
		}
		rep.Encodes++
		if st.Size() != rec.Bytes {
			offs = append(offs, fmt.Sprintf("%s: encode is %d bytes on disk, record says %d",
				base, st.Size(), rec.Bytes))
		}
	}

	rep.LeakedTmp += countLeakedTemps(artifactRoot, recordDir)

	if len(offs) > 0 {
		return Check{
			Name:    name,
			Detail:  fmt.Sprintf("%d of %d artifacts are corrupt", len(offs), rep.Records),
			Offends: capped(offs, 20),
		}, rep
	}
	return Check{
		Name:   name,
		OK:     true,
		Detail: fmt.Sprintf("%d records parse and agree with %d encodes on disk", rep.Records, rep.Encodes),
	}, rep
}

// countLeakedTemps walks the artifact tree for abandoned temp siblings,
// skipping the record directory the caller already counted.
func countLeakedTemps(root, skipDir string) int {
	n := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == skipDir {
				return fs.SkipDir
			}
			if strings.HasPrefix(d.Name(), ".tmp-") {
				n++
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			n++
		}
		return nil
	})
	return n
}

// CheckSelections asserts invariant 4: the chaos run chose what a clean run
// chose.
//
// This is the invariant that matters most for the project's claim, and it is
// deliberately a byte comparison of selection.json rather than a tolerance on
// the numbers. The selection carries no timestamps and no wall times -- that
// was a Phase 3 decision -- so two runs that made the same decisions produce
// identical bytes. Anything else is a difference worth explaining, not
// rounding away.
func CheckSelections(got, want string) Check {
	const name = "selections_match_clean_run"
	gotSum, gotErr := fileSHA(got)
	if gotErr != nil {
		return Check{Name: name, Detail: "chaos run selection: " + gotErr.Error()}
	}
	wantSum, wantErr := fileSHA(want)
	if wantErr != nil {
		return Check{Name: name, Detail: "clean baseline selection: " + wantErr.Error()}
	}
	if gotSum == wantSum {
		return Check{Name: name, OK: true, Detail: "selection.json is byte-identical to the clean run (sha256 " + gotSum[:12] + ")"}
	}
	return Check{
		Name:    name,
		Detail:  "selection.json differs from the clean run",
		Offends: []string{"chaos  sha256 " + gotSum, "clean  sha256 " + wantSum},
	}
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// capped trims a long offender list, keeping the report readable while saying
// how much was left out. A chaos run that breaks one invariant usually breaks
// it for many jobs at once, and twenty examples is enough to see the pattern.
func capped(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	out := append([]string(nil), s[:n]...)
	return append(out, fmt.Sprintf("... and %d more", len(s)-n))
}
