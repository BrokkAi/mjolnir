// Port of mj-daemon/src/pollers/quota.rs.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// currentDirectory is `std::env::current_dir().unwrap_or_else(|_| ".")`.
func currentDirectory() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return cwd
}

func QuotaRefreshProfiles(controllerArg *controller.Controller) []accounts.QuotaRefreshRequest {
	cwd := currentDirectory()
	requests := []accounts.QuotaRefreshRequest{}
	for id, profile := range controllerArg.Config.EnabledProfiles() {
		requests = append(requests, accounts.QuotaRefreshRequestForProfile(id, &profile, cwd))
	}
	return requests
}

// The enabled profiles whose harness kind can need a managed quota harness
// (not OpenCode and the rest), copied cheaply under the controller lock. Building
// requests from them reads credential and provider files, so that happens off
// the lock ([`quota_requests_from`]).
// Rust: #[cfg(unix)]
func EnabledQuotaProfiles(config *core.Config) []struct {
	V0 string
	V1 core.HarnessProfile
} {
	profiles := []struct {
		V0 string
		V1 core.HarnessProfile
	}{}
	for id, profile := range config.EnabledProfiles() {
		if accounts.KindMayNeedManagedQuotaHarness(profile.Kind) {
			profiles = append(profiles, struct {
				V0 string
				V1 core.HarnessProfile
			}{id, profile})
		}
	}
	return profiles
}

// Rust: #[cfg(unix)]
func quotaRequestsFrom(profiles []struct {
	V0 string
	V1 core.HarnessProfile
}) []accounts.QuotaRefreshRequest {
	cwd := currentDirectory()
	requests := []accounts.QuotaRefreshRequest{}
	for _, entry := range profiles {
		request := accounts.QuotaRefreshRequestForProfile(entry.V0, &entry.V1, cwd)
		if request.RunsHostHarness() {
			requests = append(requests, request)
		}
	}
	return requests
}

// Install, in the background, the pinned harnesses the quota checks would
// otherwise install inline on their first run (#1595), so that wait is
// usually over before a check needs it. It holds no handoff admission and
// the next daemon prepares again, so it is safe to stop. Cancellation
// reaches the installers, which stop their process groups and their archive
// extraction (between entries) and release the cache lock and staging only
// once their writers have stopped; this task awaits them. A failure is
// logged and not retried; the next check that needs the harness installs it.
// Rust: #[cfg(unix)]
func SpawnQuotaHarnessPrewarm(profiles []struct {
	V0 string
	V1 core.HarnessProfile
}, cancellation context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		// Building requests reads credential and provider files, which a
		// stalled filesystem can hang. Shutdown must not wait for that, so the
		// read races cancellation. Abandoning it is safe: it only reads, and
		// deletes and publishes nothing.
		read := core.SpawnBlocking(func() []accounts.QuotaRefreshRequest { return quotaRequestsFrom(profiles) })
		select {
		case <-cancellation.Done():
			return struct{}{}
		case <-read.Done():
		}
		requests, err := read.Join(cancellation)
		if err != nil {
			slog.Warn("could not read quota profiles to prepare their harnesses", "error", err)
			return struct{}{}
		}
		// The scope cancels its token when it ends, so it gets a child.
		scope, endScope := context.WithCancel(cancellation)
		failures := accounts.PrepareManaged(core.WithPreparationCancellation(scope, scope), requests)
		endScope()
		if cancellation.Err() != nil {
			return struct{}{}
		}
		for _, failure := range failures {
			slog.Warn("could not prepare the pinned harness ahead of quota checks; the next check retries",
				"harness", failure.Harness.ID(),
				"error", errorChainText(failure.Err))
		}
		return struct{}{}
	})
}

// The disabled Claude profiles whose sessions are live, from the credential
// sync's published targets (the one owner of which sessions hold which
// profile's copy). A session copy holds no refresh token, so the profile's
// grant must stay renewed while any such session runs, enabled or not.
func ClaudeGrantOnlyRequests(config *core.Config, liveProfileIDs map[string]struct{}) []accounts.QuotaRefreshRequest {
	cwd := currentDirectory()
	ids := make([]string, 0, len(config.Profiles))
	for id := range config.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	requests := []accounts.QuotaRefreshRequest{}
	for _, id := range ids {
		profile := config.Profiles[id]
		_, live := liveProfileIDs[id]
		if !profile.Enabled && core.NeedsGrantTask(profile.Kind, profile.Enabled, live) {
			requests = append(requests, accounts.QuotaRefreshRequestForProfile(id, &profile, cwd))
		}
	}
	return requests
}

// Reads a profile's stored report, the rebuildable copy the daemon keeps in
// the store. Called on a blocking thread.
type QuotaCacheLoader = func(*accounts.QuotaRefreshRequest) (client.ProfileQuota, bool)

// When a profile is next due for a probe, in epoch seconds: one interval
// after its last report, or the refused check's own next check
// (`ProfileQuota::next_check_at`) when that is later. A refused probe keeps
// the last good reading and its age, so a short hold must not re-probe once
// the old reading is past its interval. A profile with no report is due at once.
func nextProbeAt(report *client.ProfileQuota) uint64 {
	if report == nil {
		return 0
	}
	due := report.RefreshedAtEpochSeconds + uint64(accounts.QuotaRefreshInterval/time.Second)
	if nextCheck, ok := report.NextCheckAt(); ok {
		due = max(due, nextCheck)
	}
	return due
}

// Whether a provider told this profile to wait, and the wait is not over.
func onHold(report *client.ProfileQuota, now uint64) bool {
	return report != nil && report.RateLimitedUntilEpochSeconds != nil && *report.RateLimitedUntilEpochSeconds > now
}

// clone copies what a poller keeps from a published batch, so a publisher
// that edits its own copy never changes the one the poller reads (Rust's
// `watch::Receiver::borrow().clone()`).
func (b QuotaRefreshBatch) clone() QuotaRefreshBatch {
	b.Profiles = slices.Clone(b.Profiles)
	b.Grants = slices.Clone(b.Grants)
	b.Extra = slices.Clone(b.Extra)
	b.ForcedProbes = maps.Clone(b.ForcedProbes)
	if b.RejectedLogins != nil {
		rejected := make(map[string]map[string]struct{}, len(b.RejectedLogins))
		for profileID, tokens := range b.RejectedLogins {
			rejected[profileID] = maps.Clone(tokens)
		}
		b.RejectedLogins = rejected
	}
	return b
}

// sameQuotaRequest is Rust's derived equality of two requests: an absent
// environment is an empty one.
func sameQuotaRequest(a, b accounts.QuotaRefreshRequest) bool {
	if len(a.Environment) == 0 {
		a.Environment = nil
	}
	if len(b.Environment) == 0 {
		b.Environment = nil
	}
	return reflect.DeepEqual(a, b)
}

// The daemon's quota poller, the only process that asks a provider.
//
// Each profile has its own schedule. A profile whose stored report is younger
// than [`QUOTA_REFRESH_INTERVAL`] is published as it is and probed when that
// report ages out; anything else is probed now. A batch with `refresh` set
// probes every profile.
//
// The poller ends when the batch sender closes or the update receiver
// closes.
func SpawnQuotaRefresher(cache QuotaCacheLoader) (*sessionruntime.WatchSender[QuotaRefreshBatch], *sessionruntime.MpscReceiver[QuotaUpdate]) {
	return spawnQuotaRefresherWith(cache, accounts.ClaudeLauncherManaged{})
}

// [`spawn_quota_refresher`] with the program Claude grant renewals run.
func spawnQuotaRefresherWith(cache QuotaCacheLoader, launcher accounts.ClaudeLauncher) (*sessionruntime.WatchSender[QuotaRefreshBatch], *sessionruntime.MpscReceiver[QuotaUpdate]) {
	profilesTx, profilesRx := sessionruntime.NewWatch(QuotaRefreshBatch{})
	updatesTx, updatesRx := sessionruntime.NewMpsc[QuotaUpdate](32)
	// Grant renewal is its own task: a slow lock, harness preparation or
	// `claude auth login` must not hold up a probe, and a usage hold must
	// not hold up a renewal.
	spawnClaudeGrantRefresher(
		profilesTx.Subscribe(),
		accounts.QuotaRefreshInterval,
		grantRenewal{launcher: launcher, gate: core.UpgradeGate()},
		&updatesTx,
	)
	goLogged("the quota refresher", func() { runQuotaRefresher(cache, profilesRx, updatesTx) })
	return profilesTx, updatesRx
}

// owedStart is a re-check a refresh-all owes a profile, now that its check
// ended: the request, and the cycles that wait for it.
type owedStart struct {
	request accounts.QuotaRefreshRequest
	cycles  map[uint64]struct{}
}

func runQuotaRefresher(cache QuotaCacheLoader, profilesRx *sessionruntime.WatchReceiver[QuotaRefreshBatch], updates sessionruntime.MpscSender[QuotaUpdate]) {
	ctx := context.Background()
	defer profilesRx.Close()
	var quotas accounts.QuotaManager
	var batch QuotaRefreshBatch
	// The cache identity each profile was last adopted under. A changed
	// identity is a changed profile, whose report no longer applies.
	identities := map[string]string{}
	// One-shot extras already probed, by profile and identity. They never
	// join the batch's schedule; a forced cycle re-probes them.
	probedExtra := map[string]string{}
	// The named forced probes this poller has answered, by profile. The
	// batch retains its requests, so comparing sequences instead of
	// clearing a flag survives the channel coalescing rapid publishes.
	consumedForced := map[string]uint64{}
	// Each profile's check is its own task, so a slow one holds up only
	// its own profile (#1595). This loop alone starts checks and applies
	// their results, and runs at most one check per profile.
	checks := newProfileChecks(ctx)
loop:
	for {
		now := core.EpochSeconds()
		var wake *time.Duration
		var earliest uint64
		for _, request := range batch.Profiles {
			if checks.runs(request.ProfileID) {
				continue
			}
			due := nextProbeAt(quotas.Report(request.ProfileID))
			if wake == nil || due < earliest {
				earliest = due
				wake = new(time.Duration)
			}
		}
		var wakeTimer <-chan time.Time
		var timer *time.Timer
		if wake != nil {
			seconds := max(earliest-min(earliest, now), 5)
			timer = time.NewTimer(time.Duration(seconds) * time.Second)
			wakeTimer = timer.C
		}
		select {
		case <-wakeTimer:
		case <-profilesRx.ChangedReady():
			if err := profilesRx.Changed(ctx); err != nil {
				slog.Debug("quota profile target feed closed; stopping quota refresher")
				break loop
			}
			batch = profilesRx.BorrowAndUpdate().clone()
			if !adoptProfiles(ctx, &quotas, identities, &batch, cache, updates) {
				break loop
			}
		case <-checks.tasks.Ready():
			if finished, ok := checks.tasks.TryJoinNext(); ok && !checks.finish(ctx, finished, &quotas, &batch, updates) {
				break loop
			}
		}
		if timer != nil {
			timer.Stop()
		}
		now = core.EpochSeconds()
		// Re-checks a refresh-all owes, now that their check has ended:
		// started for the cycle that asked, or settled when the profile
		// is on hold or gone.
		owedIDs := []string{}
		for profileID := range checks.owed {
			if !checks.runs(profileID) {
				owedIDs = append(owedIDs, profileID)
			}
		}
		sort.Strings(owedIDs)
		var owedStarts []owedStart
		var owedExtra []string
		for _, profileID := range owedIDs {
			cycles := checks.owed[profileID]
			delete(checks.owed, profileID)
			// A profile on hold or gone settles what it owed.
			if onHold(quotas.Report(profileID), now) {
				continue
			}
			index := slices.IndexFunc(batch.Profiles, func(request accounts.QuotaRefreshRequest) bool {
				return request.ProfileID == profileID
			})
			if index >= 0 {
				owedStarts = append(owedStarts, owedStart{request: batch.Profiles[index], cycles: cycles})
			} else {
				// A one-shot extra goes through the extras below.
				owedExtra = append(owedExtra, profileID)
			}
		}
		startingOwed := func(profileID string) bool {
			return slices.ContainsFunc(owedStarts, func(start owedStart) bool { return start.request.ProfileID == profileID })
		}
		forcedPending := func(request *accounts.QuotaRefreshRequest) bool {
			sequence, forced := batch.ForcedProbes[request.ProfileID]
			if !forced {
				return false
			}
			consumed, answered := consumedForced[request.ProfileID]
			return !answered || consumed < sequence
		}
		var due []accounts.QuotaRefreshRequest
		for _, request := range batch.Profiles {
			report := quotas.Report(request.ProfileID)
			// A hold outranks even an explicit refresh: probing an
			// endpoint that just said 429 only extends the limit.
			if !checks.runs(request.ProfileID) &&
				!startingOwed(request.ProfileID) &&
				!onHold(report, now) &&
				(batch.Refresh || forcedPending(&request) || nextProbeAt(report) <= now) {
				due = append(due, request)
			}
		}
		var freshExtra []accounts.QuotaRefreshRequest
		for _, request := range batch.Extra {
			if checks.runs(request.ProfileID) {
				continue
			}
			previous, probed := probedExtra[request.ProfileID]
			if !(batch.Refresh || forcedPending(&request) || slices.Contains(owedExtra, request.ProfileID) ||
				!probed || previous != request.CacheIdentity()) {
				continue
			}
			if onHold(quotas.Report(request.ProfileID), now) {
				continue
			}
			freshExtra = append(freshExtra, request)
		}
		// A batch that only changed the profile set and finds nothing due
		// is not a cycle. A requested refresh always is, so the person's
		// notice can end.
		if len(due) == 0 && !batch.Refresh && len(freshExtra) == 0 && len(owedStarts) == 0 {
			if !checks.reportFinished(ctx, updates) {
				break loop
			}
			continue
		}
		generation := batch.Generation
		forced := batch.Refresh
		batch.Refresh = false
		// A running check may predate the request that asks for a new
		// one, so that request waits for the check after it: a named
		// request stays unanswered, and a refresh-all owes the profile a
		// re-check, outside any cycle for a one-shot extra.
		for profileID, sequence := range batch.ForcedProbes {
			if !checks.runs(profileID) {
				consumedForced[profileID] = sequence
			}
		}
		if forced {
			for _, request := range batch.Extra {
				if checks.runs(request.ProfileID) {
					if _, owed := checks.owed[request.ProfileID]; !owed {
						checks.owed[request.ProfileID] = map[uint64]struct{}{}
					}
				}
			}
		}
		var owedNow []string
		if forced {
			for _, request := range batch.Profiles {
				if checks.runs(request.ProfileID) {
					owedNow = append(owedNow, request.ProfileID)
				}
			}
		}
		cycle := len(due) > 0 || forced
		if cycle || len(owedStarts) > 0 {
			profileIDs := []string{}
			for _, start := range owedStarts {
				profileIDs = append(profileIDs, start.request.ProfileID)
			}
			for _, request := range due {
				profileIDs = append(profileIDs, request.ProfileID)
			}
			if err := updates.Send(ctx, QuotaUpdateRefreshing{ProfileIDs: profileIDs}); err != nil {
				slog.Debug("quota update consumer closed before refresh started")
				break loop
			}
		}
		for _, start := range owedStarts {
			checks.start(&quotas, start.request, start.cycles)
		}
		if cycle {
			number := checks.openCycle(generation, owedNow)
			for _, request := range due {
				checks.start(&quotas, request, map[uint64]struct{}{number: {}})
			}
		}
		for _, request := range freshExtra {
			// A changed identity is a different account: its cached
			// client and report belong to the old one.
			identity := request.CacheIdentity()
			previous, hadPrevious := probedExtra[request.ProfileID]
			probedExtra[request.ProfileID] = identity
			// A profile listed both ways is checked once, by its cycle.
			if checks.runs(request.ProfileID) {
				continue
			}
			if hadPrevious && previous != identity {
				quotas.Forget(ctx, request.ProfileID)
			}
			// One-shot probes report individually; they are not a cycle.
			checks.start(&quotas, request, map[uint64]struct{}{})
		}
		// Only after this round started what it owed: a check that just
		// finished may have released a request its cycle waits for.
		if !checks.reportFinished(ctx, updates) {
			break loop
		}
	}
	// Stop the idle clients first: a hung check must not keep them alive.
	quotas.Shutdown(ctx)
	checks.drain(ctx)
}

// The least a profile's renewal task waits after a check. A grant whose
// login is already due again after a renewal would otherwise renew in a
// loop. This is a back-off, not a limit: the due time otherwise decides.
const claudeGrantMinimumWait time.Duration = 5 * time.Second

// What a grant renewal runs, and the handoff gate it takes admission from.
type grantRenewal struct {
	launcher accounts.ClaudeLauncher
	gate     *core.Gate
}

// Keep every Claude profile's grant renewed (#1490): the daemon is the only
// refresher, because session copies hold no refresh token. This task is the
// one owner of that decision. It follows the same batches as the quota
// poller (`profiles` and `grants`) and runs one task per profile request, so
// a slow renewal never delays another profile's. `recheck` is how long a task
// sleeps at most, so a login file replaced behind its back is seen within one
// interval. Task failures are logged.
func spawnClaudeGrantRefresher(batches *sessionruntime.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *sessionruntime.MpscSender[QuotaUpdate]) {
	goLogged("the Claude grant refresher", func() {
		ctx := context.Background()
		defer batches.Close()
		tasks := sessionruntime.NewJoinSet[struct{}]()
		running := map[uint64]accounts.QuotaRefreshRequest{}
	loop:
		for {
			batch := batches.BorrowAndUpdate()
			for _, request := range slices.Concat(batch.Profiles, batch.Grants) {
				if slices.ContainsFunc(slices.Collect(maps.Values(running)), func(other accounts.QuotaRefreshRequest) bool {
					return sameQuotaRequest(other, request)
				}) {
					continue
				}
				renewing := batches.Clone()
				handle := tasks.Spawn(ctx, func(ctx context.Context) struct{} {
					defer renewing.Close()
					renewClaudeGrantWhenDue(ctx, request, renewing, recheck, renewal, updates)
					return struct{}{}
				})
				running[handle.ID()] = request
			}
			select {
			case <-batches.ChangedReady():
				if err := batches.Changed(ctx); err != nil {
					break loop
				}
			case <-tasks.Ready():
				if joined, ok := tasks.TryJoinNext(); ok {
					if joined.Err != nil {
						// A panicked task stays listed, so it is not restarted
						// in a loop; its request changing replaces it.
						slog.Error("a Claude grant renewal task failed; it is not restarted until its profile changes", "error", joined.Err)
					} else {
						// The task saw its request leave or change.
						delete(running, joined.ID)
					}
				}
			}
		}
		// The feed closed: let renewals in flight finish rather than cut a
		// refresh-token exchange short.
		for {
			joined, ok := tasks.JoinNext(ctx)
			if !ok {
				return
			}
			if joined.Err != nil {
				slog.Error("a Claude grant renewal task failed", "error", joined.Err)
			}
		}
	})
}

// One profile's renewal loop. Each wake reads the login file again through
// [`mj_controller::quota::refresh_claude_grant`], remembering its previous due
// time to detect a login changed by another process. It ends when the profile
// leaves the batch or is configured differently.
func renewClaudeGrantWhenDue(ctx context.Context, request accounts.QuotaRefreshRequest, batches *sessionruntime.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *sessionruntime.MpscSender[QuotaUpdate]) {
	var previousDueAtMs *int64
	for {
		batch := batches.BorrowAndUpdate()
		var current *accounts.QuotaRefreshRequest
		for _, candidate := range slices.Concat(batch.Profiles, batch.Grants) {
			if candidate.ProfileID == request.ProfileID {
				current = &candidate
				break
			}
		}
		rejectedLogins := maps.Clone(batch.RejectedLogins[request.ProfileID])
		if current == nil || !sameQuotaRequest(*current, request) {
			return
		}
		nowMs := core.EpochMillis()
		check := accounts.RefreshClaudeGrant(ctx, &request, nowMs, renewal.launcher, renewal.gate, rejectedLogins)
		var dueAtMs *int64
		renewed := false
		switch check := check.(type) {
		case accounts.ClaudeGrantCheckWaiting:
			dueAtMs = check.DueAtMs
		case accounts.ClaudeGrantCheckRenewed:
			dueAtMs = check.DueAtMs
			renewed = true
		default:
		}
		loginChanged := dueAtMs != nil && previousDueAtMs != nil && *dueAtMs != *previousDueAtMs
		if dueAtMs != nil {
			previousDueAtMs = dueAtMs
		}
		_, notApplicable := check.(accounts.ClaudeGrantCheckNotApplicable)
		_, deferred := check.(accounts.ClaudeGrantCheckDeferred)
		if updates != nil && !notApplicable && !deferred && (len(rejectedLogins) > 0 || loginChanged || renewed) {
			update := QuotaUpdateClaudeGrant{
				Request:        request,
				Check:          check,
				LoginChanged:   loginChanged,
				RejectedLogins: maps.Clone(rejectedLogins),
			}
			if updates.Send(ctx, update) != nil {
				return
			}
		}
		// Applicability follows from the request, so only a changed batch can
		// alter it. No login or refresh token yet, no readable expiry, a
		// deferral or a failed renewal: look again after one interval.
		var state core.RenewalState
		switch check := check.(type) {
		case accounts.ClaudeGrantCheckNotApplicable:
			state = core.RenewalStateNotApplicable{}
		case accounts.ClaudeGrantCheckWaiting:
			state = renewalStateOf(check.DueAtMs)
		case accounts.ClaudeGrantCheckRenewed:
			state = renewalStateOf(check.DueAtMs)
		default:
			state = core.RenewalStateUnscheduled{}
		}
		// The check may have waited for a lock and run an exchange: the wait is
		// measured from now, not from when the check began.
		var wait *time.Duration
		if duration, scheduled := core.RenewalWake(state, core.EpochMillis(), recheck, claudeGrantMinimumWait); scheduled {
			wait = &duration
		}
		var sleep <-chan time.Time
		var timer *time.Timer
		if wait != nil {
			timer = time.NewTimer(*wait)
			sleep = timer.C
		}
		select {
		case <-sleep:
		case <-batches.ChangedReady():
			if err := batches.Changed(ctx); err != nil {
				if timer != nil {
					timer.Stop()
				}
				return
			}
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// grantWait is how long a renewal task sleeps after a check that knows when
// the login is due, or one interval when it does not (no login or refresh
// token yet, no readable expiry, or a failed renewal).
// renewalStateOf is the state a grant check that knows its due time (or not)
// leaves.
func renewalStateOf(dueAtMs *int64) core.RenewalState {
	if dueAtMs == nil {
		return core.RenewalStateUnscheduled{}
	}
	return core.RenewalStateDue{AtMs: *dueAtMs}
}

// Bring the manager in line with a new batch: drop profiles that left or
// changed, and adopt the stored report of each new one when it is still
// current. Reports whether the consumer is still listening.
func adoptProfiles(ctx context.Context, quotas *accounts.QuotaManager, identities map[string]string, batch *QuotaRefreshBatch, cache QuotaCacheLoader, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	keep := map[string]struct{}{}
	for _, request := range slices.Concat(batch.Profiles, batch.Extra) {
		keep[request.ProfileID] = struct{}{}
	}
	for profileID := range identities {
		if _, kept := keep[profileID]; !kept {
			delete(identities, profileID)
		}
	}
	quotas.RetainProfiles(ctx, keep)
	for _, request := range batch.Profiles {
		identity := request.CacheIdentity()
		if known, adopted := identities[request.ProfileID]; adopted && known == identity {
			continue
		}
		identities[request.ProfileID] = identity
		quotas.Forget(ctx, request.ProfileID)
		forRequest := request
		type stored struct {
			report client.ProfileQuota
			found  bool
		}
		read, err := core.SpawnBlockingIn(ctx, func() stored {
			report, found := cache(&forRequest)
			return stored{report: report, found: found}
		}).Join(ctx)
		if err != nil {
			slog.Warn("stored quota read task failed", "error", err)
			read = stored{}
		}
		if !read.found || read.report.Error != nil || nextProbeAt(&read.report) <= core.EpochSeconds() {
			continue
		}
		slog.Debug("using the stored quota report; the next probe waits for it to age",
			"profile_id", request.ProfileID,
			"refreshed_at", read.report.RefreshedAtEpochSeconds)
		quotas.Seed(read.report)
		outcome := accounts.QuotaRefreshOutcome{CacheIdentity: identity, Report: read.report, CredentialsChanged: false}
		if updates.Send(ctx, QuotaUpdateReport{Value: outcome}) != nil {
			return false
		}
	}
	return true
}

// The quota checks the poller has started, and the cycles waiting on them.
//
// Which cycles wait for which profile lives only on the checks: a cycle is
// finished once no running or owed check names it.
//
// Rust derives: Default
type profileChecks struct {
	// ctx is the parent of every check's task.
	ctx   context.Context
	tasks *sessionruntime.JoinSet[accounts.ProbeResult]
	// Each running check, by profile: the map holds one per profile.
	running map[string]runningCheck
	// Profiles a refresh-all asked for while their check ran, which may
	// predate the request: the cycles that wait for the check after it,
	// none for a one-shot extra.
	owed map[string]map[uint64]struct{}
	// Cycles not reported finished yet, oldest first: each by its own
	// number (several can share a batch generation) and its generation.
	open []struct {
		V0 uint64
		V1 uint64
	}
	nextCycle uint64
}

func newProfileChecks(ctx context.Context) *profileChecks {
	return &profileChecks{
		ctx:     ctx,
		tasks:   sessionruntime.NewJoinSet[accounts.ProbeResult](),
		running: map[string]runningCheck{},
		owed:    map[string]map[uint64]struct{}{},
	}
}

type runningCheck struct {
	task    uint64
	request accounts.QuotaRefreshRequest
	// The cycles this check answers, by number.
	cycles map[uint64]struct{}
}

func (p *profileChecks) runs(profileID string) bool {
	_, running := p.running[profileID]
	return running
}

// Start a check for a profile with none running, answering `cycles`.
func (p *profileChecks) start(quotas *accounts.QuotaManager, request accounts.QuotaRefreshRequest, cycles map[uint64]struct{}) {
	if p.runs(request.ProfileID) {
		// Callers start only profiles with no check running.
		slog.Error("refusing a second concurrent quota check", "profile_id", request.ProfileID)
		return
	}
	task := p.tasks.Spawn(p.ctx, quotas.StartProbe(request)).ID()
	p.running[request.ProfileID] = runningCheck{task: task, request: request, cycles: cycles}
}

// Open a cycle for `generation` that waits on `owed`: running checks it
// repeats once they end. Returns its number, which its own checks name.
func (p *profileChecks) openCycle(generation uint64, owed []string) uint64 {
	cycle := p.nextCycle
	p.nextCycle++
	for _, profileID := range owed {
		if p.owed[profileID] == nil {
			p.owed[profileID] = map[uint64]struct{}{}
		}
		p.owed[profileID][cycle] = struct{}{}
	}
	p.open = append(p.open, struct {
		V0 uint64
		V1 uint64
	}{cycle, generation})
	return cycle
}

// Apply one finished check. Every check ends in a report, recorded only
// for a profile whose identity is still the one checked, so the
// consumer's probing set follows reports alone. Reports whether the
// consumer is still listening.
func (p *profileChecks) finish(ctx context.Context, joined sessionruntime.JoinResult[accounts.ProbeResult], quotas *accounts.QuotaManager, batch *QuotaRefreshBatch, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	var result *accounts.ProbeResult
	failure := ""
	if joined.Err != nil {
		slog.Warn("quota refresh task failed", "error", joined.Err)
		failure = fmt.Sprintf("the quota check failed: %s", joined.Err)
	} else {
		result = &joined.Value
	}
	// A handful of profiles: a scan is the simplest lookup.
	profileID := ""
	found := false
	for id, check := range p.running {
		if check.task == joined.ID {
			profileID, found = id, true
			break
		}
	}
	if !found {
		// Every started task is in `running` until it is joined here.
		slog.Error("a quota check finished that the poller never started")
		if result != nil {
			result.Discard(ctx)
		}
		return true
	}
	request := p.running[profileID].request
	delete(p.running, profileID)
	// A profile that changed or left while its check ran gets nothing
	// recorded from it; its current identity is checked once this ends.
	current := slices.ContainsFunc(slices.Concat(batch.Profiles, batch.Extra), func(candidate accounts.QuotaRefreshRequest) bool {
		return candidate.ProfileID == profileID && candidate.CacheIdentity() == request.CacheIdentity()
	})
	var outcome accounts.QuotaRefreshOutcome
	switch {
	case result != nil && current:
		outcome = quotas.FinishProbe(*result)
	case result != nil:
		slog.Debug("a quota check finished for a changed profile", "profile_id", profileID)
		outcome = result.Discard(ctx)
	case current:
		outcome = quotas.FailProbe(&request, failure)
	default:
		outcome = accounts.FailedCheck(&request, failure)
	}
	if updates.Send(ctx, QuotaUpdateReport{Value: outcome}) != nil {
		slog.Debug("quota update consumer closed while reporting a profile")
		return false
	}
	return true
}

// Report the open cycles that no running or owed check names any more,
// in the order they opened, as the serial poller did: a cycle that opened
// after a refresh's cannot end its notice first. Reports whether the
// consumer is still listening.
func (p *profileChecks) reportFinished(ctx context.Context, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	for len(p.open) > 0 {
		cycle, generation := p.open[0].V0, p.open[0].V1
		waits := false
		for _, check := range p.running {
			if _, names := check.cycles[cycle]; names {
				waits = true
			}
		}
		for _, cycles := range p.owed {
			if _, names := cycles[cycle]; names {
				waits = true
			}
		}
		if waits {
			break
		}
		p.open = p.open[1:]
		if updates.Send(ctx, QuotaUpdateFinished{Generation: generation}) != nil {
			slog.Debug("quota update consumer closed before refresh completed", "generation", generation)
			return false
		}
	}
	return true
}

// Let every running check end, so a login it is rotating is written
// before its client stops.
func (p *profileChecks) drain(ctx context.Context) {
	for {
		joined, ok := p.tasks.JoinNext(ctx)
		if !ok {
			return
		}
		if joined.Err != nil {
			slog.Warn("quota refresh task failed", "error", joined.Err)
			continue
		}
		joined.Value.Discard(ctx)
	}
}

// What the daemon wants to tell the user about a background image download.
//
// The refresher logs every detail; these are the few moments worth a notice
// in the dashboard, because the person's first session waits on them.
//
//sumtype:decl
type ImageRefreshReport interface{ isImageRefreshReport() }

// A download has just begun.
type ImageRefreshReportStarted struct {
	Host  string
	Image string
}

// A download finished and left the host with the image.
type ImageRefreshReportPulled struct {
	Host  string
	Image string
}

// A download failed. Reported once per distinct error, not once an hour.
type ImageRefreshReportFailed struct {
	Host  string
	Image string
	Error string
}

func (ImageRefreshReportStarted) isImageRefreshReport() {}
func (ImageRefreshReportPulled) isImageRefreshReport()  {}
func (ImageRefreshReportFailed) isImageRefreshReport()  {}

// Download every configured container image the host lacks, and keep the
// ones that track a moving tag current, away from any session launch.
//
// The first pass runs shortly after the daemon starts, which is what spares
// the person's first session a multi-gigabyte download. Config is read on
// every tick rather than once, so a config reload changes what gets
// downloaded without a daemon restart. Hosts refresh concurrently; each host
// runs its own commands in order.
//
// `report` is how the daemon speaks: it is called from the blocking download
// threads as well as from this task, so it must be cheap and must not block.
func SpawnImageRefresher(config func() core.Config, report func(ImageRefreshReport), appleContainerSettled context.Context, cancellation context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		// A refresh slower than the interval collapses the ticks it missed
		// instead of stacking a second pull behind the first: the ticker
		// holds one tick, and the schedule stays on its original beat.
		first := time.NewTimer(imageRefreshDelay)
		defer first.Stop()
		tick := first.C
		var interval *time.Ticker
		// The last error reported for each host and image. An unreachable
		// host must not produce the same notice every hour.
		lastFailures := map[string]string{}
		for {
			// Quitting wins over a tick that came due during a long
			// refresh, so shutdown never starts one more pull.
			if cancellation.Err() != nil {
				return struct{}{}
			}
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-tick:
			}
			if cancellation.Err() != nil {
				return struct{}{}
			}
			if interval == nil {
				interval = time.NewTicker(ImageRefreshInterval)
				defer interval.Stop()
				tick = interval.C
			}
			// Hosts finish before the pass returns, as Rust joins them: a pull the
			// cancellation stops is awaited, never left running past shutdown.
			refreshImages(context.Background(), config(), report, lastFailures, appleContainerSettled, cancellation)
		}
	})
}

// The key that identifies one host's copy of one image, for failure
// suppression.
func refreshKey(host string, image string) string {
	return host + "|" + image
}

// Report a failed download once, and stay quiet while it keeps failing the
// same way.
//
// A host that is simply offline fails identically every hour, and a notice
// an hour would be noise. A different error is new information, and so is a
// failure after a success, which is why success clears the record.
func recordRefreshResult(lastFailures map[string]string, host string, image string, errorArg *string, report func(ImageRefreshReport)) {
	key := refreshKey(host, image)
	if errorArg == nil {
		delete(lastFailures, key)
		return
	}
	if last, found := lastFailures[key]; found && last == *errorArg {
		return
	}
	lastFailures[key] = *errorArg
	report(ImageRefreshReportFailed{Host: host, Image: image, Error: *errorArg})
}

// Whether a local image host's engine can be run at all.
//
// Only local hosts are checked: a remote host's engine lives on the other
// side of ssh, and a failure there is real news about that host.
func localEngineInstalled(host *core.ImageHost, path *string) bool {
	switch host.Kind {
	case core.ImageHostLocalPodman, core.ImageHostLocalDocker, core.ImageHostAppleContainer:
		search := ""
		if path != nil {
			search = *path
		}
		return targets.ProgramOnPath(host.Engine(), search, path != nil)
	default:
		return true
	}
}

// Whether a host's engine is up, so a background refresh may use it.
//
// A refresh is a chore, not a launch: it only observes Apple's service and
// never starts one the user stopped. The next launch preflight starts it
// when a session needs it.
func hostIsRunning(host *core.ImageHost, executor core.CommandExecutor) (bool, error) {
	if host.Kind != core.ImageHostAppleContainer {
		return true, nil
	}
	status, err := targets.AppleContainerRuntimeStatus(nil, executor)
	if err != nil {
		return false, err
	}
	switch status.Kind {
	case targets.AppleContainerStatusRunning:
		return true, nil
	case targets.AppleContainerStatusStopped:
		return false, nil
	default:
		return false, fmt.Errorf("Apple container status failed with status %d: %s", status.Status, status.Detail)
	}
}

// One host's turn in a refresh tick. Answers `None` when there is nothing to
// record: the host is stopped, or the daemon is leaving.
func refreshOneHost(refresh core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (string, string, *string, bool) {
	host := refresh.Host.Label()
	// A stopped container engine has nothing to refresh.
	running, err := hostIsRunning(&refresh.Host, executor)
	if err == nil && running {
		_, err = RefreshPreparedHostImage(&refresh, executor, report)
	}
	var failure *string
	switch {
	case err == nil && running:
	case err == nil:
		slog.Debug("the container engine is not running; skipping the image refresh", "host", host, "image", refresh.Image)
		return "", "", nil, false
	case executor.CancellationRequested():
		// The daemon is leaving. That is not a fault of the host,
		// and it is not news for the user either.
		slog.Debug("container image refresh cancelled", "host", host, "image", refresh.Image, "error", errorChainText(err))
		return "", "", nil, false
	default:
		slog.Warn("could not refresh a container image", "host", host, "image", refresh.Image, "error", errorChainText(err))
		text := errorChainText(err)
		failure = &text
	}
	return host, refresh.Image, failure, true
}

// Finish the host's pull batch before reconciling the Nitro tag store.
func refreshHostImages(host *core.ImageHost, plan targets.ImageRefreshPlan, executor core.CommandExecutor, report func(ImageRefreshReport)) []struct {
	V0 string
	V1 string
	V2 *string
} {
	results := []struct {
		V0 string
		V1 string
		V2 *string
	}{}
	for _, refresh := range plan.Pulls {
		if executor.CancellationRequested() {
			break
		}
		if name, image, failure, ok := refreshOneHost(refresh, executor, report); ok {
			results = append(results, struct {
				V0 string
				V1 string
				V2 *string
			}{name, image, failure})
		}
	}
	if host.Kind == core.ImageHostSshNitro && !executor.CancellationRequested() {
		args := []string{host.Engine(), "maintain"}
		// Configuration owns the keep set, even when a pull fails. Removing
		// obsolete tags can free the space a failed pull needs to succeed.
		keep := make([]string, 0, len(plan.KeepImages))
		for image := range plan.KeepImages {
			keep = append(keep, image)
		}
		sort.Strings(keep)
		for _, image := range keep {
			args = append(args, "--keep-image", image)
		}
		if plan.MbxCacheBudget != nil {
			args = append(args, "--mbx-cache-budget="+*plan.MbxCacheBudget)
		}
		command := host.Command(args, "reconcile Nitro sandbox images")
		if err := runRefreshCommand(&command, executor); err != nil && !executor.CancellationRequested() {
			slog.Warn("could not reconcile Nitro sandbox images", "host", host.Label(), "error", errorChainText(err))
		}
	}
	return results
}

// imageHostGroup is the targets that share one image host.
type imageHostGroup struct {
	host    core.ImageHost
	targets []string
}

func refreshImages(ctx context.Context, config core.Config, report func(ImageRefreshReport), lastFailures map[string]string, appleContainerSettled context.Context, cancellation context.Context) {
	// Pulls are restartable preparation. Shutdown cancels their subprocesses;
	// the next daemon discovers any image still missing or out of date.
	cancelled := new(atomic.Bool)
	type hostResults = []struct {
		V0 string
		V1 string
		V2 *string
	}
	type hostOutcome struct {
		results hostResults
		ran     bool
	}
	hosts := sessionruntime.NewJoinSet[hostOutcome]()
	var groups []*imageHostGroup
	targetIDs := make([]string, 0, len(config.Targets))
	for id := range config.Targets {
		targetIDs = append(targetIDs, id)
	}
	sort.Strings(targetIDs)
	for _, id := range targetIDs {
		host, _, ok := core.TargetTemplateImageHost(config.Targets[id])
		if !ok {
			continue
		}
		index := slices.IndexFunc(groups, func(group *imageHostGroup) bool { return reflect.DeepEqual(group.host, host) })
		if index >= 0 {
			groups[index].targets = append(groups[index].targets, id)
		} else {
			groups = append(groups, &imageHostGroup{host: host, targets: []string{id}})
		}
	}
	configRef := &config
	for _, group := range groups {
		host, hostTargets := group.host, group.targets
		// The default configuration may name engines that are not installed.
		path, pathOK := os.LookupEnv("PATH")
		var searched *string
		if pathOK {
			searched = &path
		}
		if !localEngineInstalled(&host, searched) {
			slog.Debug("container engine is not installed; skipping the image refresh", "host", host.Label())
			continue
		}
		executor := core.NewCancellableProcessExecutor(cancelled)
		hosts.Spawn(ctx, func(ctx context.Context) hostOutcome {
			results, ran := refreshHostAfterStartup(ctx, host.Kind == core.ImageHostAppleContainer, appleContainerSettled, cancellation, func() hostResults {
				plan, err := planHostRefresh(configRef, &host, hostTargets, executor)
				switch {
				case err == nil:
					return refreshHostImages(&host, plan, executor, report)
				case !executor.CancellationRequested():
					slog.Warn("could not prepare the host image refresh", "host", host.Label(), "error", errorChainText(err))
					failed := hostResults{}
					for _, target := range hostTargets {
						_, container, _ := core.TargetTemplateImageHost(configRef.Targets[target])
						text := errorChainText(err)
						failed = append(failed, struct {
							V0 string
							V1 string
							V2 *string
						}{host.Label(), container.Image, &text})
					}
					return failed
				default:
					return hostResults{}
				}
			})
			return hostOutcome{results: results, ran: ran}
		})
	}
	cancelling := false
	for {
		// Cancellation is looked at first, as the biased select does.
		if !cancelling && cancellation.Err() != nil {
			cancelling = true
			cancelled.Store(true)
			continue
		}
		if hosts.IsEmpty() {
			return
		}
		var cancelSignal <-chan struct{}
		if !cancelling {
			cancelSignal = cancellation.Done()
		}
		select {
		case <-cancelSignal:
			cancelling = true
			cancelled.Store(true)
		case <-hosts.Ready():
			joined, ok := hosts.TryJoinNext()
			if !ok {
				continue
			}
			if joined.Err != nil {
				slog.Warn("container image refresh task failed", "error", joined.Err)
				continue
			}
			for _, result := range joined.Value.results {
				recordRefreshResult(lastFailures, result.V0, result.V1, result.V2, report)
			}
		}
	}
}

func planHostRefresh(config *core.Config, host *core.ImageHost, targetIDs []string, executor core.CommandExecutor) (targets.ImageRefreshPlan, error) {
	var nativePlatform *string
	if host.Kind == core.ImageHostSshNitro {
		for _, id := range targetIDs {
			_, container, ok := core.TargetTemplateImageHost(config.Targets[id])
			if ok && container.Platform == nil {
				platform, err := targets.SessionImagePlatform(config.Targets[id], executor)
				if err != nil {
					return targets.ImageRefreshPlan{}, err
				}
				nativePlatform = &platform
				break
			}
		}
		if err := workerstaging.EnsureMicrovmEngine(host.SSH, executor); err != nil {
			return targets.ImageRefreshPlan{}, err
		}
	}
	return targets.ImageRefreshPlanFor(config, targetIDs, nativePlatform), nil
}

// The local Apple container refresh waits for daemon startup's start of the
// service to finish. Every other host starts at once.
func refreshHostAfterStartup[T any](ctx context.Context, waitsForApple bool, appleContainerSettled context.Context, cancellation context.Context, run func() T) (T, bool) {
	var none T
	if waitsForApple {
		if cancellation.Err() != nil {
			return none, false
		}
		select {
		case <-cancellation.Done():
			return none, false
		case <-appleContainerSettled.Done():
		}
	}
	// A pull is long: it belongs on its own goroutine that the task awaits.
	result, err := core.SpawnBlockingIn(ctx, run).Join(ctx)
	if err != nil {
		slog.Warn("container image refresh task failed", "error", err)
		return none, false
	}
	return result, true
}

// What one host's refresh of one image did.
//
//sumtype:decl
type ImageRefreshOutcome interface{ isImageRefreshOutcome() }

// The host already had the image and this target only wants it present,
// so nothing was downloaded.
type ImageRefreshOutcomePresent struct{}

// A pull ran and the host's copy did not change.
type ImageRefreshOutcomeUnchanged struct{}

// A pull ran and left the host with a different image.
type ImageRefreshOutcomePulled struct {
	ID string
}

func (ImageRefreshOutcomePresent) isImageRefreshOutcome()   {}
func (ImageRefreshOutcomeUnchanged) isImageRefreshOutcome() {}
func (ImageRefreshOutcomePulled) isImageRefreshOutcome()    {}

// Pull one image on one host, then drop whatever that unlinked.
//
// The image id before and after says whether the pull actually changed
// anything, which is the only part worth an `info` line. An image that is
// only downloaded when absent skips the pull, and the prune with it, as soon
// as the host reports a copy.
//
// `report` is told when a download actually starts and when one leaves the
// host with a new image, so the user hears about the wait they are in rather
// than about every hourly check. The same gate covers background refreshes,
// explicit preloads, and session launches, including other mj processes.
//
// A Nitro host's engine is the worker binary. Explicit preloads install it
// here, while the poller installs it once for the whole host.
func RefreshHostImage(refresh *core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (ImageRefreshOutcome, error) {
	if refresh.Host.Kind == core.ImageHostSshNitro {
		if err := workerstaging.EnsureMicrovmEngine(refresh.Host.SSH, executor); err != nil {
			return nil, err
		}
	}
	return RefreshPreparedHostImage(refresh, executor, report)
}

func RefreshPreparedHostImage(refresh *core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (ImageRefreshOutcome, error) {
	lock := targets.ImagePullMutex(&refresh.Host, refresh.Image)
	guard, err := targets.HoldImagePull(lock, executor.CancellationRequested, func() {})
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	host := refresh.Host.Label()
	cached, hasCached := imageID(&refresh.ImageID, executor)
	if refresh.When == core.RefreshWhenWhenAbsent && hasCached {
		slog.Debug("the host already has this container image", "host", host, "image", refresh.Image)
		return ImageRefreshOutcomePresent{}, nil
	}
	// Only a host with no copy is about to download for real. An hourly
	// refresh of a moving tag usually finds nothing newer, and announcing it
	// every hour would be noise.
	if !hasCached {
		report(ImageRefreshReportStarted{Host: host, Image: refresh.Image})
	}
	if err := runRefreshCommand(&refresh.Pull, executor); err != nil {
		return nil, err
	}
	pulled, hasPulled := imageID(&refresh.ImageID, executor)
	var outcome ImageRefreshOutcome
	if hasPulled && (!hasCached || pulled != cached) {
		slog.Info("pulled a newer container image", "host", host, "image", refresh.Image, "id", pulled)
		report(ImageRefreshReportPulled{Host: host, Image: refresh.Image})
		outcome = ImageRefreshOutcomePulled{ID: pulled}
	} else {
		slog.Debug("container image is already current", "host", host, "image", refresh.Image)
		outcome = ImageRefreshOutcomeUnchanged{}
	}
	if hasCached && refresh.Host.Kind != core.ImageHostSshNitro {
		if err := runRefreshCommand(&refresh.Prune, executor); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

// The host's id for an image, or `None` when it has no copy of it yet. A
// missing image is the ordinary first-pull case, not a fault.
func imageID(command *core.CommandSpec, executor core.CommandExecutor) (string, bool) {
	output, err := executor.Execute(command)
	if err != nil || output.Status != 0 {
		return "", false
	}
	id := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	return id, id != ""
}

func runRefreshCommand(command *core.CommandSpec, executor core.CommandExecutor) error {
	output, err := executor.Execute(command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return nil
}

// Whether a refresh the person asked for is over. `pending_cycles` is the
// daemon's finished-cycle count at the moment of the request, and
// `finished_cycles` is its count now. A cycle that began before the request
// can end first and complete the notice early; the report itself is what the
// row shows, so that is harmless.
//
// pendingCycles is Rust's `&mut Option<u64>`: nil is None, and a completed
// refresh sets it to None.
func CompleteManualQuotaRefresh(pendingCycles **uint64, finishedCycles uint64) bool {
	if *pendingCycles == nil || finishedCycles <= **pendingCycles {
		return false
	}
	*pendingCycles = nil
	return true
}
