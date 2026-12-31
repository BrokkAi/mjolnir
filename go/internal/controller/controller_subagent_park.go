// Port of mj-controller/src/controller/subagent_park.rs.

// Parking an idle session, and starting it again.
//
// A sub-agent child runs inside its parent's target, and in a container every
// live child's harness holds hundreds of threads against the container's pids
// limit (#1161). A child that has finished its turn, and whose parent has
// been told so, therefore gives its processes back: its worker is stopped and
// its record says [`SessionState::Parked`]. Everything else stays: the
// record, the relation to the parent, the borrowed target locator, and the
// worker root with its relay journal and the harness's native session id. A
// parked child is started again in place, with the same sequence a worker
// restart uses, when its parent gives it more input.
//
// A top-level session that nobody has used for a while is parked the same way
// (ParkIdleSession), except that its worker also decides on the session's idle
// time and on what its agent waits for, and that any input wakes it. Both
// parks wait while the worker sees a process the agent started.
//
// The daemon runs both as lifecycle operations of the session, so they are
// serialized with its close, suspend, destroy and each other.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// How long a park waits for the child's session actor to exist.
const parkActorTimeout time.Duration = 5 * time.Second

// How long a park waits, after recording `Parked`, for the session manager
// to drop the child. The manager rereads the store twice a second.
const parkReleaseTimeout time.Duration = 15 * time.Second

// What an unpark tells the operator at each step of the restart it runs.
var restartFromParked = workerRestartMessages{Stop: "stop the parked session's worker", Replace: "install the current Mjolnir worker binary for the parked session", Start: "start the parked session's worker", Connect: "connect to the parked session's worker after starting it", ProjectMemory: "project memory will not be synchronized for the restarted session", NativeSession: "wait for the parked session's harness to load its conversation"}

// How one park attempt ended. Only ParkOutcomeParked changed anything. The
// type and its values belong to the child park machine.
type ParkOutcome = core.ParkOutcome

const (
	ParkOutcomeParked     = core.ParkOutcomeParked
	ParkOutcomeBusy       = core.ParkOutcomeBusy
	ParkOutcomeNotRunning = core.ParkOutcomeNotRunning
)

// Say plainly that a sub-agent could not start because its target ran out of
// process slots, when `error` shows that, with the container's pid counts
// when they can be read; return any other error unchanged.
//
// The read is best effort, bounded by [`targets::PIDS_USAGE_READ_TIMEOUT`],
// and itself fails in a container that is completely full, which the
// message then says.
func explainProcessExhaustion(errorArg error, backend *core.TargetsTargetLocator, sessionID string) error {
	if !targets.ShowsProcessExhaustion(errorArg) {
		return errorArg
	}
	var usage *targets.PidsUsage
	var usageErr error
	if targets.IsContainer(backend) {
		executor := core.CancellableProcessExecutorWithTimeout(targets.PidsUsageReadTimeout)
		read, err := targets.ReadPidsUsage(executor, backend, sessionID)
		if err != nil {
			usageErr = err
		} else {
			usage = &read
		}
	}
	return errors.New(targets.ProcessExhaustionMessage(usage, usageErr, errorArg))
}

// Delete a stopped worker's daemon-return notice, ignoring a missing file.
//
// The caller must have confirmed the worker exited first. The notice names a
// wake that a parked child must not receive later, and a live worker still
// owns writes under its root, so this runs only after
// `stop_worker_after_target_recovery` returned.

// Stop a running sub-agent's worker while it is idle, and record it as
// parked.
//
// The worker is reserved the way an idle worker upgrade reserves it: the
// actor's connection is leased only while the worker reports nothing
// running or queued, and the worker holds an idle barrier until it is
// stopped. A prompt that reaches the actor meanwhile waits behind the
// lease. The lease is kept until the session manager has dropped the
// child, which it does once the store says `Parked`, so such a prompt is
// rejected as undelivered rather than sent to a stopped worker; the
// caller that sent it can start the child again and resend it.
//
// Any failure before the record changes leaves the child running: the
// lease is dropped and the actor reconnects, restarting the worker if the
// stop got that far.
//
// judgedOrdinal, when given, is the completed turn the park was decided on.
// It is checked against the worker's reserved snapshot, so a turn that
// started and ended after that decision leaves the child running for its own
// judgement instead of being stopped under a stale one.
func (c *Controller) ParkSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, quotaOrdinal *uint64, judgedOrdinal *uint64) (ParkOutcome, error) {
	outcome, _, err := c.stopIdleWorker(ctx, admission, sessionID, executor, manager, parkRequest{quotaOrdinal: quotaOrdinal, judgedOrdinal: judgedOrdinal})
	return outcome, err
}

// IdleParkMode determines what must be reserved before recording a park.
type IdleParkMode uint8

const (
	IdleParkAfterInquiry IdleParkMode = iota
	IdleParkDeadWorker
	IdleParkInsteadOfUpgrade
)

// IdlePark is how a top-level session is parked.
type IdlePark struct {
	Mode IdleParkMode
	// Recheck applies the daemon's stored replacement rule under the permit.
	Recheck func() (string, error)
	Terms   core.IdleParkTerms
	// Settle returns once the daemon has stored what the session's view up to
	// ordinal shows. Nothing reads the worker after it is stopped.
	Settle func(ctx context.Context, sessionID string, ordinal uint64) error
	// TookIn is whether the daemon has stored every unread notice of a dead
	// worker. Only a restart of the worker shows a missing one to a person.
	TookIn func(sessionID string, notices *core.NotificationStack) bool
}

// ParkIdleSession stops the worker of a top-level session that nobody uses,
// and records the session as parked. refused says why a session was left
// running; a worker too old to decide is sessionruntime.ErrIdleParkUnsupported.
// Until the record is saved every failure leaves it Running, and ordinary
// recovery starts the worker again if it was stopped.
func (c *Controller) ParkIdleSession(ctx context.Context, admission *core.SessionAdmission, sessionID string, park IdlePark, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (outcome ParkOutcome, refused string, err error) {
	return c.stopIdleWorker(ctx, admission, sessionID, executor, manager, parkRequest{idle: &park})
}

// IdleParkRefusal is why the stored facts forbid parking a running top-level
// session, or its agent being asked about a park, or "". What only the worker or
// the daemon's memory knows is asked there.
func (c *Controller) IdleParkRefusal(session *core.SessionRecord) (string, error) {
	if owns, known := c.State.OwnsEnvironment(session.ID); !known || !owns {
		return "the session does not own its environment", nil
	}
	if session.LastError != nil {
		// Its owner has not dealt with the failure, which a park would clear.
		return "the session holds a failure", nil
	}
	for _, id := range c.State.BorrowedMembers(session.ID) {
		if borrower := c.State.Sessions.GetShared(id); borrower != nil && borrower.State.HasLiveWorker() {
			return fmt.Sprintf("session %s still runs in its environment", id), nil
		}
	}
	// A session that waits for a person's decision is not idle.
	deciding, err := store.SessionHasOpenDecision(session.ID)
	if err != nil {
		return "", err
	}
	if deciding {
		return "a decision is open", nil
	}
	pending, err := store.NextStartupDelivery(session.ID)
	if err != nil {
		return "", err
	}
	if pending != nil {
		return "a startup prompt is not delivered yet", nil
	}
	// A parked session does not start for input that its worker had accepted.
	coming, err := store.SessionHasTurnToCome(session.ID)
	if err != nil {
		return "", err
	}
	if coming {
		return "a turn or a message that starts one is pending", nil
	}
	return "", nil
}

// parkRequest is why an idle worker is stopped. The zero value parks a
// sub-agent.
type parkRequest struct {
	quotaOrdinal, judgedOrdinal *uint64
	// idle parks a top-level session.
	idle *IdlePark
}

// The stop behind every park. refused is why a Busy
// session was left running.
func (c *Controller) stopIdleWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, request parkRequest) (outcome ParkOutcome, refused string, err error) {
	quotaOrdinal, judgedOrdinal := request.quotaOrdinal, request.judgedOrdinal
	outcome, err = store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (ParkOutcome, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return ParkOutcomeNotRunning, err
		}
		switch isSubagent := c.State.Subagents.ContainsKey(sessionID); {
		case request.idle == nil && !isSubagent:
			return ParkOutcomeNotRunning, fmt.Errorf("session %s is not a sub-agent", sessionID)
		case request.idle != nil && isSubagent:
			return ParkOutcomeNotRunning, fmt.Errorf("session %s is a sub-agent", sessionID)
		}
		session := c.State.Sessions.GetShared(sessionID)
		var recordState *core.SessionState
		if session != nil {
			state := session.State
			recordState = &state
		}
		input := core.ParkInput{
			Record:  recordState,
			Barrier: core.BarrierOutcomeNotYet{},
		}
		switch decision := core.ParkDecisionOf(&input).(type) {
		case core.ParkDecisionTakeBarrier:
		case core.ParkDecisionStop, core.ParkDecisionBusy, core.ParkDecisionNotRunning:
			outcome, ok := core.ParkDecisionOutcome(decision)
			if !ok {
				panic("a decision before the barrier is an outcome")
			}
			return outcome, nil
		}
		if session == nil {
			return ParkOutcomeNotRunning, errors.New("a running session has its record")
		}
		terminated, err := SessionConfirmedTerminatedEc2(session)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		if terminated {
			slog.Debug("skipping idle worker park on confirmed-terminated EC2 host", "session_id", sessionID)
			return ParkOutcomeNotRunning, nil
		}
		var terms *core.IdleParkTerms
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		replacement := core.WorkerReplacementIdlePark
		limit, _ := c.Config.Advanced.IdleParkLimit()
		if request.idle != nil {
			switch request.idle.Mode {
			case IdleParkAfterInquiry:
				terms = &request.idle.Terms
				refused, err = c.IdleParkRefusal(session)
			case IdleParkInsteadOfUpgrade:
				// Recheck the stored facts after the reservation sync.
				replacement = core.WorkerReplacementAutomaticUpgrade
			case IdleParkDeadWorker:
				refused, err = request.idle.Recheck()
			}
			if err != nil {
				return ParkOutcomeNotRunning, err
			}
			if refused != "" {
				return ParkOutcomeBusy, nil
			}
			if request.idle.Mode == IdleParkDeadWorker {
				probe, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
				if err != nil {
					return ParkOutcomeNotRunning, err
				}
				if !workerProvedDead(probe) {
					refused = "worker death is no longer confirmed"
					return ParkOutcomeBusy, nil
				}
				read, digest, _, err := store.MaterializedEventFrontier(sessionID)
				if err != nil {
					return ParkOutcomeNotRunning, err
				}
				stopped, err := workerstaging.InspectStoppedWorker(executor, &backend, sessionID, workerRoot)
				switch {
				case err != nil:
					refused = fmt.Sprintf("the dead worker's journal cannot be read: %v", err)
				case stopped == nil || stopped.LatestOrdinal != read || stopped.LatestDigest != digest:
					// A prompt it accepted or a turn it ran. Only a restart
					// shows that to a person.
					refused = "the dead worker's journal does not end with the last event that was read"
				case !request.idle.TookIn(sessionID, &stopped.NotificationStack):
					refused = "a notice of the dead worker is not in the Activity feed"
				case stopped.UnfinishedToolRequests > 0:
					// Only a started worker hands them to the daemon.
					refused = fmt.Sprintf("%d tool request(s) of the session are not finished", stopped.UnfinishedToolRequests)
				default:
					refused = stopped.UnaskedParkBlocker(session.HarnessKind, limit)
				}
				if refused != "" {
					return ParkOutcomeBusy, nil
				}
				if err := workerstaging.FenceDeadWorker(ctx, owner, executor, &backend, workerRoot); err != nil {
					return ParkOutcomeNotRunning, err
				}
				if err := owner.SettleDeadRestart(ctx, session.Target); err != nil {
					return ParkOutcomeNotRunning, err
				}
				// Recovery is running on this actor. It cannot wait for its own retirement.
				return c.recordPark(ctx, session, &backend, executor, request, stopped.NativeSessionID)
			}
		}
		handle, err := manager.WaitForSession(ctx, sessionID, parkActorTimeout)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		lease, busy, err := idleWorkspaceLeaseAcquireWithTerms(ctx, admission, handle, session.HarnessKind, replacement, terms)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		refused = busy
		var snapshot core.ManagedSessionSnapshot
		reached := false
		if busy == "" {
			// Dropping the lease disconnects it and releases the worker's idle
			// barrier, which every exit does but a completed park does last.
			defer dropIdleWorkspaceLease(&lease)
			verified, reserved, err := lease.reservedSnapshot(ctx)
			if err != nil {
				return ParkOutcomeNotRunning, err
			}
			snapshot, reached = verified, reserved
			if !reached {
				refused = workerNotIdle
			}
		}
		if !reached {
			input.Barrier = core.BarrierOutcomeRefused{}
		} else {
			quotaDeclined := false
			if quotaOrdinal != nil {
				assessment := snapshot.Operational.Get().Assessment
				recovering := assessment != nil &&
					assessment.Status == core.StatusDeferred &&
					assessment.Action != nil && *assessment.Action == core.AssessmentActionRecoverQuota &&
					assessment.CompletedOrdinal == *quotaOrdinal
				quotaDeclined = !recovering
			}
			stale := false
			if judgedOrdinal != nil {
				last := snapshot.Materialized.LastTurnOutcome
				stale = last == nil || last.CompletedOrdinal != *judgedOrdinal
			}
			input.Barrier = core.BarrierOutcomeReached{QuotaDeclined: quotaDeclined, Stale: stale}
		}
		decision := core.ParkDecisionOf(&input)
		if _, stop := decision.(core.ParkDecisionStop); !stop {
			outcome, ok := core.ParkDecisionOutcome(decision)
			if !ok {
				panic("a decision at the barrier is an outcome")
			}
			return outcome, nil
		}
		if request.idle != nil {
			if request.idle.Mode == IdleParkAfterInquiry {
				// Facts stored since the first check. A decision whose turn was
				// interrupted may still be stored after this one: its answer
				// wakes the session.
				if refused, err = c.IdleParkRefusal(session); err != nil || refused != "" {
					return ParkOutcomeBusy, err
				}
			}
			if request.idle.Mode == IdleParkInsteadOfUpgrade {
				if WorkerRunsInstalledBuild(snapshot.WorkerBuild, core.WorkerBuildID()) {
					refused = "worker already current"
					return ParkOutcomeBusy, nil
				}
				if refused = snapshot.Operational.Get().UnaskedParkBlocker(session.HarnessKind, limit); refused != "" {
					return ParkOutcomeBusy, nil
				}
				// The reservation's sync stored every event up to the snapshot,
				// so a turn that ended since the first check is seen here.
				refused, err = request.idle.Recheck()
				if err != nil || refused != "" {
					return ParkOutcomeBusy, err
				}
			}
			lease.lease.Publish(snapshot)
			// Settle can take longer than a worker waits for a silent daemon.
			if err := lease.lease.WhileObserved(ctx, func() error {
				return request.idle.Settle(ctx, sessionID, snapshot.Materialized.AppliedEventOrdinal)
			}); err != nil {
				return ParkOutcomeNotRunning, fmt.Errorf("store what the session's worker published: %w", err)
			}
		}
		// Nothing may come between the worker's agreement and its stop.
		if refused, err = commitPark(ctx, lease.lease.ConnectionMut(), lease.commandID, lease.readyCursor, true); err != nil {
			return ParkOutcomeNotRunning, err
		}
		if refused != "" {
			return ParkOutcomeBusy, nil
		}
		operational := snapshot.Operational.Get()
		if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, workerRoot); err != nil {
			return ParkOutcomeNotRunning, fmt.Errorf("stop the idle session's worker: %w", err)
		}
		if result, err := c.recordPark(ctx, session, &backend, executor, request, operational.NativeSessionID); err != nil {
			return result, err
		}
		if !waitForManagerToDrop(ctx, manager, sessionID) && ctx.Err() == nil {
			slog.Warn("the session manager still held the stopped session; releasing it anyway", "session_id", sessionID)
		}
		return ParkOutcomeParked, nil
	})
	return outcome, refused, err
}

func (c *Controller) recordPark(ctx context.Context, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor, request parkRequest, nativeID *string) (ParkOutcome, error) {
	sessionID := session.ID
	if err := c.harvestParkedLogin(ctx, sessionID, session, backend, executor); err != nil {
		return ParkOutcomeNotRunning, err
	}
	record := *session
	record.State = core.SessionStateParked
	record.LastError = nil
	record.UpdatedAt = now()
	// Park is a lifecycle handoff, so the row takes the identity the
	// worker's journal owned at it. A `/clear` starts a conversation
	// the row does not carry, and the parked Move sites read the row.
	// The lifecycle save deliberately does not own this column, so it
	// is adopted through the store's own narrow writer.
	// A top-level park saves both in one transaction.
	if nativeID != nil {
		nativeSessionID := *nativeID
		if request.idle == nil {
			if err := store.AdoptNativeSessionID(sessionID, nativeSessionID); err != nil {
				return ParkOutcomeNotRunning, fmt.Errorf("record the stopped sub-agent's native session: %w", err)
			}
		}
		record.NativeSessionID = &nativeSessionID
	}
	var saveErr error
	if request.idle != nil {
		saveErr = store.SaveParkedTopLevelSession(&record)
	} else {
		saveErr = store.SaveParkedSubagentSession(&record, record.UpdatedAt)
	}
	if err := saveErr; err != nil {
		return ParkOutcomeNotRunning, fmt.Errorf("record the stopped session: %w", err)
	}
	return ParkOutcomeParked, nil
}

// The probe proved the worker dead: it ran, and said so.
func workerProvedDead(liveness core.CommandOutput) bool {
	return core.ChildParkLivenessFromProbe(int32(liveness.Status), core.LossyUTF8(liveness.Stdout)).IsDead()
}

// Wait, up to [`PARK_RELEASE_TIMEOUT`], until the session manager no longer
// has an actor for the child; false when it still held it.
func waitForManagerToDrop(ctx context.Context, manager *sessionruntime.SessionManagerControl, sessionID string) bool {
	bounded, cancel := context.WithTimeout(ctx, parkReleaseTimeout)
	defer cancel()
	for {
		if _, err := manager.Session(bounded, sessionID); err != nil {
			return bounded.Err() == nil
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-bounded.Done():
			return false
		}
	}
}

// Adopt a copied native login after its writer has stopped. Shared links
// and push-only exports are excluded by the core login descriptor.
func (c *Controller) harvestStoppedLogin(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (bool, error) {
	// The skip before validation of the login; a home staged for another
	// profile is reported, with both profiles, as it always was.
	skipsBeforeCopy := func(facts *core.HarvestFacts) bool {
		reason := core.HarvestSkipBeforeCopy(facts)
		if reason == nil {
			return false
		}
		if _, another := reason.(core.SkipReasonOwnershipNamesAnotherProfile); another {
			staged := ""
			if facts.OwnershipProfile != nil {
				staged = *facts.OwnershipProfile
			}
			slog.Warn("skipping staged native login pull because ownership.json names another profile",
				"session_id", sessionID, "expected_profile", facts.ExpectedProfile, "staged_profile", staged)
		}
		return true
	}
	kind := session.HarnessKind
	profile, hasProfile := c.Config.Profiles[session.LastProfile]
	custody := core.CustodyNotALogin
	profileState := core.ProfileStateMissing
	if hasProfile {
		custody = core.CopiedLoginCustody(profile.Kind, core.LoginSchemeOf(profile.AuthSchemeAt(nil, core.ProfileOnlySite(backend.HostOS()))))
		profileState = core.ProfileStatePresent
	}
	_, hostBare := session.Target.(core.TargetLocatorSshHostBare)
	facts := core.HarvestFacts{
		Kind:    kind,
		Custody: custody,
		StagedHomeOwned: !hostBare ||
			workerlaunch.SessionHasAStagedHomeOnTarget(session, &c.Config, executor),
		OwnershipProfile:    nil,
		ExpectedProfile:     session.LastProfile,
		Profile:             profileState,
		StagedIsProfileFile: false,
		// The caller stopped the worker before it asks.
		WriterGone: true,
		// The park holds the worker at its barrier: no reload is pending.
		ReloadCommitPending: false,
		Copy:                core.CopyReadingAbsent{},
	}
	if core.HarvestSkipBeforeRead(&facts) != nil {
		return false, nil
	}
	if !hasProfile {
		return false, nil
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, backend)
	if err != nil {
		return false, fmt.Errorf("resolve launch config to pull staged native login: %w", err)
	}
	workerRoot, err := core.WorkerRoot(backend, sessionID)
	if err != nil {
		return false, err
	}
	local := backend.Kind == core.TargetsTargetLocatorLocalBare
	var ownership, bytes []byte
	if local {
		stagedPath := core.HarnessAuthenticationMarker(kind, launch.HarnessHome)
		facts.StagedIsProfileFile = core.HostPathEqual(stagedPath, profile.AuthenticationMarker())
		if core.HarvestSkipBeforeRead(&facts) != nil {
			return false, nil
		}
		ownership, err = core.ReadStagedOwnership(workerRoot)
	} else {
		ops := targets.OperationsFor(backend, nil)
		ownership, bytes, err = ops.ReadStagedLogin(executor, workerRoot, launch.HarnessHome, kind)
	}
	if err != nil {
		return false, err
	}
	if ownership != nil {
		stagedProfile, err := decodeStagedOwnershipProfile(ownership)
		if err != nil {
			return false, fmt.Errorf("parse worker ownership.json: %w", err)
		}
		facts.OwnershipProfile = &stagedProfile.ProfileID
	}
	if skipsBeforeCopy(&facts) {
		return false, nil
	}
	// Never open a local login belonging to a different profile.
	if local {
		bytes, err = core.ReadCopiedLogin(kind, launch.HarnessHome)
		if err != nil {
			return false, err
		}
	}
	if bytes == nil {
		facts.Copy = core.CopyReadingAbsent{}
	} else {
		harvestable, err := core.HarvestableLoginBytes(kind, bytes)
		if err != nil {
			return false, err
		}
		facts.Copy = core.CopyReadingPresent{Harvestable: harvestable}
	}
	switch decision := core.HarvestDecision(&facts).(type) {
	case core.HarvestSkip:
		slog.Debug("no staged native login to pull", "session_id", sessionID, "reason", fmt.Sprintf("%T", decision.Reason))
		return false, nil
	case core.HarvestAdopt:
		return sessionruntime.AdoptCopiedLogin(ctx, &profile, backend.HostOS(), bytes)
	}
	panic("unclassified harvest decision")
}

// Nested in `harvest_stopped_login` in Rust.
type harvestStoppedLoginStagedOwnershipProfile struct {
	ProfileID string `json:"profile_id"`
}

// Rust: `serde_json::from_slice::<StagedOwnershipProfile>`, which requires
// `profile_id` and ignores the rest of `ownership.json`.
func decodeStagedOwnershipProfile(data []byte) (harvestStoppedLoginStagedOwnershipProfile, error) {
	var profile harvestStoppedLoginStagedOwnershipProfile
	err := core.SerdeDecodeStruct(data, &profile, false)
	return profile, err
}

// Pull a refreshed native login from a stopped session's staged home back
// into the canonical profile store before `Parked` is published (#1633).
//
// Keyed by `session.last_profile`, which is the profile the stopped home
// was staged for. Failures are logged rather than aborting `Parked`
// publication because the worker is already stopped. Daemon shutdown is
// different: the next daemon can still pull, and nothing reads the staged
// login of a parked session again, so it must not become `Parked` without
// it. Shutdown also makes a probe answer "nothing to pull", so then
// only an adopted login shows that the pull is complete.
func (c *Controller) harvestParkedLogin(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	adopted, err := c.harvestStoppedLogin(ctx, sessionID, session, backend, executor)
	if !adopted && executor.ShutdownInterrupted() {
		return errors.Join(core.OperationCancelled("daemon shutdown interrupted the pull of the stopped session's native login"), err)
	}
	if err != nil {
		slog.Warn("could not pull parked native login",
			"session_id", sessionID, "profile_id", session.LastProfile, "error", err.Error())
	}
	return nil
}

// recordMissingMoveContainer ends a pending Move and keeps the destination
// available for Resume to inspect its retained storage.
func (c *Controller) recordMissingMoveContainer(ctx context.Context, sessionID string) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return errors.New("session disappeared while checking its container")
	}
	changed, err := store.FailParkedMoveForMissingContainer(ctx, sessionID, session.Target, session.UpdatedAt)
	if err != nil {
		return err
	}
	if !changed {
		return errors.New("session changed while checking its container. Retry Resume")
	}
	return c.reloadSession(sessionID)
}

// Finish a durable parked Move boot before admitting destination work. A boot
// that failed before the Move took effect returns the session to Parked on its
// source. returned is true only if recovery should run the Move again.
func (c *Controller) settlePendingParkedMoveBoot(ctx context.Context, admission *core.SessionAdmission, sessionID, moveOperationID string, executor core.CommandExecutor) (returned bool, err error) {
	return store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (bool, error) {
		intent, err := store.LoadWorkerRestart(sessionID)
		if err != nil || intent == nil {
			return false, err
		}
		if intent.UnclaimedMoveID != nil && *intent.UnclaimedMoveID != moveOperationID {
			return false, errors.New("parked Move changed after its worker started without the handoff")
		}
		boot := failedWakeBoot{ID: intent.OperationID, MoveOperationID: moveOperationID, Unclaimed: intent.UnclaimedMoveID != nil}
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return false, err
		}
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return false, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return false, err
		}
		if len(plan.Commands) == 0 {
			return false, errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		if err := c.startParkedTarget(sessionID, &backend, executor); err != nil {
			if !core.IsBorrowed(&backend) && (errors.Is(err, errParkedContainerMissing) || errors.Is(err, targets.ErrContainerRemovalInterrupted)) {
				if err := c.recordMissingMoveContainer(ctx, sessionID); err != nil {
					return false, err
				}
				return false, core.ParkedMoveContainerMissingRefusal()
			}
			return false, err
		}
		liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
		if err != nil {
			return false, err
		}
		// A daemon older than the stored source left none to return to. Its
		// boot only starts the destination again.
		canReturn := intent.HasParkedSource
		if canReturn && workerProvedDead(liveness) {
			failure := workerstaging.WorkerProbeDiagnosis(executor, &backend, workerRoot, sessionID,
				errors.New("the daemon stopped while it started the moved session's worker, and no worker is running"))
			outcome, err := c.returnFailedMoveToSource(ctx, owner, sessionID, boot, failure, executor, &backend, workerRoot)
			if outcome != failedWakeMoveTookEffect {
				return outcome == failedWakeSettled, err
			}
			// The destination owns the session, so its boot has nothing to
			// return to.
			canReturn = false
		}
		launch, settings, err := readLaunchConfig(&backend, sessionID, workerRoot, executor)
		if err != nil {
			return false, err
		}
		awsProfile := launch.WorkerAWS(backend.HostOS()).StagedAwsProfile
		if workerProvedDead(liveness) {
			if err := workerstaging.FenceDeadWorker(ctx, owner, executor, &backend, workerRoot); err != nil {
				return false, err
			}
			current := c.State.Sessions.GetShared(sessionID)
			if current == nil || current.Target == nil {
				return false, errors.New("parked Move target disappeared")
			}
			target := current.Target
			if err := owner.SettleDeadRestart(ctx, target); err != nil {
				return false, err
			}
			if err := owner.BeginRestart(ctx, target, ""); err != nil {
				return false, err
			}
			if err := store.AdvanceWorkerRestart(ctx, sessionID, owner.BootID(), store.WorkerRestartPhaseSwapping); err != nil {
				return false, err
			}
			if err := workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, &awsProfile, settings); err != nil {
				return false, explainProcessExhaustion(fmt.Errorf("%s: %w", restartFromParked.Start, err), &backend, sessionID)
			}
			boot.ID = owner.BootID()
		}
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		connection, observed := c.observeStartedWorker(ctx, sessionID, executor, installedWorkerRestart{
			Backend:              &backend,
			WorkerRoot:           workerRoot,
			Reconnect:            &reconnect,
			Launch:               nil,
			Prepared:             true,
			DiscardQueuedPrompts: nil,
			StagedAwsProfile:     &awsProfile,
			SwapAdmission:        nil,
			Messages:             &restartFromParked,
		})
		// Keep admission yielded through the live relay reads. Only a
		// failed startup observation can authorize startup rollback.
		var activationErr error
		if observed == nil {
			activationErr = c.activateWake(ctx, owner, boot, &connection, launch.Harness, executor, &backend, workerRoot)
		}
		held := executor.EndResumableWork("settle parked Move worker boot")
		if observed == nil || held != nil || !canReturn {
			return false, errors.Join(observed, activationErr, held)
		}
		outcome, err := c.returnFailedMoveToSource(ctx, owner, sessionID, boot, observed, executor, &backend, workerRoot)
		return outcome == failedWakeSettled, err
	})
}

// returnFailedMoveToSource settles a failed boot of a parked Move and reads
// back the session, whose record here names the destination. Without that
// record nothing may go on, so the boot does not count as settled.
func (c *Controller) returnFailedMoveToSource(ctx context.Context, owner *store.WorkerPermit, sessionID string, boot failedWakeBoot, failure error, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) (failedWakeOutcome, error) {
	outcome, err := c.settleFailedUnpark(ctx, owner, sessionID, boot, failure, executor, backend, workerRoot)
	if outcome == failedWakeSettled || outcome == failedWakeMoveFailed {
		if reload := c.reloadSession(sessionID); reload != nil {
			return failedWakePending, errors.Join(err, reload)
		}
	}
	return outcome, err
}

// reloadSession replaces the controller's record of the session by the stored one.
func (c *Controller) reloadSession(sessionID string) error {
	stored, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return err
	}
	if stored == nil {
		return fmt.Errorf("session %s disappeared while its worker started", sessionID)
	}
	c.State.Sessions.Insert(sessionID, *stored)
	return nil
}

// Accept a durable wake, launch the worker, and observe native readiness.
// Preparation and readiness hold no daemon admission. Once the wake is
// accepted, a proved dead worker settles with its failure; uncertain
// liveness leaves the active record and boot intent for recovery.
// It never stops a worker that may have resumed accepted work.
// PreparedWorker is a private worker, only renamed into place when the session
// starts. A wake stages it outside the lifecycle's worker permit. Err is why staging failed; the admitted
// step that needs the worker reports it, after the checks only it can make.
type PreparedWorker struct {
	// Launch is the configuration a live replacement prepared for, even on failure.
	// It is nil if it could not be built. Restart prepares again unless it and
	// Backend are still current.
	Launch    *core.WorkerLaunchConfig
	Err       error
	Backend   core.TargetsTargetLocator
	Candidate *workerstaging.PreparedWorkerBinary
	cache     *workerlaunch.PreparedBuildCacheShim
	Seed      *workerstaging.WindowsStoreRunner
	// The source container can have a different architecture from the replacement.
	sourceControl *workerstaging.PreparedWorkerBinary
	// ImageWorker: a container replacement will link its image's worker, which
	// it can do only once it runs.
	ImageWorker bool
}

func (c *Controller) PrepareRestartWorker(ctx context.Context, sessionID string, executor core.CommandExecutor) *PreparedWorker {
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	return c.prepareWorkerReplacement(sessionID, &backend, executor)
}

// PrepareSuspendUpgradeWorker runs only after an admitted checkpoint
// requests a replacement. Retain the launch settings on staging failures so
// the next pass can tell whether the failure still applies.
func (c *Controller) PrepareSuspendUpgradeWorker(ctx context.Context, sessionID string, executor core.CommandExecutor) *PreparedWorker {
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if _, windows := targets.WindowsTargetOf(&backend); !windows {
		return c.prepareWorkerReplacement(sessionID, &backend, executor)
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, &backend)
	if err != nil {
		return &PreparedWorker{Backend: backend, Err: err}
	}
	p := prepareWorkerRefresh(&backend, sessionID, executor, false)
	p.Backend, p.Launch = backend, &launch
	if p.Err != nil {
		return p
	}
	worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
	if err != nil {
		p.Err = err
		return p
	}
	p.Err = c.prepareReplacementLaunch(sessionID, p, worker, executor)
	return p
}

func (p *PreparedWorker) Close() {
	if p == nil {
		return
	}
	p.cache.Close()
	p.closeSourceControl()
	if p.Candidate != nil {
		p.Candidate.Close()
	}
}

func (p *PreparedWorker) closeSourceControl() {
	if p.sourceControl != nil {
		p.sourceControl.Close()
		p.sourceControl = nil
	}
}

// PrepareContainerWorker stages the worker a container replacement will run.
// While the source exists it always stages a host worker's bytes: even an
// identical installed worker can be a link into the old image. committed is
// whether the upgrade has committed by the time this runs.
func (c *Controller) PrepareContainerWorker(ctx context.Context, sessionID string, plan *targets.RetainedContainer, committed, needControl bool, executor core.CommandExecutor) *PreparedWorker {
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	source, err := confirmUpgradeSource(plan, committed, executor)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	var install workerstaging.WorkerInstall
	switch {
	case source:
		install, err = workerstaging.WorkerInstallForPreparedImage(plan, &backend, executor)
	case needControl:
		// A matching digest cannot prove that the installed hel can run.
		install, err = workerstaging.WorkerInstallForTarget(&backend, executor)
	default:
		return prepareWorkerRefresh(&backend, sessionID, executor, false)
	}
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	_, image := install.(workerstaging.WorkerInstallImage)
	p := &PreparedWorker{Backend: backend, ImageWorker: image}
	if !image {
		p.Candidate, p.Err = workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, sessionID, install)
	}
	if source && needControl && p.Err == nil {
		// The replacement pin may not run in the source container.
		control, err := workerstaging.WorkerInstallForTarget(&backend, executor)
		if err != nil {
			p.Err = err
			return p
		}
		p.sourceControl, p.Err = workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, sessionID, control)
	}
	return p
}

// PrepareWake starts the parked target and stages a private worker.
func (c *Controller) PrepareWake(ctx context.Context, sessionID string, executor core.CommandExecutor) *PreparedWorker {
	return c.prepareRetainedWorker(ctx, sessionID, executor, true)
}

func (c *Controller) PrepareResumeWorker(ctx context.Context, sessionID string, executor core.CommandExecutor) *PreparedWorker {
	return c.prepareRetainedWorker(ctx, sessionID, executor, false)
}

func (c *Controller) prepareRetainedWorker(ctx context.Context, sessionID string, executor core.CommandExecutor, wake bool) *PreparedWorker {
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	if wake {
		if err := c.startParkedTarget(sessionID, &backend, executor); err != nil {
			return &PreparedWorker{Err: err}
		}
	}
	windows, ok := targets.WindowsTargetOf(&backend)
	sshWindows := ok && !windows.Local()
	if sshWindows {
		if err := workerstaging.PrepareWindowsCleanupWorker(ctx, executor, &backend); err != nil {
			return &PreparedWorker{Err: fmt.Errorf("prepare Windows wake helper: %w", err)}
		}
	}
	prepared := prepareWorkerRefresh(&backend, sessionID, executor, !wake)
	candidate, err := prepared.Candidate, prepared.Err
	if err != nil {
		if candidate != nil {
			candidate.Close()
		}
		if !wake {
			return &PreparedWorker{Err: err}
		}
		return &PreparedWorker{Err: fmt.Errorf("prepare parked worker: %w", err)}
	}
	seed, err := c.prepareWindowsMemorySeed(sessionID, &backend, executor)
	if err != nil {
		if candidate != nil {
			candidate.Close()
		}
		return &PreparedWorker{Err: err}
	}
	return &PreparedWorker{Backend: backend, Candidate: candidate, Seed: seed}
}

// windowsMemorySeedNeeded is whether staging the session's profile on backend
// seeds project memory through a helper that must already be published: a
// session with project memory on a Windows host reached over SSH.
func (c *Controller) windowsMemorySeedNeeded(sessionID string, backend *core.TargetsTargetLocator) bool {
	windows, ok := targets.WindowsTargetOf(backend)
	session := c.State.Sessions.GetShared(sessionID)
	return ok && !windows.Local() && session != nil && !session.NoProjectMemory
}

// prepareWindowsMemorySeed publishes that helper before the session permit,
// and returns nil for a session that needs none.
func (c *Controller) prepareWindowsMemorySeed(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (*workerstaging.WindowsStoreRunner, error) {
	if !c.windowsMemorySeedNeeded(sessionID, backend) {
		return nil, nil
	}
	seed, err := workerstaging.PrepareWindowsMemorySeedRunner(executor, backend)
	if err != nil {
		return nil, fmt.Errorf("prepare Windows project memory helper: %w", err)
	}
	return seed, nil
}

func prepareWorkerRefresh(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor, resume bool) *PreparedWorker {
	plan, err := workerstaging.WorkerBinaryRefreshPlan(backend, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	refresh := plan.(sessiontypes.WorkerBinaryRefreshDeferred)
	prepare := workerstaging.PrepareRecoveryWorkerBinary
	if resume {
		prepare = workerstaging.PrepareResumeWorkerBinary
	}
	candidate, err := prepare(executor, &refresh.Refresh)
	return &PreparedWorker{Backend: *backend, Candidate: candidate, Err: err}
}

// errParkedContainerMissing marks the refusal to start or suspend a session
// whose container no longer exists.
var errParkedContainerMissing = errors.New("the session's container no longer exists")

// containerMissingRefusal tells the user of a top-level session how to go on
// when its container no longer exists.
func containerMissingRefusal(hasRecoveryCopy bool) error {
	if !hasRecoveryCopy {
		return core.RefusalPreconditionf("The container of this session no longer exists, and there is no recovery copy to resume from. Start a new session to continue the work.").Final().Wrap(errParkedContainerMissing)
	}
	return core.RefusalPreconditionf("The container of this session no longer exists, so its worker cannot start. Resume the session to continue from its latest recovery copy.").Final().Wrap(errParkedContainerMissing)
}

// RestartFallbackContainerRefusal is why a Restart fallback stops at a
// container session: Restart never replaces a container. One inspection of the
// container decides what the user is told. A sub-agent that works in its
// parent's environment cannot be restored from a recovery copy, so where the
// advice depends on one it is told what a sub-agent can do instead.
func (c *Controller) RestartFallbackContainerRefusal(record *core.SessionRecord, executor core.CommandExecutor) error {
	owner, err := store.SessionEnvironmentOwner(record.ID)
	if err != nil {
		return fmt.Errorf("read the session's environment owner: %w", err)
	}
	borrowed := !record.RestoresFromRecoveryCopy(owner)
	if record.Target == nil {
		if borrowed {
			return core.BorrowedRecoveryRefusal()
		}
		return containerMissingRefusal(record.HasRecoveryCopy())
	}
	locator, err := targets.BackendLocator(record.Target, record, &c.Config)
	if err != nil {
		return err
	}
	container, err := targets.ParkedContainerOf(&locator, record.ID)
	if err != nil {
		return err
	}
	if container == nil {
		return errors.New("Restart cannot recover this session: its template is a container, but its target is not")
	}
	state, err := container.State(executor)
	if err != nil {
		return fmt.Errorf("check the session's container: %w", err)
	}
	switch state {
	case targets.ContainerStateMissing:
		if borrowed {
			return core.BorrowedRecoveryRefusal()
		}
		return containerMissingRefusal(record.HasRecoveryCopy())
	case targets.ContainerStateRemovalInterrupted:
		if borrowed {
			return core.BorrowedRecoveryRefusal()
		}
		return removalInterruptedRefusal(record.HasRecoveryCopy())
	case targets.ContainerStateStopped, targets.ContainerStateRunning, targets.ContainerStateStopping:
		return containerKeptRefusal(record, borrowed)
	}
	return fmt.Errorf("check the session's container: unknown container state %d", state)
}

// containerKeptRefusal tells the user of a session whose container is still
// there how to go on. Restart never replaces a container, so a kept container
// ends the fallback, and each answer is final: completion retires the intent
// once it has saved the refusal, so no daemon start replays it again.
func containerKeptRefusal(record *core.SessionRecord, borrowed bool) error {
	switch record.State {
	case core.SessionStateClosing, core.SessionStateError, core.SessionStateProvisioning:
		// The failure that reports the refusal leaves the session failed: a
		// closing one through store.SaveFailedClose, a provisioning one
		// because no operation is left to finish it
		// (FailInterruptedLifecycle). Resume repairs a failed session's
		// environment, a borrowed one's too.
		return core.RefusalPreconditionf("The container of this session still exists, but Restart cannot continue in it. Resume the session to continue.").Final()
	case core.SessionStateStopped:
		// A suspended session's container only waits for cleanup, so Resume
		// needs a recovery copy, which a borrowed environment cannot
		// restore.
		switch {
		case borrowed:
			return core.BorrowedRecoveryRefusal()
		case record.HasRecoveryCopy():
			return core.RefusalPreconditionf("This session is suspended, so Restart cannot continue. Resume the session to continue from its latest recovery copy.").Final()
		default:
			return core.RefusalPreconditionf("This session is suspended, and there is no recovery copy to resume from. Mjolnir kept its container. Start a new session to continue the work.").Final()
		}
	case core.SessionStateLost, core.SessionStateDestroyedWithDataLoss:
		// Neither admits a Restart. `mj resume` restores a lost session from
		// a recovery copy of its own environment. Otherwise the kept
		// container is all that is left, so the advice must not be Destroy.
		switch {
		case borrowed:
			return core.BorrowedRecoveryRefusal()
		case record.State == core.SessionStateLost && record.HasRecoveryCopy():
			return core.RestartRefusal(record.ID, record.State, false, true)
		default:
			return core.RefusalPreconditionf("This session cannot be resumed. Mjolnir kept its container. Start a new session to continue the work.").Final()
		}
	case core.SessionStateDestroying:
		// The person asked to remove the session; `mj destroy` finishes that.
		return core.RestartRefusal(record.ID, record.State, false, false)
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing,
		core.SessionStateParked, core.SessionStateStartupCleanup:
		// Startup recovery never runs the fallback in these states: it
		// discards the intent (restartIntentWasSuperseded), and startup turns
		// a checkpointing row into a running one before that. There is no
		// advice to give, so the plain error keeps the intent.
		return fmt.Errorf("legacy Restart fallback is superseded in state %s", record.State)
	}
	return fmt.Errorf("unknown session state %q", record.State)
}

// removalInterruptedRefusal tells the user of a top-level session how to go on
// when its container is only partly there.
func removalInterruptedRefusal(hasRecoveryCopy bool) error {
	if !hasRecoveryCopy {
		return core.RefusalPreconditionf("The removal of this session's container was interrupted, so files in it may be gone, and there is no recovery copy to resume from. Mjolnir kept what is left of the container. Start a new session to continue the work.").Final().Wrap(targets.ErrContainerRemovalInterrupted)
	}
	return core.RefusalPreconditionf("The removal of this session's container was interrupted, so files in it may be gone. Mjolnir kept what is left of it. Resume the session to continue. Resume removes the rest of the container, keeps a workspace that is stored outside it, and restores what is missing from the latest recovery copy.").Final().Wrap(targets.ErrContainerRemovalInterrupted)
}

// parkedTargetConfirmedEc2Terminated reports whether the EC2 host recorded for
// a session, or for the owner of the environment it works in, is gone.
func (c *Controller) parkedTargetConfirmedEc2Terminated(sessionID string) (bool, error) {
	terminated := func(id string) (bool, error) {
		session := c.State.Sessions.GetShared(id)
		if session == nil {
			return false, nil
		}
		_, gone, err := placementEc2Terminated(session.TargetRuntime)
		return gone, err
	}
	if gone, err := terminated(sessionID); err != nil || gone {
		return gone, err
	}
	if ownerID, known := c.State.EnvironmentOwnerID(sessionID); known && ownerID != sessionID {
		return terminated(ownerID)
	}
	return false, nil
}

// startParkedTarget starts the stopped container a parked session runs in. The
// container may belong to a parent, so it is not started for one that is
// closing, or while an upgrade replaces it. A close waits for this wake, and an
// upgrade does not commit while the wake's lifecycle is running.
func (c *Controller) startParkedTarget(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	container, err := c.parkedTargetToStart(sessionID, backend, executor)
	if err != nil || container == nil {
		return err
	}
	if err := container.Start(executor); err != nil {
		return fmt.Errorf("start the parked session's container: %w", err)
	}
	return nil
}

// parkedTargetToStart decides whether a parked session's wake can use the
// target it runs in, and returns the stopped container the wake has to start
// (nil when there is none). It only reads: Move preparation asks it too, so a
// dry run refuses what the wake after an accepted Move would refuse.
func (c *Controller) parkedTargetToStart(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (*targets.ParkedContainer, error) {
	session := c.State.Sessions.GetShared(sessionID)
	terminated, err := c.parkedTargetConfirmedEc2Terminated(sessionID)
	if err != nil {
		return nil, err
	}
	if terminated {
		if c.State.Subagents.ContainsKey(sessionID) {
			return nil, core.RefusalPreconditionf("The EC2 host for this sub-agent was terminated, so its worker cannot start. Close the sub-agent and start a new one if you still need it.").Final()
		}
		if session == nil || !session.HasRecoveryCopy() {
			return nil, core.RefusalPreconditionf("The EC2 host for this session was terminated, and there is no recovery copy to resume from. Start a new session to continue the work.").Final()
		}
		return nil, core.RefusalPreconditionf("The EC2 host for this session was terminated, so its worker cannot start. Resume the session to continue from its latest recovery copy.").Final()
	}
	container, err := targets.ParkedContainerOf(backend, sessionID)
	if err != nil || container == nil {
		return nil, err
	}
	state, err := container.State(executor)
	if err != nil {
		return nil, fmt.Errorf("check the parked session's container: %w", err)
	}
	if state == targets.ContainerStateStopping {
		return nil, targets.ErrContainerStopping
	}
	if state == targets.ContainerStateRunning {
		// A committed upgrade may have started the replacement already. One
		// that is still waiting to commit waits for this wake.
		return nil, store.EnsureContainerParentAvailable(sessionID)
	}
	// An upgrade renames the container, so a missing one may be its work.
	upgrading, err := store.ContainerUpgradeRecorded(sessionID)
	if err != nil {
		return nil, err
	}
	if upgrading {
		return nil, core.BorrowRefusalContainerUpgrading{}
	}
	if state == targets.ContainerStateMissing {
		if c.State.Subagents.ContainsKey(sessionID) {
			return nil, core.RefusalPreconditionf("The container of this sub-agent no longer exists, so its worker cannot start. Close the sub-agent and start a new one if you still need it.").Final().Wrap(errParkedContainerMissing)
		}
		return nil, containerMissingRefusal(session != nil && session.HasRecoveryCopy())
	}
	if state == targets.ContainerStateRemovalInterrupted {
		if c.State.Subagents.ContainsKey(sessionID) {
			return nil, core.RefusalPreconditionf("The removal of the container of this sub-agent was interrupted, so its worker cannot start. Close the sub-agent and start a new one if you still need it.").Final().Wrap(targets.ErrContainerRemovalInterrupted)
		}
		return nil, removalInterruptedRefusal(session != nil && session.HasRecoveryCopy())
	}
	if backend.BorrowedFrom != nil {
		owner, known, err := store.LoadSessionState(*backend.BorrowedFrom)
		if err != nil {
			return nil, err
		}
		if !known || !owner.CanReceiveChildWork() {
			return nil, core.BorrowRefusalParentNotAcceptingWork{}
		}
	}
	return container, nil
}

// recordParkedTargetMissing ends a top-level session whose wake found no
// container, or one whose removal was interrupted, as the loss of a running
// one ends: in Error when a recovery copy lets it resume, else Lost. missing is
// what the wake reports otherwise.
func recordParkedTargetMissing(session *core.SessionRecord, missing error) error {
	cause := errParkedContainerMissing
	if errors.Is(missing, targets.ErrContainerRemovalInterrupted) {
		cause = targets.ErrContainerRemovalInterrupted
	}
	state, changed, err := store.MarkParkedTargetMissingIfCurrent(session.ID, cause.Error(),
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), session.UpdatedAt)
	switch {
	case err != nil:
		return errors.Join(missing, fmt.Errorf("record that the container is gone: %w", err))
	case changed && cause == targets.ErrContainerRemovalInterrupted:
		return removalInterruptedRefusal(state != core.SessionStateLost)
	case changed:
		return containerMissingRefusal(state != core.SessionStateLost)
	}
	return missing
}

// WakeRefusal marks a policy decision before boot. A failed attempt to
// start the target may also carry a refusal, but still needs reporting.
type WakeRefusal struct{ Err error }

func (r WakeRefusal) Error() string { return r.Err.Error() }
func (r WakeRefusal) Unwrap() error { return r.Err }

// UnparkSession starts the worker of any parked session. moveDestination is
// the session as an in-place Move changes it. onLaunched, unless nil, is called
// once the start is durable: from then on the next daemon finishes it.
func (c *Controller) UnparkSession(ctx context.Context, admission *core.SessionAdmission, sessionID string, moveDestination *struct {
	V0 *core.SessionRecord
	V1 core.ParkedMoveLaunch
}, onLaunched func(), executor core.CommandExecutor, preparedWake *PreparedWorker, holds AccountHolds) error {
	if session := c.State.Sessions.GetShared(sessionID); session != nil && session.State == core.SessionStateParked && preparedWake == nil {
		return errors.New("parked worker was not prepared")
	}
	_, err := store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (struct{}, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return struct{}{}, err
		}
		isSubagent := c.State.Subagents.ContainsKey(sessionID)
		session := c.State.Sessions.GetShared(sessionID)
		if session == nil {
			return struct{}{}, fmt.Errorf("unknown session %s", sessionID)
		}
		switch decision := core.UnparkDecisionOf(session.State, false, nil).(type) {
		case core.UnparkDecisionAlreadyRunning:
			return struct{}{}, nil
		case core.UnparkDecisionRefuse:
			return struct{}{}, fmt.Errorf("session %s is %s and cannot be started again", sessionID, decision.State.AsStr())
		case core.UnparkDecisionProbeLiveness, core.UnparkDecisionRetireDeadIntent, core.UnparkDecisionRefuseLiveBoot, core.UnparkDecisionBegin:
		}
		if err := holds.Refusal(session.LastProfile); err != nil {
			return struct{}{}, WakeRefusal{Err: err}
		}
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if len(plan.Commands) == 0 {
			return struct{}{}, errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		if err := c.startParkedTarget(sessionID, &backend, executor); err != nil {
			if !isSubagent && moveDestination == nil && (errors.Is(err, errParkedContainerMissing) || errors.Is(err, targets.ErrContainerRemovalInterrupted)) {
				err = recordParkedTargetMissing(session, err)
			}
			return struct{}{}, err
		}
		// An older failed wake may have left a parked record and boot
		// intent. Only proved death permits retiring that intent.
		pending, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		intent := pending != nil
		decision := core.UnparkDecisionOf(session.State, intent, nil)
		if _, probe := decision.(core.UnparkDecisionProbeLiveness); probe {
			output, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
			if err != nil {
				return struct{}{}, err
			}
			liveness := core.ChildParkLivenessFromProbe(int32(output.Status), core.LossyUTF8(output.Stdout))
			decision = core.UnparkDecisionOf(session.State, intent, &liveness)
		}
		if _, live := decision.(core.UnparkDecisionRefuseLiveBoot); live {
			return struct{}{}, errors.New("parked session still has a live worker boot")
		}
		if err := preparedWake.checkPlacement(backend, "parked session"); err != nil {
			return struct{}{}, err
		}
		if _, retire := decision.(core.UnparkDecisionRetireDeadIntent); retire {
			if session.Target == nil {
				return struct{}{}, errors.New("parked session has no target")
			}
			if err := workerstaging.FenceDeadWorkerUsingCandidate(ctx, owner, executor, &backend, workerRoot, preparedWake.Candidate); err != nil {
				return struct{}{}, err
			}
			if err := owner.SettleDeadRestart(ctx, session.Target); err != nil {
				return struct{}{}, err
			}
		}
		// The next worker of a top-level session still owes its agent the wake
		// this notice names.
		if isSubagent {
			if err := targets.OperationsFor(&backend, workerstaging.ControlWorker{}).RemoveWorkerRootFile(executor, workerRoot, core.DaemonReturnNoticeFile); err != nil {
				return struct{}{}, fmt.Errorf("remove stale daemon-return notice: %w", err)
			}
		}
		// Prepare using a local view of the chosen profile. The record
		// still names the source if staging fails or is interrupted.
		staging := Controller{Config: c.Config, State: c.State}
		if moveDestination != nil {
			staging.State.Sessions.Insert(sessionID, *moveDestination.V0)
		}
		files := workerstaging.WorkerFilePreparation{
			Kind:               workerstaging.WorkerFilePreparationRefreshProfile,
			CheckMemoryReplica: moveDestination == nil,
		}
		if err := preparedWake.install(owner, executor, &files); err != nil {
			return struct{}{}, fmt.Errorf("%s: %w", restartFromParked.Replace, err)
		}
		// Stage the current login even when the parked session kept its profile.
		staged, err := staging.prepareWorkerFilesFor(ctx, sessionID, &backend, workerRoot, executor,
			files, workerstaging.LaunchHistoryStored{})
		if err != nil {
			return struct{}{}, fmt.Errorf("stage the current worker and profile login for the parked session: %w", err)
		}
		staging.State.Sessions.GetMut(sessionID).StagedAwsProfile = staged.AwsProfile
		launch, err := staging.currentWorkerLaunchConfig(sessionID, &backend)
		if err != nil {
			return struct{}{}, err
		}
		launch.ParkedMove = nil
		if moveDestination != nil {
			parked := moveDestination.V1
			launch.ParkedMove = &parked
		}
		if err := staging.prepareLaunchConfig(ctx, sessionID, &backend, &launch, executor); err != nil {
			return struct{}{}, err
		}
		var parkedAt *core.ParkedMoveCut
		if moveDestination != nil {
			stopped, err := workerstaging.InspectStoppedWorker(executor, &backend, sessionID, workerRoot)
			if err != nil {
				return struct{}{}, fmt.Errorf("read the journal before the parked Move: %w", err)
			}
			parkedAt = &core.ParkedMoveCut{Cursor: core.RelayCursor{Digest: core.RelayEventGenesisDigest}}
			if stopped != nil {
				if stopped.SessionID != sessionID {
					return struct{}{}, errors.New("parked worker journal belongs to another session")
				}
				parkedAt.Cursor = core.RelayCursor{Ordinal: stopped.LatestOrdinal, Digest: stopped.LatestDigest}
				parkedAt.StoreID = stopped.StoreID
				parkedAt.NativeSessionID = stopped.NativeSessionID
				parkedAt.NativeUseEvidence = stopped.NativeUseEvidence
			}
		}
		// Keep container startup concurrency bounded through native readiness,
		// while cancellation releases this observation without stopping a worker.
		if gate := containerStartGate(&backend); gate != nil {
			admitted, err := acquireContainerStartForWake(ctx, gate, executor)
			if err != nil {
				return struct{}{}, err
			}
			defer admitted.Release()
		}
		if executor.CancellationRequested() {
			return struct{}{}, core.OperationCancelled("session wake cancelled")
		}
		if err := executor.EndResumableWork("session unpark launch"); err != nil {
			return struct{}{}, err
		}
		// A Move enters and leaves UnparkSession with admission yielded.
		// Limit launch admission to publishing the boot and starting it,
		// including when either fails before the readiness wait.
		stagedAws := staged.AwsProfile
		var observeErr error
		launchErr := func() error {
			if session.Target == nil {
				return errors.New("parked session has no target")
			}
			target := session.Target
			var destination *core.SessionRecord
			if moveDestination != nil {
				destination = moveDestination.V0
			}
			// The account can become unavailable during staging or the
			// container slot wait. A Move already owns its accepted launch.
			if err := holds.Refusal(session.LastProfile); err != nil {
				return WakeRefusal{Err: err}
			}
			if err := owner.BeginUnpark(ctx, target, destination, &stagedAws, parkedAt); err != nil {
				return err
			}
			if onLaunched != nil {
				onLaunched()
			}
			settings, err := workerstaging.EncodeWorkerLaunchSettings(&launch)
			if err != nil {
				return err
			}
			if err := workerstaging.StartWorkerDurably(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, settings); err != nil {
				observeErr = explainProcessExhaustion(fmt.Errorf("%s: %w", restartFromParked.Start, err), &backend, sessionID)
			}
			return nil
		}()
		boot := failedWakeBoot{ID: owner.BootID()}
		if moveDestination != nil {
			boot.MoveOperationID = moveDestination.V1.OperationID
			if err := executor.BeginResumableWork(); err != nil {
				return struct{}{}, errors.Join(launchErr, observeErr, err)
			}
			boot.Yielded = true
		}
		if launchErr != nil {
			return struct{}{}, launchErr
		}
		var observed sessionruntime.StandaloneSession
		if observeErr == nil && moveDestination == nil {
			observeErr = executor.BeginResumableWork()
		}
		if observeErr == nil {
			observed, observeErr = staging.observeStartedWorker(ctx, sessionID, executor, installedWorkerRestart{
				Backend:              &backend,
				WorkerRoot:           workerRoot,
				Reconnect:            &reconnect,
				Launch:               &launch,
				Prepared:             true,
				DiscardQueuedPrompts: nil,
				StagedAwsProfile:     &stagedAws,
				SwapAdmission:        nil,
				Messages:             &restartFromParked,
			})
		}
		if observeErr != nil {
			boot.ProfileID = staging.State.Sessions.Index(sessionID).LastProfile
			boot.Login = staged.Login
			_, err := c.settleFailedUnpark(ctx, owner, sessionID, boot, observeErr, executor, &backend, workerRoot)
			return struct{}{}, err
		}
		return struct{}{}, c.activateWake(ctx, owner, boot, &observed, launch.Harness, executor, &backend, workerRoot)
	})
	return err
}

// A drain can begin before the executor receives shutdown. Interrupt a
// pending relay read on either signal, without cancelling an admitted stop.
func parkedMoveReadContext(ctx context.Context, executor core.CommandExecutor) (context.Context, context.CancelFunc) {
	reads, cancel := context.WithCancel(ctx)
	var watching sync.WaitGroup
	watching.Go(func() {
		if core.UpgradeGate().WaitUntilDraining(reads) == nil {
			cancel()
		}
	})
	watching.Go(func() {
		untilShutdown(reads, executor)
		cancel()
	})
	return reads, func() {
		cancel()
		watching.Wait()
	}
}

// activateWake consumes the observing connection with admission yielded.
// Only the store can confirm that the ready worker still belongs to this
// boot and holds a rollback source.
func (c *Controller) activateWake(ctx context.Context, owner *store.WorkerPermit, boot failedWakeBoot, connection *sessionruntime.StandaloneSession,
	harness core.HarnessKind, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) error {
	sessionID := owner.SessionID()
	reads := ctx
	if boot.MoveOperationID != "" {
		var cancel context.CancelFunc
		reads, cancel = parkedMoveReadContext(ctx, executor)
		defer cancel()
	}
	// Until activation is saved, a plain wake's ready worker keeps its boot,
	// and the session's actor activates it on reconnecting.
	unactivated := func(err error) error {
		connection.Close()
		if boot.MoveOperationID == "" {
			return &pendingWakeBoot{err}
		}
		return err
	}
	receipt, err := connection.ParkedMoveReceipt(reads, sessionID)
	if err != nil {
		return unactivated(err)
	}
	if receipt != nil && receipt.MoveID != boot.MoveOperationID {
		return unactivated(errors.New("parked Move changed while observing its wake"))
	}
	_, err = store.ActivateWorkerRestart(ctx, sessionID, boot.ID, connection.OperationalState(), receipt)
	if !errors.Is(err, store.ErrParkedMoveUnclaimed) {
		if err != nil {
			return unactivated(err)
		}
		connection.Close()
		return c.reloadSession(sessionID)
	}

	stopped, err := c.stopUnusedMoveWorker(ctx, reads, owner, boot, connection, harness, executor, backend, workerRoot)
	if err != nil || !stopped {
		return err
	}
	// Recheck both receipts after fencing. A late claim leaves the boot
	// for the next recovery pass to restart on the destination. Otherwise
	// the Move fails with its source restored, without replaying the wake.
	boot.Unclaimed = true
	boot.Yielded = true
	_, err = c.returnFailedMoveToSource(ctx, owner, sessionID, boot, store.ErrParkedMoveUnclaimed, executor, backend, workerRoot)
	return err
}

// stopUnusedMoveWorker holds the worker's idle reservation through the
// history check and stop. A completed turn can leave the worker idle.
func (c *Controller) stopUnusedMoveWorker(ctx, reads context.Context, owner *store.WorkerPermit, boot failedWakeBoot, connection *sessionruntime.StandaloneSession,
	harness core.HarnessKind, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) (bool, error) {
	defer connection.Close()
	sessionID := owner.SessionID()
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return false, err
	}
	if intent == nil || intent.OperationID != boot.ID || intent.UnclaimedMoveID == nil || *intent.UnclaimedMoveID != boot.MoveOperationID {
		return false, errors.New("parked Move changed before checking destination history")
	}
	// A late receipt takes precedence over both a reservation and a refusal.
	// If the worker cannot park safely, waiting for another attempt could
	// leave the Move active forever. Keep the live destination instead.
	checkClaim := func() (bool, error) {
		receipt, err := connection.ParkedMoveReceipt(reads, sessionID)
		if err != nil {
			return false, err
		}
		if receipt == nil || receipt.MoveID != boot.MoveOperationID || receipt.BootID != boot.ID {
			return false, errors.New("parked Move changed while reserving the destination")
		}
		if receipt.State == store.ParkedMoveMissing {
			return false, nil
		}
		if _, err := store.ActivateWorkerRestart(ctx, sessionID, boot.ID, connection.OperationalState(), receipt); err != nil {
			return false, err
		}
		return true, c.reloadSession(sessionID)
	}
	keepRunning := func(refusal error) error {
		if refusal != nil {
			// A refusal may precede the first sync or follow a change of cut.
			if _, err := connection.Sync(reads); err != nil {
				return err
			}
			if claimed, err := checkClaim(); err != nil || claimed {
				return err
			}
		}
		if err := keepMoveDestination(ctx, sessionID, boot, connection.OperationalState().NativeSessionID); err != nil {
			return err
		}
		return errors.Join(store.ErrParkedMoveUnclaimed, refusal, c.reloadSession(sessionID))
	}

	// An idle relay can still have live jobs. Require the worker's process
	// scan even though there is no minimum idle time for this rollback.
	commandID, cursor, refused, err := idleWorkspaceLeaseReserveConnection(reads, connection, harness, core.WorkerReplacementIdlePark, &core.IdleParkTerms{})
	if errors.Is(err, sessionruntime.ErrIdleParkUnsupported) {
		return false, keepRunning(err)
	}
	if err != nil {
		return false, err
	}
	if refused != "" {
		return false, keepRunning(fmt.Errorf("cannot reserve the unclaimed Move worker: %s", refused))
	}
	if claimed, err := checkClaim(); err != nil || claimed {
		return false, err
	}
	unused, err := connection.ParkedMoveDestinationUnused(reads, intent.ParkedAt, commandID, cursor)
	if err != nil {
		return false, err
	}
	if !unused {
		return false, keepRunning(nil)
	}
	// Disconnect releases a reversible reservation. Only the worker's
	// agreement to close admission and the stop must finish together.
	work, err := core.UpgradeActivityUnlessDraining("stop unclaimed parked Move worker")
	if err != nil {
		return false, err
	}
	refused, err = commitPark(ctx, connection, commandID, cursor, false)
	if err == nil && refused == "" {
		err = workerstaging.StopWorker(owner, executor, backend, workerRoot)
		work.Release()
		return true, err
	}
	work.Release()
	if errors.Is(err, sessionruntime.ErrParkCommitUnsupported) {
		return false, keepRunning(err)
	}
	if err != nil {
		return false, err
	}
	return false, keepRunning(fmt.Errorf("cannot stop the unclaimed Move worker: %s", refused))
}

func keepMoveDestination(ctx context.Context, sessionID string, boot failedWakeBoot, nativeID *string) error {
	return store.FailSessionUnpark(ctx, sessionID, boot.ID, store.SessionUnparkFailureKeepDestination{
		MoveID: boot.MoveOperationID, NativeSessionID: nativeID,
	})
}

// A worker may die before any daemon observes it, or after doing work
// during recovery. Check the final journal even after a live idle check.
func stoppedMoveDestinationUnused(sessionID string, boot failedWakeBoot, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, failedBeforeOpen bool) (bool, *string, error) {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return false, nil, err
	}
	if intent == nil || intent.OperationID != boot.ID || !intent.HasParkedSource {
		return false, nil, errors.New("parked Move boot changed before inspecting destination history")
	}
	// A launch-scoped working-directory failure proves the worker never
	// opened the relay, regardless of the source journal's use evidence.
	if failedBeforeOpen && !boot.Unclaimed && intent.UnclaimedMoveID == nil {
		return true, nil, nil
	}
	stopped, err := workerstaging.InspectStoppedWorker(executor, backend, sessionID, workerRoot)
	if err != nil {
		return false, nil, err
	}
	history := core.NewParkedMoveHistory(intent.ParkedAt)
	if stopped == nil {
		return history.Unused(nil, nil), nil, nil
	}
	if stopped.SessionID != sessionID {
		return false, nil, errors.New("stopped worker journal belongs to another session")
	}
	// Tool requests survive outside the relay journal. The destination
	// must deliver them under the profile that accepted them.
	if stopped.UnfinishedToolRequests > 0 || !intent.ParkedAt.MayBeUnused(&stopped.RelayOperationalState) {
		return false, stopped.NativeSessionID, nil
	}
	if stopped.LatestOrdinal > intent.ParkedAt.Cursor.Ordinal {
		events, err := workerstaging.InspectStoppedWorkerEvents(executor, backend, sessionID, workerRoot)
		if err != nil {
			return false, nil, err
		}
		history.Observe(events)
	}
	return history.Unused(&stopped.RelayOperationalState, stopped.NativeUseEvidence), stopped.NativeSessionID, nil
}

// Wait for a start slot of the container's gate. Cancellation is checked
// every 25 ms, and releases the wait without stopping any worker.
// Nested in `unpark_subagent_worker` in Rust.
func acquireContainerStartForWake(ctx context.Context, gate *async.Semaphore, executor core.CommandExecutor) (*async.SemaphorePermit, error) {
	acquiring, cancel := context.WithCancel(ctx)
	defer cancel()
	type acquisition struct {
		permit *async.SemaphorePermit
		err    error
	}
	done := make(chan acquisition, 1)
	go func() {
		permit, err := gate.Acquire(acquiring)
		done <- acquisition{permit, err}
	}()
	for {
		if executor.CancellationRequested() {
			cancel()
			if late := <-done; late.permit != nil {
				late.permit.Release()
			}
			return nil, core.OperationCancelled("session wake cancelled")
		}
		select {
		case result := <-done:
			if result.err != nil {
				return nil, fmt.Errorf("container start admission closed: %w", result.err)
			}
			return result.permit, nil
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// ErrWakeBootPending marks a failed wake whose launched boot is still
// pending and whose failure nothing shows yet: the session stays Running with
// its boot intent, and the session actor, in this daemon or the next, settles
// that boot. When shutdown is what stopped such a wake, the next daemon owns
// its outcome (#2937). A wake whose failure is known never carries it, even
// when its boot could not be settled.
var ErrWakeBootPending = errors.New("wake boot pending")

// pendingWakeBoot is a pending wake's error, unchanged in its text and its
// chain, that also matches ErrWakeBootPending (core.RetryScheduled's idiom).
type pendingWakeBoot struct{ err error }

func (p *pendingWakeBoot) Error() string        { return p.err.Error() }
func (p *pendingWakeBoot) Unwrap() error        { return p.err }
func (p *pendingWakeBoot) Is(target error) bool { return target == ErrWakeBootPending }

// failedWakeBoot is the boot of a wake that failed.
type failedWakeBoot struct {
	// ID is the operation ID of its intent, which an earlier daemon may have
	// written.
	ID string
	// MoveOperationID is the Move the wake carried out; empty for a plain wake.
	MoveOperationID string
	// Unclaimed is the boot's durable observation, subject to a final
	// receipt check after the worker exits.
	Unclaimed bool
	// Yielded means the caller owns readmission after settlement.
	Yielded bool
	// ProfileID and Login are the login this daemon staged for the boot; Login
	// is nil when it staged none.
	ProfileID string
	Login     core.LoginFingerprint
}

// failedWakeOutcome is what settling a failed wake did.
type failedWakeOutcome int

const (
	// failedWakePending: the worker may be alive, or nothing proves what it
	// did. The session stays Running and keeps its boot intent. Move recovery
	// retries a boot that holds the settings of the source, and the session
	// actor any other.
	failedWakePending failedWakeOutcome = iota
	// failedWakeMoveTookEffect: the worker is dead, but its journal has the
	// Move, so the destination keeps the session and its boot intent.
	failedWakeMoveTookEffect
	// failedWakeSettled: the session is Parked again, or in Error, and the
	// boot intent is gone.
	failedWakeSettled
	// failedWakeMoveFailed: the Move ended on either profile. Never replay it.
	failedWakeMoveFailed
)

// The wake failed after its intent became durable. Probe liveness first:
// after the worker releases its root lock its exit record is final. A failed
// connection alone cannot authorize a retry. Returns the error the wake
// ends with. The daemon that began the wake and one that recovers it both
// settle it here.
//
// How a plain wake failed and whether that could be saved are separate facts.
// The first comes from what the worker of this launch left and from what
// observing it saw, and needs no store. Once it is known, the wake ends with
// it, whether or not fencing the worker and undoing the wake could be saved.
// Only a wake whose failure nothing shows yet ends with ErrWakeBootPending: its
// boot then belongs to the session's actor, in this daemon or the next.
func (c *Controller) settleFailedUnpark(ctx context.Context, owner *store.WorkerPermit, sessionID string, boot failedWakeBoot, observeErr error, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) (result failedWakeOutcome, resultErr error) {
	moving := boot.MoveOperationID != ""
	// storeStopped: the daemon's own store stopped the wake, which says
	// nothing about its worker.
	storeStopped := !moving && store.IsLocalFailure(observeErr)
	// pending ends a wake whose failure nothing shows yet. One that only the
	// store stopped keeps that failure, whatever else went wrong looking.
	pending := func(err error) (failedWakeOutcome, error) {
		if moving {
			return failedWakePending, err
		}
		if storeStopped && err != observeErr {
			slog.Warn("could not inspect a wake that the store stopped; the session's actor finishes it", "session_id", sessionID, "error", err.Error())
			err = observeErr
		}
		return failedWakePending, &pendingWakeBoot{err}
	}
	probe, err := workerstaging.ProbeWorkerLiveness(executor, backend, sessionID, workerRoot)
	if err != nil {
		return pending(fmt.Errorf("check whether the failed unpark worker exited: %w", err))
	}
	liveness := core.ChildParkLivenessFromProbe(int32(probe.Status), core.LossyUTF8(probe.Stdout))
	dead := liveness.IsDead()
	// The start command returns before its worker takes the root, so a dead
	// probe alone does not stop that worker from starting later. Once the
	// launch is fenced, what the journal and the exit record say is final. A
	// plain wake still reads its exit record when fencing fails, to learn how
	// it failed, but it is not undone.
	var fenceErr error
	if dead {
		fenceErr = workerstaging.FenceDeadWorker(ctx, owner, executor, backend, workerRoot)
		if fenceErr != nil && moving {
			return failedWakePending, fenceErr
		}
	}
	if moving && !dead {
		// Even an early exit record cannot substitute for fencing and
		// inspecting the final journal of a Move.
		return failedWakePending, observeErr
	}

	// The worker permit still protects the fenced root. Another daemon
	// can repeat the reads from the durable boot if handoff wins.
	if moving && !boot.Yielded {
		if err := executor.BeginResumableWork(); err != nil {
			return failedWakePending, err
		}
	}
	evidence, readErr := inspectFailedWake(sessionID, boot, observeErr, executor, backend, workerRoot, dead)
	if moving {
		if err := executor.EndResumableWork("settle parked Move evidence"); err != nil {
			return failedWakePending, err
		}
		if boot.Yielded {
			defer func() {
				if err := executor.BeginResumableWork(); err != nil {
					resultErr = errors.Join(resultErr, err)
				}
			}()
		}
	}
	if readErr != nil {
		return pending(readErr)
	}
	missingDirectory := evidence.missingDirectory
	if moving {
		if evidence.claimed {
			return failedWakeMoveTookEffect, observeErr
		}
		if !evidence.unused {
			if err := keepMoveDestination(ctx, sessionID, boot, evidence.nativeID); err != nil {
				return failedWakePending, err
			}
			return failedWakeMoveFailed, store.ErrParkedMoveUnclaimed
		}
		if boot.Unclaimed {
			if err := store.FailSessionUnpark(ctx, sessionID, boot.ID, store.SessionUnparkFailureUnclaimedMove{MoveID: boot.MoveOperationID}); err != nil {
				return failedWakePending, err
			}
			return failedWakeMoveFailed, store.ErrParkedMoveUnclaimed
		}
	}
	// cause is how the wake failed: what the worker of this launch left, or
	// what observing it saw. A store failure or a cancellation says nothing
	// about the worker, so this launch's exit record outranks either. cause
	// is nil when only the store stopped the wake and nothing shows that the
	// wake itself failed; a child then gets no last_error, which its parent
	// would read as the child's failure.
	observerOnly := storeStopped || core.CancellationOnlyError(observeErr)
	var cause error
	switch {
	case missingDirectory != nil:
		cause = *missingDirectory
	case observerOnly && evidence.exit != nil:
		detail := "the worker exited"
		if reason := evidence.exit.ClientCause(); reason != "" {
			detail += ": " + reason
		}
		cause = errors.New(detail)
	case !storeStopped:
		cause = observeErr
	}
	settlement := core.ChildParkWakeFailureOf(liveness, missingDirectory != nil, moving)
	if settlement == core.ChildParkWakeFailureLeaveForActor {
		// A worker that may be alive can still serve the wake, unless it has
		// already left its exit record.
		if evidence.exit != nil {
			return failedWakePending, cause
		}
		return pending(observeErr)
	}
	if cause == nil {
		return pending(observeErr)
	}
	// unrecorded ends a wake whose failure is known but could not be saved:
	// the boot stays, and the store's error is text in the wake's failure.
	unrecorded := func(err error) (failedWakeOutcome, error) {
		if moving {
			return failedWakePending, err
		}
		return failedWakePending, fmt.Errorf("%w (could not record failed wake: %s)", cause, err.Error())
	}
	if fenceErr != nil {
		return unrecorded(fenceErr)
	}
	if !dead {
		if err := workerstaging.FenceDeadWorker(ctx, owner, executor, backend, workerRoot); err != nil {
			return unrecorded(err)
		}
	}
	switch settlement {
	case core.ChildParkWakeFailureMarkError:
		if err := store.FailSessionUnpark(ctx, sessionID, boot.ID,
			store.SessionUnparkFailureWorkingDirectoryUnavailable{Value: missingDirectory.Message}); err != nil {
			return unrecorded(err)
		}
		if !c.State.Subagents.ContainsKey(sessionID) {
			return failedWakeSettled, *missingDirectory
		}
		return failedWakeSettled, fmt.Errorf("%s: %w", core.FailedChildCloseGuidance, *missingDirectory)
	case core.ChildParkWakeFailureRollbackToParked:
		detail := cause.Error()
		if missingDirectory != nil {
			detail = missingDirectory.Message
		}
		var failure *core.WakeFailure
		if boot.Login != nil && core.TextReportsAuthFailure(detail) {
			failure = &core.WakeFailure{
				Kind:        core.WakeFailureAuthentication,
				ProfileID:   boot.ProfileID,
				StagedLogin: boot.Login,
			}
		}
		if err := store.FailSessionUnpark(ctx, sessionID, boot.ID,
			store.SessionUnparkFailureRetryable{Detail: detail, Evidence: failure}); err != nil {
			return unrecorded(err)
		}
		return failedWakeSettled, errors.New(detail)
	case core.ChildParkWakeFailureLeaveForActor:
	}
	return pending(observeErr)
}

type failedWakeEvidence struct {
	claimed  bool
	unused   bool
	nativeID *string
	// exit is the exit record that names this boot's launch, or nil when there
	// is none, it cannot be read or it names no launch.
	exit             *workerstaging.WorkerExitRecord
	missingDirectory *core.WorkerHarnessStartupFailure
}

func inspectFailedWake(sessionID string, boot failedWakeBoot, observeErr error, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string, dead bool) (failedWakeEvidence, error) {
	moving := boot.MoveOperationID != ""
	if moving {
		marker := core.ParkedMoveAppliedMarker(boot.MoveOperationID)
		started := core.ParkedMoveStartedMarker(boot.MoveOperationID)
		receipts, probeErr := workerstaging.InspectWorkerReceipts(executor, backend, sessionID, workerRoot, []string{marker, started})
		switch {
		case probeErr != nil:
			slog.Warn("could not prove the failed parked Move boot left its journal uncommitted",
				"session_id", sessionID, "error", probeErr.Error())
			return failedWakeEvidence{}, observeErr
		case receipts[marker] || receipts[started]:
			return failedWakeEvidence{claimed: true}, nil
		}
	}

	layout, err := workerstaging.SettledWorkerRootLayout(executor, backend, workerRoot, "")
	if err != nil {
		return failedWakeEvidence{}, fmt.Errorf("read the worker launch fence for evidence: %w", err)
	}
	matchingExit, err := readWakeExit(executor, backend, sessionID, workerRoot, layout, dead, boot.ID)
	if err != nil {
		// A Move can lose its only proof of a safe rollback on a failed
		// read. An ordinary wake uses the exit only for its diagnosis.
		if moving {
			return failedWakeEvidence{}, fmt.Errorf("read the failed wake's worker exit record: %w", err)
		}
		slog.Warn("could not read the failed wake's worker exit record", "session_id", sessionID, "error", err.Error())
	}
	var evidence failedWakeEvidence
	if matchingExit != nil && wakeExitMatchesLaunch(matchingExit, boot.ID) {
		evidence.exit = matchingExit
	}
	if matchingExit != nil && matchingExit.HarnessStartupFailure.WorkingDirectoryUnavailable() {
		evidence.missingDirectory = workerstaging.ReportStartupFailure(sessionID, matchingExit.HarnessStartupFailure)
	}
	if moving {
		failedBeforeOpen := evidence.missingDirectory != nil && evidence.exit != nil
		evidence.unused, evidence.nativeID, err = stoppedMoveDestinationUnused(sessionID, boot, executor, backend, workerRoot, failedBeforeOpen)
		if err != nil {
			return failedWakeEvidence{}, err
		}
	}
	return evidence, nil
}

// A wake can only use the evidence written by its own launch, whose ID is the
// boot's. Retry a failed read, but a malformed record cannot provide any exit
// evidence.
func readWakeExit(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID, workerRoot string, layout core.WorkerRootLayout, dead bool, launchID string) (*workerstaging.WorkerExitRecord, error) {
	var data []byte
	if windows, ok := targets.WindowsTargetOf(backend); ok && !dead {
		// Windows probes do not inspect records while the root is held.
		return nil, nil
	} else if ok && !windows.Local() {
		output, err := workerstaging.RunWindowsWorkerProbeWithLayout(executor, backend, workerRoot, "exit", layout, false)
		if err != nil {
			return nil, err
		}
		data = output.Stdout
	} else {
		raw, err := readWireBytes(backend, sessionID, workerRoot, layout.ExitEvidence, executor)
		if err != nil || raw == nil {
			return nil, err
		}
		data = *raw
	}
	record, err := workerstaging.ReadWorkerExitRecord(data)
	if err != nil {
		slog.Warn("continuing failed wake recovery without a malformed worker exit record", "session_id", sessionID, "error", err.Error())
		return nil, nil
	}
	if record == nil || !layout.RequireLaunchID {
		return record, nil
	}
	if !wakeExitMatchesLaunch(record, launchID) {
		return nil, nil
	}
	return record, nil
}

// wakeExitMatchesLaunch excludes evidence from earlier wake attempts.
func wakeExitMatchesLaunch(exit *workerstaging.WorkerExitRecord, launchID string) bool {
	return launchID != "" && exit.LaunchID == launchID
}

func (p *PreparedWorker) checkPlacement(backend core.TargetsTargetLocator, subject string) error {
	if p.Err != nil {
		return p.Err
	}
	if !reflect.DeepEqual(p.Backend, backend) {
		return fmt.Errorf("%s's placement changed after worker preparation", subject)
	}
	return nil
}

func (p *PreparedWorker) install(owner *store.WorkerPermit, executor core.CommandExecutor, files *workerstaging.WorkerFilePreparation) error {
	// Without a candidate the installed worker is already current.
	if p.Candidate != nil {
		if err := p.Candidate.InstallWithExecutor(owner, executor); err != nil {
			return err
		}
	}
	files.BinaryInstalled = true
	files.WindowsMemorySeedRunner = p.Seed
	return nil
}
