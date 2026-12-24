// Port of mj-daemon/src/server_runtime/snapshot.rs.

package daemon

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The live, per-session projections the phone snapshot layers on top of the
// controller's durable state. They arrive from relay snapshots rather than
// from disk, so they travel together instead of as separate arguments.
type phoneSessionViews struct {
	nativeAgents   map[string][]core.NativeAgent
	conversations  *core.SnapshotMap[string, conversationPreview]
	sessions       *core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	projectSources *core.SnapshotMap[string, resolvedProjectSource]
	// Lifecycle operations running now, keyed by session.
	operations map[string]server.ViewerOperation
	// Durable Move records, projected without diagnostics or checkpoint paths.
	moveRecoveries map[string]sessiontypes.ViewerMoveRecovery
	// The most recent capacity reading per probe target.
	capacity       []server.ViewerTargetCapacity
	launchFailures []server.ViewerLaunchFailure
	// Reviews the daemon is running, by session. The phone shows the most
	// notable review of a session and every review's questions.
	reviews map[string][]wiretypes.RuntimeReviewView
}

// The open reviews of each session that has any.
func viewerReviews(reviews []wiretypes.RuntimeReviewView) map[string][]wiretypes.RuntimeReviewView {
	bySession := map[string][]wiretypes.RuntimeReviewView{}
	for _, review := range reviews {
		bySession[review.SessionID] = append(bySession[review.SessionID], review)
	}
	return bySession
}

// Project the capacity service's readings and refresh status for the phone.
func viewerCapacity(metadata *wiretypes.RuntimeMetadata, now uint64) []server.ViewerTargetCapacity {
	hostCapacities := *metadata.HostCapacities.Get()
	storageViews := *metadata.Storage.Get()
	containerCapacities := *metadata.ContainerCapacities.Get()
	result := make([]server.ViewerTargetCapacity, 0, len(hostCapacities))
	for i := range hostCapacities {
		capacity := &hostCapacities[i]
		reading := &capacity.Reading
		hosts := map[string]struct{}{}
		for _, filesystem := range reading.Filesystems {
			hosts[filesystem.Host] = struct{}{}
		}
		var storage []*core.TargetStorageView
		for j := range storageViews {
			if _, found := hosts[storageViews[j].Host]; found {
				storage = append(storage, &storageViews[j])
			}
		}
		row := server.ViewerTargetCapacity{
			Storage:               server.ViewerTargetStorageList(storage, reading.Kind == core.DeploymentCapacityKindAwsFleet),
			ID:                    reading.ID,
			Label:                 reading.Host,
			TargetIDs:             reading.TargetIDs,
			CPUPercent:            reading.CPUPercent,
			DiskTotalBytes:        capacity.DiskTotalBytes,
			SampledAtEpochSeconds: reading.SampledAtEpochSeconds,
			Refreshing: capacity.Refreshing ||
				(reading.SampledAtEpochSeconds == nil && reading.ProbeError == nil),
			HasError: reading.ProbeError != nil,
		}
		if reading.HasReading {
			used, total, cores := reading.MemoryUsedBytes, reading.MemoryTotalBytes, reading.LogicalCores
			row.MemoryUsedBytes, row.MemoryTotalBytes, row.LogicalCores = &used, &total, &cores
		}
		if host, found := containerCapacities[reading.ID]; found {
			containerCapacity := host.Capacity
			row.ContainerCapacity = &containerCapacity
		}
		if reading.FleetInstances != nil {
			count := uint64(*reading.FleetInstances)
			row.VirtualMachines = &count
		}
		if reading.SampledAtEpochSeconds != nil {
			row.Stale = core.CapacitySampleIsStale(*reading.SampledAtEpochSeconds, now)
		}
		result = append(result, row)
	}
	return result
}

func hostCapacityForTarget(metadata *wiretypes.RuntimeMetadata, targetID string) *wiretypes.RuntimeHostCapacity {
	hostCapacities := *metadata.HostCapacities.Get()
	for i := range hostCapacities {
		if slices.Contains(hostCapacities[i].Reading.TargetIDs, targetID) {
			return &hostCapacities[i]
		}
	}
	return nil
}

type targetContainerSizing struct {
	// remembered is the host's saved size, reported only when it is the
	// tier that governs this target's default (neither the bundle nor the
	// target configures a size). Reporting it otherwise would let a
	// remembered-first reader re-apply the stale row over config.
	remembered *core.HostContainerSize
	capacity   *core.HostContainerCapacity
	def        core.HostContainerSize
	source     core.ContainerSizeSource
	// The tiers def was resolved from, kept so a launch admission can
	// re-resolve the same default against its own capacity sample instead
	// of the published reading this snapshot used.
	bundle        *core.HostContainerSize
	targetDefault *core.HostContainerSize
	rememberedRaw *core.HostContainerSize
}

// resolveWithLimits re-resolves this sizing's default against the given
// host totals (nil for no clamp), through the one resolver.
func (sizing targetContainerSizing) resolveWithLimits(limits *core.HostContainerSize) core.ResolvedContainerSize {
	return core.ResolveDefaultContainerSize(core.ContainerSizeDefaults{
		Bundle:     sizing.bundle,
		Target:     sizing.targetDefault,
		Remembered: sizing.rememberedRaw,
		Limits:     limits,
	})
}

// snapshotTargetContainerSizing resolves a target's default container size
// from the bundle default (nil when there is no session or bundle), the
// target's configured size, the host's remembered size and the host's
// latest totals, through the one resolver.
func snapshotTargetContainerSizing(template core.TargetTemplate, metadata *wiretypes.RuntimeMetadata, host *wiretypes.RuntimeHostCapacity, bundle *core.HostContainerSize) (targetContainerSizing, bool) {
	container := template.Container()
	if container == nil {
		return targetContainerSizing{}, false
	}
	var remembered *core.HostContainerSize
	if sizeHost, found := core.ContainerSizeHost(template); found {
		if size := metadata.ContainerSizes.GetShared(sizeHost); size != nil {
			value := *size
			remembered = &value
		}
	}
	var capacity *core.HostContainerCapacity
	if host != nil {
		if found, ok := (*metadata.ContainerCapacities.Get())[host.Reading.ID]; ok {
			value := found.Capacity
			capacity = &value
		}
	}
	var limits *core.HostContainerSize
	if capacity != nil {
		total := capacity.Total
		limits = &total
	}
	sizing := targetContainerSizing{
		capacity:      capacity,
		bundle:        bundle,
		targetDefault: container.DefaultHostContainerSize(),
		rememberedRaw: remembered,
	}
	resolved := sizing.resolveWithLimits(limits)
	sizing.def = resolved.Size
	sizing.source = resolved.Source
	if resolved.Source == core.ContainerSizeSourceRemembered {
		sizing.remembered = remembered
	}
	return sizing, true
}

// Turn one lifecycle operation into the projection a phone follows.
func viewerOperation(view *wiretypes.RuntimeLifecycleView) server.ViewerOperation {
	var kind server.ViewerOperationKind
	switch view.Kind {
	case wiretypes.RuntimeLifecycleKindCreate:
		kind = server.ViewerOperationKindCreate
	case wiretypes.RuntimeLifecycleKindResume:
		kind = server.ViewerOperationKindResume
	case wiretypes.RuntimeLifecycleKindMove:
		kind = server.ViewerOperationKindMove
	// Stop, destroy, and retained cleanup remain distinct so a phone
	// can describe which part of teardown owns the session.
	case wiretypes.RuntimeLifecycleKindSuspend:
		kind = server.ViewerOperationKindSuspend
	case wiretypes.RuntimeLifecycleKindDestroyStopped, wiretypes.RuntimeLifecycleKindForceDestroy:
		kind = server.ViewerOperationKindDestroy
	case wiretypes.RuntimeLifecycleKindStopSubagent:
		kind = server.ViewerOperationKindStop
	case wiretypes.RuntimeLifecycleKindCleanup:
		kind = server.ViewerOperationKindCleanup
	default:
		panic("unknown runtime lifecycle kind " + string(view.Kind))
	}
	var stages []server.ViewerOperationStage
	for _, stage := range view.ActiveStages {
		stages = append(stages, server.ViewerOperationStage{
			Label:                 stage.First.Label(),
			StartedAtEpochSeconds: stage.Second,
		})
	}
	return server.ViewerOperation{
		// RuntimeLifecycle owns the identity. A session can have consecutive
		// operations, and a client must be able to retire a late response from
		// the previous one without mistaking it for the current operation.
		ID:                    view.OperationID,
		SessionID:             view.SessionID,
		Kind:                  kind,
		StartedAtEpochSeconds: view.StartedAtEpochSeconds,
		Stages:                stages,
		Notice:                clonedPointer(view.Notice),
		Cancellable:           view.Cancellable,
	}
}

func viewerCanWake(session *server.ViewerSession) bool {
	return session.Waking || (session.State == core.SessionStateParked.AsStr() && session.SubagentParentID == nil)
}

// What the phone may do with one session.
//
// Everything here is a fact the controller holds and the browser cannot:
// whether the session manager is driving this session, what the agent said it
// supports, and whether a lifecycle operation already owns it.
func viewerCapabilities(session *server.ViewerSession, operational *core.RelayOperationalState, operation *server.ViewerOperation, facts *core.AcpSessionFacts) server.ViewerSessionCapabilities {
	live := session.Lifecycle == sessionruntime.ViewerLifecycleCategoryLive
	// Input wakes a parked root. Controls for a live worker still need one.
	parked := viewerCanWake(session)
	attached := operational != nil
	verdict := session.Verdict
	mutationBusy := operation != nil || verdict.Transition != nil || verdict.MoveQueueHeld
	acceptsInput := live && (attached || parked) && !mutationBusy
	idle := operational != nil && operational.Execution == core.RelayExecutionStateIdle
	destroy := true
	if operation != nil {
		switch operation.Kind {
		case server.ViewerOperationKindDestroy, server.ViewerOperationKindStop, server.ViewerOperationKindCleanup:
			destroy = false
		default:
		}
	}
	return server.ViewerSessionCapabilities{
		ClearContext: live && !mutationBusy && operational != nil && operational.ClearContext,
		Open: session.ConversationAvailable &&
			!session.Transitioning &&
			session.Lifecycle == sessionruntime.ViewerLifecycleCategoryLive,
		// Settled by the caller, which holds the state that defines it.
		ReadHistory:         false,
		Prompt:              acceptsInput,
		RunShell:            acceptsInput,
		InterruptTurn:       verdict.Interrupt,
		CancelOperation:     operation != nil && operation.Cancellable,
		Suspend:             verdict.Stop.Offered(),
		Destroy:             destroy,
		DismissNotification: session.NotificationDismissal != nil,
		Rename:              !session.Transitioning,
		Resume:              !parked && verdict.Resume.Offered(),
		// A retry finishes the Move that a new one would be refused for.
		MoveSession: verdict.MoveSession.Offered() || verdict.MoveRetry,
		SetConfig:   live && attached && facts != nil && !mutationBusy,
		// Plan mode is a turn boundary: the terminal offers it only while the
		// agent is idle, and the phone must not be looser.
		SetPlanMode:       live && !mutationBusy && idle && facts != nil && facts.SupportsPlanMode(),
		ChangeWorkspace:   verdict.ChangeWorkspace.Offered(),
		ContainerSettings: verdict.ContainerSettings.Offered(),
		Restart:           verdict.Restart.Offered(),
		InterruptAll:      verdict.InterruptAll,
	}
}

// equalIgnoreASCIICase is `str::eq_ignore_ascii_case`.
func equalIgnoreASCIICase(left, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := 0; i < len(left); i++ {
		a, b := left[i], right[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// The Mjolnir commands a phone may offer for one session.
//
// The list is built here, from what this session can actually do, and
// published: the browser used to keep its own copy, which is how `/review`
// was missing from the phone while the terminal had it.
func phoneCommands(session *server.ViewerSession, operational *core.RelayOperationalState) []server.ViewerMjCommand {
	command := func(name string, description string, argument *string) server.ViewerMjCommand {
		return server.ViewerMjCommand{
			Name:        name,
			Description: description,
			Source:      server.ViewerCommandSourceMj,
			Argument:    argument,
		}
	}
	argument := func(text string) *string { return &text }
	base, found := phoneCommandsBaseCommands.Get()
	if !found {
		phoneCommandsBaseCommands.Set([]server.ViewerMjCommand{
			command("help", "show available Mjolnir and agent commands", nil),
			command("detach", "leave the conversation without stopping the worker", nil),
		})
		base, _ = phoneCommandsBaseCommands.Get()
	}
	// The shared list is never edited: this snapshot gets its own copy
	// (`Arc::make_mut`).
	commands := slices.Clone(base)
	option := func(key string) bool {
		return slices.ContainsFunc(session.ConfigOptions, func(option server.ViewerConfigOption) bool { return option.Key == key })
	}
	if session.Capabilities.SetConfig && len(session.ConfigOptions) != 0 {
		commands = append(commands, command("config", "change any setting advertised by the active agent", argument("key [value]")))
	}
	if option("model") {
		commands = append(commands, command("model", "change the active model", argument("value")))
	}
	// Same condition as the dashboard (`AcpSurface::supports_fast_mode`):
	// the harness advertises `fast-mode` with both on and off.
	if slices.ContainsFunc(session.ConfigOptions, func(option server.ViewerConfigOption) bool {
		return option.Key == "fast-mode" && slices.ContainsFunc(option.Choices, func(choice server.ViewerConfigChoice) bool { return choice.Value == "on" }) &&
			slices.ContainsFunc(option.Choices, func(choice server.ViewerConfigChoice) bool { return choice.Value == "off" })
	}) {
		commands = append(commands, command("fast", "toggle Codex Fast mode", nil))
	}
	if option("effort") {
		commands = append(commands, command("effort", "change the active reasoning effort", argument("value")))
	}
	if session.PlanModeActive != nil && session.Capabilities.SetPlanMode {
		commands = append(commands,
			command("plan", "toggle plan mode", argument("message")),
			command("implement", "leave plan mode and implement", argument("instruction")))
	}
	if session.Capabilities.Prompt || session.TurnReview != nil {
		commands = append(commands, command("review", "review the finished turn now, or report how review is configured", argument("status")))
	}
	// These names are handled by Mjolnir even when the corresponding control
	// is unavailable for this session. An agent cannot claim one and turn a
	// locally interpreted slash command into a misleading palette entry.
	if session.Capabilities.ClearContext {
		commands = append(commands, command("clear", "start a new conversation and clear pending mail, keeping workspace and history", nil))
	}
	reserved := []string{"clear", "help", "detach", "config", "model", "fast", "effort", "plan", "implement", "review"}
	if operational == nil {
		return commands
	}
	for _, advertised := range operational.AvailableCommands {
		name := strings.TrimSpace(advertised.Name)
		if name == "" ||
			slices.ContainsFunc(reserved, func(local string) bool { return equalIgnoreASCIICase(name, local) }) ||
			slices.ContainsFunc(commands, func(existing server.ViewerMjCommand) bool { return equalIgnoreASCIICase(existing.Name, name) }) {
			continue
		}
		var hint *string
		if advertised.Input != nil {
			if trimmed := strings.TrimSpace(advertised.Input.Hint); trimmed != "" {
				hint = &trimmed
			}
		}
		commands = append(commands, server.ViewerMjCommand{
			Name:        name,
			Description: strings.TrimSpace(advertised.Description),
			Source:      server.ViewerCommandSourceAgent,
			Argument:    hint,
		})
	}
	return commands
}

// Nested in `phone_commands` in Rust.
var phoneCommandsBaseCommands async.OnceLock[[]server.ViewerMjCommand]

// The open reviews, keyed by session, for one snapshot.
type viewerMoveRecoveries = map[string]sessiontypes.ViewerMoveRecovery

type viewerRecordSelection struct {
	ids                 map[string]struct{}
	children            server.ViewerChildren
	failedLaunchRetries *map[string]struct{}
}

// Rust notes: param 4 pattern `(revision, now)`
func viewerSnapshotSelected(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]wiretypes.ProfileQuota, views *phoneSessionViews, revisionNow struct {
	V0 uint64
	V1 uint64
}, selection viewerRecordSelection, capture *wiretypes.RuntimeProjection) server.ViewerSnapshot {
	revision, now := revisionNow.V0, revisionNow.V1
	metadata := &capture.Metadata
	verdicts := capture.Verdicts
	var failedLaunchRetries map[string]struct{}
	if selection.failedLaunchRetries != nil {
		// A present set that is empty is not an unknown one.
		failedLaunchRetries = *selection.failedLaunchRetries
		if failedLaunchRetries == nil {
			failedLaunchRetries = map[string]struct{}{}
		}
	}
	records := func(yield func(*core.SessionRecord) bool) {
		for id := range selection.ids {
			if record := controllerArg.State.Sessions.GetShared(id); record != nil {
				if !yield(record) {
					return
				}
			}
		}
	}
	snapshot := server.ViewerSnapshotFromConfigRecords(
		&controllerArg.Config,
		&controllerArg.State,
		revision,
		records,
		selection.children,
		failedLaunchRetries,
	)
	availability := metadata.Availability.Get()
	snapshot.TargetAvailabilityNotes = slices.Clone(availability.Browser.TargetNotes)
	snapshot.NoContainerEngine = availability.NoContainerEngine
	for i := range snapshot.Profiles {
		profile := &snapshot.Profiles[i]
		profile.Availability = browserAvailability(lookedUpVerdict(availability.Profiles, profile.ID), lookedUpString(availability.Browser.Profiles, profile.ID))
	}
	for i := range snapshot.Targets {
		target := &snapshot.Targets[i]
		target.Availability = browserAvailability(lookedUpVerdict(availability.Targets, target.ID), lookedUpString(availability.Browser.Targets, target.ID))
		_, target.RuntimeMissing = availability.UninstalledEngines[target.ID]
		template := controllerArg.Config.Targets[target.ID]
		if template == nil {
			continue
		}
		target.ResourceAllocationKind = core.ResourceAllocationKindFrom(template)
		host := hostCapacityForTarget(metadata, target.ID)
		if sizing, ok := snapshotTargetContainerSizing(template, metadata, host, nil); ok {
			target.RememberedContainerSize = sizing.remembered
			target.ContainerHostLimits = nil
			if sizing.capacity != nil {
				total := sizing.capacity.Total
				target.ContainerHostLimits = &total
			}
			target.ContainerCapacity = sizing.capacity
			var allocation core.SessionResourceAllocation = core.SessionResourceAllocationContainer{
				Cpus:        sizing.def.Cpus,
				MemoryBytes: sizing.def.MemoryBytes,
			}
			target.DefaultResourceAllocation = &allocation
		} else {
			target.RememberedContainerSize = nil
			target.ContainerHostLimits = nil
			target.ContainerCapacity = nil
			target.DefaultResourceAllocation = nil
		}
	}
	snapshot.LaunchFailures = slices.Clone(views.launchFailures)
	snapshot.Workspaces = nil
	for _, workspace := range workspaces {
		snapshot.Workspaces = append(snapshot.Workspaces, server.ViewerWorkspace{
			ID:           workspace.ID,
			Name:         workspace.Name,
			LastOpenedAt: workspace.LastOpenedAt,
		})
	}
	snapshot.GeneratedAt = strconv.FormatUint(now, 10)
	for i := range snapshot.Profiles {
		profile := &snapshot.Profiles[i]
		reported, found := quotas[profile.ID]
		if !found {
			continue
		}
		quota := accounts.SurfaceQuotaReport(&reported)
		var profileConfig *core.HarnessProfile
		// The viewer reads stored reports, which keep every pool; show the
		// pools the profile uses, as the published quota does.
		if config, err := controllerArg.Config.NamedProfile(profile.ID); err == nil {
			profileConfig = &config
			quota.RetainAntigravityPools(config.AntigravityPools())
		}
		// Only plans that keep Argon apart report its pool. A reading lists
		// the pools the account has; a failed one shows every pool as failed.
		if quota.Harness == core.HarnessKindAntigravity && len(quota.Windows) != 0 {
			profile.QuotaPools = slices.DeleteFunc(profile.QuotaPools, func(label string) bool {
				return !slices.ContainsFunc(quota.Windows, func(window wiretypes.QuotaWindow) bool {
					pool, ok := wiretypes.AntigravityPoolOfWindow(&window)
					return ok && pool.Label() == label
				})
			})
		}
		masterWeekly := quota.WeeklyWindow()
		var fableRemaining *uint8
		if masterWeekly != nil && masterWeekly.RemainingPercent != nil {
			if fable := quota.FableWeeklyWindow(); fable != nil {
				fableRemaining = fable.RemainingPercent
			}
		}
		viewerQuota := &server.ViewerQuota{
			Summary: quota.Compact(),
			Stale: now-min(now, quota.RefreshedAtEpochSeconds) >
				uint64(QuotaStaleAfter.Seconds()),
			RefreshedAtEpochSeconds:      quota.RefreshedAtEpochSeconds,
			RateLimitedUntilEpochSeconds: quota.RateLimitedUntilEpochSeconds,
			HasError:                     quota.Error != nil,
			AccountVerificationURL:       quota.AccountVerificationURL,
			AccountIdentityHash:          accounts.QuotaAccountIdentity(profileConfig, &quota),
		}
		if next, ok := quota.NextCheckAt(); ok {
			viewerQuota.NextCheckAtEpochSeconds = &next
		}
		for index := range quota.Windows {
			window := &quota.Windows[index]
			if viewerQuota.ResetsAt == nil && window.Resets != nil {
				viewerQuota.ResetsAt = clonedPointer(window.Resets)
			}
			if window.ModelScope != nil && quota.Harness != core.HarnessKindAntigravity {
				continue
			}
			row := server.ViewerQuotaWindow{
				Label:                window.Label,
				ResetsAtEpochSeconds: window.ResetsAtEpochSeconds,
				ResetCountdownStyle:  window.ResetCountdownStyle(),
				BankedResets:         quota.BankedResetsForWindow(window),
				ResetsAt:             clonedPointer(window.Resets),
				ProjectsExhaustionBeforeReset: wiretypes.ProjectsExhaustion(
					window,
					quota.RefreshedAtEpochSeconds,
				),
			}
			if quota.Harness == core.HarnessKindAntigravity {
				if pool, ok := wiretypes.AntigravityPoolOfWindow(window); ok {
					label := pool.Label()
					row.Pool = &label
				}
			}
			// The viewer wire carries the used complement; clients convert
			// it to remaining headroom to match the terminal.
			if window.RemainingPercent != nil {
				used := uint8(0)
				if left := *window.RemainingPercent; left < 100 {
					used = 100 - left
				}
				row.PercentUsed = &used
			}
			if masterWeekly == window {
				row.FableRemainingPercent = fableRemaining
			}
			viewerQuota.Windows = append(viewerQuota.Windows, row)
		}
		profile.Quota = viewerQuota
	}
	sessionIDs := make([]string, 0, snapshot.Sessions.Len())
	for id := range snapshot.Sessions.Rows.Keys() {
		sessionIDs = append(sessionIDs, id)
	}
	for _, sessionID := range sessionIDs {
		session := snapshot.Sessions.Rows.GetMut(sessionID)
		if session == nil {
			panic("selected session")
		}
		if recovery, found := views.moveRecoveries[session.ID]; found {
			recovery = recovery.WithPublicFailure(session.LaunchError, session.LaunchErrorKind)
			session.MoveRecovery = &recovery
		} else {
			session.MoveRecovery = nil
		}
		if record := controllerArg.State.Sessions.GetShared(session.ID); record != nil {
			if source := views.projectSources.GetShared(controllerArg.State.ProjectIdentitySession(record).ID); source != nil {
				session.SetProjectSource(&source.source)
			}
		}
		view := views.sessions.GetShared(session.ID)
		var live *core.RelayOperationalState
		if view != nil && view.Operational != nil {
			live = view.Operational.Get()
		}
		session.RelayState = nil
		if view != nil && !view.MaterializedOnly {
			state := server.RelayStateOf(view.Connected, view.Error)
			session.RelayState = &state
		}
		var materialized *wiretypes.RuntimeMaterializedSession
		if view != nil && view.Materialized != nil {
			materialized = view.Materialized.Get()
		}
		session.LastMessageAtMs = nil
		session.LastActivityAtMs = nil
		if materialized != nil {
			session.LastActivityAtMs = clonedPointer(materialized.LastActivityAtMs)
			session.LastMessageAtMs = clonedPointer(materialized.LastMessageAtMs)
		}
		session.QueuedPrompts = nil
		if materialized != nil {
			for _, prompt := range materialized.QueuedPrompts {
				session.QueuedPrompts = append(session.QueuedPrompts, server.ViewerQueuedPrompt{
					ID:        prompt.ID,
					Kind:      prompt.Kind,
					Text:      prompt.Text,
					CreatedAt: strconv.FormatInt(prompt.CreatedAtMs, 10),
				})
			}
		}
		session.ActiveUserShells = nil
		session.BackgroundTasks = nil
		if live != nil {
			for _, shell := range live.ActiveUserShells {
				session.ActiveUserShells = append(session.ActiveUserShells, server.ViewerUserShell{
					ID:          shell.CommandID,
					Command:     shell.Command,
					StartedAtMs: clonedPointer(shell.StartedAtMs),
				})
			}
			for _, task := range live.BackgroundCommands {
				session.BackgroundTasks = append(session.BackgroundTasks, server.ViewerBackgroundTask{
					ID:          task.ID,
					Command:     task.Command,
					StartedAtMs: task.StartedAtMs,
					CanStop:     task.CanStop,
				})
			}
		}
		session.PendingElicitations = nil
		if materialized != nil {
			session.PendingElicitations = slices.Clone(materialized.PendingElicitations)
		}
		// A reviewing harness's form is this session's question too: the
		// person answers it here, and its id routes the answer to that role.
		for _, review := range views.reviews[session.ID] {
			for _, question := range review.Questions {
				session.PendingElicitations = append(session.PendingElicitations, question.SessionRequest())
			}
		}
		// Only a running agent says whether it takes images. An image wakes a
		// parked session like any prompt, and its agent answers for itself.
		session.PromptImagesSupported = live != nil && live.AcceptsPromptImages() ||
			session.State == core.SessionStateParked.AsStr() && !controllerArg.State.IsSubagentSession(session.ID)
		_, session.Waking = metadata.WakingSessions[session.ID]
		session.Operation = nil
		if operation, found := views.operations[session.ID]; found {
			session.Operation = &operation
		}
		session.Verdict = wiretypes.SessionVerdict{}
		if verdict := verdicts.GetShared(session.ID); verdict != nil {
			session.Verdict = *verdict
		}
		session.Transitioning = session.Verdict.Transition != nil
		if session.State == string(core.SessionStateDisconnected) && session.Operation != nil &&
			(session.Operation.Kind == server.ViewerOperationKindCreate || session.Operation.Kind == server.ViewerOperationKindResume) {
			session.State = server.LaunchingState
		}
		session.StorageProblem = nil
		if record := controllerArg.State.Sessions.GetShared(session.ID); record != nil {
			if problem, ok := targets.SessionProblemIn(*metadata.Storage.Get(), record); ok {
				session.StorageProblem = &problem
			}
		}
		session.NativeSubagents = slices.Clone(views.nativeAgents[session.ID])
		session.TargetedTurnControlSupported = live != nil && live.SupportsTargetedTurnControl()
		session.TurnControls = nil
		session.Steering = nil
		session.ActivePromptID = nil
		session.CancellingPromptID = nil
		if live != nil {
			session.TurnControls = clonedPointer(live.TurnControls)
			session.Steering = clonedPointer(live.Steering)
			if live.ActivePrompt != nil {
				commandID := live.ActivePrompt.CommandID
				session.ActivePromptID = &commandID
			}
			session.CancellingPromptID = clonedPointer(live.CancellingPromptID)
		}
		// One answer for every session, whether or not the daemon can see its
		// worker. A worker the daemon has lost is reported as what was last
		// known about it, never as idle: a turn that outlives a daemon
		// restart is still running, and calling it idle made automation treat
		// it as finished (#1025).
		parked := session.Verdict.OwnIdle && session.State == "parked"
		var activityState core.ActivityState
		if parked {
			activityState = core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: clonedPointer(session.LastActivityAtMs)}
		} else {
			activityState = projectedActivity(view)
		}
		// A session the daemon can see reports the phase its own flag names,
		// corrected for a turn that flag has not caught up with; one it cannot
		// see reports what was last known.
		var connected *core.RelayOperationalState
		if live != nil && view != nil && view.Connected {
			connected = live.WithoutParkQuestion()
		}
		var chatPhase core.RelayExecutionState
		if connected != nil && !parked {
			facts := connected.Facts()
			chatPhase = core.ChatPhase(&facts)
		} else {
			chatPhase = activityState.ChatPhase()
		}
		switch chatPhase {
		case core.RelayExecutionStateIdle:
			session.ChatPhase = server.ViewerChatPhaseIdle
		case core.RelayExecutionStateRunning:
			session.ChatPhase = server.ViewerChatPhaseRunning
		case core.RelayExecutionStateClosing:
			session.ChatPhase = server.ViewerChatPhaseClosing
		case core.RelayExecutionStateClosed:
			session.ChatPhase = server.ViewerChatPhaseClosed
		}
		session.IsIdle = session.Verdict.OwnIdle
		session.Attention = core.SessionAttentionUnknown
		if attention := metadata.SessionAttention.GetShared(session.ID); attention != nil {
			session.Attention = *attention
		}
		session.UnreadFrontier = nil
		if frontier := metadata.UnreadFrontiers.GetShared(session.ID); frontier != nil {
			value := *frontier
			session.UnreadFrontier = &value
		}
		session.NotificationDismissal = nil
		if dismissal := metadata.NotificationDismissals.GetShared(session.ID); dismissal != nil {
			session.NotificationDismissal = *dismissal
		}
		session.NotificationCard = nil
		if metadata.NotificationCards != nil {
			if card := metadata.NotificationCards.GetShared(session.ID); card != nil {
				copied := *card
				session.NotificationCard = &copied
			}
		}
		session.QuestionMessage = nil
		if session.NotificationCard != nil {
			if entry := session.NotificationCard.ShownQuestion(); entry != nil {
				if found, ok := entry.Message.(core.EntryMessageFound); ok {
					id := found.Value
					session.QuestionMessage = &id
				}
			} else if message, ok := questionMessage(live, session.Attention); ok {
				session.QuestionMessage = &message
			}
		} else if message, ok := questionMessage(live, session.Attention); ok {
			session.QuestionMessage = &message
		}
		session.FormHolder = clonedPointer(metadata.FormHolders.GetShared(session.ID))
		session.NativeSubagentAttention = nil
		for _, native := range session.NativeSubagents {
			attention := core.SessionAttentionUnknown
			if found := metadata.SessionAttention.GetShared(native.ViewID()); found != nil {
				attention = *found
			}
			if session.NativeSubagentAttention == nil {
				session.NativeSubagentAttention = map[string]core.SessionAttention{}
			}
			session.NativeSubagentAttention[native.SessionID] = attention
		}
		session.SupportsOpenRequest = live != nil && live.SupportsOpenRequest()
		stateCopy := activityState
		session.ActivityState = &stateCopy
		var facts *core.AcpSessionFacts
		if live != nil {
			harness := core.HarnessKindCodex
			if record := controllerArg.State.Sessions.GetShared(session.ID); record != nil {
				harness = record.HarnessKind
			}
			built := core.AcpSessionFactsFromOperational(harness, live.Config, live.ConfigOptions, live.Modes)
			facts = &built
		}
		if live != nil {
			session.LatestEventOrdinal = live.LatestOrdinal
			session.ConfigOptions = server.ViewerConfigOptions(live.ConfigOptions, facts)
			session.PolicyConfigKeys = server.FilterPolicyConfigOptions(&session.ConfigOptions, session.ExecutionEnforcement, live.ConfigOptions)
			session.CapacityRetry = clonedPointer(live.CapacityRetry)
			session.QuotaRecovery = nil
			if recovery := live.Continuation.QuotaRecovery; recovery != nil && !recovery.Submitted {
				session.QuotaRecovery = clonedPointer(recovery)
			}
		}
		var activity *client.SessionActivity
		if live != nil {
			built := client.SessionActivityOf(live)
			activity = &built
		}
		session.RetryAssessmentPending = activity != nil && activity.CheckingResponse
		suppressIdleActivity := false
		if connected != nil && activity != nil {
			if adjusted, ok := activity.WithDaemonIdle(session.Verdict.OwnIdle); ok {
				activity = &adjusted
			} else {
				suppressIdleActivity = true
			}
		}
		if connected != nil && activity != nil && !suppressIdleActivity {
			// Share activity classification with the terminal. The browser
			// retains its detailed turn/step/background clock presentation.
			var turnStartedAtMs *int64
			if connected.ActivePrompt != nil {
				started := connected.ActivePrompt.StartedAtMs
				turnStartedAtMs = &started
			} else if connected.HarnessTurn != nil {
				started := connected.HarnessTurn.StartedAtMs
				turnStartedAtMs = &started
			}
			var turnStartedAt *uint64
			if turnStartedAtMs != nil && *turnStartedAtMs >= 0 {
				seconds := uint64(*turnStartedAtMs) / 1_000
				turnStartedAt = &seconds
			}
			activityDetails := activity.Details(turnStartedAtMs, connected.CurrentStepStartedAtMs)
			details := viewerActivityDetails(&activityDetails)
			session.ActivityDetails = &details
			// Keep the legacy label tied to worker observations. Current
			// viewers use the timestamps above to render their own clocks.
			var observedAt uint64
			for _, ms := range []*int64{
				activityDetails.LastActivityAtMs,
				activityDetails.StepStartedAtMs,
				activityDetails.TurnStartedAtMs,
				activityDetails.BackgroundStartedAtMs,
				activityDetails.IdleSinceMs,
				session.LastActivityAtMs,
			} {
				if ms != nil && *ms >= 0 {
					observedAt = max(observedAt, uint64(*ms))
				}
			}
			observedAt /= 1_000
			var stepStartedAtMs *uint64
			if connected.CurrentStepStartedAtMs != nil && *connected.CurrentStepStartedAtMs >= 0 {
				value := uint64(*connected.CurrentStepStartedAtMs)
				stepStartedAtMs = &value
			}
			session.Activity = strings.TrimSpace(strings.Join(
				client.FormatActivityColumns(observedAt, turnStartedAt, stepStartedAtMs, activity),
				"  ",
			))
		} else {
			session.ActivityDetails = nil
			if suppressIdleActivity {
				session.Activity = ""
			}
		}
		session.PlanModeActive = nil
		if facts != nil && facts.SupportsPlanMode() {
			active := facts.PlanModeActive()
			session.PlanModeActive = &active
		}
		// The phone has one review slot per session: the most notable review.
		session.TurnReview = nil
		if reviews := views.reviews[session.ID]; len(reviews) != 0 {
			pointers := func(yield func(*wiretypes.RuntimeReviewView) bool) {
				for i := range reviews {
					if !yield(&reviews[i]) {
						return
					}
				}
			}
			chosen := wiretypes.MostNotable(pointers)
			if chosen == nil {
				chosen = &reviews[0]
			}
			review := server.ViewerTurnReviewFromRuntime(chosen)
			session.TurnReview = &review
		}
		var operation *server.ViewerOperation
		if found, ok := views.operations[session.ID]; ok {
			operation = &found
		}
		session.Capabilities = viewerCapabilities(session, live, operation, facts)
		// The state owns what "stopped sub-agent" means, so the terminal and
		// the viewer agree on which children can be read.
		session.Capabilities.ReadHistory = controllerArg.State.IsStoppedSubagent(session.ID) && !session.Transitioning
		session.AvailableCommands = phoneCommands(session, live)
		if preview := views.conversations.GetShared(session.ID); preview != nil {
			session.ConversationAvailable = true
			if !session.Transitioning {
				session.Preview = slices.Clone(preview.lines)
			}
		}
		// `conversation_available` is only known after the transcript loop
		// above, so the capability that depends on it is settled here.
		if viewerCanWake(session) {
			session.ConversationAvailable = true
		}
		session.Capabilities.Open = session.ConversationAvailable && !session.Transitioning
	}
	snapshot.Capacity = slices.Clone(views.capacity)
	return snapshot
}

// optionalVerdict is `map.get(key)`.
func lookedUpVerdict(verdicts map[string]wiretypes.AvailabilityVerdict, key string) *wiretypes.AvailabilityVerdict {
	if verdict, found := verdicts[key]; found {
		return &verdict
	}
	return nil
}

// optionalString is `map.get(key)`.
func lookedUpString(values map[string]string, key string) *string {
	if value, found := values[key]; found {
		return &value
	}
	return nil
}

func browserAvailability(verdict *wiretypes.AvailabilityVerdict, publicReason *string) wiretypes.AvailabilityVerdict {
	if verdict == nil {
		return wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictUnknown}
	}
	switch verdict.Kind {
	case wiretypes.AvailabilityVerdictAvailable:
		return wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}
	case wiretypes.AvailabilityVerdictMissing:
		reason := "Failed its availability check."
		if publicReason != nil {
			reason = *publicReason
		}
		return wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: reason}
	case wiretypes.AvailabilityVerdictUnknown:
		return wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictUnknown}
	default:
		panic(fmt.Sprintf("unclassified availability verdict %v", verdict.Kind))
	}
}

func questionMessage(live *core.RelayOperationalState, attention core.SessionAttention) (string, bool) {
	if attention != core.SessionAttentionNeedsInput {
		return "", false
	}
	if live == nil {
		return "", false
	}
	return live.QuestionMessage()
}

func viewerActivityDetails(details *client.SessionActivityDetails) server.ViewerActivityDetails {
	var kind server.ViewerActivityKind
	switch details.Kind {
	case client.SessionActivityKindTurn:
		kind = core.ApiActivityKindTurn
	case client.SessionActivityKindStep:
		kind = core.ApiActivityKindStep
	case client.SessionActivityKindBackground:
		kind = core.ApiActivityKindBackground
	case client.SessionActivityKindIdle:
		kind = core.ApiActivityKindIdle
	case client.SessionActivityKindLifecycle, client.SessionActivityKindGoal,
		client.SessionActivityKindExpecting, client.SessionActivityKindCheckingQuota:
		kind = core.ApiActivityKindLifecycle
	}
	return server.ViewerActivityDetails{
		Kind:                  kind,
		TurnStartedAtMs:       clonedPointer(details.TurnStartedAtMs),
		StepStartedAtMs:       clonedPointer(details.StepStartedAtMs),
		BackgroundStartedAtMs: clonedPointer(details.BackgroundStartedAtMs),
		IdleSinceMs:           clonedPointer(details.IdleSinceMs),
		LastActivityAtMs:      clonedPointer(details.LastActivityAtMs),
		Label:                 clonedPointer(details.Label),
	}
}
