package sessionwiki

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const tabFileColumns = `f.session_id, f.tool, f.path, f.project, f.title, f.started, f.ended,
	f.msg_count, f.kind, f.archived_at IS NOT NULL AS archived`

type tabSearchFilter struct {
	where string
	args  []any
}

func newTabSearchFilter(tab client.WikiSearchTab, live, active map[string]struct{}, ownership *topLevelSnapshot) (tabSearchFilter, error) {
	childSessions, err := jsonIDs(ownership.childSessionIDs)
	if err != nil {
		return tabSearchFilter{}, err
	}
	childNative, err := jsonIDs(ownership.childNativeIDs)
	if err != nil {
		return tabSearchFilter{}, err
	}
	filter := tabSearchFilter{
		where: `f.kind = 'main'
			AND (f.tool <> ? OR f.session_id NOT IN (SELECT value FROM json_each(?)))
			AND lower(f.session_id) NOT IN (SELECT value FROM json_each(?))
			AND COALESCE(mj_native_id(f.path), '') NOT IN (SELECT value FROM json_each(?))`,
		args: []any{mjolnirTool, childSessions, childNative, childNative},
	}
	switch tab {
	case client.WikiSearchTabSuspended:
		held, err := jsonIDs(live)
		if err != nil {
			return tabSearchFilter{}, err
		}
		running, err := jsonIDs(active)
		if err != nil {
			return tabSearchFilter{}, err
		}
		filter.where += ` AND f.tool = ?
			AND mj_path_session_id(f.path) IN (SELECT value FROM json_each(?))
			AND mj_path_session_id(f.path) NOT IN (SELECT value FROM json_each(?))`
		filter.args = append(filter.args, mjolnirTool, held, running)
	case client.WikiSearchTabImport:
		owned, err := jsonIDs(ownership.nativeToSession)
		if err != nil {
			return tabSearchFilter{}, err
		}
		filter.where += ` AND f.tool <> ? AND f.archived_at IS NULL
			AND COALESCE(mj_native_id(f.path), '') NOT IN (SELECT value FROM json_each(?))`
		filter.args = append(filter.args, mjolnirTool, owned)
	case client.WikiSearchTabArchived:
		held, err := jsonIDs(live)
		if err != nil {
			return tabSearchFilter{}, err
		}
		filter.where += ` AND f.archived_at IS NOT NULL
			AND (f.tool <> ? OR mj_path_session_id(f.path) NOT IN (SELECT value FROM json_each(?)))`
		filter.args = append(filter.args, mjolnirTool, held)
	default:
		return tabSearchFilter{}, fmt.Errorf("unknown SessionWiki search tab %q", tab)
	}
	return filter, nil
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

func queryRowsTabbedFrom(conn store.Queryer, query string, limit int, live, active map[string]struct{}, userOnly bool, recent bool, tab client.WikiSearchTab, ownership *topLevelSnapshot) ([]client.WikiRow, error) {
	conn, release, err := readSnapshot(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	limit = min(max(limit, 1), MaxWikiLimit)
	query = strings.TrimSpace(query)
	filter, err := newTabSearchFilter(tab, live, active, ownership)
	if err != nil {
		return nil, err
	}
	if query == "" {
		statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f WHERE ` + filter.where +
			` ORDER BY COALESCE(f.ended, f.started) DESC, f.session_id LIMIT ?`
		args := append(slices.Clone(filter.args), limit)
		candidates, err := readTabCandidates(conn, statement, args, limit)
		if err != nil {
			return nil, err
		}
		return tabWikiRows(conn, candidates, nil, live)
	}
	if err := ensureSearchTokenizer(conn); err != nil {
		return nil, err
	}

	var candidates []searchCandidate
	found := map[string]struct{}{}
	remaining := func() int { return limit - len(candidates) }
	if !userOnly && idLikeQuery(query) {
		statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f
			WHERE (f.session_id LIKE ? ESCAPE '\' OR mj_native_id(f.path) LIKE ?) AND ` + filter.where +
			` ORDER BY f.session_id LIMIT ?`
		args := []any{escapeIDPrefix(query) + "%", core.ASCIILowercase(query) + "%"}
		args = append(args, filter.args...)
		args = append(args, remaining())
		ids, err := readTabCandidates(conn, statement, args, remaining())
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, ids...)
		for _, hit := range ids {
			found[hit.row.SessionID] = struct{}{}
		}
	}

	var fts *string
	if compiled, ok := compileFTSMatch(parseQuery(query).groups); ok {
		fts = &compiled
	}
	if recent && remaining() > 0 {
		hits, err := recentTabCandidates(conn, fts, userOnly, query, filter, found, remaining())
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, hits...)
	} else if !recent {
		if fts != nil && remaining() > 0 {
			hits, err := rankedTabCandidates(conn, *fts, userOnly, filter, found, remaining())
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, hits...)
			for _, hit := range hits {
				found[hit.row.SessionID] = struct{}{}
			}
		}
		if !userOnly && remaining() > 0 {
			hits, err := namedTabCandidates(conn, query, filter, found, remaining())
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, hits...)
		}
	}
	if err := fillTabCandidateRows(conn, candidates); err != nil {
		return nil, err
	}
	return tabWikiRows(conn, candidates, fts, live)
}

func rankedTabCandidates(conn store.Queryer, fts string, userOnly bool, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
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
	return readTabCandidateKeys(conn, statement, args, limit)
}

func recentTabCandidates(conn store.Queryer, fts *string, userOnly bool, query string, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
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
			WHERE (f.title LIKE ? ESCAPE '\' OR f.project LIKE ? ESCAPE '\')
				AND `+filter.where+`
				AND f.session_id NOT IN (SELECT value FROM json_each(?))`)
		args = append(args, likeContains(query), likeContains(query))
		args = append(args, filter.args...)
		args = append(args, excluded)
	}
	if len(branches) == 0 {
		return []searchCandidate{}, nil
	}
	statement := `WITH candidates AS (` + strings.Join(branches, " UNION ALL ") + `)
		SELECT MAX(message_id), session_id
		FROM candidates GROUP BY session_id
		ORDER BY COALESCE(ended, started) DESC, session_id LIMIT ?`
	args = append(args, limit)
	return readTabCandidateKeys(conn, statement, args, limit)
}

func namedTabCandidates(conn store.Queryer, query string, filter tabSearchFilter, found map[string]struct{}, limit int) ([]searchCandidate, error) {
	excluded, err := jsonIDs(found)
	if err != nil {
		return nil, err
	}
	statement := `SELECT NULL, ` + tabFileColumns + ` FROM files f
		WHERE (f.title LIKE ? ESCAPE '\' OR f.project LIKE ? ESCAPE '\') AND ` + filter.where + `
			AND f.session_id NOT IN (SELECT value FROM json_each(?))
		ORDER BY COALESCE(f.ended, f.started) DESC, f.session_id LIMIT ?`
	args := []any{likeContains(query), likeContains(query)}
	args = append(args, filter.args...)
	args = append(args, excluded, limit)
	return readTabCandidates(conn, statement, args, limit)
}

func readTabCandidateKeys(conn store.Queryer, statement string, args []any, limit int) ([]searchCandidate, error) {
	prepared, err := conn.Prepare(statement)
	if err != nil {
		return nil, err
	}
	defer prepared.Close()
	rows, err := prepared.Query(args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]searchCandidate, 0, limit)
	seen := map[string]struct{}{}
	for rows.Next() {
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

func fillTabCandidateRows(conn store.Queryer, candidates []searchCandidate) error {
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
	rows, err := readTabCandidates(conn, statement, []any{encoded}, len(ids))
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

func readTabCandidates(conn store.Queryer, statement string, args []any, limit int) ([]searchCandidate, error) {
	prepared, err := conn.Prepare(statement)
	if err != nil {
		return nil, err
	}
	defer prepared.Close()
	rows, err := prepared.Query(args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]searchCandidate, 0, limit)
	seen := map[string]struct{}{}
	for rows.Next() {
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

func tabWikiRows(conn store.Queryer, candidates []searchCandidate, fts *string, live map[string]struct{}) ([]client.WikiRow, error) {
	var snippetOf *sql.Stmt
	var err error
	if fts != nil {
		snippetOf, err = conn.Prepare("SELECT snippet(msgs, 0, char(2), char(3), char(8230), 18) FROM msgs WHERE msgs.rowid = ?1 AND msgs MATCH ?2")
		if err != nil {
			return nil, err
		}
		defer snippetOf.Close()
	}
	rows := make([]client.WikiRow, 0, len(candidates))
	for _, hit := range candidates {
		if hit.messageID == 0 || snippetOf == nil {
			rows = append(rows, wikiRow(hit.row, nil, live))
			continue
		}
		var snippet string
		if err := snippetOf.QueryRow(hit.messageID, *fts).Scan(&snippet); err != nil {
			return nil, err
		}
		plain := strings.NewReplacer("\u0002", "", "\u0003", "").Replace(snippet)
		if redacted := brokksessionwiki.Redact(plain); redacted != plain {
			snippet = redacted
		}
		rows = append(rows, wikiRow(hit.row, &snippet, live))
	}
	if err := fillSessionTags(conn, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func idLikeQuery(query string) bool {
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
