package sessionwiki

import (
	"context"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type nativeBackfillRow struct {
	rowid      int64
	path, tool string
}

// backfillNativeIDs reads the candidates before writing, so no source read
// holds a SQLite transaction. REPLACE gives a rewritten files row a new rowid.
func backfillNativeIDs(ctx context.Context, conn *store.Connection) error {
	started := time.Now()
	rows, err := conn.Query(`SELECT rowid, path, tool FROM files WHERE archived_at IS NULL AND native_id IS NULL`)
	if err != nil {
		return err
	}
	var candidates []nativeBackfillRow
	for rows.Next() {
		var row nativeBackfillRow
		if err := rows.Scan(&row.rowid, &row.path, &row.tool); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	updated := 0
	for _, row := range candidates {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return nil
		}
		harness, ok := harnessForTool(row.tool)
		if !ok {
			continue
		}
		// The importer may fall back to a filename when a source cannot be
		// opened. Do not persist that guess until the source is readable.
		source, err := os.Open(mjimport.NativeSourceFile(harness, row.path))
		if err != nil {
			continue
		}
		info, err := source.Stat()
		if err == nil && !info.IsDir() {
			var b [1]byte
			_, err = source.Read(b[:])
			if err == io.EOF {
				err = nil
			}
		}
		source.Close()
		if err != nil {
			continue
		}
		id, ok := mjimport.NativeSessionIDFromPath(harness, row.path)
		if !ok || id == "" {
			continue
		}
		result, err := conn.Exec(`UPDATE files SET native_id = ? WHERE rowid = ? AND path = ? AND tool = ? AND archived_at IS NULL AND native_id IS NULL`, id, row.rowid, row.path, row.tool)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		updated += int(n)
	}
	level := slog.LevelDebug
	if updated > 0 {
		level = slog.LevelInfo
	}
	slog.Log(context.Background(), level, "SessionWiki native identity backfill finished", "count", updated, "duration_ms", time.Since(started).Milliseconds())
	return nil
}
