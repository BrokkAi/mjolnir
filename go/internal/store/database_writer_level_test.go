package store

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWriterCompatibilityRefusalLogLevel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level string
		alter func(*testing.T, string)
	}{
		{"incompatible", "INFO", func(t *testing.T, path string) {
			advanceTestSchema(t, path, schemaVersion+1, schemaVersion+1)
		}},
		{"contradictory ledger", "ERROR", func(t *testing.T, path string) {
			raw := dtRaw(t, path)
			dtExec(t, raw, "DELETE FROM schema_migrations WHERE version = ?1", schemaVersion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := dtDatabase(t, "store.sqlite3")
			owner := dtMust(startDatabaseWriterAt(path, false))
			t.Cleanup(func() { dtOK(t, owner.Shutdown()) })
			tc.alter(t, path)

			var output bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(old) })
			ran := false
			err := dtWrite(owner.writer, "test incompatible write", func(*Connection) error {
				ran = true
				return nil
			})
			var mismatch core.StoreSchemaMismatch
			if !errors.As(err, &mismatch) || ran {
				t.Fatalf("write ran = %v, error = %v", ran, err)
			}
			got := output.String()
			matched := false
			for _, line := range strings.Split(got, "\n") {
				if strings.Contains(line, "level="+tc.level) && strings.Contains(line, "could not establish store compatibility") {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("refusal log = %q, want %s", got, tc.level)
			}
		})
	}
}
