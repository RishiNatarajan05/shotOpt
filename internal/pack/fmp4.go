package pack

import (
	"encoding/binary"
	"fmt"
	"os"
)

// This file lays independently-muxed fMP4 segments onto one media timeline.
//
// Each shot is remuxed by its own ffmpeg invocation, and every invocation
// writes a segment that starts at decode time zero: ffmpeg rebases each output
// it produces, and neither -output_ts_offset nor -copyts changes what lands in
// the file's timing boxes. Played in sequence, every segment therefore claims
// to begin where the previous one began.
//
// Measured consequence, before this fix: a two-segment playlist of a 28-frame
// shot followed by a 132-frame shot decoded to 132 frames. The first segment
// was discarded, because the second announced an earlier decode time. After
// the fix, the same playlist decodes to 160.
//
// Two fields carry the segment's position on the timeline: baseMediaDecodeTime
// in the track fragment decode time box, and earliest_presentation_time in the
// segment index. Both are rewritten here, chained so that each segment starts
// exactly where the previous one ended. Chaining measured durations rather
// than recomputing each start from a frame number means the timeline has no
// gaps and no overlaps even when a duration is not a whole number of ticks.
//
// This is what a CMAF packager does; it is done here rather than delegated
// because ffmpeg has no option that does it across separate invocations.

const (
	boxHeaderSize = 8
	// boxSizeExtended marks a box whose real size follows the header as 64 bits.
	boxSizeExtended = 1
)

// fragTiming is what a segment contributes to the timeline.
type fragTiming struct {
	Timescale uint32
	Duration  uint64 // in Timescale units
}

// Seconds is the segment's duration, used for EXTINF.
//
// It comes from the segment's own index rather than from the frame count and
// frame rate, because the playlist has to describe the media that is actually
// there. Where the two disagree it is because the encode's container
// quantised its timestamps, and a playlist that papers over that would drift
// against the media it points at.
func (f fragTiming) Seconds() float64 {
	if f.Timescale == 0 {
		return 0
	}
	return float64(f.Duration) / float64(f.Timescale)
}

type boxRef struct {
	offset  int // start of the box
	header  int // header length: 8, or 16 for a 64-bit size
	size    int
	payload int // offset of the first byte after the header
}

// findBoxes locates every box of a type, descending only into containers that
// can hold the timing boxes this file rewrites.
func findBoxes(data []byte, start, end int, typ string) ([]boxRef, error) {
	var out []boxRef
	off := start
	for off+boxHeaderSize <= end {
		size := int(binary.BigEndian.Uint32(data[off : off+4]))
		kind := string(data[off+4 : off+8])
		header := boxHeaderSize
		switch {
		case size == boxSizeExtended:
			if off+16 > end {
				return nil, fmt.Errorf("truncated 64-bit box header at %d", off)
			}
			size = int(binary.BigEndian.Uint64(data[off+8 : off+16]))
			header = 16
		case size == 0:
			size = end - off
		}
		if size < header || off+size > end {
			return nil, fmt.Errorf("box %q at %d claims size %d, which does not fit", kind, off, size)
		}
		if kind == typ {
			out = append(out, boxRef{offset: off, header: header, size: size, payload: off + header})
		}
		if kind == "moof" || kind == "traf" {
			nested, err := findBoxes(data, off+header, off+size, typ)
			if err != nil {
				return nil, err
			}
			out = append(out, nested...)
		}
		off += size
	}
	return out, nil
}

// retimeSegment rewrites a segment's timing boxes so it begins at baseTime,
// and reports its timescale and duration so the caller can place the next one.
//
// It is strict about structure: a segment with no index, or with more than one
// fragment, is rejected rather than half-patched. Every segment this project
// writes is a single fragment covering one shot, so anything else means the
// muxer did something unexpected and the timeline would be wrong.
func retimeSegment(path string, baseTime uint64) (fragTiming, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fragTiming{}, err
	}
	sidx, err := findBoxes(data, 0, len(data), "sidx")
	if err != nil {
		return fragTiming{}, fmt.Errorf("%s: %w", path, err)
	}
	tfdt, err := findBoxes(data, 0, len(data), "tfdt")
	if err != nil {
		return fragTiming{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(sidx) != 1 {
		return fragTiming{}, fmt.Errorf("%s has %d segment index boxes, expected exactly 1", path, len(sidx))
	}
	if len(tfdt) != 1 {
		return fragTiming{}, fmt.Errorf("%s has %d fragment decode time boxes, expected exactly 1", path, len(tfdt))
	}

	timing, err := patchSidx(data, sidx[0], baseTime)
	if err != nil {
		return fragTiming{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := patchTfdt(data, tfdt[0], baseTime); err != nil {
		return fragTiming{}, fmt.Errorf("%s: %w", path, err)
	}

	// Rewrite in place via a temp file and rename, like every other artifact
	// this project produces: a crash here must not leave a segment whose
	// timing is half updated.
	dir := path + ".retime"
	if err := os.WriteFile(dir, data, 0o644); err != nil {
		return fragTiming{}, err
	}
	if err := os.Rename(dir, path); err != nil {
		os.Remove(dir)
		return fragTiming{}, err
	}
	return timing, nil
}

// patchSidx sets earliest_presentation_time and reads back the timescale and
// the subsegment duration. Layout is ISO/IEC 14496-12 SegmentIndexBox.
func patchSidx(data []byte, b boxRef, baseTime uint64) (fragTiming, error) {
	p := b.payload
	if p+4 > len(data) {
		return fragTiming{}, fmt.Errorf("segment index box is truncated")
	}
	version := data[p]
	p += 4 // version and flags
	p += 4 // reference_ID
	if p+4 > len(data) {
		return fragTiming{}, fmt.Errorf("segment index box is truncated")
	}
	timescale := binary.BigEndian.Uint32(data[p : p+4])
	p += 4
	if timescale == 0 {
		return fragTiming{}, fmt.Errorf("segment index box declares a zero timescale")
	}

	switch version {
	case 0:
		if baseTime > 0xFFFFFFFF {
			return fragTiming{}, fmt.Errorf(
				"timeline position %d does not fit the 32-bit field this segment uses", baseTime)
		}
		if p+8 > len(data) {
			return fragTiming{}, fmt.Errorf("segment index box is truncated")
		}
		binary.BigEndian.PutUint32(data[p:p+4], uint32(baseTime))
		p += 8 // earliest_presentation_time and first_offset
	case 1:
		if p+16 > len(data) {
			return fragTiming{}, fmt.Errorf("segment index box is truncated")
		}
		binary.BigEndian.PutUint64(data[p:p+8], baseTime)
		p += 16
	default:
		return fragTiming{}, fmt.Errorf("segment index box version %d is not one this code understands", version)
	}

	p += 2 // reserved
	if p+2 > len(data) {
		return fragTiming{}, fmt.Errorf("segment index box is truncated")
	}
	refCount := binary.BigEndian.Uint16(data[p : p+2])
	p += 2
	if refCount == 0 {
		return fragTiming{}, fmt.Errorf("segment index box references nothing")
	}
	// Sum every reference's duration: the segment's length is all of them,
	// not just the first, even though this project's segments have one.
	var total uint64
	for i := 0; i < int(refCount); i++ {
		if p+12 > len(data) {
			return fragTiming{}, fmt.Errorf("segment index box is truncated at reference %d", i)
		}
		total += uint64(binary.BigEndian.Uint32(data[p+4 : p+8]))
		p += 12
	}
	if total == 0 {
		return fragTiming{}, fmt.Errorf("segment index box declares a zero duration")
	}
	return fragTiming{Timescale: timescale, Duration: total}, nil
}

// patchTfdt sets baseMediaDecodeTime.
func patchTfdt(data []byte, b boxRef, baseTime uint64) error {
	p := b.payload
	if p+4 > len(data) {
		return fmt.Errorf("fragment decode time box is truncated")
	}
	version := data[p]
	p += 4 // version and flags
	switch version {
	case 0:
		if baseTime > 0xFFFFFFFF {
			return fmt.Errorf("timeline position %d does not fit the 32-bit field this segment uses", baseTime)
		}
		if p+4 > len(data) {
			return fmt.Errorf("fragment decode time box is truncated")
		}
		binary.BigEndian.PutUint32(data[p:p+4], uint32(baseTime))
	case 1:
		if p+8 > len(data) {
			return fmt.Errorf("fragment decode time box is truncated")
		}
		binary.BigEndian.PutUint64(data[p:p+8], baseTime)
	default:
		return fmt.Errorf("fragment decode time box version %d is not one this code understands", version)
	}
	return nil
}
