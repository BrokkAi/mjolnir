package sessionwiki

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const tabFileColumns = `f.session_id, f.tool, f.path, f.project, f.title, f.started, f.ended,
	f.msg_count, f.kind, f.archived_at IS NOT NULL AS archived`

type tabSearchFilter struct {
	where     string
	args      []any
	nativeIDs map[string]string
	// titled is the admitted sessions whose title or project contains the
	// query, as a JSON array for SQL. Matched here, in Go, so case folds for
	// all of Unicode as it does elsewhere (strToLowercase), not only ASCII.
	titled string
	// copyOf maps each admitted session that has another indexed copy of
	// the same native session to that session's key; surplus is how many
	// copies beyond the first exist, so a page fetched that much larger
	// still fills after onePerCopy drops them.
	copyOf  map[string]string
	surplus int
}

// onePerCopy keeps, in page order, the first candidate of each native
// session and at most limit candidates.
func (f *tabSearchFilter) onePerCopy(candidates []searchCandidate, limit int) []searchCandidate {
	kept := candidates[:0]
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		if len(kept) >= limit {
			break
		}
		if key, copied := f.copyOf[candidate.row.SessionID]; copied {
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		kept = append(kept, candidate)
	}
	return kept
}

func newTabSearchFilter(ctx context.Context, conn contextQueryer, tab client.WikiSearchTab, query string, live, active map[string]struct{}, visibility *queryVisibility) (tabSearchFilter, error) {
	switch tab {
	case client.WikiSearchTabSuspended, client.WikiSearchTabImport, client.WikiSearchTabArchived:
	default:
		return tabSearchFilter{}, fmt.Errorf("unknown SessionWiki search tab %q", tab)
	}
	ownership := visibility.ownershipSnapshot()
	needle := strToLowercase(query)
	rows, err := conn.QueryContext(ctx, "SELECT session_id, tool, path, kind, archived_at IS NOT NULL, title, project, mtime, size FROM files")
	if err != nil {
		return tabSearchFilter{}, err
	}
	defer rows.Close()
	included := map[string]struct{}{}
	excluded := map[string]struct{}{}
	nativeIDs := map[string]string{}
	titled := map[string]struct{}{}
	// Two indexed copies of one native transcript join the same Import row.
	// Every copy stays searchable (their contents can differ); the page
	// keeps the first matching copy of each session (see onePerCopy).
	importCopies := map[string][]string{}
	importable := map[string]struct{}{}
	archivedCopies := map[string]string{}
	archivedTitled := map[string]bool{}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return tabSearchFilter{}, err
		}
		var sessionID, tool, path, kind, title, project string
		var archived bool
		var mtime, size int64
		if err := rows.Scan(&sessionID, &tool, &path, &kind, &archived, &title, &project, &mtime, &size); err != nil {
			return tabSearchFilter{}, err
		}
		if _, nativeID, ok := brokksessionwiki.ResolveWikiNative(tool, path, nil, nil); ok {
			nativeIDs[sessionID] = core.ASCIILowercase(nativeID)
		}
		row := brokksessionwiki.SessionRow{SessionID: sessionID, Tool: tool, Path: path, Project: project, Title: title, Kind: kind, Archived: archived}
		childChecked, child := false, false
		isChild := func() bool {
			if !childChecked {
				child = tabChild(visibility, &row, mtime, size)
				childChecked = true
			}
			return child
		}
		if (tab == client.WikiSearchTabArchived || tab == client.WikiSearchTabImport) && tabAdmitsSession(client.WikiSearchTabImport, sessionID, tool, path, project, kind, archived, live, active, ownership) && !isChild() {
			if key, ok := tabNativeKey(tool, path); ok {
				importable[key] = struct{}{}
			}
		}
		// On Import, retained copies become candidates only if a live copy
		// of the same conversation passes the actual Import rule.
		if tab == client.WikiSearchTabImport && archived && tabAdmitsSession(client.WikiSearchTabArchived, sessionID, tool, path, project, kind, archived, live, active, ownership) && !isChild() {
			if key, ok := tabNativeKey(tool, path); ok {
				archivedCopies[sessionID] = key
				archivedTitled[sessionID] = strings.Contains(strToLowercase(title), needle) || strings.Contains(strToLowercase(project), needle)
			}
		}
		if tabAdmitsSession(tab, sessionID, tool, path, project, kind, archived, live, active, ownership) {
			if isChild() {
				excluded[sessionID] = struct{}{}
				continue
			}
			if tab == client.WikiSearchTabImport {
				if key, ok := tabNativeKey(tool, path); ok {
					importCopies[key] = append(importCopies[key], sessionID)
				}
			} else if tab == client.WikiSearchTabArchived {
				if key, ok := tabNativeKey(tool, path); ok {
					archivedCopies[sessionID] = key
				}
			}
			included[sessionID] = struct{}{}
			if strings.Contains(strToLowercase(title), needle) || strings.Contains(strToLowercase(project), needle) {
				titled[sessionID] = struct{}{}
			}
		} else {
			excluded[sessionID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return tabSearchFilter{}, err
	}
	if err := ctx.Err(); err != nil {
		return tabSearchFilter{}, err
	}
	for id, key := range archivedCopies {
		if _, ok := importable[key]; ok {
			if tab == client.WikiSearchTabImport {
				delete(excluded, id)
				included[id] = struct{}{}
				if archivedTitled[id] {
					titled[id] = struct{}{}
				}
				importCopies[key] = append(importCopies[key], id)
			} else {
				delete(included, id)
				delete(titled, id)
				excluded[id] = struct{}{}
			}
		}
	}
	titledIDs, err := jsonIDs(titled)
	if err != nil {
		return tabSearchFilter{}, err
	}
	copyOf := map[string]string{}
	surplus := 0
	for key, sessions := range importCopies {
		if len(sessions) < 2 {
			continue
		}
		surplus += len(sessions) - 1
		for _, sessionID := range sessions {
			copyOf[sessionID] = key
		}
	}
	// The smaller set is the cheaper membership probe. Classification happens
	// once per indexed file, never once per matching message.
	if len(included) <= len(excluded) {
		ids, err := jsonIDs(included)
		return tabSearchFilter{where: "f.session_id IN (SELECT value FROM json_each(?))", args: []any{ids}, nativeIDs: nativeIDs, titled: titledIDs, copyOf: copyOf, surplus: surplus}, err
	}
	ids, err := jsonIDs(excluded)
	return tabSearchFilter{where: "f.session_id NOT IN (SELECT value FROM json_each(?))", args: []any{ids}, nativeIDs: nativeIDs, titled: titledIDs, copyOf: copyOf, surplus: surplus}, err
}

func tabNativeKey(tool, path string) (string, bool) {
	harness, id, ok := brokksessionwiki.ResolveWikiNative(tool, path, nil, nil)
	return string(harness) + "\x00" + id, ok
}

func tabAdmitsSession(tab client.WikiSearchTab, sessionID, tool, path, project, kind string, archived bool, live, active map[string]struct{}, ownership *topLevelSnapshot) bool {
	if kind != "main" {
		return false
	}
	if tool == mjolnirTool {
		if _, child := ownership.childSessionIDs[sessionID]; child {
			return false
		}
	}
	if _, child := ownership.childNativeIDs[core.ASCIILowercase(sessionID)]; child {
		return false
	}
	nativeID, hasNativeID := brokksessionwiki.NativeIDOf(path)
	if hasNativeID {
		if _, child := ownership.childNativeIDs[nativeID]; child {
			return false
		}
	}
	heldID := sessionIDFromIndexPath(path)
	_, held := live[heldID]
	switch tab {
	case client.WikiSearchTabSuspended:
		if tool != mjolnirTool || !held {
			return false
		}
		_, running := active[heldID]
		return !running
	case client.WikiSearchTabImport:
		if tool == mjolnirTool || archived {
			return false
		}
		harness, importID, known := brokksessionwiki.ResolveWikiNative(tool, path, nil, nil)
		if !known || !mjimport.SupportsNativeSessionImport(harness) {
			return false
		}
		if slices.ContainsFunc(ownership.localCheckoutRoots, func(root string) bool {
			return core.PathStartsWith(project, root)
		}) {
			return false
		}
		_, owned := ownership.adoptedNative[store.NativeConversationKey{Harness: harness, NativeSessionID: importID}]
		return !owned
	case client.WikiSearchTabArchived:
		return archived && (tool != mjolnirTool || !held)
	default:
		return false
	}
}

func jsonIDs[V any](set map[string]V) (string, error) {
	ids := slices.Sorted(maps.Keys(set))
	if ids == nil {
		ids = []string{}
	}
	encoded, err := core.SerdeJSON(ids)
	if err != nil {
		return "", fmt.Errorf("encode SessionWiki search IDs: %w", err)
	}
	return string(encoded), nil
}

func queryRowsTabbedFrom(ctx context.Context, source store.Queryer, query string, limit int, live, active map[string]struct{}, userOnly bool, recent bool, tab client.WikiSearchTab, visibility *queryVisibility, hasSession func(string) bool) ([]client.WikiRow, error) {
	conn, release, err := readSnapshot(source)
	if err != nil {
		return nil, err
	}
	defer release()
	limit = min(max(limit, 1), MaxWikiLimit)
	query = strings.TrimSpace(query)
	filter, err := newTabSearchFilter(ctx, conn, tab, query, live, active, visibility)
	if err != nil {
		return nil, err
	}
	pageLimit := limit
	limit += filter.surplus
	if query == "" {
		statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f WHERE ` + filter.where +
			` ORDER BY COALESCE(f.ended, f.started) DESC, f.session_id LIMIT ?`
		args := append(slices.Clone(filter.args), limit)
		candidates, err := readTabCandidates(ctx, conn, statement, args, limit)
		if err != nil {
			return nil, err
		}
		return tabWikiRows(ctx, conn, filter.onePerCopy(candidates, pageLimit), nil, hasSession)
	}
	if err := ensureSearchTokenizerContext(ctx, conn); err != nil {
		return nil, err
	}

	var candidates []searchCandidate
	found := map[string]struct{}{}
	idMatches := map[string]struct{}{}
	remaining := func() int { return limit - len(candidates) }
	if !userOnly && idLikeQuery(query) {
		nativeMatches := map[string]struct{}{}
		prefix := core.ASCIILowercase(query)
		for sessionID, nativeID := range filter.nativeIDs {
			if strings.HasPrefix(nativeID, prefix) {
				nativeMatches[sessionID] = struct{}{}
			}
		}
		encodedNative, err := jsonIDs(nativeMatches)
		if err != nil {
			return nil, err
		}
		statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f
			WHERE (f.session_id LIKE ? ESCAPE '\' OR f.session_id IN (SELECT value FROM json_each(?))) AND ` + filter.where +
			` ORDER BY f.session_id LIMIT ?`
		args := []any{escapeIDPrefix(query) + "%", encodedNative}
		args = append(args, filter.args...)
		args = append(args, remaining())
		ids, err := readTabCandidates(ctx, conn, statement, args, remaining())
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, ids...)
		for _, hit := range ids {
			found[hit.row.SessionID] = struct{}{}
			idMatches[hit.row.SessionID] = struct{}{}
		}
	}

	var fts *string
	if compiled, ok := compileFTSMatch(parseQuery(query).groups); ok {
		fts = &compiled
	}
	if recent && remaining() > 0 {
		hits, err := recentTabCandidates(ctx, conn, fts, userOnly, filter, found, remaining())
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, hits...)
	} else if !recent {
		if fts != nil && remaining() > 0 {
			hits, err := rankedTabCandidates(ctx, conn, *fts, userOnly, filter, found, remaining())
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, hits...)
			for _, hit := range hits {
				found[hit.row.SessionID] = struct{}{}
			}
		}
		if !userOnly && remaining() > 0 {
			hits, err := namedTabCandidates(ctx, conn, filter, found, remaining())
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, hits...)
		}
	}
	candidates = filter.onePerCopy(candidates, pageLimit)
	if fts != nil && len(idMatches) > 0 {
		selected := map[string]struct{}{}
		for _, candidate := range candidates {
			if _, ok := idMatches[candidate.row.SessionID]; ok {
				selected[candidate.row.SessionID] = struct{}{}
			}
		}
		if len(selected) > 0 {
			ids, err := jsonIDs(selected)
			if err != nil {
				return nil, err
			}
			matches, err := rankedTabCandidates(ctx, conn, *fts, userOnly, tabSearchFilter{where: "f.session_id IN (SELECT value FROM json_each(?))", args: []any{ids}}, nil, len(selected))
			if err != nil {
				return nil, err
			}
			messageOf := make(map[string]int64, len(matches))
			for _, match := range matches {
				messageOf[match.row.SessionID] = match.messageID
			}
			for index := range candidates {
				if messageID, ok := messageOf[candidates[index].row.SessionID]; ok {
					candidates[index].messageID = messageID
				}
			}
		}
	}
	if err := fillTabCandidateRows(ctx, conn, candidates); err != nil {
		return nil, err
	}
	return tabWikiRows(ctx, conn, candidates, fts, hasSession)
}

func rankedTabCandidates(ctx context.Context, conn contextQueryer, fts string, userOnly bool, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
	excluded, err := jsonIDs(found)
	if err != nil {
		return nil, err
	}
	statement := `WITH scored AS MATERIALIZED (
			SELECT m.id AS message_id, m.session_id AS session_id, bm25(msgs) AS score
			FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid
			JOIN files f ON f.session_id = m.session_id
			WHERE msgs MATCH ? AND m.role IN ('user', 'assistant') AND (? = 0 OR m.role = 'user')
				AND ` + filter.where + `
				AND f.session_id NOT IN (SELECT value FROM json_each(?))
		)
		SELECT message_id, session_id FROM (
			SELECT message_id, session_id, min(score) AS best_score FROM scored GROUP BY session_id
		) ORDER BY best_score, session_id LIMIT ?`
	args := []any{fts, sqlFlag(userOnly)}
	args = append(args, filter.args...)
	args = append(args, excluded, limit)
	// MATERIALIZED makes bm25 available to the aggregate, so SQL reads every
	// match but returns only the page's best session and message IDs.
	return readTabCandidateKeys(ctx, conn, statement, args, limit)
}

func recentTabCandidates(ctx context.Context, conn contextQueryer, fts *string, userOnly bool, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
	excluded, err := jsonIDs(found)
	if err != nil {
		return nil, err
	}
	var branches []string
	var args []any
	if fts != nil {
		branches = append(branches, `SELECT m.id AS message_id, m.session_id, f.ended, f.started
			FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid
			JOIN files f ON f.session_id = m.session_id
			WHERE msgs MATCH ? AND m.role IN ('user', 'assistant') AND (? = 0 OR m.role = 'user')
				AND `+filter.where+`
				AND f.session_id NOT IN (SELECT value FROM json_each(?))`)
		args = append(args, *fts, sqlFlag(userOnly))
		args = append(args, filter.args...)
		args = append(args, excluded)
	}
	if !userOnly {
		branches = append(branches, `SELECT NULL AS message_id, f.session_id, f.ended, f.started FROM files f
			WHERE f.session_id IN (SELECT value FROM json_each(?))
				AND f.session_id NOT IN (SELECT value FROM json_each(?))`)
		args = append(args, filter.titled, excluded)
	}
	if len(branches) == 0 {
		return []searchCandidate{}, nil
	}
	statement := `WITH candidates AS (` + strings.Join(branches, " UNION ALL ") + `)
		SELECT MAX(message_id), session_id
		FROM candidates GROUP BY session_id
		ORDER BY COALESCE(ended, started) DESC, session_id LIMIT ?`
	args = append(args, limit)
	return readTabCandidateKeys(ctx, conn, statement, args, limit)
}

func namedTabCandidates(ctx context.Context, conn contextQueryer, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
	excluded, err := jsonIDs(found)
	if err != nil {
		return nil, err
	}
	statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f
		WHERE f.session_id IN (SELECT value FROM json_each(?))
			AND f.session_id NOT IN (SELECT value FROM json_each(?))
		ORDER BY COALESCE(f.ended, f.started) DESC, f.session_id LIMIT ?`
	args := []any{filter.titled, excluded, limit}
	return readTabCandidates(ctx, conn, statement, args, limit)
}

func readTabCandidateKeys(ctx context.Context, conn contextQueryer, statement string, args []any, limit int) ([]searchCandidate, error) {
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]searchCandidate, 0, limit)
	seen := map[string]struct{}{}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var messageID sql.NullInt64
		var sessionID string
		if err := rows.Scan(&messageID, &sessionID); err != nil {
			return nil, err
		}
		if _, duplicate := seen[sessionID]; duplicate {
			continue
		}
		seen[sessionID] = struct{}{}
		candidate := searchCandidate{messageID: messageID.Int64}
		candidate.row.SessionID = sessionID
		candidates = append(candidates, candidate)
		if len(candidates) == limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func fillTabCandidateRows(ctx context.Context, conn contextQueryer, candidates []searchCandidate) error {
	if len(candidates) == 0 {
		return nil
	}
	ids := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		ids[candidate.row.SessionID] = struct{}{}
	}
	encoded, err := jsonIDs(ids)
	if err != nil {
		return err
	}
	statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f
		WHERE f.session_id IN (SELECT value FROM json_each(?))`
	rows, err := readTabCandidates(ctx, conn, statement, []any{encoded}, len(ids))
	if err != nil {
		return err
	}
	metadata := make(map[string]brokksessionwiki.SessionRow, len(rows))
	for _, row := range rows {
		metadata[row.row.SessionID] = row.row
	}
	for index := range candidates {
		id := candidates[index].row.SessionID
		row, ok := metadata[id]
		if !ok {
			return fmt.Errorf("indexed session %s disappeared from its read snapshot", id)
		}
		candidates[index].row = row
	}
	return nil
}

func readTabCandidates(ctx context.Context, conn contextQueryer, statement string, args []any, limit int) ([]searchCandidate, error) {
	rows, err := conn.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]searchCandidate, 0, limit)
	seen := map[string]struct{}{}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var messageID sql.NullInt64
		var candidate searchCandidate
		row := &candidate.row
		if err := rows.Scan(&messageID, &row.SessionID, &row.Tool, &row.Path, &row.Project, &row.Title, &row.Started, &row.Ended, &row.MsgCount, &row.Kind, &row.Archived); err != nil {
			return nil, err
		}
		candidate.messageID = messageID.Int64
		if _, duplicate := seen[row.SessionID]; duplicate {
			continue
		}
		seen[row.SessionID] = struct{}{}
		candidates = append(candidates, candidate)
		if len(candidates) == limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func tabWikiRows(ctx context.Context, conn contextQueryer, candidates []searchCandidate, fts *string, hasSession func(string) bool) ([]client.WikiRow, error) {
	rows := make([]client.WikiRow, 0, len(candidates))
	for _, hit := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hit.messageID == 0 || fts == nil {
			row := wikiRow(hit.row, nil, hasSession)
			row.Ended = hit.row.Ended
			rows = append(rows, row)
			continue
		}
		var snippet string
		if err := conn.QueryRowContext(ctx, "SELECT snippet(msgs, 0, char(2), char(3), char(8230), 18) FROM msgs WHERE msgs.rowid = ?1 AND msgs MATCH ?2", hit.messageID, *fts).Scan(&snippet); err != nil {
			return nil, err
		}
		plain := strings.NewReplacer("\u0002", "", "\u0003", "").Replace(snippet)
		if redacted := brokksessionwiki.Redact(plain); redacted != plain {
			snippet = redacted
		}
		row := wikiRow(hit.row, &snippet, hasSession)
		row.Ended = hit.row.Ended
		rows = append(rows, row)
	}
	if err := fillSessionTags(ctx, conn, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func idLikeQuery(query string) bool {
	if strings.HasPrefix(core.ASCIILowercase(query), "ses_") {
		if len(query) < core.ShortIDLen {
			return false
		}
		for _, character := range query[4:] {
			if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9') {
				return false
			}
		}
		return true
	}
	hexDigits := 0
	for _, character := range query {
		isHex := character < 0x80 && strings.ContainsRune("0123456789abcdefABCDEF", character)
		if isHex {
			hexDigits++
		} else if character != '-' {
			return false
		}
	}
	return hexDigits >= core.ShortIDLen
}

func escapeIDPrefix(query string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
}

// The ownership decision is current per query; only the native file decision
// is cached against the index's own change token. Only a decision is cached:
// a source that could not be read is tried again on the next search, since
// restoring access does not change the index's token.
// One entry per indexed source: a newer index revision replaces the entry
// rather than adding one, so the memo grows with the number of sources.
type tabChildKey struct{ id, path string }
type tabChildDecision struct {
	mtime, size int64
	child       bool
	archived    bool
}

var tabChildMemo = struct {
	sync.Mutex
	entries map[tabChildKey]tabChildDecision
}{entries: make(map[tabChildKey]tabChildDecision)}

func tabChild(v *queryVisibility, row *brokksessionwiki.SessionRow, mtime, size int64) bool {
	if err := v.ctx.Err(); err != nil {
		return true
	}
	if v.ownership.ownsIndexedChild(row.SessionID, row.Path, row.Tool, row.Kind) {
		return true
	}
	child, _, err := tabNativeChild(v.ctx, row, mtime, size, v.cache)
	if err != nil {
		if v.ctx.Err() != nil {
			return true
		}
		slog.Warn("skipping an indexed session whose source could not be classified; the next search tries again", "session_id", row.SessionID, "error", err.Error())
		v.notice(fmt.Sprintf("session %s was skipped: its source could not be classified (%s)", row.SessionID, rootCause(err)))
		return true
	}
	return child
}

func tabNativeChild(ctx context.Context, row *brokksessionwiki.SessionRow, mtime, size int64, cache *mjimport.NativeScanCache) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	// The index stores whole-second times and also compares size, so both
	// make up its change token. Archive status also changes the classifier.
	// The lock guards the map only: reading a
	// source happens outside it, so a slow file never holds up another
	// search, and two searches that miss together both read it.
	key := tabChildKey{row.SessionID, row.Path}
	tabChildMemo.Lock()
	decision, found := tabChildMemo.entries[key]
	tabChildMemo.Unlock()
	if found && decision.mtime == mtime && decision.size == size && decision.archived == row.Archived {
		return decision.child, false, nil
	}
	child, definitive, err := childDecisionContext(ctx, row, &topLevelSnapshot{}, cache)
	if err != nil {
		return false, true, err
	}
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if definitive {
		tabChildMemo.Lock()
		tabChildMemo.entries[key] = tabChildDecision{mtime: mtime, size: size, child: child, archived: row.Archived}
		tabChildMemo.Unlock()
	}
	return child, true, nil
}

// warmTabChildren reads the indexer's snapshot after sync. Ownership is
// checked at search time; these are only the native file decisions.
func warmTabChildren(ctx context.Context, conn store.Queryer, cache *mjimport.NativeScanCache) error {
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return nil
	}
	started := time.Now()
	rows, err := conn.Query("SELECT session_id, tool, path, mtime, size, archived_at IS NOT NULL FROM files WHERE kind = 'main'")
	if err != nil {
		return err
	}
	defer rows.Close()
	worked, failed := 0, 0
	for rows.Next() {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return nil
		}
		row := brokksessionwiki.SessionRow{Kind: "main"}
		var mtime, size int64
		if err := rows.Scan(&row.SessionID, &row.Tool, &row.Path, &mtime, &size, &row.Archived); err != nil {
			return err
		}
		kind, ok := harnessForTool(row.Tool)
		if !ok || (kind != core.HarnessKindCodex && kind != core.HarnessKindClaude) {
			continue
		}
		_, didWork, err := tabNativeChild(ctx, &row, mtime, size, cache)
		if didWork {
			worked++
		}
		if err != nil {
			failed++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	level := slog.LevelDebug
	if worked > 0 {
		level = slog.LevelInfo
	}
	slog.Log(context.Background(), level, "SessionWiki child cache warm-up finished", "count", worked, "failed", failed, "duration_ms", time.Since(started).Milliseconds())
	return nil
}
