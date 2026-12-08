// Port of mj-controller/src/controller/resume/in_place.rs.

// Replacing only the harness of a session that keeps its environment.
//
// A move whose destination target, attached resources, and resource
// allocation are unchanged does not rebuild anything: the source is
// checkpointed and sealed but its target is kept (the record stays `Closing`
// with its target), and this module then takes the old harness out of that
// target and puts the new one in. The container or worker root, the
// workspace, untracked files, and any build caches survive.
// A compatible profile switch also keeps its executable and native home;
// only profile configuration and the relay continuation seed are replaced.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// What an in-place swap verified before it changes the record.
type inPlaceRestorePlan struct {
	verifiedArchive  verifiedResumeArchive
	transientArchive *checkpoint.TransientArchive
	mirrorMailbox    *struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}
	resumeNotices       []string
	profile             core.HarnessProfile
	nativeContinuity    bool
	retainNative        bool
	targetTemplate      core.TargetTemplate
	previousProfileRoot string
}

//sumtype:decl
type inPlaceRestoreMode interface{ isInPlaceRestoreMode() }

type inPlaceRestoreModeRestart struct{}

type inPlaceRestoreModeLegacyRecovery struct {
	restoreRepositories bool
}

func (inPlaceRestoreModeRestart) isInPlaceRestoreMode()        {}
func (inPlaceRestoreModeLegacyRecovery) isInPlaceRestoreMode() {}

// An in-place restore's failure, as the second result of the restore
// functions (Rust: the inner `Result` of `Result<Result<_, InPlaceRestartError>>`).
// The variants are errors, so a caller that only reports the failure can
// return them as they are; a caller that decides by variant type-switches.
//
//sumtype:decl
type InPlaceRestartError interface {
	error
	isInPlaceRestartError()
}

// The target was only read or probed; fallback can still destroy it.
type InPlaceRestartErrorPreflight struct {
	Value error
}

// A requested cancellation or daemon handoff stopped the operation.
type InPlaceRestartErrorCancelled struct {
	Value error
}

// The session record or worker root changed; keep the target for retry.
type InPlaceRestartErrorRestore struct {
	Value error
}

func (InPlaceRestartErrorPreflight) isInPlaceRestartError() {}
func (InPlaceRestartErrorCancelled) isInPlaceRestartError() {}
func (InPlaceRestartErrorRestore) isInPlaceRestartError()   {}

func (e InPlaceRestartErrorPreflight) Error() string { return InPlaceRestartErrorError(e) }
func (e InPlaceRestartErrorCancelled) Error() string { return InPlaceRestartErrorError(e) }
func (e InPlaceRestartErrorRestore) Error() string   { return InPlaceRestartErrorError(e) }

func (e InPlaceRestartErrorPreflight) Unwrap() error { return e.Value }
func (e InPlaceRestartErrorCancelled) Unwrap() error { return e.Value }
func (e InPlaceRestartErrorRestore) Unwrap() error   { return e.Value }

// Rust: `Debug::fmt` for `InPlaceRestartError`.
func InPlaceRestartErrorGoString(self InPlaceRestartError) string {
	switch e := self.(type) {
	case InPlaceRestartErrorPreflight:
		return "Preflight(" + core.AnyhowDebug(e.Value) + ")"
	case InPlaceRestartErrorCancelled:
		return "Cancelled(" + core.AnyhowDebug(e.Value) + ")"
	case InPlaceRestartErrorRestore:
		return "Restore(" + core.AnyhowDebug(e.Value) + ")"
	}
	panic("unknown InPlaceRestartError")
}

// Rust: `Display::fmt` for `InPlaceRestartError`.
func InPlaceRestartErrorError(self InPlaceRestartError) string {
	switch e := self.(type) {
	case InPlaceRestartErrorPreflight:
		return "in-place restart preflight failed: " + alternateErrorText(e.Value)
	case InPlaceRestartErrorCancelled:
		return "in-place restart cancelled: " + alternateErrorText(e.Value)
	case InPlaceRestartErrorRestore:
		return "in-place restart failed after restore began: " + alternateErrorText(e.Value)
	}
	panic("unknown InPlaceRestartError")
}

// Rust: `Error::source` for `InPlaceRestartError`.
func InPlaceRestartErrorUnwrap(self InPlaceRestartError) error {
	switch e := self.(type) {
	case InPlaceRestartErrorPreflight:
		return e.Value
	case InPlaceRestartErrorCancelled:
		return e.Value
	case InPlaceRestartErrorRestore:
		return e.Value
	}
	panic("unknown InPlaceRestartError")
}

// RestoreSessionInPlaceForRestart returns the restored projection, or the
// in-place failure as the second result, or a failure that is not an
// in-place verdict as the third (Rust: the nested `Result`).
func (c *Controller) RestoreSessionInPlaceForRestart(ctx context.Context, sessionID string, profileID string, targetTemplateID string, executor core.CommandExecutor) (core.MaterializedSession, error, error) {
	return c.restoreSessionInPlaceWithMode(ctx, sessionID, profileID, targetTemplateID, executor, inPlaceRestoreModeRestart{})
}

func (c *Controller) restoreLegacyContainer(ctx context.Context, sessionID string, restoreRepositories bool, executor core.CommandExecutor) error {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return errors.New("session missing")
	}
	record := *current
	_, restartErr, err := c.restoreSessionInPlaceWithMode(
		ctx,
		sessionID,
		record.LastProfile,
		record.TargetTemplateID,
		executor,
		inPlaceRestoreModeLegacyRecovery{restoreRepositories: restoreRepositories},
	)
	if err != nil {
		return err
	}
	return restartErr
}

func (c *Controller) restoreSessionInPlaceWithMode(ctx context.Context, sessionID string, profileID string, targetTemplateID string, executor core.CommandExecutor, mode inPlaceRestoreMode) (core.MaterializedSession, error, error) {
	type outcome struct {
		materialized core.MaterializedSession
		restartErr   error
	}
	result, err := store.Run(ctx, sessionID, "restore session in place", executor, func(ctx context.Context) (outcome, error) {
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return outcome{}, err
		}
		gate, _ := owner.Admission().GateAndSession()
		slot := gate.ProjectMemorySyncSlot(sessionID)
		syncExclusion, err := slot.Checkpoint(ctx)
		if err != nil {
			return outcome{}, err
		}
		defer syncExclusion.Release()
		if err := func() error {
			owner, err := store.Require(ctx, sessionID)
			if err != nil {
				return err
			}
			return owner.VerifyCachedTarget(&c.State)
		}(); err != nil {
			return outcome{restartErr: InPlaceRestartErrorPreflight{Value: err}}, nil
		}
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return outcome{}, fmt.Errorf("unknown session %s", sessionID)
		}
		previous := *current
		checkout, err := c.State.Checkout(sessionID)
		if err != nil {
			return outcome{}, err
		}
		var previousProjectDirectory *string
		if directory, ok := checkout.ProjectDirectory(); ok {
			previousProjectDirectory = &directory
		}
		retainedState := previous.State == core.SessionStateClosing ||
			previous.State == core.SessionStateError ||
			previous.State == core.SessionStateStopped ||
			previous.State == core.SessionStateProvisioning
		if !retainedState || previous.Target == nil {
			err := fmt.Errorf("session %s is not ready for an in-place harness replacement", sessionID)
			return outcome{restartErr: InPlaceRestartErrorPreflight{Value: err}}, nil
		}
		// From here the environment belongs to this swap. Every failure,
		// before or after the record transition below, stops only the worker
		// and leaves the record `Error` with the environment retained, so no
		// failure can leave the session suspending without an owner.
		plan, err := c.planInPlaceRestore(&previous, profileID, targetTemplateID, executor, mode, syncExclusion)
		if err != nil {
			return outcome{restartErr: InPlaceRestartErrorPreflight{Value: err}}, nil
		}
		if plan.transientArchive != nil {
			defer func() {
				if err := plan.transientArchive.Close(); err != nil {
					slog.Warn("could not remove the transient mirror archive", "session_id", sessionID, "error", err.Error())
				}
			}()
		}
		verifiedArchive := plan.verifiedArchive
		canonicalSession := verifiedArchive.CanonicalSession
		includeInPlaceSubagents := false
		// Restart follows ordinary same-harness resume semantics.
		discardQueuedPrompts, replayQueue := false, true
		contextBytes := mjimport.ProfileHandoffBytes(&plan.profile)
		var utilityConfig *core.Config
		if !plan.nativeContinuity {
			config := c.Config
			utilityConfig = &config
		}
		var nativePrior *mjimport.PriorCompaction
		if utilityConfig != nil {
			prior, found, err := nativePriorWhileCancellable(ctx, sessionID, &verifiedArchive, executor)
			if err != nil {
				return outcome{}, err
			}
			if found {
				nativePrior = &prior
			}
		}
		var storedFrontier *struct {
			V0 uint64
			V1 string
		}
		if ordinal, digest, found, err := store.MaterializedEventFrontier(sessionID); err != nil {
			slog.Warn("could not read the stored projection frontier; rebuilding it from the archive",
				"session_id", sessionID, "error", alternateErrorText(err))
		} else if found {
			storedFrontier = &struct {
				V0 uint64
				V1 string
			}{ordinal, digest}
		}
		var projectionBuild *core.JoinHandle[sessionruntime.Result[core.MaterializedSession]]
		if projectionRebuildRequired(storedFrontier, canonicalSession.EventFrontier, canonicalSession.EventFrontierDigest) {
			projectionBuild = core.SpawnBlocking(func() sessionruntime.Result[core.MaterializedSession] {
				materialized, err := transcript.MaterializedSessionFromCanonical(sessionID, canonicalSession)
				return sessionruntime.Result[core.MaterializedSession]{Value: materialized, Err: err}
			})
		}

		if executor.CancellationRequested() {
			return outcome{restartErr: InPlaceRestartErrorCancelled{Value: errors.New("restart cancelled before the worker reset")}}, nil
		}

		// Pending re-offers are safe if the restore later fails: workers dedupe keys.
		if plan.mirrorMailbox != nil {
			if err := store.ReofferMirrorMailboxEvents(sessionID, &plan.mirrorMailbox.V0, plan.mirrorMailbox.V1); err != nil {
				return outcome{}, err
			}
		}

		// One record transition, and the crash boundary of the whole swap:
		// before it, recovery finishes the interrupted close; after it,
		// recovery stops the partial worker and records a retryable error. The
		// target stays on the record because the environment is being kept.
		{
			record := c.State.Sessions.GetMut(sessionID)
			record.HarnessKind = plan.profile.Kind
			record.LastProfile = profileID
			// Another bare target on the same machine is the same environment;
			// the record only names it differently afterwards.
			record.TargetTemplateID = targetTemplateID
			var runtime core.TargetRuntimeSettings
			if record.TargetRuntime != nil {
				runtime = *record.TargetRuntime
			} else {
				runtime = core.TargetRuntimeSettingsFromTemplateWithGuardian(plan.targetTemplate, c.Config.Guardian)
			}
			if record.TargetRuntime != nil {
				runtime.ToolCache = record.TargetRuntime.ToolCache
				runtime.ContainerSettings = record.TargetRuntime.ContainerSettings
			} else {
				runtime.ToolCache = nil
				runtime.ContainerSettings = nil
			}
			record.TargetRuntime = &runtime
			if machineID, ok := c.Config.TemplateMachineID(targetTemplateID); ok {
				record.MachineID = &machineID
			} else {
				record.MachineID = nil
			}
			record.NativeSessionID = nil
			if native, ok := verifiedArchive.nativeSessionToLoad(plan.nativeContinuity); ok {
				record.NativeSessionID = &native
			}
			record.State = core.SessionStateProvisioning
			record.UpdatedAt = now()
			record.LastError = nil
		}
		if err := store.SaveResumedSession(c.State.Sessions.GetShared(sessionID), nil); err != nil {
			return outcome{}, err
		}

		materialized, err := func() (core.MaterializedSession, error) {
			// A cross-harness swap has no provisioning to overlap with, so the
			// handoff is compacted here, before the target is touched. It
			// watches the executor for cancellation itself.
			var utilityHandoff *string
			if utilityConfig != nil {
				handoff, err := utilityHandoffWhileCancellable(
					ctx,
					sessionID,
					utilityConfig,
					canonicalSession,
					nativePrior,
					contextBytes,
					executor,
					context.Background(),
				)
				if err != nil {
					return core.MaterializedSession{}, fmt.Errorf("prepare the cross-harness handoff: %w", err)
				}
				utilityHandoff = &handoff
			}
			restoreRepositories := false
			if legacy, ok := mode.(inPlaceRestoreModeLegacyRecovery); ok {
				restoreRepositories = legacy.restoreRepositories
			}
			var workerRootReset workerRootReset = workerRootResetInPlace{
				previousProfileRoot: plan.previousProfileRoot,
				retainNative:        plan.retainNative,
			}
			if _, legacy := mode.(inPlaceRestoreModeLegacyRecovery); legacy {
				workerRootReset = workerRootResetFreshTarget{}
			}
			// The reset that empties the target of the old harness runs inside
			// `restore_into_target`, immediately before the new worker binary
			// is installed. Retain worker ownership across the whole call so no
			// background recovery can act on the worker while it has neither
			// harness installed.
			return c.restoreIntoTarget(
				ctx,
				sessionID,
				syncExclusion,
				restoreIntoTarget{
					Profile:                   &plan.profile,
					Archive:                   &verifiedArchive,
					RestoredArchive:           verifiedArchive.ArchivePath,
					ResumedProjectDirectory:   previousProjectDirectory,
					ResumedContainerWorkspace: previous.ContainerWorkspace,
					// The repositories are already in the workspace, untouched
					// by the swap; only the harness state is restored.
					RestoreRepositories:  restoreRepositories,
					NativeContinuity:     plan.nativeContinuity,
					DiscardQueuedPrompts: discardQueuedPrompts,
					ReplayQueue:          replayQueue,
					QueuePolicyOverride:  QueuePolicyImport,
					MoveTransfer:         nil,
					UtilityHandoff:       utilityHandoff,
					ProjectionBuild:      projectionBuild,
					ResumeNotices:        plan.resumeNotices,
					// Refresh the retained-child roster immediately before prompt context and
					// the conversation notice are installed.
					IncludeInPlaceSubagents: includeInPlaceSubagents,
					// EC2-only, and in-place eligibility requires unchanged
					// attached resources, so they are already on the instance.
					InstallAttachedResources: false,
					WorkerRootReset:          workerRootReset,
					RetireAfterReady:         nil,
				},
				executor,
			)
		}()
		if err != nil {
			if executor.ShutdownInterrupted() {
				phase, phaseErr := store.WorkerRestartPhaseOf(sessionID)
				if phaseErr != nil {
					return outcome{}, phaseErr
				}
				if phase != nil && *phase == store.WorkerRestartPhaseAwaitingReadiness {
					// The new daemon observes this boot; it must not stop
					// accepted work or replay the older archive over it.
					return outcome{restartErr: InPlaceRestartErrorCancelled{Value: err}}, nil
				}
			}
			// Put back whatever this swap wrote to the durable projection,
			// including the failed worker's own lines.
			restoreProjectionAfterFailedResume(sessionID, canonicalSession, discardQueuedPrompts)
			retained, retainErr := c.retainFailedInPlaceRestart(ctx, sessionID, &previous, err)
			if retainErr != nil {
				return outcome{}, retainErr
			}
			return outcome{restartErr: InPlaceRestartErrorRestore{Value: retained}}, nil
		}
		return outcome{materialized: materialized}, nil
	})
	if err != nil {
		return core.MaterializedSession{}, nil, err
	}
	return result.materialized, result.restartErr, nil
}

// Everything an in-place swap checks before it changes the record. It
// reads the target but changes nothing on it.
func (c *Controller) planInPlaceRestore(previous *core.SessionRecord, profileID string, targetTemplateID string, executor core.CommandExecutor, mode inPlaceRestoreMode, syncExclusion *core.ProjectMemorySyncGuard) (plan inPlaceRestorePlan, err error) {
	sessionID := previous.ID
	if previous.Target == nil {
		return inPlaceRestorePlan{}, errors.New("an in-place harness replacement has no target to replace it in")
	}
	locator := previous.Target
	_, isRestart := mode.(inPlaceRestoreModeRestart)
	legacy, isLegacy := mode.(inPlaceRestoreModeLegacyRecovery)
	var restartIntent *store.SessionRestartIntent
	if isRestart {
		restartIntent, err = store.LoadSessionRestart(sessionID)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
	}
	// A transient archive made below is removed when planning fails; on
	// success the caller owns it (Rust: it drops with the plan).
	var transientArchive *checkpoint.TransientArchive
	defer func() {
		if err != nil && transientArchive != nil {
			if closeErr := transientArchive.Close(); closeErr != nil {
				slog.Warn("could not remove the transient mirror archive", "session_id", sessionID, "error", closeErr.Error())
			}
		}
	}()
	var mirrorMailbox *struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}
	var handoff *core.CheckpointMetadata
	if restartIntent != nil {
		if restartIntent.Handoff != nil {
			handoff = restartIntent.Handoff
		} else if checkpointRecord := previous.Checkpoint; checkpointRecord != nil &&
			restartIntent.CheckpointSHA256 != nil && *restartIntent.CheckpointSHA256 == checkpointRecord.Sha256 {
			handoff = checkpointRecord
		}
	}
	var pinnedGeneration *int64
	if handoff == nil {
		intent, err := store.LoadSuspendGeneration(sessionID)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		if intent != nil {
			generation := intent.Generation
			pinnedGeneration = &generation
		}
	}
	var selection *restoreSelection
	if handoff == nil {
		selected, err := selectRestoreSource(previous, &c.Config, restoreScopeFullRestore, pinnedGeneration)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		selection = &selected
	}
	var source restoreSource
	if handoff != nil {
		source = restoreSourceLegacyArchive{value: *handoff}
	} else {
		source = selection.Source
	}
	if _, none := source.(restoreSourceNone); none && selection != nil && len(selection.Failures) != 0 {
		return inPlaceRestorePlan{}, fmt.Errorf("no recovery copy verifies: %s", strings.Join(selection.Failures, "; "))
	}
	var verifiedArchive verifiedResumeArchive
	switch source := source.(type) {
	case restoreSourceLegacyArchive:
		var taken *verifiedResumeArchive
		if selection != nil {
			taken, selection.Archive = selection.Archive, nil
		}
		if taken != nil {
			verifiedArchive = *taken
		} else {
			verifiedArchive, err = verifyResumeCheckpoint(sessionID, &source.value)
			if err != nil {
				return inPlaceRestorePlan{}, err
			}
		}
	case restoreSourceMirror:
		if !isRestart {
			if selection == nil || selection.Mirror == nil {
				return inPlaceRestorePlan{}, errors.New("selected mirror was not verified")
			}
			if err := validateMirrorRestoreLocation(previous, &c.Config, targetTemplateID, selection.Mirror.Manifest(), executor); err != nil {
				return inPlaceRestorePlan{}, err
			}
		}
		if selection == nil {
			return inPlaceRestorePlan{}, errors.New("selected mirror was not verified")
		}
		prepared, err := c.prepareMirrorArchive(previous, selection, false, nil, syncExclusion)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		archive := prepared.Archive
		transientArchive = &archive
		metadata := core.CheckpointMetadata{
			ArchivePath:   archive.Path,
			Sha256:        archive.Sha256,
			CreatedAt:     source.value.PublishedAt,
			EventFrontier: prepared.Frontier,
		}
		verified, err := verifyResumeCheckpoint(sessionID, &metadata)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		mirrorMailbox = &struct {
			V0 core.CanonicalMailbox
			V1 uint64
		}{prepared.Mailbox, prepared.WorkerFieldsOrdinal}
		verifiedArchive = verified
	case restoreSourceNone:
		return inPlaceRestorePlan{}, errors.New("session has no checkpoint")
	}
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return inPlaceRestorePlan{}, err
	}
	targetTemplate, ok := c.Config.Targets[targetTemplateID]
	if !ok {
		return inPlaceRestorePlan{}, fmt.Errorf("unknown target template %s", core.RustDebugString(targetTemplateID))
	}
	if err := c.validateMuseResumeDestination(previous, profile.Kind, targetTemplateID); err != nil {
		return inPlaceRestorePlan{}, err
	}
	if profile.Kind == core.HarnessKindMuse && len(core.AppliedContainerSettingsOf(previous).AdditionalMounts) != 0 {
		return inPlaceRestorePlan{}, fmt.Errorf("%s ACP supports one workspace root; attached directories are unsupported", profile.Kind.DisplayName())
	}
	nativeContinuity, err := c.Config.NativeContinuity(
		verifiedArchive.Manifest.Session.HarnessKind,
		verifiedArchive.Manifest.Session.ProfileID,
		profileID,
	)
	if err != nil {
		return inPlaceRestorePlan{}, err
	}
	// A failed/older swap may already have removed native files. Explicit
	// recovery reconstructs them; a freshly sealed source still owns them.
	retainNative := isRestart &&
		pinnedGeneration == nil &&
		nativeContinuity &&
		previous.State == core.SessionStateClosing &&
		workerlaunch.SessionHasAStagedHomeOnTarget(previous, &c.Config, executor)
	if !retainNative {
		workerTarget, err := SessionTarget(&c.Config, previous.BundleID, targetTemplateID, executor)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		if err := workerstaging.PreflightWorkerBinary(workerTarget, executor); err != nil {
			return inPlaceRestorePlan{}, err
		}
	}
	// The directory the *source* profile owns inside the target. It is
	// read from the record's own profile, before the record names the
	// destination one.
	backend, err := targets.BackendLocator(locator, previous, &c.Config)
	if err != nil {
		return inPlaceRestorePlan{}, err
	}
	workerRoot, err := core.WorkerRoot(&backend, sessionID)
	if err != nil {
		return inPlaceRestorePlan{}, err
	}
	if !isLegacy {
		command, err := core.CommandOnLocator(core.SshTrafficClassControl, &backend, sessionID,
			[]string{"test", "-d", workerRoot}, "verify retained worker root")
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return inPlaceRestorePlan{}, err
		}
	}
	restoreRepositories := isLegacy && legacy.restoreRepositories
	if !restoreRepositories {
		checkout, err := c.State.Checkout(sessionID)
		if err != nil {
			return inPlaceRestorePlan{}, err
		}
		switch checkout := checkout.(type) {
		case core.CheckoutManagedWorktree:
			exists, err := managedWorktreeCheckoutExists(executor, checkout.Worktree)
			if err != nil {
				return inPlaceRestorePlan{}, err
			}
			if !exists {
				return inPlaceRestorePlan{}, errors.New("retained checkout is missing; refusing to recreate it")
			}
		case core.CheckoutAttached:
			if err := c.validateExistingProjectDirectory(previous, targetTemplateID, checkout.Path, executor); err != nil {
				return inPlaceRestorePlan{}, err
			}
		case core.CheckoutBorrowed:
			if path, ok := checkout.ProjectDirectory(); ok {
				if err := c.validateExistingProjectDirectory(previous, targetTemplateID, path, executor); err != nil {
					return inPlaceRestorePlan{}, err
				}
			}
		case core.CheckoutManagedWorkspace:
		}
	}
	sourceProfile, ok := c.Config.Profiles[previous.LastProfile]
	if !ok {
		return inPlaceRestorePlan{}, fmt.Errorf("session profile %s is missing; it names the profile home to remove", core.RustDebugString(previous.LastProfile))
	}
	previousProfileRoot := targets.RemovableProfileRoot(&backend, sessionID, &sourceProfile)
	resumeNotices := []string{}
	if selection != nil && restoreRepositories && len(selection.MissingRepositories) != 0 {
		resumeNotices = []string{fmt.Sprintf(
			"The recovery copy did not restore these repositories: %s.",
			strings.Join(selection.MissingRepositories, ", "),
		)}
	}
	return inPlaceRestorePlan{
		verifiedArchive:     verifiedArchive,
		transientArchive:    transientArchive,
		mirrorMailbox:       mirrorMailbox,
		resumeNotices:       resumeNotices,
		profile:             profile,
		nativeContinuity:    nativeContinuity,
		retainNative:        retainNative,
		targetTemplate:      targetTemplate,
		previousProfileRoot: previousProfileRoot,
	}, nil
}

// The Move owns this environment; cleanup may stop its worker, never retire
// its checkout or destroy the container. Error keeps ordinary recovery out.
func (c *Controller) retainFailedInPlaceMove(ctx context.Context, sessionID string, previous *core.SessionRecord, errorArg error) (error, error) {
	return c.retainFailedInPlaceMoveWithPersist(ctx, sessionID, previous, errorArg, func(record *core.SessionRecord) error {
		return store.SaveResumedSession(record, nil)
	})
}

func (c *Controller) retainFailedInPlaceMoveWithPersist(ctx context.Context, sessionID string, previous *core.SessionRecord, errorArg error, persist func(*core.SessionRecord) error) (error, error) {
	return c.retainFailedInPlaceRestore(ctx, sessionID, previous, errorArg, "Move", persist)
}

func (c *Controller) retainFailedInPlaceRestart(ctx context.Context, sessionID string, previous *core.SessionRecord, errorArg error) (error, error) {
	return c.retainFailedInPlaceRestore(ctx, sessionID, previous, errorArg, "Restart", func(record *core.SessionRecord) error {
		return store.SaveResumedSession(record, nil)
	})
}

func (c *Controller) retainFailedInPlaceRestore(ctx context.Context, sessionID string, previous *core.SessionRecord, errorArg error, owner string, persist func(*core.SessionRecord) error) (error, error) {
	return store.RunBlocking(ctx, sessionID, "retain failed in-place restore", core.ProcessExecutor{}, func(ctx context.Context) (error, error) {
		current := c.State.Sessions.GetShared(sessionID)
		if current == nil {
			return nil, errors.New("session missing")
		}
		if current.Target == nil || !reflect.DeepEqual(current.Target, previous.Target) {
			return nil, fmt.Errorf("retained %s target changed; refusing cleanup", owner)
		}
		backend, err := targets.BackendLocator(current.Target, current, &c.Config)
		if err != nil {
			return nil, err
		}
		// The plan stages the current worker first, outside the stop's
		// timeout.
		var cleanup error
		plan, err := targets.StopWorkerPlan(&backend, sessionID, "stop failed in-place worker while retaining its environment")
		if err != nil {
			cleanup = err
		} else {
			_, cleanup = plan.Execute(core.CancellableProcessExecutorWithTimeout(15*time.Second), workerstaging.ControlWorker{})
		}
		retained := *previous
		latest, err := store.LoadSessionRecord(sessionID)
		if err != nil {
			return nil, err
		}
		if latest == nil {
			return nil, errors.New("retained session disappeared")
		}
		retained.ResourceAllocation = latest.ResourceAllocation
		retained.AdditionalMounts = latest.AdditionalMounts
		retained.State = core.SessionStateError
		retained.UpdatedAt = now()
		lastError := fmt.Sprintf("%s; environment retained for %s retry", alternateErrorText(errorArg), owner)
		if cleanup != nil {
			lastError = fmt.Sprintf("%s; stopping retained worker failed: %s", alternateErrorText(errorArg), alternateErrorText(cleanup))
		}
		retained.LastError = &lastError
		if err := persist(&retained); err != nil {
			return nil, err
		}
		c.State.Sessions.Insert(sessionID, retained)
		if cleanup != nil {
			return nil, fmt.Errorf("stop retained worker before retry: %w", cleanup)
		}
		return errorArg, nil
	})
}
