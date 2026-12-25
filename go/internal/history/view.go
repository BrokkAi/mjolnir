package history

import (
	"context"
	"database/sql"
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

func wikiRows(q store.Queryer, query string, limit int, hasSession func(string) bool, live, active map[string]struct{}, includeToolMatches, userOnly, recent bool, tab client.WikiSearchTab, scope NativeScope) ([]client.WikiRow, error) {
	out := []client.WikiRow{}
	var f filter
	join, hit, order := "", "NULL", ""
	match, ok := compileFTSMatch(parseQuery(query).groups)
	if ok {
		role := "m.role<>'tool'"
		if includeToolMatches {
			role = "1"
		}
		if userOnly {
			role = "m.role='user'"
		}
		// SQLite takes m.id from the row with the minimum rank. Only render
		// snippets for rows that pass the tab and visibility checks below.
		join = ` LEFT JOIN (SELECT m.session_id,m.id,min(rank) AS best
 FROM history_messages_fts JOIN history_messages m ON m.id=history_messages_fts.rowid
 WHERE history_messages_fts MATCH ? AND ` + role + ` GROUP BY m.session_id) h ON h.session_id=s.session_id`
		hit = "h.id"
		f.args = append(f.args, match)
		if !recent {
			order = "h.best NULLS LAST,"
		}
	}
	if query != "" && userOnly {
		f.add(hit + " IS NOT NULL")
	} else if query != "" {
		const sessionPos = "instr(lower(s.session_id),:term)"
		const nativePos = "instr(lower(s.native_id),:term)"
		f.add("(instr(lower(s.title),:term) OR instr(lower(s.project),:term) OR "+sessionPos+" OR "+nativePos+" OR "+hit+" IS NOT NULL)", sql.Named("term", core.ASCIILowercase(query)))
		// In either sort mode, rank exact IDs before prefixes and prefixes before mentions.
		order = `CASE WHEN s.session_id=:term COLLATE NOCASE THEN 0
 WHEN s.native_id=:term COLLATE NOCASE THEN 1
 WHEN ` + sessionPos + "=1 OR " + nativePos + "=1 THEN 2 ELSE 3 END," + order
	}
	rows, err := q.Query(`SELECT s.session_id,tool,title,project,source_key,started_at_ms,ended_at_ms,archived_at_ms IS NOT NULL,
 nullif(native_id,''),nullif(harness,''),nullif(profile,''),nullif(target,''),
 (SELECT count(*) FROM history_messages m WHERE m.session_id=s.session_id),
 (SELECT substr(text,1,200) FROM history_messages m WHERE m.session_id=s.session_id AND role='user' ORDER BY sort_pos,item_key LIMIT 1),`+hit+`
 FROM `+sessions+join+` WHERE EXISTS (SELECT 1 FROM history_messages m WHERE m.session_id=s.session_id)`+f.sql+" ORDER BY "+order+"s.ended_at_ms DESC,s.started_at_ms DESC,s.session_id", f.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row client.WikiRow
		var path string
		var start, end, messageID *int64
		if err := rows.Scan(&row.ID, &row.Tool, &row.Title, &row.Project, &path, &start, &end, &row.Archived, &row.NativeID, &row.Harness, &row.Profile, &row.Target, &row.Msgs, &row.Preview, &messageID); err != nil {
			return nil, err
		}
		row.Started, row.Ended = stamp(start), stamp(end)
		// Native titles and every message are stored as written; the
		// browser and the dashboard draw these fields as served.
		row.Title = core.SanitizeTerminalText(row.Title)
		row.Preview = drawnOptional(row.Preview)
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
			if err := q.QueryRow(`SELECT snippet(history_messages_fts,0,'','','…',20)
 FROM history_messages_fts WHERE rowid=? AND history_messages_fts MATCH ?`, *messageID, match).Scan(&row.Snippet); err != nil {
				return nil, err
			}
			row.Snippet = drawnOptional(row.Snippet)
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (s NativeScope) canImport(key core.NativeIdentity, path, project string) bool {
	if s.Importable != nil {
		return s.Importable[key]
	}
	// GET clients can join only the six harnesses their resolver knows.
	switch key.Harness {
	case core.HarnessKindMuse, core.HarnessKindMuseNative, core.HarnessKindDsh, core.HarnessKindMcode,
		core.HarnessKindCopilot, core.HarnessKindVibe:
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
	match, ok := compileFTSMatch(parseQuery(query).groups)
	if !ok {
		return out, nil
	}
	err := store.WithHistoryReadTx(context.Background(), func(q store.Queryer) error {
		rows, err := q.Query(`SELECT m.session_id,max(m.role='user') FROM history_messages_fts JOIN history_messages m ON m.id=history_messages_fts.rowid
 WHERE history_messages_fts MATCH ? AND m.role IN ('user','assistant') GROUP BY m.session_id`, match)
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
		return q.QueryRow(`SELECT tool,source_key,nullif(profile,''),nullif(target,''),harness,title,project,NOT EXISTS(SELECT 1 FROM history_messages WHERE session_id=?1 AND role='user') FROM `+sessions+` WHERE session_id=?1`, id).Scan(&info.Tool, &info.Path, &info.ProfileID, &info.TargetTemplateID, &h, &info.Title, &info.Project, &info.NothingToRestore)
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
	if err := q.QueryRow("SELECT tool,source_key,title,project,started_at_ms FROM "+sessions+" WHERE session_id=?", id).Scan(&s.Tool, &s.Path, &s.Title, &s.Project, &start); err != nil {
		return nil, err
	}
	if start != nil {
		t := time.UnixMilli(*start)
		s.Started = &t
	}
	rows, err := q.Query("SELECT role,text,created_at_ms FROM history_messages WHERE session_id=? ORDER BY sort_pos,item_key", id)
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
	rows, err := q.Query("SELECT id,role,text FROM history_messages WHERE session_id=? ORDER BY sort_pos,item_key", id)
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
	if fts, ok := compileFTSMatch(parseQuery(query).groups); ok && len(messages) > 0 {
		var low, high sql.NullInt64
		if err := conn.QueryRow("SELECT MIN(id), MAX(id) FROM history_messages WHERE session_id = ?1", id).Scan(&low, &high); err != nil {
			return client.WikiHitTranscript{}, err
		}
		if !low.Valid {
			return client.WikiHitTranscript{Blocks: []client.WikiHitBlock{}, OmittedAfter: len(messages)}, nil
		}
		highlights, err := highlightedMessages(conn, fts, low.Int64, high.Int64, id, userOnly)
		if err != nil {
			return client.WikiHitTranscript{}, err
		}
		for _, highlighted := range highlights {
			i, known := indices[highlighted.id]
			if !known {
				return client.WikiHitTranscript{}, fmt.Errorf("indexed message %d is not one of the session's messages", highlighted.id)
			}
			// Redact before removing highlight markers so offsets always refer to served text.
			marked := nativeparser.Redact(highlighted.marked)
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
	// The browser and the dashboard draw these blocks as served, so serve
	// each message's drawn text and move its highlights with it. A match
	// that only fell inside an escape sequence highlights nothing, and its
	// message no longer counts as a match.
	drawn := make([]string, len(messages))
	for _, message := range messages {
		found := spans[message.i]
		var moved [][2]int
		drawn[message.i], moved = drawnText(message.text, found)
		switch {
		case len(found) == 0:
		case len(moved) == 0:
			delete(spans, message.i)
		default:
			spans[message.i] = moved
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
		text, hits, truncated := excerpt(drawn[message.i], spans[message.i], perMessageChars)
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

// highlightedMessage is one matching message with its highlight markers.
type highlightedMessage struct {
	id     int64
	marked string
}

// highlightedMessages is the conversational messages of one session that fts
// matches, between the message ids low and high, with FTS5's highlight
// markers (U+0002 and U+0003) around each match.
func highlightedMessages(conn store.Queryer, fts string, low, high int64, sessionID string, userOnly bool) ([]highlightedMessage, error) {
	// Anchor roles only: context messages around a user anchor may still be
	// any role, because blocks are built from the whole message list.
	statement, err := conn.Prepare("SELECT m.id, highlight(history_messages_fts, 0, char(2), char(3)) FROM history_messages_fts CROSS JOIN history_messages m ON m.id = history_messages_fts.rowid WHERE history_messages_fts MATCH ?1 AND history_messages_fts.rowid BETWEEN ?2 AND ?3 AND m.session_id = ?4 AND m.role IN ('user', 'assistant') AND (?5 = 0 OR m.role = 'user')")
	if err != nil {
		return nil, err
	}
	defer statement.Close()
	rows, err := statement.Query(fts, low, high, sessionID, userOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var highlights []highlightedMessage
	for rows.Next() {
		var row highlightedMessage
		if err := rows.Scan(&row.id, &row.marked); err != nil {
			return nil, err
		}
		highlights = append(highlights, row)
	}
	return highlights, rows.Err()
}

// drawnOptional is text as SanitizeTerminalText draws it, or nil.
func drawnOptional(text *string) *string {
	if text == nil {
		return nil
	}
	drawn := core.SanitizeTerminalText(*text)
	return &drawn
}

// drawnText is text as SanitizeTerminalText draws it, with each byte range of
// hits moved onto the drawn text. A range that covered only removed bytes is
// dropped.
func drawnText(text string, hits [][2]int) (string, [][2]int) {
	sanitized, offsets := core.SanitizeTerminalTextMapped(text)
	var moved [][2]int
	for _, hit := range hits {
		if start, end := offsets[hit[0]], offsets[hit[1]]; start < end {
			moved = append(moved, [2]int{start, end})
		}
	}
	return sanitized, moved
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
