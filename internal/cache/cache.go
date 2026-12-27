// Package cache derives content-addressed keys for encode and score jobs.
//
// A key is a hash of a job's *inputs*, never of its output. Phase 0 measured
// two byte-identical SVT-AV1 encodes landing in .mkv containers with different
// file hashes, because Matroska embeds a random segment UID; an output-hash
// cache would therefore miss on every rerun. Keying on inputs also means a
// cached result can be trusted before the output is produced, which is what
// lets a worker in Phase 4 skip a job without downloading its artifact.
//
// Every value that can move a measured number belongs in the key. The canonical
// string each key is derived from is stored alongside the result, so a
// surprising cache miss can be explained by diffing two canonical strings
// rather than by guessing.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// Encode holds every input that can change an encode's bytes.
type Encode struct {
	// SourceSHA256 identifies the content being encoded. The source *path* is
	// deliberately absent: moving the repository must not invalidate the cache.
	SourceSHA256 string
	StartFrame   int
	EndFrame     int // exclusive

	Width   int
	Height  int
	CRF     int
	Preset  int
	Encoder string
	PixFmt  string
	// Threads is part of the key because SVT-AV1's parallelism affects its
	// rate-control decisions, so two thread counts can produce different bytes
	// for the same requested quality.
	Threads  int
	SvtParms string
	FPSNum   int
	FPSDen   int

	// Tools is the pinned toolchain identity (toolver.Versions.Key()).
	Tools string
}

// Canonical renders the inputs as a stable, human-readable string. Field order
// is fixed here rather than taken from a map, so the key never depends on Go's
// map iteration order.
func (e Encode) Canonical() string {
	return join([][2]string{
		{"kind", "encode/1"},
		{"source_sha256", e.SourceSHA256},
		{"frames", fmt.Sprintf("%d..%d", e.StartFrame, e.EndFrame)},
		{"size", fmt.Sprintf("%dx%d", e.Width, e.Height)},
		{"crf", fmt.Sprint(e.CRF)},
		{"preset", fmt.Sprint(e.Preset)},
		{"encoder", e.Encoder},
		{"pix_fmt", e.PixFmt},
		{"threads", fmt.Sprint(e.Threads)},
		{"svt_params", e.SvtParms},
		{"fps", fmt.Sprintf("%d/%d", e.FPSNum, e.FPSDen)},
		{"tools", e.Tools},
	})
}

// Key is the cache key for this encode.
func (e Encode) Key() string { return hash(e.Canonical()) }

// Score holds every input that can change a VMAF score.
type Score struct {
	// EncodeKey chains the two caches: changing anything about the encode
	// changes the score key too, so a stale score can never be paired with a
	// freshly produced encode.
	EncodeKey string

	// Reference identity and geometry. The distorted input is upscaled to this
	// size before comparison, so it is part of what was measured.
	SourceSHA256 string
	StartFrame   int
	EndFrame     int
	RefWidth     int
	RefHeight    int

	UpscaleFlags string
	ModelPath    string

	// VMAF thread count is deliberately absent: libvmaf splits frames across
	// threads but pools the per-frame scores identically either way, so
	// including it would discard every cached score the moment Phase 4 changes
	// a worker's threading. internal/ffx's ffmpeg-tagged integration test
	// checks that claim against the real library rather than assuming it.
}

// Canonical renders the scoring inputs as a stable string.
func (s Score) Canonical() string {
	return join([][2]string{
		{"kind", "score/1"},
		{"encode_key", s.EncodeKey},
		{"source_sha256", s.SourceSHA256},
		{"frames", fmt.Sprintf("%d..%d", s.StartFrame, s.EndFrame)},
		{"ref_size", fmt.Sprintf("%dx%d", s.RefWidth, s.RefHeight)},
		{"upscale", s.UpscaleFlags},
		{"model", s.ModelPath},
	})
}

// Key is the cache key for this score.
func (s Score) Key() string { return hash(s.Canonical()) }

// Mezzanine holds the inputs for a per-shot lossless extraction.
type Mezzanine struct {
	SourceSHA256 string
	StartFrame   int
	EndFrame     int
	Codec        string
	Tools        string
}

// Canonical renders the extraction inputs as a stable string.
func (m Mezzanine) Canonical() string {
	return join([][2]string{
		{"kind", "mezzanine/1"},
		{"source_sha256", m.SourceSHA256},
		{"frames", fmt.Sprintf("%d..%d", m.StartFrame, m.EndFrame)},
		{"codec", m.Codec},
		{"tools", m.Tools},
	})
}

// Key is the cache key for this extraction.
func (m Mezzanine) Key() string { return hash(m.Canonical()) }

// join renders ordered key/value pairs one per line. Newline and the field
// separator are both rejected inside values, so no two distinct input sets can
// render to the same canonical string.
func join(pairs [][2]string) string {
	var b strings.Builder
	for _, kv := range pairs {
		b.WriteString(kv[0])
		b.WriteByte('=')
		b.WriteString(escape(kv[1]))
		b.WriteByte('\n')
	}
	return b.String()
}

// escape makes a value unambiguous inside the canonical form: a value
// containing a newline must not be able to look like two fields.
func escape(v string) string {
	r := strings.NewReplacer("\\", "\\\\", "\n", "\\n", "=", "\\=")
	return r.Replace(v)
}

func hash(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// Short returns the first n hex characters of a key, for filenames and logs.
// Keys stay full-length in stored records; this is only ever cosmetic.
func Short(key string, n int) string {
	if n <= 0 || n > len(key) {
		return key
	}
	return key[:n]
}

// Fields parses a canonical string back into ordered pairs, so two keys that
// unexpectedly differ can be diffed field by field.
func Fields(canonical string) [][2]string {
	var out [][2]string
	for _, line := range strings.Split(strings.TrimRight(canonical, "\n"), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out = append(out, [2]string{k, v})
	}
	return out
}

// Diff names the fields in which two canonical strings disagree.
func Diff(a, b string) []string {
	am, bm := map[string]string{}, map[string]string{}
	for _, kv := range Fields(a) {
		am[kv[0]] = kv[1]
	}
	for _, kv := range Fields(b) {
		bm[kv[0]] = kv[1]
	}
	var keys []string
	for k := range am {
		keys = append(keys, k)
	}
	for k := range bm {
		if _, ok := am[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		if am[k] != bm[k] {
			out = append(out, fmt.Sprintf("%s: %q != %q", k, am[k], bm[k]))
		}
	}
	return out
}
