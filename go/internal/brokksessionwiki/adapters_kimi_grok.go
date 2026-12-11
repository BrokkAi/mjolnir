// Go-only: helpers the Kimi Code and Grok Build adapters share. Rust gives
// each module its own copy of `timestamp`, `content_text`, `redact_json` and
// `track_file`; they are the same function, so Go keeps one. The path
// helpers reproduce std's component-wise `Path` comparisons.

package brokksessionwiki

import (
	"errors"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Chrono's DateTime<Utc> range in whole seconds since the epoch
// (`DateTime::<Utc>::MIN_UTC` and `MAX_UTC`).
const (
	chronoMinSeconds int64 = -8334601228800
	chronoMaxSeconds int64 = 8210266876799
)

// timestampFromMillis is `DateTime::from_timestamp_millis`: false when the
// instant is outside chrono's range.
func timestampFromMillis(ms int64) (time.Time, bool) {
	seconds := ms / 1000
	remainder := ms % 1000
	if remainder < 0 {
		seconds--
		remainder += 1000
	}
	if seconds < chronoMinSeconds || seconds > chronoMaxSeconds {
		return time.Time{}, false
	}
	return time.Unix(seconds, remainder*1_000_000).UTC(), true
}

// kgTimestamp is the `timestamp` of kimi.rs and grok.rs: an integer is epoch
// milliseconds, a string is RFC 3339.
func kgTimestamp(value any) (time.Time, bool) {
	if ms, ok := jsI64(value); ok {
		if t, ok := timestampFromMillis(ms); ok {
			return t, true
		}
	}
	if text, ok := jsStr(value); ok {
		return parseTS(text)
	}
	return time.Time{}, false
}

// kgTimePtr is an optional timestamp as the model holds it.
func kgTimePtr(t time.Time, ok bool) *time.Time {
	if !ok {
		return nil
	}
	return &t
}

// kgContentText is the `content_text` of kimi.rs and grok.rs: a string, or
// the text parts of an array joined by newlines.
func kgContentText(value any) string {
	switch content := value.(type) {
	case string:
		return content
	case []any:
		var texts []string
		for _, part := range content {
			if kind, _ := jsStr(jsIndex(part, "type")); kind != "text" {
				continue
			}
			if text, ok := jsStr(jsIndex(part, "text")); ok {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

// kgRedactJSON is `redact_json` on a copy: every string in the value
// redacted.
func kgRedactJSON(value any) any {
	switch v := value.(type) {
	case string:
		return Redact(v)
	case []any:
		out := make([]any, len(v))
		for i, element := range v {
			out[i] = kgRedactJSON(element)
		}
		return out
	case jsonvalue.Object:
		out := make(jsonvalue.Object, len(v))
		for i, member := range v {
			out[i] = jsonvalue.Member{Key: member.Key, Value: kgRedactJSON(member.Value)}
		}
		return out
	}
	return value
}

// kgTrackFile is `track_file`: a regular file joins files, a missing one is
// normal, anything else marks the listing partial.
func kgTrackFile(path string, files *[]string, hadError *bool) {
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Mode().IsRegular():
		*files = append(*files, path)
	case err == nil:
		*hadError = true
	case errors.Is(err, fs.ErrNotExist):
	default:
		*hadError = true
	}
}

// kgNanosLE is `duration_since(UNIX_EPOCH).as_nanos().to_le_bytes()`: a u128
// of the modification time, zero before the epoch.
func kgNanosLE(modified time.Time) [16]byte {
	var out [16]byte
	seconds := modified.Unix()
	if seconds < 0 {
		return out
	}
	high, low := bits.Mul64(uint64(seconds), 1_000_000_000)
	var carry uint64
	low, carry = bits.Add64(low, uint64(modified.Nanosecond()), 0)
	high += carry
	for i := 0; i < 8; i++ {
		out[i] = byte(low >> (8 * i))
		out[8+i] = byte(high >> (8 * i))
	}
	return out
}

// kgLenLE is `meta.len().to_le_bytes()`.
func kgLenLE(length int64) [8]byte {
	var out [8]byte
	for i := 0; i < 8; i++ {
		out[i] = byte(uint64(length) >> (8 * i))
	}
	return out
}

// kgFNVStep is one byte of the change tokens' FNV-1a hash.
func kgFNVStep(hash uint64, b byte) uint64 {
	return (hash ^ uint64(b)) * 0x100000001b3
}

// kgToken folds the hash into the opaque change token: non-negative, with bit
// 62 set so it is never a millisecond timestamp.
func kgToken(hash uint64) int64 {
	return int64((hash & 0x7fffffffffffffff) | (1 << 62))
}

// kgLatestModified is the newest modification time of the files that have one.
func kgLatestModified(files []string) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		if modified := info.ModTime(); !found || modified.After(latest) {
			latest, found = modified, true
		}
	}
	return latest.UTC(), found
}

// kgIsSep is whether b separates path components.
func kgIsSep(b byte) bool {
	return b == '/' || (runtime.GOOS == "windows" && b == '\\')
}

// kgComponent is one component of a path as std's `Components` yields it.
type kgComponent struct {
	// rank orders the variants as `Component` derives Ord: root, current
	// directory, parent directory, normal.
	rank int
	name string
}

// kgComponents splits a path as `Path::components` does: a leading separator
// is the root, empty parts and interior `.` vanish, a leading `.` stays.
func kgComponents(path string) []kgComponent {
	var out []kgComponent
	if path != "" && kgIsSep(path[0]) {
		out = append(out, kgComponent{rank: 1})
	}
	start := 0
	for i := 0; i <= len(path); i++ {
		if i < len(path) && !kgIsSep(path[i]) {
			continue
		}
		part := path[start:i]
		start = i + 1
		switch part {
		case "":
		case ".":
			if len(out) == 0 {
				out = append(out, kgComponent{rank: 2, name: "."})
			}
		case "..":
			out = append(out, kgComponent{rank: 3, name: ".."})
		default:
			out = append(out, kgComponent{rank: 4, name: part})
		}
	}
	return out
}

// kgComparePaths is `Path::cmp`: component by component, not byte by byte
// (`a/b-c` sorts after `a/b/x`).
func kgComparePaths(a, b string) int {
	x, y := kgComponents(a), kgComponents(b)
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i].rank != y[i].rank {
			return x[i].rank - y[i].rank
		}
		if c := strings.Compare(x[i].name, y[i].name); c != 0 {
			return c
		}
	}
	return len(x) - len(y)
}

// kgStartsWith is `Path::starts_with`: whole components, so `/a/sessions2`
// does not start with `/a/sessions`.
func kgStartsWith(path, prefix string) bool {
	x, y := kgComponents(path), kgComponents(prefix)
	if len(y) > len(x) {
		return false
	}
	for i := range y {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// kgParent is `Path::parent`: absent for a root or an empty path, the empty
// path for a single relative component.
func kgParent(path string) (string, bool) {
	components := kgComponents(path)
	if len(components) == 0 || (len(components) == 1 && components[0].rank == 1) {
		return "", false
	}
	trimmed := path
	for len(trimmed) > 1 && kgIsSep(trimmed[len(trimmed)-1]) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	for strings.HasSuffix(trimmed, "/.") && len(trimmed) > 2 {
		trimmed = trimmed[:len(trimmed)-2]
	}
	i := len(trimmed) - 1
	for i >= 0 && !kgIsSep(trimmed[i]) {
		i--
	}
	if i < 0 {
		return "", true
	}
	for i > 0 && kgIsSep(trimmed[i-1]) {
		i--
	}
	if i == 0 {
		return trimmed[:1], true
	}
	return trimmed[:i], true
}

// kgSortPaths sorts paths as `Vec<PathBuf>::sort` does and drops repeats.
func kgSortPaths(paths []string) []string {
	slices.SortFunc(paths, kgComparePaths)
	out := paths[:0]
	for i, path := range paths {
		if i == 0 || kgComparePaths(paths[i-1], path) != 0 {
			out = append(out, path)
		}
	}
	return out
}

// kgJoin is `Path::join` as text: the base, a separator unless it already
// ends in one, then the name, with no cleaning. An absolute name replaces the
// base.
func kgJoin(base, name string) string {
	if name != "" && kgIsSep(name[0]) {
		return name
	}
	if base == "" {
		return name
	}
	if kgIsSep(base[len(base)-1]) {
		return base + name
	}
	return base + string(os.PathSeparator) + name
}

// kgCanonicalize is `Path::canonicalize`: absolute, symlinks resolved, and an
// error for a path that does not exist.
func kgCanonicalize(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return core.EvalSymlinks(absolute)
}
