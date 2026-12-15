// Port of the tests and cap_tests of brokk-sessionwiki 0.34.30 src/util.rs
// other than the truncate tests (util_test.go).

package nativeparser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestACanonicalFolderIsSpelledAsToolsRecordIt(t *testing.T) {
	dir := t.TempDir()
	got, err := CanonicalizeAsRecorded(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(got, `\\?\`) {
		t.Fatalf("%q", got)
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatal(err)
	}
	if again != want {
		t.Fatalf("%q != %q", again, want)
	}
}

// zstdFrame is one Zstandard frame holding text, as ruzstd's compress_to_vec
// writes one (an empty text still makes a frame).
func zstdFrame(t testing.TB, text string) []byte {
	t.Helper()
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithZeroFrames(true))
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	return encoder.EncodeAll([]byte(text), nil)
}

func TestStreamKeepsMiddleRecordsAndStopsOnCancellation(t *testing.T) {
	lines := []string{strings.Repeat("x", 128*1024) + "\n", "middle\n", strings.Repeat("y", 128*1024)}
	data := strings.Join(lines, "")
	for suffix, raw := range map[string][]byte{"": []byte(data), ".zst": zstdFrame(t, data)} {
		path := filepath.Join(t.TempDir(), "session.jsonl"+suffix)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		input := &transcriptInput{ctx: ctx}
		if !slices.Equal(slices.Collect(input.stream(path)), lines) || input.err != nil {
			t.Fatalf("incomplete stream %s: %v", suffix, input.err)
		}
		count := 0
		for range input.stream(path) {
			count++
			cancel()
		}
		if count != 1 || input.err != context.Canceled {
			t.Fatalf("read %d lines, error %v", count, input.err)
		}
	}
}

func TestConcatenatedZstdFramesPreserveLinesAcrossBatchBoundaries(t *testing.T) {
	directory := t.TempDir()
	// A record may cross a frame boundary. Empty frames must not signal EOF.
	var frames []byte
	for _, text := range []string{"first\nsec", "", "ond\nthird\n"} {
		frames = append(frames, zstdFrame(t, text)...)
	}
	for _, suffix := range []string{"zst", "zstd"} {
		path := filepath.Join(directory, "session.jsonl."+suffix)
		if err := os.WriteFile(path, frames, 0o644); err != nil {
			t.Fatal(err)
		}
		var each []string
		if err := ForEachLine(path, func(line string) { each = append(each, line) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(each, []string{"first\n", "second\n", "third\n"}) {
			t.Fatalf("%q", each)
		}
		torn := append(slices.Clone(frames), 0x28, 0xb5)
		if err := os.WriteFile(path, torn, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ForEachLine(path, func(string) {}); err == nil {
			t.Fatal("a torn frame must fail ForEachLine")
		}
	}
}

func TestAPlaintextReadErrorIsNotASuccessfulPartialSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte("valid first line\n\xff\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ForEachLine(path, func(string) {}); err == nil {
		t.Fatal("invalid UTF-8 must be an error")
	}
}

// The cap exists so a corrupt or hostile session file cannot exhaust memory.
// Eleven adapters went through it; the prodex one read its task JSON and its
// artifact with a plain `fs::read`, under a comment claiming the read was
// bounded.
func TestAFileOverTheCapIsRefusedByNameAndSize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "huge.json")
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Cheap: assert the guard reads the SIZE, by capping at zero.
	_, err := readCapped(p, 0)
	if err == nil {
		t.Fatal("a file over the cap must be refused")
	}
	if !strings.Contains(err.Error(), "over the") {
		t.Fatalf("should name the cap: %v", err)
	}
	if !strings.Contains(err.Error(), "huge.json") {
		t.Fatalf("should name the file: %v", err)
	}
}

func TestAFileUnderTheCapReadsWhole(t *testing.T) {
	p := filepath.Join(t.TempDir(), "small.json")
	if err := os.WriteFile(p, []byte(`{"id":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readCapped(p, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"id":"x"}` {
		t.Fatalf("%q", got)
	}
}

func TestReadTailReturnsWholeLinesFromTheEnd(t *testing.T) {
	p := filepath.Join(t.TempDir(), fmt.Sprintf("sw-tail-%d", os.Getpid()))
	if err := os.WriteFile(p, []byte("first\nsecond\nthird\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	readTail := func(maxBytes uint64) string {
		t.Helper()
		got, err := ReadTail(p, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Under the cap: the whole file, byte for byte.
	if got := readTail(1000); got != "first\nsecond\nthird\n" {
		t.Fatalf("%q", got)
	}
	// Over it: only whole lines, and never the one the seek cut in half.
	// 12 bytes from the end is "ond\nthird\n" plus part of "sec".
	if got := readTail(12); got != "third\n" {
		t.Fatalf("%q", got)
	}
	// A cap too small to hold even one full line yields nothing, not a
	// fragment that would parse as a different record.
	if got := readTail(3); got != "" {
		t.Fatalf("%q", got)
	}
}
