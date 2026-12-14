// Port of mj-controller/src/controller/subagent_park.rs.

// Parking a sub-agent whose turn has ended, and starting it again.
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
// The daemon runs both as lifecycle operations of the child, so they are
// serialized with its close, suspend, destroy and each other.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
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
var restartFromParked = workerRestartMessages{Stop: "stop the parked sub-agent's worker", Replace: "install the current Mjolnir worker binary for the parked sub-agent", Start: "start the parked sub-agent's worker", Connect: "connect to the parked sub-agent's worker after starting it", ProjectMemory: "project memory will not be synchronized for the restarted sub-agent", NativeSession: "wait for the parked sub-agent's harness to load its conversation"}

// How one park attempt ended. Only ParkOutcomeParked changed anything. The
// type and its values belong to the child park machine.
type ParkOutcome = core.ParkOutcome

const (
	ParkOutcomeParked     = core.ParkOutcomeParked
	ParkOutcomeBusy       = core.ParkOutcomeBusy
	ParkOutcomeNotRunning = core.ParkOutcomeNotRunning
)

// FailedStartupCleanupTimeout bounds each cleanup command (stop a worker,
// then remove its roots), not the cleanup as a whole. The 30s value is
// unmeasured — it predates this use, from stopping a failed unpark's
// worker; see #1921.
const FailedStartupCleanupTimeout time.Duration = 30 * time.Second

// An executor for stopping what a failed unpark started. The unpark's own
// executor may be the reason it failed, cancelled by a close of the child.
func FailedLaunchCleanupExecutor() core.BoundedProcessExecutor {
	return core.NewBoundedProcessExecutor(FailedStartupCleanupTimeout)
}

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
	return c.stopIdleSubagentWorker(ctx, admission, sessionID, executor, manager, nil, quotaOrdinal, judgedOrdinal)
}

// Stop a sub-agent whose first prompt can never run and record it as
// failed with `cause`, so every surface shows the failure instead of an
// idle session holding a worker (I1-2). It is stopped exactly as a park
// stops a child, behind the same idle reservation, and keeps its record,
// relation and target; its close settles without a checkpoint (see
// [`super::has_nothing_to_checkpoint`]).
//
// A child that took work meanwhile is left running and
// [`ParkOutcome::Busy`] is returned. [`ParkOutcome::Parked`] means the
// worker was stopped and the record now says `Error`.
func (c *Controller) FailSubagentStartWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, cause string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (ParkOutcome, error) {
	return c.stopIdleSubagentWorker(ctx, admission, sessionID, executor, manager, &cause, nil, nil)
}

// The stop behind a park and a failed start: the record becomes
// `Parked`, or `Error` with `failure` as its cause.
func (c *Controller) stopIdleSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, failure *string, quotaOrdinal *uint64, judgedOrdinal *uint64) (ParkOutcome, error) {
	return store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (ParkOutcome, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return ParkOutcomeNotRunning, err
		}
		if !c.State.Subagents.ContainsKey(sessionID) {
			return ParkOutcomeNotRunning, fmt.Errorf("session %s is not a sub-agent", sessionID)
		}
		session := c.State.Sessions.GetShared(sessionID)
		var recordState *core.SessionState
		if session != nil {
			state := session.State
			recordState = &state
		}
		input := core.ParkInput{
			Failure: failure != nil,
			Record:  recordState,
			Barrier: core.BarrierOutcomeNotYet{},
		}
		switch decision := core.ParkDecisionOf(&input).(type) {
		case core.ParkDecisionStopFailedWorker:
			if session == nil {
				return ParkOutcomeNotRunning, errors.New("a failed-start stop has its record")
			}
			if session.Target != nil {
				backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
				if err != nil {
					return ParkOutcomeNotRunning, err
				}
				liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
				if err != nil {
					return ParkOutcomeNotRunning, err
				}
				if !core.ChildParkLivenessFromProbe(int32(liveness.Status), core.LossyUTF8(liveness.Stdout)).IsDead() {
					if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, &backend, sessionID, workerRoot); err != nil {
						return ParkOutcomeNotRunning, fmt.Errorf("stop the failed sub-agent's worker: %w", err)
					}
				}
			}
			return ParkOutcomeParked, nil
		case core.ParkDecisionTakeBarrier:
		case core.ParkDecisionStop, core.ParkDecisionBusy, core.ParkDecisionNotRunning:
			outcome, ok := core.ParkDecisionOutcome(decision)
			if !ok {
				panic("a decision before the barrier is an outcome")
			}
			return outcome, nil
		}
		if session == nil {
			return ParkOutcomeNotRunning, errors.New("a running sub-agent has its record")
		}
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		handle, err := manager.WaitForSession(ctx, sessionID, parkActorTimeout)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		lease, acquired, err := idleWorkspaceLeaseAcquireForReplacement(ctx, admission, handle, session.HarnessKind, core.WorkerReplacementIdlePark)
		if err != nil {
			return ParkOutcomeNotRunning, err
		}
		var snapshot core.ManagedSessionSnapshot
		reached := false
		if acquired {
			// Dropping the lease disconnects it and releases the worker's idle
			// barrier, which every exit does but a completed park does last.
			defer dropIdleWorkspaceLease(&lease)
			verified, reserved, err := lease.reservedSnapshot(ctx)
			if err != nil {
				return ParkOutcomeNotRunning, err
			}
			snapshot, reached = verified, reserved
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
		operational := snapshot.Operational.Get()
		if err := c.stopIdleSessionWorker(ctx, sessionID, session, &backend, workerRoot, executor, operational, failure, true); err != nil {
			return ParkOutcomeNotRunning, err
		}
		if !waitForManagerToDrop(ctx, manager, sessionID) {
			slog.Warn("the session manager still held the stopped sub-agent; releasing it anyway", "session_id", sessionID)
		}
		return ParkOutcomeParked, nil
	})
}

// The probe proved the worker dead: it ran, and said so.
func workerProvedDead(liveness core.CommandOutput) bool {
	return liveness.Status == 0 && strings.TrimSpace(core.LossyUTF8(liveness.Stdout)) == "dead"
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
	// The skip before any read of the login; a home staged for another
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
		custody = core.CopiedLoginCustody(profile.Kind, core.LoginSchemeOf(profile.AuthScheme()))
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
	relativeLogin, ok := core.CopiedLoginRelativePath(kind)
	if !ok {
		panic("a harvestable harness has a copied login path")
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, backend)
	if err != nil {
		return false, fmt.Errorf("resolve launch config to pull staged native login: %w", err)
	}
	workerRoot, err := core.WorkerRoot(backend, sessionID)
	if err != nil {
		return false, err
	}
	canonicalMarker := profile.AuthenticationMarker()
	var ownershipProfile *string
	var bytes []byte
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		ownershipPath := core.Join(workerRoot, "ownership.json")
		stagedPath := core.HarnessAuthenticationMarker(kind, launch.HarnessHome)
		facts.StagedIsProfileFile = core.HostPathEqual(stagedPath, canonicalMarker)
		if core.HarvestSkipBeforeRead(&facts) != nil {
			return false, nil
		}
		ownershipBytes, err := os.ReadFile(ownershipPath)
		switch {
		case err == nil:
			stagedProfile, err := decodeStagedOwnershipProfile(ownershipBytes)
			if err != nil {
				return false, fmt.Errorf("parse worker ownership %s: %w", ownershipPath, err)
			}
			ownershipProfile = &stagedProfile.ProfileID
		case errors.Is(err, fs.ErrNotExist):
		default:
			return false, fmt.Errorf("read worker ownership %s: %w", ownershipPath, err)
		}
		// A home staged for another profile is not read: its login is
		// not this profile's, and reading it can only fail.
		named := facts
		named.OwnershipProfile = ownershipProfile
		if skipsBeforeCopy(&named) {
			return false, nil
		}
		bytes, err = core.ReadCopiedLogin(kind, launch.HarnessHome)
		if err != nil {
			return false, err
		}
	} else {
		ownershipPath := fmt.Sprintf("%s/ownership.json", strings.TrimRight(workerRoot, "/"))
		stagedPath := fmt.Sprintf("%s/%s", strings.TrimRight(launch.HarnessHome, "/"), relativeLogin)
		stagedParent, ok := core.HostPathParent(stagedPath)
		if !ok {
			return false, errors.New("staged login parent")
		}
		command := core.LocatorCommand(core.SshTrafficClassControl, backend, []string{
			"sh",
			"-c",
			"set -e; if [ -e \"$1\" ] || [ -L \"$1\" ]; then cat -- \"$1\"; fi; printf '\\0'; if [ ! -L \"$3\" ] && [ ! -L \"$4\" ] && [ ! -L \"$2\" ] && [ -f \"$2\" ]; then cat -- \"$2\"; fi",
			"mj-pull-native-login",
			ownershipPath,
			stagedPath,
			launch.HarnessHome,
			stagedParent,
		}).WithPurpose("read staged native login")
		output, err := executor.Execute(&command)
		if err != nil {
			return false, fmt.Errorf("execute staged native login read: %w", err)
		}
		if output.Status != 0 {
			return false, fmt.Errorf("read staged native login from target exited with status %d: %s",
				output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		separator := slices.Index(output.Stdout, 0)
		if separator < 0 {
			return false, errors.New("unexpected staged native login probe output without separator")
		}
		ownershipBytes := output.Stdout[:separator]
		authBytes := output.Stdout[separator+1:]
		if len(ownershipBytes) != 0 {
			stagedProfile, err := decodeStagedOwnershipProfile(ownershipBytes)
			if err != nil {
				return false, fmt.Errorf("parse remote worker ownership.json: %w", err)
			}
			ownershipProfile = &stagedProfile.ProfileID
		}
		if len(authBytes) != 0 {
			bytes = slices.Clone(authBytes)
		}
	}
	facts.OwnershipProfile = ownershipProfile
	if skipsBeforeCopy(&facts) {
		return false, nil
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
		return sessionruntime.AdoptCopiedLogin(ctx, &profile, bytes)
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

// Pull a refreshed native login from a stopped sub-agent's staged home back
// into the canonical profile store before `Parked` is published (#1633).
//
// Keyed by `session.last_profile`, which is the profile the stopped home
// was staged for. Failures are logged rather than aborting `Parked`
// publication because the worker is already stopped.
func (c *Controller) harvestParkedLogin(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) {
	if _, err := c.harvestStoppedLogin(ctx, sessionID, session, backend, executor); err != nil {
		slog.Warn("could not pull parked native login",
			"session_id", sessionID, "profile_id", session.LastProfile, "error", err.Error())
	}
}

// Finish a durable parked Move boot before admitting destination work.
func (c *Controller) settlePendingParkedMoveBoot(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return err
	}
	if intent == nil {
		return nil
	}
	_, err = store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (struct{}, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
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
		liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
		if err != nil {
			return struct{}{}, err
		}
		launch, settings, err := readLaunchConfig(&backend, sessionID, workerRoot, executor)
		if err != nil {
			return struct{}{}, err
		}
		var awsProfile *string
		if value, ok := launch.Environment["AWS_PROFILE"]; ok {
			awsProfile = &value
		}
		activeOperationID := intent.OperationID
		if workerProvedDead(liveness) {
			if err := workerstaging.FenceDeadWorker(ctx, owner, executor, &backend, workerRoot); err != nil {
				return struct{}{}, err
			}
			current := c.State.Sessions.GetShared(sessionID)
			if current == nil || current.Target == nil {
				return struct{}{}, errors.New("parked Move target disappeared")
			}
			target := current.Target
			if err := owner.SettleDeadRestart(ctx, target); err != nil {
				return struct{}{}, err
			}
			if err := owner.BeginRestart(ctx, target, ""); err != nil {
				return struct{}{}, err
			}
			if err := store.AdvanceWorkerRestart(ctx, sessionID, owner.BootID(), store.WorkerRestartPhaseSwapping); err != nil {
				return struct{}{}, err
			}
			if err := store.RecordWorkerRestartAwsProfile(ctx, sessionID, owner.BootID(), awsProfile); err != nil {
				return struct{}{}, err
			}
			if err := workerstaging.StartWorkerDurably(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, settings); err != nil {
				return struct{}{}, explainProcessExhaustion(fmt.Errorf("%s: %w", restartFromParked.Start, err), &backend, sessionID)
			}
			activeOperationID = owner.BootID()
		}
		if err := executor.BeginResumableWork(); err != nil {
			return struct{}{}, err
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
		held := executor.EndResumableWork("settle parked Move worker boot")
		if observed == nil {
			connection.Close()
		}
		if observed != nil {
			return struct{}{}, observed
		}
		if held != nil {
			return struct{}{}, held
		}
		if err := store.ActivateWorkerRestart(ctx, sessionID, activeOperationID); err != nil {
			return struct{}{}, err
		}
		active, err := store.LoadSessionRecord(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if active == nil {
			return struct{}{}, errors.New("parked Move boot session disappeared")
		}
		c.State.Sessions.Insert(sessionID, *active)
		return struct{}{}, nil
	})
	return err
}

// Accept a durable wake, launch the worker, and observe native readiness.
// Preparation and readiness hold no daemon admission. Once the wake is
// accepted, a proved dead worker settles with its failure; uncertain
// liveness leaves the active record and boot intent for recovery.
// It never stops a worker that may have resumed accepted work.
// PreparedWindowsWake is staged outside the lifecycle's worker permit.
type PreparedWindowsWake struct {
	Backend   core.TargetsTargetLocator
	Candidate *workerstaging.PreparedWorkerBinary
	Seed      *workerstaging.WindowsStoreRunner
}

func (p *PreparedWindowsWake) Close() {
	if p != nil && p.Candidate != nil {
		p.Candidate.Close()
	}
}

// PrepareWindowsWake publishes the pinned helper and stages a worker on SSH Windows.
func (c *Controller) PrepareWindowsWake(ctx context.Context, sessionID string, executor core.CommandExecutor) (*PreparedWindowsWake, error) {
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	windows, ok := targets.WindowsTargetOf(&backend)
	if !ok || windows.Local() {
		return nil, nil
	}
	if err := workerstaging.PrepareWindowsCleanupWorker(ctx, executor, &backend); err != nil {
		return nil, fmt.Errorf("prepare Windows wake helper: %w", err)
	}
	plan, err := workerstaging.WorkerBinaryRefreshPlan(&backend, sessionID)
	if err != nil {
		return nil, err
	}
	refresh := plan.(sessiontypes.WorkerBinaryRefreshDeferred)
	candidate, err := workerstaging.PrepareRecoveryWorkerBinary(executor, &refresh.Refresh)
	if err != nil {
		if candidate != nil {
			candidate.Close()
		}
		return nil, fmt.Errorf("prepare parked worker: %w", err)
	}
	var seed *workerstaging.WindowsStoreRunner
	if session := c.State.Sessions.GetShared(sessionID); session != nil && !session.NoProjectMemory {
		seed, err = workerstaging.PrepareWindowsMemorySeedRunner(executor, &backend)
		if err != nil {
			if candidate != nil {
				candidate.Close()
			}
			return nil, fmt.Errorf("prepare Windows project memory helper: %w", err)
		}
	}
	return &PreparedWindowsWake{Backend: backend, Candidate: candidate, Seed: seed}, nil
}

func (c *Controller) UnparkSubagentWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, moveDestination *struct {
	V0 *core.SessionRecord
	V1 core.ParkedMoveLaunch
}, executor core.CommandExecutor, preparedWake *PreparedWindowsWake) error {
	child := true
	return c.unparkSessionWorker(ctx, admission, sessionID, moveDestination, executor, preparedWake, &child)
}

// UnparkTopLevelWorker restarts a parked session that owns its environment.
func (c *Controller) UnparkTopLevelWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, preparedWake *PreparedWindowsWake) error {
	child := false
	return c.unparkSessionWorker(ctx, admission, sessionID, nil, executor, preparedWake, &child)
}

func (c *Controller) unparkSessionWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, moveDestination *struct {
	V0 *core.SessionRecord
	V1 core.ParkedMoveLaunch
}, executor core.CommandExecutor, preparedWake *PreparedWindowsWake, expectedSubagent *bool) error {
	var seedRunner *workerstaging.WindowsStoreRunner
	var preparedTarget core.TargetLocator
	if session := c.State.Sessions.GetShared(sessionID); session != nil && session.Target != nil &&
		(!session.NoProjectMemory || (moveDestination != nil && moveDestination.V0 != nil && !moveDestination.V0.NoProjectMemory)) {
		decision := core.UnparkDecisionOf(session.State, false, nil)
		if _, already := decision.(core.UnparkDecisionAlreadyRunning); !already {
			if _, refused := decision.(core.UnparkDecisionRefuse); !refused {
				backend, _, err := c.workerPlacement(ctx, sessionID)
				if err != nil {
					return err
				}
				if windows, ok := targets.WindowsTargetOf(&backend); ok && !windows.Local() {
					if preparedWake == nil {
						return errors.New("Windows SSH parked worker was not prepared before admission")
					}
					seedRunner = preparedWake.Seed
					preparedTarget = session.Target
				}
			}
		}
	}
	_, err := store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (struct{}, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return struct{}{}, err
		}
		if preparedTarget != nil {
			if err := owner.VerifyTarget(preparedTarget); err != nil {
				return struct{}{}, err
			}
		}
		if expectedSubagent != nil {
			child := c.State.Subagents.ContainsKey(sessionID)
			if child != *expectedSubagent {
				if *expectedSubagent {
					return struct{}{}, fmt.Errorf("session %s is not a sub-agent", sessionID)
				}
				return struct{}{}, fmt.Errorf("session %s is a sub-agent", sessionID)
			}
			if !child {
				owns, known := c.State.OwnsEnvironment(sessionID)
				if !known || !owns {
					return struct{}{}, fmt.Errorf("session %s does not own its environment", sessionID)
				}
			}
		}
		session := c.State.Sessions.GetShared(sessionID)
		if session == nil {
			return struct{}{}, fmt.Errorf("unknown session %s", sessionID)
		}
		switch decision := core.UnparkDecisionOf(session.State, false, nil).(type) {
		case core.UnparkDecisionAlreadyRunning:
			return struct{}{}, nil
		case core.UnparkDecisionRefuse:
			return struct{}{}, fmt.Errorf("sub-agent %s is %s and cannot be started again", sessionID, decision.State.AsStr())
		case core.UnparkDecisionProbeLiveness, core.UnparkDecisionRetireDeadIntent, core.UnparkDecisionRefuseLiveBoot, core.UnparkDecisionBegin:
		}
		// Independently owned orchestrators also need their retained target
		// started after host reboot. Borrowers rely on their environment owner.
		ownsEnvironment, ownerKnown := c.State.OwnsEnvironment(sessionID)
		if ownerKnown && ownsEnvironment {
			availability, err := TargetAvailability(c, sessionID, executor)
			if err != nil {
				return struct{}{}, err
			}
			if availability != targets.TargetAvailabilityReachable {
				return struct{}{}, errors.New("parked session target is unavailable")
			}
		}
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if windows, ok := targets.WindowsTargetOf(&backend); ok && !windows.Local() {
			if preparedWake == nil {
				return struct{}{}, errors.New("Windows SSH parked worker was not prepared before admission")
			}
			if !reflect.DeepEqual(preparedWake.Backend, backend) {
				return struct{}{}, errors.New("parked child placement changed after Windows worker preparation")
			}
		} else if preparedWake != nil {
			return struct{}{}, errors.New("parked child placement changed after Windows worker preparation")
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if len(plan.Commands) == 0 {
			return struct{}{}, errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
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
		switch decision.(type) {
		case core.UnparkDecisionRetireDeadIntent:
			if session.Target == nil {
				return struct{}{}, errors.New("parked child has no target")
			}
			var candidate *workerstaging.PreparedWorkerBinary
			if preparedWake != nil {
				candidate = preparedWake.Candidate
			}
			if err := workerstaging.FenceDeadWorkerUsingCandidate(ctx, owner, executor, &backend, workerRoot, candidate); err != nil {
				return struct{}{}, err
			}
			if err := owner.SettleDeadRestart(ctx, session.Target); err != nil {
				return struct{}{}, err
			}
		case core.UnparkDecisionRefuseLiveBoot:
			return struct{}{}, errors.New("parked sub-agent still has a live worker boot")
		default:
		}
		// A top-level session may owe this notice to its next worker: it
		// records refused or uncertain daemon requests, not just a child wake.
		if c.State.Subagents.ContainsKey(sessionID) {
			if err := targets.OperationsFor(&backend, workerstaging.ControlWorker{}).RemoveWorkerRootFile(executor, workerRoot, core.DaemonReturnNoticeFile); err != nil {
				return struct{}{}, fmt.Errorf("remove stale daemon-return notice: %w", err)
			}
		}
		// Prepare using a local view of the chosen profile. The record
		// still names the source if staging fails or is interrupted.
		previousSession := *session
		staging := Controller{Config: c.Config, State: c.State}
		if moveDestination != nil {
			staging.State.Sessions.Insert(sessionID, *moveDestination.V0)
		}
		// Stage the current login even when the parked child kept its profile.
		staged, err := staging.prepareWorkerFilesFor(ctx, sessionID, &backend, workerRoot, executor,
			workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationRefreshProfileOnly, WindowsMemorySeedRunner: seedRunner}, workerstaging.LaunchHistoryStored{})
		if err != nil {
			return struct{}{}, fmt.Errorf("stage the current profile login for the parked sub-agent: %w", err)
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
		if preparedWake != nil {
			if preparedWake.Candidate != nil {
				if err := preparedWake.Candidate.InstallWithExecutor(owner, executor); err != nil {
					return struct{}{}, fmt.Errorf("%s: %w", restartFromParked.Replace, err)
				}
			}
		} else if err := workerstaging.RefreshInstalledWorkerBinary(executor, &backend, sessionID); err != nil {
			return struct{}{}, fmt.Errorf("%s: %w", restartFromParked.Replace, err)
		}
		if err := staging.prepareLaunchConfig(ctx, sessionID, &backend, &launch, executor); err != nil {
			return struct{}{}, err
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
			return struct{}{}, core.OperationCancelled("sub-agent wake cancelled")
		}
		if err := executor.EndResumableWork("subagent unpark launch"); err != nil {
			return struct{}{}, err
		}
		if session.Target == nil {
			return struct{}{}, errors.New("parked child has no target")
		}
		target := session.Target
		var destination *core.SessionRecord
		if moveDestination != nil {
			destination = moveDestination.V0
		}
		settings, err := workerstaging.EncodeWorkerLaunchSettings(&launch)
		if err != nil {
			return struct{}{}, err
		}
		stagedAws := staged.AwsProfile
		if c.State.Subagents.ContainsKey(sessionID) {
			err = owner.BeginUnpark(ctx, target, destination, &stagedAws)
		} else {
			err = owner.BeginSessionUnpark(ctx, target, destination, &stagedAws)
		}
		if err != nil {
			return struct{}{}, err
		}
		observed, observeErr := func() (sessionruntime.StandaloneSession, error) {
			if err := workerstaging.StartWorkerDurably(ctx, owner, target, executor, &backend, workerRoot, &c.Config.Github, settings); err != nil {
				return sessionruntime.StandaloneSession{}, explainProcessExhaustion(fmt.Errorf("%s: %w", restartFromParked.Start, err), &backend, sessionID)
			}
			// The active record and boot intent are durable. Handoff may cancel
			// this wait; the next daemon attaches to the same live worker.
			if err := executor.BeginResumableWork(); err != nil {
				return sessionruntime.StandaloneSession{}, err
			}
			return staging.observeStartedWorker(ctx, sessionID, executor, installedWorkerRestart{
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
		}()
		if observeErr != nil {
			return struct{}{}, c.settleFailedUnpark(ctx, owner, sessionID, observeErr, &staging, &previousSession, moveDestination, staged, executor, &backend, workerRoot)
		}
		// Rust keeps the observing connection until the closure ends.
		defer observed.Close()
		if err := store.ActivateWorkerRestart(ctx, sessionID, owner.BootID()); err != nil {
			return struct{}{}, err
		}
		active, err := store.LoadSessionRecord(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if active == nil {
			return struct{}{}, errors.New("activated sub-agent disappeared")
		}
		c.State.Sessions.Insert(sessionID, *active)
		return struct{}{}, nil
	})
	return err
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
			return nil, core.OperationCancelled("sub-agent wake cancelled")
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

// The wake failed after its intent became durable. Probe liveness first:
// after the worker releases its root lock its exit record is final. A failed
// connection alone cannot authorize a retry. Returns the error the wake
// ends with. Nested in `unpark_subagent_worker` in Rust (the
// `if let Err(error) = observed` block).
func (c *Controller) settleFailedUnpark(ctx context.Context, owner *store.WorkerPermit, sessionID string, observeErr error, staging *Controller, previousSession *core.SessionRecord, moveDestination *struct {
	V0 *core.SessionRecord
	V1 core.ParkedMoveLaunch
}, staged workerlaunch.StagedWorkerProfile, executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) error {
	probe, err := workerstaging.ProbeWorkerLiveness(executor, backend, sessionID, workerRoot)
	if err != nil {
		return fmt.Errorf("check whether the failed unpark worker exited: %w", err)
	}
	liveness := core.ChildParkLivenessFromProbe(int32(probe.Status), core.LossyUTF8(probe.Stdout))
	dead := liveness.IsDead()
	// The working-directory failure is written before the relay
	// opens. If the marker is already present while the worker is
	// still exiting, it is safe to settle without waiting for death.
	if dead && moveDestination != nil {
		parked := moveDestination.V1
		marker := fmt.Sprintf("parked-move:%s", parked.OperationID)
		started := fmt.Sprintf("parked-move-started:%s", parked.OperationID)
		receipts, probeErr := workerstaging.InspectWorkerReceipts(executor, backend, sessionID, workerRoot, []string{marker, started})
		switch {
		case probeErr != nil:
			slog.Warn("could not prove the failed parked Move boot left its journal uncommitted",
				"session_id", sessionID, "error", probeErr.Error())
			return observeErr
		case receipts[marker] || receipts[started]:
			return observeErr
		}
	}

	// A wake can only use the evidence written by its own launch.
	layout, layoutErr := workerstaging.SettledWorkerRootLayout(executor, backend, workerRoot, "")
	if layoutErr != nil {
		return fmt.Errorf("read the worker launch fence for evidence: %w", layoutErr)
	}
	var exit workerstaging.WorkerExitRecord
	var found bool
	var exitErr error
	if windows, ok := targets.WindowsTargetOf(backend); ok && !dead {
		// Windows probes do not inspect records while the root is held.
	} else if ok && !windows.Local() {
		var output core.CommandOutput
		output, exitErr = workerstaging.RunWindowsWorkerProbeWithLayout(executor, backend, workerRoot, "exit", layout, false)
		if exitErr == nil {
			var record *workerstaging.WorkerExitRecord
			record, exitErr = workerstaging.ReadWorkerExitRecord(output.Stdout)
			if record != nil {
				exit, found = *record, true
			}
		}
	} else {
		var record *workerstaging.WorkerExitRecord
		record, found, exitErr = readWorkerExitRecord(backend, sessionID, workerRoot, layout.ExitEvidence, executor)
		if record != nil {
			exit = *record
		}
	}
	var matchingExit *workerstaging.WorkerExitRecord
	if found && exitErr == nil {
		if !layout.RequireLaunchID {
			matchingExit = &exit
		} else {
			var launchID string
			launchID, exitErr = workerstaging.ExpectedWorkerLaunchID(executor, backend, workerRoot, sessionID)
			if exitErr == nil && wakeExitMatchesLaunch(&exit, launchID) {
				matchingExit = &exit
			}
		}
	}

	var missingDirectory *core.WorkerHarnessStartupFailure
	switch {
	case exitErr != nil:
		slog.Warn("could not read the failed wake's worker exit record", "session_id", sessionID, "error", exitErr.Error())
	case matchingExit != nil:
		failure := matchingExit.HarnessStartupFailure
		if failure != nil && failure.Kind != nil && *failure.Kind == core.WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable {
			missingDirectory = failure
		}
	}
	switch core.ChildParkWakeFailureOf(liveness, missingDirectory != nil && c.State.Subagents.ContainsKey(sessionID)) {
	case core.ChildParkWakeFailureMarkError:
		if err := workerstaging.FenceDeadWorker(ctx, owner, executor, backend, workerRoot); err != nil {
			return err
		}
		if err := store.FailSubagentUnpark(ctx, sessionID, owner.BootID(),
			store.SubagentUnparkFailureWorkingDirectoryUnavailable{Value: missingDirectory.Message}); err != nil {
			return err
		}
		return fmt.Errorf("%s: %w", core.FailedChildCloseGuidance, *missingDirectory)
	case core.ChildParkWakeFailureRollbackToParked:
		if err := workerstaging.FenceDeadWorker(ctx, owner, executor, backend, workerRoot); err != nil {
			return err
		}
		detail := observeErr.Error()
		var evidence *core.WakeFailure
		if staged.Login != nil && core.TextReportsAuthFailure(detail) {
			evidence = &core.WakeFailure{
				Kind:        core.WakeFailureAuthentication,
				ProfileID:   staging.State.Sessions.Index(sessionID).LastProfile,
				StagedLogin: staged.Login,
			}
		}
		var rollback *core.SessionRecord
		if moveDestination != nil {
			rollback = previousSession
		}
		failure := store.SubagentUnparkFailureRetryable{Detail: detail, Evidence: evidence}
		var err error
		if c.State.Subagents.ContainsKey(sessionID) {
			err = store.FailSubagentUnparkWithRollback(ctx, sessionID, owner.BootID(), failure, rollback)
		} else {
			err = store.FailSessionUnparkWithRollback(ctx, sessionID, owner.BootID(), failure, rollback)
		}
		if err != nil {
			return err
		}
		return errors.New(detail)
	case core.ChildParkWakeFailureLeaveForActor:
	}
	return observeErr
}

// wakeExitMatchesLaunch excludes evidence from earlier wake attempts.
func wakeExitMatchesLaunch(exit *workerstaging.WorkerExitRecord, launchID string) bool {
	return launchID != "" && exit.LaunchID == launchID
}

// TopLevelParkBusy describes why a top-level worker was left running.
type TopLevelParkBusy struct {
	Reason              string
	RetryAfterMs        *int64
	UnsupportedProtocol bool
}

// TopLevelParkOutcome describes the result of an idle top-level park attempt.
type TopLevelParkOutcome struct {
	Parked        bool
	AlreadyParked bool
	Skipped       bool
	Busy          *TopLevelParkBusy
}

// ParkIdleTopLevelWorker stops an idle environment owner behind a sealed cut.
func (c *Controller) ParkIdleTopLevelWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, minIdleMs int64, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (TopLevelParkOutcome, error) {
	return store.RunAdmitted(ctx, admission, sessionID, func(ctx context.Context) (TopLevelParkOutcome, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return TopLevelParkOutcome{}, err
		}
		if err := owner.VerifyCachedTarget(&c.State); err != nil {
			return TopLevelParkOutcome{}, err
		}
		session := c.State.Sessions.GetShared(sessionID)
		owns, known := c.State.OwnsEnvironment(sessionID)
		if session == nil || c.State.Subagents.ContainsKey(sessionID) || !known || !owns {
			return TopLevelParkOutcome{Skipped: true}, nil
		}
		if session.State == core.SessionStateParked {
			return TopLevelParkOutcome{AlreadyParked: true}, nil
		}
		if session.State != core.SessionStateRunning || session.Target == nil {
			return TopLevelParkOutcome{Skipped: true}, nil
		}
		backend, root, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return TopLevelParkOutcome{}, err
		}
		handle, err := manager.WaitForSession(ctx, sessionID, parkActorTimeout)
		if err != nil {
			return TopLevelParkOutcome{}, err
		}
		result, err := AcquireForIdleAutoPark(ctx, admission, handle, session.HarnessKind, minIdleMs)
		if err != nil {
			return TopLevelParkOutcome{}, err
		}
		if result.Lease == nil {
			return TopLevelParkOutcome{Busy: &TopLevelParkBusy{Reason: result.Reason, RetryAfterMs: result.RetryAfterMs, UnsupportedProtocol: result.UnsupportedProtocol}}, nil
		}
		lease := result.Lease
		defer dropIdleWorkspaceLease(lease)
		snapshot, err := lease.lease.ConnectionMut().Sync(ctx)
		if err != nil {
			return TopLevelParkOutcome{}, err
		}
		if err := validateCheckpointBarrierSnapshot(&snapshot, lease.commandID, &lease.readyCursor); err != nil {
			if CheckpointWasDeferred(err) {
				return TopLevelParkOutcome{Busy: &TopLevelParkBusy{Reason: err.Error()}}, nil
			}
			return TopLevelParkOutcome{}, err
		}
		if err := c.stopIdleSessionWorker(ctx, sessionID, session, &backend, root, executor, snapshot.Operational.Get(), nil, false); err != nil {
			return TopLevelParkOutcome{}, err
		}
		if !waitForManagerToDrop(ctx, manager, sessionID) {
			slog.Warn("the session manager still held the stopped session; releasing it anyway", "session_id", sessionID)
		}
		return TopLevelParkOutcome{Parked: true}, nil
	})
}

// stopIdleSessionWorker persists state owned by the stopped worker.
// The caller keeps the actor lease until the manager drops the stopped actor.
func (c *Controller) stopIdleSessionWorker(ctx context.Context, sessionID string, session *core.SessionRecord, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor, operational *core.RelayOperationalState, failure *string, child bool) error {
	if err := workerstaging.StopWorkerAfterTargetRecovery(ctx, executor, backend, sessionID, root); err != nil {
		return fmt.Errorf("stop the session worker: %w", err)
	}
	c.harvestParkedLogin(ctx, sessionID, session, backend, executor)
	record := *session
	record.State = core.SessionStateParked
	record.LastError = nil
	if failure != nil {
		record.State = core.SessionStateError
		cause := *failure
		record.LastError = &cause
	}
	record.UpdatedAt = now()
	if !child && failure == nil && operational != nil {
		if err := store.SeedMaterializedParkedState(sessionID, operational); err != nil {
			return fmt.Errorf("seed the stopped session's parked state: %w", err)
		}
	}
	// The journal owns the current native ID, including a conversation
	// started by /clear. Lifecycle saves intentionally do not own it.
	if operational.NativeSessionID != nil {
		id := *operational.NativeSessionID
		if err := store.AdoptNativeSessionID(sessionID, id); err != nil {
			return fmt.Errorf("record the stopped session's native session: %w", err)
		}
		record.NativeSessionID = &id
	}
	var err error
	if child && failure == nil {
		err = store.SaveParkedSubagentSession(&record, record.UpdatedAt)
	} else {
		err = store.SaveLifecycleSession(&record)
	}
	if err != nil {
		return fmt.Errorf("record the stopped session: %w", err)
	}
	return nil
}
