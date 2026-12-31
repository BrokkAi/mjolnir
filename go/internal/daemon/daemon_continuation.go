// Port of mj-daemon/src/daemon/continuation.rs.

// The daemon's session-update service: it forwards every update, records and
// resumes quota recoveries, seeds authorization context, and tells review when
// a session settles. User input always wins over automatic work.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Preserve the ten-minute ceiling previously shared with automatic checkpoints.
const quotaRetryBackoffCeiling time.Duration = 10 * 60 * time.Second

//sumtype:decl
type outcome interface{ isOutcome() }

type outcomeQuotaPrepared struct {
	value async.Result[plan]
}

type outcomeQuotaChanged struct {
	value async.Result[struct{}]
}

type outcomeSubmitted struct {
	value async.Result[*client.ManagedSessionView]
}

func (outcomeQuotaPrepared) isOutcome() {}
func (outcomeQuotaChanged) isOutcome()  {}
func (outcomeSubmitted) isOutcome()     {}

//sumtype:decl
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
	abort           async.AbortHandle
	view            client.ManagedSessionView
	user            string
	completed       string
	evidenceOrdinal *uint64
	answerOnly      bool
	// taskEvidence is the session evidence of the view the running task was
	// given, used to hold a panicked task that has not received new evidence.
	taskEvidence quotaEvidence
}

// release gives up the admission a Resolving request holds. Rust drops it
// with the request; Go releases it wherever the request leaves the map.
func (p *pending) release() {
	if resolving, ok := p.phase.(continuationPhaseResolving); ok {
		resolving.value.Release()
	}
}

type quotaRetry struct {
	waitForWork bool
	revision    *uint64
	failures    uint32
	after       time.Time
	// panicked holds the evidence of a task that panicked. Scheduling is
	// blocked while the same evidence is presented, even after the backoff.
	panicked      bool
	panicEvidence quotaEvidence
}

// quotaEvidence is the session evidence a quota task received: a new
// snapshot or connection observation is a new input that may recover it.
type quotaEvidence struct {
	snapshot             *core.ManagedSessionSnapshot
	operational          core.SharedSnapshot[core.RelayOperationalState]
	connected            bool
	connectionGeneration uint64
}

func quotaEvidenceOf(view *client.ManagedSessionView) quotaEvidence {
	evidence := quotaEvidence{connected: view.Connected, connectionGeneration: view.ConnectionGeneration}
	if view.Snapshot != nil {
		evidence.snapshot = view.Snapshot
		evidence.operational = view.Snapshot.Operational
	}
	return evidence
}

func (e quotaEvidence) assessmentRevision() *uint64 {
	assessment := e.operational.Get().Assessment
	if assessment == nil {
		return nil
	}
	revision := assessment.Revision
	return &revision
}

func (r quotaRetry) blocked(view *client.ManagedSessionView, now time.Time) bool {
	if r.panickedFor(view) {
		return true
	}
	if !equalOptions(r.revision, optionalAssessmentRevision(view)) {
		return false
	}
	return r.after.After(now) || r.waitForWork && view.Snapshot != nil && view.Snapshot.Operational.Get().QuotaMoveWorkInFlight()
}

func (r quotaRetry) panickedFor(view *client.ManagedSessionView) bool {
	return r.panicked && r.panicEvidence == quotaEvidenceOf(view)
}

func assessmentRevision(view *client.ManagedSessionView) (uint64, bool) {
	if view.Snapshot == nil {
		return 0, false
	}
	assessment := view.Snapshot.Operational.Get().Assessment
	if assessment == nil {
		return 0, false
	}
	return assessment.Revision, true
}

// optionalAssessmentRevision is `assessment_revision(view)` as an Option.
func optionalAssessmentRevision(view *client.ManagedSessionView) *uint64 {
	if revision, ok := assessmentRevision(view); ok {
		return &revision
	}
	return nil
}

// optionalOrdinal is `evidence_ordinal(view)` as an Option.
func optionalEvidenceOrdinal(view *client.ManagedSessionView) *uint64 {
	if ordinal, ok := evidenceOrdinal(view); ok {
		return &ordinal
	}
	return nil
}

// debugOptionalInt64 is `{:?}` of an `Option<i64>`.
func debugOptionalInt64(value *int64) string {
	if value == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", *value)
}

// equalOptions is `Option<T> == Option<T>`.
func equalOptions[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func failedQuotaAttempt(retries map[string]quotaRetry, id string, view *client.ManagedSessionView) {
	retry := quotaRetry{revision: optionalAssessmentRevision(view)}
	retry.backoff(retries[id])
	retries[id] = retry
}

func (r *quotaRetry) backoff(previous quotaRetry) {
	r.failures = 1
	if equalOptions(previous.revision, r.revision) {
		r.failures = min(previous.failures, ^uint32(0)-1) + 1
	}
	// Retain the existing 30-second retry cadence and recovery policy ceiling.
	delay := core.BackoffDelay(30*time.Second, quotaRetryBackoffCeiling, r.failures)
	r.after = time.Now().Add(delay)
}

func panickedQuotaAttempt(retries map[string]quotaRetry, id string, evidence quotaEvidence) {
	retries[id] = quotaRetry{
		revision:      evidence.assessmentRevision(),
		failures:      1,
		panicked:      true,
		panicEvidence: evidence,
	}
}

// evidenceOrdinal is the latest write to a user message or reply. The
// transcript joins every fragment of a message ID into the item where it
// began, so a reply that began earlier can be written after a later one; the
// greatest Seq follows every write, wherever the item sits (#3205).
func evidenceOrdinal(view *client.ManagedSessionView) (uint64, bool) {
	if view.Snapshot == nil {
		return 0, false
	}
	latest, found := uint64(0), false
	for _, item := range view.Snapshot.Materialized.Transcript {
		switch item.Body.(type) {
		case core.TranscriptBodyUser, core.TranscriptBodyAgent:
			latest, found = max(latest, item.Seq()), true
		default:
		}
	}
	return latest, found
}

// Workers from this protocol on record turns the harness ends on its own and
// admit quota recovery by [`mj_core::activity::submit_blockers`] instead of raw
// background counts.
const endedTurnProtocol uint32 = 23

func currentRules(s *core.ManagedSessionSnapshot) bool {
	version := s.Operational.Get().RelayProtocolVersion
	return version != nil && *version >= endedTurnProtocol
}

// Keep goal recovery identical for a timed retry and a quota Move.
func goalResumesAfterQuota(s *core.RelayOperationalState) bool {
	return s.RelayProtocolVersion != nil && *s.RelayProtocolVersion >= endedTurnProtocol &&
		s.Goal.ResumableAfterQuota()
}

// The turn a check is about: the last prompted turn, or one the harness
// started and ended on its own.
type endedTurn struct {
	// The id `continuation.completed_command_id` carries for this turn.
	Key              string
	StartPosition    *uint64
	CompletedOrdinal uint64
	// CompletedAtMs is the earliest this host's time can have been when the
	// turn ended. A provider's "resets 4am" is read against it: a later time
	// could pass 4am while the worker's answer was on its way, and mean the
	// next day. A retry waits a minute past the reset, which covers a duration
	// counted from slightly too early.
	CompletedAtMs int64
	// How a prompted turn ended; a self-started turn has no outcome.
	Outcome    core.TurnOutcomeKind
	Diagnostic *core.TurnDiagnostic
}

func (e *endedTurn) quotaCandidate() bool {
	if e.Outcome == nil {
		return true
	}
	completed, ok := e.Outcome.(core.TurnOutcomeKindCompleted)
	return ok && !core.IsCapacityStopReason(completed.StopReason) &&
		core.ClassifyPromptCompletion(completed.StopReason) != core.PromptCompletionCancelled
}

func continuationEndedTurn(s *core.ManagedSessionSnapshot) (endedTurn, bool) {
	c := &s.Operational.Get().Continuation
	if currentRules(s) && c.HarnessTurn != nil && c.CompletedCommandID != nil && *c.CompletedCommandID == c.HarnessTurn.ID {
		turn := c.HarnessTurn
		start := turn.StartPosition
		return endedTurn{
			Key:              turn.ID,
			StartPosition:    &start,
			CompletedOrdinal: turn.SettledOrdinal,
			CompletedAtMs:    s.Clock.Earliest(turn.SettledAtMs),
		}, true
	}
	if t := s.Materialized.LastTurnOutcome; t != nil {
		return endedTurn{
			Key:              t.CommandID,
			StartPosition:    t.TurnStartPosition,
			CompletedOrdinal: t.CompletedOrdinal,
			CompletedAtMs:    s.Clock.Earliest(t.CompletedAtMs),
			Outcome:          t.Outcome,
			Diagnostic:       t.Diagnostic,
		}, true
	}
	return endedTurn{}, false
}

// What workers older than the ended-turn rules still require before a quota
// recovery is recorded or resumed.
func legacyQuiet(s *core.ManagedSessionSnapshot) bool {
	operational := s.Operational.Get()
	facts := operational.Facts()
	return core.IsQuiet(&facts) && len(operational.BackgroundCommands) == 0 && !operational.Goal.Active()
}

// Everything a quota recovery needs except the chance to submit a prompt.
func quotaAllowed(view *client.ManagedSessionView) bool {
	return len(quotaUnallowed(view)) == 0
}

// What [`quota_allowed`] found missing, by name.
func quotaUnallowed(view *client.ManagedSessionView) []string {
	s := view.Snapshot
	if s == nil {
		return []string{"no session snapshot"}
	}
	operational := s.Operational.Get()
	c := &operational.Continuation
	turn, hasTurn := continuationEndedTurn(s)
	turnMatches := hasTurn && c.CompletedCommandID != nil && *c.CompletedCommandID == turn.Key &&
		(unified(s) || turn.quotaCandidate())
	checks := []struct {
		blocked bool
		name    string
	}{
		{!view.Connected, "session is not connected"},
		{operational.RelayProtocolVersion == nil || *operational.RelayProtocolVersion < 20, "worker is too old for quota recovery"},
		{c.QuotaSuppressed, "quota recovery is suppressed (a user action cancelled it)"},
		{c.UserCommandID == nil, "no user request to continue"},
		{operational.Goal.BudgetLimited(), "goal budget is spent"},
		{len(s.Materialized.PendingElicitations) != 0, "a question is waiting for the user"},
		{!turnMatches, "the blocked turn is no longer the last one"},
	}
	var missing []string
	for _, check := range checks {
		if check.blocked {
			missing = append(missing, check.name)
		}
	}
	return missing
}

// A quota recovery may be recorded: a turn, background work or a goal does
// not stop that, since none of them gets past the limit.
func quotaSchedulable(view *client.ManagedSessionView) bool {
	return quotaAllowed(view) && view.Snapshot != nil && (currentRules(view.Snapshot) || legacyQuiet(view.Snapshot))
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
	reason := strings.Join(reasons, "; ")
	now := time.Now()
	previous, seen := q.value[session]
	if seen && previous.V1 == reason && now.Sub(previous.V0) < quotaSkipsEvery {
		return
	}
	changed := !seen || previous.V1 != reason
	slog.Info("a due quota recovery was not submitted",
		"session_id", session,
		"retry_at_ms", debugOptionalInt64(recovery.RetryAtMs),
		"reason", reason)
	if changed && logArg != nil {
		attempt := logArg.Start(
			session,
			"quota-recovery",
			"Can the quota recovery that is due be submitted now?",
			"Session activity facts and the stored quota recovery.",
		)
		answer := "Not yet."
		// serde_json's object keeps its keys sorted.
		technical, err := json.Marshal(map[string]any{"retry_at_ms": recovery.RetryAtMs, "refused_by": reasons})
		if err != nil {
			slog.Warn("could not encode the quota skip", "error", err.Error())
		} else {
			attempt.Update(&answer, technical)
		}
		attempt.Finish("deferred", fmt.Sprintf("The due quota recovery was not submitted: %s. It is checked again every minute.", reason))
		attempt.Release()
	}
	if q.value == nil {
		q.value = map[string]struct {
			V0 time.Time
			V1 string
		}{}
	}
	q.value[session] = struct {
		V0 time.Time
		V1 string
	}{now, reason}
}

func (q *quotaSkips) forget(session string) {
	delete(q.value, session)
}

func (q *quotaSkips) retain(live *liveSessions) {
	maps.DeleteFunc(q.value, func(id string, _ struct {
		V0 time.Time
		V1 string
	}) bool {
		return !live.ContainsKey(id)
	})
}

// A due quota recovery may be submitted now.
func quotaResumable(view *client.ManagedSessionView) bool {
	return len(quotaResumeBlockers(view)) == 0
}

// Why a due quota recovery cannot be submitted now, by name; empty when it can.
func quotaResumeBlockers(view *client.ManagedSessionView) []string {
	blockers := quotaUnallowed(view)
	if s := view.Snapshot; s != nil {
		if currentRules(s) {
			facts := s.Operational.Get().Facts()
			blockers = append(blockers, core.SubmitBlockers(&facts)...)
		} else if !legacyQuiet(s) {
			blockers = append(blockers, "the session is not quiet")
		}
	}
	return blockers
}

func unified(s *core.ManagedSessionSnapshot) bool {
	version := s.Operational.Get().RelayProtocolVersion
	return version != nil && *version >= core.Protocol
}

// A worker's current assessment says the turn hit a provider quota, and a
// recovery for that turn may be recorded. Workers older than the assessment
// protocol have no such assessment and are not recovered automatically.
func quotaAssessmentEligible(view *client.ManagedSessionView) bool {
	s := view.Snapshot
	if s == nil || !unified(s) {
		return false
	}
	assessment := s.Operational.Get().Assessment
	return assessment != nil && assessment.Current() && recoversQuota(assessment) && quotaSchedulable(view)
}

// recoversQuota is `a.action == Some(Action::RecoverQuota)`.
func recoversQuota(assessment *core.TurnAssessment) bool {
	return assessment.Action != nil && *assessment.Action == core.AssessmentActionRecoverQuota
}

func checkEligible(view *client.ManagedSessionView) bool {
	if !quotaAssessmentEligible(view) {
		return false
	}
	operational := view.Snapshot.Operational.Get()
	assessment := operational.Assessment
	recovery := operational.Continuation.QuotaRecovery
	return recovery == nil || recovery.CompletedCommandID != assessment.TurnID
}

func schedulingEligible(env *environment, id string, view *client.ManagedSessionView) bool {
	if unanswered(env, id) {
		return view.Connected
	}
	return checkEligible(view) && !finished(env, id, view)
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
	// Quota recovery is off for a recovering child. The daemon may record a
	// no-retry answer, but may not wait for a provider, start a Move or resume.
	claimAnswerOnly
	// Quota recovery is off, the session is gone, or another lifecycle
	// operation owns it.
	claimBlocked
)

func claimForMode(answerOnly bool) claim {
	if answerOnly {
		return claimAnswerOnly
	}
	return claimAllowed
}

func (c claim) answers() bool {
	return c == claimAllowed || c == claimAnswerOnly
}

func (c claim) modeChanged(answerOnly bool) bool {
	return c.answers() && c != claimForMode(answerOnly)
}

// lifecycleOwnership is the lifecycle operation running on a session, nil for
// none, and whether a Move owns the session.
func lifecycleOwnership(owner *runtimeStateOwner, session string) (running *activeLifecycle, moving bool) {
	running = owner.lifecycle[session]
	if running != nil && !running.isRunning() {
		running = nil
	}
	return running, (running != nil && running.kind == lifecycleKindMove) || sessionruntime.MoveOwnsSession(session)
}

// loginClaim is who owns a session for an expired-login failover: a Move, any
// other lifecycle operation or a removed session blocks it. It does not read
// the quota recovery setting: the worker's authentication retry the failover
// carries runs without Jev, and so without that setting.
func loginClaim(state *RuntimeState, session string) claim {
	return withOwner(state, func(owner *runtimeStateOwner) claim {
		running, moving := lifecycleOwnership(owner, session)
		switch {
		case moving:
			return claimMove
		case running != nil || !owner.controller().State.Sessions.ContainsKey(session):
			return claimBlocked
		}
		return claimAllowed
	})
}

func continuationClaim(state *RuntimeState, session string) claim {
	return withOwner(state, func(owner *runtimeStateOwner) claim {
		lifecycle, moving := lifecycleOwnership(owner, session)
		if moving {
			return claimMove
		}
		current := owner.controller()
		child, isChild := current.State.Subagents.Get(session)
		if lifecycle == nil && current.State.Sessions.ContainsKey(session) {
			if isChild && child.Kind.RecoversQuota() && !current.Config.QuotaRecoveryEnabled() {
				return claimAnswerOnly
			}
			if current.Config.QuotaRecoveryEnabled() && (!isChild || child.Kind.RecoversQuota()) {
				return claimAllowed
			}
		}
		return claimBlocked
	})
}

type environment struct {
	log         *core.DecisionLog
	control     sessionruntime.SessionManagerControl
	sessionGate *core.RecoveryGate
	schedules   *async.Mutex[map[string]schedule]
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
	// login is the expired-login failover's view of the daemon. Nil where a
	// service has no daemon behind it.
	login *loginSeams
}

type profileLookup = func(string) (string, bool)

type liveSessions = core.SnapshotMap[string, core.SessionRecord]

type reviewObserver = func(string, *client.ManagedSessionView)

func publish(tx *sessionruntime.CoalescedUpdateSender, environment *environment, sessionID string, view client.ManagedSessionView, checking bool) {
	if checking {
		if view.Snapshot != nil {
			// The view shares its snapshot with the copies the service keeps;
			// the marker goes on a copy, as Rust's by-value snapshot has it.
			snapshot := *view.Snapshot
			operational := *snapshot.Operational.Get()
			operational.Activity = core.ActivityState{Kind: core.ActivityStateCheckingQuota}
			snapshot.Operational = core.NewSharedSnapshot(operational)
			view.Snapshot = &snapshot
		}
	} else if view.Snapshot == nil {
		environment.review(sessionID, &view)
	} else if recovery := view.Snapshot.Operational.Get().Continuation.QuotaRecovery; recovery == nil || recovery.Submitted {
		environment.review(sessionID, &view)
	}
	tx.Send(sessionruntime.SessionManagerUpdate{SessionID: sessionID, View: view})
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
	service *core.JoinHandle[async.Result[feedEnd]]
}

// Rust: `UpdateFeed::new`.
func newUpdateFeed(updates sessionruntime.SessionManagerUpdates, service *core.JoinHandle[async.Result[feedEnd]]) updateFeed {
	return updateFeed{updates: updates, service: service}
}

// The next update. `Ok(None)` means the service stopped because shutdown
// was requested. An error means the session manager stopped without a
// shutdown request, or the service failed. After the end is reported,
// the feed stays pending. Cancel safe.
func (u *updateFeed) next(ctx context.Context) (sessionruntime.SessionManagerUpdate, bool, error) {
	if update, ok := u.updates.Recv(ctx); ok {
		return update, true, nil
	}
	if err := ctx.Err(); err != nil {
		return sessionruntime.SessionManagerUpdate{}, false, err
	}
	if u.service == nil {
		<-ctx.Done()
		return sessionruntime.SessionManagerUpdate{}, false, ctx.Err()
	}
	// The service holds the only sender and drops it as it finishes, so
	// its result is ready or about to be.
	end, err := u.service.Join(ctx)
	if ctx.Err() != nil && err != nil {
		return sessionruntime.SessionManagerUpdate{}, false, ctx.Err()
	}
	u.service = nil
	if err != nil {
		return sessionruntime.SessionManagerUpdate{}, false, fmt.Errorf("continuation service task failed: %w", err)
	}
	if end.Err != nil {
		return sessionruntime.SessionManagerUpdate{}, false, end.Err
	}
	switch end.Value {
	case feedEndShutdown:
		return sessionruntime.SessionManagerUpdate{}, false, nil
	case feedEndSessionManagerStopped:
		return sessionruntime.SessionManagerUpdate{}, false, errors.New("controller daemon session manager stopped")
	default:
		panic(fmt.Sprintf("unclassified feed end %d", end.Value))
	}
}

// Wait for the service after the daemon has cancelled it. An end that
// [`Self::next`] already reported is not reported again.
func (u *updateFeed) join(ctx context.Context) error {
	if u.service == nil {
		return nil
	}
	end, err := u.service.Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("continuation service task failed: %w", err)
	}
	if end.Err != nil {
		return end.Err
	}
	if end.Value == feedEndSessionManagerStopped {
		return errors.New("controller daemon session manager stopped")
	}
	return nil
}

func continuationSpawn(state *RuntimeState, input sessionruntime.SessionManagerUpdates, cancellation context.Context) updateFeed {
	environment := environment{
		control:     state.sessionManager,
		sessionGate: state.sessionGateField,
		schedules:   async.NewMutex(map[string]schedule{}),
		claim:       func(id string) claim { return continuationClaim(state, id) },
		live:        state.sessionRecords,
		quota: func(ctx context.Context, id string, view client.ManagedSessionView, answerOnly bool) (plan, error) {
			return prepare(ctx, state, id, &view, answerOnly)
		},
		childSwitchRuntime: state,
		moveRecovery:       state,
		login:              state.loginSeams(),
		startQuotaMove: func(ctx context.Context, request core.MoveSessionRequest, reason string, continuation core.QuotaMoveContinuation, admission *core.UpgradeWork) (core.MoveOutcome, error) {
			return state.startQuotaMove(ctx, request, reason, continuation, admission)
		},
		profile: func(id string) (string, bool) {
			return withOwner2(state, func(owner *runtimeStateOwner) (string, bool) {
				session, found := owner.controller().State.Sessions.Get(id)
				return session.LastProfile, found
			})
		},
		review: func(id string, view *client.ManagedSessionView) { state.ReviewHost().Observe(id, view) },
	}
	log, err := core.DecisionLogOpen(core.ControllerLogDir())
	if err != nil {
		slog.Warn("Jev diagnostic log unavailable", "error", err.Error())
	} else {
		environment.log = &log
	}
	updates, service := spawnIn(environment, input, cancellation)
	if environment.log != nil {
		// The log's owner closes it once nothing can write to it any more.
		goLogged("close the continuation decision log", func() {
			<-service.Done()
			environment.log.Close()
		})
	}
	return newUpdateFeed(updates, service)
}

func spawnIn(environment environment, input sessionruntime.SessionManagerUpdates, cancellation context.Context) (sessionruntime.SessionManagerUpdates, *core.JoinHandle[async.Result[feedEnd]]) {
	return spawnWithGate(environment, input, cancellation, core.UpgradeGate())
}

// sortedKeys is a BTreeMap's iteration order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// continuationJob is what a quota task of the service reports: the session,
// the generation that started it, and what it found.
type continuationJob struct {
	session string
	epoch   uint64
	outcome outcome
}

// seedResult is what an authorization seed task reports.
type seedResult struct {
	session  string
	frontier seedFrontier
	err      error
}

// seedFrontier is the transcript a seed read: the materialized frontier
// the store's evidence was checked against. The evidence depends on nothing
// else, so a worker that reconnects without new events is refused again.
type seedFrontier struct {
	ordinal uint64
	digest  string
}

func seedFrontierOf(view *client.ManagedSessionView) seedFrontier {
	return seedFrontier{
		ordinal: view.Snapshot.Materialized.AppliedEventOrdinal,
		digest:  view.Snapshot.Materialized.AppliedEventDigest,
	}
}

// continuationService is the state the service's loop owns. Only the loop's
// goroutine touches it: every fact has this one owner.
type continuationService struct {
	environment environment
	tx          sessionruntime.CoalescedUpdateSender
	gate        *core.Gate
	// ctx is the parent of the tasks the service starts; the service aborts
	// and joins them all before it returns.
	ctx context.Context

	// A refused admission must not consume a completed-turn trigger.
	admissionDeferred map[string]*string
	pending           map[string]*pending
	latest            map[string]client.ManagedSessionView
	retryAfter        map[string]quotaRetry
	skips             quotaSkips
	jobs              *async.JoinSet[continuationJob]
	seedJobs          *async.JoinSet[seedResult]
	seedAfter         map[string]time.Time
	// The expired-login failover of each session whose worker owes an
	// authentication retry (daemon_continuation_login.go). loginEvidence is
	// the stamp of the evidence the sessions were last woken for; loginViewSeq
	// counts the worker views the failover took in; loginReported the blocked
	// sessions last reported, by profile.
	login         map[string]*loginEntry
	loginJobs     *async.JoinSet[loginResult]
	loginEvidence loginEvidenceStamp
	loginViewSeq  uint64
	loginReported map[string][]string
	// seedInFlight holds the task of each session's running seed. Every
	// task reports to handleSeedResult, which removes it.
	seedInFlight map[string]uint64
	// seedRefused holds the transcript whose evidence refused the last seed:
	// no seed runs again until the session's transcript moves on.
	seedRefused   map[string]seedFrontier
	assessed      map[string]uint64
	rechecks      map[string]struct{}
	actionRecheck map[string]time.Time
	generation    uint64
	// preferRecheck alternates which of an update and a recheck goes first
	// when both are ready, as tokio's randomised select does not starve either.
	preferRecheck bool
}

func spawnWithGate(environment environment, input sessionruntime.SessionManagerUpdates, cancellation context.Context, gate *core.Gate) (sessionruntime.SessionManagerUpdates, *core.JoinHandle[async.Result[feedEnd]]) {
	tx, rx := sessionruntime.CoalescedUpdateChannel()
	task := core.Spawn(func() async.Result[feedEnd] {
		// The service holds the only sender; closing the feed's wake is
		// dropping it, so a consumer sees the end once the service has one.
		defer rx.Wake.Close()
		service := &continuationService{
			environment:       environment,
			tx:                tx,
			gate:              gate,
			ctx:               context.WithoutCancel(cancellation),
			admissionDeferred: map[string]*string{},
			pending:           map[string]*pending{},
			latest:            map[string]client.ManagedSessionView{},
			retryAfter:        map[string]quotaRetry{},
			jobs:              async.NewJoinSet[continuationJob](),
			seedJobs:          async.NewJoinSet[seedResult](),
			login:             map[string]*loginEntry{},
			loginJobs:         async.NewJoinSet[loginResult](),
			loginReported:     map[string][]string{},
			seedAfter:         map[string]time.Time{},
			seedInFlight:      map[string]uint64{},
			seedRefused:       map[string]seedFrontier{},
			assessed:          map[string]uint64{},
			rechecks:          map[string]struct{}{},
			actionRecheck:     map[string]time.Time{},
		}
		end := service.run(&input, cancellation)
		// Timed apart from the loop's own exit, so a slow join says whether
		// the loop or its checks held the daemon's shutdown.
		stopping := time.Now()
		seedJobs, jobs := service.seedJobs.Len(), service.jobs.Len()
		shutdownJoinSet(service.seedJobs)
		shutdownJoinSet(service.jobs)
		shutdownJoinSet(service.loginJobs)
		for _, p := range service.pending {
			p.release()
		}
		if took := time.Since(stopping); took >= 250*time.Millisecond {
			slog.Info("session update service stopped", "seed_jobs", seedJobs, "jobs", jobs, "duration_ms", took.Milliseconds())
		}
		return async.Result[feedEnd]{Value: end}
	})
	return *rx, task
}

// shutdownJoinSet is tokio's `JoinSet::shutdown`: abort every task and wait
// for each to finish.
func shutdownJoinSet[T any](set *async.JoinSet[T]) {
	set.AbortAll()
	for !set.IsEmpty() {
		set.JoinNext(context.Background())
	}
}

// run is the service's loop. Its select is biased: shutdown first, then an
// update, a finished seed task, a finished quota task and last the tick. A
// source that is ready is taken in that order, and the loop blocks only when
// none is.
func (s *continuationService) run(input *sessionruntime.SessionManagerUpdates, cancellation context.Context) feedEnd {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	// tokio's interval completes its first tick at once.
	tickDue := true
	for {
		if cancellation.Err() != nil {
			return feedEndShutdown
		}
		update, got, closed := s.nextUpdate(input)
		switch {
		case got:
			s.handleUpdate(update)
			continue
		case closed:
			return feedEndSessionManagerStopped
		}
		if result, ok := s.seedJobs.TryJoinNext(); ok {
			s.handleSeedResult(result)
			continue
		}
		if result, ok := s.loginJobs.TryJoinNext(); ok {
			s.handleLoginResult(result)
			continue
		}
		if result, ok := s.jobs.TryJoinNext(); ok {
			s.handleJobResult(result)
			continue
		}
		if tickDue {
			tickDue = false
			s.handleTick()
			continue
		}
		select {
		case <-cancellation.Done():
		case <-input.Wake.Ready():
		case <-s.seedJobs.Ready():
		case <-s.loginJobs.Ready():
		case <-s.jobs.Ready():
		case <-ticker.C:
			tickDue = true
		}
	}
}

// nextUpdate is the loop's update arm: a session manager update, or the
// stored view of a session that asked for a recheck. closed says the manager
// stopped with nothing left to deliver.
func (s *continuationService) nextUpdate(input *sessionruntime.SessionManagerUpdates) (update sessionruntime.SessionManagerUpdate, got bool, closed bool) {
	s.preferRecheck = !s.preferRecheck
	if s.preferRecheck {
		if update, got = s.nextRecheck(); got {
			return update, true, false
		}
	}
	update, got, closed = input.TryRecvDetailed()
	if got || closed {
		return update, got, closed && !got
	}
	if !s.preferRecheck {
		update, got = s.nextRecheck()
	}
	return update, got, false
}

// nextRecheck pops the first session that asked for a recheck and still has a
// view.
func (s *continuationService) nextRecheck() (sessionruntime.SessionManagerUpdate, bool) {
	for len(s.rechecks) > 0 {
		id := slices.Min(slices.Collect(maps.Keys(s.rechecks)))
		delete(s.rechecks, id)
		if view, found := s.latest[id]; found {
			return sessionruntime.SessionManagerUpdate{SessionID: id, View: view}, true
		}
	}
	return sessionruntime.SessionManagerUpdate{}, false
}

func (s *continuationService) publish(id string, view client.ManagedSessionView, checking bool) {
	publish(&s.tx, &s.environment, id, view, checking)
}

func (s *continuationService) nextEpoch() uint64 {
	s.generation++
	return s.generation
}

func (s *continuationService) recheckAfterClaimChange(id string, p *pending) {
	delete(s.retryAfter, id)
	completed := p.completed
	s.admissionDeferred[id] = &completed
	s.rechecks[id] = struct{}{}
}

func (s *continuationService) handleUpdate(update sessionruntime.SessionManagerUpdate) {
	env := &s.environment
	if update.RawObservation != nil {
		s.tx.StashObservation(update.SessionID, *update.RawObservation)
	}
	id := update.SessionID
	view := update.View
	s.latest[id] = view
	s.observeLogin(id, &view)
	// A fenced in-place Move has no daemon-side owner while its lifecycle is
	// gone. A fresh worker connection is the point where a recreated store or a
	// settled reload can be reconciled by the Move controller.
	if view.Connected && view.ConnectionGeneration != 0 && env.moveRecovery != nil &&
		env.moveRecovery.hasFencedInPlaceMove(id, view.ConnectionGeneration) {
		recovery := env.moveRecovery
		sessionID := id
		generation := view.ConnectionGeneration
		goLogged("recover a fenced in-place Move", func() {
			if _, err := recovery.maybeRecoverFencedInPlaceMove(context.WithoutCancel(s.ctx), sessionID, &generation, false, nil); err != nil {
				slog.Debug("in-place Move recovery was not admitted", "session_id", sessionID, "error", err.Error())
			}
		})
	}
	if snapshot := view.Snapshot; snapshot != nil && snapshot.Operational.Get().AssessmentContext != nil {
		delete(s.seedRefused, id)
	} else if snapshot != nil && unified(snapshot) && view.Connected && s.seedDue(id, &view) {
		if seedWork, err := s.gate.EnterUnlessDraining("seed Jev authorization"); err == nil {
			s.seedAfter[id] = time.Now().Add(60 * time.Second)
			delete(s.seedRefused, id)
			s.seedInFlight[id] = s.startSeed(id, &view, seedWork)
		}
	}
	var completed *string
	if view.Snapshot != nil {
		if turn, ok := continuationEndedTurn(view.Snapshot); ok {
			key := turn.Key
			completed = &key
		}
	}
	if p := s.pending[id]; p != nil {
		owner := env.claim(id)
		sameFrontier := owner == claimForMode(p.answerOnly) && view.Snapshot != nil &&
			equalOptions(view.Snapshot.Operational.Get().Continuation.UserCommandID, &p.user) &&
			equalOptions(view.Snapshot.Operational.Get().Continuation.CompletedCommandID, &p.completed) &&
			equalOptions(optionalEvidenceOrdinal(&view), p.evidenceOrdinal)
		if sameFrontier && schedulingEligible(env, id, &view) {
			p.view = view
			s.publish(id, view, true)
			return
		}
		if _, submitting := p.phase.(continuationPhaseSubmitting); submitting {
			// Submission owns its acceptance and remaining control
			// transition until the task settles, even if stale.
			s.publish(id, view, false)
			return
		}
		previous := p
		delete(s.pending, id)
		// A disconnected provider watch is deferred durable work,
		// not a failed scheduling attempt.
		if owner.modeChanged(previous.answerOnly) {
			s.recheckAfterClaimChange(id, previous)
		} else if _, waiting := previous.phase.(continuationPhaseWaitingQuota); waiting {
			deferred := previous.completed
			s.admissionDeferred[id] = &deferred
		} else {
			failedQuotaAttempt(s.retryAfter, id, &previous.view)
		}
		previous.abort.Abort()
		previous.release()
	}
	// The worker's assessment decides whether the turn hit a quota; each
	// assessment revision is acted on once.
	var workerAssessment *core.TurnAssessment
	if view.Snapshot != nil && unified(view.Snapshot) {
		if assessment := view.Snapshot.Operational.Get().Assessment; assessment != nil && assessment.Current() && recoversQuota(assessment) {
			workerAssessment = assessment
		}
	}
	now := time.Now()
	newCompletion := false
	if workerAssessment != nil {
		revision, assessedBefore := s.assessed[id]
		newCompletion = !assessedBefore || revision != workerAssessment.Revision
	}
	retry, retrying := s.retryAfter[id]
	retryBlocked := retrying && retry.blocked(&view, now)
	if key, deferred := s.admissionDeferred[id]; deferred && !equalOptions(key, completed) {
		delete(s.admissionDeferred, id)
	}
	_, admissionRetry := s.admissionDeferred[id]
	reconcile := unanswered(env, id)
	// Reconciling an unanswered schedule does not need the claim, but an
	// answer-only claim still decides what the reconciliation may plan.
	owner := env.claim(id)
	if !retryBlocked && (reconcile || newCompletion || admissionRetry || retrying) &&
		schedulingEligible(env, id, &view) && (reconcile || owner.answers()) {
		upgradeWork, err := s.gate.EnterUnlessDraining("quota assessment")
		if err != nil {
			failedQuotaAttempt(s.retryAfter, id, &view)
			s.admissionDeferred[id] = completed
			s.publish(id, view, false)
			return
		}
		// Commit the processed frontier only after this decision can run.
		// Disconnection and refused admission preserve it.
		if !reconcile && workerAssessment != nil {
			s.assessed[id] = workerAssessment.Revision
		}
		delete(s.admissionDeferred, id)
		epoch := s.nextEpoch()
		session := id
		quotaView := view
		var phase continuationPhase
		var abort async.AbortHandle
		if reconcile {
			abort = s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
				defer upgradeWork.Release()
				result, err := wait(ctx, env2(env), session, &quotaView, nil)
				return continuationJob{session, epoch, outcomeSubmitted{value: async.Result[*client.ManagedSessionView]{Value: result, Err: err}}}
			})
			phase = continuationPhaseSubmitting{}
		} else {
			taskWork := upgradeWork.Clone()
			resolve := env.quota
			answerOnly := owner == claimAnswerOnly
			abort = s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
				defer taskWork.Release()
				prepared, err := resolve(ctx, session, quotaView, answerOnly)
				return continuationJob{session, epoch, outcomeQuotaPrepared{value: async.Result[plan]{Value: prepared, Err: err}}}
			})
			phase = continuationPhaseResolving{value: upgradeWork}
		}
		var user string
		if view.Snapshot != nil {
			if userCommand := view.Snapshot.Operational.Get().Continuation.UserCommandID; userCommand != nil {
				user = *userCommand
			}
		}
		completedKey := ""
		if completed != nil {
			completedKey = *completed
		}
		s.pending[id] = &pending{
			phase:           phase,
			generation:      epoch,
			abort:           abort,
			view:            view,
			user:            user,
			completed:       completedKey,
			evidenceOrdinal: optionalEvidenceOrdinal(&view),
			answerOnly:      owner == claimAnswerOnly,
			taskEvidence:    quotaEvidenceOf(&view),
		}
		s.publish(id, view, true)
		return
	}
	s.publish(id, view, false)
}

// env2 is the environment a task of the service runs against: a copy, as
// Rust's `environment.clone()` hands each task its own.
func env2(env *environment) *environment {
	copied := *env
	return &copied
}

// seedDue says whether a seed may start for the session's view, which has
// a snapshot: none is running, the transcript is not one whose evidence
// was refused, and the retry delay since the last start has passed. The
// delay holds even when the transcript moves, as it does on every event of
// a running turn.
func (s *continuationService) seedDue(id string, view *client.ManagedSessionView) bool {
	if _, running := s.seedInFlight[id]; running {
		return false
	}
	if refused, found := s.seedRefused[id]; found && refused == seedFrontierOf(view) {
		return false
	}
	at, found := s.seedAfter[id]
	return !found || !at.After(time.Now())
}

// startSeed seeds the session's authorization context from the evidence the
// store retained, on a task of its own that holds seedWork until it ends,
// and returns the task's ID.
func (s *continuationService) startSeed(id string, view *client.ManagedSessionView, seedWork *core.UpgradeWork) uint64 {
	control := s.environment.control
	session := id
	snapshot := view.Snapshot
	frontier := seedFrontierOf(view)
	operational := snapshot.Operational.Get()
	expected := core.RelayCursor{Ordinal: operational.LatestOrdinal, Digest: operational.LatestDigest}
	sessionID := snapshot.Materialized.SessionID
	appliedOrdinal := snapshot.Materialized.AppliedEventOrdinal
	appliedDigest := snapshot.Materialized.AppliedEventDigest
	return s.seedJobs.Spawn(s.ctx, func(ctx context.Context) seedResult {
		defer seedWork.Release()
		err := func() error {
			evidence, err := seedEvidence(ctx, sessionID, appliedOrdinal, appliedDigest)
			if err != nil {
				return err
			}
			history := core.ContextHistory{
				Messages:                evidence.Messages,
				AuthorizationComplete:   true,
				AssistantHistoryOmitted: evidence.AssistantHistoryOmitted,
			}
			handle, err := control.WaitForSession(ctx, session, 5*time.Second)
			if err != nil {
				return err
			}
			if _, err := handle.Submit(ctx, fmt.Sprintf("assessment-seed-%d", expected.Ordinal),
				core.RelayCommandSeedAssessmentContext{Expected: expected, Context: history}); err != nil {
				return err
			}
			return handle.SyncNow(ctx)
		}()
		return seedResult{session: session, frontier: frontier, err: err}
	}).ID()
}

func (s *continuationService) handleSeedResult(result async.JoinResult[seedResult]) {
	// A panicked or aborted task reports no session, so find it by task.
	maps.DeleteFunc(s.seedInFlight, func(_ string, task uint64) bool { return task == result.ID })
	var refusal *transcript.EvidenceRefusal
	switch {
	case result.Err == nil && errors.As(result.Value.err, &refusal):
		id := result.Value.session
		// Record the refusal only for the transcript the session still
		// shows and while it still needs a seed.
		if view, found := s.latest[id]; found && view.Snapshot != nil &&
			view.Snapshot.Operational.Get().AssessmentContext == nil && seedFrontierOf(&view) == result.Value.frontier {
			s.seedRefused[id] = result.Value.frontier
		}
		slog.Warn("Jev authorization seed refused until the transcript changes", "session_id", id, "error", result.Value.err.Error())
	case result.Err == nil && result.Value.err != nil:
		slog.Warn("Jev authorization seed unavailable", "session_id", result.Value.session, "error", result.Value.err.Error())
	case result.Err != nil && !errors.Is(result.Err, async.ErrAborted):
		slog.Error("Jev authorization seed task failed", "error", result.Err.Error())
	}
}

func releaseMoveReservation(planned plan) {
	if move, ok := planned.(planMove); ok && move.reservation != nil {
		move.reservation.Release()
	}
}

func releasePreparedMove(outcome outcome) {
	if prepared, ok := outcome.(outcomeQuotaPrepared); ok {
		releaseMoveReservation(prepared.value.Value)
	}
}

func (s *continuationService) handleJobResult(result async.JoinResult[continuationJob]) {
	env := &s.environment
	if result.Err != nil {
		releasePreparedMove(result.Value.outcome)
		if errors.Is(result.Err, async.ErrAborted) {
			return
		}
		slog.Error("quota recovery task failed", "error", result.Err.Error())
		for _, id := range sortedKeys(s.pending) {
			if p := s.pending[id]; p.abort.ID() == result.ID {
				delete(s.pending, id)
				panickedQuotaAttempt(s.retryAfter, id, p.taskEvidence)
				s.publish(id, p.view, false)
				p.release()
				break
			}
		}
		return
	}
	id, epoch := result.Value.session, result.Value.epoch
	p := s.pending[id]
	if p == nil || p.generation != epoch {
		releasePreparedMove(result.Value.outcome)
		return
	}
	delete(s.pending, id)
	// The request ends here, with its admission, unless a branch below puts
	// it back in the map: that branch says so by setting kept.
	kept := false
	defer func() {
		if !kept {
			p.release()
		}
	}()
	if latest, found := s.latest[id]; found &&
		(!equalOptions(optionalEvidenceOrdinal(&latest), p.evidenceOrdinal) ||
			!equalOptions(optionalAssessmentRevision(&latest), optionalAssessmentRevision(&p.view))) {
		s.rechecks[id] = struct{}{}
	}
	switch outcome := result.Value.outcome.(type) {
	case outcomeQuotaChanged:
		if outcome.value.Err != nil {
			slog.Warn("quota publication wait failed", "session_id", id, "error", outcome.value.Err.Error())
			failedQuotaAttempt(s.retryAfter, id, &p.view)
			s.publish(id, p.view, false)
			return
		}
		owner := env.claim(id)
		if owner != claimAllowed || owner != claimForMode(p.answerOnly) || !quotaSchedulable(&p.view) {
			if owner.modeChanged(p.answerOnly) {
				s.recheckAfterClaimChange(id, p)
			} else {
				failedQuotaAttempt(s.retryAfter, id, &p.view)
			}
			s.publish(id, p.view, false)
			return
		}
		work, err := s.gate.EnterUnlessDraining("quota recovery")
		if err != nil {
			failedQuotaAttempt(s.retryAfter, id, &p.view)
			completed := p.completed
			s.admissionDeferred[id] = &completed
			s.publish(id, p.view, false)
			return
		}
		session := id
		view := p.view
		taskWork := work.Clone()
		resolve := env.quota
		answerOnly := p.answerOnly
		p.phase = continuationPhaseResolving{value: work}
		p.taskEvidence = quotaEvidenceOf(&view)
		p.abort = s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
			defer taskWork.Release()
			prepared, err := resolve(ctx, session, view, answerOnly)
			return continuationJob{session, epoch, outcomeQuotaPrepared{value: async.Result[plan]{Value: prepared, Err: err}}}
		})
		s.pending[id] = p
		kept = true
	case outcomeQuotaPrepared:
		if errors.Is(outcome.value.Err, controller.ErrQuotaMoveBusy) {
			s.deferQuotaMove(id, p)
			return
		}
		kept = s.handlePrepared(id, epoch, p, outcome.value)
	case outcomeSubmitted:
		if errors.Is(outcome.value.Err, controller.ErrQuotaMoveBusy) {
			s.deferQuotaMove(id, p)
			return
		}
		if outcome.value.Err == nil {
			delete(s.retryAfter, id)
			view := p.view
			if outcome.value.Value != nil {
				view = *outcome.value.Value
			} else if latest, found := s.latest[id]; found {
				view = latest
			}
			s.latest[id] = view
			s.rechecks[id] = struct{}{}
			s.tx.Send(sessionruntime.SessionManagerUpdate{SessionID: id, View: view})
		} else {
			slog.Warn("quota recovery not submitted", "session_id", id, "error", outcome.value.Err.Error())
			failedQuotaAttempt(s.retryAfter, id, &p.view)
			s.publish(id, p.view, false)
		}
	}
}

// A worker update can settle the work without changing the assessment.
// The tick also covers completion racing preparation or admission.
func (s *continuationService) deferQuotaMove(id string, p *pending) {
	retry := quotaRetry{revision: optionalAssessmentRevision(&p.view), waitForWork: true}
	latest := s.latest[id]
	if !retry.blocked(&latest, time.Now()) {
		// Work may already have finished. Recheck once on the next tick.
		// Repeated refusals without visible work (e.g. a terminal write
		// only the worker sees) must not restage a Move on every tick.
		retry.backoff(s.retryAfter[id])
		if retry.failures == 1 {
			retry.after = time.Time{}
		}
	}
	s.retryAfter[id] = retry
	slog.Info("quota Move deferred until active work finishes", "session_id", id)
	// Submission may have outlived the turn that triggered it.
	s.publish(id, latest, false)
}

// handlePrepared acts on what the quota resolver planned for a session and
// reports whether it put the request back in the map.
func (s *continuationService) handlePrepared(id string, epoch uint64, p *pending, result async.Result[plan]) (kept bool) {
	env := &s.environment
	owner := env.claim(id)
	if result.Err == nil {
		switch planned := result.Value.(type) {
		case planObsolete:
			delete(s.retryAfter, id)
			s.publish(id, p.view, false)
			return false
		case planPending:
			if owner == claimAllowed && owner == claimForMode(p.answerOnly) {
				// The turn is durable and will be reconsidered after a restart.
				// Waiting for a provider must not hold daemon handoff admission.
				p.release()
				p.phase = continuationPhaseWaitingQuota{}
				session := id
				wait := planned.value
				p.taskEvidence = quotaEvidenceOf(&p.view)
				p.abort = s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
					err := wait.wait(ctx)
					return continuationJob{session, epoch, outcomeQuotaChanged{value: async.Result[struct{}]{Err: err}}}
				})
				s.publish(id, p.view, true)
				s.pending[id] = p
				return true
			}
		case planWait, planMove:
			allowed := owner == claimForMode(p.answerOnly)
			if _, moving := planned.(planMove); moving {
				allowed = allowed && owner == claimAllowed
			}
			if allowed && quotaSchedulable(&p.view) {
				session := id
				view := p.view
				resolving, _ := p.phase.(continuationPhaseResolving)
				// Child staging and admitted Moves own their own lifecycle
				// admission: the task takes this one over and releases it.
				work := resolving.value
				gate := s.gate
				taskEnv := env2(env)
				scheduled := result.Value
				p.phase = continuationPhaseSubmitting{}
				p.taskEvidence = quotaEvidenceOf(&view)
				p.abort = s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
					submitted, err := quotaSchedule(ctx, taskEnv, session, view, scheduled, gate, work)
					return continuationJob{session, epoch, outcomeSubmitted{value: async.Result[*client.ManagedSessionView]{Value: submitted, Err: err}}}
				})
				s.pending[id] = p
				return true
			}
		}
	}
	releaseMoveReservation(result.Value)
	if result.Err == nil && owner.modeChanged(p.answerOnly) {
		s.recheckAfterClaimChange(id, p)
	} else {
		slog.Warn("quota recovery could not be scheduled", "session_id", id, "result", describePlanResult(result))
		failedQuotaAttempt(s.retryAfter, id, &p.view)
	}
	s.publish(id, p.view, false)
	return false
}

// describePlanResult is `{result:?}` of a `Result<Box<Plan>>`, as far as the
// log line reads it: the plan's variant, or the error.
func describePlanResult(result async.Result[plan]) string {
	if result.Err != nil {
		return "Err(" + result.Err.Error() + ")"
	}
	return fmt.Sprintf("Ok(%T)", result.Value)
}

func (s *continuationService) handleTick() {
	env := &s.environment
	gate := s.gate
	if !gate.IsDraining() {
		for _, id := range sortedKeys(s.admissionDeferred) {
			view, found := s.latest[id]
			if !found {
				continue
			}
			retry, retrying := s.retryAfter[id]
			if retrying && retry.blocked(&view, time.Now()) {
				continue
			}
			if schedulingEligible(env, id, &view) &&
				(unanswered(env, id) || env.claim(id).answers()) {
				s.rechecks[id] = struct{}{}
			}
		}
		for _, id := range sortedKeys(s.retryAfter) {
			retry := s.retryAfter[id]
			if _, busy := s.pending[id]; busy {
				continue
			}
			view, found := s.latest[id]
			if !found {
				continue
			}
			if retry.blocked(&view, time.Now()) {
				continue
			}
			if schedulingEligible(env, id, &view) &&
				(unanswered(env, id) || env.claim(id).answers()) {
				s.rechecks[id] = struct{}{}
			}
		}
	}
	if gate.IsDraining() {
		var waiting []string
		for _, id := range sortedKeys(s.pending) {
			if _, isWaiting := s.pending[id].phase.(continuationPhaseWaitingQuota); isWaiting {
				waiting = append(waiting, id)
			}
		}
		for _, id := range waiting {
			p := s.pending[id]
			delete(s.pending, id)
			p.abort.Abort()
			completed := p.completed
			s.admissionDeferred[id] = &completed
			s.publish(id, p.view, false)
		}
	}
	invalid := map[string]claim{}
	for _, id := range sortedKeys(s.pending) {
		p := s.pending[id]
		_, submitting := p.phase.(continuationPhaseSubmitting)
		owner := env.claim(id)
		if owner != claimForMode(p.answerOnly) && !submitting {
			invalid[id] = owner
		}
	}
	for _, id := range sortedKeys(invalid) {
		p := s.pending[id]
		delete(s.pending, id)
		if invalid[id].modeChanged(p.answerOnly) {
			s.recheckAfterClaimChange(id, p)
		} else if _, waiting := p.phase.(continuationPhaseWaitingQuota); waiting {
			completed := p.completed
			s.admissionDeferred[id] = &completed
		} else {
			failedQuotaAttempt(s.retryAfter, id, &p.view)
		}
		p.abort.Abort()
		s.publish(id, p.view, false)
		p.release()
	}
	for _, id := range sortedKeys(s.latest) {
		s.dueRecovery(id)
	}
	for _, id := range sortedKeys(s.latest) {
		view := s.latest[id]
		seedDue := view.Snapshot != nil && view.Snapshot.Operational.Get().AssessmentContext == nil && s.seedDue(id, &view)
		_, busy := s.pending[id]
		if view.Snapshot != nil && unified(view.Snapshot) && (schedulingEligible(env, id, &view) || seedDue) && !busy {
			if at, found := s.actionRecheck[id]; !found || !at.After(time.Now()) {
				s.actionRecheck[id] = time.Now().Add(30 * time.Second)
				s.rechecks[id] = struct{}{}
			}
		}
	}
	live := env.live()
	keepLive := func(id string) bool { return live.ContainsKey(id) }
	maps.DeleteFunc(s.admissionDeferred, func(id string, _ *string) bool { return !keepLive(id) })
	maps.DeleteFunc(s.rechecks, func(id string, _ struct{}) bool { return !keepLive(id) })
	maps.DeleteFunc(s.latest, func(id string, _ client.ManagedSessionView) bool { return !keepLive(id) })
	maps.DeleteFunc(s.retryAfter, func(id string, _ quotaRetry) bool { return !keepLive(id) })
	schedules := env.schedules.Lock()
	maps.DeleteFunc(*schedules, func(id string, _ schedule) bool { return !keepLive(id) })
	env.schedules.Unlock()
	s.skips.retain(&live)
	s.tickLogin(keepLive)
	maps.DeleteFunc(s.assessed, func(id string, _ uint64) bool { return !keepLive(id) })
	maps.DeleteFunc(s.actionRecheck, func(id string, _ time.Time) bool { return !keepLive(id) })
	maps.DeleteFunc(s.seedAfter, func(id string, _ time.Time) bool { return !keepLive(id) })
	maps.DeleteFunc(s.seedRefused, func(id string, _ seedFrontier) bool { return !keepLive(id) })
}

// dueRecovery resumes or clears a recorded quota recovery whose time has
// come, naming every refusal to do so.
func (s *continuationService) dueRecovery(id string) {
	env := &s.environment
	view := s.latest[id]
	if _, busy := s.pending[id]; busy {
		return
	}
	if retry, retrying := s.retryAfter[id]; retrying && retry.blocked(&view, time.Now()) {
		return
	}
	if view.Snapshot == nil {
		return
	}
	recovery := view.Snapshot.Operational.Get().Continuation.QuotaRecovery
	if recovery == nil || recovery.Submitted {
		return
	}
	// A timed record survives a Move; any other owner of the session clears it.
	// One snapshot feeds both decisions: a Move that fails between two reads
	// would clear a record whose session is free again.
	owner := env.claim(id)
	profile, hasProfile := env.profile(id)
	clearIt := (recovery.RetryAtMs != nil && (owner == claimBlocked || owner == claimAnswerOnly)) || !hasProfile || profile != recovery.ProfileID
	if unanswered(env, id) {
		return
	}
	if !clearIt && (recovery.RetryAtMs == nil || *recovery.RetryAtMs > core.EpochMillis()) {
		return
	}
	// Due from here on: every refusal to submit is named, once a minute.
	var refusal []string
	if !clearIt {
		refusal = quotaResumeBlockers(&view)
	}
	switch {
	case owner == claimMove && !clearIt:
		refusal = append(refusal, "a Move owns the session")
	case owner == claimBlocked && !clearIt:
		refusal = append(refusal, "quota recovery is off or another lifecycle operation owns the session")
	}
	if clearIt && !view.Connected {
		refusal = append(refusal, "session is not connected")
	}
	if len(refusal) > 0 {
		s.skips.note(env.log, id, recovery, refusal)
		return
	}
	epoch := s.nextEpoch()
	upgradeWork, err := s.gate.EnterUnlessDraining("quota continuation")
	if err != nil {
		s.skips.note(env.log, id, recovery, []string{"the daemon is draining for an upgrade"})
		return
	}
	s.skips.forget(id)
	session := id
	current := view
	taskEnv := env2(env)
	abort := s.jobs.Spawn(s.ctx, func(ctx context.Context) continuationJob {
		defer upgradeWork.Release()
		resumed, err := resume(ctx, taskEnv, session, &current, clearIt)
		return continuationJob{session, epoch, outcomeSubmitted{value: async.Result[*client.ManagedSessionView]{Value: resumed, Err: err}}}
	})
	s.pending[id] = &pending{
		phase:           continuationPhaseSubmitting{},
		generation:      epoch,
		abort:           abort,
		view:            view,
		user:            recovery.UserCommandID,
		completed:       recovery.CompletedCommandID,
		evidenceOrdinal: optionalEvidenceOrdinal(&view),
		taskEvidence:    quotaEvidenceOf(&view),
	}
}

// seedEvidence is the retained authorization evidence of a session, read off
// the loop. The seed task already holds an upgrade admission, so this reads
// on a plain blocking task, not under the database operation's own.
func seedEvidence(ctx context.Context, sessionID string, ordinal uint64, digest string) (core.ContinuationEvidence, error) {
	type loaded struct {
		evidence core.ContinuationEvidence
		err      error
	}
	read, err := core.SpawnBlockingIn(ctx, func() loaded {
		evidence, err := store.LoadContinuationEvidence(sessionID, ordinal, digest)
		return loaded{evidence, err}
	}).Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return core.ContinuationEvidence{}, ctx.Err()
		}
		return core.ContinuationEvidence{}, fmt.Errorf("collect retained authorization: %w", err)
	}
	return read.evidence, read.err
}
