package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const MaxWikiLimit = 200
const DefaultWikiLimit = 50

func stamp(ms *int64) *string {
	if ms == nil {
		return nil
	}
	s := time.UnixMilli(*ms).UTC().Format(time.RFC3339Nano)
	return &s
}

type NativeScope struct {
	Adopted            map[core.NativeIdentity]struct{}
	Importable         map[core.NativeIdentity]bool // nil for dashboards that do not send a listing
	LocalCheckoutRoots []string
}

func QueryRows(ctx context.Context, query string, limit int, hasSession func(string) bool, live, active map[string]struct{}, includeToolMatches, userOnly, recent bool, tab client.WikiSearchTab, scope NativeScope) ([]client.WikiRow, error) {
	var out []client.WikiRow
	err := store.WithHistoryReadTx(ctx, func(q store.Queryer) error {
		var err error
		out, err = wikiRows(q, query, limit, hasSession, live, active, includeToolMatches, userOnly, recent, tab, scope)
		return err
	})
	return out, err
}

func wikiRows(tx store.Queryer, query string, limit int, hasSession func(string) bool, live, active map[string]struct{}, includeToolMatches, userOnly, recent bool, tab client.WikiSearchTab, scope NativeScope) ([]client.WikiRow, error) {
	out := []client.WikiRow{}
	var f filter
	join, hit, order := "", "NULL::bigint", ""
	match, ok := compileMatch(parseQuery(query).groups)
	if ok {
		role := "m.role<>'tool'"
		if includeToolMatches {
			role = "true"
		}
		if userOnly {
			role = "m.role='user'"
		}
		// The best message of each session. Only render snippets for rows
		// that pass the tab and visibility checks below.
		where, args := match.where("m.id")
		join = ` LEFT JOIN (SELECT DISTINCT ON (m.session_id) m.session_id,m.id,ts_rank(w.words,?::tsquery,1) AS best
 FROM history_messages m JOIN history_message_words w ON w.message_id=m.id
 WHERE ` + where + ` AND w.words @@ ?::tsquery AND ` + role + ` ORDER BY m.session_id,best DESC,m.id) h ON h.session_id=s.session_id`
		hit = "h.id"
		f.args = append(append(append(f.args, match.all()), args...), match.anyWord())
		if !recent {
			order = "h.best DESC NULLS LAST,"
		}
	}
	var rank []any
	if query != "" && userOnly {
		f.add(hit + " IS NOT NULL")
	} else if query != "" {
		term := core.ASCIILowercase(query)
		const inSession = "strpos(lower(s.session_id),?)"
		const inNative = "strpos(lower(s.native_id),?)"
		f.add("(strpos(lower(s.title),?)>0 OR strpos(lower(s.project),?)>0 OR "+inSession+">0 OR "+inNative+">0 OR "+hit+" IS NOT NULL)", term, term, term, term)
		// In either sort mode, rank exact IDs before prefixes and prefixes before mentions.
		order = `CASE WHEN lower(s.session_id)=? THEN 0
 WHEN lower(s.native_id)=? THEN 1
 WHEN ` + inSession + "=1 OR " + inNative + "=1 THEN 2 ELSE 3 END," + order
		rank = []any{term, term, term, term}
	}
	q := questionMarks{tx}
	rows, err := q.Query(`SELECT s.session_id,tool,title,project,source_key,started_at_ms,ended_at_ms,archived_at_ms IS NOT NULL,
 nullif(native_id,''),nullif(harness,''),nullif(profile,''),nullif(target,''),`+hit+`
 FROM `+sessions+join+` WHERE EXISTS (SELECT 1 FROM history_messages m WHERE m.session_id=s.session_id)`+f.sql+" ORDER BY "+order+"s.ended_at_ms DESC NULLS LAST,s.started_at_ms DESC NULLS LAST,s.session_id", append(f.args, rank...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// The messages that rows matched by, for their snippets.
	hits := map[int64]int{}
	shown := map[string]int{}
	for len(out) < limit && rows.Next() {
		var row client.WikiRow
		var path string
		var start, end, messageID *int64
		if err := rows.Scan(&row.ID, &row.Tool, &row.Title, &row.Project, &path, &start, &end, &row.Archived, &row.NativeID, &row.Harness, &row.Profile, &row.Target, &messageID); err != nil {
			return nil, err
		}
		row.Started, row.Ended = stamp(start), stamp(end)
		_, held := live[row.ID]
		_, running := active[row.ID]
		if row.Tool == mjolnirTool && hasSession != nil && hasSession(row.ID) {
			row.HelSessionID = &row.ID
			held = true
		}
		if row.Tool != mjolnirTool {
			h, n, ok := nativeparser.ResolveWikiNative(row.Tool, path, row.NativeID, row.Harness)
			key := core.NativeIdentityKey(h, n)
			if _, taken := scope.Adopted[key]; taken && ok && !row.Archived {
				continue
			}
			if tab == client.WikiSearchTabImport && (!ok || !scope.canImport(key, path, row.Project)) {
				continue
			}
		}
		switch tab {
		case client.WikiSearchTabSuspended:
			if !held || running {
				continue
			}
		case client.WikiSearchTabArchived:
			if !row.Archived {
				continue
			}
		case client.WikiSearchTabImport:
			if row.Tool == mjolnirTool || row.Archived {
				continue
			}
		}
		if messageID != nil {
			hits[*messageID] = len(out)
		}
		shown[row.ID] = len(out)
		out = append(out, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if err := eachOf(q, `SELECT s.value,(SELECT count(*) FROM history_messages m WHERE m.session_id=s.value),
 (SELECT left(text,200) FROM history_messages m WHERE m.session_id=s.value AND role='user' ORDER BY sort_pos,item_key LIMIT 1)
 FROM jsonb_array_elements_text(?::jsonb) s(value)`, slices.Collect(maps.Keys(shown)), func(rows *sql.Rows) error {
		var id string
		var messages int64
		var preview *string
		if err := rows.Scan(&id, &messages, &preview); err != nil {
			return err
		}
		out[shown[id]].Msgs, out[shown[id]].Preview = messages, preview
		return nil
	}); err != nil {
		return nil, err
	}
	err = eachOf(q, "SELECT id,text FROM history_messages WHERE id IN (SELECT value::bigint FROM jsonb_array_elements_text(?::jsonb) d(value))", slices.Collect(maps.Keys(hits)), func(rows *sql.Rows) error {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return err
		}
		snippet := match.snippet(text)
		out[hits[id]].Snippet = &snippet
		return nil
	})
	return out, err
}

// eachOf runs query with ids as a JSON array and scans every row.
func eachOf[T any](q questionMarks, query string, ids []T, scan func(*sql.Rows) error) error {
	if len(ids) == 0 {
		return nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := q.Query(query, string(list))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s NativeScope) canImport(key core.NativeIdentity, path, project string) bool {
	if s.Importable != nil {
		return s.Importable[key]
	}
	// GET clients can join only the six harnesses their resolver knows.
	switch key.Harness {
	case core.HarnessKindMuse, core.HarnessKindMuseNative, core.HarnessKindDsh, core.HarnessKindMcode,
		core.HarnessKindCopilot:
		return false
	case core.HarnessKindClaude, core.HarnessKindCodex, core.HarnessKindOpenCode, core.HarnessKindGrok, core.HarnessKindKimi, core.HarnessKindAntigravity:
		return mjimport.NativeSourceImportIssue(key.Harness, path) == nil && !slices.ContainsFunc(s.LocalCheckoutRoots, func(root string) bool {
			return core.PathStartsWith(project, root)
		})
	}
	return false
}

func SessionTextMatches(query string, live map[string]struct{}, userOnly bool) ([]client.SessionTextMatch, error) {
	out := []client.SessionTextMatch{}
	match, ok := compileMatch(parseQuery(query).groups)
	if !ok {
		return out, nil
	}
	err := store.WithHistoryReadTx(context.Background(), func(tx store.Queryer) error {
		where, args := match.where("m.id")
		rows, err := questionMarks{tx}.Query(`SELECT m.session_id,bool_or(m.role='user') FROM history_messages m
 WHERE `+where+` AND m.role IN ('user','assistant') GROUP BY m.session_id`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var user bool
			if err := rows.Scan(&id, &user); err != nil {
				return err
			}
			if _, ok := live[id]; !ok || userOnly && !user {
				continue
			}
			kind := client.SessionTextMatchKindAgent
			if user {
				kind = client.SessionTextMatchKindUser
			}
			out = append(out, client.SessionTextMatch{SessionID: id, Kind: kind})
		}
		return rows.Err()
	})
	return out, err
}

func WikiSession(id string, known func(string) bool) (*client.WikiSessionInfo, error) {
	info := client.WikiSessionInfo{WikiID: id, Status: client.WikiSessionStatusNative}
	var h string
	err := store.WithHistoryReadTx(context.Background(), func(q store.Queryer) error {
		return q.QueryRow(`SELECT tool,source_key,nullif(profile,''),nullif(target,''),harness,title,project,NOT EXISTS(SELECT 1 FROM history_messages WHERE session_id=$1 AND role='user') FROM `+sessions+` WHERE session_id=$1`, id).Scan(&info.Tool, &info.Path, &info.ProfileID, &info.TargetTemplateID, &h, &info.Title, &info.Project, &info.NothingToRestore)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if kind, err := core.ParseHarnessKind(h); err == nil {
		info.Harness = &kind
	}
	if info.Tool == mjolnirTool {
		info.MjolnirSessionID = &id
		info.Status = client.WikiSessionStatusArchived
		if known(id) {
			info.Status = client.WikiSessionStatusMine
			info.NothingToRestore = false
		}
	}
	return &info, nil
}

func loadSession(id string) (*nativeparser.Session, error) {
	var s *nativeparser.Session
	err := store.WithHistoryReadTx(context.Background(), func(q store.Queryer) error {
		var err error
		s, err = readSession(q, id)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

func readSession(q store.Queryer, id string) (*nativeparser.Session, error) {
	s := &nativeparser.Session{ID: id}
	var start *int64
	if err := q.QueryRow("SELECT tool,source_key,title,project,started_at_ms FROM "+sessions+" WHERE session_id=$1", id).Scan(&s.Tool, &s.Path, &s.Title, &s.Project, &start); err != nil {
		return nil, err
	}
	if start != nil {
		t := time.UnixMilli(*start)
		s.Started = &t
	}
	rows, err := q.Query("SELECT role,text,created_at_ms FROM history_messages WHERE session_id=$1 ORDER BY sort_pos,item_key", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m nativeparser.Message
		var at *int64
		if err := rows.Scan(&m.Role, &m.Text, &at); err != nil {
			return nil, err
		}
		if at != nil {
			t := time.UnixMilli(*at)
			m.Ts = &t
		}
		s.Messages = append(s.Messages, m)
	}
	return s, rows.Err()
}

func Brief(id string, maxChars int) (string, bool, error) {
	s, err := loadSession(id)
	if err != nil || s == nil {
		return "", false, err
	}
	return nativeparser.BriefMarkdown(s, maxChars, false), true, nil
}
func LoadArchivedSession(id string) (*ArchivedSession, error) {
	session, err := loadSession(id)
	if session == nil || err != nil {
		return nil, err
	}
	snapshot, err := snapshotOf(session)
	if err != nil {
		return nil, err
	}
	a := &ArchivedSession{Title: session.Title, Snapshot: snapshot}
	if dir, ok := projectDirectoryOf(session.Project); ok {
		a.ProjectDirectory = &dir
	}
	return a, nil
}
func TranscriptHits(id, query string, contextMessages, perMessageChars int, userOnly bool) (*client.WikiHitTranscript, error) {
	var result *client.WikiHitTranscript
	err := store.WithHistoryReadTx(context.Background(), func(q store.Queryer) error {
		view, err := ftsHitTranscript(q, id, query, contextMessages, perMessageChars, userOnly)
		if err == nil {
			result = &view
		}
		return err
	})
	return result, err
}

type indexedMessage struct {
	id         int64
	i          int
	role, text string
}

func indexedMessagesLoad(q store.Queryer, id string) ([]indexedMessage, error) {
	rows, err := q.Query("SELECT id,role,text FROM history_messages WHERE session_id=$1 ORDER BY sort_pos,item_key", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indexedMessage
	for rows.Next() {
		m := indexedMessage{i: len(out)}
		if err := rows.Scan(&m.id, &m.role, &m.text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func ftsHitTranscript(conn store.Queryer, id string, query string, contextMessages int, perMessageChars int, userOnly bool) (client.WikiHitTranscript, error) {
	messages, err := indexedMessagesLoad(conn, id)
	if err != nil {
		return client.WikiHitTranscript{}, err
	}
	indices := make(map[int64]int, len(messages))
	for _, message := range messages {
		indices[message.id] = message.i
	}
	spans := map[int][][2]int{}
	if match, ok := compileMatch(parseQuery(query).groups); ok && len(messages) > 0 {
		matching, err := matchingMessages(conn, match, id, userOnly)
		if err != nil {
			return client.WikiHitTranscript{}, err
		}
		for _, hit := range matching {
			i, known := indices[hit]
			if !known {
				return client.WikiHitTranscript{}, fmt.Errorf("indexed message %d is not one of the session's messages", hit)
			}
			// Redact before removing highlight markers so offsets always refer to served text.
			marked := nativeparser.Redact(match.marked(messages[i].text, "\u0002", "\u0003"))
			var text strings.Builder
			start := -1
			var ranges [][2]int
			for _, character := range marked {
				switch character {
				case '\u0002':
					start = text.Len()
				case '\u0003':
					if start >= 0 {
						ranges = append(ranges, [2]int{start, text.Len()})
						start = -1
					}
				default:
					text.WriteRune(character)
				}
			}
			// Markers can interfere with credential recognition. Never serve or map a different redaction.
			if i < len(messages) && messages[i].text == text.String() {
				spans[i] = ranges
			} else {
				spans[i] = nil
			}
		}
	}
	spanKeys := slices.Sorted(maps.Keys(spans))
	blocks := []client.WikiHitBlock{}
	previous := -1
	for _, message := range messages {
		lowest := max(message.i-contextMessages, 0)
		highest := math.MaxInt
		if contextMessages <= math.MaxInt-message.i {
			highest = message.i + contextMessages
		}
		at := sort.SearchInts(spanKeys, lowest)
		if at == len(spanKeys) || spanKeys[at] > highest {
			continue
		}
		text, hits, truncated := excerpt(message.text, spans[message.i], perMessageChars)
		if hits == nil {
			hits = [][2]int{}
		}
		omittedBefore := message.i
		if previous >= 0 {
			omittedBefore = message.i - previous - 1
		}
		blocks = append(blocks, client.WikiHitBlock{
			Role:          message.role,
			Text:          text,
			Hits:          hits,
			Truncated:     truncated,
			OmittedBefore: omittedBefore,
		})
		previous = message.i
	}
	omittedAfter := len(messages)
	if previous >= 0 {
		omittedAfter = len(messages) - previous - 1
	}
	return client.WikiHitTranscript{Blocks: blocks, OmittedAfter: omittedAfter}, nil
}

// matchingMessages is the conversational messages of one session that match.
// Anchor roles only: context messages around a user anchor may still be any
// role, because blocks are built from the whole message list.
func matchingMessages(tx store.Queryer, match textMatch, sessionID string, userOnly bool) ([]int64, error) {
	where, args := match.where("m.id")
	roles := "m.role IN ('user','assistant')"
	if userOnly {
		roles = "m.role='user'"
	}
	rows, err := questionMarks{tx}.Query("SELECT m.id FROM history_messages m WHERE "+where+" AND m.session_id=? AND "+roles, append(args, sessionID)...)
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
func excerpt(text string, hits [][2]int, chars int) (string, [][2]int, bool) {
	total := utf8.RuneCountInString(text)
	if chars == 0 || total <= chars {
		return text, append([][2]int{}, hits...), false
	}
	first := 0
	if len(hits) > 0 {
		first = utf8.RuneCountInString(text[:hits[0][0]])
	}
	windowStart := min(max(first-chars/4, 0), total-chars)
	begin := byteOfChar(text, windowStart)
	end := byteOfChar(text, windowStart+chars)
	kept := [][2]int{}
	for _, hit := range hits {
		start := max(hit[0], begin)
		stop := min(hit[1], end)
		if start < stop {
			kept = append(kept, [2]int{start - begin, stop - begin})
		}
	}
	return text[begin:end], kept, true
}

// byteOfChar is the byte offset of character charIndex in text, or its
// length past the end.
func byteOfChar(text string, charIndex int) int {
	index := 0
	for offset := range text {
		if index == charIndex {
			return offset
		}
		index++
	}
	return len(text)
}
