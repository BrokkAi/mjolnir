package history

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type scanner interface{ Scan(...any) error }

const messageBody = `m.text,m.created_at_ms,a.action_key,a.tool_name,a.status,a.is_error,a.exit_code,a.duration_ms,a.command_preview,a.error_snippet`
const messageSource = ` FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id`

func readMessage(row scanner, prefix ...any) (object, error) {
	var text string
	var at, exit, duration *int64
	var key, name, status, preview, snippet *string
	var bad *bool
	if err := row.Scan(append(prefix, &text, &at, &key, &name, &status, &bad, &exit, &duration, &preview, &snippet)...); err != nil {
		return nil, err
	}
	msg := object{"created_at_ms": at, "text": text}
	if key != nil {
		msg["action_id"] = *key
		msg["tool"] = object{"tool_name": *name, "status": status, "is_error": bad, "exit_code": exit, "duration_ms": duration, "command_preview": preview, "error_snippet": snippet}
	}
	return msg, nil
}

func responseSize(data object, relay bool) int {
	if relay {
		data = object{"data": data}
	}
	data["index_state"] = "backfilling"
	b, _ := json.Marshal(data)
	delete(data, "index_state")
	return len(b)
}

// Bound the wire value before converting it to a signed slice length.
func textBudget(chars uint64) int {
	if chars == 0 {
		chars = core.TextDefault()
	}
	return int(min(chars, 64000))
}

// ReadFailure returns the same resolution details for HTTP and MCP.
// Older workers still receive their original plain error.
func ReadFailure(err error) json.RawMessage {
	var u *unresolvedSession
	if _, refused := core.RefusalOf(err); !refused || !errors.As(err, &u) {
		return nil
	}
	data, marshalErr := json.Marshal(object{"error": u.Error(), "unresolved_session": u})
	if marshalErr != nil || len(data) > core.MaxResponseBytes {
		return nil
	}
	return data
}

func (r reader) readCanonical(q core.HistoryQueryReadSession) (object, error) {
	id, err := r.resolve(q.SessionID)
	if err != nil {
		var u *unresolvedSession
		if errors.As(err, &u) {
			return nil, core.RefusalUnusable(u.Error()).Wrap(u)
		}
		return nil, err
	}
	h, err := r.header(id)
	if err != nil {
		return nil, err
	}
	var n int64
	if err := r.db.QueryRow("SELECT count(*) FROM history_messages WHERE session_id=?", id).Scan(&n); err != nil {
		return nil, err
	}
	lo := sliceIndex(q.SliceBegin, n, 0)
	hi := max(lo, sliceIndex(q.SliceEnd, n, n))
	if q.Offset > 0 && hi-lo != 1 {
		return nil, core.RefusalUnusable("offset requires a single message slice")
	}
	out := object{"session": h, "session_id": id, "total_messages": n, "slice_begin": lo, "slice_end": hi, "messages": []object{}}
	skip, order := lo, " ORDER BY m.sort_pos,m.item_key"
	if q.Tail {
		skip, order = n-hi, " ORDER BY m.sort_pos DESC,m.item_key DESC"
	}
	columns := "m.role," + messageBody
	if q.Role != nil {
		columns = "m.role,m.id,a.message_id IS NOT NULL"
	}
	rows, err := r.db.Query("SELECT "+columns+messageSource+" WHERE m.session_id=?"+order+" LIMIT ? OFFSET ?", id, hi-lo, skip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []object{}
	budget := textBudget(q.MaxChars)
	used := 0
	var last int64
	for k := int64(0); rows.Next(); k++ {
		i := lo + k
		if q.Tail {
			i = hi - k - 1
		}
		var msg object
		var role string
		if q.Role == nil {
			msg, err = readMessage(rows, &role)
			if err == nil {
				role = historyRole(role, msg["action_id"] != nil)
			}
		} else {
			var mid int64
			var action bool
			if err := rows.Scan(&role, &mid, &action); err != nil {
				return nil, err
			}
			role = historyRole(role, action)
			if role != *q.Role && !(*q.Role == "dialogue" && (role == "user" || role == "assistant")) {
				continue
			}
			msg, err = readMessage(r.db.QueryRow("SELECT "+messageBody+messageSource+" WHERE m.id=?", mid))
		}
		if err != nil {
			return nil, err
		}
		text := []rune(msg["text"].(string))
		if q.Offset > uint64(len(text)) {
			return nil, core.RefusalUnusable("message offset out of range")
		}
		wanted := len(text) - int(q.Offset)
		if q.MaxMessageChars != nil && *q.MaxMessageChars > 0 {
			wanted = int(min(uint64(wanted), *q.MaxMessageChars))
		}
		end := int(q.Offset) + min(budget, wanted)
		msg["i"], msg["role"], msg["offset"] = i, role, q.Offset
		msg["text"], msg["text_chars"], msg["truncated"] = string(text[q.Offset:end]), len(text), end < len(text)
		if end < len(text) {
			msg["next_offset"] = end
		}
		// Reserve the precise continuation for this boundary before accepting a row.
		continuation := "next"
		next := object{"slice_begin": i + 1, "slice_end": hi, "tail": false}
		if q.Tail {
			continuation = "earlier"
			next = object{"slice_begin": lo, "slice_end": i, "tail": true}
		}
		if hi-lo == 1 && end < len(text) {
			continuation = "next"
			next = object{"slice_begin": lo, "slice_end": hi, "offset": end, "tail": false}
		}
		out[continuation] = next
		b, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		fits := responseSize(out, r.relay)+used+len(b) <= core.MaxResponseBytes
		delete(out, continuation)
		if !fits || len(messages) > 0 && (budget == 0 || wanted > budget || q.DefaultReadSlice() && uint64(len(messages)) >= core.PageDefault()) {
			if len(messages) == 0 {
				return nil, core.RefusalUnusable("message exceeds response size, reduce max_chars")
			}
			if q.Tail {
				out["earlier"] = object{"slice_begin": lo, "slice_end": last, "tail": true}
			} else {
				out["next"] = object{"slice_begin": last + 1, "slice_end": hi, "tail": false}
			}
			break
		}
		if hi-lo == 1 && end < len(text) {
			out["next"] = next
		}
		messages = append(messages, msg)
		used += len(b) + 1
		budget -= end - int(q.Offset)
		last = i
	}
	if q.Tail {
		slices.Reverse(messages)
	}
	out["messages"] = messages
	return out, rows.Err()
}
