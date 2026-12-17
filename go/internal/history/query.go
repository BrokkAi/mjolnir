// Package history serves retained transcripts from the daemon store.
package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type object = map[string]any

func Execute(ctx context.Context, req core.HistoryRequest, caller *string, peerProtocol uint32) core.HistoryResult {
	return ExecuteWithPricing(ctx, req, caller, store.UsagePricingContext{}, peerProtocol)
}
func ExecuteWithPricing(ctx context.Context, req core.HistoryRequest, caller *string, pricing store.UsagePricingContext, peerProtocol uint32) core.HistoryResult {
	wrapped, err := queryJSON(ctx, req.Query, caller, pricing, true, peerProtocol)
	if err != nil {
		if data := ReadFailure(err); data != nil {
			return core.HistoryResult{RequestID: req.RequestID, Value: data, IsError: true}
		}
		return core.HistoryResultFailed(req.RequestID, err)
	}
	return core.HistoryResult{RequestID: req.RequestID, Value: wrapped}
}

type reader struct {
	relay        bool
	ctx          context.Context
	db           questionMarks
	caller       *string
	pricing      store.UsagePricingContext
	peerProtocol uint32
}

// questionMarks runs SQL whose parameters are written `?`, in order. Filters
// are joined from fragments that cannot know the number of their parameters.
type questionMarks struct{ store.Queryer }

func (q questionMarks) Query(query string, args ...any) (*sql.Rows, error) {
	return q.Queryer.Query(numbered(query), args...)
}
func (q questionMarks) QueryRow(query string, args ...any) *sql.Row {
	return q.Queryer.QueryRow(numbered(query), args...)
}

func numbered(query string) string {
	var out strings.Builder
	for n := 1; ; n++ {
		before, after, found := strings.Cut(query, "?")
		out.WriteString(before)
		if !found {
			return out.String()
		}
		out.WriteString("$" + strconv.Itoa(n))
		query = after
	}
}

func Query(ctx context.Context, query core.HistoryQuery, caller *string, pricing store.UsagePricingContext) (json.RawMessage, error) {
	return queryJSON(ctx, query, caller, pricing, false, core.RelayProtocolVersion)
}

func queryJSON(ctx context.Context, query core.HistoryQuery, caller *string, pricing store.UsagePricingContext, relay bool, peerProtocol uint32) (json.RawMessage, error) {
	if err := core.ValidateHistoryRequest(query, peerProtocol); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, core.QueryTimeout)
	defer cancel()
	var result object
	err := store.WithHistoryReadTx(ctx, func(tx store.Queryer) error {
		db := questionMarks{tx}
		r := reader{relay, ctx, db, caller, pricing, peerProtocol}
		var err error
		switch q := query.(type) {
		case core.HistoryQueryListSessions:
			result, err = r.listSessions(q)
		case core.HistoryQueryListActions:
			result, err = r.listActions(q)
		case core.HistoryQuerySummarizeActions:
			result, err = r.summarizeActions(q)
		case core.HistoryQuerySearchHistory:
			result, err = r.search(q)
		case core.HistoryQueryQueryActions:
			result, err = r.actions(q)
		case core.HistoryQueryReadSession:
			if r.v4() && !q.Aggregate && (q.DefaultReadSlice() || q.SliceBegin != nil || q.SliceEnd != nil) {
				result, err = r.readCanonical(q)
			} else {
				result, err = r.read(q)
			}
		case core.HistoryQueryGetSessionBrief:
			result, err = r.legacyBrief(q)
		case core.HistoryQuerySearchSessions:
			limit := int(min(max(q.Limit, 1), 100))
			rows, e := wikiRows(db, q.Query, limit, nil, nil, nil, true, false, false, "", NativeScope{})
			if e != nil {
				return e
			}
			result = object{"sessions": rows, "limit": limit}
		case core.HistoryQuerySearchSession:
			result, err = r.legacySearch(q)
		}
		if err != nil {
			return err
		}
		var ready bool
		if err = db.QueryRow("SELECT count(*)=2 FROM history_meta WHERE key IN ('live_complete','legacy_complete')").Scan(&ready); err != nil {
			return err
		}
		if relay {
			// Workers forward this envelope unchanged to MCP clients.
			result = object{"data": result}
		}
		result["index_state"] = "backfilling"
		if ready {
			result["index_state"] = "ready"
		}
		return nil
	})
	if errors.Is(err, store.ErrAmbiguousProjectPath) {
		return nil, core.RefusalUnusable(err.Error())
	}
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(result)
	if len(b) > core.MaxResponseBytes {
		return nil, core.RefusalUnusable("history response exceeds its byte budget; narrow the query")
	}
	return b, err
}

func (r reader) resolve(input string) (string, error) {
	id := input
	if core.IsSelfAlias(id) && r.v4() && r.caller == nil {
		return "", core.RefusalUnusable("self requires a calling session")
	}
	if core.IsSelfAlias(id) && r.caller != nil {
		id = *r.caller
	}
	if id == "" {
		return "", errors.New("empty session ID")
	}
	var found string
	err := r.db.QueryRow("SELECT session_id FROM history_sessions WHERE session_id=?", id).Scan(&found)
	if err == nil {
		return found, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	rows, err := r.db.Query(`SELECT session_id,title,started_at_ms,ended_at_ms FROM history_sessions WHERE (length(?)>=8 AND starts_with(session_id,?)) OR native_id=? ORDER BY session_id LIMIT 2`, id, id, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var candidates []object
	for rows.Next() {
		var title string
		var start, end *int64
		if err := rows.Scan(&found, &title, &start, &end); err != nil {
			return "", err
		}
		candidate := object{"session_id": found, "title": core.RedactHistorySecrets(title)}
		if r.v4() {
			candidate["started_at_ms"], candidate["ended_at_ms"] = start, end
		} else {
			candidate["started"], candidate["ended"] = stamp(start), stamp(end)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(candidates) > 1 {
		return "", &unresolvedSession{Input: input, Status: "ambiguous", Candidates: candidates}
	}
	if found == "" {
		var parent string
		var report *string
		err := r.db.QueryRow("SELECT parent_session_id,report_dir FROM subagent_accounting LEFT JOIN subagent_handbacks USING(child_session_id) WHERE child_session_id=?", id).Scan(&parent, &report)
		if err == nil {
			return "", &unresolvedSession{Input: input, Status: "child_not_indexed", Child: id, Parent: parent, Report: report}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		var live bool
		if err := r.db.QueryRow("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?)", id).Scan(&live); err != nil {
			return "", err
		}
		if live {
			return "", &unresolvedSession{Input: input, Status: "unindexed_live", ID: id}
		}
		return "", &unresolvedSession{Input: input, Status: "not_found"}
	}
	return found, nil
}

type unresolvedSession struct {
	Input      string   `json:"input"`
	Status     string   `json:"status"`
	ID         string   `json:"session_id,omitempty"`
	Child      string   `json:"child_session_id,omitempty"`
	Parent     string   `json:"parent_session_id,omitempty"`
	Report     *string  `json:"report_dir,omitempty"`
	Candidates []object `json:"candidates,omitempty"`
}

func (e *unresolvedSession) Error() string {
	switch e.Status {
	case "child_not_indexed":
		return fmt.Sprintf("session %s is a child of %s, only the parent is indexed", e.Child, e.Parent)
	case "ambiguous":
		return fmt.Sprintf("ambiguous session ID %q", e.Input)
	case "unindexed_live":
		return fmt.Sprintf("session %q has not been indexed", e.ID)
	}
	return fmt.Sprintf("session %q not found", e.Input)
}

type filter struct {
	unresolved []*unresolvedSession
	sql        string
	args       []any
}

func (f *filter) add(clause string, args ...any) {
	f.sql += " AND " + clause
	f.args = append(f.args, args...)
}
func (f *filter) bounds(since, until *string, start, end string) error {
	for i, b := range []*string{since, until} {
		if b == nil {
			continue
		}
		t, err := core.ParseHistoryTimeBound(*b, i == 1)
		if err != nil {
			return err
		}
		if i == 0 {
			f.add(end+">=?", t.UnixMilli())
		} else {
			f.add(start+"<=?", t.UnixMilli())
		}
	}
	return nil
}
func (f *filter) role(role *string) {
	if role == nil {
		return
	}
	if *role == "dialogue" {
		f.add("m.role IN ('user','assistant')")
	} else {
		f.add("m.role=?", *role)
	}
}
func (r reader) scope(f *filter, project, single *string, multi *[]string) error {
	var ids []string
	if multi != nil {
		ids = *multi
	}
	ids = core.MergedSearchHistorySessionIDs(ids, single)
	if len(ids) > 0 {
		selected := []string{}
		for _, id := range ids {
			resolved, err := r.resolve(id)
			var unresolved *unresolvedSession
			if errors.As(err, &unresolved) {
				f.unresolved = append(f.unresolved, unresolved)
				continue
			}
			if err != nil {
				return err
			}
			selected = append(selected, resolved)
		}
		b, _ := json.Marshal(selected)
		f.add("s.session_id IN (SELECT jsonb_array_elements_text(mj_json(?)))", string(b))
	}
	if project == nil {
		return nil
	}
	matches, err := store.HistoryProjectFilter(r.db.Queryer, *project, r.pricing.Targets)
	if err != nil {
		return err
	}
	aliases, err := store.ProjectSessionAliases(r.db.Queryer)
	if err != nil {
		return err
	}
	rows, err := r.db.Query("SELECT s.session_id,s.target,s.project,coalesce(c.bundle_id,'') FROM "+sessions+" LEFT JOIN session_contexts c USING(session_id) WHERE true"+f.sql, f.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	check := store.ProjectAmbiguity(*project)
	selected := []string{}
	for rows.Next() {
		var id, target, dir, bundle string
		if err := rows.Scan(&id, &target, &dir, &bundle); err != nil {
			return err
		}
		for _, b := range append(aliases[id], bundle) {
			if matches(target, dir, b) {
				if err := check(bundle); err != nil {
					return err
				}
				selected = append(selected, id)
				break
			}
		}
	}
	b, _ := json.Marshal(selected)
	f.add("s.session_id IN (SELECT jsonb_array_elements_text(mj_json(?)))", string(b))
	return rows.Err()
}

// Continuations belong to the query (including its ordering and scope).
func boundCursor(cursor *string, query any) (string, func(string) string, error) {
	data, err := json.Marshal(query)
	if err != nil {
		return "", nil, err
	}
	prefix := fmt.Sprintf("%x.", sha256.Sum256(data))
	encode := func(value string) string { return prefix + value }
	if cursor == nil {
		return "", encode, nil
	}
	raw, ok := strings.CutPrefix(*cursor, prefix)
	if !ok || raw == "" {
		return "", nil, core.RefusalUnusable("invalid history cursor for this query")
	}
	return raw, encode, nil
}

// Session creation order is fixed at insertion. Appending or refreshing a
// transcript cannot move its session across a page boundary.
type searchCursor struct {
	Time     int64
	ID       string
	Position int64
	Key      string
}

// Read live labels from their owner. The retained copy is authoritative
// only for native and archived sessions.
const sessions = `(SELECT h.session_id,h.tool,h.source,h.source_key,h.sort_at_ms,h.started_at_ms,h.ended_at_ms,h.archived_at_ms,
 coalesce(l.session_title_override,l.acp_session_title,nullif(trim(l.title),''),h.title) title,
 coalesce(mj_path(l.project_directory),nullif(h.project,''),c.bundle_id,'') project,
 coalesce(l.harness_kind,h.harness) harness,coalesce(l.last_profile,h.profile) profile,
 coalesce(l.target_template_id,h.target) target,coalesce(l.native_session_id,h.native_id) native_id
 FROM history_sessions h LEFT JOIN sessions l USING(session_id) LEFT JOIN session_contexts c USING(session_id)) s`

func (r reader) searchRole(f *filter, role *string) {
	if r.v4() && role != nil {
		const action = "EXISTS(SELECT 1 FROM history_actions ha WHERE ha.message_id=m.id)"
		switch *role {
		case "tool":
			f.add(action)
			return
		case "event":
			f.add("m.role='tool' AND NOT " + action)
			return
		default:
			// Action identity takes precedence over the stored role,
			// just as it does in historyRole.
			f.add("NOT " + action)
		}
	}
	f.role(role)
}
func (r reader) identify(row object, role string, key *string) {
	if r.v4() {
		row["role"] = historyRole(role, key != nil)
		if key != nil {
			row["action_id"] = *key
		}
	}
}
func (r reader) search(q core.HistoryQuerySearchHistory) (object, error) {
	var f filter
	if err := r.scope(&f, q.Project, q.SessionID, q.SessionIDs); err != nil {
		return nil, err
	}
	if err := f.bounds(q.Since, q.Until, "coalesce(s.started_at_ms,s.ended_at_ms)", "coalesce(s.ended_at_ms,s.started_at_ms)"); err != nil {
		return nil, err
	}
	cursor := q.Cursor
	q.Cursor = nil
	raw, encode, err := boundCursor(cursor, q)
	if err != nil {
		return nil, err
	}
	var boundary searchCursor
	if cursor != nil {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, &boundary) != nil || boundary.ID == "" {
			return nil, core.RefusalUnusable("invalid history cursor for this query")
		}
	}
	order, after := " DESC", "<"
	if q.Order != nil && *q.Order == "oldest" {
		order, after = " ASC", ">"
	}
	global := q.SessionID == nil && (q.SessionIDs == nil || len(*q.SessionIDs) == 0)
	listing := strings.TrimSpace(q.Query) == ""
	from := sessions
	fields := "s.session_id,s.title,s.project,s.harness,s.started_at_ms,s.ended_at_ms,s.archived_at_ms"
	var match textMatch
	matches := func(m textMatch) (string, []any) {
		where, args := m.where("m.id")
		return " WHERE " + where + f.sql, append(args, f.args...)
	}
	parsed := parseQuery(q.Query)
	if !listing {
		var ok bool
		match, ok = compileMatch(parsed.groups)
		if !ok || strings.Count(q.Query, `"`)%2 != 0 {
			return nil, core.RefusalUnusable("invalid full-text query")
		}
		from += " JOIN history_messages m USING(session_id)"
		r.searchRole(&f, q.Role)
	} else {
		f.add("EXISTS(SELECT 1 FROM history_messages WHERE session_id=s.session_id)")
	}
	var omitted int
	if global && r.caller != nil && !q.IncludeSelf {
		if !listing {
			where, args := matches(match)
			if err := r.db.QueryRow("SELECT count(*) FROM "+from+where+" AND s.session_id=?", append(args, *r.caller)...).Scan(&omitted); err != nil {
				return nil, err
			}
		}
		f.add("s.session_id<>?", *r.caller)
	}
	limit := int(min(q.Limit, 50))
	if limit == 0 {
		limit = 20
	}
	budget := textBudget(q.MaxChars)
	excerptBudget := max(1, budget/limit)
	// Keep transcript bodies out of the sort. Global searches return one
	// excerpt per session. Scoped searches page through individual hits.
	where, args, group := " WHERE true"+f.sql, f.args, ""
	const unplaced = ",0::bigint AS mid,0::bigint AS pos,''::text AS item"
	extra := "0::bigint AS hits" + unplaced
	if !listing {
		where, args = matches(match)
		if global {
			group = " GROUP BY " + fields + ",s.sort_at_ms"
			extra = "count(*) AS hits" + unplaced
		} else {
			extra = "count(*) OVER(PARTITION BY s.session_id) AS hits,m.id AS mid,m.sort_pos AS pos,m.item_key AS item"
		}
	}
	sqlText := "SELECT * FROM (SELECT " + fields + ",s.sort_at_ms AS stamp," + extra + " FROM " + from + where + group + ") page"
	if cursor != nil {
		sqlText += " WHERE (stamp,session_id,pos,item)" + after + "(?,?,?,?)"
		args = append(args, boundary.Time, boundary.ID, boundary.Position, boundary.Key)
	}
	sqlText += " ORDER BY stamp" + order + ",session_id" + order + ",pos" + order + ",item" + order + " LIMIT ?"
	rows, err := r.db.Query(sqlText, append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type found struct {
		id, title, project, harness string
		began, ended, archived      *int64
		hits, message               int64
		at                          searchCursor
	}
	// Each row asks further questions on the same connection, which answers
	// one at a time.
	var page []found
	for rows.Next() {
		var p found
		if err := rows.Scan(&p.id, &p.title, &p.project, &p.harness, &p.began, &p.ended, &p.archived, &p.at.Time, &p.hits, &p.message, &p.at.Position, &p.at.Key); err != nil {
			return nil, err
		}
		p.at.ID = p.id
		page = append(page, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []object{}
	result := object{"self_hits_omitted": omitted, "unresolved_sessions": f.unresolved, "ignored_terms": parsed.ignoredTerms}
	if r.v4() && len(f.unresolved) == 0 {
		delete(result, "unresolved_sessions")
	}
	for count, p := range page {
		if count == limit || budget <= 0 {
			data, err := json.Marshal(boundary)
			if err != nil {
				return nil, err
			}
			result["next_cursor"] = encode(base64.RawURLEncoding.EncodeToString(data))
			break
		}
		id := p.id
		boundary = p.at
		row := object{"session_id": id, "title": p.title, "project": p.project, "started_at_ms": p.began, "ended_at_ms": p.ended, "archived": p.archived != nil}
		if r.v4() {
			row["title"], row["project"], row["harness"] = core.RedactHistorySecrets(p.title), core.RedactHistorySecrets(p.project), core.RedactHistorySecrets(p.harness)
		}
		if !listing {
			var scope filter
			scope.add("m.session_id=?", id)
			r.searchRole(&scope, q.Role)
			if !global {
				scope.add("m.id=?", p.message)
			}
			where, args := match.where("m.id")
			hit := r.db.QueryRow("SELECT a.action_key,m.role,m.text,"+originalIndex+" FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id WHERE "+where+scope.sql+" ORDER BY m.sort_pos"+order+",m.item_key"+order+" LIMIT 1", append(args, scope.args...)...)
			var group []object
			if !global && len(out) > 0 && out[len(out)-1]["session_id"] == id {
				row = out[len(out)-1]
				out = out[:len(out)-1]
				group = row["hits"].([]object)
			}
			var role, text string
			var i int
			var key *string
			if err := hit.Scan(&key, &role, &text, &i); err != nil {
				return nil, err
			}
			total := utf8.RuneCountInString(text)
			shown := min(total, budget)
			if global {
				shown = min(shown, excerptBudget)
			}
			first := 0
			if spans := match.spans(text); len(spans) > 0 {
				first = utf8.RuneCountInString(text[:spans[0][0]])
			}
			offset := min(max(0, first-shown/4), total-shown)
			excerpt := object{"i": i, "role": role, "text": string([]rune(text)[offset : offset+shown]), "excerpt_offset": offset, "text_chars": total, "hits_in_session": p.hits}
			r.identify(excerpt, role, key)
			if offset+shown < total {
				excerpt["next_offset"] = offset + shown
			}
			budget -= shown
			if q.ContextMessages > 0 && budget > 0 {
				around, err := r.context(id, i, int(min(q.ContextMessages, 5)), &budget)
				if err != nil {
					return nil, err
				}
				excerpt["context"] = around
			}
			row["hits"] = append(group, excerpt)
		}
		out = append(out, row)
	}
	result["sessions"] = out
	if len(out) == 0 && cursor == nil && !listing {
		terms, prefixes := map[string]int{}, map[string]int{}
		for _, group := range parsed.groups {
			for _, atom := range group {
				for _, prefix := range []bool{false, true} {
					a := atom
					a.prefix = prefix && !a.phrase
					var n int
					if one, ok := compileMatch([][]queryAtom{{a}}); ok {
						where, args := matches(one)
						if err := r.db.QueryRow("SELECT count(*) FROM "+from+where, args...).Scan(&n); err != nil {
							return nil, err
						}
					}
					if prefix {
						prefixes[a.raw] = n - terms[a.raw]
					} else {
						terms[a.raw] = n
					}
				}
			}
		}
		result["term_counts"], result["prefix_hits"] = terms, prefixes
	}
	return result, nil
}

func (r reader) context(id string, i, radius int, budget *int) ([]object, error) {
	first := max(0, i-radius)
	rows, err := r.db.Query("SELECT m.role,m.text,a.action_key FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id WHERE m.session_id=? ORDER BY m.sort_pos,m.item_key LIMIT ? OFFSET ?", id, i+radius-first+1, first)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var around []object
	for j := first; *budget > 0 && rows.Next(); j++ {
		if j == i {
			continue
		}
		var role, text string
		var key *string
		if err := rows.Scan(&role, &text, &key); err != nil {
			return nil, err
		}
		runes := []rune(text)
		runes = runes[:min(len(runes), *budget)]
		around = append(around, object{"i": j, "role": role, "text": string(runes)})
		r.identify(around[len(around)-1], role, key)
		*budget -= len(runes)
	}
	return around, rows.Err()
}

func sliceIndex(p *int64, n, def int64) int64 {
	if p == nil {
		return def
	}
	v := *p
	if v < 0 {
		v += n
	}
	return min(n, max(int64(0), v))
}

func (r reader) read(q core.HistoryQueryReadSession) (object, error) {
	id, err := r.resolve(q.SessionID)
	if err != nil {
		return nil, err
	}
	f := filter{sql: " WHERE m.session_id=?", args: []any{id}}
	f.role(q.Role)
	var n int64
	if err := r.db.QueryRow("SELECT count(*) FROM history_messages m"+f.sql, f.args...).Scan(&n); err != nil {
		return nil, err
	}
	lo := sliceIndex(q.SliceBegin, n, 0)
	hi := max(lo, sliceIndex(q.SliceEnd, n, n))
	limit := hi - lo
	// The default page size applies from either end. Only explicit
	// slice bounds restrict how far a continuation can go.
	legacy := q.SliceBegin == nil && q.SliceEnd == nil && !q.Aggregate
	if q.DefaultReadSlice() {
		legacy = false
		limit = min(limit, int64(core.PageDefault()))
	}
	result := object{"session_id": id, "total_messages": n, "slice_begin": lo, "slice_end": hi}
	if legacy {
		result, lo, hi, err = r.legacyWindow(id, q, n)
		if err != nil {
			return nil, err
		}
		limit = int64(min(max(q.Limit, 1), 100))
	} else if q.Offset > 0 && hi-lo != 1 {
		return nil, errors.New("offset requires a single message slice")
	}
	if q.Aggregate {
		return r.aggregate(result, f, id, lo, hi, n)
	}
	tail := q.Tail || q.Before != nil
	order, skip := " ORDER BY m.sort_pos,m.item_key", lo
	if tail {
		order, skip = " ORDER BY m.sort_pos DESC,m.item_key DESC", n-hi
	}
	index := "NULL::bigint"
	if q.Role != nil {
		index = originalIndex
	}
	ids, err := r.messageIDs("SELECT m.id FROM history_messages m"+f.sql+order+" LIMIT ? OFFSET ?", append(f.args, min(hi-lo, limit+1), skip)...)
	if err != nil {
		return nil, err
	}
	messages := []object{}
	budget := textBudget(q.MaxChars)
	skim := q.MaxMessageChars != nil && *q.MaxMessageChars != 0
	remaining := core.MaxResponseBytes
	for at, mid := range ids {
		k := int64(at)
		i := lo + k
		if tail {
			i = hi - k - 1
		}
		var role, text string
		var created, original *int64
		if err := r.db.QueryRow("SELECT m.role,m.text,m.created_at_ms,"+index+" FROM history_messages m WHERE m.id=?", mid).Scan(&role, &text, &created, &original); err != nil {
			return nil, err
		}
		citation := i
		if original != nil {
			citation = *original
		}
		runes := []rune(text)
		offset := uint64(0)
		if k == 0 && (!legacy || uint64(citation) == q.Start) {
			offset = q.Offset
		}
		if offset > uint64(len(runes)) {
			return nil, errors.New("message offset out of range")
		}
		wanted := len(runes) - int(offset)
		if skim {
			wanted = int(min(uint64(wanted), *q.MaxMessageChars))
		}
		take := min(wanted, budget)
		end := int(offset) + take
		truncated := end < len(runes)
		message := object{"i": citation, "role": role, "text": string(runes[offset:end]), "created_at_ms": created, "text_chars": len(runes), "offset": offset, "truncated": truncated}
		if truncated {
			message["next_offset"] = end
		}
		size, err := json.Marshal(message)
		if err != nil {
			return nil, err
		}
		// Pack whole excerpts except for a single oversize message or a
		// legacy forward read, whose next cursor can continue mid-message.
		if k == limit || remaining < len(size)+1024 || k > 0 && (budget == 0 || take < wanted && (!legacy || tail || skim)) {
			if legacy {
				if !tail {
					result["next"] = object{"start": citation, "offset": 0}
				}
			} else if tail {
				result["earlier"] = object{"slice_begin": lo, "slice_end": i + 1, "tail": true}
			} else {
				result["next"] = object{"slice_begin": i, "slice_end": hi, "tail": false}
			}
			break
		}
		messages = append(messages, message)
		remaining -= len(size) + 1
		budget -= take
		// A per-message preview is complete at its own cap. Only the
		// total page budget can force a continuation inside the excerpt.
		if !truncated || skim && (take == wanted || legacy) {
			continue
		}
		if legacy {
			next := object{"start": citation, "offset": end}
			if tail {
				next["limit"] = 1
			}
			result["next"] = next
		} else {
			result["next"] = object{"slice_begin": i, "slice_end": i + 1, "offset": end}
			if tail && i > lo {
				result["earlier"] = object{"slice_begin": lo, "slice_end": i, "tail": true}
			}
			if !tail && i+1 < hi {
				result["following"] = object{"slice_begin": i + 1, "slice_end": hi, "tail": false}
			}
		}
		break
	}
	if tail {
		slices.Reverse(messages)
	}
	result["messages"] = messages
	if legacy && len(messages) > 0 && (lo > 0 || tail && hi > int64(len(messages))) {
		result["earlier"] = object{"before": messages[0]["i"]}
	}
	return result, nil
}

// messageIDs reads the order of a page first. Its messages follow one by one,
// because a page ends where its budget does and a connection sends the rest
// of a result that nobody reads.
func (r reader) messageIDs(query string, args ...any) ([]int64, error) {
	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

const originalIndex = `(SELECT count(*) FROM history_messages n WHERE n.session_id=m.session_id AND (n.sort_pos,n.item_key)<(m.sort_pos,m.item_key))`

func (r reader) aggregate(result object, f filter, id string, lo, hi, n int64) (object, error) {
	rows, err := r.db.Query(`SELECT m.role,a.tool_name,a.action_key,a.is_error,a.duration_ms,a.command_preview,a.exit_code,a.error_snippet FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id`+f.sql+" ORDER BY m.sort_pos,m.item_key LIMIT ? OFFSET ?", append(f.args, hi-lo, lo)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type stats struct {
		Calls    int    `json:"calls"`
		Failed   int    `json:"failed"`
		Measured int    `json:"measured"`
		Duration uint64 `json:"duration_ms"`
	}
	counts := map[string]int{}
	tools := map[string]*stats{}
	failures, slow := []object{}, []object{}
	failed := 0
	for i := lo; rows.Next(); i++ {
		var role string
		var name, key, preview, snippet *string
		var bad *bool
		var duration, exit *int64
		if err := rows.Scan(&role, &name, &key, &bad, &duration, &preview, &exit, &snippet); err != nil {
			return nil, err
		}
		counts[role]++
		if name == nil {
			continue
		}
		if tools[*name] == nil {
			tools[*name] = &stats{}
		}
		t := tools[*name]
		t.Calls++
		sample := object{"action_id": *key, "i": i, "tool_name": *name, "command_preview": preview, "exit_code": exit, "error_snippet": snippet}
		if *bad {
			t.Failed++
			failed++
			if len(failures) < 5 {
				failures = append(failures, sample)
			}
		}
		if duration != nil && *duration >= 0 {
			t.Measured++
			t.Duration += uint64(*duration)
			sample["duration_ms"] = *duration
			pos := 0
			for pos < len(slow) && slow[pos]["duration_ms"].(int64) >= *duration {
				pos++
			}
			if pos < 5 {
				slow = slices.Insert(slow, pos, sample)
				slow = slow[:min(len(slow), 5)]
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result["message_counts"], result["tools"], result["failed_actions"], result["failures"], result["slowest"] = counts, tools, failed, failures, slow
	if lo == 0 && hi == n {
		tree, err := store.UsageTreeIn(r.ctx, r.db.Queryer, id, r.pricing)
		if err != nil {
			return nil, err
		}
		if tree != nil {
			for _, member := range tree.Sessions {
				if member.SessionID == id {
					result["session_total_usage"] = object{"root_usage": member.Summary, "tree_usage": tree.Summary, "subagent_count": len(tree.Sessions) - 1}
					break
				}
			}
		}
	}
	return result, nil
}
