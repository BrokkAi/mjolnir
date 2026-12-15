// Port of brokk-sessionwiki 0.34.30 src/index.rs (the query half: SessionRow,
// native_id_of, recent, search_with_roles, resolve, session_from_index).

package brokksessionwiki

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SessionRow is one indexed session as row queries return it.
type SessionRow struct {
	SessionID string
	Tool      string
	// Path is the native session file path (or store key). It is never
	// serialized as is; JSON carries only its NativeIDOf as `native_id`.
	Path     string
	NativeID *string
	Project  string
	Title    string
	Started  *string
	Ended    *string
	// LastActive is when the session last had a message; nil where it was
	// not read (and then left out of JSON).
	LastActive *string
	// IndexedAt is when the indexer last wrote this session's files row;
	// nil where it was not read or is unknown (a row written before the
	// column existed). MarshalJSON does not carry it: only the history
	// responses expose it.
	IndexedAt *string
	MsgCount  int64
	Kind      string
	Preview   *string
	Summary   *string
	// Tags is the comma-joined user tags, serialized as a string array.
	Tags     *string
	Archived bool
	Account  *string
}

// MarshalJSON writes the row as the crate's Serialize does: renamed fields,
// the path reduced to its native id, and tags as an array.
func (r SessionRow) MarshalJSON() ([]byte, error) {
	optional := func(value *string) any {
		if value == nil {
			return nil
		}
		return *value
	}
	var nativeID any
	if r.NativeID != nil {
		nativeID = *r.NativeID
	} else if _, id, ok := ResolveWikiNative(r.Tool, r.Path, nil, nil); ok {
		nativeID = id
	} else if id, ok := NativeIDOf(r.Path); ok {
		nativeID = id
	}
	var tags any
	if r.Tags != nil {
		split := []any{}
		for _, tag := range strings.Split(*r.Tags, ",") {
			split = append(split, tag)
		}
		tags = split
	}
	object := jsonvalue.Object{
		{Key: "id", Value: r.SessionID},
		{Key: "tool", Value: r.Tool},
		{Key: "native_id", Value: nativeID},
		{Key: "project", Value: r.Project},
		{Key: "title", Value: r.Title},
		{Key: "started", Value: optional(r.Started)},
	}
	if r.LastActive != nil {
		object = append(object, jsonvalue.Member{Key: "last_active", Value: *r.LastActive})
	}
	object = append(object,
		jsonvalue.Member{Key: "msgs", Value: r.MsgCount},
		jsonvalue.Member{Key: "kind", Value: r.Kind},
		jsonvalue.Member{Key: "preview", Value: optional(r.Preview)},
		jsonvalue.Member{Key: "summary", Value: optional(r.Summary)},
		jsonvalue.Member{Key: "tags", Value: tags},
		jsonvalue.Member{Key: "archived", Value: r.Archived},
		jsonvalue.Member{Key: "account", Value: optional(r.Account)},
	)
	return jsonvalue.Marshal(object)
}

// NativeIDOf extracts the native session UUID embedded in a session file's
// path - the id the originating tool (and a harness "tower") knows the
// session by: the Codex rollout UUID (`rollout-<ts>-<uuid>.jsonl`) or the
// Claude Code transcript UUID (`<uuid>.jsonl`, or `agent-<uuid>.jsonl` for a
// subagent). It returns the first canonical 8-4-4-4-12 UUID found in the file
// NAME, lowercased, or false when the filename carries no UUID (tools that
// key sessions differently). Scanning the file name (not the whole path)
// keeps a codex timestamp or a parent directory from being mistaken for the
// session's own id.
func NativeIDOf(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok {
		return "", false
	}
	return findUUID(name)
}

// findUUID is the first canonical UUID (8-4-4-4-12 hex with dashes) appearing
// in s, lowercased. False when there is no such substring.
func findUUID(s string) (string, bool) {
	id, ok := findUUIDLiteral(s)
	return asciiLowercase(id), ok
}

func findUUIDLiteral(s string) (string, bool) {
	for start := 0; start+36 <= len(s); start++ {
		if isUUIDBytes(s[start : start+36]) {
			return s[start : start+36], true
		}
	}
	return "", false
}

// isUUIDBytes is whether a 36-byte window is a canonical UUID: hex everywhere
// except dashes at positions 8, 13, 18, 23.
func isUUIDBytes(b string) bool {
	if len(b) != 36 {
		return false
	}
	for i := 0; i < len(b); i++ {
		switch i {
		case 8, 13, 18, 23:
			if b[i] != '-' {
				return false
			}
		default:
			if !isASCIIHexDigit(b[i]) {
				return false
			}
		}
	}
	return true
}

func isASCIIHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// asciiLowercase is str::to_ascii_lowercase.
func asciiLowercase(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// looksLikeNativePrefix is whether q could be a native-id lookup (full UUID
// or a UUID prefix), as opposed to a sessionwiki short id (always 12 hex
// chars, no dashes). A valid UUID prefix longer than its first 8-hex group
// must carry a dash (position 8 is always `-`), so a plain-hex string of 9+
// chars can only be a short id and never triggers the native scan - which
// keeps short-id resolution unchanged.
func looksLikeNativePrefix(q string) bool {
	length := len(q)
	if length < 4 || length > 36 {
		return false
	}
	for i := 0; i < length; i++ {
		if !isASCIIHexDigit(q[i]) && q[i] != '-' {
			return false
		}
	}
	// Plain hex, no dash: only a first-group prefix (<= 8 chars) can be a
	// UUID.
	return strings.Contains(q, "-") || length <= 8
}

// NativeIDPrefixQuery reports the supported native prefix spellings.
func NativeIDPrefixQuery(q string) bool {
	if looksLikeNativePrefix(q) {
		return true
	}
	if len(q) < 8 || !strings.HasPrefix(asciiLowercase(q), "ses_") {
		return false
	}
	for _, c := range q[4:] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// previewSQL is the correlated subquery for the preview column; messages.id
// preserves insertion order, which is message order.
const previewSQL = `(SELECT substr(m2.text, 1, 280) FROM messages m2
    WHERE m2.session_id = f.session_id AND m2.role = 'assistant'
    ORDER BY m2.id DESC LIMIT 1)`

const summarySQL = `(SELECT s.summary FROM summaries s WHERE s.session_id = f.session_id)`

const tagsSQL = `(SELECT group_concat(t.tag, ',') FROM tags t WHERE t.session_id = f.session_id)`

// rowScanner is what *sql.Rows provides to read one row.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanListRow reads the full session-list column set (Rust's `map_row`):
// session_id, tool, path, project, title, started, msg_count, kind, preview,
// summary, tags, archived.
func scanListRow(r rowScanner) (SessionRow, error) {
	var row SessionRow
	err := r.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started,
		&row.MsgCount, &row.Kind, &row.Preview, &row.Summary, &row.Tags, &row.Archived, &row.NativeID)
	return row, err
}

// scanResolveRow reads an id-resolution row (Rust's `map_resolve_row`): the
// resolve columns followed by summary, tags and archived.
func scanResolveRow(r rowScanner) (SessionRow, error) {
	var row SessionRow
	err := r.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started, &row.Ended,
		&row.MsgCount, &row.Kind, &row.Summary, &row.Tags, &row.Archived, &row.NativeID)
	return row, err
}

// queryRows runs query and maps every row with scan, closing the result set.
func queryRows[T any](conn store.Queryer, query string, args []any, scan func(rowScanner) (T, error)) ([]T, error) {
	rows, err := conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Recent is the most recently active indexed sessions.
func Recent(conn store.Queryer, limit int, tool, project, tag *string, includeSubagents bool) ([]SessionRow, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT session_id, tool, path, project, title, started, ended, msg_count, kind, %s, %s, %s, (archived_at IS NOT NULL), COALESCE(ended, started), %s
         FROM files f WHERE 1=1`, previewSQL, summarySQL, tagsSQL, identity)
	var args []any
	// A tag filter is an explicit ask for *those* sessions; don't hide
	// subagent hits behind the main-only default (the tag cloud counts every
	// kind, so a sub-only tag would otherwise show in the cloud but return
	// nothing here).
	if !includeSubagents && tag == nil {
		query += " AND kind = 'main'"
	}
	if tool != nil {
		query += " AND tool = ?"
		args = append(args, *tool)
	}
	if project != nil {
		query += ` AND project LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(NFC(*project))+"%")
	}
	if tag != nil {
		query += " AND EXISTS (SELECT 1 FROM tags g WHERE g.session_id = f.session_id AND g.tag = ?)"
		args = append(args, normTag(*tag)) // stored tags are normalized; match their form
	}
	// Recent means recently ACTIVE: a session resumed for weeks began long
	// ago, and ordering by its start buried it below everything begun since.
	// Both columns are UTC RFC 3339, so they order as text.
	query += fmt.Sprintf(" ORDER BY COALESCE(ended, started) DESC LIMIT %d", max(limit, 0))

	out, err := queryRows(conn, query, args, func(r rowScanner) (SessionRow, error) {
		var row SessionRow
		err := r.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started, &row.Ended,
			&row.MsgCount, &row.Kind, &row.Preview, &row.Summary, &row.Tags, &row.Archived, &row.LastActive, &row.NativeID)
		return row, err
	})
	if err != nil {
		return nil, err
	}
	annotateAccounts(out)
	return out, nil
}

// Hit is one session's best matching message for a search.
type Hit struct {
	Row     SessionRow
	Role    string
	Snippet string
}

// searchTerm is one whitespace-separated word or quoted phrase of a query.
type searchTerm struct {
	text string
}

// parseSearchTerms splits user text into whitespace-separated terms, keeping
// quoted text as one phrase. An unmatched opening quote consumes the
// remainder of the query.
func parseSearchTerms(query string) []searchTerm {
	var terms []searchTerm
	push := func(text string) {
		if strings.TrimSpace(text) != "" {
			terms = append(terms, searchTerm{text: text})
		}
	}

	chars := []rune(NFC(query))
	var current, phrase []rune
	inPhrase := false
	for i := 0; i < len(chars); i++ {
		ch := chars[i]
		switch {
		case inPhrase:
			if ch == '"' {
				if i+1 < len(chars) && chars[i+1] == '"' {
					i++
					phrase = append(phrase, '"')
				} else {
					push(string(phrase))
					phrase = nil
					inPhrase = false
				}
			} else {
				phrase = append(phrase, ch)
			}
		case ch == '"':
			if len(current) > 0 {
				push(string(current))
				current = nil
			}
			inPhrase = true
		case unicode.IsSpace(ch):
			if len(current) > 0 {
				push(string(current))
				current = nil
			}
		default:
			current = append(current, ch)
		}
	}
	if inPhrase {
		push(string(phrase))
	} else if len(current) > 0 {
		push(string(current))
	}
	return terms
}

// McpSearchGuard is an MCP query rejection, if any. Trigram would otherwise
// let a remote client trigger the bounded LIKE scan with a query made only of
// short terms; word tokenizers can handle those terms directly in FTS. The
// bool is false when the query is acceptable.
func McpSearchGuard(conn store.Queryer, query string) (string, bool, error) {
	terms := parseSearchTerms(query)
	if len(terms) == 0 {
		return "query must contain at least one search term", true, nil
	}
	spec, err := TokenizerSpec(conn)
	if err != nil {
		return "", false, err
	}
	if isTrigramTokenizer(spec) && !anyTermAtLeast(terms, 3) {
		return "trigram search requires at least one term of 3 or more characters", true, nil
	}
	return "", false, nil
}

func anyTermAtLeast(terms []searchTerm, characters int) bool {
	for _, term := range terms {
		if utf8.RuneCountInString(term.text) >= characters {
			return true
		}
	}
	return false
}

// isTrigramTokenizer is whether the first word of a tokenizer spec is
// `trigram`, ignoring ASCII case.
func isTrigramTokenizer(spec string) bool {
	words := strings.FieldsFunc(spec, unicode.IsSpace)
	return len(words) > 0 && asciiLowercase(words[0]) == "trigram"
}

// Search searches each message for every query term, then returns its best
// session hit. Terms are ANDed in one message; double quotes keep their
// contents together as a phrase. Trigram supports substring and CJK
// searches; other configured tokenizers use their own word-search behavior.
func Search(conn store.Queryer, query string, limit int, tool, project *string) ([]Hit, error) {
	return SearchWithRoles(conn, query, limit, tool, project, nil)
}

// SearchWithRoles searches messages and returns each session's best matching
// hit, optionally restricted to the supplied message roles. The role
// restriction is applied before the candidate cap and before sessions are
// grouped. roles nil matches every role; a non-nil empty list matches
// nothing.
func SearchWithRoles(conn store.Queryer, query string, limit int, tool, project *string, roles *[]Role) ([]Hit, error) {
	if roles != nil && len(*roles) == 0 {
		return nil, nil
	}
	filters := searchFilters{tool: tool, project: project, roles: roles}
	terms := parseSearchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	spec, err := TokenizerSpec(conn)
	if err != nil {
		return nil, err
	}
	trigram := isTrigramTokenizer(spec)
	if trigram && !anyTermAtLeast(terms, 3) {
		return searchLikeTerms(conn, terms, limit, filters)
	}
	var ftsTerms []searchTerm
	for _, term := range terms {
		if trigram {
			if utf8.RuneCountInString(term.text) >= 3 {
				ftsTerms = append(ftsTerms, term)
			}
			continue
		}
		// unicode61, porter, and ascii tokenize punctuation as separators. A
		// punctuation-only phrase has no FTS tokens and must not form an
		// empty MATCH phrase. Dropping it also makes an all-punctuation query
		// empty.
		if strings.IndexFunc(term.text, isRustAlphanumeric) >= 0 {
			ftsTerms = append(ftsTerms, term)
		}
	}
	if len(ftsTerms) == 0 {
		return nil, nil
	}
	return searchFTSTerms(conn, terms, ftsTerms, trigram, limit, filters)
}

// isRustAlphanumeric is char::is_alphanumeric: Alphabetic (letters, letter
// numbers, Other_Alphabetic) or Numeric (Nd, Nl, No).
func isRustAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r)
}

type searchFilters struct {
	tool    *string
	project *string
	roles   *[]Role
}

func searchFTSTerms(conn store.Queryer, terms, ftsTerms []searchTerm, trigram bool, limit int, filters searchFilters) ([]Hit, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	quoted := make([]string, len(ftsTerms))
	for i, term := range ftsTerms {
		quoted[i] = `"` + strings.ReplaceAll(term.text, `"`, `""`) + `"`
	}
	ftsQuery := strings.Join(quoted, " ")

	// snippet()/rank only work in a plain FTS5 query context, not under joins
	// or GROUP BY, so match in a subquery and attach metadata outside.
	//
	// Tradeoff: only the top 4000 matching messages by rank reach grouping.
	// A very common query can omit sessions whose matches rank below that
	// cap; narrowing the terms surfaces the long tail.
	query := `SELECT f.session_id, f.tool, f.path, f.project, f.title, f.started, f.msg_count, f.kind,
				m.role, x.snip, min(x.rank) AS best, (f.archived_at IS NOT NULL), ` + identity + `
         FROM (SELECT rowid AS mid,
                      snippet(msgs, 0, char(2), char(3), char(8230), 18) AS snip,
                      rank
               FROM msgs WHERE msgs MATCH ?`
	args := []any{ftsQuery}
	if filters.roles != nil {
		query += ` AND EXISTS (SELECT 1 FROM messages role_message
                          WHERE role_message.id = msgs.rowid AND role_message.role IN (`
		for index, role := range *filters.roles {
			if index > 0 {
				query += ", "
			}
			query += "?"
			args = append(args, role.Label())
		}
		query += "))"
	}
	query += ` ORDER BY rank LIMIT 4000) x
         JOIN messages m ON m.id = x.mid
         JOIN files f ON f.session_id = m.session_id
         WHERE 1=1`
	if trigram {
		for _, term := range terms {
			if utf8.RuneCountInString(term.text) < 3 {
				query += ` AND m.text LIKE ? ESCAPE '\'`
				args = append(args, "%"+escapeLike(term.text)+"%")
			}
		}
	}
	if filters.tool != nil {
		query += " AND f.tool = ?"
		args = append(args, *filters.tool)
	}
	if filters.project != nil {
		query += ` AND f.project LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(NFC(*filters.project))+"%")
	}
	query += fmt.Sprintf(" GROUP BY f.session_id ORDER BY best LIMIT %d", max(limit, 0))

	out, err := queryRows(conn, query, args, func(r rowScanner) (Hit, error) {
		var hit Hit
		var best any
		row := &hit.Row
		err := r.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started,
			&row.MsgCount, &row.Kind, &hit.Role, &hit.Snippet, &best, &row.Archived, &row.NativeID)
		return hit, err
	})
	if err != nil {
		return nil, err
	}
	annotateHitAccounts(out)
	return out, nil
}

// SearchLike is a substring search for terms below the trigram tokenizer's
// three-character floor. All terms must match the same messages.text row.
//
// Perf: SQLite scans messages to find matching rows, then the newest 50,000
// matches reach session grouping. A session with no match among those newest
// candidates can be missed. With trigram, the unified search dispatcher uses
// this only when every term is short; any longer term stays on FTS. Other
// tokenizer specs use FTS for short terms too. LIKE has no rank, so results
// are ordered by recency.
func SearchLike(conn store.Queryer, query string, limit int, tool, project *string) ([]Hit, error) {
	terms := parseSearchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	return searchLikeTerms(conn, terms, limit, searchFilters{tool: tool, project: project})
}

func searchLikeTerms(conn store.Queryer, terms []searchTerm, limit int, filters searchFilters) ([]Hit, error) {
	const scanCap = int64(50_000)
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}

	query := `SELECT f.session_id, f.tool, f.path, f.project, f.title, f.started, f.msg_count, f.kind,
				x.role, x.text, (f.archived_at IS NOT NULL), ` + identity + `
         FROM (SELECT m.session_id AS sid, m.role AS role, m.text AS text, m.id AS mid
               FROM messages m WHERE 1=1`
	var args []any
	if filters.roles != nil {
		query += " AND m.role IN ("
		for index, role := range *filters.roles {
			if index > 0 {
				query += ", "
			}
			query += "?"
			args = append(args, role.Label())
		}
		query += ")"
	}
	for _, term := range terms {
		query += ` AND m.text LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(term.text)+"%")
	}
	query += " ORDER BY m.id DESC LIMIT ?)"
	args = append(args, scanCap)
	query += ` x JOIN files f ON f.session_id = x.sid
         WHERE 1=1`
	if filters.tool != nil {
		query += " AND f.tool = ?"
		args = append(args, *filters.tool)
	}
	if filters.project != nil {
		query += ` AND f.project LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(NFC(*filters.project))+"%")
	}
	query += fmt.Sprintf(" GROUP BY f.session_id ORDER BY max(x.mid) DESC LIMIT %d", max(limit, 0))

	out, err := queryRows(conn, query, args, func(r rowScanner) (Hit, error) {
		var hit Hit
		var text string
		row := &hit.Row
		err := r.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started,
			&row.MsgCount, &row.Kind, &hit.Role, &text, &row.Archived, &row.NativeID)
		hit.Snippet = snippetAround(text, terms)
		return hit, err
	})
	if err != nil {
		return nil, err
	}
	annotateHitAccounts(out)
	return out, nil
}

// lowerRunes is char::to_lowercase: the full lowercase mapping, which is one
// character except for U+0130, whose mapping is two.
func lowerRunes(r rune) []rune {
	if r == 0x130 {
		return []rune{'i', 0x307}
	}
	return []rune{unicode.ToLower(r)}
}

type runeRange struct{ start, end int }

// snippetAround builds a short raw-text window around the first LIKE term,
// highlighting every term occurrence in that window. Matching folds case,
// while a character map keeps highlights aligned to the unmodified
// transcript.
func snippetAround(text string, terms []searchTerm) string {
	const window = 36
	chars := []rune(text)
	var folded []rune
	var source []runeRange
	for index, ch := range chars {
		for _, lower := range lowerRunes(ch) {
			folded = append(folded, lower)
			source = append(source, runeRange{index, index + 1})
		}
	}

	var matches []runeRange
	for _, term := range terms {
		var needle []rune
		for _, ch := range term.text {
			needle = append(needle, lowerRunes(ch)...)
		}
		if len(needle) == 0 || len(needle) > len(folded) {
			continue
		}
		for start := 0; start <= len(folded)-len(needle); start++ {
			end := start + len(needle)
			if equalRunes(folded[start:end], needle) {
				matches = append(matches, runeRange{source[start].start, source[end-1].end})
			}
		}
	}

	if len(matches) == 0 {
		return strings.ReplaceAll(string(chars[:min(window*2, len(chars))]), "\n", " ")
	}
	// min_by_key returns the first of several equally minimal elements.
	anchor := matches[0]
	for _, candidate := range matches[1:] {
		if candidate.start < anchor.start {
			anchor = candidate
		}
	}
	lo := max(anchor.start-window, 0)
	hi := min(anchor.end+window, len(chars))
	kept := matches[:0:0]
	for _, candidate := range matches {
		if candidate.start >= lo && candidate.end <= hi {
			kept = append(kept, candidate)
		}
	}
	matches = kept
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].start != matches[j].start {
			return matches[i].start < matches[j].start
		}
		return matches[i].end < matches[j].end
	})

	var ranges []runeRange
	for _, candidate := range matches {
		if n := len(ranges); n > 0 && candidate.start < ranges[n-1].end {
			ranges[n-1].end = max(ranges[n-1].end, candidate.end)
			continue
		}
		ranges = append(ranges, candidate)
	}

	var out strings.Builder
	if lo > 0 {
		out.WriteRune('…')
	}
	cursor := lo
	for _, r := range ranges {
		out.WriteString(string(chars[cursor:r.start]))
		out.WriteRune('\u0002')
		out.WriteString(string(chars[r.start:r.end]))
		out.WriteRune('\u0003')
		cursor = r.end
	}
	out.WriteString(string(chars[cursor:hi]))
	if hi < len(chars) {
		out.WriteRune('…')
	}
	return strings.ReplaceAll(out.String(), "\n", " ")
}

func equalRunes(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// escapeLike escapes LIKE metacharacters ('\' first) so an id/path fragment
// like "%" or "_" can't turn a prefix match into a wildcard that resolves
// every session.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	return strings.ReplaceAll(s, "_", `\_`)
}

// resolveCols is the SELECT column list every id-resolution query shares, in
// the order scanResolveRow reads.
const resolveCols = "session_id, tool, path, project, title, started, ended, msg_count, kind"

// ResolveMatchKind identifies how an indexed session matched an input.
type ResolveMatchKind uint8

const (
	ResolveNativePrefix ResolveMatchKind = iota + 1
	ResolveShortID
	ResolveNativeLiteral
	ResolveExactSessionID
)

type ResolveMatch struct {
	Row  SessionRow
	Kind ResolveMatchKind
}

// SelectResolveMatches keeps only the best match kind, after any visibility filter.
func SelectResolveMatches(matches []ResolveMatch) []SessionRow {
	var best ResolveMatchKind
	for _, match := range matches {
		if match.Kind > best {
			best = match.Kind
		}
	}
	var rows []SessionRow
	seen := map[string]struct{}{}
	for _, match := range matches {
		if match.Kind != best {
			continue
		}
		if _, ok := seen[match.Row.SessionID]; ok {
			continue
		}
		seen[match.Row.SessionID] = struct{}{}
		rows = append(rows, match.Row)
	}
	return rows
}

// Resolve returns every matching session and its match kind; callers can
// filter visibility before applying SelectResolveMatches.
func Resolve(conn store.Queryer, id string) ([]ResolveMatch, error) {
	if id == "" {
		return nil, nil
	}
	var matches []ResolveMatch
	short, err := resolveByShortID(conn, id)
	if err != nil {
		return nil, err
	}
	for _, row := range short {
		kind := ResolveShortID
		if row.SessionID == id {
			kind = ResolveExactSessionID
		}
		matches = append(matches, ResolveMatch{Row: row, Kind: kind})
	}
	exact, err := ResolveExactNativeID(conn, id)
	if err != nil {
		return nil, err
	}
	for _, row := range exact {
		matches = append(matches, ResolveMatch{Row: row, Kind: ResolveNativeLiteral})
	}
	pathExact, err := resolveByPathNativeExact(conn, id)
	if err != nil {
		return nil, err
	}
	for _, row := range pathExact {
		matches = append(matches, ResolveMatch{Row: row, Kind: ResolveNativeLiteral})
	}
	if NativeIDPrefixQuery(id) {
		prefix, err := resolveByNativeID(conn, id)
		if err != nil {
			return nil, err
		}
		for _, row := range prefix {
			kind := ResolveNativePrefix
			if row.NativeID == nil {
				if _, native, ok := ResolveWikiNative(row.Tool, row.Path, nil, nil); ok && native == id {
					kind = ResolveNativeLiteral
				}
			}
			matches = append(matches, ResolveMatch{Row: row, Kind: kind})
		}
	}
	return matches, nil
}

// ResolveOrdered applies the shared precedence when no visibility filter is needed.
func ResolveOrdered(conn store.Queryer, id string) ([]SessionRow, error) {
	matches, err := Resolve(conn, id)
	if err != nil {
		return nil, err
	}
	return SelectResolveMatches(matches), nil
}

// ResolveExactNativeID returns rows with the literal stored native ID.
func ResolveExactNativeID(conn store.Queryer, id string) ([]SessionRow, error) {
	if id == "" {
		return nil, nil
	}
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT %s, %s, %s, (archived_at IS NOT NULL), %s FROM files f WHERE %s = ?1 COLLATE BINARY`, resolveCols, summarySQL, tagsSQL, identity, identity)
	return queryRows(conn, query, []any{id}, scanResolveRow)
}

// resolveByPathNativeExact checks NULL-ID rows without a prefix-shape gate.
func resolveByPathNativeExact(conn store.Queryer, id string) ([]SessionRow, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT %s, %s, %s, (archived_at IS NOT NULL), %s FROM files f WHERE %s IS NULL AND path LIKE ?1 ESCAPE '\'`, resolveCols, summarySQL, tagsSQL, identity, identity)
	rows, err := queryRows(conn, query, []any{"%" + escapeLike(id) + "%"}, scanResolveRow)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(row SessionRow) bool {
		_, native, ok := ResolveWikiNative(row.Tool, row.Path, nil, nil)
		return !ok || native != id
	}), nil
}

// resolveByShortID is the prefix match on the sessionwiki short id (the
// historical `resolve`).
func resolveByShortID(conn store.Queryer, idPrefix string) ([]SessionRow, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT %s, %s, %s, (archived_at IS NOT NULL), %s
         FROM files f WHERE session_id LIKE ?1 ESCAPE '\'`, resolveCols, summarySQL, tagsSQL, identity)
	return queryRows(conn, query, []any{escapeLike(idPrefix) + "%"}, scanResolveRow)
}

// resolveByNativeID matches rows whose native id (derived from the filename)
// starts with prefix. The native id is a substring of the stored path, so a
// coarse `path LIKE '%prefix%'` yields a bounded superset which we then
// confirm per row - a planted path fragment can never satisfy the exact
// NativeIDOf check.
func resolveByNativeID(conn store.Queryer, prefix string) ([]SessionRow, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT %s, %s, %s, (archived_at IS NOT NULL), %s
         FROM files f WHERE (%s LIKE ?2 ESCAPE '\' OR (%s IS NULL AND path LIKE ?1 ESCAPE '\'))`, resolveCols, summarySQL, tagsSQL, identity, identity, identity)
	rows, err := conn.Query(query, "%"+escapeLike(prefix)+"%", escapeLike(prefix)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := asciiLowercase(prefix)
	var out []SessionRow
	for rows.Next() {
		row, err := scanResolveRow(rows)
		if err != nil {
			return nil, err
		}
		var id string
		var ok bool
		if row.NativeID != nil {
			id, ok = *row.NativeID, true
		} else {
			_, id, ok = ResolveWikiNative(row.Tool, row.Path, nil, nil)
			if !ok {
				id, ok = NativeIDOf(row.Path)
			}
		}
		if ok && strings.HasPrefix(asciiLowercase(id), want) {
			out = append(out, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SessionFromIndex reconstructs an archived or external-adapter session from
// its indexed copy. Per-message timestamps are omitted; full tool output is
// present only when the index's retention mode was `full` when that session
// was indexed.
func SessionFromIndex(conn store.Queryer, row *SessionRow) (*Session, error) {
	messages, err := queryRows(conn, "SELECT role, text, full_text FROM messages WHERE session_id = ?1 ORDER BY id",
		[]any{row.SessionID}, func(r rowScanner) (Message, error) {
			var roleText, text string
			var fullText *string
			if err := r.Scan(&roleText, &text, &fullText); err != nil {
				return Message{}, err
			}
			role := RoleTool
			switch roleText {
			case "user":
				role = RoleUser
			case "assistant":
				role = RoleAssistant
			}
			message := Message{Role: role, Text: text}
			if fullText != nil && role == RoleTool && IsCompactSummaryLine(text) {
				message.Tool = &ToolEventSummary{Summary: ToolSummary{Name: "tool", Output: fullText}}
			}
			return message, nil
		})
	if err != nil {
		return nil, err
	}

	var started *time.Time
	if row.Started != nil {
		if parsed, ok := parseTS(*row.Started); ok {
			started = &parsed
		}
	}
	var ended *time.Time
	if started != nil {
		copied := *started
		ended = &copied
	}
	return &Session{
		ID:   row.SessionID,
		Tool: row.Tool,
		// A shared-store key carries a U+001F separator in the stored path;
		// render it human-readable (`<db>#<id>`) so it never leaks into show /
		// brief / web. Real file paths never contain U+001F, so this is a
		// no-op for every other adapter.
		Path:     strings.ReplaceAll(row.Path, "\u001f", "#"),
		Project:  row.Project,
		Started:  started,
		Ended:    ended,
		Title:    row.Title,
		Subagent: row.Kind == "sub",
		Messages: messages,
	}, nil
}

// --- curation (the editable wiki layer) ---

// strToLowercase is Rust's str::to_lowercase: each character's full
// lowercase mapping, where U+0130 becomes two characters and a capital sigma
// ending a word becomes the final sigma.
func strToLowercase(text string) string {
	runes := []rune(text)
	var lowered strings.Builder
	for i, character := range runes {
		switch {
		case character == 0x130:
			lowered.WriteString("i̇")
		case character == 'Σ':
			if caseIgnorableThenCased(runes[:i], true) && !caseIgnorableThenCased(runes[i+1:], false) {
				lowered.WriteRune('ς')
			} else {
				lowered.WriteRune('σ')
			}
		default:
			lowered.WriteRune(unicode.ToLower(character))
		}
	}
	return lowered.String()
}

// caseIgnorableThenCased is whether the first character that is not
// case-ignorable is cased, looking backwards through runes when backwards.
func caseIgnorableThenCased(runes []rune, backwards bool) bool {
	for i := range runes {
		character := runes[i]
		if backwards {
			character = runes[len(runes)-1-i]
		}
		if isCaseIgnorable(character) {
			continue
		}
		return unicode.IsLower(character) || unicode.IsUpper(character) || unicode.IsTitle(character) ||
			unicode.Is(unicode.Other_Lowercase, character) || unicode.Is(unicode.Other_Uppercase, character)
	}
	return false
}

// isCaseIgnorable is the Unicode Case_Ignorable property: the Word_Break
// classes MidLetter, MidNumLet and Single_Quote, and the general categories
// Mn, Me, Cf, Lm and Sk.
func isCaseIgnorable(character rune) bool {
	switch character {
	case '\'', '.', ':', 0xB7, 0x387, 0x55F, 0x5F4, 0x2018, 0x2019, 0x2024, 0x2027, 0xFE13, 0xFE52, 0xFE55, 0xFF07, 0xFF0E, 0xFF1A:
		return true
	}
	return unicode.In(character, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

// SetSummary stores (or replaces) the cached synopsis for a session. The
// synopsis comes from the user's own LLM over the raw transcript, so it can
// echo a secret - redact before it lands in this durable table.
func SetSummary(conn store.Queryer, sessionID, summary string) error {
	_, err := conn.Exec(`INSERT OR REPLACE INTO summaries(session_id, summary, created)
         VALUES (?1, ?2, datetime('now'))`, sessionID, Redact(summary))
	return err
}

// AddTag tags a session.
func AddTag(conn store.Queryer, sessionID, tag string) error {
	// Tags are joined with ',' at read time and the JSON/web contract splits
	// on it, so a comma inside a tag would corrupt the array into two
	// elements. Reject it (and the empty tag) at the input boundary.
	tag = normTag(tag)
	if tag == "" || strings.Contains(tag, ",") {
		return errors.New("a tag must be non-empty and contain no commas")
	}
	_, err := conn.Exec("INSERT OR IGNORE INTO tags(session_id, tag) VALUES (?1, ?2)", sessionID, tag)
	return err
}

// RemoveTag removes a tag from a session and returns how many rows went.
func RemoveTag(conn store.Queryer, sessionID, tag string) (int, error) {
	result, err := conn.Exec("DELETE FROM tags WHERE session_id = ?1 AND tag = ?2", sessionID, normTag(tag))
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return int(removed), err
}

// SetNote stores (or replaces) a session's note.
func SetNote(conn store.Queryer, sessionID, note string) error {
	_, err := conn.Exec(`INSERT OR REPLACE INTO notes(session_id, note, updated)
         VALUES (?1, ?2, datetime('now'))`, sessionID, note)
	return err
}

// NoteFor is a session's note, nil when it has none. Rust turns any query
// failure into "no note" (`.ok()`); so does this.
func NoteFor(conn store.Queryer, sessionID string) (*string, error) {
	var note string
	if err := conn.QueryRow("SELECT note FROM notes WHERE session_id = ?1", sessionID).Scan(&note); err != nil {
		return nil, nil
	}
	return &note, nil
}

// TagCount is one tag in use with how many sessions carry it.
type TagCount struct {
	Tag   string
	Count int64
}

// TagCounts is all tags in use, with how many sessions carry each.
func TagCounts(conn store.Queryer) ([]TagCount, error) {
	return queryRows(conn, "SELECT tag, count(*) FROM tags GROUP BY tag ORDER BY count(*) DESC, tag", nil,
		func(r rowScanner) (TagCount, error) {
			var count TagCount
			err := r.Scan(&count.Tag, &count.Count)
			return count, err
		})
}

// Related is the sessions related to sessionID. A session is most usefully
// "related" to the others about the same codebase, so same-project sessions
// are the spine; sessions sharing a user tag are layered on as explicit
// links. Both are indexed lookups, so this is instant even over a large
// store - the earlier full-text-on-title approach was both slow and noisy
// (generic title words like "session" matched everything).
func Related(conn store.Queryer, sessionID string, limit int) ([]SessionRow, error) {
	identity, err := FilesIdentityColumns(conn, "f.")
	if err != nil {
		return nil, err
	}
	resolved, err := ResolveOrdered(conn, sessionID)
	if err != nil {
		return nil, err
	}
	if len(resolved) == 0 {
		return []SessionRow{}, nil
	}
	target := resolved[0]
	var targetTags []string
	if target.Tags != nil {
		targetTags = strings.Split(*target.Tags, ",")
	}

	var out []SessionRow
	seen := map[string]bool{target.SessionID: true}

	// 1. same project (exact), most recent first - the same-context spine.
	if target.Project != "" {
		query := fmt.Sprintf(`SELECT session_id, tool, path, project, title, started, msg_count, kind,
                    %s, %s, %s, (archived_at IS NOT NULL), %s
             FROM files f
             WHERE kind = 'main' AND project = ?1 AND session_id != ?2
             ORDER BY started DESC LIMIT ?3`, previewSQL, summarySQL, tagsSQL, identity)
		rows, err := queryRows(conn, query, []any{target.Project, target.SessionID, int64(limit) + 1}, scanListRow)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !seen[row.SessionID] {
				seen[row.SessionID] = true
				out = append(out, row)
			}
		}
	}

	// 2. sessions that share a tag with the target (explicit wiki links).
	if len(out) < limit && len(targetTags) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(targetTags)), ",")
		query := fmt.Sprintf(`SELECT DISTINCT f.session_id, f.tool, f.path, f.project, f.title, f.started,
                    f.msg_count, f.kind, %s, %s, %s, (f.archived_at IS NOT NULL), %s
             FROM files f JOIN tags t ON t.session_id = f.session_id
             WHERE f.kind = 'main' AND t.tag IN (%s)
             ORDER BY f.started DESC LIMIT 50`, previewSQL, summarySQL, tagsSQL, identity, placeholders)
		args := make([]any, len(targetTags))
		for i, tag := range targetTags {
			args[i] = tag
		}
		rows, err := queryRows(conn, query, args, scanListRow)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !seen[row.SessionID] {
				seen[row.SessionID] = true
				out = append(out, row)
				if len(out) >= limit {
					break
				}
			}
		}
	}

	if len(out) > limit {
		out = out[:max(limit, 0)]
	}
	annotateAccounts(out)
	return out, nil
}

// Forget permanently removes a session from the index AND the archive - the
// only way to undo archiving for a session the user genuinely wants gone.
// Curation for it (tags/notes/summary) goes too, since the session no longer
// exists here. All-or-nothing: a crash mid-forget must not leave the FTS
// index out of sync with `messages`, nor an `archive` row that would
// resurrect it on rebuild.
func Forget(conn *store.Connection, sessionID string) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteSessionMsgs(tx, sessionID); err != nil {
		return err
	}
	for _, table := range []string{"files", "archive", "summaries", "tags", "notes"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE session_id = ?1", sessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ProjectRow is one project (a wiki "category" page) with its totals.
type ProjectRow struct {
	Project  string
	Sessions int64
	Messages int64
	Oldest   *string
	Newest   *string
}

// Projects is one row per project, busiest first. Newest is the last
// activity, on the session list's clock: a long session begun months ago but
// worked in yesterday makes its project recent.
func Projects(conn store.Queryer) ([]ProjectRow, error) {
	return queryRows(conn, `SELECT project, count(*), coalesce(sum(msg_count), 0), min(started),
                max(COALESCE(ended, started))
         FROM files WHERE kind = 'main' AND project != ''
         GROUP BY project ORDER BY count(*) DESC, max(COALESCE(ended, started)) DESC`, nil,
		func(r rowScanner) (ProjectRow, error) {
			var row ProjectRow
			err := r.Scan(&row.Project, &row.Sessions, &row.Messages, &row.Oldest, &row.Newest)
			return row, err
		})
}

// ToolStats is one tool's session and message totals.
type ToolStats struct {
	Tool     string
	Sessions int64
	Messages int64
}

// MonthStats is one month's (YYYY-MM) session count.
type MonthStats struct {
	Month    string
	Sessions int64
}

// Stats is the index-wide rollup.
type Stats struct {
	PerTool       []ToolStats
	PerMonth      []MonthStats
	TotalSessions int64
	TotalMessages int64
	Projects      int64
	Tags          int64
	Summarized    int64
	// Archived is the sessions kept after the tool deleted their originals
	// (archive mode).
	Archived int64
}

// ReadStats is Rust's `stats`.
func ReadStats(conn store.Queryer) (*Stats, error) {
	perTool, err := queryRows(conn, `SELECT tool, count(*), coalesce(sum(msg_count),0) FROM files WHERE kind='main'
         GROUP BY tool ORDER BY count(*) DESC`, nil, func(r rowScanner) (ToolStats, error) {
		var row ToolStats
		err := r.Scan(&row.Tool, &row.Sessions, &row.Messages)
		return row, err
	})
	if err != nil {
		return nil, err
	}
	perMonth, err := queryRows(conn, `SELECT substr(started,1,7) AS ym, count(*) FROM files
         WHERE kind='main' AND started IS NOT NULL
         GROUP BY ym ORDER BY ym DESC LIMIT 12`, nil, func(r rowScanner) (MonthStats, error) {
		var row MonthStats
		err := r.Scan(&row.Month, &row.Sessions)
		return row, err
	})
	if err != nil {
		return nil, err
	}
	stats := &Stats{PerTool: perTool, PerMonth: perMonth}
	for _, count := range []struct {
		query string
		into  *int64
	}{
		{"SELECT count(*) FROM files WHERE kind='main'", &stats.TotalSessions},
		{"SELECT coalesce(sum(msg_count),0) FROM files WHERE kind='main'", &stats.TotalMessages},
		{"SELECT count(DISTINCT project) FROM files WHERE kind='main' AND project!=''", &stats.Projects},
		{"SELECT count(DISTINCT tag) FROM tags", &stats.Tags},
		{"SELECT count(*) FROM summaries", &stats.Summarized},
		{"SELECT count(*) FROM files WHERE kind='main' AND archived_at IS NOT NULL", &stats.Archived},
	} {
		if err := conn.QueryRow(count.query).Scan(count.into); err != nil {
			return nil, err
		}
	}
	return stats, nil
}
