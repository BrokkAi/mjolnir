package accounts

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestInBandRateLimitsMergeAndIsolation(t *testing.T) {
	var tracker InBandRateLimits
	five, seven := int64(300), int64(10080)
	first, next := .2, .8
	status := "allowed"
	reading := core.InBandRateLimitReading{ObservedAtMs: 10, Status: &status, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", DurationMins: &five, Utilization: &first}, {Key: "seven_day", DurationMins: &seven, Utilization: &first}}}
	tracker.Record("p1", reading)
	tracker.Record("p2", reading)
	tracker.Record("p1", core.InBandRateLimitReading{ObservedAtMs: 20, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", Utilization: &next}}})
	older := reading
	older.ObservedAtMs = 5
	if tracker.Record("p1", older) || tracker.Record("p1", older) {
		t.Fatal("stale accepted")
	}
	// Another session's reading from the same millisecond is a distinct
	// report and replaces the stored window.
	sameTime := .9
	if !tracker.Record("p1", core.InBandRateLimitReading{ObservedAtMs: 20, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", Utilization: &sameTime}}}) {
		t.Fatal("same-time reading rejected")
	}
	o, _ := tracker.Observation("p1")
	if *o.Windows["five_hour"].Window.Utilization != sameTime || *o.Windows["seven_day"].Window.Utilization != first || o.AcceptedReadings != 3 || o.StaleReadings != 2 {
		t.Fatalf("bad merge: %+v", o)
	}
	*o.Windows["seven_day"].Window.Utilization = 1
	*o.Status = "changed"
	delete(o.Windows, "five_hour")
	fresh, _ := tracker.Observation("p1")
	other, _ := tracker.Observation("p2")
	if *fresh.Windows["seven_day"].Window.Utilization != first || *fresh.Status != status || len(fresh.Windows) != 2 || *other.Windows["five_hour"].Window.Utilization != first {
		t.Fatal("snapshot aliases or profiles leaked")
	}
}
func TestInBandRateLimitsShadow(t *testing.T) {
	profile := "inband-shadow-test"
	duration := int64(300)
	remaining := uint8(40)
	used := 1.0
	seconds := duration * 60
	windows := []wiretypes.QuotaWindow{{DurationSeconds: &seconds, RemainingPercent: &remaining}}
	health := ProfileHealthShared()
	health.Lock()
	now := time.Now()
	health.Health.ObserveQuota(profile, windows, now)
	diagnostic := core.TurnDiagnostic{}
	health.Health.Record(profile, "model", ProfileFaultRateLimited, &diagnostic, now)
	markBefore := *health.Health.Unhealthy(profile, "model", now)
	before := slices.Clone(health.Health.quotaWindows[profile])
	health.Unlock()
	var manager QuotaManager
	manager.Seed(wiretypes.ProfileQuota{ProfileID: profile, Windows: slices.Clone(windows)})
	reportBefore := *manager.Report(profile)
	InBandRateLimitsShared().Publish(map[string][]wiretypes.QuotaWindow{profile: slices.Clone(windows)}, nil)
	// A reading at 100% updates only the shadow observation.
	RecordSharedInBandRateLimit(profile, core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", DurationMins: &duration, Utilization: &used}}})
	o, _ := InBandRateLimitsShared().Observation(profile)
	w := o.Windows["five_hour"]
	if w.Delta == nil || *w.Delta != .4 || *w.PolledUtilization != .6 {
		t.Fatalf("comparison: %+v", w)
	}
	health.Lock()
	after := slices.Clone(health.Health.quotaWindows[profile])
	mark := health.Health.Unhealthy(profile, "model", now)
	health.Health.ForgetQuota(profile)
	health.Unlock()
	InBandRateLimitsShared().Publish(nil, nil)
	if !reflect.DeepEqual(before, after) || mark == nil || !reflect.DeepEqual(markBefore, *mark) || !reflect.DeepEqual(reportBefore, *manager.Report(profile)) {
		t.Fatal("shadow changed quota or health")
	}
}
func TestInBandRateLimitsConcurrent(t *testing.T) {
	var tracker InBandRateLimits
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				id := fmt.Sprint(i % 4)
				value := float64(j)
				tracker.Record(id, core.InBandRateLimitReading{ObservedAtMs: int64(j), Windows: []core.InBandRateLimitWindow{{Key: "five_hour", Utilization: &value}}})
				tracker.Observation(id)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < 4; i++ {
		o, ok := tracker.Observation(fmt.Sprint(i))
		if !ok || o.Windows["five_hour"].ObservedAtMs != 99 {
			t.Fatal("missing latest", o)
		}
	}
}

func TestInBandRateLimitsScopedComparison(t *testing.T) {
	var tracker InBandRateLimits
	duration := int64(10080)
	seconds := duration * 60
	opus := "opus"
	generalRemaining, opusRemaining := uint8(90), uint8(25)
	used := .9
	tracker.Publish(map[string][]wiretypes.QuotaWindow{"scoped": {
		{DurationSeconds: &seconds, RemainingPercent: &generalRemaining},
		{DurationSeconds: &seconds, RemainingPercent: &opusRemaining, ModelScope: &opus},
	}}, nil)
	tracker.Record("scoped", core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{{Key: "seven_day_opus", DurationMins: &duration, Utilization: &used}}})
	observation, _ := tracker.Observation("scoped")
	window := observation.Windows["seven_day_opus"]
	if window.PolledUtilization == nil || *window.PolledUtilization != .75 || window.Delta == nil || *window.Delta != used-.75 {
		t.Fatalf("scoped comparison: %+v", window)
	}
}

func TestInBandRateLimitsAmbiguousAndLegacyComparison(t *testing.T) {
	var tracker InBandRateLimits
	five := int64(300)
	seconds := five * 60
	remaining, other := uint8(40), uint8(70)
	primary, secondary := .5, .9
	// Claude's legacy usage response gives the five-hour window no duration.
	tracker.Publish(map[string][]wiretypes.QuotaWindow{"legacy": {
		{Label: "5H", RemainingPercent: &remaining},
	}}, nil)
	tracker.Record("legacy", core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{{Key: "five_hour", DurationMins: &five, Utilization: &primary}}})
	legacy, _ := tracker.Observation("legacy")
	if w := legacy.Windows["five_hour"]; w.PolledUtilization == nil || *w.PolledUtilization != .6 {
		t.Fatalf("legacy comparison: %+v", w)
	}
	// Two in-band windows of one length, or two polled windows of it, have
	// no defined pairing.
	tracker.Publish(map[string][]wiretypes.QuotaWindow{
		"codex": {{DurationSeconds: &seconds, RemainingPercent: &remaining}},
		"polled": {
			{DurationSeconds: &seconds, RemainingPercent: &remaining},
			{DurationSeconds: &seconds, RemainingPercent: &other},
		},
	}, nil)
	tracker.Record("codex", core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{
		{Key: "primary", DurationMins: &five, Utilization: &primary},
		{Key: "secondary", DurationMins: &five, Utilization: &secondary},
	}})
	tracker.Record("polled", core.InBandRateLimitReading{ObservedAtMs: 1, Windows: []core.InBandRateLimitWindow{{Key: "primary", DurationMins: &five, Utilization: &primary}}})
	codex, _ := tracker.Observation("codex")
	polled, _ := tracker.Observation("polled")
	if codex.Windows["primary"].Delta != nil || codex.Windows["secondary"].Delta != nil || polled.Windows["primary"].Delta != nil {
		t.Fatalf("ambiguous comparison: %+v %+v", codex, polled)
	}
}

func TestInBandRateLimitsIdentityBoundary(t *testing.T) {
	clock := int64(0)
	tracker := InBandRateLimits{now: func() int64 { return clock }}
	used := .4
	reading := func(at int64, key string) core.InBandRateLimitReading {
		return core.InBandRateLimitReading{ObservedAtMs: at, Windows: []core.InBandRateLimitWindow{{Key: key, Utilization: &used}}}
	}
	// The profile is repointed at 200: the old login's readings, recorded
	// before or after the reset, never land under the new identity.
	clock = 100
	tracker.Record("p", reading(100, "five_hour"))
	clock = 200
	tracker.Publish(nil, []string{"p"})
	if _, ok := tracker.Observation("p"); ok {
		t.Fatal("old identity's observation survived the reset")
	}
	if tracker.Record("p", reading(150, "five_hour")) {
		t.Fatal("reading from before the identity was accepted")
	}
	if !tracker.Record("p", reading(250, "five_hour")) {
		t.Fatal("reading of the new identity refused")
	}
	// Readings of the new identity recorded before the reset (a worker
	// clock ahead of the daemon's) are kept and all counted, including two
	// in one millisecond and one whose window a newer reading replaced.
	clock = 300
	tracker.Record("q", reading(400, "five_hour"))
	tracker.Record("q", reading(400, "seven_day"))
	tracker.Record("q", reading(350, "seven_day_opus"))
	tracker.Record("q", reading(410, "seven_day_opus"))
	tracker.Record("q", reading(290, "primary"))
	clock = 320
	tracker.Publish(nil, []string{"q"})
	clock = 310
	tracker.Publish(nil, []string{"q"})
	q, ok := tracker.Observation("q")
	if !ok || q.AcceptedReadings != 4 || q.LastAcceptedObservedAtMs != 410 || len(q.Windows) != 3 {
		t.Fatalf("kept readings: %+v", q)
	}
	// A later reading of another window keeps the newest time.
	if !tracker.Record("q", reading(330, "secondary")) {
		t.Fatal("new identity's later reading refused")
	}
	p, _ := tracker.Observation("p")
	q, _ = tracker.Observation("q")
	if p.PredatingReadings != 1 || p.AcceptedReadings != 1 || q.AcceptedReadings != 5 || q.LastAcceptedObservedAtMs != 410 {
		t.Fatalf("identity boundary: %+v %+v", p, q)
	}
}

func TestInBandRateLimitsLogsAcceptedObservations(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	clock := int64(100)
	tracker := InBandRateLimits{now: func() int64 { return clock }}
	duration, seconds := int64(300), int64(300*60)
	remaining, utilization := uint8(75), .75
	tracker.Publish(map[string][]wiretypes.QuotaWindow{
		"logged-profile": {{DurationSeconds: &seconds, RemainingPercent: &remaining}},
	}, nil)
	status := "warning"
	reading := core.InBandRateLimitReading{
		Provider: core.HarnessKindClaude, ObservedAtMs: 110, Status: &status,
		Windows: []core.InBandRateLimitWindow{{Key: "five_hour", DurationMins: &duration, Utilization: &utilization}},
	}
	if !tracker.Record("logged-profile", reading) {
		t.Fatal("window reading was not accepted")
	}

	decode := func() []map[string]any {
		t.Helper()
		var records []map[string]any
		scanner := bufio.NewScanner(bytes.NewReader(output.Bytes()))
		for scanner.Scan() {
			var record map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			records = append(records, record)
		}
		if err := scanner.Err(); err != nil {
			t.Fatal(err)
		}
		return records
	}
	assertRecord := func(record map[string]any, fields map[string]any) {
		t.Helper()
		if record["msg"] != "observed in-band rate limit" {
			t.Fatalf("message = %v", record["msg"])
		}
		for key, want := range fields {
			if got := record[key]; got != want {
				t.Errorf("%s = %v, want %v", key, got, want)
			}
		}
	}
	if records := decode(); len(records) != 1 {
		t.Fatalf("window records = %d, want 1: %v", len(records), records)
	} else {
		assertRecord(records[0], map[string]any{
			"profile_id": "logged-profile", "provider": "claude", "window": "five_hour",
			"utilization": .75, "polled_utilization": .25, "delta": .5,
		})
	}

	output.Reset()
	status = "rejected"
	if !tracker.Record("logged-profile", core.InBandRateLimitReading{Provider: core.HarnessKindClaude, ObservedAtMs: 111, Status: &status}) {
		t.Fatal("status-only reading was not accepted")
	}
	if records := decode(); len(records) != 1 {
		t.Fatalf("status records = %d, want 1: %v", len(records), records)
	} else {
		assertRecord(records[0], map[string]any{"profile_id": "logged-profile", "status": "rejected"})
	}

	output.Reset()
	if tracker.Record("logged-profile", core.InBandRateLimitReading{Provider: core.HarnessKindClaude, ObservedAtMs: 105, Windows: reading.Windows}) {
		t.Fatal("stale reading was accepted")
	}
	clock = 120
	tracker.Publish(nil, []string{"logged-profile"})
	if tracker.Record("logged-profile", core.InBandRateLimitReading{Provider: core.HarnessKindClaude, ObservedAtMs: 119, Windows: reading.Windows}) {
		t.Fatal("predating reading was accepted")
	}
	if records := decode(); len(records) != 0 {
		t.Fatalf("rejected readings emitted logs: %v", records)
	}
}

func TestInBandRateLimitsComparisonRequiresCurrentQuotaPeriod(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const baseResetSeconds int64 = 1_765_000_600
	duration, seconds := int64(300), int64(300*60)
	remaining, utilization := uint8(50), .2
	polled := func(reset int64) []wiretypes.QuotaWindow {
		return []wiretypes.QuotaWindow{{
			DurationSeconds: &seconds, RemainingPercent: &remaining, ResetsAtEpochSeconds: &reset,
		}}
	}
	tracker := InBandRateLimits{}
	tracker.Publish(map[string][]wiretypes.QuotaWindow{
		"different-period":       polled(baseResetSeconds),
		"expired-poll":           polled(baseResetSeconds),
		"ambiguous-expired-poll": append(polled(baseResetSeconds), polled(baseResetSeconds+1000)...),
		"same-period":            polled(baseResetSeconds),
	}, nil)
	reading := func(atMs int64, resetMs *int64) core.InBandRateLimitReading {
		return core.InBandRateLimitReading{
			Provider: core.HarnessKindClaude, ObservedAtMs: atMs,
			Windows: []core.InBandRateLimitWindow{{
				Key: "five_hour", DurationMins: &duration,
				Utilization: &utilization, ResetsAtMs: resetMs,
			}},
		}
	}
	newPeriodReset := (baseResetSeconds + 100) * 1000
	if !tracker.Record("different-period", reading((baseResetSeconds-100)*1000, &newPeriodReset)) {
		t.Fatal("new-period reading was rejected")
	}
	if !tracker.Record("expired-poll", reading(baseResetSeconds*1000+1, nil)) {
		t.Fatal("reading after the poll reset was rejected")
	}
	if !tracker.Record("ambiguous-expired-poll", reading(baseResetSeconds*1000+1, nil)) {
		t.Fatal("ambiguous reading was rejected")
	}
	samePeriodReset := baseResetSeconds * 1000
	if !tracker.Record("same-period", reading((baseResetSeconds-100)*1000, &samePeriodReset)) {
		t.Fatal("same-period reading was rejected")
	}

	for _, profile := range []string{"different-period", "expired-poll", "ambiguous-expired-poll"} {
		observation, ok := tracker.Observation(profile)
		if !ok {
			t.Fatalf("missing observation for %s", profile)
		}
		window := observation.Windows["five_hour"]
		if window.PolledUtilization != nil || window.Delta != nil {
			t.Errorf("%s comparison crossed a reset: %+v", profile, window)
		}
	}
	observation, ok := tracker.Observation("same-period")
	if !ok {
		t.Fatal("missing same-period observation")
	}
	window := observation.Windows["five_hour"]
	if window.PolledUtilization == nil || window.Delta == nil {
		t.Fatalf("same-period comparison missing: %+v", window)
	}

	records := make(map[string]map[string]any)
	scanner := bufio.NewScanner(bytes.NewReader(output.Bytes()))
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "observed in-band rate limit" {
			t.Fatalf("unexpected message: %v", record["msg"])
		}
		records[record["profile_id"].(string)] = record
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"different-period", "expired-poll", "ambiguous-expired-poll"} {
		record, ok := records[profile]
		if !ok {
			t.Errorf("missing log for %s", profile)
			continue
		}
		if _, ok := record["delta"]; ok {
			t.Errorf("%s log has cross-period delta: %v", profile, record["delta"])
		}
	}
	if record := records["same-period"]; record["delta"] == nil || record["polled_utilization"] == nil {
		t.Errorf("same-period log lacks comparison: %v", record)
	}
}
