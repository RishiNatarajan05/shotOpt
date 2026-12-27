// Package pack turns a per-shot selection into a playable HLS stream.
//
// The hard part is that consecutive shots can be at different resolutions.
// That is the whole point of per-shot encoding, and it is also the thing a
// naive packaging step gets wrong: concatenating encodes of different sizes
// into one track produces a file that either fails to mux or silently scales.
//
// HLS handles it properly. Each shot becomes one fragmented-MP4 segment with
// its own initialisation segment, referenced by EXT-X-MAP, and a resolution
// change is marked with EXT-X-DISCONTINUITY so the player resets its decoder
// instead of assuming the geometry is unchanged. This works because Phase 2
// encoded every shot as a closed GOP starting on a keyframe with no references
// across shot boundaries (D5), so each segment is independently decodable.
package pack

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/RishiNatarajan05/shotopt/internal/ffx"
	"github.com/RishiNatarajan05/shotopt/internal/opt"
)

// Segment is one packaged shot.
type Segment struct {
	ShotIndex   int     `json:"shot_index"`
	Frames      int     `json:"frames"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	CRF         int     `json:"crf"`
	DurationSec float64 `json:"duration_sec"`
	Bytes       int64   `json:"bytes"`
	File        string  `json:"file"`
	InitFile    string  `json:"init_file"`
	NewInit     bool    `json:"new_init"`
	VMAF        float64 `json:"vmaf"`
}

// Report describes a packaged stream.
type Report struct {
	Dir             string    `json:"dir"`
	Master          string    `json:"master"`
	Media           string    `json:"media"`
	Segments        []Segment `json:"segments"`
	InitSegments    int       `json:"init_segments"`
	Discontinuities int       `json:"discontinuities"`
	TotalFrames     int       `json:"total_frames"`
	TotalBytes      int64     `json:"total_bytes"`
	DurationSec     float64   `json:"duration_sec"`
	Codecs          string    `json:"codecs"`
	MaxWidth        int       `json:"max_width"`
	MaxHeight       int       `json:"max_height"`
	BandwidthBps    int       `json:"bandwidth_bps"`
}

// Packager writes an HLS stream from a selection.
type Packager struct {
	FFX ffx.Runner
	Log io.Writer
}

func (p *Packager) logf(format string, a ...any) {
	if p.Log == nil {
		return
	}
	fmt.Fprintf(p.Log, format+"\n", a...)
}

// Package writes the stream into dir, replacing whatever was there.
//
// Everything is built in a sibling temp directory and renamed into place, so
// an interrupted run never leaves a half-written playlist pointing at
// segments that do not exist.
func (p *Packager) Package(ctx context.Context, sel *opt.Selection, dir string) (Report, error) {
	if err := sel.Validate(); err != nil {
		return Report{}, err
	}
	parent, base := filepath.Split(strings.TrimRight(dir, string(os.PathSeparator)))
	if parent == "" {
		parent = "."
	}
	tmpDir := filepath.Join(parent, ".tmp-"+base)
	if err := os.RemoveAll(tmpDir); err != nil {
		return Report{}, err
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return Report{}, err
	}
	defer os.RemoveAll(tmpDir)

	rep := Report{Dir: dir, Master: "master.m3u8", Media: "stream.m3u8"}
	initByHash := map[string]string{}
	var lastInit string
	var lastW, lastH int
	var maxLevel int
	tier := "M"

	// Running position on the media timeline, in the segments' own timescale.
	var baseTime uint64
	var timescale uint32

	for _, pick := range sel.Result.Solution.Picks {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		seg, initName, level, timing, err := p.packShot(ctx, pick, tmpDir, initByHash, baseTime)
		if err != nil {
			return Report{}, fmt.Errorf("shot %d: %w", pick.ShotIndex, err)
		}
		// Every segment must share one timescale, or chaining durations would
		// be adding numbers in different units.
		if timescale == 0 {
			timescale = timing.Timescale
		} else if timing.Timescale != timescale {
			return Report{}, fmt.Errorf("shot %d uses timescale %d, earlier segments use %d",
				pick.ShotIndex, timing.Timescale, timescale)
		}
		baseTime += timing.Duration
		if level > maxLevel {
			maxLevel = level
		}
		seg.NewInit = initName != lastInit
		if pick.Width != lastW || pick.Height != lastH {
			if lastW != 0 {
				rep.Discontinuities++
			}
			lastW, lastH = pick.Width, pick.Height
		}
		lastInit = initName

		rep.Segments = append(rep.Segments, seg)
		rep.TotalFrames += seg.Frames
		rep.TotalBytes += seg.Bytes
		rep.DurationSec += seg.DurationSec
		if seg.Width > rep.MaxWidth {
			rep.MaxWidth = seg.Width
		}
		if seg.Height > rep.MaxHeight {
			rep.MaxHeight = seg.Height
		}
	}
	rep.InitSegments = len(initByHash)

	// The codec string advertises the hardest thing in the stream, because a
	// player decides whether it can play the whole stream from this one value.
	rep.Codecs = fmt.Sprintf("av01.0.%02d%s.08", maxLevel, tier)
	if rep.DurationSec > 0 {
		rep.BandwidthBps = int(math.Ceil(float64(rep.TotalBytes) * 8 / rep.DurationSec))
	}

	if err := writeMediaPlaylist(filepath.Join(tmpDir, rep.Media), rep); err != nil {
		return Report{}, err
	}
	if err := writeMasterPlaylist(filepath.Join(tmpDir, rep.Master), rep); err != nil {
		return Report{}, err
	}

	if err := os.RemoveAll(dir); err != nil {
		return Report{}, err
	}
	if err := os.Rename(tmpDir, dir); err != nil {
		return Report{}, err
	}
	return rep, nil
}

// packShot remuxes one chosen encode into a fragmented-MP4 segment.
//
// The encode is copied, never re-encoded: the bitstream in the segment is
// byte-for-byte the one Phase 2 measured, so the VMAF score attached to this
// shot still describes what a viewer receives. Re-encoding here would quietly
// invalidate every number in the report.
func (p *Packager) packShot(ctx context.Context, pick opt.Candidate, dir string, initByHash map[string]string, baseTime uint64) (Segment, string, int, fragTiming, error) {
	work := filepath.Join(dir, fmt.Sprintf(".work-%03d", pick.ShotIndex))
	if err := os.MkdirAll(work, 0o755); err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}
	defer os.RemoveAll(work)

	playlist, err := p.FFX.SegmentFMP4(ctx, ffx.FMP4Spec{Input: pick.EncodePath, Dir: work})
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}

	segName, _, err := parseSingleSegment(playlist)
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}

	// Verify through the playlist, not the media segment on its own. A
	// fragmented-MP4 segment carries no track header; it is only decodable
	// together with its initialisation segment, which is precisely why HLS
	// has EXT-X-MAP. Probing the playlist exercises that pairing, which is
	// the thing that has to work.
	info, err := p.FFX.Probe(ctx, playlist, true)
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, fmt.Errorf("packaged segment does not decode with its init segment: %w", err)
	}
	if info.NumFrames != pick.Frames {
		return Segment{}, "", 0, fragTiming{}, fmt.Errorf("packaged segment has %d frames, the shot has %d", info.NumFrames, pick.Frames)
	}
	if info.Width != pick.Width || info.Height != pick.Height {
		return Segment{}, "", 0, fragTiming{}, fmt.Errorf("packaged segment is %dx%d, the chosen encode is %dx%d",
			info.Width, info.Height, pick.Width, pick.Height)
	}
	segPath := filepath.Join(work, segName)
	initPath := filepath.Join(work, "init.mp4")

	// Place this segment on the running timeline.
	timing, err := retimeSegment(segPath, baseTime)
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}
	duration := timing.Seconds()

	// Shots at the same resolution produce identical initialisation segments.
	// Hashing them means one file is stored per distinct geometry and
	// EXT-X-MAP only changes where the geometry actually does, which is the
	// signal a player uses to reconfigure its decoder.
	sum, err := hashFile(initPath)
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}
	initName, seen := initByHash[sum]
	if !seen {
		initName = fmt.Sprintf("init_%s.mp4", sum[:12])
		if err := os.Rename(initPath, filepath.Join(dir, initName)); err != nil {
			return Segment{}, "", 0, fragTiming{}, err
		}
		initByHash[sum] = initName
	}

	finalName := fmt.Sprintf("seg_%03d.m4s", pick.ShotIndex)
	if err := os.Rename(segPath, filepath.Join(dir, finalName)); err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}
	fi, err := os.Stat(filepath.Join(dir, finalName))
	if err != nil {
		return Segment{}, "", 0, fragTiming{}, err
	}

	p.logf("  shot %03d  %4dx%-4d crf %-3d %7.3fs  %8.1f KiB  init %s",
		pick.ShotIndex, pick.Width, pick.Height, pick.CRF, duration,
		float64(fi.Size())/1024, initName)

	return Segment{
		ShotIndex: pick.ShotIndex, Frames: info.NumFrames,
		Width: info.Width, Height: info.Height, CRF: pick.CRF,
		DurationSec: duration, Bytes: fi.Size(),
		File: finalName, InitFile: initName, VMAF: pick.Quality,
	}, initName, av1Level(info.Width, info.Height), timing, nil
}

// parseSingleSegment reads the throwaway playlist ffmpeg wrote and returns the
// segment's name and the duration ffmpeg declared for it.
//
// The duration is taken from ffmpeg rather than computed from the frame count,
// because it has to describe the media timeline the muxer actually wrote. A
// playlist whose EXTINF disagrees with its segment is the kind of thing that
// plays fine in one player and stutters in another.
func parseSingleSegment(playlist string) (string, float64, error) {
	f, err := os.Open(playlist)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	var duration float64
	var name string
	var count int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "#EXTINF:") {
			v := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
			duration, err = strconv.ParseFloat(v, 64)
			if err != nil {
				return "", 0, fmt.Errorf("parse %s: bad EXTINF %q", playlist, v)
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name = filepath.Base(line)
		count++
	}
	if err := sc.Err(); err != nil {
		return "", 0, err
	}
	if count != 1 {
		return "", 0, fmt.Errorf("%s lists %d segments; one shot must produce exactly one segment", playlist, count)
	}
	if duration <= 0 {
		return "", 0, fmt.Errorf("%s declares a duration of %g", playlist, duration)
	}
	return name, duration, nil
}

// av1Level maps a frame size to the AV1 level index used in the codec string.
// Only the picture-size part of the level definition is considered, which is
// what distinguishes the levels these resolutions can land in; the value is
// advertised to players and is deliberately conservative.
func av1Level(w, h int) int {
	pixels := w * h
	switch {
	case pixels <= 147456: // 2.0
		return 0
	case pixels <= 278784: // 2.1
		return 1
	case pixels <= 665856: // 3.0
		return 4
	case pixels <= 1065024: // 3.1
		return 5
	case pixels <= 2359296: // 4.0
		return 8
	default: // 4.1 and above
		return 9
	}
}

func hashFile(path string) (string, error) {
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

func writeAtomic(path, body string) error {
	dir, base := filepath.Split(path)
	tmp := filepath.Join(dir, ".tmp-"+base)
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// MediaPlaylist renders the per-segment playlist. It is separated from writing
// so its exact text can be asserted in a test without touching ffmpeg.
func MediaPlaylist(rep Report) string {
	var b strings.Builder
	target := 0
	for _, s := range rep.Segments {
		if t := int(math.Ceil(s.DurationSec)); t > target {
			target = t
		}
	}
	b.WriteString("#EXTM3U\n")
	// Version 7 is the minimum for fragmented MP4 segments and EXT-X-MAP.
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", target)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	// Every segment starts on a keyframe and references nothing outside
	// itself, which is exactly what this tag promises.
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	var prevInit string
	var prevW, prevH int
	for _, s := range rep.Segments {
		if prevW != 0 && (s.Width != prevW || s.Height != prevH) {
			// Tells the player the stream's geometry changes here, so it
			// reconfigures instead of assuming continuity.
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if s.InitFile != prevInit {
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", s.InitFile)
			prevInit = s.InitFile
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n", s.DurationSec)
		b.WriteString(s.File + "\n")
		prevW, prevH = s.Width, s.Height
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func writeMediaPlaylist(path string, rep Report) error {
	return writeAtomic(path, MediaPlaylist(rep))
}

// MasterPlaylist renders the multivariant playlist. There is one variant: this
// project optimises a single rendition per shot rather than building a ladder
// of renditions, and a master playlist is still written because that is the
// URL a player is normally given.
func MasterPlaylist(rep Report) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	// RESOLUTION advertises the largest frame in the stream; smaller shots are
	// genuinely smaller, which is the point of per-shot encoding.
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=%q,RESOLUTION=%dx%d\n",
		rep.BandwidthBps, rep.Codecs, rep.MaxWidth, rep.MaxHeight)
	b.WriteString(rep.Media + "\n")
	return b.String()
}

func writeMasterPlaylist(path string, rep Report) error {
	return writeAtomic(path, MasterPlaylist(rep))
}

// Resolutions summarises how many segments use each frame size.
func (r Report) Resolutions() []string {
	counts := map[string]int{}
	for _, s := range r.Segments {
		counts[fmt.Sprintf("%dx%d", s.Width, s.Height)]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s x%d", k, counts[k]))
	}
	return out
}
