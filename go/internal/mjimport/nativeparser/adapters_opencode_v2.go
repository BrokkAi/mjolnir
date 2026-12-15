// Port of brokk-sessionwiki 0.34.30 src/adapters/opencode/v2.rs.
//
// v2 SQLite messages embed their content and tool events in each row.

package nativeparser

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func ocHasMessageUpdated(conn *ocDB) (bool, error) {
	// Older schemas and synthetic databases can omit this message column.
	row, err := conn.queryRow(
		`SELECT EXISTS(SELECT 1 FROM pragma_table_info('session_message')
                       WHERE name = 'time_updated')`)
	if err != nil {
		return false, err
	}
	value, ok := row.values[0].(int64)
	if !ok {
		return false, row.invalid(0)
	}
	return value != 0, nil
}

func ocInventorySQL(conn *ocDB) (string, error) {
	has, err := ocHasMessageUpdated(conn)
	if err != nil {
		return "", err
	}
	if has {
		return `SELECT s.id, s.time_updated, s.time_created, m.updated
         FROM session_v2 AS s
         LEFT JOIN (
             SELECT session_id, max(time_updated) AS updated
             FROM session_message GROUP BY session_id
         ) AS m ON m.session_id = s.id`, nil
	}
	return "SELECT id, time_updated, time_created, NULL FROM session_v2", nil
}

func ocLatestMessageUpdate(conn *ocDB, sid string) (*int64, error) {
	has, err := ocHasMessageUpdated(conn)
	if err != nil || !has {
		return nil, err
	}
	row, err := conn.queryRow("SELECT max(time_updated) FROM session_message WHERE session_id = ?1", sid)
	if err != nil {
		return nil, err
	}
	return row.optInt(0)
}

// ocActivityMillis is `updated.max(message_updated).or(created)`.
func ocActivityMillis(created, updated, messageUpdated *int64) *int64 {
	latest := updated
	if messageUpdated != nil && (latest == nil || *messageUpdated > *latest) {
		latest = messageUpdated
	}
	if latest != nil {
		return latest
	}
	return created
}

func ocParseV2(tool string, conn *ocDB, sid, key string) (*Session, error) {
	row, err := conn.queryRow(
		`SELECT directory, title, time_created, time_updated, parent_id
         FROM session_v2 WHERE id = ?1`, sid)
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
	parent, err := row.optText(4)
	if err != nil {
		return nil, err
	}

	messageUpdated, err := ocLatestMessageUpdate(conn, sid)
	if err != nil {
		return nil, err
	}
	rows, err := conn.queryRows(
		`SELECT type, time_created, data FROM session_message
         WHERE session_id = ?1 ORDER BY seq ASC, id ASC LIMIT ?2`, sid, sessionRowLimit+1)
	if err != nil {
		return nil, err
	}
	defer rows.close()

	var messages []Message
	var touched []string
	for n := 0; ; n++ {
		r, ok := rows.next()
		if !ok {
			break
		}
		if n == sessionRowLimit {
			return nil, errPartialRows
		}
		mtype, err := r.text(0)
		if err != nil {
			return nil, err
		}
		tc, err := r.optInt(1)
		if err != nil {
			return nil, err
		}
		dataStr, err := r.text(2)
		if err != nil {
			return nil, err
		}
		ts := ocOptTime(tc)
		data, ok := jsParse(dataStr)
		if !ok {
			return nil, fmt.Errorf("malformed message json in opencode v2 session %s: %w", sid, core.SerdeJSONValueError([]byte(dataStr)))
		}

		switch mtype {
		case "user":
			value, present := jsGet(data, "text")
			if !present {
				value, _ = jsGet(data, "content")
			}
			text, _ := jsStr(value)
			text = strings.TrimSpace(text)
			if text != "" {
				ocPush(&messages, RoleUser, text, ts)
			}
		case "assistant":
			if files, ok := jsArray(jsPath(data, "snapshot", "files")); ok {
				for _, file := range files {
					if path, ok := jsStr(file); ok {
						touched = append(touched, path)
					}
				}
			}
			if content, ok := jsArray(jsIndex(data, "content")); ok {
				for _, item := range content {
					switch jsStrOr(jsIndex(item, "type")) {
					case "text":
						if t, ok := jsStr(jsIndex(item, "text")); ok {
							text := strings.TrimSpace(t)
							if text != "" {
								ocPush(&messages, RoleAssistant, text, ts)
							}
						}
					case "tool":
						ocEmitToolPartV2(item, ts, &messages, &touched)
					}
				}
			}
		case "shell":
			command, ok := jsStr(jsIndex(data, "command"))
			if !ok {
				break
			}
			id := ocStringOrNil(jsIndex(data, "shellID"))
			args := ocRedactJSONStrings(jsonvalue.Object{{Key: "command", Value: command}})
			messages = append(messages, NewToolCallMessage(ts, ToolCall{ID: id, Name: "shell", Args: args}))
			status, hasStatus := jsStr(jsIndex(data, "status"))
			output, hasOutput := jsGet(data, "output")
			if hasOutput || (hasStatus && (status == "exited" || status == "timeout" || status == "killed" || status == "error")) {
				text := ""
				if hasOutput {
					if direct, ok := jsStr(output); ok {
						text = direct
					} else if nested, ok := jsStr(jsIndex(output, "output")); ok {
						text = nested
					}
				}
				exit, hasExit := jsI64(jsIndex(data, "exit"))
				isError := (hasExit && exit != 0) ||
					(hasStatus && (status == "timeout" || status == "killed" || status == "error"))
				messages = append(messages, NewToolResultMessage(ts, ToolResult{
					CallID:  id,
					Text:    boundedRedactedOutput(text),
					IsError: isError,
				}))
			}
		}
	}
	if rows.err != nil {
		return nil, rows.err
	}

	var sessionTitle string
	if strings.TrimSpace(rawTitle) == "" || strings.HasPrefix(rawTitle, "New session") {
		sessionTitle = titleFromMessages(messages)
	} else {
		sessionTitle = redactedTruncate(rawTitle, 80)
	}
	project := ""
	if rawCwd != nil {
		project = *rawCwd
	}
	var cleaned []string
	for _, path := range touched {
		if _, ok := cleanPath(path); ok {
			cleaned = append(cleaned, path)
		}
	}
	return &Session{
		ID:                     ShortID(key),
		Tool:                   tool,
		Path:                   ocDisplayPath(key),
		Project:                project,
		Started:                ocOptTime(created),
		Ended:                  ocOptTime(ocActivityMillis(created, updated, messageUpdated)),
		Title:                  sessionTitle,
		Subagent:               parent != nil && *parent != "",
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(slices.Clone(cleaned)),
		CompactedPrefix:        false,
	}, nil
}

// ocStringOrNil is `value.and_then(Value::as_str).map(str::to_owned)`.
func ocStringOrNil(value any) *string {
	if text, ok := jsStr(value); ok {
		return &text
	}
	return nil
}

// ocEditedPathV2: v2 embeds tools in session_message.data.content. Keep its
// input aliases separate from the existing v1/JSON tool-part contract.
func ocEditedPathV2(tool string, input any, hasInput bool) (string, bool) {
	if tool != "edit" && tool != "write" && tool != "multiedit" {
		return "", false
	}
	if !hasInput {
		return "", false
	}
	for _, key := range []string{"filePath", "path", "file_path"} {
		if path, ok := jsStr(jsIndex(input, key)); ok && path != "" {
			return path, true
		}
	}
	return "", false
}

func ocEmitToolPartV2(part any, ts *time.Time, messages *[]Message, touched *[]string) {
	nameValue, ok := jsGet(part, "name")
	if !ok {
		nameValue, _ = jsGet(part, "tool")
	}
	name, ok := jsStr(nameValue)
	if !ok {
		name = "?"
	}
	input, hasInput := jsGet(jsIndex(part, "state"), "input")
	if !hasInput {
		input, hasInput = jsGet(part, "input")
	}
	toolLower := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, name)

	state, hasState := jsGet(part, "state")
	status, hasStatus := jsStr(jsIndex(state, "status"))
	_, hasError := jsGet(state, "error")
	hasError = hasState && hasError
	isError := (hasStatus && (status == "error" || status == "failed")) || hasError
	if path, ok := ocEditedPathV2(toolLower, input, hasInput); ok && hasStatus && status == "completed" && !isError {
		if clean, ok := cleanPath(path); ok {
			*touched = append(*touched, clean)
		}
	}

	var args any = jsonvalue.Object{}
	if hasInput {
		args = input
	}
	args = ocRedactJSONStrings(args)
	idValue, ok := jsGet(part, "id")
	if !ok {
		idValue, _ = jsGet(part, "callID")
	}
	callID := ocNonEmptyString(idValue)

	*messages = append(*messages, NewToolCallMessage(ts, ToolCall{ID: callID, Name: name, Args: args}))

	var outputText *string
	if hasState {
		if content, ok := jsArray(jsIndex(state, "content")); ok {
			var texts []string
			for _, item := range content {
				if text, ok := jsStr(jsIndex(item, "text")); ok {
					texts = append(texts, text)
				}
			}
			if len(texts) > 0 {
				joined := strings.Join(texts, "\n")
				outputText = &joined
			}
		}
		if outputText == nil {
			if out, ok := jsStr(jsIndex(state, "output")); ok {
				outputText = &out
			}
		}
		errorValue, hasErrorValue := jsGet(state, "error")
		if hasErrorValue {
			errorText, ok := jsStr(errorValue)
			if !ok {
				errorText, ok = jsStr(jsIndex(errorValue, "message"))
			}
			if ok {
				combined := errorText
				if outputText != nil && *outputText != "" {
					combined = *outputText + "\n" + errorText
				}
				outputText = &combined
			}
		}
	}

	if outputText != nil || (hasStatus && (status == "completed" || status == "error" || status == "failed")) || hasError {
		text := ""
		if outputText != nil {
			text = *outputText
		}
		var resultID *string
		if callID != nil {
			id := *callID
			resultID = &id
		}
		*messages = append(*messages, NewToolResultMessage(ts, ToolResult{
			CallID:  resultID,
			Text:    boundedRedactedOutput(text),
			IsError: isError,
		}))
	}
}
