package sessionwiki

import (
	"context"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type nativeBackfillRow struct {
	rowid                 int64
	sessionID, path, tool string
	mtime, size           int64
	indexedAt             *string
}

// backfillNativeIDs processes one snapshot and write transaction per row.
func backfillNativeIDs(ctx context.Context, conn *store.Connection, catalogs []*brokksessionwiki.SourceCatalog) (int, error) {
	return backfillNativeIDsWith(ctx, conn, catalogs, mjimport.NativeSessionIDFromPathDefinitive)
}

func backfillNativeIDsWith(ctx context.Context, conn *store.Connection, catalogs []*brokksessionwiki.SourceCatalog, resolve func(core.HarnessKind, string) (string, bool, bool)) (int, error) {
	started := time.Now()
	rows, err := conn.Query(`SELECT rowid, session_id, path, tool, mtime, size, indexed_at FROM files WHERE archived_at IS NULL AND native_id IS NULL`)
	if err != nil {
		return 0, err
	}
	tools := map[string]struct{}{}
	for _, catalog := range catalogs {
		tools[catalog.Name()] = struct{}{}
	}
	var candidates []nativeBackfillRow
	for rows.Next() {
		var row nativeBackfillRow
		if err := rows.Scan(&row.rowid, &row.sessionID, &row.path, &row.tool, &row.mtime, &row.size, &row.indexedAt); err != nil {
			rows.Close()
			return 0, err
		}
		if _, known := tools[row.tool]; known {
			if _, ok := harnessForTool(row.tool); ok {
				candidates = append(candidates, row)
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		logNativeBackfill(started, 0)
		return 0, nil
	}
	revisions := make(map[brokksessionwiki.SourceRevision]struct{}, len(candidates))
	for _, row := range candidates {
		revisions[brokksessionwiki.SourceRevision{Tool: row.tool, Path: row.path, Mtime: row.mtime, Size: row.size}] = struct{}{}
	}
	selection, err := brokksessionwiki.SelectSources(ctx, conn, catalogs, revisions)
	if err != nil {
		return 0, err
	}
	before, err := brokksessionwiki.SourceRevisions(ctx, conn, selection.Stores)
	if err != nil {
		return 0, err
	}
	resolved := map[int64]string{}
	fileRows := map[int64]struct{}{}
	sharedRead := false
	for _, row := range candidates {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return 0, nil
		}
		revision := brokksessionwiki.SourceRevision{Tool: row.tool, Path: row.path, Mtime: row.mtime, Size: row.size}
		_, shared := before[revision]
		_, file := selection.Files[revision]
		if shared {
			file = false
		}
		if file {
			mtime, size, err := brokksessionwiki.FileChangeToken(row.path)
			if err != nil || mtime != row.mtime || size != row.size {
				continue
			}
		} else if !shared {
			continue
		}
		kind, ok := harnessForTool(row.tool)
		if !ok {
			continue
		}
		id, ok, definitive := resolve(kind, row.path)
		if !ok || !definitive || id == "" {
			continue
		}
		if file {
			mtime, size, err := brokksessionwiki.FileChangeToken(row.path)
			if err != nil || mtime != row.mtime || size != row.size {
				continue
			}
			fileRows[row.rowid] = struct{}{}
		} else {
			sharedRead = true
		}
		resolved[row.rowid] = id
	}
	if len(resolved) == 0 {
		logNativeBackfill(started, 0)
		return 0, nil
	}
	var after map[brokksessionwiki.SourceRevision]struct{}
	if sharedRead {
		after, err = brokksessionwiki.SourceRevisions(ctx, conn, selection.Stores)
		if err != nil {
			return 0, err
		}
	}
	updated, err := backfillNativeRows(ctx, conn, candidates, func(ctx context.Context, conn *store.Connection, row nativeBackfillRow) (bool, error) {
		id, ok := resolved[row.rowid]
		if !ok {
			return false, nil
		}
		if _, file := fileRows[row.rowid]; !file {
			revision := brokksessionwiki.SourceRevision{Tool: row.tool, Path: row.path, Mtime: row.mtime, Size: row.size}
			if _, ok := after[revision]; !ok {
				return false, nil
			}
		}
		return commitNativeID(ctx, conn, row, id)
	})
	if err != nil {
		return updated, err
	}
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return updated, nil
	}
	logNativeBackfill(started, updated)
	return updated, nil
}

func logNativeBackfill(started time.Time, updated int) {
	level := slog.LevelDebug
	if updated > 0 {
		level = slog.LevelInfo
	}
	slog.Log(context.Background(), level, "SessionWiki native identity backfill finished", "count", updated, "duration_ms", time.Since(started).Milliseconds())
}

func backfillNativeRows(ctx context.Context, conn *store.Connection, candidates []nativeBackfillRow, fill func(context.Context, *store.Connection, nativeBackfillRow) (bool, error)) (int, error) {
	updated := 0
	for _, row := range candidates {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return updated, nil
		}
		worked, err := fill(ctx, conn, row)
		if store.IsBusyError(err) {
			continue // A later sync retries this row.
		}
		if err != nil {
			return updated, err
		}
		if worked {
			updated++
		}
	}
	return updated, nil
}

// commitNativeID writes only the row that was observed around the source read.
func commitNativeID(ctx context.Context, conn *store.Connection, row nativeBackfillRow, id string) (bool, error) {
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return false, nil
	}
	tx, err := conn.BeginWith(store.TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE files SET native_id = ? WHERE rowid = ? AND session_id = ? AND path = ? AND tool = ? AND native_id IS NULL AND archived_at IS NULL AND mtime = ? AND size = ? AND indexed_at IS ?`, id, row.rowid, row.sessionID, row.path, row.tool, row.mtime, row.size, row.indexedAt)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return count != 0, nil
}
