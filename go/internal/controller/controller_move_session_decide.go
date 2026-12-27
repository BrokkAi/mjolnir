// Port of mj-controller/src/controller/move_session.rs: the pure decisions of
// a Move (what it keeps, what it changes, how big the destination is and who
// the sub-agent policy names).

package controller

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func legacyShimMoveOperation(sessionID string, legacy *core.LegacyMoveOperation, session *core.SessionRecord) core.MoveOperation {
	var profileID, targetTemplateID *string
	if session != nil {
		lastProfile := session.LastProfile
		profileID = &lastProfile
		targetTemplate := session.TargetTemplateID
		targetTemplateID = &targetTemplate
	}
	var quotaContinuation *core.QuotaMoveContinuation
	if legacy.QuotaContinuation != nil {
		continuation := *legacy.QuotaContinuation
		quotaContinuation = &continuation
	}
	var preparedDestination *core.PreparedMoveDestination
	if legacy.PreparedDestination != nil {
		cloned := *legacy.PreparedDestination
		cloned.LaunchArgs = slices.Clone(legacy.PreparedDestination.LaunchArgs)
		preparedDestination = &cloned
	}
	// `legacy.handoff.clone().or_else(|| legacy.checkpoint.clone())`.
	var checkpoint *core.CheckpointMetadata
	if legacy.Handoff != nil {
		cloned := *legacy.Handoff
		checkpoint = &cloned
	} else if legacy.Checkpoint != nil {
		cloned := *legacy.Checkpoint
		checkpoint = &cloned
	}
	var recoverySession *core.SessionRecord
	if legacy.RecoverySession != nil {
		cloned := *legacy.RecoverySession
		recoverySession = &cloned
	}
	return core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              cloneOptionalString(legacy.QuotaStopReason),
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            quotaContinuation,
		PreparedDestination:          preparedDestination,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      legacy.AcknowledgeInterruption,
		TransferRoute:                nil,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		SourceCheckpointOnly:         legacy.SourceCheckpointOnly,
		InPlace:                      legacy.InPlace,
		OperationID:                  legacy.OperationID,
		Selection: core.MoveSelection{
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           []string{},
			ClearResourceAllocation: false,
			SessionID:               sessionID,
			ProfileID:               profileID,
			TargetTemplateID:        targetTemplateID,
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
			Subagents:               nil,
			OracleChoice:            nil,
		},
		SourceProfileID:             legacy.SourceProfileID,
		SourceTargetTemplateID:      legacy.SourceTargetTemplateID,
		SourceTarget:                legacy.SourceTarget,
		SourceNativeSessionID:       cloneOptionalString(legacy.SourceNativeSessionID),
		InheritedResourceAllocation: legacy.InheritedResourceAllocation,
		InheritedAdditionalMounts:   slices.Clone(legacy.InheritedAdditionalMounts),
		SourceAdditionalMounts:      slices.Clone(legacy.SourceAdditionalMounts),
		SourceResourceAllocation:    legacy.SourceResourceAllocation,
		DestinationTarget:           legacy.DestinationTarget,
		DestinationNativeSessionID:  cloneOptionalString(legacy.DestinationNativeSessionID),
		DestinationStoreID:          cloneOptionalString(legacy.DestinationStoreID),
		ConfigurationFingerprint:    legacy.ConfigurationFingerprint,
		Checkpoint:                  checkpoint,
		RecoverySession:             recoverySession,
		Queue:                       legacy.Queue,
		Phase:                       core.MovePhaseCapturing,
		QueueAdmissionStarted:       legacy.QueueAdmissionStarted,
		QueueAdmissionFinished:      legacy.QueueAdmissionFinished,
		CancellationRequested:       legacy.CancellationRequested,
		CreatedAt:                   legacy.CreatedAt,
		UpdatedAt:                   legacy.UpdatedAt,
		Error:                       cloneOptionalString(legacy.Error),
	}
}

func validatePreservedConfiguration(profileID string, accepted *core.AcceptedSessionConfig, choices *core.ProfileConfig) error {
	for _, field := range []struct {
		key     string
		value   *string
		offered []core.SessionConfigChoice
	}{
		{"model", accepted.Model, choices.Models},
		{"effort", accepted.Effort, choices.Efforts},
	} {
		if field.value == nil {
			continue
		}
		value := *field.value
		if !slices.ContainsFunc(field.offered, func(choice core.SessionConfigChoice) bool { return choice.Value == value }) {
			values := make([]string, 0, len(field.offered))
			for _, choice := range field.offered {
				values = append(values, choice.Value)
			}
			return fmt.Errorf("destination profile %s does not offer the session's accepted %s %s; choices: %s",
				core.RustDebugString(profileID), field.key, core.RustDebugString(value), strings.Join(values, ", "))
		}
	}
	return nil
}

func moveSubagentPolicy(source *core.SessionRecord, selection *core.MoveSelection) core.SubagentPolicy {
	if selection.Subagents != nil {
		return *selection.Subagents
	}
	return prepareUnwrapOrDefaultPolicy(source.Subagents)
}

// Whether a Move would leave a running session exactly as it is: the same
// profile, the same environment, and the same delegation policy. The worker
// reads its delegation policy at launch, so a policy change alone still needs
// the restart a Move performs.
func moveChangesNothing(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection) bool {
	if source.State != core.SessionStateRunning && source.State != core.SessionStateParked {
		return false
	}
	if _, changed := moveEnvironmentChange(state, source, selection, false); changed {
		return false
	}
	return moveKeepsProfileAndPolicy(source, selection)
}

func moveKeepsProfileAndPolicy(source *core.SessionRecord, selection *core.MoveSelection) bool {
	return selection.ProfileID != nil && *selection.ProfileID == source.LastProfile &&
		preparePolicyEqual(moveSubagentPolicy(source, selection), prepareUnwrapOrDefaultPolicy(source.Subagents)) &&
		(selection.OracleChoice == nil ||
			(source.OracleChoice != nil && prepareChoiceEqual(selection.OracleChoice, source.OracleChoice)))
}

func quotaMoveContinuationCommand(operation *core.MoveOperation) (string, core.RelayCommand, error) {
	if operation.QuotaContinuation == nil {
		return "", nil, errors.New("quota Move has no saved continuation action")
	}
	continuation := *operation.QuotaContinuation
	var commandID string
	if operation.InPlaceContinuationCommandID != nil {
		commandID = *operation.InPlaceContinuationCommandID
	} else {
		commandID = core.GeneratedPromptQuotaRetry.CommandID(operation.OperationID)
	}
	var command core.RelayCommand
	switch continuation {
	case core.QuotaMoveContinuationResumeGoal:
		command = core.RelayCommandGoalControl{Action: core.GoalControlActionResume}
	case core.QuotaMoveContinuationPrompt:
		command = core.RelayCommandPrompt{Prompt: core.PromptBlocks()}
	default:
		return "", nil, fmt.Errorf("unknown quota Move continuation %q", continuation)
	}
	return commandID, command, nil
}

func isSupersededChildQuotaContinuation(child bool, errorArg error) bool {
	var rejection *core.RelayErrorCode
	var rejected *sessionruntime.RelayRejected
	if errors.As(errorArg, &rejected) {
		code := rejected.Err.Code
		rejection = &code
	}
	return core.ChildHandbackSupersededContinuation(child, rejection)
}

func moveDestinationHasParentRole(source *core.SessionRecord, selection *core.MoveSelection, harness core.HarnessKind, subagent *core.SubagentRecord) bool {
	policy := moveSubagentPolicy(source, selection)
	launch := policy.ForLaunch(harness, subagent)
	_, ok := launch.ParentRole()
	return ok
}

func moveChildren(state *core.StateState, parentSessionID string) []core.InPlaceSubagent {
	children := []core.InPlaceSubagent{}
	for _, childID := range state.ActiveBorrowers(parentSessionID) {
		relation, ok := state.Subagents.Get(childID)
		if !ok {
			continue
		}
		// These children are named to the primary after an in-place swap, and
		// the oracle is never named to it. A Move stops the oracle through the
		// ordinary stop path, so it needs no listing.
		if relation.Kind == core.SubagentKindOracle {
			continue
		}
		child := state.Sessions.GetShared(relation.ChildSessionID)
		if child == nil {
			continue
		}
		var childState core.InPlaceSubagentState
		if child.State.HasLiveWorker() {
			childState = core.InPlaceSubagentStateRunning
		} else if child.State == core.SessionStateParked {
			childState = core.InPlaceSubagentStateParked
		} else {
			continue
		}
		children = append(children, core.InPlaceSubagent{
			ChildSessionID: relation.ChildSessionID,
			Name:           child.MessageName(),
			State:          childState,
		})
	}
	return children
}

func rolelessMoveChildrenError(state *core.StateState, parentSessionID string) (string, bool) {
	var children []string
	for _, child := range moveChildren(state, parentSessionID) {
		if child.State != core.InPlaceSubagentStateRunning {
			continue
		}
		children = append(children, fmt.Sprintf("%s (child_session_id %s)", child.Name, child.ChildSessionID))
	}
	if len(children) == 0 {
		return "", false
	}
	return fmt.Sprintf("cannot in-place Move to a harness without mj-agents parent tools while live sub-agents exist: %s",
		strings.Join(children, ", ")), true
}

func shouldStopMoveSubagents(inPlace bool, destinationHasParentRole bool) bool {
	return !inPlace || !destinationHasParentRole
}

// Whether a source worker at this relay protocol can close sub-agent
// admission, which an in-place Move needs to keep the parent's children.
func WorkerDrainsSubagentRequests(protocolVersion uint32) bool {
	return core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: false}, protocolVersion)
}

func subagentMutationsPending(requests []core.SubagentToolRequest, durableEffectPending bool) bool {
	return durableEffectPending ||
		slices.ContainsFunc(requests, func(request core.SubagentToolRequest) bool {
			return request.Action.MutatesChildState()
		})
}

// Whether this move replaces only the harness inside the source target.
//
// That is a fact about the environments alone: the same target template (or
// another one that names the same bare machine), the same attached mounts and
// the same resource allocation. A previous Move's retry state never decides
// it, only what a retry restores. A sub-agent never owns its own target.
//
// A live source takes this decision fresh. A source that is not live can only
// continue an in-place Move that sealed it and still holds its restore
// archive; if the environment no longer matches what that Move kept, the
// Move is refused, never turned into a transfer of the checkout.
func MoveInPlaceForRecord(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate, previous *core.MoveOperation) (bool, error) {
	// A Move that began admitting queued work has already carried out its
	// environment decision: the session now runs on the destination, and a
	// retry only finishes that admission. Comparing the destination with
	// itself would call every such Move in place.
	if previous != nil && previous.QueueAdmissionIncomplete() {
		return previous.InPlace, nil
	}
	obstacle, obstructed := moveEnvironmentObstacle(state, source, selection, targetsArg)
	switch source.State {
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateParked:
		return !obstructed, nil
	default:
	}
	if previous != nil && previous.InPlace &&
		(previous.CheckpointRetained() || source.LifecycleGenerationPinned) {
		if obstructed {
			return false, fmt.Errorf("the retained in-place Move kept this session's environment, but %s now; "+
				"destroy the session or restore the earlier settings", obstacle)
		}
		return true, nil
	}
	return false, nil
}

// Why the source's environment cannot be kept for this destination, if it
// cannot. The decision and its logs read this one answer.
func moveEnvironmentObstacle(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate) (string, bool) {
	if source.Target == nil {
		return "the session has no environment", true
	}
	return moveEnvironmentChangeFor(state, source, selection, targetsArg)
}

// What about the requested destination differs from the source's environment,
// if anything. The one place that pairs the comparison with the bare-target
// sharing rule.
func moveEnvironmentChangeFor(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate) (string, bool) {
	destinationID := ""
	if selection.TargetTemplateID != nil {
		destinationID = *selection.TargetTemplateID
	}
	return moveEnvironmentChange(
		state,
		source,
		selection,
		bareTargetsShareEnvironment(targetsArg, source.TargetTemplateID, destinationID),
	)
}

// Whether two target templates are bare targets on the same machine, so the
// session's worker root and workspace are already where the destination wants
// them. Two local bare targets qualify, and so do two SSH bare targets with
// the same connection; only the template the session names changes.
func bareTargetsShareEnvironment(targetsArg map[string]core.TargetTemplate, sourceID string, destinationID string) bool {
	source, sourceFound := targetsArg[sourceID]
	destination, destinationFound := targetsArg[destinationID]
	if !sourceFound || !destinationFound {
		return false
	}
	switch source := source.(type) {
	case core.TargetTemplateLocalBare:
		_, ok := destination.(core.TargetTemplateLocalBare)
		return ok
	case core.TargetTemplateSshBare:
		destination, ok := destination.(core.TargetTemplateSshBare)
		if !ok {
			return false
		}
		return sshTargetsEqual(core.SshTargetFromSshConnection(&source.SSH), core.SshTargetFromSshConnection(&destination.SSH))
	default:
		return false
	}
}

// A cancelled in-place Move was already settled by reconciliation. The
// recovery lifecycle must publish it as a finished cancellation, not run the
// Move-failure bookkeeping that would overwrite the settled outcome.
type settledMoveCancellation struct {
	message string
}

// Rust: `Display::fmt`.
func (s *settledMoveCancellation) Error() string {
	return s.message
}

func outcome(operationID string, selection *core.MoveSelection, status string, errorArg *string, recovery *string) core.MoveOutcome {
	var profileID, targetTemplateID string
	if selection.ProfileID != nil {
		profileID = *selection.ProfileID
	}
	if selection.TargetTemplateID != nil {
		targetTemplateID = *selection.TargetTemplateID
	}
	return core.MoveOutcome{
		OperationID:      operationID,
		SessionID:        selection.SessionID,
		ProfileID:        profileID,
		TargetTemplateID: targetTemplateID,
		Outcome:          status,
		Error:            errorArg,
		PublicError:      nil,
		Recovery:         recovery,
	}
}

// MoveRequestedAllocation is the size a Move asks for: the one it names, none
// when it clears the size, and otherwise the size it inherits
// (StateState.MoveInheritedSettings).
func MoveRequestedAllocation(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection) core.SessionResourceAllocation {
	if selection.ClearResourceAllocation {
		return nil
	}
	if selection.ResourceAllocation != nil {
		return selection.ResourceAllocation
	}
	return state.MoveInheritedSettings(source).ResourceAllocation
}

// DefaultContainerAllocation is the size a session gets on a container
// target when it has none of its own, as a Move destination or a resumed
// imported session: its bundle's configured size, the destination target's
// configured size, the host's remembered size, or the baseline. Limits are
// the destination host's latest totals when a reading is available, so the
// result never asks a smaller host for more than it has — the same clamp a
// new launch on that target gets. Nil limits (no reading yet) leave the
// size unclamped, as before. Nil result for a target that is not a
// container. Bundle is the session's bundle default from live config
// (`Config.BundleContainerSize`), so a config edit applies to the next
// Move or resume.
func DefaultContainerAllocation(state *core.StateState, target core.TargetTemplate, bundle *core.HostContainerSize, limits *core.HostContainerSize) core.SessionResourceAllocation {
	resolved, ok := core.DefaultContainerSize(target, bundle, state.ContainerSizes, limits)
	if !ok {
		return nil
	}
	return core.SessionResourceAllocationContainer(resolved.Size)
}

// Decide a Move's environment and, when it provisions, the size it will
// provision with.
//
// One function makes both decisions so the sealed selection is always the
// selection the decision was made from: execution re-prepares that selection
// and capacity admission re-decides `in_place` from it, and a Move whose
// sealed selection decided something else would be refused as having changed
// its mind (#1585).
//
// A profile-only Move of a container that records no size changes nothing
// about the environment, so it stays in place and is not given a size here.
// Inventing one would turn it into a rebuild, and the automatic quota switch,
// which only ever sends a profile-only selection, refuses a Move that changes
// the environment.
//
// Returns whether the environment is kept, and whether the applied size is
// the destination's default.
func resolveMoveSizeForEnvironment(source *core.SessionRecord, selection *core.MoveSelection, state *core.StateState, targetsArg map[string]core.TargetTemplate, target core.TargetTemplate, previous *core.MoveOperation, bundle *core.HostContainerSize, limits *core.HostContainerSize) (bool, bool, error) {
	sealed := previous != nil && previous.HoldsRetryState()
	// An explicit clear means "the destination's default" and is always
	// resolved: the person asked for a size, so an unknown current size is no
	// reason to keep an unbounded container. Otherwise a size is resolved
	// before the decision wherever comparing sizes means something -- the
	// environment's own size is known -- so a request that resolves to the
	// size the container already has is not a change. A profile-only Move of a
	// container whose size is unknown resolves nothing here, and keeps its
	// environment.
	// A session that keeps its target inherits the size its environment has,
	// so there is nothing to resolve, and sealing that size would save it
	// over the one saved for a later container when the Move is accepted.
	comparable := !state.MoveKeepsTarget(source.ID) && core.AppliedContainerSettingsOf(source).ResourceAllocation != nil
	sizedByDestinationDefault := !sealed &&
		(selection.ClearResourceAllocation || comparable) &&
		resolveMoveDestinationSize(source, selection, state, target, bundle, limits)
	inPlace, err := MoveInPlaceForRecord(state, source, selection, targetsArg, previous)
	if err != nil {
		return false, false, err
	}
	// A Move that provisions needs a size to create the container with. It
	// takes the inherited one, else the destination's default. Sizing it can
	// also settle the decision: a container whose environment the resolution
	// made identical to its own is kept, not rebuilt.
	if !inPlace && !sealed && selection.ResourceAllocation == nil {
		if resolveMoveDestinationSize(source, selection, state, target, bundle, limits) {
			sizedByDestinationDefault = true
		}
		inPlace, err = MoveInPlaceForRecord(state, source, selection, targetsArg, previous)
		if err != nil {
			return false, false, err
		}
	}
	return inPlace, sizedByDestinationDefault, nil
}

// MoveEnvironment is a Move's environment decision: the selection with the
// destination's settings applied, and whether the session's environment is
// kept.
type MoveEnvironment struct {
	// LaunchSource is the record the Move launches from: the session, or
	// the recovery record of a retry whose queue admission has not started.
	LaunchSource *core.SessionRecord
	// Selection is the request with the settings the destination cannot hold
	// removed and the destination's size resolved, which is what preparation
	// seals.
	Selection core.MoveSelection
	// Mounts includes inherited directories even when Selection omits them.
	Mounts []core.AdditionalMount
	// InPlace is whether the Move keeps the session's environment.
	InPlace bool
	// AttachesDirectories is whether the session's workspace after the Move
	// opens attached directories, as core.WorkspaceLaunchRefusal reads it:
	// the kept environment's own when InPlace, as the in-place restore
	// reads them, otherwise those the destination attaches of Mounts.
	AttachesDirectories bool
	// ResolvedByDefault is whether the size applied is the destination's
	// default.
	ResolvedByDefault bool
}

// ResolveMoveEnvironment decides, for a selection that names its target, the
// settings the destination holds and then whether the Move keeps the
// session's environment. Preparation seals what it returns and the draw of
// the Move's account asks it the same question, so no second reader can
// disagree about which environment the Move launches in. A Move that does not
// keep the environment may still replace the container with its storage
// kept; MoveContainerReplacement answers that. Previous is the session's
// stored Move operation. Limits are the destination host's latest totals, as
// for PrepareMoveSessionControlled.
func (c *Controller) ResolveMoveEnvironment(source *core.SessionRecord, selection core.MoveSelection, previous *core.MoveOperation, limits *core.HostContainerSize) (MoveEnvironment, error) {
	if selection.TargetTemplateID == nil {
		return MoveEnvironment{}, errors.New("a Move's environment is decided for a named destination")
	}
	target, ok := c.Config.Targets[*selection.TargetTemplateID]
	if !ok {
		return MoveEnvironment{}, errors.New("unknown destination target")
	}
	// A failed Move whose source is running again as it was is captured
	// afresh, so its earlier operation decides nothing.
	if previous != nil && core.MoveNeedsFreshCapture(previous, source) {
		previous = nil
	}
	inherited := c.State.MoveInheritedSettings(source)
	inheritedSize := inherited.ResourceAllocation
	if selection.ClearResourceAllocation {
		inheritedSize = nil
	}
	size, mounts, dropped := destinationSettings(
		target,
		inheritedSize,
		inherited.AdditionalMounts,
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
		return MoveEnvironment{}, err
	}
	sourceRecord := source
	if previous != nil && !previous.QueueAdmissionStarted && !previous.IsResolved() && previous.RecoverySession != nil {
		sourceRecord = previous.RecoverySession
	}
	// A target can be redefined under a running session, so a kept
	// environment answers for itself rather than its target's definition.
	attaches := core.AttachesDirectories(target, len(mounts) != 0)
	if inPlace {
		checkout, err := c.State.Checkout(source.ID)
		if err != nil {
			return MoveEnvironment{}, err
		}
		_, attaches = source.WorkspaceRoots(checkout, &c.Config)
	}
	return MoveEnvironment{
		LaunchSource:        sourceRecord,
		Selection:           selection,
		Mounts:              mounts,
		InPlace:             inPlace,
		AttachesDirectories: attaches,
		ResolvedByDefault:   resolvedByDefault,
	}, nil
}

// What a Move applies where its selection names no size, or where it clears
// the inherited one: the inherited size, or the destination's default.
// Returns whether the applied size is that default.
//
// A destination without a default -- a fixed host -- has none to give, so
// there the request keeps its own meaning, and the clear request is what
// allows a sized session onto that host at all. Where a default exists the
// sealed selection names the size that will be applied, so no later reader
// has to work it out from the source record again.
//
// The caller decides when this applies: never to a retained Move, whose
// sealed selection is its own record of what was decided and is re-prepared
// and compared by execution.
func resolveMoveDestinationSize(source *core.SessionRecord, selection *core.MoveSelection, state *core.StateState, target core.TargetTemplate, bundle *core.HostContainerSize, limits *core.HostContainerSize) bool {
	defaultSize := DefaultContainerAllocation(state, target, bundle, limits)
	if defaultSize == nil {
		return false
	}
	if inherited := MoveRequestedAllocation(state, source, selection); inherited != nil {
		if selection.ResourceAllocation == nil {
			selection.ResourceAllocation = inherited
		}
		return false
	}
	selection.ResourceAllocation = defaultSize
	selection.ClearResourceAllocation = false
	return true
}

// Whether the destination's size is the default this Move resolved.
//
// A preparation resolves it for a request that names none. A retry reaches
// preparation with the sealed size already in its selection, so it cannot
// resolve anything; the sealed Move's own record is what keeps the fact that
// this size came from clearing, and with it the match between the repeated
// command and the Move it retries (#1585).
func moveSizeIsDestinationDefault(resolvedNow bool, previous *core.MoveOperation) bool {
	return resolvedNow ||
		(previous != nil &&
			previous.HoldsRetryState() &&
			previous.AcceptedPreparation != nil &&
			previous.AcceptedPreparation.SizedByDestinationDefault)
}

// Reconcile a retry's resource selection with the one its Move was sealed
// with.
//
// A request that omits the size keeps the sealed one, so a surface without
// the flag can retry a Move another surface sealed. A request that repeats a
// clear instruction is the same request as one whose sealed Move holds the
// size that instruction resolved to, because preparation replaces it with
// that size (#1585). The sealed Move owns that fact, so the comparison does
// not consult the host's remembered size, which other sessions change.
// Anything else keeps its own value and is then refused as a different
// selection.
func reconcileRetryResourceSelection(sealed *core.MoveSelection, sealedByDefault bool, request *core.MoveSelection) {
	if request.ResourceAllocation != nil {
		return
	}
	repeatsAResolvedClear := request.ClearResourceAllocation && sealedByDefault
	if !request.ClearResourceAllocation || repeatsAResolvedClear {
		request.ResourceAllocation = sealed.ResourceAllocation
		request.ClearResourceAllocation = sealed.ClearResourceAllocation
	}
}

func moveRequestedMounts(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection) []core.AdditionalMount {
	if selection.AdditionalMounts != nil {
		return *selection.AdditionalMounts
	}
	return state.MoveInheritedSettings(source).AdditionalMounts
}

// One decision shared by no-op detection and environment retention. A
// different target template counts as a change unless `same_environment` says
// the two name the same bare machine.
func moveEnvironmentChange(state *core.StateState, source *core.SessionRecord, selection *core.MoveSelection, sameEnvironment bool) (string, bool) {
	applied := core.AppliedContainerSettingsOf(source)
	switch {
	case (selection.TargetTemplateID == nil || source.TargetTemplateID != *selection.TargetTemplateID) && !sameEnvironment:
		return "target changed", true
	case !slices.Equal(applied.AdditionalMounts, moveRequestedMounts(state, source, selection)):
		return "attached mounts changed", true
	case !reflect.DeepEqual(applied.ResourceAllocation, MoveRequestedAllocation(state, source, selection)):
		return "resource allocation changed", true
	}
	return "", false
}

func inPlaceRestartHasCancellableTurn(operational *core.RelayOperationalState) bool {
	return operational.ActivePrompt != nil ||
		operational.HarnessTurn != nil ||
		operational.Execution == core.RelayExecutionStateRunning ||
		len(operational.ToolsInFlight) > 0
}

func inPlaceRestartBlockedByWork(operational *core.RelayOperationalState) bool {
	return inPlaceRestartHasCancellableTurn(operational) ||
		operational.ClearContextStartedAtMs != nil ||
		len(operational.ActiveUserShells) > 0
}
