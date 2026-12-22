package toolver

import "testing"

const sampleOutput = `ffmpeg version 7.1.1 Copyright (c) 2000-2025 the FFmpeg developers
built with Apple clang version 17.0.0
configuration: --enable-libsvtav1 --enable-libvmaf
libavutil      59. 39.100 / 59. 39.100
libavcodec     61. 19.101 / 61. 19.101
libavformat    61.  7.100 / 61.  7.100
`

func TestParseFFmpegVersion(t *testing.T) {
	ver, libs := ParseFFmpegVersion(sampleOutput)
	if ver != "7.1.1" {
		t.Errorf("version = %q, want 7.1.1", ver)
	}
	want := "libavcodec=61.19.101,libavformat=61.7.100,libavutil=59.39.100"
	if libs != want {
		t.Errorf("libraries = %q, want %q", libs, want)
	}
}

func TestParseFFmpegVersionEmpty(t *testing.T) {
	ver, libs := ParseFFmpegVersion("")
	if ver != "" || libs != "" {
		t.Errorf("empty input gave version=%q libs=%q", ver, libs)
	}
}

func TestKeyDistinguishesVersions(t *testing.T) {
	a := Versions{FFmpeg: "7.1.1", SvtAv1: "3.1.0", Libvmaf: "3.0.0"}
	b := a
	b.SvtAv1 = "3.0.2"
	if a.Key() == b.Key() {
		t.Error("Key must differ when the encoder version differs; cached encodes must not cross toolchains")
	}
}
