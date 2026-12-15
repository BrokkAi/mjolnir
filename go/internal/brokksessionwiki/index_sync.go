// Port of brokk-sessionwiki 0.34.30 src/index.rs (the sync half: index_one,
// restore_unchanged, fold_moved_copy, sync_with_progress, archive_or_prune,
// archive_session), src/index/path_keys.rs and src/index/shared_store.rs.

package brokksessionwiki

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// indexRFC3339 is chrono's `DateTime<Utc>::to_rfc3339()`: seconds, then 3, 6
// or 9 fractional digits only when the value has them, and `+00:00`.
func indexRFC3339(t time.Time) string {
	utc := t.UTC()
	text := utc.Format("2006-01-02T15:04:05")
	switch nanos := utc.Nanosecond(); {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		text += fmt.Sprintf(".%03d", nanos/1_000_000)
	case nanos%1_000 == 0:
		text += fmt.Sprintf(".%06d", nanos/1_000)
	default:
		text += fmt.Sprintf(".%09d", nanos)
	}
	return text + "+00:00"
}

func optionalRFC3339(t *time.Time) any {
	if t == nil {
		return nil
	}
	return indexRFC3339(*t)
}

// errKeptRowsMissing is indexOne refusing a parse whose KeptMessages are not
// all stored: the resume cursor that produced it disagrees with the index.
var errKeptRowsMissing = errors.New("the resume cursor keeps stored messages the index does not hold")

func hasValidActionWitness(tx store.Queryer, key string) (bool, error) {
	return queryBool(tx, `SELECT EXISTS(SELECT 1 FROM files f
		JOIN mj_tool_actions_sessions w ON w.session_id = f.session_id
		WHERE f.path = ?1 AND `+MjToolActionsValidConditionSQL("f", "w")+`)`, key)
}

// indexParsed retains a usable snapshot when a replacement skipped malformed
// records. The guard prevents an older parse from marking a newer index. It
// reports whether the requested key has an indexed row.
func indexParsed(tx store.Queryer, session *Session, key string, mtime, size int64, outputMode ToolOutputMode, resume []byte, known map[string]existingKey) (bool, error) {
	if session.MalformedRecords && !session.Subagent {
		valid, err := hasValidActionWitness(tx, key)
		if err != nil {
			return false, err
		}
		if valid {
			return true, setRefreshStatus(tx, known[key], true, nil)
		}
		if session.Tool == "codex" {
			preserved, err := preserveMovedSnapshot(tx, key, known)
			if err != nil || preserved {
				return false, err
			}
		}
	}
	return true, indexOne(tx, session, key, mtime, size, outputMode, resume)
}

// indexOne inserts one parsed session into the cache tables (files,
// messages, msgs) and tags it if an oh-my-* harness drove it. key is the
// stored path/identity, mtime the change-token, size the byte size (0 for
// shared-store sessions). Shared by the file-per-session and shared-store
// paths. resume is the adapter's cursor for the rows written here (nil for
// none); it is stored in the same row as the rows' count, in the same
// transaction as the rows.
func indexOne(tx store.Queryer, session *Session, key string, mtime, size int64, outputMode ToolOutputMode, resume []byte) error {
	// The parse vouches for the first KeptMessages stored rows without
	// sending them. Check they exist before writing anything, so a caller
	// can answer errKeptRowsMissing by parsing the session in full.
	if session.KeptMessages > 0 {
		var present int
		err := tx.QueryRow("SELECT 1 FROM messages WHERE session_id = ?1 ORDER BY id LIMIT 1 OFFSET ?2",
			session.ID, int64(session.KeptMessages-1)).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: session %s keeps %d stored messages", errKeptRowsMissing, session.ID, session.KeptMessages)
		}
		if err != nil {
			return err
		}
	}
	// A path that was archived (the tool deleted it, now it is back) is live
	// again: this INSERT clears archived_at, and the durable copy is dropped.
	if _, err := tx.Exec("DELETE FROM archive WHERE session_id = ?1", session.ID); err != nil {
		return err
	}
	kind := "main"
	if session.Subagent {
		kind = "sub"
	}
	if _, err := tx.Exec(
		`INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind,
          reader, indexed_at, resume)
         VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14)`,
		key,
		mtime,
		size,
		session.ID,
		session.Tool,
		ProjectKey(session.Project),
		Redact(session.Title),
		optionalRFC3339(session.Started),
		optionalRFC3339(session.Ended),
		int64(session.KeptMessages+len(session.Messages)),
		kind,
		Reader,
		indexRFC3339(time.Now()),
		resume,
	); err != nil {
		return err
	}
	// Messages belong to the session id, not to the path. Another row of the
	// same session (the session's key moved) would otherwise keep a cursor
	// for rows this write is about to replace.
	if _, err := tx.Exec(
		"UPDATE files SET resume = NULL WHERE session_id = ?1 AND path <> ?2 AND resume IS NOT NULL",
		session.ID, key); err != nil {
		return err
	}
	if err := foldMovedCopy(tx, session, key); err != nil {
		return err
	}
	// Normalize once and reuse for the plain row and external-content FTS row:
	// they MUST be byte-identical or FTS delete/rebuild corrupts. Strip
	// secrets before they enter the index, which outlives the original session
	// in archive mode.
	rows := make([]messageRow, len(session.Messages))
	for i, message := range session.Messages {
		row := messageRow{role: message.Role.Label(), text: Redact(NFC(message.Text))}
		if outputMode == ToolOutputModeFull {
			if summary, ok := message.Tool.(*ToolEventSummary); ok {
				if output := summary.Summary.visibleOutput(); output != nil {
					full := Redact(NFC(*output))
					row.fullText = &full
				}
			}
		}
		rows[i] = row
	}
	// A live session usually changed by appending, so most of its stored rows
	// are already right. Rewriting them all would make each sync cost the
	// whole session in FTS work (a trigram delete tokenizes the old text
	// again), so keep the rows that match the new parse and replace only those
	// after the first difference.
	kept, staleFrom, err := storedPrefix(tx, session.ID, session.KeptMessages, rows)
	if err != nil {
		return err
	}
	if err := syncMjToolActions(tx, session, key, mtime, size); err != nil {
		return err
	}
	if staleFrom != nil {
		if err := deleteSessionMsgsFrom(tx, session.ID, *staleFrom); err != nil {
			return err
		}
	}
	// Contract: messages are inserted in transcript order within one
	// transaction, so the autoincrement messages.id is a monotonic proxy for
	// order (preview + the web transcript rely on it). Keep this sequential.
	// The kept rows still exist, so every new id is larger than theirs.
	if err := insertMessages(tx, session.ID, rows[kept:]); err != nil {
		return err
	}
	// Tag sessions an oh-my-* harness drove (it wraps Claude Code / Codex /
	// OpenCode) so they are filterable; recomputed on every reindex.
	switch session.Tool {
	case "claude-code", "codex", "opencode":
		if harness, ok := DetectHarness(session.Project); ok {
			if err := AddTag(tx, session.ID, harness); err != nil {
				return err
			}
		}
	}
	return nil
}

// insertMessages writes rows in order into messages and the external-content
// FTS table, which must hold byte-identical text.
func insertMessages(tx store.Queryer, sessionID string, rows []messageRow) error {
	if len(rows) == 0 {
		return nil
	}
	insertRow, err := tx.Prepare("INSERT INTO messages(session_id, role, text, full_text) VALUES (?1,?2,?3,?4)")
	if err != nil {
		return err
	}
	defer insertRow.Close()
	insertFTS, err := tx.Prepare("INSERT INTO msgs(rowid, text) VALUES (?1,?2)")
	if err != nil {
		return err
	}
	defer insertFTS.Close()
	for _, row := range rows {
		var fullText any
		if row.fullText != nil {
			fullText = *row.fullText
		}
		result, err := insertRow.Exec(sessionID, row.role, row.text, fullText)
		if err != nil {
			return err
		}
		rowid, err := result.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := insertFTS.Exec(rowid, row.text); err != nil {
			return err
		}
	}
	return nil
}

// restoreUnchanged: the source exists again with the exact metadata we
// indexed before it was mistakenly archived. Its searchable rows are still
// present, so restoring the live marker needs no transcript parse or FTS
// rewrite.
func restoreUnchanged(conn store.Queryer, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	// Alias-aware stores already hold a short writer transaction. Reuse it
	// so restoration and identity selection commit together. A connection
	// outside a transaction begins its own.
	db := conn
	var tx *store.Transaction
	if connection, ok := conn.(interface {
		Begin() (*store.Transaction, error)
	}); ok {
		begun, err := connection.Begin()
		if err != nil {
			return err
		}
		tx, db = begun, begun
		defer tx.Rollback()
	}
	for _, key := range keys {
		if _, err := db.Exec(
			"DELETE FROM archive WHERE session_id = (SELECT session_id FROM files WHERE path = ?1)", key); err != nil {
			return err
		}
		if _, err := db.Exec("UPDATE files SET archived_at = NULL WHERE path = ?1", key); err != nil {
			return err
		}
		if _, err := db.Exec(`UPDATE mj_tool_actions_sessions SET archived = 0
			WHERE session_id = (SELECT session_id FROM files WHERE path = ?1)`, key); err != nil {
			return err
		}
	}
	if tx != nil {
		return tx.Commit()
	}
	return nil
}

type movedCopy struct {
	path     string
	sid      string
	count    int64
	archived bool
}

// codexMovedCopies excludes other live copies that still exist on disk.
func codexMovedCopies(tx store.Queryer, key string) ([]movedCopy, error) {
	native, ok := NativeIDOf(key)
	if !ok {
		return nil, nil
	}
	// Not only rows already archived: the old row can still be live when the
	// new one is indexed (its adapter reconciles later). A live row whose
	// file still exists is a second copy, not a move, and is left alone.
	rows, err := tx.Query(
		`SELECT path, session_id, msg_count, archived_at IS NOT NULL FROM files
         WHERE tool = 'codex' AND path <> ?1 AND instr(lower(path), ?2) > 0`, key, native)
	if err != nil {
		return nil, err
	}
	var kept []movedCopy
	for rows.Next() {
		var row movedCopy
		if err := rows.Scan(&row.path, &row.sid, &row.count, &row.archived); err != nil {
			rows.Close()
			return nil, err
		}
		kept = append(kept, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	moved := kept[:0]
	for _, row := range kept {
		if other, ok := NativeIDOf(row.path); ok && other == native && (row.archived || !pathExists(row.path)) {
			moved = append(moved, row)
		}
	}
	return moved, nil
}

// codexMoveIDs is built once from the pre-discovery snapshot. It makes the
// more expensive move check necessary only for a previously indexed UUID.
func codexMoveIDs(known map[string]existingKey) map[string]struct{} {
	ids := make(map[string]struct{})
	for key, row := range known {
		if row.tool == "codex" {
			if id, ok := NativeIDOf(key); ok {
				ids[id] = struct{}{}
			}
		}
	}
	return ids
}

func retryCodexMove(conn store.Queryer, adapter Adapter, key string, ids map[string]struct{}) (bool, error) {
	if adapter.Name() != "codex" {
		return false, nil
	}
	id, ok := NativeIDOf(key)
	if !ok {
		return false, nil
	}
	if _, found := ids[id]; !found {
		return false, nil
	}
	candidates, err := codexMovedCopies(conn, key)
	return len(candidates) != 0, err
}

// preserveMovedSnapshot uses the pre-discovery row as the writer guard. An
// archive-only transition made by reconciliation preserves that identity.
func preserveMovedSnapshot(tx store.Queryer, key string, known map[string]existingKey) (bool, error) {
	candidates, err := codexMovedCopies(tx, key)
	if err != nil {
		return false, err
	}
	preserved := false
	for _, candidate := range candidates {
		valid, err := hasValidActionWitness(tx, candidate.path)
		if err != nil {
			return false, err
		}
		if !valid {
			continue
		}
		preserved = true
		old, found := known[candidate.path]
		if !found {
			continue
		}
		if old.state.archived && !candidate.archived {
			continue
		}
		old.state.archived = candidate.archived
		if err := setRefreshStatus(tx, old, true, nil); err != nil {
			return false, err
		}
	}
	return preserved, nil
}

func recordParseFailure(tx store.Queryer, tool, key string, old existingKey, mtime, size int64, known map[string]existingKey) error {
	if err := setRefreshFailure(tx, old, mtime, size, true); err != nil {
		return err
	}
	if tool == "codex" {
		_, err := preserveMovedSnapshot(tx, key, known)
		return err
	}
	return nil
}

// foldMovedCopy moves curation to a complete Codex replacement when its
// original path is gone, retaining longer archived transcripts.
func foldMovedCopy(tx store.Queryer, session *Session, key string) error {
	if session.Tool != "codex" {
		return nil
	}
	kept, err := codexMovedCopies(tx, key)
	if err != nil {
		return err
	}
	for _, row := range kept {
		if row.sid == session.ID || row.count > int64(session.KeptMessages+len(session.Messages)) {
			continue
		}
		for _, table := range []string{"tags", "notes", "summaries"} {
			if _, err := tx.Exec(
				fmt.Sprintf("UPDATE OR IGNORE %s SET session_id = ?2 WHERE session_id = ?1", table),
				row.sid, session.ID); err != nil {
				return err
			}
		}
		if err := deleteSessionMsgs(tx, row.sid); err != nil {
			return err
		}
		if err := deleteMjToolActions(tx, row.sid); err != nil {
			return err
		}
		for _, table := range []string{"files", "archive", "summaries", "tags", "notes"} {
			if _, err := tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE session_id = ?1", table), row.sid); err != nil {
				return err
			}
		}
	}
	return nil
}

// reportIndexed is the end-of-adapter sync line. Honest about failures:
// "indexed 12/14 (2 failed to parse)" rather than pretending everything
// landed.
func reportIndexed(tool string, total, failed int) {
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "\r[%s] indexed %d/%d (%d failed to parse)    \n", tool, total-failed, total, failed)
	} else {
		fmt.Fprintf(os.Stderr, "\r[%s] indexed %d/%d    \n", tool, total, total)
	}
}

// SyncProgress is one progress report of a sync pass.
type SyncProgress struct {
	Tool     string
	Adapter  int
	Adapters int
	Done     int
	// Total is nil while the adapter's session count is unknown.
	Total *int
}

// SyncWith brings the index up to date with an explicit adapter list instead
// of the built-in registry. Files whose (mtime, size) changed since the last
// run are re-parsed; archived rows whose source has returned unchanged are
// made live again without re-reading the transcript. When since is non-nil,
// unseen sources are indexed only when modified at or after that epoch second,
// except identified Codex moves. Already-indexed changed sources are refreshed
// regardless of age. Deletion reconciliation still sees every file, so a
// bounded run never archives a live session.
//
// A program that embeds this crate can index its own sessions by passing its
// own Adapter alongside All(). Readers without that adapter use the indexed
// transcript; call this again to make later changes to those sessions visible
// to the standalone binary.
func SyncWith(conn *store.Connection, adapters []Adapter, since *int64) error {
	return SyncWithProgress(conn, adapters, since, func(*SyncProgress) {})
}

const knownRowsSQL = `SELECT f.path, f.mtime, f.size, f.archived_at IS NOT NULL, f.session_id, f.rowid,
		COALESCE(w.refresh_failed, 0), f.tool
		FROM files f LEFT JOIN mj_tool_actions_sessions w ON w.session_id = f.session_id AND w.path = f.path`

func scanKnownRow(scanner interface{ Scan(...any) error }) (existingKey, error) {
	var row existingKey
	err := scanner.Scan(&row.key, &row.state.mtime, &row.state.size, &row.state.archived, &row.sessionID, &row.rowid, &row.refreshFailed, &row.tool)
	return row, err
}

// knownRows is the index's view of every stored path before a sync.
func knownRows(conn store.Queryer) (map[string]existingKey, error) {
	rows, err := conn.Query(knownRowsSQL)
	if err != nil {
		return nil, err
	}
	known := map[string]existingKey{}
	for rows.Next() {
		row, err := scanKnownRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		known[row.key] = row
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	return known, rows.Close()
}

func readKnownKey(conn store.Queryer, key string) (existingKey, error) {
	return scanKnownRow(conn.QueryRow(knownRowsSQL+` WHERE f.path = ?1`, key))
}

// SyncWithProgress is SyncWith, reporting progress to onProgress: each
// adapter's start with an unknown total, then its changed-session count and
// each session's completion.
func SyncWithProgress(conn *store.Connection, adapters []Adapter, since *int64, onProgress func(*SyncProgress)) error {
	if err := reparseLargeWindowedSessions(conn); err != nil {
		return err
	}
	// Per-session progress redraws one line with `\r`, which only means
	// anything on a terminal. Redirected into a log it becomes a single line
	// megabytes long, so decide once per sync and skip those writes when
	// stderr is not a terminal. Warnings and the per-tool summary still print.
	progress := term.IsTerminal(os.Stderr.Fd())
	outputMode, err := ReadToolOutputMode(conn)
	if err != nil {
		return err
	}
	known, err := knownRows(conn)
	if err != nil {
		return err
	}
	moveIDs := codexMoveIDs(known)
	archivedTotal := 0
	for adapterIndex, adapter := range adapters {
		tool := adapter.Name()
		report := func(done int, total *int) {
			var copied *int
			if total != nil {
				value := *total
				copied = &value
			}
			onProgress(&SyncProgress{
				Tool:     tool,
				Adapter:  adapterIndex + 1,
				Adapters: len(adapters),
				Done:     done,
				Total:    copied,
			})
		}
		report(0, nil)
		archived, err := syncAdapter(conn, adapter, known, moveIDs, since, outputMode, progress, report)
		if err != nil {
			return err
		}
		archivedTotal += archived
	}

	// The one passive signal that archive is earning its keep: how many
	// sessions we kept this run that the tool deleted, and the running total.
	if archivedTotal > 0 {
		var kept int64
		if err := conn.QueryRow(
			"SELECT count(*) FROM files WHERE kind='main' AND archived_at IS NOT NULL").Scan(&kept); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr,
			"archived %d session(s) the tool removed (%d kept that your tools have deleted)\n", archivedTotal, kept)
	}
	return nil
}

// pendingFile is a discovered file whose change token differs from the
// indexed one.
type pendingFile struct {
	path  string
	mtime int64
	size  int64
	old   existingKey
}

// setRefreshFailure changes only the witness belonging to the observed row.
// A successful concurrent index replaces that row.
func setRefreshFailure(conn store.Queryer, old existingKey, mtime, size int64, failed bool) error {
	return setRefreshStatus(conn, old, failed, &refreshSource{mtime, size})
}

type refreshSource struct{ mtime, size int64 }

func setRefreshStatus(conn store.Queryer, old existingKey, failed bool, source *refreshSource) error {
	if old.sessionID == "" || (!failed && !old.refreshFailed) {
		return nil
	}
	var mtime, size any
	if source != nil {
		mtime, size = source.mtime, source.size
	}
	_, err := conn.Exec(`UPDATE mj_tool_actions_sessions SET refresh_failed = ?1
		WHERE session_id = ?2 AND path = ?3 AND refresh_failed != ?1
		AND ((?1 = 1 AND (?4 IS NULL OR mtime != ?4 OR size != ?5)) OR (?1 = 0 AND mtime = ?4 AND size = ?5))
		AND EXISTS (SELECT 1 FROM files f WHERE f.path = ?3 AND f.session_id = ?2
		AND f.rowid = ?6 AND f.mtime = ?7 AND f.size = ?8 AND (f.archived_at IS NOT NULL) = ?9
		AND (?1 = 1 OR `+MjToolActionsValidConditionSQL("f", "mj_tool_actions_sessions")+`))`,
		failed, old.sessionID, old.key, mtime, size, old.rowid, old.state.mtime, old.state.size, old.state.archived)
	return err
}

// markUnobserved keeps the prior index when discovery is incomplete while
// recording that unseen live sources in this adapter's scope were unverified.
func markUnobserved(conn *store.Connection, adapter Adapter, known map[string]existingKey, missing func(string) bool) error {
	rows, err := conn.Query("SELECT path FROM files WHERE tool = ?1", adapter.Name())
	if err != nil {
		return err
	}
	var pending []existingKey
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		old, found := known[path]
		if found && !old.state.archived && !old.refreshFailed && missing(path) {
			pending = append(pending, old)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, old := range pending {
		if err := setRefreshStatus(tx, old, true, nil); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func unobservedInScope(adapter Adapter, seen []string) func(string) bool {
	observed := make(map[string]struct{}, len(seen))
	for _, path := range seen {
		observed[path] = struct{}{}
	}
	scope, scoped := adapter.ReconcileScope()
	var scopePtr *string
	if scoped {
		scopePtr = &scope
	}
	return func(path string) bool {
		_, found := observed[path]
		return !found && pathInScope(path, scopePtr)
	}
}

func reconcileDiscovery(conn *store.Connection, adapter Adapter, known map[string]existingKey, seen []string, incomplete, storePresent bool) (int, error) {
	if incomplete {
		if err := markUnobserved(conn, adapter, known, unobservedInScope(adapter, seen)); err != nil {
			return 0, err
		}
		warnIncomplete(adapter.Name())
		return 0, nil
	}
	scope, scoped := adapter.ReconcileScope()
	var scopePtr *string
	if scoped {
		scopePtr = &scope
	}
	return archiveOrPrune(conn, adapter.Name(), seen, storePresent, scopePtr)
}

// syncAdapter indexes one adapter and returns how many sessions it newly
// archived.
func syncAdapter(
	conn *store.Connection,
	adapter Adapter,
	known map[string]existingKey,
	moveIDs map[string]struct{},
	since *int64,
	outputMode ToolOutputMode,
	progress bool,
	report func(done int, total *int),
) (int, error) {
	// storePresent tells "the tool pruned some sessions" (root exists, those
	// gone) apart from "the whole store vanished" (uninstall, unmounted) - we
	// must not mass-archive on the latter.
	tool := adapter.Name()
	root, hasRoot := adapter.Root()
	storePresent := hasRoot && pathExists(root)

	// Shared store (e.g. OpenCode's SQLite db): enumerate sessions by key +
	// change-token and re-parse only the changed ones, bypassing the
	// file-per-session path. The token is stored in the `mtime` column (size
	// 0), so the same change comparison works.
	archived, shared, err := sharedStoreSync(conn, adapter, known, sharedStoreOptions{
		since:      since,
		outputMode: outputMode,
		progress:   progress,
		moveIDs:    moveIDs,
	}, report)
	if err != nil {
		return 0, err
	}
	if shared {
		return archived, nil
	}

	discovered := adapter.Discover()
	seen := make([]string, 0, len(discovered.Files))
	var pending []pendingFile
	var restore []string
	for _, file := range discovered.Files {
		info, err := os.Stat(file)
		if err != nil {
			// The file was just discovered, so it exists: a failed stat must
			// keep it in `seen` (dropping it would let reconciliation archive
			// a live session) and mark its witness unverified.
			if old, found := known[file]; found {
				if err := setRefreshStatus(conn, old, true, nil); err != nil {
					return 0, err
				}
			}
			fmt.Fprintf(os.Stderr, "\r[%s] failed to stat %s: %v\n", tool, file, err)
			seen = append(seen, file)
			continue
		}
		var mtime int64
		if modified := info.ModTime(); !modified.Before(time.Unix(0, 0)) {
			mtime = modified.Unix()
		}
		size := info.Size()
		key := file
		old, found := known[key]
		if found {
			if err := setRefreshFailure(conn, old, mtime, size, false); err != nil {
				return 0, err
			}
		}
		retryMove := false
		if !found && since != nil && mtime < *since {
			var err error
			retryMove, err = retryCodexMove(conn, adapter, key, moveIDs)
			if err != nil {
				return 0, err
			}
		}
		switch {
		case found && old.state.archived && old.state.mtime == mtime && old.state.size == size:
			witnessCurrent, err := archivedMjToolActionsWitnessCurrent(conn, key)
			if err != nil {
				return 0, err
			}
			if witnessCurrent {
				restore = append(restore, key)
			} else {
				pending = append(pending, pendingFile{file, mtime, size, old})
			}
		case found && !old.state.archived && old.state.mtime == mtime && old.state.size == size:
			witnessCurrent, err := liveMjToolActionsWitnessCurrent(conn, key)
			if err != nil {
				return 0, err
			}
			if !witnessCurrent {
				pending = append(pending, pendingFile{file, mtime, size, old})
			}
		case found || retryMove || since == nil || mtime >= *since:
			pending = append(pending, pendingFile{file, mtime, size, old})
		}
		seen = append(seen, key)
	}
	if err := restoreUnchanged(conn, restore); err != nil {
		return 0, err
	}
	pendingTotal := len(pending)
	report(0, &pendingTotal)

	archivedHere, err := reconcileDiscovery(conn, adapter, known, seen, discovered.HadError, storePresent)
	if err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return archivedHere, nil
	}
	return archivedHere, indexPendingFiles(conn, adapter, pending, known, outputMode, progress, report)
}

// indexPendingFiles parses and indexes the changed files of one adapter in
// one transaction.
func indexPendingFiles(
	conn *store.Connection,
	adapter Adapter,
	pending []pendingFile,
	known map[string]existingKey,
	outputMode ToolOutputMode,
	progress bool,
	report func(done int, total *int),
) error {
	tool := adapter.Name()
	total := len(pending)
	done, failed := 0, 0
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, file := range pending {
		done++
		if progress {
			fmt.Fprintf(os.Stderr, "\r[%s] indexing %d/%d", tool, done, total)
		}
		// A failed parse is warned, not silently dropped: the user must know
		// a session is missing from the corpus.
		session, err := ParseSession(adapter, file.path)
		if err != nil {
			failed++
			if err := recordParseFailure(tx, tool, file.path, file.old, file.mtime, file.size, known); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, file.path, err)
			report(done, &total)
			continue
		}
		if _, err := indexParsed(tx, session, file.path, file.mtime, file.size, outputMode, nil, known); err != nil {
			return err
		}
		report(done, &total)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	reportIndexed(tool, total, failed)
	return nil
}

// messageRow is one `messages` row as indexOne stores it: role, text,
// full_text.
type messageRow struct {
	role     string
	text     string
	fullText *string
}

// storedPrefix is how many leading rows are already stored for sessionID, in
// order, after the first skipped stored rows (which the parse vouches for and
// which are not read), and the id of the first stored row after them. That id
// is nil when every stored row matched, so the new rows only need appending.
func storedPrefix(conn store.Queryer, sessionID string, skipped int, rows []messageRow) (int, *int64, error) {
	// sameText is rusqlite's `ValueRef` comparison: NULL only matches an
	// absent value, TEXT only the same bytes, and a BLOB or number never.
	sameText := func(stored any, text *string) bool {
		switch value := stored.(type) {
		case nil:
			return text == nil
		case string:
			return text != nil && value == *text
		}
		return false
	}
	// indexOne has checked that the skipped rows exist.
	stored, err := conn.Query(
		"SELECT id, role, text, full_text FROM messages WHERE session_id = ?1 ORDER BY id LIMIT -1 OFFSET ?2",
		sessionID, int64(skipped))
	if err != nil {
		return 0, nil, err
	}
	defer stored.Close()
	kept := 0
	for stored.Next() {
		var id int64
		var role, text, fullText any
		if err := stored.Scan(&id, &role, &text, &fullText); err != nil {
			return 0, nil, err
		}
		same := false
		if kept < len(rows) {
			row := rows[kept]
			same = sameText(role, &row.role) && sameText(text, &row.text) && sameText(fullText, row.fullText)
		}
		if !same {
			return kept, &id, nil
		}
		kept++
	}
	return kept, nil, stored.Err()
}

// deleteSessionMsgs removes all of a session's messages. External-content
// FTS5 requires handing back the old rows on delete.
func deleteSessionMsgs(conn store.Queryer, sessionID string) error {
	return deleteSessionMsgsFrom(conn, sessionID, math.MinInt64)
}

// deleteSessionMsgsFrom deletes the session's messages whose id is firstID or
// larger.
func deleteSessionMsgsFrom(conn store.Queryer, sessionID string, firstID int64) error {
	if _, err := conn.Exec(
		`INSERT INTO msgs(msgs, rowid, text)
         SELECT 'delete', id, text FROM messages WHERE session_id = ?1 AND id >= ?2`,
		sessionID, firstID); err != nil {
		return err
	}
	_, err := conn.Exec("DELETE FROM messages WHERE session_id = ?1 AND id >= ?2", sessionID, firstID)
	return err
}

func pathInScope(key string, scope *string) bool {
	return scope == nil || strings.HasPrefix(key, *scope)
}

// archiveOrPrune reconciles the index with a tool's store after discovery.
// Sessions whose original file disappeared are archived (kept in the durable
// `archive` table and flagged in `files`, with messages left in place so
// search keeps working) instead of deleted - unless SESSIONWIKI_NO_ARCHIVE is
// set or the session has no indexed content, in which case they are pruned as
// before. It returns how many were newly archived.
//
// Guard: if the store root is gone (uninstalled, unmounted), do not touch its
// sessions - that is "the whole store vanished", not "the tool pruned some".
// An existing-but-empty store is a legitimate prune-everything and proceeds.
func archiveOrPrune(conn store.Queryer, tool string, seen []string, storePresent bool, scope *string) (int, error) {
	_, noArchive := os.LookupEnv("SESSIONWIKI_NO_ARCHIVE")
	// A scoped adapter speaks only for the keys under its prefix; everything
	// else under the same tool name belongs to another store and must be left
	// alone. Filtering happens here, not with SQL `LIKE`: keys are paths and
	// `_` is a LIKE wildcard.
	seenSet := map[string]struct{}{}
	for _, key := range seen {
		if pathInScope(key, scope) {
			seenSet[key] = struct{}{}
		}
	}

	rows, err := conn.Query("SELECT path, session_id FROM files WHERE tool = ?1 AND archived_at IS NULL", tool)
	if err != nil {
		return 0, err
	}
	type livePath struct{ path, sid string }
	var allLive []livePath
	for rows.Next() {
		var row livePath
		if err := rows.Scan(&row.path, &row.sid); err != nil {
			rows.Close()
			return 0, err
		}
		allLive = append(allLive, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	// A session still live at a path discovery did return was not deleted;
	// the gone row is a second spelling of it, and archiving it would keep
	// both.
	stillLive := map[string]struct{}{}
	for _, row := range allLive {
		if _, ok := seenSet[row.path]; ok {
			stillLive[row.sid] = struct{}{}
		}
	}
	var gone []livePath
	for _, row := range allLive {
		if !pathInScope(row.path, scope) {
			continue
		}
		if _, ok := seenSet[row.path]; !ok {
			gone = append(gone, row)
		}
	}
	if len(gone) == 0 {
		return 0, nil
	}
	if !storePresent {
		fmt.Fprintf(os.Stderr,
			"[%s] store not found - skipping (%d indexed session(s) left untouched, not archived)\n", tool, len(gone))
		return 0, nil
	}
	// The root exists but discovery returned nothing while we still had live
	// sessions: could be a legitimate prune-everything, but also a transient
	// read failure (permissions, a half-mounted network FS). Archiving keeps
	// the data (reversible on the next good sync), but say so loudly.
	if len(seenSet) == 0 {
		fmt.Fprintf(os.Stderr,
			"[%s] no sessions found on disk but %d were indexed - archiving them; "+
				"if the store is just unreadable right now, they will un-archive on the next sync\n", tool, len(gone))
	}

	archived := 0
	for _, row := range gone {
		if _, ok := stillLive[row.sid]; ok {
			if _, err := conn.Exec("DELETE FROM files WHERE path = ?1", row.path); err != nil {
				return 0, err
			}
			continue
		}
		hasContent := false
		if !noArchive {
			hasContent, err = hasMessages(conn, row.sid)
			if err != nil {
				return 0, err
			}
		}
		if noArchive || !hasContent {
			if _, err := conn.Exec("DELETE FROM files WHERE path = ?1", row.path); err != nil {
				return 0, err
			}
			if err := deleteSessionMsgs(conn, row.sid); err != nil {
				return 0, err
			}
			if err := deleteMjToolActions(conn, row.sid); err != nil {
				return 0, err
			}
		} else {
			if err := archiveSession(conn, row.path, row.sid); err != nil {
				return 0, err
			}
			archived++
		}
	}
	return archived, nil
}

// hasMessages: nothing indexed means nothing to keep: an archived copy would
// hold a title and no transcript.
func hasMessages(conn store.Queryer, sid string) (bool, error) {
	var exists bool
	err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ?1)", sid).Scan(&exists)
	return exists, err
}

// archiveSession copies a session whose original file is gone into the
// durable `archive` table and flags its `files` row. The messages/msgs rows
// are left in place so search keeps working; the archive copy is the
// rebuild-survival backup (replayed by rehydrate_archive after a schema bump).
func archiveSession(conn store.Queryer, path, sid string) error {
	witnessCurrent, err := liveMjToolActionsWitnessCurrent(conn, path)
	if err != nil {
		return err
	}
	rows, err := conn.Query("SELECT role, text, full_text FROM messages WHERE session_id = ?1 ORDER BY id", sid)
	if err != nil {
		return err
	}
	transcript := []any{}
	for rows.Next() {
		var role, text string
		var fullText *string
		if err := rows.Scan(&role, &text, &fullText); err != nil {
			rows.Close()
			return err
		}
		if fullText != nil {
			transcript = append(transcript, []any{role, text, *fullText})
		} else {
			transcript = append(transcript, []any{role, text})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	encoded, err := jsonvalue.Marshal(transcript)
	if err != nil {
		return err
	}
	if _, err := conn.Exec(
		`INSERT OR REPLACE INTO archive
         (session_id, path, mtime, size, tool, project, title, started, ended,
          msg_count, kind, transcript, touched, archived_at)
         SELECT session_id, path, mtime, size, tool, project, title, started, ended,
                msg_count, kind, ?2, '[]', datetime('now')
         FROM files WHERE path = ?1`, path, string(encoded)); err != nil {
		return err
	}
	if _, err = conn.Exec("UPDATE files SET archived_at = datetime('now') WHERE path = ?1", path); err != nil {
		return err
	}
	if !witnessCurrent {
		return deleteMjToolActions(conn, sid)
	}
	_, err = conn.Exec("UPDATE mj_tool_actions_sessions SET archived = 1 WHERE session_id = ?1", sid)
	return err
}
