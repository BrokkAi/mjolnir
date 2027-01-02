// Port of mj-daemon/src/daemon/delegation/policy.rs.

// Backend inputs are maintained independently of any control surface.

package daemon

import (
	"context"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type services struct {
	Backend *ApiBackend
	// quotaRefresherStopped closes once the quota refresher has ended, which
	// the delegation coordinator asks of it when it ends itself. The daemon
	// does not wait for it: a check can take a minute, restarts under the
	// next daemon, and holds no handoff admission. A test waits, because
	// its process goes on to remove the profile homes the checks write to.
	quotaRefresherStopped <-chan struct{}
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
	// The one login watcher waits for an applied scan before sending again.
	loginScanDone chan struct{}
	// The first wait before a failed quota source scan runs again.
	sourceRetryBase time.Duration
	catalogConfig   *core.Config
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
	// The sessions blocked on each profile's expired login, as the failover
	// owner last reported them.
	blockedSessions map[string][]string
	// Sequence of the last named forced probe published in the batch.
	nextForcedProbe uint64
	// Profiles named for a one-off probe that the next source scan admits,
	// each with whether the asker forced it.
	probeAsks map[string]bool
	// The grant requests the last applied source scan built; the batch's
	// Grants are those whose sessions are live.
	grantSources []accounts.QuotaRefreshRequest
}

// quotaSources is what a source scan builds from one configuration: the
// requests of the enabled profiles, of the disabled ones whose session
// copies need a renewed grant, and of the disabled ones named for a one-off
// probe.
type quotaSources struct {
	profiles []accounts.QuotaRefreshRequest
	grants   []accounts.QuotaRefreshRequest
	extra    []accounts.QuotaRefreshRequest
}

// quotaSourceScan is Rust's `QuotaSourceScan`; its default is `Idle`, which a
// nil value stands for as well. It alone decides when a scan runs, including
// the retry of one that failed (#2704).
//
//sumtype:decl
type quotaSourceScan interface{ isQuotaSourceScan() }

type quotaSourceScanIdle struct{}

type quotaSourceScanQueued struct {
	value quotaRefreshIntent
}

type quotaSourceScanRunning struct {
	task   *uint64
	config *core.Config
	// The one-off probe asks taken when the scan started, each with whether
	// the asker forced it: the only asks it answers. An ask that arrives
	// later waits for the next scan, which reads the profile after it.
	asks   map[string]bool
	intent quotaRefreshIntent
	// The requests that arrived while the scan ran, nil for none.
	successor quotaRefreshIntent
	// The scans that failed before this one, since the last that worked.
	failures uint32
}

// quotaSourceScanRetrying holds a scan that failed until its retry is due. A
// person's refresh or a changed configuration starts it at once; any other
// request waits with it, so a quota read that asks again and again cannot
// turn a failing scan into a loop.
type quotaSourceScanRetrying struct {
	value    quotaRefreshIntent
	config   *core.Config
	at       time.Time
	failures uint32
}

func (quotaSourceScanIdle) isQuotaSourceScan()     {}
func (quotaSourceScanQueued) isQuotaSourceScan()   {}
func (quotaSourceScanRunning) isQuotaSourceScan()  {}
func (quotaSourceScanRetrying) isQuotaSourceScan() {}

// The first retry of a failed scan waits as long as the first retry of a
// child's completion (completionRetryBase), and each further failure doubles
// the wait.
const quotaSourceRetryBase = time.Second

// The wait stops growing at the interval of the poller's checks, the only
// reader of the profile list the scan makes.
const quotaSourceRetryCap = accounts.QuotaRefreshInterval

// Rust: `QuotaSourceScan::request`.
func quotaSourceScanRequest(self *quotaSourceScan, intent quotaRefreshIntent) {
	switch scan := (*self).(type) {
	case nil, quotaSourceScanIdle:
		*self = quotaSourceScanQueued{value: intent}
	case quotaSourceScanQueued:
		*self = quotaSourceScanQueued{value: coalesceIntent(scan.value, intent)}
	case quotaSourceScanRunning:
		scan.successor = coalesceIntent(scan.successor, intent)
		*self = scan
	case quotaSourceScanRetrying:
		scan.value = coalesceIntent(scan.value, intent)
		*self = scan
	}
}

// Rust: `QuotaSourceScan::start`. A nil result is `None`. A failed scan
// starts again once its retry is due, when a person asks for a refresh, or
// when the configuration it read has changed.
func quotaSourceScanStart(self *quotaSourceScan, config core.Config, asks map[string]bool, now time.Time) quotaRefreshIntent {
	var intent quotaRefreshIntent
	var failures uint32
	switch scan := (*self).(type) {
	case quotaSourceScanQueued:
		intent = scan.value
	case quotaSourceScanRetrying:
		_, force := scan.value.(quotaRefreshIntentForce)
		if !force && now.Before(scan.at) && configsEqual(scan.config, &config) {
			return nil
		}
		intent, failures = scan.value, scan.failures
	default:
		return nil
	}
	*self = quotaSourceScanRunning{task: nil, config: &config, asks: asks, intent: intent, successor: nil, failures: failures}
	return intent
}

// quotaSourceScanAsks is the one-off probe asks of the running scan `task`.
func quotaSourceScanAsks(self quotaSourceScan, task uint64) map[string]bool {
	scan, ok := self.(quotaSourceScanRunning)
	if !ok || scan.task == nil || *scan.task != task {
		return nil
	}
	return scan.asks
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

// owed is what a rerun of the running scan owes: its own intent and every
// request that arrived while it ran.
func (scan quotaSourceScanRunning) owed() quotaRefreshIntent {
	if scan.successor == nil {
		return scan.intent
	}
	return coalesceIntent(scan.successor, scan.intent)
}

// Rust: `QuotaSourceScan::finish`, for a scan that worked. It answers the
// intent to apply or run next, whether that scan is obsolete (a rerun is
// owed), and whether `task` was the running scan at all (`None` is false).
func quotaSourceScanFinish(self *quotaSourceScan, task uint64, currentConfig *core.Config) (quotaRefreshIntent, bool, bool) {
	scan, ok := (*self).(quotaSourceScanRunning)
	if !ok || scan.task == nil || *scan.task != task {
		return nil, false, false
	}
	if configsEqual(scan.config, currentConfig) && scan.successor == nil {
		*self = quotaSourceScanIdle{}
		return scan.intent, false, true
	}
	next := scan.owed()
	*self = quotaSourceScanQueued{value: next}
	return next, true, true
}

// quotaSourceScanFail ends the running scan `task`, which failed, and holds
// the next one until its retry is due. It answers whether the caller must
// answer a person's refresh with the profiles the poller already has (#2661),
// how many scans have failed in a row, and whether `task` was the running
// scan at all.
//
// A changed configuration, or a person's refresh that arrived during the
// scan, starts the next scan at once and carries what the failed one owed.
// Otherwise the retry only reconciles the sources: the refresh the failed
// scan ran for is answered now.
func quotaSourceScanFail(self *quotaSourceScan, task uint64, currentConfig *core.Config, now time.Time, base time.Duration) (refresh bool, failures uint32, found bool) {
	scan, ok := (*self).(quotaSourceScanRunning)
	if !ok || scan.task == nil || *scan.task != task {
		return false, 0, false
	}
	failures = min(scan.failures, math.MaxUint32-1) + 1
	_, forced := scan.successor.(quotaRefreshIntentForce)
	next := quotaRefreshIntent(quotaRefreshIntentReconcileSources{})
	if forced || !configsEqual(scan.config, currentConfig) {
		next = scan.owed()
	} else {
		_, refresh = scan.intent.(quotaRefreshIntentForce)
	}
	*self = quotaSourceScanRetrying{
		value:    next,
		config:   scan.config,
		at:       now.Add(core.BackoffDelay(base, quotaSourceRetryCap, failures)),
		failures: failures,
	}
	return refresh, failures, true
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
	catalog.SetNotice(func(message l10n.Message) {
		state.pushNoticeMsg("", message)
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
	profilesTx, quotaRx, quotaRefresherStopped := SpawnQuotaRefresher(loadQuotaPublication)
	credentials := sessionruntime.SpawnGuardedCredentialSyncCoordinator(stop, *manager, state, rejected)
	built := policy{
		Services:           services{Backend: backend, quotaRefresherStopped: quotaRefresherStopped},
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
		sourceRetryBase:    quotaSourceRetryBase,
		catalogConfig:      nil,
		probing:            map[string]struct{}{},
		pendingFaultProbes: map[string]struct{ V0, V1 uint64 }{},
		cycles:             0,
		credentials:        *credentials,
		signals:            CredentialSyncSignalTracker{},
		notices:            CredentialSyncNotices{},
		nextForcedProbe:    0,
		probeAsks:          map[string]bool{},
	}
	built.Sync(false)
	return built
}

// publishReports is `quotas_tx.send_replace(reports.clone())` with the
// catalog's copy: the caller holds the lock of `p.reports`.
func (p *policy) publishReports(reports accounts.QuotaReportMap, changed ...string) {
	p.publishReportsWithEvidence(reports, true, changed...)
}

// publishReportsWithEvidence is publishReports that tells the expired-login
// failover its evidence changed only when noteEvidence is set: a change of
// the blocked sessions alone is the failover's own report, not new evidence.
// Every accepted quota report must note evidence, changed or not: the
// failover's change and blocked waits end by it (daemon_continuation_login.go).
func (p *policy) publishReportsWithEvidence(reports accounts.QuotaReportMap, noteEvidence bool, changed ...string) {
	// The failover owner is the one writer of the blocked sessions; the
	// publications carry its last report whatever replaced them since.
	for id, publication := range reports {
		if publication.SetBlockedSessions(len(p.blockedSessions[id])) {
			reports[id] = publication
		}
	}
	p.quotasTx.SendReplace(maps.Clone(reports))
	p.catalogReports.Lock()
	previous := p.catalogReports.Reports
	p.catalogReports.Reports = maps.Clone(reports)
	p.catalogReports.Unlock()
	if noteEvidence {
		// An expired-login failover reads these publications.
		p.state.noteLoginEvidence()
	}

	// Sleeping children with queued mail depend on live account holds.
	// Only a change in verification status invalidates that evidence.
	for _, id := range changed {
		before, after := previous[id], reports[id]
		_, wasHeld := before.VerificationRefusalWords(id)
		_, held := after.VerificationRefusalWords(id)
		if wasHeld != held {
			p.state.mailboxWake.wakeUnchecked()
			break
		}
	}
}

// LoginBlocked takes in the failover owner's sessions blocked on a profile's
// expired login, and publishes the count. A profile's first blocked session
// of a confirmed expired login is told to the user once.
func (p *policy) LoginBlocked(update loginBlockedUpdate) {
	was := len(p.blockedSessions[update.profile])
	if len(update.sessions) == 0 {
		delete(p.blockedSessions, update.profile)
	} else {
		if p.blockedSessions == nil {
			p.blockedSessions = map[string][]string{}
		}
		p.blockedSessions[update.profile] = update.sessions
	}
	func() {
		reports := p.reports.Lock()
		defer p.reports.Unlock()
		publication, found := (*reports)[update.profile]
		p.publishReportsWithEvidence(*reports, false, update.profile)
		if found && was == 0 && len(update.sessions) > 0 && publication.ExpiredLogin() {
			p.state.pushNoticeMsg("", l10n.CountMsg(len(update.sessions),
				"Profile %s: its login expired and %d session is waiting, because no other profile can take it over. Run `%s` to sign in again.",
				"Profile %s: its login expired and %d sessions are waiting, because no other profile can take them over. Run `%s` to sign in again.",
				update.profile, len(update.sessions), core.MjCommand("login "+core.MjProfileOption(update.profile))))
		}
	}()
	// The count is part of the report every surface shows (EffectiveReport),
	// so the surfaces are told when it changes, not at the next quota cycle.
	if was != len(update.sessions) {
		p.publishQuotas()
	}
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
	probes := map[string]bool{}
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
			for _, id := range intent.profileIDs {
				probes[id] = probes[id] || intent.forced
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
//
// Every ask is answered by a source scan that starts after it, the only
// builder of requests: a request built from an older configuration or older
// files would otherwise become the profile's identity (#2766). An ask that
// arrives while a scan runs does not replace that scan, so asks that keep
// coming cannot starve it; the next scan starts once it ends.
func (p *policy) probeProfiles(probes map[string]bool) {
	mergeProbeAsks(p.probeAsks, probes)
	if _, running := p.quotaSources.(quotaSourceScanRunning); !running {
		quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
	}
}

// mergeProbeAsks adds asks to pending: a profile is forced if any of its
// asks was.
func mergeProbeAsks(pending map[string]bool, asks map[string]bool) {
	for id, forced := range asks {
		pending[id] = pending[id] || forced
	}
}

// stampForcedProbe gives a profile a new forced-probe sequence, retained in
// the batch: the poller answers every sequence it has not seen, however
// many publishes the watch channel coalesced in between.
func (p *policy) stampForcedProbe(id string) {
	p.nextForcedProbe++
	if p.batch.ForcedProbes == nil {
		p.batch.ForcedProbes = map[string]uint64{}
	}
	p.batch.ForcedProbes[id] = p.nextForcedProbe
}

// StartQuotaSourceScan starts the scan that is owed now, if any, with the
// configuration and the profiles named for one-off probes it builds
// requests for: the extras the batch holds and those asked about. The scan
// takes the pending asks, and asks that arrive while it runs wait for the
// next one. The delegation loop asks at every turn, and its tick makes a
// turn at least every 250 ms, which is when a retry that came due starts.
func (p *policy) StartQuotaSourceScan() (core.Config, []string, bool) {
	config := withOwner(p.state, func(owner *runtimeStateOwner) core.Config {
		return owner.controller().Config
	})
	asks := p.probeAsks
	if quotaSourceScanStart(&p.quotaSources, config, asks, time.Now()) == nil {
		return core.Config{}, nil, false
	}
	p.probeAsks = map[string]bool{}
	names := maps.Clone(asks)
	for _, request := range p.batch.Extra {
		names[request.ProfileID] = false
	}
	return config, slices.Sorted(maps.Keys(names)), true
}

func (p *policy) QuotaSourceTaskStarted(task uint64) {
	quotaSourceScanTaskStarted(&p.quotaSources, task)
}

func (p *policy) IsQuotaSourceTask(task uint64) bool {
	return policyQuotaSourceScanRunning(p.quotaSources, task)
}

func (p *policy) QuotaSourcesFinished(task uint64, result async.Result[quotaSources]) {
	currentConfig := withOwner(p.state, func(owner *runtimeStateOwner) core.Config {
		return owner.controller().Config
	})
	// A scan that is not applied leaves its asks to the next one.
	asks := quotaSourceScanAsks(p.quotaSources, task)
	if result.Err != nil {
		if p.quotaSourcesFailed(task, result.Err, &currentConfig) {
			mergeProbeAsks(p.probeAsks, asks)
		}
		return
	}
	intent, obsolete, found := quotaSourceScanFinish(&p.quotaSources, task, &currentConfig)
	if !found {
		return
	}
	if obsolete {
		mergeProbeAsks(p.probeAsks, asks)
		slog.Debug("discarding obsolete quota source scan and reconciling current sources")
		return
	}
	p.applySourceScan(intent, result.Value, asks)
	if p.loginScanDone != nil {
		close(p.loginScanDone)
		p.loginScanDone = nil
	}
	if len(p.probeAsks) > 0 {
		quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
	}
}

// Only a scan decides which profiles are checked, so a failed one changes
// neither them nor their reports. Publishing those would wake a quota read
// waiting for other sources, which would ask for another scan at once; the
// scan is retried after a backoff instead (#2704). A person's refresh still
// gets its cycle, for the profiles the poller already has (#2661). It
// reports whether `task` was the running scan.
func (p *policy) quotaSourcesFailed(task uint64, err error, currentConfig *core.Config) bool {
	refresh, failures, found := quotaSourceScanFail(&p.quotaSources, task, currentConfig, time.Now(), p.sourceRetryBase)
	if !found {
		return false
	}
	if failures == 1 {
		slog.Warn("quota source scan task failed; retrying with backoff", "error", err)
	} else {
		slog.Debug("quota source scan task failed again; retrying with backoff", "failures", failures, "error", err)
	}
	if refresh {
		p.refreshAll()
	}
	return true
}

// refreshAll asks the poller for one check of every profile in the batch.
func (p *policy) refreshAll() {
	p.batch.Generation = saturatingAddUint64(p.batch.Generation, 1)
	p.batch.RefreshSequence++
	p.profilesTx.SendReplace(p.batch.clone())
}

// applySourceScan installs what a scan of the current configuration built
// and answers the asks it started with. The scan builds a request for each
// disabled profile that is an extra or was asked about, so an extra stays,
// with the request just built, until its profile is enabled or deleted. An
// extra that is new or whose identity changed gets a forced-probe sequence,
// so the poller reads the current identity even when it once answered it;
// a held or scheduled one gets a sequence only when the asker forced it.
func (p *policy) applySourceScan(intent quotaRefreshIntent, sources quotaSources, asks map[string]bool) {
	// A scan that could not read a login has no evidence of a switch.
	// Preserve the last identity even across enabled/extra transitions.
	for _, requests := range [][]accounts.QuotaRefreshRequest{sources.profiles, sources.extra, sources.grants} {
		for i := range requests {
			requests[i].KeepLoginOnReadError(p.batch.Profiles, p.batch.Extra, p.grantSources)
		}
	}
	stamped := false
	for _, request := range sources.extra {
		held := slices.ContainsFunc(p.batch.Extra, func(current accounts.QuotaRefreshRequest) bool {
			return current.ProfileID == request.ProfileID && current.CacheIdentity() == request.CacheIdentity()
		})
		if asks[request.ProfileID] || !held {
			p.stampForcedProbe(request.ProfileID)
			stamped = true
		}
	}
	for _, request := range sources.profiles {
		if asks[request.ProfileID] {
			p.stampForcedProbe(request.ProfileID)
			stamped = true
		}
	}
	p.grantSources = sources.grants
	grants := p.liveGrants()
	if _, force := intent.(quotaRefreshIntentForce); force {
		p.batch.Profiles, p.batch.Grants, p.batch.Extra = sources.profiles, grants, sources.extra
		p.refreshAll()
	} else {
		replaceSourceRequests(&p.batch, p.profilesTx, sources.profiles, grants, sources.extra, stamped)
	}
	p.reconcilePublications()
}

// reconcilePublications gives each listed profile a publication with the
// identity of its request. One scan built every request from one
// configuration, so a profile listed in two groups has one identity; a grant
// request names the publication only when the poller does not check the
// profile, and then carries just the login error.
func (p *policy) reconcilePublications() {
	desired := map[string]string{}
	for _, group := range [][]accounts.QuotaRefreshRequest{p.batch.Grants, p.batch.Profiles, p.batch.Extra} {
		for _, request := range group {
			desired[request.ProfileID] = request.CacheIdentity()
		}
	}
	changed := func() []string {
		reports := p.reports.Lock()
		defer p.reports.Unlock()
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
				if err := restoreQuotaPublication(&publication); err != nil {
					slog.Warn("could not seed the last good quota reading", "profile_id", id, "error", err)
					continue
				}
				(*reports)[id] = publication
			}
		}
		// ReconcileSources must wake readers even when the source reverted
		// to an identity whose report is still reusable.
		p.publishReports(*reports, changed...)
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
	if !session.HarnessKind.CopiesOmitRefreshToken() || observation.Outcome == nil || observation.Outcome.Diagnostic == nil {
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

func (p *policy) credentialsChanged() {
	// A profile's stored login changed (a renewal, a login adopted from a
	// session): an expired-login failover that refused it as a destination
	// reads it again.
	p.state.noteLoginEvidence()
	if p.catalog != nil {
		p.catalog.CredentialsChanged()
	}
}

func (p *policy) Quota(update QuotaUpdate) {
	var checkPreferredExpiry *string
	switch update := update.(type) {
	case QuotaUpdateLocalLoginChanged:
		if p.batch.checksIdentity(update.ProfileID, update.CacheIdentity) {
			p.loginScanDone = update.reconciled
			quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
		} else if update.reconciled != nil {
			close(update.reconciled)
		}
		return
	case QuotaUpdateGrant:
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
		// The batch keeps an edited profile's old request until a scan
		// applies the edit, but delivery already reads the configured home.
		// A check of another login says nothing about the delivered one or
		// its refusal (#2933).
		delivered := withOwner(p.state, func(owner *runtimeStateOwner) bool {
			profile, found := owner.controller().Config.Profiles[request.ProfileID]
			return found && profile.Kind == request.Harness && profile.Home == request.SourceHome
		})
		if !delivered {
			return
		}
		notice := func() *string {
			reports := p.reports.Lock()
			defer p.reports.Unlock()
			publication, found := (*reports)[request.ProfileID]
			changed := found && publication.ObserveGrant(request.ProfileID, request.Harness, update.Check, update.RejectedLogins)
			if found {
				(*reports)[request.ProfileID] = publication
			}
			var notice *string
			if changed && publication.LoginError != nil {
				text := *publication.LoginError
				notice = &text
			}
			if changed {
				p.publishReports(*reports)
			}
			return notice
		}()
		if notice != nil {
			p.state.pushNoticef("", "Profile %s: %s", request.ProfileID, *notice)
		}
		if update.LoginChanged {
			p.state.mailboxWake.wakeUnchecked()
		}
		if grantRequiresSync(update.Check, update.LoginChanged, len(update.RejectedLogins) > 0) {
			p.credentialsChanged()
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
			p.credentialsChanged()
			p.credentials.Handle.SyncProfileNow(profileID, nil)
		}
		if outcome.SourceChanged {
			// The poller records an unsuccessful attempt for its cadence.
			// Force the named probe after a fresh scan even if the file
			// reverts to its original login before the scan runs.
			if p.batch.checksIdentity(profileID, outcome.CacheIdentity) {
				// Supersede any scan already reading the old batch. Otherwise
				// it could admit the replacement and start its probe before
				// the following scan delivers this same retry.
				p.probeAsks[profileID] = true
				quotaSourceScanRequest(&p.quotaSources, quotaRefreshIntentReconcileSources{})
			}
			break
		}
		accepted := func() bool {
			reports := p.reports.Lock()
			defer p.reports.Unlock()
			accepted := publishQuotaOutcome(reports, &outcome)
			if accepted {
				p.publishReports(*reports, profileID)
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

// liveGrants is the scanned grant requests of the profiles with live session
// copies, read from the credential sync's published targets (the one owner
// of which sessions hold which profile's copy).
func (p *policy) liveGrants() []accounts.QuotaRefreshRequest {
	targets := p.state.credentialTargets.Borrow()
	grants := []accounts.QuotaRefreshRequest{}
	for _, request := range p.grantSources {
		live := slices.ContainsFunc(targets, func(target core.CredentialSyncTarget) bool {
			return target.ProfileID == request.ProfileID && target.Harness == request.Harness
		})
		if core.NeedsGrantTask(request.Harness, false, live) {
			grants = append(grants, request)
		}
	}
	return grants
}

// Keep the poller told which disabled Claude profiles still have live
// session copies. Only the requests change with a scan.
func (p *policy) syncGrantOnlyProfiles() {
	if grants := p.liveGrants(); !quotaRequestsEqual(grants, p.batch.Grants) {
		p.batch.Grants = grants
		p.profilesTx.SendReplace(p.batch.clone())
		p.reconcilePublications()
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
			p.credentialsChanged()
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
				slog.Info("credential synchronization notice", "notice", notice.Text())
			} else {
				slog.Warn("credential synchronization notice", "notice", notice.Text())
			}
			p.state.pushNoticeMsg("", notice.Words)
		}
	}
}

func grantRequiresSync(check accounts.GrantCheck, loginChanged bool, hasRejectedLogins bool) bool {
	_, renewed := check.(accounts.GrantCheckRenewed)
	waiting, isWaiting := check.(accounts.GrantCheckWaiting)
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

// replaceSourceRequests publishes a scan's requests when they, or the
// forced-probe sequences, changed.
func replaceSourceRequests(batch *QuotaRefreshBatch, publisher *async.WatchSender[QuotaRefreshBatch], profiles, grants, extra []accounts.QuotaRefreshRequest, stamped bool) bool {
	if !stamped && quotaRequestsEqual(profiles, batch.Profiles) && quotaRequestsEqual(grants, batch.Grants) && quotaRequestsEqual(extra, batch.Extra) {
		return false
	}
	batch.Generation = saturatingAddUint64(batch.Generation, 1)
	batch.Profiles = profiles
	batch.Grants = grants
	batch.Extra = extra
	publisher.SendReplace(batch.clone())
	return true
}

// restoreQuotaPublication gives a new publication what the store kept for its
// identity: the last good reading, or the refusal of an account that still
// waits for verification.
func restoreQuotaPublication(publication *accounts.QuotaReportPublication) error {
	cached, err := store.LoadQuotaPublication(publication.CacheIdentity)
	switch {
	case err != nil:
		return err
	case cached == nil:
	case cached.AccountVerificationURL != nil:
		publication.Report = cached
	case cached.Error == nil:
		publication.LastGood = cached
	}
	return nil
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
	// Only a successful check shows that the account was verified. One that
	// failed for another reason, such as a timeout, does not.
	if report.ConflictsWithAccount(publication.Report) || report.ConflictsWithAccount(publication.LastGood) {
		publication.LastGood = nil
	} else if report.Error != nil && report.AccountVerificationURL == nil && publication.Report != nil {
		report.AccountVerificationURL = publication.Report.AccountVerificationURL
		// Keep the refusal's owner through an anonymous failure.
		if report.AccountVerificationURL != nil && (report.AccountIdentityHash == nil || *report.AccountIdentityHash == "") {
			report.AccountIdentityHash = publication.Report.AccountIdentityHash
			report.BorrowedAccountIdentityHash = publication.Report.BorrowedAccountIdentityHash
		}
	}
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
