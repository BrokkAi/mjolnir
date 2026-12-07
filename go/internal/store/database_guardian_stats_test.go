// Port of the tests in mj-store/src/database/guardian_stats.rs.

package store

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGuardianStatsMigrationRecordingSortAndLatency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	db, err := open(path)
	schemaTestMust(t, err)
	restorePre185MaterializedSessions(t, db)
	schemaTestExec(t, db, "DROP TABLE guardian_reviews; DELETE FROM schema_migrations WHERE version>=171; UPDATE schema_compatibility SET minimum_compatible_version=169; PRAGMA user_version=170;")
	schemaTestMust(t, db.Close())
	forgetVerifiedSchema(path)
	db, err = open(path)
	schemaTestMust(t, err)
	var version int64
	schemaTestRow(t, db, "PRAGMA user_version", nil, &version)
	if version != schemaVersion {
		t.Fatalf("user_version = %d", version)
	}
	var floor int64
	schemaTestRow(t, db, "SELECT minimum_compatible_version FROM schema_compatibility WHERE singleton=1", nil, &floor)
	if floor != minimumCompatibleVersion {
		t.Fatalf("floor = %d", floor)
	}
	schemaTestMust(t, db.Close())
	empty, err := LoadGuardianStatsFrom(path)
	schemaTestMust(t, err)
	if len(empty.Providers) != 0 {
		t.Fatalf("providers = %+v", empty.Providers)
	}
	latency := func(ms uint64) *uint64 { return &ms }
	for index, review := range []struct {
		harness core.HarnessKind
		stage   core.GuardianReviewStage
		latency *uint64
	}{
		{core.HarnessKindClaude, core.GuardianReviewStageLocal, latency(10)},
		{core.HarnessKindCodex, core.GuardianReviewStageStage2, latency(30)},
		{core.HarnessKindCodex, core.GuardianReviewStageLocal, latency(20)},
		{core.HarnessKindClaude, core.GuardianReviewStageStage2, nil},
	} {
		schemaTestMust(t, RecordGuardianReviewAt(path, &core.GuardianReviewRecord{
			SessionID:       "session",
			RequestID:       strconv.Itoa(index),
			CreatedAtMs:     5,
			Harness:         review.harness,
			Stage:           review.stage,
			Outcome:         core.GuardianReviewOutcomeKindAllow,
			Stage1Status:    core.GuardianStage1StatusAllow,
			Stage1ElapsedMs: review.latency,
		}))
	}
	stats, err := LoadGuardianStatsFrom(path)
	schemaTestMust(t, err)
	if stats.TotalReviews != 4 {
		t.Fatalf("total reviews = %d", stats.TotalReviews)
	}
	if stats.LocalScored != 3 {
		t.Fatalf("local scored = %d", stats.LocalScored)
	}
	if stats.AvgLocalLatencyMs == nil || *stats.AvgLocalLatencyMs != 20.0 {
		t.Fatalf("average = %v", stats.AvgLocalLatencyMs)
	}
	if stats.P50LocalLatencyMs == nil || *stats.P50LocalLatencyMs != 20 {
		t.Fatalf("p50 = %v", stats.P50LocalLatencyMs)
	}
	var first string
	for _, kind := range core.HarnessKindAll {
		if kind == core.HarnessKindCodex || kind == core.HarnessKindClaude {
			first = kind.ID()
			break
		}
	}
	if stats.Providers[0].Harness != first {
		t.Fatalf("first provider = %s, want %s", stats.Providers[0].Harness, first)
	}
	var codex *core.GuardianProviderStats
	for i := range stats.Providers {
		if stats.Providers[i].Harness == "codex" {
			codex = &stats.Providers[i]
		}
	}
	if codex == nil || codex.P50LocalLatencyMs == nil || *codex.P50LocalLatencyMs != 25 {
		t.Fatalf("codex = %+v", codex)
	}
}

func TestGuardianStatsDeduplicatesRequestsPerSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	ten := uint64(10)
	record := core.GuardianReviewRecord{
		SessionID:       "first",
		RequestID:       "request",
		CreatedAtMs:     1,
		Harness:         core.HarnessKindCodex,
		Stage:           core.GuardianReviewStageLocal,
		Outcome:         core.GuardianReviewOutcomeKindAllow,
		Stage1Status:    core.GuardianStage1StatusAllow,
		Stage1ElapsedMs: &ten,
	}
	schemaTestMust(t, RecordGuardianReviewAt(path, &record))
	hundred := uint64(100)
	record.Stage1ElapsedMs = &hundred
	schemaTestMust(t, RecordGuardianReviewAt(path, &record))
	stats, err := LoadGuardianStatsFrom(path)
	schemaTestMust(t, err)
	if stats.TotalReviews != 1 || stats.LocalScored != 1 || stats.AvgLocalLatencyMs == nil || *stats.AvgLocalLatencyMs != 10.0 {
		t.Fatalf("one session's retried request counted twice: %+v", stats)
	}
	record.SessionID = "second"
	schemaTestMust(t, RecordGuardianReviewAt(path, &record))
	stats, err = LoadGuardianStatsFrom(path)
	schemaTestMust(t, err)
	if stats.TotalReviews != 2 || stats.LocalScored != 2 || stats.AvgLocalLatencyMs == nil || *stats.AvgLocalLatencyMs != 55.0 {
		t.Fatalf("another session's request must count: %+v", stats)
	}
}
