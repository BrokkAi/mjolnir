// Port of brokk-sessionwiki 0.34.30 src/adapters/grok.rs.
//
// Grok Build stores one conversation per `sessions/<encoded-cwd>/<uuid>`.

package brokksessionwiki

import (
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
)

// GrokBuild reads Grok Build sessions.
type GrokBuild struct {
	home            *string
	configuredPaths bool
}

var _ Adapter = (*GrokBuild)(nil)

// GrokBuildDefault is `GrokBuild::default()`: `$GROK_HOME`, else `~/.grok`.
func GrokBuildDefault() *GrokBuild {
	if home := os.Getenv("GROK_HOME"); home != "" {
		return &GrokBuild{home: &home}
	}
	if home, ok := homeDir(); ok {
		path := kgJoin(home, ".grok")
		return &GrokBuild{home: &path}
	}
	return &GrokBuild{}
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
	if a.home == nil {
		return "", false
	}
	root := grokAbsolute(kgJoin(*a.home, "sessions"))
	if a.configuredPaths {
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
	lines, windowed, err := SessionLinesKeeping(history, func(line string) bool {
		record, ok := jsParse(line)
		if !ok {
			return false
		}
		kind, _ := jsStr(jsIndex(record, "type"))
		return kind == "user" || kind == "assistant" || kind == "reasoning"
	})
	if err != nil {
		return nil, fmt.Errorf("read Grok Build history %s: %w", history, err)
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
	var validity jsonlValidity
	for _, line := range lines {
		record, ok := validity.parse(line)
		if !ok {
			continue
		}
		if !windowed {
			evidence.observe(record)
		}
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
	if windowed {
		if err := ForEachLine(history, func(line string) {
			record, ok := validity.parse(line)
			if ok {
				evidence.observe(record)
			}
		}); err != nil {
			return nil, err
		}
	}
	if err := validity.err(); err != nil {
		return nil, err
	}
	touched := evidence.applied()
	if windowed {
		title = "[windowed] " + title
	}
	session := &Session{
		ID:                     ShortID(path),
		Tool:                   a.Name(),
		Path:                   path,
		Project:                project,
		Started:                kgTimePtr(started, hasStarted),
		Ended:                  kgTimePtr(ended, hasEnded),
		Title:                  title,
		Messages:               messages,
		RawCwd:                 rawCwd,
		ActionsPartial:         windowed,
		MalformedRecords:       validity.malformed,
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
