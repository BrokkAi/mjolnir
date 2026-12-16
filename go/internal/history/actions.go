package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// V3 kept only the leaf of an external MCP name. Use that spelling
// consistently for filters, aggregate keys and results on mixed indexes.
const legacyToolName = `(CASE WHEN substr(a.tool_name,1,5)='mcp__' THEN substr(a.tool_name,6) ELSE a.tool_name END)`

func (r reader) actions(q core.HistoryQueryQueryActions) (object, error) {
	var f filter
	if err := r.scope(&f, q.Project, q.SessionID, q.SessionIDs); err != nil {
		return nil, err
	}
	if len(f.unresolved) != 0 {
		return nil, f.unresolved[0]
	}
	if err := f.bounds(q.Since, q.Until, "coalesce(a.started_at_ms,s.started_at_ms,s.ended_at_ms)", "coalesce(a.started_at_ms,s.ended_at_ms,s.started_at_ms)"); err != nil {
		return nil, err
	}
	if q.ActionID != nil {
		f.add("a.action_key=?", *q.ActionID)
	}
	if q.Tool != nil {
		f.add(legacyToolName+"=? COLLATE NOCASE", *q.Tool)
	}
	if q.FailedOnly {
		f.add("a.is_error=1")
	}
	if q.ExitCode != nil {
		f.add("a.exit_code=?", *q.ExitCode)
	}
	if q.MinDurationMs != nil {
		f.add("a.duration_ms>=?", *q.MinDurationMs)
	}
	if q.Command != nil {
		f.add("instr(lower(a.command_preview||' '||coalesce(a.params_json,'')),lower(?))>0", *q.Command)
	}
	if q.Search != nil {
		f.add("instr(lower("+legacyToolName+"||' '||a.command_preview||' '||a.error_snippet),lower(?))>0", *q.Search)
	}
	from := " FROM history_actions a JOIN history_sessions s USING(session_id) WHERE 1" + f.sql
	if q.SummaryOnly {
		rows, err := r.db.Query("SELECT "+legacyToolName+" AS legacy_name,count(*),sum(is_error),sum(duration_ms),max(duration_ms)"+from+" GROUP BY legacy_name ORDER BY count(*) DESC,legacy_name", f.args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		byTool := []object{}
		total, failed := 0, 0
		for rows.Next() {
			var name string
			var count, bad int
			var sum, slow *int64
			if err := rows.Scan(&name, &count, &bad, &sum, &slow); err != nil {
				return nil, err
			}
			total += count
			failed += bad
			byTool = append(byTool, object{"tool_name": name, "count": count, "failed": bad, "total_duration_ms": sum, "max_duration_ms": slow})
		}
		return object{"by_tool": byTool, "total": total, "failed": failed}, rows.Err()
	}
	cursor := q.Cursor
	q.Cursor = nil
	position, encode, err := boundCursor(cursor, q)
	if err != nil {
		return nil, err
	}
	if position != "" {
		stamp, key, ok := strings.Cut(position, ".")
		if !ok || key == "" {
			return nil, errors.New("invalid action cursor")
		}
		// SQLite sorts undated actions last. An empty stamp marks that group.
		if stamp == "" {
			from += " AND a.started_at_ms IS NULL AND a.action_key<?"
			f.args = append(f.args, key)
		} else {
			at, err := strconv.ParseInt(stamp, 10, 64)
			if err != nil {
				return nil, errors.New("invalid action cursor")
			}
			from += " AND ((a.started_at_ms,a.action_key)<(?,?) OR a.started_at_ms IS NULL)"
			f.args = append(f.args, at, key)
		}
	}
	result := object{}
	actions := []object{}
	rows, err := r.db.Query(`SELECT action_key,session_id,stable_id,`+legacyToolName+`,status,is_error,exit_code,signal,duration_ms,a.started_at_ms,
 command_preview,error_snippet,params_json IS NOT NULL,CASE WHEN ? THEN params_json END,s.archived_at_ms IS NULL AND s.source='mjolnir'`+from+
		" ORDER BY a.started_at_ms DESC,action_key DESC LIMIT ?", append(append([]any{q.IncludeInput}, f.args...), q.Limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var key string
	var at *int64
	for rows.Next() {
		if q.ActionID == nil && len(actions) >= int(q.Limit) {
			stamp := ""
			if at != nil {
				stamp = strconv.FormatInt(*at, 10)
			}
			result["next_cursor"] = encode(stamp + "." + key)
			break
		}
		var id, stable, name, status, signal, preview, snippet string
		var exit, duration *int64
		var bad, retained, warm bool
		var params *string
		if err := rows.Scan(&key, &id, &stable, &name, &status, &bad, &exit, &signal, &duration, &at, &preview, &snippet, &retained, &params, &warm); err != nil {
			return nil, err
		}
		action := object{"action_id": key, "session_id": id, "tool_name": name, "status": status, "is_error": bad, "exit_code": exit, "signal": signal, "duration_ms": duration, "started_at_ms": at, "command_preview": preview, "error_snippet": snippet}
		if retained {
			action["has_retained_params"] = true
		}
		if q.ActionID != nil {
			action["detail_available"] = retained
			if params != nil {
				action["input"] = json.RawMessage(*params)
			}
			if warm && (!retained || q.IncludeOutput) {
				if err := loadDetail(action, id, stable, q); err != nil {
					return nil, err
				}
			}
			return action, nil
		}
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if q.ActionID != nil {
		return nil, errors.New("action not found")
	}
	result["actions"] = actions
	return result, nil
}
func loadDetail(action object, id, stable string, q core.HistoryQueryQueryActions) error {
	detail, err := store.LoadToolCallDetail(id, stable)
	if err != nil {
		return err
	}
	full, ok := detail.(core.ToolCallDetailResultFull)
	if !ok {
		return nil
	}
	body, ok := full.Body.(core.TranscriptBodyTool)
	if !ok {
		return nil
	}
	call, err := body.Call.Decode()
	if err != nil {
		return err
	}
	if _, protected := transcript.HistoryToolName(&call); protected {
		return nil
	}
	action["detail_available"] = true
	limit := core.TextDefault()
	if q.OutputLimit != nil {
		limit = *q.OutputLimit
	}
	if q.IncludeInput && action["input"] == nil && call.RawInput != nil {
		if err := addInput(action, call.RawInput, limit); err != nil {
			return err
		}
	}
	if q.IncludeOutput {
		output := core.RedactHistorySecrets(transcript.ToolOutput(&call, body.TerminalOutputs))
		action["output"] = boundedDetail(action, "output", output, limit)
	}
	return nil
}

// Keep complete JSON structured. A truncated prefix is text, never a
// malformed JSON value. Retained spawn arguments bypass warm detail limits.
func addInput(action object, raw json.RawMessage, limit uint64) error {
	var input any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&input); err != nil {
		return err
	}
	data, err := json.Marshal(core.RedactHistoryJSONValue(input))
	if err != nil {
		return err
	}
	if uint64(len(data)) <= limit {
		action["input"] = json.RawMessage(data)
	} else {
		action["input"] = boundedDetail(action, "input", string(data), limit)
	}
	return nil
}

func boundedDetail(action object, field, text string, limit uint64) string {
	if uint64(len(text)) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	action[field+"_truncated"] = true
	return text[:limit]
}
