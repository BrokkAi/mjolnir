package store

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestQuotaPublication(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	db := dtOpen(t, DatabasePath())
	load := func() *wiretypes.ProfileQuota {
		return dtMust(LoadQuotaPublication("key"))
	}
	dtTrue(t, load() == nil)

	owner, failure, url := "A", "failed", "https://example.org/verify"
	reset := int64(12345)
	named := wiretypes.ProfileQuota{
		ProfileID: "profile", Harness: core.HarnessKindClaude,
		AccountIdentityHash: &owner, RefreshedAtEpochSeconds: 10,
		Windows: []wiretypes.QuotaWindow{{Label: "5H", ResetsAtEpochSeconds: &reset}},
	}
	dtMust(quotaCacheSaveReport(db, "key", &named, QuotaReportSource{}))
	dtEqual(t, load(), &named)

	anonymous := named
	anonymous.AccountIdentityHash = nil
	remaining := uint8(42)
	anonymous.Windows = []wiretypes.QuotaWindow{{Label: "5H", RemainingPercent: &remaining}}
	dtMust(quotaCacheSaveReport(db, "key", &anonymous, QuotaReportSource{}))
	failed := named
	failed.Error = &failure
	dtMust(quotaCacheSaveReport(db, "key", &failed, QuotaReportSource{}))
	want := quotaTestClone(t, anonymous)
	want.Windows[0].ResetsAtEpochSeconds = &reset
	want.BorrowedAccountIdentityHash = &owner
	dtEqual(t, load(), &want)

	refusal := failed
	refusal.AccountVerificationURL = &url
	dtMust(quotaCacheSaveReport(db, "key", &refusal, QuotaReportSource{}))
	dtEqual(t, load(), &refusal)

	// All three probes share a timestamp. Only the refusal both wrote
	// the current cache and borrowed its reset from the named success.
	dtMust(quotaCacheSaveReport(db, "key", &named, QuotaReportSource{}))
	refusal = anonymous
	refusal.Error, refusal.AccountVerificationURL = &failure, &url
	dtMust(quotaCacheSaveReport(db, "key", &refusal, QuotaReportSource{}))
	dtMust(quotaCacheSaveReport(db, "key", &failed, QuotaReportSource{}))
	want.Error, want.AccountVerificationURL = &failure, &url
	dtEqual(t, load(), &want)
}

func TestQuotaPublicationPreHistory(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	db := dtOpen(t, DatabasePath())
	owner := "A"
	cached := wiretypes.ProfileQuota{ProfileID: "profile", Harness: core.HarnessKindClaude,
		AccountIdentityHash: &owner, RefreshedAtEpochSeconds: 10}
	dtMust(db.Exec("INSERT INTO quota_reset_cache(identity, body) VALUES (?, ?)", "key", quotaTestJSON(t, cached)))
	// Anonymous successes outside the exact cache key must not change its provenance.
	insert := func(identity, profile string, second uint64) {
		probe := wiretypes.ProfileQuota{ProfileID: profile, Harness: cached.Harness, RefreshedAtEpochSeconds: second}
		dtMust(db.Exec(`INSERT INTO quota_history(identity, profile_id, harness, sampled_at_epoch_seconds, body)
			VALUES (?, ?, ?, ?, ?)`, identity, profile, probe.Harness.ID(), second, quotaTestJSON(t, probe)))
	}
	insert("other", "profile", 10)
	insert("key", "other", 10)
	insert("key", "profile", 9)
	insert("key", "profile", 11)
	dtEqual(t, dtMust(LoadQuotaPublication("key")), &cached)
}
