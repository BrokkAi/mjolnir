// Port of brokk-sessionwiki 0.34.30 src/adapters/grok.rs.
//
// Grok Build stores one conversation per `sessions/<encoded-cwd>/<uuid>`.

package nativeparser

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GrokBuild reads Grok Build sessions.
type GrokBuild struct {
	home            *string
	configuredPaths bool
}

var _ Adapter = (*GrokBuild)(nil)

// GrokBuildDefault is `GrokBuild::default()`: `$GROK_HOME`, else `~/.grok`.
func GrokBuildDefault() *GrokBuild { return &GrokBuild{home: grokDefaultHome()} }

// grokDefaultHome is `$GROK_HOME`, else `~/.grok`.
func grokDefaultHome() *string {
	if home := os.Getenv("GROK_HOME"); home != "" {
		return &home
	}
	if home, ok := core.UserHome(); ok {
		path := kgJoin(home, ".grok")
		return &path
	}
	return nil
}

// GrokBuildInHome is the sessions under one Grok Build home.
func GrokBuildInHome(home string) *GrokBuild {
	return &GrokBuild{home: &home}
}

// KeepConfiguredPaths keys sessions by the configured home spelling,
// including symlinks, instead of the canonical path.
//
// Retain the configured home spelling in persistent keys and scopes.
// Embedders replacing readers that kept symlinked paths can preserve those
// identities; the default retains existing canonical SW keys. Parsing an
// existing key always preserves the supplied spelling.
func (a *GrokBuild) KeepConfiguredPaths() *GrokBuild {
	a.configuredPaths = true
	return a
}

func (a *GrokBuild) NativeID(key string) (string, bool) { return directoryName(key) }

func (a *GrokBuild) Name() string { return "grok-build" }

func (a *GrokBuild) Root() (string, bool) {
	return grokRoot(a.home, a.configuredPaths, "sessions")
}

// grokRoot is the store root below a Grok home: the configured spelling, or
// else the canonical path when it exists.
func grokRoot(home *string, configuredPaths bool, relative string) (string, bool) {
	if home == nil {
		return "", false
	}
	root := grokAbsolute(kgJoin(*home, relative))
	if configuredPaths {
		return root, true
	}
	if canonical, err := kgCanonicalize(root); err == nil {
		return canonical, true
	}
	return root, true
}

func (a *GrokBuild) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

func (a *GrokBuild) PathKeyDepth() (int, bool) { return 2, true }

var grokBackingFiles = [...]string{"chat_history.jsonl", "history.jsonl", "summary.json", "events.jsonl"}

func (a *GrokBuild) ModifiedAt(key string) (time.Time, bool) {
	files := make([]string, 0, len(grokBackingFiles)+1)
	for _, name := range grokBackingFiles {
		files = append(files, kgJoin(key, name))
	}
	if parent, ok := kgParent(key); ok {
		files = append(files, kgJoin(parent, ".cwd"))
	}
	return kgLatestModified(files)
}

func (a *GrokBuild) Discover() Discovered {
	store := a.Store()
	files := make([]string, len(store.Keys))
	for i, key := range store.Keys {
		files[i] = key.Key
	}
	return Discovered{Files: files, HadError: store.HadError}
}

func (a *GrokBuild) Store() *Store {
	store := &Store{}
	root, ok := a.Root()
	if !ok {
		return store
	}
	for _, cwdDir := range grokDirectories(root, &store.HadError) {
		for _, path := range grokDirectories(cwdDir, &store.HadError) {
			// Native Grok uses chat_history.jsonl. Accept history.jsonl from
			// older exporters too; shared keys always stay directories.
			var files []string
			for _, name := range grokBackingFiles {
				kgTrackFile(kgJoin(path, name), &files, &store.HadError)
			}
			hasHistory := false
			for _, file := range files {
				if name := filepath.Base(file); name == "chat_history.jsonl" || name == "history.jsonl" {
					hasHistory = true
				}
			}
			if !hasHistory {
				continue
			}
			kgTrackFile(kgJoin(cwdDir, ".cwd"), &files, &store.HadError)
			key := grokAbsolute(path)
			store.Keys = append(store.Keys, StoreKey{Key: key, Token: grokChangeToken(files)})
			store.Files = append(store.Files, files...)
		}
	}
	slices.SortFunc(store.Keys, func(a, b StoreKey) int { return strings.Compare(a.Key, b.Key) })
	store.Files = kgSortPaths(store.Files)
	return store
}

func (a *GrokBuild) ParseKey(key string) (*Session, error) { return a.Parse(key) }

func (a *GrokBuild) Parse(path string) (*Session, error) {
	return parseFile(context.Background(), a, path)
}

func (a *GrokBuild) readTranscript(path string, input *transcriptInput) (*Session, error) {
	path = grokAbsolute(path)
	// A bad summary must not hide a recoverable history or encoded cwd.
	var summary any
	if text, err := ReadToStringCapped(kgJoin(path, "summary.json")); err == nil {
		summary, _ = jsParse(text)
	}
	summaryCwd, hasSummaryCwd := jsNonblank(jsPath(summary, "info", "cwd"))
	var directoryCwd string
	hasDirectoryCwd := false
	if !hasSummaryCwd || !recordedAbsolute(summaryCwd) {
		if parent, ok := kgParent(path); ok {
			directoryCwd, hasDirectoryCwd = grokDecodeCwd(parent)
		}
	}
	project := ""
	switch {
	case hasSummaryCwd && recordedAbsolute(summaryCwd):
		project = summaryCwd
	case hasDirectoryCwd:
		project = directoryCwd
	}
	var rawCwd *string
	switch {
	case hasSummaryCwd:
		rawCwd = &summaryCwd
	case hasDirectoryCwd:
		rawCwd = &directoryCwd
	}
	history := kgJoin(path, "history.jsonl")
	if info, err := os.Stat(kgJoin(path, "chat_history.jsonl")); err == nil && info.Mode().IsRegular() {
		history = kgJoin(path, "chat_history.jsonl")
	}
	started, hasStarted := kgTimestamp(jsPath(summary, "info", "created_at"))
	if !hasStarted {
		started, hasStarted = kgTimestamp(jsIndex(summary, "created_at"))
	}
	ended, hasEnded := kgTimestamp(jsPath(summary, "info", "updated_at"))
	if !hasEnded {
		ended, hasEnded = kgTimestamp(jsIndex(summary, "updated_at"))
	}
	var messages []Message
	var evidence grokHistoryEvidence
	var scan recordScan
	for line := range input.stream(history) {
		record, ok := scan.readRecord(line)
		if !ok {
			continue
		}
		evidence.observe(record)
		var ts *time.Time
		for _, key := range [...]string{"timestamp", "time", "created_at"} {
			if t, ok := kgTimestamp(jsIndex(record, key)); ok {
				ts = &t
				break
			}
		}
		if ts != nil {
			if !hasStarted || ts.Before(started) {
				started = *ts
			}
			hasStarted = true
			if !hasEnded || ts.After(ended) {
				ended = *ts
			}
			hasEnded = true
		}
		kind, _ := jsStr(jsIndex(record, "type"))
		switch kind {
		// Human is omitted on write; interjections are also actual user
		// input. Exclude runtime reminders and compaction text.
		case "user":
			if !grokIsInput(record) {
				continue
			}
			messages = grokPushText(messages, RoleUser, kgContentText(jsIndex(record, "content")), ts)
		case "assistant":
			messages = grokPushText(messages, RoleAssistant, kgContentText(jsIndex(record, "content")), ts)
			calls, _ := jsArray(jsIndex(record, "tool_calls"))
			for _, call := range calls {
				var id *string
				if text, ok := jsStr(jsIndex(call, "id")); ok {
					id = &text
				}
				name, ok := jsStr(jsIndex(call, "name"))
				if !ok {
					name = "?"
				}
				args := jsIndex(call, "arguments")
				if text, ok := args.(string); ok {
					if parsed, ok := jsParse(text); ok {
						args = parsed
					}
				}
				messages = append(messages, NewToolCallMessage(ts, ToolCall{
					ID:   id,
					Name: Redact(name),
					Args: kgRedactJSON(args),
				}))
			}
		case "reasoning":
			var texts []string
			parts, _ := jsArray(jsIndex(record, "summary"))
			for _, part := range parts {
				if partKind, _ := jsStr(jsIndex(part, "type")); partKind != "summary_text" {
					continue
				}
				if text, ok := jsStr(jsIndex(part, "text")); ok {
					texts = append(texts, text)
				}
			}
			if text := strings.Join(texts, "\n"); text != "" {
				messages = append(messages, Message{Role: RoleAssistant, Text: Redact(text), Ts: ts, IsThought: true})
			}
		case "tool_result":
			var callID *string
			if text, ok := jsStr(jsIndex(record, "tool_call_id")); ok {
				callID = &text
			}
			// Native results carry no success flag. As in mj's reader,
			// completion is evidence that search_replace actually ran.
			isError, _ := jsBool(jsIndex(record, "is_error"))
			messages = append(messages, NewToolResultMessage(ts, ToolResult{
				CallID:  callID,
				IsError: isError,
				Text:    boundedRedactedOutput(kgContentText(jsIndex(record, "content"))),
			}))
		}
	}
	title := ""
	foundTitle := false
	for _, key := range [...]string{"generated_title", "session_summary"} {
		if text, ok := jsStr(jsIndex(summary, key)); ok && strings.TrimSpace(text) != "" {
			title, foundTitle = redactedTruncate(text, 80), true
			break
		}
	}
	if !foundTitle {
		title = titleFromMessages(messages)
	}
	// ConversationItem lacks timestamps in current Grok releases. Use the
	// native history's mtime when summary/records supply none.
	var modified *time.Time
	if info, err := os.Stat(history); err == nil {
		t := info.ModTime().UTC()
		modified = &t
	}
	touched := evidence.applied()
	session := &Session{
		Incomplete:             scan.incomplete,
		ID:                     ShortID(path),
		Tool:                   a.Name(),
		Path:                   path,
		Project:                project,
		Started:                kgTimePtr(started, hasStarted),
		Ended:                  kgTimePtr(ended, hasEnded),
		Title:                  title,
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(touched),
		CompactedPrefix:        evidence.compactedPrefix,
	}
	if session.Started == nil {
		session.Started = modified
	}
	if session.Ended == nil {
		session.Ended = modified
	}
	return session, nil
}

// grokIsInput is whether a `user` record is real input: the reason is absent
// (or not text), `human` or `interjection`.
func grokIsInput(record any) bool {
	reason, ok := jsStr(jsIndex(record, "synthetic_reason"))
	return !ok || reason == "human" || reason == "interjection"
}

type grokCall struct {
	id   string
	path string
}

type grokHistoryEvidence struct {
	calls           []grokCall
	completed       map[string]bool
	sawPrompt       bool
	compactedPrefix bool
}

func (e *grokHistoryEvidence) observe(record any) {
	if reason, ok := jsStr(jsIndex(record, "synthetic_reason")); ok && reason == "compaction_meta" {
		e.compactedPrefix = e.compactedPrefix || !e.sawPrompt
		return
	}
	kind, _ := jsStr(jsIndex(record, "type"))
	switch kind {
	case "user":
		if grokIsInput(record) {
			e.sawPrompt = e.sawPrompt || strings.TrimSpace(kgContentText(jsIndex(record, "content"))) != ""
		}
	case "assistant":
		calls, _ := jsArray(jsIndex(record, "tool_calls"))
		for _, call := range calls {
			if name, ok := jsStr(jsIndex(call, "name")); !ok || name != "search_replace" {
				continue
			}
			args := jsIndex(call, "arguments")
			if text, ok := args.(string); ok {
				args, _ = jsParse(text)
			}
			id, hasID := jsStr(jsIndex(call, "id"))
			path, hasPath := jsStr(jsIndex(args, "file_path"))
			if hasID && hasPath {
				e.calls = append(e.calls, grokCall{id: id, path: path})
			}
		}
	case "tool_result":
		if failed, _ := jsBool(jsIndex(record, "is_error")); failed {
			return
		}
		if id, ok := jsStr(jsIndex(record, "tool_call_id")); ok {
			if e.completed == nil {
				e.completed = map[string]bool{}
			}
			e.completed[id] = true
		}
	}
}

func (e *grokHistoryEvidence) applied() []string {
	var paths []string
	for _, call := range e.calls {
		if e.completed[call.id] {
			paths = append(paths, call.path)
		}
	}
	return paths
}

// grokAbsolute keeps the path as spelled when it is absolute.
//
// A configured profile's spelling is part of its persistent session key.
// Resolving an alias here would duplicate rows written by native readers that
// used read_dir under that profile, and escape their old scope.
func grokAbsolute(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	cwd, _ := os.Getwd()
	return cwd + string(filepath.Separator) + path
}

// grokDirectories is the directories directly under path, sorted. A missing
// directory is normal; any other failure marks the listing partial.
func grokDirectories(path string, hadError *bool) []string {
	entries, err := os.ReadDir(path)
	if err != nil {
		// Windows reports a file where a directory was expected as a path
		// that is not found, so ask whether anything is there.
		if _, statErr := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) || statErr == nil {
			*hadError = true
		}
		if len(entries) == 0 {
			return nil
		}
	}
	var paths []string
	for _, entry := range entries {
		if entry.Type().IsDir() {
			paths = append(paths, kgJoin(path, entry.Name()))
		}
	}
	slices.SortFunc(paths, kgComparePaths)
	return paths
}

// grokChangeToken lets every backing file contribute, even when another file
// has a newer mtime. `ModifiedAt` supplies the backing-file date
// independently of this opaque fingerprint, for cutoff filtering and store
// reports.
func grokChangeToken(files []string) int64 {
	hash := uint64(0xcbf29ce484222325)
	for _, path := range files {
		// Alias spellings of one store must have the same token, otherwise
		// alternating CLI and embedded syncs continually reparse each other.
		name, _ := fileNameOf(path)
		for i := 0; i < len(name); i++ {
			hash = kgFNVStep(hash, name[i])
		}
		if info, err := os.Stat(path); err == nil {
			for _, b := range kgNanosLE(info.ModTime()) {
				hash = kgFNVStep(hash, b)
			}
			for _, b := range kgLenLE(info.Size()) {
				hash = kgFNVStep(hash, b)
			}
		}
	}
	return kgToken(hash)
}

// grokDecodeCwd is the working directory a session directory's parent names:
// its percent-encoded name, or else the `.cwd` file beside the sessions.
func grokDecodeCwd(directory string) (string, bool) {
	name, ok := directoryName(directory)
	if !ok {
		return "", false
	}
	if decoded, ok := grokPercentDecode(name); ok && recordedAbsolute(decoded) {
		return decoded, true
	}
	text, err := ReadToStringCapped(kgJoin(directory, ".cwd"))
	if err != nil {
		return "", false
	}
	text = strings.TrimRight(text, "\r\n")
	if recordedAbsolute(text) {
		return text, true
	}
	return "", false
}

// grokPercentDecode is the percent decoding of a directory name. A `%` needs
// two following bytes that `u8::from_str_radix(.., 16)` accepts, and the
// result must be UTF-8.
func grokPercentDecode(text string) (string, bool) {
	output := make([]byte, 0, len(text))
	for i := 0; i < len(text); {
		if text[i] != '%' {
			output = append(output, text[i])
			i++
			continue
		}
		// text.get(i + 1..i + 3): both ends must be character boundaries.
		if i+3 > len(text) || (i+3 < len(text) && !utf8.RuneStart(text[i+3])) {
			return "", false
		}
		digits := text[i+1 : i+3]
		// from_str_radix takes an optional leading `+` before the digits.
		digits = strings.TrimPrefix(digits, "+")
		if digits == "" || len(digits) > 2 || strings.ContainsAny(digits, "+-") {
			return "", false
		}
		value, err := strconv.ParseUint(digits, 16, 8)
		if err != nil {
			return "", false
		}
		output = append(output, byte(value))
		i += 3
	}
	if !utf8.Valid(output) {
		return "", false
	}
	return string(output), true
}

// grokPushText is `push_text`: a non-empty text, redacted, as one message.
func grokPushText(messages []Message, role Role, text string, ts *time.Time) []Message {
	if text == "" {
		return messages
	}
	return append(messages, Message{Role: role, Text: Redact(text), Ts: ts})
}

// GrokBuildAgentHost reads Grok Build 2.0 sessions. The unified agent host
// keeps one conversation per `agent-host/sessions/<uuid>` directory: a
// `meta.json` and a SQLite `session.sqlite` whose content-addressed blobs hold
// the messages. A 1.0 session migrated by 2.0 keeps the same UUID, so both
// adapters name the same native session and the 2.0 copy is polled first.
type GrokBuildAgentHost struct {
	home            *string
	configuredPaths bool
}

var _ Adapter = (*GrokBuildAgentHost)(nil)

// GrokBuildAgentHostDefault is the 2.0 sessions under `$GROK_HOME`, else
// `~/.grok`.
func GrokBuildAgentHostDefault() *GrokBuildAgentHost {
	return &GrokBuildAgentHost{home: grokDefaultHome()}
}

// GrokBuildAgentHostInHome is the 2.0 sessions under one Grok Build home.
func GrokBuildAgentHostInHome(home string) *GrokBuildAgentHost {
	return &GrokBuildAgentHost{home: &home}
}

// KeepConfiguredPaths keys sessions by the configured home spelling, as
// `GrokBuild.KeepConfiguredPaths` does.
func (a *GrokBuildAgentHost) KeepConfiguredPaths() *GrokBuildAgentHost {
	a.configuredPaths = true
	return a
}

func (a *GrokBuildAgentHost) NativeID(key string) (string, bool) { return directoryName(key) }

func (a *GrokBuildAgentHost) Name() string { return "grok-build" }

func (a *GrokBuildAgentHost) Root() (string, bool) {
	return grokRoot(a.home, a.configuredPaths, kgJoin("agent-host", "sessions"))
}

func (a *GrokBuildAgentHost) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

func (a *GrokBuildAgentHost) PathKeyDepth() (int, bool) { return 1, true }

// grokAgentHostFiles are the files that carry one 2.0 session. The write-ahead
// log holds committed pages that are not yet in `session.sqlite`.
var grokAgentHostFiles = [...]string{"meta.json", "session.sqlite", "session.sqlite-wal"}

func (a *GrokBuildAgentHost) ModifiedAt(key string) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, name := range grokAgentHostFiles {
		path := kgJoin(key, name)
		var (
			info os.FileInfo
			err  error
		)
		if name == "session.sqlite-wal" {
			info, err = os.Lstat(path)
		} else {
			info, err = os.Stat(path)
		}
		if err != nil {
			continue
		}
		// SQLite creates or truncates a zero-byte -wal sidecar on open or
		// checkpoint; an empty or non-regular WAL carries no commits.
		if name == "session.sqlite-wal" && (!info.Mode().IsRegular() || info.Size() == 0) {
			continue
		}
		if modified := info.ModTime(); !found || modified.After(latest) {
			latest, found = modified, true
		}
	}
	return latest.UTC(), found
}

func (a *GrokBuildAgentHost) Discover() Discovered {
	store := a.Store()
	files := make([]string, len(store.Keys))
	for i, key := range store.Keys {
		files[i] = key.Key
	}
	return Discovered{Files: files, HadError: store.HadError}
}

func (a *GrokBuildAgentHost) Store() *Store {
	store := &Store{}
	root, ok := a.Root()
	if !ok {
		return store
	}
	for _, path := range grokDirectories(root, &store.HadError) {
		var files []string
		for _, name := range grokAgentHostFiles {
			kgTrackFile(kgJoin(path, name), &files, &store.HadError)
		}
		// Retain every session directory under agent-host/sessions so an empty
		// or partial 2.0 store keeps its identity, fails Parse, and preserves
		// the last good indexed transcript instead of yielding to a stale 1.0
		// copy or archiving the row.
		store.Keys = append(store.Keys, StoreKey{Key: grokAbsolute(path), Token: grokChangeToken(files)})
		store.Files = append(store.Files, files...)
	}
	slices.SortFunc(store.Keys, func(a, b StoreKey) int { return strings.Compare(a.Key, b.Key) })
	store.Files = kgSortPaths(store.Files)
	return store
}

func (a *GrokBuildAgentHost) ParseKey(key string) (*Session, error) { return a.Parse(key) }

func (a *GrokBuildAgentHost) Parse(path string) (*Session, error) {
	return parseFile(context.Background(), a, path)
}

// ParseRecorded parses a Grok Build 2.0 session keeping only timestamps
// recorded inside meta.json and session.sqlite, without substituting
// filesystem modification times for missing dates.
func (a *GrokBuildAgentHost) ParseRecorded(path string) (*Session, error) {
	return a.readRecordedTranscript(context.Background(), path)
}

func (a *GrokBuildAgentHost) readTranscript(path string, input *transcriptInput) (*Session, error) {
	modified, hasModified := a.ModifiedAt(grokAbsolute(path))
	session, err := a.readRecordedTranscript(input.ctx, path)
	if err != nil {
		return nil, err
	}
	if session.Started == nil && hasModified {
		t := modified.UTC()
		session.Started = &t
	}
	if session.Ended == nil && hasModified {
		t := modified.UTC()
		session.Ended = &t
	}
	return session, nil
}

func (a *GrokBuildAgentHost) readRecordedTranscript(ctx context.Context, path string) (*Session, error) {
	path = grokAbsolute(path)
	metaText, err := ReadToStringCapped(kgJoin(path, "meta.json"))
	if err != nil {
		return nil, err
	}
	meta, ok := jsParse(metaText)
	if !ok {
		return nil, fmt.Errorf("%s is not valid JSON", kgJoin(path, "meta.json"))
	}
	data, err := grokReadAgentHostDatabase(ctx, kgJoin(path, "session.sqlite"), jsStrOr(jsIndex(meta, "latestRootBlobIdHex")))
	if err != nil {
		return nil, err
	}

	var messages []Message
	var evidence grokHistoryEvidence
	for _, blob := range data.blobs {
		messages = evidence.agentHostMessage(messages, blob)
	}

	// The manifest and listing projection are as current as the database;
	// meta.json can lag them.
	title := ""
	foundTitle := false
	for _, candidate := range [...]any{jsIndex(data.projection, "title"), jsIndex(meta, "title")} {
		if text, ok := jsNonblank(candidate); ok {
			title, foundTitle = redactedTruncate(text, 80), true
			break
		}
	}
	if !foundTitle {
		title = titleFromMessages(messages)
	}
	started, hasStarted := kgTimestamp(jsIndex(meta, "createdAtMs"))
	if !hasStarted {
		started, hasStarted = kgTimestamp(jsIndex(data.manifest, "createdAtMs"))
	}
	ended, hasEnded := kgTimestamp(jsIndex(data.projection, "updatedAtMs"))
	if !hasEnded {
		ended, hasEnded = kgTimestamp(jsIndex(meta, "updatedAtMs"))
	}

	project := ""
	var rawCwd *string
	if workspaces, _ := jsArray(jsIndex(meta, "workspacePaths")); len(workspaces) > 0 {
		if cwd, ok := jsNonblank(workspaces[0]); ok {
			rawCwd = &cwd
			if recordedAbsolute(cwd) {
				project = cwd
			}
		}
	}
	var observed *string
	for _, source := range [...]any{data.manifest, meta} {
		if id, ok := jsNonblank(jsIndex(source, "sessionId")); ok {
			observed = &id
			break
		}
	}
	return &Session{
		ObservedID:             observed,
		ID:                     ShortID(path),
		Tool:                   a.Name(),
		Path:                   path,
		Project:                project,
		Started:                kgTimePtr(started, hasStarted),
		Ended:                  kgTimePtr(ended, hasEnded),
		Title:                  title,
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(evidence.applied()),
	}, nil
}

// grokAgentHostData is one coherent read of a 2.0 session database.
type grokAgentHostData struct {
	manifest, projection any
	// blobs are the parsed message blobs in conversation order.
	blobs []any
}

// grokReadAgentHostDatabase reads the manifest, the listing projection and
// every message blob in one read transaction, so a live writer cannot move the
// root blob between the root and the messages it names. The handle is
// read-only and never immutable: a running agent host appends to the
// write-ahead log, and an immutable handle would miss those pages.
//
// The manifest's root blob is authoritative over meta.json's, which can be
// stale. A missing or malformed blob is an error, never a shorter transcript.
func grokReadAgentHostDatabase(ctx context.Context, path, metaRootHex string) (*grokAgentHostData, error) {
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer tx.Rollback()
	data, err := grokReadAgentHostTx(ctx, tx, metaRootHex)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

func grokReadAgentHostTx(ctx context.Context, tx *sql.Tx, metaRootHex string) (*grokAgentHostData, error) {
	data := &grokAgentHostData{}
	item := func(key string) (any, bool, error) {
		var value []byte
		err := tx.QueryRowContext(ctx, "SELECT value FROM ItemTable WHERE key = ?1", key).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		parsed, ok := jsParseBytes(value)
		if !ok {
			return nil, true, fmt.Errorf("%s is not valid JSON", key)
		}
		return parsed, true, nil
	}
	var err error
	var hasManifest bool
	if data.manifest, hasManifest, err = item("agentHost:sessionManifest"); err != nil {
		return nil, err
	}
	if data.projection, _, err = item("agentHost:listingProjection"); err != nil {
		return nil, err
	}
	root := metaRootHex
	if hasManifest {
		root = jsStrOr(jsIndex(data.manifest, "latestRootBlobIdHex"))
	}
	if root == "" {
		return nil, errors.New("no latest root blob")
	}
	readBlob := func(hash string) ([]byte, error) {
		var value []byte
		err := tx.QueryRowContext(ctx, "SELECT value FROM cursorDiskKV WHERE key = ?1", "agentKv:blob:"+hash).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("blob %s is missing", hash)
		}
		return value, err
	}
	rootBlob, err := readBlob(root)
	if err != nil {
		return nil, err
	}
	hashes, err := grokRootBlobHashes(rootBlob)
	if err != nil {
		return nil, fmt.Errorf("root blob %s: %w", root, err)
	}
	for _, hash := range hashes {
		value, err := readBlob(hash)
		if err != nil {
			return nil, err
		}
		parsed, ok := jsParseBytes(value)
		if !ok {
			return nil, fmt.Errorf("blob %s is not valid JSON", hash)
		}
		data.blobs = append(data.blobs, parsed)
	}
	return data, nil
}

// grokRootBlobHashes is the ordered message blob ids of a root blob: the
// 32-byte length-delimited entries of field 1 in a protobuf message. Other
// fields are skipped; a truncated or unsupported encoding is an error.
func grokRootBlobHashes(data []byte) ([]string, error) {
	var hashes []string
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag>>3 == 0 {
			return nil, errors.New("malformed protobuf tag")
		}
		data = data[n:]
		field := tag >> 3
		wire := tag & 7
		if field == 1 && wire != 2 {
			return nil, fmt.Errorf("malformed protobuf field 1 wire type %d", wire)
		}
		var skip uint64
		switch wire {
		case 0:
			_, n := binary.Uvarint(data)
			if n <= 0 {
				return nil, errors.New("truncated protobuf varint")
			}
			skip = uint64(n)
		case 1:
			skip = 8
		case 5:
			skip = 4
		case 2:
			length, n := binary.Uvarint(data)
			if n <= 0 {
				return nil, errors.New("truncated protobuf length")
			}
			data = data[n:]
			if length > uint64(len(data)) {
				return nil, errors.New("truncated protobuf field")
			}
			if field == 1 {
				if length != sha256Size {
					return nil, fmt.Errorf("malformed protobuf message reference length %d", length)
				}
				hashes = append(hashes, hex.EncodeToString(data[:length]))
			}
			skip = length
		default:
			return nil, fmt.Errorf("unsupported protobuf wire type %d", wire)
		}
		if skip > uint64(len(data)) {
			return nil, errors.New("truncated protobuf field")
		}
		data = data[skip:]
	}
	return hashes, nil
}

const sha256Size = 32

// grokSyntheticBlocks wrap text the agent host adds to a user message.
var grokSyntheticBlocks = [...]string{"user_info", "system-reminder", "system_reminder"}

// grokAgentHostUserText is the prompt a user message part holds: the inside
// of its `<user_query>` blocks, or else the part without the blocks the host
// injected. Empty means the part carries no user input.
func grokAgentHostUserText(text string) string {
	if queries := grokBlocks(text, "user_query", false); len(queries) > 0 {
		return strings.TrimSpace(strings.Join(queries, "\n"))
	}
	for _, tag := range grokSyntheticBlocks {
		text = strings.Join(grokBlocks(text, tag, true), "\n")
	}
	return strings.TrimSpace(text)
}

// grokBlocks splits text on `<tag>...</tag>` blocks. With outside it returns
// the text around the blocks, else the text inside them. An unterminated
// block is ordinary text.
func grokBlocks(text, tag string, outside bool) []string {
	open, closing := "<"+tag+">", "</"+tag+">"
	var pieces []string
	for {
		start := strings.Index(text, open)
		if start < 0 {
			break
		}
		end := strings.Index(text[start+len(open):], closing)
		if end < 0 {
			break
		}
		end += start + len(open)
		if outside {
			pieces = append(pieces, text[:start])
		} else {
			pieces = append(pieces, text[start+len(open):end])
		}
		text = text[end+len(closing):]
	}
	if outside {
		pieces = append(pieces, text)
	}
	return pieces
}

// grokContentParts is a message's content as parts: a string is one text part.
func grokContentParts(content any) []any {
	if text, ok := content.(string); ok {
		return []any{jsonvalue.ObjectOf(map[string]any{"type": "text", "text": text})}
	}
	parts, _ := jsArray(content)
	return parts
}

// grokMutatingTools name the calls whose completion proves a file changed.
// `search_replace` is the 1.0 name, kept for migrated conversations.
var grokMutatingTools = [...]string{"Write", "StrReplace", "EditNotebook", "Delete", "search_replace"}

// agentHostMessage appends what one message blob contributes to the
// transcript and records its file edits. System messages carry no
// conversation.
func (e *grokHistoryEvidence) agentHostMessage(messages []Message, message any) []Message {
	role, _ := jsStr(jsIndex(message, "role"))
	content := jsIndex(message, "content")
	switch role {
	case "user":
		for _, part := range grokContentParts(content) {
			if kind, _ := jsStr(jsIndex(part, "type")); kind != "" && kind != "text" {
				continue
			}
			messages = grokPushText(messages, RoleUser, grokAgentHostUserText(jsStrOr(jsIndex(part, "text"))), nil)
		}
	case "assistant":
		for _, part := range grokContentParts(content) {
			kind, _ := jsStr(jsIndex(part, "type"))
			switch kind {
			case "text":
				messages = grokPushText(messages, RoleAssistant, jsStrOr(jsIndex(part, "text")), nil)
			case "reasoning", "thinking":
				text, ok := jsStr(jsIndex(part, "text"))
				if !ok {
					text = jsStrOr(jsIndex(part, "reasoning"))
				}
				if text != "" {
					messages = append(messages, Message{Role: RoleAssistant, Text: Redact(text), IsThought: true})
				}
			case "tool-call":
				messages = append(messages, e.agentHostToolCall(part))
			}
		}
	case "tool":
		for _, part := range grokContentParts(content) {
			if kind, _ := jsStr(jsIndex(part, "type")); kind != "tool-result" {
				continue
			}
			messages = append(messages, e.agentHostToolResult(message, part))
		}
	}
	return messages
}

func (e *grokHistoryEvidence) agentHostToolCall(part any) Message {
	var id *string
	if text, ok := jsStr(jsIndex(part, "toolCallId")); ok {
		id = &text
	}
	name, ok := jsStr(jsIndex(part, "toolName"))
	if !ok {
		name = "?"
	}
	args := jsIndex(part, "args")
	if text, ok := args.(string); ok {
		if parsed, ok := jsParse(text); ok {
			args = parsed
		}
	}
	if id != nil && slices.Contains(grokMutatingTools[:], name) {
		for _, key := range [...]string{"path", "file_path", "target_notebook"} {
			if path, ok := jsNonblank(jsIndex(args, key)); ok {
				e.calls = append(e.calls, grokCall{id: *id, path: path})
				break
			}
		}
	}
	return NewToolCallMessage(nil, ToolCall{ID: id, Name: Redact(name), Args: kgRedactJSON(args)})
}

func (e *grokHistoryEvidence) agentHostToolResult(message, part any) Message {
	callID, ok := jsStr(jsIndex(part, "toolCallId"))
	if !ok {
		callID, ok = jsStr(jsIndex(message, "id"))
	}
	var id *string
	if ok {
		id = &callID
	}
	isError, _ := jsBool(jsIndex(part, "isError"))
	if failed, _ := jsBool(jsPath(part, "providerOptions", "cursor", "highLevelToolCallResult", "isError")); failed {
		isError = true
	}
	if failed, _ := jsBool(jsPath(message, "providerOptions", "cursor", "highLevelToolCallResult", "isError")); failed {
		isError = true
	}
	if id != nil && !isError {
		if e.completed == nil {
			e.completed = map[string]bool{}
		}
		e.completed[*id] = true
	}
	text := ""
	switch result := jsIndex(part, "result").(type) {
	case string:
		text = result
	case nil:
	default:
		if encoded, err := jsonvalue.Marshal(result); err == nil {
			text = string(encoded)
		}
	}
	if text == "" {
		text = kgContentText(jsIndex(part, "experimental_content"))
	}
	return NewToolResultMessage(nil, ToolResult{CallID: id, IsError: isError, Text: boundedRedactedOutput(text)})
}
