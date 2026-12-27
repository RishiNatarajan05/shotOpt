package pack

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ------------------------------------------------------------------ box parsing

func box(typ string, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[0:4], uint32(len(b)))
	copy(b[4:8], typ)
	copy(b[8:], payload)
	return b
}

// sidxPayload builds a version-0 segment index with one reference.
func sidxPayload(timescale, ept, duration uint32) []byte {
	p := make([]byte, 0, 32)
	p = append(p, 0, 0, 0, 0) // version 0, flags
	p = append(p, 0, 0, 0, 1) // reference_ID
	p = be32(p, timescale)
	p = be32(p, ept)
	p = be32(p, 0)      // first_offset
	p = append(p, 0, 0) // reserved
	p = append(p, 0, 1) // reference_count
	p = be32(p, 1000)   // reference type and size
	p = be32(p, duration)
	p = be32(p, 0x90000000) // SAP fields
	return p
}

func tfdtPayload(base uint32) []byte {
	p := []byte{0, 0, 0, 0}
	return be32(p, base)
}

func be32(p []byte, v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return append(p, b[:]...)
}

// segment builds a minimal but structurally real fMP4 media segment.
func segment(timescale, ept, duration, tfdt uint32) []byte {
	var out []byte
	out = append(out, box("styp", []byte("msdhmsix"))...)
	out = append(out, box("sidx", sidxPayload(timescale, ept, duration))...)
	traf := box("tfdt", tfdtPayload(tfdt))
	out = append(out, box("moof", box("traf", traf))...)
	out = append(out, box("mdat", make([]byte, 16))...)
	return out
}

func TestFindBoxesDescendsIntoFragments(t *testing.T) {
	data := segment(16000, 0, 18656, 0)
	sidx, err := findBoxes(data, 0, len(data), "sidx")
	if err != nil || len(sidx) != 1 {
		t.Fatalf("sidx: %d boxes, err %v", len(sidx), err)
	}
	// tfdt is nested two levels inside moof, so this fails if the walker does
	// not descend.
	tfdt, err := findBoxes(data, 0, len(data), "tfdt")
	if err != nil || len(tfdt) != 1 {
		t.Fatalf("tfdt: %d boxes, err %v", len(tfdt), err)
	}
	none, err := findBoxes(data, 0, len(data), "moov")
	if err != nil || len(none) != 0 {
		t.Errorf("moov: %d boxes, err %v", len(none), err)
	}
}

func TestFindBoxesRejectsAnImpossibleSize(t *testing.T) {
	data := box("sidx", make([]byte, 8))
	binary.BigEndian.PutUint32(data[0:4], 9999) // larger than the buffer
	if _, err := findBoxes(data, 0, len(data), "sidx"); err == nil {
		t.Error("findBoxes accepted a box claiming to be larger than the file")
	}
}

// ------------------------------------------------------------------ retiming

func writeSegment(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seg.m4s")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTiming(t *testing.T, path string) (ept, tfdt uint32) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := findBoxes(data, 0, len(data), "sidx")
	f, _ := findBoxes(data, 0, len(data), "tfdt")
	if len(s) != 1 || len(f) != 1 {
		t.Fatalf("expected one sidx and one tfdt, got %d and %d", len(s), len(f))
	}
	ept = binary.BigEndian.Uint32(data[s[0].payload+12 : s[0].payload+16])
	tfdt = binary.BigEndian.Uint32(data[f[0].payload+4 : f[0].payload+8])
	return
}

// The whole point of retiming: a segment muxed at decode time zero must be
// movable onto the timeline, in both boxes that record its position.
func TestRetimeSegmentSetsBothTimingFields(t *testing.T) {
	path := writeSegment(t, segment(16000, 0, 18656, 0))
	got, err := retimeSegment(path, 50000)
	if err != nil {
		t.Fatal(err)
	}
	if got.Timescale != 16000 || got.Duration != 18656 {
		t.Errorf("timing = %+v, want timescale 16000 duration 18656", got)
	}
	if s := got.Seconds(); s < 1.165 || s > 1.167 {
		t.Errorf("Seconds = %g, want about 1.166", s)
	}
	ept, tfdt := readTiming(t, path)
	if ept != 50000 {
		t.Errorf("earliest_presentation_time = %d, want 50000", ept)
	}
	if tfdt != 50000 {
		t.Errorf("baseMediaDecodeTime = %d, want 50000", tfdt)
	}
}

// Chaining each segment's own duration is what keeps the timeline free of
// gaps and overlaps; recomputing each start independently would not.
func TestRetimedSegmentsTileTheTimeline(t *testing.T) {
	durations := []uint32{18656, 87984, 32000}
	var base uint64
	var starts, ends []uint64
	for _, d := range durations {
		path := writeSegment(t, segment(16000, 0, d, 0))
		timing, err := retimeSegment(path, base)
		if err != nil {
			t.Fatal(err)
		}
		starts = append(starts, base)
		base += timing.Duration
		ends = append(ends, base)
	}
	for i := 1; i < len(starts); i++ {
		if starts[i] != ends[i-1] {
			t.Errorf("segment %d starts at %d but the previous one ends at %d", i, starts[i], ends[i-1])
		}
	}
}

func TestRetimeSegmentRejectsMalformedSegments(t *testing.T) {
	// No index at all.
	noSidx := append(box("styp", []byte("msdh")), box("moof", box("traf", box("tfdt", tfdtPayload(0))))...)
	if _, err := retimeSegment(writeSegment(t, noSidx), 0); err == nil {
		t.Error("retimeSegment accepted a segment with no index box")
	}
	// Two fragments: this project writes one segment per shot, so two means
	// the muxer split it and the timeline would be wrong.
	two := segment(16000, 0, 1000, 0)
	two = append(two, box("moof", box("traf", box("tfdt", tfdtPayload(0))))...)
	if _, err := retimeSegment(writeSegment(t, two), 0); err == nil {
		t.Error("retimeSegment accepted a segment with two fragments")
	}
	// Zero timescale would make every duration meaningless.
	if _, err := retimeSegment(writeSegment(t, segment(0, 0, 1000, 0)), 0); err == nil {
		t.Error("retimeSegment accepted a zero timescale")
	}
	// Zero duration would stall the timeline.
	if _, err := retimeSegment(writeSegment(t, segment(16000, 0, 0, 0)), 0); err == nil {
		t.Error("retimeSegment accepted a zero duration")
	}
}

// A 32-bit field cannot hold an arbitrary timeline position. Overflowing it
// silently would corrupt the stream in a way that only shows up hours in.
func TestRetimeSegmentRefusesToOverflowA32BitField(t *testing.T) {
	path := writeSegment(t, segment(16000, 0, 1000, 0))
	if _, err := retimeSegment(path, 1<<33); err == nil {
		t.Error("retimeSegment wrote a timeline position too large for the field")
	}
	if !strings.Contains(mustErr(t, path, 1<<33), "32-bit") {
		t.Error("the error does not explain that the field is too narrow")
	}
}

func mustErr(t *testing.T, path string, base uint64) string {
	t.Helper()
	_, err := retimeSegment(path, base)
	if err == nil {
		t.Fatal("expected an error")
	}
	return err.Error()
}

// ------------------------------------------------------------------ playlists

func report(sizes [][2]int) Report {
	r := Report{Media: "stream.m3u8", Codecs: "av01.0.08M.08", BandwidthBps: 1000}
	for i, wh := range sizes {
		init := "init_a.mp4"
		if wh[0] != sizes[0][0] {
			init = "init_b.mp4"
		}
		r.Segments = append(r.Segments, Segment{
			ShotIndex: i, Frames: 24, Width: wh[0], Height: wh[1],
			DurationSec: 1.0, File: "seg_00" + string(rune('0'+i)) + ".m4s", InitFile: init,
		})
		if wh[0] > r.MaxWidth {
			r.MaxWidth, r.MaxHeight = wh[0], wh[1]
		}
	}
	return r
}

func TestMediaPlaylistMarksResolutionChanges(t *testing.T) {
	pl := MediaPlaylist(report([][2]int{{1920, 800}, {1920, 800}, {960, 400}, {1920, 800}}))

	if n := strings.Count(pl, "#EXT-X-DISCONTINUITY"); n != 2 {
		t.Errorf("playlist has %d discontinuity tags, want 2 (down to 960 and back up)\n%s", n, pl)
	}
	// A player needs a new initialisation segment exactly where the geometry
	// changes, and must not be sent one where it does not.
	if n := strings.Count(pl, "#EXT-X-MAP"); n != 3 {
		t.Errorf("playlist has %d EXT-X-MAP tags, want 3\n%s", n, pl)
	}
	for _, want := range []string{
		"#EXT-X-VERSION:7", // required for fMP4 and EXT-X-MAP
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		"#EXT-X-ENDLIST",
	} {
		if !strings.Contains(pl, want) {
			t.Errorf("playlist is missing %s\n%s", want, pl)
		}
	}
}

func TestMediaPlaylistHasNoDiscontinuityWhenResolutionIsConstant(t *testing.T) {
	pl := MediaPlaylist(report([][2]int{{1920, 800}, {1920, 800}, {1920, 800}}))
	if strings.Contains(pl, "#EXT-X-DISCONTINUITY") {
		t.Errorf("a constant-resolution stream should carry no discontinuity tag\n%s", pl)
	}
	if n := strings.Count(pl, "#EXT-X-MAP"); n != 1 {
		t.Errorf("a constant-resolution stream needs one EXT-X-MAP, found %d", n)
	}
}

func TestMediaPlaylistTargetDurationCoversEverySegment(t *testing.T) {
	r := report([][2]int{{1920, 800}, {1920, 800}})
	r.Segments[1].DurationSec = 9.5
	pl := MediaPlaylist(r)
	// The spec requires TARGETDURATION to be at least the longest segment,
	// rounded up; a player may stall otherwise.
	if !strings.Contains(pl, "#EXT-X-TARGETDURATION:10") {
		t.Errorf("TARGETDURATION does not cover a 9.5 s segment\n%s", pl)
	}
}

func TestMasterPlaylistAdvertisesTheStream(t *testing.T) {
	r := report([][2]int{{1920, 800}, {960, 400}})
	pl := MasterPlaylist(r)
	for _, want := range []string{
		`BANDWIDTH=1000`,
		`CODECS="av01.0.08M.08"`,
		`RESOLUTION=1920x800`, // the largest frame in the stream
		"stream.m3u8",
	} {
		if !strings.Contains(pl, want) {
			t.Errorf("master playlist is missing %s\n%s", want, pl)
		}
	}
}

// ------------------------------------------------------------------ misc

func TestParseSingleSegment(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.m3u8")
	os.WriteFile(good, []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.148000,\nseg_0.m4s\n#EXT-X-ENDLIST\n"), 0o644)
	name, dur, err := parseSingleSegment(good)
	if err != nil || name != "seg_0.m4s" || dur != 1.148 {
		t.Errorf("parseSingleSegment = %q, %g, %v", name, dur, err)
	}

	// Two segments means the muxer split a shot, which would put a boundary
	// where no keyframe was planned.
	two := filepath.Join(dir, "two.m3u8")
	os.WriteFile(two, []byte("#EXTM3U\n#EXTINF:1.0,\na.m4s\n#EXTINF:1.0,\nb.m4s\n"), 0o644)
	if _, _, err := parseSingleSegment(two); err == nil {
		t.Error("parseSingleSegment accepted a playlist with two segments")
	}

	none := filepath.Join(dir, "none.m3u8")
	os.WriteFile(none, []byte("#EXTM3U\n#EXT-X-ENDLIST\n"), 0o644)
	if _, _, err := parseSingleSegment(none); err == nil {
		t.Error("parseSingleSegment accepted a playlist with no segments")
	}
}

func TestAV1LevelRisesWithFrameSize(t *testing.T) {
	sizes := [][2]int{{638, 266}, {960, 400}, {1276, 532}, {1920, 800}}
	prev := -1
	for _, s := range sizes {
		l := av1Level(s[0], s[1])
		if l < prev {
			t.Errorf("%dx%d maps to level %d, below the smaller frame's %d", s[0], s[1], l, prev)
		}
		prev = l
	}
}

func TestResolutionsSummary(t *testing.T) {
	r := report([][2]int{{1920, 800}, {960, 400}, {1920, 800}})
	got := strings.Join(r.Resolutions(), ", ")
	if got != "1920x800 x2, 960x400 x1" {
		t.Errorf("Resolutions = %q", got)
	}
}
