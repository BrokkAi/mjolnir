// Port of the tests in mj-store/src/database/quota_cache.rs.

package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// quotaTestJSON is a report's encoding, which tests compare the way Rust
// compares the decoded reports.
func quotaTestJSON(t *testing.T, quota any) string {
	t.Helper()
	encoded, err := json.Marshal(quota)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func quotaTestClone(t *testing.T, report wiretypes.ProfileQuota) wiretypes.ProfileQuota {
	t.Helper()
	var clone wiretypes.ProfileQuota
	if err := json.Unmarshal([]byte(quotaTestJSON(t, report)), &clone); err != nil {
		t.Fatal(err)
	}
	return clone
}

func TestPreferredProfilesPersistIdempotentlyAndMergeOnRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "preferred.sqlite3")
	connection := dtMust(open(path))
	dtOK(t, quotaCacheSetPreferred(connection, "old", true))
	dtOK(t, quotaCacheSetPreferred(connection, "old", true))
	dtOK(t, quotaCacheSetPreferred(connection, "new", true))
	dtOK(t, connection.Close())
	dtMust(renameProfileReferencesAt(path, "old", "new"))
	connection = dtMust(open(path))
	dtEqual(t, dtMust(quotaCacheLoadPreferred(connection)), map[string]struct{}{"new": {}})
	dtOK(t, quotaCacheSetPreferred(connection, "new", false))
	dtOK(t, quotaCacheSetPreferred(connection, "new", false))
	dtTrue(t, len(dtMust(quotaCacheLoadPreferred(connection))) == 0)
	dtOK(t, quotaCacheSetPreferred(connection, "old", true))
	dtOK(t, connection.Close())
	dtMust(renameProfileReferencesAt(path, "old", "renamed"))
	connection = dtMust(open(path))
	defer connection.Close()
	dtEqual(t, dtMust(quotaCacheLoadPreferred(connection)), map[string]struct{}{"renamed": {}})
}

func TestQuotaHistoryRetainsRawProbesWhileTheCachePreservesResetTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.sqlite3")
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	u32 := func(value uint32) *uint32 { return &value }
	u8 := func(value uint8) *uint8 { return &value }
	i64 := func(value int64) *int64 { return &value }
	text := func(value string) *string { return &value }
	report := wiretypes.ProfileQuota{
		MonthlyPriceUsd: u32(100),
		ProfileID:       "test",
		Harness:         core.HarnessKindClaude,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "5H",
			RemainingPercent:     u8(0),
			ResetsAtEpochSeconds: i64(12345),
		}},
		RefreshedAtEpochSeconds: 1,
	}
	load := func() *wiretypes.ProfileQuota {
		t.Helper()
		cached, err := quotaCacheLoad(connection, "account-a")
		if err != nil {
			t.Fatal(err)
		}
		return cached
	}
	save := func(identity string) {
		t.Helper()
		if _, err := quotaCacheSaveReport(connection, identity, &report, QuotaReportSource{}); err != nil {
			t.Fatal(err)
		}
	}
	observed := []wiretypes.ProfileQuota{quotaTestClone(t, report)}
	save("account-a")
	for _, banked := range []*uint64{func() *uint64 { v := uint64(2); return &v }(), func() *uint64 { v := uint64(0); return &v }(), func() *uint64 { v := uint64(1); return &v }(), nil} {
		report.BankedResets = banked
		report.PaidCredits = nil
		if banked != nil {
			report.PaidCredits = wiretypes.NewPaidCreditsLimited(float64(*banked))
		}
		save("account-a")
		observed = append(observed, quotaTestClone(t, report))
		cached := load()
		if !reflect.DeepEqual(cached.BankedResets, banked) {
			t.Fatalf("banked resets = %v, want %v", cached.BankedResets, banked)
		}
		if quotaTestJSON(t, cached.PaidCredits) != quotaTestJSON(t, report.PaidCredits) {
			t.Fatalf("paid credits = %s, want %s", quotaTestJSON(t, cached.PaidCredits), quotaTestJSON(t, report.PaidCredits))
		}
	}
	// A fresh, identical reading is evidence of no change, even within the
	// same second. A partial reading must not inherit historical data.
	save("account-a")
	observed = append(observed, quotaTestClone(t, report))
	report.RefreshedAtEpochSeconds += 600
	report.MonthlyPriceUsd = u32(200)
	report.Windows[0].ResetsAtEpochSeconds = nil
	report.Windows = append(report.Windows, wiretypes.QuotaWindow{
		Label:           "Weekly (model)",
		DurationSeconds: i64(7 * 24 * 3600),
		ModelScope:      text("model"),
		Used:            i64(12),
		Limit:           i64(50),
	})
	save("account-a")
	observed = append(observed, quotaTestClone(t, report))
	lastGood := load()
	if lastGood.MonthlyPriceUsd == nil || *lastGood.MonthlyPriceUsd != 200 {
		t.Fatalf("monthly price = %v", lastGood.MonthlyPriceUsd)
	}
	if reset := lastGood.Windows[0].ResetsAtEpochSeconds; reset == nil || *reset != 12345 {
		t.Fatalf("reset = %v", reset)
	}
	report.Error = text("rate limited")
	rateLimited := uint64(1500)
	report.RateLimitedUntilEpochSeconds = &rateLimited
	report.Windows = report.Windows[:0]
	save("account-a")
	observed = append(observed, quotaTestClone(t, report))
	if got := load(); quotaTestJSON(t, got) != quotaTestJSON(t, lastGood) {
		t.Fatalf("a failed probe replaced the cache: %s", quotaTestJSON(t, got))
	}
	// A verification refusal is kept, with the known reset times, through
	// later failures and until a probe succeeds.
	report.RateLimitedUntilEpochSeconds = nil
	for _, page := range []*string{text("https://accounts.google.com/verify"), nil} {
		report.AccountVerificationURL = page
		save("account-a")
		observed = append(observed, quotaTestClone(t, report))
		if got := load(); got.AccountVerificationURL == nil || quotaTestJSON(t, got.Windows) != quotaTestJSON(t, lastGood.Windows) {
			t.Fatalf("stored refusal = %s", quotaTestJSON(t, got))
		}
	}
	report.Error = nil
	save("account-a")
	observed = append(observed, quotaTestClone(t, report))
	// Different configurations under the same profile stay distinguishable.
	save("account-b")
	_ = connection.Close()
	connection, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if reset := load().Windows[0].ResetsAtEpochSeconds; reset == nil || *reset != 12345 {
		t.Fatalf("reopened reset = %v", reset)
	}
	rows, err := connection.Query("SELECT profile_id, harness, sampled_at_epoch_seconds, body FROM quota_history WHERE identity='account-a' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var decoded []wiretypes.ProfileQuota
	for rows.Next() {
		var profile, harness, body string
		var at uint64
		if err := rows.Scan(&profile, &harness, &at, &body); err != nil {
			t.Fatal(err)
		}
		var stored wiretypes.ProfileQuota
		if err := json.Unmarshal([]byte(body), &stored); err != nil {
			t.Fatal(err)
		}
		if profile != stored.ProfileID || harness != stored.Harness.ID() || at != stored.RefreshedAtEpochSeconds {
			t.Fatalf("history columns (%s, %s, %d) disagree with %s", profile, harness, at, body)
		}
		decoded = append(decoded, stored)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if quotaTestJSON(t, decoded) != quotaTestJSON(t, observed) {
		t.Fatalf("history:\n got %s\nwant %s", quotaTestJSON(t, decoded), quotaTestJSON(t, observed))
	}

	// The history insert and cache upsert must either both commit or
	// neither.
	cached := load()
	if _, err := connection.Exec(`CREATE TRIGGER fail_quota_cache BEFORE INSERT ON quota_reset_cache
            BEGIN SELECT RAISE(ABORT, 'quota cache write failed'); END;`); err != nil {
		t.Fatal(err)
	}
	report.RefreshedAtEpochSeconds += 600
	if _, err := quotaCacheSaveReport(connection, "account-a", &report, QuotaReportSource{}); err == nil {
		t.Fatal("the failing cache write must fail the save")
	}
	if got := load(); quotaTestJSON(t, got) != quotaTestJSON(t, cached) {
		t.Fatalf("the cache changed: %s", quotaTestJSON(t, got))
	}
	var count int
	if err := connection.QueryRow("SELECT count(*) FROM quota_history WHERE identity='account-a'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(observed) {
		t.Fatalf("%d history rows, want %d", count, len(observed))
	}
}

func TestQuotaHistoryBracketingBracketsASpanWithReadableProbesOnly(t *testing.T) {
	connection, err := open(filepath.Join(t.TempDir(), "quota.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	window := func(label string, scope *string) wiretypes.QuotaWindow {
		remaining := uint8(50)
		resets := int64(1_000_000)
		return wiretypes.QuotaWindow{
			Label:                label,
			RemainingPercent:     &remaining,
			ModelScope:           scope,
			ResetsAtEpochSeconds: &resets,
		}
	}
	fable := "fable"
	// `w` weekly, `h` a 5-hour window only, `s` a model-scoped weekly only,
	// `f` a failed probe.
	probe := func(at uint64, kind rune) wiretypes.ProfileQuota {
		windows := []wiretypes.QuotaWindow{}
		switch kind {
		case 'w':
			windows = []wiretypes.QuotaWindow{window("5H", nil), window("Weekly", nil)}
		case 'h':
			windows = []wiretypes.QuotaWindow{window("5H", nil)}
		case 's':
			windows = []wiretypes.QuotaWindow{window("Weekly", &fable)}
		}
		var failure *string
		if kind == 'f' {
			message := "provider down"
			failure = &message
		}
		return wiretypes.ProfileQuota{
			ProfileID:               "test",
			Harness:                 core.HarnessKindClaude,
			Windows:                 windows,
			Error:                   failure,
			RefreshedAtEpochSeconds: at,
		}
	}
	// Short-only, scoped-only and failed probes sit between each edge and the
	// nearest weekly reading; another login's probe sits closest.
	for _, entry := range []struct {
		identity string
		at       uint64
		kind     rune
	}{
		{"a", 10, 'w'},
		{"a", 50, 'h'},
		{"a", 90, 's'},
		{"a", 95, 'f'},
		{"a", 100, 'w'},
		{"a", 150, 'f'},
		{"a", 200, 'w'},
		{"a", 210, 'h'},
		{"a", 220, 's'},
		{"a", 250, 'w'},
		{"a", 260, 'w'},
		{"b", 99, 'w'},
		{"b", 205, 'w'},
	} {
		report := probe(entry.at, entry.kind)
		if _, err := quotaCacheSaveReport(connection, entry.identity, &report, QuotaReportSource{}); err != nil {
			t.Fatal(err)
		}
	}
	weekly := func(probe *wiretypes.ProfileQuota) bool {
		for index := range probe.Windows {
			if probe.Windows[index].IsWeeklyPeriod() {
				return true
			}
		}
		return false
	}
	times := func(since, until, reach uint64) []uint64 {
		t.Helper()
		history, err := quotaCacheHistoryBracketing(connection, "a", "test", since, until, reach, weekly)
		if err != nil {
			t.Fatal(err)
		}
		times := []uint64{}
		for _, probe := range history {
			times = append(times, probe.RefreshedAtEpochSeconds)
		}
		return times
	}
	for _, c := range []struct {
		since, until, reach uint64
		want                []uint64
	}{
		// Probes at the span's start are inside it, those at its exclusive
		// end are the after edge, and in-range probes of every kind stay for
		// the caller to skip.
		{100, 201, 1000, []uint64{10, 100, 150, 200, 250}},
		{101, 200, 1000, []uint64{100, 150, 200}},
		// An edge with no readable probe beyond it is simply absent.
		{5, 301, 1000, []uint64{10, 50, 90, 95, 100, 150, 200, 210, 220, 250, 260}},
		{300, 400, 1000, []uint64{260}},
		{60, 80, 1000, []uint64{10, 100}},
		// A readable probe beyond the reach is not used, however near the
		// nearest readable one inside it is; within the reach it still is.
		// The reach bounds are inclusive.
		{100, 201, 40, []uint64{100, 150, 200}},
		{100, 201, 49, []uint64{100, 150, 200, 250}},
		{100, 201, 90, []uint64{10, 100, 150, 200, 250}},
		{60, 80, 50, []uint64{10, 100}},
		{60, 80, 49, []uint64{100}},
	} {
		if got := times(c.since, c.until, c.reach); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%d..%d reach %d: %v, want %v", c.since, c.until, c.reach, got, c.want)
		}
	}
}

func TestQuotaAccountChangeDropsResetsEvenOnFailure(t *testing.T) {
	conn := dtMust(open(filepath.Join(t.TempDir(), "quota.sqlite3")))
	defer conn.Close()
	old := wiretypes.ProfileQuota{ProfileID: "test", Harness: core.HarnessKindClaude, AccountIdentityHash: new("old"), Windows: []wiretypes.QuotaWindow{{Label: "5H", ResetsAtEpochSeconds: new(int64(12345))}}}
	fresh := wiretypes.ProfileQuota{ProfileID: "test", Harness: core.HarnessKindClaude, AccountIdentityHash: new("new"), Windows: []wiretypes.QuotaWindow{{Label: "5H"}}}
	save := func(report *wiretypes.ProfileQuota) {
		t.Helper()
		dtMust(quotaCacheSaveReport(conn, "key", report, QuotaReportSource{}))
	}
	save(&old)
	save(&fresh)
	cached := dtMust(quotaCacheLoad(conn, "key"))
	if cached == nil || len(cached.Windows) != 1 || cached.Windows[0].ResetsAtEpochSeconds != nil {
		t.Fatalf("new account inherited resets: %+v", cached)
	}
	save(&old)
	fresh.Error = new("offline")
	fresh.RefreshedAtEpochSeconds = 1
	save(&fresh)
	if cached := dtMust(quotaCacheLoad(conn, "key")); cached != nil {
		t.Fatalf("old account still cached: %+v", cached)
	}
	history := dtMust(quotaCacheHistorySince(conn, "key", "test", 1))
	if len(history) != 1 || quotaTestJSON(t, history[0]) != quotaTestJSON(t, fresh) {
		t.Fatalf("raw history = %+v", history)
	}
}

func TestQuotaAnonymousSuccessKeepsOwnerOnlyForBorrowedData(t *testing.T) {
	short := wiretypes.QuotaWindow{Label: "5H"}
	reset := wiretypes.QuotaWindow{Label: "5H", ResetsAtEpochSeconds: new(int64(123))}
	week := wiretypes.QuotaWindow{Label: "7D"}
	full := wiretypes.QuotaWindow{Label: "7D", ResetsAtEpochSeconds: new(int64(456))}
	for _, tc := range []struct {
		name        string
		old, fresh  wiretypes.QuotaWindow
		owner       *string
		source      QuotaReportSource
		wantWindows []wiretypes.QuotaWindow
		keepOwner   bool
	}{
		{"reset", reset, short, nil, QuotaReportSource{}, []wiretypes.QuotaWindow{reset}, true},
		{"window without reset", week, short, new(""), QuotaReportSource{}, []wiretypes.QuotaWindow{short, week}, true},
		{"fresh week", full, full, nil, QuotaReportSource{}, []wiretypes.QuotaWindow{full}, false},
		{"idle week", full, full, nil, QuotaReportSource{BorrowedWeek: true}, []wiretypes.QuotaWindow{full}, true},
		{"legacy home", reset, short, nil, QuotaReportSource{LegacyHomeHash: new("A")}, []wiretypes.QuotaWindow{reset}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := dtMust(open(filepath.Join(t.TempDir(), "quota.sqlite3")))
			defer conn.Close()
			save := func(owner *string, window wiretypes.QuotaWindow, at uint64, source QuotaReportSource) wiretypes.ProfileQuota {
				t.Helper()
				report := wiretypes.ProfileQuota{
					ProfileID: "test", Harness: core.HarnessKindMuse, AccountIdentityHash: owner,
					Windows: []wiretypes.QuotaWindow{window}, RefreshedAtEpochSeconds: at,
				}
				dtMust(quotaCacheSaveReport(conn, "key", &report, source))
				return report
			}
			save(new("A"), tc.old, 1, QuotaReportSource{})
			anonymous := save(tc.owner, tc.fresh, 2, tc.source)
			history := dtMust(quotaCacheHistorySince(conn, "key", "test", 2))
			if len(history) != 1 || quotaTestJSON(t, history[0]) != quotaTestJSON(t, anonymous) {
				t.Fatalf("raw history = %+v", history)
			}
			want := anonymous
			want.Windows = tc.wantWindows
			if tc.keepOwner {
				want.AccountIdentityHash = new("A")
			}
			if got := dtMust(quotaCacheLoad(conn, "key")); quotaTestJSON(t, got) != quotaTestJSON(t, want) {
				t.Fatalf("merged cache = %s, want %s", quotaTestJSON(t, got), quotaTestJSON(t, want))
			}
			if tc.keepOwner {
				next := save(new("B"), short, 3, QuotaReportSource{})
				if got := dtMust(quotaCacheLoad(conn, "key")); quotaTestJSON(t, got) != quotaTestJSON(t, next) {
					t.Fatalf("B inherited A's data: %s", quotaTestJSON(t, got))
				}
			}
		})
	}
}
