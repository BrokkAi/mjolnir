// Port of mj-daemon/src/daemon/create.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type createDefaults int

const (
	createDefaultsInteractive createDefaults = iota
	createDefaultsHarness
)

// How long creating a parent's report root on its target may take.
const reportRootTimeout time.Duration = 60 * time.Second

var orchestratorRegisteredTestHook atomic.Pointer[func(context.Context)]

func (r *RuntimeState) startCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	return r.startCreateSessionWithDefaults(ctx, request, createDefaultsInteractive)
}

// The profile a bare `mj new` was load-balanced to, with the backend that
// then queues its model and effort.
type primarySelection struct {
	selected server.SubagentSelection
	backend  server.SubagentBackend
}

// copiedDrawPolicy prefers native-capable harnesses when no straightforward
// choice is configured for Mjolnir, matching the baseline copy preflight
// without invoking catalog discovery. Inner creation still validates the
// requested policy (including pinned overrides) and reports any downgrade.
func copiedDrawPolicy(config *core.Config, requested *core.SubagentPolicy) *core.SubagentPolicy {
	if requested.WorkersEnabled() && len(config.Subagents.EffectiveChoices(*requested, core.SubagentTaskTypeStraightforward)) == 0 {
		return &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	}
	return requested
}

func (r *RuntimeState) startCreateSessionWithDefaults(ctx context.Context, request client.CreateSessionRequest, defaults createDefaults, initial ...store.StartupStepEntry) (client.RegisteredSession, error) {
	var placement createPlacement
	var primary *primarySelection
	var providerReservation server.ReservationSlot
	var placementNotices []l10n.Message
	if request.ProviderOfProfile != nil && (request.ProfileID != "" || request.Provider != nil) {
		return client.RegisteredSession{}, core.RefusalUnusablef("provider_of_profile cannot be combined with profile_id or provider")
	}
	// A reservation not committed to a session on the way out goes back, as
	// dropping the slot does in Rust.
	defer func() {
		providerReservation.Release()
		if primary != nil {
			primary.selected.Reservation.Release()
		}
	}()
	if request.ProfileID == "" || request.Provider != nil || request.ProviderOfProfile != nil {
		// A copy, an unpinned provider and primary choose among profiles; a
		// pinned provider considers only the profile the request names.
		placement.alternatives = request.ProviderOfProfile != nil || request.ProfileID == ""
		config, err := blocking(ctx, store.LoadConfig)
		if err != nil {
			return client.RegisteredSession{}, creationPreparationError(err)
		}
		placement.config = &config
		apiBackend := r.quotaReportBackend()
		if apiBackend == nil {
			return client.RegisteredSession{}, errors.New("session selection backend is unavailable")
		}
		backend, err := subagentBackendOf(apiBackend.forLaunch(r, &config))
		if err != nil {
			return client.RegisteredSession{}, creationPreparationError(err)
		}
		defaultEmptyTitle := core.DefaultSessionTitle(request.ProjectDirectory, request.BundleID, "")
		// A drawn placement may land on a harness without native sub-agents,
		// where a requested Native policy can only mean None.
		normalizeNative := func(request *client.CreateSessionRequest) {
			if request.Subagents != nil && request.Subagents.Mode == core.SubagentPolicyNative {
				if profile, enabled := config.EnabledProfile(request.ProfileID); enabled && !profile.Kind.HasNativeSubagents() {
					request.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNone}
					placementNotices = append(placementNotices, l10n.Msg(
						"Disabled native sub-agents for this session: selected profile %s (%s) does not support native sub-agents.",
						request.ProfileID, profile.Kind.DisplayName()))
				}
			}
		}
		applyChosenProfile := func(request *client.CreateSessionRequest, profileID string) {
			if strings.TrimSpace(request.Title) == "" || strings.HasSuffix(request.Title, " ()") || request.Title == defaultEmptyTitle {
				request.Title = core.DefaultSessionTitle(request.ProjectDirectory, request.BundleID, profileID)
			}
			request.ProfileID = profileID
		}
		host := server.NewSessionHost(request.TargetTemplateID, request.BundleID, request.ProjectDirectory, request.AdditionalMounts, request.NoGithubCredentials)
		if request.ProviderOfProfile != nil {
			drawPolicy := copiedDrawPolicy(&config, request.Subagents)
			selected, notice, err := server.ResolveCopiedSessionPlacement(ctx, backend, &config, *request.ProviderOfProfile, drawPolicy, host)
			if err != nil {
				return client.RegisteredSession{}, creationPreparationError(err)
			}
			providerReservation = selected.Reservation
			if notice != nil {
				placementNotices = append(placementNotices, *notice)
			}
			applyChosenProfile(&request, selected.ProfileID)
			normalizeNative(&request)
		} else if request.Provider != nil {
			// The wizard resolves a provider before editing profile-specific
			// settings. Admission validates and reserves that exact placement
			// against the final target and current quota without reselecting it.
			selected, err := server.ResolvePinnedProviderSessionSelection(ctx, backend, &config, request.Provider, request.Subagents, host, request.ProfileID)
			if err != nil {
				return client.RegisteredSession{}, creationPreparationError(err)
			}
			providerReservation = selected.Reservation
			applyChosenProfile(&request, selected.ProfileID)
			normalizeNative(&request)
		} else {
			if !config.Subagents.PrimaryConfigured() {
				return client.RegisteredSession{}, errors.New("Auto (Primary) requires at least one entry in [[subagents.primary]]")
			}
			selected, err := server.ResolvePrimarySessionSelection(ctx, host, backend, nil, config.Subagents.PrimaryChoices(), request.Subagents)
			if err != nil {
				return client.RegisteredSession{}, creationPreparationError(err)
			}
			primary = &primarySelection{selected: selected, backend: backend}
			applyChosenProfile(&request, selected.ProfileID)
		}
	}

	if primary != nil {
		placement.expectedHarness = core.CloneHarness(&primary.selected.SelectedHarness)
	}
	allowFallback := request.ProviderOfProfile != nil || (primary != nil && primary.selected.DelegationFallback)
	registered, _, createNotices, err := r.startCreateSessionInner(ctx, request, NewLifecycleControl(), nil, defaults, allowFallback, &placement, core.ContainerSizeOverride{}, false, initial...)
	if err != nil {
		return client.RegisteredSession{}, err
	}
	sessionID := registered.Session.ID
	providerReservation.CommitSession(&sessionID)
	// What creation changed is one notice: the dashboard shows the latest
	// notice in one slot, so separate ones would hide all but the last.
	if primary != nil {
		primary.selected.Reservation.CommitSession(&sessionID)
		followup := store.StartFollowup{Model: &primary.selected.Model, Effort: primary.selected.Effort}
		if err := primary.backend.StartFollowup(context.WithoutCancel(ctx), sessionID, followup); err != nil {
			slog.Warn("failed to queue selected primary model/effort after creating session",
				"session_id", sessionID, "model", primary.selected.Model, "effort", primary.selected.Effort, "error", err)
			placementNotices = append(placementNotices, l10n.Msg(
				"Session created on profile %s, but applying primary model %s failed (%s). Select the model manually in the session.",
				registered.Session.LastProfile, primary.selected.Model, errorChainText(err)))
		}
	}
	placementNotices = append(placementNotices, createNotices...)
	// A request for a worktree when available got none, because Mjolnir
	// found no committed checkout. First, and short, so a one-line footer shows it.
	if reason, plain := registered.Session.Project.PrimaryPlainDirectory(); request.ManagedWorktreeWhenAvailable && plain {
		placementNotices = append([]l10n.Message{plainDirectoryNotice(reason)}, placementNotices...)
	}
	if len(placementNotices) > 0 {
		r.pushCreationNoticeMsg(sessionID, joinNotices(placementNotices))
	}
	return registered, nil
}

func parentProjectCloneableInContainer(project *core.ProjectBundleSnapshot) bool {
	if project == nil || len(project.Bundle.Repositories) == 0 || project.PrimaryIsPlainDirectory() {
		return false
	}
	for i := range project.Bundle.Repositories {
		if _, ok := project.RecordedSource(&project.Bundle.Repositories[i]); !ok {
			return false
		}
	}
	return true
}

func (r *RuntimeState) startOrchestratorSession(ctx context.Context, parentID string, request core.SubagentToolRequest, prepared *store.PreparedDelegation) (controller.OrchestratorRegistration, error) {
	spawn, isSpawn := request.Action.(core.SubagentToolActionSpawnOrchestrator)
	if !isSpawn {
		return controller.OrchestratorRegistration{}, errors.New("expected an orchestrator spawn")
	}
	taskName, instructions, target, repos := spawn.TaskName, spawn.Instructions, spawn.Target, spawn.Repos
	requestID := request.RequestID
	existing, err := blocking(ctx, func() (*core.SubagentRecord, error) {
		return store.LookupSubagentRequest(parentID, core.SubagentKindWorker.RequestKey(requestID))
	})
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	if existing != nil {
		return r.finishOrchestratorRegistration(ctx, controller.OrchestratorRegistration{Relation: *existing})
	}

	projection, err := r.runtimePublication()
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	parent := projection.Records.GetShared(parentID)
	if parent == nil {
		return controller.OrchestratorRegistration{}, errors.New("unknown parent session")
	}
	if parent.Subagents == nil || !parent.Subagents.OrchestratorsEnabled() {
		return controller.OrchestratorRegistration{}, errors.New("orchestrators are not enabled for this session")
	}
	policy := parent.Subagents
	if projection.Subagents.ContainsKey(parentID) {
		return controller.OrchestratorRegistration{}, errors.New("only top-level sessions can spawn orchestrators")
	}
	if !parent.State.CanReceiveChildWork() {
		return controller.OrchestratorRegistration{}, errors.New("parent is no longer accepting child work")
	}
	if strings.TrimSpace(taskName) == "" {
		return controller.OrchestratorRegistration{}, errors.New("sub-agent task name cannot be empty")
	}
	if strings.TrimSpace(instructions) == "" {
		return controller.OrchestratorRegistration{}, errors.New("sub-agent instructions cannot be empty")
	}

	targetID := parent.TargetTemplateID
	if target != nil {
		targetID = *target
	}
	config := *projection.Metadata.Config.Get()
	template, err := config.EnsureTargetEnabled(targetID)
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	if err := checkEc2Launch(ctx, config.Ec2TargetOperation(targetID), targetID); err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	if err := controller.RequireManagedCloneTarget(template); err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	bare := core.IsBareProjectTarget(template)
	directory := spawn.ProjectDirectory
	if directory != nil && repos != nil {
		return controller.OrchestratorRegistration{}, errors.New("repos and project_directory are mutually exclusive")
	}
	if !bare && (directory != nil || spawn.At != nil || spawn.Branch != nil) {
		return controller.OrchestratorRegistration{}, errors.New("project_directory, at and branch require a bare target")
	}
	if bare && directory != nil && targetID != parent.TargetTemplateID {
		return controller.OrchestratorRegistration{}, fmt.Errorf("project_directory on bare target %s requires the parent's target %s", core.RustDebugString(targetID), core.RustDebugString(parent.TargetTemplateID))
	}
	if repos != nil {
		if len(*repos) == 0 {
			return controller.OrchestratorRegistration{}, errors.New("repos must contain at least one repository URL")
		}
		for _, url := range *repos {
			if err := core.ValidateNetworkURL(url); err != nil {
				return controller.OrchestratorRegistration{}, fmt.Errorf("invalid repository URL: %w", err)
			}
		}
	}
	if bare && directory == nil {
		directory = core.SourceProjectDirectory(parent.RecordCheckout())
		if repos != nil || targetID != parent.TargetTemplateID || directory == nil {
			advice := "Please configure and choose a container target"
			for _, candidate := range config.EnabledTargets() {
				if core.IsContainerTarget(candidate) {
					advice = "Use list_targets to choose an enabled container target"
					break
				}
			}
			if repos != nil {
				advice += " for repository URLs"
			} else if !parentProjectCloneableInContainer(parent.Project) {
				advice += " and supply repos with repository URLs"
			}
			return controller.OrchestratorRegistration{}, fmt.Errorf("Bare target %s requires an existing project directory. %s", core.RustDebugString(targetID), advice)
		}
	}

	const noCloneableProject = "parent has no cloneable project bundle. Supply repos with repository URLs on a container target"
	var launchProject *controller.LaunchProject
	bundleID, project := parent.BundleID, parent.Project
	var bundleSize *core.HostContainerSize
	noGithubCredentials := parent.NoGithubCredentials || spawn.NoGithubCredentials
	if repos != nil {
		launchProject, err = prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(ctx context.Context, executor core.CancellableProcessExecutor) (*controller.LaunchProject, error) {
			project, err := prepareLaunchProject(config, targetID, *repos, false, executor)
			if err != nil {
				return nil, err
			}
			return project, validateLaunchGithub(ctx, &project.Config, project.BundleID, noGithubCredentials, executor)
		})
		if err != nil {
			return controller.OrchestratorRegistration{}, err
		}
		bundleID, project = launchProject.BundleID, &launchProject.Project
		bundleSize = launchProject.Config.BundleContainerSize(bundleID)
	} else if bare {
		if spawn.ProjectDirectory == nil && project.PrimaryIsPlainDirectory() {
			return controller.OrchestratorRegistration{}, errors.New(noCloneableProject)
		}
		if err := core.ValidateAbsoluteInput(*directory); err != nil {
			return controller.OrchestratorRegistration{}, fmt.Errorf("project_directory: %w", err)
		}
		// The directory's own catalog ID is assigned in the child transaction.
		bundleID, project = "", nil
	} else {
		if !parentProjectCloneableInContainer(project) {
			return controller.OrchestratorRegistration{}, errors.New(noCloneableProject)
		}
		bundleSize = config.BundleContainerSize(bundleID)
	}
	sizing, sized := snapshotTargetContainerSizing(template, &projection.Metadata, targetID, bundleSize)
	if sized {
		// The published-resolution size is checked now, before placement
		// selection; admission re-resolves against its own capacity sample
		// and re-checks the clamped result there.
		published := core.SessionResourceAllocationContainer(sizing.def)
		if err := published.ValidateMinimumUsefulContainer(); err != nil {
			return controller.OrchestratorRegistration{}, err
		}
	}
	durable := prepared != nil
	var selection *store.PreparedSpawn
	if prepared != nil {
		selection = prepared.Spawn
	}
	var reservation server.ReservationSlot
	// A placement not committed to the child on the way out goes back.
	defer func() { reservation.Release() }()
	if selection == nil {
		apiBackend := r.quotaReportBackend()
		if apiBackend == nil {
			return controller.OrchestratorRegistration{}, errors.New("orchestrator placement backend is unavailable")
		}
		backend, err := subagentBackendOf(apiBackend)
		if err != nil {
			return controller.OrchestratorRegistration{}, err
		}
		selected, err := server.ResolveSubagentPolicySelection(ctx, server.CandidateHost{TargetTemplateID: targetID, NoGithubCredentials: noGithubCredentials}, backend, parent.LastProfile, policy, core.SubagentTaskTypeOrchestrator)
		if err != nil {
			return controller.OrchestratorRegistration{}, server.RefusalFromFailure(err, l10n.Message{})
		}
		reservation = selected.Reservation
		chosen := store.PreparedSpawn{
			Harness:   &selected.SelectedHarness,
			ProfileID: selected.ProfileID,
			Model:     selected.Model,
			Effort:    selected.Effort,
			FastMode:  selected.FastMode,
			Prompt:    instructions,
		}
		if durable {
			chosen, err = blocking(ctx, func() (store.PreparedSpawn, error) {
				return store.PrepareDelegationSpawn(parentID, requestID, chosen)
			})
			if err != nil {
				return controller.OrchestratorRegistration{}, err
			}
		}
		selection = &chosen
	}
	// Read the source even for legacy parents that have no project snapshot.
	var registerDirectory store.RegisterProject
	if directory != nil {
		source, err := prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(_ context.Context, executor core.CancellableProcessExecutor) (*controller.PreparedDirectoryProject, error) {
			probe := executor.WithIdentityProbeTimeout(reportRootTimeout)
			loaded := controller.ConfigOnlyController(config)
			path, err := loaded.ResolveInputPath(targetID, *directory, probe)
			if err != nil {
				return nil, err
			}
			// Local resolution classifies unborn repositories itself. SSH
			// checks for a commit separately from resolving the identity.
			if _, remote := template.(core.TargetTemplateSshBare); remote {
				if err := loaded.ValidateProjectDirectory(targetID, path, probe); err != nil {
					return nil, err
				}
			}
			return controller.PrepareDirectoryProject(template, path, probe)
		})
		if err != nil {
			return controller.OrchestratorRegistration{}, fmt.Errorf("project_directory: %w", err)
		}
		if source.Plain != "" {
			if spawn.ProjectDirectory == nil {
				return controller.OrchestratorRegistration{}, errors.New(noCloneableProject)
			}
			return controller.OrchestratorRegistration{}, errors.New("project_directory must be a Git checkout with a commit to create a managed clone")
		}
		directory, project, registerDirectory = &source.Directory, source.Project, source.Register
	}
	// Admission resolves the child's default from its own capacity sample; the
	// allocation it returns is the one the placement below stores on the child.
	capacity, err := r.admitContainerLaunch(ctx, containerLaunch{targetID: targetID, defaultForBundle: &bundleID, launchProject: launchProject})
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	defer capacity.Drop()
	upgradeWork, err := core.UpgradeActivity("orchestrator admission")
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	defer upgradeWork.Release()
	registered, err := blocking(context.WithoutCancel(ctx), func() (controller.OrchestratorRegistration, error) {
		loaded, err := r.controllerLoader()
		if err != nil {
			return controller.OrchestratorRegistration{}, err
		}
		if err := ec2LaunchRefusal(loaded.Config.Ec2TargetOperation(targetID), targetID); err != nil {
			return controller.OrchestratorRegistration{}, err
		}
		if err := capacity.validateDestination(&loaded.Config, targetID); err != nil {
			return controller.OrchestratorRegistration{}, err
		}
		if launchProject != nil {
			if _, err := launchProject.Apply(&loaded.Config); err != nil {
				return controller.OrchestratorRegistration{}, err
			}
		}
		if directory != nil && !core.ValueEqual(template, loaded.Config.Targets[targetID]) {
			return controller.OrchestratorRegistration{}, core.RefusalPreconditionf("Target %s configuration changed during launch admission", targetID)
		}
		model := selection.Model
		return loaded.RegisterOrchestratorWithManager(sessiontypes.RegisterSubagentRequest{
			SpawnWorktree:       nil,
			Kind:                core.SubagentKindWorker,
			Orchestrator:        true,
			ReviewerLaunch:      nil,
			ParentSessionID:     parentID,
			TaskName:            taskName,
			ExpectedHarness:     selection.Harness,
			ProfileID:           selection.ProfileID,
			Model:               &model,
			Effort:              selection.Effort,
			FastMode:            selection.FastMode,
			WorkingDirectory:    "",
			InitialPrompt:       selection.Prompt,
			RequestKey:          requestID,
			ReportRoot:          nil,
			Category:            core.SubagentTaskTypeOrchestrator.ID(),
			NoGithubCredentials: spawn.NoGithubCredentials,
		}, controller.OrchestratorPlacement{
			TargetID:           targetID,
			BundleID:           bundleID,
			LaunchProject:      launchProject,
			Project:            project,
			Directory:          directory,
			RegisterDirectory:  registerDirectory,
			At:                 spawn.At,
			Branch:             spawn.Branch,
			Allocation:         capacity.allocation,
			MachineFingerprint: capacity.machineFingerprint,
		}, &r.sessionManager)
	})
	if err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	if registered.Created {
		reservation.CommitSession(&registered.Relation.ChildSessionID)
	}
	capacity.Drop()
	return r.finishOrchestratorRegistration(ctx, registered)
}

// The initial lookup and a concurrent winner at the writer are both replays.
// Only the request that registered the child can fail it on a scheduling error.
func (r *RuntimeState) finishOrchestratorRegistration(ctx context.Context, registered controller.OrchestratorRegistration) (controller.OrchestratorRegistration, error) {
	needsProvisioning := registered.Created
	if registered.Created {
		runSuspendTestHook(ctx, &orchestratorRegisteredTestHook)
	} else {
		session, found := r.SessionRecord(registered.Relation.ChildSessionID)
		needsProvisioning = !found || session.State == core.SessionStateProvisioning
	}
	if err := r.finishSubagentRegistration(ctx, &registered.Relation, needsProvisioning, registered.Created); err != nil {
		return controller.OrchestratorRegistration{}, err
	}
	return registered, nil
}

// Register and start a child worker on its parent's existing target.
//
// Once the registration has committed, any failure before the worker's
// own lifecycle takes over leaves a `Provisioning` child that nothing
// owns. One match on that stretch moves such a child to `Error`, so the
// parent sees a failed child and the oracle's one-live-oracle rule frees
// its slot.
// childReportPreparation identifies the host and the record whose target was prepared.
type childReportPreparation struct {
	sessionID string
	locator   *core.TargetsTargetLocator
}

func childReportLocation(loaded *controller.Controller, request sessiontypes.RegisterSubagentRequest) (childReportPreparation, error) {
	existing, err := store.LookupSubagentRequest(request.ParentSessionID, request.Kind.RequestKey(request.RequestKey))
	if err != nil {
		return childReportPreparation{}, err
	}
	id := request.ParentSessionID
	if existing != nil {
		child := loaded.State.Sessions.GetShared(existing.ChildSessionID)
		if child == nil || child.State != core.SessionStateProvisioning {
			return childReportPreparation{}, nil
		}
		id = existing.ChildSessionID
	}
	reportBearing := request.Kind != core.SubagentKindReviewer || request.ReportRoot != nil
	if !reportBearing && existing != nil {
		report, err := store.LoadSubagentReport(existing.ChildSessionID)
		if err != nil {
			return childReportPreparation{}, err
		}
		reportBearing = report.ReportDir != nil
	}
	if !reportBearing {
		return childReportPreparation{}, nil
	}
	session := loaded.State.Sessions.GetShared(id)
	if session == nil {
		return childReportPreparation{}, nil
	}
	if session.Target == nil {
		return childReportPreparation{sessionID: id, locator: windowsCreateDestination(loaded, id)}, nil
	}
	backend, err := targets.BackendLocator(session.Target, session, &loaded.Config)
	if err != nil {
		return childReportPreparation{}, err
	}
	windows, ok := targets.WindowsTargetOf(&backend)
	if !ok || windows.Local() {
		return childReportPreparation{sessionID: id}, nil
	}
	// Remote Windows report preparation connects before registration.
	if existing == nil {
		if err := ec2LaunchRefusal(core.Ec2RuntimeOperation(session.TargetRuntime), session.TargetTemplateID); err != nil {
			return childReportPreparation{}, err
		}
	}
	return childReportPreparation{sessionID: id, locator: &backend}, nil
}

func sameChildReportHost(a, b childReportPreparation) bool {
	if a.sessionID != b.sessionID {
		return false
	}
	if a.locator == nil || b.locator == nil {
		return a.locator == nil && b.locator == nil
	}
	return reflect.DeepEqual(a.locator.SSH, b.locator.SSH)
}

func prepareChildReportHost(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (childReportPreparation, error) {
	for {
		location, err := blocking(ctx, func() (childReportPreparation, error) {
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return childReportPreparation{}, err
			}
			return childReportLocation(&loaded, request)
		})
		if err != nil {
			return childReportPreparation{}, err
		}
		if location.locator != nil {
			_, err = prepareBeforeAdmission(ctx, nil, nil, 0, func(ctx context.Context, executor core.CancellableProcessExecutor) (struct{}, error) {
				return struct{}{}, workerstaging.PrepareWindowsCleanupWorker(ctx, executor, location.locator)
			})
		}
		current, checkErr := blocking(ctx, func() (childReportPreparation, error) {
			loaded, loadErr := controller.ControllerLoad()
			if loadErr != nil {
				return childReportPreparation{}, loadErr
			}
			return childReportLocation(&loaded, request)
		})
		if checkErr != nil {
			return childReportPreparation{}, checkErr
		}
		if !sameChildReportHost(location, current) {
			continue
		}
		return location, err
	}
}

// ReplaySubagent never creates a child, even if a registration disappears
// while preparing the host. A miss lets the HTTP caller select a placement.
func (r *RuntimeState) ReplaySubagent(ctx context.Context, parent string, kind core.SubagentKind, key string) (*core.SubagentRecord, error) {
	return r.startSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{
		ParentSessionID: parent, Kind: kind, RequestKey: key,
	}, true)
}

func (r *RuntimeState) StartSubagentSession(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	relation, err := r.startSubagentSession(ctx, request, false)
	if err != nil {
		return core.SubagentRecord{}, err
	}
	return *relation, nil
}

func lookupSubagentRequest(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (*core.SubagentRecord, error) {
	return blocking(ctx, func() (*core.SubagentRecord, error) {
		return store.LookupSubagentRequest(request.ParentSessionID, request.Kind.RequestKey(request.RequestKey))
	})
}

func (r *RuntimeState) startSubagentSession(ctx context.Context, request sessiontypes.RegisterSubagentRequest, replayOnly bool) (*core.SubagentRecord, error) {
	for {
		attempt := request
		if replayOnly {
			existing, err := lookupSubagentRequest(ctx, request)
			if err != nil || existing == nil {
				return nil, err
			}
			attempt.Orchestrator = existing.Orchestrator
		}
		prepared, err := prepareChildReportHost(ctx, attempt)
		if err != nil {
			return nil, err
		}
		relation, err := r.startSubagentSessionPrepared(ctx, attempt, prepared, replayOnly)
		if errors.Is(err, errWindowsCreateDestinationChanged) {
			continue
		}
		return relation, err
	}
}

func (r *RuntimeState) startSubagentSessionPrepared(ctx context.Context, request sessiontypes.RegisterSubagentRequest, prepared childReportPreparation, replayOnly bool) (*core.SubagentRecord, error) {
	// Another request may have registered the child during host preparation.
	// Durable work must finish scheduling during drain. Only new work defers.
	existing, err := lookupSubagentRequest(ctx, request)
	if err != nil || (replayOnly && existing == nil) {
		return nil, err
	}
	var upgradeWork *core.UpgradeWork
	if existing != nil {
		request.Orchestrator = existing.Orchestrator
		upgradeWork, err = core.UpgradeActivity("subagent admission")
	} else {
		upgradeWork, err = core.UpgradeActivityUnlessDraining("subagent admission")
	}
	if err != nil {
		return nil, err
	}
	defer upgradeWork.Release()
	if core.RegistrationIsGated(request.Orchestrator) {
		if gate := r.borrowerRegistrationGate(request.ParentSessionID); gate != nil {
			if _, acquired := gate.TryRLock(); !acquired {
				return nil, core.RefusalPrecondition(core.RepairRefusal(request.Kind).Error())
			}
			// Held through `finishSubagentRegistration`, which publishes the
			// child through `ReloadController` and cleans up newly registered
			// children on any failure.
			defer gate.RUnlock()
		}
	}
	if existing == nil {
		identity, targetID := withOwner2(r, func(owner *runtimeStateOwner) (string, string) {
			return recordedCreateIdentity(owner.controller().State.Sessions.GetShared(request.ParentSessionID))
		})
		op, _ := core.Ec2IdentityOperation(identity, core.Ec2RecordsDir())
		if err := checkEc2Launch(ctx, op, targetID); err != nil {
			return nil, err
		}
		releaseRecordedEc2, err := r.acquireRecordedEc2AdmissionGuard(identity, targetID)
		if err != nil {
			return nil, err
		}
		defer releaseRecordedEc2()
	}
	type registration struct {
		relation          core.SubagentRecord
		needsProvisioning bool
		registeredHere    bool
	}
	registered, err := blocking(ctx, func() (registration, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return registration{}, err
		}
		current, err := childReportLocation(&loaded, request)
		if err != nil {
			return registration{}, err
		}
		if !sameChildReportHost(prepared, current) {
			return registration{}, errWindowsCreateDestinationChanged
		}
		currentExisting, err := store.LookupSubagentRequest(request.ParentSessionID, request.Kind.RequestKey(request.RequestKey))
		if err != nil {
			return registration{}, err
		}
		// If the registration changed, choose the gate and upgrade
		// activity again for the current child or a fresh start.
		if (existing == nil) != (currentExisting == nil) ||
			(existing != nil && currentExisting.ChildSessionID != existing.ChildSessionID) {
			return registration{}, errWindowsCreateDestinationChanged
		}
		if currentExisting != nil {
			child := loaded.State.Sessions.GetShared(currentExisting.ChildSessionID)
			needsProvisioning := child != nil && child.State == core.SessionStateProvisioning
			if needsProvisioning {
				if err := controller.RecoverRegisteredSubagentStartup(currentExisting, request.FastMode); err != nil {
					return registration{}, err
				}
			}
			return registration{relation: *currentExisting, needsProvisioning: needsProvisioning}, nil
		}
		// The parent's report root is made before the child exists, so the
		// child's first prompt can name its own directory under it. A
		// request run again after a restart finds the same root.
		executor := core.CancellableProcessExecutorWithTimeout(reportRootTimeout)
		if request.Kind != core.SubagentKindReviewer {
			root, err := loaded.PrepareSubagentReportRoot(request.ParentSessionID, &executor)
			if err != nil {
				return registration{}, fmt.Errorf("create the sub-agent report directory: %w", err)
			}
			request.ReportRoot = &root
		}
		relation, created, err := loaded.RegisterSubagentWithManager(request, &r.sessionManager)
		if err != nil {
			return registration{}, err
		}
		if !created {
			// Another request registered the child after we loaded the parent.
			// Prepare the winning child's host and recover its startup on replay.
			return registration{}, errWindowsCreateDestinationChanged
		}
		return registration{relation: relation, needsProvisioning: true, registeredHere: true}, nil
	})
	if err != nil {
		return nil, err
	}
	if err := r.finishSubagentRegistration(ctx, &registered.relation, registered.needsProvisioning, registered.registeredHere); err != nil {
		return nil, err
	}
	return &registered.relation, nil
}

func (r *RuntimeState) finishSubagentRegistration(ctx context.Context, relation *core.SubagentRecord, needsProvisioning bool, registeredHere bool) error {
	if err := r.startRegisteredSubagent(ctx, relation, needsProvisioning); err != nil {
		if registeredHere {
			r.failUnstartedSubagent(ctx, relation.ChildSessionID, err)
		}
		if reloadErr := r.ReloadController(ctx); reloadErr != nil {
			slog.Warn("could not reload the controller after a sub-agent failed to start",
				"child_session_id", relation.ChildSessionID, "error", errorChainText(reloadErr))
		}
		if promptErr := r.reconcileParentReports(ctx, relation.ParentSessionID); promptErr != nil {
			slog.Warn("could not enqueue the parent's finished child reports after provisioning failure",
				"child_session_id", relation.ChildSessionID, "parent_session_id", relation.ParentSessionID, "error", errorChainText(promptErr))
		}
		return err
	}
	return nil
}

// Everything a registered child needs before its own lifecycle owns it:
// publishing the registration, queueing its first delivery, and admitting
// the lifecycle that provisions it. The lifecycle records its own
// failures.
func (r *RuntimeState) startRegisteredSubagent(ctx context.Context, relation *core.SubagentRecord, needsProvisioning bool) error {
	if err := r.ReloadController(ctx); err != nil {
		return err
	}
	childID := relation.ChildSessionID
	delivery, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(childID) })
	if err != nil {
		return err
	}
	if delivery != nil {
		r.startPersistedStartupDelivery(childID)
	}
	if !needsProvisioning {
		if launch := relation.ReviewerLaunch; launch != nil {
			steps, err := blocking(ctx, func() ([]store.StartupDelivery, error) { return store.LoadLatestStartupGroup(childID) })
			if err != nil {
				return err
			}
			state, known := r.SessionState(childID)
			if len(steps) == 0 && known && (state == core.SessionStateRunning || state == core.SessionStateDisconnected) {
				// An older Create could reach Running before the review
				// host queued its brief. The running worker can only take
				// that missing input through the legacy delivery path.
				prompt := relation.InitialPrompt
				followup := store.StartFollowup{
					Model:    relation.Model,
					Effort:   relation.Effort,
					FastMode: launch.FastMode != nil && *launch.FastMode,
					Prompt:   &prompt,
				}
				if err := r.queueAPIFollowup(ctx, childID, relation.RequestKey, followup); err != nil {
					return err
				}
			}
			for _, step := range steps {
				if step.Phase == "failed" && step.Error != nil {
					r.reportReviewerStartupRejection(childID, l10n.Msg("%s", *step.Error))
					break
				}
			}
		}
		return nil
	}
	return r.startCreateLifecycle(ctx, childID, NewLifecycleControl(), createInputs{
		child:                 relation,
		publication:           nil,
		rememberLaunchChoices: false,
	}, nil)
}

// Record, through the ordinary lifecycle write, that a child registered by
// this call failed before its lifecycle started. A child that has already
// left `Provisioning` is not touched.
func (r *RuntimeState) failUnstartedSubagent(ctx context.Context, childSessionID string, errorArg error) {
	cause := fmt.Sprintf("sub-agent startup failed: %s", errorChainText(errorArg))
	_, written := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		return loaded.FailInterruptedLifecycle(childSessionID, cause)
	})
	if written != nil {
		slog.Warn("could not record a sub-agent that failed to start",
			"child_session_id", childSessionID, "error", errorChainText(written))
	}
}

func (r *RuntimeState) startReviewerChild(ctx context.Context, child string) error {
	relation, err := blocking(ctx, func() (*core.SubagentRecord, error) { return store.LoadSubagent(child) })
	if err != nil {
		return err
	}
	if relation == nil {
		return errors.New("reviewer child is missing")
	}
	launch := relation.ReviewerLaunch
	if launch == nil {
		return errors.New("reviewer launch configuration is missing")
	}
	category := "reviewer"
	if launch.Role == core.ReviewChildRoleBriefWriter {
		category = "brief_writer"
	}
	_, err = r.StartSubagentSession(ctx, sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                relation.Kind,
		Orchestrator:        relation.Orchestrator,
		ReviewerLaunch:      relation.ReviewerLaunch,
		ParentSessionID:     relation.ParentSessionID,
		TaskName:            relation.TaskName,
		ProfileID:           relation.ProfileID,
		Model:               relation.Model,
		Effort:              relation.Effort,
		FastMode:            launch.FastMode != nil && *launch.FastMode,
		WorkingDirectory:    relation.WorkingDirectory,
		InitialPrompt:       relation.InitialPrompt,
		RequestKey:          relation.RequestKey,
		ReportRoot:          nil,
		Category:            category,
	})
	return err
}

func (r *RuntimeState) StartCreateSessionControlled(ctx context.Context, request client.CreateSessionRequest, control LifecycleControl, publication *async.OneshotReceiver[async.Result[struct{}]], expectedHarness *core.HarnessKind, allowFallback bool, sizeOverride core.ContainerSizeOverride, discoveryRemovedCredentials bool) (client.RegisteredSession, *l10n.Message, []l10n.Message, error) {
	return r.startCreateSessionInner(ctx, request, control, publication, createDefaultsInteractive, allowFallback, &createPlacement{expectedHarness: expectedHarness}, sizeOverride, discoveryRemovedCredentials)
}

// A terminal draw carries its snapshot into admission. The viewer and
// API enter here after selection and supply the chosen harness.
type createPlacement struct {
	createCommand   *store.CreateCommand
	startupGroup    *string
	config          *core.Config
	expectedHarness *core.HarnessKind
	// alternatives is whether selection weighed other profiles, so every
	// profile is a launch input.
	alternatives bool
}

type createLaunchInputs struct {
	config      core.Config
	kind        core.HarnessKind
	providerKey *string
	remembered  *core.SubagentPolicy
}

// What the registration step answers: the session, and the notices for the
// review and the oracle choice.
type createRegistration struct {
	credentialsRemoved bool
	registered         client.RegisteredSession
	reviewNotice       *l10n.Message
}

func (registration *createRegistration) notices(launchProject *controller.LaunchProject, discoveryRemovedCredentials bool, delegationNotice, capacityNotice *l10n.Message) []l10n.Message {
	var notices []l10n.Message
	if launchProject != nil {
		notices = slices.Clone(launchProject.Notices)
	}
	if registration.credentialsRemoved || discoveryRemovedCredentials {
		removed := core.GitURLCredentialsRemoved()
		if !slices.ContainsFunc(notices, func(n l10n.Message) bool { return reflect.DeepEqual(n, removed) }) {
			notices = append(notices, removed)
		}
	}
	for _, notice := range []*l10n.Message{registration.registered.ProjectNoticeWords, delegationNotice, capacityNotice} {
		if notice != nil {
			notices = append(notices, *notice)
		}
	}
	return notices
}

// A project's image can supply its own worker or require a host binary.
// Check the resolved candidate while preparation is still cancellable.
func prepareLaunchProject(config core.Config, targetID string, sources []string, discovered bool, executor core.CancellableProcessExecutor) (*controller.LaunchProject, error) {
	project, err := controller.PrepareLaunchProjectWithExecutor(config, sources, discovered, executor.WithIdentityProbeTimeout(controller.ProjectCatalogNetworkTimeout))
	if err != nil {
		return nil, err
	}
	c := controller.ConfigOnlyController(project.Config)
	err = c.CheckLaunchWorkerSource(targetID, project.BundleID, executor)
	if executor.CancellationRequested() {
		return nil, core.ErrOperationCancelled
	}
	if err != nil {
		return nil, err
	}
	return project, nil
}

// Validate the same project the controller will register, including
// projects that are still private to this launch.
func validateLaunchGithub(ctx context.Context, config *core.Config, bundleID string, noGithubCredentials bool, executor core.CommandExecutor) error {
	if config.Github.WithholdsCredentials(noGithubCredentials) {
		return nil
	}
	failure := sessionruntime.ValidateBundleInstallations(ctx, config, bundleID, executor)
	if failure == nil {
		return nil
	}
	switch failure.Kind {
	case sessionruntime.GithubBundleSelectionErrorKindMultipleInstallations:
		return core.RefusalPrecondition(failure.Message)
	case sessionruntime.GithubBundleSelectionErrorKindProvider:
		return l10n.NewError("could not resolve GitHub App installation for bundle %s: %v", core.RustDebugString(bundleID), failure)
	default:
		return core.RefusalUnusable(failure.Message)
	}
}

// Create and Move validate disk settings ahead of the delegation policy.
// Publish the change so the policy can adopt it before the next request.
func (r *RuntimeState) reloadAfterStaleConfiguration(ctx context.Context, err error) {
	if !profilecatalog.IsStaleConfiguration(err) {
		return
	}
	if reloadErr := r.ReloadController(ctx); reloadErr != nil {
		slog.Warn("could not reload changed profiles, the next stale request will retry", "error", reloadErr)
	}
}

// A failed attempt can describe a destination that Settings has since replaced.
// Only a named launch without a prepared project can follow that edit.
func launchTargetRepointed(ctx context.Context, config *core.Config, targetID string, placed bool, project *controller.LaunchProject) bool {
	if ctx.Err() != nil || placed || project != nil {
		return false
	}
	fresh, err := blocking(ctx, core.ConfigLoad)
	if err != nil {
		return false
	}
	target, err := fresh.EnsureTargetEnabled(targetID)
	return err == nil && !reflect.DeepEqual(target, config.Targets[targetID])
}

// A handoff can close the gate and cancel preparation before admission.
// Only work that has not reached its writer can be retried on the new daemon.
func creationPreparationError(err error) error {
	if core.CancellationOnlyError(err) && !core.UpgradeGate().IsOpen() {
		return core.UpgradeHandoffWaitingRefusal()
	}
	return err
}

// windowsRecording is a Windows detection that Create saved to config.toml.
// private names the host; public names only the machine.
type windowsRecording struct {
	machine core.MachineID
	private l10n.Message
}

func (edit windowsRecording) report(r *RuntimeState, notices []l10n.Message, err error) ([]l10n.Message, error) {
	if err == nil {
		return append(notices, edit.private), nil
	}
	// Failed creates have no session or creation notices. The saved change is
	// in the notice feed and in the error, for callers that show only the error.
	r.pushNoticeWithPublicTextf(edit.private, recordedWindows(edit.machine))
	return nil, l10n.NewError("%s Recorded that machine %s runs Windows.", err, string(edit.machine))
}

// detectLaunchWindows asks the host of a target recorded as POSIX whether it
// runs Windows. Without a configuration path (the wizard's preflight) a
// Windows answer corrects only the launch snapshot. With one (Create) the
// answer is decided and recorded against that file under its lock, and the
// snapshot takes the machine as the file now holds it, with the notice that
// says so. Other answers and probe failures, including the probe's own
// deadline, change nothing: provisioning reports an unanswered host. Only the
// user or the daemon stopping the launch makes this a cancellation.
func detectLaunchWindows(config *core.Config, target core.TargetTemplate, path string, executor core.CommandExecutor) (*windowsRecording, error) {
	asked := target.SSHConnection()
	if asked == nil || !asked.Os.IsPosix() {
		return nil, nil
	}
	ssh := core.SshTargetFromSshConnection(asked)
	platform, err := targets.DetectSSHPlatform(executor, &ssh)
	if executor.CancellationRequestedWithoutDeadline() {
		return nil, core.ErrOperationCancelled
	}
	if err != nil || platform.Os != targets.TargetOsWindows {
		return nil, nil
	}
	id, ok := core.TargetMachineID(target, config.Machines)
	if !ok {
		return nil, nil
	}
	// The wizard's preflight corrects only its snapshot. A launched target
	// that is not bare cannot run on Windows whatever the file holds now, so
	// Create refuses it with the snapshot's reason before touching the file.
	if _, bare := target.(core.TargetTemplateSshBare); !bare || path == "" {
		corrected, _, err := config.WithDetectedWindows(id, *asked)
		if err != nil {
			return nil, err
		}
		*config = corrected
		return nil, nil
	}

	// ConfigUpdate saves on success, even for an empty edit, so an edit
	// that has nothing to record ends with errNothingToRecord instead.
	errNothingToRecord := errors.New("no Windows machine edit needed")
	var latest core.Config
	work, err := core.UpgradeActivityUnlessDraining("windows detection save")
	if err != nil {
		return nil, err
	}
	defer work.Release()
	_, _, err = core.ConfigUpdateToCancellable(path, executor.CancellationRequestedWithoutDeadline, func(disk *core.Config) (struct{}, error) {
		updated, changed, err := disk.WithDetectedWindows(id, *asked)
		if err != nil {
			return struct{}{}, err
		}
		if !changed {
			latest = *disk
			return struct{}{}, errNothingToRecord
		}
		*disk = updated
		latest = updated
		return struct{}{}, nil
	})
	recorded := err == nil
	if err != nil && !errors.Is(err, errNothingToRecord) {
		if executor.CancellationRequestedWithoutDeadline() {
			return nil, core.ErrOperationCancelled
		}
		return nil, err
	}
	// The file may hold the machine under another connection by now; then
	// the answer is about a host it no longer names, and the launch goes on
	// with its snapshot as for any other configuration drift.
	windows := *asked
	windows.Os = core.SshHostOsWindows
	if machine, ok := latest.Machines[id].(core.MachineSsh); !ok || !core.SSHConnectionEqual(machine.SSH, windows) {
		return nil, nil
	}
	adoptRecordedMachine(config, &latest, id)
	if !recorded {
		// Another launch or discovery recorded it first and said so.
		return nil, nil
	}
	notice := l10n.Msg("Mjolnir detected Windows on %s and recorded it on machine %s.", asked.Host, string(id))
	return &windowsRecording{machine: id, private: notice}, nil
}

// adoptRecordedMachine gives the launch snapshot machine id and its runtimes
// as the locked file holds them, and nothing else from the file. A runtime
// the snapshot still has on that machine but the file no longer does (one
// removed while the host was asked) leaves the snapshot too.
func adoptRecordedMachine(snapshot *core.Config, latest *core.Config, id core.MachineID) {
	before := maps.Collect(snapshot.MachineRuntimes(id))
	snapshot.Machines = maps.Clone(snapshot.Machines)
	snapshot.Machines[id] = latest.Machines[id]
	snapshot.Targets = maps.Clone(snapshot.Targets)
	snapshot.DisabledTargets = maps.Clone(snapshot.DisabledTargets)
	for runtimeID := range before {
		delete(snapshot.Targets, runtimeID)
		delete(snapshot.DisabledTargets, runtimeID)
	}
	for runtimeID, runtime := range latest.MachineRuntimes(id) {
		snapshot.Targets[runtimeID] = runtime
		if _, disabled := latest.DisabledTargets[runtimeID]; disabled {
			if snapshot.DisabledTargets == nil {
				snapshot.DisabledTargets = map[string]struct{}{}
			}
			snapshot.DisabledTargets[runtimeID] = struct{}{}
		}
	}
}

func (r *RuntimeState) startCreateSessionInner(ctx context.Context, request client.CreateSessionRequest, control LifecycleControl, publication *async.OneshotReceiver[async.Result[struct{}]], defaults createDefaults, downgradeDelegation bool, placement *createPlacement, sizeOverride core.ContainerSizeOverride, discoveryRemovedCredentials bool, initial ...store.StartupStepEntry) (session client.RegisteredSession, review *l10n.Message, notices []l10n.Message, createErr error) {
	// The registration step is the one the publication's owner waits on: an
	// admission refused before a create owns the receiver drops it here, as
	// Rust drops it with the failed future.
	owned := false
	defer func() {
		if !owned && publication != nil {
			publication.Drop()
		}
	}()
	admissionTiming := workerlaunch.NewLaunchPhaseTimer("", "admit and register session")
	var admissionTimingOnce sync.Once
	endAdmissionTiming := func() { admissionTimingOnce.Do(admissionTiming.End) }
	defer endAdmissionTiming()
	slog.Debug("session launch admission started", "profile_id", request.ProfileID, "target_id", request.TargetTemplateID)
	var snapshot *core.Config
	var expectedHarness *core.HarnessKind
	var command *store.CreateCommand
	var group *string
	alternatives := false
	if placement != nil {
		command, group = placement.createCommand, placement.startupGroup
		snapshot, expectedHarness, alternatives = placement.config, placement.expectedHarness, placement.alternatives
	}
	// A server selection (expected harness) chose among profiles too.
	alternatives = alternatives || expectedHarness != nil
	// A placement holds a reservation for its target, so it cannot follow
	// a repointed target.
	placed := snapshot != nil || request.Provider != nil || request.ProviderOfProfile != nil || expectedHarness != nil
	original := request
	// A repointed target can restart admission after an edit is already on disk.
	var recordings []windowsRecording
	defer func() {
		for _, edit := range recordings {
			notices, createErr = edit.report(r, notices, createErr)
		}
	}()
	missingProjectHelperRetries := 0
restart:
	request = original
	parent := request.ProfileID
	useRememberedPolicy := request.RememberLaunchChoices && request.Subagents == nil
	resolveProvider := request.RememberLaunchChoices
	inputs, err := blocking(ctx, func() (createLaunchInputs, error) {
		loaded, err := loadLaunchController(snapshot)
		if err != nil {
			return createLaunchInputs{}, err
		}
		profile, err := loaded.Config.NamedProfile(parent)
		if err != nil {
			return createLaunchInputs{}, err
		}
		kind := profile.Kind
		var providerKey *string
		if resolveProvider {
			if key, ok := profile.QuotaProvider().LaunchPreferenceKey(); ok {
				providerKey = &key
			}
		}
		var remembered *core.SubagentPolicy
		if useRememberedPolicy && kind.SupportsDelegationTools() {
			if policy, ok := loaded.State.RememberedSubagentPolicyFor(parent, providerKey); ok {
				remembered = &policy
			}
		}
		return createLaunchInputs{config: loaded.Config, kind: kind, providerKey: providerKey, remembered: remembered}, nil
	})
	if err != nil {
		return client.RegisteredSession{}, nil, nil, creationPreparationError(err)
	}
	config, kind, providerKey, remembered := inputs.config, inputs.kind, inputs.providerKey, inputs.remembered
	var launchProject *controller.LaunchProject
	var policy core.SubagentPolicy
	var delegationNotice *l10n.Message
	var subagentPreference store.SubagentPreferenceWrite
	var validationRelease func()
	var preparedTarget *preparedCreateTarget
	var capacity containerAdmission
	var upgradeWork *core.UpgradeWork
	var registration createRegistration
	var prepared *controller.PreparedSessionRegistration
	explicitPolicy := request.Subagents != nil
	downgraded := false
	if err = checkEc2Launch(ctx, config.Ec2TargetOperation(request.TargetTemplateID), request.TargetTemplateID); err != nil {
		goto failed
	}
	validationRelease, err = r.acquireEc2AdmissionGuard(&config, request.TargetTemplateID)
	if err != nil {
		goto failed
	}
	validationRelease()

	switch {
	case request.Subagents != nil:
		policy = *request.Subagents
	case remembered != nil:
		policy = remembered.AsChoiceFor(kind)
	case defaults == createDefaultsHarness:
		policy = core.SubagentPolicyDefaultFor(kind)
	default:
		policy = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	}
	{
		validationTiming := workerlaunch.NewLaunchPhaseTimer("", "validate subagent choices")
		catalog, installed := r.profileCatalog.Get()
		if !installed {
			panic("catalog installed before serving")
		}
		validation := profilecatalog.ValidateSessionSubagentPolicy(ctx, catalog, &config, request.ProfileID, &policy, request.OracleChoice)
		validationTiming.End()

		if validation != nil {
			r.reloadAfterStaleConfiguration(ctx, validation)
			refusal, refused := core.RefusalOf(validation)
			code, coded := refusal.Code()
			if (explicitPolicy && !downgradeDelegation) || !policy.UsesMjolnir() || !refused || !coded || code != core.ChoiceUnavailableCode {
				err = validation
				goto failed
			}
			downgraded = true
			policy = core.SubagentPolicyDefaultFor(kind)
			mode := "none"
			if policy.IsNative() {
				mode = "native"
			}
			notice := l10n.Msg("Mjolnir delegation is unavailable. Using sub-agent mode %s for this session. %s", mode, refusal)
			if !kind.SupportsDelegationTools() {
				notice = l10n.Msg("Profile %s (%s) does not support Mjolnir delegation. Using sub-agent mode %s for this session.", request.ProfileID, kind.DisplayName(), mode)
			}
			// Where nobody set up Mjolnir delegation or asked for it, the
			// harness's own mode is the ordinary default, and a notice would
			// read as a failure.
			if explicitPolicy || remembered != nil || request.OracleChoice != nil || config.Subagents.AnyRoleConfigured() {
				delegationNotice = &notice
			}
		}
	}
	if request.ResourceAllocation != nil {
		if err = request.ResourceAllocation.ValidateMinimumUsefulContainer(); err != nil {
			goto failed
		}
	}
	// The API checked a snapshot. The target may have changed since.
	if sizeOverride != (core.ContainerSizeOverride{}) {
		target, targetErr := config.EnsureTargetEnabled(request.TargetTemplateID)
		if targetErr != nil {
			err = targetErr
			goto failed
		}
		if !core.IsContainerTarget(target) {
			err = core.RefusalUnusablef(
				"target \"%s\" is not a container target; `cpus` and `memory_bytes` size container sessions only", request.TargetTemplateID)
			goto failed
		}
	}
	// Reject invalid input before destination preparation contacts the host.
	if request.ProjectDirectory != nil {
		if err = core.ValidateAbsoluteInput(*request.ProjectDirectory); err != nil {
			goto failed
		}
	}
	// Learn whether a host recorded as POSIX runs Windows before anything
	// reads the target's operating system: path rules, project preparation,
	// capacity and the Windows destination below. A disabled target is
	// refused where it always was, without contacting its host.
	if selected, disabled := config.EnsureTargetEnabled(request.TargetTemplateID); disabled == nil {
		if ssh := selected.SSHConnection(); ssh != nil && ssh.Os.IsPosix() {
			// Only the platform probe has a deadline. If the host's shell
			// hangs, provisioning reports it.
			var windowsNotice *windowsRecording
			windowsNotice, err = prepareBeforeAdmission(ctx, r.shutdown, control.Cancelled, 30*time.Second, func(_ context.Context, executor core.CancellableProcessExecutor) (*windowsRecording, error) {
				return detectLaunchWindows(&config, selected, core.ConfigPath(), executor)
			})
			if windowsNotice != nil {
				recordings = append(recordings, *windowsNotice)
			}
			if err != nil {
				goto failed
			}
		}
	}
	// Empty bundle plus a directory is an unbound launch. Prepare a
	// candidate without saving it. Registration checks this configuration
	// under the config lock after the slow Git and provider work.
	if request.BundleID == "" && request.ProjectDirectory != nil {
		var target core.TargetTemplate
		target, err = config.EnsureTargetEnabled(request.TargetTemplateID)
		if err != nil {
			goto failed
		}
		if core.IsBareProjectTarget(target) {
			if request.DirectoryLaunch || request.DiscoveredSource != "" {
				err = core.RefusalPreconditionf("Target %s configuration changed during launch admission", request.TargetTemplateID)
				goto failed
			}
		} else {
			source := request.DiscoveredSource
			discovered := source != ""
			if !discovered {
				source = *request.ProjectDirectory
			}
			launchProject, err = prepareBeforeAdmission(ctx, r.shutdown, control.Cancelled, 0, func(_ context.Context, executor core.CancellableProcessExecutor) (*controller.LaunchProject, error) {
				return prepareLaunchProject(config, request.TargetTemplateID, []string{source}, discovered, executor)
			})
			if err != nil {
				goto failed
			}
			config = launchProject.Config
			request.BundleID = launchProject.BundleID
			if request.SessionTitleOverride == nil && request.Title == core.DefaultSessionTitle(request.ProjectDirectory, "", request.ProfileID) {
				request.Title = core.DefaultSessionTitle(nil, request.BundleID, request.ProfileID)
			}
			request.ProjectDirectory = nil
		}
	}
	if request.ProjectDirectory == nil && request.BundleID != "" {
		// Withholding credentials is sticky once we skip installation validation.
		request.NoGithubCredentials = config.Github.WithholdsCredentials(request.NoGithubCredentials)
	}
	// A Windows destination is published before admission and its checked
	// configuration is carried through registration and provisioning.
prepareDestination:
	preparedTarget = nil
	if template, windows := config.Targets[request.TargetTemplateID].(core.TargetTemplateSshBare); windows && template.SSH.Os.IsWindows() {
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
		if err = prepareWindowsCreateHosts(ctx, windowsCreateHostInventory{prospective: &locator}, &control); err != nil {
			goto failed
		}
		preparedTarget = &preparedCreateTarget{id: request.TargetTemplateID, template: template}
	}
	if core.TestHooksEnabled() {
		if err = core.ReachTestHook("fresh_create_before_capacity"); err != nil {
			goto failed
		}
	}
	switch {
	// A copied launch carries its source's policy (possibly downgraded for
	// the drawn profile), which is nobody's choice for this provider.
	case downgraded || (remembered != nil && !reflect.DeepEqual(*remembered, policy)):
		subagentPreference = store.SubagentPreferenceWriteSkip
	case explicitPolicy:
		subagentPreference = store.SubagentPreferenceWriteReplace
	default:
		subagentPreference = store.SubagentPreferenceWriteIfAbsent
	}

	prepared, err = prepareBeforeAdmission(ctx, r.shutdown, control.Cancelled, 0, func(ctx context.Context, executor core.CancellableProcessExecutor) (*controller.PreparedSessionRegistration, error) {
		if request.ProjectDirectory == nil && request.BundleID != "" {
			if err := validateLaunchGithub(ctx, &config, request.BundleID, request.NoGithubCredentials, executor); err != nil {
				return nil, err
			}
		}
		loaded := controller.ConfigOnlyController(config)
		return loaded.PrepareSessionRegistration(request.ProfileID, request.BundleID, request.TargetTemplateID, request.Title, controller.SessionLaunchOptions{
			LaunchProject:           launchProject,
			DrawnProfile:            alternatives,
			ExpectedHarness:         expectedHarness,
			SourceProfile:           request.ProviderOfProfile,
			InitialStartup:          initial,
			StartupGroup:            group,
			CreateCommand:           command,
			ProviderKey:             providerKey,
			RememberLaunchChoices:   request.RememberLaunchChoices,
			SubagentPreference:      subagentPreference,
			RememberContainerSize:   request.RememberContainerSize,
			CreateManagedWorktree:   request.CreateManagedWorktree,
			At:                      request.At,
			Branch:                  request.Branch,
			Base:                    request.Base,
			NoLaterHistory:          request.NoLaterHistory,
			Subagents:               &policy,
			OracleChoice:            request.OracleChoice,
			Review:                  request.Review,
			NoProjectMemory:         request.NoProjectMemory,
			NoGithubEvents:          request.NoGithubEvents,
			NoGithubCredentials:     request.NoGithubCredentials,
			NotificationsIgnored:    request.NotificationsIgnored,
			WorkCompleteIgnored:     request.WorkCompleteIgnored,
			InitialPrompt:           request.InitialPrompt,
			WorkspaceID:             request.WorkspaceID,
			AdditionalMounts:        request.AdditionalMounts,
			ProjectDirectory:        request.ProjectDirectory,
			ResolveProjectDirectory: true,
			SessionTitleOverride:    request.SessionTitleOverride,

			ManagedWorktreeWhenAvailable: request.ManagedWorktreeWhenAvailable,
		}, executor.WithIdentityProbeTimeout(controller.ProjectCatalogNetworkTimeout))
	})
	if err != nil {
		goto failed
	}
	capacity, err = r.admitContainerLaunch(ctx, containerLaunch{
		targetID:         request.TargetTemplateID,
		allocation:       request.ResourceAllocation,
		defaultForBundle: &request.BundleID,
		config:           &config,
		override:         sizeOverride,
	})
	if err != nil {
		goto failed
	}
	if core.TestHooksEnabled() {
		if err = core.ReachTestHook("fresh_create_after_capacity"); err != nil {
			goto failed
		}
	}
	if err = ctx.Err(); err != nil {
		goto failed
	}
	if control.Cancelled.Load() || (r.shutdown != nil && r.shutdown.Err() != nil) {
		err = core.ErrOperationCancelled
		goto failed
	}
	// Discovery is restartable preparation, not admitted lifecycle work.
	upgradeWork, err = core.UpgradeActivityUnlessDraining("session admission")
	if err != nil {
		goto failed
	}

	// Once admission starts, hold capacity until the writer answers even
	// if the caller disconnects.
	registration, err = blocking(context.WithoutCancel(ctx), func() (createRegistration, error) {
		loaded, err := loadLaunchController(&config)
		if err != nil {
			return createRegistration{}, err
		}
		if err := ec2LaunchRefusal(loaded.Config.Ec2TargetOperation(request.TargetTemplateID), request.TargetTemplateID); err != nil {
			return createRegistration{}, err
		}
		releaseEc2Admission, err := r.acquireEc2AdmissionGuard(&loaded.Config, request.TargetTemplateID)
		if err != nil {
			return createRegistration{}, err
		}
		defer releaseEc2Admission()
		registration, err := loaded.RegisterPreparedSession(prepared, capacity.allocation, capacity.machineFingerprint)
		if err != nil {
			return createRegistration{}, err
		}
		sessionID := registration.ID
		// Only interactive launches seed defaults. A failed preference write
		// does not undo a session that was created.
		if request.RememberLaunchChoices {
			if err := core.GoPreferencesRememberFirstPair(core.GoPreferencesPath(), request.ProfileID, request.TargetTemplateID); err != nil {
				slog.Warn("could not save the default profile and target", "error", err)
			}
		}
		created := loaded.State.Sessions.GetShared(sessionID)
		if created == nil {
			panic("newly registered session exists")
		}
		if request.RememberLaunchChoices {
			recent := core.RecentLaunch{
				ProfileID:        request.ProfileID,
				TargetID:         request.TargetTemplateID,
				BundleID:         created.BundleID,
				ProjectDirectory: created.ProjectDirectory,
			}
			r.recentLaunchUpdate.Lock()
			if err := core.GoPreferencesRememberRecent(core.GoPreferencesPath(), recent); err != nil {
				slog.Warn("could not save recent interactive launch choices", "error", err)
			} else {
				r.recentLaunch.SendReplace(&recent)
			}
			r.recentLaunchUpdate.Unlock()
		}
		var rememberedSize *wiretypes.DaemonPair[string, core.HostContainerSize]
		if host, ok := core.ContainerSizeHost(loaded.Config.Targets[request.TargetTemplateID]); ok {
			if size, remembered := loaded.State.ContainerSizes.Get(host); remembered {
				rememberedSize = &wiretypes.DaemonPair[string, core.HostContainerSize]{First: host, Second: size}
			}
		}
		return createRegistration{
			registered: client.RegisteredSession{
				Session:                 *created,
				RememberedContainerSize: rememberedSize,
				ProjectNoticeWords:      registration.ProjectNoticeWords,
			},
			reviewNotice:       registration.ReviewNotice,
			credentialsRemoved: registration.GitURLCredentialsRemoved,
		}, nil
	})
	if err != nil {
		upgradeWork.Release()
		goto checkRetry
	}
	{
		defer capacity.Drop()
		defer upgradeWork.Release()
		ctx := context.WithoutCancel(ctx)
		registered := registration.registered
		admissionTiming.SetSessionID(registered.Session.ID)
		endAdmissionTiming()
		notices = registration.notices(launchProject, discoveryRemovedCredentials, delegationNotice, capacity.warning)
		if !policy.UsesMjolnir() && (request.OracleChoice != nil || delegationNotice != nil) {
			notices = append(notices, l10n.Msg("The oracle (ask_oracle) requires Mjolnir delegation and is inactive for this session."))
		}
		capacity.Drop()
		sessionID := registered.Session.ID
		// From here the create owns the publication, whether or not admission
		// accepts it.
		owned = true
		if err := r.startCreateLifecycle(ctx, sessionID, control, createInputs{
			preparedTarget:        preparedTarget,
			child:                 nil,
			publication:           publication,
			hasCreateReceipt:      command != nil,
			rememberLaunchChoices: request.RememberLaunchChoices,
		}, nil); err != nil {
			if r.settleUnadmittedCreate(ctx, sessionID, control, err) && len(initial) > 0 {
				// The startup group was committed with the registration; the
				// queue settles it against the failed record.
				r.startPersistedStartupDelivery(sessionID)
			}
			return client.RegisteredSession{}, nil, nil, err
		}
		publishing := workerlaunch.NewLaunchPhaseTimer(sessionID, "publish registered session view")
		// Registration and lifecycle admission succeeded. The lifecycle
		// reports any provisioning failure on the session.
		if err := r.ReloadController(ctx); err != nil {
			slog.Warn("could not reload the controller after registering a session",
				"session_id", sessionID, "error", errorChainText(err))
		}
		publishing.End()
		if len(initial) != 0 {
			r.startPersistedStartupDelivery(sessionID)
		}
		return registered, registration.reviewNotice, notices, nil
	}
failed:
	err = creationPreparationError(err)
checkRetry:
	capacity.Drop()
	if control.Cancelled.Load() || isUpgradeHandoffRefusal(err) || (r.shutdown != nil && r.shutdown.Err() != nil) {
		return client.RegisteredSession{}, nil, nil, err
	}
	if launchTargetRepointed(ctx, &config, request.TargetTemplateID, placed, launchProject) {
		snapshot = nil
		original.NoGithubCredentials = request.NoGithubCredentials
		goto restart
	}
	if errors.Is(err, workerstaging.ErrWindowsProjectHelperNotPublished) && missingProjectHelperRetries == 0 {
		missingProjectHelperRetries++
		goto prepareDestination
	}

	return client.RegisteredSession{}, nil, nil, err
}

// settleUnadmittedCreate records a refusal after registration and reports
// whether the startup queue can run. Shutdown leaves both the create intent
// and its pending prompt for the next daemon.
func (r *RuntimeState) settleUnadmittedCreate(ctx context.Context, sessionID string, control LifecycleControl, admission error) bool {
	if control.cancelledForShutdown() || (r.shutdown != nil && r.shutdown.Err() != nil) {
		return false
	}
	cause := "session creation was not admitted: " + errorChainText(admission)
	failed, err := blocking(ctx, func() (*core.SessionRecord, error) { return store.FailUnadmittedCreate(sessionID, cause) })
	if err != nil {
		slog.Error("could not record a session creation that was not admitted",
			"session_id", sessionID, "error", errorChainText(err), "admission_error", errorChainText(admission))
		return false
	}
	if failed != nil {
		slog.Warn("session creation was not admitted and is marked failed", "session_id", sessionID, "error", errorChainText(admission))
		if err := r.ReloadController(ctx); err != nil {
			slog.Warn("could not reload the controller after a session creation was not admitted",
				"session_id", sessionID, "error", errorChainText(err))
		}
	}
	return true
}

func recordedCreateIdentity(record *core.SessionRecord) (string, string) {
	if record != nil && record.TargetRuntime != nil {
		if ssh, ok := record.TargetRuntime.Connection.(core.TargetConnectionSsh); ok && ssh.SSH.IdentityFile != nil {
			return *ssh.SSH.IdentityFile, record.TargetTemplateID
		}
	}
	return "", ""
}

func (r *RuntimeState) acquireSessionCreateEc2AdmissionGuard(loaded *controller.Controller, sessionID string) (func(), error) {
	record := loaded.State.Sessions.GetShared(sessionID)
	if record == nil {
		return func() {}, nil
	}
	// A borrower still uses its owner's recorded host after the configured
	// target has been swapped to a replacement.
	if ownerID, known := loaded.State.EnvironmentOwnerID(sessionID); known && ownerID != sessionID {
		identity, targetID := recordedCreateIdentity(record)
		if identity == "" {
			identity, targetID = recordedCreateIdentity(loaded.State.Sessions.GetShared(ownerID))
		}
		if identity != "" {
			return r.acquireRecordedEc2AdmissionGuard(identity, targetID)
		}
	}
	return r.acquireEc2AdmissionGuard(&loaded.Config, record.TargetTemplateID)
}

// Admit the Create lifecycle of a registered session, top-level or
// sub-agent: the one create body. A create is resumable: shutdown
// interrupts it before it commits instead of cancelling it, it holds no
// handoff admission while it provisions, and the next daemon finishes it
// from the durable create intent.
//
// `recovery_operation` is the intent's operation id when a restarted
// daemon re-admits an interrupted create; that run first retires what
// the interrupted attempt built. A sub-agent create is always admitted
// under its own request key, so a replayed spawn joins it instead of
// starting a second one.
func (r *RuntimeState) startCreateLifecycle(ctx context.Context, sessionID string, control LifecycleControl, inputs createInputs, recoveryOperation *string) error {
	deferred := inputs.releasePreparation != nil
	if recoveryOperation != nil {
		snapshot, err := controller.ControllerLoad()
		if err != nil {
			return err
		}
		release, err := r.acquireSessionCreateEc2AdmissionGuard(&snapshot, sessionID)
		if err != nil {
			return err
		}
		release()
		var hosts windowsCreateHostInventory
		if inputs.preparedWindowsHosts != nil {
			hosts = *inputs.preparedWindowsHosts
		} else {
			var err error
			hosts, err = windowsCreateHosts(ctx, sessionID)
			if err != nil {
				inputs.dropPublication()
				return err
			}
		}
		if !hosts.empty() {
			if err := prepareWindowsCreateHosts(ctx, hosts, &control); err != nil {
				inputs.dropPublication()
				return err
			}
			if core.TestHooksEnabled() {
				if err := core.ReachTestHook("windows_create_prepared"); err != nil {
					return err
				}
			}
		}
		loaded, err := loadPreparedCreateController(ctx, sessionID, hosts)
		if err != nil {
			inputs.dropPublication()
			return err
		}
		inputs.preparedWindowsHosts = &hosts
		inputs.preparedTarget = preparedTargetForRecovery(loaded, sessionID, hosts)
		if deferred {
			if control.Cancelled.Load() {
				return context.Canceled
			}
			inputs.releasePreparation()
			inputs.releasePreparation = nil
			control = NewLifecycleControl()
		}
	}
	if recoveryOperation != nil && core.TestHooksEnabled() {
		if err := core.ReachTestHook("windows_create_replay_before_admission"); err != nil {
			return err
		}
	}
	recovering := recoveryOperation != nil
	scheduledAt := time.Now()
	automatic := recovering || inputs.child != nil
	var requestKey *string
	switch {
	case inputs.child != nil:
		key := inputs.child.RequestKey
		requestKey = &key
	case recoveryOperation != nil:
		key := "recovery:" + *recoveryOperation
		requestKey = &key
	}
	start := lifecycleStartRequest("", nil, &control)
	start.requestKey = requestKey
	if deferred {
		start.deferrableAdmission = new("interrupted create replay")
	}
	if automatic {
		start = start.automatic()
	}
	result, err := r.admitLifecycle(ctx, sessionID, lifecycleKindCreate, start,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if recovering {
				matches, err := matchesCreateIntent(sessionID, *recoveryOperation)
				if err != nil {
					return nil, err
				}
				if !matches {
					return daemonLifecycleResultDone{}, nil
				}
			}
			if inputs.preparedTarget != nil {
				if core.TestHooksEnabled() {
					if err := core.ReachTestHook("fresh_create_before_controller_load"); err != nil {
						return nil, err
					}
				}
				loaded, err := blocking(ctx, controller.ControllerLoad)
				if err != nil {
					return nil, err
				}
				inputs.preparedTarget.apply(&loaded.Config)
				inputs.preparedController = &loaded
			}
			return state.runAdmittedCreate(ctx, sessionID, control.Cancelled, control, inputs, recovering, scheduledAt)
		})
	if err != nil {
		// The create never ran, so nothing else gives the phone's
		// publication receiver back.
		inputs.dropPublication()
		return err
	}
	result.Close()
	return nil
}

// dropPublication ends the receiver of the phone's publication, if the create
// has one: the publication's sender then sees it closed.
func (c createInputs) dropPublication() {
	if c.publication != nil {
		c.publication.Drop()
	}
}

// endAcceptanceWithLifecycle drops the acceptance sender of a lifecycle when
// the lifecycle's result is in, whether or not its work ever ran: Rust drops
// the sender with the work's closure.
func endAcceptanceWithLifecycle(what string, sessionID string, result lifecycleWatch, accepted *async.WatchSender[*async.Result[struct{}]]) {
	watcher := result.Clone()
	goLogged(what, func() {
		defer watcher.Close()
		if _, err := runtimeStateWaitLifecycleResult(context.Background(), watcher); err != nil {
			slog.Debug("the lifecycle holding an acceptance sender ended with a failure", "session_id", sessionID, "task", what, "error", errorChainText(err))
		}
		accepted.Close()
	})
}

func failedLaunchRetryNotice(sessionID string, firstPromptUnsent bool) l10n.Message {
	if !firstPromptUnsent {
		return l10n.Msg("Relaunching the stored launch request. Prompts that failed with the previous launch are not resent.")
	}
	message := "message --session " + sessionID
	return l10n.Msg("Relaunching the stored launch request. Your first prompt is still unsent. In the dashboard, type or paste it again. From the shell, resend your original prompt file with `%s` or pass your original prompt text as an argument to `%s`.",
		core.MjCommand(message+" --prompt-file ORIGINAL_PROMPT_FILE"), core.MjCommand(message))
}

func (r *RuntimeState) startFailedLaunchRetry(ctx context.Context, record core.SessionRecord, requestKey string, control LifecycleControl, hosts windowsCreateHostInventory) (startedLifecycle, error) {
	accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
	scheduledAt := time.Now()
	started, err := r.admitPreparedLifecycle(ctx, record.ID, lifecycleKindCreate,
		lifecycleStartRequest(requestKey, nil, &control), acceptance,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			defer accepted.Close()
			prepared, err := loadPreparedCreateController(ctx, sessionID, hosts)
			if errors.Is(err, errWindowsCreateDestinationChanged) {
				accepted.SendReplace(&async.Result[struct{}]{Err: err})
				return daemonLifecycleResultDone{}, nil
			}
			if err != nil {
				return nil, err
			}
			op := core.Ec2RuntimeOperation(record.TargetRuntime)
			if op == "" {
				op = prepared.Config.Ec2TargetOperation(record.TargetTemplateID)
			}
			if err := checkEc2Launch(ctx, op, record.TargetTemplateID); err != nil {
				return nil, err
			}
			cancelled := control.Cancelled
			capacity, err := state.admitContainerLaunch(ctx, containerLaunch{
				targetID:   record.TargetTemplateID,
				allocation: record.ResourceAllocation,
				sessionID:  &sessionID,
				replaced:   map[string]struct{}{sessionID: {}},
			})
			if err != nil {
				return nil, err
			}
			defer capacity.Drop()
			if core.TestHooksEnabled() {
				if err := core.ReachTestHook("failed_create_retry_after_capacity"); err != nil {
					return nil, err
				}
			}
			// Check the same launch before retiring its old environment and
			// again before committing the retry. Cleanup can take arbitrarily long.
			changed := func() error {
				return core.RefusalPreconditionf("This session changed while Retry launch was waiting. Check its current status.")
			}
			validate := func() (*controller.Controller, error) {
				loaded, err := state.controllerLoader()
				if err != nil {
					return nil, err
				}
				if err := capacity.validateDestination(&loaded.Config, record.TargetTemplateID); err != nil {
					return nil, err
				}
				move, err := store.LoadMoveOperation(sessionID)
				if err != nil {
					return nil, err
				}
				current := loaded.State.Sessions.GetShared(sessionID)
				if !store.SameFailedLaunchRequest(current, &record) || !store.FailedFirstLaunch(current, loaded.State.Subagents.ContainsKey(sessionID), move) {
					return nil, changed()
				}
				if err := state.accountHolds().Refusal(current.LastProfile); err != nil {
					return nil, err
				}
				if err := loaded.ValidateRetryLaunchPlacement(current); err != nil {
					return nil, err
				}
				destination := windowsCreateHostInventory{prospective: windowsCreateDestination(&loaded, sessionID)}
				if !sameWindowsCreateDestination(hosts, destination) {
					return nil, errWindowsCreateDestinationChanged
				}
				if cancelled.Load() {
					return nil, core.OperationCancelled("launch retry cancelled before admission")
				}
				return &loaded, nil
			}
			if err := func() error {
				// The old session and the new reservation each charge their
				// own machine until the old environment is gone.
				if record.State == core.SessionStateStartupCleanup {
					pending, err := blocking(ctx, validate)
					if err != nil {
						return err
					}
					if pending.State.Sessions.GetShared(sessionID).State == core.SessionStateStartupCleanup {
						if err := state.cleanupFailedStartup(ctx, pending, sessionID, control, &core.FailureLog{}); err != nil {
							if errors.Is(err, core.ErrRetryScheduled) {
								return core.RefusalPreconditionf("Cleanup after the failed launch did not finish. Mjolnir will retry it automatically.").Wrap(err)
							}
							return err
						}
					}
				}
				handoff, err := core.UpgradeActivityUnlessDraining("failed launch retry admission")
				if err != nil {
					return err
				}
				defer handoff.Release()
				type retryBegun struct {
					operationID       *string
					firstPromptUnsent bool
				}
				begun, err := blocking(ctx, func() (retryBegun, error) {
					// Retry dismisses settled groups, so check for an unsent
					// first prompt before it does. This only affects the notice.
					firstPromptUnsent := false
					steps, err := store.LoadLatestStartupGroup(record.ID)
					if err != nil {
						slog.Warn("could not read startup steps for the retry notice", "session_id", record.ID, "error", err)
					} else {
						for _, step := range steps {
							if step.Phase != "failed" || step.AcceptedOrdinal != nil {
								continue
							}
							if decoded, err := store.UnmarshalStartupStep([]byte(step.StepJSON)); err == nil {
								if _, isPrompt := decoded.(store.StartupStepApiPrompt); isPrompt {
									firstPromptUnsent = true
									break
								}
							}
						}
					}
					loaded, err := validate()
					if err != nil {
						return retryBegun{}, err
					}
					expected := *loaded.State.Sessions.GetShared(sessionID)
					if expected.TargetRuntime == nil {
						runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(loaded.Config.Targets[record.TargetTemplateID], loaded.Config.Guardian)
						expected.TargetRuntime = &runtime
					}
					operationID, err := store.BeginFailedLaunchRetry(expected, loaded.Config.Ec2TargetOperation(record.TargetTemplateID), capacity.machineFingerprint)
					return retryBegun{operationID: operationID, firstPromptUnsent: firstPromptUnsent}, err
				})
				if err != nil {
					return err
				}
				if begun.operationID == nil {
					return changed()
				}
				slog.Info("accepted retry of failed session launch", "session_id", sessionID, "operation_id", *begun.operationID)
				notice := failedLaunchRetryNotice(sessionID, begun.firstPromptUnsent)
				state.pushSurfaceNoticeWords(sessionID, notice, &notice)
				accepted.SendReplace(&async.Result[struct{}]{})
				return nil
			}(); errors.Is(err, errWindowsCreateDestinationChanged) {
				accepted.SendReplace(&async.Result[struct{}]{Err: err})
				return daemonLifecycleResultDone{}, nil
			} else if err != nil {
				return nil, err
			}
			if err := state.ReloadController(ctx); err != nil {
				return nil, err
			}
			loaded, err := blocking(ctx, state.controllerLoader)
			if err != nil {
				return nil, err
			}
			// Only the accepted create may use the prepared Windows template.
			preparedTargetForRecovery(prepared, sessionID, hosts).apply(&loaded.Config)
			if err := capacity.validateDestination(&loaded.Config, record.TargetTemplateID); err != nil {
				// Acceptance published a recoverable create. Settle it so a
				// daemon restart cannot replay the refused launch.
				executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
				if cleanupErr := loaded.FailInterruptedCreate(ctx, sessionID, err, &executor); cleanupErr != nil {
					return nil, errors.Join(err, cleanupErr)
				}
				return nil, err
			}
			capacity.Drop()
			return state.runAdmittedCreate(ctx, sessionID, cancelled, control, createInputs{preparedController: &loaded}, true, scheduledAt)
		})
	if err != nil {
		accepted.Close()
		return startedLifecycle{}, err
	}
	endAcceptanceWithLifecycle("failed launch retry acceptance", record.ID, started.result, accepted)
	_, checkErr := started.confirmAcceptance(ctx)
	if errors.Is(checkErr, errWindowsCreateDestinationChanged) {
		_, _ = runtimeStateWaitLifecycleResult(ctx, started.result)
		started.result.Close()
		started.acceptance.Close()
		if ctx.Err() != nil {
			return startedLifecycle{}, ctx.Err()
		}
		return startedLifecycle{}, checkErr
	}
	return started, nil
}

func (r *RuntimeState) runAdmittedCreate(ctx context.Context, sessionID string, cancelled *atomic.Bool, control LifecycleControl, inputs createInputs, recovering bool, scheduledAt time.Time) (daemonLifecycleResult, error) {
	state := r
	// Whatever the create does with the phone's publication, it is finished
	// with it when this ends.
	defer inputs.dropPublication()
	slog.Debug("session launch lifecycle scheduled", "session_id", sessionID, "elapsed_ms", time.Since(scheduledAt).Milliseconds())
	total := workerlaunch.NewLaunchPhaseTimer(sessionID, "create lifecycle")
	defer total.End()
	loading := workerlaunch.NewLaunchPhaseTimer(sessionID, "load controller")
	type loadedController struct {
		controller controller.Controller
		err        error
	}
	var loaded loadedController
	var err error
	if inputs.preparedController != nil {
		loaded.controller = *inputs.preparedController
	} else {
		loaded, err = core.SpawnBlocking(func() loadedController {
			loaded, err := controller.ControllerLoad()
			return loadedController{controller: loaded, err: err}
		}).Join(ctx)
	}
	loading.End()
	if err != nil {
		return nil, fmt.Errorf("load controller for daemon create task: %w", err)
	}
	if loaded.err != nil {
		return nil, loaded.err
	}
	loadedState := loaded.controller
	release, admissionErr := r.acquireSessionCreateEc2AdmissionGuard(&loadedState, sessionID)
	if admissionErr != nil {
		executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
		if err := loadedState.FailInterruptedCreate(ctx, sessionID, admissionErr, &executor); err != nil {
			return nil, err
		}
		return daemonLifecycleResultDone{}, nil
	}
	defer release()
	// Recovery may already have settled this registration before
	// admission; replay never provisions a finished session. A
	// recovering create is checked by its reset instead.
	if !recovering {
		if record := loadedState.State.Sessions.GetShared(sessionID); record == nil || record.State != core.SessionStateProvisioning {
			return daemonLifecycleResultDone{}, nil
		}
	}
	var parent *string
	if inputs.child != nil {
		parentID := inputs.child.ParentSessionID
		parent = &parentID
	}
	publicationTiming := workerlaunch.NewLaunchPhaseTimer(sessionID, "await publication")
	var publicationError error
	if inputs.publication != nil {
		publicationError = awaitCreatePublication(ctx, inputs.publication, &control)
	}
	publicationTiming.End()
	if publicationError != nil {
		control.RequestCancelForFailure("session publication failed")
	}
	executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
	// The commit and the write that marks the session running
	// are the one stretch a handoff waits for: a daemon replaced
	// between them would redo a create that had just succeeded.
	var commitAdmission *core.UpgradeWork
	commit := func() error {
		admission, err := core.UpgradeActivity("session create commit")
		if err != nil {
			// The daemon is being replaced: the next one owns
			// this create, which has not committed.
			control.cancelForShutdown()
			return err
		}
		if !control.GrantCommit() {
			admission.Release()
			return core.OperationCancelled("session creation cancelled before commit")
		}
		commitAdmission = admission
		return nil
	}
	// A receipt makes the session discoverable even if shutdown interrupts
	// publication. An actual publication failure owns its own cancellation.
	accepted := inputs.hasCreateReceipt || publicationError == nil
	interrupted := func() bool { return accepted && control.cancelledForShutdown() }
	provision := loadedState.RunCreate(ctx, sessionID, &executor, inputs.rememberLaunchChoices, recovering, commit, interrupted)
	commitAdmission.Release()
	if parent != nil && provision != nil {
		// The provisioning failure stays the result whatever happens here:
		// it is what the caller and the outcome log must see. The mailbox
		// sweep reconciles the parent's reports later, and the operation's
		// own reload after this work reports a reload problem that persists.
		if err := state.ReloadController(ctx); err != nil {
			slog.Warn("could not reload the controller to reconcile the parent's child reports",
				"child_session_id", sessionID, "parent_session_id", *parent, "error", errorChainText(err))
		} else if err := state.reconcileParentReports(ctx, *parent); err != nil {
			slog.Warn("could not enqueue the parent's finished child reports after provisioning failure",
				"child_session_id", sessionID, "parent_session_id", *parent, "error", errorChainText(err))
		}
	}
	if publicationError != nil {
		if provision == nil {
			return nil, publicationError
		}
		return nil, &errorContext{message: "session creation interrupted before publication: " + errorChainText(provision), cause: publicationError}
	}
	if provision != nil {
		return nil, provision
	}
	return daemonLifecycleResultDone{}, nil
}

// awaitCreatePublication waits until the phone was told the session exists,
// and answers why it was not, if it was not. A create cancelled meanwhile
// stops waiting.
func awaitCreatePublication(ctx context.Context, receiver publication, control *LifecycleControl) error {
	cancelled, stopWatching := watchCancelled(ctx, control)
	defer stopWatching()
	select {
	case <-receiver.Ready():
		published, err := receiver.Recv(ctx)
		if err != nil {
			return fmt.Errorf("session publication owner stopped: %w", err)
		}
		return published.Err
	case <-cancelled:
		return core.OperationCancelled("session creation cancelled before publication")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Re-admit the creates a previous daemon's shutdown interrupted. Runs at
// startup before clients are served, so a client that reconnects to wait
// for its session finds the create in the lifecycle registry. Returns the
// sessions it owns, which the unowned-lifecycle reconciliation must skip.
//
// An intent whose session is no longer creating (finished or failed by
// something that did not settle the intent, such as an older daemon) is
// discarded. Capacity is not admitted again: the original create passed
// that gate, and refusing here would strand a session the person already
// has.
func (r *RuntimeState) recoverCreates(ctx, shutdown context.Context, intents []store.SessionCreateIntent) (map[string]struct{}, error) {
	return r.recoverCreatesUsing(ctx, shutdown, intents, r.startCreateLifecycle)
}

type recoveredCreateStarter func(context.Context, string, LifecycleControl, createInputs, *string) error

// matchesCreateIntent checks ownership of the exact durable create attempt.
func matchesCreateIntent(sessionID, operationID string) (bool, error) {
	intents, err := store.LoadSessionCreateIntents()
	if err != nil {
		return false, err
	}
	for _, intent := range intents {
		if intent.SessionID == sessionID && intent.OperationID == operationID {
			return true, nil
		}
	}
	return false, nil
}

// joinStartupCreateRecovery waits for detached Windows create-recovery tasks
// to finish, or for ctx to end.
func (r *RuntimeState) joinStartupCreateRecovery(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		r.startupCreateRecovery.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Recover the bootstrap snapshot after startup admission is released.
func (r *RuntimeState) recoverWindowsCreate(ctx, shutdown context.Context, id, operationID string, inputs createInputs, start recoveredCreateStarter) {
	r.startupCreateRecovery.Add(1)
	goLogged("recover Windows create", func() {
		defer r.startupCreateRecovery.Done()
		report, err := runStartupRecovery(ctx, shutdown, true, nil, func(recoveryCtx context.Context, _ *core.UpgradeWork) error {
			gate := r.sessionGate()
			changed := gate.Subscribe()
			var attempt *core.RecoveryAttempt
			for attempt == nil {
				if !gate.WaitForBackgroundRelease(recoveryCtx, id, core.BackgroundWorkWorkerPreparation, changed) {
					return context.Canceled
				}
				var refusal *core.RecoveryRefusal
				attempt, refusal = gate.TryStart(id, core.BackgroundWorkWorkerPreparation)
				if refusal != nil && refusal.Cause == core.RefusalCauseDaemonDraining {
					return core.UpgradeHandoffWaitingRefusal()
				}
				if recoveryCtx.Err() != nil {
					attempt.Release()
					return recoveryCtx.Err()
				}
			}
			defer attempt.Release()
			inputs.releasePreparation = attempt.Release
			control := NewLifecycleControl()
			control.Cancelled = attempt.Cancellation()
			prepareErr := startRecoveryUnlessDraining(recoveryCtx, func(ctx context.Context) error {
				return start(ctx, id, control, inputs, &operationID)
			})
			cancelled := attempt.Cancelled()
			attempt.Release()
			if recoveryCtx.Err() != nil {
				return recoveryCtx.Err()
			}
			if !cancelled && (prepareErr == nil || isUpgradeHandoffRefusal(prepareErr)) {
				return prepareErr
			}
			if cancelled {
				prepareErr = errors.New("interrupted create preparation was cancelled by another session action")
				if !gate.WaitForBackgroundRelease(recoveryCtx, id, core.BackgroundWorkWorkerPreparation, changed) {
					return context.Canceled
				}
				competitor := withOwner(r, func(owner *runtimeStateOwner) lifecycleWatch {
					if active := owner.lifecycle[id]; active != nil && active.isRunning() {
						return active.result.Clone()
					}
					return nil
				})
				if competitor != nil {
					_, _ = runtimeStateWaitLifecycleResult(recoveryCtx, competitor)
					competitor.Close()
					if recoveryCtx.Err() != nil {
						return recoveryCtx.Err()
					}
				}
			}
			if core.TestHooksEnabled() {
				if err := core.ReachTestHook("windows_create_settle_before_admission"); err != nil {
					return err
				}
			}
			settlement := lifecycleStartRequest("", nil, nil).automatic()
			settlement.queueAutomatic = true
			settlement.deferrableAdmission = new("interrupted create settlement")
			started, err := r.admitLifecycleMode(recoveryCtx, id, lifecycleKindCreate, settlement, nil, admissionModeFreshRequest, false,
				boxedLifecycleWork(func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
					found, err := matchesCreateIntent(sessionID, operationID)
					if err != nil {
						return nil, err
					}
					if !found {
						return daemonLifecycleResultDone{}, nil
					}
					loaded, err := controller.ControllerLoad()
					if err != nil {
						return nil, err
					}
					executor := newDaemonStageReportingExecutor(control.executor(), state, sessionID)
					if err := loaded.FailInterruptedCreate(ctx, sessionID, prepareErr, &executor); err != nil {
						return nil, err
					}
					return daemonLifecycleResultDone{}, nil
				}))
			if err != nil {
				return err
			}
			defer started.destroyAdmission.Release()
			defer started.result.Close()
			_, err = runtimeStateWaitLifecycleResult(context.Background(), started.result)
			return err
		})
		if report && err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("could not settle interrupted create", "session_id", id, "error", err)
		}
	})
}

func (r *RuntimeState) recoverCreatesUsing(ctx, shutdown context.Context, intents []store.SessionCreateIntent, start recoveredCreateStarter) (map[string]struct{}, error) {
	owned := map[string]struct{}{}
	for _, intent := range intents {
		creating := withOwner(r, func(owner *runtimeStateOwner) bool {
			record := owner.controller().State.Sessions.GetShared(intent.SessionID)
			return record != nil && !store.CreateIntentIsStale(record)
		})
		if !creating {
			if err := store.DiscardSessionCreateIntent(intent.SessionID, intent.OperationID); err != nil {
				return nil, err
			}
			slog.Info("discarded a create intent whose session is no longer creating", "session_id", intent.SessionID)
			continue
		}
		slog.Info("resuming a session creation interrupted by a daemon restart", "session_id", intent.SessionID)
		inputs := createInputs{child: nil, publication: nil, rememberLaunchChoices: intent.RememberLaunchChoices}
		relation, err := store.LoadSubagent(intent.SessionID)
		if err != nil {
			return nil, err
		}
		if relation != nil {
			recovered, err := blocking(ctx, func() (*core.SubagentRecord, error) {
				fastMode := false
				if relation.ReviewerLaunch != nil && relation.ReviewerLaunch.FastMode != nil {
					fastMode = *relation.ReviewerLaunch.FastMode
				}
				// Existing groups preserve the requested settings.
				if relation.ReviewerLaunch != nil {
					if err := controller.RecoverRegisteredSubagentStartup(relation, fastMode); err != nil {
						return nil, err
					}
				}
				return relation, nil
			})
			if err != nil {
				return nil, err
			}
			if err := r.sessionManager.RestoreStarting(ctx, intent.SessionID); err != nil {
				return nil, err
			}
			inputs.child = recovered
		}
		operationID := intent.OperationID
		id := intent.SessionID
		hosts, err := windowsCreateHosts(ctx, id)
		if err != nil {
			return nil, err
		}
		inputs.preparedWindowsHosts = &hosts
		owned[id] = struct{}{}
		if !hosts.empty() {
			r.recoverWindowsCreate(ctx, shutdown, id, operationID, inputs, start)
			continue
		}
		if err := start(ctx, id, NewLifecycleControl(), inputs, &operationID); err != nil {
			var ec2Refusal *ec2AdmissionError
			if errors.Is(err, errWindowsCreateDestinationChanged) || errors.As(err, &ec2Refusal) {
				// This session's replay failed before admission; settle it
				// after startup instead of failing the whole daemon bootstrap.
				r.recoverWindowsCreate(ctx, shutdown, id, operationID, inputs,
					func(context.Context, string, LifecycleControl, createInputs, *string) error { return err })
				continue
			}
			return nil, err
		}
	}
	return owned, nil
}

// How a wait for a session's creation ends, answered from durable state
// alone (the create intent row and the session record), so every daemon
// gives the same answer and a client that loses its daemon only asks
// again. While the intent row exists the create is unfinished and the
// wait sleeps until the daemon publishes a change to session records.
func (r *RuntimeState) waitCreateOutcome(ctx context.Context, sessionID string) createWait {
	// Subscribed before the first read, so a change between the read and
	// the sleep still wakes it.
	changes := r.revisions.subscribe()
	defer changes.Close()
	for {
		outcome, err := blockingTask(ctx, "create outcome task panicked", func() (store.CreateEnd, error) {
			return store.SessionCreateEnd(sessionID)
		})
		if err != nil {
			return createWaitFailed{value: err}
		}
		switch outcome := outcome.(type) {
		case store.CreateEndFinished:
			return createWaitFinished{}
		case store.CreateEndFailed:
			var code string
			if outcome.FailedLaunch {
				code = core.CreateRecordKeptCode
			}
			var cause error = outcome
			if outcome.Final {
				// The stored text is the refusal's, so a client offers no
				// retry and says to follow it.
				cause = core.RefusalPrecondition(outcome.Message).Final()
			}
			return createWaitFailed{value: cause, code: code}
		case store.CreateEndUnfinished:
		}
		waitStarted := time.Now()
		err = changes.Changed(ctx)
		server.RecordRequestWait(ctx, time.Since(waitStarted))
		if err != nil {
			if ctx.Err() != nil {
				return createWaitFailed{value: ctx.Err()}
			}
			return createWaitFailed{value: errors.New("the daemon is shutting down")}
		}
	}
}

// preparedCreateTarget is the exact Windows template whose host was prepared.
type preparedCreateTarget struct {
	id       string
	template core.TargetTemplate
}

// apply overlays only the destination whose Windows helper was prepared.
func (p *preparedCreateTarget) apply(config *core.Config) {
	if p != nil {
		config.Targets = maps.Clone(config.Targets)
		config.Targets[p.id] = p.template
	}
}

func preparedTargetForRecovery(loaded *controller.Controller, sessionID string, hosts windowsCreateHostInventory) *preparedCreateTarget {
	if hosts.prospective == nil {
		return nil
	}
	session := loaded.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil
	}
	return &preparedCreateTarget{id: session.TargetTemplateID, template: loaded.Config.Targets[session.TargetTemplateID]}
}

type createInputs struct {
	publication           publication
	hasCreateReceipt      bool
	rememberLaunchChoices bool
	child                 *core.SubagentRecord
	preparedWindowsHosts  *windowsCreateHostInventory
	preparedController    *controller.Controller
	preparedTarget        *preparedCreateTarget
	releasePreparation    func()
}

// Tells a create that its phone was told the session exists.
type publication = *async.OneshotReceiver[async.Result[struct{}]]

// How a wait for a session's creation ended.
//
//sumtype:decl
type createWait interface{ isCreateWait() }

type createWaitFinished struct{}

type createWaitFailed struct {
	value error
	// code is core.CreateRecordKeptCode when the session record is a create
	// that failed before it launched; empty when the record is gone, shows a
	// failure that came later, or could not be read.
	// Only the terminal route answers it: the phone publishes a refusal's
	// text, and a kept record's text is a raw error.
	code string
}

func (createWaitFinished) isCreateWait() {}
func (createWaitFailed) isCreateWait()   {}

func plainDirectoryNotice(reason core.PlainDirectoryReason) l10n.Message {
	switch reason {
	case core.PlainDirectoryNoRepository:
		return l10n.Msg("No Git repo: this conversation edits the folder directly.")
	case core.PlainDirectoryNoCommit:
		return l10n.Msg("No Git commit yet: this conversation edits the folder directly.")
	case core.PlainDirectoryRepositoryUnusable:
		return l10n.Msg("Unusable Git repo: this conversation edits the folder directly.")
	case core.PlainDirectoryGitUnavailable:
		return l10n.Msg("Git not found: this conversation edits the folder directly.")
	default:
		return l10n.Msg("No Git commit found: this conversation edits the folder directly.")
	}
}

func checkEc2Launch(ctx context.Context, operation, target string) error {
	if operation == "" {
		return nil
	}
	_, err := blocking(ctx, func() (struct{}, error) { return struct{}{}, ec2LaunchRefusal(operation, target) })
	return err
}
