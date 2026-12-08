// Port of the tests and cap_tests of brokk-sessionwiki 0.34.30 src/util.rs
// other than the truncate tests (util_test.go).

package brokksessionwiki

import (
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

func numberedLines(format string, count int) string {
	var content strings.Builder
	for i := 0; i < count; i++ {
		fmt.Fprintf(&content, format, i)
	}
	return content.String()
}

func TestWindowsAnOverCapSessionToHeadAndTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	// 10 lines of "lineNN\n" (7 bytes each = 70 bytes total).
	content := numberedLines("line%02d\n", 10)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Under the cap: every line, not windowed.
	all, w, err := sessionLinesWindowed(p, 10_000, 22, 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 10 {
		t.Fatalf("%d lines", len(all))
	}
	if w {
		t.Fatal("windowed under the cap")
	}
	// Over the cap with small budgets: head + tail only, middle dropped.
	win, w2, err := sessionLinesWindowed(p, 30, 22, 22)
	if err != nil {
		t.Fatal(err)
	}
	if !w2 {
		t.Fatal("flagged windowed")
	}
	if !slices.Contains(win, "line00") {
		t.Fatalf("head kept: %v", win)
	}
	if !slices.Contains(win, "line09") {
		t.Fatalf("tail kept: %v", win)
	}
	if slices.Contains(win, "line05") {
		t.Fatalf("middle dropped: %v", win)
	}
}

// A stream far past the cap keeps only its head and a bounded tail, not
// everything read after the cap was crossed.
func TestALongStreamKeepsOnlyABoundedTail(t *testing.T) {
	content := numberedLines("line%05d\n", 20_000)
	win, windowed, err := decodedLinesWindowed(strings.NewReader(content), 30, 22, 22)
	if err != nil {
		t.Fatal(err)
	}
	if !windowed {
		t.Fatal("not windowed")
	}
	if win[0] != "line00000" {
		t.Fatalf("first: %q", win[0])
	}
	if win[len(win)-1] != "line19999" {
		t.Fatalf("last: %q", win[len(win)-1])
	}
	if len(win) > 6 {
		t.Fatalf("%d lines kept", len(win))
	}
}

// Over the cap, the lines a reader asks to keep survive from the middle, in
// order, once each; everything else in the middle is dropped.
func TestAWindowedReadKeepsTheMiddleLinesAskedFor(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	var content strings.Builder
	for i := 0; i < 100; i++ {
		if i%10 == 5 {
			fmt.Fprintf(&content, "keep%03d\n", i)
		} else {
			fmt.Fprintf(&content, "drop%03d\n", i)
		}
	}
	if err := os.WriteFile(p, []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	keepPrefix := func(l string) bool { return strings.HasPrefix(l, "keep") }
	lines, windowed, err := linesKeeping(p, 100, 24, 24, 1<<20, keepPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if !windowed {
		t.Fatal("not windowed")
	}
	if !slices.Equal(lines[:3], []string{"drop000", "drop001", "drop002"}) {
		t.Fatalf("head: %v", lines)
	}
	middle := lines[3 : len(lines)-3]
	var kept []string
	for i := 0; i < 10; i++ {
		kept = append(kept, fmt.Sprintf("keep%03d", i*10+5))
	}
	if !slices.Equal(middle, kept) {
		t.Fatalf("%v", lines)
	}
	if !slices.Equal(lines[len(lines)-3:], []string{"drop097", "drop098", "drop099"}) {
		t.Fatalf("tail: %v", lines)
	}
	// Under the cap nothing is dropped.
	all, windowed, err := linesKeeping(p, 10_000, 24, 24, 1<<20, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if windowed {
		t.Fatal("windowed under the cap")
	}
	if len(all) != 100 {
		t.Fatalf("%d lines", len(all))
	}
	// The middle is bounded.
	bounded, _, err := linesKeeping(p, 100, 24, 24, 20, keepPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(bounded) != 3+2+3 {
		t.Fatalf("%v", bounded)
	}
}

// zstdFrame is one Zstandard frame holding text, as ruzstd's compress_to_vec
// writes one (an empty text still makes a frame).
func zstdFrame(t *testing.T, text string) []byte {
	t.Helper()
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithZeroFrames(true))
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	return encoder.EncodeAll([]byte(text), nil)
}

// Codex compresses older rollouts in place (`rollout-*.jsonl.zst`).
func TestAZstdSessionReadsAsItsLinesAndWindowsOnItsDecodedSize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl.zst")
	content := numberedLines("line%02d\n", 10)
	if err := os.WriteFile(p, zstdFrame(t, content), 0o644); err != nil {
		t.Fatal(err)
	}
	all, w, err := sessionLinesWindowed(p, 10_000, 22, 22)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 10 {
		t.Fatalf("%v", all)
	}
	if all[9] != "line09" {
		t.Fatalf("%q", all[9])
	}
	if w {
		t.Fatal("windowed under the cap")
	}
	win, w2, err := sessionLinesWindowed(p, 30, 22, 22)
	if err != nil {
		t.Fatal(err)
	}
	if !w2 {
		t.Fatal("flagged windowed")
	}
	if !slices.Contains(win, "line00") {
		t.Fatalf("head kept: %v", win)
	}
	if !slices.Contains(win, "line09") {
		t.Fatalf("tail kept: %v", win)
	}
	if slices.Contains(win, "line05") {
		t.Fatalf("middle dropped: %v", win)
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
		lines, windowed, err := SessionLines(path)
		if err != nil {
			t.Fatal(err)
		}
		if windowed {
			t.Fatal("windowed")
		}
		if !slices.Equal(lines, []string{"first", "second", "third"}) {
			t.Fatalf("%q", lines)
		}
		var each []string
		if err := ForEachLine(path, func(line string) { each = append(each, line) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(each, []string{"first\n", "second\n", "third\n"}) {
			t.Fatalf("%q", each)
		}
		kept, _, err := SessionLinesKeeping(path, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(kept, []string{"first", "second", "third"}) {
			t.Fatalf("%q", kept)
		}

		torn := append(slices.Clone(frames), 0x28, 0xb5)
		if err := os.WriteFile(path, torn, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SessionLines(path); err == nil {
			t.Fatal("a torn frame must fail SessionLines")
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
	if _, _, err := SessionLines(path); err == nil {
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
