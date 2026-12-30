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
//	    can carry the retry through a Move (core.RelayLoginRecoveryMoveProtocol).
//
// Any other verdict (still deciding, renewed, a retry owed on a renewed
// login, no reconciliation) and any transient renewal failure waits. It runs
// without Jev, so it does not read the quota recovery setting: the worker's
// authentication retry that it carries runs without Jev too.
//
// A session is in one of four states, owned by the service's loop:
//
//	waiting  the facts do not hold yet; nothing ticks, a change of evidence
//	         (the rejected logins, a quota publication) wakes it
//	blocked  the facts hold and no healthy destination exists; it settles
//	         without a timer, and the same wakes decide again
//	moved    the Move started; it settles until the failed turn changes
//
// One decision runs per wake, in a job off the loop.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"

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

type loginConfirmationKind int

const (
	// The facts do not hold (yet).
	loginNotConfirmed loginConfirmationKind = iota
	// Both daemon facts hold for the failed turn.
	loginConfirmed
	// The failed turn no longer needs a failover: the session moved on, or it
	// is not one a failover moves.
	loginObsolete
)

type loginConfirmation struct {
	kind   loginConfirmationKind
	reason string
}

type loginMoveKind int

const (
	loginMoved loginMoveKind = iota
	loginNoDestination
)

type loginMoveResult struct {
	kind        loginMoveKind
	destination string
	reason      string
}

// loginSeams is what the failover owner asks of the daemon.
type loginSeams struct {
	// claim says who owns the session.
	claim func(string) claim
	// evidence is a version that changes whenever a fact the decision reads
	// may have: the rejected logins and the quota publications.
	evidence func() uint64
	// confirm checks facts (a) and (b), off the loop.
	confirm func(ctx context.Context, id string, view client.ManagedSessionView, binding loginBinding) (loginConfirmation, error)
	// move draws a destination and starts the Move, off the loop. It takes
	// the admission it is given. It calls begin right before it starts the
	// Move and starts it only if begin says true: from then on the Move is
	// not abandoned, and before it the loop may abandon the decision.
	move func(ctx context.Context, id string, view client.ManagedSessionView, binding loginBinding, work *core.UpgradeWork, begin func() bool) (loginMoveResult, error)
	// blocked reports the sessions blocked on a profile's expired login.
	blocked func(profile string, sessions []string)
}

// loginRecoveryMoves is the daemon's way of preparing and starting the Move.
type loginRecoveryMoves struct {
	prepare func(ctx context.Context, sessionID, profileID string, recovery core.MoveLoginRecovery) (core.MoveSessionRequest, error)
	start   func(ctx context.Context, request core.MoveSessionRequest, reason string, admission *core.UpgradeWork) (core.MoveOutcome, error)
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
		evidence: r.loginEvidence.Load,
		confirm:  r.confirmLoginFailover,
		move:     r.moveForExpiredLogin,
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
	// loginWaiting: not decided, or decided that the facts do not hold.
	loginWaiting loginPhase = iota
	// loginDeciding: a job decides.
	loginDeciding
	// loginSettled: the Move started, or the failed turn needs none.
	loginSettled
)

// loginEntry is the failover of one session's failed turn.
type loginEntry struct {
	binding loginBinding
	phase   loginPhase
	// wake says a decision is owed: it was not made since the last change of
	// what it reads. The tick starts it when the session can be decided for.
	wake bool
	// blocked says the last decision found the facts holding and no
	// destination. The count the quota publications show is the entries with
	// it.
	blocked bool
	// busy says the last decision found the session working: the first view
	// whose work has ended decides again.
	busy      bool
	connected bool
	epoch     uint64
	abort     async.AbortHandle
	// fate is who decides whether a running decision starts its Move: the
	// job, which starts it (loginFateStarting), or the loop, which abandons
	// the decision (loginFateAbandoned). Whichever swaps it first wins, so a
	// Move is never started for a decision the loop has already dropped. A
	// decision whose Move started keeps the entry until the job reports,
	// whatever the view says.
	fate *atomic.Int32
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
	loginOutcomeWaiting loginOutcomeKind = iota
	loginOutcomeObsolete
	loginOutcomeBlocked
	loginOutcomeMoved
	loginOutcomeFailed
)

type loginResult struct {
	session     string
	epoch       uint64
	kind        loginOutcomeKind
	destination string
	reason      string
	err         error
}

// loginIntent is the failed turn the session's worker still owes a retry
// for: fact (c). The view's own connection is not part of it: a worker that
// is away still owes the retry, and is decided for when it is back.
func loginIntent(id string, view *client.ManagedSessionView) (ordinal uint64, fingerprint string, ok bool) {
	if view.Snapshot == nil {
		return 0, "", false
	}
	operational := view.Snapshot.Operational.Get()
	if version := operational.RelayProtocolVersion; version == nil || *version < core.RelayLoginRecoveryMoveProtocol {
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
	// The same turn the controller binds the Move to (checkLoginRecoveryMove).
	if operational.TurnCompletion == nil || operational.TurnCompletion.CompletedOrdinal != cause.Ordinal {
		return 0, "", false
	}
	intent := operational.AuthenticationRetryIntent
	if intent == nil || *intent != *cause.LoginFingerprint {
		return 0, "", false
	}
	return cause.Ordinal, *cause.LoginFingerprint, true
}

// observeLogin takes in a session's new view: it starts, keeps or ends the
// session's failover.
func (s *continuationService) observeLogin(id string, view *client.ManagedSessionView) {
	login := s.environment.login
	if login == nil {
		return
	}
	entry := s.login[id]
	if entry != nil && entry.fate.Load() == loginFateStarting {
		// The Move is started; the job reports it.
		return
	}
	profile, hasProfile := s.environment.profile(id)
	ordinal, fingerprint, intent := loginIntent(id, view)
	if !hasProfile || !intent {
		s.dropLogin(id)
		return
	}
	binding := loginBinding{profile: profile, ordinal: ordinal, fingerprint: fingerprint}
	if entry != nil && entry.binding != binding {
		s.dropLogin(id)
		entry = nil
	}
	if entry == nil {
		entry = &loginEntry{binding: binding, wake: true, fate: new(atomic.Int32)}
		s.login[id] = entry
	}
	s.wakeIfIdle(entry, view)
	if view.Connected && !entry.connected {
		entry.wake = true
	}
	entry.connected = view.Connected
	s.startLogin(id)
}

// wakeIfIdle decides again for a session found working once a view shows its
// work ended. The loop asks it of each new view and of the latest one when a
// busy result arrives, so a view that came in while the decision ran is not
// missed.
func (s *continuationService) wakeIfIdle(entry *loginEntry, view *client.ManagedSessionView) {
	if entry.busy && view.Snapshot != nil && !view.Snapshot.Operational.Get().MoveWorkInFlight(core.MovePurposeLoginRecovery) {
		entry.wake = true
		entry.busy = false
	}
}

// dropLogin ends a session's failover: the facts no longer hold for its
// failed turn. A decision still running is abandoned.
func (s *continuationService) dropLogin(id string) {
	entry := s.login[id]
	if entry == nil {
		return
	}
	if !entry.fate.CompareAndSwap(loginFateOpen, loginFateAbandoned) {
		// The Move started.
		return
	}
	delete(s.login, id)
	if entry.phase == loginDeciding {
		entry.abort.Abort()
	}
	s.reportBlocked()
}

// startLogin starts the decision a session is owed, once it can be decided
// for: a connected worker, and no Move or other lifecycle operation on it.
func (s *continuationService) startLogin(id string) {
	entry := s.login[id]
	if entry == nil || !entry.wake || entry.phase == loginDeciding || entry.phase == loginSettled {
		return
	}
	view, found := s.latest[id]
	if !found || !view.Connected {
		return
	}
	login := s.environment.login
	if owner := login.claim(id); owner != claimAllowed {
		return
	}
	work, err := s.gate.EnterUnlessDraining("expired-login failover")
	if err != nil {
		// The next daemon decides again from fresh views.
		return
	}
	entry.wake = false
	entry.phase = loginDeciding
	entry.epoch = s.nextEpoch()
	binding, epoch, fate := entry.binding, entry.epoch, entry.fate
	entry.abort = s.loginJobs.Spawn(s.ctx, func(ctx context.Context) loginResult {
		return decideLogin(ctx, login, id, view, binding, epoch, work, func() bool {
			return fate.CompareAndSwap(loginFateOpen, loginFateStarting)
		})
	})
}

// decideLogin is one decision: whether the facts hold and, if so, the Move.
// It releases work, or hands it to the Move.
func decideLogin(ctx context.Context, login *loginSeams, id string, view client.ManagedSessionView, binding loginBinding, epoch uint64, work *core.UpgradeWork, begin func() bool) loginResult {
	result := loginResult{session: id, epoch: epoch}
	confirmation, err := login.confirm(ctx, id, view, binding)
	switch {
	case err != nil:
		work.Release()
		result.kind, result.err = loginOutcomeFailed, err
		return result
	case confirmation.kind == loginObsolete:
		work.Release()
		result.kind, result.reason = loginOutcomeObsolete, confirmation.reason
		return result
	case confirmation.kind == loginNotConfirmed:
		work.Release()
		result.kind, result.reason = loginOutcomeWaiting, confirmation.reason
		return result
	}
	moved, err := login.move(ctx, id, view, binding, work, begin)
	switch {
	case err != nil:
		result.kind, result.err = loginOutcomeFailed, err
	case moved.kind == loginMoved:
		result.kind, result.destination = loginOutcomeMoved, moved.destination
	default:
		result.kind, result.reason = loginOutcomeBlocked, moved.reason
	}
	return result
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
				// It waits for the next change, as a decision that failed does.
				entry.phase = loginWaiting
				entry.fate.Store(loginFateOpen)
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
	switch result.kind {
	case loginOutcomeWaiting:
		slog.Debug("expired-login failover waits for confirmation", "session_id", result.session, "profile_id", entry.binding.profile, "reason", result.reason)
	case loginOutcomeObsolete:
		entry.phase = loginSettled
		slog.Debug("expired-login failover is not needed for the failed turn", "session_id", result.session, "profile_id", entry.binding.profile, "reason", result.reason)
	case loginOutcomeBlocked:
		entry.blocked = true
		if !wasBlocked {
			slog.Info("an expired login blocks a session: no other profile can take it over", "session_id", result.session, "profile_id", entry.binding.profile, "reason", result.reason)
		}
	case loginOutcomeMoved:
		entry.phase = loginSettled
		slog.Info("moved a session off an expired login", "session_id", result.session, "profile_id", entry.binding.profile, "destination_profile_id", result.destination)
	case loginOutcomeFailed:
		if errors.Is(result.err, controller.ErrLoginRecoveryMoveBusy) {
			entry.busy = true
			slog.Debug("expired-login failover waits for the session's work to end", "session_id", result.session, "profile_id", entry.binding.profile)
			break
		}
		if errors.Is(result.err, controller.ErrLoginRecoveryMoveSuperseded) {
			// The worker no longer owes the retry; its view ends this entry.
			slog.Debug("expired-login failover was superseded", "session_id", result.session, "profile_id", entry.binding.profile)
			break
		}
		slog.Warn("expired-login failover did not complete; the session waits for the next change", "session_id", result.session, "profile_id", entry.binding.profile, "error", result.err.Error())
	}
	s.reportBlocked()
	s.resyncLogin(result.session)
}

// resyncLogin takes in the latest view of a session whose decision ended.
// While its Move was starting the loop took in no view or removal of it, so
// an ended retry, a newer failed turn, a removal, a view showing its work
// ended, or a wake that came meanwhile is taken in now, by observeLogin.
func (s *continuationService) resyncLogin(id string) {
	if latest, found := s.latest[id]; found {
		s.observeLogin(id, &latest)
		return
	}
	s.dropLogin(id)
}

// wakeLogin decides again for every session whose decision read evidence that
// has changed since: the rejected logins, a quota publication. A session that
// is settled, or whose Move started, is left alone.
func (s *continuationService) wakeLogin() {
	login := s.environment.login
	if login == nil {
		return
	}
	version := login.evidence()
	if version == s.loginEvidence {
		return
	}
	s.loginEvidence = version
	for _, entry := range s.login {
		if entry.phase != loginSettled && entry.fate.Load() != loginFateStarting {
			entry.wake = true
		}
	}
}

// tickLogin is the loop's tick for the failover: wakes, starts the decisions
// owed, and forgets the sessions the daemon no longer has.
func (s *continuationService) tickLogin(keep func(string) bool) {
	if s.environment.login == nil {
		return
	}
	for _, id := range sortedKeys(s.login) {
		if !keep(id) {
			s.dropLogin(id)
		}
	}
	s.wakeLogin()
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
// quota.
func (r *RuntimeState) confirmLoginFailover(ctx context.Context, id string, view client.ManagedSessionView, binding loginBinding) (loginConfirmation, error) {
	notConfirmed := func(reason string) (loginConfirmation, error) {
		return loginConfirmation{kind: loginNotConfirmed, reason: reason}, nil
	}
	obsolete := func(reason string) (loginConfirmation, error) {
		return loginConfirmation{kind: loginObsolete, reason: reason}, nil
	}
	if view.Snapshot == nil || view.Snapshot.Materialized.LastTurnOutcome == nil {
		return notConfirmed("the session has no failed turn")
	}
	turn := *view.Snapshot.Materialized.LastTurnOutcome
	cause := core.CredentialSyncCauseForFailedTurn(id, &turn)
	if cause == nil || cause.Ordinal != binding.ordinal || cause.LoginFingerprint == nil || *cause.LoginFingerprint != binding.fingerprint {
		return obsolete("the failed turn changed")
	}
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
	type turnProfile struct {
		turn, current string
		found         bool
	}
	provenance, err := spawnBlockingJoin(ctx, "load the failed turn's profile", func() (turnProfile, error) {
		profile, current, found, err := store.LoadSessionTurnProfileCurrent(id, turn.CommandID)
		return turnProfile{profile, current, found}, err
	})
	if err != nil {
		return loginConfirmation{}, err
	}
	if provenance.found && (provenance.turn != binding.profile || provenance.current != binding.profile) {
		return obsolete("the session changed profile after the failed turn")
	}
	backend := r.quotaReportBackend()
	if backend == nil {
		return notConfirmed("the quota report service is not running")
	}
	current, err := backend.currentChildProfileLogin(ctx, &facts.record, binding.profile)
	if err != nil {
		return loginConfirmation{}, err
	}
	rejected := backend.rejectedLogins.Lock()
	verdict := rejected.FailureVerdict(binding.profile, cause, current, view.Connected)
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
// confirmed expired and starts the login-recovery Move to it. It takes work.
func (r *RuntimeState) moveForExpiredLogin(ctx context.Context, id string, view client.ManagedSessionView, binding loginBinding, work *core.UpgradeWork, begin func() bool) (loginMoveResult, error) {
	handedOver := false
	defer func() {
		if !handedOver {
			work.Release()
		}
	}()
	operational := view.Snapshot.Operational.Get()
	effective := core.EffectiveSessionConfigFromOperational(operational.Config, operational.ConfigOptions)
	if effective.Model == nil {
		return loginMoveResult{kind: loginNoDestination, reason: "the session's model is unknown"}, nil
	}
	profile, found := withOwner2(r, func(owner *runtimeStateOwner) (core.HarnessProfile, bool) {
		profile, found := owner.controller().Config.Profiles[binding.profile]
		return profile, found
	})
	if !found {
		return loginMoveResult{kind: loginNoDestination, reason: "the profile was removed"}, nil
	}
	moves := r.loginRecoveryMoveFuncs()
	recovery := core.MoveLoginRecovery{CompletedOrdinal: binding.ordinal, RejectedLogin: binding.fingerprint}
	drawn, err := planAutomaticMove(ctx, r, automaticMoveSource{
		id: id, profile: binding.profile, harness: profile.Kind, model: *effective.Model, effort: effective.Effort,
		nowMs: core.EpochMillis(),
	}, automaticMovePreparation{
		prepare: func(ctx context.Context, destination string) (core.MoveSessionRequest, error) {
			return moves.prepare(ctx, id, destination, recovery)
		},
		// A busy source blocks every destination.
		stops: func(err error) bool { return errors.Is(err, controller.ErrLoginRecoveryMoveBusy) },
		refused: func(destination string, err error) {
			slog.Info("expired-login Move preparation refused", "session_id", id, "profile_id", destination, "error", err.Error())
		},
	})
	if err != nil {
		return loginMoveResult{}, err
	}
	if drawn.move == nil {
		return loginMoveResult{kind: loginNoDestination, reason: "no other enabled profile of this harness can take over this session"}, nil
	}
	move := drawn.move
	if err := ctx.Err(); err != nil {
		move.reservation.Release()
		return loginMoveResult{}, err
	}
	reason := fmt.Sprintf("the login for profile %s was refused and cannot be renewed", binding.profile)
	if !begin() {
		move.reservation.Release()
		return loginMoveResult{}, errLoginAbandoned
	}
	handedOver = true
	// The Move owns its acceptance and its remaining transitions: the decision
	// being abandoned does not abandon it.
	outcome, err := moves.start(context.WithoutCancel(ctx), move.request, reason, work)
	if err != nil {
		move.reservation.Release()
		return loginMoveResult{}, err
	}
	if outcome.Outcome != "completed" {
		move.reservation.Release()
		return loginMoveResult{}, fmt.Errorf("Move %s: %s", outcome.Outcome, debugOptionalString(outcome.Error))
	}
	session := id
	move.reservation.Commit(&session)
	return loginMoveResult{kind: loginMoved, destination: move.destination}, nil
}
