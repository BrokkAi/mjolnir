// Port of brokk-sessionwiki 0.34.30 src/adapters/mod.rs.

package nativeparser

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"iter"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// recordedAbsolute is whether a path a harness recorded is absolute. The text
// belongs to the machine the harness ran on, which is this one or a POSIX
// session target, so `/repo` is absolute on a Windows host as well.
func recordedAbsolute(path string) bool {
	return core.IsAbsoluteOnHostOrTarget(path)
}

// recordedJoin is name under a directory a harness recorded, joined with the
// separator that directory is spelled with and not this machine's: `\` only
// for a directory spelled with `\` alone.
func recordedJoin(directory, name string) string {
	separator := "/"
	if !strings.Contains(directory, "/") && strings.Contains(directory, `\`) {
		separator = `\`
	}
	if directory == "" || strings.HasSuffix(directory, separator) {
		return directory + name
	}
	return directory + separator + name
}

// StoreKey is one session of a shared store: its stable key, which doubles
// as the session's stored path, and its change token.
type StoreKey struct {
	Key   string
	Token int64
}

// Store is a store that holds many sessions in one place rather than one
// file per session. The indexer enumerates sessions from Keys, re-parsing
// only changed ones, instead of calling Discover and Parse.
type Store struct {
	// Keys is every session, cheap to compute without a full parse. The
	// change token (the session's updated time in ms, for example) drives
	// incremental re-indexing; the key identifies the session for ParseKey.
	Keys []StoreKey
	// Files are the backing files (the database), for `scan` size
	// accounting.
	Files []string
	// HadError: a backing store existed but could not be read this run
	// (locked, half-written, permissions). The indexer then skips deletion
	// reconciliation, so a transient read failure cannot archive the whole
	// corpus off an incomplete key set.
	HadError bool
}

// Discovered is the result of file discovery. HadError means the listing
// is PARTIAL: a directory that exists could not be read (permissions,
// transient IO). The indexer still indexes what was found but skips deletion
// reconciliation, so a partial walk cannot archive live sessions off an
// incomplete listing - the same guard Store.HadError gives shared-store
// adapters. A root that simply does not exist on this machine is normal, not
// an error.
type Discovered struct {
	Files    []string
	HadError bool
}

// Adapter is one supported agent tool: where it keeps its sessions and how
// to parse one into a Session. Embed AdapterDefaults for the methods the
// Rust trait gives default bodies.
type Adapter interface {
	// NativeID is the literal harness identity, when it can be resolved from
	// the key or source.
	NativeID(key string) (string, bool)
	Name() string
	// Root is the store root, e.g. ~/.claude/projects. It may not exist on
	// this machine.
	Root() (string, bool)
	// Discover lists every session file under the root, with a partial-walk
	// flag the indexer uses to protect deletion reconciliation.
	Discover() Discovered
	// Parse parses one session file. It must never panic on malformed input;
	// skip bad lines and return what could be read.
	Parse(path string) (*Session, error)
	// Store is the shared store for tools that do not use one file per
	// session; nil for an ordinary file-per-session adapter.
	Store() *Store
	// ParseKey parses one session of a shared store by its key (from
	// Store().Keys). Only called for adapters that return a Store.
	ParseKey(key string) (*Session, error)
	// ModifiedAt is the actual last activity time of a shared-store key,
	// independent of its opaque change token. Bounded sync compares this time
	// to its cutoff and `scan` uses it for the store's time span. Keep this
	// metadata-only; it must not parse the conversation. false preserves the
	// legacy token interpretation for adapters whose tokens already encode
	// timestamps.
	ModifiedAt(key string) (time.Time, bool)
	// PathKeyDepth opts a filesystem shared store into alias-aware indexing.
	// The depth is the fixed number of path components below its store root
	// in each key (Grok: project/session = 2; Muse:
	// year/month/day/session/file = 5). Sync identifies aliased roots
	// without requiring session files to exist, and retains the existing
	// indexed key and ID across different writers.
	PathKeyDepth() (int, bool)
	// ReconcileScope limits deletion reconciliation to part of this tool's
	// indexed rows. When it returns a prefix, only indexed rows whose key
	// starts with the prefix are considered for archiving after this adapter
	// runs. Use it when the adapter's store holds only part of a tool's
	// sessions - for example several installations of the same tool sharing
	// one tool name, each listing only its own keys - so that one
	// installation's sync cannot archive another's rows. The default is that
	// the adapter speaks for every row of its tool.
	ReconcileScope() (string, bool)
}

// AdapterDefaults holds the Adapter methods the Rust trait implements by
// default.
type AdapterDefaults struct{}

func (AdapterDefaults) NativeID(string) (string, bool) { return "", false }
func (AdapterDefaults) Store() *Store                  { return nil }
func (AdapterDefaults) ParseKey(string) (*Session, error) {
	return nil, errors.New("this adapter is not a shared store")
}
func (AdapterDefaults) ModifiedAt(string) (time.Time, bool) { return time.Time{}, false }
func (AdapterDefaults) PathKeyDepth() (int, bool)           { return 0, false }
func (AdapterDefaults) ReconcileScope() (string, bool)      { return "", false }

//sumtype:decl
type fileReader interface {
	readTranscript(string, *transcriptInput) (*Session, error)
}

func parseFile(ctx context.Context, reader fileReader, path string) (*Session, error) {
	input := &transcriptInput{ctx: ctx}
	session, err := reader.readTranscript(path, input)
	if input.err != nil {
		return nil, input.err
	}
	return session, err
}

// ParseHistory folds a complete snapshot. The reader belongs to this
// call, so a failed or cancelled pass cannot publish a prefix.
func ParseHistory(ctx context.Context, adapter Adapter, key string, shared bool) (*Session, error) {
	var session *Session
	var err error
	if reader, ok := adapter.(fileReader); ok {
		session, err = parseFile(ctx, reader, key)
	} else if shared {
		session, err = adapter.ParseKey(key)
	} else {
		session, err = adapter.Parse(key)
	}
	if err != nil || session == nil {
		return nil, err
	}
	FoldToolParts(session)
	return session, nil
}

type transcriptInput struct {
	ctx context.Context
	err error
}

func (in *transcriptInput) stream(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if in.err != nil {
			return
		}
		for line, err := range sessionRecords(path) {
			if err != nil {
				in.err = err
				return
			}
			if in.err = in.ctx.Err(); in.err != nil || !yield(line) {
				return
			}
		}
	}
}

func ParseSession(adapter Adapter, path string) (*Session, error) {
	return ParseHistory(context.Background(), adapter, path, false)
}
func ParseSessionKey(adapter Adapter, key string) (*Session, error) {
	return ParseHistory(context.Background(), adapter, key, true)
}

// rootScope is the ReconcileScope for an adapter pinned to root: every key
// under that directory, as a path prefix.
func rootScope(root *string) (string, bool) {
	if root == nil {
		return "", false
	}
	prefix := *root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return prefix, true
}

// All is every registered adapter with its stock location.
//
// The crate also registers Gemini, the Cline family, gajae-code, Continue,
// gptme, Aider and Prodex. Mjolnir drops every adapter of an unsupported
// harness (mj-sessionwiki `native_adapters` keeps only the ones whose tool
// name is a Mjolnir harness), so those modules are not ported and All lists
// the ported adapters in the crate's order.
func All() []Adapter {
	return []Adapter{
		ClaudeCodeDefault(),
		CodexDefault(),
		CodexArchived(),
		CodexHistoryDefault(),
		AntigravityIDE(),
		AntigravityCLI(),
		OpenCodeDefault(),
		MuseDefault(),
		KimiCodeDefault(),
		GrokBuildDefault(),
		DshDefault(),
		DshACPDefault(),
	}
}

// ByName is the first registered adapter with that name, or nil.
func ByName(name string) Adapter {
	for _, adapter := range All() {
		if adapter.Name() == name {
			return adapter
		}
	}
	return nil
}

// Named is every registered store of one tool. Codex has three: its
// rollouts, its archived rollouts and its thread history; ByName returns the
// first.
func Named(name string) []Adapter {
	var found []Adapter
	for _, adapter := range All() {
		if adapter.Name() == name {
			found = append(found, adapter)
		}
	}
	return found
}

// Report is the filesystem-only summary of a store, used by `scan`. No
// parsing involved. nil when the store is absent or empty.
func Report(adapter Adapter) *StoreReport {
	root, ok := adapter.Root()
	if !ok {
		return nil
	}
	// Shared store (e.g. SQLite): presence comes from the store itself (the db
	// can live outside `root` via OPENCODE_DB), so this is checked before the
	// root-exists gate. Size is the backing files, count is the sessions, and
	// the time span comes from the per-session change tokens.
	if store := adapter.Store(); store != nil {
		if len(store.Keys) == 0 {
			return nil // present but no sessions yet - not worth a scan row
		}
		var bytes uint64
		for _, file := range store.Files {
			if info, err := os.Stat(file); err == nil {
				bytes += uint64(info.Size())
			}
		}
		// Prefer explicit activity dates. Legacy stores encode milliseconds
		// in their tokens; zero means an unknown date.
		var oldest, newest *time.Time
		for _, key := range store.Keys {
			var activity time.Time
			if modified, ok := adapter.ModifiedAt(key.Key); ok {
				activity = modified
			} else if key.Token > 0 {
				activity = time.UnixMilli(key.Token).UTC()
			} else {
				continue
			}
			if oldest == nil || activity.Before(*oldest) {
				oldest = &activity
			}
			if newest == nil || activity.After(*newest) {
				newest = &activity
			}
		}
		return &StoreReport{Tool: adapter.Name(), Root: root, Files: len(store.Keys), Bytes: bytes, Oldest: oldest, Newest: newest}
	}
	if _, err := os.Stat(root); err != nil {
		return nil
	}
	var bytes uint64
	var oldest, newest *time.Time
	count := 0
	for _, file := range adapter.Discover().Files {
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		count++
		bytes += uint64(info.Size())
		modified := info.ModTime().UTC()
		if oldest == nil || modified.Before(*oldest) {
			oldest = &modified
		}
		if newest == nil || modified.After(*newest) {
			newest = &modified
		}
	}
	if count == 0 {
		return nil // root exists but holds no session files
	}
	return &StoreReport{Tool: adapter.Name(), Root: root, Files: count, Bytes: bytes, Oldest: oldest, Newest: newest}
}

// titleFromMessages picks a session title from messages when the tool does
// not store one. First user message that is not harness boilerplate wins.
func titleFromMessages(messages []Message) string {
	for _, message := range messages {
		if message.Role == RoleUser &&
			!strings.HasPrefix(strings.TrimLeftFunc(message.Text, unicode.IsSpace), "<") &&
			strings.TrimSpace(message.Text) != "" {
			return redactedTruncate(message.Text, 80)
		}
	}
	return "(no user prompt)"
}

// redactedTruncate redacts the complete logical value before bounding a
// derived field. The order matters: truncating first can leave a credential
// prefix too short for the redactor to recognize.
func redactedTruncate(text string, limit int) string {
	return Truncate(Redact(text), limit)
}

const maxToolOutputBytes = 8 * 1024

// boundedRedactedOutput redacts a complete tool result, then caps it without
// splitting a UTF-8 code point. Redacting before truncation keeps credential
// detection intact.
func boundedRedactedOutput(text string) string {
	redacted := Redact(text)
	end := min(len(redacted), maxToolOutputBytes)
	for end > 0 && end < len(redacted) && !utf8.RuneStart(redacted[end]) {
		end--
	}
	return strings.Clone(redacted[:end])
}

// parseTS is chrono's `DateTime::parse_from_rfc3339` converted to UTC.
func parseTS(text string) (time.Time, bool) {
	return parseRFC3339(text)
}

// cleanPath is path hygiene shared by `touched` and `edits`: trim, and reject
// the shapes that are not a real edited path (empty, embedded newline,
// absurdly long). It returns the cleaned path or false to drop it, so the two
// provenance layers apply IDENTICAL rules and never diverge.
func cleanPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p != "" && !strings.Contains(p, "\n") && len(p) <= 4096 {
		return p, true
	}
	return "", false
}

// dedupRawPaths dedupes native paths by literal spelling, preserving
// encounter order.
func dedupRawPaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := paths[:0:0]
	for _, path := range paths {
		if !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	return out
}

// fileNameOf is Path::file_name as text: the last normal component of path,
// absent for a root or a path ending in `..`.
func fileNameOf(path string) (string, bool) {
	trimmed := strings.TrimRight(path, "/"+string(filepath.Separator)) //nolint:staticcheck // SA1024: distinct on Windows
	for strings.HasSuffix(trimmed, "/.") || trimmed == "." {
		trimmed = strings.TrimRight(strings.TrimSuffix(trimmed, "."), "/")
	}
	if trimmed == "" {
		return "", false
	}
	name := trimmed
	if i := strings.LastIndexAny(trimmed, "/"+string(filepath.Separator)); i >= 0 {
		name = trimmed[i+1:]
	}
	if name == "" || name == ".." {
		return "", false
	}
	return name, true
}

// splitFileName is Path's rsplit_file_at_dot: the stem and extension of a file
// name. A name that starts with its only dot has no extension.
func splitFileName(name string) (stem string, extension string, hasExtension bool) {
	if name == ".." {
		return name, "", false
	}
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, "", false
	}
	return name[:i], name[i+1:], true
}

// filenameStem is Path::file_stem as text, absent when the path has none or
// it is not UTF-8.
func filenameStem(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok || !utf8.ValidString(name) {
		return "", false
	}
	stem, _, _ := splitFileName(name)
	return stem, true
}

// fileExtensionOf is Path::extension as text.
func fileExtensionOf(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok {
		return "", false
	}
	_, extension, has := splitFileName(name)
	return extension, has
}

// directoryName is `path.file_name().to_str()`.
func directoryName(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok || !utf8.ValidString(name) {
		return "", false
	}
	return name, true
}

func decodeSessionJSON(path string, dst any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(json.UnmarshalRead(file, dst), file.Close())
}

// Only a complete JSON object can establish a new identity. Skip the
// messages while streaming, including when the id follows the transcript.
func jsonFileIDDefinitive(path string) (string, bool, bool) {
	stem, ok := filenameStem(path)
	var header *struct {
		ID string `json:"id"`
	}
	if decodeSessionJSON(path, &header) != nil || header == nil {
		return stem, ok, false
	}
	if strings.TrimSpace(header.ID) != "" {
		return header.ID, true, true
	}
	return stem, ok, true
}

// HistoryIdentity returns an empty ID for an inconclusive read. A positive
// Codex child marker in the ID record saves parsing the entire rollout.
// Other sources can still identify a child during the full parse.
func HistoryIdentity(adapter Adapter, key string) (id string, subagent bool) {
	if _, ok := adapter.(*Codex); ok {
		id, child, definitive := codexRolloutIdentity(key)
		if !definitive {
			return "", false
		}
		return id, child
	}
	id, ok, definitive := NativeIDDefinitive(adapter, key)
	if !ok || !definitive {
		return "", false
	}
	return id, false
}

// NativeIDDefinitive reports whether an adapter's result survived source reads.
func NativeIDDefinitive(adapter Adapter, key string) (string, bool, bool) {
	if a, ok := adapter.(interface {
		NativeIDDefinitive(string) (string, bool, bool)
	}); ok {
		return a.NativeIDDefinitive(key)
	}
	id, ok := adapter.NativeID(key)
	return id, ok, true
}

// nestedJSONL enumerates regular JSONL files in a deterministic order,
// without following symlinks.
func nestedJSONL(root string) ([]string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	var files []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if entry.Type().IsRegular() {
			if extension, ok := fileExtensionOf(path); ok && extension == "jsonl" {
				files = append(files, path)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// homeDir is `dirs::home_dir()`: a non-empty HOME, then the account database.
func homeDir() (string, bool) {
	if home := os.Getenv("HOME"); home != "" && runtime.GOOS != "windows" {
		return home, true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, true
	}
	if account, err := user.Current(); err == nil && account.HomeDir != "" {
		return account.HomeDir, true
	}
	return "", false
}

var (
	_ Adapter = (*Codex)(nil)
	_ Adapter = (*CodexHistory)(nil)
	_ Adapter = (*ClaudeCode)(nil)
	_ Adapter = (*KimiCode)(nil)
	_ Adapter = (*GrokBuild)(nil)
	_ Adapter = (*Muse)(nil)
	_ Adapter = (*Dsh)(nil)
	_ Adapter = (*Antigravity)(nil)
	_ Adapter = (*OpenCode)(nil)
)
