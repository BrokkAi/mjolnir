// Port of mj-worker-launch/src/worker_launch.rs.

// Launching a worker: what a session's worker is given to run with, and the
// staging that puts it on the target, from the configuration and the
// records.
//
// Rust's `config: &Config` and `state: &State` stand in for the
// `Controller` these were methods on; in Go they are *core.Config and
// *core.StateState. Rust's `&impl CommandExecutor` is core.CommandExecutor,
// `targets::TargetLocator` is core.TargetsTargetLocator, and an
// `Option<T>` result is a pointer, a nil interface, or a trailing ok bool.

package workerlaunch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// AwsCredentialSource is where this session's AWS credentials come from;
// nil when it receives none.
func AwsCredentialSource(config *core.Config, state *core.StateState, sessionID string) (*core.AwsCredentialSource, error) {
	profile, backend, environment, err := AwsSessionInputs(config, state, sessionID)
	if err != nil {
		return nil, err
	}
	return targets.Source(profile, &backend, environment)
}

// AwsCredentialSyncSource is AwsCredentialSource for the credential sync:
// the same for a profile without a role, and for one with a role every
// session that may hold Mjolnir's credentials stays managed (see
// targets.SyncSource).
func AwsCredentialSyncSource(config *core.Config, state *core.StateState, sessionID string) (*core.AwsCredentialSource, error) {
	profile, backend, environment, err := AwsSessionInputs(config, state, sessionID)
	if err != nil {
		return nil, err
	}
	return targets.SyncSource(profile, &backend, environment, state.Sessions.Index(sessionID).StagedAwsProfile)
}

// AwsRoleNotice is a notice for the person when the profile's
// `[profiles.<id>.aws]` role cannot apply to this session, and why: its
// target is raw local or EC2, or sets its own AWS credentials, or the profile
// is not a Bedrock one. ok is false when there is nothing to say.
func AwsRoleNotice(config *core.Config, state *core.StateState, sessionID string) (notice string, ok bool, err error) {
	profile, backend, environment, err := AwsSessionInputs(config, state, sessionID)
	if err != nil {
		return "", false, err
	}
	profileID := state.Sessions.Index(sessionID).LastProfile
	notice, ok = targets.UnusedRoleNotice(profileID, profile, targets.SessionHostFromTargetLocator(&backend), environment)
	return notice, ok, nil
}

// AwsSessionInputs is what decides whether this session receives synced AWS
// credentials: its profile, its backend locator and its target environment.
func AwsSessionInputs(config *core.Config, state *core.StateState, sessionID string) (*core.HarnessProfile, core.TargetsTargetLocator, map[string]string, error) {
	fail := func(err error) (*core.HarnessProfile, core.TargetsTargetLocator, map[string]string, error) {
		return nil, core.TargetsTargetLocator{}, nil, err
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return fail(errors.New("session is missing"))
	}
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return fail(errors.New("session profile is missing"))
	}
	if session.Target == nil {
		return fail(errors.New("session target is missing"))
	}
	backend, err := targets.BackendLocator(session.Target, session, config)
	if err != nil {
		return fail(err)
	}
	runtime, err := session.TargetRuntimeSettings(config)
	if err != nil {
		return fail(err)
	}
	environment, err := runtime.LaunchEnvironment()
	if err != nil {
		return fail(err)
	}
	return &profile, backend, environment, nil
}

// WorkerPlacement is where this session's worker lives: its backend locator
// and its worker root. This is decided from the session record and
// configuration alone, so a caller can name the worker root before anything
// is installed into it. ctx carries the session's worker permit, when there
// is one (Rust: worker_lifecycle::current).
func WorkerPlacement(ctx context.Context, config *core.Config, state *core.StateState, sessionID string) (core.TargetsTargetLocator, string, error) {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return core.TargetsTargetLocator{}, "", fmt.Errorf("unknown session %s", sessionID)
	}
	if session.Target == nil {
		return core.TargetsTargetLocator{}, "", errors.New("session target is missing")
	}
	if owner := store.Current(ctx, sessionID); owner != nil {
		if err := owner.VerifyTarget(session.Target); err != nil {
			return core.TargetsTargetLocator{}, "", err
		}
	}
	backend, err := targets.BackendLocator(session.Target, session, config)
	if err != nil {
		return core.TargetsTargetLocator{}, "", err
	}
	workerRoot, err := core.WorkerRoot(&backend, sessionID)
	if err != nil {
		return core.TargetsTargetLocator{}, "", err
	}
	return backend, workerRoot, nil
}

// StagedWorkerProfile is the AWS profile and login identity staged for a
// worker. Login is nil unless a profile refresh copied a login; AwsProfile
// is nil when no AWS credentials were staged.
type StagedWorkerProfile struct {
	Login      core.LoginFingerprint
	AwsProfile *string
}

// PrepareWorkerFiles installs a new worker's files and returns the AWS
// profile staged for it (nil when none). ctx must carry the session's worker
// permit (Rust: worker_lifecycle::require).
func PrepareWorkerFiles(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, history workerstaging.LaunchHistory) (*string, error) {
	profile, err := PrepareWorkerFilesFor(ctx, config, state, sessionID, backend, workerRoot, executor,
		workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall}, history)
	if err != nil {
		return nil, err
	}
	return profile.AwsProfile, nil
}

// PrepareWorkerFilesFor stages the worker's files for preparation and
// prepares the installed managed harness. Returns the AWS profile and login
// identity staged for the worker.
func PrepareWorkerFilesFor(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory) (StagedWorkerProfile, error) {
	candidate := preparation.Kind == workerstaging.WorkerFilePreparationStageCandidate
	launch, stagedProfile, err := StageWorkerFilesFor(ctx, config, state, sessionID, backend, workerRoot, executor, preparation, history, nil)
	if err != nil {
		return StagedWorkerProfile{}, err
	}
	if launch != nil && !candidate {
		if err := workerstaging.PrepareInstalledManagedHarness(executor, backend, workerRoot, launch); err != nil {
			return StagedWorkerProfile{}, err
		}
	}
	return stagedProfile, nil
}

// StageWorkerFilesFor returns the pending harness preflight (the launch
// configuration, nil when there is none) so a new checkout can finish first,
// and the AWS profile and login identity staged for the worker. ctx must
// carry the session's worker permit (Rust: worker_lifecycle::require).
func StageWorkerFilesFor(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory, createdContainer *targets.CreationObservation) (*core.WorkerLaunchConfig, StagedWorkerProfile, error) {
	panic("unported: mj-worker-launch/src/worker_launch.rs stage_worker_files_for")
}

// stageLegacyCandidateMemory stages the seed as the replica and baseline in
// a reload candidate's profile overlay, for a worker older than seed
// installation. Remove this compatibility path once workers older than seed
// installation are gone.
func stageLegacyCandidateMemory(memory *core.ProjectMemoryLaunchConfig, targetProfileHome, profileStage, seed string) ([2]string, error) {
	panic("unported: mj-worker-launch/src/worker_launch.rs stage_legacy_candidate_memory")
}

// InstallBuildCacheShim stages and verifies the session's mbx, then installs
// marked launchers in the session's `bin` directory on the worker PATH.
func InstallBuildCacheShim(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	panic("unported: mj-worker-launch/src/worker_launch.rs install_build_cache_shim")
}

func PrepareBuildCacheLinks(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	return InstallBuildCacheShim(session, backend, launch, executor)
}

// DiagnoseWorker probes the installed binary and the worker's recorded state
// after a session becomes unreachable. ok is false only when the session has
// no target to probe; a probe that fails says why.
func DiagnoseWorker(config *core.Config, state *core.StateState, sessionID string) (diagnosis string, ok bool) {
	return DiagnoseWorkerControlled(config, state, sessionID, core.ProcessExecutor{})
}

// DiagnoseWorkerControlled is DiagnoseWorker with the given executor.
func DiagnoseWorkerControlled(config *core.Config, state *core.StateState, sessionID string, executor core.CommandExecutor) (diagnosis string, ok bool) {
	panic("unported: mj-worker-launch/src/worker_launch.rs diagnose_worker_controlled")
}

// WorkerRecoveryPlan is a non-destructive liveness probe plus commands that
// replace a confirmed dead session worker without touching its durable relay
// files. The session manager runs both off its async actor. ctx carries the
// session's worker permit, when there is one (see WorkerPlacement).
func WorkerRecoveryPlan(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, operation *core.MoveOperation) (sessiontypes.WorkerRecoveryPlan, error) {
	fail := func(err error) (sessiontypes.WorkerRecoveryPlan, error) {
		return sessiontypes.WorkerRecoveryPlan{}, err
	}
	backend, workerRoot, err := WorkerPlacement(ctx, config, state, sessionID)
	if err != nil {
		return fail(err)
	}
	launch, err := WorkerLaunchConfigForMove(config, state, sessionID, &backend, operation)
	if err != nil {
		return fail(err)
	}
	workspace := workerstaging.WorkerWorkspaceForRecovery(&backend, launch.Cwd)
	sourceTarget := state.Sessions.Index(sessionID).Target
	if sourceTarget == nil {
		return fail(errors.New("session target is missing"))
	}
	target, err := targets.TargetRecoveryPlan(&backend, sessionID)
	if err != nil {
		return fail(err)
	}
	livenessProbe, err := targets.NewWorkerControlPlan(
		fmt.Sprintf("probe the worker of session %s", sessionID),
		[]targets.ControlCommand{workerstaging.WorkerLivenessCommand(&backend, workerRoot)},
		&backend,
		sessionID,
	)
	if err != nil {
		return fail(err)
	}
	exitRecord := workerstaging.WorkerExitRecordCommand(&backend, workerRoot)
	binaryRefresh, err := workerstaging.WorkerBinaryRefreshPlan(&backend, sessionID)
	if err != nil {
		return fail(err)
	}
	launchRefresh, err := workerstaging.WorkerLaunchRefreshPlan(&backend, sessionID, &launch)
	if err != nil {
		return fail(err)
	}
	restart, err := targets.NewWorkerControlPlan(
		fmt.Sprintf("restart Mjolnir worker for session %s", sessionID),
		[]targets.ControlCommand{
			workerstaging.StopWorkerCommand(&backend, workerRoot),
			targets.ControlCommandFromCommandSpec(workerstaging.StartWorkerCommand(&backend, workerRoot)),
		},
		&backend,
		sessionID,
	)
	if err != nil {
		return fail(err)
	}
	return sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  sourceTarget,
		Target:        target,
		Workspace:     workspace,
		LivenessProbe: livenessProbe,
		ExitRecord:    &exitRecord,
		BinaryRefresh: binaryRefresh,
		LaunchRefresh: &launchRefresh,
		Restart:       restart,
	}, nil
}

// SessionLaunchConfig is the launch config for a session, including what
// depends on its sub-agent role, its project memory configuration (nil when
// it has none), and its target profile home. The first launch and every
// relaunch use this, so a relaunched worker keeps its delegation tools and a
// relaunched child keeps its parent's workspace.
func SessionLaunchConfig(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	fail := func(err error) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
		return core.WorkerLaunchConfig{}, nil, "", err
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return fail(fmt.Errorf("unknown session %s", sessionID))
	}
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return fail(errors.New("session profile is missing"))
	}
	runtime, err := session.TargetRuntimeSettings(config)
	if err != nil {
		return fail(err)
	}
	targetEnvironment, err := runtime.LaunchEnvironment()
	if err != nil {
		return fail(err)
	}
	awsSource, err := targets.SourceForStagedProfile(&profile, backend, targetEnvironment, session.StagedAwsProfile)
	if err != nil {
		return fail(err)
	}
	return sessionLaunchConfigWithSource(config, state, sessionID, backend, history, targetEnvironment, awsSource)
}

// sessionLaunchConfigWithSource is SessionLaunchConfig with the AWS
// credential source already resolved (nil when the session receives none)
// and targetEnvironment, the target environment resolved once for this
// launch.
func sessionLaunchConfigWithSource(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory, targetEnvironment map[string]string, awsSource *core.AwsCredentialSource) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	fail := func(err error) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
		return core.WorkerLaunchConfig{}, nil, "", err
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return fail(fmt.Errorf("unknown session %s", sessionID))
	}
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return fail(errors.New("session profile is missing"))
	}
	owner, err := state.WorkspaceOwner(sessionID)
	if err != nil {
		return fail(err)
	}
	checkout := owner.RecordCheckout()
	if err := session.ValidateConfigurationIn(checkout, config); err != nil {
		return fail(err)
	}
	var bundle *core.ProjectBundle
	if _, hasDirectory := checkout.ProjectDirectory(); !hasDirectory {
		bundle = owner.ProjectBundle(config)
	}
	target, err := session.TargetRuntimeSettings(config)
	if err != nil {
		return fail(err)
	}
	subagent := state.Subagents.GetShared(sessionID)
	var workingDirectories []string
	cursor := sessionID
	visited := map[string]struct{}{}
	for cursor != owner.ID {
		if _, seen := visited[cursor]; seen {
			return fail(errors.New("cycle in borrowed workspace ancestry"))
		}
		visited[cursor] = struct{}{}
		child := state.Subagents.GetShared(cursor)
		if child == nil {
			return fail(errors.New("borrowed workspace is missing its parent relation"))
		}
		if child.WorkingDirectory != "" {
			workingDirectories = append(workingDirectories, child.WorkingDirectory)
		}
		cursor = child.ParentSessionID
		if ownerID, known := state.EnvironmentOwnerID(cursor); !known || ownerID != owner.ID {
			return fail(errors.New("borrowed workspace parent is outside its environment"))
		}
	}
	slices.Reverse(workingDirectories)
	pinnedMemoryKey, err := pinnedLegacyMemoryKey(session, owner)
	if err != nil {
		return fail(err)
	}
	launch, projectMemory, targetProfileHome, err := workerstaging.WorkerLaunchConfigWithCheckout(
		session,
		checkout,
		&profile,
		bundle,
		backend,
		workerstaging.LaunchWorkspace{
			SessionID:          owner.ID,
			Container:          owner.ContainerWorkspace,
			ParentWorktree:     owner.ManagedWorktree,
			Owner:              owner,
			WorkingDirectories: workingDirectories,
		},
		target,
		maps.Clone(targetEnvironment),
		config,
		awsSource,
		pinnedMemoryKey,
	)
	if err != nil {
		return fail(err)
	}
	launch.GithubSubscribe = githubSubscribeEnabled(config, session, subagent)
	launch.ReviewerLaunch = nil
	if subagent != nil {
		record, err := store.LoadSubagent(sessionID)
		if err != nil {
			return fail(err)
		}
		if record == nil {
			return fail(errors.New("sub-agent launch record is missing"))
		}
		launch.ReviewerLaunch = record.ReviewerLaunch
	}
	if reviewer := launch.ReviewerLaunch; reviewer != nil {
		// The record's own bridge command is the script this build's daemon
		// generated when the review started. Ask the generator again: a
		// script saved before a harness pin bump names the old pinned
		// version, and a worker treats an unrecognized one as a custom
		// command and runs it as given.
		launch.BridgeCommand, launch.BridgeArgs = core.FallbackLaunch(reviewer.Harness, reviewer.ExecutionPolicy)
		launch.ExecutionPolicy = reviewer.ExecutionPolicy
		if awsSource != nil {
			workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, targetProfileHome, awsSource)
		}
		launch.ExcludedEnvironment = slices.Clone(reviewer.ExcludedEnvironment)
	}
	// Read by the target-side MCP server from launch.json beside its socket,
	// independently of how each harness starts or registers that server.
	for _, name := range []string{core.ChildReportDirEnv, core.ChildReportLimitEnv} {
		delete(launch.Environment, name)
	}
	if subagent != nil {
		report, err := store.LoadSubagentReport(sessionID)
		if err != nil {
			return fail(err)
		}
		if report.ReportDir != nil {
			launch.Environment[core.ChildReportDirEnv] = *report.ReportDir
			launch.Environment[core.ChildReportLimitEnv] = strconv.FormatUint(
				core.MaxChildReportBytes(config.Subagents.MaxConcurrent), 10)
		}
	}
	if subagent != nil {
		launch.Environment[core.SessionManagedSubagentEnv] = "1"
		delete(launch.Environment, core.SessionMessageMCPEnv)
	} else {
		delete(launch.Environment, core.SessionManagedSubagentEnv)
		// This controller grants the message-only server to every
		// top-level session; the worker trusts only this marker.
		launch.Environment[core.SessionMessageMCPEnv] = "1"
	}
	_, attached := checkout.(core.CheckoutAttached)
	_, storedHistory := history.(workerstaging.LaunchHistoryStored)
	if subagent == nil &&
		attached &&
		!(session.Project != nil && session.Project.PrimaryIsPlainDirectory()) &&
		storedHistory &&
		session.Checkpoint == nil &&
		session.NativeSessionID == nil {
		launch.Environment[core.SessionRawLaunchRecordEnv] = "1"
	} else {
		delete(launch.Environment, core.SessionRawLaunchRecordEnv)
	}
	workerstaging.ApplyJevSettings(&launch, &config.Jev)
	launch.AgentMailboxesEnabled = true
	var subagentView *core.SubagentRecord
	if subagent != nil {
		view := subagent.ToRecordView()
		subagentView = &view
	}
	var policy core.SubagentPolicy
	if session.Subagents != nil {
		policy = *session.Subagents
	}
	launch.Subagents = policy.ForLaunch(profile.Kind, subagentView)
	// Only a delegating parent's spawn tool reads this. Other sessions keep
	// the default, so their launch files do not change.
	launch.SubtleSubagents = !launch.Subagents.UsesMjolnir() || config.Subagents.OffersSubtle(launch.Subagents)
	owns, known := state.OwnsEnvironment(sessionID)
	ownsEnvironment := known && owns
	launch.Oracle = workerstaging.OracleLaunchEnabled(session, ownsEnvironment, &config.Subagents)
	// Registration decided whether this child can be given the tool.
	launch.HandbackTool = subagent != nil && subagent.HandbackTool
	launch.SubagentKind = nil
	if subagent != nil {
		kind := subagent.Kind
		launch.SubagentKind = &kind
	}
	launch.Orchestrator = subagent != nil && subagent.Orchestrator
	launch.OrchestratorsEnabled = subagent == nil && launch.Subagents.OrchestratorsEnabled()

	// The child's harness opens on its spawn model instead of switching
	// to it from the profile default before the first turn (issue 1217).
	launch.InitialModel = nil
	if subagent != nil {
		group := core.GeneratedPromptSubagentSpawnID(subagent.Kind.StartupRequestKey(subagent.RequestKey))
		steps, err := store.LoadStartupGroup(sessionID, group)
		if err != nil {
			return fail(err)
		}
		// The assignment is delivered at most once per session history.
		// A restore deletes the worker's command receipts, so the history
		// decides: once the assignment has started, the conversation
		// already holds it and the settings it was sent with.
		promptID := store.StartupStepID(group, "prompt")
		assignmentStarted, err := workerstaging.PromptStarted(sessionID, history, promptID)
		if err != nil {
			return fail(err)
		}
		sameSpawnService := session.LastProfile == subagent.ProfileID
		if !sameSpawnService {
			if spawn, ok := config.Profiles[subagent.ProfileID]; ok {
				// An error from native_continuity reads as false (`.ok()`).
				continuity, err := config.NativeContinuity(spawn.Kind, subagent.ProfileID, session.LastProfile)
				sameSpawnService = err == nil && continuity
			}
		}
		if !assignmentStarted && sameSpawnService {
			launch.InitialModel = cloneOptionalString(subagent.Model)
		}
		if !assignmentStarted {
			commands, err := initialWorkerCommands(steps, sameSpawnService)
			if err != nil {
				return fail(err)
			}
			launch.InitialCommands = commands
		}
	}
	// The workspace owner requests review before pushing. The worker derives
	// the review tools and the push gate from this one value.
	if ownsEnvironment {
		if _, missing, ok := state.EffectiveReview(sessionID); !ok {
			slog.Warn("review choice cannot be resolved; launching without review tools",
				"session_id", sessionID, "missing", missing)
		}
		launch.ReviewTrigger = state.EffectiveReviewConfig(&config.Review, sessionID).Trigger()
	} else {
		launch.ReviewTrigger = core.ReviewTriggerOff
	}
	return launch, projectMemory, targetProfileHome, nil
}

// initialWorkerCommands is the sub-agent's startup steps as the commands the
// worker runs before its first turn. Without sameSpawnService the model,
// effort and thought-level configuration steps are dropped: the session
// runs on another service than the one the child was spawned for. A step
// that does not parse, or that takes no input, fails the launch.
func initialWorkerCommands(steps []store.StartupDelivery, sameSpawnService bool) ([]core.InitialWorkerCommand, error) {
	commands := make([]core.InitialWorkerCommand, 0, len(steps))
	for _, step := range steps {
		decoded, decodeErr := store.UnmarshalStartupStep([]byte(step.StepJSON))
		if !sameSpawnService && decodeErr == nil {
			if configure, ok := decoded.(store.StartupStepConfigure); ok &&
				(configure.Key == "model" || configure.Key == "effort" || configure.Key == "thought_level") {
				continue
			}
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		var command core.RelayCommand
		optional := false
		switch decoded := decoded.(type) {
		case store.StartupStepConfigure:
			command = core.RelayCommandSetConfig{Key: decoded.Key, Value: decoded.Value}
			optional = decoded.Optional
		case store.StartupStepApiPrompt:
			command = core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
				Kind: acpschema.ContentBlockKindText,
				Text: &acpschema.TextContent{Text: decoded.Text},
			}}}
		default:
			return nil, errors.New("sub-agent startup contains a non-input step")
		}
		commands = append(commands, core.InitialWorkerCommand{
			CommandID: step.CommandID,
			Command:   command,
			Optional:  optional,
		})
	}
	return commands, nil
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// githubSubscribeEnabled is whether the session's launch offers the
// gh_subscribe tool: GitHub events are on for the session, and it is a
// primary session or an orchestrator.
func githubSubscribeEnabled(config *core.Config, session *core.SessionRecord, subagent *core.SubagentMetadata) bool {
	return config.GithubEventsEnabled() &&
		!session.NoGithubEvents &&
		(subagent == nil || (subagent.Kind == core.SubagentKindWorker && subagent.Orchestrator))
}

// CurrentWorkerLaunchConfig is the session's launch config under its stored
// move operation, if any.
func CurrentWorkerLaunchConfig(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator) (core.WorkerLaunchConfig, error) {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return core.WorkerLaunchConfig{}, err
	}
	return WorkerLaunchConfigForMove(config, state, sessionID, backend, operation)
}

// WorkerLaunchConfigForMove is the session's launch config under operation
// (nil when there is none): a checkpoint-only move of the session's own
// source runs the worker in checkpoint-only mode.
func WorkerLaunchConfigForMove(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, operation *core.MoveOperation) (core.WorkerLaunchConfig, error) {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return core.WorkerLaunchConfig{}, fmt.Errorf("unknown session %s", sessionID)
	}
	launch, _, _, err := SessionLaunchConfig(config, state, sessionID, backend, workerstaging.LaunchHistoryStored{})
	if err != nil {
		return core.WorkerLaunchConfig{}, err
	}
	if operation != nil &&
		operation.SourceCheckpointOnly &&
		operation.DestinationTarget == nil &&
		slices.Contains([]core.MovePhase{
			core.MovePhaseCapturing,
			core.MovePhaseTransferring,
			core.MovePhaseRestoring,
			core.MovePhaseDestinationStarting,
			core.MovePhaseFailed,
			core.MovePhaseCancelled,
		}, operation.Phase) &&
		session.LastProfile == operation.SourceProfileID &&
		reflect.DeepEqual(session.Target, operation.SourceTarget) &&
		slices.Contains([]core.SessionState{
			core.SessionStateRunning,
			core.SessionStateDisconnected,
			core.SessionStateClosing,
		}, session.State) {
		launch.RunMode = core.WorkerRunModeCheckpointOnly
	}
	return launch, nil
}

// ProjectMemorySyncTarget is where the session's project memory is
// synchronized, or nil for a session that has none.
func ProjectMemorySyncTarget(config *core.Config, state *core.StateState, sessionID string) (*sessiontypes.ProjectMemorySyncTarget, error) {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	if session.NoProjectMemory {
		return nil, nil
	}
	if session.Target == nil {
		return nil, errors.New("session target is missing")
	}
	backend, err := targets.BackendLocator(session.Target, session, config)
	if err != nil {
		return nil, err
	}
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return nil, errors.New("session profile is missing")
	}
	owner, err := state.WorkspaceOwner(sessionID)
	if err != nil {
		return nil, err
	}
	checkout := owner.RecordCheckout()
	if err := session.ValidateConfigurationIn(checkout, config); err != nil {
		return nil, err
	}
	var bundle *core.ProjectBundle
	if _, hasDirectory := checkout.ProjectDirectory(); !hasDirectory {
		bundle = owner.ProjectBundle(config)
	}
	primary, additional, err := workerstaging.LaunchWorkspacePaths(checkout, bundle, &backend, &workerstaging.LaunchWorkspace{
		SessionID:          owner.ID,
		Container:          owner.ContainerWorkspace,
		ParentWorktree:     owner.ManagedWorktree,
		Owner:              owner,
		WorkingDirectories: []string{},
	})
	if err != nil {
		return nil, err
	}
	targetHome := targets.TargetProfileHome(&backend, sessionID, &profile)
	pinnedMemoryKey, err := pinnedLegacyMemoryKey(session, owner)
	if err != nil {
		return nil, err
	}
	launch, err := workerstaging.ProjectMemoryLaunch(session, checkout, bundle, primary, additional, targetHome, owner.ManagedWorktree, pinnedMemoryKey)
	if err != nil {
		return nil, err
	}
	relay, err := targets.ProjectMemoryRelayCommand(&backend, sessionID)
	if err != nil {
		return nil, err
	}
	return &sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: workerstaging.CanonicalMemoryRoot(launch.ProjectKey),
		Relay:         relay,
	}, nil
}

// pinnedLegacyMemoryKey is the legacy project-memory key a host migration
// pinned for a session without a project, or else for its workspace owner;
// nil when none is.
func pinnedLegacyMemoryKey(session, owner *core.SessionRecord) (*string, error) {
	if session.Project != nil {
		return nil, nil
	}
	key, err := store.ReadPinnedMemoryKey(session.ID)
	if err != nil {
		return nil, err
	}
	if key != nil || session.ID == owner.ID {
		return key, nil
	}
	return store.ReadPinnedMemoryKey(owner.ID)
}

// ConfigureStagedReviewMCP writes servers into the staged profile of a
// harness that reads its MCP configuration from disk.
//
// Claude Code reads `mcpServers` from `.claude.json` in its config
// directory; Kimi reads `mcpServers` from `mcp.json` in its home, and needs
// the runtime id its own schema carries. Both files are the reviewer's
// private copy, so nothing here can reach the user's own configuration.
//
// The file is rewritten as serde_json writes a `serde_json::Value` without
// preserve_order: keys sorted, two-space indentation, no HTML escaping,
// numbers kept as written, and a final newline.
func ConfigureStagedReviewMCP(harness core.HarnessKind, profileStage string, servers []core.ReviewMcpServer) error {
	panic("unported: mj-worker-launch/src/worker_launch.rs configure_staged_review_mcp")
}

// ReconnectCommand is the command that opens a relay connection to a
// session's worker.
func ReconnectCommand(config *core.Config, state *core.StateState, sessionID string) (core.CommandSpec, error) {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return core.CommandSpec{}, fmt.Errorf("unknown session %s", sessionID)
	}
	if err := state.ValidateSessionConfiguration(session, config); err != nil {
		return core.CommandSpec{}, err
	}
	if session.Target == nil {
		return core.CommandSpec{}, errors.New("session has no target")
	}
	backend, err := targets.BackendLocator(session.Target, session, config)
	if err != nil {
		return core.CommandSpec{}, err
	}
	plan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if len(plan.Commands) == 0 {
		return core.CommandSpec{}, errors.New("reconnect plan is empty")
	}
	return plan.Commands[0], nil
}
