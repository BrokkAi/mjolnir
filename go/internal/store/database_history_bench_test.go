package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Run with -bench=HistoryProjection -benchtime=1x. The seed can also be
// generated with the previous build to include a real upgrade in the run.
func seedHistoryBenchmark(b *testing.B, path string) {
	b.Helper()
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i <= 200; i++ {
		id := fmt.Sprintf("history%04d", i)
		record := TestSession(id, "project")
		check(SaveSessionTo(path, &record))
		m := core.MaterializedSessionEmpty(id)
		check(SaveMaterializedSessionTo(path, &m))
	}
	c, err := open(path)
	check(err)
	defer c.Close()
	body := core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue([]byte(`{"title":"shell","toolCallId":"benchmark","status":"completed","rawInput":{"command":"echo benchmark"},"rawOutput":"` + strings.Repeat("x", 300000) + `"}`))}
	raw, err := databaseMarshalJSON(body)
	check(err)
	kind, _, _ := transcriptStorageMetadata(body, 1, nil)
	_, err = c.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<7500)
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 SELECT 'history0000','tool:'||n,n,n,n,?1,?2,1,n FROM seq`, string(raw), kind)
	check(err)
}

func BenchmarkHistoryProjection(b *testing.B) {
	path := filepath.Join(b.TempDir(), "mj.sqlite3")
	seedHistoryBenchmark(b, path)
	runHistoryBenchmark(b, path, true)
}

func runHistoryBenchmark(b *testing.B, path string, retained bool) {
	check := func(err error) {
		b.Helper()
		if err != nil {
			b.Fatal(err)
		}
	}
	c, err := open(path)
	check(err)
	defer c.Close()
	if retained {
		_, err = c.Exec("DELETE FROM history_sessions; DELETE FROM history_meta")
		check(err)
	}
	writer, err := startDatabaseWriterAt(path, false)
	check(err)
	defer writer.Shutdown()
	body := core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue([]byte(`{"title":"shell","toolCallId":"live","status":"completed","rawInput":{"command":"echo live"}}`))}
	var wait, commit []time.Duration
	var peak int64
	finished := make(chan error, 1)
	b.ResetTimer()
	if retained {
		go func() {
			for {
				ctx := context.Background()
				batch, err := prepareHistoryBatch(ctx, path)
				if err != nil {
					finished <- err
					return
				}
				done, err := DatabaseWriterExecute(writer.Writer(), "backfill", func(db *Connection) (bool, error) { return batch.commit(ctx, db) })
				if err != nil || done {
					finished <- err
					return
				}
			}
		}()
	}
	for i := range 250 {
		start := time.Now()
		entered, err := DatabaseWriterExecute(writer.Writer(), "flush", func(db *Connection) (time.Time, error) {
			entered := time.Now()
			_, err := applyProjectionPageWithTest(db, "history0000", func(p *ProjectionPage) (struct{}, error) {
				item := core.TranscriptItem{StableID: fmt.Sprintf("live%d", i), Position: uint64(8000 + i), CreatedAtMs: 5000, LastChangedAtMs: 5001, Body: body}
				p.dirty = true
				p.pendingTranscript[item.StableID] = &pendingTranscriptMutation{finalMutation: core.TranscriptMutationUpsert{Item: item}}
				return struct{}{}, nil
			})
			return entered, err
		})
		check(err)
		wait = append(wait, entered.Sub(start))
		commit = append(commit, time.Since(entered))
		if retained {
			var hits int
			check(c.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH 'live'").Scan(&hits))
		}
		if stat, err := os.Stat(path + "-wal"); err == nil {
			peak = max(peak, stat.Size())
		}
	}
	if retained {
		check(<-finished)
		_, err = c.Exec("INSERT INTO history_messages_fts(history_messages_fts,rank) VALUES('integrity-check',1)")
		check(err)
	}
	b.StopTimer()
	slices.Sort(wait)
	slices.Sort(commit)
	start := time.Now()
	var busy, log, drained int
	check(c.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &drained))
	if busy != 0 {
		b.Fatal("WAL busy")
	}
	b.Logf("queue p95=%v p99=%v commit p95=%v p99=%v peak WAL=%d drain=%v", wait[237], wait[247], commit[237], commit[247], peak, time.Since(start))
}
