// Port of mj-daemon/src/pollers/quota.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func QuotaRefreshProfiles(controllerArg *controller.Controller) []accounts.QuotaRefreshRequest {
	panic("unported: mj-daemon/src/pollers/quota.rs quota_refresh_profiles")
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
	panic("unported: mj-daemon/src/pollers/quota.rs enabled_quota_profiles")
}

// Rust: #[cfg(unix)]
func quotaRequestsFrom(profiles []struct {
	V0 string
	V1 core.HarnessProfile
}) []accounts.QuotaRefreshRequest {
	panic("unported: mj-daemon/src/pollers/quota.rs quota_requests_from")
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
	panic("unported: mj-daemon/src/pollers/quota.rs spawn_quota_harness_prewarm")
}

// The disabled Claude profiles whose sessions are live, from the credential
// sync's published targets (the one owner of which sessions hold which
// profile's copy). A session copy holds no refresh token, so the profile's
// grant must stay renewed while any such session runs, enabled or not.
func ClaudeGrantOnlyRequests(config *core.Config, liveProfileIDs map[string]struct{}) []accounts.QuotaRefreshRequest {
	panic("unported: mj-daemon/src/pollers/quota.rs claude_grant_only_requests")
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
	panic("unported: mj-daemon/src/pollers/quota.rs next_probe_at")
}

// Whether a provider told this profile to wait, and the wait is not over.
func onHold(report *client.ProfileQuota, now uint64) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs on_hold")
}

// The daemon's quota poller, the only process that asks a provider.
//
// Each profile has its own schedule. A profile whose stored report is younger
// than [`QUOTA_REFRESH_INTERVAL`] is published as it is and probed when that
// report ages out; anything else is probed now. A batch with `refresh` set
// probes every profile.
func SpawnQuotaRefresher(cache QuotaCacheLoader) (*sessionruntime.WatchSender[QuotaRefreshBatch], *sessionruntime.MpscReceiver[QuotaUpdate]) {
	panic("unported: mj-daemon/src/pollers/quota.rs spawn_quota_refresher")
}

// [`spawn_quota_refresher`] with the program Claude grant renewals run.
func spawnQuotaRefresherWith(cache QuotaCacheLoader, launcher accounts.ClaudeLauncher) (*sessionruntime.WatchSender[QuotaRefreshBatch], *sessionruntime.MpscReceiver[QuotaUpdate]) {
	panic("unported: mj-daemon/src/pollers/quota.rs spawn_quota_refresher_with")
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
	panic("unported: mj-daemon/src/pollers/quota.rs spawn_claude_grant_refresher")
}

// One profile's renewal loop. Each wake reads the login file again through
// [`mj_controller::quota::refresh_claude_grant`], remembering its previous due
// time to detect a login changed by another process. It ends when the profile
// leaves the batch or is configured differently.
func renewClaudeGrantWhenDue(ctx context.Context, request accounts.QuotaRefreshRequest, batches *sessionruntime.WatchReceiver[QuotaRefreshBatch], recheck time.Duration, renewal grantRenewal, updates *sessionruntime.MpscSender[QuotaUpdate]) {
	panic("unported: mj-daemon/src/pollers/quota.rs renew_claude_grant_when_due")
}

// Bring the manager in line with a new batch: drop profiles that left or
// changed, and adopt the stored report of each new one when it is still
// current. Reports whether the consumer is still listening.
func adoptProfiles(ctx context.Context, quotas *accounts.QuotaManager, identities map[string]string, batch *QuotaRefreshBatch, cache QuotaCacheLoader, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs adopt_profiles")
}

// The quota checks the poller has started, and the cycles waiting on them.
//
// Which cycles wait for which profile lives only on the checks: a cycle is
// finished once no running or owed check names it.
//
// Rust derives: Default
type profileChecks struct {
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

type runningCheck struct {
	task    uint64
	request accounts.QuotaRefreshRequest
	// The cycles this check answers, by number.
	cycles map[uint64]struct{}
}

func (p *profileChecks) runs(profileID string) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::runs")
}

// Start a check for a profile with none running, answering `cycles`.
func (p *profileChecks) start(quotas *accounts.QuotaManager, request accounts.QuotaRefreshRequest, cycles map[uint64]struct{}) {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::start")
}

// Open a cycle for `generation` that waits on `owed`: running checks it
// repeats once they end. Returns its number, which its own checks name.
func (p *profileChecks) openCycle(generation uint64, owed []string) uint64 {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::open_cycle")
}

// Apply one finished check. Every check ends in a report, recorded only
// for a profile whose identity is still the one checked, so the
// consumer's probing set follows reports alone. Reports whether the
// consumer is still listening.
func (p *profileChecks) finish(ctx context.Context, joined sessionruntime.Result[struct {
	V0 uint64
	V1 accounts.ProbeResult
}], quotas *accounts.QuotaManager, batch *QuotaRefreshBatch, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::finish")
}

// Report the open cycles that no running or owed check names any more,
// in the order they opened, as the serial poller did: a cycle that opened
// after a refresh's cannot end its notice first. Reports whether the
// consumer is still listening.
func (p *profileChecks) reportFinished(ctx context.Context, updates sessionruntime.MpscSender[QuotaUpdate]) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::report_finished")
}

// Let every running check end, so a login it is rotating is written
// before its client stops.
func (p *profileChecks) drain(ctx context.Context) {
	panic("unported: mj-daemon/src/pollers/quota.rs ProfileChecks::drain")
}

// What the daemon wants to tell the user about a background image download.
//
// The refresher logs every detail; these are the few moments worth a notice
// in the dashboard, because the person's first session waits on them.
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
	panic("unported: mj-daemon/src/pollers/quota.rs spawn_image_refresher")
}

// The key that identifies one host's copy of one image, for failure
// suppression.
func refreshKey(host string, image string) string {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_key")
}

// Report a failed download once, and stay quiet while it keeps failing the
// same way.
//
// A host that is simply offline fails identically every hour, and a notice
// an hour would be noise. A different error is new information, and so is a
// failure after a success, which is why success clears the record.
func recordRefreshResult(lastFailures map[string]string, host string, image string, errorArg *string, report func(ImageRefreshReport)) {
	panic("unported: mj-daemon/src/pollers/quota.rs record_refresh_result")
}

// Whether a local image host's engine can be run at all.
//
// Only local hosts are checked: a remote host's engine lives on the other
// side of ssh, and a failure there is real news about that host.
func localEngineInstalled(host *core.ImageHost, path *string) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs local_engine_installed")
}

// Whether a host's engine is up, so a background refresh may use it.
//
// A refresh is a chore, not a launch: it only observes Apple's service and
// never starts one the user stopped. The next launch preflight starts it
// when a session needs it.
func hostIsRunning(host *core.ImageHost, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-daemon/src/pollers/quota.rs host_is_running")
}

// One host's turn in a refresh tick. Answers `None` when there is nothing to
// record: the host is stopped, or the daemon is leaving.
func refreshOneHost(refresh core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (string, string, *string, bool) {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_one_host")
}

// Finish the host's pull batch before reconciling the Nitro tag store.
func refreshHostImages(host *core.ImageHost, plan targets.ImageRefreshPlan, executor core.CommandExecutor, report func(ImageRefreshReport)) []struct {
	V0 string
	V1 string
	V2 *string
} {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_host_images")
}

func refreshImages(ctx context.Context, config core.Config, report func(ImageRefreshReport), lastFailures map[string]string, appleContainerSettled context.Context, cancellation context.Context) {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_images")
}

func planHostRefresh(config *core.Config, host *core.ImageHost, targetIDs []string, executor core.CommandExecutor) (targets.ImageRefreshPlan, error) {
	panic("unported: mj-daemon/src/pollers/quota.rs plan_host_refresh")
}

// The local Apple container refresh waits for daemon startup's start of the
// service to finish. Every other host starts at once.
func refreshHostAfterStartup[T any](ctx context.Context, waitsForApple bool, appleContainerSettled context.Context, cancellation context.Context, run func() T) (T, bool) {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_host_after_startup")
}

// What one host's refresh of one image did.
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
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_host_image")
}

func RefreshPreparedHostImage(refresh *core.ImageRefresh, executor core.CommandExecutor, report func(ImageRefreshReport)) (ImageRefreshOutcome, error) {
	panic("unported: mj-daemon/src/pollers/quota.rs refresh_prepared_host_image")
}

// The host's id for an image, or `None` when it has no copy of it yet. A
// missing image is the ordinary first-pull case, not a fault.
func imageID(command *core.CommandSpec, executor core.CommandExecutor) (string, bool) {
	panic("unported: mj-daemon/src/pollers/quota.rs image_id")
}

func runRefreshCommand(command *core.CommandSpec, executor core.CommandExecutor) error {
	panic("unported: mj-daemon/src/pollers/quota.rs run_refresh_command")
}

// Whether a refresh the person asked for is over. `pending_cycles` is the
// daemon's finished-cycle count at the moment of the request, and
// `finished_cycles` is its count now. A cycle that began before the request
// can end first and complete the notice early; the report itself is what the
// row shows, so that is harmless.
func CompleteManualQuotaRefresh(pendingCycles *uint64, finishedCycles uint64) bool {
	panic("unported: mj-daemon/src/pollers/quota.rs complete_manual_quota_refresh")
}
