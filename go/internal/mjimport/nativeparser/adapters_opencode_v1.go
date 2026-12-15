// Port of brokk-sessionwiki 0.34.30 src/adapters/opencode/v1.rs.
//
// Existing v1 SQLite and legacy JSON decoding.

package nativeparser

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func ocParseV1SQL(tool string, conn *ocDB, sid, key string) (*Session, error) {
	row, err := conn.queryRow(
		`SELECT directory, title, time_created, time_updated
         FROM session WHERE id = ?1`, sid)
	if err != nil {
		return nil, err
	}
	rawCwd, err := row.optText(0)
	if err != nil {
		return nil, err
	}
	title, err := row.optText(1)
	if err != nil {
		return nil, err
	}
	rawTitle := ""
	if title != nil {
		rawTitle = *title
	}
	created, err := row.optInt(2)
	if err != nil {
		return nil, err
	}
	updated, err := row.optInt(3)
	if err != nil {
		return nil, err
	}
	// parent_id is fetched separately and tolerantly: an older or partial
	// schema without the column degrades to "not a subagent" rather than
	// failing the whole session.
	var parent *string
	if parentRow, err := conn.queryRow("SELECT parent_id FROM session WHERE id = ?1", sid); err == nil {
		if value, err := parentRow.optText(0); err == nil {
			parent = value
		}
	}

	// role per message, in transcript order.
	// LIMIT caps memory if a malicious db packs millions of rows into one
	// session; a real session is orders of magnitude below this.
	type messageMeta struct {
		id      string
		created *int64
		data    any
	}
	var scan recordScan
	var messagesMeta []messageMeta
	mrows, err := conn.queryRows(
		`SELECT id, time_created, data FROM message
         WHERE session_id = ?1 ORDER BY time_created, id LIMIT ?2`, sid, sessionRowLimit+1)
	if err != nil {
		return nil, err
	}
	for n := 0; ; n++ {
		r, ok := mrows.next()
		if !ok {
			break
		}
		if n == sessionRowLimit {
			mrows.err = errPartialRows
			break
		}
		// A row that cannot be read is dropped, as `filter_map(|x| x.ok())`.
		id, err := r.text(0)
		if err != nil {
			scan.incomplete = true
			continue
		}
		created, err := r.optInt(1)
		if err != nil {
			scan.incomplete = true
			continue
		}
		data, err := r.text(2)
		if err != nil {
			scan.incomplete = true
			continue
		}
		parsed, _ := scan.readRecord(data)
		messagesMeta = append(messagesMeta, messageMeta{id: id, created: created, data: parsed})
	}
	mrows.close()
	if mrows.err != nil {
		return nil, mrows.err
	}

	// content parts, grouped per message in order.
	prows, err := conn.queryRows(
		`SELECT message_id, data FROM part
         WHERE session_id = ?1 ORDER BY time_created, id LIMIT ?2`, sid, sessionRowLimit+1)
	if err != nil {
		return nil, err
	}
	parts := map[string][]any{}
	for n := 0; ; n++ {
		r, ok := prows.next()
		if !ok {
			break
		}
		if n == sessionRowLimit {
			prows.err = errPartialRows
			break
		}
		mid, err := r.text(0)
		if err != nil {
			scan.incomplete = true
			continue
		}
		data, err := r.text(1)
		if err != nil {
			scan.incomplete = true
			continue
		}
		if value, ok := scan.readRecord(data); ok {
			parts[mid] = append(parts[mid], value)
		}
	}
	prows.close()
	if prows.err != nil {
		return nil, prows.err
	}

	var messages []Message
	var touched []string
	for _, meta := range messagesMeta {
		var role Role
		switch jsStrOr(jsIndex(meta.data, "role")) {
		case "user":
			role = RoleUser
		case "assistant":
			role = RoleAssistant
		default:
			continue
		}
		var ts *time.Time
		if meta.created != nil {
			if parsed, ok := ocFromMillis(*meta.created); ok {
				ts = &parsed
			}
		}
		ps, ok := parts[meta.id]
		if !ok {
			continue
		}
		for _, p := range ps {
			ocEmitPart(p, role, ts, &messages, &touched)
		}
	}

	var title2 string
	if strings.TrimSpace(rawTitle) == "" || strings.HasPrefix(rawTitle, "New session") {
		title2 = titleFromMessages(messages)
	} else {
		title2 = redactedTruncate(rawTitle, 80)
	}

	project := ""
	if rawCwd != nil {
		project = *rawCwd
	}
	return &Session{
		Incomplete:             scan.incomplete,
		ID:                     ShortID(key),
		Tool:                   tool,
		Path:                   ocDisplayPath(key),
		Project:                project,
		Started:                ocOptTime(created),
		Ended:                  ocOptTime(updated),
		Title:                  title2,
		Subagent:               parent != nil && *parent != "",
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(slices.Clone(touched)),
		CompactedPrefix:        false,
	}, nil
}

// ocOptTime is `ms.and_then(DateTime::from_timestamp_millis)`.
func ocOptTime(millis *int64) *time.Time {
	if millis == nil {
		return nil
	}
	if parsed, ok := ocFromMillis(*millis); ok {
		return &parsed
	}
	return nil
}

// ocEmitPart is the shared body of the v1 SQL and JSON part loops.
func ocEmitPart(p any, role Role, ts *time.Time, messages *[]Message, touched *[]string) {
	kind, _ := jsStr(jsIndex(p, "type"))
	switch kind {
	case "text":
		if text, ok := jsStr(jsIndex(p, "text")); ok {
			ocPush(messages, role, text, ts)
		}
	case "tool":
		ocEmitToolPart(p, ts, messages, touched)
	case "patch":
		if files, ok := jsArray(jsIndex(p, "files")); ok {
			for _, file := range files {
				if path, ok := jsStr(file); ok {
					*touched = append(*touched, path)
				}
			}
		}
	// reasoning / step-* / file / snapshot - skip.
	default:
	}
}

func ocParseJSON(tool string, path string) (*Session, error) {
	raw, err := ReadToStringCapped(path)
	if err != nil {
		return nil, err
	}
	s, ok := jsParse(raw)
	if !ok {
		return nil, fmt.Errorf("parse %s: %w", path, core.SerdeJSONValueError([]byte(raw)))
	}

	sessionID, ok := jsNonblank(jsIndex(s, "id"))
	if !ok {
		sessionID = ocStem(path)
	}
	var rawCwd *string
	if directory, ok := jsStr(jsIndex(s, "directory")); ok {
		rawCwd = &directory
	}
	started := ocEpochMS(ocPointer(s, "time", "created"))
	ended := ocEpochMS(ocPointer(s, "time", "updated"))
	_, subagent := jsGet(s, "parentID")
	var sessionTitle *string
	if title, ok := jsStr(jsIndex(s, "title")); ok && title != "" && !strings.HasPrefix(title, "New session") {
		truncated := redactedTruncate(title, 80)
		sessionTitle = &truncated
	}

	var scan recordScan
	var storeDir string
	haveStore := false
	if parent, ok := rustParentPath(path); ok {
		if grand, ok := rustParentPath(parent); ok {
			if store, ok := rustParentPath(grand); ok {
				storeDir, haveStore = store, true
			}
		}
	}

	var messages []Message
	var touched []string
	if haveStore {
		for _, msgPath := range scan.ocSortedJSON(filepath.Join(storeDir, "message", sessionID)) {
			mraw, err := ReadToStringCapped(msgPath)
			if err != nil {
				scan.incomplete = true
				continue
			}
			m, ok := scan.readRecord(mraw)
			if !ok {
				continue
			}
			var role Role
			switch jsStrOr(jsIndex(m, "role")) {
			case "user":
				role = RoleUser
			case "assistant":
				role = RoleAssistant
			default:
				continue
			}
			mid, ok := jsStr(jsIndex(m, "id"))
			if !ok {
				mid = ocStem(msgPath)
			}
			ts := ocEpochMS(ocPointer(m, "time", "created"))

			for _, partPath := range scan.ocSortedJSON(filepath.Join(storeDir, "part", mid)) {
				praw, err := ReadToStringCapped(partPath)
				if err != nil {
					scan.incomplete = true
					continue
				}
				p, ok := scan.readRecord(praw)
				if !ok {
					continue
				}
				ocEmitPart(p, role, ts, &messages, &touched)
			}
		}
	}

	var title string
	if sessionTitle != nil {
		title = *sessionTitle
	} else {
		title = titleFromMessages(messages)
	}
	project := ""
	if rawCwd != nil {
		project = *rawCwd
	}
	return &Session{
		ObservedID:             &sessionID,
		Incomplete:             scan.incomplete,
		ID:                     ShortID(path),
		Tool:                   tool,
		Path:                   path,
		Project:                project,
		Started:                started,
		Ended:                  ended,
		Title:                  title,
		Subagent:               subagent,
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(slices.Clone(touched)),
		CompactedPrefix:        false,
	}, nil
}

// ocPointer is `value.pointer("/a/b")` over object members; nil when any step
// is missing.
func ocPointer(value any, keys ...string) any { return jsPath(value, keys...) }

// ocEditedPath: both layouts name an edited file in `state.input.filePath` for
// the `edit`/`write`/`multiedit` tools. Reads are not authorship.
func ocEditedPath(tool string, input any) (string, bool) {
	if tool != "edit" && tool != "write" && tool != "multiedit" {
		return "", false
	}
	path, ok := jsStr(jsIndex(input, "filePath"))
	if !ok || path == "" {
		return "", false
	}
	return path, true
}

func ocEmitToolPart(part any, ts *time.Time, messages *[]Message, touched *[]string) {
	name := "?"
	if tool, ok := jsStr(jsIndex(part, "tool")); ok {
		name = tool
	}
	input, hasInput := jsGet(ocPointer(part, "state"), "input")
	state, hasState := jsGet(part, "state")
	status, hasStatus := jsStr(jsIndex(state, "status"))
	_, hasErrorField := jsGet(state, "error")
	hasErrorField = hasState && hasErrorField
	isError := (hasStatus && status == "error") || hasErrorField
	// An edit that ended in error - rejected at permission, or no match -
	// changed nothing.
	if path, ok := ocEditedPath(name, input); ok && !isError {
		*touched = append(*touched, path)
	}

	var args any = jsonvalue.Object{}
	if hasInput {
		args = input
	}
	args = ocRedactJSONStrings(args)
	callID := ocNonEmptyString(jsIndex(part, "callID"))
	*messages = append(*messages, NewToolCallMessage(ts, ToolCall{ID: callID, Name: name, Args: args}))

	output, hasOutput := jsStr(jsIndex(state, "output"))
	errorText, hasErrorText := jsStr(jsIndex(state, "error"))
	isTerminal := hasStatus && (status == "completed" || status == "error")

	if isTerminal || hasOutput || hasErrorText || hasErrorField {
		text := ""
		switch {
		case hasOutput:
			text = output
		case hasErrorText:
			text = errorText
		}
		*messages = append(*messages, NewToolResultMessage(ts, ToolResult{
			CallID:  ocNonEmptyString(jsIndex(part, "callID")),
			Text:    boundedRedactedOutput(text),
			IsError: isError,
		}))
	}
}

// ocNonEmptyString is `value.as_str().filter(|id| !id.is_empty()).map(str::to_owned)`.
func ocNonEmptyString(value any) *string {
	if text, ok := jsStr(value); ok && text != "" {
		return &text
	}
	return nil
}

func (scan *recordScan) ocSortedJSON(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		scan.incomplete = true
		return nil
	}
	var paths []string
	for _, entry := range entries {
		if extension, ok := fileExtensionOf(entry.Name()); ok && extension == "json" {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	slices.SortFunc(paths, rustComparePaths)
	return paths
}

// ocStem is `path.file_stem()` lossily as text, empty when there is none.
func ocStem(path string) string {
	name, ok := fileNameOf(path)
	if !ok {
		return ""
	}
	stem, _, _ := splitFileName(name)
	return lossyString([]byte(stem))
}

// ocEpochMS: timestamps are epoch milliseconds (numbers), not RFC3339
// strings.
func ocEpochMS(value any) *time.Time {
	millis, ok := jsI64(value)
	if !ok {
		return nil
	}
	return ocOptTime(&millis)
}
