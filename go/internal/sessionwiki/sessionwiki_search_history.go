// Port of mj-sessionwiki/src/sessionwiki/search_history.rs.
//
// Unified FTS history search. Coordinates always come from indexed_messages.

package sessionwiki

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// searchHistoryParams is one search_history request.
type searchHistoryParams struct {
	query                 string
	project, since, until *string
	sessionIDs            []string
	role                  *string
	order                 *string
	limit                 int
	contextMessages       int
	maxChars              int
	cursor                *string
}

// defaultSearchHistoryParams is Rust's `Default` for SearchHistoryParams.
func defaultSearchHistoryParams() searchHistoryParams {
	return searchHistoryParams{
		sessionIDs: []string{},
		limit:      20,
		maxChars:   16_000,
	}
}

type searchHistoryFileMeta struct {
	row brokksessionwiki.SessionRow
}

// recency is the newest-first key. Live updates only raise `ended`, which
// moves a session toward the front, never back past a cursor already issued.
func (m *searchHistoryFileMeta) recency() string {
	if m.row.LastActive != nil {
		return searchHistoryTimeKey(*m.row.LastActive)
	}
	if m.row.Started != nil {
		return searchHistoryTimeKey(*m.row.Started)
	}
	return ""
}

// age is the oldest-first key. `started` never changes, so a live `ended`
// update cannot move an already returned session past a cursor.
func (m *searchHistoryFileMeta) age() string {
	if m.row.Started != nil {
		return searchHistoryTimeKey(*m.row.Started)
	}
	if m.row.LastActive != nil {
		return searchHistoryTimeKey(*m.row.LastActive)
	}
	return ""
}

func (m *searchHistoryFileMeta) orderKey(newest bool) string {
	if newest {
		return m.recency()
	}
	return m.age()
}

func searchHistoryParseTime(raw string) (time.Time, bool) {
	t, ok := core.ParseChronoRFC3339(raw)
	if ok {
		return t, true
	}
	t, err := time.Parse("2006-01-02", raw)
	return t, err == nil
}

func searchHistoryTimeKey(raw string) string {
	t, ok := searchHistoryParseTime(raw)
	if !ok {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func searchHistoryProjectMatch(stored, query string) bool {
	stored = core.NormalizeProjectPath(stored)
	query = core.NormalizeProjectPath(query)
	if i := strings.Index(stored, "/.mj/clones/"); i >= 0 {
		stored = stored[:i]
	}
	return stored != "" && (stored == query || (!strings.Contains(query, "/") && core.ProjectBasename(stored) == query))
}

const searchHistoryAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// searchHistoryEncode is the unpadded base64url form of the opaque history
// cursor. Kept local: this format belongs only to the cursor.
func searchHistoryEncode(bytes []byte) string {
	var result strings.Builder
	var bits uint32
	count := 0
	for _, b := range bytes {
		bits = bits<<8 | uint32(b)
		count += 8
		for count >= 6 {
			count -= 6
			result.WriteByte(searchHistoryAlphabet[(bits>>count)&63])
		}
	}
	if count > 0 {
		result.WriteByte(searchHistoryAlphabet[(bits<<(6-count))&63])
	}
	return result.String()
}

func searchHistoryDecode(text string) ([]byte, error) {
	var bytes []byte
	var bits uint32
	count := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		var value byte
		switch {
		case 'A' <= c && c <= 'Z':
			value = c - 'A'
		case 'a' <= c && c <= 'z':
			value = c - 'a' + 26
		case '0' <= c && c <= '9':
			value = c - '0' + 52
		case c == '-':
			value = 62
		case c == '_':
			value = 63
		default:
			return nil, errors.New("malformed search_history cursor")
		}
		bits = bits<<6 | uint32(value)
		count += 6
		if count >= 8 {
			count -= 8
			bytes = append(bytes, byte(bits>>count))
		}
	}
	if searchHistoryEncode(bytes) != text {
		return nil, errors.New("malformed search_history cursor")
	}
	return bytes, nil
}

func searchHistoryFinish(value any, unresolved []any, visibility *queryVisibility) any {
	object := value.(jsonvalue.Object)
	if len(unresolved) > 0 {
		object.Set("unresolved_sessions", unresolved)
	}
	notices := visibility.takeNotices()
	if len(notices) > 0 {
		list := make([]any, len(notices))
		for i, notice := range notices {
			list[i] = notice
		}
		object.Set("notices", list)
	}
	return object
}

// searchHistoryMatching runs one match with FTS always the outer loop,
// including scoped diagnostic probes. scope nil searches every session;
// accept returning false stops the scan.
func searchHistoryMatching(conn store.Queryer, fts string, scope []string, role *string, accept func(messageID int64, sessionID string) bool) error {
	roleFilter := ""
	if role != nil {
		switch *role {
		case "user":
			roleFilter = " AND m.role = 'user'"
		case "assistant":
			roleFilter = " AND m.role = 'assistant'"
		case "tool":
			roleFilter = " AND m.role NOT IN ('user', 'assistant')"
		case "dialogue":
			roleFilter = " AND m.role IN ('user', 'assistant')"
		default:
			return errors.New("role must be user, assistant, tool, or dialogue")
		}
	}
	const base = "SELECT m.id, m.session_id FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid WHERE msgs MATCH ?1"
	// Each statement runs through Query, not a prepared statement, so the
	// history budget's context applies to it (see historyQueryBudget.install).
	drain := func(query string, args ...any) (bool, error) {
		rows, err := conn.Query(query, args...)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var sessionID string
			if err := rows.Scan(&id, &sessionID); err != nil {
				return false, err
			}
			if !accept(id, sessionID) {
				return false, nil
			}
		}
		return true, rows.Err()
	}
	if scope != nil {
		scoped := base + " AND msgs.rowid BETWEEN ?2 AND ?3 AND m.session_id = ?4" + roleFilter
		for _, sessionID := range scope {
			var low, high sql.NullInt64
			if err := conn.QueryRow("SELECT MIN(id), MAX(id) FROM messages WHERE session_id = ?1", sessionID).Scan(&low, &high); err != nil {
				return err
			}
			if low.Valid && high.Valid {
				more, err := drain(scoped, fts, low.Int64, high.Int64, sessionID)
				if err != nil {
					return err
				}
				if !more {
					return nil
				}
			}
		}
		return nil
	}
	_, err := drain(base+roleFilter, fts)
	return err
}

func searchHistoryExcerptValue(message *indexedMessage, offset, budget int) any {
	excerpt := indexedMessagesExcerpt(message.text, offset, budget)
	value := jsonvalue.Object{
		{Key: "i", Value: message.i},
		{Key: "role", Value: message.role},
		{Key: "excerpt", Value: excerpt.text},
		{Key: "excerpt_offset", Value: excerpt.offset},
		{Key: "text_chars", Value: excerpt.textChars},
	}
	if excerpt.nextOffset != nil {
		value = append(value, jsonvalue.Member{Key: "next_offset", Value: *excerpt.nextOffset})
	}
	return value
}

// searchHistoryMember is serde_json's `value[key]`: the member of an object,
// and null for anything else.
func searchHistoryMember(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

// searchHistoryString is serde_json's `as_str`.
func searchHistoryString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// searchHistoryUint is serde_json's `as_u64`.
func searchHistoryUint(value any) (uint64, bool) {
	switch number := value.(type) {
	case int64:
		return uint64(number), number >= 0
	case uint64:
		return number, true
	}
	return 0, false
}

// searchHistoryExcerptChars is the character count of an excerpt value's
// text.
func searchHistoryExcerptChars(value any) int {
	text, _ := searchHistoryString(searchHistoryMember(value, "excerpt"))
	return utf8.RuneCountInString(text)
}

// searchHistoryOutputHit is one hit of the answer, kept with its position
// until the context stage has run.
type searchHistoryOutputHit struct {
	i     int
	value jsonvalue.Object
}

type searchHistoryOutputSession struct {
	sessionID     string
	title         string
	started       *string
	ended         *string
	indexedAt     *string
	active        *bool
	hitsInSession int
	total         int
	hits          []*searchHistoryOutputHit
}

// searchHistoryExecute is Rust's `search_history::execute`.
func searchHistoryExecute(conn store.Queryer, params *searchHistoryParams, callerSessionID *string, visibility *queryVisibility) (any, error) {
	// One snapshot for the whole search, unless the caller already holds one.
	if connection, ok := conn.(*store.Connection); ok {
		snapshot, err := connection.BeginWith(store.TransactionDeferred)
		if err != nil {
			return nil, err
		}
		defer snapshot.Rollback()
		conn = snapshot
	}
	listing := strings.TrimSpace(params.query) == ""
	if !listing {
		if err := ensureSearchTokenizer(conn); err != nil {
			return nil, err
		}
	}
	files, err := searchHistoryFiles(conn)
	if err != nil {
		return nil, err
	}
	var since, until *time.Time
	if params.since != nil {
		t, err := core.ParseHistoryTimeBound(*params.since, false)
		if err != nil {
			return nil, err
		}
		t = t.UTC()
		since = &t
	}
	if params.until != nil {
		t, err := core.ParseHistoryTimeBound(*params.until, true)
		if err != nil {
			return nil, err
		}
		t = t.UTC()
		until = &t
	}
	var projectMatcher func(string, string) bool
	if params.project != nil {
		projectMatcher = func(_ string, project string) bool { return searchHistoryProjectMatch(project, *params.project) }
		if visibility.historyDeps != nil && visibility.historyDeps.ProjectMatcher != nil {
			projectMatcher, err = visibility.historyDeps.ProjectMatcher(*params.project)
			if err != nil {
				return nil, err
			}
		}
	}
	for id, meta := range files {
		if params.project != nil {
			match := projectMatcher(id, meta.row.Project)
			if !match {
				delete(files, id)
				continue
			}
		}
		var start, end time.Time
		var hasStart, hasEnd bool
		if meta.row.Started != nil {
			start, hasStart = searchHistoryParseTime(*meta.row.Started)
		}
		if meta.row.LastActive != nil {
			end, hasEnd = searchHistoryParseTime(*meta.row.LastActive)
		}
		if !hasStart && hasEnd {
			start, hasStart = end, true
		}
		if !hasEnd && hasStart {
			end, hasEnd = start, true
		}
		if (since != nil && (!hasEnd || end.Before(*since))) || (until != nil && (!hasStart || start.After(*until))) {
			delete(files, id)
		}
	}
	parsed := parseQuery(params.query)
	if len(parsed.ignoredTerms) > 0 {
		visibility.notice("ignored terms: " + strings.Join(parsed.ignoredTerms, ", "))
	}
	if params.contextMessages > 5 {
		visibility.notice(fmt.Sprintf("context_messages clamped from %d to 5", params.contextMessages))
	}
	unresolved := []any{}
	scope := []string{}
	global := len(params.sessionIDs) == 0
	seenInputs := map[string]struct{}{}
	for _, input := range params.sessionIDs {
		if _, seen := seenInputs[input]; seen {
			continue
		}
		seenInputs[input] = struct{}{}
		var lookup sessionLookup
		if target, ok := historySubstituteSelf(input, callerSessionID); ok {
			lookup, err = historyResolveLookup(conn, target, visibility)
			if err != nil {
				return nil, err
			}
		} else {
			lookup = sessionLookupNotFound{input: input}
		}
		var entry jsonvalue.Object
		switch lookup := lookup.(type) {
		case sessionLookupResolved:
			if !slices.Contains(scope, lookup.row.SessionID) {
				scope = append(scope, lookup.row.SessionID)
			}
			continue
		case sessionLookupChildNotIndexed:
			entry = jsonvalue.Object{
				{Key: "input", Value: input},
				{Key: "status", Value: "child_not_indexed"},
				{Key: "child_session_id", Value: lookup.childSessionID},
				{Key: "parent_session_id", Value: lookup.parentSessionID},
			}
			if lookup.reportDir != nil {
				entry.Set("report_dir", *lookup.reportDir)
			}
		case sessionLookupUnindexedLive:
			entry = jsonvalue.Object{
				{Key: "input", Value: input},
				{Key: "status", Value: "unindexed_live"},
				{Key: "session_id", Value: lookup.sessionID},
			}
		case sessionLookupAmbiguous:
			candidates := make([]any, 0, len(lookup.candidates))
			for _, candidate := range lookup.candidates {
				candidates = append(candidates, jsonvalue.Object{
					{Key: "session_id", Value: candidate.sessionID},
					{Key: "title", Value: candidate.title},
					{Key: "started", Value: searchHistoryOptionalString(candidate.started)},
					{Key: "ended", Value: searchHistoryOptionalString(candidate.ended)},
				})
			}
			entry = jsonvalue.Object{
				{Key: "input", Value: input},
				{Key: "status", Value: "ambiguous"},
				{Key: "candidates", Value: candidates},
			}
		case sessionLookupNotFound:
			entry = jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "not_found"}}
		}
		unresolved = append(unresolved, entry)
	}
	fts, ok := compileFTSMatch(parsed.groups)
	if !listing && !ok {
		return nil, errors.New("search query contains no searchable terms")
	}
	if !listing && !global && len(scope) == 0 {
		result := jsonvalue.Object{{Key: "sessions", Value: []any{}}}
		if since != nil || until != nil {
			result.Set("time_filter_scope", "session_overlap")
		}
		return searchHistoryFinish(result, unresolved, visibility), nil
	}
	newest := true
	if params.order != nil {
		switch *params.order {
		case "newest":
		case "oldest":
			newest = false
		default:
			return nil, errors.New("order must be newest or oldest")
		}
	}
	order := "o"
	if newest {
		order = "n"
	}
	sortedScope := slices.Clone(scope)
	slices.Sort(sortedScope)
	var fingerprintScope, fingerprintRole, fingerprintCaller any
	if !global {
		list := make([]any, len(sortedScope))
		for i, id := range sortedScope {
			list[i] = id
		}
		fingerprintScope = list
	}
	if params.role != nil {
		fingerprintRole = *params.role
	}
	if callerSessionID != nil {
		fingerprintCaller = *callerSessionID
	}
	fingerprintInput, err := jsonvalue.Marshal([]any{fts, fingerprintScope, fingerprintRole, order, fingerprintCaller, listing, params.project, since, until})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(fingerprintInput)
	fingerprint := searchHistoryEncode(digest[:])

	var cursor jsonvalue.Object
	hasCursor := false
	if params.cursor != nil {
		cursor, err = searchHistoryCheckCursor(*params.cursor, fingerprint, order, global || listing)
		if err != nil {
			return nil, err
		}
		hasCursor = true
	}
	if listing {
		return searchHistoryList(files, scope, global, callerSessionID, visibility, newest, fingerprint, order, cursor, hasCursor, params.limit, unresolved, since != nil || until != nil)
	}
	var scopeFilter []string
	if !global {
		scopeFilter = scope
	}
	hits := map[string][]int64{}
	omitted := 0
	if err := searchHistoryMatching(conn, fts, scopeFilter, params.role, func(id int64, sessionID string) bool {
		if meta, known := files[sessionID]; known && !visibility.isChildLenient(&meta.row) {
			if global && callerSessionID != nil && sessionID == *callerSessionID {
				omitted++
			} else {
				hits[sessionID] = append(hits[sessionID], id)
			}
		}
		return true
	}); err != nil {
		return nil, err
	}
	sessions := make([]string, 0, len(hits))
	for sessionID := range hits {
		sessions = append(sessions, sessionID)
	}
	slices.SortFunc(sessions, func(a, b string) int {
		result := cmp.Or(strings.Compare(files[a].orderKey(newest), files[b].orderKey(newest)), strings.Compare(a, b))
		if newest {
			return -result
		}
		return result
	})
	if hasCursor {
		if global {
			boundaryKey, _ := searchHistoryString(searchHistoryMember(cursor, "r"))
			boundarySession, _ := searchHistoryString(searchHistoryMember(cursor, "s"))
			sessions = slices.DeleteFunc(sessions, func(sessionID string) bool {
				result := cmp.Or(strings.Compare(files[sessionID].orderKey(newest), boundaryKey), strings.Compare(sessionID, boundarySession))
				if newest {
					return !(result < 0)
				}
				return !(result > 0)
			})
		} else {
			// Resume in the order page one froze, so a live `ended` update on
			// any session cannot reorder, skip, or repeat one.
			frozen := searchHistoryMember(cursor, "rem").([]any)
			sessions = []string{}
			for _, entry := range frozen {
				if sessionID, ok := searchHistoryString(entry); ok {
					if _, hit := hits[sessionID]; hit {
						sessions = append(sessions, sessionID)
					}
				}
			}
		}
	}
	for _, ids := range hits {
		slices.Sort(ids)
		if newest {
			slices.Reverse(ids)
		}
	}
	maxChars := min(max(params.maxChars, 1), 64_000)
	minUsable := min(200, maxChars)
	limit := min(min(max(params.limit, 1), 50), max(maxChars/minUsable, 1))
	type selection struct {
		sessionID string
		ids       []int64
	}
	idsBySession := map[string][]int64{}
	var selected []*selection
	remaining := limit
	more := false
	if global {
		for _, sessionID := range sessions[:min(limit, len(sessions))] {
			selected = append(selected, &selection{sessionID: sessionID, ids: []int64{hits[sessionID][0]}})
			remaining--
		}
		for round := 1; round < 3; round++ {
			for _, chosen := range selected {
				if remaining > 0 && round < len(hits[chosen.sessionID]) {
					chosen.ids = append(chosen.ids, hits[chosen.sessionID][round])
					remaining--
				}
			}
		}
		more = len(sessions) > len(selected)
	} else {
		for _, sessionID := range sessions {
			if remaining == 0 {
				more = true
				break
			}
			all, err := indexedMessagesLoadIDs(conn, sessionID)
			if err != nil {
				return nil, err
			}
			var eligible []int64
			for _, id := range hits[sessionID] {
				if searchHistoryEligible(cursor, hasCursor, sessionID, id, all, newest) {
					eligible = append(eligible, id)
				}
			}
			take := min(len(eligible), remaining)
			remaining -= take
			more = more || take < len(eligible)
			if take > 0 {
				selected = append(selected, &selection{sessionID: sessionID, ids: slices.Clone(eligible[:take])})
			}
			idsBySession[sessionID] = all
		}
	}
	n := 0
	for _, chosen := range selected {
		n += len(chosen.ids)
	}
	contextMessages := min(params.contextMessages, 5)
	hitPool := maxChars
	if contextMessages != 0 {
		hitPool = min(max(n*minUsable, maxChars*70/100), maxChars)
	}
	hitBudget := hitPool
	left := n
	var output []*searchHistoryOutputSession
	var lastSession string
	lastIndex := 0
	hasLast := false
	bodies := map[string]map[int]indexedMessage{}
	for _, chosen := range selected {
		sessionID := chosen.sessionID
		if _, loaded := idsBySession[sessionID]; !loaded {
			ids, err := indexedMessagesLoadIDs(conn, sessionID)
			if err != nil {
				return nil, err
			}
			idsBySession[sessionID] = ids
		}
		all := idsBySession[sessionID]
		// Read only the hits and their context neighbors, never the whole
		// session.
		positions := make([]int, 0, len(chosen.ids))
		var wanted []messageIDWithIndex
		for _, id := range chosen.ids {
			i, found := slices.BinarySearch(all, id)
			if !found {
				return nil, errors.New("a matching message left the index during the search; retry")
			}
			positions = append(positions, i)
			low, high := i, i
			if contextMessages > 0 {
				low = max(i-contextMessages, 0)
				high = min(i+contextMessages, len(all)-1)
			}
			for j := low; j <= high; j++ {
				wanted = append(wanted, messageIDWithIndex{id: all[j], i: j})
			}
		}
		slices.SortStableFunc(wanted, func(a, b messageIDWithIndex) int { return cmp.Compare(a.i, b.i) })
		wanted = slices.Compact(wanted)
		messages, err := indexedMessagesLoadByIDs(conn, wanted)
		if err != nil {
			return nil, err
		}
		bodies[sessionID] = messages
		session := &searchHistoryOutputSession{sessionID: sessionID, total: len(all), hitsInSession: len(hits[sessionID])}
		for k, id := range chosen.ids {
			i := positions[k]
			message, found := messages[i]
			if !found {
				return nil, errors.New("a matching message left the index during the search; retry")
			}
			budget := hitBudget / left
			left--
			var highlighted string
			if err := conn.QueryRow(
				"SELECT highlight(msgs, 0, char(2), char(3)) FROM msgs WHERE msgs.rowid = ?1 AND msgs MATCH ?2",
				id, fts,
			).Scan(&highlighted); err != nil {
				return nil, err
			}
			redacted := brokksessionwiki.Redact(highlighted)
			var reconstructed strings.Builder
			offset := -1
			characters := 0
			for _, c := range redacted {
				switch c {
				case '\u0002':
					if offset < 0 {
						offset = characters
					}
				case '\u0003':
				default:
					reconstructed.WriteRune(c)
					characters++
				}
			}
			start := 0
			if reconstructed.String() == message.text && offset >= 0 {
				start = min(max(offset-budget/3, 0), max(characters-budget, 0))
			}
			value := searchHistoryExcerptValue(&message, start, budget).(jsonvalue.Object)
			hitBudget -= searchHistoryExcerptChars(value)
			session.hits = append(session.hits, &searchHistoryOutputHit{i: i, value: value})
			lastSession, lastIndex, hasLast = sessionID, i, true
		}
		row := &files[sessionID].row
		session.title = row.Title
		session.started = row.Started
		session.ended = row.LastActive
		session.indexedAt = row.IndexedAt
		if active, known := historyResponseActive(visibility.ownershipSnapshot(), row); known {
			session.active = &active
		}
		output = append(output, session)
	}
	// Materialize every anchor before sharing the remaining space among all
	// neighbors. Short anchors and neighbors roll their unused space forward.
	if contextMessages > 0 {
		hitCharsUsed := hitPool - hitBudget
		contextBudget := maxChars - hitCharsUsed
		slotsLeft := 0
		for _, session := range output {
			for _, hit := range session.hits {
				slotsLeft += min(hit.i, contextMessages) + min(contextMessages, session.total-hit.i-1)
			}
		}
		for _, session := range output {
			messages := bodies[session.sessionID]
			for _, hit := range session.hits {
				for _, side := range []struct {
					name       string
					from, upTo int
				}{
					{"context_before", max(hit.i-contextMessages, 0), hit.i},
					{"context_after", hit.i + 1, min(hit.i+contextMessages+1, session.total)},
				} {
					context := []any{}
					for j := side.from; j < side.upTo; j++ {
						if contextBudget == 0 {
							break
						}
						slotBudget := contextBudget / slotsLeft
						slotsLeft--
						if slotBudget == 0 {
							continue
						}
						message, found := messages[j]
						if !found {
							return nil, errors.New("a matching message left the index during the search; retry")
						}
						value := searchHistoryExcerptValue(&message, 0, slotBudget)
						contextBudget -= searchHistoryExcerptChars(value)
						context = append(context, value)
					}
					if len(context) > 0 {
						hit.value.Set(side.name, context)
					}
				}
			}
		}
	}
	sessionValues := []any{}
	for _, session := range output {
		hitValues := make([]any, len(session.hits))
		for i, hit := range session.hits {
			hitValues[i] = hit.value
		}
		value := jsonvalue.Object{
			{Key: "session_id", Value: session.sessionID},
			{Key: "title", Value: session.title},
			{Key: "total_messages", Value: session.total},
			{Key: "hits_in_session", Value: session.hitsInSession},
			{Key: "hits", Value: hitValues},
		}
		if session.started != nil {
			value.Set("started", *session.started)
		}
		if session.ended != nil {
			value.Set("ended", *session.ended)
		}
		if session.indexedAt != nil {
			value.Set("indexed_at", *session.indexedAt)
		}
		if session.active != nil {
			value.Set("active", *session.active)
		}
		sessionValues = append(sessionValues, value)
	}
	result := jsonvalue.Object{{Key: "sessions", Value: sessionValues}}
	if since != nil || until != nil {
		result.Set("time_filter_scope", "session_overlap")
	}
	if omitted > 0 {
		result.Set("self_hits_omitted", omitted)
	}
	if more && hasLast {
		var boundary any
		if !global {
			boundary = lastIndex
		}
		next := jsonvalue.Object{
			{Key: "v", Value: 1},
			{Key: "o", Value: order},
			{Key: "s", Value: lastSession},
			{Key: "r", Value: files[lastSession].orderKey(newest)},
			{Key: "i", Value: boundary},
			{Key: "f", Value: fingerprint},
		}
		if !global {
			at := max(slices.Index(sessions, lastSession), 0)
			remainder := make([]any, 0, len(sessions)-at)
			for _, sessionID := range sessions[at:] {
				remainder = append(remainder, sessionID)
			}
			next.Set("rem", remainder)
		}
		encoded, err := jsonvalue.Marshal(next)
		if err != nil {
			return nil, err
		}
		result.Set("next_cursor", searchHistoryEncode(encoded))
	}
	if params.cursor == nil && len(output) == 0 && searchHistoryWantsTermCounts(parsed.groups) {
		counts, err := searchHistoryTermCounts(conn, parsed.groups, files, scopeFilter, params.role, global, callerSessionID, visibility)
		if err != nil {
			return nil, err
		}
		result.Set("term_counts", counts)
	}
	return searchHistoryFinish(result, unresolved, visibility), nil
}

// searchHistoryOptionalString is an optional string as JSON.
func searchHistoryOptionalString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// searchHistoryFiles reads every indexed file's metadata, keyed by session.
// An index no writer of this build has opened has no indexed_at column yet:
// IndexedAt then stays unknown instead of failing the search.
func searchHistoryFiles(conn store.Queryer) (map[string]*searchHistoryFileMeta, error) {
	supported, err := brokksessionwiki.FilesHasIndexedAt(conn)
	if err != nil {
		return nil, err
	}
	query := "SELECT session_id, tool, path, project, title, started, ended, msg_count, kind, archived_at IS NOT NULL FROM files"
	if supported {
		query = "SELECT session_id, tool, path, project, title, started, ended, indexed_at, msg_count, kind, archived_at IS NOT NULL FROM files"
	}
	rows, err := conn.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]*searchHistoryFileMeta{}
	for rows.Next() {
		var row brokksessionwiki.SessionRow
		var started, ended, indexedAt sql.NullString
		var scanErr error
		if supported {
			scanErr = rows.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &started, &ended, &indexedAt, &row.MsgCount, &row.Kind, &row.Archived)
		} else {
			scanErr = rows.Scan(&row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &started, &ended, &row.MsgCount, &row.Kind, &row.Archived)
		}
		if scanErr != nil {
			return nil, scanErr
		}
		if started.Valid {
			row.Started = &started.String
		}
		if ended.Valid {
			row.LastActive = &ended.String
		}
		if indexedAt.Valid {
			row.IndexedAt = &indexedAt.String
		}
		files[row.SessionID] = &searchHistoryFileMeta{row: row}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return files, nil
}

// searchHistoryCheckCursor decodes a continuation cursor and checks that it
// belongs to this query, scope, role, order and caller.
func searchHistoryCheckCursor(encoded, fingerprint, order string, global bool) (jsonvalue.Object, error) {
	malformed := errors.New("malformed search_history cursor")
	raw, err := searchHistoryDecode(encoded)
	if err != nil {
		return nil, err
	}
	parsed, err := jsonvalue.Parse(raw)
	if err != nil {
		return nil, malformed
	}
	version, versionIsNumber := searchHistoryMember(parsed, "v").(int64)
	_, hasSession := searchHistoryString(searchHistoryMember(parsed, "s"))
	_, hasBoundary := searchHistoryString(searchHistoryMember(parsed, "r"))
	boundaryIndex := searchHistoryMember(parsed, "i")
	_, boundaryIsNumber := searchHistoryUint(boundaryIndex)
	if !(versionIsNumber && version == 1 && hasSession && hasBoundary && (boundaryIndex == nil || boundaryIsNumber)) {
		return nil, malformed
	}
	if searchHistoryMember(parsed, "f") != any(fingerprint) || searchHistoryMember(parsed, "o") != any(order) {
		return nil, errors.New("search_history cursor query/scope/role/order/caller changed")
	}
	if global != (boundaryIndex == nil) {
		return nil, errors.New("malformed search_history cursor mode")
	}
	cursor := parsed.(jsonvalue.Object)
	// A scoped cursor freezes the remaining session order, starting with its
	// boundary session.
	if !global {
		remainder, ok := searchHistoryMember(cursor, "rem").([]any)
		if !ok || len(remainder) == 0 || len(remainder) > 50 {
			return nil, malformed
		}
		for _, entry := range remainder {
			if !isString(entry) {
				return nil, malformed
			}
		}
		if remainder[0] != searchHistoryMember(cursor, "s") {
			return nil, malformed
		}
	}
	return cursor, nil
}

func isString(value any) bool {
	_, ok := value.(string)
	return ok
}

// searchHistoryEligible is whether a scoped search may return message id of
// sessionID after the cursor's boundary: the boundary session resumes after
// (before, when newest first) the boundary message.
func searchHistoryEligible(cursor jsonvalue.Object, hasCursor bool, sessionID string, id int64, all []int64, newest bool) bool {
	if !hasCursor {
		return true
	}
	if boundarySession, _ := searchHistoryString(searchHistoryMember(cursor, "s")); boundarySession != sessionID {
		return true
	}
	i, found := slices.BinarySearch(all, id)
	if !found {
		return false
	}
	boundary, _ := searchHistoryUint(searchHistoryMember(cursor, "i"))
	if newest {
		return uint64(i) < boundary
	}
	return uint64(i) > boundary
}

// searchHistoryWantsTermCounts is whether an empty first page explains
// itself with per-term counts.
func searchHistoryWantsTermCounts(groups [][]queryAtom) bool {
	if len(groups) >= 2 {
		return true
	}
	return slices.ContainsFunc(groups, func(group []queryAtom) bool {
		return len(group) == 1 && !group[0].phrase && !group[0].prefix
	})
}

// searchHistoryTermCounts counts the hits of each term group, to say which
// term of an empty search matched nothing.
func searchHistoryTermCounts(conn store.Queryer, groups [][]queryAtom, files map[string]*searchHistoryFileMeta, scopeFilter []string, role *string, global bool, callerSessionID *string, visibility *queryVisibility) ([]any, error) {
	counts := []any{}
	countedGroups := map[string]struct{}{}
	for _, group := range groups {
		term, _ := compileGroupFTSMatch(group)
		if _, counted := countedGroups[term]; counted {
			continue
		}
		countedGroups[term] = struct{}{}
		count := func(fts string) (int, error) {
			count := 0
			err := searchHistoryMatching(conn, fts, scopeFilter, role, func(_ int64, sessionID string) bool {
				if meta, known := files[sessionID]; known &&
					!(global && callerSessionID != nil && sessionID == *callerSessionID) &&
					!visibility.isChildLenient(&meta.row) {
					count++
				}
				return count < 1001
			})
			return count, err
		}
		n, err := count(term)
		if err != nil {
			return nil, err
		}
		labels := make([]string, len(group))
		for i, atom := range group {
			switch {
			case atom.phrase:
				labels[i] = `"` + atom.raw + `"`
			case atom.prefix:
				labels[i] = atom.raw + "*"
			default:
				labels[i] = atom.raw
			}
		}
		value := jsonvalue.Object{{Key: "term", Value: strings.Join(labels, " OR ")}, {Key: "hits", Value: min(n, 1000)}}
		if n > 1000 {
			value.Set("capped", true)
		}
		if n == 0 && len(group) == 1 && !group[0].phrase && !group[0].prefix {
			prefix, _ := compileGroupFTSMatch([]queryAtom{{raw: group[0].raw, prefix: true}})
			n, err := count(prefix)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				value.Set("prefix_hits", min(n, 1000))
				if n > 1000 {
					value.Set("prefix_capped", true)
				}
			}
		}
		counts = append(counts, value)
	}
	return counts, nil
}

func searchHistoryList(files map[string]*searchHistoryFileMeta, scope []string, global bool, caller *string, visibility *queryVisibility, newest bool, fingerprint, order string, cursor jsonvalue.Object, hasCursor bool, limit int, unresolved []any, filteredTime bool) (any, error) {
	sessions := []string{}
	omitted := 0
	for id, meta := range files {
		if visibility.isChildLenient(&meta.row) || (!global && !slices.Contains(scope, id)) {
			continue
		}
		if global && caller != nil && id == *caller {
			omitted++
			continue
		}
		sessions = append(sessions, id)
	}
	slices.SortFunc(sessions, func(a, b string) int {
		c := cmp.Or(strings.Compare(files[a].orderKey(newest), files[b].orderKey(newest)), strings.Compare(a, b))
		if newest {
			return -c
		}
		return c
	})
	total := len(sessions)
	if hasCursor {
		key, _ := searchHistoryString(searchHistoryMember(cursor, "r"))
		id, _ := searchHistoryString(searchHistoryMember(cursor, "s"))
		sessions = slices.DeleteFunc(sessions, func(s string) bool {
			c := cmp.Or(strings.Compare(files[s].orderKey(newest), key), strings.Compare(s, id))
			if newest {
				return c >= 0
			}
			return c <= 0
		})
	}
	limit = min(max(limit, 1), 50)
	more := len(sessions) > limit
	sessions = sessions[:min(limit, len(sessions))]
	values := []any{}
	for _, id := range sessions {
		r := &files[id].row
		item := jsonvalue.Object{{Key: "session_id", Value: id}, {Key: "title", Value: brokksessionwiki.Redact(r.Title)}, {Key: "tool", Value: r.Tool}, {Key: "project", Value: r.Project}, {Key: "started", Value: searchHistoryOptionalString(r.Started)}, {Key: "ended", Value: searchHistoryOptionalString(r.LastActive)}, {Key: "indexed_at", Value: searchHistoryOptionalString(r.IndexedAt)}, {Key: "total_messages", Value: r.MsgCount}, {Key: "archived", Value: r.Archived}}
		if active, known := historyResponseActive(visibility.ownershipSnapshot(), r); known {
			item.Set("active", active)
		}
		values = append(values, item)
	}
	var next any
	if more && len(sessions) > 0 {
		id := sessions[len(sessions)-1]
		raw, err := jsonvalue.Marshal(jsonvalue.Object{{Key: "v", Value: 1}, {Key: "o", Value: order}, {Key: "s", Value: id}, {Key: "r", Value: files[id].orderKey(newest)}, {Key: "i", Value: nil}, {Key: "f", Value: fingerprint}})
		if err != nil {
			return nil, err
		}
		next = searchHistoryEncode(raw)
	}
	result := jsonvalue.Object{{Key: "mode", Value: "list"}, {Key: "sessions", Value: values}, {Key: "total_matched", Value: total}, {Key: "next_cursor", Value: next}, {Key: "self_omitted", Value: omitted}, {Key: "unresolved_sessions", Value: unresolved}}
	if filteredTime {
		result.Set("time_filter_scope", "session_overlap")
	}
	return searchHistoryFinish(result, unresolved, visibility), nil
}
