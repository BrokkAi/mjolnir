// Port of mj-daemon/src/daemon/continuation.rs.

// The daemon's session-update service: it forwards every update, records and
// resumes quota recoveries, seeds authorization context, and tells review when
// a session settles. User input always wins over automatic work.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const quotaRetryBackoffCeiling time.Duration = 10 * 60 * time.Second

type outcome interface{ isOutcome() }

type outcomeQuotaPrepared struct {
	value sessionruntime.Result[plan]
}

type outcomeQuotaChanged struct {
	value sessionruntime.Result[struct{}]
}

type outcomeSubmitted struct {
	value sessionruntime.Result[*client.ManagedSessionView]
}

func (outcomeQuotaPrepared) isOutcome() {}
func (outcomeQuotaChanged) isOutcome()  {}
func (outcomeSubmitted) isOutcome()     {}

type continuationPhase interface{ isContinuationPhase() }

// Resolving the reset deadline of a quota-limited turn.
type continuationPhaseResolving struct {
	value *core.UpgradeWork
}

type continuationPhaseWaitingQuota struct{}

type continuationPhaseSubmitting struct{}

func (continuationPhaseResolving) isContinuationPhase()    {}
func (continuationPhaseWaitingQuota) isContinuationPhase() {}
func (continuationPhaseSubmitting) isContinuationPhase()   {}

type pending struct {
	phase           continuationPhase
	generation      uint64
	abort           sessionruntime.AbortHandle
	view            client.ManagedSessionView
	user            string
	completed       string
	evidenceOrdinal *uint64
}

type quotaRetry struct {
	revision *uint64
	failures uint32
	after    time.Time
}

func assessmentRevision(view *client.ManagedSessionView) (uint64, bool) {
	panic("unported: mj-daemon/src/daemon/continuation.rs assessment_revision")
}

func failedQuotaAttempt(retries map[string]quotaRetry, id string, view *client.ManagedSessionView) {
	panic("unported: mj-daemon/src/daemon/continuation.rs failed_quota_attempt")
}

func evidenceOrdinal(view *client.ManagedSessionView) (uint64, bool) {
	panic("unported: mj-daemon/src/daemon/continuation.rs evidence_ordinal")
}

// Workers from this protocol on record turns the harness ends on its own and
// admit quota recovery by [`mj_core::activity::submit_blockers`] instead of raw
// background counts.
const endedTurnProtocol uint32 = 23

func currentRules(s *core.ManagedSessionSnapshot) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs current_rules")
}

// Keep goal recovery identical for a timed retry and a quota Move.
func goalResumesAfterQuota(s *core.RelayOperationalState) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs goal_resumes_after_quota")
}

// The turn a check is about: the last prompted turn, or one the harness
// started and ended on its own.
type endedTurn struct {
	// The id `continuation.completed_command_id` carries for this turn.
	Key              string
	StartPosition    *uint64
	CompletedOrdinal uint64
	CompletedAtMs    int64
	// How a prompted turn ended; a self-started turn has no outcome.
	Outcome    core.TurnOutcomeKind
	Diagnostic *core.TurnDiagnostic
}

func (e *endedTurn) quotaCandidate() bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs EndedTurn::quota_candidate")
}

func continuationEndedTurn(s *core.ManagedSessionSnapshot) (endedTurn, bool) {
	panic("unported: mj-daemon/src/daemon/continuation.rs ended_turn")
}

// What workers older than the ended-turn rules still require before a quota
// recovery is recorded or resumed.
func legacyQuiet(s *core.ManagedSessionSnapshot) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs legacy_quiet")
}

// Everything a quota recovery needs except the chance to submit a prompt.
func quotaAllowed(view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_allowed")
}

// What [`quota_allowed`] found missing, by name.
func quotaUnallowed(view *client.ManagedSessionView) []string {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_unallowed")
}

// A quota recovery may be recorded: a turn, background work or a goal does
// not stop that, since none of them gets past the limit.
func quotaSchedulable(view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_schedulable")
}

// Due quota recoveries the loop declined to submit. A due deadline that
// passes with nothing happening looks like a lost recovery, so each refusal
// is logged at info once a minute with the facts that refused it, and written
// to the decision log whenever the reasons change.
//
// Rust derives: Default
type quotaSkips struct {
	value map[string]struct {
		V0 time.Time
		V1 string
	}
}

// Associated const of `QuotaSkips`.
const quotaSkipsEvery time.Duration = 60 * time.Second

func (q *quotaSkips) note(logArg *core.DecisionLog, session string, recovery *core.QuotaRecovery, reasons []string) {
	panic("unported: mj-daemon/src/daemon/continuation.rs QuotaSkips::note")
}

func (q *quotaSkips) forget(session string) {
	panic("unported: mj-daemon/src/daemon/continuation.rs QuotaSkips::forget")
}

func (q *quotaSkips) retain(live *liveSessions) {
	panic("unported: mj-daemon/src/daemon/continuation.rs QuotaSkips::retain")
}

// A due quota recovery may be submitted now.
func quotaResumable(view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_resumable")
}

// Why a due quota recovery cannot be submitted now, by name; empty when it can.
func quotaResumeBlockers(view *client.ManagedSessionView) []string {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_resume_blockers")
}

func unified(s *core.ManagedSessionSnapshot) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs unified")
}

// A worker's current assessment says the turn hit a provider quota, and a
// recovery for that turn may be recorded. Workers older than the assessment
// protocol have no such assessment and are not recovered automatically.
func quotaAssessmentEligible(view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs quota_assessment_eligible")
}

func checkEligible(view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs check_eligible")
}

func schedulingEligible(env *environment, id string, view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation.rs scheduling_eligible")
}

// Who may act on a session now. One call reads the quota recovery setting, the
// lifecycle entry and the Move owner together under one owner lock, so a
// caller that needs two answers derives both from the same instant. Reading
// them separately lets a failed Move release the session in between.
type claim int

const (
	// Quota recovery is on and nothing else owns the session.
	claimAllowed claim = iota
	// A Move owns the session. A timed quota recovery outlasts one: a
	// completed Move changes the profile, which clears the recovery, and a
	// failed one leaves the quota stop real, so the retry stands.
	claimMove
	// Quota recovery is off, the session is gone, or another lifecycle
	// operation owns it.
	claimBlocked
)

func continuationClaim(state *RuntimeState, session string) claim {
	panic("unported: mj-daemon/src/daemon/continuation.rs claim")
}

type environment struct {
	log         *core.DecisionLog
	control     sessionruntime.SessionManagerControl
	sessionGate *core.RecoveryGate
	schedules   *controller.Mutex[map[string]schedule]
	claim       func(string) claim
	// The daemon's session records. The map is shared, so taking it on each
	// update costs a pointer copy rather than one string per session.
	live               func() liveSessions
	review             reviewObserver
	quota              resolver
	startQuotaMove     startMove
	childSwitchRuntime *RuntimeState
	// Drives controller reconciliation of fenced in-place Moves on fresh
	// worker connections. Tests without a daemon runtime leave it `None`.
	moveRecovery *RuntimeState
	profile      profileLookup
}

type profileLookup = func(string) (string, bool)

type liveSessions = core.SnapshotMap[string, core.SessionRecord]

type reviewObserver = func(string, *client.ManagedSessionView)

func publish(tx *sessionruntime.CoalescedUpdateSender, environment *environment, sessionID string, view client.ManagedSessionView, checking bool) {
	panic("unported: mj-daemon/src/daemon/continuation.rs publish")
}

// Why the continuation service stopped forwarding session updates.
type feedEnd int

const (
	// The daemon asked the service to stop.
	feedEndShutdown feedEnd = iota
	// The session manager closed its update channel while no shutdown was
	// requested. The daemon stops the session manager only after it has
	// joined this service, so this is never part of a graceful shutdown.
	feedEndSessionManagerStopped
)

// Session updates as the serving loop receives them, after the continuation
// service has seen them.
//
// The service is the only sender on this channel and decides, at one point,
// why it stopped. A closed channel therefore says nothing by itself: the
// feed reports the service's decision instead of guessing a cause.
type updateFeed struct {
	updates sessionruntime.SessionManagerUpdates
	service *core.JoinHandle[sessionruntime.Result[feedEnd]]
}

// Rust: `UpdateFeed::new`.
func newUpdateFeed(updates sessionruntime.SessionManagerUpdates, service *core.JoinHandle[sessionruntime.Result[feedEnd]]) updateFeed {
	panic("unported: mj-daemon/src/daemon/continuation.rs UpdateFeed::new")
}

// The next update. `Ok(None)` means the service stopped because shutdown
// was requested. An error means the session manager stopped without a
// shutdown request, or the service failed. After the end is reported,
// the feed stays pending. Cancel safe.
func (u *updateFeed) next(ctx context.Context) (sessionruntime.SessionManagerUpdate, bool, error) {
	panic("unported: mj-daemon/src/daemon/continuation.rs UpdateFeed::next")
}

// Wait for the service after the daemon has cancelled it. An end that
// [`Self::next`] already reported is not reported again.
func (u *updateFeed) join(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/continuation.rs UpdateFeed::join")
}

func continuationSpawn(state *RuntimeState, input sessionruntime.SessionManagerUpdates, cancellation context.Context) updateFeed {
	panic("unported: mj-daemon/src/daemon/continuation.rs spawn")
}

func spawnIn(environment environment, input sessionruntime.SessionManagerUpdates, cancellation context.Context) (sessionruntime.SessionManagerUpdates, *core.JoinHandle[sessionruntime.Result[feedEnd]]) {
	panic("unported: mj-daemon/src/daemon/continuation.rs spawn_in")
}

func spawnWithGate(environment environment, input sessionruntime.SessionManagerUpdates, cancellation context.Context, gate *core.Gate) (sessionruntime.SessionManagerUpdates, *core.JoinHandle[sessionruntime.Result[feedEnd]]) {
	panic("unported: mj-daemon/src/daemon/continuation.rs spawn_with_gate")
}
