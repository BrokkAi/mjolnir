// Port of mj-daemon/src/daemon/delegation/policy.rs.

// Backend inputs are maintained independently of any control surface.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type services struct {
	Backend *ApiBackend
	refresh *async.Unbounded[quotaRefreshIntent]
	// quotaRefresherStopped closes once the quota refresher has ended, which
	// the delegation coordinator asks of it when it ends itself. The daemon
	// does not wait for it: a check can take a minute, restarts under the
	// next daemon, and holds no handoff admission. A test waits, because
	// its process goes on to remove the profile homes the checks write to.
	quotaRefresherStopped <-chan struct{}
}

func (s *services) refreshQuotas() {
	// `let _ = send`: a stopped quota service has nobody to ask.
	_ = s.refresh.Send(quotaRefreshIntentForce{})
}

type policy struct {
	Services          services
	state             *RuntimeState
	QuotaSourceReader quotaSourceReader
	catalog           *profilecatalog.ProfileCatalog
	reports           *async.Mutex[accounts.QuotaReportMap]
	// The catalog reads the published reports through its own lock
	// (profilecatalog.QuotaReports), which is not the lock `reports` has.
	// This is the catalog's copy, replaced under `reports` every time
	// `reports` is published, so the catalog reads what the daemon published.
	catalogReports *profilecatalog.QuotaReports
	rejected       *sessionruntime.DeliveryRegistry
	quotasTx       *async.WatchSender[accounts.QuotaReportMap]
	profilesTx     *async.WatchSender[QuotaRefreshBatch]
	QuotaRx        *async.MpscReceiver[QuotaUpdate]
	RefreshRx      *async.Unbounded[quotaRefreshIntent]
	batch          QuotaRefreshBatch
	quotaSources   quotaSourceScan
	catalogConfig  *core.Config
	// Profiles the poller is asking a provider about right now.
	probing map[string]struct{}
	// Profiles with an immediate fault-triggered probe scheduled as
	// `(batch_generation, failed_at_epoch_seconds)` so concurrent 429 bursts
	// deduplicate, an already-in-flight pre-fault probe queues one follow-up,
	// and a `Finished` from an earlier generation never clears a newer probe.
	pendingFaultProbes map[string]struct {
		V0 uint64
		V1 uint64
	}
	// Poll cycles the poller has finished.
	cycles      uint64
	credentials sessionruntime.CredentialSyncCoordinator
	signals     CredentialSyncSignalTracker
	notices     CredentialSyncNotices
	// Sequence of the last named forced probe published in the batch.
	nextForcedProbe uint64
}

// quotaSourceScan is Rust's `QuotaSourceScan`; its default is `Idle`, which a
// nil value stands for as well.
//
//sumtype:decl
type quotaSourceScan interface{ isQuotaSourceScan() }

type quotaSourceScanIdle struct{}

type quotaSourceScanQueued struct {
	value quotaRefreshIntent
}

type quotaSourceScanRunning struct {
	task      *uint64
	config    *core.Config
	intent    quotaRefreshIntent
	successor quotaRefreshIntent
}

func (quotaSourceScanIdle) isQuotaSourceScan()    {}
func (quotaSourceScanQueued) isQuotaSourceScan()  {}
func (quotaSourceScanRunning) isQuotaSourceScan() {}

// Rust: `QuotaSourceScan::request`.
func quotaSourceScanRequest(self *quotaSourceScan, intent quotaRefreshIntent) {
	switch scan := (*self).(type) {
	case nil, quotaSourceScanIdle:
		*self = quotaSourceScanQueued{value: intent}
	case quotaSourceScanQueued:
		*self = quotaSourceScanQueued{value: coalesceIntent(scan.value, intent)}
	case quotaSourceScanRunning:
		pending := scan.successor
		if pending == nil {
			pending = scan.intent
		}
		scan.successor = coalesceIntent(pending, intent)
		*self = scan
	}
}

// Rust: `QuotaSourceScan::start`. A nil result is `None`.
func quotaSourceScanStart(self *quotaSourceScan, config core.Config) quotaRefreshIntent {
	queued, ok := (*self).(quotaSourceScanQueued)
	if !ok {
		return nil
	}
	*self = quotaSourceScanRunning{task: nil, config: &config, intent: queued.value, successor: nil}
	return queued.value
}

// Rust: `QuotaSourceScan::task_started`.
func quotaSourceScanTaskStarted(self *quotaSourceScan, task uint64) {
	if scan, ok := (*self).(quotaSourceScanRunning); ok {
		scan.task = &task
		*self = scan
	}
}

// Rust: `QuotaSourceScan::running`.
func policyQuotaSourceScanRunning(self quotaSourceScan, task uint64) bool {
	scan, ok := self.(quotaSourceScanRunning)
	return ok && scan.task != nil && *scan.task == task
}

// Rust: `QuotaSourceScan::finish`. It answers the intent to apply or run
// next, whether that scan is obsolete (a rerun is owed), and whether `task`
// was the running scan at all (`None` is false).
func quotaSourceScanFinish(self *quotaSourceScan, task uint64, currentConfig *core.Config) (quotaRefreshIntent, bool, bool) {
	scan, ok := (*self).(quotaSourceScanRunning)
	if !ok || scan.task == nil || *scan.task != task {
		return nil, false, false
	}
	runningIntent := scan.intent
	successor := scan.successor
	stale := !configsEqual(scan.config, currentConfig)
	rerun := stale || successor != nil
	var nextIntent quotaRefreshIntent
	if rerun {
		followup := successor
		if followup == nil {
			followup = runningIntent
		}
		if stale {
			nextIntent = coalesceIntent(followup, runningIntent)
		} else {
			nextIntent = followup
		}
	} else {
		nextIntent = runningIntent
	}
	next := nextIntent
	if rerun {
		*self = quotaSourceScanQueued{value: nextIntent}
	} else {
		*self = quotaSourceScanIdle{}
	}
	return next, rerun, true
}

// configsEqual is Rust's `==` on two configurations.
func configsEqual(left, right *core.Config) bool {
	return reflect.DeepEqual(left, right)
}

func coalesceIntent(left quotaRefreshIntent, right quotaRefreshIntent) quotaRefreshIntent {
	_, leftForce := left.(quotaRefreshIntentForce)
	_, rightForce := right.(quotaRefreshIntentForce)
	if leftForce || rightForce {
		return quotaRefreshIntentForce{}
	}
	return quotaRefreshIntentReconcileSources{}
}

func settleFaultProbes(pending map[string]struct {
	V0 uint64
	V1 uint64
}, probing map[string]struct{}, update QuotaUpdate) {
	switch update := update.(type) {
	case QuotaUpdateReport:
		report := &update.Value.Report
		if held, found := pending[report.ProfileID]; found &&
			(report.RefreshedAtEpochSeconds > held.V1 || report.RateLimitedUntilEpochSeconds != nil) {
			delete(pending, report.ProfileID)
		}
	case QuotaUpdateFinished:
		for id, held := range pending {
			if _, active := probing[id]; !(held.V0 > update.Generation || active) {
				delete(pending, id)
			}
		}
	default:
	}
}

func scheduleFaultProbes(batch *QuotaRefreshBatch, pending map[string]struct {
	V0 uint64
	V1 uint64
}, next *uint64, reports accounts.QuotaReportMap, probes map[string]uint64, now uint64) bool {
	type scheduledProbe struct {
		id       string
		failedAt uint64
	}
	var scheduled []scheduledProbe
	// A BTreeMap walks its keys in order.
	ids := slices.Sorted(maps.Keys(probes))
	for _, id := range ids {
		failedAt := probes[id]
		inBatch := slices.ContainsFunc(batch.Profiles, func(request accounts.QuotaRefreshRequest) bool {
			return request.ProfileID == id
		})
		if _, queued := pending[id]; !inBatch || queued {
			continue
		}
		if publication, found := reports[id]; found {
			held := false
			if effective := publication.EffectiveReport(id); effective != nil &&
				effective.RateLimitedUntilEpochSeconds != nil && *effective.RateLimitedUntilEpochSeconds > now {
				held = true
			}
			if publication.Report != nil && publication.Report.Error == nil && publication.Report.RefreshedAtEpochSeconds > failedAt {
				held = true
			}
			if held {
				continue
			}
		}
		*next++
		if batch.ForcedProbes == nil {
			batch.ForcedProbes = map[string]uint64{}
		}
		batch.ForcedProbes[id] = *next
		scheduled = append(scheduled, scheduledProbe{id, failedAt})
	}
	if len(scheduled) == 0 {
		return false
	}
	batch.Generation = saturatingAddUint64(batch.Generation, 1)
	for _, probe := range scheduled {
		pending[probe.id] = struct {
			V0 uint64
			V1 uint64
		}{batch.Generation, probe.failedAt}
	}
	return true
}

// saturatingAddUint64 is `u64::saturating_add`.
func saturatingAddUint64(a, b uint64) uint64 {
	if sum := a + b; sum >= a {
		return sum
	}
	return ^uint64(0)
}

// quotaRequestsEqual is Rust's `==` on two `Vec<QuotaRefreshRequest>`.
func quotaRequestsEqual(left, right []accounts.QuotaRefreshRequest) bool {
	return slices.EqualFunc(left, right, sameQuotaRequest)
}

// Rust: `Policy::new`.
func newPolicy(state *RuntimeState, manager *sessionruntime.SessionManagerControl, stop context.Context, quotaSourceReader quotaSourceReader) policy {
	catalog := profilecatalog.NewProfileCatalogWithConfigPath(stop, core.ConfigPath())
	catalog.SetPublisher(func() {
		state.publishRevision()
		// Newly discovered models change which roles and pools a
		// reserve can protect; recompute instead of waiting for the
		// ten-minute poll.
		state.quotaReserveRefresh.NotifyOne()
	})
	catalog.SetNotice(func(message string) {
		state.pushNotice("", message)
	})
	if !state.profileCatalog.Set(catalog) {
		panic("daemon catalogue installed once")
	}
	reports := async.NewMutex(accounts.QuotaReportMap{})
	quotasTx, quotas := async.NewWatch(accounts.QuotaReportMap{})
	refresh := async.NewUnbounded[quotaRefreshIntent]()
	faultRefresh := refresh
	health := accounts.ProfileHealthShared()
	health.Lock()
	health.Health.RegisterFaultObserver(func(profileID string, _ accounts.ProfileFault, failedAtEpochSeconds uint64) bool {
		return faultRefresh.Send(quotaRefreshIntentProbeOnFault{
			profileID:            profileID,
			failedAtEpochSeconds: failedAtEpochSeconds,
		}) == nil
	})
	health.Unlock()
	catalogReports := &profilecatalog.QuotaReports{Reports: accounts.QuotaReportMap{}}
	catalog.SetQuotaReports(catalogReports)
	rejected := state.rejectedLogins
	backendValue := NewApiBackend(manager.Client(), func(id string) (core.SessionState, bool) {
		return state.SessionState(id)
	}, delegationExports{state})
	backendValue = backendValue.WithProfileCatalog(catalog)
	backendValue = backendValue.withQuotaReports(reports)
	backendValue = backendValue.withQuotaPublications(quotas)
	backendValue = backendValue.withQuotaRefresh(refresh)
	backendValue = backendValue.WithRejectedLogins(rejected)
	backend := &backendValue
	state.installReportBackend(backend)
	// A surface's Refresh reaches this poller through the daemon.
	state.attachQuotaRefresh(refresh)
	// The stored report is a rebuildable cache: a failed read only costs a probe.
	profilesTx, quotaRx, quotaRefresherStopped := SpawnQuotaRefresher(func(request *accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool) {
		cached, err := store.LoadQuotaCache(request.CacheIdentity())
		if err != nil {
			slog.Warn("could not read the stored quota report", "error", err)
			return wiretypes.ProfileQuota{}, false
		}
		if cached == nil {
			return wiretypes.ProfileQuota{}, false
		}
		return *cached, true
	})
	credentials := sessionruntime.SpawnGuardedCredentialSyncCoordinator(stop, *manager, state, rejected)
	built := policy{
		Services:           services{Backend: backend, refresh: refresh, quotaRefresherStopped: quotaRefresherStopped},
		state:              state,
		QuotaSourceReader:  quotaSourceReader,
		catalog:            catalog,
		reports:            reports,
		catalogReports:     catalogReports,
		rejected:           rejected,
		quotasTx:           quotasTx,
		profilesTx:         profilesTx,
		QuotaRx:            quotaRx,
		RefreshRx:          refresh,
		batch:              QuotaRefreshBatch{},
		quotaSources:       quotaSourceScanIdle{},
		catalogConfig:      nil,
		probing:            map[string]struct{}{},
		pendingFaultProbes: map[string]struct{ V0, V1 uint64 }{},
		cycles:             0,
		credentials:        *credentials,
		signals:            CredentialSyncSignalTracker{},
		notices:            CredentialSyncNotices{},
		nextForcedProbe:    0,
	}
	built.Sync(false)
	return built
}

// publishReports is `quotas_tx.send_replace(reports.clone())` with the
// catalog's copy: the caller holds the lock of `p.reports`.
// publishReports publishes reports. replaced names the profiles whose held
// quota identity this publication drops or replaces; their in-band readings
// end with it.
func (p *policy) publishReports(reports accounts.QuotaReportMap, replaced []string) {
	p.quotasTx.SendReplace(maps.Clone(reports))
	p.catalogReports.Lock()
	p.catalogReports.Reports = maps.Clone(reports)
	p.catalogReports.Unlock()
	accounts.InBandRateLimitsShared().Publish(inBandPolledWindows(reports), replaced)
}

// inBandPolledWindows is each profile's last good polled windows, which
// in-band readings are compared with (#1775). A usage-priced profile has no
// allowance to compare.
func inBandPolledWindows(reports accounts.QuotaReportMap) map[string][]wiretypes.QuotaWindow {
	windows := make(map[string][]wiretypes.QuotaWindow, len(reports))
	for id, publication := range reports {
		if good := publication.LastGood; good != nil && !good.IsUsagePriced() {
			windows[id] = slices.Clone(good.Windows)
		}
	}
	return windows
}

func (p *policy) Sync(force bool) {
	config, unchanged := withOwner2(p.state, func(owner *runtimeStateOwner) (core.Config, bool) {
		current := owner.controller().Config
		if !force && p.catalogConfig != nil && configsEqual(p.catalogConfig, &current) {
			return current, true
		}
		return current, false
	})
	if unchanged {
		return
	}
	p.catalog.Sync(&config)
	p.catalogConfig = &config
	if force {
		quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentForce{})
	} else {
		quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
	}
}

// Consume all queued requests together; Force dominates source-only
// reconciliation while retaining the original manual-refresh behavior.
// One-off probes always keep their requests: each names a profile the
// asker wants read now.
func (p *policy) Refresh(first quotaRefreshIntent) {
	intents := []quotaRefreshIntent{first}
	for {
		intent, ok, _ := p.RefreshRx.TryRecv()
		if !ok {
			break
		}
		intents = append(intents, intent)
	}
	force := false
	reconcile := false
	var probes []struct {
		V0 accounts.QuotaRefreshRequest
		V1 bool
	}
	faultProbes := map[string]uint64{}
	for _, intent := range intents {
		switch intent := intent.(type) {
		case quotaRefreshIntentForce:
			force = true
		case quotaRefreshIntentReconcileSources:
			reconcile = true
		case quotaRefreshIntentProbeOnFault:
			if at, found := faultProbes[intent.profileID]; found {
				faultProbes[intent.profileID] = max(at, intent.failedAtEpochSeconds)
			} else {
				faultProbes[intent.profileID] = intent.failedAtEpochSeconds
			}
		case quotaRefreshIntentProbeProfiles:
			for _, request := range intent.requests {
				probes = append(probes, struct {
					V0 accounts.QuotaRefreshRequest
					V1 bool
				}{request, intent.forced})
			}
		}
	}
	if force {
		p.Sync(true)
	} else if reconcile {
		quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
	}
	p.probeOnFault(faultProbes)
	if len(probes) > 0 {
		p.probeProfiles(probes)
	}
}

func (p *policy) probeOnFault(probes map[string]uint64) {
	reports := p.reports.Lock()
	defer p.reports.Unlock()
	if scheduleFaultProbes(&p.batch, p.pendingFaultProbes, &p.nextForcedProbe, *reports, probes, core.EpochSeconds()) {
		p.profilesTx.SendReplace(p.batch.clone())
	}
}

// One-off probes: a plain one names a profile the asker wants read once
// (a `mj quota --with-disabled` read of a disabled profile), and its
// publication stays until the profile's identity changes. A forced one is
// a person asking to refresh that row now: it probes even a fresh
// in-batch report, and re-probes an extra it already answered.
func (p *policy) probeProfiles(requests []struct {
	V0 accounts.QuotaRefreshRequest
	V1 bool
}) {
	for _, item := range requests {
		request, force := item.V0, item.V1
		if force {
			// A new sequence per request, retained in the batch: the
			// poller answers every sequence it has not seen, however many
			// publishes the watch channel coalesced in between.
			p.nextForcedProbe++
			if p.batch.ForcedProbes == nil {
				p.batch.ForcedProbes = map[string]uint64{}
			}
			p.batch.ForcedProbes[request.ProfileID] = p.nextForcedProbe
		}
		if slices.ContainsFunc(p.batch.Profiles, func(current accounts.QuotaRefreshRequest) bool {
			return current.ProfileID == request.ProfileID
		}) {
			continue
		}
		if index := slices.IndexFunc(p.batch.Extra, func(current accounts.QuotaRefreshRequest) bool {
			return current.ProfileID == request.ProfileID
		}); index >= 0 {
			p.batch.Extra[index] = request
		} else {
			p.batch.Extra = append(p.batch.Extra, request)
		}
	}
	p.batch.Generation = saturatingAddUint64(p.batch.Generation, 1)
	p.profilesTx.SendReplace(p.batch.clone())
	p.reconcilePublications(slices.Clone(p.batch.Profiles))
}

func (p *policy) StartQuotaSourceScan() (core.Config, bool) {
	config := withOwner(p.state, func(owner *runtimeStateOwner) core.Config {
		return owner.controller().Config
	})
	if quotaSourceScanStart(&p.quotaSources, config) == nil {
		return core.Config{}, false
	}
	return config, true
}

func (p *policy) QuotaSourceTaskStarted(task uint64) {
	quotaSourceScanTaskStarted(&p.quotaSources, task)
}

func (p *policy) IsQuotaSourceTask(task uint64) bool {
	return policyQuotaSourceScanRunning(p.quotaSources, task)
}

func (p *policy) QuotaSourcesFinished(task uint64, result async.Result[[]accounts.QuotaRefreshRequest]) {
	if result.Err != nil {
		slog.Warn("quota source scan task failed", "error", result.Err)
	}
	currentConfig := withOwner(p.state, func(owner *runtimeStateOwner) core.Config {
		return owner.controller().Config
	})
	intent, obsolete, found := quotaSourceScanFinish(&p.quotaSources, task, &currentConfig)
	if !found {
		return
	}
	if obsolete {
		slog.Debug("discarding obsolete quota source scan and reconciling current sources")
		return
	}
	if result.Err == nil {
		p.applySourceScan(intent, result.Value)
	}
}

func (p *policy) applySourceScan(intent quotaRefreshIntent, requests []accounts.QuotaRefreshRequest) {
	if _, force := intent.(quotaRefreshIntentForce); force {
		p.batch.Generation = saturatingAddUint64(p.batch.Generation, 1)
		p.batch.Profiles = requests
		p.batch.Refresh = true
		p.profilesTx.SendReplace(p.batch.clone())
		p.batch.Refresh = false
	} else {
		replaceSourceRequests(&p.batch, p.profilesTx, slices.Clone(requests))
	}
	p.reconcilePublications(slices.Clone(p.batch.Profiles))
}

func (p *policy) reconcilePublications(requests []accounts.QuotaRefreshRequest) {
	desired := map[string]string{}
	for _, group := range [][]accounts.QuotaRefreshRequest{requests, p.batch.Grants, p.batch.Extra} {
		for _, request := range group {
			desired[request.ProfileID] = request.CacheIdentity()
		}
	}
	var replaced []string
	changed := func() []string {
		reports := p.reports.Lock()
		defer p.reports.Unlock()
		// An identity this policy already held and now drops or replaces
		// ends that login's in-band readings for the profile. A profile it
		// has not held yet (every profile on the first scan after startup)
		// keeps them: nothing says its login changed. A profile repointed
		// while no daemon ran is therefore first held after the change and
		// keeps its catch-up readings, a stated limitation of attributing
		// by profile name.
		for id, publication := range *reports {
			if identity, wanted := desired[id]; !wanted || identity != publication.CacheIdentity {
				replaced = append(replaced, id)
			}
		}
		changed := reconcileQuotaPublications(reports, desired)
		// A restart can fail its first probe before the poller republishes
		// the stored reading. Seed the last good report now, including one
		// that is already old enough to probe again.
		if store.DatabaseWriterInstalled() {
			for _, id := range changed {
				publication, found := (*reports)[id]
				if !found || publication.LastGood != nil {
					continue
				}
				cached, err := store.LoadQuotaCache(publication.CacheIdentity)
				switch {
				case err != nil:
					slog.Warn("could not seed the last good quota reading", "profile_id", id, "error", err)
				case cached != nil && cached.Error == nil:
					publication.LastGood = cached
					(*reports)[id] = publication
				}
			}
		}
		// ReconcileSources must wake readers even when the source reverted
		// to an identity whose report is still reusable.
		p.publishReports(*reports, replaced)
		return changed
	}()
	for _, id := range changed {
		delete(p.pendingFaultProbes, id)
	}
	for id := range p.pendingFaultProbes {
		if _, wanted := desired[id]; !wanted {
			delete(p.pendingFaultProbes, id)
		}
	}
	if len(changed) > 0 {
		health := accounts.ProfileHealthShared()
		health.Lock()
		for _, id := range changed {
			health.Health.ForgetQuota(id)
		}
		health.Unlock()
	}
	for id := range p.probing {
		if _, wanted := desired[id]; !wanted {
			delete(p.probing, id)
		}
	}
	p.publishQuotas()
}

// Tell every attached surface what the daemon knows about quota.
func (p *policy) publishQuotas() {
	reports := func() accounts.QuotaReportMap {
		held := p.reports.Lock()
		defer p.reports.Unlock()
		return maps.Clone(*held)
	}()
	// The installed profile decides which Antigravity pools people see.
	config := withOwner(p.state, func(owner *runtimeStateOwner) core.Config {
		return owner.controller().Config
	})
	surfaced := surfaceQuotaReports(reports, &config)
	stamps := activeProjectionStamps(reports, &config)
	p.state.publishQuotasWithStamps(wiretypes.QuotaSnapshot{
		Reports: surfaced,
		// Filled under `RuntimeState::quota` lock inside `publish_quotas_with_stamps`.
		QuotaProjections:   nil,
		PreferredProfiles:  map[string]struct{}{},
		Probing:            maps.Clone(p.probing),
		Cycles:             p.cycles,
		ReserveSolverError: nil,
	}, stamps)
}

func (p *policy) Observe(id string, observation *sessionruntime.DelegationObservation) {
	session, found := p.state.SessionRecord(id)
	if !found {
		return
	}
	scheduleObservedCredentialSyncs(&p.signals, &p.credentials.Handle, p.rejected, id, session.LastProfile, observation)
	if session.HarnessKind != core.HarnessKindClaude || observation.Outcome == nil || observation.Outcome.Diagnostic == nil {
		return
	}
	diagnostic := observation.Outcome.Diagnostic
	if !core.TurnDiagnosticReportsAuthFailure(diagnostic) || diagnostic.LoginFingerprint == nil {
		return
	}
	if p.batch.RejectedLogins == nil {
		p.batch.RejectedLogins = map[string]map[string]struct{}{}
	}
	logins := p.batch.RejectedLogins[session.LastProfile]
	if logins == nil {
		logins = map[string]struct{}{}
		p.batch.RejectedLogins[session.LastProfile] = logins
	}
	if _, present := logins[*diagnostic.LoginFingerprint]; present {
		return
	}
	logins[*diagnostic.LoginFingerprint] = struct{}{}
	// Use the failed turn's token identity, not the copy a later sync
	// happened to find. Another daemon may already have replaced it.
	p.profilesTx.SendReplace(p.batch.clone())
}

func (p *policy) Quota(update QuotaUpdate) {
	var checkPreferredExpiry *string
	switch update := update.(type) {
	case QuotaUpdateClaudeGrant:
		request := update.Request
		// A result belongs to the exact configured request and refusal
		// it started with. A newer failure must win over this completion.
		known := slices.ContainsFunc(p.batch.Profiles, func(current accounts.QuotaRefreshRequest) bool {
			return sameQuotaRequest(current, request)
		}) || slices.ContainsFunc(p.batch.Grants, func(current accounts.QuotaRefreshRequest) bool {
			return sameQuotaRequest(current, request)
		})
		if !known || !maps.Equal(p.batch.RejectedLogins[request.ProfileID], update.RejectedLogins) {
			return
		}
		notice := func() *string {
			reports := p.reports.Lock()
			defer p.reports.Unlock()
			publication, found := (*reports)[request.ProfileID]
			changed := found && publication.ObserveClaudeGrant(request.ProfileID, update.Check, len(update.RejectedLogins) > 0)
			if found {
				(*reports)[request.ProfileID] = publication
			}
			var notice *string
			if changed && publication.LoginError != nil {
				text := *publication.LoginError
				notice = &text
			}
			if changed {
				p.publishReports(*reports, nil)
			}
			return notice
		}()
		if notice != nil {
			p.state.pushNotice("", fmt.Sprintf("Profile %s: %s", request.ProfileID, *notice))
		}
		if update.LoginChanged {
			p.state.mailboxWake.wakeUnchecked()
		}
		if claudeGrantRequiresSync(update.Check, update.LoginChanged, len(update.RejectedLogins) > 0) {
			p.credentials.Handle.SyncProfileNow(request.ProfileID, nil)
			if _, held := p.batch.RejectedLogins[request.ProfileID]; held {
				delete(p.batch.RejectedLogins, request.ProfileID)
				p.profilesTx.SendReplace(p.batch.clone())
			}
		}
	case QuotaUpdateRefreshing:
		for _, id := range update.ProfileIDs {
			p.probing[id] = struct{}{}
		}
	case QuotaUpdateReport:
		outcome := update.Value
		profileID := outcome.Report.ProfileID
		// Every check the poller starts ends in a report, so a report
		// ends the probing mark, accepted or not.
		delete(p.probing, profileID)
		// A login the check rotated is in the profile's home whether
		// or not its reading still applies.
		if outcome.CredentialsChanged {
			p.state.mailboxWake.wakeUnchecked()
			p.credentials.Handle.SyncProfileNow(profileID, nil)
		}
		accepted := func() bool {
			reports := p.reports.Lock()
			defer p.reports.Unlock()
			accepted := publishQuotaOutcome(reports, &outcome)
			if accepted {
				p.publishReports(*reports, nil)
			}
			return accepted
		}()
		if !accepted {
			slog.Debug("discarding quota result for an obsolete profile identity", "profile_id", profileID)
		} else {
			settleFaultProbes(p.pendingFaultProbes, p.probing, QuotaUpdateReport{Value: outcome})
			if outcome.Report.Error == nil {
				if p.state.quotaTelemetry.IsPreferred(profileID) {
					id := profileID
					checkPreferredExpiry = &id
				}
				// A usage-priced profile has no allowance to run out of.
				windows := []wiretypes.QuotaWindow{}
				if !outcome.Report.IsUsagePriced() {
					windows = slices.Clone(outcome.Report.Windows)
				}
				health := accounts.ProfileHealthShared()
				health.Lock()
				health.Health.ObserveQuota(profileID, windows, time.Now())
				health.Unlock()
			}
		}
	case QuotaUpdateFinished:
		// Reports end probing, so a finished cycle only counts (#1595).
		settleFaultProbes(p.pendingFaultProbes, p.probing, update)
		p.cycles++
	}
	p.publishQuotas()
	if checkPreferredExpiry != nil && p.state.surfacedWeeklyAtFloor(*checkPreferredExpiry) {
		profileID := *checkPreferredExpiry
		if store.DatabaseWriterInstalled() {
			state := p.state
			core.SpawnBlocking(func() struct{} {
				if _, err := state.expirePreferredProfileSync(profileID); err != nil {
					slog.Warn("could not expire preferred quota profile", "profile_id", profileID, "error", err)
				}
				return struct{}{}
			})
		} else if _, err := p.state.expirePreferredProfileSync(profileID); err != nil {
			slog.Warn("could not expire preferred quota profile", "profile_id", profileID, "error", err)
		}
	}
}

// Keep the poller told which disabled Claude profiles still have live
// session copies, read from the published credential sync targets.
func (p *policy) syncGrantOnlyProfiles() {
	live := map[string]struct{}{}
	for _, target := range p.state.credentialTargets.Borrow() {
		if target.Harness == core.HarnessKindClaude {
			live[target.ProfileID] = struct{}{}
		}
	}
	if len(live) == 0 && len(p.batch.Grants) == 0 {
		return
	}
	grants := withOwner(p.state, func(owner *runtimeStateOwner) []accounts.QuotaRefreshRequest {
		return ClaudeGrantOnlyRequests(&owner.controller().Config, live)
	})
	if !quotaRequestsEqual(grants, p.batch.Grants) {
		p.batch.Grants = grants
		p.profilesTx.SendReplace(p.batch.clone())
		p.reconcilePublications(slices.Clone(p.batch.Profiles))
	}
}

func (p *policy) Tick() {
	p.syncGrantOnlyProfiles()
	ScheduleDueCredentialSyncs(&p.signals, &p.credentials.Handle, p.rejected, time.Now())
	sessions := p.state.sessionRecords()
	func() {
		logins := p.rejected.Lock()
		defer p.rejected.Unlock()
		logins.RetainFailures(func(id string) bool {
			record, found := sessions.Get(id)
			return found && record.State != core.SessionStateDestroyedWithDataLoss
		})
	}()
	for {
		result, ok, _ := p.credentials.Results.TryRecv()
		if !ok {
			break
		}
		LogCredentialSyncActions(&result)
		if result.CredentialSessions() > 0 {
			if _, rejected := p.batch.RejectedLogins[result.ProfileID]; rejected {
				// A manual login or another daemon's renewal reached a copy.
				// Recheck now so a resolved refusal is not shown for an interval.
				p.profilesTx.SendReplace(p.batch.clone())
			}
		}
		profile, configured := withOwner2(p.state, func(owner *runtimeStateOwner) (core.HarnessProfile, bool) {
			held, found := owner.controller().Config.Profiles[result.ProfileID]
			return held, found
		})
		var profilePointer *core.HarnessProfile
		if configured {
			profilePointer = &profile
		}
		verdict := func() core.LoginFailureVerdict {
			logins := p.rejected.Lock()
			defer p.rejected.Unlock()
			return logins.Conclude(&result, profilePointer)
		}()
		notice, noticed := withOwner2(p.state, func(owner *runtimeStateOwner) (CredentialNotice, bool) {
			return p.notices.LeveledNotice(&result, &owner.controller().State, verdict)
		})
		if noticed {
			if notice.Routine {
				slog.Info("credential synchronization notice", "notice", notice.Text)
			} else {
				slog.Warn("credential synchronization notice", "notice", notice.Text)
			}
			p.state.pushNotice("", notice.Text)
		}
	}
}

func claudeGrantRequiresSync(check accounts.ClaudeGrantCheck, loginChanged bool, hasRejectedLogins bool) bool {
	_, renewed := check.(accounts.ClaudeGrantCheckRenewed)
	waiting, isWaiting := check.(accounts.ClaudeGrantCheckWaiting)
	return renewed || loginChanged || (hasRejectedLogins && isWaiting && waiting.DueAtMs != nil)
}

func scheduleObservedCredentialSyncs(signals *CredentialSyncSignalTracker, credentials *core.CredentialSyncHandle, rejected *sessionruntime.DeliveryRegistry, id string, profile string, observation *sessionruntime.DelegationObservation) {
	var completed *uint64
	if observation.Outcome != nil {
		ordinal := observation.Outcome.CompletedOrdinal
		completed = &ordinal
	}
	if completed != nil {
		logins := rejected.Lock()
		logins.Supersede(id, *completed)
		rejected.Unlock()
	}
	// A later signal can advance the signal tracker's ordinal past this turn.
	// The completed turn still owns a decision before it can be reported.
	if observation.Outcome != nil {
		if cause := core.CredentialSyncCauseForFailedTurn(id, observation.Outcome); cause != nil {
			logins := rejected.Lock()
			if !logins.WasAccepted(id, cause.Ordinal) {
				sent := *cause
				if credentials.SyncProfileNow(profile, &sent) {
					logins.Accept(profile, cause)
				}
			}
			rejected.Unlock()
		}
	}
	if signal := observation.CredentialSignal; signal != nil && (completed == nil || *completed <= signal.Ordinal) {
		auth := signal.Reason == core.CredentialSyncReasonAuthenticationFailure
		observe := !auth
		if auth {
			logins := rejected.Lock()
			observe = !logins.WasAccepted(id, signal.Ordinal)
			rejected.Unlock()
		}
		if observe {
			signals.Observe(id, profile, *signal)
			if auth {
				ScheduleDueCredentialSyncs(signals, credentials, rejected, time.Now())
			}
		}
	}
}

func replaceSourceRequests(batch *QuotaRefreshBatch, profiles *async.WatchSender[QuotaRefreshBatch], requests []accounts.QuotaRefreshRequest) bool {
	if quotaRequestsEqual(requests, batch.Profiles) {
		return false
	}
	batch.Generation = saturatingAddUint64(batch.Generation, 1)
	batch.Profiles = requests
	batch.Refresh = false
	profiles.SendReplace(batch.clone())
	return true
}

func publishQuotaOutcome(reports *accounts.QuotaReportMap, outcome *accounts.QuotaRefreshOutcome) bool {
	publication, found := (*reports)[outcome.Report.ProfileID]
	if !found {
		return false
	}
	if publication.CacheIdentity != outcome.CacheIdentity {
		return false
	}
	report := cloneProfileQuota(outcome.Report)
	publication.Report = &report
	if outcome.Report.Error == nil {
		good := cloneProfileQuota(outcome.Report)
		publication.LastGood = &good
	}
	(*reports)[outcome.Report.ProfileID] = publication
	return true
}

// cloneProfileQuota is `ProfileQuota::clone`: the windows are the only part a
// holder could change in place.
func cloneProfileQuota(report wiretypes.ProfileQuota) wiretypes.ProfileQuota {
	report.Windows = slices.Clone(report.Windows)
	return report
}

func reconcileQuotaPublications(reports *accounts.QuotaReportMap, desired map[string]string) []string {
	// A BTreeMap walks its keys in order.
	changed := []string{}
	for _, id := range slices.Sorted(maps.Keys(*reports)) {
		if _, wanted := desired[id]; !wanted {
			changed = append(changed, id)
			delete(*reports, id)
		}
	}
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		identity := desired[id]
		if old, held := (*reports)[id]; !held || old.CacheIdentity != identity {
			(*reports)[id] = accounts.QuotaReportPublication{
				LoginError:    nil,
				CacheIdentity: identity,
				LastGood:      nil,
				Report:        nil,
			}
			changed = append(changed, id)
		}
	}
	return changed
}

// What people see of each report. An Antigravity profile shows only the
// pools the installed profile uses; the stored report keeps every pool for
// selection and quota recovery.
// Active surfaced report eligible for burn-rate projection. Shared by
// telemetry refresh and `Policy::publish_quotas` so forecast stamps and
// Antigravity pool filters always match the exact reading displayed beside them.
func activeProjectionReport(id string, publication *accounts.QuotaReportPublication, config *core.Config) (wiretypes.ProfileQuota, bool) {
	report := publication.EffectiveReport(id)
	if report == nil {
		return wiretypes.ProfileQuota{}, false
	}
	if len(report.Windows) == 0 || (report.Error != nil && report.RateLimitedUntilEpochSeconds == nil) {
		return wiretypes.ProfileQuota{}, false
	}
	surfaced := accounts.SurfaceQuotaReport(report)
	if profile, err := config.NamedProfile(id); err == nil {
		surfaced.RetainAntigravityPools(profile.AntigravityPools())
	}
	if len(surfaced.Windows) == 0 {
		return wiretypes.ProfileQuota{}, false
	}
	return surfaced, true
}

func activeProjectionStamps(reports accounts.QuotaReportMap, config *core.Config) map[string]struct {
	V0 string
	V1 uint64
} {
	stamps := map[string]struct {
		V0 string
		V1 uint64
	}{}
	for id, publication := range reports {
		active, found := activeProjectionReport(id, &publication, config)
		if !found {
			continue
		}
		stamps[id] = struct {
			V0 string
			V1 uint64
		}{publication.CacheIdentity, active.RefreshedAtEpochSeconds}
	}
	return stamps
}

func surfaceQuotaReports(reports accounts.QuotaReportMap, config *core.Config) map[string]wiretypes.ProfileQuota {
	surfaced := map[string]wiretypes.ProfileQuota{}
	for id, publication := range reports {
		report := publication.EffectiveReport(id)
		if report == nil {
			continue
		}
		visible := accounts.SurfaceQuotaReport(report)
		if profile, err := config.NamedProfile(id); err == nil {
			visible.RetainAntigravityPools(profile.AntigravityPools())
		}
		surfaced[id] = visible
	}
	return surfaced
}
