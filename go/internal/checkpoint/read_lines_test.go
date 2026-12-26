package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func readLinesRefusal(t *testing.T, err error, want string) {
	t.Helper()
	var refused SessionExportErrorRefused
	if !errors.As(err, &refused) {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if !strings.Contains(refused.Error(), want) {
		t.Fatalf("refusal %q does not contain %q", refused, want)
	}
}

func uint64Ptr(value uint64) *uint64 { return &value }

// A line range deep in a multi-megabyte file returns exactly those lines,
// and the JSON on the wire stays bounded by the caps.
func TestReadSessionLinesDeepRangeInALargeFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	var body strings.Builder
	const totalLines = 50_000
	for line := 1; line <= totalLines; line++ {
		fmt.Fprintf(&body, "line %06d %s\n", line, strings.Repeat("x", 60))
	}
	path := filepath.Join(directory, "big.txt")
	archiveWriteFile(t, path, []byte(body.String()))
	if size := len(body.String()); size < 1024*1024 {
		t.Fatalf("fixture is only %d bytes", size)
	}

	result, err := ReadSessionLines(path, "", []string{directory}, nil, uint64Ptr(40_000), uint64Ptr(40_010), 0)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for line := 40_000; line <= 40_010; line++ {
		fmt.Fprintf(&want, "line %06d %s\n", line, strings.Repeat("x", 60))
	}
	if result.Content != want.String() {
		t.Fatalf("content = %q, want %q", result.Content, want.String())
	}
	if result.TotalLines != totalLines || result.StartLine != 40_000 || result.EndLine != 40_010 || result.Truncated {
		t.Fatalf("result = %+v", result)
	}
	if result.Path == "" || !strings.HasSuffix(result.Path, "big.txt") {
		t.Fatalf("path = %q", result.Path)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > ReadLinesMaxBytes+2048 {
		t.Fatalf("wire form is %d bytes, over the cap plus metadata", len(encoded))
	}
}

// Byte-capped reads continued with next_start_line/next_byte_offset
// reassemble the range exactly, including a cut inside a long line of
// multi-byte runes; line-capped reads continue at the next line.
func TestReadSessionLinesContinuationReassemblesTheRange(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	longLine := strings.Repeat("é☃x", 20_000) + "\n"
	whole := "first\nsecond\n" + longLine + "fourth\nfifth without newline"
	path := filepath.Join(directory, "mixed.txt")
	archiveWriteFile(t, path, []byte(whole))

	var reassembled strings.Builder
	startLine, byteOffset := uint64Ptr(1), uint64(0)
	var endLine *uint64
	sawMidLineCut := false
	for calls := 0; ; calls++ {
		if calls > 10 {
			t.Fatal("continuation did not terminate")
		}
		result, err := ReadSessionLines(path, "", []string{directory}, nil, startLine, endLine, byteOffset)
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.ValidString(result.Content) {
			t.Fatalf("call %d returned invalid UTF-8", calls)
		}
		if len(result.Content) > ReadLinesMaxBytes {
			t.Fatalf("call %d returned %d bytes, over the cap", calls, len(result.Content))
		}
		reassembled.WriteString(result.Content)
		if !result.Truncated {
			if result.NextStartLine != nil || result.NextByteOffset != nil {
				t.Fatalf("final call carries continuation %v/%v", result.NextStartLine, result.NextByteOffset)
			}
			break
		}
		if result.NextStartLine == nil || result.NextByteOffset == nil {
			t.Fatalf("truncated call %d has no continuation", calls)
		}
		if *result.NextStartLine == 3 && *result.NextByteOffset > 0 {
			sawMidLineCut = true
		}
		startLine = result.NextStartLine
		byteOffset = *result.NextByteOffset
	}
	if !sawMidLineCut {
		t.Fatal("no call cut inside the long line")
	}
	if reassembled.String() != whole {
		t.Fatalf("reassembled %d bytes, want %d", reassembled.Len(), len(whole))
	}

	// The line cap continues at a line boundary with a zero byte offset.
	many := t.TempDir()
	var body strings.Builder
	for line := 1; line <= 2_000; line++ {
		fmt.Fprintf(&body, "line %d\n", line)
	}
	manyPath := filepath.Join(many, "many.txt")
	archiveWriteFile(t, manyPath, []byte(body.String()))
	first, err := ReadSessionLines(manyPath, "", []string{many}, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Truncated || first.StartLine != 1 || first.EndLine != ReadLinesMaxLines ||
		first.NextStartLine == nil || *first.NextStartLine != ReadLinesMaxLines+1 ||
		first.NextByteOffset == nil || *first.NextByteOffset != 0 {
		t.Fatalf("first = %+v next=%v/%v", first, first.NextStartLine, first.NextByteOffset)
	}
	rest := first.Content
	nextStart, nextOffset := first.NextStartLine, first.NextByteOffset
	for calls := 0; ; calls++ {
		if calls > 10 {
			t.Fatal("line-cap continuation did not terminate")
		}
		next, err := ReadSessionLines(manyPath, "", []string{many}, nil, nextStart, nil, *nextOffset)
		if err != nil {
			t.Fatal(err)
		}
		rest += next.Content
		if !next.Truncated {
			break
		}
		nextStart, nextOffset = next.NextStartLine, next.NextByteOffset
	}
	if rest != body.String() {
		t.Fatalf("line-cap continuation reassembled %d bytes, want %d", len(rest), body.Len())
	}
}

func TestReadSessionLinesRefusalsAndCounts(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "notes.txt")
	archiveWriteFile(t, path, []byte("one\ntwo\nthree"))
	roots := []string{directory}

	// A final line without a trailing newline counts.
	result, err := ReadSessionLines(path, "", roots, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalLines != 3 || result.Content != "one\ntwo\nthree" || result.StartLine != 1 || result.EndLine != 3 {
		t.Fatalf("result = %+v", result)
	}

	// An empty file has no lines and is not an error.
	empty := filepath.Join(directory, "empty.txt")
	archiveWriteFile(t, empty, nil)
	result, err = ReadSessionLines(empty, "", roots, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalLines != 0 || result.Content != "" || result.Truncated {
		t.Fatalf("empty result = %+v", result)
	}

	_, err = ReadSessionLines(path, "", roots, nil, uint64Ptr(3), uint64Ptr(2), 0)
	readLinesRefusal(t, err, "end_line 2 is before start_line 3")

	_, err = ReadSessionLines(path, "", roots, nil, uint64Ptr(9), nil, 0)
	readLinesRefusal(t, err, "start_line 9 is past the end of the file (total_lines=3)")

	_, err = ReadSessionLines(path, "", roots, nil, uint64Ptr(1), nil, 5)
	readLinesRefusal(t, err, "byte_offset 5 is past the end of line 1, which has 4 bytes")

	_, err = ReadSessionLines(directory, "", roots, nil, nil, nil, 0)
	readLinesRefusal(t, err, "is a directory; use fetch with ls=true to list it, or fetch to copy it")

	binary := filepath.Join(directory, "data.bin")
	archiveWriteFile(t, binary, []byte("text\x00more\n"))
	_, err = ReadSessionLines(binary, "", roots, nil, nil, nil, 0)
	readLinesRefusal(t, err, "is a binary file; use fetch to copy it")

	lateBinary := filepath.Join(directory, "late.bin")
	archiveWriteFile(t, lateBinary, append([]byte(strings.Repeat("text line\n", 1000)), "bad\x00line\n"...))
	// The NUL lies past 8 KiB and past the requested range.
	_, err = ReadSessionLines(lateBinary, "", roots, nil, uint64Ptr(1), uint64Ptr(2), 0)
	readLinesRefusal(t, err, "is a binary file; use fetch to copy it")

	accented := filepath.Join(directory, "accented.txt")
	archiveWriteFile(t, accented, []byte("\u00e9t\u00e9\n"))
	_, err = ReadSessionLines(accented, "", roots, nil, nil, nil, 1)
	readLinesRefusal(t, err, "byte_offset 1 falls inside a UTF-8 character of line 1")

	invalid := filepath.Join(directory, "invalid.txt")
	archiveWriteFile(t, invalid, []byte("ok line\nbad \xff line\n"))
	_, err = ReadSessionLines(invalid, "", roots, nil, uint64Ptr(2), uint64Ptr(2), 0)
	readLinesRefusal(t, err, "is a binary file; use fetch to copy it")
	// The invalid byte lies outside the requested page.
	_, err = ReadSessionLines(invalid, "", roots, nil, uint64Ptr(1), uint64Ptr(1), 0)
	readLinesRefusal(t, err, "is a binary file; use fetch to copy it")

	if runtime.GOOS == "windows" {
		t.Skip("needs Unix symlinks")
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	archiveWriteFile(t, secret, []byte("private\n"))
	link := filepath.Join(directory, "leak.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	_, err = ReadSessionLines(link, "", roots, nil, nil, nil, 0)
	readLinesRefusal(t, err, "outside the directories a session shares")
}
