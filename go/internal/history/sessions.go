package history

import (
	"encoding/base64"
	"encoding/json"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func (r reader) v4() bool { return r.peerProtocol >= core.RelayHistoryV4Protocol }

func pageCursor[T any](cursor *string, query any, position *T) (func(T) string, error) {
	raw, encode, err := boundCursor(cursor, query)
	if err != nil {
		return nil, err
	}
	if cursor != nil {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, position) != nil {
			return nil, core.RefusalUnusable("invalid history cursor")
		}
	}
	return func(v T) string { b, _ := json.Marshal(v); return encode(base64.RawURLEncoding.EncodeToString(b)) }, nil
}

type sessionHeader struct {
	ID, Title, Project, Harness, Profile string
	Start, End                           *int64
	Archived                             bool
}

func (h *sessionHeader) fields() []any {
	return []any{&h.ID, &h.Title, &h.Project, &h.Harness, &h.Profile, &h.Start, &h.End, &h.Archived}
}
func (h sessionHeader) object() object {
	row := object{"session_id": h.ID, "title": core.RedactHistorySecrets(h.Title), "project": core.RedactHistorySecrets(h.Project), "harness": core.RedactHistorySecrets(h.Harness), "started_at_ms": h.Start, "ended_at_ms": h.End, "archived": h.Archived}
	if h.Profile != "" {
		row["profile"] = core.RedactHistorySecrets(h.Profile)
	}
	return row
}

const sessionColumns = `s.session_id,coalesce(l.session_title_override,l.acp_session_title,nullif(trim(l.title),''),s.title),
coalesce(mj_path(l.project_directory),nullif(s.project,''),c.bundle_id,''),
coalesce(l.harness_kind,s.harness),coalesce(l.last_profile,s.profile),s.started_at_ms,s.ended_at_ms,s.archived_at_ms IS NOT NULL`
const sessionTables = ` FROM history_sessions s LEFT JOIN sessions l USING(session_id) LEFT JOIN session_contexts c USING(session_id)`

// folded is a parameter in the form lower() gives a column: both fold ASCII
// letters only.
const folded = `lower(? COLLATE "C")`
const sessionExists = "EXISTS(SELECT 1 FROM history_messages m WHERE m.session_id=s.session_id)"

func (r reader) header(id string) (object, error) {
	var h sessionHeader
	err := r.db.QueryRow("SELECT "+sessionColumns+sessionTables+" WHERE s.session_id=?", id).Scan(h.fields()...)
	return h.object(), err
}

func (r reader) listSessions(q core.HistoryQueryListSessions) (object, error) {
	var f filter
	if q.SessionIDs == nil && !q.IncludeSelf && r.caller != nil {
		f.add("s.session_id<>?", *r.caller)
	}
	if err := r.scope(&f, q.Project, nil, q.SessionIDs); err != nil {
		return nil, err
	}
	if err := f.bounds(q.Since, q.Until, "coalesce(s.started_at_ms,s.ended_at_ms)", "coalesce(s.ended_at_ms,s.started_at_ms)"); err != nil {
		return nil, err
	}
	if q.Harness != nil {
		f.add("lower(coalesce(l.harness_kind,s.harness))="+folded, *q.Harness)
	}
	if q.Archived != nil {
		f.add("(s.archived_at_ms IS NOT NULL)=?", *q.Archived)
	}
	order, after := " DESC", "<"
	if q.Order != nil && *q.Order == "oldest" {
		order, after = " ASC", ">"
	}
	type position struct {
		Time int64
		ID   string
	}
	var pos position
	cursor := q.Cursor
	q.Cursor = nil
	encode, err := pageCursor(cursor, q, &pos)
	if err != nil {
		return nil, err
	}
	if cursor != nil {
		if pos.ID == "" {
			return nil, core.RefusalUnusable("invalid session cursor")
		}
		f.add("(s.sort_at_ms,s.session_id)"+after+"(?,?)", pos.Time, pos.ID)
	}
	rows, err := r.db.Query("SELECT "+sessionColumns+",s.sort_at_ms"+sessionTables+" WHERE "+sessionExists+f.sql+" ORDER BY s.sort_at_ms"+order+",s.session_id"+order+" LIMIT ?", append(f.args, q.Limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type listed struct {
		header sessionHeader
		at     position
	}
	var page []listed
	for rows.Next() {
		var l listed
		if err := rows.Scan(append(l.header.fields(), &l.at.Time)...); err != nil {
			return nil, err
		}
		l.at.ID = l.header.ID
		page = append(page, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []object{}
	result := object{}
	if len(f.unresolved) > 0 {
		result["unresolved_sessions"] = f.unresolved
	}
	for _, l := range page {
		if uint64(len(out)) == q.Limit {
			result["next_cursor"] = encode(pos)
			break
		}
		pos = l.at
		row := l.header.object()
		if err := r.counts(row, l.header.ID, q.IncludeUsage); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	result["sessions"] = out
	return result, nil
}

func historyRole(role string, action bool) string {
	if action {
		return "tool"
	}
	if role == "tool" {
		return "event"
	}
	return role
}

func (r reader) counts(row object, id string, usage bool) error {
	rows, err := r.db.Query(`SELECT m.role,a.message_id IS NOT NULL,count(*),coalesce(sum(a.is_error),0)::bigint
 FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id WHERE m.session_id=? GROUP BY m.role,a.message_id IS NOT NULL`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	counts := map[string]int{"user": 0, "assistant": 0, "tool": 0, "event": 0, "total": 0}
	failed := 0
	for rows.Next() {
		var role string
		var action bool
		var n, bad int
		if err := rows.Scan(&role, &action, &n, &bad); err != nil {
			return err
		}
		counts[historyRole(role, action)] += n
		counts["total"] += n
		failed += bad
	}
	if err := rows.Err(); err != nil {
		return err
	}
	row["message_counts"], row["action_count"], row["failed_actions"] = counts, counts["tool"], failed
	if usage {
		tree, err := store.UsageTreeIn(r.ctx, r.db.Queryer, id, r.pricing)
		if err != nil {
			return err
		}
		if tree != nil {
			row["subagent_count"] = len(tree.Sessions) - 1
			row["usage"] = compactUsage(tree, id)
			return nil
		}
	}
	var n int
	err = r.db.QueryRow(`WITH RECURSIVE children(id) AS (SELECT child_session_id FROM subagent_accounting WHERE parent_session_id=?
 UNION SELECT child_session_id FROM subagent_accounting JOIN children ON parent_session_id=children.id) SELECT count(*) FROM children`, id).Scan(&n)
	row["subagent_count"] = n
	return err
}

func compactUsage(tree *core.UsageTree, id string) object {
	tokens := func(s core.UsageSummary) map[string]uint64 {
		out := map[string]uint64{}
		for _, key := range []string{"input", "cached_read", "cached_write", "output", "thought", "total"} {
			out[key] = s.Totals[key+"_tokens"].Tokens
		}
		return out
	}
	s := tree.Summary
	u := object{"tree_tokens": tokens(s), "tree_cost_usd_ticks": s.TurnCostUsdTicks, "missing_cost_turns": s.Coverage.MissingCostTurns}
	for _, member := range tree.Sessions {
		if member.SessionID == id {
			u["root_tokens"], u["root_cost_usd_ticks"] = tokens(member.Summary), member.Summary.TurnCostUsdTicks
			break
		}
	}
	if s.Valuation != nil {
		sources := s.Valuation.CostSources
		u["provider_usd_ticks"], u["estimated_usd_ticks"] = sources.ProviderUsdTicks, sources.EstimatedUsdTicks
	}
	models := []object{}
	for _, m := range s.ByModel {
		models = append(models, object{"model": m.Selection.Model, "effort": m.Selection.Effort, "total_tokens": m.Totals["total_tokens"].Tokens})
	}
	u["models"] = models
	return u
}
