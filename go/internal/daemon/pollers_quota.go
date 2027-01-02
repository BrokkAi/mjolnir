// Port of mj-daemon/src/pollers/quota.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

// scanQuotaSources builds every request the poller and the grant refresher
// follow from one configuration, so a profile never has two requests. A
// disabled profile's request is built once and serves as its one-off probe
// when it is named in probed (a deleted or enabled one has nothing to probe
// there) and as its grant request when its session copies hold no refresh
// token (#1490); the policy renews the grants whose sessions are live.
func scanQuotaSources(held controller.Controller, reader quotaSourceReader, probed []string) quotaSources {
	sources := quotaSources{profiles: reader(held), grants: []accounts.QuotaRefreshRequest{}, extra: []accounts.QuotaRefreshRequest{}}
	cwd := currentDirectory()
	for _, id := range slices.Sorted(maps.Keys(held.Config.Profiles)) {
		profile := held.Config.Profiles[id]
		if profile.Enabled {
			continue
		}
		probe := slices.Contains(probed, id)
		grant := profile.Kind.CopiesOmitRefreshToken()
		if !probe && !grant {
			continue
		}
		request := accounts.QuotaRefreshRequestForProfile(id, &profile, cwd)
		if probe {
			sources.extra = append(sources.extra, request)
		}
		if grant {
			sources.grants = append(sources.grants, request)
		}
	}
	return sources
}

// Reads a profile's stored report, the rebuildable copy the daemon keeps in
// the store. Called on a blocking thread.
type QuotaCacheLoader = func(*accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool)

func loadQuotaPublication(request *accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool) {
	cached, err := store.LoadQuotaPublication(request.CacheIdentity())
	if err != nil {
		slog.Warn("could not read the stored quota report", "error", err)
		return wiretypes.ProfileQuota{}, false
	}
	if cached == nil {
		return wiretypes.ProfileQuota{}, false
	}
	return *cached, true
}

// When a profile is next due for a probe, in epoch seconds: one interval
// after its last report, or the refused check's own next check
// (`ProfileQuota::next_check_at`) when that is later. A refused probe keeps
// the last good reading and its age, so a short hold must not re-probe once
// the old reading is past its interval. A profile with no report is due at once.
func nextProbeAt(report *wiretypes.ProfileQuota) uint64 {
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
func onHold(report *wiretypes.ProfileQuota, now uint64) bool {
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

func (b *QuotaRefreshBatch) checksIdentity(profileID, identity string) bool {
	matches := func(request accounts.QuotaRefreshRequest) bool {
		return request.ProfileID == profileID && request.CacheIdentity() == identity
	}
	return slices.ContainsFunc(b.Profiles, matches) || slices.ContainsFunc(b.Extra, matches)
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
// report ages out; anything else is probed now. A batch with a new
// `RefreshSequence` probes every profile.
//
// The poller ends when the batch sender closes or the update receiver
// closes. The returned channel closes once it has ended: its idle
// `codex app-server` clients are stopped and its running checks are over.
func SpawnQuotaRefresher(cache QuotaCacheLoader) (*async.WatchSender[QuotaRefreshBatch], *async.MpscReceiver[QuotaUpdate], <-chan struct{}) {
	return spawnQuotaRefresherWith(cache, accounts.ClaudeLauncherManaged{})
}

// [`spawn_quota_refresher`] with the program Claude grant renewals run.
func spawnQuotaRefresherWith(cache QuotaCacheLoader, launcher accounts.ClaudeLauncher) (*async.WatchSender[QuotaRefreshBatch], *async.MpscReceiver[QuotaUpdate], <-chan struct{}) {
	profilesTx, profilesRx := async.NewWatch(QuotaRefreshBatch{})
	updatesTx, updatesRx := async.NewMpsc[QuotaUpdate](32)
	// Grant renewal is its own task: a slow lock, harness preparation or
	// `claude auth login` must not hold up a probe, and a usage hold must
	// not hold up a renewal.
	spawnGrantRefresher(
		profilesTx.Subscribe(),
		accounts.QuotaRefreshInterval,
		grantRenewal{launcher: launcher, gate: core.UpgradeGate()},
		&updatesTx,
	)
	ctx, cancel := context.WithCancel(context.Background())
	logins := profilesTx.Subscribe()
	goLogged("the quota login watcher", func() {
		watchQuotaLogins(ctx, logins, quotaPollMinimumWait, updatesTx)
	})
	stopped := make(chan struct{})
	goLogged("the quota refresher", func() {
		defer close(stopped)
		defer cancel()
		runQuotaRefresher(cache, profilesRx, updatesTx)
	})
	return profilesTx, updatesRx, stopped
}

// A provider hold can outlast the login it belongs to. Watch the local
// markers independently without waking the provider or the launch path.
func watchQuotaLogins(ctx context.Context, batches *async.WatchReceiver[QuotaRefreshBatch], interval time.Duration, updates async.MpscSender[QuotaUpdate]) {
	defer batches.Close()
	var beat <-chan time.Time
	var pending <-chan struct{}
	for {
		batch := batches.BorrowAndUpdate()
		requests := slices.DeleteFunc(slices.Concat(batch.Profiles, batch.Extra), func(r accounts.QuotaRefreshRequest) bool {
			return !r.UsesQuotaLogin()
		})
		if len(requests) == 0 {
			beat = nil
		} else if beat == nil && pending == nil {
			beat = time.After(interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-batches.ChangedReady():
			if batches.Changed(ctx) != nil {
				return
			}
		case <-pending:
			pending = nil
		case <-beat:
			beat = nil
			for i := range requests {
				request := &requests[i]
				if !request.QuotaLoginChanged() {
					continue
				}
				// A single reconciliation covers the whole batch. Wait for it
				// even if the file reverts and the scan publishes no change.
				done := make(chan struct{})
				if updates.Send(ctx, QuotaUpdateLocalLoginChanged{request.ProfileID, request.CacheIdentity(), done}) != nil {
					return
				}
				pending = done
				break
			}
		}
	}
}

// owedStart is a re-check a refresh-all owes a profile, now that its check
// ended: the request, and the cycles that wait for it.
type owedStart struct {
	request accounts.QuotaRefreshRequest
	cycles  map[uint64]struct{}
}

func runQuotaRefresher(cache QuotaCacheLoader, profilesRx *async.WatchReceiver[QuotaRefreshBatch], updates async.MpscSender[QuotaUpdate]) {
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
	// The last refresh of every profile this poller has answered, likewise.
	var consumedRefresh uint64
	// Each profile's check is its own task, so a slow one holds up only
	// its own profile (#1595). This loop alone starts checks and applies
	// their results, and runs at most one check per profile.
	checks := newProfileChecks(ctx)
	// Stop idle clients before waiting for any in-flight login rotations.
	defer checks.drain(ctx)
	defer quotas.Shutdown(ctx)

	// Keep the owner and its checks alive across a failed turn. Reconcile
	// the latest batch before scheduling again, even if already seen.
	var adoptBatch bool
	poll := func() (again bool) {
		defer func() {
			if failure := async.CapturePanic(recover()); failure != nil {
				slog.Error("quota poller panicked; retrying after a delay", "panic", failure.Error(), "stack", failure.Stack)
				adoptBatch = true
				again = waitForQuotaRetry(ctx, profilesRx, updates)
			}
		}()
		now := core.EpochSeconds()
		var scheduled bool
		var earliest uint64
		for _, request := range batch.Profiles {
			if checks.runs(request.ProfileID) {
				continue
			}
			due := nextProbeAt(quotas.Report(request.ProfileID))
			if !scheduled || due < earliest {
				earliest = due
				scheduled = true
			}
		}
		var wakeTimer <-chan time.Time
		if scheduled {
			seconds := earliest - min(earliest, now)
			timer := time.NewTimer(max(time.Duration(seconds)*time.Second, quotaPollMinimumWait))
			defer timer.Stop()
			wakeTimer = timer.C
		}
		if !adoptBatch {
			select {
			case <-updates.Closed():
				return false
			case <-wakeTimer:
			case <-profilesRx.ChangedReady():
				if profilesRx.Changed(ctx) != nil {
					return false
				}
				adoptBatch = true
			case <-checks.tasks.Ready():
				if finished, ok := checks.tasks.TryJoinNext(); ok && !checks.finish(ctx, finished, &quotas, &batch, updates) {
					return false
				}
			}
		}
		if adoptBatch {
			batch = profilesRx.BorrowAndUpdate().clone()
			if !adoptProfiles(ctx, &quotas, identities, &batch, cache, updates) {
				return false
			}
			adoptBatch = false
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
		refreshAll := batch.RefreshSequence > consumedRefresh
		var due []accounts.QuotaRefreshRequest
		for _, request := range batch.Profiles {
			report := quotas.Report(request.ProfileID)
			// A hold outranks even an explicit refresh: probing an
			// endpoint that just said 429 only extends the limit.
			if !checks.runs(request.ProfileID) &&
				!startingOwed(request.ProfileID) &&
				!onHold(report, now) &&
				(refreshAll || forcedPending(&request) || nextProbeAt(report) <= now) {
				due = append(due, request)
			}
		}
		var freshExtra []accounts.QuotaRefreshRequest
		for _, request := range batch.Extra {
			if checks.runs(request.ProfileID) {
				continue
			}
			previous, probed := probedExtra[request.ProfileID]
			if !(refreshAll || forcedPending(&request) || slices.Contains(owedExtra, request.ProfileID) ||
				!probed || previous != identities[request.ProfileID]) {
				continue
			}
			if onHold(quotas.Report(request.ProfileID), now) {
				continue
			}
			freshExtra = append(freshExtra, request)
		}
		for _, profileID := range owedIDs {
			delete(checks.owed, profileID)
		}
		// A batch that only changed the profile set and finds nothing due
		// is not a cycle. A requested refresh always is, so the person's
		// notice can end.
		if len(due) == 0 && !refreshAll && len(freshExtra) == 0 && len(owedStarts) == 0 {
			return checks.reportFinished(ctx, updates)
		}
		generation := batch.Generation
		consumedRefresh = batch.RefreshSequence
		// A running check may predate the request that asks for a new
		// one, so that request waits for the check after it: a named
		// request stays unanswered, and a refresh-all owes the profile a
		// re-check, outside any cycle for a one-shot extra.
		for profileID, sequence := range batch.ForcedProbes {
			if !checks.runs(profileID) {
				consumedForced[profileID] = sequence
			}
		}
		if refreshAll {
			for _, request := range batch.Extra {
				if checks.runs(request.ProfileID) {
					if _, owed := checks.owed[request.ProfileID]; !owed {
						checks.owed[request.ProfileID] = map[uint64]struct{}{}
					}
				}
			}
		}
		var owedNow []string
		if refreshAll {
			for _, request := range batch.Profiles {
				if checks.runs(request.ProfileID) {
					owedNow = append(owedNow, request.ProfileID)
				}
			}
		}
		cycle := len(due) > 0 || refreshAll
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
				return false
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
			// adoptProfiles already dropped what a changed identity's old
			// account left.
			probedExtra[request.ProfileID] = identities[request.ProfileID]
			// A profile listed both ways is checked once, by its cycle.
			if checks.runs(request.ProfileID) {
				continue
			}
			// One-shot probes report individually; they are not a cycle.
			checks.start(&quotas, request, map[uint64]struct{}{})
		}
		// Only after this round started what it owed: a check that just
		// finished may have released a request its cycle waits for.
		return checks.reportFinished(ctx, updates)
	}
	for poll() {
	}
}

// A panic waits at least as long as an overdue scheduled probe. Consume
// notifications during the wait so closure wakes us but a flood of batches
// cannot bypass or postpone the deadline.
const quotaPollMinimumWait = 5 * time.Second

func waitForQuotaRetry(ctx context.Context, profiles *async.WatchReceiver[QuotaRefreshBatch], updates async.MpscSender[QuotaUpdate]) bool {
	timer := time.NewTimer(quotaPollMinimumWait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-updates.Closed():
			return false
		case <-profiles.ChangedReady():
			if profiles.Changed(ctx) != nil {
				return false
			}
		case <-timer.C:
			_, err := profiles.HasChanged()
			return err == nil && !updates.IsClosed()
		}
	}
}

// The least a profile's renewal task waits after a check. A grant whose
// login is already due again after a renewal would otherwise renew in a
// loop. This is a back-off, not a limit: the due time otherwise decides.
const grantMinimumWait time.Duration = 5 * time.Second

// What a grant renewal runs, and the handoff gate it takes admission from.
type grantRenewal struct {
	launcher accounts.ClaudeLauncher
	gate     *core.Gate
}

// Keep every Claude and Codex profile's grant renewed (#1490, #1874): the
// daemon is the only refresher, because session copies hold no refresh
// token. This task is the
// one owner of that decision. It follows the same batches as the quota
// poller (`profiles` and `grants`) and runs one task per profile request, so
// a slow renewal never delays another profile's. `recheck` is how long a task
// sleeps at most, so a login file replaced behind its back is seen within one
// interval. Task failures are logged.
func spawnGrantRefresher(batches *async.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *async.MpscSender[QuotaUpdate]) {
	goLogged("the grant refresher", func() {
		ctx := context.Background()
		defer batches.Close()
		tasks := async.NewJoinSet[struct{}]()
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
					renewGrantWhenDue(ctx, request, renewing, recheck, renewal, updates)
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
						slog.Error("a grant renewal task failed; it is not restarted until its profile changes", "error", joined.Err)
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
				if errors.Is(joined.Err, async.ErrAborted) || errors.Is(joined.Err, context.Canceled) {
					slog.Debug("a grant renewal task failed", "error", joined.Err)
				} else {
					slog.Error("a grant renewal task failed", "error", joined.Err)
				}
			}
		}
	})
}

// refreshGrant is one renewal check: the harness's own owner of the decision.
func refreshGrant(ctx context.Context, request *accounts.QuotaRefreshRequest, nowMs int64, renewal grantRenewal, rejectedLogins map[string]struct{}) accounts.GrantCheck {
	if request.Harness == core.HarnessKindCodex {
		return accounts.RefreshCodexGrant(ctx, request, renewal.gate, rejectedLogins)
	}
	return accounts.RefreshClaudeGrant(ctx, request, nowMs, renewal.launcher, renewal.gate, rejectedLogins)
}

// One profile's renewal loop. Each wake reads the login file again through
// refreshGrant, remembering its previous due
// time to detect a login changed by another process. It ends when the profile
// leaves the batch or is configured differently.
func renewGrantWhenDue(ctx context.Context, request accounts.QuotaRefreshRequest, batches *async.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *async.MpscSender[QuotaUpdate]) {
	var previousDueAtMs *int64
	// failing is the cause of the renewal failure last reported. A failure
	// is reported when its cause changes and its recovery once, because the
	// loop retries every interval: one broken login once logged a warning
	// on every attempt (#1865). The report is still the only record when no
	// session has been refused on the login yet.
	var failing *string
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
		check := refreshGrant(ctx, &request, nowMs, renewal, rejectedLogins)
		switch check := check.(type) {
		case accounts.GrantCheckFailed:
			level := slog.LevelWarn
			if failing != nil && *failing == check.Cause {
				level = slog.LevelDebug
			}
			slog.Log(ctx, level, "could not renew the login; checking again after the next interval",
				"profile_id", request.ProfileID, "harness", request.Harness.ID(), "cause", check.Cause, "error", check.Detail)
			cause := check.Cause
			failing = &cause
		case accounts.GrantCheckWaiting, accounts.GrantCheckRenewed:
			if failing != nil {
				slog.Info("the login renews again", "profile_id", request.ProfileID, "harness", request.Harness.ID())
				failing = nil
			}
		case accounts.GrantCheckDeferred, accounts.GrantCheckNotApplicable:
		}
		var dueAtMs *int64
		renewed := false
		switch check := check.(type) {
		case accounts.GrantCheckWaiting:
			dueAtMs = check.DueAtMs
		case accounts.GrantCheckRenewed:
			dueAtMs = check.DueAtMs
			renewed = true
		default:
		}
		loginChanged := dueAtMs != nil && previousDueAtMs != nil && *dueAtMs != *previousDueAtMs
		if dueAtMs != nil {
			previousDueAtMs = dueAtMs
		}
		_, notApplicable := check.(accounts.GrantCheckNotApplicable)
		_, deferred := check.(accounts.GrantCheckDeferred)
		if updates != nil && !notApplicable && !deferred && (len(rejectedLogins) > 0 || loginChanged || renewed) {
			update := QuotaUpdateGrant{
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
		case accounts.GrantCheckNotApplicable:
			state = core.RenewalStateNotApplicable{}
		case accounts.GrantCheckWaiting:
			state = renewalStateOf(check.DueAtMs)
		case accounts.GrantCheckRenewed:
			state = renewalStateOf(check.DueAtMs)
		default:
			state = core.RenewalStateUnscheduled{}
		}
		// The check may have waited for a lock and run an exchange: the wait is
		// measured from now, not from when the check began.
		var wait *time.Duration
		if duration, scheduled := core.RenewalWake(state, core.EpochMillis(), recheck, grantMinimumWait); scheduled {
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
func adoptProfiles(ctx context.Context, quotas *accounts.QuotaManager, identities map[string]string, batch *QuotaRefreshBatch, cache QuotaCacheLoader, updates async.MpscSender[QuotaUpdate]) bool {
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
		quotas.Forget(ctx, request.ProfileID)
		// Try the cache once per identity so a panic cannot block siblings.
		identities[request.ProfileID] = identity
		forRequest := request
		type stored struct {
			report wiretypes.ProfileQuota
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
		if read.found && read.report.Error == nil && nextProbeAt(&read.report) > core.EpochSeconds() {
			quotas.Seed(read.report)
			outcome := accounts.QuotaRefreshOutcome{CacheIdentity: identity, Report: read.report}
			if updates.Send(ctx, QuotaUpdateReport{Value: outcome}) != nil {
				return false
			}
			slog.Debug("using the stored quota report; the next probe waits for it to age",
				"profile_id", request.ProfileID,
				"refreshed_at", read.report.RefreshedAtEpochSeconds)
		}
	}
	// A one-off probe's identity is tracked the same way, so a profile that
	// moves between the lists with a new identity keeps none of the old
	// account's client, report or hold. Nothing is seeded: an extra is
	// probed when it is admitted.
	for _, request := range batch.Extra {
		identity := request.CacheIdentity()
		if known, adopted := identities[request.ProfileID]; !adopted || known != identity {
			quotas.Forget(ctx, request.ProfileID)
			identities[request.ProfileID] = identity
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
	tasks *async.JoinSet[accounts.ProbeResult]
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
		tasks:   async.NewJoinSet[accounts.ProbeResult](),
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
func (p *profileChecks) finish(ctx context.Context, joined async.JoinResult[accounts.ProbeResult], quotas *accounts.QuotaManager, batch *QuotaRefreshBatch, updates async.MpscSender[QuotaUpdate]) (listening bool) {
	defer joined.Value.Discard(ctx)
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
		return true
	}
	defer delete(p.running, profileID)
	request := p.running[profileID].request
	if joined.Err != nil {
		joined.Value = accounts.FailedCheck(&request, fmt.Sprintf("the quota check failed: %s", joined.Err))
	}
	// Publish the final report before cleanup, even for an obsolete profile.
	// Policy clears its probing mark and forwards any credential changes.
	defer func() {
		listening = updates.Send(ctx, QuotaUpdateReport{Value: joined.Value.Outcome}) == nil
	}()
	if joined.Err != nil {
		slog.Warn("quota refresh task failed", "error", joined.Err)
	}
	// A profile that changed or left while its check ran gets nothing
	// recorded from it; its current identity is checked once this ends.
	if batch.checksIdentity(profileID, request.CacheIdentity()) {
		quotas.FinishProbe(&joined.Value)
	} else {
		slog.Debug("a quota check finished for a changed profile", "profile_id", profileID)
	}
	return
}

// Report the open cycles that no running or owed check names any more,
// in the order they opened, as the serial poller did: a cycle that opened
// after a refresh's cannot end its notice first. Reports whether the
// consumer is still listening.
func (p *profileChecks) reportFinished(ctx context.Context, updates async.MpscSender[QuotaUpdate]) bool {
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
func SpawnImageRefresher(config func() core.Config, report func(daemonfeed.ImageRefreshReport), appleContainerSettled context.Context, cancellation context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		// A refresh slower than the interval collapses the ticks it missed
		// instead of stacking a second pull behind the first: the ticker
		// holds one tick, and the schedule stays on its original beat.
		first := time.NewTimer(imageRefreshDelay)
		defer first.Stop()
		tick := first.C
		var interval *time.Ticker
		// What the user has been told about failures, across passes. An
		// unreachable host must not produce the same notice every hour.
		recorder := newImageRefreshRecorder(report, slog.Default())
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
			refreshImages(context.Background(), config(), recorder, appleContainerSettled, cancellation)
		}
	})
}

// What one refresh result is about: one planned pull (a host's copy of one
// image for one platform), or, with no image, one step of preparing the host
// for its downloads.
type refreshSubject struct {
	// hostID is the host's identity; host is its label, for people.
	hostID   string
	host     string
	image    string
	platform string
	step     string
}

// The identity refresh batches are grouped by. The label leaves out what
// people rarely need to read, such as SSH arguments that pick another port,
// and two hosts it names alike still fail and recover apart.
func imageHostID(host *core.ImageHost) string {
	if host.SSH == nil {
		return string(host.Kind)
	}
	return fmt.Sprintf("%s %#v", host.Kind, *host.SSH)
}

// The subject of one step of preparing `host`.
func hostRefreshSubject(host *core.ImageHost, step string) refreshSubject {
	return refreshSubject{hostID: imageHostID(host), host: host.Label(), step: step}
}

// The subject of one planned pull. The plan keeps one pull per image and
// platform, and each has its own failure and recovery.
func imageRefreshSubject(refresh *core.ImageRefresh) refreshSubject {
	subject := refreshSubject{hostID: imageHostID(&refresh.Host), host: refresh.Host.Label(), image: refresh.Image}
	if refresh.Platform != nil {
		subject.platform = *refresh.Platform
	}
	return subject
}

// The steps a host's refresh runs besides its pulls.
const (
	refreshStepPrepare      = "prepare the image refresh"
	refreshStepEngineStatus = "check the container engine"
	refreshStepReconcile    = "reconcile Nitro sandbox images"
)

// Why a refresh failed, without what it was refreshing: one broken engine
// fails every image with the same cause.
type refreshCause struct {
	exited bool
	status int
	detail string
}

// A subject's current failure: its cause, and the full text the user saw.
type refreshFailure struct {
	cause refreshCause
	text  string
}

// imageRefreshRecorder is the single owner of what the refresher has told
// the user about failures. Host tasks hand it each result as soon as the
// command behind it ends, never while one runs.
//
// The dashboard hears about each subject once per distinct error, with the
// image named. The log warns once per host and cause: a Docker socket the
// daemon cannot open fails every image the same way, every hour, and one
// warning says so. A cause is over once every subject that reported it has
// succeeded since; the next failure with it is news again.
type imageRefreshRecorder struct {
	report func(daemonfeed.ImageRefreshReport)
	logger *slog.Logger

	mu sync.Mutex
	// Each subject that failed at its last attempt.
	failing map[refreshSubject]refreshFailure
	// What each host has been warned about, by host identity.
	hosts map[string]*hostRefreshCauses
}

// The causes one host has been warned about.
type hostRefreshCauses struct {
	// For each cause warned about and not yet over, the subjects that
	// reported it and have not succeeded since. A cause is here exactly
	// while its set is not empty.
	holders map[refreshCause]map[refreshSubject]struct{}
	// The subjects the pass now running has recorded.
	met map[refreshSubject]struct{}
}

func newImageRefreshRecorder(report func(daemonfeed.ImageRefreshReport), logger *slog.Logger) *imageRefreshRecorder {
	return &imageRefreshRecorder{
		report:  report,
		logger:  logger,
		failing: map[refreshSubject]refreshFailure{},
		hosts:   map[string]*hostRefreshCauses{},
	}
}

// The cause a failure is grouped by on its host: what the engine reported,
// kept apart from the operation and image by the refresh command itself.
func refreshCauseOf(err error) refreshCause {
	var command *daemonfeed.RefreshCommandError
	if errors.As(err, &command) {
		cause := refreshCause{detail: command.Cause}
		if command.Status != nil {
			cause.exited, cause.status = true, *command.Status
		}
		return cause
	}
	return refreshCause{detail: errorChainText(err)}
}

func (r *imageRefreshRecorder) host(hostID string) *hostRefreshCauses {
	causes, found := r.hosts[hostID]
	if !found {
		causes = &hostRefreshCauses{
			holders: map[refreshCause]map[refreshSubject]struct{}{},
			met:     map[refreshSubject]struct{}{},
		}
		r.hosts[hostID] = causes
	}
	return causes
}

// Release `subject` from the causes `release` selects; a cause left with
// no subject is over.
func (h *hostRefreshCauses) release(subject refreshSubject, release func(refreshCause) bool) {
	for cause, subjects := range h.holders {
		if _, held := subjects[subject]; !held || !release(cause) {
			continue
		}
		delete(subjects, subject)
		if len(subjects) == 0 {
			delete(h.holders, cause)
		}
	}
}

// Record the result of one subject's attempt: `err` is nil for a success.
//
// A success is recovery: the subject's next failure reaches the dashboard
// again, and the subject no longer holds any cause. A different error for
// the same subject is new information for the dashboard; the log hears
// about it only if no subject on the host still holds its cause. A subject
// whose cause changed keeps holding the old one until its pass ends, so two
// images trading causes within a pass stay quiet.
func (r *imageRefreshRecorder) record(subject refreshSubject, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	host := r.host(subject.hostID)
	host.met[subject] = struct{}{}
	previous, wasFailing := r.failing[subject]
	if err == nil {
		delete(r.failing, subject)
		host.release(subject, func(refreshCause) bool { return true })
		return
	}
	failure := refreshFailure{cause: refreshCauseOf(err), text: errorChainText(err)}
	attrs := []any{"host", subject.host}
	if subject.image != "" {
		attrs = append(attrs, "image", subject.image)
		if subject.platform != "" {
			attrs = append(attrs, "platform", subject.platform)
		}
	} else {
		attrs = append(attrs, "operation", subject.step)
	}
	attrs = append(attrs, "error", failure.text)
	subjects, warned := host.holders[failure.cause]
	if warned {
		r.logger.Debug("container image refresh failure already reported for this host and cause", attrs...)
	} else {
		if subject.image != "" {
			r.logger.Warn("could not refresh a container image", attrs...)
		} else {
			r.logger.Warn("container image refresh operation failed", attrs...)
		}
		subjects = map[refreshSubject]struct{}{}
		host.holders[failure.cause] = subjects
	}
	subjects[subject] = struct{}{}
	r.failing[subject] = failure
	if wasFailing && previous.text == failure.text {
		return
	}
	if subject.image != "" {
		r.report(daemonfeed.ImageRefreshReportFailed{Host: subject.host, Image: subject.image, Platform: subject.platform, Error: failure.text})
	} else {
		r.report(daemonfeed.ImageRefreshReportHostFailed{Host: subject.host, Step: subject.step, Error: failure.text})
	}
}

// End a host's pass. Each subject the pass recorded as failing now holds
// only the cause it failed with this time. A complete pass tried
// everything the host refreshes, so the subjects it never met are gone
// from the configuration and hold nothing. A pass cut short, by
// cancellation or by an engine that stopped or could not say, leaves the
// subjects it skipped as they were.
func (r *imageRefreshRecorder) finishHost(hostID string, complete bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	host := r.host(hostID)
	for subject, failure := range r.failing {
		if subject.hostID != hostID {
			continue
		}
		if _, met := host.met[subject]; met {
			host.release(subject, func(cause refreshCause) bool { return cause != failure.cause })
		} else if complete {
			delete(r.failing, subject)
			host.release(subject, func(refreshCause) bool { return true })
		}
	}
	host.met = map[refreshSubject]struct{}{}
}

// Forget the hosts the configuration no longer refreshes.
func (r *imageRefreshRecorder) retainHosts(refreshed map[string]struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for hostID := range r.hosts {
		if _, kept := refreshed[hostID]; !kept {
			delete(r.hosts, hostID)
		}
	}
	for subject := range r.failing {
		if _, kept := refreshed[subject.hostID]; !kept {
			delete(r.failing, subject)
		}
	}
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
		// A probe that could not run fails like a pull that could not run.
		return false, daemonfeed.RefreshCommandNotRun("check Apple container runtime", "", err)
	}
	switch status.Kind {
	case targets.AppleContainerStatusRunning:
		return true, nil
	case targets.AppleContainerStatusStopped:
		return false, nil
	default:
		// Kept structured, so the engine's diagnostic groups with the same
		// diagnostic from a pull on this host.
		code := status.Status
		return false, &daemonfeed.RefreshCommandError{Operation: "Apple container status", Status: &code, Cause: status.Detail}
	}
}

// One image's turn in a host's refresh, recorded as soon as it ends.
// Reports whether the image was tried: not when the engine is stopped or
// cannot say, nor when the daemon is leaving.
func refreshOneHost(refresh core.ImageRefresh, executor core.CommandExecutor, recorder *imageRefreshRecorder) bool {
	host := refresh.Host.Label()
	running, err := hostIsRunning(&refresh.Host, executor)
	if err != nil && executor.CancellationRequested() {
		slog.Debug("container image refresh cancelled", "host", host, "image", refresh.Image, "error", errorChainText(err))
		return false
	}
	// The engine's status belongs to the host, not to this image, so it is
	// recorded for the host. A failed check may be brief: the next image
	// checks again.
	recorder.record(hostRefreshSubject(&refresh.Host, refreshStepEngineStatus), err)
	if err != nil {
		return false
	}
	// A stopped container engine has nothing to refresh.
	if !running {
		slog.Debug("the container engine is not running; skipping the image refresh", "host", host, "image", refresh.Image)
		return false
	}
	_, err = daemonfeed.RefreshPreparedHostImage(&refresh, executor, recorder.report)
	if err != nil && executor.CancellationRequested() {
		// The daemon is leaving. That is not a fault of the host,
		// and it is not news for the user either.
		slog.Debug("container image refresh cancelled", "host", host, "image", refresh.Image, "error", errorChainText(err))
		return false
	}
	recorder.record(imageRefreshSubject(&refresh), err)
	return true
}

// Finish the host's pull batch before reconciling the Nitro tag store. Each
// result is recorded as it ends, not when the batch does. Reports whether
// the pass was complete: every planned pull tried, and no cancellation.
func refreshHostImages(host *core.ImageHost, plan targets.ImageRefreshPlan, executor core.CommandExecutor, recorder *imageRefreshRecorder) bool {
	if len(plan.Pulls) > 0 && (host.Kind == core.ImageHostLocalDocker || host.Kind == core.ImageHostSshDocker) {
		command := host.Command([]string{"docker", "version"}, "check Docker engine")
		err := daemonfeed.RunRefreshCommand(&command, "", executor)
		if err != nil && executor.CancellationRequested() {
			return false
		}
		if dockerProbeBlocksPulls(err) {
			recorder.record(hostRefreshSubject(host, refreshStepEngineStatus), err)
			return false
		}
		recorder.record(hostRefreshSubject(host, refreshStepEngineStatus), nil)
	}
	complete := true
	for _, refresh := range plan.Pulls {
		if executor.CancellationRequested() {
			complete = false
			break
		}
		if !refreshOneHost(refresh, executor, recorder) {
			complete = false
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
		command := host.Command(args, refreshStepReconcile)
		err := daemonfeed.RunRefreshCommand(&command, "", executor)
		if err == nil || !executor.CancellationRequested() {
			recorder.record(hostRefreshSubject(host, refreshStepReconcile), err)
		}
	}
	return complete && !executor.CancellationRequested()
}

// A version endpoint can be denied independently of image operations. Only
// skip pulls when the command could not run or the daemon is unreachable.
func dockerProbeBlocksPulls(err error) bool {
	if err == nil {
		return false
	}
	var command *daemonfeed.RefreshCommandError
	if !errors.As(err, &command) || command.Status == nil {
		return true
	}
	detail := strings.ToLower(command.Cause)
	return strings.Contains(detail, "cannot connect to the docker daemon") ||
		strings.Contains(detail, "connection refused") ||
		((strings.Contains(detail, ".sock") || strings.Contains(detail, "socket")) &&
			(strings.Contains(detail, "permission denied") || strings.Contains(detail, "no such file")))
}

// imageHostGroup is the targets that share one image host.
type imageHostGroup struct {
	host    core.ImageHost
	targets []string
}

func refreshImages(ctx context.Context, config core.Config, recorder *imageRefreshRecorder, appleContainerSettled context.Context, cancellation context.Context) {
	// Pulls are restartable preparation. Shutdown cancels their subprocesses;
	// the next daemon discovers any image still missing or out of date.
	cancelled := new(atomic.Bool)
	hosts := async.NewJoinSet[struct{}]()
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
	refreshed := map[string]struct{}{}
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
		refreshed[imageHostID(&host)] = struct{}{}
		executor := core.NewCancellableProcessExecutor(cancelled)
		hosts.Spawn(ctx, func(ctx context.Context) struct{} {
			refreshHostAfterStartup(ctx, host.Kind == core.ImageHostAppleContainer, appleContainerSettled, cancellation, func() struct{} {
				complete := false
				defer func() { recorder.finishHost(imageHostID(&host), complete) }()
				plan, err := planHostRefresh(configRef, &host, hostTargets, executor)
				if err != nil && executor.CancellationRequested() {
					return struct{}{}
				}
				// A host that cannot be prepared fails once, as the host: none
				// of its images was tried.
				recorder.record(hostRefreshSubject(&host, refreshStepPrepare), err)
				if err == nil {
					complete = refreshHostImages(&host, plan, executor, recorder)
				}
				return struct{}{}
			})
			return struct{}{}
		})
	}
	recorder.retainHosts(refreshed)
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
func RefreshHostImage(refresh *core.ImageRefresh, executor core.CommandExecutor, report func(daemonfeed.ImageRefreshReport)) (daemonfeed.ImageRefreshOutcome, error) {
	if refresh.Host.Kind == core.ImageHostSshNitro {
		if err := workerstaging.EnsureMicrovmEngine(refresh.Host.SSH, executor); err != nil {
			return nil, err
		}
	}
	return daemonfeed.RefreshPreparedHostImage(refresh, executor, report)
}
