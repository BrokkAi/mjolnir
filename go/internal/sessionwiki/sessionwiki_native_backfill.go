package sessionwiki

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type nativeBackfillRow struct {
	rowid      int64
	path, tool string
}

// backfillNativeIDs processes one snapshot and write transaction per row.
func backfillNativeIDs(ctx context.Context, conn *store.Connection) (int, error) {
	started := time.Now()
	rows, err := conn.Query(`SELECT rowid, path, tool FROM files WHERE archived_at IS NULL AND native_id IS NULL`)
	if err != nil {
		return 0, err
	}
	var candidates []nativeBackfillRow
	for rows.Next() {
		var row nativeBackfillRow
		if err := rows.Scan(&row.rowid, &row.path, &row.tool); err != nil {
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

func backfillNativeRows(ctx context.Context, conn *store.Connection, candidates []nativeBackfillRow, fill func(*store.Connection, nativeBackfillRow) (bool, error)) (int, error) {
	updated := 0
	for _, row := range candidates {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return updated, nil
		}
		worked, err := fill(conn, row)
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

// Taking the writer lock before inspecting a candidate prevents a sync from
// invalidating the read before the update. Each transaction covers one row.
func backfillNativeID(conn *store.Connection, row nativeBackfillRow) (bool, error) {
	harness, ok := harnessForTool(row.tool)
	if !ok {
		return false, nil
	}
	tx, err := conn.BeginWith(store.TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current int64
	err = tx.QueryRow(`SELECT rowid FROM files WHERE rowid = ? AND path = ? AND tool = ? AND archived_at IS NULL AND native_id IS NULL`, row.rowid, row.path, row.tool).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	id, ok, definitive := mjimport.NativeSessionIDFromPathDefinitive(harness, row.path)
	if !ok || !definitive || id == "" {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE files SET native_id = ? WHERE rowid = ?`, id, current); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
