// Port of mj-daemon/src/daemon/session_move.rs.

// Daemon-owned move admission, supervision, and restart reconciliation.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// moveRetryState is one Move this daemon runs again until it settles; see
// currentUnsettledMove for which Moves those are.
type moveRetryState struct {
	operationID string
	generation  uint64
	failures    uint32
	inFlight    bool
}

// A dropped or refused admission leaves a timer owning the durable intent
// unless Destroy has taken over.
type moveRetryAdmissionGuard struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	armed       bool
}

// Rust: `Drop::drop`.
func (s *moveRetryAdmissionGuard) Drop() {
	if !s.armed {
		return
	}
	retry := func() bool {
		entries := s.state.moveRetries.Lock()
		defer s.state.moveRetries.Unlock()
		entry, found := (*entries)[s.sessionID]
		if !found || entry.operationID != s.operationID || !entry.inFlight {
			return false
		}
		entry.inFlight = false
		entry.failures = saturatingIncrement(entry.failures)
		(*entries)[s.sessionID] = entry
		return true
	}()
	if retry {
		s.state.armMoveRetry(s.sessionID, s.operationID, false)
	}
}

// unsettledMove is currentUnsettledMove for one exact Move.
func unsettledMove(id string, operationID string) (core.MoveOperation, bool, error) {
	operation, found, err := currentUnsettledMove(id)
	if err != nil || !found || operation.OperationID != operationID {
		return core.MoveOperation{}, false, err
	}
	return operation, true, nil
}

// currentUnsettledMove is the session's Move when this daemon must run its
// recovery again: the stop of its source has not settled, or it owns the start
// of a parked session's worker, which nothing else in this daemon settles. The
// store decides that, not how an attempt ended.
func currentUnsettledMove(id string) (core.MoveOperation, bool, error) {
	operation, err := store.LoadMoveOperation(id)
	if err != nil {
		return core.MoveOperation{}, false, err
	}
	if operation == nil {
		return core.MoveOperation{}, false, nil
	}
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		return core.MoveOperation{}, false, err
	}
	if session == nil {
		return core.MoveOperation{}, false, nil
	}
	closeRequested, err := store.MoveHasCloseRequest(id, operation.OperationID)
	if err != nil {
		return core.MoveOperation{}, false, err
	}
	if closeRequested {
		return core.MoveOperation{}, false, nil
	}
	if hold, err := store.SessionRecoveryHold(id); err != nil || hold.DestroyOnly() {
		return core.MoveOperation{}, false, err
	}
	suspendGeneration, err := store.LoadSuspendGeneration(id)
	if err != nil {
		return core.MoveOperation{}, false, err
	}
	if core.MoveAwaitsSourceStopReconciliation(
		operation.InPlace,
		operation.Phase,
		operation.QueueAdmissionStarted,
		session.State,
		operation.RecoverySession != nil,
		operation.CheckpointRetained(),
		suspendGeneration != nil,
		operation.Error != nil,
	) {
		return *operation, true, nil
	}
	ownsBoot, err := store.ParkedMoveOwnsBoot(id)
	if err != nil || !ownsBoot {
		return core.MoveOperation{}, false, err
	}
	return *operation, true, nil
}

// What a daemon-side lifecycle cancel did.
type cancelLifecycleOutcome int

const (
	// A running lifecycle was asked to cancel.
	cancelLifecycleOutcomeCancelledActive cancelLifecycleOutcome = iota
	// No lifecycle ran; a dormant fenced in-place Move now recovers.
	cancelLifecycleOutcomeStartedDormantCancel
	// A dormant `DispatchReleased` Move is completing rather than cancelling.
	cancelLifecycleOutcomeCompletingDispatchReleased
	// There was nothing this daemon could cancel or recover.
	cancelLifecycleOutcomeNotRunning
)

// One fenced in-place Move's automatic recovery attempts in this daemon.
type fencedMoveRecoveryState struct {
	operationID           string
	phase                 core.MovePhase
	cancellationRequested bool
	// The fresh connection that last consumed an automatic attempt.
	lastAdmittedGeneration *uint64
	// The connection whose automatic attempt is running right now.
	inFlightGeneration *uint64
	// The newest fresh connection that arrived during the backoff.
	pendingGeneration *uint64
	// Whether a timer is waiting to retry `pending_generation` at the
	// deadline. Only one timer is armed per entry.
	wakeupArmed         bool
	consecutiveFailures uint32
	nextAllowedAt       *time.Time
}

// Rust: `FencedMoveRecoveryState::new`.
func newFencedMoveRecoveryState(operation *core.MoveOperation) fencedMoveRecoveryState {
	return fencedMoveRecoveryState{
		operationID:            operation.OperationID,
		phase:                  operation.Phase,
		cancellationRequested:  operation.CancellationRequested,
		lastAdmittedGeneration: nil,
		inFlightGeneration:     nil,
		pendingGeneration:      nil,
		wakeupArmed:            false,
		consecutiveFailures:    0,
		nextAllowedAt:          nil,
	}
}

// Clears the in-flight marker on every exit path, including a refused
// admission, so a refusal never burns the connection's automatic attempt.
type fencedMoveRecoveryInFlight struct {
	state       *RuntimeState
	sessionID   string
	operationID string
	generation  uint64
}

// Rust: `Drop::drop`.
func (f *fencedMoveRecoveryInFlight) Drop() {
	entries := f.state.fencedMoveRecovery.Lock()
	defer f.state.fencedMoveRecovery.Unlock()
	entry, found := (*entries)[f.sessionID]
	if found && entry.operationID == f.operationID && sameGeneration(entry.inFlightGeneration, f.generation) {
		entry.inFlightGeneration = nil
		(*entries)[f.sessionID] = entry
	}
}

type moveRecoveryOwners struct {
	moves  map[string]struct{}
	closes map[string]struct{}
}

func publicQuotaFailure(errorArg error, reference string) l10n.Message {
	// General configuration refusals can contain parser source lines. Only
	// the Move safety check's explicit code certifies journal-safe text.
	if refusal, ok := core.RefusalOf(errorArg); ok {
		if code, coded := refusal.Code(); coded && code == controller.QuotaMoveSafetyRefusal {
			if words := refusal.Words(); !words.IsZero() {
				return words
			}
			return l10n.Msg("%s", refusal.Message())
		}
	}
	return l10n.Msg("details are in the daemon log under reference %s", reference)
}

func validatePreparedMoveEnvironment(prepared bool, durable bool) error {
	if prepared != durable {
		return errors.New("the Move's environment decision changed after preparation; prepare and confirm the Move again")
	}
	return nil
}

func (r *RuntimeState) reserveContainerCapacityForMove(ctx context.Context, request *core.MoveSessionRequest) (containerAdmission, bool, error) {
	selection := &request.Preparation.Selection
	type admission struct {
		targetID   string
		allocation core.SessionResourceAllocation
		inPlace    bool
	}
	decided, err := withOwner2(r, func(owner *runtimeStateOwner) (admission, error) {
		controllerArg := owner.controller()
		source := controllerArg.State.Sessions.GetShared(selection.SessionID)
		if source == nil {
			return admission{}, fmt.Errorf("unknown session %s", core.RustDebugString(selection.SessionID))
		}
		targetID := source.TargetTemplateID
		if selection.TargetTemplateID != nil {
			targetID = *selection.TargetTemplateID
		}
		var previous *core.MoveOperation
		if committed := owner.committed(); committed != nil {
			previous = committed.Moves.GetShared(source.ID)
		}
		inPlace, err := controller.MoveInPlaceForRecord(&controllerArg.State, source, selection, controllerArg.Config.Targets, previous)
		if err != nil {
			return admission{}, core.RefusalPrecondition(err.Error())
		}
		return admission{targetID, controller.MoveRequestedAllocation(&controllerArg.State, source, selection), inPlace}, nil
	})
	if err != nil {
		return containerAdmission{}, false, err
	}
	if err := validatePreparedMoveEnvironment(request.Preparation.InPlace, decided.inPlace); err != nil {
		return containerAdmission{}, false, core.RefusalPrecondition(err.Error())
	}
	// An in-place Move replaces only the harness in the existing
	// environment, so it creates no additional container commitment.
	if decided.inPlace {
		return containerAdmission{}, false, nil
	}
	admitted, err := r.admitContainerLaunch(ctx, containerLaunch{
		targetID:   decided.targetID,
		allocation: decided.allocation,
		sessionID:  &selection.SessionID,
		replaced:   map[string]struct{}{selection.SessionID: {}},
	})
	return admitted, err == nil, err
}

func (r *RuntimeState) PrepareMoveSession(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error) {
	return r.prepareMoveSessionFor(ctx, selection, nil, nil)
}

func (r *RuntimeState) prepareMoveSessionFor(ctx context.Context, selection core.MoveSelection, quota *core.QuotaRecovery, login *core.MoveLoginRecovery) (core.MovePreparation, error) {
	// Once teardown begins, only Destroy can continue; say so before the Move
	// looks at the source's host.
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, refuseAfterTeardown(selection.SessionID)
	}); err != nil {
		return core.MovePreparation{}, err
	}
	type sourceFacts struct {
		harness         core.HarnessKind
		active          bool
		hasRequestQueue bool
		remoteRecovery  bool
		sourceTarget    string
	}
	facts, err := withOwner2(r, func(owner *runtimeStateOwner) (sourceFacts, error) {
		controllerArg := owner.controller()
		source := controllerArg.State.Sessions.GetShared(selection.SessionID)
		if source == nil {
			// The HTTP API resolved a prefix; the session can still be gone.
			return sourceFacts{}, core.RefusalUnusablef("target session %s does not exist or was destroyed", selection.SessionID)
		}
		active := source.State == core.SessionStateRunning || source.State == core.SessionStateDisconnected
		return sourceFacts{
			harness:         source.HarnessKind,
			active:          active,
			sourceTarget:    source.TargetTemplateID,
			hasRequestQueue: controllerArg.SourceHasRequestQueue(source.ID),
			remoteRecovery: (source.State == core.SessionStateError || active) &&
				core.LocatorNeedsConnection(source.Target),
		}, nil
	})
	if err != nil {
		return core.MovePreparation{}, err
	}
	var loss *controller.ConfirmedTargetLoss
	if facts.remoteRecovery {
		sessionID := selection.SessionID
		source, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(sessionID) })
		if err != nil {
			return core.MovePreparation{}, err
		}
		if source == nil {
			return core.MovePreparation{}, errors.New("Move session is missing")
		}
		confirmed, found, err := r.inspectDisconnectedTarget(ctx, source, nil)
		if err != nil {
			return core.MovePreparation{}, err
		}
		if found {
			loss = &confirmed
		}
	}
	if loss != nil {
		return blocking(ctx, func() (core.MovePreparation, error) {
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return core.MovePreparation{}, err
			}
			source := loaded.State.Sessions.GetShared(selection.SessionID)
			if source == nil {
				return core.MovePreparation{}, errors.New("Move session is missing")
			}
			if !loss.StillMatches(source, &loaded.Config) {
				return core.MovePreparation{}, errors.New("source placement changed; prepare Move again")
			}
			recovery, err := controller.ResumeMoveRecoverySource(&loaded, selection.SessionID)
			if err != nil {
				return core.MovePreparation{}, err
			}
			notice := recovery.Notice
			selection.InheritWorkerChoices = false
			return core.MovePreparation{
				ContainerUpgrade:          nil,
				DestinationChecks:         core.DestinationChecksChecked,
				RoutePreview:              nil,
				SuspendPreflight:          nil,
				SkipKeepSizes:             []core.SkipKeepSize{},
				SourceUnavailable:         true,
				SourceRecovery:            &notice,
				InPlace:                   false,
				StopsSubagents:            false,
				Conversion:                nil,
				SourceProfileID:           source.LastProfile,
				SourceTargetTemplateID:    source.TargetTemplateID,
				Selection:                 selection,
				SizedByDestinationDefault: false,
				CrossHarness:              false,
				Active:                    false,
				QueuedCommands:            []core.MaterializedQueuedPrompt{},
				LockedQueue:               nil,
				Fingerprint:               "",
				OperationID:               "",
			}, nil
		})
	}
	var snapshot *core.ManagedSessionSnapshot
	if facts.active {
		refreshed, held, err := controller.RefreshMoveSource(ctx, &r.sessionManager, selection.SessionID)
		if err != nil {
			return core.MovePreparation{}, err
		}
		if held {
			snapshot = &refreshed
		}
	}
	catalog, installed := r.profileCatalog.Get()
	if !installed {
		panic("catalog installed before serving")
	}
	destinationTarget := facts.sourceTarget
	if selection.TargetTemplateID != nil {
		destinationTarget = *selection.TargetTemplateID
	}
	preparation, err := blocking(ctx, func() (core.MovePreparation, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.MovePreparation{}, err
		}
		if err := store.Ec2PlacementRefusal(loaded.Config.Ec2TargetOperation(destinationTarget), destinationTarget); err != nil {
			return core.MovePreparation{}, err
		}
		release, err := r.acquireEc2PreviewGuard(&loaded.Config, destinationTarget)
		if err != nil {
			return core.MovePreparation{}, err
		}
		defer release()
		limits := r.moveHostLimits(ctx, &loaded.Config)
		return loaded.PrepareMoveSessionControlled(ctx, catalog, selection, core.ProcessExecutor{}, limits, r.accountHolds())
	})
	if err != nil {
		r.reloadAfterStaleConfiguration(ctx, err)
		return core.MovePreparation{}, err
	}
	if preparation.ContainerUpgrade != nil || preparation.ContainerResize {
		return preparation, nil
	}
	preparation.SourceUnavailable = facts.active &&
		(snapshot == nil || !snapshot.Operational.Get().NativeSessionIsReady())
	preparation.Active = preparation.Active || preparation.SourceUnavailable
	if snapshot != nil {
		// Old workers cannot freeze the child set, so their stop hook
		// requires a warning even when no child is recorded yet.
		if facts.hasRequestQueue {
			if version := snapshot.Operational.Get().RelayProtocolVersion; version != nil &&
				!controller.WorkerDrainsSubagentRequests(*version) {
				preparation.StopsSubagents = true
			}
		}
		operational := snapshot.Operational.Get()
		automatic := core.MovePurpose("")
		switch {
		case login != nil:
			automatic = core.MovePurposeLoginRecovery
		case quota != nil:
			automatic = core.MovePurposeQuotaRetry
		}
		purpose := controller.CheckMoveActivity(&preparation, operational, facts.harness, automatic)
		if purpose == core.MovePurposeLoginRecovery {
			fingerprint, err := controller.LoginRecoveryMoveFingerprint(
				preparation.Selection.SessionID,
				preparation.Fingerprint,
				login,
				facts.harness,
				operational,
			)
			if err != nil {
				return core.MovePreparation{}, err
			}
			preparation.Fingerprint = fingerprint
		}
		if purpose == core.MovePurposeQuotaRetry {
			if preparation.SourceProfileID != quota.ProfileID ||
				!equalOptionalString(operational.Continuation.UserCommandID, quota.UserCommandID) ||
				!equalOptionalString(operational.Continuation.CompletedCommandID, quota.CompletedCommandID) {
				return core.MovePreparation{}, errors.New("quota Move source frontier changed during preparation")
			}
			fingerprint, err := controller.QuotaMoveFingerprint(
				preparation.Selection.SessionID,
				preparation.Fingerprint,
				operational,
			)
			if err != nil {
				return core.MovePreparation{}, err
			}
			preparation.Fingerprint = fingerprint
		}
	}
	return preparation, nil
}

// equalOptionalString is `value.as_ref() == Some(&expected)`.
func equalOptionalString(value *string, expected string) bool {
	return value != nil && *value == expected
}

func (r *RuntimeState) prepareQuotaMove(ctx context.Context, sessionID string, profileID string, quota *core.QuotaRecovery) (core.MoveSessionRequest, error) {
	return r.prepareAutomaticMove(ctx, sessionID, profileID, quota, nil)
}

// prepareAutomaticMove prepares an unattended in-place Move to profileID for
// a quota switch or a login recovery, refusing unless the Move is safe
// without interruption.
func (r *RuntimeState) prepareAutomaticMove(ctx context.Context, sessionID string, profileID string, quota *core.QuotaRecovery, login *core.MoveLoginRecovery) (core.MoveSessionRequest, error) {
	preparation, err := r.prepareMoveSessionFor(ctx, core.MoveSelection{
		OracleChoice:            nil,
		SessionID:               sessionID,
		ProfileID:               &profileID,
		TargetTemplateID:        nil,
		Consent:                 core.SuspendConsent{},
		SkipKeepPaths:           []string{},
		ClearResourceAllocation: false,
		AdditionalMounts:        nil,
		ResourceAllocation:      nil,
		Subagents:               nil,
	}, quota, login)
	if err != nil {
		return core.MoveSessionRequest{}, err
	}
	blockers := []string{}
	for _, check := range []struct {
		blocked bool
		reason  string
	}{
		{!preparation.InPlace, "the environment would change"},
		// This selection names no container settings, so preparation set them
		// only to drop the session's saved ones. Nobody agreed to that here.
		{
			preparation.Selection.ClearResourceAllocation || preparation.Selection.AdditionalMounts != nil,
			"the Move would remove the session's saved container settings",
		},
		{preparation.CrossHarness, "the native conversation cannot be kept"},
		{preparation.Active && login == nil, "the session has active work or its worker is unavailable"},
		{preparation.StopsSubagents, "the Move cannot guarantee that sub-agents stay running"},
		{preparation.Conversion != nil, "the workspace requires conversion"},
	} {
		if check.blocked {
			blockers = append(blockers, check.reason)
		}
	}
	if len(blockers) > 0 {
		return core.MoveSessionRequest{}, core.RefusalPreconditionf(
			"Cannot switch profiles automatically: %s", strings.Join(blockers, "; "),
		).WithCode(controller.QuotaMoveSafetyRefusal)
	}
	// A source blocker, whatever its cause (work in flight, a foreign
	// checkpoint barrier, an unready native session, work the store holds),
	// is the source's, not the destination's: it ends the draw for every
	// destination. The failover decides from its own view whether it waits for
	// a change or backs off.
	if login != nil && preparation.Active {
		return core.MoveSessionRequest{}, controller.ErrLoginRecoveryMoveBusy
	}
	if login != nil {
		if err := r.checkLoginRecoveryDestination(ctx, sessionID, profileID, &preparation, login); err != nil {
			return core.MoveSessionRequest{}, err
		}
	}
	queue := core.ResumeQueueDispositionStart
	return core.MoveSessionRequest{
		Preparation:             preparation,
		Queue:                   &queue,
		AcknowledgeInterruption: false,
		LoginRecovery:           login,
	}, nil
}

// checkLoginRecoveryDestination refuses a destination that could not run the
// retry the worker owes: after the in-place Move the worker submits it only
// once it holds the destination profile's own stored Claude login and that
// login differs from the refused one (worker recoverAuthentication,
// core.RetryOwner). A profile that authenticates another way, holds no login,
// or holds the refused one is a lasting refusal; an unreadable store is a
// plain error, so the draw tries another destination and, with none left, the
// failover backs off. The site is the one the Move launches at
// (Controller.MoveLaunchSite), the same preparation asks for the launch check.
func (r *RuntimeState) checkLoginRecoveryDestination(ctx context.Context, sessionID, profileID string, preparation *core.MovePreparation, login *core.MoveLoginRecovery) error {
	if preparation.Selection.TargetTemplateID == nil {
		return errors.New("login recovery Move has no destination target")
	}
	targetID := *preparation.Selection.TargetTemplateID
	type destination struct {
		profile    core.HarnessProfile
		storedAuth bool
	}
	found, err := blocking(ctx, func() (destination, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return destination{}, err
		}
		source := loaded.State.Sessions.GetShared(sessionID)
		if source == nil {
			return destination{}, errors.New("Move session is missing")
		}
		profile, err := loaded.Config.NamedProfile(profileID)
		if err != nil {
			return destination{}, err
		}
		site, err := loaded.MoveLaunchSite(source, targetID, preparation.InPlace)
		if err != nil {
			return destination{}, err
		}
		return destination{profile: profile, storedAuth: accounts.UsesStoredLogin(profileID, &profile, site)}, nil
	})
	if err != nil {
		return err
	}
	if found.profile.Kind != core.HarnessKindClaude {
		return nil
	}
	refuse := func(reason string) error {
		return core.RefusalPreconditionf("Cannot switch profiles automatically: %s", reason).
			WithCode(controller.QuotaMoveSafetyRefusal)
	}
	if !found.storedAuth {
		return refuse("the profile does not sign in with its own Claude login")
	}
	fingerprint, signedIn, err := sessionruntime.StoredClaudeAccessToken(ctx, &found.profile)
	switch {
	case err != nil:
		return fmt.Errorf("read the destination profile's login: %w", err)
	case !signedIn:
		return refuse("the profile is not signed in")
	case fingerprint == login.RejectedLogin:
		return refuse("the profile holds the refused login")
	}
	return nil
}

func (r *RuntimeState) startQuotaMove(ctx context.Context, request core.MoveSessionRequest, reason string, continuation core.QuotaMoveContinuation, admission *core.UpgradeWork) (core.MoveOutcome, error) {
	return r.runAutomaticMove(ctx, request, &struct {
		V0 string
		V1 core.QuotaMoveContinuation
	}{reason, continuation}, admission, "quota Move")
}

// runAutomaticMove admits an unattended Move and waits for its outcome. It
// ends the caller's admission whether or not the Move was admitted. what
// names the Move in errors.
func (r *RuntimeState) runAutomaticMove(ctx context.Context, request core.MoveSessionRequest, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}, admission *core.UpgradeWork, what string) (core.MoveOutcome, error) {
	started, err := r.admitMoveSession(ctx, request, nil, quotaMove)
	admission.Release()
	if err != nil {
		return core.MoveOutcome{}, err
	}
	defer started.dropDestroyAdmission()
	defer started.acceptance.Close()
	defer started.result.Close()
	channel := started.result.Clone()
	defer channel.Close()
	result, err := runtimeStateWaitLifecycleResult(ctx, started.result)
	r.removeCompletedLifecycle(channel)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	switch result := result.(type) {
	case daemonLifecycleResultMove:
		return result.value, nil
	case daemonLifecycleResultDone:
		return core.MoveOutcome{}, core.OperationCancelled(what + " was cancelled before it started")
	default:
		return core.MoveOutcome{}, errors.New(what + " returned an unrelated lifecycle result")
	}
}

// Resolve admission before the lifecycle or web request is acknowledged.
func (r *RuntimeState) startMoveSession(ctx context.Context, request core.MoveSessionRequest, control LifecycleControl) (startedLifecycle, error) {
	return r.admitMoveSession(ctx, request, &control, nil)
}

// moveWorker stages a parked wake, checkpoint upgrade or Windows memory
// helper between passes. Keep the accepted configuration and original
// source (nil for recovery), but reload the records after each yield.
func (r *RuntimeState) moveWorker(loaded *controller.Controller, id, operationID string, control LifecycleControl, source *core.SessionRecord) controller.LifecycleWorker {
	accepted := func() (controller.Controller, error) {
		return reloadAcceptedController(loaded)
	}
	loadOperation := func() (*core.MoveOperation, error) {
		operation, err := store.LoadMoveOperation(id)
		if err != nil {
			return nil, err
		}
		if operation == nil || operation.OperationID != operationID {
			return nil, errors.New("Move changed during worker preparation")
		}
		return operation, nil
	}
	return controller.LifecycleWorker{Request: &lifecyclePreparation{
		prepare: func(ctx context.Context, cancelled *atomic.Bool) (*controller.PreparedWorker, error) {
			return prepareBeforeAdmission(ctx, control.shutdown, cancelled, 0, func(ctx context.Context, inner core.CancellableProcessExecutor) (*controller.PreparedWorker, error) {
				operation, err := loadOperation()
				if err != nil {
					return &controller.PreparedWorker{Err: err}, nil
				}
				current, err := accepted()
				if err != nil {
					return &controller.PreparedWorker{Err: err}, nil
				}
				executor := newDaemonStageReportingExecutor(inner, r, id)
				return current.PrepareMoveWorker(ctx, operation, &executor), nil
			})
		},
		settle: func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, admission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
			outcome, err := state.moveControllerWork(ctx, id, control, accepted, func(ctx context.Context, current controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
				// The saved operation carries a cancel recorded during staging.
				operation, err := loadOperation()
				if err != nil {
					return core.MoveOutcome{}, err
				}
				var next controller.LifecycleWorker
				// A staging failure can also be stale. The controller checks
				// the launch before deciding whether the error still applies.
				if !operation.InPlace && !operation.CancellationRequested {
					next = state.moveWorker(loaded, id, operationID, control, source)
				}
				next.Prepared = prepared
				outcome, err := current.RecoverMoveManagedControlled(ctx, &admission, *operation, executor, manager, next)
				if err == nil && source != nil && outcome.Outcome == "completed" {
					state.noticeMoveDelegationDowngrade(&current, source)
				}
				return outcome, err
			})
			if err != nil {
				var request *lifecyclePreparation
				if source != nil && !errors.As(err, &request) {
					state.tellLiveParentAboutStoppedSubagents(ctx, id)
				}
				return nil, err
			}
			return daemonLifecycleResultMove{value: outcome}, nil
		},
	}}
}

func (r *RuntimeState) admitMoveSession(ctx context.Context, request core.MoveSessionRequest, control *LifecycleControl, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}) (startedLifecycle, error) {
	selection := request.Preparation.Selection
	operationID := request.Preparation.OperationID
	if request.Preparation.ContainerResize {
		// The settings save owns admission, capacity and durable reconciliation.
		// Retain its outcome for receipt waiters without registering a Move.
		if quotaMove != nil || request.LoginRecovery != nil || selection.ProfileID == nil || selection.TargetTemplateID == nil ||
			selection.AdditionalMounts == nil || selection.ResourceAllocation == nil || request.Queue != nil {
			return startedLifecycle{}, controller.MoveConfirmationExpired()
		}
		reference, err := core.NewCommandID("lifecycle")
		if err != nil {
			return startedLifecycle{}, err
		}
		change := core.ContainerSettingsChange{ResourceAllocation: selection.ResourceAllocation, Mounts: *selection.AdditionalMounts}
		settings, err := r.setContainerSettings(ctx, selection.SessionID, change, &moveResizeConfirmation{request: &request, control: control})
		if err != nil {
			// A prepared size can fit once another session releases RAM.
			// Report that conflict to both Move confirmation endpoints.
			if refusal, ok := core.RefusalOf(err); ok {
				if code, _ := refusal.Code(); code == capacityExceededCode {
					return startedLifecycle{}, core.RefusalPreconditionMsg(refusal.Words()).WithCode(code)
				}
			}
			return startedLifecycle{}, err
		}
		outcome := core.MoveOutcome{
			OperationID: operationID, SessionID: selection.SessionID,
			ProfileID: *selection.ProfileID, TargetTemplateID: *selection.TargetTemplateID,
		}
		switch settings.saved {
		case containerResizeApplied:
			outcome.Outcome = "completed"
		case containerResizePending:
			outcome.Outcome = "interrupted"
			outcome.RecoveryWords = new(l10n.Msg(core.MoveResizeInterruptedNotice))
		case containerSettingsDeferred:
			outcome.Outcome = core.MoveContainerResizeDeferred
			outcome.RecoveryWords = new(l10n.Msg(core.MoveResizeDeferredNotice))
		default:
			return startedLifecycle{}, controller.MoveConfirmationExpired()
		}
		if outcome.RecoveryWords != nil {
			outcome.Recovery = new(outcome.RecoveryWords.English())
		}
		receipt := client.LifecycleReceipt{SessionID: selection.SessionID, OperationID: reference}
		result := settledLifecycleWatch[daemonLifecycleResult](daemonLifecycleResultMove{value: outcome})
		return withOwner(r, func(owner *runtimeStateOwner) startedLifecycle {
			owner.retainLifecycleResult(receipt, lifecycleKindMove, result)
			return startedLifecycle{receipt: receipt, result: result.Clone(), acceptance: settledLifecycleWatch(struct{}{})}
		}), nil
	}
	// Preparation resolves inherited settings. Compare those settings,
	// never just the verb or a freshly generated preparation identifier.
	// serde writes the quota half, an `Option<(String, _)>`, as null or a
	// two-element array.
	var quotaKey any
	if quotaMove != nil {
		quotaKey = []any{quotaMove.V0, quotaMove.V1}
	}
	automatic := quotaMove != nil || request.LoginRecovery != nil
	key, err := moveLifecycleRequestKey(request, quotaKey)
	if err != nil {
		return startedLifecycle{}, err
	}
	sessionID := selection.SessionID
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	origin := core.LifecycleOriginPerson
	if automatic {
		origin = core.LifecycleOriginAutomatic
	}
	var cleanup lifecycleCleanup
	result, err := r.admitPreparedLifecycle(ctx, sessionID, lifecycleKindMove, lifecycleStart{
		onExit:                 cleanup.release,
		origin:                 origin,
		automaticQuotaRecovery: quotaMove != nil,
		checkpointWorker:       !request.Preparation.InPlace,
		resumeWorkspaceID:      nil,
		requestKey:             &key,
		control:                control,
		phase:                  lifecyclePhaseExecuting{},
		moveOperationID:        &operationID,
		deferrableAdmission:    nil,
		holdsThroughDrain:      false,
	}, acceptance, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		// The acceptance sender ends with this pass: a parked Move asks for
		// its worker only once it is accepted.
		defer accepted.Close()
		// The accepted Move keeps its destination across every preparation.
		// Arm the retry only after the target and capacity are free.
		cleanup.add(func() { state.armMoveRetry(sessionID, operationID, true) })
		outcome, err := func() (core.MoveOutcome, error) {
			source, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(sessionID) })
			if err != nil {
				return core.MoveOutcome{}, err
			}
			if source == nil {
				return core.MoveOutcome{}, errors.New("Move session is missing")
			}
			lost := false
			if !automatic &&
				(source.State == core.SessionStateRunning || source.State == core.SessionStateDisconnected || source.State == core.SessionStateError) &&
				core.LocatorNeedsConnection(source.Target) {
				_, found, err := state.inspectDisconnectedTarget(ctx, source, &control)
				if err != nil {
					return core.MoveOutcome{}, err
				}
				lost = found
			}
			if lost {
				preparation, err := state.PrepareMoveSession(ctx, request.Preparation.Selection)
				if err != nil {
					return core.MoveOutcome{}, err
				}
				hint, hinted := preparation.RecoveryHint()
				if !hinted {
					return core.MoveOutcome{}, errors.New("source placement changed; prepare Move again")
				}
				return core.MoveOutcome{}, errors.New(hint)
			}
			capacity, admitted, err := state.reserveContainerCapacityForMove(ctx, &request)
			if err != nil {
				return core.MoveOutcome{}, err
			}
			if admitted {
				cleanup.add(capacity.Drop)
			}
			catalog, installed := state.profileCatalog.Get()
			if !installed {
				panic("catalog installed before serving")
			}
			return state.runMoveControllerWork(ctx, sessionID, control,
				func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
					targetID := source.TargetTemplateID
					if selection.TargetTemplateID != nil {
						targetID = *selection.TargetTemplateID
					}
					if admitted {
						if err := capacity.validateDestination(&loaded.Config, targetID); err != nil {
							return core.MoveOutcome{}, err
						}
					}
					if err := store.Ec2PlacementRefusal(loaded.Config.Ec2TargetOperation(targetID), targetID); err != nil {
						return core.MoveOutcome{}, err
					}
					release, err := state.acquireEc2AdmissionGuard(&loaded.Config, targetID)
					if err != nil {
						return core.MoveOutcome{}, err
					}
					cleanup.add(release)
					worker := state.moveWorker(&loaded, sessionID, operationID, control, source)
					outcome, err := loaded.MoveSessionManagedControlledWithAdmission(
						ctx,
						&sessionAdmission,
						catalog,
						request,
						quotaMove,
						executor,
						manager,
						func() { accepted.SendReplace(&async.Result[struct{}]{}) },
						worker,
						state.accountHolds(),
					)
					if err == nil && outcome.Outcome == "completed" {
						state.noticeMoveDelegationDowngrade(&loaded, source)
					}
					return outcome, err
				})
		}()
		if err != nil {
			var request *lifecyclePreparation
			if !errors.As(err, &request) {
				state.tellLiveParentAboutStoppedSubagents(ctx, sessionID)
			}
			return nil, err
		}
		return daemonLifecycleResultMove{value: outcome}, nil
	})
	if err != nil {
		return startedLifecycle{}, err
	}
	profileID := ""
	if selection.ProfileID != nil {
		profileID = *selection.ProfileID
	}
	targetID := ""
	if selection.TargetTemplateID != nil {
		targetID = *selection.TargetTemplateID
	}
	r.setLifecycleResumeDestination(sessionID, profileID, targetID)
	return result, nil
}

// A completed Move can retain an owner's choice even when its new harness
// cannot launch Mjolnir delegation. Tell every surface what is now active.
func (r *RuntimeState) noticeMoveDelegationDowngrade(loaded *controller.Controller, source *core.SessionRecord) {
	if source.Subagents == nil {
		return
	}
	previous := source.Subagents.ForLaunch(source.HarnessKind, nil)
	if !previous.UsesMjolnir() {
		return
	}
	owns, known := loaded.State.OwnsEnvironment(source.ID)
	destination := loaded.State.Sessions.GetShared(source.ID)
	if !known || !owns || destination == nil || !destination.Subagents.UsesMjolnir() {
		return
	}
	policy := destination.Subagents.ForLaunch(destination.HarnessKind, nil)
	if !policy.IsNative() {
		return
	}
	words := joinNotices([]l10n.Message{
		l10n.Msg("Profile %s (%s) does not support Mjolnir delegation. Using sub-agent mode %s for this session.", destination.LastProfile, destination.HarnessKind.DisplayName(), "native"),
		l10n.Msg("The oracle (ask_oracle) requires Mjolnir delegation and is inactive for this session."),
	})
	r.pushSurfaceNoticeWords(source.ID, words, &words)
}

func moveLifecycleRequestKey(request core.MoveSessionRequest, quotaKey any) (string, error) {
	parts := []any{request.Preparation.Selection, request.Queue, request.AcknowledgeInterruption, quotaKey}
	if request.ExpectedProvider != nil {
		parts = append(parts, request.ExpectedProvider)
	}
	if request.LoginRecovery != nil {
		parts = append(parts, request.LoginRecovery)
	}
	encoded, err := core.SerdeJSON(parts)
	return string(encoded), err
}

func (r *RuntimeState) MoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	selection := request.Preparation.Selection
	operationID := request.Preparation.OperationID
	sessionID := selection.SessionID
	started, err := r.admitMoveSession(ctx, request, nil, nil)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	defer started.dropDestroyAdmission()
	defer started.acceptance.Close()
	defer started.result.Close()
	channel := started.result.Clone()
	defer channel.Close()
	// Resource/preparation refusals still precede acceptance on the
	// legacy wait-for-outcome surface, just as on the receipt API.
	if _, err := started.confirmAcceptance(ctx); err != nil {
		r.removeCompletedLifecycle(channel)
		return core.MoveOutcome{}, err
	}
	result, err := runtimeStateWaitLifecycleResult(ctx, started.result)
	r.removeCompletedLifecycle(channel)
	if err != nil {
		// A caller that gave up is not told the Move failed.
		if ctx.Err() != nil {
			return core.MoveOutcome{}, ctx.Err()
		}
		failure := errorChainText(err)
		recovery := "Inspect session status and prepare Move again; any verified checkpoint is retained."
		profileID := ""
		if selection.ProfileID != nil {
			profileID = *selection.ProfileID
		}
		targetID := ""
		if selection.TargetTemplateID != nil {
			targetID = *selection.TargetTemplateID
		}
		return core.MoveOutcome{
			OperationID:      operationID,
			SessionID:        sessionID,
			ProfileID:        profileID,
			TargetTemplateID: targetID,
			Outcome:          "failed",
			Error:            &failure,
			PublicError:      nil,
			Recovery:         &recovery,
		}, nil
	}
	moved, isMove := result.(daemonLifecycleResultMove)
	if !isMove {
		return core.MoveOutcome{}, errors.New("move returned an unrelated lifecycle result")
	}
	return moved.value, nil
}

func (r *RuntimeState) recoverMoves(ctx context.Context, operations []core.MoveOperation, closeOperations map[string]struct{}, skipReplay map[string]struct{}) (moveRecoveryOwners, error) {
	owned := map[string]struct{}{}
	closes := map[string]struct{}{}
	// Schedule non-admitted background revocation for any ephemeral Move
	// credentials left on non-active moves without blocking startup on SSH.
	for index := range operations {
		if !operations[index].IsActive() && len(operations[index].GrantedKeys) > 0 {
			controller.SpawnMoveKeyCleanupBackground()
			break
		}
	}
	// Recover any pre-149 LegacyMoveOperation rows across an upgrade:
	// - Fully resolved legacy moves are deleted immediately (local SQLite).
	// - Retryable inactive (Failed/Cancelled) moves retaining a handoff,
	//   checkpoint, or prepared destination are converted to current
	//   MoveOperation rows locally so retryability and archive retention survive.
	// - Active or unfinished-queue moves are admitted as supervised
	//   background lifecycle tasks (holds_through_drain: false) so remote
	//   cleanup, worker probes, and relay connections never block startup.
	if legacyOperations, err := store.LoadLegacyMoveOperations(); err == nil {
		for _, row := range legacyOperations {
			sessionID := row.SessionID
			legacy := row.Operation
			if _, skip := skipReplay[sessionID]; skip {
				continue
			}
			if legacy.IsResolved() {
				_ = store.DeleteMoveOperation(sessionID)
				continue
			}
			if !legacy.NeedsRecovery() {
				converted := legacy.IntoRetryableMoveOperation(sessionID)
				if err := store.SaveMoveOperation(&converted); err != nil {
					slog.Warn("could not migrate retryable legacy Move row; preserving legacy row",
						"session_id", sessionID,
						"operation_id", legacy.OperationID,
						"error", errorChainText(err))
				}
				continue
			}
			operationID := legacy.OperationID
			key := fmt.Sprintf("legacy-recovery:%s", operationID)
			legacyForTask := legacy
			result, err := r.admitLifecycle(ctx, sessionID, lifecycleKindMove, lifecycleStart{
				origin:              core.LifecycleOriginAutomatic,
				resumeWorkspaceID:   nil,
				requestKey:          &key,
				control:             nil,
				phase:               lifecyclePhaseExecuting{},
				moveOperationID:     &operationID,
				deferrableAdmission: nil,
				holdsThroughDrain:   false,
			}, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
					func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], _ *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
						notice, err := loaded.RecoverLegacyMoveOperation(ctx, sessionID, &legacyForTask, executor)
						if err != nil {
							return core.MoveOutcome{}, err
						}
						_ = store.DeleteMoveOperation(sessionID)
						recovery := notice.English()
						return core.MoveOutcome{
							OperationID:      legacyForTask.OperationID,
							SessionID:        sessionID,
							ProfileID:        legacyForTask.SourceProfileID,
							TargetTemplateID: legacyForTask.SourceTargetTemplateID,
							Outcome:          "completed",
							Error:            nil,
							PublicError:      nil,
							Recovery:         &recovery,
							RecoveryWords:    &notice,
						}, nil
					})
				if err != nil {
					return nil, err
				}
				if outcome.RecoveryWords != nil {
					state.pushNoticeMsg(sessionID, *outcome.RecoveryWords)
				}
				return daemonLifecycleResultMove{value: outcome}, nil
			})
			if err != nil {
				return moveRecoveryOwners{}, err
			}
			owned[sessionID] = struct{}{}
			state := r
			channel := result.Clone()
			goLogged("legacy Move recovery", func() {
				defer channel.Close()
				defer result.Close()
				// A failure is the lifecycle's to report: it logs it and
				// tells the conversation, unless it yielded to a handoff.
				_, _ = runtimeStateWaitLifecycleResult(context.Background(), result)
				state.removeCompletedLifecycle(channel)
			})
		}
	}
	for index := range operations {
		controller.RestoreMoveQueueHold(&operations[index])
	}
	for _, operation := range operations {
		// Historical records cannot own a later lifecycle or revive an
		// intent preserved by an older daemon after terminal publication.
		if operation.IsResolved() {
			continue
		}
		sessionState := withOwner(r, func(owner *runtimeStateOwner) *core.SessionState {
			if session := owner.controller().State.Sessions.GetShared(operation.Selection.SessionID); session != nil {
				recorded := session.State
				return &recorded
			}
			return nil
		})
		_, closing := closeOperations[operation.OperationID]
		recoveryOwner, hasOwner := store.MoveRecoveryOwnerFor(sessionState, closing)
		// Cancellation alone grants no teardown authority.
		if hasOwner && recoveryOwner == store.MoveRecoveryOwnerClose {
			closes[operation.Selection.SessionID] = struct{}{}
			continue
		}
		// Inactive fenced rows (`Failed`/`Cancelled` with a store fence)
		// are still the Move controller's to settle; a retry cannot create
		// a fresh operation while the worker's hold names this one.
		if !operation.IsActive() && !operation.AwaitsWorkerReload() && !hasOwner {
			continue
		}
		id := operation.Selection.SessionID
		key := fmt.Sprintf("recovery:%s", operation.OperationID)
		var phase lifecyclePhase = lifecyclePhaseExecuting{}
		if operation.RecoverySession != nil {
			phase = lifecyclePhaseMovingDestination{}
		}
		moveOperationID := operation.OperationID
		result, err := r.admitLifecycle(ctx, id, lifecycleKindMove, lifecycleStart{
			origin:              core.LifecycleOriginAutomatic,
			resumeWorkspaceID:   nil,
			requestKey:          &key,
			control:             nil,
			phase:               phase,
			moveOperationID:     &moveOperationID,
			checkpointWorker:    !operation.InPlace,
			deferrableAdmission: nil,
			holdsThroughDrain:   false,
		}, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
			outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
				func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
					return loaded.RecoverMoveManagedControlled(ctx, &sessionAdmission, operation, executor, manager, state.moveWorker(&loaded, sessionID, operation.OperationID, control, nil))
				})
			if err != nil {
				return nil, err
			}
			return daemonLifecycleResultMove{value: outcome}, nil
		})
		if err != nil {
			return moveRecoveryOwners{}, err
		}
		owned[id] = struct{}{}
		state := r
		channel := result.Clone()
		goLogged("Move recovery", func() {
			defer channel.Close()
			defer result.Close()
			// A failure is the lifecycle's to report, as for the legacy
			// recovery above.
			outcome, err := runtimeStateWaitLifecycleResult(context.Background(), result)
			if moved, isMove := outcome.(daemonLifecycleResultMove); err == nil && isMove &&
				moved.value.Outcome != "completed" && moved.value.Outcome != "interrupted" {
				state.reportUnpublishedMoveRecovery(id, moved.value)
			}
			// As after the Move itself: a recovery cancelled before it began
			// ends without an error or an outcome.
			state.armMoveRetry(id, moveOperationID, true)
			state.removeCompletedLifecycle(channel)
		})
	}
	return moveRecoveryOwners{moves: owned, closes: closes}, nil
}

// publishedMoveFailure is the sentence a failed Move published, which
// lifecycleTask.run writes to the conversation, or nil when it has none. A
// queued turn starting on the retained worker may have cleared the session's
// last_error since, so the Move carries the sentence itself.
func publishedMoveFailure(outcome core.MoveOutcome) *l10n.Message {
	if outcome.Outcome != "failed" {
		return nil
	}
	if outcome.PublicWords != nil {
		return outcome.PublicWords
	}
	if outcome.PublicError != nil {
		verbatim := l10n.Msg("%s", *outcome.PublicError)
		return &verbatim
	}
	return nil
}

// reportUnpublishedMoveRecovery tells the person about a recovered Move that
// did not finish, unless its lifecycle already told the conversation.
func (r *RuntimeState) reportUnpublishedMoveRecovery(sessionID string, outcome core.MoveOutcome) {
	if publishedMoveFailure(outcome) != nil {
		return
	}
	if outcome.Error != nil {
		r.pushNotice(sessionID, *outcome.Error)
		return
	}
	r.pushNoticef(sessionID, "Move recovery needs attention")
}

// A settled or replaced row needs no stale recovery work.
// Rust: `RuntimeState::unchanged_move_outcome`.
func runtimeStateUnchangedMoveOutcome(sessionID string, operationID string) core.MoveOutcome {
	return core.MoveOutcome{
		OperationID:      operationID,
		SessionID:        sessionID,
		ProfileID:        "",
		TargetTemplateID: "",
		Outcome:          "unchanged",
		Error:            nil,
		PublicError:      nil,
		Recovery:         nil,
	}
}

// Whether a row still names a worker-side in-place hold that only the
// Move controller can settle.
// Rust: `RuntimeState::fenced_in_place_move_needs_recovery`.
func runtimeStateFencedInPlaceMoveNeedsRecovery(operation *core.MoveOperation) bool {
	return operation.AwaitsWorkerReload() ||
		(operation.InPlace && operation.Phase == core.MovePhaseDispatchReleased)
}

func (r *RuntimeState) armMoveRetry(sessionID string, operationID string, replace bool) {
	generation, delay, armed := func() (uint64, time.Duration, bool) {
		entries := r.moveRetries.Lock()
		defer r.moveRetries.Unlock()
		entry, present := (*entries)[sessionID]
		if !replace && !present {
			return 0, 0, false
		}
		if !present {
			entry = moveRetryState{operationID: operationID}
		}
		if entry.operationID != operationID {
			if !replace {
				return 0, 0, false
			}
			entry = moveRetryState{operationID: operationID}
		}
		if entry.inFlight {
			return 0, 0, false
		}
		entry.generation++
		(*entries)[sessionID] = entry
		return entry.generation, sessionruntime.ReconnectDelay(entry.failures), true
	}()
	if !armed {
		return
	}
	state := r
	id := sessionID
	operation := operationID
	goLogged("Move retry timer", func() {
		time.Sleep(delay)
		if !core.UpgradeGate().WaitAfterDraining(context.Background()) {
			return
		}
		current := func() bool {
			entries := state.moveRetries.Lock()
			defer state.moveRetries.Unlock()
			entry, found := (*entries)[id]
			return found && entry.operationID == operation && entry.generation == generation && !entry.inFlight
		}()
		if !current {
			return
		}
		if _, err := state.retryUnsettledMove(context.Background(), id, operation, false); err != nil {
			slog.Debug("Move retry was not admitted", "session_id", id, "error", errorChainText(err))
			func() {
				entries := state.moveRetries.Lock()
				defer state.moveRetries.Unlock()
				if entry, found := (*entries)[id]; found && entry.operationID == operation {
					entry.failures = saturatingIncrement(entry.failures)
					(*entries)[id] = entry
				}
			}()
			state.armMoveRetry(id, operation, false)
		}
	})
}

// A stale timer must leave a newer Move's retry intact.
func (r *RuntimeState) clearMoveRetry(sessionID, operationID string) bool {
	entries := r.moveRetries.Lock()
	defer r.moveRetries.Unlock()
	if entry, found := (*entries)[sessionID]; found && entry.operationID == operationID {
		delete(*entries, sessionID)
		return true
	}
	return false
}

func (r *RuntimeState) retryUnsettledMove(ctx context.Context, sessionID string, operationID string, force bool) (bool, error) {
	newer, err := blocking(ctx, func() (*core.MoveOperation, error) {
		current, found, err := currentUnsettledMove(sessionID)
		if err != nil || !found {
			return nil, err
		}
		return &current, nil
	})
	if err != nil {
		return false, err
	}
	if newer == nil || newer.OperationID != operationID {
		if newer != nil && force {
			return false, fmt.Errorf("Move %s is no longer current for session %s", operationID, sessionID)
		}
		if r.clearMoveRetry(sessionID, operationID) && newer != nil {
			r.armMoveRetry(sessionID, newer.OperationID, true)
		}
		return false, nil
	}
	claimed, resolved := func() (bool, bool) {
		entries := r.moveRetries.Lock()
		defer r.moveRetries.Unlock()
		entry, present := (*entries)[sessionID]
		if !present {
			entry = moveRetryState{operationID: operationID}
		}
		if entry.operationID != operationID {
			if !force {
				(*entries)[sessionID] = entry
				return false, false
			}
			entry = moveRetryState{operationID: operationID}
		}
		if entry.inFlight {
			(*entries)[sessionID] = entry
			return false, force
		}
		entry.inFlight = true
		entry.generation++
		(*entries)[sessionID] = entry
		return true, false
	}()
	if !claimed {
		return resolved, nil
	}
	admissionGuard := &moveRetryAdmissionGuard{
		state:       r,
		sessionID:   sessionID,
		operationID: operationID,
		armed:       true,
	}
	defer admissionGuard.Drop()
	expected := operationID
	label := "Move retry"
	watch, err := r.admitLifecycle(ctx, sessionID, lifecycleKindMove, lifecycleStart{
		origin:              core.LifecycleOriginAutomatic,
		resumeWorkspaceID:   nil,
		requestKey:          nil,
		control:             nil,
		phase:               lifecyclePhaseExecuting{},
		moveOperationID:     &expected,
		checkpointWorker:    !newer.InPlace,
		deferrableAdmission: &label,
		holdsThroughDrain:   false,
	}, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
		id := sessionID
		outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
			func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
				current, found, err := unsettledMove(id, expected)
				if err != nil {
					return core.MoveOutcome{}, err
				}
				if !found {
					return runtimeStateUnchangedMoveOutcome(id, expected), nil
				}
				return loaded.RecoverMoveManagedControlled(ctx, &admission, current, executor, manager, state.moveWorker(&loaded, sessionID, current.OperationID, control, nil))
			})
		if err != nil {
			return nil, err
		}
		return daemonLifecycleResultMove{value: outcome}, nil
	})
	if err != nil {
		// Destroy may have begun after currentUnsettledMove. Only a
		// confirmed hold disarms the guard on a refused admission.
		hold, holdErr := blocking(ctx, func() (core.RecoveryHold, error) {
			return store.SessionRecoveryHold(sessionID)
		})
		if holdErr == nil && hold.DestroyOnly() {
			admissionGuard.armed = false
			r.clearMoveRetry(sessionID, operationID)
		}
		if force {
			return false, fmt.Errorf("Move retry was not admitted: %w", err)
		}
		return false, nil
	}
	admissionGuard.armed = false
	state := r
	id := sessionID
	op := operationID
	goLogged("Move retry", func() {
		channel := watch.Clone()
		defer channel.Close()
		defer watch.Close()
		outcome, waitErr := runtimeStateWaitLifecycleResult(context.Background(), watch)
		state.removeCompletedLifecycle(channel)
		if waitErr == nil {
			if moved, isMove := outcome.(daemonLifecycleResultMove); isMove &&
				moved.value.Outcome != "completed" && moved.value.Outcome != "cancelled" &&
				moved.value.Outcome != "interrupted" && moved.value.Outcome != "unchanged" {
				state.reportUnpublishedMoveRecovery(id, moved.value)
			}
		}
		pending, pendingErr := blocking(context.Background(), func() (bool, error) {
			_, found, err := unsettledMove(id, op)
			return found, err
		})
		retry := pending
		if pendingErr != nil {
			slog.Warn("could not inspect Move recovery", "session_id", id, "error", errorChainText(pendingErr))
			retry = true
		}
		stillOwned := func() bool {
			entries := state.moveRetries.Lock()
			defer state.moveRetries.Unlock()
			entry, found := (*entries)[id]
			if !found || entry.operationID != op {
				return false
			}
			if retry {
				entry.inFlight = false
				entry.failures = saturatingIncrement(entry.failures)
				(*entries)[id] = entry
			} else {
				delete(*entries, id)
			}
			return true
		}()
		if !stillOwned {
			return
		}
		if retry {
			state.armMoveRetry(id, op, false)
		}
	})
	return true, nil
}

func (r *RuntimeState) clearFencedMoveRecovery(sessionID string) {
	r.clearFencedMoveRecoveryFor(sessionID, nil)
}

// Clear recovery state only while it still belongs to `operation_id`, so
// a stale caller never discards a newer Move's attempt or backoff.
func (r *RuntimeState) clearFencedMoveRecoveryFor(sessionID string, operationID *string) {
	entries := r.fencedMoveRecovery.Lock()
	defer r.fencedMoveRecovery.Unlock()
	if operationID == nil {
		delete(*entries, sessionID)
		return
	}
	if entry, found := (*entries)[sessionID]; found && entry.operationID == *operationID {
		delete(*entries, sessionID)
	}
}

// Record a finished automatic recovery attempt for `operation_id`.
//
// A completion can arrive after a newer Move replaced the session's row
// and installed its own attempt state. Only the Move the attempt started
// for owns that state, so a stale completion leaves the newer Move's
// entry, attempt count, and backoff untouched.
func (r *RuntimeState) finishFencedMoveRecovery(sessionID string, operationID string, completed bool, stillFenced bool) {
	entries := r.fencedMoveRecovery.Lock()
	defer r.fencedMoveRecovery.Unlock()
	entry, found := (*entries)[sessionID]
	if !found || entry.operationID != operationID {
		return
	}
	if completed || !stillFenced {
		delete(*entries, sessionID)
		return
	}
	entry.consecutiveFailures = saturatingIncrement(entry.consecutiveFailures)
	next := time.Now().Add(sessionruntime.ReconnectDelay(entry.consecutiveFailures))
	entry.nextAllowedAt = &next
	(*entries)[sessionID] = entry
}

// Whether a fresh connection still needs this daemon to spawn recovery.
//
// The update feed calls this synchronously before spawning work, so a
// connection that already consumed its attempt, has an attempt in flight,
// or is waiting out the backoff never schedules a task or touches SQLite.
// It records nothing; only an admitted lifecycle does.
func (r *RuntimeState) hasFencedInPlaceMove(sessionID string, connectionGeneration uint64) bool {
	type fencedMove struct {
		operationID           string
		phase                 core.MovePhase
		cancellationRequested bool
	}
	fenced, found := withOwner2(r, func(owner *runtimeStateOwner) (fencedMove, bool) {
		committed := owner.committed()
		if committed == nil {
			return fencedMove{}, false
		}
		if hold, ok := committed.RecoveryHolds.Get(sessionID); ok && hold.DestroyOnly() {
			return fencedMove{}, false
		}
		operation := committed.Moves.GetShared(sessionID)
		if operation == nil || !runtimeStateFencedInPlaceMoveNeedsRecovery(operation) {
			return fencedMove{}, false
		}
		// A running lifecycle already owns this fence.
		if active, running := owner.lifecycle[sessionID]; running && active.isRunning() {
			return fencedMove{}, false
		}
		return fencedMove{operation.OperationID, operation.Phase, operation.CancellationRequested}, true
	})
	if !found {
		return false
	}
	entries := r.fencedMoveRecovery.Lock()
	defer r.fencedMoveRecovery.Unlock()
	entry, present := (*entries)[sessionID]
	if !present {
		return true
	}
	if entry.operationID != fenced.operationID ||
		entry.phase != fenced.phase ||
		entry.cancellationRequested != fenced.cancellationRequested {
		// `maybe_recover` resets the entry for this state and retries.
		return true
	}
	if sameGeneration(entry.lastAdmittedGeneration, connectionGeneration) ||
		sameGeneration(entry.inFlightGeneration, connectionGeneration) {
		return false
	}
	// A backoff deadline or a reopened admission gate already owns this
	// connection's retry. Its wakeup reads the newest pending generation,
	// so a second attempt here would only race it.
	return !(sameGeneration(entry.pendingGeneration, connectionGeneration) && entry.wakeupArmed)
}

// sameGeneration is `generation == Some(connection)`.
func sameGeneration(generation *uint64, connection uint64) bool {
	return generation != nil && *generation == connection
}

// Drive controller reconciliation for a fenced in-place Move no lifecycle
// owns.
//
// An automatic attempt is admitted at most once per fresh worker
// connection, and consecutive failures back off like an actor reconnect.
// The attempt is recorded only after `admit_lifecycle` accepts it, so a
// refused admission never burns the connection's attempt. `force` is a
// person's explicit dormant cancel: it skips both limits.
// Returns whether a recovery lifecycle was admitted. A `force` refusal is
// an error so the caller can report that nothing ran.
func (r *RuntimeState) maybeRecoverFencedInPlaceMove(ctx context.Context, sessionID string, connectionGeneration *uint64, force bool, expectedOperationID *string) (bool, error) {
	type committedMove struct {
		operation *core.MoveOperation
		known     bool
	}
	committed := withOwner(r, func(owner *runtimeStateOwner) committedMove {
		current := owner.committed()
		if current == nil {
			return committedMove{}
		}
		if operation := current.Moves.GetShared(sessionID); operation != nil {
			copied := *operation
			return committedMove{&copied, true}
		}
		return committedMove{nil, true}
	})
	operation := committed.operation
	if !committed.known {
		loaded, err := blocking(ctx, func() (*core.MoveOperation, error) { return store.LoadMoveOperation(sessionID) })
		if err != nil {
			slog.Warn("could not read the Move of a fenced in-place recovery", "session_id", sessionID, "error", errorChainText(err))
			return false, nil
		}
		operation = loaded
	}
	if expectedOperationID != nil && (operation == nil || operation.OperationID != *expectedOperationID) {
		// The row is no longer the Move this caller decided on. Leave the
		// newer Move's recovery state (and the row itself) untouched.
		if force {
			return false, fmt.Errorf("Move %s is no longer current for session %s", *expectedOperationID, sessionID)
		}
		return false, nil
	}
	if operation == nil || !runtimeStateFencedInPlaceMoveNeedsRecovery(operation) {
		r.clearFencedMoveRecoveryFor(sessionID, expectedOperationID)
		return false, nil
	}
	operationID := operation.OperationID
	var generation *uint64
	if connectionGeneration != nil && *connectionGeneration != 0 {
		generation = connectionGeneration
	}
	// Coalesce before any SQLite lookup. The feed's synchronous check
	// filters most updates; this guard also covers callers that re-enter
	// while an attempt is in flight.
	proceed := func() bool {
		entries := r.fencedMoveRecovery.Lock()
		defer r.fencedMoveRecovery.Unlock()
		entry, found := (*entries)[sessionID]
		if !found {
			entry = newFencedMoveRecoveryState(operation)
		}
		defer func() { (*entries)[sessionID] = entry }()
		if entry.operationID != operation.OperationID ||
			entry.phase != operation.Phase ||
			entry.cancellationRequested != operation.CancellationRequested {
			entry = newFencedMoveRecoveryState(operation)
		}
		if force {
			return true
		}
		if generation == nil {
			// Only a fresh, connected worker view may trigger this.
			return false
		}
		if sameGeneration(entry.lastAdmittedGeneration, *generation) {
			return false
		}
		if sameGeneration(entry.inFlightGeneration, *generation) {
			return false
		}
		if entry.nextAllowedAt != nil && time.Now().Before(*entry.nextAllowedAt) {
			// Remember the fresh connection and wake at the deadline
			// ourselves: a quiet relay may publish no further update.
			deadline := *entry.nextAllowedAt
			if sameGeneration(entry.pendingGeneration, *generation) && entry.wakeupArmed {
				return false
			}
			pending := *generation
			entry.pendingGeneration = &pending
			if !entry.wakeupArmed {
				entry.wakeupArmed = true
				r.armFencedMoveWakeup(sessionID, operationID, deadline)
			}
			return false
		}
		entry.pendingGeneration = nil
		inFlight := *generation
		entry.inFlightGeneration = &inFlight
		return true
	}()
	if !proceed {
		return false, nil
	}
	if !force {
		inFlight := &fencedMoveRecoveryInFlight{
			state:       r,
			sessionID:   sessionID,
			operationID: operationID,
			generation:  *generation,
		}
		defer inFlight.Drop()
	}
	closeRequested, err := blocking(ctx, func() (bool, error) { return store.MoveHasCloseRequest(sessionID, operationID) })
	if err != nil {
		slog.Warn("could not read the close intent of a fenced in-place Move", "session_id", sessionID, "error", errorChainText(err))
		return false, nil
	}
	if closeRequested {
		// A close owns the teardown; no Move recovery may be admitted.
		return false, nil
	}
	var phase lifecyclePhase = lifecyclePhaseExecuting{}
	if operation.RecoverySession != nil {
		phase = lifecyclePhaseMovingDestination{}
	}
	recoveryOperationID := operationID
	label := "in-place Move recovery"
	watch, err := r.admitLifecycle(ctx, sessionID, lifecycleKindMove, lifecycleStart{
		origin:              core.LifecycleOriginAutomatic,
		resumeWorkspaceID:   nil,
		requestKey:          nil,
		control:             nil,
		phase:               phase,
		moveOperationID:     &recoveryOperationID,
		deferrableAdmission: &label,
		holdsThroughDrain:   false,
	}, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, sessionAdmission core.SessionAdmission) (daemonLifecycleResult, error) {
		reloadSessionID := sessionID
		reloadOperationID := recoveryOperationID
		outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
			func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
				// The row can change between admission and
				// execution (a person's cancel or another
				// settlement). Never run stale work.
				current, err := store.LoadMoveOperation(reloadSessionID)
				if err != nil {
					return core.MoveOutcome{}, err
				}
				if current == nil {
					return runtimeStateUnchangedMoveOutcome(reloadSessionID, reloadOperationID), nil
				}
				if current.OperationID != reloadOperationID || !runtimeStateFencedInPlaceMoveNeedsRecovery(current) {
					return runtimeStateUnchangedMoveOutcome(reloadSessionID, reloadOperationID), nil
				}
				return loaded.RecoverMoveManagedControlled(ctx, &sessionAdmission, *current, executor, manager, state.moveWorker(&loaded, sessionID, current.OperationID, control, nil))
			})
		if err != nil {
			return nil, err
		}
		return daemonLifecycleResultMove{value: outcome}, nil
	})
	if err != nil {
		// A person's dormant cancel must report that no recovery
		// started. An automatic attempt is simply not recorded, so
		// the connection stays eligible and nothing is burned.
		if force {
			return false, fmt.Errorf("in-place Move recovery was not admitted: %w", err)
		}
		if generation != nil && isUpgradeHandoffRefusal(err) {
			// The drain refuses this attempt and reopens on its own
			// schedule. A quiet relay publishes no update that would
			// retry it, so wait for the gate itself.
			r.armFencedMoveAdmissionWakeup(sessionID, operationID, *generation)
			return false, nil
		}
		slog.Debug("in-place Move recovery was not admitted", "session_id", sessionID, "error", errorChainText(err))
		return false, nil
	}
	func() {
		entries := r.fencedMoveRecovery.Lock()
		defer r.fencedMoveRecovery.Unlock()
		if entry, found := (*entries)[sessionID]; found && entry.operationID == operationID {
			if generation != nil {
				admitted := *generation
				entry.lastAdmittedGeneration = &admitted
			} else {
				entry.lastAdmittedGeneration = nil
			}
			entry.pendingGeneration = nil
			(*entries)[sessionID] = entry
		}
	}()
	finishedState := r
	finishedID := sessionID
	goLogged("fenced in-place Move recovery", func() {
		channel := watch.Clone()
		defer channel.Close()
		defer watch.Close()
		outcome, waitErr := runtimeStateWaitLifecycleResult(context.Background(), watch)
		stillFenced := func() bool {
			committedFenced, known := withOwner2(finishedState, func(owner *runtimeStateOwner) (bool, bool) {
				current := owner.committed()
				if current == nil {
					return false, false
				}
				moved := current.Moves.GetShared(finishedID)
				return moved != nil && runtimeStateFencedInPlaceMoveNeedsRecovery(moved), true
			})
			if known {
				return committedFenced
			}
			// An offline/test runtime may have no committed feed; ask the
			// durable row instead of assuming the fence is gone.
			operation, err := blocking(context.Background(), func() (*core.MoveOperation, error) { return store.LoadMoveOperation(finishedID) })
			if err != nil {
				slog.Warn("could not re-read the fenced Move after recovery", "session_id", finishedID, "error", errorChainText(err))
				return true
			}
			return operation != nil && runtimeStateFencedInPlaceMoveNeedsRecovery(operation)
		}()
		moved, isMove := daemonLifecycleResultMove{}, false
		if waitErr == nil {
			moved, isMove = outcome.(daemonLifecycleResultMove)
		}
		completed := isMove && moved.value.Outcome == "completed"
		finishedState.finishFencedMoveRecovery(finishedID, operationID, completed, stillFenced)
		if isMove && moved.value.Outcome != "completed" && moved.value.Outcome != "cancelled" &&
			moved.value.Outcome != "interrupted" && moved.value.Outcome != "unchanged" {
			finishedState.reportUnpublishedMoveRecovery(finishedID, moved.value)
		}
		finishedState.removeCompletedLifecycle(channel)
	})
	return true, nil
}

// Retry an automatic attempt at the end of the backoff. The timer keeps
// the newest fresh connection; if several arrive, only one timer runs and
// it uses the latest one.
func (r *RuntimeState) armFencedMoveWakeup(sessionID string, operationID string, deadline time.Time) {
	state := r
	goLogged("fenced Move recovery wakeup", func() {
		time.Sleep(time.Until(deadline))
		generation, found := func() (uint64, bool) {
			entries := state.fencedMoveRecovery.Lock()
			defer state.fencedMoveRecovery.Unlock()
			entry, present := (*entries)[sessionID]
			// A cleared or reset entry belongs to a newer attempt; its own
			// timer owns that wakeup.
			if !present || entry.operationID != operationID || !entry.wakeupArmed {
				return 0, false
			}
			entry.wakeupArmed = false
			pending := entry.pendingGeneration
			entry.pendingGeneration = nil
			(*entries)[sessionID] = entry
			if pending != nil && !sameGeneration(entry.lastAdmittedGeneration, *pending) {
				return *pending, true
			}
			return 0, false
		}()
		if !found {
			return
		}
		if _, err := state.maybeRecoverFencedInPlaceMove(context.Background(), sessionID, &generation, false, nil); err != nil {
			slog.Debug("in-place Move recovery was not admitted at the end of its backoff",
				"session_id", sessionID, "error", errorChainText(err))
		}
	})
}

// Retry a recovery attempt that a draining handoff refused, once the
// gate reopens admission.
//
// The refusal consumes nothing, but a quiet relay publishes no further
// view update, so the remembered connection must be retried here. The
// gate owns the only event this retry waits for.
func (r *RuntimeState) armFencedMoveAdmissionWakeup(sessionID string, operationID string, generation uint64) {
	armed := func() bool {
		entries := r.fencedMoveRecovery.Lock()
		defer r.fencedMoveRecovery.Unlock()
		entry, found := (*entries)[sessionID]
		if !found || entry.operationID != operationID {
			return false
		}
		pending := generation
		entry.pendingGeneration = &pending
		if entry.wakeupArmed {
			// The armed wakeup reads the newest pending generation itself.
			(*entries)[sessionID] = entry
			return false
		}
		entry.wakeupArmed = true
		(*entries)[sessionID] = entry
		return true
	}()
	if !armed {
		return
	}
	state := r
	goLogged("fenced Move admission wakeup", func() {
		if !core.UpgradeGate().WaitAfterDraining(context.Background()) {
			// The daemon is stopping; no next attempt can run here.
			return
		}
		pending, found := func() (uint64, bool) {
			entries := state.fencedMoveRecovery.Lock()
			defer state.fencedMoveRecovery.Unlock()
			entry, present := (*entries)[sessionID]
			if !present || entry.operationID != operationID || !entry.wakeupArmed {
				return 0, false
			}
			entry.wakeupArmed = false
			taken := entry.pendingGeneration
			entry.pendingGeneration = nil
			(*entries)[sessionID] = entry
			if taken == nil {
				return 0, false
			}
			return *taken, true
		}()
		if !found {
			return
		}
		if _, err := state.maybeRecoverFencedInPlaceMove(context.Background(), sessionID, &pending, false, &operationID); err != nil {
			slog.Debug("in-place Move recovery was not admitted after admission reopened",
				"session_id", sessionID, "error", errorChainText(err))
		}
	})
}

// Cancel the running lifecycle, or, when none runs, recover a dormant
// fenced in-place Move so its controller can settle the fence.
func (r *RuntimeState) cancelLifecycleOrDormantMove(ctx context.Context, sessionID string) (cancelLifecycleOutcome, error) {
	outcome, cancel, err := r.requestLifecycleOrDormantMoveCancel(ctx, sessionID)
	if cancel != nil {
		if err := r.persistLifecycleCancellation(ctx, sessionID, cancel); err != nil {
			return 0, err
		}
	}
	return outcome, err
}

// Select the operation before returning. Return any persistence work the
// caller must finish before acknowledging the cancellation.
func (r *RuntimeState) requestLifecycleOrDormantMoveCancel(ctx context.Context, sessionID string) (cancelLifecycleOutcome, *acceptedLifecycleCancel, error) {
	// Never mark a dormant Move when a different lifecycle owns the session.
	checkMove := withOwner(r, func(owner *runtimeStateOwner) bool {
		active := owner.lifecycle[sessionID]
		return active == nil || !active.isRunning() || active.kind == lifecycleKindMove
	})
	if checkMove {
		// A concurrently admitted Move must observe the durable flag.
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.RequestMoveCancellation(sessionID)
		}); err != nil {
			return 0, nil, fmt.Errorf("record Move cancellation request: %w", err)
		}
	}
	cancel, err := r.requestLifecycleCancel(sessionID, nil, nil)
	if err != nil {
		return 0, nil, err
	}
	if cancel != nil {
		if cancel.restart || cancel.recordSuspendCancel != nil {
			return cancelLifecycleOutcomeCancelledActive, cancel, nil
		}
		return cancelLifecycleOutcomeCancelledActive, nil, nil
	}
	if !checkMove {
		return cancelLifecycleOutcomeNotRunning, nil, nil
	}
	outcome, err := r.cancelDormantMove(ctx, sessionID)
	return outcome, nil, err
}

func (r *RuntimeState) cancelDormantMove(ctx context.Context, sessionID string) (cancelLifecycleOutcome, error) {
	operation, err := blocking(ctx, func() (*core.MoveOperation, error) { return store.LoadMoveOperation(sessionID) })
	if err != nil {
		return 0, fmt.Errorf("load Move for dormant cancellation: %w", err)
	}
	if operation == nil {
		return cancelLifecycleOutcomeNotRunning, nil
	}
	closeRequested, err := blocking(ctx, func() (bool, error) {
		return store.MoveHasCloseRequest(sessionID, operation.OperationID)
	})
	if err != nil {
		closeRequested = false
	}
	if closeRequested {
		return cancelLifecycleOutcomeNotRunning, nil
	}
	started, err := r.retryUnsettledMove(ctx, sessionID, operation.OperationID, true)
	if err != nil {
		return 0, err
	}
	if started {
		return cancelLifecycleOutcomeStartedDormantCancel, nil
	}
	if operation.InPlace && operation.Phase == core.MovePhaseDispatchReleased {
		r.clearFencedMoveRecovery(sessionID)
		admitted, err := r.maybeRecoverFencedInPlaceMove(ctx, sessionID, nil, true, nil)
		if err != nil {
			return 0, err
		}
		if !admitted {
			// The row settled between the read and admission; nothing is
			// left to cancel or complete.
			return cancelLifecycleOutcomeNotRunning, nil
		}
		r.pushNoticef(sessionID, "The in-place Move already released dispatch and is finishing; it is completing rather than cancelling.")
		return cancelLifecycleOutcomeCompletingDispatchReleased, nil
	}
	if operation.AwaitsWorkerReload() {
		r.clearFencedMoveRecovery(sessionID)
		admitted, err := r.maybeRecoverFencedInPlaceMove(ctx, sessionID, nil, true, nil)
		if err != nil {
			return 0, err
		}
		if !admitted {
			return cancelLifecycleOutcomeNotRunning, nil
		}
		return cancelLifecycleOutcomeStartedDormantCancel, nil
	}
	return cancelLifecycleOutcomeNotRunning, nil
}

// Cancel only the Move that `expected_operation_id` names, leaving every
// unrelated lifecycle running.
//
// `mj move --cancel` and the dashboard's dormant-Move button use this, so
// a stale dialog or a session whose Move already ended can never cancel a
// Resume, Restart, or Suspend that took its place.
func (r *RuntimeState) cancelMoveLifecycle(ctx context.Context, sessionID string, expectedOperationID *string) (cancelLifecycleOutcome, error) {
	// Refuse before any durable write when another lifecycle owns the
	// session, or when the running Move is not the one the caller names.
	type runningLifecycle struct {
		kind            lifecycleKind
		moveOperationID *string
	}
	running := withOwner(r, func(owner *runtimeStateOwner) *runningLifecycle {
		if active, found := owner.lifecycle[sessionID]; found && active.isRunning() {
			return &runningLifecycle{active.kind, active.moveOperationID}
		}
		return nil
	})
	if running != nil {
		if running.kind != lifecycleKindMove {
			return 0, fmt.Errorf("another lifecycle operation is already running for session %s; it was left running", sessionID)
		}
		if expectedOperationID != nil && (running.moveOperationID == nil || *running.moveOperationID != *expectedOperationID) {
			return 0, fmt.Errorf("Move %s is no longer the running Move for session %s; its newer operation was left running", *expectedOperationID, sessionID)
		}
	}
	operation, err := blocking(ctx, func() (*core.MoveOperation, error) { return store.LoadMoveOperation(sessionID) })
	if err != nil {
		return 0, fmt.Errorf("load Move for cancellation: %w", err)
	}
	// A running Move that already names the expected operation may not
	// have persisted its row yet; `request_lifecycle_cancel` and the
	// post-write re-read decide that case. Only a dormant session can
	// prove the stale row is stale here.
	var runningID **string
	if running != nil {
		runningID = &running.moveOperationID
	}
	var durableID *string
	if operation != nil {
		durableID = &operation.OperationID
	}
	var targetOperationID *string
	switch target := core.SelectCancelTarget(expectedOperationID, runningID, durableID); target.Kind {
	case core.CancelTargetStale:
		return 0, fmt.Errorf("Move %s is no longer current for session %s", *expectedOperationID, sessionID)
	case core.CancelTargetNotRunning:
		return cancelLifecycleOutcomeNotRunning, nil
	case core.CancelTargetRunningWithoutID:
	case core.CancelTargetOperation:
		id := target.OperationID
		targetOperationID = &id
	}
	if targetOperationID != nil {
		target := *targetOperationID
		closeRequested, err := blocking(ctx, func() (bool, error) { return store.MoveHasCloseRequest(sessionID, target) })
		if err != nil {
			return 0, fmt.Errorf("read Move close intent: %w", err)
		}
		if closeRequested {
			return cancelLifecycleOutcomeNotRunning, nil
		}
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.RequestMoveCancellationForOperation(sessionID, target)
		}); err != nil {
			return 0, fmt.Errorf("record Move cancellation request: %w", err)
		}
	}
	moveKind := lifecycleKindMove
	cancel, err := r.requestLifecycleCancel(sessionID, &moveKind, targetOperationID)
	if err != nil {
		return 0, err
	}
	if cancel != nil {
		return cancelLifecycleOutcomeCancelledActive, nil
	}
	// Re-read so a row replaced during the checks above is left alone.
	operation, err = blocking(ctx, func() (*core.MoveOperation, error) { return store.LoadMoveOperation(sessionID) })
	if err != nil {
		return 0, fmt.Errorf("reload Move before recovery: %w", err)
	}
	if operation == nil {
		return cancelLifecycleOutcomeNotRunning, nil
	}
	recovery := core.MoveMachineCancelRecovery(targetOperationID, operation)
	if recovery == core.CancelRecoveryStale {
		return 0, fmt.Errorf("Move %s is no longer current for session %s", *targetOperationID, sessionID)
	}
	if !operation.IsResolved() {
		started, err := r.retryUnsettledMove(ctx, sessionID, operation.OperationID, true)
		if err != nil {
			return 0, err
		}
		if started {
			return cancelLifecycleOutcomeStartedDormantCancel, nil
		}
	}
	if recovery == core.CancelRecoveryNotRunning {
		return cancelLifecycleOutcomeNotRunning, nil
	}
	if recovery == core.CancelRecoveryCompleteDispatchRelease {
		r.clearFencedMoveRecoveryFor(sessionID, &operation.OperationID)
		admitted, err := r.maybeRecoverFencedInPlaceMove(ctx, sessionID, nil, true, &operation.OperationID)
		if err != nil {
			return 0, err
		}
		if !admitted {
			return cancelLifecycleOutcomeNotRunning, nil
		}
		r.pushNoticef(sessionID, "The in-place Move already released dispatch and is finishing; it is completing rather than cancelling.")
		return cancelLifecycleOutcomeCompletingDispatchReleased, nil
	}
	if recovery == core.CancelRecoverySettleWorkerReload {
		r.clearFencedMoveRecoveryFor(sessionID, &operation.OperationID)
		admitted, err := r.maybeRecoverFencedInPlaceMove(ctx, sessionID, nil, true, &operation.OperationID)
		if err != nil {
			return 0, err
		}
		if !admitted {
			return cancelLifecycleOutcomeNotRunning, nil
		}
		return cancelLifecycleOutcomeStartedDormantCancel, nil
	}
	return cancelLifecycleOutcomeNotRunning, nil
}

// moveCleanupNotPending marks a failed Move destination cleanup attempt that
// left no cleanup pending, so nothing retries it.
type moveCleanupNotPending struct{ err error }

func (e *moveCleanupNotPending) Error() string { return e.err.Error() }
func (e *moveCleanupNotPending) Unwrap() error { return e.err }

func (r *RuntimeState) resumeMoveDestinationCleanups(ctx context.Context, immediately bool) {
	attempts := withOwner(r, func(owner *runtimeStateOwner) map[string]*cleanupRetry {
		committed := owner.committed()
		if committed == nil {
			return nil
		}
		attempts := map[string]*cleanupRetry{}
		pending := map[string]*cleanupRetry{}
		for operation := range committed.Moves.Values() {
			if operation.PreparedDestination == nil {
				continue
			}
			if _, awaiting := operation.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending); !awaiting {
				continue
			}
			id := operation.Selection.SessionID
			if hold, _ := committed.RecoveryHolds.Get(id); hold.DestroyOnly() {
				continue
			}
			retry := owner.moveCleanups[id]
			if retry == nil {
				retry = &cleanupRetry{}
			}
			pending[id] = retry
			if active, found := owner.lifecycle[id]; found && active.isRunning() {
				continue
			}
			if !immediately {
				if time.Since(retry.tried) < cleanupRetryDelay {
					continue
				}
				// An unparseable time counts as old enough.
				if updated, parsed := core.ParseChronoRFC3339(operation.UpdatedAt); parsed && time.Since(updated) < cleanupRetryDelay {
					continue
				}
			}
			retry.tried = time.Now()
			attempts[id] = retry
		}
		owner.moveCleanups = pending
		return attempts
	})
	for _, id := range slices.Sorted(maps.Keys(attempts)) {
		retry := attempts[id]
		failures := &retry.failures
		// Set when a failed attempt leaves the durable cleanup pending.
		var retrying atomic.Bool
		result, err := r.startAutomaticLifecycle(ctx, id, lifecycleKindCleanup,
			func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				defer state.cleanupAttemptEnded(retry)
				outcome, err := state.runMoveControllerWork(ctx, id, control,
					func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], _ *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
						operation, err := store.LoadMoveOperation(id)
						if err != nil {
							return core.MoveOutcome{}, err
						}
						if operation == nil {
							return core.MoveOutcome{}, &moveCleanupNotPending{errors.New("Move cleanup intent missing")}
						}
						if err := executor.BeginResumableWork(); err != nil {
							return core.MoveOutcome{}, err
						}
						cleanupErr := loaded.CleanupPreparedMoveDestination(ctx, operation, executor)
						operation.UpdatedAt = core.FormatChronoRFC3339(time.Now())
						if cleanupErr != nil && operation.PreparedDestination != nil && operation.PreparedDestination.OwnsResource() {
							if err := store.SaveMoveOperation(operation); err != nil {
								return core.MoveOutcome{}, err
							}
							if err := executor.EndResumableWork("Move control transition"); err != nil {
								return core.MoveOutcome{}, err
							}
							return core.MoveOutcome{}, cleanupErr
						}
						// Without an error the cleanup saved the release. With one, it
						// released the destination but failed to save that, and this
						// is the save that records it.
						if err := controller.RecordFinishedMoveRecovery(&loaded.State, operation); err != nil {
							if cleanupErr == nil {
								return core.MoveOutcome{}, &moveCleanupNotPending{err}
							}
							return core.MoveOutcome{}, err
						}
						if err := executor.EndResumableWork("Move control transition"); err != nil {
							return core.MoveOutcome{}, &moveCleanupNotPending{err}
						}
						profileID := ""
						if operation.Selection.ProfileID != nil {
							profileID = *operation.Selection.ProfileID
						}
						targetID := ""
						if operation.Selection.TargetTemplateID != nil {
							targetID = *operation.Selection.TargetTemplateID
						}
						return core.MoveOutcome{
							OperationID:      operation.OperationID,
							SessionID:        id,
							ProfileID:        profileID,
							TargetTemplateID: targetID,
							Outcome:          "cleaned_up",
							Error:            nil,
							PublicError:      nil,
							Recovery:         nil,
						}, nil
					})
				if err != nil {
					// Any other failure, the controller load's included, leaves
					// the durable cleanup pending for the next attempt.
					var settled *moveCleanupNotPending
					if !errors.As(err, &settled) {
						retrying.Store(true)
						err = core.RetryScheduled(err)
					}
					return nil, err
				}
				return daemonLifecycleResultMove{value: outcome}, nil
			})
		if err != nil {
			if isUpgradeHandoffRefusal(err) {
				// The cleanup stays pending for the replacement daemon.
				slog.Debug("EC2 Move destination cleanup left to the replacement daemon", "session_id", id, "error", errorChainText(err))
			} else {
				slog.Log(ctx, failures.Level(err), "EC2 Move destination cleanup could not start", "session_id", id, "error", errorChainText(err))
			}
			continue
		}
		state := r
		sessionID := id
		channel := result.Clone()
		goLogged("Move destination cleanup", func() {
			defer channel.Close()
			defer result.Close()
			if _, err := runtimeStateWaitLifecycleResult(context.Background(), result); err != nil && retrying.Load() {
				// The Move failure already announced automatic cleanup. One that
				// yielded to a daemon handoff ends done, so this is a retry this
				// daemon makes.
				slog.Log(context.Background(), failures.Level(err), "EC2 Move destination cleanup remains pending; retry in 30s", "session_id", sessionID, "error", errorChainText(err))
			}
			state.removeCompletedLifecycle(channel)
		})
	}
}

// The controller half of every Move lifecycle, started or recovered.
//
// It takes no upgrade admission of its own; the lifecycle's hold is the
// only one. That is what lets the slow path work as intended: it
// releases the lifecycle's hold around each resumable workspace copy
// (`begin_resumable_work`), so a handoff does not wait for a copy,
// the closing daemon cancels it, and the next daemon resumes the Move
// from its durable phase. An in-place Move also releases the hold while
// draining durable delegation requests before sealing the source.
//
// Controller work includes synchronous target operations, so it is built
// and awaited on a blocking-pool thread instead of an async worker.
//
// Go: the executor and the manager are passed by pointer, because the
// controller takes them as interfaces and pointers to shared state.
func (r *RuntimeState) runMoveControllerWork(ctx context.Context, sessionID string, control LifecycleControl, work func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error)) (core.MoveOutcome, error) {
	return spawnBlockingJoin(ctx, "Move controller task failed", func() (core.MoveOutcome, error) {
		return r.moveControllerWork(ctx, sessionID, control, r.controllerLoader, work)
	})
}

func (r *RuntimeState) moveControllerWork(ctx context.Context, sessionID string, control LifecycleControl, load func() (controller.Controller, error), work func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error)) (core.MoveOutcome, error) {
	loading := time.Now()
	loaded, err := load()
	if err != nil {
		return core.MoveOutcome{}, err
	}
	slog.Info("move phase finished",
		"session_id", sessionID,
		"phase", "load controller state",
		"elapsed_ms", time.Since(loading).Milliseconds())
	manager := r.sessionManager
	executor := newDaemonStageReportingExecutor(control.executor(), r, sessionID)
	outcome, err := work(ctx, loaded, &executor, &manager)
	store.NotifyMailboxOutboxChanged()
	return outcome, err
}

// prepareLoginRecoveryMove prepares the automatic in-place Move of a session
// whose turn failed on an expired login to profileID. The Move carries the
// worker's owed authentication retry for recovery: it uses the
// login_recovery Move purpose and refuses unless the Move is safe without
// interruption.
func (r *RuntimeState) prepareLoginRecoveryMove(ctx context.Context, sessionID string, profileID string, recovery core.MoveLoginRecovery) (core.MoveSessionRequest, error) {
	return r.prepareAutomaticMove(ctx, sessionID, profileID, nil, &recovery)
}

// startLoginRecoveryMove starts a Move prepareLoginRecoveryMove prepared and
// takes ownership of the admission it is given, like startQuotaMove. The
// binding travels in request.LoginRecovery; reason only names the Move in the
// debug log, because the worker's own retry continues the turn and no
// continuation is stored.
func (r *RuntimeState) startLoginRecoveryMove(ctx context.Context, request core.MoveSessionRequest, reason string, admission *core.UpgradeWork) (core.MoveOutcome, error) {
	if request.LoginRecovery == nil {
		admission.Release()
		return core.MoveOutcome{}, errors.New("login recovery Move request has no login recovery binding")
	}
	slog.Debug("starting login recovery Move", "session_id", request.Preparation.Selection.SessionID, "reason", reason)
	return r.runAutomaticMove(ctx, request, nil, admission, "login recovery Move")
}
