package store

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWriterCompatibilityRefusalLogLevel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level slog.Level
		alter func(*testing.T, string)
	}{
		{"incompatible", slog.LevelInfo, func(t *testing.T, path string) {
			advanceTestSchema(t, path, schemaVersion+1, schemaVersion+1)
		}},
		{"contradictory ledger", slog.LevelError, func(t *testing.T, path string) {
			raw := dtRaw(t, path)
			dtExec(t, raw, "DELETE FROM schema_migrations WHERE version = ?1", schemaVersion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := dtDatabase(t, "store.sqlite3")
			owner := dtMust(startDatabaseWriterAt(path, false))
			t.Cleanup(func() { dtOK(t, owner.Shutdown()) })
			tc.alter(t, path)

			log := core.NewCapturedLog()
			old := slog.Default()
			slog.SetDefault(slog.New(log))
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
			if !slices.ContainsFunc(log.At(tc.level), func(line string) bool {
				return strings.Contains(line, "could not establish store compatibility")
			}) {
				t.Fatalf("refusal log = %v, want %s", log.Events(), tc.level)
			}
		})
	}
}
