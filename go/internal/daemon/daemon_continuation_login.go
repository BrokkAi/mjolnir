// Automatic failover of a session whose login the provider refused for good.
//
// A session whose turn failed authentication keeps its work: the worker owes
// the turn a retry (RelayOperationalState.AuthenticationRetryIntent) and
// makes it once a usable login reaches it. When no usable login ever will,
// because the daemon's own renewal was refused too, the session moves to
// another profile of its harness and the worker's retry runs on that login.
//
// The continuation service is the owner of that automatic Move, as it is of
// the quota Move. It acts only when three independent facts hold for the
// session's profile P and the failed turn (ordinal O, access-token hash F):
//
//	(a) the credential reconciliation of the turn concluded that P's current
//	    login is the refused one (core.LoginFailureVerdictRefused);
//	(b) the daemon's grant renewal of P was refused for good for a check that
//	    covered F (accounts.QuotaReportPublication.TerminallyRefused);
//	(c) the worker still publishes F as its authentication retry intent, and
//	    can carry the retry through a Move (core.HarnessKind.LoginRecoveryMoveProtocol).
//
// Any other verdict (still deciding, renewed, a retry owed on a renewed
// login, no reconciliation) and any transient renewal failure waits. It runs
// without Jev, so it does not read the quota recovery setting: the worker's
// authentication retry that it carries runs without Jev too.
//
// A session's failover is a decision owed or not, derived and never flagged.
// Each entry keeps the loginDecisionInput its last attempt read; the decision
// is owed when the input now differs, or when the wait the last result named
// is a backoff that is due. The wait is one of:
//
//	change   the facts do not hold yet, or nothing can be done with them (the
//	         model is unknown, the session works on a view that shows it); a
//	         change of the input ends it
//	blocked  a change wait for the facts holding and the candidate pool read
//	         with no destination that can take the session: none drawn, or every
//	         one refused for a lasting reason; the only wait the quota
//	         publications count as blocked
//	backoff  a failure that no event will end (a store or login read error, a
//	         candidate whose discovery failed, a Move that failed, a busy
//	         refusal on a view that looks runnable); a change of the session's
//	         own facts or the backoff ends it, and a change of the evidence
//	         alone does not
//
// A change wait has no timer of its own, and does not need one: the evidence
// stamp is part of the input, and every accepted quota report notes evidence
// whether or not its content changed (policy.publishReportsWithEvidence). The
// poller reports each profile it does not hold every accounts.QuotaRefreshInterval,
// so while any profile is polled a change or blocked wait is decided again at
// least once per report interval. A fact the input does not version (a
// destination's quota reset passing on the clock, a health mark expiring) is
// therefore read again within that interval.
//
// and a decision ends for good when the Move started, the failed turn needs no
// failover, or the person cancelled the Move.
//
// One decision runs at a time per session, in a job off the loop. Confirming
// the facts and preparing the Move can take long and are restartable, so they
// run outside the upgrade admission; the handoff cancels them. Only the start
// of the Move holds it.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// loginBinding names the failed turn a failover acts for.
type loginBinding struct {
	profile     string
	ordinal     uint64
	fingerprint string
}

// loginDecisionInput is everything one decision reads of the session, the
// daemon's evidence and the failed turn, as values that compare. The loop
// projects the latest view into it (loginInput); a decision is handed it and
// nothing else of the view, so a field outside it can neither be read nor
// fail to wake the decision. An attempt stores the input it started with, and
// the decision is owed again when the input now differs (a backoff wait looks
// at the session's own facts only; see loginEntry.owed).
type loginDecisionInput struct {
	session  loginSessionInput
	evidence loginEvidenceStamp
}

// loginSessionInput is what one decision reads of the session itself.
type loginSessionInput struct {
	binding loginBinding
	// turnCommandID is the failed turn's command, which names its profile in
	// the store.
	turnCommandID string
	connected     bool
	// connectionGeneration changes with every relay connection, so a
	// reconnect folded into one view still counts as a change.
	connectionGeneration uint64
	// The session's effective model and effort, as core.EffectiveSessionConfigFromOperational
	// reads them; absent is empty with its flag false.
	model     string
	hasModel  bool
	effort    string
	hasEffort bool
	// safeToMove is the worker's own answer for this Move purpose, the one
	// the Move's preparation and execution apply.
	safeToMove bool
}

type loginConfirmationKind int

const (
	// The facts do not hold (yet).
	loginNotConfirmed loginConfirmationKind = iota
	// Both daemon facts hold for the failed turn.
	loginConfirmed
	// The failed turn no longer needs a failover: the session moved on, it is
	// not one a failover moves, or the person cancelled the Move for it.
	loginObsolete
)

type loginConfirmation struct {
	kind   loginConfirmationKind
	reason string
}

type loginMoveKind int

const (
	loginMoved loginMoveKind = iota
	// The candidate pool was read and no destination can take the session:
	// none was drawn, or every one was refused for a lasting reason.
	loginMoveNoDestination
	// Nothing can be done until the input changes (not confirmed, the model
	// unknown).
	loginMoveWaits
	// A failure no event ends: the candidates could not be read, or a
	// destination's preparation failed for a reason that may pass.
	loginMoveRetries
	// The failed turn no longer needs a failover.
	loginMoveObsolete
	// The person cancelled the Move after it was accepted.
	loginMoveCancelled
	// A handoff is waiting: the Move is not started, and the session is
	// decided again once the gate admits work or the next daemon runs.
	loginMoveDeferred
)

// loginRefusal is one destination whose Move preparation was refused.
type loginRefusal struct {
	destination string
	text        string
	// structural is a typed refusal that no retry changes: the destination
	// cannot take this session as it is (controller.QuotaMoveSafetyRefusal).
	structural bool
}

type loginMoveResult struct {
	kind        loginMoveKind
	destination string
	reason      string
	refusals    []loginRefusal
}

// loginSeams is what the failover owner asks of the daemon.
type loginSeams struct {
	// claim says who owns the session.
	claim func(string) claim
	// evidence is a stamp that changes whenever a fact the decision reads may
	// have: the rejected logins, the quota publications and the profile
	// catalog.
	evidence func() loginEvidenceStamp
	// harness is the harness of a profile.
	harness func(profile string) (core.HarnessKind, bool)
	// confirm checks facts (a) and (b), off the loop.
	confirm func(ctx context.Context, id string, input loginDecisionInput) (loginConfirmation, error)
	// move draws a destination and starts the Move, off the loop. It asks
	// admit for the upgrade admission only right before it starts the Move,
	// and hands it to the Move. It calls begin right after and starts the Move
	// only if begin says true: from then on the Move is not abandoned, and
	// before it the loop may abandon the decision. It returns the refusals it
	// met even with an error.
	move func(ctx context.Context, id string, input loginDecisionInput, admit func() (*core.UpgradeWork, error), begin func() bool) (loginMoveResult, error)
	// blocked reports the sessions blocked on a profile's expired login.
	blocked func(profile string, sessions []string)
}

// loginRecoveryMoves is the daemon's way of preparing and starting the Move.
type loginRecoveryMoves struct {
	prepare func(ctx context.Context, sessionID, profileID string, recovery core.MoveLoginRecovery) (core.MoveSessionRequest, error)
	start   func(ctx context.Context, request core.MoveSessionRequest, reason string, admission *core.UpgradeWork) (core.MoveOutcome, error)
}

// loginEvidenceStamp changes whenever a fact the failover decision reads may
// have changed. events counts what the daemon noted; catalog is 0 while no
// profile catalog is installed and its revision plus one afterwards.
type loginEvidenceStamp struct {
	events, catalog uint64
}

// loginBlockedUpdate is the failover owner's current blocked sessions of one
// profile, sorted. It goes to the quota policy, the one writer of the
// publications.
type loginBlockedUpdate struct {
	profile  string
	sessions []string
}

func (r *RuntimeState) loginSeams() *loginSeams {
	return &loginSeams{
		claim:    func(id string) claim { return loginClaim(r, id) },
		evidence: r.loginEvidenceStamp,
		harness: func(profile string) (core.HarnessKind, bool) {
			config, found := withOwner2(r, func(owner *runtimeStateOwner) (core.HarnessProfile, bool) {
				config, found := owner.controller().Config.Profiles[profile]
				return config, found
			})
			return config.Kind, found
		},
		confirm: r.confirmLoginFailover,
		move:    r.moveForExpiredLogin,
		blocked: func(profile string, sessions []string) {
			if err := r.loginBlockedFeed.Send(loginBlockedUpdate{profile: profile, sessions: sessions}); err != nil {
				slog.Error("the blocked sessions of an expired login were not reported", "profile_id", profile, "error", err.Error())
			}
		},
	}
}

// noteLoginEvidence records that a fact the failover decision reads may have
// changed. The failover owner reads the version and decides again.
func (r *RuntimeState) noteLoginEvidence() { r.loginEvidence.Add(1) }

// loginEvidenceStamp is the evidence the decisions read now. A new profile
// catalog revision is evidence: a decision that could not read the
// destinations reads them again once the catalog has published.
func (r *RuntimeState) loginEvidenceStamp() loginEvidenceStamp {
	stamp := loginEvidenceStamp{events: r.loginEvidence.Load()}
	if catalog, installed := r.profileCatalog.Get(); installed {
		stamp.catalog = catalog.Revision() + 1
	}
	return stamp
}

// loginRecoveryMoveFuncs are the Move preparation and start of this daemon.
func (r *RuntimeState) loginRecoveryMoveFuncs() loginRecoveryMoves {
	moves := r.loginMoves
	if moves.prepare == nil {
		moves.prepare = r.prepareLoginRecoveryMove
	}
	if moves.start == nil {
		moves.start = r.startLoginRecoveryMove
	}
	return moves
}

// loginPhase is where a session's failover stands.
type loginPhase int

const (
	// loginWaiting: no decision runs. Whether one is owed follows from the
	// entry and the current input (loginEntry.owed).
	loginWaiting loginPhase = iota
	// loginDeciding: a job decides.
	loginDeciding
	// loginSettled: the Move started or was cancelled, or the failed turn
	// needs none.
	loginSettled
)

// loginWait is what a decision that ended without settling waits for.
//
//sumtype:decl
type loginWait interface{ isLoginWait() }

// loginWaitChange: nothing can be done with the input as it is; a change of
// it ends the wait. The evidence stamp is part of the input and advances with
// every accepted quota report, so the wait ends within one report interval
// even when nothing else changed (see the file header).
type loginWaitChange struct{}

// loginWaitBlocked is loginWaitChange for facts that hold with the candidate
// pool read and no destination able to take the session (none drawn, or every
// one refused for a lasting reason): the sessions the quota publications count
// as blocked. It ends the same way, within one quota report interval.
type loginWaitBlocked struct{}

// loginWaitBackoff: a failure with no event to wait for. A change of the
// input, or the backoff, ends the wait.
type loginWaitBackoff struct{}

func (loginWaitChange) isLoginWait()  {}
func (loginWaitBlocked) isLoginWait() {}
func (loginWaitBackoff) isLoginWait() {}

// loginEntry is the failover of one session's failed turn.
type loginEntry struct {
	binding loginBinding
	phase   loginPhase
	harness core.HarnessKind
	// lastAttempt is the input the last attempt read, captured when it
	// started; attempted is false while none has, or after one was deferred
	// without reading anything it could act on.
	lastAttempt loginDecisionInput
	attempted   bool
	// wait is what the last non-final result waits for.
	wait loginWait
	// failures counts the backoff results since the session's own facts last
	// changed; retryAfter is when the backoff ends.
	failures   uint32
	retryAfter time.Time
	// blocked says the last decision found the facts holding, the candidate
	// pool read with no destination able to take the session, and read the
	// input that is current. The count the
	// quota publications show is the entries with it.
	blocked bool
	// refused is the last error text of each destination's refused Move
	// preparation, so a repeat is not logged at INFO again.
	refused map[string]string
	epoch   uint64
	abort   async.AbortHandle
	// fate is who decides whether a running decision starts its Move: the
	// job, which starts it (loginFateStarting), or the loop, which abandons
	// the decision (loginFateAbandoned). Whichever swaps it first wins, so a
	// Move is never started for a decision the loop has already dropped. A
	// decision whose Move started keeps the entry until the job reports,
	// whatever the view says.
	fate *atomic.Int32
}

// owed says a decision is owed: none ran for the input now, or the wait that
// the last one named has ended. Only a waiting entry is asked.
//
// A backoff wait ignores evidence bumps. Every accepted quota report from any
// profile makes one, so unrelated reports would otherwise cut the wait short
// and reset its growth. A fix on the destination side then waits at most
// quotaRetryBackoffCeiling (10 minutes), the same bound as the report cadence.
func (e *loginEntry) owed(current loginDecisionInput, now time.Time) bool {
	if !e.attempted {
		return true
	}
	switch e.wait.(type) {
	case loginWaitBackoff:
		return current.session != e.lastAttempt.session || !now.Before(e.retryAfter)
	case loginWaitChange, loginWaitBlocked, nil:
		return current != e.lastAttempt
	}
	return false
}

const (
	loginFateOpen int32 = iota
	loginFateStarting
	loginFateAbandoned
)

// errLoginAbandoned is a decision the loop dropped before its Move started.
var errLoginAbandoned = errors.New("the expired-login failover was abandoned")

type loginOutcomeKind int

const (
	// loginOutcomeWait: the decision ended and result.wait says what for.
	loginOutcomeWait loginOutcomeKind = iota
	loginOutcomeObsolete
	loginOutcomeMoved
	// loginOutcomeCancelled: the person cancelled the accepted Move.
	loginOutcomeCancelled
	// loginOutcomeDeferred: the decision could not start the Move because a
	// handoff is waiting. It is owed again.
	loginOutcomeDeferred
)

type loginResult struct {
	session string
	epoch   uint64
	// input is what the decision read, as the attempt started.
	input       loginDecisionInput
	kind        loginOutcomeKind
	wait        loginWait
	destination string
	reason      string
	err         error
	refusals    []loginRefusal
}

// loginIntent is the failed turn the session's worker still owes a retry
// for: fact (c). The view's own connection is not part of it: a worker that
// is away still owes the retry, and is decided for when it is back. A worker
// older than harness.LoginRecoveryMoveProtocol cannot carry the retry.
func loginIntent(id string, harness core.HarnessKind, view *client.ManagedSessionView) (ordinal uint64, fingerprint string, ok bool) {
	if view.Snapshot == nil {
		return 0, "", false
	}
	operational := view.Snapshot.Operational.Get()
	if version := operational.RelayProtocolVersion; version == nil || *version < harness.LoginRecoveryMoveProtocol() {
		return 0, "", false
	}
	turn := view.Snapshot.Materialized.LastTurnOutcome
	if turn == nil {
		return 0, "", false
	}
	cause := core.CredentialSyncCauseForFailedTurn(id, turn)
	if cause == nil || cause.LoginFingerprint == nil {
		return 0, "", false
	}
	// The same turn and the same predicate the controller binds the Move to
	// (checkLoginRecoveryMove) and the worker admits the reload with.
	binding := core.MoveLoginRecovery{CompletedOrdinal: cause.Ordinal, RejectedLogin: *cause.LoginFingerprint}
	if !binding.OwedBy(operational) {
		return 0, "", false
	}
	return cause.Ordinal, *cause.LoginFingerprint, true
}

// loginInput projects the session's view and the daemon's evidence into the
// input a decision for entry reads. Only the loop calls it.
func (s *continuationService) loginInput(entry *loginEntry, view *client.ManagedSessionView) loginDecisionInput {
	input := loginDecisionInput{
		session: loginSessionInput{
			binding:              entry.binding,
			connected:            view.Connected,
			connectionGeneration: view.ConnectionGeneration,
		},
		evidence: s.environment.login.evidence(),
	}
	if view.Snapshot == nil {
		return input
	}
	if turn := view.Snapshot.Materialized.LastTurnOutcome; turn != nil {
		input.session.turnCommandID = turn.CommandID
	}
	operational := view.Snapshot.Operational.Get()
	effective := core.EffectiveSessionConfigFromOperational(operational.Config, operational.ConfigOptions)
	if effective.Model != nil {
		input.session.model, input.session.hasModel = *effective.Model, true
	}
	if effective.Effort != nil {
		input.session.effort, input.session.hasEffort = *effective.Effort, true
	}
	input.session.safeToMove = operational.SafeToMove(entry.harness, core.MovePurposeLoginRecovery)
	return input
}

// followLogin takes in a session's view, the new one or the latest after a
// decision ended: it starts, keeps or ends the session's failover.
func (s *continuationService) followLogin(id string, view *client.ManagedSessionView) {
	login := s.environment.login
	if login == nil {
		return
	}
	entry := s.login[id]
	profile, hasProfile := s.environment.profile(id)
	var harness core.HarnessKind
	var known bool
	if hasProfile {
		harness, known = login.harness(profile)
		if !known && entry != nil {
			// The profile left the configuration while its failover runs:
			// the entry still knows the harness the failed turn ran on.
			harness = entry.harness
		}
	}
	ordinal, fingerprint, intent := loginIntent(id, harness, view)
	if !hasProfile || !intent {
		s.dropLogin(id)
		return
	}
	binding := loginBinding{profile: profile, ordinal: ordinal, fingerprint: fingerprint}
	if entry != nil && entry.binding != binding {
		if !s.dropLogin(id) {
			// The Move started for the old failed turn. Its result arrives,
			// and the latest view is taken in then (resyncLogin).
			return
		}
		entry = nil
	}
	if entry == nil {
		if !known {
			return
		}
		entry = &loginEntry{binding: binding, harness: harness, refused: map[string]string{}, fate: new(atomic.Int32)}
		s.login[id] = entry
	}
	s.startLogin(id)
}

// dropLogin ends a session's failover: the facts no longer hold for its
// failed turn. A decision still running is abandoned. It reports whether the
// failover is gone: false when the Move started, which finishes first.
func (s *continuationService) dropLogin(id string) bool {
	entry := s.login[id]
	if entry == nil {
		return true
	}
	if !entry.fate.CompareAndSwap(loginFateOpen, loginFateAbandoned) {
		return false
	}
	delete(s.login, id)
	if entry.phase == loginDeciding {
		entry.abort.Abort()
	}
	s.reportBlocked()
	return true
}

// startLogin starts the decision a session is owed, once it can be decided
// for: a connected worker, and no Move or other lifecycle operation on it.
func (s *continuationService) startLogin(id string) {
	entry := s.login[id]
	if entry == nil || entry.phase != loginWaiting {
		return
	}
	view, found := s.latest[id]
	if !found || !view.Connected {
		return
	}
	input := s.loginInput(entry, &view)
	if !entry.owed(input, time.Now()) {
		return
	}
	login := s.environment.login
	if s.gate.IsDraining() {
		// The decision stays owed: the next daemon decides it from fresh
		// views, or this one when the gate admits work again.
		return
	}
	if owner := login.claim(id); owner != claimAllowed {
		return
	}
	if entry.attempted && input.session != entry.lastAttempt.session {
		entry.failures = 0
	}
	entry.lastAttempt, entry.attempted = input, true
	entry.phase = loginDeciding
	entry.epoch = s.nextEpoch()
	epoch, fate := entry.epoch, entry.fate
	admit := func() (*core.UpgradeWork, error) { return s.gate.EnterUnlessDraining("expired-login failover") }
	entry.abort = s.loginJobs.Spawn(s.ctx, func(ctx context.Context) loginResult {
		return decideLogin(ctx, login, id, input, epoch, admit, func() bool {
			return fate.CompareAndSwap(loginFateOpen, loginFateStarting)
		})
	})
}

// decideLogin is one decision: whether the facts hold and, if so, the Move.
// Until the Move starts it holds no upgrade admission: a handoff cancels ctx.
func decideLogin(ctx context.Context, login *loginSeams, id string, input loginDecisionInput, epoch uint64, admit func() (*core.UpgradeWork, error), begin func() bool) loginResult {
	result := loginResult{session: id, epoch: epoch, input: input}
	confirmation, err := login.confirm(ctx, id, input)
	switch {
	case err != nil:
		result.fail(err)
		return result
	case confirmation.kind == loginObsolete:
		result.kind, result.reason = loginOutcomeObsolete, confirmation.reason
		return result
	case confirmation.kind == loginNotConfirmed:
		result.kind, result.wait, result.reason = loginOutcomeWait, loginWaitChange{}, confirmation.reason
		return result
	}
	moved, err := login.move(ctx, id, input, admit, begin)
	result.refusals = moved.refusals
	result.reason = moved.reason
	switch {
	case err != nil:
		result.fail(err)
	case moved.kind == loginMoved:
		result.kind, result.destination = loginOutcomeMoved, moved.destination
	case moved.kind == loginMoveObsolete:
		result.kind = loginOutcomeObsolete
	case moved.kind == loginMoveCancelled:
		result.kind = loginOutcomeCancelled
	case moved.kind == loginMoveDeferred:
		result.kind = loginOutcomeDeferred
	case moved.kind == loginMoveWaits:
		result.kind, result.wait = loginOutcomeWait, loginWaitChange{}
	case moved.kind == loginMoveRetries:
		result.kind, result.wait = loginOutcomeWait, loginWaitBackoff{}
	default:
		result.kind, result.wait = loginOutcomeWait, loginWaitBlocked{}
	}
	return result
}

// fail is the result of a decision that returned err. A refusal as superseded
// is an end of the failed turn. A refusal as busy waits like quota's busy
// Move: for a change when the view the decision read already shows the work,
// and for the backoff when it looks runnable, since then the blocker is one
// the worker does not show. Anything else is a failure no event ends.
func (r *loginResult) fail(err error) {
	r.err = err
	switch {
	case errors.Is(err, controller.ErrLoginRecoveryMoveSuperseded):
		r.kind, r.reason = loginOutcomeObsolete, "the worker no longer owes the retry"
	case errors.Is(err, controller.ErrLoginRecoveryMoveBusy) && !r.input.session.safeToMove:
		r.kind, r.wait, r.reason = loginOutcomeWait, loginWaitChange{}, "the session is working"
	default:
		r.kind, r.wait = loginOutcomeWait, loginWaitBackoff{}
	}
}

// handleLoginResult takes in a decision. A result of a decision the loop
// abandoned, or of an older failed turn of the session, is dropped.
func (s *continuationService) handleLoginResult(joined async.JoinResult[loginResult]) {
	if joined.Err != nil {
		if errors.Is(joined.Err, async.ErrAborted) {
			return
		}
		slog.Error("expired-login failover task failed", "error", joined.Err.Error())
		for id, entry := range s.login {
			if entry.phase == loginDeciding && entry.abort.ID() == joined.ID {
				entry.phase = loginWaiting
				entry.fate.Store(loginFateOpen)
				s.backOffLogin(entry)
				s.resyncLogin(id)
				break
			}
		}
		return
	}
	result := joined.Value
	entry := s.login[result.session]
	if entry == nil || entry.epoch != result.epoch {
		return
	}
	entry.phase = loginWaiting
	entry.fate.Store(loginFateOpen)
	wasBlocked := entry.blocked
	entry.blocked = false
	s.logLoginRefusals(entry, &result)
	attrs := []any{"session_id", result.session, "profile_id", entry.binding.profile}
	switch result.kind {
	case loginOutcomeDeferred:
		// A handoff is waiting; startLogin holds the decision back while it
		// does, so this is no retry loop.
		entry.attempted = false
		slog.Debug("expired-login failover waits for the handoff", attrs...)
	case loginOutcomeObsolete:
		entry.phase = loginSettled
		slog.Debug("expired-login failover is not needed for the failed turn", append(attrs, "reason", result.reason)...)
	case loginOutcomeCancelled:
		entry.phase = loginSettled
		slog.Info("the person cancelled the Move off an expired login; the session is not moved again for this failed turn", attrs...)
	case loginOutcomeMoved:
		entry.phase = loginSettled
		slog.Info("moved a session off an expired login", append(attrs, "destination_profile_id", result.destination)...)
	case loginOutcomeWait:
		entry.wait = result.wait
		switch result.wait.(type) {
		case loginWaitChange:
			entry.failures = 0
			slog.Debug("expired-login failover waits for a change", append(attrs, "reason", result.reason)...)
		case loginWaitBlocked:
			entry.failures = 0
			// A result that read an input that has changed since is no
			// finding about the session as it is: the next tick decides it again.
			if current, found := s.latest[result.session]; found && s.loginInput(entry, &current) == result.input {
				entry.blocked = true
				if !wasBlocked {
					slog.Info("an expired login blocks a session: no other profile can take it over", append(attrs, "reason", result.reason)...)
				}
			}
		case loginWaitBackoff:
			s.backOffLogin(entry)
			switch {
			case result.err == nil:
				slog.Debug("expired-login failover tries again after a change or the backoff", append(attrs, "reason", result.reason, "failures", entry.failures)...)
			case errors.Is(result.err, controller.ErrLoginRecoveryMoveBusy):
				slog.Debug("expired-login failover deferred the Move", attrs...)
			case errors.Is(result.err, context.Canceled):
				slog.Debug("expired-login failover was stopped", attrs...)
			default:
				slog.Warn("expired-login failover did not complete; it tries again after a change or the backoff",
					append(attrs, "error", result.err.Error(), "failures", entry.failures, "retry_after", entry.retryAfter.UTC().Format(time.RFC3339))...)
			}
		}
	}
	s.reportBlocked()
	s.resyncLogin(result.session)
}

// backOffLogin records a failure no event ends: the entry waits for a change
// of its input or for the backoff, which doubles with each failure on an
// unchanged input. It is quota's retry cadence, with this entry's own count.
func (s *continuationService) backOffLogin(entry *loginEntry) {
	entry.wait = loginWaitBackoff{}
	entry.failures = min(entry.failures, ^uint32(0)-1) + 1
	entry.retryAfter = time.Now().Add(core.BackoffDelay(30*time.Second, quotaRetryBackoffCeiling, entry.failures))
}

// logLoginRefusals logs each destination whose Move preparation was refused:
// at INFO when the destination or its error is new to the entry, else at
// DEBUG.
func (s *continuationService) logLoginRefusals(entry *loginEntry, result *loginResult) {
	for _, refusal := range result.refusals {
		level := slog.LevelInfo
		if previous, seen := entry.refused[refusal.destination]; seen && previous == refusal.text {
			level = slog.LevelDebug
		}
		entry.refused[refusal.destination] = refusal.text
		slog.Log(s.ctx, level, "expired-login Move preparation refused", "session_id", result.session, "profile_id", refusal.destination, "error", refusal.text, "structural", refusal.structural)
	}
}

// resyncLogin takes in the latest view of a session whose decision ended.
// While its Move was starting the loop could not drop or replace the entry,
// so an ended retry, a newer failed turn or a removal is taken in now.
func (s *continuationService) resyncLogin(id string) {
	if latest, found := s.latest[id]; found {
		s.followLogin(id, &latest)
		return
	}
	s.dropLogin(id)
}

// tickLogin is the loop's tick for the failover: starts the decisions owed
// and forgets the sessions the daemon no longer has.
func (s *continuationService) tickLogin(keep func(string) bool) {
	if s.environment.login == nil {
		return
	}
	for _, id := range sortedKeys(s.login) {
		if !keep(id) {
			s.dropLogin(id)
		}
	}
	for _, id := range sortedKeys(s.login) {
		s.startLogin(id)
	}
}

// reportBlocked tells the quota policy the sessions blocked on each profile's
// expired login, for the profiles where that changed.
func (s *continuationService) reportBlocked() {
	login := s.environment.login
	if login == nil || login.blocked == nil {
		return
	}
	now := map[string][]string{}
	for id, entry := range s.login {
		if entry.blocked {
			now[entry.binding.profile] = append(now[entry.binding.profile], id)
		}
	}
	for _, sessions := range now {
		slices.Sort(sessions)
	}
	for profile, sessions := range now {
		if !slices.Equal(s.loginReported[profile], sessions) {
			s.loginReported[profile] = sessions
			login.blocked(profile, sessions)
		}
	}
	for profile := range s.loginReported {
		if _, still := now[profile]; !still {
			delete(s.loginReported, profile)
			login.blocked(profile, nil)
		}
	}
}

// confirmLoginFailover checks facts (a) and (b) for a failed turn, off the
// loop. Neither is inferred from a text, a missing identity or a cached
// quota. It reads the failed turn from input, not from a view: the loop has
// shown that the view's failed turn is the binding's.
func (r *RuntimeState) confirmLoginFailover(ctx context.Context, id string, input loginDecisionInput) (loginConfirmation, error) {
	binding := input.session.binding
	notConfirmed := func(reason string) (loginConfirmation, error) {
		return loginConfirmation{kind: loginNotConfirmed, reason: reason}, nil
	}
	obsolete := func(reason string) (loginConfirmation, error) {
		return loginConfirmation{kind: loginObsolete, reason: reason}, nil
	}
	fingerprint := binding.fingerprint
	cause := &core.CredentialSyncCause{SessionID: id, Ordinal: binding.ordinal, Reason: core.CredentialSyncReasonAuthenticationFailure, LoginFingerprint: &fingerprint}
	type sessionFacts struct {
		record  core.SessionRecord
		found   bool
		profile bool
		child   bool
	}
	facts := withOwner(r, func(owner *runtimeStateOwner) sessionFacts {
		current := owner.controller()
		record, found := current.State.Sessions.Get(id)
		_, hasProfile := current.Config.Profiles[binding.profile]
		_, child := current.State.Subagents.Get(id)
		return sessionFacts{record: record, found: found, profile: hasProfile, child: child}
	})
	switch {
	case !facts.found || facts.record.LastProfile != binding.profile || !facts.profile:
		return obsolete("the session left the profile")
	case facts.child:
		// A sub-agent's failure is its parent's to handle; its Move carries
		// the category and reviewer choices of the quota Move, which this
		// failover does not.
		return obsolete("the session is a sub-agent")
	}
	type storedFacts struct {
		turn, current string
		found         bool
		// cancelled: the person cancelled the Move for this failed turn. The
		// stored Move keeps the binding, so the next daemon sees it too. A
		// Move deferred for work has no cancellation request.
		cancelled bool
	}
	stored, err := spawnBlockingJoin(ctx, "load the failed turn's profile", func() (storedFacts, error) {
		profile, current, found, err := store.LoadSessionTurnProfileCurrent(id, input.session.turnCommandID)
		if err != nil {
			return storedFacts{}, err
		}
		operation, err := store.LoadMoveOperation(id)
		if err != nil {
			return storedFacts{}, err
		}
		cancelled := operation != nil && operation.LoginRecovery != nil &&
			*operation.LoginRecovery == (core.MoveLoginRecovery{CompletedOrdinal: binding.ordinal, RejectedLogin: binding.fingerprint}) &&
			operation.CancellationRequested && operation.Phase == core.MovePhaseCancelled
		return storedFacts{turn: profile, current: current, found: found, cancelled: cancelled}, nil
	})
	if err != nil {
		return loginConfirmation{}, err
	}
	switch {
	case stored.found && (stored.turn != binding.profile || stored.current != binding.profile):
		return obsolete("the session changed profile after the failed turn")
	case stored.cancelled:
		return obsolete("the person cancelled the Move for this failed turn")
	}
	backend := r.quotaReportBackend()
	if backend == nil {
		return loginConfirmation{}, errors.New("the quota report service is not running")
	}
	// A login that cannot be read is an error, not "no login": the facts are
	// not known, and the decision backs off.
	current, err := backend.currentChildProfileLoginStrict(ctx, &facts.record, binding.profile)
	if err != nil {
		return loginConfirmation{}, err
	}
	rejected := backend.rejectedLogins.Lock()
	verdict := rejected.FailureVerdict(binding.profile, cause, current, input.session.connected)
	backend.rejectedLogins.Unlock()
	if _, refused := verdict.(core.LoginFailureVerdictRefused); !refused {
		return notConfirmed(fmt.Sprintf("the credential reconciliation has not refused the login: %T", verdict))
	}
	reports := backend.quotaReports.Lock()
	publication, found := (*reports)[binding.profile]
	terminal := found && publication.TerminallyRefused(binding.fingerprint)
	backend.quotaReports.Unlock()
	if !terminal {
		return notConfirmed("the daemon's grant renewal has not been refused for good")
	}
	return loginConfirmation{kind: loginConfirmed}, nil
}

// moveForExpiredLogin draws a destination for a session whose login is
// confirmed expired and starts the login-recovery Move to it. Drawing and
// preparing run without the upgrade admission; it is taken right before the
// Move starts, and handed to it.
func (r *RuntimeState) moveForExpiredLogin(ctx context.Context, id string, input loginDecisionInput, admit func() (*core.UpgradeWork, error), begin func() bool) (loginMoveResult, error) {
	binding := input.session.binding
	if !input.session.hasModel {
		return loginMoveResult{kind: loginMoveWaits, reason: "the session's model is unknown"}, nil
	}
	var effort *string
	if input.session.hasEffort {
		effort = &input.session.effort
	}
	profile, found := withOwner2(r, func(owner *runtimeStateOwner) (core.HarnessProfile, bool) {
		profile, found := owner.controller().Config.Profiles[binding.profile]
		return profile, found
	})
	if !found {
		return loginMoveResult{kind: loginMoveObsolete, reason: "the profile was removed"}, nil
	}
	moves := r.loginRecoveryMoveFuncs()
	recovery := core.MoveLoginRecovery{CompletedOrdinal: binding.ordinal, RejectedLogin: binding.fingerprint}
	var refusals []loginRefusal
	drawn, err := planAutomaticMove(ctx, r, automaticMoveSource{
		id: id, profile: binding.profile, harness: profile.Kind, model: input.session.model, effort: effort,
		nowMs: core.EpochMillis(),
	}, automaticMovePreparation{
		prepare: func(ctx context.Context, destination string) (core.MoveSessionRequest, error) {
			return moves.prepare(ctx, id, destination, recovery)
		},
		// A busy source blocks every destination, and a failed turn the worker
		// no longer owes ends the failover for all of them.
		stops: func(err error) bool {
			return errors.Is(err, controller.ErrLoginRecoveryMoveBusy) || errors.Is(err, controller.ErrLoginRecoveryMoveSuperseded)
		},
		refused: func(destination string, err error) {
			refusals = append(refusals, loginRefusal{destination: destination, text: err.Error(), structural: structuralMoveRefusal(err)})
		},
	})
	if err != nil {
		return loginMoveResult{refusals: refusals}, err
	}
	if !drawn.available && !drawn.noneOffered {
		// Not an absence of destinations: a failure the next catalog
		// publication or the backoff retries.
		return loginMoveResult{kind: loginMoveRetries, reason: "the candidate profiles could not be read", refusals: refusals}, nil
	}
	if drawn.move == nil && drawn.incomplete {
		// A candidate whose discovery failed may be a destination once it
		// succeeds: the pool is not known to be empty, so it is not blocked.
		return loginMoveResult{kind: loginMoveRetries, reason: "a candidate profile's discovery failed", refusals: refusals}, nil
	}
	if drawn.move == nil {
		// A destination refused for a reason that may pass is retried with
		// backoff. Otherwise no destination can take the session until the
		// input changes (a profile's login, a new profile): blocked.
		if slices.ContainsFunc(refusals, func(refusal loginRefusal) bool { return !refusal.structural }) {
			return loginMoveResult{kind: loginMoveRetries, reason: "a destination's Move could not be prepared", refusals: refusals}, nil
		}
		reason := "no destination can take this session as it is"
		if len(refusals) == 0 {
			reason = "no other enabled profile of this harness can take over this session"
		}
		return loginMoveResult{kind: loginMoveNoDestination, reason: reason, refusals: refusals}, nil
	}
	move := drawn.move
	if err := ctx.Err(); err != nil {
		move.reservation.Release()
		return loginMoveResult{refusals: refusals}, err
	}
	// The user can sign in again while the Move is prepared, and the worker
	// publishes the retry intent until the new login reaches it: confirm the
	// facts once more, right before the Move. This is a pre-check: only the
	// worker's serialized reload admission decides that the Move commits, on
	// the login it holds; once the Move holds dispatch, credential deliveries
	// are drained and refused, so a source sign-in not yet delivered is
	// ordered after the Move.
	confirmation, err := r.confirmLoginFailover(ctx, id, input)
	if err != nil {
		move.reservation.Release()
		return loginMoveResult{refusals: refusals}, err
	}
	switch confirmation.kind {
	case loginConfirmed:
	case loginObsolete:
		move.reservation.Release()
		return loginMoveResult{kind: loginMoveObsolete, reason: confirmation.reason, refusals: refusals}, nil
	case loginNotConfirmed:
		move.reservation.Release()
		return loginMoveResult{kind: loginMoveWaits, reason: confirmation.reason, refusals: refusals}, nil
	}
	work, err := admit()
	if err != nil {
		move.reservation.Release()
		return loginMoveResult{kind: loginMoveDeferred, reason: err.Error(), refusals: refusals}, nil
	}
	reason := fmt.Sprintf("the login for profile %s was refused and cannot be renewed", binding.profile)
	if !begin() {
		work.Release()
		move.reservation.Release()
		return loginMoveResult{refusals: refusals}, errLoginAbandoned
	}
	// The Move owns its acceptance, its admission and its remaining
	// transitions: the decision being abandoned does not abandon it.
	outcome, err := moves.start(context.WithoutCancel(ctx), move.request, reason, work)
	if err != nil {
		move.reservation.Release()
		if errors.Is(err, core.ErrOperationCancelled) {
			// The person cancelled the Move before it was accepted
			// (runAutomaticMove ends that way). It is the same stop as the
			// accepted Move's "cancelled" outcome below, and is not retried.
			return loginMoveResult{kind: loginMoveCancelled, refusals: refusals}, nil
		}
		return loginMoveResult{refusals: refusals}, err
	}
	switch outcome.Outcome {
	case "completed":
	case controller.QuotaMoveDeferred:
		// The source or destination became ineligible after preparation.
		move.reservation.Release()
		return loginMoveResult{refusals: refusals}, controller.ErrLoginRecoveryMoveBusy
	case "cancelled":
		// The person cancelled the accepted Move. A deferral is its own
		// outcome (above), so this never retries work the person stopped.
		move.reservation.Release()
		return loginMoveResult{kind: loginMoveCancelled, refusals: refusals}, nil
	default:
		move.reservation.Release()
		return loginMoveResult{refusals: refusals}, fmt.Errorf("Move %s: %s", outcome.Outcome, debugOptionalString(outcome.Error))
	}
	session := id
	move.reservation.Commit(&session)
	return loginMoveResult{kind: loginMoved, destination: move.destination, refusals: refusals}, nil
}

// structuralMoveRefusal says a destination's Move preparation was refused for
// a lasting reason, by the typed code the preparation gives such a refusal
// (the environment would change, the native conversation cannot be kept, the
// workspace needs conversion, sub-agents would stop). Every other failure may
// pass.
func structuralMoveRefusal(err error) bool {
	refusal, ok := core.RefusalOf(err)
	if !ok {
		return false
	}
	code, coded := refusal.Code()
	return coded && code == controller.QuotaMoveSafetyRefusal
}
