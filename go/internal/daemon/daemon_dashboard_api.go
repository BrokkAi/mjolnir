// Port of mj-daemon/src/daemon/dashboard_api.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust: `DashboardBackend::profile_providers`.
func (r *RuntimeState) ProfileProviders(ctx context.Context) (map[string]core.QuotaProvider, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return blockingTask(ctx, "resolve profile providers", func() (map[string]core.QuotaProvider, error) {
		providers := map[string]core.QuotaProvider{}
		for id, profile := range config.EnabledProfiles() {
			providers[id] = profile.QuotaProvider()
		}
		return providers, nil
	})
}

// Rust: `DashboardBackend::select_provider_profile`.
func (r *RuntimeState) SelectProviderProfile(ctx context.Context, request client.ProviderProfileSelectionRequest) (string, error) {
	type selectionContext struct {
		config      core.Config
		eligibility core.MoveProfileRestrictions
		// targetID is the target the selection is for: the request's, or a
		// Move's source target when the request omits it, as preparation
		// resolves it.
		targetID string
		// The Move's source, its previous operation and the state its
		// environment decision reads, copied so the decision runs outside
		// the owner: it asks the host's capacity totals, which take the
		// owner themselves.
		source   *core.SessionRecord
		previous *core.MoveOperation
		state    core.StateState
		// Workspace bundle of the retained environment.
		bundle *core.ProjectBundle
	}
	current, err := withOwner2(r, func(owner *runtimeStateOwner) (selectionContext, error) {
		ctl := owner.controller()
		result := selectionContext{config: ctl.Config}
		if request.TargetTemplateID != nil {
			result.targetID = *request.TargetTemplateID
		}
		if request.MoveSessionID == nil {
			return result, nil
		}
		session := ctl.State.Sessions.GetShared(*request.MoveSessionID)
		if session == nil {
			return result, fmt.Errorf("unknown session %s", *request.MoveSessionID)
		}
		checkout, err := ctl.State.Checkout(session.ID)
		if err != nil {
			return result, err
		}
		meta := ctl.State.Subagents.GetShared(session.ID)
		result.eligibility = core.MoveProfileEligibility(session, checkout, &ctl.Config, meta != nil && meta.Kind == core.SubagentKindReviewer)
		if request.TargetTemplateID == nil {
			result.targetID = session.TargetTemplateID
		}
		result.source, result.state = session, ctl.State
		if committed := owner.committed(); committed != nil {
			result.previous = committed.Moves.GetShared(session.ID)
		}
		result.bundle, _ = candidateWorkspace(session, checkout, &ctl.Config)
		return result, nil
	})
	if err != nil {
		return "", err
	}
	config := current.config
	var destination core.TargetTemplate
	var host server.CandidateHost
	if id := current.targetID; id != "" {
		target, configured := config.Targets[id]
		if !configured {
			return "", fmt.Errorf("target %s is no longer configured", id)
		}
		destination = target
		host.TargetTemplateID = id
	}
	bare := destination != nil && core.IsBareProjectTarget(destination)
	if request.MoveSessionID == nil {
		host.NoGithubCredentials = request.NoGithubCredentials
		if !bare {
			host.BundleID, host.HasAdditionalMounts = request.BundleID, request.HasAdditionalMounts
		}
	}
	// A Move is decided from the selection preparation seals, by the
	// functions preparation uses: whether it keeps the session's
	// environment, replaces its container, and which attached directories it
	// opens depend on its size and mounts as much as on its target.
	if request.MoveSessionID != nil {
		selection := core.MoveSelection{
			SessionID:               *request.MoveSessionID,
			ProfileID:               request.ProfileID,
			TargetTemplateID:        &current.targetID,
			AdditionalMounts:        request.AdditionalMounts,
			ResourceAllocation:      request.ResourceAllocation,
			ClearResourceAllocation: request.ClearResourceAllocation,
		}
		if _, err := config.EnsureTargetEnabled(current.targetID); err != nil {
			return "", err
		}
		snapshot := controller.Controller{Config: config, State: current.state}
		resolved, err := snapshot.ResolveMoveEnvironment(current.source, selection, current.previous, r.moveHostLimits(ctx, &config))
		if err != nil {
			if _, refused := core.RefusalOf(err); refused || ctx.Err() != nil {
				return "", err
			}
			return "", core.RefusalPrecondition(err.Error())
		}
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool))
		defer executor.CancelOnDrop().Cancel()
		plan, err := blockingTask(ctx, "plan Move container settings", func() (controller.MoveContainerPlan, error) {
			// Auto can keep the current account only within its provider.
			id := current.source.LastProfile
			if profile, ok := config.EnabledProfile(id); ok && request.ProfileID == nil &&
				current.targetID == current.source.TargetTemplateID && !resolved.InPlace && profile.QuotaProvider() == request.Provider {
				resolved.Selection.ProfileID = &id
			}
			// Preparation alone refuses a held account (#3078).
			return snapshot.PlanMoveContainer(current.source, resolved, controller.MoveRetries(current.previous, current.source), executor, nil)
		})
		if err != nil {
			return "", err
		}
		providerOf := func(profile core.HarnessProfile) (core.QuotaProvider, error) {
			return blocking(ctx, func() (core.QuotaProvider, error) {
				return profile.QuotaProvider(), nil
			})
		}
		// Resize keeps the current profile and replacement relaunches it.
		if plan.Resize || plan.Upgrade != nil {
			request.ProfileID = resolved.Selection.ProfileID
			if request.ProfileID == nil || *request.ProfileID != current.source.LastProfile {
				return "", controller.ContainerSettingsWithProfileMoveRefusal()
			}
		}
		profiles := make(map[string]core.HarnessProfile)
		for id, profile := range config.EnabledProfiles() {
			if current.eligibility.Allows(profile.Kind) {
				profiles[id] = profile
			}
		}
		var pinned core.HarnessProfile
		if request.ProfileID != nil {
			var ok bool
			pinned, ok = profiles[*request.ProfileID]
			if !ok {
				return "", core.RefusalPreconditionf("profile %s is not eligible for this Move", *request.ProfileID)
			}
			provider, err := providerOf(pinned)
			if err != nil {
				return "", err
			}
			if provider != request.Provider {
				return "", core.RefusalPreconditionf("profile %s does not belong to the selected provider", *request.ProfileID)
			}
			if plan.Resize {
				return *request.ProfileID, nil // No launch to check.
			}
		}
		keeps := resolved.InPlace || plan.Upgrade != nil
		site, err := snapshot.MoveLaunchSite(resolved.LaunchSource, current.targetID, keeps)
		if err != nil {
			return "", err
		}
		if request.ProfileID != nil {
			if reason, refused := current.eligibility.WorkspaceRefusal(pinned.Kind, resolved.AttachesDirectories); refused {
				return "", core.RefusalPreconditionMsg(reason).WithCode(core.WorkspaceLaunchRefusedCode)
			}
			if err := pinned.CheckRiverPlacement(current.targetID, site.RiverContainerSite); err != nil {
				return "", core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", *request.ProfileID, current.targetID, err)
			}
			if refusal, refused := site.HarnessRefusal(pinned.Kind); refused {
				return "", core.RefusalPreconditionf("profile %s cannot launch on target %s: %s", *request.ProfileID, current.targetID, refusal)
			}
			return *request.ProfileID, nil
		}
		var bundle *core.ProjectBundle
		host.HasAdditionalMounts = resolved.AttachesDirectories
		if !bare && keeps {
			bundle = current.bundle
		}
		host.Placed = &server.PlacedHost{Config: config, Site: site, Bundle: bundle, Attached: host.HasAdditionalMounts}
		config.Profiles = profiles
	}
	apiBackend := r.quotaReportBackend()
	if apiBackend == nil {
		return "", errors.New("session selection backend is unavailable")
	}
	if request.ProfileID != nil {
		if profile, enabled := config.EnabledProfile(*request.ProfileID); enabled {
			provider, err := blocking(ctx, func() (core.QuotaProvider, error) {
				return profile.QuotaProvider(), nil
			})
			if err != nil {
				return "", err
			}
			// For a new session the previous account is a preference: the draw
			// below chooses again within the provider when the account has left
			// it or the draw's candidate source would leave it out for this
			// host, as it does an account that cannot launch this target or
			// workspace or whose login cannot be used.
			if provider == request.Provider {
				eligible, err := apiBackend.sessionProfileEligible(ctx, host, *request.ProfileID)
				if err != nil {
					return "", err
				}
				if eligible {
					return *request.ProfileID, nil
				}
			}
		}
	}
	backend, err := subagentBackendOf(apiBackend)
	if err != nil {
		return "", err
	}
	selected, err := server.ResolveProviderSessionSelection(ctx, backend, &config, request.Provider, nil, host)
	if err != nil {
		return "", err
	}
	// Browsing the remaining pages must not hold quota headroom.
	selected.Reservation.Release()
	return selected.ProfileID, nil
}

// Rust: `DashboardBackend::dashboard_startup`.
func (r *RuntimeState) DashboardStartup(ctx context.Context, clientID string, workspaceID string) (client.DashboardStartup, error) {
	stored, err := blocking(ctx, func() (dashboardStored, error) {
		return dashboardReadsDashboardStored(workspaceID)
	})
	if err != nil {
		return client.DashboardStartup{}, err
	}
	frame, err := r.runtimeChangesForSubagentParents(ctx, nil, false, stored.SubagentParents)
	if err != nil {
		return client.DashboardStartup{}, err
	}
	if frame.Kind != wiretypes.RuntimeFrameSnapshot || frame.Projection == nil {
		return client.DashboardStartup{}, errors.New("dashboard bootstrap did not produce a runtime snapshot")
	}
	cursor, projection := frame.Cursor, *frame.Projection
	records := projection.Records
	projection.Records = core.SnapshotMap[string, core.SessionRecord]{}
	projection.Records, err = blocking(ctx, func() (core.SnapshotMap[string, core.SessionRecord], error) {
		return clientReadFrontiers(records, clientID)
	})
	if err != nil {
		return client.DashboardStartup{}, err
	}
	queuedPrompts := map[string][]core.QueuedPrompt{}
	for id, prompts := range stored.QueuedPrompts {
		if projection.Records.ContainsKey(id) {
			queuedPrompts[id] = prompts
		}
	}
	return client.DashboardStartup{
		Runtime:             wiretypes.RuntimeBootstrap{Cursor: cursor, Projection: projection},
		Metadata:            stored.Metadata,
		PaneSizes:           stored.Layouts.PaneSizes,
		ConversationLayouts: stored.Layouts.ConversationLayouts,
		QueuedPrompts:       queuedPrompts,
	}, nil
}

// Rust: `DashboardBackend::workspace_layouts`.
func (r *RuntimeState) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error) {
	return blocking(ctx, func() (client.WorkspaceLayouts, error) { return workspaceLayouts(workspaceIDs) })
}

// Rust: `DashboardBackend::stored_session_metadata`.
func (r *RuntimeState) StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	return blocking(ctx, storedSessionMetadata)
}

// Rust: `DashboardBackend::stored_projection_tail`.
func (r *RuntimeState) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	return blocking(ctx, func() (*core.MaterializedSession, error) {
		session, _, err := store.LoadMaterializedProjectionTail(sessionID, items)
		if err == nil && session != nil {
			err = nameStoredMessages(session.Transcript)
		}
		return session, err
	})
}

// Rust: `DashboardBackend::stored_transcript_item`.
func (r *RuntimeState) StoredTranscriptItem(ctx context.Context, sessionID string, stableID string) (*core.TranscriptItem, error) {
	return blocking(ctx, func() (*core.TranscriptItem, error) {
		item, err := store.LoadMaterializedTranscriptItem(sessionID, stableID)
		if err != nil || item == nil {
			return item, err
		}
		items := []*core.TranscriptItem{item}
		err = nameStoredMessages(items)
		return items[0], err
	})
}

// Rust: `DashboardBackend::stored_agent_message_through`.
func (r *RuntimeState) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error) {
	return blocking(ctx, func() (*core.TranscriptItem, error) {
		return store.LoadMaterializedAgentItemThrough(sessionID, through)
	})
}

// Rust: `DashboardBackend::stored_session_summary`.
func (r *RuntimeState) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	return blocking(ctx, func() (*core.MaterializedSessionSummary, error) {
		return store.LoadMaterializedSessionSummary(sessionID)
	})
}

// Rust: `DashboardBackend::session_tail`.
func (r *RuntimeState) SessionTail(ctx context.Context, sessionID string, cursor wiretypes.RuntimeCursor) (wiretypes.SessionTailReply, error) {
	history := r.feed.Lock()
	reply := history.sessionTail(&cursor, sessionID)
	var parked *core.SessionRecord
	var state core.StateState
	if reply.Kind == wiretypes.SessionTailReplyNoTail {
		snapshot := history.snapshot(cursor.Sequence)
		if record := snapshot.Records.GetShared(sessionID); parkedRoot(record, &snapshot.Subagents) {
			parked = record
			state = core.StateState{Sessions: snapshot.Records, Subagents: snapshot.Subagents}
		}
	}
	r.feed.Unlock()
	if parked == nil {
		return reply, nil
	}
	tail, err := r.loadParkedTail(ctx, parked)
	if err != nil {
		return wiretypes.SessionTailReply{}, err
	}
	if tail == nil {
		// The session changed while loading. A newer conversation cannot
		// serve as the base for deltas from the requested cursor.
		return wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyResetRequired}, nil
	}
	named := namedTail(*tail, &state)
	return wiretypes.SessionTailReplyOf(&named), nil
}

// DecisionCardsAt is the open Decision Cards at cursor; false when the daemon
// no longer holds it.
func (r *RuntimeState) DecisionCardsAt(ctx context.Context, from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool, error) {
	changes, ok := r.decisionCardsAt(from, &cursor)
	return changes, ok, nil
}

// Rust: `DashboardBackend::resume_candidates`.
func (r *RuntimeState) ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	return r.resumeCandidates(ctx)
}

// Rust: `DashboardBackend::session_record_with_verdict`.
func (r *RuntimeState) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error) {
	capture, err := r.runtimePublication()
	if err != nil {
		return nil, err
	}
	record := capture.Records.GetShared(sessionID)
	if record == nil {
		return nil, nil
	}
	return &client.SessionRecordWithVerdict{Record: *record, Verdict: *capture.Verdicts.Index(sessionID)}, nil
}

// Rust: `DashboardBackend::go_startup_session`.
func (r *RuntimeState) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	record, found := r.goStartupSession(workspaceID, lastSessionID)
	if !found {
		return nil, nil
	}
	return &record, nil
}

func (r *RuntimeState) MarkActivityRead(_ context.Context, through uint64, incarnation string) (client.ActivityRead, error) {
	if incarnation != "" && incarnation != r.activity.incarnation {
		return client.ActivityRead{}, fmt.Errorf("Activity feed changed")
	}
	f, err := r.updateActivity(nil, nil, through)
	if err != nil {
		return client.ActivityRead{}, err
	}
	return client.ActivityRead{ReadThroughSeq: f.ReadThroughSeq, HighWaterSeq: f.HighWaterSeq}, nil
}

func (r *RuntimeState) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	return r.dismissNotification(ctx, sessionID, target)
}

// Rust: `DashboardBackend::attach`.
func (r *RuntimeState) Attach(ctx context.Context, clientID string) error {
	func() {
		attachments := r.attachments()
		defer r.attachmentsField.Unlock()
		(*attachments)[clientID] = attachment{renewed: time.Now()}
	}()
	r.everAttached.Store(true)
	return nil
}

// Rust: `DashboardBackend::detach`.
func (r *RuntimeState) Detach(ctx context.Context, clientID string) error {
	attachments := r.attachments()
	defer r.attachmentsField.Unlock()
	delete(*attachments, clientID)
	return nil
}

// Rust: `DashboardBackend::save_sidebar_size`.
func (r *RuntimeState) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	// Hold the configuration owner through persistence and publication:
	// an acknowledged save must be visible to the next dashboard.
	inactivity := r.configMutation.Lock()
	defer r.configMutation.Unlock()
	config, err := blocking(ctx, func() (core.Config, error) {
		config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.SidebarSize = size
			return struct{}{}, nil
		})
		return config, err
	})
	if err != nil {
		return err
	}
	r.configureInactivity(inactivity, config.Advanced.AutoAfkMinutes)
	reviewConfig := r.reviewConfig.Lock()
	*reviewConfig = config.Review
	r.reviewConfig.Unlock()
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	r.publishRevision()
	return nil
}

// Rust: `DashboardBackend::save_workspace_pane_sizes`.
func (r *RuntimeState) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SaveWorkspacePaneSizes(workspaceID, sizes)
	})
	return err
}

// Rust: `DashboardBackend::save_workspace_layout`.
func (r *RuntimeState) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SaveWorkspaceLayout(workspaceID, layout)
	})
	return err
}

// Rust: `DashboardBackend::set_session_title`.
func (r *RuntimeState) SetSessionTitle(ctx context.Context, sessionID string, title string) (string, error) {
	renamed, err := blocking(ctx, func() (string, error) {
		controllerArg, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		return controllerArg.RenameSession(sessionID, title)
	})
	if err != nil {
		return "", err
	}
	refreshRuntimeController(ctx, r)
	return renamed, nil
}

// Rust: `DashboardBackend::set_session_notifications_ignored`.
func (r *RuntimeState) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, change core.NotificationIgnoreChange) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		controllerArg, err := controller.ControllerLoad()
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, controllerArg.SetSessionNotificationsIgnored(sessionID, change)
	})
	if err != nil {
		return err
	}
	refreshRuntimeController(ctx, r)
	return nil
}

// Rust: `DashboardBackend::set_session_workspace`.
func (r *RuntimeState) SetSessionWorkspace(ctx context.Context, sessionID string, workspaceID string) error {
	if sessionruntime.MoveOwnsSession(sessionID) {
		return core.RefusalPreconditionf("session is moving; change its workspace after Move finishes")
	}
	_, err := blocking(ctx, func() (struct{}, error) {
		controllerArg, err := controller.ControllerLoad()
		if err != nil {
			return struct{}{}, err
		}
		_, err = controllerArg.SetSessionWorkspace(sessionID, workspaceID)
		return struct{}{}, err
	})
	if err != nil {
		return err
	}
	refreshRuntimeController(ctx, r)
	return nil
}

// Rust: `DashboardBackend::set_session_container_settings`.
func (r *RuntimeState) SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error) {
	result, err := r.setContainerSettings(ctx, sessionID, core.ContainerSettingsChange{
		ResourceAllocation:    settings.ResourceAllocation,
		Mounts:                settings.Mounts,
		ForgottenMountSources: settings.ForgottenMountSources,
	}, nil)
	return client.ContainerSettingsResponse{Preview: result.preview}, err
}

// dashboardBackend is the runtime as the server's `DashboardBackend`. Rust
// implements the trait on the runtime itself; in Go three of the trait's
// methods cannot be the runtime's own, so the trait is answered through this
// wrapper, which takes every other method from the runtime:
//
//   - `RecordOperatorActivity`: the runtime's inherent one (no result) and the
//     trait's (with an error) share a name.
//   - `RunFirstRunSetup`: the runtime answers `(report, found, error)`, the
//     trait's `Option<FirstRunSetupReport>` is a nil pointer.
//   - `SetupWarmProfileCapabilities`: the server's name for the trait's
//     `warm_profile_capabilities`, which the runtime keeps under its own name
//     beside the sub-agent backend's method of that name.
//
// `SessionTextSearch` and `SetOperatorAway` of the runtime already are the
// trait's methods, which Rust only delegates to.
type dashboardBackend struct {
	*RuntimeState
}

// Rust: `DashboardBackend::record_operator_activity`.
func (d dashboardBackend) RecordOperatorActivity(ctx context.Context) error {
	d.RuntimeState.RecordOperatorActivity(ctx)
	return nil
}

// Rust: `SetupOperations::run_first_run_setup`.
func (d dashboardBackend) RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (*client.FirstRunSetupReport, error) {
	report, found, err := d.RuntimeState.RunFirstRunSetup(ctx, request, shutdown)
	if err != nil || !found {
		return nil, err
	}
	return &report, nil
}

// Rust: `SetupOperations::warm_profile_capabilities`.
func (d dashboardBackend) SetupWarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error {
	return d.RuntimeState.WarmProfileCapabilities(ctx, request)
}

// ReloadConfig installs a configuration saved through the viewer's settings
// routes before the response returns, so an immediate follow-up such as
// opening the new profile's sign-in terminal sees it.
func (d dashboardBackend) ReloadConfig(ctx context.Context) error {
	return d.RuntimeState.ReloadController(ctx)
}

// PrepareManagedProfile installs the pinned harness for a managed profile
// before the viewer opens its sign-in terminal.
func (d dashboardBackend) PrepareManagedProfile(ctx context.Context, profile core.HarnessProfile) error {
	return accounts.PrepareManagedProfile(ctx, &profile)
}

// dashboardBackend satisfies `server.DashboardBackend`, checked by the
// compiler rather than by an assertion when the runtime is exported.
var _ server.DashboardBackend = dashboardBackend{}

// asDashboardBackend is the runtime as `Arc<dyn DashboardBackend>`.
func (r *RuntimeState) asDashboardBackend() dashboardBackend {
	return dashboardBackend{r}
}

func (r *RuntimeState) PriorityAction(ctx context.Context, request core.PriorityActionRequest) (core.PriorityActionResult, error) {
	return r.priorityAction(ctx, request)
}
