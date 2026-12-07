// Port of mj-session-runtime/src/worker_client/credential_sync.rs.

package sessionruntime

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// DeliveryRegistry is the registry of rejected logins a sync pass reads and
// writes (Rust's `Arc<std::sync::Mutex<RejectedLogins>>`). Mu guards Logins.
type DeliveryRegistry struct {
	Mu     sync.Mutex
	Logins core.RejectedLogins
}

// SessionRelays is how a reconciliation reaches each session's worker: a
// sealed interface over SessionRelaysActors and SessionRelaysDirect.
type SessionRelays interface{ isSessionRelays() }

// SessionRelaysActors is the session actor's own connection. A sync never
// opens a connection of its own to a live worker.
type SessionRelaysActors struct {
	Control SessionManagerControl
}

// SessionRelaysDirect is a connection of its own per session, for tests
// against fixture workers.
type SessionRelaysDirect struct{}

func (SessionRelaysActors) isSessionRelays() {}
func (SessionRelaysDirect) isSessionRelays() {}

// SlopcopLoginSource reads the host's slopcop login. The daemon reads its own
// environment and slopcop's configuration; tests pass their own reader, so a
// test never reads the developer's login.
type SlopcopLoginSource func() (*core.SlopcopLogin, error)

// HostSlopcopLogin is what one reconciliation knows about the host's slopcop
// login: a sealed interface over HostSlopcopLoginUnknown,
// HostSlopcopLoginSignedOut and HostSlopcopLoginSignedIn.
type HostSlopcopLogin interface{ isHostSlopcopLogin() }

// HostSlopcopLoginUnknown: it could not be read. Session copies stay as they
// are, because an unreadable login is not a signed-out one.
type HostSlopcopLoginUnknown struct{}

// HostSlopcopLoginSignedOut: the host has no login.
type HostSlopcopLoginSignedOut struct{}

// HostSlopcopLoginSignedIn: the host's login.
type HostSlopcopLoginSignedIn struct {
	Login core.SlopcopLogin
}

func (HostSlopcopLoginUnknown) isHostSlopcopLogin()   {}
func (HostSlopcopLoginSignedOut) isHostSlopcopLogin() {}
func (HostSlopcopLoginSignedIn) isHostSlopcopLogin()  {}

// CredentialSyncSkip is one session a sync leaves out, with the reason.
type CredentialSyncSkip struct {
	SessionID string
	Reason    string
}

// CredentialSyncRuntime is what credential sync asks the daemon. The daemon
// owns its session records and configuration, so sync reads these facts from
// it when it acts and keeps no copy. Tests run sync without a daemon.
type CredentialSyncRuntime interface {
	PendingRetiredLogins(sessionID string) ([]core.PendingRetiredLogin, error)
	ClearPendingRetiredLogin(sessionID string, operationID string) error
	RetiredLoginMoveActive(sessionID string, operationID string) (bool, error)
	CredentialProfile(profileID string) (*core.HarnessProfile, bool)
	// CredentialTargets is the published list of sessions to keep supplied.
	CredentialTargets() *WatchSender[[]core.CredentialSyncTarget]
	CredentialSessionIDs() core.SnapshotMap[string, core.SessionRecord]
	CredentialSessionEnded(sessionID string) bool
	CredentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool
	CredentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error)
	// CredentialSyncSkips are the sessions a sync of profileID leaves out,
	// each with the reason.
	CredentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(sessionID string) bool) []CredentialSyncSkip
}

// unknownSlopcopLogin is a test reader: the host's login is never known, so
// no session copy changes.
func unknownSlopcopLogin() (*core.SlopcopLogin, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs unknown_slopcop_login")
}

// JobHold is what a session's job owns from the moment it is queued on the
// session's actor until it has run or been abandoned: for AWS renewal, its
// install lock. The job holds it, not the task that queued it, so stopping
// that task (its target changed, the session went away) cannot hand the
// session to a newer renewal while the older job is running.
//
// One state machine decides who may release it. While the job is only queued,
// the task awaiting it can abandon it (its context ended), and abandoning
// releases the lock at once. Once the actor starts the job it runs to the end
// under the lock, because it is then using the session's connection. The
// actor finds an abandoned job over and drops it unrun. JobHold is copied
// freely: the state is behind the pointer.
type JobHold struct{ state *holdState }

type holdState struct {
	mu      sync.Mutex
	phase   holdPhase
	runtime CredentialSyncRuntime
}

type holdPhaseKind int

const (
	holdPhaseQueued holdPhaseKind = iota
	holdPhaseRunning
	holdPhaseOver
)

// holdPhase is the job's phase and, while Queued or Running, the install lock
// it owns.
type holdPhase struct {
	kind       holdPhaseKind
	installing *SessionTurn
}

func NewJobHold(installing *SessionTurn, runtime CredentialSyncRuntime) JobHold {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs JobHold::new")
}

func (h JobHold) lockPhase() *holdState {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs JobHold::phase")
}

// start is the actor's turn to run the job. false when the job was abandoned
// (its lock is already released).
func (h JobHold) start() bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs JobHold::start")
}

// finish: the job is done; release the lock.
func (h JobHold) finish() {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs JobHold::finish")
}

// abandonIfQueued: the task awaiting the job no longer wants it. Releases the
// lock if the actor has not started it; a job already running is not touched.
func (h JobHold) abandonIfQueued() {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs JobHold::abandon_if_queued")
}

// QueuedJob is held by the task awaiting a queued job: if that task stops
// before the actor has started the job, the job's lock is released right
// then.
type QueuedJob struct{ hold JobHold }

// Close is Rust's Drop.
func (q *QueuedJob) Close() {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs QueuedJob::drop")
}

// CredentialWakes are the sessions whose credentials are owed a sync because
// their actor refused a job while its connection was leased or reconnecting.
// The actor is the one owner of that fact: when its connection is usable
// again it wakes the coordinator, which reconciles the session from the
// host's current login. The wake carries no job, so a long lease cannot hold
// a profile's pass open.
type CredentialWakes struct {
	events         *WatchSender[map[string]struct{}]
	profileUpdates *WatchSender[uint64]
	mu             sync.Mutex
	profiles       map[string]*profileOwnership
}

type profileOwnership struct {
	epoch         uint64
	backend       core.TargetLocator
	probeAttempts uint32
	nextProbeAt   *time.Time
	inFlight      *profileProbe
	observed      *profileObservation
}

type profileProbe struct {
	locator core.TargetLocator
	epoch   uint64
}

type profileObservation struct {
	locator   core.TargetLocator
	ownership workerlaunch.StagedProfileOwnership
}

func NewCredentialWakes() *CredentialWakes {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::default")
}

// InvalidateProfile invalidates before a connection can be used again, so a
// previous attachment cannot authorize writes after the home changed.
func (w *CredentialWakes) InvalidateProfile(sessionID string) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::invalidate_profile")
}

func (w *CredentialWakes) SubscribeProfileUpdates() *WatchReceiver[uint64] {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::subscribe_profile_updates")
}

func (w *CredentialWakes) Wake(sessionID string) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::wake")
}

func (w *CredentialWakes) Subscribe() *WatchReceiver[map[string]struct{}] {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::subscribe")
}

func (w *CredentialWakes) Take() map[string]struct{} {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::take")
}

func (w *CredentialWakes) profileBackend(session *core.SessionRecord, config *core.Config) core.TargetLocator {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::profile_backend")
}

// CachedOrSpawnProfileProbe returns a cached verdict immediately and
// independently starts any needed probe (nil ownership: no verdict yet). ctx
// cancels a probe it starts.
func (w *CredentialWakes) CachedOrSpawnProfileProbe(ctx context.Context, session *core.SessionRecord, config *core.Config, reprobeNonOwned bool) (workerlaunch.StagedProfileOwnership, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::cached_or_spawn_profile_probe")
}

func (w *CredentialWakes) cachedOrSpawnProfileProbeWith(id string, backend core.TargetLocator, reprobeNonOwned bool, now time.Time, probe func() (workerlaunch.StagedProfileOwnership, bool)) (workerlaunch.StagedProfileOwnership, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::cached_or_spawn_profile_probe_with")
}

// ProfileIsCurrent does no I/O under the daemon owner lock; an absent or stale
// observation fails closed.
func (w *CredentialWakes) ProfileIsCurrent(session *core.SessionRecord, config *core.Config, skipsLoginFileSync bool) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialWakes::profile_is_current")
}

// SessionSteps is one holder at a time per session, for a kind of step that
// must not overlap itself (a session's delivery results, its AWS renewals). A
// step waits only for the same session's other step, never another session's.
// The lock is released on every exit path.
//
// The map is keyed by session id and only that session's entry is touched by
// Enter and by a release, so a batch of sessions costs one lookup each.
type SessionSteps struct {
	mu    sync.Mutex
	locks map[string]*sessionLock
}

// sessionLock is one session's lock: a one-slot semaphore and the number of
// holders and waiters, so the entry is forgotten when nobody wants it.
type sessionLock struct {
	slot chan struct{}
	refs int
}

// SessionTurn is a session's turn. Releasing it frees the session's lock and,
// when nobody else holds or waits for that lock, forgets the session's entry.
type SessionTurn struct {
	steps     *SessionSteps
	lock      *sessionLock
	sessionID string
	released  bool
}

// Release is Rust's Drop. It is idempotent.
func (t *SessionTurn) Release() {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs SessionTurn::drop")
}

// Enter waits for the session's turn.
func (s *SessionSteps) Enter(ctx context.Context, sessionID string) (*SessionTurn, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs SessionSteps::enter")
}

// SessionAccess is what a reconciliation needs to reach sessions and to know
// which AWS profile each was staged with.
type SessionAccess struct {
	Relays  SessionRelays
	Runtime CredentialSyncRuntime
}

// PassEvent is what a profile pass reports: a sealed interface over
// PassEventPulled and PassEventFinished.
type PassEvent interface{ isPassEvent() }

// PassEventPulled: a fresher login was pulled from the session.
type PassEventPulled struct{ SessionID string }

// PassEventFinished: the pass finished.
type PassEventFinished struct{ Result core.CredentialSyncResult }

func (PassEventPulled) isPassEvent()   {}
func (PassEventFinished) isPassEvent() {}

// CredentialSyncCoordinator owns the credential sync tasks: one coordinator
// task decides which profile passes and AWS renewals run.
type CredentialSyncCoordinator struct {
	Handle  core.CredentialSyncHandle
	Results *core.Unbounded[core.CredentialSyncResult]
}

func SpawnCredentialSyncCoordinator(ctx context.Context) *CredentialSyncCoordinator {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::spawn")
}

func SpawnGuardedCredentialSyncCoordinator(ctx context.Context, manager SessionManagerControl, runtime CredentialSyncRuntime, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::spawn_guarded")
}

func spawnCredentialSyncCoordinatorInner(ctx context.Context, relays SessionRelays, runtime CredentialSyncRuntime, slopcopLogin SlopcopLoginSource, renewalRetry time.Duration) *CredentialSyncCoordinator {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::spawn_inner")
}

func SpawnCredentialSyncCoordinatorWithRegistry(ctx context.Context, relays SessionRelays, runtime CredentialSyncRuntime, slopcopLogin SlopcopLoginSource, renewalRetry time.Duration, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::spawn_with_registry")
}

func (c *CredentialSyncCoordinator) HandleOf() core.CredentialSyncHandle {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::handle")
}

func (c *CredentialSyncCoordinator) TryResult() (core.CredentialSyncResult, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::try_result")
}

// Result waits for the next finished sync.
//
// Event-driven loops select on this instead of polling; false means the
// coordinator task has stopped or ctx ended. Cancel-safe, so a lost select
// race keeps the result queued.
func (c *CredentialSyncCoordinator) Result(ctx context.Context) (core.CredentialSyncResult, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncCoordinator::result")
}

// finishPass reconciles one profile with every live session that runs it.
//
// The profile's login, skills, GitHub token and slopcop login are reconciled
// one session after another: the canonical login is one fact for the whole
// profile, and a push or pull decided against it must not overlap another. A
// pull makes every other session's copy stale by definition, so the pass runs
// again once with the new canonical bytes. Two passes are enough: the second
// cannot pull anything the first did not already see unless a harness
// refreshed mid-cycle, and that lands in the next cycle.
//
// AWS credentials are handled independently of this pass: each session has a
// renewal task of its own (see RenewalTasks), so a session that does not
// answer stalls this pass and its own renewal, and nothing else.
func finishPass(completed *core.Unbounded[PassEvent], result core.CredentialSyncResult) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs finish_pass")
}

// queueSession: a deferral or change wakes only the session that became
// available.
func queueSession(queue *[]core.SyncTrigger, scoped map[string]map[string]struct{}, target *core.CredentialSyncTarget) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs queue_session")
}

// syncLog is the context a sync log line names.
type syncLog struct {
	cause    *core.CredentialSyncCause
	fanout   bool
	targeted bool
}

func newSyncLog(cause *core.CredentialSyncCause, fanout bool) syncLog {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs SyncLog::new")
}

func (l syncLog) record(profileID string, sessionID string, reason string) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs SyncLog::record")
}

func logMissingTargets(runtime CredentialSyncRuntime, profileID string, targets []core.CredentialSyncTarget, log syncLog) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs log_missing_targets")
}

func reconcileProfileObserved(ctx context.Context, access *SessionAccess, targets []core.CredentialSyncTarget, triggeredBy *string, slopcopLogin SlopcopLoginSource, log syncLog, profile *ProfileLogin, focus *OneshotSender[*core.CredentialSyncOutcome]) []core.CredentialSyncOutcome {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_profile_observed")
}

// MergeStepOutcome folds one more step's result into a session's outcome. A
// session whose whole sync failed keeps that failure (as `SyncStep::Session`,
// which reports without a step), so the other step's actions are recorded
// beside it.
func MergeStepOutcome(outcomes map[string]*core.CredentialSyncOutcome, sessionID string, actions []core.CredentialSyncAction, failures []core.StepFailure) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs merge_step_outcome")
}

// unknownRenewalOutcome is the outcome of a woken renewal that never
// answered.
func unknownRenewalOutcome(sessionID string) core.CredentialSyncOutcome {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs unknown_renewal_outcome")
}

// mergeReport folds the outcome of a session's own AWS cycle into the profile
// pass's outcomes.
func mergeReport(outcomes *[]core.CredentialSyncOutcome, report core.CredentialSyncOutcome) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs merge_report")
}

// mergeAwsCycle folds one AWS cycle's result into a session's outcome.
func mergeAwsCycle(outcomes map[string]*core.CredentialSyncOutcome, sessionID string, result Result[*SessionSync]) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs merge_aws_cycle")
}

// clearFailure: a pass that reached the session and found nothing wrong ends
// the failure an earlier pass reported for it; what that pass did stays.
func clearFailure(outcomes map[string]*core.CredentialSyncOutcome, sessionID string) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs clear_failure")
}

// AwsSync is what a sync pass does about one session's AWS credentials: a
// sealed interface over AwsSyncInstall, AwsSyncPending and AwsSyncUnavailable.
type AwsSync interface{ isAwsSync() }

// AwsSyncInstall: the session should hold exactly these.
type AwsSyncInstall struct {
	Credentials core.AwsCredentials
}

// AwsSyncPending: new credentials are still being obtained. Before they
// arrive, what the session holds is reconciled against ExpectedScope, exactly
// as for Unavailable, but nothing is reported as failed: matching credentials
// stay, anything else is withdrawn.
type AwsSyncPending struct {
	ExpectedScope *ScopeExpectation
}

// AwsSyncUnavailable: they could not be obtained. Nothing is installed, and
// this step's failure is reported on its own: the session's other sync steps
// still run.
type AwsSyncUnavailable struct {
	Error string
	// ScopedRequired: the profile requires role-scoped credentials. A worker
	// may still hold the host's own credentials, installed before the role was
	// configured; unless it provably holds the scoped ones, they are withdrawn
	// rather than left in place. Static host keys never expire.
	ScopedRequired bool
	// ExpectedScope is what credentials the worker holds must have been
	// issued for to stay (until they expire): the worker records that beside
	// the secret, so this holds across a daemon restart. Anything else it
	// holds is withdrawn.
	ExpectedScope *ScopeExpectation
}

func (AwsSyncInstall) isAwsSync()     {}
func (AwsSyncPending) isAwsSync()     {}
func (AwsSyncUnavailable) isAwsSync() {}

// GithubSync is the controller's GitHub token for a session, or why it could
// not be read: a sealed interface over GithubSyncKnown and
// GithubSyncUnavailable.
type GithubSync interface{ isGithubSync() }

// GithubSyncKnown: the token, nil when the session has none.
type GithubSyncKnown struct{ Token *string }

// GithubSyncUnavailable: the lookup failed. The session's copy stays as it
// is, because an unreadable token is not an absent one.
type GithubSyncUnavailable struct{ Reason string }

func (GithubSyncKnown) isGithubSync()       {}
func (GithubSyncUnavailable) isGithubSync() {}

// SessionSync is what reconciling one session did: the actions its steps
// took, and the failure of each step that failed. Every step runs whether or
// not another failed.
type SessionSync struct {
	UnchangedLogin *core.CredentialSnapshot
	// CurrentAccessToken is the access-token hash of the profile's login as
	// this sync read it.
	CurrentAccessToken *string
	Actions            []core.CredentialSyncAction
	Failures           []core.StepFailure
	// reportsHeldLogin: the login install response arrives before the daemon
	// can publish the worker's operational observation. New workers
	// acknowledge delivery through that observation so a child cannot be held
	// on a stale view.
	reportsHeldLogin bool
}

// ScopeExpectation is the role, role session and session policy credentials
// were issued for.
type ScopeExpectation struct {
	RoleArn         string
	RoleSessionName string
	// SessionPolicyFingerprint is the fingerprint of the effective session
	// policy (inline and managed): a narrower policy than the one the
	// credentials were issued under makes them broader than configured, so
	// they do not match.
	SessionPolicyFingerprint string
	// SourceIdentity is the `SourceIdentity` the credentials must have been
	// issued with: the role session name when `source_identity` is on,
	// nothing when it is off.
	SourceIdentity *string
}

func scopeExpectationOf(target *core.CredentialSyncTarget) *ScopeExpectation {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ScopeExpectation::of")
}

func (e *ScopeExpectation) matches(recorded *core.AwsCredentialScope) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ScopeExpectation::matches")
}

// passContext is what one reconcile pass shares between its sessions.
type passContext struct {
	relays       SessionRelays
	runtime      CredentialSyncRuntime
	skills       *CanonicalSkills
	slopcopLogin HostSlopcopLogin
	login        PassLogin
	profile      *ProfileLogin
	triggeredBy  *string
	// ownLogin is the login this pass read, set only for an
	// authentication-triggered pass.
	ownLogin *CanonicalLogin
}

// targetResult is what reconciling one session in one pass found.
type targetResult struct {
	reason       string
	loginSkipped bool
	outcome      *core.CredentialSyncOutcome
	// pulled: a fresher copy of the profile's login was pulled from the
	// session.
	pulled bool
	// clean: the session was reached and every step succeeded, whether or not
	// it has anything to report.
	clean bool
}

// joinedFailures is the failures of a session's sync steps, as one message
// for a log. A lost connection fails every step the same way, so a message is
// said once.
func joinedFailures(failures []core.StepFailure) (string, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs joined_failures")
}

// sessionsAreCurrent is a test hook. Without a daemon to say which sessions
// are current, a test run has every session current, unless it sets this to
// false (then the session records on disk decide). Rust keeps it
// thread-local; the Go flag is process-wide, so a test that clears it does
// not run in parallel with others.
var sessionsAreCurrent atomic.Bool

// targetIsCurrent is whether the session is still the one this target
// describes. A lifecycle may have completed since the dashboard published its
// target list.
func targetIsCurrent(ctx context.Context, runtime CredentialSyncRuntime, target *core.CredentialSyncTarget) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs target_is_current")
}

// reconcileTarget is one session's reconciliation in one pass. reported says
// an earlier pass already recorded an outcome for it.
func reconcileTarget(ctx context.Context, pass *passContext, target *core.CredentialSyncTarget, passNumber int, reported bool) targetResult {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_target")
}

func loginDisposition(target *core.CredentialSyncTarget, unchangedLogin *core.CredentialSnapshot, actions []core.CredentialSyncAction, failures []core.StepFailure) string {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs login_disposition")
}

// AwsCycleOptions is what distinguishes one AWS cycle from another: one
// session's AWS cycle mints or exports (or takes from the cache), then
// installs on the session's own connection, or withdraws what must not stay.
type AwsCycleOptions struct {
	// Installing is the renewal's install lock, held by the install job.
	Installing *SessionTurn
	// ForceNew drops the cached credentials first: the session's were perhaps
	// refused.
	ForceNew bool
	// Interim is where to report, before the cycle ends, that credentials
	// were withdrawn while the replacement is pending.
	Interim               *core.Unbounded[core.CredentialSyncResult]
	StaticRefreshInterval time.Duration
}

func DefaultAwsCycleOptions() AwsCycleOptions {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs AwsCycleOptions::default")
}

// AwsCycle runs one session's AWS cycle; the string is the cycle's reason
// text.
func AwsCycle(ctx context.Context, access *SessionAccess, target *core.CredentialSyncTarget, options AwsCycleOptions) (string, Result[*SessionSync]) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs aws_cycle")
}

// awsJob is one AWS job on the session.
func awsJob(ctx context.Context, access *SessionAccess, target *core.CredentialSyncTarget, installing *SessionTurn, work SyncWork) (*SessionSync, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs aws_job")
}

// RenewalEnv is what a session's renewal task needs, shared by all of them.
type RenewalEnv struct {
	Relays  SessionRelays
	Runtime CredentialSyncRuntime
	// Installs orders one session's renewals, so a replaced task's cycle
	// finishes before its successor's begins.
	Installs *SessionSteps
	Results  *core.Unbounded[core.CredentialSyncResult]
	// Retry is how long after a cycle that did not complete cleanly the next
	// is tried.
	Retry time.Duration
}

func (e *RenewalEnv) Access() *SessionAccess {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs RenewalEnv::access")
}

// RenewalWake is a request to renew a session's credentials now, with new
// ones, and to answer with the cycle's outcome.
type RenewalWake struct {
	Reply *OneshotSender[core.CredentialSyncOutcome]
}

type renewalTask struct {
	target core.CredentialSyncTarget
	handle *core.JoinHandle[struct{}]
	cancel context.CancelFunc
	wakes  *core.Unbounded[RenewalWake]
}

// RenewalTasks is one renewal task per session with managed AWS credentials,
// started as the published targets change. A session's AWS credentials are
// renewed on their own schedule, at half their lifetime, by a task that is not
// part of any profile pass: a stalled session holds its own renewal and
// nothing else. The coordinator task owns it.
type RenewalTasks struct {
	tasks map[string]*renewalTask
}

func (t *RenewalTasks) Sync(ctx context.Context, targets []core.CredentialSyncTarget, env *RenewalEnv) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs RenewalTasks::sync")
}

// Wake asks the session's renewal task to renew now with new credentials. The
// answer is its cycle's outcome; nil when the session has no task.
func (t *RenewalTasks) Wake(sessionID string) *OneshotReceiver[core.CredentialSyncOutcome] {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs RenewalTasks::wake")
}

// Close is Rust's Drop: it aborts every renewal task.
func (t *RenewalTasks) Close() {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs RenewalTasks::drop")
}

// RenewSessionAws keeps one session's AWS credentials renewed until ctx
// ends. Each cycle takes the session's install lock first, which orders it
// after any cycle of a replaced task still queued or running, and ends on any
// path by releasing it. A wake renews now, with new credentials, and answers
// with the cycle's outcome.
func RenewSessionAws(ctx context.Context, env RenewalEnv, target core.CredentialSyncTarget, wakes *core.Unbounded[RenewalWake]) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs renew_session_aws")
}

// RetryDelay is how long to wait before the next attempt after the
// failures-th consecutive failure (counting from zero): the backoff, and while
// the current credentials are still valid no more than half the time they
// have left (but never less than base). Attempts then come closer as the
// expiry nears, so the last one lands before it; the limit is the expiry
// itself. Once the credentials have expired (remaining is nil) the backoff
// stands: an authentication failure, which wakes the renewal, is how a session
// that has recovered renews promptly.
func RetryDelay(base time.Duration, failures uint32, limit time.Duration, remaining *time.Duration) time.Duration {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs retry_delay")
}

// backoff is how long to wait after the failures-th consecutive failure
// (counting from zero): base doubled each time, up to limit.
func backoff(base time.Duration, failures uint32, limit time.Duration) time.Duration {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs backoff")
}

// startAwsMint: the mint is owned by the task that awaits it: the returned
// guard, closed with that task, terminates the AWS CLI's process group
// through the shared executor's cancellation, and only then does the cache
// entry's lock (held across the subprocess) come free. A superseded task's
// stuck helper therefore cannot keep its replacement waiting.
func startAwsMint(ctx context.Context, target *core.CredentialSyncTarget, source *core.AwsCredentialSource, forceNew bool, staticRefreshInterval time.Duration) (*core.JoinHandle[Result[core.AwsCredentials]], *core.ProcessCancellationGuard) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs start_aws_mint")
}

// CanonicalSessionSkills is the skills tree this session should converge to:
// the profile's own skills plus Mjolnir's managed skills, exactly as launch
// staging writes them into the session's staged home, collected for the
// archive format the session's worker reads.
func CanonicalSessionSkills(target *core.CredentialSyncTarget, format core.SkillsArchiveFormat) (core.SkillsArchive, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs canonical_session_skills")
}

// CanonicalSkills is a profile's canonical skills tree in each archive format
// a worker may read. Which one a session needs is known only from its
// worker's hello. Each slot is the archive or the reason it could not be
// collected.
type CanonicalSkills struct {
	plain [2]Result[core.SkillsArchive]
	gzip  [2]Result[core.SkillsArchive]
}

func CollectCanonicalSkills(target *core.CredentialSyncTarget) *CanonicalSkills {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CanonicalSkills::collect")
}

func failedCanonicalSkills(reason string) *CanonicalSkills {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CanonicalSkills::failed")
}

// forFormat: a tree that cannot be collected fails the whole reconciliation,
// credentials included.
func (s *CanonicalSkills) forFormat(format core.SkillsArchiveFormat, scope core.SkillsScope) (*core.SkillsArchive, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CanonicalSkills::for_format")
}

// CanonicalLogin is the profile's login as the controller holds it.
type CanonicalLogin struct {
	profileHome string
	harness     core.HarnessKind
	// Access is how the controller reads and writes it.
	Access     *LoginAccess
	Credential core.CredentialSnapshot
	Bytes      []byte
	// readUnderLock: read while holding the native login lock, so no renewal
	// was in progress: only such a reading can say whether a rejected token
	// was the profile's current one.
	readUnderLock bool
}

// LoginAccess is how the controller reads and writes a profile's login: its
// store (`HarnessKind.LoginStore`) and the bounded `security` tool a macOS
// login needs.
type LoginAccess struct {
	store    core.HarnessLoginStore
	security core.CommandExecutor
	// lockMarker is the credential file whose directory carries the locks a
	// Keychain write takes, when not Claude Code's own `~/.claude` (tests).
	lockMarker *string
}

func NewLoginAccess(store core.HarnessLoginStore, security core.CommandExecutor) *LoginAccess {
	return &LoginAccess{store: store, security: security}
}

// boundedLoginAccess is the daemon's `security` lookup, bounded because it
// can wait on a Keychain prompt.
func boundedLoginAccess(store core.HarnessLoginStore) *LoginAccess {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs LoginAccess::bounded")
}

func fileLoginAccess(marker string) *LoginAccess {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs LoginAccess::file")
}

// read is the login as it is now: a file, or the Keychain item. Blocking.
func (a *LoginAccess) read(kind core.HarnessKind) (core.CredentialSnapshot, []byte, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs LoginAccess::read")
}

// readBlocking is read off the caller's goroutine.
func (a *LoginAccess) readBlocking(ctx context.Context, kind core.HarnessKind) (core.CredentialSnapshot, []byte, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs LoginAccess::read_blocking")
}

// installIfNewer adopts a session's fresher login as the profile's: into its
// file, or on a Mac into the Keychain. See `core.InstallCredentialsIfNewer`,
// and `accounts.InstallKeychainLoginIfNewer` for the Keychain.
func (a *LoginAccess) installIfNewer(ctx context.Context, kind core.HarnessKind, data []byte) (core.CredentialInstall, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs LoginAccess::install_if_newer")
}

// HostLogins are the host's logins a pass reads once for all of a profile's
// sessions.
type HostLogins struct {
	Slopcop HostSlopcopLogin
	Harness PassLogin
	// Pinned: see SessionCanonical.Pinned.
	Pinned *CanonicalLogin
}

// PassLogin is where a pass finds the profile's login. Decided once per pass,
// from `HarnessKind.LoginStore`, so every session of the profile agrees on
// it: a sealed interface over PassLoginShared and PassLoginPerSession. (The
// Keychain variant exists in tests only.)
type PassLogin interface{ isPassLogin() }

// PassLoginShared: one login for the whole profile.
type PassLoginShared struct{ Profile *ProfileLogin }

// PassLoginPerSession: each session keeps its own login.
type PassLoginPerSession struct{}

func (PassLoginShared) isPassLogin()     {}
func (PassLoginPerSession) isPassLogin() {}

// CurrentClaudeAccessToken is the hash of the access token in the profile's
// Claude login as its store holds it now, or nil when the profile is not a
// Claude login or it cannot be read. This is the answer to "is the token that
// failed still current?" for every consumer that is not itself a sync pass
// (#1547).
//
// A plain read, without the native login lock: only a sync pass, which reads
// under the lock, creates a refusal. This only re-checks whether the login has
// changed since, so during a renewal it can lag but never invent one.
func CurrentClaudeAccessToken(ctx context.Context, profile *core.HarnessProfile) *string {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs current_claude_access_token")
}

// ProfileLogin serializes reads and adoption of the single profile login.
// Session relay calls never hold this lock: an unreachable worker cannot hold
// up a new canonical decision or delivery to a different worker.
type ProfileLogin struct {
	// decide is held across the file or Keychain read and the adoption.
	decide     sync.Mutex
	current    *WatchSender[*Result[*CanonicalLogin]]
	deliveries SessionSteps
	rejected   *DeliveryRegistry
	events     *core.Unbounded[PassEvent]
}

func NewProfileLogin(events *core.Unbounded[PassEvent], rejected *DeliveryRegistry) *ProfileLogin {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::new")
}

// Refresh reads the profile's login and publishes it. Returns whether it
// changed, and the reading this call published, so the pass that took it can
// keep using that very reading however many other passes publish after it.
func (p *ProfileLogin) Refresh(ctx context.Context, runtime CredentialSyncRuntime, target *core.CredentialSyncTarget, underLock bool) (bool, *CanonicalLogin) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::refresh")
}

// read is the profile's login for this pass, read once: the pass delivers it
// and judges an authentication failure against it, so the two cannot see
// different logins. A pass that follows an authentication failure
// (underLock) reads a Claude login under the native lock, which waits for a
// renewal in progress. If the lock cannot be taken in time the login is read
// plainly (a worker keeps the newer login, so delivering it is safe) and the
// reading is not marked as taken under the lock.
func (p *ProfileLogin) read(ctx context.Context, target *core.CredentialSyncTarget, underLock bool) (*CanonicalLogin, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::read")
}

func (p *ProfileLogin) forTarget(target *core.CredentialSyncTarget) (*CanonicalLogin, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::for_target")
}

func (p *ProfileLogin) fingerprint(target *core.CredentialSyncTarget) *string {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::fingerprint")
}

func (p *ProfileLogin) beginDelivery(runtime CredentialSyncRuntime, target *core.CredentialSyncTarget) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::begin_delivery")
}

func (p *ProfileLogin) send(event PassEvent) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::send")
}

func (p *ProfileLogin) adopt(ctx context.Context, target *core.CredentialSyncTarget, data []byte) (core.CredentialInstall, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs ProfileLogin::adopt")
}

func readCanonicalLogin(target *core.CredentialSyncTarget, login PassLogin) (*CanonicalLogin, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs read_canonical_login")
}

// SessionCanonical is what one session is reconciled against, read on the
// controller before its worker is asked anything. Nothing here fails the
// session as a whole: each part that could not be read is the failure of the
// one step that needs it.
type SessionCanonical struct {
	profile *ProfileLogin
	Login   Result[*CanonicalLogin]
	// Pinned is the reading an authentication-triggered pass took at its
	// start, for the session that failed. Only its evidence is used (that it
	// was read under the native lock, after this failure); the session is
	// delivered the newest login. See reconcileOn.
	Pinned       *CanonicalLogin
	Skills       *CanonicalSkills
	Github       GithubSync
	SlopcopLogin HostSlopcopLogin
}

func ReadSessionCanonical(target *core.CredentialSyncTarget, skills *CanonicalSkills, github GithubSync, login PassLogin) *SessionCanonical {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs SessionCanonical::read")
}

// SyncWork is what a session's worker connection is asked to do: a sealed
// interface over SyncWorkFull and SyncWorkAws.
type SyncWork interface{ isSyncWork() }

// SyncWorkFull: every sync step of the profile's pass.
type SyncWorkFull struct{ Canonical *SessionCanonical }

// SyncWorkAws: only the session's AWS credentials.
type SyncWorkAws struct{ Aws AwsSync }

func (SyncWorkFull) isSyncWork() {}
func (SyncWorkAws) isSyncWork()  {}

// ReconcileSession reconciles one session. Returns every action taken, where
// an empty list means the copies already agree, or nil when the session could
// not be reached this cycle because its actor had no connection to lend.
func ReconcileSession(ctx context.Context, relays SessionRelays, target *core.CredentialSyncTarget, skills *CanonicalSkills, github GithubSync, host HostLogins, hold JobHold) (*SessionSync, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_session")
}

// RunOnSession runs work on the session's worker connection.
func RunOnSession(ctx context.Context, relays SessionRelays, target *core.CredentialSyncTarget, work SyncWork, hold JobHold) (*SessionSync, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs run_on_session")
}

func runWork(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, work SyncWork, runtime CredentialSyncRuntime) (SessionSync, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs run_work")
}

// ReconcileOn reconciles one session over a connection to its worker.
//
// Every step runs whether or not another failed, and each failure is recorded
// on its own. A failing GitHub lookup must not hold back the harness login,
// skills, or SlopCop login.
func ReconcileOn(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *SessionCanonical) (SessionSync, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_on")
}

// reconcileAwsStep is the AWS step of a session's sync, recorded on sync. It
// fails on its own: the other steps do not depend on STS.
func reconcileAwsStep(ctx context.Context, relay *RelayClient, aws AwsSync, sync *SessionSync) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_aws_step")
}

// reconcileAws converges the session's AWS credentials, or withdraws the
// host's own when the profile requires role-scoped credentials and none can be
// issued.
func reconcileAws(ctx context.Context, relay *RelayClient, aws AwsSync) (*core.CredentialSyncAction, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_aws")
}

// CredentialSyncJob is one session's reconciliation, run by its actor on the
// actor's connection. It owns its Hold until it has run or been dropped. It is
// a RelayConnectionJob.
type CredentialSyncJob struct {
	Target core.CredentialSyncTarget
	Work   SyncWork
	Reply  *OneshotSender[Result[SessionSync]]
	Hold   JobHold
}

// QueueCredentialSyncJob makes the job, the receiver of its answer, and the
// guard that abandons the job if the awaiting task stops first.
func QueueCredentialSyncJob(target core.CredentialSyncTarget, work SyncWork, hold JobHold) (*CredentialSyncJob, *OneshotReceiver[Result[SessionSync]], *QueuedJob) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncJob::queue")
}

func (j *CredentialSyncJob) WakeWhenUsable() bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncJob::wake_when_usable")
}

func (j *CredentialSyncJob) Run(ctx context.Context, relay *RelayClient) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncJob::run")
}

func (j *CredentialSyncJob) Refuse(err error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs CredentialSyncJob::refuse")
}

// AdoptCopiedLogin: canonical adoption uses the same locked file/Keychain path
// as ordinary sync.
func AdoptCopiedLogin(ctx context.Context, profile *core.HarnessProfile, data []byte) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs adopt_copied_login")
}

// DrainRetiredLogins matches receipts against daemon-owned Move authority,
// adopts under the canonical lock, then acknowledges the exact fingerprint
// before clearing authority. Installed profile IDs survive partial failures so
// callers can refresh cached canonical readings. Only complete, non-deferred
// scans may prune absent receipts. No secret enters an event or a checkpoint.
// The result is the installed profile ids and the first error.
func DrainRetiredLogins(ctx context.Context, relay *RelayClient, pending []core.PendingRetiredLogin, profile func(profileID string) (*core.HarnessProfile, bool), clear func(operationID string) error, mayPrune func(operationID string) (bool, error)) (map[string]struct{}, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs drain_retired_logins")
}

func ReconcileCredentials(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, access *LoginAccess, canonical *core.CredentialSnapshot, canonicalBytes []byte, actions *[]core.CredentialSyncAction, owner *ProfileLogin) (*core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_credentials")
}

func reconcileCredentialsObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, access *LoginAccess, canonicalLogin *core.CredentialSnapshot, canonicalBytes []byte, actions *[]core.CredentialSyncAction, owner *ProfileLogin, observed *Result[core.RelayResponsePayload]) (*core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_credentials_observed")
}

func loginInstallMismatch(owner *ProfileLogin, target *core.CredentialSyncTarget, requested []byte, observed core.CredentialSnapshot) error {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs login_install_mismatch")
}

// sessionCopyAction: which way a session's copy and the profile's login
// converge. desired is the profile's login as the session may hold it.
//
// A harness whose copies omit the refresh token never lets a copy replace the
// profile unless it is strictly newer (it carries its own login): a copy that
// merely expires later has no refresh token to adopt. Otherwise the session
// is pushed whenever it differs from desired, so a copy staged before that
// rule, which still holds the refresh token, converges at the same expiry.
func sessionCopyAction(kind core.HarnessKind, canonical *core.CredentialSnapshot, desired *core.CredentialSnapshot, session *core.CredentialSnapshot) core.SyncAction {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs session_copy_action")
}

// logCredentialTransfer records which way a login moved, never its bytes.
func logCredentialTransfer(direction string, target *core.CredentialSyncTarget, old *core.CredentialSnapshot, new *core.CredentialSnapshot) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs log_credential_transfer")
}

// noStoredLogins is the export of a profile with no logins.
var noStoredLogins = []byte("[]")

// StoredLoginsPush is what to push to a session whose staged logins are
// session, when the profile's login database exports canonical (data); ok is
// false when the session already holds them. The database is the profile's
// only copy, so a session's copy is never pulled, and a session staged while
// the profile had no logins holds no export, which is the same as an empty
// one.
func StoredLoginsPush(canonical *core.CredentialSnapshot, data []byte, session *core.CredentialSnapshot) ([]byte, bool) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs stored_logins_push")
}

func ReconcileGithubToken(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *string) (*core.CredentialSyncAction, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_github_token")
}

func reconcileGithubTokenObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *string, observed *Result[core.RelayResponsePayload]) (*core.CredentialSyncAction, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_github_token_observed")
}

// syncsSlopcopLogin is whether a session gets a copy of the host's slopcop
// login: only one that cannot read the host's own, decided by its target's
// skills scope.
func syncsSlopcopLogin(target *core.CredentialSyncTarget) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs syncs_slopcop_login")
}

// ReconcileSlopcopLogin converges an isolated session's copy of the slopcop
// login onto the host's. Sync is the copy's only writer, and it writes only
// isolated sessions; a localhost session's home is staged without one and
// reads the host's own login.
func ReconcileSlopcopLogin(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, host HostSlopcopLogin) (*core.CredentialSyncAction, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_slopcop_login")
}

func reconcileSlopcopLoginObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, host HostSlopcopLogin, observed *Result[core.RelayResponsePayload]) (*core.CredentialSyncAction, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_slopcop_login_observed")
}

// ReconcileSkills converges the session's synced skills trees onto the
// canonical archive, which was collected for the archive format relay's worker
// reads and is sent in that format. Returns true when a push happened. Workers
// old enough to predate skills sync answer the unknown method with
// `InvalidRequest`; those sessions are skipped quietly until their target is
// re-provisioned.
func ReconcileSkills(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *core.SkillsArchive) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_skills")
}

func reconcileSkillsObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *core.SkillsArchive, observed *Result[core.RelayResponsePayload]) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs reconcile_skills_observed")
}

func SyncMethodUnsupported(err error) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_sync.rs sync_method_unsupported")
}
