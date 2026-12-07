// Port of mj-daemon/src/daemon/delegation/policy.rs.

// Backend inputs are maintained independently of any control surface.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type services struct {
	Backend *ApiBackend
	refresh *core.Unbounded[quotaRefreshIntent]
}

func (s *services) refreshQuotas() {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Services::refresh_quotas")
}

type policy struct {
	Services          services
	state             *RuntimeState
	QuotaSourceReader quotaSourceReader
	catalog           *profilecatalog.ProfileCatalog
	reports           *controller.Mutex[accounts.QuotaReportMap]
	rejected          *controller.Mutex[core.RejectedLogins]
	quotasTx          *sessionruntime.WatchSender[accounts.QuotaReportMap]
	profilesTx        *sessionruntime.WatchSender[QuotaRefreshBatch]
	QuotaRx           *sessionruntime.MpscReceiver[QuotaUpdate]
	RefreshRx         *core.Unbounded[quotaRefreshIntent]
	batch             QuotaRefreshBatch
	quotaSources      quotaSourceScan
	catalogConfig     *core.Config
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
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs QuotaSourceScan::request")
}

// Rust: `QuotaSourceScan::start`.
func quotaSourceScanStart(self *quotaSourceScan, config core.Config) quotaRefreshIntent {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs QuotaSourceScan::start")
}

// Rust: `QuotaSourceScan::task_started`.
func quotaSourceScanTaskStarted(self *quotaSourceScan, task uint64) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs QuotaSourceScan::task_started")
}

// Rust: `QuotaSourceScan::running`.
func policyQuotaSourceScanRunning(self quotaSourceScan, task uint64) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs QuotaSourceScan::running")
}

// Rust: `QuotaSourceScan::finish`.
func quotaSourceScanFinish(self *quotaSourceScan, task uint64, currentConfig *core.Config) (quotaRefreshIntent, bool, bool) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs QuotaSourceScan::finish")
}

func coalesceIntent(left quotaRefreshIntent, right quotaRefreshIntent) quotaRefreshIntent {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs coalesce_intent")
}

func settleFaultProbes(pending map[string]struct {
	V0 uint64
	V1 uint64
}, probing map[string]struct{}, update QuotaUpdate) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs settle_fault_probes")
}

func scheduleFaultProbes(batch *QuotaRefreshBatch, pending map[string]struct {
	V0 uint64
	V1 uint64
}, next *uint64, reports accounts.QuotaReportMap, probes map[string]uint64, now uint64) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs schedule_fault_probes")
}

// Rust: `Policy::new`.
func newPolicy(state *RuntimeState, manager *sessionruntime.SessionManagerControl, stop context.Context, quotaSourceReader quotaSourceReader) policy {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::new")
}

func (p *policy) Sync(force bool) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::sync")
}

// Consume all queued requests together; Force dominates source-only
// reconciliation while retaining the original manual-refresh behavior.
// One-off probes always keep their requests: each names a profile the
// asker wants read now.
func (p *policy) Refresh(first quotaRefreshIntent) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::refresh")
}

func (p *policy) probeOnFault(probes map[string]uint64) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::probe_on_fault")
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
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::probe_profiles")
}

func (p *policy) StartQuotaSourceScan() (core.Config, bool) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::start_quota_source_scan")
}

func (p *policy) QuotaSourceTaskStarted(task uint64) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::quota_source_task_started")
}

func (p *policy) IsQuotaSourceTask(task uint64) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::is_quota_source_task")
}

func (p *policy) QuotaSourcesFinished(task uint64, result sessionruntime.Result[[]accounts.QuotaRefreshRequest]) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::quota_sources_finished")
}

func (p *policy) applySourceScan(intent quotaRefreshIntent, requests []accounts.QuotaRefreshRequest) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::apply_source_scan")
}

func (p *policy) reconcilePublications(requests []accounts.QuotaRefreshRequest) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::reconcile_publications")
}

// Tell every attached surface what the daemon knows about quota.
func (p *policy) publishQuotas() {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::publish_quotas")
}

func (p *policy) Observe(id string, observation *sessionruntime.DelegationObservation) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::observe")
}

func (p *policy) Quota(update QuotaUpdate) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::quota")
}

// Keep the poller told which disabled Claude profiles still have live
// session copies, read from the published credential sync targets.
func (p *policy) syncGrantOnlyProfiles() {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::sync_grant_only_profiles")
}

func (p *policy) Tick() {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs Policy::tick")
}

func claudeGrantRequiresSync(check accounts.ClaudeGrantCheck, loginChanged bool, hasRejectedLogins bool) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs claude_grant_requires_sync")
}

func scheduleObservedCredentialSyncs(signals *CredentialSyncSignalTracker, credentials *core.CredentialSyncHandle, rejected *controller.Mutex[core.RejectedLogins], id string, profile string, observation *sessionruntime.DelegationObservation) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs schedule_observed_credential_syncs")
}

func replaceSourceRequests(batch *QuotaRefreshBatch, profiles *sessionruntime.WatchSender[QuotaRefreshBatch], requests []accounts.QuotaRefreshRequest) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs replace_source_requests")
}

func publishQuotaOutcome(reports *accounts.QuotaReportMap, outcome *accounts.QuotaRefreshOutcome) bool {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs publish_quota_outcome")
}

func reconcileQuotaPublications(reports *accounts.QuotaReportMap, desired map[string]string) []string {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs reconcile_quota_publications")
}

// What people see of each report. An Antigravity profile shows only the
// pools the installed profile uses; the stored report keeps every pool for
// selection and quota recovery.
// Active surfaced report eligible for burn-rate projection. Shared by
// telemetry refresh and `Policy::publish_quotas` so forecast stamps and
// Antigravity pool filters always match the exact reading displayed beside them.
func activeProjectionReport(id string, publication *accounts.QuotaReportPublication, config *core.Config) (client.ProfileQuota, bool) {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs active_projection_report")
}

func activeProjectionStamps(reports accounts.QuotaReportMap, config *core.Config) map[string]struct {
	V0 string
	V1 uint64
} {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs active_projection_stamps")
}

func surfaceQuotaReports(reports accounts.QuotaReportMap, config *core.Config) map[string]client.ProfileQuota {
	panic("unported: mj-daemon/src/daemon/delegation/policy.rs surface_quota_reports")
}
