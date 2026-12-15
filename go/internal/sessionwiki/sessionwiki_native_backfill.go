package sessionwiki

import (
	"context"
	"log/slog"
	"time"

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
func backfillNativeIDs(ctx context.Context, conn *store.Connection) (int, error) {
	started := time.Now()
	rows, err := conn.Query(`SELECT rowid, session_id, path, tool, mtime, size, indexed_at FROM files WHERE archived_at IS NULL AND native_id IS NULL`)
	if err != nil {
		return 0, err
	}
	var candidates []nativeBackfillRow
	for rows.Next() {
		var row nativeBackfillRow
		if err := rows.Scan(&row.rowid, &row.sessionID, &row.path, &row.tool, &row.mtime, &row.size, &row.indexedAt); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	updated, err := backfillNativeRows(ctx, conn, candidates, backfillNativeID)
	if err != nil {
		return updated, err
	}
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return updated, nil
	}
	level := slog.LevelDebug
	if updated > 0 {
		level = slog.LevelInfo
	}
	slog.Log(context.Background(), level, "SessionWiki native identity backfill finished", "count", updated, "duration_ms", time.Since(started).Milliseconds())
	return updated, nil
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

// Source reads run without a database transaction. The conditional update
// rejects a row the indexer replaced or changed during that read.
func backfillNativeID(ctx context.Context, conn *store.Connection, row nativeBackfillRow) (bool, error) {
	return backfillNativeIDWith(ctx, conn, row, mjimport.NativeSessionIDFromPathDefinitive)
}

func backfillNativeIDWith(ctx context.Context, conn *store.Connection, row nativeBackfillRow, resolve func(core.HarnessKind, string) (string, bool, bool)) (bool, error) {
	harness, ok := harnessForTool(row.tool)
	if !ok {
		return false, nil
	}
	id, ok, definitive := resolve(harness, row.path)
	if !ok || !definitive || id == "" || ctx.Err() != nil || core.UpgradeIsDraining() {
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
