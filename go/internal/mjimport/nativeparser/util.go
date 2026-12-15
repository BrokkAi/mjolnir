// Port of brokk-sessionwiki 0.34.30 src/util.rs.

package nativeparser

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/text/unicode/norm"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Preserve the SQLite readers' existing per-session bound. Fetch one
// extra row to distinguish the exact limit from a partial transcript.
const sessionRowLimit = 200_000

var errPartialRows = errors.New("native transcript exceeds row limit")

// MaxSessionFileBytes is the largest session file we will read into memory.
// Session transcripts are text; a file past this is malformed or hostile, so
// it is skipped rather than allowed to exhaust memory.
const MaxSessionFileBytes uint64 = 256 * 1024 * 1024

// NFC is s in Unicode Normalization Form C.
//
// Normalize text to Unicode NFC before it enters or queries the index.
//
// The FTS5 trigram tokenizer windows over raw bytes, so the same grapheme in
// two normalization forms never matches: macOS stores Hangul as NFD
// (decomposed jamo - "회사" as combining scalars) while a typed query is NFC,
// so without this an NFD-stored Korean session is invisible to an NFC search.
// Normalizing both the indexed text and the query to NFC makes them line up.
func NFC(s string) string { return norm.NFC.String(s) }

// Truncate is `util::truncate`: the title without control
// characters (newlines and tabs become spaces), trimmed, and cut to max
// characters with a trailing ellipsis.
func Truncate(s string, limit int) string {
	var clean strings.Builder
	for _, c := range s {
		switch {
		case c == '\n' || c == '\t':
			clean.WriteRune(' ')
		case c < 0x20 || c == 0x7f || (0x80 <= c && c <= 0x9f):
		default:
			clean.WriteRune(c)
		}
	}
	trimmed := strings.TrimSpace(clean.String())
	if utf8.RuneCountInString(trimmed) <= limit {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:max(limit-1, 0)]) + "\u2026"
}

// strLines is Rust's str::lines: split on `\n`, drop a `\r` before it, and no
// empty last line after a trailing newline. A final line without its `\n`
// keeps a trailing `\r`: only a `\r\n` pair ends a line.
func strLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	terminated := len(lines) - 1
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i := 0; i < min(terminated, len(lines)); i++ {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}

// lossyString is String::from_utf8_lossy: each maximal invalid byte sequence
// becomes one U+FFFD (strings.ToValidUTF8 would merge adjacent ones).
func lossyString(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			out.WriteRune('\uFFFD')
			size = invalidPrefixLen(b)
		} else {
			out.WriteRune(r)
		}
		b = b[size:]
	}
	return out.String()
}

// invalidPrefixLen is the length of the maximal invalid subsequence at the
// start of b that from_utf8_lossy replaces with one U+FFFD: the first byte
// and the continuation bytes that could still start a valid sequence.
func invalidPrefixLen(b []byte) int {
	first := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case first >= 0xC2 && first <= 0xDF:
		need = 1
	case first == 0xE0:
		need, lo = 2, 0xA0
	case first >= 0xE1 && first <= 0xEC, first == 0xEE, first == 0xEF:
		need = 2
	case first == 0xED:
		need, hi = 2, 0x9F
	case first == 0xF0:
		need, lo = 3, 0x90
	case first >= 0xF1 && first <= 0xF3:
		need = 3
	case first == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for i := 0; i < need && n < len(b); i++ {
		if b[n] < lo || b[n] > hi {
			break
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}

// ForEachLine calls f with every line of a session file, plain or zstd, one
// at a time, newline included - for reading a file past the byte cap end to
// end without holding it in memory.
func ForEachLine(path string, f func(string)) error {
	for line, err := range sessionRecords(path) {
		if err != nil {
			return err
		}
		f(line)
	}
	return nil
}

func sessionRecords(path string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		reader, err := LineReader(path)
		if err != nil {
			yield("", err)
			return
		}
		defer reader.Close() //nolint:errcheck // read-only handle
		for {
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				yield("", err)
				return
			}
			if !utf8.ValidString(line) {
				yield("", fmt.Errorf("%s: invalid UTF-8 in transcript", path))
				return
			}
			if len(line) > 0 && !yield(line, nil) {
				return
			}
			if err == io.EOF {
				return
			}
		}
	}
}

// LineSource is a session file's lines: a buffered reader over the plain or
// zstd-decoded file, released with Close.
type LineSource struct {
	*bufio.Reader
	closers []func() error
}

// Close releases the file and any decoder.
func (s *LineSource) Close() error {
	var err error
	for _, closer := range s.closers {
		err = errors.Join(err, closer())
	}
	return err
}

// LineReader opens path for line reading, decoding zstd for `.zst` and
// `.zstd` files.
func LineReader(path string) (*LineSource, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if isZstd(path) {
		// Zstandard permits concatenated frames. DeepSeek appends one frame
		// per batch; stopping at the first frame would read only its
		// metadata header. The decoder reads every frame in turn.
		decoder, err := zstd.NewReader(file)
		if err != nil {
			file.Close() //nolint:errcheck // read-only handle
			return nil, err
		}
		return &LineSource{
			Reader:  bufio.NewReader(decoder),
			closers: []func() error{func() error { decoder.Close(); return nil }, file.Close},
		}, nil
	}
	return &LineSource{Reader: bufio.NewReader(file), closers: []func() error{file.Close}}, nil
}

// findInJSONLHeader inspects complete JSONL records within a bounded decoded
// header and returns what the first record find accepts yields.
func findInJSONLHeaderDefinitive[T any](path string, find func(value any) (T, bool)) (T, bool, bool) {
	var none T
	source, err := LineReader(path)
	if err != nil {
		return none, false, false
	}
	defer source.Close() //nolint:errcheck // read-only handle
	reader := bufio.NewReader(io.LimitReader(source, 256*1024))
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if value, parseErr := jsonvalue.Parse(line); parseErr == nil {
				if found, ok := find(value); ok {
					return found, true, true
				}
			}
		}
		if err != nil {
			return none, false, err == io.EOF
		}
	}
}

func isZstd(path string) bool {
	ext := filepath.Ext(path)
	return ext == ".zst" || ext == ".zstd"
}

// ReadTail is the last maxBytes of a file as whole lines, newest last.
//
// For a file whose tail is the part that matters and whose size is another
// program's business. A partial line at the seek boundary is dropped, so
// every line handed back is one the writer finished.
func ReadTail(path string, maxBytes uint64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close() //nolint:errcheck // read-only handle
	var length uint64
	if info, err := f.Stat(); err == nil {
		length = uint64(info.Size())
	}
	if length <= maxBytes {
		data, err := io.ReadAll(f)
		if err != nil {
			return "", err
		}
		if !utf8.Valid(data) {
			return "", errors.New("stream did not contain valid UTF-8")
		}
		return string(data), nil
	}
	buf := make([]byte, maxBytes)
	if _, err := f.Seek(-int64(maxBytes), io.SeekEnd); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(f, buf); err != nil {
		return "", err
	}
	text := lossyString(buf)
	// Drop the line the seek cut in half.
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		return text[i+1:], nil
	}
	return "", nil
}

// ReadToStringCapped reads a file to a string, refusing anything over
// MaxSessionFileBytes so a malicious or corrupt session file can't OOM the
// process.
func ReadToStringCapped(path string) (string, error) {
	return readCapped(path, MaxSessionFileBytes)
}

// readCapped is the same with the cap given, so the refusal itself can be
// tested without writing a quarter of a gigabyte to disk.
func readCapped(path string, limit uint64) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if length := uint64(info.Size()); length > limit {
		return "", fmt.Errorf("%s is %s - over the %s cap; skipping", path, HumanSize(length), HumanSize(limit))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	// fs::read_to_string refuses text that is not UTF-8.
	if !utf8.Valid(data) {
		return "", fmt.Errorf("open %s: stream did not contain valid UTF-8", path)
	}
	return string(data), nil
}

// ShortID is a stable short id from a path string. FNV-1a is implemented by
// hand because std's DefaultHasher is not guaranteed stable across Rust
// releases.
func ShortID(s string) string {
	hash := uint64(0xcbf29ce484222325)
	for i := 0; i < len(s); i++ {
		hash ^= uint64(s[i])
		hash *= 0x100000001b3
	}
	return fmt.Sprintf("%016x", hash)[:12]
}

// CanonicalizeAsRecorded is `std::fs::canonicalize`, spelled as tools record
// a folder. On Windows it answers `\\?\C:\...`, a spelling no tool records,
// so it never matched a recorded project or the folder a session is filed
// under.
func CanonicalizeAsRecorded(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	canon, err := core.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		if rest, ok := strings.CutPrefix(canon, `\\?\UNC\`); ok {
			return `\\` + rest, nil
		}
		if rest, ok := strings.CutPrefix(canon, `\\?\`); ok {
			return rest, nil
		}
	}
	return canon, nil
}

var projectKeyCache sync.Map

// ProjectKey is a project path as the index stores it: NFC, and spelled as on
// disk.
//
// On a case-insensitive filesystem (NTFS, WSL's /mnt/<drive>, macOS by
// default) a shell can `cd` into the same directory as `apo` or `APO`, and
// each tool records what it was given, so one project split into case-variant
// rows. A component is respelled only when the path exists, its parent does
// not list that exact name, and exactly one entry matches it ignoring case. A
// case-sensitive filesystem never reaches that: a variant spelling there does
// not exist. Results are cached; listing a drvfs directory is slow.
//
// On Windows the drive letter and the separators are part of that spelling:
// tools record `C:\Users\me\Proj`, `c:\users\me\proj` and `C:/Users/me/Proj`
// for one directory. A path that exists is keyed with the drive letter in
// upper case and `\` between components, the spelling filepath.EvalSymlinks
// (and so CanonicalizeAsRecorded) gives it.
func ProjectKey(project string) string {
	normalized := NFC(project)
	if hit, ok := projectKeyCache.Load(normalized); ok {
		return hit.(string)
	}
	keyed, ok := onDiskCase(normalized)
	if !ok {
		keyed = normalized
	}
	projectKeyCache.Store(normalized, keyed)
	return keyed
}

// onDiskCase walks an absolute path from its volume's root, listing each
// directory on the way, after spelling out any Windows 8.3 short name. A path that is missing, relative, or under a
// directory it cannot list is left as recorded.
func onDiskCase(path string) (string, bool) {
	path = longPathName(path)
	recordedVolume := filepath.VolumeName(path)
	volume, ok := volumeAsOnDisk(recordedVolume)
	if !ok || !filepath.IsAbs(path) {
		return "", false
	}
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	rest := path[len(recordedVolume):]
	if rest == "" {
		// A UNC share named without a trailing separator.
		return volume, true
	}
	separator := string(filepath.Separator)
	out := volume + separator
	isSeparator := func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(byte(r)) }
	for _, name := range strings.FieldsFunc(rest, isSeparator) {
		switch name {
		case ".":
			continue
		case "..":
			return "", false
		}
		entries, err := os.ReadDir(out)
		if err != nil {
			return "", false
		}
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		if slices.Contains(names, name) {
			out = filepath.Join(out, name)
			continue
		}
		wanted := strings.ToLower(name)
		var matches []string
		for _, candidate := range names {
			if strings.ToLower(candidate) == wanted {
				matches = append(matches, candidate)
			}
		}
		if len(matches) == 1 {
			out = filepath.Join(out, matches[0])
		} else {
			out = filepath.Join(out, name)
		}
	}
	// Keep a trailing separator if the caller had one.
	if os.IsPathSeparator(path[len(path)-1]) && !strings.HasSuffix(out, separator) {
		out += separator
	}
	return out, true
}

// volumeAsOnDisk is how a key spells the volume a path starts on, or false
// when the path is not respelled at all. Unix paths have none. A drive letter
// is upper case. A UNC share (`\\server\share`) keeps its server and share as
// recorded, with `\` separators: the filesystem lists neither, so nothing on
// disk says how to spell them. A device path (`\\?\`, `\\.\`, `\??\`) is left
// as recorded: no tool records one (CanonicalizeAsRecorded strips the
// prefix), and under `\\?\` Windows does not take `/` as a separator or `..`
// as the parent, as the walk would.
func volumeAsOnDisk(volume string) (string, bool) {
	if len(volume) == 2 && volume[1] == ':' {
		return strings.ToUpper(volume), true
	}
	native := filepath.FromSlash(volume)
	for _, device := range []string{`\\.`, `\\?`, `\??`} {
		if native == device || strings.HasPrefix(native, device+`\`) {
			return "", false
		}
	}
	return native, true
}

// HumanSize is a byte count with a binary unit, one decimal past bytes.
func HumanSize(bytes uint64) string {
	units := [...]string{"B", "KB", "MB", "GB", "TB"}
	size := float64(bytes)
	unit := 0
	for size >= 1024.0 && unit < len(units)-1 {
		size /= 1024.0
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}

// FmtDate is a timestamp as `%Y-%m-%d %H:%M` in UTC, `-` when absent.
func FmtDate(ts *time.Time) string {
	if ts == nil {
		return "-"
	}
	return ts.UTC().Format("2006-01-02 15:04")
}
