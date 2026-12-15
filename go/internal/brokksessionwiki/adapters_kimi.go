// Port of brokk-sessionwiki 0.34.30 src/adapters/kimi.rs.
//
// Kimi Code's indexed session directories and main-agent wire stream.

package brokksessionwiki

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// KimiCode reads Kimi Code sessions.
type KimiCode struct {
	home *string

	mu      sync.Mutex
	indexes map[string]*kimiCachedIndex
	// indexReads counts the reads of session_index.jsonl. Rust keeps the
	// counter only under `#[cfg(test)]`; production Go code cannot be
	// compiled differently for tests, and one atomic add per index read costs
	// nothing.
	indexReads atomic.Int64
}

var _ Adapter = (*KimiCode)(nil)

// kimiIndexSnapshot is the parsed session_index.jsonl.
type kimiIndexSnapshot struct {
	// indexed is the live sessions by id: the session directory and the
	// working directory the index recorded for it.
	indexed      map[string]kimiIndexed
	recordedCwds map[string]string
	hadError     bool
}

type kimiIndexed struct {
	dir string
	cwd string
}

type kimiCachedIndex struct {
	stamp    *kimiIndexStamp
	snapshot *kimiIndexSnapshot
}

// kimiIndexStamp is what identifies one version of the index file.
type kimiIndexStamp struct {
	length      uint64
	modified    [2]int64
	hasModified bool
	// identity is the file's identity and change time where the platform
	// has them (kimiFileIdentity), and zero elsewhere.
	identity [4]int64
}

func kimiIndexStampOf(path string, info os.FileInfo) *kimiIndexStamp {
	stamp := &kimiIndexStamp{length: uint64(info.Size()), identity: kimiFileIdentity(path, info)}
	if modified := info.ModTime(); !modified.IsZero() {
		stamp.modified = [2]int64{modified.Unix(), int64(modified.Nanosecond())}
		stamp.hasModified = true
	}
	return stamp
}

func kimiStampsEqual(a, b *kimiIndexStamp) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// KimiCodeDefault is `KimiCode::default()`: `$KIMI_CODE_HOME`, else
// `~/.kimi-code`.
func KimiCodeDefault() *KimiCode {
	if home := os.Getenv("KIMI_CODE_HOME"); home != "" {
		return &KimiCode{home: &home}
	}
	if home, ok := homeDir(); ok {
		path := kgJoin(home, ".kimi-code")
		return &KimiCode{home: &path}
	}
	return &KimiCode{}
}

// KimiCodeInHome is the sessions under one Kimi Code home.
func KimiCodeInHome(home string) *KimiCode {
	return &KimiCode{home: &home}
}

func (a *KimiCode) resolvedHome() (string, bool) {
	if a.home == nil {
		return "", false
	}
	return kimiAbsolute(*a.home), true
}

func (a *KimiCode) sessionHome(path string) (string, bool) {
	// `show` reparses paths using the default adapter even when discovery
	// used in_home. Infer only the two native layouts, never walk upwards
	// through arbitrary projects looking for another installation.
	parent, ok := kgParent(path)
	if !ok {
		return "", false
	}
	var sessions string
	hasSessions := false
	if name, ok := fileNameOf(parent); ok && name == "sessions" {
		sessions, hasSessions = parent, true
	} else if grandparent, ok := kgParent(parent); ok {
		if name, ok := fileNameOf(grandparent); ok && name == "sessions" {
			sessions, hasSessions = grandparent, true
		}
	}
	if hasSessions {
		if home, ok := kgParent(sessions); ok {
			return home, true
		}
	}
	return a.resolvedHome()
}

func (a *KimiCode) indexedCwd(path string) (string, bool) {
	id, ok := fileNameOf(path)
	if !ok {
		return "", false
	}
	home, ok := a.sessionHome(path)
	if !ok {
		return "", false
	}
	cwd, ok := a.indexSnapshot(home).recordedCwds[id]
	return cwd, ok
}

// indexSnapshot shares discovery and cwd fallback one parsed snapshot per
// canonical home. Check cheap file metadata on every lookup so appends and
// atomic replacements refresh the snapshot without rescanning it per
// session.
func (a *KimiCode) indexSnapshot(home string) *kimiIndexSnapshot {
	path := kgJoin(kimiAbsolute(home), "session_index.jsonl")
	var stamp *kimiIndexStamp
	info, err := os.Stat(path)
	switch {
	case err == nil:
		stamp = kimiIndexStampOf(path, info)
	case errors.Is(err, fs.ErrNotExist):
	default:
		return &kimiIndexSnapshot{hadError: true}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if cached, ok := a.indexes[path]; ok && kimiStampsEqual(cached.stamp, stamp) {
		return cached.snapshot
	}
	var snapshot *kimiIndexSnapshot
	if stamp != nil {
		a.indexReads.Add(1)
		text, err := ReadToStringCapped(path)
		if err != nil {
			// Do not cache read failures: permissions and transient I/O can
			// recover without a corresponding metadata change.
			return &kimiIndexSnapshot{hadError: true}
		}
		snapshot = kimiParseIndex(text)
	} else {
		snapshot = &kimiIndexSnapshot{}
	}
	if a.indexes == nil {
		a.indexes = map[string]*kimiCachedIndex{}
	}
	a.indexes[path] = &kimiCachedIndex{stamp: stamp, snapshot: snapshot}
	return snapshot
}

func kimiParseIndex(text string) *kimiIndexSnapshot {
	snapshot := &kimiIndexSnapshot{indexed: map[string]kimiIndexed{}, recordedCwds: map[string]string{}}
	for _, line := range strLines(text) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		record, ok := jsParse(line)
		if !ok {
			snapshot.hadError = true
			continue
		}
		id, ok := jsStr(jsIndex(record, "sessionId"))
		if !ok || !kimiValidComponent(id) {
			snapshot.hadError = true
			continue
		}
		// Keep cwd evidence for named directories, including tombstoned
		// ones.
		if cwd, ok := jsNonblank(jsIndex(record, "workDir")); ok {
			snapshot.recordedCwds[id] = cwd
		}
		// The append-only index's last complete entry wins. Never resurrect
		// an unindexed directory by walking it.
		if deleted, ok := jsBool(jsIndex(record, "deleted")); ok && deleted {
			delete(snapshot.indexed, id)
			continue
		}
		dir, hasDir := jsStr(jsIndex(record, "sessionDir"))
		cwd, hasCwd := jsStr(jsIndex(record, "workDir"))
		if !hasDir || !hasCwd {
			snapshot.hadError = true
			continue
		}
		if name, ok := fileNameOf(dir); !filepath.IsAbs(dir) || !ok || name != id {
			snapshot.hadError = true
			continue
		}
		snapshot.indexed[id] = kimiIndexed{dir: dir, cwd: cwd}
	}
	return snapshot
}

func (a *KimiCode) NativeID(key string) (string, bool) { return directoryName(key) }

func (a *KimiCode) Name() string { return "kimi-code" }

func (a *KimiCode) Root() (string, bool) {
	home, ok := a.resolvedHome()
	if !ok {
		return "", false
	}
	return kimiAbsolute(kgJoin(home, "sessions")), true
}

func (a *KimiCode) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

func (a *KimiCode) PathKeyDepth() (int, bool) { return 0, false }

func (a *KimiCode) ModifiedAt(key string) (time.Time, bool) {
	var hadError bool
	files := kimiSessionFiles(key, &hadError)
	// Global index appends must not make every historical session recent.
	// Semantic index changes still invalidate their session on full sync.
	return kgLatestModified(files)
}

func (a *KimiCode) Discover() Discovered {
	store := a.Store()
	files := make([]string, len(store.Keys))
	for i, key := range store.Keys {
		files[i] = key.Key
	}
	return Discovered{Files: files, HadError: store.HadError}
}

func (a *KimiCode) Store() *Store {
	store := &Store{}
	home, ok := a.resolvedHome()
	if !ok {
		return store
	}
	kgTrackFile(kgJoin(home, "session_index.jsonl"), &store.Files, &store.HadError)
	snapshot := a.indexSnapshot(home)
	store.HadError = store.HadError || snapshot.hadError
	root, ok := a.Root()
	if !ok {
		return store
	}
	ids := make([]string, 0, len(snapshot.indexed))
	for id := range snapshot.indexed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		entry := snapshot.indexed[id]
		info, err := os.Lstat(entry.dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				store.HadError = true
			}
			continue
		}
		if core.ModeIsLink(info.Mode()) || !info.IsDir() {
			continue
		}
		path, err := kgCanonicalize(entry.dir)
		if err != nil {
			store.HadError = true
			continue
		}
		if !kgStartsWith(path, root) {
			continue
		}
		state, err := kimiReadJSONOptional(kgJoin(path, "state.json"))
		if err != nil {
			store.HadError = true
			continue
		}
		if archived, ok := jsBool(jsIndex(state, "archived")); ok && archived {
			continue
		}
		// The shared index is counted once above. Its mtime changes for
		// unrelated sessions; only this entry's semantic metadata belongs in
		// this session's token.
		files := kimiSessionFiles(path, &store.HadError)
		store.Keys = append(store.Keys, StoreKey{Key: path, Token: kimiChangeToken(files, path, entry.cwd)})
		store.Files = append(store.Files, files...)
	}
	store.Files = kgSortPaths(store.Files)
	return store
}

func (a *KimiCode) ParseKey(key string) (*Session, error) { return a.Parse(key) }

func (a *KimiCode) Parse(path string) (*Session, error) {
	path = kimiAbsolute(path)
	state, err := kimiReadJSONOptional(kgJoin(path, "state.json"))
	if err != nil {
		return nil, err
	}
	indexedCwd, hasIndexedCwd := a.indexedCwd(path)
	var stateCwds []string
	for _, key := range [...]string{"workDir", "cwd"} {
		if cwd, ok := jsNonblank(jsIndex(state, key)); ok {
			stateCwds = append(stateCwds, cwd)
		}
	}
	candidates := stateCwds
	if hasIndexedCwd {
		candidates = append(slices.Clone(stateCwds), indexedCwd)
	}
	project := ""
	for _, cwd := range candidates {
		if recordedAbsolute(cwd) {
			project = cwd
			break
		}
	}
	var rawCwd *string
	if len(candidates) > 0 {
		rawCwd = &candidates[0]
	}
	wire := kgJoin(path, "wire.jsonl")
	if kimiIsDirNoFollow(kgJoin(path, "agents")) && kimiIsDirNoFollow(kgJoin(path, "agents/main")) &&
		kimiIsFileNoFollow(kgJoin(path, "agents/main/wire.jsonl")) {
		wire = kgJoin(path, "agents/main/wire.jsonl")
	}
	info, err := os.Lstat(wire)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Kimi wire is not a regular file")
	}
	lines, windowed, err := SessionLinesKeeping(wire, func(line string) bool {
		record, ok := jsParse(line)
		if !ok {
			return false
		}
		if kind, _ := jsStr(jsIndex(record, "type")); kind == "turn.prompt" || kind == "turn.steer" {
			return true
		}
		part, _ := jsStr(jsPath(record, "event", "part", "type"))
		return part == "text"
	})
	if err != nil {
		return nil, err
	}
	var evidence kimiWireEvidence
	var validity jsonlValidity
	var messages []Message
	started, hasStarted := kgTimestamp(jsIndex(state, "createdAt"))
	ended, hasEnded := kgTimestamp(jsIndex(state, "updatedAt"))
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
		case "turn.prompt", "turn.steer":
			if origin, _ := jsStr(jsPath(record, "origin", "kind")); origin == "user" {
				messages = kimiPushText(messages, RoleUser, kgContentText(jsIndex(record, "input")), ts, false)
			}
		case "context.append_loop_event":
			event := jsIndex(record, "event")
			eventKind, _ := jsStr(jsIndex(event, "type"))
			switch eventKind {
			case "content.part":
				if part, _ := jsStr(jsPath(event, "part", "type")); part == "text" {
					text, _ := jsStr(jsPath(event, "part", "text"))
					messages = kimiPushText(messages, RoleAssistant, text, ts, true)
				}
			case "tool.call":
				var id *string
				if text, ok := jsStr(jsIndex(event, "toolCallId")); ok {
					id = &text
				}
				name, ok := jsStr(jsIndex(event, "name"))
				if !ok {
					name = "?"
				}
				args, _ := jsGet(event, "args")
				messages = append(messages, NewToolCallMessage(ts, ToolCall{
					ID:   id,
					Name: Redact(name),
					Args: kgRedactJSON(args),
				}))
			case "tool.result":
				var callID *string
				if text, ok := jsStr(jsIndex(event, "toolCallId")); ok {
					callID = &text
				}
				result := jsIndex(event, "result")
				isError, _ := jsBool(jsIndex(result, "isError"))
				messages = append(messages, NewToolResultMessage(ts, ToolResult{
					CallID:  callID,
					IsError: isError,
					Text:    boundedRedactedOutput(kgContentText(jsIndex(result, "output"))),
				}))
			}
		}
		// context.append_message repeats the same conversation. Only the
		// wire's original prompts and loop events are projected.
	}
	var title string
	hasTitle := false
	if _, isBool := jsBool(jsIndex(state, "isCustomTitle")); isBool {
		title, hasTitle = jsStr(jsIndex(state, "title"))
	} else if custom, ok := jsStr(jsIndex(state, "customTitle")); ok {
		title, hasTitle = custom, true
	} else {
		title, hasTitle = jsStr(jsIndex(state, "title"))
	}
	for i := range messages {
		messages[i].Text = Redact(messages[i].Text)
	}
	if hasTitle && strings.TrimSpace(title) != "" {
		title = redactedTruncate(title, 80)
	} else {
		title = titleFromMessages(messages)
	}
	if windowed {
		evidence, err = kimiWireEvidenceOf(wire, &validity)
		if err != nil {
			return nil, err
		}
	}
	if err := validity.err(); err != nil {
		return nil, err
	}
	compactedPrefix := evidence.compactedPrefix
	touched := evidence.applied()
	subWires, err := nestedJSONL(kgJoin(path, "agents"))
	if err != nil {
		return nil, err
	}
	for _, subWire := range subWires {
		if subWire == wire {
			continue
		}
		// Every wire owns a separate call-id namespace.
		sub, err := kimiWireEvidenceOf(subWire, nil)
		if err != nil {
			return nil, err
		}
		touched = append(touched, sub.applied()...)
	}
	if windowed {
		title = "[windowed] " + title
	}
	return &Session{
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
		CompactedPrefix:        compactedPrefix,
	}, nil
}

type kimiCall struct {
	id   string
	path string
}

type kimiWireEvidence struct {
	calls           []kimiCall
	completed       map[string]bool
	sawPrompt       bool
	compactedPrefix bool
}

func (e *kimiWireEvidence) observe(record any) {
	kind, _ := jsStr(jsIndex(record, "type"))
	switch kind {
	case "context.apply_compaction", "context.compaction", "context.compacted", "compaction":
		e.compactedPrefix = e.compactedPrefix || !e.sawPrompt
		return
	case "turn.prompt", "turn.steer":
		if origin, ok := jsStr(jsPath(record, "origin", "kind")); ok && origin == "user" {
			e.sawPrompt = e.sawPrompt || strings.TrimSpace(kgContentText(jsIndex(record, "input"))) != ""
			return
		}
		return
	case "context.append_loop_event":
	default:
		return
	}
	event := jsIndex(record, "event")
	id, ok := jsStr(jsIndex(event, "toolCallId"))
	if !ok {
		return
	}
	eventKind, _ := jsStr(jsIndex(event, "type"))
	switch eventKind {
	case "tool.call":
		if name, _ := jsStr(jsIndex(event, "name")); name != "Edit" && name != "Write" {
			return
		}
		args := jsIndex(event, "args")
		value, found := jsGet(args, "path")
		if !found {
			value, found = jsGet(args, "file_path")
		}
		if path, ok := jsStr(value); found && ok {
			e.calls = append(e.calls, kimiCall{id: id, path: path})
		}
	case "tool.result":
		if failed, ok := jsBool(jsPath(event, "result", "isError")); ok && failed {
			return
		}
		if e.completed == nil {
			e.completed = map[string]bool{}
		}
		e.completed[id] = true
	}
}

func (e *kimiWireEvidence) applied() []string {
	var paths []string
	for _, call := range e.calls {
		if e.completed[call.id] {
			paths = append(paths, call.path)
		}
	}
	return paths
}

func kimiWireEvidenceOf(path string, validity *jsonlValidity) (kimiWireEvidence, error) {
	var evidence kimiWireEvidence
	err := ForEachLine(path, func(line string) {
		record, ok := validity.parse(line)
		if ok {
			evidence.observe(record)
		}
	})
	return evidence, err
}

func kimiValidComponent(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\\x00")
}

// kimiAbsolute is the canonical path when the path exists, else the path made
// absolute.
func kimiAbsolute(path string) string {
	if canonical, err := kgCanonicalize(path); err == nil {
		return canonical
	}
	if filepath.IsAbs(path) {
		return path
	}
	cwd, _ := os.Getwd()
	return kgJoin(cwd, path)
}

// kimiReadJSONOptional is the JSON object at path, null when the file does
// not exist, and an error for anything else that is not a JSON object.
func kimiReadJSONOptional(path string) (any, error) {
	if _, err := os.Stat(path); err != nil && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	text, err := ReadToStringCapped(path)
	if err != nil {
		return nil, err
	}
	value, ok := jsParse(text)
	if !ok {
		return nil, fmt.Errorf("parse %s: invalid JSON", path)
	}
	if _, ok := jsObject(value); !ok {
		return nil, fmt.Errorf("invalid Kimi state %s", path)
	}
	return value, nil
}

func kimiIsDirNoFollow(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func kimiIsFileNoFollow(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func kimiSessionFiles(path string, hadError *bool) []string {
	var files []string
	kgTrackFile(kgJoin(path, "state.json"), &files, hadError)
	wire := kgJoin(path, "wire.jsonl")
	if info, err := os.Lstat(wire); !(err == nil && core.ModeIsLink(info.Mode())) {
		kgTrackFile(wire, &files, hadError)
	}
	wires, err := nestedJSONL(kgJoin(path, "agents"))
	if err != nil {
		*hadError = true
	} else {
		files = append(files, wires...)
	}
	return files
}

// kimiChangeToken includes every file's nanosecond mtime and size, rather
// than only the newest mtime: restoring a transcript must not hide a later
// metadata-only edit. Keep opaque tokens separate from wall-clock time;
// `ModifiedAt` supplies the real backing-file date for cutoff filtering and
// store reports.
func kimiChangeToken(files []string, sessionPath, indexedCwd string) int64 {
	hash := uint64(0xcbf29ce484222325)
	for _, b := range []byte(sessionPath) {
		hash = kgFNVStep(hash, b)
	}
	hash = kgFNVStep(hash, 0)
	for _, b := range []byte(indexedCwd) {
		hash = kgFNVStep(hash, b)
	}
	for _, path := range files {
		for _, b := range []byte(path) {
			hash = kgFNVStep(hash, b)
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

// kimiPushText is `push_text`. Assistant chunks append to the previous text
// message; redaction happens after all chunks are concatenated, so split
// credentials stay whole.
func kimiPushText(messages []Message, role Role, text string, ts *time.Time, appendText bool) []Message {
	if text == "" {
		return messages
	}
	if appendText && len(messages) > 0 {
		last := &messages[len(messages)-1]
		if last.Role == role && last.Tool == nil {
			last.Text += text
			return messages
		}
	}
	return append(messages, Message{Role: role, Text: text, Ts: ts})
}
