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
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// AccountHolds is why no launch may use a profile's account, wherever it
// runs: the provider refused its login, or holds the account until its owner
// verifies it. Only the daemon knows these facts; nil means no source of them.
type AccountHolds func(profileID string) (l10n.Message, bool)

// Refusal refuses a launch on profileID when its account is held, saying why
// and what to do. It is nil when the account is not held or holds is nil.
func (holds AccountHolds) Refusal(profileID string) error {
	if holds == nil {
		return nil
	}
	if reason, held := holds(profileID); held {
		return core.RefusalPreconditionf("profile %s is unavailable: %s", profileID, reason).WithCode(accountHeldCode)
	}
	return nil
}

// accountHeldCode marks the refusal of a launch on a held account.
const accountHeldCode = "account-held"

// isAccountHold is whether err is a refusal of a launch on a held account
// (AccountHolds.Refusal).
func isAccountHold(err error) bool {
	refusal, ok := core.RefusalOf(err)
	if !ok {
		return false
	}
	code, ok := refusal.Code()
	return ok && code == accountHeldCode
}

// PrepareMoveSessionControlled consults limits when sealing a destination
// default and refuses launches on held accounts.
func (c *Controller) PrepareMoveSessionControlled(ctx context.Context, catalog *profilecatalog.ProfileCatalog, selection core.MoveSelection, executor core.CommandExecutor, limits MoveHostLimits, accountHolds AccountHolds) (core.MovePreparation, error) {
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
	// Confirmation repeats preparation under the worker permit. Even when
	// the destination took the source, it still owes this Move a receipt.
	if err := store.RequireNoStartingParkedMove(source.ID); err != nil {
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
			previous.Error != nil,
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
		return none, core.RefusalPreconditionMsg(reportMissingMoveCheckpoint(previous)).Final()
	}
	retry := MoveRetries(previous, source)
	if !core.CrossTargetMoveCapturesSource(source.State) && !retry {
		return none, core.RefusalPreconditionf("Only active sessions can move. Run `%s` (or POST /api/v1/sessions/%s/resume) for a stopped or lost session.", core.MjCommand("resume"), source.ID)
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
	if eligibility.RejectsReviewerHarness(profile.Kind) {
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
	plan, err := client.ResumeCompatibilityWithCheckout(source, checkout, &c.Config, targetID)
	if err != nil {
		return none, err
	}
	resolved, err := c.ResolveMoveEnvironment(source, selection, previous, limits)
	if err != nil {
		return none, err
	}
	selection = resolved.Selection
	inPlace, resolvedByDefault := resolved.InPlace, resolved.ResolvedByDefault
	if err := c.EnsureWindowsMoveInPlace(source.ID, &targetID, inPlace); err != nil {
		return none, err
	}
	if c.State.MoveKeepsTarget(source.ID) && !(inPlace && targetID == source.TargetTemplateID) {
		detail := "environment unavailable"
		if targetID != source.TargetTemplateID {
			detail = "target changed"
		} else if found, ok := moveEnvironmentObstacle(&c.State, source, &selection, c.Config.Targets); ok {
			detail = found
		}
		return none, core.RefusalPreconditionf("sub-agent sessions can only move in place on their current target: %s", detail)
	}
	// The resolved selection is what every later reader decides from --
	// the sealed Move, capacity admission inside execution and the
	// destination record -- so it is never put back to the unresolved
	// request.
	sizedByDestinationDefault := moveSizeIsDestinationDefault(resolvedByDefault, previous)
	requested := MoveRequestedAllocation(&c.State, source, &selection)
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
	if obstacle, ok := moveEnvironmentObstacle(&c.State, source, &selection, c.Config.Targets); ok {
		decision = append(decision, "obstacle", obstacle)
	}
	slog.Info("move environment decision at preparation", decision...)
	requestedMounts := resolved.Mounts
	if _, hasHost := core.MountHistoryHost(target); len(requestedMounts) != 0 && !hasHost {
		return none, errors.New("attached resources are unsupported for this target; select compatible resources explicitly")
	}
	if reason, refused := eligibility.WorkspaceRefusal(profile.Kind, resolved.AttachesDirectories); refused {
		return none, core.RefusalUnusableMsg(reason)
	}
	if err := core.ValidateRequestedAdditionalMounts(target, c.State.MoveInheritedSettings(source).AdditionalMounts, requestedMounts); err != nil {
		return none, err
	}
	container, err := c.PlanMoveContainer(source, resolved, retry, executor, accountHolds)
	if err != nil {
		return none, err
	}
	if container.Resize {
		if _, err := c.ValidateSessionContainerSettings(source.ID, requested, requestedMounts, executor); err != nil {
			return none, err
		}
		// There is no Move to seal. Keep the resolved settings in the
		// selection even if the request inherited its attached directories.
		mounts := append([]core.AdditionalMount{}, requestedMounts...)
		selection.AdditionalMounts = &mounts
		selection.ResourceAllocation = requested
		fingerprint, err := c.moveFingerprint(source, &selection, nil, nil)
		if err != nil {
			return none, err
		}
		id, err := core.NewCommandID("move")
		if err != nil {
			return none, err
		}
		return core.MovePreparation{
			ContainerResize: true, DestinationChecks: core.DestinationChecksChecked,
			Selection: selection, SizedByDestinationDefault: sizedByDestinationDefault,
			SourceProfileID: source.LastProfile, SourceTargetTemplateID: source.TargetTemplateID,
			QueuedCommands: []core.MaterializedQueuedPrompt{}, Fingerprint: fingerprint, OperationID: id,
		}, nil
	}
	containerUpgrade := container.Upgrade
	if containerUpgrade != nil && !moveKeepsProfileAndPolicy(source, &selection) {
		return none, ContainerSettingsWithProfileMoveRefusal()
	}
	keepsWorkspace := inPlace || containerUpgrade != nil
	remoteRaw := !keepsWorkspace && plan == client.ResumePlanNeedsDaemonDecision
	captureSource := !keepsWorkspace && core.CrossTargetMoveCapturesSource(source.State) && source.Target != nil
	if captureSource && !retry {
		// The words reach the client, so they name the SSH host but no path;
		// the trace they point to has it.
		if missing := c.missingCheckout(source.ID, executor); missing != nil {
			trace := missing.traceCommand(source.ID)
			if missing.sshHost != "" {
				return none, core.RefusalPreconditionf("Cannot move the session because its working directory on %s no longer exists. Restore the working directory and retry Move. Run `%s` on the computer that runs Mjolnir to see which directory that is.", missing.sshHost, trace)
			}
			return none, core.RefusalPreconditionf("Cannot move the session because its working directory no longer exists. Restore the working directory and retry Move. Run `%s` on the computer that runs Mjolnir to see which directory that is.", trace)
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
	sourceRecord := resolved.LaunchSource
	// Refuse here, before anything is confirmed or stopped, a profile the
	// launch this Move makes would refuse. Three preparations launch nothing:
	// a container replacement preview (the replacement planner checks the
	// relaunch of the current profile, its account included), a Move that changes nothing, and a
	// retry that only finishes admitting queued work on a destination that
	// already runs.
	launches := containerUpgrade == nil &&
		!(!retry && moveChangesNothing(&c.State, source, &selection)) &&
		!(previous != nil && previous.QueueAdmissionIncomplete())
	if launches {
		if err := c.launchRefusal(sourceRecord, profileID, profile, targetID, inPlace); err != nil {
			return none, err
		}
		if err := accountHolds.Refusal(profileID); err != nil {
			return none, err
		}
	}
	continuity, err := c.Config.NativeContinuity(sourceRecord.HarnessKind, sourceRecord.LastProfile, profileID)
	if err != nil {
		return none, err
	}
	crossHarness := !continuity
	// A compatible in-place Move reuses the live worker. On wake, a
	// bare target needs a host worker. Only after starting a retained
	// container can PrepareWake check the worker its image carries.
	if !keepsWorkspace || crossHarness || retry {
		if err := c.preflightLaunchWorker(targetID, sourceRecord.BundleID, executor); err != nil {
			return none, err
		}
		if _, _, err := preflightTarget(target, executor, targetCheckLaunch); err != nil {
			return none, err
		}
	} else if launches && source.State == core.SessionStateParked && core.TargetLocatorIsBare(source.Target) {
		if err := c.CheckLaunchWorkerSource(targetID, sourceRecord.BundleID, executor); err != nil {
			return none, err
		}
	}
	// An accepted parked Move wakes the session in its own target. Refuse
	// here what that wake would refuse, so a dry run says so and a refused
	// Move leaves nothing behind.
	if launches && inPlace && source.State == core.SessionStateParked {
		backend, _, err := c.workerPlacement(ctx, source.ID)
		if err != nil {
			return none, err
		}
		if _, err := c.parkedTargetToStart(source.ID, &backend, executor); err != nil {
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
	var suspendPreflight *core.SuspendPreflight
	var failure *core.SuspendPreflightFailure
	var skipKeepSizes []core.SkipKeepSize
	if remoteRaw && retry {
		// This is display data only. The generation pinned at acceptance
		// owns the repository URL and the contents restored on retry.
		if !source.LifecycleGenerationPinned || previous.AcceptedPreparation == nil || previous.AcceptedPreparation.Conversion == nil {
			return none, core.RefusalPreconditionMsg(reportMissingMoveCheckpoint(previous)).Final()
		}
		conversion = previous.AcceptedPreparation.Conversion
	} else if captureSource {
		keep, err := c.moveKeepSelection(source, &selection, executor)
		var preflight core.SuspendPreflight
		capture := preflightCapture{V0: &keep}
		if remoteRaw {
			capture.rawMove = new(core.RawMoveInspection)
		}
		if err == nil && !retry {
			var policy checkpointExportPolicy
			policy, err = c.exportPolicyWithDirectory(source.ID, executor)
			capture.policy = &policy
		}
		if err == nil {
			preflight, skipKeepSizes, err = c.checkpointPreflight(source.ID, true, false, false, capture, executor)
		}
		if err != nil {
			if remoteRaw {
				return none, rawMoveInspectionFailure(source, err)
			}
			failure = &core.SuspendPreflightFailure{Detail: alternateErrorText(err)}
			if !core.IsExpectedOperationError(err) {
				slog.Error("Move preparation could not inventory the source; prepare again before moving",
					"session_id", source.ID, "error", err)
			}
		} else {
			suspendPreflight = &preflight
			if remoteRaw {
				origin := preflight.AcceptedOrigins[HostCheckoutRepository]
				preview, err := c.previewSSHMove(source, origin, capture.rawMove, executor)
				if err != nil {
					if refusal, ok := core.RefusalOf(err); ok {
						return none, refusal
					}
					return none, rawMoveInspectionFailure(source, err)
				}
				conversion = &preview
			}
		}
	}
	confirmed, err := c.moveConfirmation(&selection, conversion)
	if err != nil {
		return none, err
	}
	queuedCommands := confirmed.queued
	if queuedCommands == nil {
		queuedCommands = []core.MaterializedQueuedPrompt{}
	}
	ReplaceQueuedImagesWithPlaceholders(queuedCommands)
	ReplaceQueuedImagesWithPlaceholders(confirmed.carried)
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
		Active:                    confirmed.active,
		QueuedCommands:            queuedCommands,
		CarriedCommands:           confirmed.carried,
		LockedQueue:               lockedQueue,
		Fingerprint:               confirmed.fingerprint,
		OperationID:               operationID,
	}
	if notice, ok := moveDroppedSettings(core.IsBareProjectTarget(target), c.State.MoveInheritedSettings(source)).movePreviewNotice(); ok {
		preparation.DroppedSettings = notice.English()
		preparation.DroppedSettingsMessage = &notice
	}
	return preparation, nil
}

// automaticMovePurpose is the purpose of an unattended Move, or "" for a
// person's.
func automaticMovePurpose(quota bool, login *core.MoveLoginRecovery) core.MovePurpose {
	switch {
	case login != nil:
		return core.MovePurposeLoginRecovery
	case quota:
		return core.MovePurposeQuotaRetry
	}
	return ""
}

// Publish acceptance only after the existing Move intent is committed.
func (c *Controller) MoveSessionManagedControlledWithAdmission(ctx context.Context, admission *core.SessionAdmission, catalog *profilecatalog.ProfileCatalog, request core.MoveSessionRequest, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, onAccepted func(), worker LifecycleWorker, accountHolds AccountHolds) (core.MoveOutcome, error) {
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
		executor.NotifyNotice(l10n.Msg("Checking destination"))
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
				checked, err := c.PrepareMoveSessionControlled(ctx, catalog, prepared.Selection, executor, nil, accountHolds)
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
			if checked.ContainerResize || prepared.ContainerResize {
				return core.MovePreparation{}, MoveConfirmationExpired()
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
				confirmed, err := c.moveConfirmation(&checked.Selection, checked.Conversion)
				if err != nil {
					return core.MovePreparation{}, err
				}
				checked.SourceUnavailable = !held || !snapshot.Operational.Get().NativeSessionIsReady()
				checked.Active = confirmed.active || checked.SourceUnavailable
				if held {
					CheckMoveActivity(&checked, snapshot.Operational.Get(), sourceHarness, automaticMovePurpose(quotaMove != nil, request.LoginRecovery))
					err := func() error {
						timing := newMovePhaseTimer(id, "preflight destination configuration")
						defer timing.Drop()
						return c.validateMoveDestinationConfiguration(ctx, &checked.Selection, sourceHarness, snapshot.Operational.Get())
					}()
					if err != nil {
						return core.MovePreparation{}, err
					}
				}
				ReplaceQueuedImagesWithPlaceholders(confirmed.queued)
				ReplaceQueuedImagesWithPlaceholders(confirmed.carried)
				checked.QueuedCommands = confirmed.queued
				checked.CarriedCommands = confirmed.carried
				if quotaMove != nil {
					if !held {
						return core.MovePreparation{}, errors.New("quota Move source unavailable")
					}
					operational := snapshot.Operational.Get()
					quotaFingerprint, err := QuotaMoveFingerprint(id, sourceHarness, confirmed.fingerprint, operational)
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
				} else if request.LoginRecovery != nil {
					if !held {
						return core.MovePreparation{}, errors.New("login recovery Move source unavailable")
					}
					loginFingerprint, err := LoginRecoveryMoveFingerprint(id, confirmed.fingerprint, request.LoginRecovery, sourceHarness, snapshot.Operational.Get())
					if err != nil {
						return core.MovePreparation{}, err
					}
					checked.Fingerprint = loginFingerprint
				} else {
					checked.Fingerprint = confirmed.fingerprint
				}
			}
			return checked, nil
		}()
		if errors.Is(err, ErrQuotaMoveBusy) || errors.Is(err, ErrLoginRecoveryMoveBusy) {
			return outcome(prepared.OperationID, &prepared.Selection, QuotaMoveDeferred, nil, nil), nil
		}
		if err != nil {
			return none, err
		}
		if checked.ContainerUpgrade != nil {
			return none, core.RefusalPreconditionf("Prepare Move again and confirm the container settings replacement.")
		}
		if checked.Fingerprint != prepared.Fingerprint {
			return none, core.RefusalPreconditionf("session, pending work, or destination configuration changed; prepare and confirm Move again")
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
		retry, err := store.LoadMoveOperation(id)
		if err != nil {
			return none, err
		}
		if retry != nil && !core.RetryMoveOperation(retry, &source, &checked.Selection) {
			retry = nil
		}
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
			// A sealed retry reuses its capture. Only a fresh Move can discard
			// files that appeared since the user reviewed the preview.
			if retry == nil {
				if refusal, missing := CheckpointRetryAfterRepair.missingCaptureConsent(checked.SuspendPreflight, &checked.Selection.Consent, true); missing {
					return none, refusal.WithCode(core.MoveConsentRequiredCode)
				}
			}
		}
		queue, lockedQueue := core.RetryQueue(request.Queue, retry)
		updatesRetryPolicy := retry != nil &&
			!prepareOptionalPolicyEqual(retry.Selection.Subagents, checked.Selection.Subagents)
		dropped := c.moveDestinationNotice(core.IsBareProjectTarget(c.Config.Targets[*checked.Selection.TargetTemplateID]), &source)
		if retry == nil && moveChangesNothing(&c.State, &source, &checked.Selection) {
			if err := c.AcceptMoveWithExpectedProvider(&request, func() error {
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
			return none, core.RefusalPreconditionf("active work will be interrupted; confirm Move again with interruption acknowledgement")
		}
		if len(checked.QueuedCommands) != 0 && request.Queue == nil && !lockedQueue {
			return none, core.RefusalPreconditionf("pending work requires an explicit queue choice: discard or start")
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
					return none, core.RefusalPreconditionf("the Move's environment decision changed after it was sealed; prepare and confirm the Move again")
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
		operation.CaptureContainerSettings(&source, c.State.MoveInheritedSettings(&source))
		// The request decides, so a person's retry of a failed login recovery
		// Move does not inherit a binding the worker may no longer honor.
		operation.LoginRecovery = nil
		if request.LoginRecovery != nil {
			binding := *request.LoginRecovery
			operation.LoginRecovery = &binding
		}
		core.MoveMachineStep(&operation, core.MoveMachineEventAccepted(&checked, request.AcknowledgeInterruption))
		if err := c.AcceptMoveWithExpectedProvider(&request, func() error {
			if retry != nil {
				if err := store.ClearMoveCancellationForRetry(id); err != nil {
					return err
				}
			}
			// AcceptMoveOperation carries the persisted ephemeral SSH grants
			// into operation in its own transaction.
			return store.AcceptMoveOperation(&operation, retry == nil, dropped)
		}); err != nil {
			return none, err
		}
		onAccepted()
		if updatesRetryPolicy {
			executor.NotifyNotice(l10n.Msg("Retrying the sealed Move with the updated destination sub-agent policy."))
		}
		reason := "source environment unavailable or previously released"
		if operation.InPlace {
			reason = "environment unchanged"
		}
		if change, ok := moveEnvironmentChangeFor(&c.State, &source, &checked.Selection, c.Config.Targets); ok {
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

// MoveRetries is whether a Move of source retries previous, its stored Move
// operation. Preparation and the draw of a Move's account both ask it.
func MoveRetries(previous *core.MoveOperation, source *core.SessionRecord) bool {
	return previous != nil && !core.MoveNeedsFreshCapture(previous, source) &&
		(previous.RetryRetained() || (!previous.IsResolved() && source.LifecycleGenerationPinned))
}

// MoveContainerPlan describes settings applied on the existing target
// instead of launching a new Move destination. The zero value is an ordinary Move.
type MoveContainerPlan struct {
	Resize  bool
	Upgrade *core.ContainerUpgradePreview
}

// PlanMoveContainer is shared by Move preparation and its account draw.
// A live resize launches nothing. Replacement relaunches the current profile.
func (c *Controller) PlanMoveContainer(source *core.SessionRecord, environment MoveEnvironment, retry bool, executor core.CommandExecutor, accountHolds AccountHolds) (MoveContainerPlan, error) {
	selection := environment.Selection
	if retry || *selection.TargetTemplateID != source.TargetTemplateID || environment.InPlace {
		return MoveContainerPlan{}, nil
	}
	settings := core.ContainerSettingsChange{
		ResourceAllocation: MoveRequestedAllocation(&c.State, source, &selection),
		Mounts:             slices.Clone(environment.Mounts),
	}
	if c.moveKeepsHarness(source, &selection) {
		resize, err := c.PlanContainerResize(source.ID, &settings)
		if err != nil || resize != nil {
			return MoveContainerPlan{Resize: resize != nil}, err
		}
	}
	// Replacing a parked container would wake it with its old profile.
	if source.State == core.SessionStateParked {
		return MoveContainerPlan{}, nil
	}
	plan, planned, err := c.PlanContainerSettingsReplacement(source.ID, "preview", &settings, executor, accountHolds)
	if err != nil || !planned {
		return MoveContainerPlan{}, err
	}
	preview := plan.SettingsPreview(source.ID, settings)
	return MoveContainerPlan{Upgrade: &preview}, nil
}

func (c *Controller) moveKeepsHarness(source *core.SessionRecord, selection *core.MoveSelection) bool {
	return moveKeepsProfileAndPolicy(source, selection) && c.Config.Profiles[source.LastProfile].Kind == source.HarnessKind
}

// ConfirmMoveResize checks the reviewed source under the settings foreground
// hold. A stale resize must never become a replacement or edit a new target.
func (c *Controller) ConfirmMoveResize(request *core.MoveSessionRequest) error {
	prepared := &request.Preparation
	selection := &prepared.Selection
	source := c.State.Sessions.GetShared(selection.SessionID)
	if source == nil || selection.TargetTemplateID == nil || *selection.TargetTemplateID != source.TargetTemplateID ||
		!c.moveKeepsHarness(source, selection) || c.State.MoveKeepsTarget(source.ID) {
		return MoveConfirmationExpired()
	}
	// DisabledTargets is separate from the fingerprinted target template.
	if _, err := c.Config.EnsureTargetEnabled(*selection.TargetTemplateID); err != nil {
		return err
	}
	fingerprint, err := c.moveFingerprint(source, selection, nil, nil)
	if err != nil {
		return err
	}
	if fingerprint != prepared.Fingerprint {
		return MoveConfirmationExpired()
	}
	return nil
}

func MoveConfirmationExpired() core.Refusal {
	return core.RefusalPreconditionf("Move confirmation expired; prepare the move again.")
}

// ContainerSettingsWithProfileMoveRefusal refuses a Move that replaces the
// container and also changes the profile or delegation policy.
func ContainerSettingsWithProfileMoveRefusal() core.Refusal {
	return core.RefusalPreconditionf(
		"Apply the container size and mounts first, then Move to change the profile or policy.",
	).WithCode("container-settings-with-profile-move")
}

// MoveLaunchSite is where a Move of source to targetID launches. A Move that
// keeps the runtime (in place, or a container replacement) launches at the
// session's recorded runtime, under the destination template that settling
// records (workerlaunch reads it the same way); any other Move records a new
// runtime from the destination template, as provisioning does. Preparation
// and the draw of a Move's account both ask it, so they check the same site.
func (c *Controller) MoveLaunchSite(source *core.SessionRecord, targetID string, keepsRuntime bool) (core.LaunchSite, error) {
	if keepsRuntime {
		runtime, err := core.TargetRuntimeSettingsFor(source.ID, targetID, source.MachineID, source.Target, source.TargetRuntime, &c.Config)
		if err != nil {
			return core.LaunchSite{}, err
		}
		site, err := runtime.LaunchSite(source.NoGithubCredentials)
		site.TargetID = targetID
		return site, err
	}
	runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(c.Config.Targets[targetID], c.Config.Guardian)
	site, err := runtime.LaunchSite(source.NoGithubCredentials)
	site.TargetID = targetID
	return site, err
}

// launchRefusal is why launching profile for source would refuse it, as a
// precondition refusal, or nil, asked at the site MoveLaunchSite names. Move
// preparation asks it for the launch a Move makes; the container replacement
// planner asks it for the relaunch in the retained runtime.
func (c *Controller) launchRefusal(source *core.SessionRecord, profileID string, profile core.HarnessProfile, targetID string, inPlace bool) error {
	site, err := c.MoveLaunchSite(source, targetID, inPlace)
	if err != nil {
		return err
	}
	if inPlace && site.RiverContainerSite && profileID != source.LastProfile && (source.HarnessKind == core.HarnessKindRiver || profile.Kind == core.HarnessKindRiver) {
		return core.RefusalPreconditionf("Changing River profiles requires a new container. Suspend first so the previous profile volume does not stay mounted.")
	}
	if refusal, refused := site.HarnessRefusal(profile.Kind); refused {
		return core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", profileID, targetID, refusal)
	}
	if reason, refused := profile.RefusalAt(profileID, site); refused {
		return core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", profileID, targetID, reason.Words()).Wrap(reason.Unwrap())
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

// AcceptMoveWithExpectedProvider checks an automatic account selection and
// the configuration reviewed for a live resize at the durable write.
func (c *Controller) AcceptMoveWithExpectedProvider(request *core.MoveSessionRequest, accept func() error) error {
	if request == nil || (request.ExpectedProvider == nil && !request.Preparation.ContainerResize) {
		return accept()
	}
	// Settings writes use this lock too. Keep it through acceptance so the
	// selected profile and target cannot change after validation.
	config, owner, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer owner.Close() //nolint:errcheck // config lock: closing releases the lock; nothing is written
	if request.ExpectedProvider != nil {
		selection := &request.Preparation.Selection
		profile, err := validateMoveExpectedProvider(&config, selection, request.ExpectedProvider)
		if err != nil {
			return err
		}
		id := *selection.ProfileID
		prepared, ok := c.Config.EnabledProfile(id)
		if !ok || !profile.Equal(prepared) {
			return core.RefusalPreconditionf("session, pending work, or destination configuration changed; prepare and confirm Move again")
		}
	}
	if request.Preparation.ContainerResize {
		current := Controller{Config: config, State: c.State}
		if err := current.ConfirmMoveResize(request); err != nil {
			return err
		}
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
