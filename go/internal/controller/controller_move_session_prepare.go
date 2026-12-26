// Port of mj-controller/src/controller/move_session.rs: Move preparation and acceptance.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Limits are the destination host's latest totals when a reading is
// available, so a destination-default size is clamped exactly as a new
// launch on that target is; nil leaves it unclamped.
func (c *Controller) PrepareMoveSessionControlled(ctx context.Context, catalog *profilecatalog.ProfileCatalog, selection core.MoveSelection, executor core.CommandExecutor, limits *core.HostContainerSize) (core.MovePreparation, error) {
	none := core.MovePreparation{}
	if err := c.EnsureSupportedOnWindowsTarget(selection.SessionID, selection.TargetTemplateID, "move"); err != nil {
		return none, err
	}
	source := c.State.Sessions.GetShared(selection.SessionID)
	if source == nil {
		return none, errors.New("unknown session")
	}
	isSubagent := c.State.Subagents.ContainsKey(source.ID)
	var subagentRecord *core.SubagentRecord
	if isSubagent {
		record, err := store.LoadSubagent(source.ID)
		if err != nil {
			return none, err
		}
		subagentRecord = record
	}
	previous, err := store.LoadMoveOperation(source.ID)
	if err != nil {
		return none, err
	}
	if selection.InheritWorkerChoices {
		selection.InheritWorkerChoices = false
		if !selection.Subagents.UsesMjolnir() || selection.Subagents.Straightforward != nil || selection.Subagents.Subtle != nil {
			return none, core.RefusalPreconditionf("To keep worker choices, select Mjolnir delegation and omit worker model overrides.")
		}
		base := source.Subagents
		if previous != nil && !core.MoveNeedsFreshCapture(previous, source) &&
			(previous.HoldsRetryState() || previous.OffersRetry()) && previous.Selection.Subagents != nil {
			base = previous.Selection.Subagents
		}
		if base.UsesMjolnir() {
			policy := *prepareClonePolicy(base)
			policy.Straightforward = prepareCloneChoice(base.Straightforward)
			policy.Subtle = prepareCloneChoice(base.Subtle)
			if selection.Subagents.Orchestrators {
				policy.Orchestrators = true
				policy.NoWorkers = false
			}
			// An explicit CLI oracle override re-enables the advisor.
			if selection.OracleChoice != nil {
				policy.NoOracle = false
			}
			selection.Subagents = &policy
		}
	}
	// The sealed selection owns retry defaults. Reconstructing them from
	// the source can change the destination or lose an explicit policy.
	if previous != nil && previous.HoldsRetryState() {
		retained := previous
		if selection.ProfileID == nil {
			selection.ProfileID = prepareCloneString(retained.Selection.ProfileID)
		}
		if selection.TargetTemplateID == nil {
			selection.TargetTemplateID = prepareCloneString(retained.Selection.TargetTemplateID)
		}
		if selection.Subagents == nil {
			selection.Subagents = prepareClonePolicy(retained.Selection.Subagents)
		}
		if selection.OracleChoice == nil {
			selection.OracleChoice = prepareCloneChoice(retained.Selection.OracleChoice)
		}
		if retained.Selection.OracleChoice == nil && prepareChoiceEqual(selection.OracleChoice, source.OracleChoice) {
			selection.OracleChoice = nil
		}
		// Legacy selections omitted an unchanged policy. A viewer may
		// send that same effective policy explicitly; it changes nothing.
		if retained.Selection.Subagents == nil && selection.Subagents != nil &&
			preparePolicyEqual(*selection.Subagents, prepareUnwrapOrDefaultPolicy(source.Subagents)) {
			selection.Subagents = nil
		}
	}
	if previous != nil && core.MoveNeedsFreshCapture(previous, source) {
		previous = nil
	}
	if previous != nil {
		generation, err := store.LoadSuspendGeneration(source.ID)
		if err != nil {
			return none, err
		}
		if core.MoveAwaitsSourceStopReconciliation(
			previous.InPlace,
			previous.Phase,
			previous.QueueAdmissionStarted,
			source.State,
			previous.RecoverySession != nil,
			previous.CheckpointRetained(),
			generation != nil,
		) {
			return none, errors.New("Move source stop is still being reconciled; wait for recovery or cancel the Move")
		}
	}
	// A Move must change something about the environment. A size alone is
	// a change: it resizes the destination container on the target the
	// session already names.
	if !(selection.ProfileID != nil ||
		selection.TargetTemplateID != nil ||
		selection.ResourceAllocation != nil ||
		selection.AdditionalMounts != nil ||
		selection.ClearResourceAllocation) {
		return none, errors.New("move requires a target, a profile, or container settings")
	}
	if previous != nil && previous.PreparedDestination != nil {
		if _, pending := previous.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending); pending {
			return none, errors.New("EC2 destination cleanup is pending; source retained. Automatic cleanup will retry before another Move")
		}
	}

	if previous != nil &&
		previous.HoldsSourceEnvironment() &&
		!previous.RetryRetained() &&
		!source.LifecycleGenerationPinned {
		return none, fmt.Errorf("this Move cannot be retried. %s", missingMoveCheckpointRecovery(&c.State, source.ID).English())
	}
	retry := previous != nil &&
		(previous.RetryRetained() || (!previous.IsResolved() && source.LifecycleGenerationPinned))
	if !((source.State == core.SessionStateRunning || source.State == core.SessionStateDisconnected) ||
		source.State == core.SessionStateParked ||
		retry) {
		return none, fmt.Errorf("only active sessions can move; run `mj resume` (or POST /api/v1/sessions/%s/resume) for a stopped or lost session", source.ID)
	}
	if selection.ProfileID == nil {
		profile := source.LastProfile
		selection.ProfileID = &profile
	}
	if selection.TargetTemplateID == nil {
		target := source.TargetTemplateID
		selection.TargetTemplateID = &target
	}
	if selection.ClearResourceAllocation && selection.ResourceAllocation != nil {
		return none, errors.New("select resource allocation or explicitly clear it, not both")
	}
	if previous != nil && previous.HoldsRetryState() {
		retained := previous
		// An in-place Move transfers no files, so its file selection is
		// not part of what a retry has to repeat. Every surface (the web
		// retry has no large-transfer flag at all) retries it the same way.
		if retained.InPlace {
			selection.SkipKeepPaths = slices.Clone(retained.Selection.SkipKeepPaths)
		}
		// A field the request omits means the one the Move was sealed
		// with, so a surface that cannot express it (the CLI has no flag
		// for attached directories) can still retry a Move another
		// surface sealed. Only the destination's delegation policy can
		// change on a failed pre-destination retry.
		sealed := &retained.Selection
		// Consent can be an answer to a question, which the repeated command
		// line does not carry.
		selection.Consent.DiscardUntracked = selection.Consent.DiscardUntracked || sealed.Consent.DiscardUntracked
		selection.Consent.AbortOperations = selection.Consent.AbortOperations || sealed.Consent.AbortOperations
		if selection.AdditionalMounts == nil {
			selection.AdditionalMounts = prepareCloneMounts(sealed.AdditionalMounts)
		}
		// The accepted preparation is the sealed record of this decision,
		// so a retry compares against what the Move decided rather than
		// against host state other sessions keep changing.
		reconcileRetryResourceSelection(
			sealed,
			retained.AcceptedPreparation != nil && retained.AcceptedPreparation.SizedByDestinationDefault,
			&selection,
		)
		if selection.Subagents == nil {
			selection.Subagents = prepareClonePolicy(sealed.Subagents)
		}
		if selection.OracleChoice == nil {
			selection.OracleChoice = prepareCloneChoice(sealed.OracleChoice)
		}
		if !core.MatchesMoveRetrySelection(retained, &selection) {
			return none, errors.New(sealedSelectionDifference(&retained.Selection, &selection))
		}
		if !(!retained.InPlace ||
			(retained.SourceTarget != nil && reflect.DeepEqual(source.Target, retained.SourceTarget))) {
			return none, errors.New("retained Move target is missing or changed; refusing to recreate it")
		}
	}
	// Owned, because the resource decision below rewrites the selection
	// they name and every later step still reads both identifiers.
	profileID := *selection.ProfileID
	targetID := *selection.TargetTemplateID
	yoloTarget := false
	if template, ok := c.Config.Targets[targetID]; ok {
		yoloTarget = template.IsYolo()
	}
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return none, err
	}
	checkout, err := c.State.Checkout(source.ID)
	if err != nil {
		return none, err
	}
	eligibility := core.MoveProfileEligibility(source, checkout, &c.Config, subagentRecord != nil && subagentRecord.Kind == core.SubagentKindReviewer)
	if eligibility.Rejection(profile.Kind) == core.MoveProfileReviewerHarness {
		return none, core.RefusalPreconditionf("reviewer sessions cannot move to a different harness")
	}
	nonOrchestrator := isSubagent && !(subagentRecord != nil && subagentRecord.Orchestrator)
	if nonOrchestrator {
		sourcePolicy := prepareUnwrapOrDefaultPolicy(source.Subagents)
		unchanged := (selection.Subagents == nil || preparePolicyEqual(*selection.Subagents, sourcePolicy)) &&
			(selection.OracleChoice == nil || (source.OracleChoice != nil && reflect.DeepEqual(*selection.OracleChoice, *source.OracleChoice)))
		if !unchanged {
			return none, core.RefusalPreconditionf("sub-agent sessions cannot change delegation or oracle settings")
		}
		selection.Subagents = nil
		selection.OracleChoice = nil
	}
	policy := moveSubagentPolicy(source, &selection)
	// A retry can still own the queue after releasing the source. Keep its
	// accepted oracle even if the model has since left the catalog.
	sealed := previous != nil && (previous.HoldsRetryState() || previous.OffersRetry()) &&
		core.MoveSelectionEqual(&previous.Selection, &selection)
	admissionPolicy := policy.ForLaunch(profile.Kind, subagentRecord)
	var oracleChoice *core.SubagentChoice
	checkOverrides := false
	if !sealed {
		oracleChoice = source.OracleChoice
		if selection.OracleChoice != nil {
			oracleChoice = selection.OracleChoice
		}
		// An explicit request must work as given, even on harnesses that
		// would silently launch a stored Mjolnir policy as native.
		if selection.Subagents != nil || selection.OracleChoice != nil {
			checkOverrides = selection.OracleChoice != nil || !preparePolicyEqual(policy, admissionPolicy)
			admissionPolicy = policy
		}
	}
	// An unchanged delegation policy on the same target mode has already
	// been admitted. Changing credentials for the same harness does not
	// change its eligible models, but a YOLO destination reads a different
	// set of choices and must be checked.
	sourceYolo := source.IsYoloTarget(&c.Config)
	if !nonOrchestrator &&
		(profile.Kind != source.HarnessKind ||
			!preparePolicyEqual(policy, prepareUnwrapOrDefaultPolicy(source.Subagents)) ||
			checkOverrides ||
			yoloTarget != sourceYolo ||
			(previous != nil && previous.HoldsSourceEnvironment() && !sealed)) {
		if err := profilecatalog.ValidateSessionSubagentPolicy(ctx, catalog, &c.Config, profileID, &admissionPolicy, oracleChoice); err != nil {
			return none, err
		}
	}
	if _, ok := c.Config.Targets[targetID]; !ok {
		return none, errors.New("unknown destination target")
	}
	target, err := c.Config.EnsureTargetEnabled(targetID)
	if err != nil {
		return none, err
	}
	if eligibility.Rejection(profile.Kind) == core.MoveProfileMuseWorkspace {
		return none, fmt.Errorf("%s ACP supports one workspace root; use a single-repository bundle", profile.Kind.DisplayName())
	}
	if _, err := client.ResumeCompatibilityWithCheckout(source, checkout, &c.Config, targetID); err != nil {
		return none, err
	}
	inheritedSize := source.ResourceAllocation
	if selection.ClearResourceAllocation {
		inheritedSize = nil
	}
	size, mounts, dropped := destinationSettings(
		target,
		inheritedSize,
		source.AdditionalMounts,
		selection.ResourceAllocation,
		selection.AdditionalMounts,
	)
	if dropped.any() {
		if size == nil {
			selection.ClearResourceAllocation = true
		}
		selection.AdditionalMounts = &mounts
	}
	// The environment decision and the destination size are one decision,
	// so one function makes both and the sealed selection is what it
	// decided from.
	inPlace, resolvedByDefault, err := resolveMoveSizeForEnvironment(
		source,
		&selection,
		&c.State,
		c.Config.Targets,
		target,
		previous,
		c.Config.BundleContainerSize(source.BundleID),
		limits,
	)
	if err != nil {
		return none, err
	}
	if c.State.MoveKeepsTarget(source.ID) && !(inPlace && targetID == source.TargetTemplateID) {
		detail := "environment unavailable"
		if targetID != source.TargetTemplateID {
			detail = "target changed"
		} else if found, ok := moveEnvironmentObstacle(source, &selection, c.Config.Targets); ok {
			detail = found
		}
		return none, core.RefusalPreconditionf("sub-agent sessions can only move in place on their current target: %s", detail)
	}
	// The resolved selection is what every later reader decides from --
	// the sealed Move, capacity admission inside execution and the
	// destination record -- so it is never put back to the unresolved
	// request.
	sizedByDestinationDefault := moveSizeIsDestinationDefault(resolvedByDefault, previous)
	requested := moveRequestedAllocation(source, &selection)
	if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(target), requested); err != nil {
		return none, err
	}
	// A destination default resolved now was clamped to the host's totals,
	// so it gets the same floor a new launch or a sizeless resume does.
	if resolvedByDefault && requested != nil {
		if err := requested.ValidateMinimumUsefulContainer(); err != nil {
			return none, err
		}
	}
	// Preparation is where a Move is decided, and only an accepted Move
	// logs its decision, so a refused preparation would otherwise say
	// nothing about which part of the environment blocked keeping it.
	decision := []any{
		"session_id", source.ID,
		"in_place", inPlace,
		"source_state", string(source.State),
		"retained_checkpoint", retry,
	}
	if obstacle, ok := moveEnvironmentObstacle(source, &selection, c.Config.Targets); ok {
		decision = append(decision, "obstacle", obstacle)
	}
	slog.Info("move environment decision at preparation", decision...)
	requestedMounts := moveRequestedMounts(source, &selection)
	if profile.Kind == core.HarnessKindMuse && len(requestedMounts) != 0 {
		return none, fmt.Errorf("%s ACP supports one workspace root; attached directories are unsupported", profile.Kind.DisplayName())
	}
	if _, hasHost := core.MountHistoryHost(target); len(requestedMounts) != 0 && !hasHost {
		return none, errors.New("attached resources are unsupported for this target; select compatible resources explicitly")
	}
	if err := core.ValidateAdditionalMounts(requestedMounts); err != nil {
		return none, err
	}
	var containerUpgrade *core.ContainerUpgradePreview
	// A parked session moves as it is. A replacement would first wake it, with
	// the profile that this Move may be leaving.
	if !retry && targetID == source.TargetTemplateID && !inPlace && source.State != core.SessionStateParked {
		settings := core.ContainerSettingsChange{
			ResourceAllocation: moveRequestedAllocation(source, &selection),
			Mounts:             slices.Clone(requestedMounts),
			MountHistory:       nil,
		}
		plan, planned, err := c.PlanContainerSettingsReplacement(source.ID, "preview", &settings, executor)
		if err != nil {
			return none, err
		}
		if planned {
			if !moveKeepsProfileAndPolicy(source, &selection) {
				return none, core.RefusalPreconditionf(
					"Apply the container size and mounts first, then Move to change the profile or policy.",
				).WithCode("container-settings-with-profile-move")
			}
			preview := plan.SettingsPreview(source.ID, settings)
			containerUpgrade = &preview
		}
	}
	keepsWorkspace := inPlace || containerUpgrade != nil
	// Move can recover an unavailable source separately. A failed directory
	// probe belongs to the best-effort inventory below, not a refusal.
	captureSource := !keepsWorkspace && core.CrossTargetMoveCapturesSource(source.State) && source.Target != nil
	if captureSource && !retry {
		if missing := c.missingCheckout(source.ID, executor); missing != "" {
			return none, core.RefusalPreconditionf("Cannot move the session because %s no longer exists. Restore the working directory and retry Move.", missing)
		}
	}
	var plannedConversion *rawToWorkspaceConversion
	if !keepsWorkspace {
		for _, mount := range requestedMounts {
			if _, _, err := c.ValidateMountSource(targetID, mount.Source, executor); err != nil {
				return none, err
			}
		}
		conversion, planned, err := c.validateMoveDestinationPaths(source, targetID, executor)
		if err != nil {
			return none, err
		}
		if planned {
			plannedConversion = &conversion
		}
	}
	if info, statErr := os.Stat(profile.Home); statErr != nil || !info.IsDir() {
		return none, errors.New("destination profile home is unavailable; configure the profile before moving")
	}
	sourceRecord := source
	if previous != nil && !previous.QueueAdmissionStarted && !previous.IsResolved() && previous.RecoverySession != nil {
		sourceRecord = previous.RecoverySession
	}
	// Refuse here, before anything is confirmed or stopped, a profile the
	// launch this Move makes would refuse. Three preparations launch nothing:
	// a container replacement preview (its own command relaunches the current
	// profile), a Move that changes nothing, and a retry that only finishes
	// admitting queued work on a destination that already runs.
	launches := containerUpgrade == nil &&
		!(!retry && moveChangesNothing(source, &selection)) &&
		!(previous != nil && previous.QueueAdmissionIncomplete())
	if launches {
		if err := c.moveLaunchRefusal(sourceRecord, profileID, profile, targetID, inPlace); err != nil {
			return none, err
		}
	}
	continuity, err := c.Config.NativeContinuity(sourceRecord.HarnessKind, sourceRecord.LastProfile, profileID)
	if err != nil {
		return none, err
	}
	crossHarness := !continuity
	// A compatible in-place Move already has its worker, mounts and
	// runtime. Only reconstruction needs provisioning prerequisites.
	if !keepsWorkspace || crossHarness || retry {
		workerTarget, err := SessionTarget(&c.Config, sourceRecord.BundleID, targetID, executor)
		if err != nil {
			return none, err
		}
		if err := workerstaging.PreflightWorkerBinary(workerTarget, executor); err != nil {
			return none, err
		}
		if _, _, err := preflightTarget(target, executor, targetCheckLaunch); err != nil {
			return none, err
		}
	}
	// What moving a local checkout into a target really does, computed
	// before anything is stopped so a person can confirm it.
	var conversion *core.RawConversionPreview
	if plannedConversion != nil {
		preview, err := rawConversionPreviewWithCheckout(source, plannedConversion, executor)
		if err != nil {
			return none, fmt.Errorf("describe the move of this checkout into the target: %w", err)
		}
		conversion = &preview
	}
	active, queuedCommands, fingerprint, err := c.moveConfirmation(&selection, conversion)
	if err != nil {
		return none, err
	}
	if queuedCommands == nil {
		queuedCommands = []core.MaterializedQueuedPrompt{}
	}
	ReplaceQueuedImagesWithPlaceholders(queuedCommands)
	// `unwrap_or(new_command_id("move")?)` builds the new id whether or not
	// a retried Move supplies one.
	freshOperationID, err := core.NewCommandID("move")
	if err != nil {
		return none, err
	}
	operationID := freshOperationID
	if previous != nil &&
		core.MatchesMoveRetrySelection(previous, &selection) &&
		!previous.IsResolved() &&
		(previous.RetryRetained() || source.LifecycleGenerationPinned) {
		operationID = previous.OperationID
	}
	destinationHasParentRole := moveDestinationHasParentRole(source, &selection, profile.Kind, subagentRecord)
	if inPlace && !destinationHasParentRole {
		if message, found := rolelessMoveChildrenError(&c.State, source.ID); found {
			return none, fmt.Errorf("%s; close or finish those children before moving to this harness", message)
		}
	}
	var routePreview *core.RoutePreview
	if !inPlace && source.Target != nil && selection.TargetTemplateID != nil {
		if destination, ok := c.Config.Targets[*selection.TargetTemplateID]; ok {
			preview := core.RoutePreviewDirectOrDaemonStream
			if prepareLocatorIsLocalHost(source.Target) && prepareTemplateIsLocalHost(destination) {
				preview = core.RoutePreviewSameHost
			}
			routePreview = &preview
		}
	}
	var suspendPreflight *core.SuspendPreflight
	var failure *core.SuspendPreflightFailure
	var skipKeepSizes []core.SkipKeepSize
	if captureSource {
		keep, err := c.moveKeepSelection(source, &selection, executor)
		var preflight core.SuspendPreflight
		capture := preflightCapture{V0: &keep}
		if err == nil && !retry {
			var policy checkpointExportPolicy
			policy, err = c.exportPolicyWithDirectory(source.ID, executor)
			capture.policy = &policy
		}
		if err == nil {
			preflight, skipKeepSizes, err = c.checkpointPreflight(source.ID, true, false, false, capture, executor)
		}
		if err != nil {
			failure = &core.SuspendPreflightFailure{Detail: alternateErrorText(err)}
			slog.Warn("Move preparation could not inventory the source; prepare again before moving",
				"session_id", source.ID,
				"error", failure.Detail)
		} else {
			suspendPreflight = &preflight
		}
	}
	var lockedQueue *core.ResumeQueueDisposition
	if previous != nil && core.RetryMoveOperation(previous, source, &selection) && previous.QueueAdmissionStarted {
		queue := previous.Queue
		lockedQueue = &queue
	}
	preparation := core.MovePreparation{
		ContainerUpgrade:        containerUpgrade,
		DestinationChecks:       core.DestinationChecksChecked,
		RoutePreview:            routePreview,
		SuspendPreflight:        suspendPreflight,
		SuspendPreflightFailure: failure,
		SkipKeepSizes:           skipKeepSizes,
		SourceUnavailable:       false,
		SourceRecovery:          nil,
		InPlace:                 inPlace,
		// Recreating the environment can stop native children too; retain
		// that warning even when no managed child is recorded yet.
		StopsSubagents: !inPlace ||
			(!destinationHasParentRole && len(c.State.ActiveBorrowers(source.ID)) != 0),
		Conversion:                conversion,
		Selection:                 selection,
		SizedByDestinationDefault: sizedByDestinationDefault,
		SourceProfileID:           source.LastProfile,
		SourceTargetTemplateID:    source.TargetTemplateID,
		CrossHarness:              crossHarness,
		Active:                    active,
		QueuedCommands:            queuedCommands,
		LockedQueue:               lockedQueue,
		Fingerprint:               fingerprint,
		OperationID:               operationID,
	}
	if notice, ok := moveDroppedSettings(core.IsBareProjectTarget(target), source).movePreviewNotice(); ok {
		preparation.DroppedSettings = notice.English()
		preparation.DroppedSettingsMessage = &notice
	}
	return preparation, nil
}

// Publish acceptance only after the existing Move intent is committed.
func (c *Controller) MoveSessionManagedControlledWithAdmission(ctx context.Context, admission *core.SessionAdmission, catalog *profilecatalog.ProfileCatalog, request core.MoveSessionRequest, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, onAccepted func(), worker LifecycleWorker) (core.MoveOutcome, error) {
	if err := c.EnsureSupportedOnWindowsTarget(request.Preparation.Selection.SessionID, request.Preparation.Selection.TargetTemplateID, "move"); err != nil {
		return core.MoveOutcome{}, err
	}
	return store.RunAdmitted(ctx, admission, request.Preparation.Selection.SessionID, func(ctx context.Context) (core.MoveOutcome, error) {
		none := core.MoveOutcome{}
		prepared := &request.Preparation
		id := prepared.Selection.SessionID
		if _, err := validateMoveExpectedProvider(&c.Config, &prepared.Selection, request.ExpectedProvider); err != nil {
			return none, err
		}
		started := time.Now()
		executor.NotifyNotice("Checking destination")
		// The Move's hold on the source relay is released on every exit
		// that has not handed it to `ExecuteMove`, as Rust drops it.
		var sourceRelay MoveSourceRelay
		defer func() { sourceRelay.Drop() }()
		var quotaCompletedOrdinal *uint64
		var quotaCompletedCommandID *string
		var quotaRelayProtocolVersion *uint32
		checked, err := func() (core.MovePreparation, error) {
			checkingDestination := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageVerifying})
			defer checkingDestination.End()
			checked, err := func() (core.MovePreparation, error) {
				timing := newMovePhaseTimer(id, "preflight destination checks")
				defer timing.Drop()
				// The sealed selection already carries its resolved size, so
				// this re-preparation resolves no destination default and
				// needs no host limits.
				checked, err := c.PrepareMoveSessionControlled(ctx, catalog, prepared.Selection, executor, nil)
				if err != nil {
					return core.MovePreparation{}, err
				}
				// This re-prepares a selection preparation already resolved,
				// so it sees an explicit size and cannot tell that clearing
				// produced it. The confirmed preparation owns that fact; keep
				// it, or a retry of the same clear request stops matching the
				// Move this acceptance seals (#1585).
				checked.SizedByDestinationDefault = prepared.SizedByDestinationDefault
				return checked, nil
			}()
			if err != nil {
				return core.MovePreparation{}, err
			}
			// Destination checks can outlast a turn. Confirm against the relay
			// immediately before interruption, and hold its connection from
			// here until the checkpoint seals the source, so nothing reaches
			// the relay between this confirmation and the interruption.
			if state := c.State.Sessions.Index(id).State; state == core.SessionStateRunning || state == core.SessionStateDisconnected {
				sourceHarness := c.State.Sessions.Index(id).HarnessKind
				leased, err := func() (MoveSourceRelay, error) {
					timing := newMovePhaseTimer(id, "preflight source lease")
					defer timing.Drop()
					return moveSourceRelayLease(ctx, admission, manager, id)
				}()
				if err != nil {
					return core.MovePreparation{}, err
				}
				sourceRelay = leased
				snapshot, held := sourceRelay.snapshot()
				active, queue, fingerprint, err := c.moveConfirmation(&checked.Selection, checked.Conversion)
				if err != nil {
					return core.MovePreparation{}, err
				}
				checked.SourceUnavailable = !held || !snapshot.Operational.Get().NativeSessionIsReady()
				checked.Active = active || checked.SourceUnavailable
				if held {
					CheckMoveActivity(&checked, snapshot.Operational.Get(), sourceHarness, quotaMove != nil)
					err := func() error {
						timing := newMovePhaseTimer(id, "preflight destination configuration")
						defer timing.Drop()
						return c.validateMoveDestinationConfiguration(ctx, &checked.Selection, sourceHarness, snapshot.Operational.Get())
					}()
					if err != nil {
						return core.MovePreparation{}, err
					}
				}
				checked.QueuedCommands = queue
				if quotaMove != nil {
					if !held {
						return core.MovePreparation{}, errors.New("quota Move source unavailable")
					}
					operational := snapshot.Operational.Get()
					quotaFingerprint, err := QuotaMoveFingerprint(id, fingerprint, operational)
					if err != nil {
						return core.MovePreparation{}, err
					}
					if operational.Assessment != nil {
						ordinal := operational.Assessment.CompletedOrdinal
						quotaCompletedOrdinal = &ordinal
					}
					quotaCompletedCommandID = prepareCloneString(operational.Continuation.CompletedCommandID)
					if operational.RelayProtocolVersion != nil {
						version := *operational.RelayProtocolVersion
						quotaRelayProtocolVersion = &version
					}
					checked.Fingerprint = quotaFingerprint
				} else {
					checked.Fingerprint = fingerprint
				}
			}
			return checked, nil
		}()
		if errors.Is(err, ErrQuotaMoveBusy) {
			return outcome(prepared.OperationID, &prepared.Selection, QuotaMoveDeferred, nil, nil), nil
		}
		if err != nil {
			return none, err
		}
		if checked.ContainerUpgrade != nil {
			return none, core.RefusalPreconditionf("Prepare Move again and confirm the container settings replacement.")
		}
		if checked.Fingerprint != prepared.Fingerprint {
			return none, errors.New("session, pending work, or destination configuration changed; prepare and confirm Move again")
		}
		// Preserve the warning the person accepted, including old workers
		// whose child admission cannot be drained before interruption.
		if checked.StopsSubagents && !prepared.StopsSubagents {
			return none, core.RefusalPreconditionf(
				"sub-agents appeared after preparation; prepare and confirm Move again before stopping them",
			).WithCode(QuotaMoveSafetyRefusal)
		}
		checked.StopsSubagents = prepared.StopsSubagents
		source := *c.State.Sessions.Index(id)
		if !checked.InPlace && !checked.SourceUnavailable && source.Target != nil &&
			core.CrossTargetMoveCapturesSource(source.State) {
			if checked.SuspendPreflight == nil {
				const refusal = "Move could not inventory the source checkout; restore access and prepare Move again"
				if detail := checked.SuspendPreflightFailure.TerminalDetail(); detail != "" {
					return none, fmt.Errorf(refusal+": %s", detail)
				}
				return none, errors.New(refusal)
			}
			if checked.SuspendPreflight.HasBlockers() {
				return none, core.MoveBlockedRefusal(checked.SuspendPreflight.Blockers)
			}
		}
		retry, err := store.LoadMoveOperation(id)
		if err != nil {
			return none, err
		}
		if retry != nil && !core.RetryMoveOperation(retry, &source, &checked.Selection) {
			retry = nil
		}
		queue, lockedQueue := core.RetryQueue(request.Queue, retry)
		updatesRetryPolicy := retry != nil &&
			!prepareOptionalPolicyEqual(retry.Selection.Subagents, checked.Selection.Subagents)
		dropped := moveDestinationNotice(core.IsBareProjectTarget(c.Config.Targets[*checked.Selection.TargetTemplateID]), &source)
		if retry == nil && moveChangesNothing(&source, &checked.Selection) {
			if err := c.acceptMoveWithExpectedProvider(&prepared.Selection, request.ExpectedProvider, func() error {
				return store.AcceptUnchangedMove(prepared.OperationID, &checked.Selection, dropped)
			}); err != nil {
				return none, err
			}
			latest, err := store.LoadSessionRecord(id)
			if err != nil {
				return none, err
			}
			if latest == nil {
				return none, errors.New("Move session disappeared")
			}
			record := c.State.Sessions.GetMut(id)
			if record == nil {
				panic("called `Option::unwrap()` on a `None` value")
			}
			record.ResourceAllocation = latest.ResourceAllocation
			record.AdditionalMounts = latest.AdditionalMounts
			onAccepted()
			return outcome(prepared.OperationID, &prepared.Selection, "unchanged", nil, nil), nil
		}
		// A locked retry only finishes queue admission on the destination.
		// Activity there cannot be interrupted by a source stop.
		if !lockedQueue && checked.Active && !request.AcknowledgeInterruption {
			return none, errors.New("active work will be interrupted; confirm Move again with interruption acknowledgement")
		}
		if len(checked.QueuedCommands) != 0 && request.Queue == nil && !lockedQueue {
			return none, errors.New("pending work requires an explicit queue choice: discard or start")
		}
		timestamp := now()
		var operation core.MoveOperation
		if retry != nil {
			operation = *retry
			// A retry decides what is restored, never whether the
			// environment is touched.
			if refusal, refused := core.ValidateMoveRetry(&operation, checked.InPlace, queue); refused {
				switch refusal {
				case core.RetryRefusalEnvironmentChanged:
					return none, errors.New("the Move's environment decision changed after it was sealed; prepare and confirm the Move again")
				case core.RetryRefusalQueueChanged:
					return none, errors.New("queued work may already have run; retry with the original queue choice on the same destination")
				}
			}
			fingerprint, err := c.moveConfigurationFingerprint(&checked.Selection)
			if err != nil {
				return none, err
			}
			operation.ConfigurationFingerprint = fingerprint
			operation.Selection.Subagents = prepareClonePolicy(checked.Selection.Subagents)
			core.MoveMachineStep(&operation, core.MoveMachineEventRetry(queue))
		} else {
			// Preserve any still-unrevoked ephemeral SSH keys from a prior
			// finished Move on this session so accepting a new Move cannot
			// drop pending remote credential revocation.
			carriedKeys := []core.GrantedMoveKey{}
			prior, err := store.LoadMoveOperation(id)
			if err != nil {
				return none, err
			}
			if prior != nil && !prior.IsActive() {
				carriedKeys = prior.GrantedKeys
			}
			fingerprint, err := c.moveConfigurationFingerprint(&checked.Selection)
			if err != nil {
				return none, err
			}
			operation = core.MoveMachineAccept(core.Acceptance{
				Source:      &source,
				Preparation: &checked,
				OperationID: prepared.OperationID,
				Fingerprint: fingerprint,
				Queue:       queue,
				Timestamp:   timestamp,
				CarriedKeys: carriedKeys,
			})
		}
		if quotaMove != nil {
			reason := quotaMove.V0
			continuation := quotaMove.V1
			operation.QuotaStopReason = &reason
			operation.QuotaCompletedCommandID = quotaCompletedCommandID
			operation.QuotaContinuation = &continuation
			if err := setChildQuotaMoveCommand(&operation, c.State.Subagents.ContainsKey(id), continuation, quotaCompletedOrdinal, quotaRelayProtocolVersion); err != nil {
				return none, err
			}
		}
		operation.CaptureContainerSettings(&source)
		core.MoveMachineStep(&operation, core.MoveMachineEventAccepted(&checked, request.AcknowledgeInterruption))
		if err := c.acceptMoveWithExpectedProvider(&prepared.Selection, request.ExpectedProvider, func() error {
			if retry != nil {
				if err := store.ClearMoveCancellationForRetry(id); err != nil {
					return err
				}
			}
			return store.AcceptMoveOperation(&operation, retry == nil, dropped)
		}); err != nil {
			return none, err
		}
		onAccepted()
		if updatesRetryPolicy {
			executor.NotifyNotice("Retrying the sealed Move with the updated destination sub-agent policy.")
		}
		reason := "source environment unavailable or previously released"
		if operation.InPlace {
			reason = "environment unchanged"
		}
		if change, ok := moveEnvironmentChangeFor(&source, &checked.Selection, c.Config.Targets); ok {
			reason = change
		}
		slog.Info("move environment decision",
			"session_id", id,
			"in_place", operation.InPlace,
			"reason", reason)
		slog.Info("move phase completed",
			"session_id", id,
			"phase", "preflight",
			"elapsed_ms", time.Since(started).Milliseconds())
		// `ExecuteMove` owns the relay hold from here and releases it, so
		// the original stops owning it, as the move of `source_relay` does
		// in Rust.
		moved := sourceRelay
		sourceRelay = MoveSourceRelay{}
		executed := c.ExecuteMove(ctx, admission, &operation, &checked, executor, manager, moved, worker)
		if worker.Request != nil && errors.Is(executed, worker.Request) {
			return none, worker.Request
		}
		return c.finishMoveResultWithSubagentRecovery(ctx, admission, &operation, async.Result[struct{}]{Err: executed}, executor, manager)
	})
}

// moveLaunchRefusal is why the Move's launch of profile would refuse it, as a
// precondition refusal, or nil. It asks at the runtime that launch uses: an
// in-place Move keeps the session's recorded runtime, under the destination
// template that settling records (workerlaunch reads it the same way); any
// other Move records a new runtime from the destination template, as
// provisioning does.
func (c *Controller) moveLaunchRefusal(source *core.SessionRecord, profileID string, profile core.HarnessProfile, targetID string, inPlace bool) error {
	template := c.Config.Targets[targetID]
	// Move refuses Windows sources and destinations first
	// (EnsureSupportedOnWindowsTarget), so this refuses nothing yet; it keeps
	// Move asking what every other launch asks once Windows can move.
	if refusal, refused := core.TargetLaunchRefusal(profile.Kind, template); refused {
		return core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", profileID, targetID, refusal)
	}
	var runtime *core.TargetRuntimeSettings
	if inPlace {
		recorded, err := core.TargetRuntimeSettingsFor(source.ID, targetID, source.MachineID, source.Target, source.TargetRuntime, &c.Config)
		if err != nil {
			return err
		}
		runtime = recorded
	} else {
		created := core.TargetRuntimeSettingsFromTemplateWithGuardian(template, c.Config.Guardian)
		runtime = &created
	}
	site, err := runtime.LaunchSite()
	if err != nil {
		return err
	}
	if err := profile.RefusalAt(profileID, site); err != nil {
		return core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", profileID, targetID, err)
	}
	return nil
}

func validateMoveExpectedProvider(config *core.Config, selection *core.MoveSelection, expected core.QuotaProvider) (core.HarnessProfile, error) {
	if expected == nil {
		return core.HarnessProfile{}, nil
	}
	id := ""
	if selection.ProfileID != nil {
		id = *selection.ProfileID
	}
	profile, enabled := config.EnabledProfile(id)
	if selection.ProfileID == nil || !enabled || profile.QuotaProvider() != expected {
		return core.HarnessProfile{}, core.RefusalPreconditionf("Selected profile %s is no longer available. Choose a profile again.", id).WithCode(core.MoveProviderChangedCode)
	}
	return profile, nil
}

func (c *Controller) acceptMoveWithExpectedProvider(selection *core.MoveSelection, expected core.QuotaProvider, accept func() error) error {
	if expected == nil {
		return accept()
	}
	// Settings writes use this lock too. Keep it through acceptance so the
	// selected profile cannot change after validation.
	config, owner, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer owner.Close() //nolint:errcheck // config lock: closing releases the lock; nothing is written
	profile, err := validateMoveExpectedProvider(&config, selection, expected)
	if err != nil {
		return err
	}
	id := *selection.ProfileID
	prepared, ok := c.Config.EnabledProfile(id)
	if !ok || !profile.Equal(prepared) {
		return errors.New("session, pending work, or destination configuration changed; prepare and confirm Move again")
	}
	return accept()
}

// Rust: `Option<String>::clone`.
func prepareCloneString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// Rust: `Option<SubagentPolicy>::clone`.
func prepareClonePolicy(value *core.SubagentPolicy) *core.SubagentPolicy {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// Rust: `Option<SubagentChoice>::clone`.
func prepareCloneChoice(value *core.SubagentChoice) *core.SubagentChoice {
	if value == nil {
		return nil
	}
	cloned := value.Clone()
	return &cloned
}

// Rust: `Option<Vec<AdditionalMount>>::clone`.
func prepareCloneMounts(value *[]core.AdditionalMount) *[]core.AdditionalMount {
	if value == nil {
		return nil
	}
	cloned := slices.Clone(*value)
	return &cloned
}

// Rust: `Option<SubagentPolicy>::clone().unwrap_or_default()`; the zero
// policy is the default, native.
func prepareUnwrapOrDefaultPolicy(value *core.SubagentPolicy) core.SubagentPolicy {
	if value == nil {
		return core.SubagentPolicy{}
	}
	return *value
}

func preparePolicyEqual(left core.SubagentPolicy, right core.SubagentPolicy) bool {
	return left.Equal(right)
}

// `Option<SubagentPolicy>` equality.
func prepareOptionalPolicyEqual(left *core.SubagentPolicy, right *core.SubagentPolicy) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return preparePolicyEqual(*left, *right)
}

// `Option<&SubagentChoice>` equality.
func prepareChoiceEqual(left *core.SubagentChoice, right *core.SubagentChoice) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

// The route preview's local half: a bare, Podman, Docker or Apple container
// locator on this machine.
func prepareLocatorIsLocalHost(locator core.TargetLocator) bool {
	switch locator.(type) {
	case core.TargetLocatorLocalBare, core.TargetLocatorLocalPodman, core.TargetLocatorLocalDocker, core.TargetLocatorAppleContainer:
		return true
	default:
		return false
	}
}

// The route preview's local half for a configured destination template.
func prepareTemplateIsLocalHost(template core.TargetTemplate) bool {
	switch template.(type) {
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer:
		return true
	default:
		return false
	}
}
