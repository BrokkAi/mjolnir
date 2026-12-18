package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Use -benchtime=5x. Each sample starts with the same number of fresh outputs.
// A read receipt submitted at the start of tool preparation measures how long
// an unrelated foreground operation waits for that batch.
func BenchmarkToolDetailBatch(b *testing.B) {
	for _, tc := range []struct{ history, outputs int }{{100, 0}, {20809, 0}, {20809, 6}, {100, 64}} {
		b.Run(fmt.Sprintf("history=%d/outputs=%d", tc.history, tc.outputs), func(b *testing.B) {
			path := dtDatabase(b, "mj.sqlite3")
			const id = "bench"
			session := TestSession(id, "project")
			dtOK(b, SaveSessionTo(path, &session))
			m := core.MaterializedSessionEmpty(id)
			m.AppliedEventOrdinal = uint64(tc.history + tc.outputs)
			m.AppliedEventDigest = EventDigest(m.AppliedEventOrdinal)
			dtOK(b, SaveMaterializedSessionTo(path, &m))
			conn := dtOpen(b, path)
			dtExec(b, conn, `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<?1)
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 SELECT 'bench','agent:'||n,n,n,n,?2,'agent',1,n FROM seq`, tc.history, `{"type":"agent","text":"`+strings.Repeat("a", 1024)+`"}`)
			var outputs []*core.TranscriptItem
			for i := range tc.outputs {
				outputs = append(outputs, toolItem(b, uint64(tc.history+i+1), "path", "old", "new"))
			}
			owner := dtMust(startDatabaseWriterAt(path, false))
			defer owner.Shutdown()
			w := owner.Writer()
			var receipt, writer, ingest, idle time.Duration
			for b.Loop() {
				b.StopTimer()
				started := time.Now()
				tx := dtMust(conn.Begin())
				for _, it := range outputs {
					dtOK(b, upsertTranscriptItem(tx, id, it))
				}
				dtExec(b, tx, "UPDATE materialized_transcript_items SET body_json=?1,settled=0 WHERE session_id='bench' AND stable_id='agent:1'", strings.Repeat("x", 65536))
				dtOK(b, tx.Commit())
				ingest += time.Since(started)
				b.StartTimer()
				began := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					<-began
					t := time.Now()
					_, err := DatabaseWriterExecute(w, "receipt", func(c *Connection) (uint64, error) {
						return persistReadReceiptWith(c, "bench", session.WorkspaceID, id, 8)
					})
					receipt += time.Since(t)
					done <- err
				}()
				start := time.Now()
				batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
					if after == nil {
						close(began)
					}
					prepared, err := prepareToolDetailBatch(path, id, nil, m.AppliedEventOrdinal, after, retentionBatchItems)
					if err != nil || len(prepared.entries) == 0 {
						return spilledToolBatch{}, err
					}
					var entered time.Time
					batch, err := DatabaseWriterExecute(w, "spill", func(c *Connection) (spilledToolBatch, error) {
						entered = time.Now()
						return prepared.commit(c, dataDirFrom(path))
					})
					writer += time.Since(entered)
					return batch, err
				})
				idle += time.Since(start)
				dtOK(b, <-done)
				dtOK(b, err)
				if batch.retention.Items != tc.outputs {
					b.Fatal(batch.retention)
				}
			}
			b.ReportMetric(float64(receipt.Nanoseconds())/float64(b.N), "receipt-ns/op")
			b.ReportMetric(float64(writer.Nanoseconds())/float64(b.N), "writer-ns/op")
			b.ReportMetric(float64(ingest.Nanoseconds())/float64(b.N), "ingest-ns/op")
			b.ReportMetric(float64(idle.Nanoseconds())/float64(b.N), "idle-ns/op")
		})
	}
}
