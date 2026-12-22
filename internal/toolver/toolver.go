// Package toolver captures exact versions of the external tools whose output
// feeds every measurement in this project. Versions are part of the cache key
// (Phase 2): a libsvtav1 or libvmaf upgrade changes bits and scores, so results
// produced by a different toolchain must never be reused.
package toolver

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

// Versions is the set of tool identities behind a measurement.
type Versions struct {
	FFmpeg    string `json:"ffmpeg"`    // e.g. "7.1.1"
	SvtAv1    string `json:"svt_av1"`   // e.g. "3.1.0" ("" if undetectable)
	Libvmaf   string `json:"libvmaf"`   // e.g. "3.0.0" ("" if undetectable)
	Libraries string `json:"libraries"` // sorted "name=ver" list from ffmpeg -version
}

// Key returns a stable string for hashing into cache keys.
func (v Versions) Key() string {
	return strings.Join([]string{
		"ffmpeg=" + v.FFmpeg,
		"svtav1=" + v.SvtAv1,
		"libvmaf=" + v.Libvmaf,
		"libs=" + v.Libraries,
	}, ";")
}

var (
	reFFmpegVer = regexp.MustCompile(`^ffmpeg version (\S+)`)
	// ffmpeg -version prints lines like "libavcodec     61. 19.101 / 61. 19.101"
	reLibLine = regexp.MustCompile(`^(lib[a-z0-9]+)\s+([0-9]+)\.\s*([0-9]+)\.\s*([0-9]+)`)
)

// ParseFFmpegVersion extracts the ffmpeg version and its internal library
// versions from `ffmpeg -version` output.
func ParseFFmpegVersion(out string) (version string, libraries string) {
	var libs []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if m := reFFmpegVer.FindStringSubmatch(line); m != nil {
			version = m[1]
			continue
		}
		if m := reLibLine.FindStringSubmatch(line); m != nil {
			libs = append(libs, fmt.Sprintf("%s=%s.%s.%s", m[1], m[2], m[3], m[4]))
		}
	}
	sort.Strings(libs)
	return version, strings.Join(libs, ",")
}

// Detect shells out to ffmpeg (and, when available, brew) to fill in Versions.
// ffmpeg itself does not report the libsvtav1 or libvmaf release it links
// against, so those are best effort and may be empty; callers record whatever
// they get rather than guessing.
func Detect(ctx context.Context, ffmpegPath string) (Versions, error) {
	out, err := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-version").CombinedOutput()
	if err != nil {
		return Versions{}, fmt.Errorf("%s -version: %w", ffmpegPath, err)
	}
	ver, libs := ParseFFmpegVersion(string(out))
	v := Versions{FFmpeg: ver, Libraries: libs}
	v.SvtAv1 = brewVersion(ctx, "svt-av1")
	v.Libvmaf = brewVersion(ctx, "libvmaf")
	return v, nil
}

// brewVersion reads a formula version from Homebrew. Returns "" off Homebrew
// systems; the caller treats that as "unknown", not as an error.
func brewVersion(ctx context.Context, formula string) string {
	out, err := exec.CommandContext(ctx, "brew", "list", "--versions", formula).Output()
	if err != nil {
		return ""
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) < 2 {
		return ""
	}
	return f[len(f)-1]
}
