// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise the
// quota poller and the Claude grant renewal of pollers/quota.rs.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A profile whose probe needs no network: a custom provider that publishes no
// quota endpoint reports usage pricing.
func probelessRequest(id string) accounts.QuotaRefreshRequest {
	return accounts.QuotaRefreshRequest{
		ProfileID:   id,
		Harness:     core.HarnessKindCodex,
		AuthScheme:  core.AuthSchemeApiKey{EnvKey: "PROVIDER_API_KEY"},
		SourceHome:  "/nonexistent-quota-home",
		Environment: map[string]string{},
		Cwd:         ".",
		CodexSource: core.CodexQuotaSourceProvider{Value: core.ProviderCredential{
			ID:     "other",
			Host:   "example.invalid",
			APIKey: "key",
		}},
		OpencodeUsagePriced: false,
	}
}

func storedReport(id string, ageSeconds uint64) wiretypes.ProfileQuota {
	remaining := uint8(42)
	return wiretypes.ProfileQuota{
		ProfileID: id,
		Harness:   core.HarnessKindCodex,
		Windows: []wiretypes.QuotaWindow{{
			Label:            "Week",
			RemainingPercent: &remaining,
		}},
		RefreshedAtEpochSeconds: core.EpochSeconds() - ageSeconds,
	}
}

func quotaPollerWithStore(t *testing.T, stored []wiretypes.ProfileQuota) (*async.WatchSender[QuotaRefreshBatch], *async.MpscReceiver[QuotaUpdate]) {
	t.Helper()
	return quotaPollerWithLauncher(t, stored, accounts.ClaudeLauncherManaged{})
}

// quotaPollerWithLauncher is quotaPollerWithStore whose Claude grant renewals
// run launcher, so a test never reaches the managed Claude Code installation.
// The poller and its checks end with the test, before the directories they use
// are removed.
func quotaPollerWithLauncher(t *testing.T, stored []wiretypes.ProfileQuota, launcher accounts.ClaudeLauncher) (*async.WatchSender[QuotaRefreshBatch], *async.MpscReceiver[QuotaUpdate]) {
	t.Helper()
	profiles, updates, stopped := spawnQuotaRefresherWith(func(request *accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool) {
		for _, report := range stored {
			if report.ProfileID == request.ProfileID {
				return report, true
			}
		}
		return wiretypes.ProfileQuota{}, false
	}, launcher)
	t.Cleanup(func() {
		profiles.Close()
		updates.Close()
		<-stopped
	})
	return profiles, updates
}

// quotaFakeClaude is the renewal program of a renewableClaudeProfile in
// directory.
func quotaFakeClaude(directory string) accounts.ClaudeLauncher {
	return accounts.ClaudeLauncherProgram{Value: filepath.Join(directory, "bin", "claude")}
}

func openGateRenewal(directory string) grantRenewal {
	return grantRenewal{launcher: quotaFakeClaude(directory), gate: core.UpgradeGate()}
}

func quotaBatch(generation uint64, refresh bool, ids ...string) QuotaRefreshBatch {
	profiles := []accounts.QuotaRefreshRequest{}
	for _, id := range ids {
		profiles = append(profiles, probelessRequest(id))
	}
	batch := QuotaRefreshBatch{
		Generation:     generation,
		Profiles:       profiles,
		Extra:          []accounts.QuotaRefreshRequest{},
		Grants:         []accounts.QuotaRefreshRequest{},
		RejectedLogins: map[string]map[string]struct{}{},
		ForcedProbes:   map[string]uint64{},
	}
	if refresh {
		batch.RefreshSequence = generation
	}
	return batch
}

// receiveWithin is `tokio::time::timeout(limit, updates.recv())`.
func receiveWithin(t *testing.T, updates *async.MpscReceiver[QuotaUpdate], limit time.Duration) (QuotaUpdate, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	update, ok := updates.Recv(ctx)
	if !ok && ctx.Err() == nil {
		t.Fatal("the poller runs")
	}
	return update, ok
}

// nextQuotaUpdate is the next update that is not a credential delivery
// notice: these assertions concern usage probes.
func nextQuotaUpdate(t *testing.T, updates *async.MpscReceiver[QuotaUpdate]) QuotaUpdate {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatal("an update arrives")
		}
		if _, grant := update.(QuotaUpdateGrant); !grant {
			return update
		}
	}
}

func assertQuotaQuiet(t *testing.T, updates *async.MpscReceiver[QuotaUpdate]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	for {
		update, ok := updates.Recv(ctx)
		if !ok {
			if ctx.Err() == nil {
				t.Fatal("the poller runs")
			}
			return
		}
		if _, grant := update.(QuotaUpdateGrant); !grant {
			t.Fatalf("expected no probe, got %+v", update)
		}
	}
}

func requireRefreshing(t *testing.T, update QuotaUpdate, profileIDs ...string) {
	t.Helper()
	refreshing, ok := update.(QuotaUpdateRefreshing)
	if !ok || !slices.Equal(refreshing.ProfileIDs, profileIDs) {
		t.Fatalf("update = %+v, want refreshing %v", update, profileIDs)
	}
}

func requireFinished(t *testing.T, update QuotaUpdate, generation uint64) {
	t.Helper()
	finished, ok := update.(QuotaUpdateFinished)
	if !ok || finished.Generation != generation {
		t.Fatalf("update = %+v, want finished generation %d", update, generation)
	}
}

func requireReport(t *testing.T, update QuotaUpdate) accounts.QuotaRefreshOutcome {
	t.Helper()
	report, ok := update.(QuotaUpdateReport)
	if !ok {
		t.Fatalf("update = %+v, want a report", update)
	}
	return report.Value
}

func TestAReportYoungerThanTheIntervalIsPublishedAndNotProbed(t *testing.T) {
	stored := storedReport("a", 60)
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{stored})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if !reflect.DeepEqual(outcome.Report, stored) {
		t.Fatalf("the stored report is published first: %+v, want %+v", outcome.Report, stored)
	}
	assertQuotaQuiet(t, updates)
	// The next probe waits for the report to age out.
	if got, want := nextProbeAt(&stored), stored.RefreshedAtEpochSeconds+uint64(accounts.QuotaRefreshInterval/time.Second); got != want {
		t.Fatalf("next probe at %d, want %d", got, want)
	}
	if got := nextProbeAt(nil); got != 0 {
		t.Fatalf("next probe of no report at %d, want 0", got)
	}
}

func TestAReportOlderThanTheIntervalIsProbedAtStart(t *testing.T) {
	stored := storedReport("a", uint64(accounts.QuotaRefreshInterval/time.Second)+60)
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{stored})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	requireRefreshing(t, nextQuotaUpdate(t, updates), "a")
	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if outcome.Report.RefreshedAtEpochSeconds <= stored.RefreshedAtEpochSeconds {
		t.Fatalf("the probe reports: refreshed at %d, stored %d", outcome.Report.RefreshedAtEpochSeconds, stored.RefreshedAtEpochSeconds)
	}
	requireFinished(t, nextQuotaUpdate(t, updates), 1)
}

func TestAReloadProbesOnlyTheProfileItAdded(t *testing.T) {
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{storedReport("a", 60)})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	requireReport(t, nextQuotaUpdate(t, updates))
	assertQuotaQuiet(t, updates)

	profiles.SendReplace(quotaBatch(2, false, "a", "b"))
	requireRefreshing(t, nextQuotaUpdate(t, updates), "b")
	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if outcome.Report.ProfileID != "b" {
		t.Fatalf("the new profile reports: %q", outcome.Report.ProfileID)
	}
	requireFinished(t, nextQuotaUpdate(t, updates), 2)
	assertQuotaQuiet(t, updates)
}

func TestExtraProfilesAreProbedOnceAndNeverOnTheBatchSchedule(t *testing.T) {
	profiles, updates := quotaPollerWithStore(t, nil)
	withExtra := quotaBatch(1, false, "a")
	withExtra.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	profiles.SendReplace(withExtra)
	// The extra's one-shot probe runs beside the batch cycle and is no part
	// of it.
	cycleAndExtra(t, updates, 1)
	assertQuotaQuiet(t, updates)

	// A batch change does not re-probe an extra it already answered.
	same := quotaBatch(2, false, "a")
	same.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	profiles.SendReplace(same)
	assertQuotaQuiet(t, updates)

	// A forced refresh re-reads it, and a changed identity is a new question.
	forced := quotaBatch(3, true, "a")
	forced.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	profiles.SendReplace(forced)
	cycleAndExtra(t, updates, 3)

	changed := probelessRequest("extra")
	changed.CodexSource = core.CodexQuotaSourceProvider{Value: core.ProviderCredential{
		ID:     "other",
		Host:   "example.invalid",
		APIKey: "key2",
	}}
	next := quotaBatch(4, false, "a")
	next.RefreshSequence = forced.RefreshSequence
	next.Extra = []accounts.QuotaRefreshRequest{changed}
	profiles.SendReplace(next)
	if got := nextUpdateReport(t, updates); got != "extra" {
		t.Fatalf("report for %q, want extra", got)
	}
	assertQuotaQuiet(t, updates)
}

// A profile that leaves the schedule for a one-off probe with another
// identity is probed at once: the old account's hold is not its own.
func TestAProfileMovedToAOneOffProbeWithANewIdentityDropsTheOldHold(t *testing.T) {
	held := storedReport("a", 0)
	holdUntil := core.EpochSeconds() + 300
	held.RateLimitedUntilEpochSeconds = &holdUntil
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{held})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	if outcome := requireReport(t, nextQuotaUpdate(t, updates)); !reflect.DeepEqual(outcome.Report, held) {
		t.Fatalf("the held report is published: %+v", outcome.Report)
	}
	assertQuotaQuiet(t, updates)

	changed := probelessRequest("a")
	changed.SourceHome = "/another-quota-home"
	moved := quotaBatch(2, false)
	moved.Extra = []accounts.QuotaRefreshRequest{changed}
	moved.ForcedProbes = map[string]uint64{"a": 1}
	profiles.SendReplace(moved)
	if outcome := requireReport(t, nextQuotaUpdate(t, updates)); outcome.CacheIdentity != changed.CacheIdentity() {
		t.Fatal("the report is not of the new identity")
	}
	assertQuotaQuiet(t, updates)
}

// A Codex profile whose check hangs in its app-server until the test
// creates `release` in `directory`, and a count of the checks started. Closing
// the poller waits for a running check instead of cancelling it, so the end of
// the test creates `release` before any cleanup runs. The check also ends by
// itself once the directory or this process is gone, or after a little over a
// minute, so a killed test leaves nothing running.
func hangingCodexProfile(t *testing.T, directory, profileID string) (accounts.QuotaRefreshRequest, func() int) {
	t.Helper()
	release := filepath.Join(directory, "release")
	starts := filepath.Join(directory, "starts")
	released := make(chan struct{})
	context.AfterFunc(t.Context(), func() {
		defer close(released)
		_ = os.WriteFile(release, nil, 0o666)
	})
	t.Cleanup(func() { <-released })
	// The product stops a check that has not answered within a minute
	// (codexUsageRequestTimeout in internal/accounts), so none is held longer.
	const pause = 50 * time.Millisecond
	held := fmt.Sprintf("[ ! -e '%s' ] && [ -d '%s' ] && [ \"$n\" -lt %d ]", release, directory, time.Minute/pause)
	if runtime.GOOS != "windows" {
		// Git's shell on Windows may not know this process by its Windows id,
		// so there only the limit ends the check of a killed test.
		held += fmt.Sprintf(" && kill -0 %d 2>/dev/null", os.Getpid())
	}
	core.InstallFakeCommand(directory, "codex", fmt.Sprintf(
		"#!/bin/sh\necho started >> '%s'\nn=0\nwhile %s; do n=$((n+1)); sleep %g; done\nexit 1\n", starts, held, pause.Seconds()))
	request := probelessRequest(profileID)
	request.AuthScheme = core.AuthSchemeNativeLogin{}
	request.CodexSource = core.CodexQuotaSourceChatGptLogin{}
	request.SourceHome = directory
	request.Cwd = directory
	// The stand-in's shell finds sleep in the system directories; on Windows
	// Git's shell, which runs the stand-in there, puts its own tools on PATH.
	request.Environment = map[string]string{
		"PATH": strings.Join([]string{directory, "/usr/bin", "/bin"}, string(os.PathListSeparator)),
	}
	started := func() int {
		text, err := os.ReadFile(starts)
		if err != nil {
			return 0
		}
		return len(strings.Split(strings.TrimSuffix(string(text), "\n"), "\n"))
	}
	return request, started
}

func mustRead(path string) []byte {
	text, _ := os.ReadFile(path)
	return text
}

func waitForStarts(t *testing.T, started func() int, count int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for started() < count {
		if time.Now().After(deadline) {
			t.Fatal("the hanging check reaches its app-server")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Hard-won: #1595: one slow quota check held up every other profile's checks, including forced ones.
func TestASlowQuotaCheckHoldsUpNoOtherProfile(t *testing.T) {
	directory := t.TempDir()
	release := filepath.Join(directory, "release")
	slow, started := hangingCodexProfile(t, directory, "slow")
	profiles, updates := quotaPollerWithStore(t, nil)
	first := quotaBatch(1, false, "fast")
	first.Profiles = slices.Insert(first.Profiles, 0, slow)
	profiles.SendReplace(first)
	requireRefreshing(t, nextQuotaUpdate(t, updates), "slow", "fast")
	if got := nextUpdateReport(t, updates); got != "fast" {
		t.Fatalf("report for %q, want fast", got)
	}
	waitForStarts(t, started, 1)

	// A named refresh of both: the fast profile answers while the slow check
	// still hangs, which is not started a second time. Its cycle opened after
	// the first one, so it reports finished after it.
	named := first.clone()
	named.Generation = 2
	named.ForcedProbes = map[string]uint64{"fast": 1, "slow": 1}
	profiles.SendReplace(named.clone())
	requireRefreshing(t, nextQuotaUpdate(t, updates), "fast")
	if got := nextUpdateReport(t, updates); got != "fast" {
		t.Fatalf("report for %q, want fast", got)
	}
	assertQuotaQuiet(t, updates)

	// Each refresh-all re-reads the fast profile now and owes the slow one a
	// check after the hanging one, which may predate the request.
	for _, generation := range []uint64{3, 4} {
		all := named.clone()
		all.Generation = generation
		all.RefreshSequence = generation
		profiles.SendReplace(all)
		requireRefreshing(t, nextQuotaUpdate(t, updates), "fast")
		if got := nextUpdateReport(t, updates); got != "fast" {
			t.Fatalf("report for %q, want fast", got)
		}
		assertQuotaQuiet(t, updates)
	}
	if got := started(); got != 1 {
		t.Fatalf("started = %d, want 1", got)
	}

	// Released, the slow check reports and ends the first two cycles; one
	// more check answers both refresh-alls and the named request.
	requireNoError(t, os.WriteFile(release, nil, 0o666))
	if got := nextUpdateReport(t, updates); got != "slow" {
		t.Fatalf("report for %q, want slow", got)
	}
	requireRefreshing(t, nextQuotaUpdate(t, updates), "slow")
	for _, generation := range []uint64{1, 2} {
		requireFinished(t, nextQuotaUpdate(t, updates), generation)
	}
	if got := nextUpdateReport(t, updates); got != "slow" {
		t.Fatalf("report for %q, want slow", got)
	}
	for _, generation := range []uint64{3, 4} {
		requireFinished(t, nextQuotaUpdate(t, updates), generation)
	}
	assertQuotaQuiet(t, updates)
	if got := started(); got != 2 {
		t.Fatalf("started = %d, want 2", got)
	}
}

// A refresh-all re-reads a one-shot extra, and one already being checked
// may have started before the request: it is checked again once it ends.
func TestARefreshAllRechecksAOneShotProbeThatWasRunning(t *testing.T) {
	directory := t.TempDir()
	extra, started := hangingCodexProfile(t, directory, "extra")
	profiles, updates := quotaPollerWithStore(t, nil)
	first := quotaBatch(1, false, "a")
	first.Extra = []accounts.QuotaRefreshRequest{extra}
	profiles.SendReplace(first.clone())
	for _, expected := range []uint64{1, 2} {
		if expected == 2 {
			all := first.clone()
			all.Generation = 2
			all.RefreshSequence = 2
			profiles.SendReplace(all)
		}
		requireRefreshing(t, nextQuotaUpdate(t, updates), "a")
		if got := nextUpdateReport(t, updates); got != "a" {
			t.Fatalf("report for %q, want a", got)
		}
		requireFinished(t, nextQuotaUpdate(t, updates), expected)
		waitForStarts(t, started, 1)
		assertQuotaQuiet(t, updates)
	}
	if got := started(); got != 1 {
		t.Fatalf("started = %d, want 1", got)
	}

	requireNoError(t, os.WriteFile(filepath.Join(directory, "release"), nil, 0o666))
	if got := nextUpdateReport(t, updates); got != "extra" {
		t.Fatalf("report for %q, want extra", got)
	}
	if got := nextUpdateReport(t, updates); got != "extra" {
		t.Fatalf("report for %q, want extra", got)
	}
	assertQuotaQuiet(t, updates)
	if got := started(); got != 2 {
		t.Fatalf("started = %d, want 2", got)
	}
}

// A cycle over profile "a" and a one-shot probe of "extra", which run
// concurrently (#1595): the cycle reports "a" before it finishes, and the
// extra reports whenever its own check ends.
func cycleAndExtra(t *testing.T, updates *async.MpscReceiver[QuotaUpdate], generation uint64) {
	t.Helper()
	requireRefreshing(t, nextQuotaUpdate(t, updates), "a")
	var seen []string
	for range 3 {
		switch update := nextQuotaUpdate(t, updates).(type) {
		case QuotaUpdateReport:
			seen = append(seen, update.Value.Report.ProfileID)
		case QuotaUpdateFinished:
			if update.Generation != generation {
				t.Fatalf("finished generation %d, want %d", update.Generation, generation)
			}
			seen = append(seen, "finished")
		default:
			t.Fatalf("unexpected quota update %+v", update)
		}
	}
	position := func(name string) int {
		index := slices.Index(seen, name)
		if index < 0 {
			t.Fatalf("%s is missing from %v", name, seen)
		}
		return index
	}
	if position("a") >= position("finished") {
		t.Fatalf("%v", seen)
	}
	position("extra")
}

func nextUpdateReport(t *testing.T, updates *async.MpscReceiver[QuotaUpdate]) string {
	t.Helper()
	update := nextQuotaUpdate(t, updates)
	report, ok := update.(QuotaUpdateReport)
	if !ok {
		t.Fatalf("expected a report, got %+v", update)
	}
	return report.Value.Report.ProfileID
}

func TestAnExplicitRefreshProbesEveryProfileEvenWhenFresh(t *testing.T) {
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{storedReport("a", 60)})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	requireReport(t, nextQuotaUpdate(t, updates))
	profiles.SendReplace(quotaBatch(2, true, "a"))
	requireRefreshing(t, nextQuotaUpdate(t, updates), "a")
	requireReport(t, nextQuotaUpdate(t, updates))
	requireFinished(t, nextQuotaUpdate(t, updates), 2)
}

// A named refresh probes even a fresh report, and a forced extra answers
// again. The pulse is consumed once: the next batch change re-probes nothing.
func TestAForcedProfileProbeAnswersNowAndOnlyOnce(t *testing.T) {
	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{storedReport("a", 60)})
	profiles.SendReplace(quotaBatch(1, false, "a"))
	// The fresh stored report is published without a probe.
	requireReport(t, nextQuotaUpdate(t, updates))
	assertQuotaQuiet(t, updates)

	forcedMap := func(sequence uint64) map[string]uint64 {
		return map[string]uint64{"a": sequence, "extra": sequence}
	}
	forced := quotaBatch(2, false, "a")
	forced.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	forced.ForcedProbes = forcedMap(1)
	profiles.SendReplace(forced)
	cycleAndExtra(t, updates, 2)
	assertQuotaQuiet(t, updates)

	// A batch carrying the same requests again — one a coalesced channel
	// never delivered — answers nothing twice.
	quiet := quotaBatch(3, false, "a")
	quiet.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	quiet.ForcedProbes = forcedMap(1)
	profiles.SendReplace(quiet)
	assertQuotaQuiet(t, updates)

	// A new request for the same profiles is a new sequence and answers again.
	again := quotaBatch(4, false, "a")
	again.Extra = []accounts.QuotaRefreshRequest{probelessRequest("extra")}
	again.ForcedProbes = forcedMap(2)
	profiles.SendReplace(again)
	cycleAndExtra(t, updates, 4)
	assertQuotaQuiet(t, updates)
}

func TestAShortHoldOnAnOldReadingWaitsAFullIntervalFromTheRefusedAttempt(t *testing.T) {
	// The good reading is long past its interval; the provider's hold (60 s)
	// is over a minute after the refused attempt. Scheduling on the hold
	// would re-probe every minute for as long as the provider keeps refusing.
	interval := uint64(accounts.QuotaRefreshInterval / time.Second)
	now := core.EpochSeconds()
	good := storedReport("a", interval+3_600)
	retryAfter := 30 * time.Second
	until, nextCheck := accounts.RefusedCheckSchedule(now, &retryAfter)
	refused := storedReport("a", 0)
	refused.Windows = []wiretypes.QuotaWindow{}
	refused.Error = pointerTo("rate limited")
	refused.RefreshedAtEpochSeconds = now
	refused.RateLimitedUntilEpochSeconds = &until
	refused.NextCheckAtEpochSeconds = &nextCheck
	// What the poller publishes: the old good reading, with the refusal's schedule.
	held := accounts.HoldReport(&good, refused)
	if held.RefreshedAtEpochSeconds != good.RefreshedAtEpochSeconds {
		t.Fatalf("held refreshed at %d, want %d", held.RefreshedAtEpochSeconds, good.RefreshedAtEpochSeconds)
	}
	if got, want := nextProbeAt(&held), now+interval; got != want {
		t.Fatalf("next probe at %d, want %d", got, want)
	}
	// The hold stays the provider's own; a forced probe is allowed past it.
	if !onHold(&held, now) {
		t.Fatal("the report is not on hold")
	}
	if onHold(&held, now+61) {
		t.Fatal("the hold outlasts the provider's")
	}
}

func TestAHeldProfileIsNotProbedByTheScheduleOrByARefresh(t *testing.T) {
	// Its last good reading is old, so only the hold keeps it from a probe.
	held := storedReport("a", uint64(accounts.QuotaRefreshInterval/time.Second)+600)
	holdUntil := core.EpochSeconds() + 300
	held.RateLimitedUntilEpochSeconds = &holdUntil
	if nextProbeAt(&held) <= core.EpochSeconds() {
		t.Fatal("the held reading is due")
	}

	profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{held})
	profiles.SendReplace(quotaBatch(1, false, "a", "b"))
	// The held profile is published with its hold and its old reading.
	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if !reflect.DeepEqual(outcome.Report, held) {
		t.Fatalf("the held report is published: %+v, want %+v", outcome.Report, held)
	}
	// Only the profile that is not held is probed.
	requireRefreshing(t, nextQuotaUpdate(t, updates), "b")
	if got := requireReport(t, nextQuotaUpdate(t, updates)).Report.ProfileID; got != "b" {
		t.Fatalf("report for %q, want b", got)
	}
	if _, finished := nextQuotaUpdate(t, updates).(QuotaUpdateFinished); !finished {
		t.Fatal("the cycle finishes")
	}

	// An explicit refresh asks the profile that is not held, and not the held one.
	profiles.SendReplace(quotaBatch(2, true, "a", "b"))
	requireRefreshing(t, nextQuotaUpdate(t, updates), "b")
	if got := requireReport(t, nextQuotaUpdate(t, updates)).Report.ProfileID; got != "b" {
		t.Fatalf("report for %q, want b", got)
	}
	requireFinished(t, nextQuotaUpdate(t, updates), 2)
}

const (
	eightHoursMs = int64(8 * 3_600_000)
	oneHourMs    = int64(3_600_000)
)

// skipUnlessLinuxClaudeFixtures is the platform condition of Rust's
// `cfg(all(unix, not(target_os = "macos")))` on the Claude renewal tests.
func skipUnlessLinuxClaudeFixtures(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("Rust compiles this test for Unix other than macOS only")
	}
}

// A stand-in for `claude auth login` in `directory/bin` that exchanges the
// refresh token it is given for a login lasting `renewedLifetimeMs` (the real
// command grants 8 h), numbering its tokens so each renewal needs the last one,
// and a profile home whose login expires in `expiresInMs` (an hour is inside
// the 4 h lead).
// Returns the request for that profile and its credential file.
func renewableClaudeProfile(t *testing.T, directory, id string, renewedLifetimeMs, expiresInMs int64) (accounts.QuotaRefreshRequest, string) {
	t.Helper()
	bin := filepath.Join(directory, "bin")
	home := filepath.Join(directory, "home-"+id)
	requireNoError(t, os.MkdirAll(bin, 0o777))
	requireNoError(t, os.MkdirAll(home, 0o777))
	claude := filepath.Join(bin, "claude")
	if _, err := os.Stat(claude); err != nil {
		core.InstallFakeCommand(bin, "claude", strings.ReplaceAll(`#!/bin/sh
n=$(cat "$CLAUDE_CONFIG_DIR/renewals" 2>/dev/null || echo 0)
n=$((n + 1))
test "$CLAUDE_CODE_OAUTH_REFRESH_TOKEN" = "refresh-$n" || exit 3
echo "$n" > "$CLAUDE_CONFIG_DIR/renewals"
expires=$(( $(date +%s) * 1000 + RENEWED_LIFETIME_MS ))
printf '{"claudeAiOauth":{"accessToken":"access-%s","refreshToken":"refresh-%s","expiresAt":%s,"scopes":["user:inference"]}}' "$((n + 1))" "$((n + 1))" "$expires" > "$CLAUDE_CONFIG_DIR/.credentials.json.new"
mv "$CLAUDE_CONFIG_DIR/.credentials.json.new" "$CLAUDE_CONFIG_DIR/.credentials.json"
`, "RENEWED_LIFETIME_MS", strconv.FormatInt(renewedLifetimeMs, 10)))
	}
	credentials := filepath.Join(home, ".credentials.json")
	expiresInAnHour := core.EpochMillis() + expiresInMs
	requireNoError(t, os.WriteFile(credentials, []byte(fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"access-1","refreshToken":"refresh-1","expiresAt":%d,"scopes":["user:inference"]}}`,
		expiresInAnHour)), 0o666))
	request := accounts.QuotaRefreshRequest{
		ProfileID:           id,
		Harness:             core.HarnessKindClaude,
		AuthScheme:          core.AuthSchemeNativeLogin{},
		SourceHome:          home,
		Environment:         map[string]string{"PATH": bin + ":/usr/bin:/bin"},
		Cwd:                 ".",
		CodexSource:         core.CodexQuotaSourceUsagePriced{Provider: ""},
		OpencodeUsagePriced: false,
	}
	return request, credentials
}

// recvGrantUpdate is `timeout(20 s, updates.recv()).unwrap().unwrap()`.
func recvGrantUpdate(t *testing.T, updates *async.MpscReceiver[QuotaUpdate]) QuotaUpdate {
	t.Helper()
	update, ok := receiveWithin(t, updates, 20*time.Second)
	if !ok {
		t.Fatal("no update arrived")
	}
	return update
}

func requireGrant(t *testing.T, update QuotaUpdate) QuotaUpdateGrant {
	t.Helper()
	grant, ok := update.(QuotaUpdateGrant)
	if !ok {
		t.Fatalf("%+v", update)
	}
	return grant
}

func TestAnotherDaemonsClaudeLoginChangeIsForwardedToPolicy(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	batches, receiver := async.NewWatch(QuotaRefreshBatch{Grants: []accounts.QuotaRefreshRequest{request}})
	sender, updates := async.NewMpsc[QuotaUpdate](4)
	loop := core.Spawn(func() struct{} {
		renewGrantWhenDue(context.Background(), request, receiver, accounts.QuotaRefreshInterval, openGateRenewal(directory), &sender)
		return struct{}{}
	})

	// The login starts due, so the loop's first check renews it. That update
	// proves the loop has observed its baseline before the file changes.
	first := requireGrant(t, recvGrantUpdate(t, updates))
	if _, renewed := first.Check.(accounts.GrantCheckRenewed); !renewed || first.LoginChanged {
		t.Fatalf("%+v", first)
	}
	expiresAtMs := core.EpochMillis() + 9*oneHourMs
	requireNoError(t, os.WriteFile(credentials, []byte(fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"external-login","refreshToken":"external-refresh","expiresAt":%d,"scopes":["user:inference"]}}`,
		expiresAtMs)), 0o666))
	batches.SendModify(func(*QuotaRefreshBatch) {})

	update := requireGrant(t, recvGrantUpdate(t, updates))
	waiting, isWaiting := update.Check.(accounts.GrantCheckWaiting)
	if !isWaiting || waiting.DueAtMs == nil || !update.LoginChanged {
		t.Fatalf("%+v", update)
	}
	batches.SendModify(func(batch *QuotaRefreshBatch) { batch.Grants = nil })
	if _, err := loop.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// grantRefresherFixture starts spawnGrantRefresher over a batch and
// ends it with the test.
func spawnGrantRefresherForTest(t *testing.T, batches *async.WatchSender[QuotaRefreshBatch], receiver *async.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *async.MpscSender[QuotaUpdate]) {
	t.Helper()
	spawnGrantRefresher(receiver, recheck, renewal, updates)
	t.Cleanup(batches.Close)
}

// withRejectedLogins sets one profile's refused access tokens in a fresh map:
// a batch a poller has read is never edited in place.
func withRejectedLogins(batch *QuotaRefreshBatch, profileID string, tokens ...string) {
	rejected := map[string]map[string]struct{}{}
	for id, existing := range batch.RejectedLogins {
		rejected[id] = existing
	}
	set := map[string]struct{}{}
	for _, token := range tokens {
		set[token] = struct{}{}
	}
	rejected[profileID] = set
	batch.RejectedLogins = rejected
}

// Hard-won: #1529: an unexpired refused login waited hours for its scheduled renewal.
func TestARefusedUnexpiredClaudeLoginWakesBothDaemonsAndIsExchangedOnce(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, 7*oneHourMs)
	batches, receiver := async.NewWatch(QuotaRefreshBatch{Grants: []accounts.QuotaRefreshRequest{request}})
	var results []*async.MpscReceiver[QuotaUpdate]
	for range 2 {
		sender, updates := async.NewMpsc[QuotaUpdate](32)
		spawnGrantRefresherForTest(t, batches, receiver.Clone(), accounts.QuotaRefreshInterval, openGateRenewal(directory), &sender)
		results = append(results, updates)
	}
	// Both tasks are sleeping on a seven-hour unexpired login.
	for _, updates := range results {
		assertQuotaQuiet(t, updates)
	}
	renewals := filepath.Join(filepath.Dir(credentials), "renewals")
	if _, err := os.Stat(renewals); err == nil {
		t.Fatal("a renewal ran for an unexpired login")
	}
	loginBytes, err := os.ReadFile(credentials)
	requireNoError(t, err)
	rejected, ok := core.ClaudeAccessTokenFingerprint(loginBytes)
	if !ok {
		t.Fatal("the login has an access token")
	}
	batches.SendModify(func(batch *QuotaRefreshBatch) { withRejectedLogins(batch, request.ProfileID, rejected) })
	for _, updates := range results {
		update := requireGrant(t, recvGrantUpdate(t, updates))
		switch check := update.Check.(type) {
		case accounts.GrantCheckRenewed:
		case accounts.GrantCheckWaiting:
			if check.DueAtMs == nil {
				t.Fatalf("%+v", update)
			}
		default:
			t.Fatalf("%+v", update)
		}
		if _, contains := update.RejectedLogins[rejected]; !contains {
			t.Fatalf("%+v", update)
		}
	}
	requireRenewalCount := func(want string) {
		t.Helper()
		text, err := os.ReadFile(renewals)
		requireNoError(t, err)
		if got := strings.TrimSpace(string(text)); got != want {
			t.Fatalf("renewals = %q, want %q", got, want)
		}
	}
	requireRenewalCount("1")
	// A delayed repeat of the same refusal wakes the loops but may not spend
	// the replacement token, even across two daemon instances.
	batches.SendModify(func(*QuotaRefreshBatch) {})
	for _, updates := range results {
		update := requireGrant(t, recvGrantUpdate(t, updates))
		waiting, isWaiting := update.Check.(accounts.GrantCheckWaiting)
		if !isWaiting || waiting.DueAtMs == nil {
			t.Fatalf("%+v", update)
		}
	}
	requireRenewalCount("1")
}

// #1832: a refresh token the provider refused (HTTP 400, 401 or 403 from the
// token exchange, as `Couldn't log in: Request failed with status code N`) is
// not sent again until the stored login changes, and the new login is tried
// once the person has replaced it.
func TestARefusedClaudeRenewalIsNotRetriedUntilTheLoginChanges(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	attempts := filepath.Join(directory, "attempts")
	core.InstallFakeCommand(filepath.Join(directory, "bin"), "claude",
		"echo \"$CLAUDE_CODE_OAUTH_REFRESH_TOKEN\" >> "+attempts+"\n"+
			"echo \"Couldn't log in: Request failed with status code 400\" >&2\nexit 1\n")
	batches, receiver := async.NewWatch(QuotaRefreshBatch{Grants: []accounts.QuotaRefreshRequest{request}})
	spawnGrantRefresherForTest(t, batches, receiver, 100*time.Millisecond, openGateRenewal(directory), nil)
	readAttempts := func() []string {
		text, err := os.ReadFile(attempts)
		if err != nil {
			return nil
		}
		return strings.Fields(string(text))
	}
	waitUntilAttempts := func(count int, what string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for len(readAttempts()) < count {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitUntilAttempts(1, "the refused renewal is tried once")
	// Many rechecks later the same spent token was sent once.
	time.Sleep(800 * time.Millisecond)
	if lines := readAttempts(); !slices.Equal(lines, []string{"refresh-1"}) {
		t.Fatalf("attempts = %v", lines)
	}
	// A login the person made is a different refresh token: it is tried.
	text, err := os.ReadFile(credentials)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(credentials, []byte(strings.ReplaceAll(string(text), "refresh-1", "refresh-9")), 0o666))
	waitUntilAttempts(2, "the changed login is tried")
	if lines := readAttempts(); !slices.Equal(lines, []string{"refresh-1", "refresh-9"}) {
		t.Fatalf("attempts = %v", lines)
	}
}

// A server error is not the provider refusing the token: the renewal task sends
// it again at every interval (#1832), and warns about it once (#1865).
// Hard-won: #1865: one broken login logged the same warning about 240 times in a day and a half.
func TestAClaudeRenewalThatHitAServerErrorIsRetried(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	log := core.NewCapturedLog()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	directory := t.TempDir()
	request, _ := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	attempts := filepath.Join(directory, "attempts")
	core.InstallFakeCommand(filepath.Join(directory, "bin"), "claude",
		"echo \"$CLAUDE_CODE_OAUTH_REFRESH_TOKEN\" >> "+attempts+"\n"+
			"echo \"Couldn't log in: Request failed with status code 503\" >&2\nexit 1\n")
	batches, receiver := async.NewWatch(QuotaRefreshBatch{Grants: []accounts.QuotaRefreshRequest{request}})
	spawnGrantRefresherForTest(t, batches, receiver, 100*time.Millisecond, openGateRenewal(directory), nil)
	deadline := time.Now().Add(20 * time.Second)
	for {
		text, _ := os.ReadFile(attempts)
		if len(strings.Fields(string(text))) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out: a server error is retried")
		}
		time.Sleep(50 * time.Millisecond)
	}
	var warnings []string
	for _, text := range log.AtOrAbove(slog.LevelWarn) {
		if strings.Contains(text, "could not renew the login") {
			warnings = append(warnings, text)
		}
	}
	if len(warnings) != 1 {
		t.Fatalf("a failure that keeps its cause is warned about once: %q", warnings)
	}
}

// Hard-won: #1529: failed automatic renewal was invisible and a changed login had no immediate delivery.
func TestARefusedClaudeLoginReportsFailedRenewalThenDeliversAReplacement(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, 7*oneHourMs)
	core.InstallFakeCommand(filepath.Join(directory, "bin"), "claude", "exit 2\n")
	loginBytes, err := os.ReadFile(credentials)
	requireNoError(t, err)
	rejected, ok := core.ClaudeAccessTokenFingerprint(loginBytes)
	if !ok {
		t.Fatal("the login has an access token")
	}
	initial := QuotaRefreshBatch{
		Grants:         []accounts.QuotaRefreshRequest{request},
		RejectedLogins: map[string]map[string]struct{}{request.ProfileID: {rejected: {}}},
	}
	batches, receiver := async.NewWatch(initial)
	sender, updates := async.NewMpsc[QuotaUpdate](32)
	spawnGrantRefresherForTest(t, batches, receiver, accounts.QuotaRefreshInterval, openGateRenewal(directory), &sender)
	check := requireGrant(t, recvGrantUpdate(t, updates)).Check
	if _, failed := check.(accounts.GrantCheckFailed); !failed {
		t.Fatalf("check = %+v, want failed", check)
	}
	publication := accounts.QuotaReportPublication{CacheIdentity: request.CacheIdentity()}
	if !publication.ObserveGrant("claude1", core.HarnessKindClaude, check, map[string]struct{}{"rejected": {}}) {
		t.Fatal("a failed renewal changes the publication")
	}
	if report := publication.EffectiveReport("claude1"); report == nil || report.Error == nil {
		t.Fatalf("%+v", report)
	}
	// A successful usage probe cannot erase a failed renewal.
	good := storedReport("claude1", 0)
	publication.Report = &good
	if report := publication.EffectiveReport("claude1"); report == nil || report.Error == nil {
		t.Fatalf("%+v", report)
	}
	// An older session's refusal can arrive after the current login failed.
	// Retain both identities so the old report cannot hide this refusal.
	batches.SendModify(func(batch *QuotaRefreshBatch) {
		withRejectedLogins(batch, "claude1", rejected, "older-access-token")
	})
	update := requireGrant(t, recvGrantUpdate(t, updates))
	if _, failed := update.Check.(accounts.GrantCheckFailed); !failed {
		t.Fatalf("%+v", update)
	}
	replacement, err := os.ReadFile(credentials)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(credentials, []byte(strings.ReplaceAll(string(replacement), "access-1", "manual-login")), 0o666))
	batches.SendModify(func(*QuotaRefreshBatch) {})
	check = requireGrant(t, recvGrantUpdate(t, updates)).Check
	if waiting, isWaiting := check.(accounts.GrantCheckWaiting); !isWaiting || waiting.DueAtMs == nil {
		t.Fatalf("check = %+v", check)
	}
	if !publication.ObserveGrant("claude1", core.HarnessKindClaude, check, map[string]struct{}{"rejected": {}}) {
		t.Fatal("a delivered replacement changes the publication")
	}
	if report := publication.EffectiveReport("claude1"); report == nil || report.Error != nil {
		t.Fatalf("%+v", report)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(credentials), "renewals")); err == nil {
		t.Fatal("a replacement is delivered without another refresh")
	}
}

// #1490: the daemon renews a Claude grant when under half of its 8 h access
// token remains, even while the usage API holds the profile's probes, and
// also for a disabled profile that only has live sessions (`grants`), because
// session copies hold no refresh token and cannot do it themselves.
func TestAHeldClaudeProfileStillRenewsItsGrantEarly(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	heldRequest, heldCredentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	grantOnly, grantOnlyCredentials := renewableClaudeProfile(t, directory, "claude2", eightHoursMs, oneHourMs)
	held := storedReport("claude1", uint64(accounts.QuotaRefreshInterval/time.Second)+600)
	held.Harness = core.HarnessKindClaude
	holdUntil := core.EpochSeconds() + 3_600
	held.RateLimitedUntilEpochSeconds = &holdUntil
	profiles, updates := quotaPollerWithLauncher(t, []wiretypes.ProfileQuota{held}, quotaFakeClaude(directory))
	profiles.SendReplace(QuotaRefreshBatch{
		Generation: 1,
		Profiles:   []accounts.QuotaRefreshRequest{heldRequest},
		Grants:     []accounts.QuotaRefreshRequest{grantOnly},
	})
	// The held report is published and the usage API is not asked.
	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if !reflect.DeepEqual(outcome.Report, held) {
		t.Fatalf("the held report is published: %+v, want %+v", outcome.Report, held)
	}
	deadline := time.Now().Add(20 * time.Second)
	for _, credentials := range []string{heldCredentials, grantOnlyCredentials} {
		for strings.Contains(string(mustRead(credentials)), "access-1") {
			if time.Now().After(deadline) {
				t.Fatal("the grant was not renewed")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !strings.Contains(string(mustRead(credentials)), "refresh-2") {
			t.Fatalf("%s", mustRead(credentials))
		}
	}
	// The grant-only profile is never probed or published.
	assertQuotaQuiet(t, updates)
}

// #1490 review: with no enabled profile to drive probe wakeups (only a
// grant-only one), the poller still wakes for each renewal. The stand-in
// grants a login due again within seconds, so the second renewal shows the
// schedule survived the first.
func TestThePollerWakesForEveryRenewalWithOnlyGrantOnlyProfiles(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	// Due again 3 s after each renewal: expiry = lead + 3 s.
	lifetime := accounts.GrantRefreshLead.Milliseconds() + 3_000
	request, credentials := renewableClaudeProfile(t, directory, "claude1", lifetime, oneHourMs)
	profiles, updates := quotaPollerWithLauncher(t, nil, quotaFakeClaude(directory))
	profiles.SendReplace(QuotaRefreshBatch{
		Generation: 1,
		Grants:     []accounts.QuotaRefreshRequest{request},
	})
	deadline := time.Now().Add(30 * time.Second)
	for _, renewal := range []string{"access-2", "access-3"} {
		for !strings.Contains(string(mustRead(credentials)), renewal) {
			if time.Now().After(deadline) {
				t.Fatalf("the poller did not wake for %s", renewal)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	assertQuotaQuiet(t, updates)
}

// #1490 review: once `claude auth login` has started it runs to its end even
// when the caller is dropped (daemon shutdown, a cancelled task): Anthropic
// has spent the refresh token by then, and a kill before the new login is
// written would lose the grant.
func TestAStartedClaudeLoginExchangeSurvivesItsCallerBeingDropped(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	// A slow exchange: announces itself, then takes a second to persist.
	bin := filepath.Join(directory, "bin")
	requireNoError(t, os.MkdirAll(bin, 0o777))
	core.InstallScriptOnlyFake(bin, "claude", `#!/bin/sh
touch "$CLAUDE_CONFIG_DIR/started"
sleep 1
printf '{"claudeAiOauth":{"accessToken":"access-2","refreshToken":"refresh-2","expiresAt":%s,"scopes":["user:inference"]}}' "$(( $(date +%s) * 1000 + 28800000 ))" > "$CLAUDE_CONFIG_DIR/.credentials.json"
`)
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	started := filepath.Join(filepath.Dir(credentials), "started")
	launcher := quotaFakeClaude(directory)
	gate := core.UpgradeGate()
	callerContext, abort := context.WithCancel(context.Background())
	caller := core.Spawn(func() accounts.GrantCheck {
		return accounts.RefreshClaudeGrant(callerContext, &request, core.EpochMillis(), launcher, gate, map[string]struct{}{})
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the exchange never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	abort()
	for strings.Contains(string(mustRead(credentials)), "access-1") {
		if time.Now().After(deadline) {
			t.Fatal("the exchange was cut short with the caller")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The aborted caller ends, with whatever it reports: the exchange is what
	// the test is about.
	_, _ = caller.Join(context.Background())
}

// #1490 review: a renewal that has not begun is skipped while a daemon
// handoff waits (its admission is refused), so the handoff is never held for
// one and a refresh-token exchange is never cut short by it. The next daemon
// decides again from the file.
func TestADueClaudeRenewalIsSkippedWhileAHandoffWaits(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, oneHourMs)
	gate := core.NewGate()
	// Control work is running and a handoff asks to close: the gate drains.
	running, err := gate.Enter("session lifecycle")
	requireNoError(t, err)
	if gate.TryClose() {
		t.Fatal("the gate closes while control work runs")
	}
	batches, receiver := async.NewWatch(QuotaRefreshBatch{
		Generation: 1,
		Grants:     []accounts.QuotaRefreshRequest{request},
	})
	spawnGrantRefresherForTest(t, batches, receiver, 300*time.Millisecond, grantRenewal{launcher: quotaFakeClaude(directory), gate: gate}, nil)
	// Several rechecks pass; none starts the exchange.
	time.Sleep(1500 * time.Millisecond)
	if !strings.Contains(string(mustRead(credentials)), "access-1") {
		t.Fatal("a renewal started while a handoff was waiting")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(credentials), "renewals")); err == nil {
		t.Fatal("the renewal program ran")
	}
	running.Release()
}

// #1490 review: a profile reconfigured under the same ID (another home) is
// renewed at once under its new home, not after the old home's schedule.
func TestAReconfiguredClaudeProfileIsRenewedUnderItsNewHomeAtOnce(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	first := t.TempDir()
	second := t.TempDir()
	// The old home is not due for hours, so its task sleeps a full interval.
	oldHome, oldCredentials := renewableClaudeProfile(t, first, "claude1", eightHoursMs, 7*oneHourMs)
	newHome, newCredentials := renewableClaudeProfile(t, second, "claude1", eightHoursMs, oneHourMs)
	profiles, _ := quotaPollerWithLauncher(t, nil, quotaFakeClaude(first))
	batch := func(request accounts.QuotaRefreshRequest) QuotaRefreshBatch {
		return QuotaRefreshBatch{
			Generation: 1,
			// Grant-only, so the poller never asks the usage API about it.
			Grants: []accounts.QuotaRefreshRequest{request},
		}
	}
	profiles.SendReplace(batch(oldHome))
	time.Sleep(500 * time.Millisecond)
	profiles.SendReplace(batch(newHome))

	deadline := time.Now().Add(20 * time.Second)
	for strings.Contains(string(mustRead(newCredentials)), "access-1") {
		if time.Now().After(deadline) {
			t.Fatal("the new home kept the old home's schedule")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(mustRead(oldCredentials)), "access-1") {
		t.Fatal("the old home was renewed")
	}
}

// #1490 review: a login file replaced behind the poller's back (`mj login`
// with a sooner-expiring login) is read again within one recheck interval;
// no deadline is cached across it.
func TestAReplacedClaudeLoginWithASoonerExpiryIsRenewedWithinARecheckInterval(t *testing.T) {
	skipUnlessLinuxClaudeFixtures(t)
	directory := t.TempDir()
	request, credentials := renewableClaudeProfile(t, directory, "claude1", eightHoursMs, 7*oneHourMs)
	batches, receiver := async.NewWatch(QuotaRefreshBatch{
		Generation: 1,
		Profiles:   []accounts.QuotaRefreshRequest{request},
	})
	spawnGrantRefresherForTest(t, batches, receiver, time.Second, openGateRenewal(directory), nil)
	time.Sleep(500 * time.Millisecond)
	if !strings.Contains(string(mustRead(credentials)), "access-1") {
		t.Fatal("not due yet")
	}

	soon := core.EpochMillis() + oneHourMs
	requireNoError(t, os.WriteFile(credentials, []byte(fmt.Sprintf(
		`{"claudeAiOauth":{"accessToken":"access-1","refreshToken":"refresh-1","expiresAt":%d,"scopes":["user:inference"]}}`,
		soon)), 0o666))
	deadline := time.Now().Add(20 * time.Second)
	for strings.Contains(string(mustRead(credentials)), "access-1") {
		if time.Now().After(deadline) {
			t.Fatal("the replaced login kept its old deadline")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type quotaPanicHandler struct {
	slog.Handler
	prefix, message string
	remaining       int
	events          chan string
}

func (h *quotaPanicHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *quotaPanicHandler) Handle(ctx context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, h.message) {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "profile_id" && strings.HasPrefix(a.Value.String(), h.prefix) && h.remaining > 0 {
				h.remaining--
				h.events <- a.Value.String()
				panic("quota poller test")
			}
			return true
		})
	}
	if h.Handler.Enabled(ctx, r.Level) {
		return h.Handler.Handle(ctx, r)
	}
	return nil
}

func panicOnQuotaLog(t *testing.T, message string, count int) *quotaPanicHandler {
	previous := slog.Default()
	h := &quotaPanicHandler{
		Handler:   slog.NewTextHandler(os.Stderr, nil),
		prefix:    t.Name() + "/",
		message:   message,
		remaining: count,
		events:    make(chan string, count),
	}
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return h
}

func (h *quotaPanicHandler) checkPanic(t *testing.T, want string) {
	t.Helper()
	synctest.Wait()
	var got string
	select {
	case got = <-h.events:
	default:
	}
	if got != want {
		t.Fatalf("quota panic for %q, want %q", got, want)
	}
}

func TestQuotaPollerRetriesLatestBatchAfterPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := panicOnQuotaLog(t, "using the stored quota report", 2)
		held := func(id string) wiretypes.ProfileQuota {
			report := storedReport(h.prefix+id, 60)
			retryAfter := time.Minute
			until, next := accounts.RefusedCheckSchedule(core.EpochSeconds(), &retryAfter)
			report.RateLimitedUntilEpochSeconds = &until
			report.NextCheckAtEpochSeconds = &next
			return report
		}
		first, last := held("first"), held("last")
		sibling := storedReport(h.prefix+"sibling", 60)
		profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{first, last, sibling})
		checkStored := func(want wiretypes.ProfileQuota) {
			t.Helper()
			update, ok, _ := updates.TryRecv()
			if !ok {
				t.Fatalf("missing cached report for %q", want.ProfileID)
			}
			if got := requireReport(t, update).Report; !reflect.DeepEqual(got, want) {
				t.Fatalf("cached report %+v, want %+v", got, want)
			}
		}
		profiles.SendReplace(quotaBatch(1, false, first.ProfileID))
		h.checkPanic(t, first.ProfileID)
		checkStored(first)
		time.Sleep(2 * time.Second)
		profiles.SendReplace(quotaBatch(2, false, first.ProfileID))
		synctest.Wait()
		latest := quotaBatch(3, false, last.ProfileID, sibling.ProfileID)
		latest.ForcedProbes[last.ProfileID] = 1
		profiles.SendReplace(latest)
		time.Sleep(3*time.Second - time.Millisecond)
		h.checkPanic(t, "")
		time.Sleep(time.Millisecond)
		h.checkPanic(t, last.ProfileID)
		checkStored(last)
		time.Sleep(5*time.Second - time.Millisecond)
		synctest.Wait()
		if update, ok, _ := updates.TryRecv(); ok {
			t.Fatalf("early retry: %+v", update)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		checkStored(sibling)
		// The stored hold must suppress even the forced probe after recovery.
		assertQuotaQuiet(t, updates)
	})
}

func TestQuotaPollerKeepsProbingAfterRepeatedResultPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := panicOnQuotaLog(t, "could not read the profile's quota", 3)
		a, b := h.prefix+"unreadable", h.prefix+"healthy"
		profiles, updates := quotaPollerWithStore(t, nil)
		for generation := uint64(1); generation <= 3; generation++ {
			ids := []string{a}
			if generation >= 2 {
				ids = append(ids, b)
			}
			batch := quotaBatch(generation, false, ids...)
			// Distinct failures log each time while keeping A's cache identity.
			failure := fmt.Sprintf("failure %d", generation)
			batch.Profiles[0].CodexSource = core.CodexQuotaSourceUnreadable{Value: failure}
			if generation >= 2 {
				batch.ForcedProbes[a] = generation
			}
			if generation == 3 {
				batch.ForcedProbes[b] = 1
			}
			profiles.SendReplace(batch)

			// Allow the retry delay if A finishes before B.
			time.Sleep(5 * time.Second)
			h.checkPanic(t, a)
			var started, failed, healthy bool
			for {
				update, ok, _ := updates.TryRecv()
				if !ok {
					break
				}
				if start, ok := update.(QuotaUpdateRefreshing); ok && slices.Contains(start.ProfileIDs, a) {
					started = true
				}
				if result, ok := update.(QuotaUpdateReport); ok {
					report := result.Value.Report
					if report.ProfileID == a && report.Error != nil && strings.Contains(*report.Error, failure) {
						failed = true
					}
					if report.ProfileID == b && report.Error == nil {
						healthy = true
					}
				}
			}
			if !started || !failed || (generation >= 2 && !healthy) {
				t.Errorf("generation %d: fresh probe for A = %t, current error for A = %t, successful report for B = %t", generation, started, failed, healthy)
			}
		}
	})
}

func TestClosingQuotaWatchInterruptsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := panicOnQuotaLog(t, "using the stored quota report", 1)
		id := h.prefix + "cached"
		profiles, _ := quotaPollerWithStore(t, []wiretypes.ProfileQuota{storedReport(id, 60)})
		profiles.SendReplace(quotaBatch(1, false, id))
		h.checkPanic(t, id)
		profiles.SendReplace(quotaBatch(2, false, id))
		synctest.Wait()
		profiles.Close()
		synctest.Wait()
		if !profiles.IsClosed() {
			t.Fatal("watch receivers still running during retry after close")
		}
	})
}

func TestRemovedProfileReportsCredentialChangeEvenWhenLoggingPanics(t *testing.T) {
	h := panicOnQuotaLog(t, "a quota check finished for a changed profile", 1)
	directory := t.TempDir()
	slow, started := hangingCodexProfile(t, directory, h.prefix+"removed")
	identity := slow.CacheIdentity()
	healthy := h.prefix + "healthy"
	profiles, updates := quotaPollerWithStore(t, nil)
	first := quotaBatch(1, false)
	first.Profiles = []accounts.QuotaRefreshRequest{slow}
	profiles.SendReplace(first)
	requireRefreshing(t, nextQuotaUpdate(t, updates), slow.ProfileID)
	waitForStarts(t, started, 1)

	// Only the batch that removed slow can produce this report.
	profiles.SendReplace(quotaBatch(2, false, healthy))
	requireRefreshing(t, nextQuotaUpdate(t, updates), healthy)
	if got := nextUpdateReport(t, updates); got != healthy {
		t.Fatalf("report for %q, want %q", got, healthy)
	}
	marker := core.HarnessAuthenticationMarker(slow.Harness, slow.SourceHome)
	requireNoError(t, os.WriteFile(marker, []byte(`{}`), 0o600))
	requireNoError(t, os.WriteFile(filepath.Join(directory, "release"), nil, 0o600))

	outcome := requireReport(t, nextQuotaUpdate(t, updates))
	if outcome.Report.ProfileID != slow.ProfileID || outcome.CacheIdentity != identity || !outcome.CredentialsChanged {
		t.Fatalf("expected a credential change for the original profile, got %+v", outcome)
	}
	requireFinished(t, nextQuotaUpdate(t, updates), 1)
	requireFinished(t, nextQuotaUpdate(t, updates), 2)
	select {
	case got := <-h.events:
		if got != slow.ProfileID {
			t.Fatalf("quota panic for %q, want %q", got, slow.ProfileID)
		}
	default:
		t.Fatal("the changed-profile diagnostic did not panic")
	}

	profiles.SendReplace(quotaBatch(3, true, healthy))
	requireRefreshing(t, nextQuotaUpdate(t, updates), healthy)
	if report := requireReport(t, nextQuotaUpdate(t, updates)).Report; report.ProfileID != healthy || report.Error != nil {
		t.Fatalf("expected a successful refresh for %q, got %+v", healthy, report)
	}
	requireFinished(t, nextQuotaUpdate(t, updates), 3)
}

func TestCodexGrantOnlyRefusal(t *testing.T) {
	var p accounts.QuotaReportPublication
	p.ObserveGrant("codex", core.HarnessKindCodex, accounts.GrantCheckFailed{Cause: "refused"}, map[string]struct{}{"rejected": {}})
	if report := p.EffectiveReport("codex"); report == nil || report.Harness != core.HarnessKindCodex {
		t.Fatalf("grant-only report: %#v", report)
	}
}
