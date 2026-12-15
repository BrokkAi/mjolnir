// Port of brokk-sessionwiki 0.34.30 src/adapters/dsh/native.rs.
//
// Native DeepSeek Harness CLI logs. A session owns a directory; retained
// immutable generations inside it are snapshots, never separate sessions.

package nativeparser

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const dshCurrentVersion uint64 = 2

type dshGeneration struct {
	path    string
	version uint64
}

// dshSources enumerates <home>/sessions/<project>/<encoded-id>/
// session[.vN].jsonl[.zstd]. Listing never reads transcript bodies. Any
// partial walk disables deletion reconciliation, including a directory
// replaced by a symlink.
func dshSources(root string) *Store {
	store := &Store{}
	info, err := os.Lstat(root)
	switch {
	case err != nil && errors.Is(err, fs.ErrNotExist):
		return store
	case err == nil && info.IsDir():
	default:
		store.HadError = true
		return store
	}
	for _, project := range dshDirectories(root, &store.HadError) {
		for _, dir := range dshDirectories(project, &store.HadError) {
			selected, err := dshSelectGeneration(dir)
			if err != nil {
				store.HadError = true
				continue
			}
			if selected == nil {
				continue
			}
			meta, err := dshRegularFile(selected.path)
			if err != nil {
				store.HadError = true
				continue
			}
			token, err := dshChangeToken(selected.path, meta)
			if err != nil {
				store.HadError = true
				continue
			}
			store.Keys = append(store.Keys, StoreKey{Key: dir, Token: token})
			store.Files = append(store.Files, selected.path)
		}
	}
	slices.SortFunc(store.Keys, func(a, b StoreKey) int { return strings.Compare(a.Key, b.Key) })
	slices.SortFunc(store.Files, cdaComparePaths)
	return store
}

func dshDirectories(path string, hadError *bool) []string {
	entries, err := os.ReadDir(path)
	if err != nil {
		*hadError = true
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		switch {
		case core.ModeIsLink(entry.Type()):
			*hadError = true
		case entry.IsDir():
			dirs = append(dirs, cdaJoin(path, entry.Name()))
		}
	}
	return dirs
}

// dshGenerationVersion recognizes only committed canonical names, matching
// dsh-session-format's filename.ts. .zst is also accepted for logs archived
// with the usual suffix.
func dshGenerationVersion(name string) (uint64, bool) {
	if trimmed, ok := strings.CutSuffix(name, ".zstd"); ok {
		name = trimmed
	} else if trimmed, ok := strings.CutSuffix(name, ".zst"); ok {
		name = trimmed
	}
	if name == "session.jsonl" {
		return 0, true
	}
	rest, ok := strings.CutPrefix(name, "session.v")
	if !ok {
		return 0, false
	}
	digits, ok := strings.CutSuffix(rest, ".jsonl")
	if !ok {
		return 0, false
	}
	if strings.HasPrefix(digits, "0") {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	version, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	if version > 0 && version <= 9_007_199_254_740_991 {
		return version, true
	}
	return 0, false
}

// dshSelectGeneration is the newest generation of a session directory, nil
// when it has none.
func dshSelectGeneration(dir string) (*dshGeneration, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("native session is not a directory")
	}
	var selected *dshGeneration
	ambiguous := false
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		version, ok := dshGenerationVersion(entry.Name())
		if !ok || !utf8.ValidString(entry.Name()) {
			continue
		}
		switch {
		case selected != nil && selected.version > version:
		case selected != nil && selected.version == version:
			ambiguous = true
		default:
			selected = &dshGeneration{path: cdaJoin(dir, entry.Name()), version: version}
			ambiguous = false
		}
	}
	if ambiguous {
		return nil, errors.New("native session has multiple encodings of its newest generation")
	}
	if selected != nil {
		if _, err := dshRegularFile(selected.path); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

func dshRegularFile(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("native generation is not a regular file")
	}
	return info, nil
}

// dshChangeToken is a metadata fingerprint that notices migrations even when
// generation files have identical sizes and mtimes. The high bit keeps this
// opaque token positive and outside chrono's timestamp range (scan must not
// invent an activity date).
func dshChangeToken(path string, info fs.FileInfo) (int64, error) {
	modified := info.ModTime()
	if modified.Before(time.Unix(0, 0)) {
		return 0, errors.New("second time provided was later than self")
	}
	hash := uint64(0xcbf29ce484222325)
	mix := func(data []byte) {
		for _, b := range data {
			hash = (hash ^ uint64(b)) * 0x100000001b3
		}
	}
	mix([]byte(lossyString([]byte(path))))
	var number [8]byte
	binary.LittleEndian.PutUint64(number[:], uint64(info.Size()))
	mix(number[:])
	binary.LittleEndian.PutUint64(number[:], uint64(modified.Unix()))
	mix(number[:])
	var nanos [4]byte
	binary.LittleEndian.PutUint32(nanos[:], uint32(modified.Nanosecond()))
	mix(nanos[:])
	return int64((hash & (1<<62 - 1)) | 1<<62), nil
}

// dshCheckedDirectory is the session directory of a key, after checking that
// neither it nor its two parents is a symlink.
func dshCheckedDirectory(key string) (string, error) {
	// Do not follow a project/session symlink, including when a formerly
	// discovered directory was replaced between enumeration and parsing.
	path := key
	for i := 0; i < 3; i++ {
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errors.New("native session path is not a directory")
		}
		parent, ok := cdaParent(path)
		if !ok {
			break
		}
		path = parent
	}
	return key, nil
}

// dshModifiedAt is the actual backing-file activity time, independent of the
// opaque change token.
func dshModifiedAt(key string) (time.Time, bool) {
	dir, err := dshCheckedDirectory(key)
	if err != nil {
		return time.Time{}, false
	}
	selected, err := dshSelectGeneration(dir)
	if err != nil || selected == nil {
		return time.Time{}, false
	}
	info, err := dshRegularFile(selected.path)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime().UTC(), true
}

func dshNativeIDDefinitive(key string) (string, bool, bool) {
	encoded, ok := cdaFileName(key)
	if !ok || !utf8.ValidString(encoded) {
		return "", false, true
	}
	id, ok, definitive := dshReadNativeID(key)
	if ok {
		return id, true, definitive
	}
	id, ok = dshDecodeSegment(encoded)
	return id, ok, definitive
}

func dshReadNativeID(key string) (string, bool, bool) {
	dir, err := dshCheckedDirectory(key)
	if err != nil {
		return "", false, false
	}
	generation, err := dshSelectGeneration(dir)
	if err != nil || generation == nil || generation.version > dshCurrentVersion {
		return "", false, false
	}
	source, err := LineReader(generation.path)
	if err != nil {
		return "", false, false
	}
	defer source.Close() //nolint:errcheck // read-only handle
	reader := bufio.NewReader(io.LimitReader(source, 256*1024))
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return "", false, false
		}
		if len(line) == 0 {
			return "", false, false
		}
		// read_line fails on text that is not UTF-8.
		if !utf8.Valid(line) {
			return "", false, false
		}
		if strings.TrimSpace(string(line)) != "" {
			header, ok := jsParse(string(line))
			if !ok {
				return "", false, false
			}
			id, err := dshValidateHeader(header, generation.version, dir)
			if err != nil {
				return "", false, false
			}
			return id, true, true
		}
		if err == io.EOF {
			return "", false, false
		}
	}
}

func dshDecodeSegment(encoded string) (string, bool) {
	var units []uint16
	data := []byte(encoded)
	for i := 0; i < len(data); i++ {
		if data[i] == '~' {
			var unit uint16
			for j := 0; j < 4; j++ {
				i++
				if i >= len(data) {
					return "", false
				}
				digit, ok := dshHexDigit(data[i])
				if !ok {
					return "", false
				}
				unit = unit*16 + digit
			}
			units = append(units, unit)
		} else {
			units = append(units, uint16(data[i]))
		}
	}
	// String::from_utf16 refuses a lone surrogate.
	var decoded strings.Builder
	for i := 0; i < len(units); i++ {
		unit := rune(units[i])
		switch {
		case utf16.IsSurrogate(unit):
			if unit >= 0xDC00 || i+1 >= len(units) {
				return "", false
			}
			next := rune(units[i+1])
			if next < 0xDC00 || next > 0xDFFF {
				return "", false
			}
			decoded.WriteRune(utf16.DecodeRune(unit, next))
			i++
		default:
			decoded.WriteRune(unit)
		}
	}
	text := decoded.String()
	if text != "" && dshEncodeSegment(text) == encoded {
		return text, true
	}
	return "", false
}

func dshHexDigit(b byte) (uint16, bool) {
	switch {
	case b >= '0' && b <= '9':
		return uint16(b - '0'), true
	case b >= 'a' && b <= 'f':
		return uint16(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return uint16(b-'A') + 10, true
	}
	return 0, false
}

func dshValidateHeader(header any, version uint64, dir string) (string, error) {
	valid := jsIndex(header, "type") == "session"
	if v, ok := jsU64(jsIndex(header, "version")); !ok || v != version {
		valid = false
	}
	id, idOK := jsStr(jsIndex(header, "id"))
	valid = valid && idOK && id != ""
	valid = valid && dshTimestamp(jsIndex(header, "createdAt")) != nil
	if _, ok := jsU64(jsIndex(header, "delegationDepth")); !ok {
		valid = false
	}
	if origin, ok := jsGet(header, "origin"); ok && origin != "subagent" {
		valid = false
	}
	for _, field := range []string{"parentSession", "agentPreset"} {
		if value, ok := jsGet(header, field); ok {
			if _, isString := value.(string); !isString {
				valid = false
			}
		}
	}
	if version >= 2 {
		if _, ok := jsIndex(header, "isSeeded").(bool); !ok {
			valid = false
		}
	}
	if !valid {
		return "", errors.New("invalid native session header")
	}
	if name, ok := cdaFileName(dir); !ok || name != dshEncodeSegment(id) {
		return "", errors.New("native session header id does not match its directory")
	}
	return id, nil
}

func dshParseNative(key string) (*Session, error) {
	dir, err := dshCheckedDirectory(key)
	if err != nil {
		return nil, err
	}
	selected, err := dshSelectGeneration(dir)
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, errors.New("native session has no committed generation")
	}
	if selected.version > dshCurrentVersion {
		return nil, errors.New("unsupported native session generation")
	}
	info, err := dshRegularFile(selected.path)
	if err != nil {
		return nil, err
	}
	before, err := dshChangeToken(selected.path, info)
	if err != nil {
		return nil, err
	}
	lines, windowed, err := SessionLines(selected.path)
	if err != nil {
		return nil, err
	}
	var rows []string
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			rows = append(rows, line)
		}
	}
	if len(rows) == 0 {
		return nil, errors.New("native session has no header")
	}
	header, ok := jsParse(rows[0])
	if !ok {
		return nil, errors.New("invalid native session header")
	}
	rows = rows[1:]
	if _, err := dshValidateHeader(header, selected.version, dir); err != nil {
		return nil, err
	}
	var project string
	if cwd, present := jsGet(header, "cwd"); present {
		text, isString := cwd.(string)
		if !isString {
			return nil, errors.New("invalid native session cwd")
		}
		project = Redact(text)
	}
	started := dshTimestamp(jsIndex(header, "createdAt"))
	ended := started
	depth, _ := jsU64(jsIndex(header, "delegationDepth"))
	subagent := jsIndex(header, "origin") == "subagent" || depth > 0
	var messages []Message
	var title, humanTitle *string
	seenSequences := map[uint64]string{}
	calls := map[string]bool{}
	results := map[string]bool{}
	failed := map[string]bool{}
	var edits []dshEdit

	for _, line := range rows {
		// Refuse a damaged selected generation instead of replacing the old
		// index with an empty or stale historical transcript.
		row, ok := jsParse(line)
		if !ok {
			return nil, errors.New("invalid native session event")
		}
		kind, ok := jsStr(jsIndex(row, "type"))
		if !ok {
			return nil, errors.New("native session event has no type")
		}
		if seq, ok := jsU64(jsIndex(row, "seq")); ok {
			if previous, seen := seenSequences[seq]; seen {
				if previous != line {
					return nil, errors.New("conflicting native event sequence")
				}
				continue
			}
			seenSequences[seq] = line
		}
		ts := dshTimestamp(jsIndex(row, "time"))
		if ts != nil && (ended == nil || ts.After(*ended)) {
			ended = ts
		}
		data := jsIndex(row, "data")
		switch kind {
		case "user/message":
			if humanTitle == nil && jsPath(data, "source", "kind") == "user" {
				text := dshTextContent(jsIndex(data, "content"))
				if strings.TrimSpace(text) != "" {
					truncated := redactedTruncate(text, 80)
					humanTitle = &truncated
				}
			}
			messages = dshPushText(messages, RoleUser, jsIndex(data, "content"), ts)
		case "assistant/message":
			// Stream deltas and embedded tool-call blocks duplicate the
			// assembled message and authoritative tool/call events.
			messages = dshPushText(messages, RoleAssistant, jsPath(data, "message", "content"), ts)
		case "tool/call", "tool/code-dispatch-start":
			idField := "subCallId"
			if kind == "tool/call" {
				idField = "callId"
			}
			messages, edits = dshAddCall(data, idField, ts, calls, messages, edits)
		case "tool/code-dispatch":
			// Older logs may only contain the settlement (no start event).
			messages, edits = dshAddCall(data, "subCallId", ts, calls, messages, edits)
			var id *string
			if text, ok := jsStr(jsIndex(data, "subCallId")); ok {
				id = &text
			}
			isError, _ := jsBool(jsIndex(data, "isError"))
			messages = dshAddResult(id, jsIndex(data, "content"), isError, ts, results, failed, messages)
		case "tool/result":
			if blocks, ok := jsArray(jsPath(data, "message", "content")); ok {
				for _, block := range blocks {
					if jsIndex(block, "type") != "tool-result" {
						continue
					}
					var id *string
					if text, ok := jsStr(jsIndex(block, "toolCallId")); ok {
						id = &text
					} else if text, ok := jsStr(jsPath(data, "message", "source", "callId")); ok {
						id = &text
					}
					isError, _ := jsBool(jsIndex(block, "isError"))
					if errValue, ok := jsGet(data, "error"); ok && errValue != nil {
						isError = true
					}
					messages = dshAddResult(id, jsIndex(block, "content"), isError, ts, results, failed, messages)
				}
			}
		case "session/title":
			if text, ok := jsStr(jsIndex(data, "title")); ok && strings.TrimSpace(text) != "" {
				truncated := redactedTruncate(text, 80)
				title = &truncated
			}
			// Packed v0/v1 assistant chunks and v2 streams are intentionally
			// omitted: the assembled assistant/message is the conversation.
		}
	}

	var editedPaths []string
	if windowed {
		// The bounded conversation window omits most tool calls and results.
		// Recover provenance one row at a time, retaining only edit evidence.
		editedPaths, err = dshCompleteEdits(selected.path)
		if err != nil {
			return nil, err
		}
	} else {
		for _, edit := range edits {
			if !failed[edit.id] {
				editedPaths = append(editedPaths, edit.path)
			}
		}
	}
	after, err := dshSelectGeneration(dir)
	if err != nil {
		return nil, err
	}
	if after == nil {
		return nil, errors.New("native generation disappeared while reading")
	}
	afterInfo, err := dshRegularFile(after.path)
	if err != nil {
		return nil, err
	}
	afterToken, err := dshChangeToken(after.path, afterInfo)
	if err != nil {
		return nil, err
	}
	if !cdaSamePath(after.path, selected.path) || afterToken != before {
		return nil, errors.New("native session changed while reading; retry on the next sync")
	}
	var finalTitle string
	switch {
	case title != nil:
		finalTitle = *title
	case humanTitle != nil:
		finalTitle = *humanTitle
	default:
		finalTitle = titleFromMessages(messages)
	}
	if windowed {
		finalTitle = "[large] " + finalTitle
	}
	var rawCwd *string
	if cwd, ok := jsStr(jsIndex(header, "cwd")); ok {
		rawCwd = &cwd
	}
	return &Session{
		Incomplete:             windowed,
		ID:                     ShortID(key),
		Tool:                   "dsh",
		Path:                   dir,
		Project:                project,
		Started:                started,
		Ended:                  ended,
		Title:                  finalTitle,
		Subagent:               subagent,
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(editedPaths),
	}, nil
}

// dshEdit is an edit evidence row: the call that made it and the path.
type dshEdit struct {
	id   string
	path string
}

func dshCompleteEdits(path string) ([]string, error) {
	var edits []dshEdit
	calls := map[string]bool{}
	failed := map[string]bool{}
	var failure error
	err := ForEachLine(path, func(raw string) {
		if failure != nil || strings.TrimSpace(raw) == "" {
			return
		}
		row, ok := jsParse(raw)
		if !ok {
			failure = errors.New("invalid native session provenance event")
			return
		}
		data := jsIndex(row, "data")
		kind, hasKind := jsStr(jsIndex(row, "type"))
		switch {
		case !hasKind:
			failure = errors.New("native session provenance event has no type")
		case kind == "tool/call" || kind == "tool/code-dispatch-start" || kind == "tool/code-dispatch":
			idField := "subCallId"
			if kind == "tool/call" {
				idField = "callId"
			}
			id, idOK := jsStr(jsIndex(data, idField))
			name, nameOK := jsStr(jsIndex(data, "name"))
			if !idOK || !nameOK {
				return
			}
			if (name == "write" || name == "edit" || name == "str_replace_editor") && !calls[id] {
				args := dshArguments(data)
				if edit, ok := dshEditEvent(name, args); ok {
					calls[id] = true
					edits = append(edits, dshEdit{id: id, path: edit})
				}
			}
			if kind == "tool/code-dispatch" && jsIndex(data, "isError") == true && calls[id] {
				failed[id] = true
			}
		case kind == "tool/result":
			blocks, _ := jsArray(jsPath(data, "message", "content"))
			for _, block := range blocks {
				if jsIndex(block, "type") != "tool-result" {
					continue
				}
				errValue, hasError := jsGet(data, "error")
				if jsIndex(block, "isError") == true || (hasError && errValue != nil) {
					id, ok := jsStr(jsIndex(block, "toolCallId"))
					if !ok {
						id, ok = jsStr(jsPath(data, "message", "source", "callId"))
					}
					if ok && calls[id] {
						failed[id] = true
					}
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if failure != nil {
		return nil, failure
	}
	var paths []string
	for _, edit := range edits {
		if !failed[edit.id] {
			paths = append(paths, edit.path)
		}
	}
	return paths, nil
}

// dshTimestamp is a non-negative millisecond count as a time.
func dshTimestamp(v any) *time.Time {
	ms, ok := jsI64(v)
	// chrono's NaiveDate::MAX bounds the representable milliseconds.
	if !ok || ms < 0 || ms > 8_210_266_876_799_999 {
		return nil
	}
	ts := time.UnixMilli(ms).UTC()
	return &ts
}

func dshTextContent(content any) string {
	switch content := content.(type) {
	case string:
		return content
	case []any:
		var texts []string
		for _, block := range content {
			kind, _ := jsStr(jsIndex(block, "type"))
			if kind != "text" && kind != "reasoning" {
				continue
			}
			if text, ok := jsStr(jsIndex(block, "text")); ok {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

func dshPushText(messages []Message, role Role, content any, ts *time.Time) []Message {
	text := dshTextContent(content)
	if strings.TrimSpace(text) == "" {
		return messages
	}
	return append(messages, Message{Role: role, Text: Redact(text), Ts: ts})
}

func dshAddCall(data any, idField string, ts *time.Time, calls map[string]bool, messages []Message, edits []dshEdit) ([]Message, []dshEdit) {
	id, idOK := jsStr(jsIndex(data, idField))
	name, nameOK := jsStr(jsIndex(data, "name"))
	if !idOK || !nameOK {
		return messages, edits
	}
	if calls[id] {
		return messages, edits
	}
	calls[id] = true
	args := dshArguments(data)
	if edit, ok := dshEditEvent(name, args); ok {
		edits = append(edits, dshEdit{id: id, path: edit})
	}
	callID := id
	messages = append(messages, NewToolCallMessage(ts, ToolCall{
		ID:   &callID,
		Name: Redact(name),
		Args: claudeRedactStrings(args),
	}))
	return messages, edits
}

func dshArguments(data any) any {
	value := jsIndex(data, "arguments")
	if raw, ok := value.(string); ok {
		if parsed, ok := jsParse(raw); ok {
			return parsed
		}
		return raw
	}
	return value
}

func dshAddResult(id *string, content any, isError bool, ts *time.Time, results, failed map[string]bool, messages []Message) []Message {
	if id != nil {
		if isError {
			failed[*id] = true
		}
		if results[*id] {
			return messages
		}
		results[*id] = true
	}
	return append(messages, NewToolResultMessage(ts, ToolResult{
		CallID:  id,
		Text:    boundedRedactedOutput(dshTextContent(content)),
		IsError: isError,
	}))
}

// dshEncodeSegment: native ids use injective UTF-16 code-unit escaping, not
// URL encoding.
func dshEncodeSegment(id string) string {
	if id == "." {
		return "~002E"
	}
	if id == ".." {
		return "~002E~002E"
	}
	var out strings.Builder
	for _, unit := range utf16.Encode([]rune(id)) {
		if unit <= 127 && (isASCIIAlphanumeric(byte(unit)) || unit == '.' || unit == '_' || unit == '-') {
			out.WriteByte(byte(unit))
		} else {
			fmt.Fprintf(&out, "~%04X", unit)
		}
	}
	return out.String()
}

func isASCIIAlphanumeric(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func dshEditEvent(name string, args any) (string, bool) {
	if name != "write" && name != "edit" {
		if name != "str_replace_editor" {
			return "", false
		}
		switch command, _ := jsStr(jsIndex(args, "command")); command {
		case "create", "str_replace", "insert":
		default:
			return "", false
		}
	}
	if path, ok := jsStr(jsIndex(args, "file_path")); ok {
		return path, true
	}
	if path, ok := jsStr(jsIndex(args, "path")); ok {
		return path, true
	}
	return "", false
}
