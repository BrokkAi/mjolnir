package history

import (
	"encoding/json"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const actionTables = " FROM history_actions a JOIN history_sessions s USING(session_id) WHERE true"

func (r reader) actionScope(q core.HistoryQueryListActions, result object) (filter, error) {
	var f filter
	if q.ActionIDs != nil {
		b, _ := json.Marshal(*q.ActionIDs)
		ids := string(b)
		rows, err := r.db.Query("SELECT value FROM jsonb_array_elements_text(mj_json(?)) d(value) WHERE NOT EXISTS(SELECT 1 FROM history_actions WHERE action_key=value)", ids)
		if err != nil {
			return f, err
		}
		defer rows.Close()
		var missing []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return f, err
			}
			missing = append(missing, id)
		}
		if err := rows.Err(); err != nil {
			return f, err
		}
		if len(missing) > 0 {
			result["unresolved_action_ids"] = missing
		}
		if q.Project != nil {
			f.add("s.session_id IN (SELECT session_id FROM history_actions WHERE action_key IN (SELECT jsonb_array_elements_text(mj_json(?))))", ids)
		}
	} else if q.SessionIDs == nil && !q.IncludeSelf && r.caller != nil {
		f.add("s.session_id<>?", *r.caller)
	}
	if err := r.scope(&f, q.Project, nil, q.SessionIDs); err != nil {
		return f, err
	}
	if len(f.unresolved) > 0 {
		result["unresolved_sessions"] = f.unresolved
	}
	if q.ActionIDs != nil {
		b, _ := json.Marshal(*q.ActionIDs)
		f.add("a.action_key IN (SELECT jsonb_array_elements_text(mj_json(?)))", string(b))
	}
	if err := f.bounds(q.Since, q.Until, "coalesce(a.started_at_ms,s.started_at_ms,s.ended_at_ms)", "coalesce(a.started_at_ms,s.ended_at_ms,s.started_at_ms)"); err != nil {
		return f, err
	}
	if q.Tool != nil {
		f.add("lower(a.tool_name)="+folded, *q.Tool)
	}
	if q.Text != nil {
		f.add("strpos(lower(a.tool_name||' '||a.command_preview||' '||a.error_snippet||' '||coalesce(a.params_json,'')),"+folded+")>0", *q.Text)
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
	return f, nil
}

type actionPosition struct {
	Started, Duration *int64
	Key               string
}

// Undated actions come last in either order. Keep the default ordering identical
// to idx_history_actions_started and seek through its undated tail by key.
func actionOrder(f *filter, sort *string, pos actionPosition) string {
	if sort != nil && *sort == "slowest" {
		return slowestFirst(f, pos)
	}
	dir, op := " DESC", "<"
	if sort != nil && *sort == "oldest" {
		dir, op = " ASC", ">"
	}
	if pos.Key != "" {
		if pos.Started == nil {
			f.add("a.started_at_ms IS NULL AND a.action_key"+op+"?", pos.Key)
		} else {
			f.add("((a.started_at_ms,a.action_key)"+op+"(?,?) OR a.started_at_ms IS NULL)", *pos.Started, pos.Key)
		}
	}
	return " ORDER BY a.started_at_ms" + dir + " NULLS LAST,a.action_key" + dir
}

func slowestFirst(f *filter, pos actionPosition) string {
	const duration = "a.duration_ms IS NOT NULL"
	const started = "a.started_at_ms IS NOT NULL"
	if pos.Key != "" {
		f.add("("+duration+",coalesce(a.duration_ms,0),"+started+",coalesce(a.started_at_ms,0),a.action_key)<(?,coalesce(?::bigint,0),?,coalesce(?::bigint,0),?)",
			pos.Duration != nil, pos.Duration, pos.Started != nil, pos.Started, pos.Key)
	}
	return " ORDER BY a.duration_ms DESC NULLS LAST,a.started_at_ms DESC NULLS LAST,a.action_key DESC"
}

const actionFields = `a.action_key,a.session_id,a.message_id,a.tool_name,a.status,a.is_error,a.exit_code,a.signal,a.duration_ms,a.started_at_ms,a.command_preview,a.error_snippet`

type actionRow struct {
	actionPosition
	session, name, status, signal, preview, snippet string
	mid                                             int64
	bad                                             bool
	exit                                            *int64
}

func (a *actionRow) fields() []any {
	return []any{&a.Key, &a.session, &a.mid, &a.name, &a.status, &a.bad, &a.exit, &a.signal, &a.Duration, &a.Started, &a.preview, &a.snippet}
}
func (r reader) actionObject(a actionRow) (object, error) {
	var i int64
	if err := r.db.QueryRow("SELECT "+originalIndex+" FROM history_messages m WHERE m.id=?", a.mid).Scan(&i); err != nil {
		return nil, err
	}
	return object{"i": i, "session_id": a.session, "action_id": a.Key, "tool_name": a.name, "status": a.status, "is_error": a.bad, "exit_code": a.exit, "signal": a.signal, "duration_ms": a.Duration, "started_at_ms": a.Started, "command_preview": a.preview, "error_snippet": a.snippet}, nil
}

func (r reader) listActions(q core.HistoryQueryListActions) (object, error) {
	out := object{"actions": []object{}}
	f, err := r.actionScope(q, out)
	if err != nil {
		return nil, err
	}
	var pos actionPosition
	cursor := q.Cursor
	q.Cursor = nil
	encode, err := pageCursor(cursor, q, &pos)
	if err != nil {
		return nil, err
	}
	if cursor != nil && pos.Key == "" {
		return nil, core.RefusalUnusable("invalid action cursor")
	}
	order := actionOrder(&f, q.Sort, pos)
	rows, err := r.db.Query("SELECT "+actionFields+",a.stable_id,a.params_json IS NOT NULL,s.archived_at_ms IS NULL AND s.source='mjolnir'"+actionTables+f.sql+order+" LIMIT ?", append(f.args, q.Limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type listed struct {
		actionRow
		stable         string
		retained, warm bool
	}
	var page []listed
	for rows.Next() {
		var l listed
		if err := rows.Scan(append(l.fields(), &l.stable, &l.retained, &l.warm)...); err != nil {
			return nil, err
		}
		page = append(page, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	actions := []object{}
	budget, used := int(q.MaxChars), 0
	for _, l := range page {
		if uint64(len(actions)) == q.Limit || budget == 0 {
			out["next_cursor"] = encode(pos)
			break
		}
		a, retained, warm := l.actionRow, l.retained, l.warm
		item, err := r.actionObject(a)
		if err != nil {
			return nil, err
		}
		availability(item, retained, warm)
		var detail actionDetail
		if q.IncludeInput || q.IncludeOutput {
			detail, err = r.detail(a, l.stable, warm, retained, q.IncludeInput, q.IncludeOutput)
			if err != nil {
				return nil, err
			}
		}
		out["next_cursor"] = encode(a.actionPosition)
		remaining := core.MaxResponseBytes - responseSize(out, r.relay) - used
		delete(out, "next_cursor")
		take := budget
		for {
			left := take
			if err := detail.render(item, q, &left); err != nil {
				return nil, err
			}
			data, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			if len(data) <= remaining {
				budget -= take - left
				used += len(data) + 1
				actions = append(actions, item)
				pos = a.actionPosition
				break
			}
			if len(actions) > 0 {
				out["next_cursor"] = encode(pos)
				out["actions"] = actions
				return out, nil
			}
			if take <= 1 {
				return nil, core.RefusalUnusable("action exceeds response budget, narrow the query")
			}
			take /= 2
			item, err = r.actionObject(a)
			if err != nil {
				return nil, err
			}
			if retained {
				item["has_retained_params"] = true
			}
		}
	}
	out["actions"] = actions
	return out, nil
}

type actionDetail struct {
	input, output *string
	reason        string
	available     bool
}

func (r reader) detail(a actionRow, stable string, warm, retained, input, output bool) (actionDetail, error) {
	d := actionDetail{available: retained, reason: "missing"}
	if input && retained {
		if err := r.db.QueryRow("SELECT params_json FROM history_actions WHERE action_key=?", a.Key).Scan(&d.input); err != nil {
			return d, err
		}
	}
	if !warm {
		d.reason = "not retained"
		return d, nil
	}
	if retained && !output {
		return d, nil
	}
	detail, err := store.LoadToolCallDetailIn(r.db.Queryer, store.DataDir(), a.session, stable)
	if err != nil {
		return d, err
	}
	full, ok := detail.(core.ToolCallDetailResultFull)
	if !ok {
		return d, nil
	}
	body, ok := full.Body.(core.TranscriptBodyTool)
	if !ok {
		return d, nil
	}
	call, err := body.Call.Decode()
	if err != nil {
		return d, err
	}
	if _, protected := transcript.HistoryToolName(&call); protected {
		d.reason = "withheld"
		return d, nil
	}
	d.available = true
	if input && !retained && call.RawInput != nil {
		data, err := redactedInput(call.RawInput)
		if err != nil {
			return d, err
		}
		text := string(data)
		d.input = &text
	}
	if output {
		text := core.RedactHistorySecrets(transcript.ToolOutput(&call, body.TerminalOutputs))
		d.output = &text
	}
	return d, nil
}

func (d actionDetail) render(item object, q core.HistoryQueryListActions, budget *int) error {
	if !q.IncludeInput && !q.IncludeOutput {
		return nil
	}
	item["detail_available"] = d.available
	for _, field := range []string{"input", "output"} {
		value := d.input
		if field == "output" {
			value = d.output
		}
		if field == "input" && !q.IncludeInput || field == "output" && !q.IncludeOutput {
			continue
		}
		if value == nil {
			item[field+"_unavailable"] = d.reason
			continue
		}
		chars := []rune(*value)
		if q.Offset > uint64(len(chars)) {
			return core.RefusalUnusable("action offset out of range")
		}
		item[field+"_chars"] = len(chars)
		if *budget == 0 && len(chars) > 0 {
			item[field+"_deferred"] = true
			continue
		}
		start := int(q.Offset)
		end := min(start+*budget, len(chars))
		*budget -= end - start
		item[field+"_offset"], item[field+"_truncated"] = start, end < len(chars)
		if end < len(chars) {
			item[field+"_next_offset"] = end
		}
		if field == "input" && start == 0 && end == len(chars) {
			item[field] = json.RawMessage(*value)
		} else if field == "input" {
			item["input_excerpt"] = string(chars[start:end])
		} else {
			item[field] = string(chars[start:end])
		}
	}
	return nil
}

func availability(item object, retained, warm bool) {
	item["detail_available"] = nil
	if retained {
		item["has_retained_params"], item["detail_available"] = true, true
	} else if !warm {
		item["detail_available"] = false
	}
}
