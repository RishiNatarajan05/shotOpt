package cache

import (
	"reflect"
	"strings"
	"testing"
)

func sampleEncode() Encode {
	return Encode{
		SourceSHA256: "aaaa", StartFrame: 100, EndFrame: 220,
		Width: 1920, Height: 800, CRF: 32, Preset: 6,
		Encoder: "libsvtav1", PixFmt: "yuv420p", Threads: 4,
		SvtParms: "scd=0:keyint=-1", FPSNum: 24, FPSDen: 1,
		Tools: "ffmpeg=7.1.1",
	}
}

func sampleScore() Score {
	return Score{
		EncodeKey: "bbbb", SourceSHA256: "aaaa", StartFrame: 100, EndFrame: 220,
		RefWidth: 1920, RefHeight: 800,
		UpscaleFlags: "flags=bicubic", ModelPath: "/m/vmaf_v0.6.1.json",
	}
}

func TestKeysAreStable(t *testing.T) {
	// A key must not change between runs or between processes: a cached result
	// is only reusable if the same inputs hash the same way forever.
	if a, b := sampleEncode().Key(), sampleEncode().Key(); a != b {
		t.Errorf("encode key unstable: %s != %s", a, b)
	}
	if got, want := len(sampleEncode().Key()), 64; got != want {
		t.Errorf("key length %d, want %d hex chars", got, want)
	}
}

// mutate returns v with field i changed to a different value of its type.
func mutate(v reflect.Value, i int) {
	f := v.Field(i)
	switch f.Kind() {
	case reflect.String:
		f.SetString(f.String() + "-changed")
	case reflect.Int:
		f.SetInt(f.Int() + 1)
	default:
		panic("cache_test: unhandled field kind " + f.Kind().String())
	}
}

// Every input field must reach the key. Driving this by reflection rather than
// by a hand-written list means a field added later and forgotten in Canonical
// fails here instead of silently serving stale results.
func TestEveryEncodeFieldChangesTheKey(t *testing.T) {
	base := sampleEncode().Key()
	rt := reflect.TypeOf(Encode{})
	for i := 0; i < rt.NumField(); i++ {
		v := reflect.ValueOf(sampleEncode())
		p := reflect.New(rt).Elem()
		p.Set(v)
		mutate(p, i)
		got := p.Interface().(Encode).Key()
		if got == base {
			t.Errorf("changing Encode.%s did not change the key; it is missing from Canonical()", rt.Field(i).Name)
		}
	}
}

func TestEveryScoreFieldChangesTheKey(t *testing.T) {
	base := sampleScore().Key()
	rt := reflect.TypeOf(Score{})
	for i := 0; i < rt.NumField(); i++ {
		v := reflect.ValueOf(sampleScore())
		p := reflect.New(rt).Elem()
		p.Set(v)
		mutate(p, i)
		got := p.Interface().(Score).Key()
		if got == base {
			t.Errorf("changing Score.%s did not change the key; it is missing from Canonical()", rt.Field(i).Name)
		}
	}
}

func TestEveryMezzanineFieldChangesTheKey(t *testing.T) {
	base := Mezzanine{SourceSHA256: "a", StartFrame: 1, EndFrame: 2, Codec: "ffv1", Tools: "t"}
	rt := reflect.TypeOf(Mezzanine{})
	for i := 0; i < rt.NumField(); i++ {
		p := reflect.New(rt).Elem()
		p.Set(reflect.ValueOf(base))
		mutate(p, i)
		if p.Interface().(Mezzanine).Key() == base.Key() {
			t.Errorf("changing Mezzanine.%s did not change the key", rt.Field(i).Name)
		}
	}
}

// Score deliberately omits the VMAF thread count. If someone adds it as a
// field later, the reflection test above would start passing for it and this
// test documents why that would be wrong.
func TestScoreHasNoThreadCount(t *testing.T) {
	rt := reflect.TypeOf(Score{})
	for i := 0; i < rt.NumField(); i++ {
		if strings.Contains(strings.ToLower(rt.Field(i).Name), "thread") {
			t.Errorf("Score.%s: libvmaf pools identically regardless of n_threads, so a thread count in the score key would discard every cached score when worker threading changes", rt.Field(i).Name)
		}
	}
}

// The kinds are separated so an encode and a score with coincidentally equal
// field values cannot collide on one key.
func TestKindsDoNotCollide(t *testing.T) {
	e := Encode{SourceSHA256: "x", Tools: "y"}
	m := Mezzanine{SourceSHA256: "x", Tools: "y"}
	if e.Key() == m.Key() {
		t.Error("an encode and a mezzanine with the same source hashed to the same key")
	}
}

// A value containing the field separator must not be able to impersonate two
// fields, or two different input sets could share a key.
func TestSeparatorsInValuesCannotForgeFields(t *testing.T) {
	a := sampleEncode()
	a.SvtParms = "x\nfake=1"
	b := sampleEncode()
	b.SvtParms = "x"
	b.PixFmt = "yuv420p\nfake=1"
	if a.Key() == b.Key() {
		t.Error("newline in a value forged a field boundary; two different inputs collided")
	}
	if strings.Contains(escape("a\nb"), "\n") {
		t.Error("escape left a raw newline in a value")
	}
}

func TestFieldsAndDiffExplainAMiss(t *testing.T) {
	a := sampleEncode()
	b := sampleEncode()
	b.CRF = 44
	if a.Key() == b.Key() {
		t.Fatal("expected different keys")
	}
	d := Diff(a.Canonical(), b.Canonical())
	if len(d) != 1 || !strings.HasPrefix(d[0], "crf:") {
		t.Errorf("Diff = %v, want exactly the crf field", d)
	}
	if n := len(Fields(a.Canonical())); n != 12 {
		t.Errorf("Fields parsed %d pairs, want 12", n)
	}
}

func TestShortIsCosmeticOnly(t *testing.T) {
	k := sampleEncode().Key()
	if got := Short(k, 12); len(got) != 12 || !strings.HasPrefix(k, got) {
		t.Errorf("Short(%q, 12) = %q", k, got)
	}
	if got := Short(k, 0); got != k {
		t.Error("Short with a non-positive length should return the whole key")
	}
	if got := Short(k, 999); got != k {
		t.Error("Short longer than the key should return the whole key")
	}
}
