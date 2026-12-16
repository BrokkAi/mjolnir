package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestInternalInferenceUsageMigrationRecordsFirstCallPerSessionProfilePurpose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	db, err := open(path)
	schemaTestMust(t, err)
	schemaTestExec(t, db, fmt.Sprintf("DROP TABLE internal_inference_usage; DELETE FROM schema_migrations WHERE version>=%d; PRAGMA user_version=%d;",
		internalInferenceUsageRevision, internalInferenceUsageRevision-1))
	schemaTestExec(t, db, "UPDATE schema_compatibility SET minimum_compatible_version=?1", harnessScopedChoicesRevision)
	schemaTestMust(t, db.Close())
	forgetVerifiedSchema(path)
	db, err = open(path)
	schemaTestMust(t, err)
	var version int64
	schemaTestRow(t, db, "PRAGMA user_version", nil, &version)
	if version != schemaVersion {
		t.Fatalf("user_version = %d, want %d", version, schemaVersion)
	}
	schemaTestMust(t, db.Close())

	sessionID := "session-1"
	record := core.InternalInferenceUsage{
		CreatedAtMs: 1000, Purpose: core.InternalUseGuardian, ProfileID: "muse", Model: "muse-ember-1.1",
		SessionID: &sessionID, InputTokens: 100, OutputTokens: 20, ThoughtTokens: 10,
		CachedReadTokens: 50, CachedWriteTokens: 5, ElapsedMs: 250,
	}
	first, err := RecordInternalInferenceUsageAt(path, &record)
	schemaTestMust(t, err)
	if !first {
		t.Fatal("the first call for this session, profile and purpose was not first")
	}
	second, err := RecordInternalInferenceUsageAt(path, &record)
	schemaTestMust(t, err)
	if second {
		t.Fatal("a later call for the same session, profile and purpose repeated the first flag")
	}
	record.Purpose = core.InternalUseUtility
	first, err = RecordInternalInferenceUsageAt(path, &record)
	schemaTestMust(t, err)
	if !first {
		t.Fatal("a new purpose was not treated as the first call")
	}
	otherSession := "session-2"
	record.SessionID = &otherSession
	first, err = RecordInternalInferenceUsageAt(path, &record)
	schemaTestMust(t, err)
	if !first {
		t.Fatal("a new session was not treated as the first call")
	}
	record.SessionID = nil
	if _, err := RecordInternalInferenceUsageAt(path, &record); err != nil {
		t.Fatal(err)
	}
}

func TestUsageReportGroupsInternalInferenceByProfilePurposeAndModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-internal.sqlite")
	const now int64 = 86_400_000
	sessionID := "session-1"
	model := "muse-ember-1.1"
	// One call inside the selected hour and one outside it.
	usageMust(t, saveInternalUsage(path, core.InternalInferenceUsage{
		CreatedAtMs: now - 30*60*1000, Purpose: core.InternalUseGuardian, ProfileID: "muse", Model: model,
		SessionID: &sessionID, InputTokens: 1_000_000, OutputTokens: 100_000, ThoughtTokens: 0,
		CachedReadTokens: 0, CachedWriteTokens: 0, ElapsedMs: 100,
	}))
	usageMust(t, saveInternalUsage(path, core.InternalInferenceUsage{
		CreatedAtMs: now - 30*60*1000, Purpose: core.InternalUseGuardian, ProfileID: "muse", Model: model,
		SessionID: &sessionID, InputTokens: 500_000, OutputTokens: 50_000, ThoughtTokens: 0,
		CachedReadTokens: 0, CachedWriteTokens: 0, ElapsedMs: 100,
	}))
	usageMust(t, saveInternalUsage(path, core.InternalInferenceUsage{
		CreatedAtMs: now - 30*60*1000, Purpose: core.InternalUseCompaction, ProfileID: "dsh", Model: "deepseek-flash",
		SessionID: &sessionID, InputTokens: 1_000_000, OutputTokens: 100_000,
	}))
	usageMust(t, saveInternalUsage(path, core.InternalInferenceUsage{
		CreatedAtMs: now - 30*core.HourMs, Purpose: core.InternalUseGuardian, ProfileID: "muse", Model: model,
		SessionID: &sessionID, InputTokens: 9_000_000, OutputTokens: 900_000,
	}))

	all := usageReportLoad(t, path, core.SessionUsageQuery{}, now)
	var museGuardian, dshCompaction *core.InternalInferenceUsageEstimate
	for index := range all.InternalUsage {
		entry := &all.InternalUsage[index]
		switch {
		case entry.Profile == "muse" && entry.Purpose == core.InternalUseGuardian:
			museGuardian = entry
		case entry.Profile == "dsh" && entry.Purpose == core.InternalUseCompaction:
			dshCompaction = entry
		}
	}
	if museGuardian == nil || museGuardian.Calls != 2 || len(museGuardian.Models) != 1 {
		t.Fatalf("muse guardian = %+v", museGuardian)
	}
	if tokens := museGuardian.Models[0].Totals["total_tokens"].Tokens; tokens != core.SaturatingAddUint64(1_100_000, 550_000) {
		t.Fatalf("tokens = %d", tokens)
	}
	// Ember 1.1 is $0.07/M input and $0.35/M output: 1.5M input = $0.105,
	// 0.15M output = $0.0525, total = $0.1575 = 1_575_000_000 ticks.
	if museGuardian.CostUsdTicks != core.KnownCost(1_575_000_000) {
		t.Fatalf("muse guardian cost = %+v", museGuardian.CostUsdTicks)
	}
	if dshCompaction == nil || dshCompaction.Calls != 1 {
		t.Fatalf("dsh compaction = %+v", dshCompaction)
	}
	if !slicesContainsProfile(all.Profiles, "muse") || !slicesContainsProfile(all.Profiles, "dsh") {
		t.Fatalf("profiles = %v", all.Profiles)
	}

	profile := "muse"
	filtered := usageReportLoad(t, path, core.SessionUsageQuery{Profile: &profile}, now)
	if len(filtered.InternalUsage) != 1 || filtered.InternalUsage[0].Profile != "muse" {
		t.Fatalf("profile filter = %+v", filtered.InternalUsage)
	}
	// The default query covers the last 24 clock hours; the older call is
	// outside the selected window. The two recent calls share one hour.
	hour := core.HourStartMs(now - 30*60*1000)
	selected := usageReportLoad(t, path, core.SessionUsageQuery{HourStartMs: &hour}, now)
	if len(selected.InternalUsage) != 2 {
		t.Fatalf("selected internal usage = %+v", selected.InternalUsage)
	}
	for _, entry := range selected.InternalUsage {
		if entry.Profile == "muse" && entry.Calls != 2 {
			t.Fatalf("selected muse calls = %d, want 2", entry.Calls)
		}
	}
}

func saveInternalUsage(path string, record core.InternalInferenceUsage) error {
	_, err := RecordInternalInferenceUsageAt(path, &record)
	return err
}

func slicesContainsProfile(profiles []string, want string) bool {
	for _, profile := range profiles {
		if profile == want {
			return true
		}
	}
	return false
}
