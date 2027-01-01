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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// AwsCredentialSource is where this session's AWS credentials come from;
// nil when it receives none.
func AwsCredentialSource(config *core.Config, state *core.StateState, sessionID string) (*core.AwsCredentialSource, error) {
	profile, backend, environment, err := awsSessionInputs(config, state, sessionID, false)
	if err != nil {
		return nil, err
	}
	return targets.Source(profile, &backend, environment)
}

// AwsCredentialSyncSource uses the accepted launch. Only workers whose launch
// predates credential tracking need their provider reconstructed.
func AwsCredentialSyncSource(config *core.Config, state *core.StateState, sessionID string) (*core.AwsCredentialSource, core.LaunchSite, error) {
	profile, backend, environment, err := awsSessionInputs(config, state, sessionID, true)
	if profile == nil {
		return nil, core.LaunchSite{}, err
	}
	session := state.Sessions.Index(sessionID)
	site := core.LaunchSite{OS: backend.HostOS(), Environment: environment, NoGithubCredentials: session.NoGithubCredentials}
	if err != nil && profile.AWS == nil {
		return nil, site, err
	}
	source, selectionErr := targets.SyncSource(profile, &backend, environment, session.WorkerAWS())
	if err != nil {
		// A role still governs withdrawal when a legacy reference fails.
		if source != nil {
			source.Mints = false
		}
		return source, site, err
	}
	return source, site, selectionErr
}

// AwsRoleNotice is a notice for the person when the profile's
// `[profiles.<id>.aws]` role cannot apply to this session, and why: its
// target is raw local or EC2, or sets its own AWS credentials, or the profile
// is not a Bedrock one. ok is false when there is nothing to say.
func AwsRoleNotice(config *core.Config, state *core.StateState, sessionID string) (notice string, ok bool, err error) {
	profile, backend, environment, err := awsSessionInputs(config, state, sessionID, false)
	if err != nil {
		return "", false, err
	}
	profileID := state.Sessions.Index(sessionID).LastProfile
	words, ok := targets.UnusedRoleNotice(profileID, profile, targets.SessionHostFromTargetLocator(&backend), backend.HostOS(), environment)
	return words.English(), ok, nil
}

// Only a launch needs every environment reference. A legacy sync can still
// use the login environment when an AWS-only reference fails.
func awsSessionInputs(config *core.Config, state *core.StateState, sessionID string, sync bool) (*core.HarnessProfile, core.TargetsTargetLocator, map[string]string, error) {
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
	if sync && session.WorkerAWS().KnownCredentialLaunch() {
		return &profile, backend, nil, nil
	}
	runtime, err := session.TargetRuntimeSettings(config)
	if err != nil {
		return fail(err)
	}
	if sync {
		environment, err := targets.LegacySyncEnvironment(&profile, runtime)
		return &profile, backend, environment, err
	}
	environment, err := runtime.LaunchEnvironment()
	return &profile, backend, environment, err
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

// StagedWorkerProfile carries the settings and credential identities staged
// together for a worker. Login is nil unless a refresh or candidate copied a
// login; LoginExpiresAtMs is that login's expiry, read from the same bytes
// (nil when the login names none or is identified by file).
// AwsProfile is nil when no AWS credentials were staged.
type StagedWorkerProfile struct {
	Site             core.LaunchSite
	Login            core.LoginFingerprint
	LoginExpiresAtMs *int64
	AwsProfile       *string
	Settings         []byte
}

// PrepareWorkerFiles installs a new worker's files and returns the staged
// profile and exact settings. ctx must carry the session's worker
// permit (Rust: worker_lifecycle::require).
func PrepareWorkerFiles(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, history workerstaging.LaunchHistory) (*StagedWorkerProfile, error) {
	profile, err := PrepareWorkerFilesFor(ctx, config, state, sessionID, backend, workerRoot, executor,
		workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall}, history)
	if err != nil {
		return nil, err
	}
	return &profile, nil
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
		if err := workerstaging.PrepareInstalledManagedHarness(executor, backend, workerRoot, launch, stagedProfile.Settings); err != nil {
			return StagedWorkerProfile{}, err
		}
	}
	return stagedProfile, nil
}

// RequestGoalResume gives a native Codex session a fresh goal recovery request
// whether Resume restages its profile or replaces a live parent in place.
func RequestGoalResume(session *core.SessionRecord, launch *core.WorkerLaunchConfig) error {
	if session.NativeSessionID != nil && launch.Harness == core.HarnessKindCodex {
		request, err := core.NewSessionID()
		if err != nil {
			return err
		}
		launch.GoalResumeRequest = &request
	}
	return nil
}

// AdmitWorkerProfile checks placement and profile eligibility even when a
// live replacement retains the profile already on the target.
// The environment ID belongs to the owner even when this worker borrows it.
func AdmitWorkerProfile(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator) (core.LaunchSite, string, error) {
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return core.LaunchSite{}, "", err
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return core.LaunchSite{}, "", fmt.Errorf("unknown session %s", sessionID)
	}
	target := session.Target
	if target == nil {
		return core.LaunchSite{}, "", errors.New("worker preparation has no committed placement")
	}
	if err := owner.VerifyTarget(target); err != nil {
		return core.LaunchSite{}, "", err
	}
	environmentID, err := store.AdmitEnvironmentWorkerID(sessionID, target)
	if err != nil {
		return core.LaunchSite{}, "", err
	}
	profile, ok := config.Profiles[session.LastProfile]
	if !ok {
		return core.LaunchSite{}, "", errors.New("session profile is missing")
	}
	runtime, err := session.TargetRuntimeSettings(config)
	if err != nil {
		return core.LaunchSite{}, "", err
	}
	targetEnvironment, err := runtime.LaunchEnvironment()
	if err != nil {
		return core.LaunchSite{}, "", err
	}
	// The launch's own site: the target's environment is part of what the
	// harness reads, so it can supply what the profile needs, and the
	// session's GitHub credential policy decides what the worker removes
	// from it.
	site := core.LaunchSite{OS: backend.HostOS(), Environment: targetEnvironment, NoGithubCredentials: session.NoGithubCredentials}
	if reason, refused := profile.RefusalAt(session.LastProfile, site); refused {
		return core.LaunchSite{}, "", core.ProfileRefusal(session.LastProfile, reason)
	}
	return site, environmentID, nil
}

// StageWorkerFilesFor returns the pending harness preflight (the launch
// configuration, nil when there is none) so a new checkout can finish first,
// and the AWS profile and login identity staged for the worker. ctx must
// carry the session's worker permit (Rust: worker_lifecycle::require).
func StageWorkerFilesFor(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, preparation workerstaging.WorkerFilePreparation, history workerstaging.LaunchHistory, createdContainer *targets.CreationObservation) (*core.WorkerLaunchConfig, StagedWorkerProfile, error) {
	timing := NewLaunchPhaseTimer(sessionID, "prepare worker files")
	defer timing.End()
	fail := func(err error) (*core.WorkerLaunchConfig, StagedWorkerProfile, error) {
		return nil, StagedWorkerProfile{}, err
	}
	site, environmentID, err := AdmitWorkerProfile(ctx, config, state, sessionID, backend)
	if err != nil {
		return fail(err)
	}
	session := state.Sessions.GetShared(sessionID)
	targetEnvironment := site.Environment
	target := session.Target
	profile := config.Profiles[session.LastProfile]
	awsSource, err := targets.Source(&profile, backend, targetEnvironment)
	if err != nil {
		return fail(err)
	}
	launch, _, targetProfileHome, err := sessionLaunchConfigWithSource(config, state, sessionID, backend, history, targetEnvironment, awsSource)
	if err != nil {
		return fail(err)
	}

	launch.ResumeDirectory = preparation.DirectoryChange
	if err := RequestGoalResume(session, &launch); err != nil {
		return fail(err)
	}
	candidate := preparation.Kind == workerstaging.WorkerFilePreparationStageCandidate
	if candidate {
		if err := core.ValidateCandidateID(preparation.CandidateID); err != nil {
			return fail(err)
		}
		operationID := preparation.OperationID
		launch.AcceptedReloadOperationID = &operationID
	}
	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		return fail(fmt.Errorf("create worker staging directory: %w", rustIOError(err)))
	}
	defer privateStage.Drop()
	staging := privateStage.Path
	seedStage := filepath.Join(staging, "project-memory-seed")
	var seedVersion core.TreeVersion
	if launch.ProjectMemory != nil {
		if seedVersion, err = workerstaging.StageMemorySeed(launch.ProjectMemory, seedStage); err != nil {
			return fail(err)
		}
	}
	projectMemory := launch.ProjectMemory
	targetOS := core.SshHostOsPosix
	if windows, ok := targets.WindowsTargetOf(backend); ok {
		targetOS = core.SshHostOsWindows
		if projectMemory != nil && preparation.Kind != workerstaging.WorkerFilePreparationInstall && !windows.Local() && preparation.WindowsMemorySeedRunner == nil {
			return fail(workerstaging.ErrWindowsWorkerNeedsPreparation)
		}
	}
	installSeed := func() error {
		if projectMemory == nil {
			return nil
		}
		attempt, err := store.NextMemorySeedAttempt()
		if err != nil {
			return err
		}
		destination := core.ProjectMemorySeedRootForTarget(projectMemory.BaselineRoot, targetOS)
		if _, windows := targets.WindowsTargetOf(backend); windows {
			if preparation.Kind == workerstaging.WorkerFilePreparationInstall {
				worker, err := workerstaging.WorkerInstallForTarget(backend, executor)
				if err != nil {
					return err
				}
				source, _ := worker.HostBinary()
				return workerstaging.InstallWindowsMemorySeed(executor, backend, sessionID, source, seedStage, destination, attempt)
			}
			return workerstaging.InstallPreparedWindowsMemorySeed(executor, backend, sessionID, seedStage, destination, preparation.WindowsMemorySeedRunner, attempt)
		}
		return workerstaging.InstallMemorySeed(executor, backend, sessionID, seedStage, destination, attempt)
	}
	launchPath := filepath.Join(staging, "settings.json")
	if err := launch.Write(launchPath); err != nil {
		return fail(err)
	}
	settings, err := os.ReadFile(launchPath)
	if err != nil {
		return fail(err)
	}
	ownershipPath := filepath.Join(staging, "ownership.json")
	instanceID, err := store.OwnershipIdentity()
	if err != nil {
		return fail(err)
	}
	instance := instanceID.String()
	ownership := core.WorkerOwnership{
		Version:             core.WorkerOwnershipVersion,
		NoGithubCredentials: session.NoGithubCredentials,
		WorkspaceID:         session.WorkspaceID,
		SessionID:           sessionID,
		ProfileID:           session.LastProfile,
		BundleID:            session.BundleID,
		TargetTemplateID:    session.TargetTemplateID,
		InstanceID:          &instance,
	}
	if err := ownership.Write(ownershipPath); err != nil {
		return fail(err)
	}
	relation := state.Subagents.GetShared(sessionID)
	peer := core.WorkerPeerInfo{
		SessionID:    sessionID,
		SubagentKind: launch.SubagentKind,
		Orchestrator: relation != nil && relation.Orchestrator,
		Oracle:       relation != nil && relation.Kind == core.SubagentKindOracle,
	}
	if relation != nil {
		parent, task := relation.ParentSessionID, relation.TaskName
		peer.ParentSessionID, peer.TaskName = &parent, &task
		report, err := store.LoadSubagentReport(sessionID)
		if err != nil {
			return fail(err)
		}
		peer.ReportDir = report.ReportDir
	}
	if bare, ok := target.(core.TargetLocatorSshBare); ok && bare.WorkerID == nil {
		peer.Workspace = &bare.Workspace
	}
	peerBody, err := core.SerdeJSON(peer)
	if err != nil {
		return fail(err)
	}
	if err := core.AtomicWrite(filepath.Join(staging, core.WorkerPeerFile), peerBody); err != nil {
		return fail(err)
	}

	refresh := preparation.Kind == workerstaging.WorkerFilePreparationRefreshProfile
	// The current worker goes in before any live file changes. It reads the
	// settings an earlier build wrote, but an earlier worker refuses settings
	// with fields it does not know, so a failure at any point below leaves a
	// worker that can read the settings beside it (#2185).
	if !candidate && !preparation.BinaryInstalled {
		if err := installCurrentWorker(executor, backend, sessionID, refresh); err != nil {
			return fail(err)
		}
	}

	// Every session runs from a staged copy of its profile, on every target,
	// so targetProfileHome is always a home the session owns and the stage
	// is always installed there.
	profileStage := filepath.Join(staging, "profile")
	stagingTiming := NewLaunchPhaseTimer(sessionID, "stage harness profile")
	profileFiles, err := workerstaging.StageProfileWithCatalog(
		session.LastProfile,
		&profile,
		core.CanonicalSkillSources(profile.Kind),
		profileStage,
		site,
		workerstaging.CatalogNetworkFor(&profile, site, launch.Cwd),
		preparation.CatalogFetcher(executor, backend, workerRoot),
		workerstaging.CatalogCacheFor(backend).WithEnvironment(environmentID),
	)
	stagingTiming.End()
	if err != nil {
		return fail(err)
	}
	removed, err := profileFiles.OmitProfilePathGrants(backend)
	if err != nil {
		return fail(err)
	}
	if len(removed) > 0 {
		slog.Info("omitted the profile's path rules, which are written for this machine", "session_id", sessionID, "paths", removed)
		// An unconstrained session is not limited by path rules.
		if launch.ExecutionPolicy == core.ExecutionPolicyConfiguredApprovals {
			remedy := l10n.Msg("If the agent supports extra directories, you can allow writing to one there: add it to the runtime's writable directories in Settings.")
			if _, container := backend.ContainerEndpoint(); container {
				remedy = l10n.Msg("To give a container a directory, attach it to the session.")
			}
			executor.NotifyNotice(l10n.CountMsg(len(removed),
				"%d path rule in the %s profile was left out, because it is written for this machine and does not apply to this session's runtime: %s. %s",
				"%d path rules in the %s profile were left out, because they are written for this machine and do not apply to this session's runtime: %s. %s",
				len(removed), profile.Kind.DisplayName(), strings.Join(removed, ", "), remedy))
		}
	}
	trusted, err := workerstaging.OmitProfileFolderTrust(profile.Kind, profileStage, backend)
	if err != nil {
		return fail(err)
	}
	if trusted > 0 {
		slog.Info("omitted the profile's folder trust, which is given to folders of this machine", "session_id", sessionID, "entries", trusted)
	}
	if paths := workerstaging.ConfiguredWritablePaths(config, session, backend, launch.ExecutionPolicy); len(paths) > 0 && profile.Kind == core.HarnessKindMuse {
		executor.NotifyNotice(l10n.Msg("Muse works in one directory, so it cannot use the runtime's writable directories: %s", strings.Join(paths, ", ")))
	}
	stagedProfile := StagedWorkerProfile{Settings: settings, Site: site}
	if awsSource != nil {
		credentials, err := targets.Obtain(sessionID, awsSource, executor)
		if err != nil {
			return fail(err)
		}
		if _, err := credentials.Install(profileStage, targetProfileHome); err != nil {
			return fail(err)
		}
		profileName := credentials.Profile()
		stagedProfile.AwsProfile = &profileName
	} else if notice, ok := targets.UnusedRoleNotice(
		session.LastProfile,
		&profile,
		targets.SessionHostFromTargetLocator(backend),
		backend.HostOS(),
		targetEnvironment,
	); ok {
		executor.NotifyNotice(notice)
	}
	if err := workerstaging.StageClaudeKeychainLoginForTarget(
		&profile,
		core.HarnessHostCurrent(),
		profileStage,
		launch.Environment,
		executor,
		backend.HostOS(),
	); err != nil {
		return fail(err)
	}
	if err := workerstaging.StageManagedSkills(profile.Kind, profileStage, target.SkillsScope()); err != nil {
		return fail(err)
	}
	if err := workerstaging.AppendHelTargetEnvironment(profile.Kind, profileStage, backend); err != nil {
		return fail(err)
	}
	// Edits to attachment settings apply on the next container creation;
	// describe this container's creation snapshot while it is retained.
	attachments := core.AppliedContainerSettingsOf(session).AdditionalMounts
	storage, err := targets.InspectContainerStorageObserved(backend, attachments, createdContainer, executor)
	if err != nil {
		return fail(err)
	}
	if err := workerstaging.AppendContainerStorageGuidance(
		profile.Kind,
		profileStage,
		backend,
		session.ContainerWorkspace,
		storage.ManagedTemporaryVolume,
		storage.Attachments,
	); err != nil {
		return fail(err)
	}
	if err := workerstaging.AppendSessionStateInstructions(profile.Kind, profileStage); err != nil {
		return fail(err)
	}
	if err := workerstaging.AppendSubagentPolicy(
		profile.Kind,
		profileStage,
		&launch.Subagents,
		config.Subagents.MaxConcurrent,
		launch.SubtleSubagents,
	); err != nil {
		return fail(err)
	}
	if err := workerstaging.ApplyStagedExecutionSetting(profile.Kind, launch.ExecutionPolicy, profileStage); err != nil {
		return fail(err)
	}
	if reviewer := launch.ReviewerLaunch; reviewer != nil &&
		core.ReviewMcpDeliveryForHarness(profile.Kind) == core.ReviewMcpDeliveryHarnessProfile {
		if err := ConfigureStagedReviewMCP(profile.Kind, profileStage, reviewer.MCPServers); err != nil {
			return fail(err)
		}
	}
	// The `mj-agents` registration is not staged here: the worker writes
	// it on every start, because an upgrade or recovery replaces the
	// launch configuration without restaging this profile.
	if profile.Kind == core.HarnessKindClaude {
		if err := workerstaging.ConfigureClaudeMailboxHook(profileStage, workerRoot, targetOS); err != nil {
			return fail(err)
		}
	}
	sharedPaths := slices.Clone(workerstaging.SharedProfilePaths(profile.Kind))
	if projectMemory != nil && candidate && preparation.WorkerProtocol < core.RelayProjectMemorySeedProtocol {
		legacy, err := stageLegacyCandidateMemory(projectMemory, targetProfileHome, profileStage, seedStage, targetOS)
		if err != nil {
			return fail(err)
		}
		sharedPaths = append(sharedPaths, legacy[:]...)
	}
	if core.DeliveredByStaging(profile.Kind) {
		// Rust's `Result<String, String>`: the index text, or the reason it
		// is unavailable when indexFailed.
		index, indexFailed := "", false
		if projectMemory != nil {
			contents, _, err := workerstaging.StagedMemoryIndex(seedStage)
			if err != nil {
				index, indexFailed = err.Error(), true
				executor.NotifyNotice(l10n.Msg(
					"Warning: Project memory index %s unavailable: %s",
					core.PathPush(projectMemory.Root, core.MemoryIndex),
					index,
				))
			} else {
				index = contents
			}
		}
		if err := workerstaging.AppendComposedSessionInstructions(&launch, profileStage, index, indexFailed); err != nil {
			return fail(err)
		}
	}
	// The notes above can make instructions the profile alone could
	// deliver too long, so the staged file is checked before it travels.
	if err := profile.EnsureStagedInstructionsDeliverable(session.LastProfile, profileStage); err != nil {
		return fail(err)
	}
	if refresh || candidate {
		// Only a copied login identifies the credentials staged for this
		// specific launch.
		if core.CopiedLoginCustody(profile.Kind, core.LoginSchemeOf(profile.AuthSchemeAt(nil, core.ProfileOnlySite(backend.HostOS())))).HoldsPullableCopy() {
			stagedProfile.Login, stagedProfile.LoginExpiresAtMs, err = core.LoginReadFile(
				profile.Kind,
				core.HarnessAuthenticationMarker(profile.Kind, profileStage),
			)
			if err != nil {
				return fail(err)
			}
		}
	}
	if candidate {
		// In-place Move reuses the running environment's mbx binary/config/shims.
		// Phase B's link_build_cache_configuration links the destination XDG config after commit.
		clearPaths, protectedPaths := workerstaging.ProfileClearSpec(profile.Kind)
		manifest := core.ReloadCandidateManifest{
			OperationID:       preparation.OperationID,
			ExpectedStoreID:   preparation.ExpectedStoreID,
			CandidateID:       preparation.CandidateID,
			Harness:           profile.Kind,
			TargetProfileHome: targetProfileHome,
			ClearPaths:        clearPaths,
			ProtectedPaths:    protectedPaths,
			ClearGithubToken:  session.NoGithubCredentials,
		}
		manifestPath := filepath.Join(staging, "manifest.json")
		manifestBody, err := core.SerdeJSONPretty(manifest)
		if err != nil {
			return fail(err)
		}
		if err := os.WriteFile(manifestPath, manifestBody, 0o666); err != nil {
			return fail(rustIOError(err))
		}
		if err := workerstaging.InstallReloadCandidate(
			executor,
			backend,
			sessionID,
			workerRoot,
			preparation.CandidateID,
			manifestPath,
			workerstaging.StagedWorkerProfile{
				Launch:      launchPath,
				Ownership:   ownershipPath,
				Profile:     profileStage,
				SharedPaths: sharedPaths,
			},
		); err != nil {
			return fail(err)
		}
		if preparation.WorkerProtocol >= core.RelayProjectMemorySeedProtocol {
			if err := installSeed(); err != nil {
				return fail(err)
			}
		}
		return &launch, stagedProfile, nil
	}
	if refresh {
		// Keep the previous settings until launch publication can recover
		// a started parked Move, including from a legacy root with no boot
		// snapshot. The caller still receives the new settings bytes.
		launchPath = ""
		if !preparation.CacheInstalled {
			if err := InstallBuildCacheShim(session, backend, &launch, executor); err != nil {
				return fail(fmt.Errorf("stage the session's mbx and configuration: %w", err))
			}
		}
		if err := workerstaging.UnlinkHostBareProfileHome(executor, backend, sessionID, targetProfileHome); err != nil {
			return fail(err)
		}
		if err := workerstaging.ClearProfileConfiguration(
			executor,
			backend,
			sessionID,
			targetProfileHome,
			profile.Kind,
		); err != nil {
			return fail(err)
		}
	}
	layout, err := workerstaging.SettledWorkerRootLayout(executor, backend, workerRoot, "")
	if err != nil {
		return fail(err)
	}
	// Check after profile cleanup and cutover, while the previous settings
	// and ownership still identify the retained replica.
	reuseMemory := refresh && preparation.CheckMemoryReplica && projectMemory != nil &&
		workerstaging.MemoryReplicaIntact(executor, backend, workerRoot, session.LastProfile, &launch, seedVersion)
	if err := workerstaging.InstallWorkerProfileFiles(
		executor,
		backend,
		sessionID,
		workerRoot,
		targetProfileHome,
		workerstaging.StagedWorkerProfile{
			Launch:      launchPath,
			Ownership:   ownershipPath,
			Profile:     profileStage,
			SharedPaths: sharedPaths,
		},
		layout,
	); err != nil {
		return fail(err)
	}
	// An install can reuse a restored home. Remove an earlier login after
	// installation has replaced any legacy link to the profile home. Refresh
	// and reload already clear the credential path through ProfileClearSpec.
	if !refresh && profile.Kind == core.HarnessKindClaude && !profile.AuthSchemeAt(nil, site).UsesNativeLoginFile() {
		if err := workerstaging.ClearProfilePaths(executor, backend, sessionID, targetProfileHome, []string{profile.Kind.CredentialFileName()}, nil); err != nil {
			return fail(fmt.Errorf("clear unused Claude login: %w", err))
		}
	}
	if !reuseMemory {
		if err := installSeed(); err != nil {
			return fail(err)
		}
	}
	if refresh {
		return nil, stagedProfile, nil
	}
	if session.BuildCache != nil {
		if err := InstallBuildCacheShim(session, backend, &launch, executor); err != nil {
			return fail(fmt.Errorf("install shared machine build cache configuration: %w", err))
		}
	}
	return &launch, stagedProfile, nil
}

// installCurrentWorker puts this build's worker in the session's root. A
// retained root usually has it already, so that case compares digests first.
func installCurrentWorker(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, retained bool) error {
	if retained {
		return workerstaging.RefreshInstalledWorkerBinary(executor, backend, sessionID)
	}
	worker, err := workerstaging.WorkerInstallForTarget(backend, executor)
	if err != nil {
		return err
	}
	return workerstaging.InstallWorkerBinary(executor, backend, sessionID, worker, "hel")
}

// stageLegacyCandidateMemory stages the seed as the replica and baseline in
// a reload candidate's profile overlay, for a worker older than seed
// installation. Remove this compatibility path once workers older than seed
// installation are gone.
func stageLegacyCandidateMemory(memory *core.ProjectMemoryLaunchConfig, targetProfileHome, profileStage, seed string, targetOS core.SshHostOs) ([2]string, error) {
	replica, ok := core.StripPrefixForSSH(targetOS, memory.Root, targetProfileHome)
	if !ok {
		return [2]string{}, errors.New("prefix not found")
	}
	baseline, ok := core.StripPrefixForSSH(targetOS, memory.BaselineRoot, targetProfileHome)
	if !ok {
		return [2]string{}, errors.New("prefix not found")
	}
	if err := workerstaging.CopyProfileEntry(seed, filepath.Join(profileStage, filepath.FromSlash(replica))); err != nil {
		return [2]string{}, err
	}
	if err := workerstaging.CopyProfileEntry(seed, filepath.Join(profileStage, filepath.FromSlash(baseline))); err != nil {
		return [2]string{}, err
	}
	return [2]string{replica, baseline}, nil
}

// PreparedBuildCacheShim delays both publication and the optional cache's
// failure notice and removal until a replacement has actually been accepted.
type PreparedBuildCacheShim struct {
	stage      *workerstaging.PreparedMbx
	sessionID  string
	backend    *core.TargetsTargetLocator
	workerRoot string
	disable    error
}

func (p *PreparedBuildCacheShim) Close() {
	if p != nil {
		p.stage.Close()
	}
}

func (p *PreparedBuildCacheShim) Publish(executor core.CommandExecutor) {
	if p == nil {
		return
	}
	if err := errors.Join(p.disable, p.stage.Publish(executor)); err != nil {
		workerstaging.DisableMbxCacheShims(p.sessionID, p.backend, p.workerRoot, executor, err.Error())
	}
}

func PrepareBuildCacheShim(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) (*PreparedBuildCacheShim, error) {
	return stageBuildCacheShim(session, backend, launch, executor, true)
}

// InstallBuildCacheShim installs immediately for an already accepted launch.
func InstallBuildCacheShim(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor) error {
	p, err := stageBuildCacheShim(session, backend, launch, executor, false)
	if err != nil {
		return err
	}
	p.Publish(executor)
	return nil
}

func stageBuildCacheShim(session *core.SessionRecord, backend *core.TargetsTargetLocator, launch *core.WorkerLaunchConfig, executor core.CommandExecutor, private bool) (*PreparedBuildCacheShim, error) {
	if session.BuildCache == nil {
		return nil, nil
	}
	root, err := core.WorkerRoot(backend, session.ID)
	if err != nil {
		return nil, err
	}
	roots := workerstaging.BuildCacheConfigRootsForTarget(launch, backend.HostOS())
	p := &PreparedBuildCacheShim{sessionID: session.ID, backend: backend, workerRoot: root}
	if private {
		p.stage, p.disable = workerstaging.NewPreparedMbx(executor, backend, session.ID, root, roots)
		if p.disable != nil {
			return p, nil
		}
	} else {
		p.stage = workerstaging.LiveMbx(executor, backend, root, roots)
	}
	if backend.Kind == core.TargetsTargetLocatorSshNitro {
		timing := NewLaunchPhaseTimer(session.ID, "stage Nitro mbx")
		defer timing.End()
		p.disable = p.stageNitro(executor)
		if p.disable == nil {
			p.disable = p.stage.StageShims()
			if p.disable != nil && !private {
				p.Close()
				return nil, p.disable
			}
		}
	} else {
		p.disable = p.stageContainer(session.BuildCache, executor)
	}
	return p, nil
}

func (p *PreparedBuildCacheShim) stageNitro(executor core.CommandExecutor) error {
	platform, err := workerstaging.TargetPlatform(p.backend, executor)
	if err != nil {
		return err
	}
	if platform.Os != targets.TargetOsLinux {
		return errors.New("Nitro guests require Linux mbx")
	}
	artifact, err := buildcache.PinnedLinuxBinary(platform.Architecture, executor)
	if err != nil {
		return err
	}
	return p.stage.StagePinnedMbx(p.sessionID, artifact, buildcache.MbxVersion)
}

func (p *PreparedBuildCacheShim) stageContainer(cache *core.SessionBuildCache, executor core.CommandExecutor) error {
	backend := p.backend
	if backend.Kind == core.TargetsTargetLocatorSshPodman || backend.Kind == core.TargetsTargetLocatorSshDocker {
		// Read host policy and mbx together, then stage in one SSH command.
		configuration, native, err := buildcache.NativeMbxAndConfigForContainer(backend, cache, executor)
		if err != nil {
			return fmt.Errorf("read the container host's mbx configuration: %w", err)
		}
		var hostMbx *workerstaging.HostMbx
		if ready, ok := native.(buildcache.NativeMbxLookupReady); ok {
			hostMbx = &workerstaging.HostMbx{Program: ready.Value.Program, Version: ready.Value.Version}
		}
		staged, err := p.stage.StageSSHContainerMbx(configuration, hostMbx)
		if err != nil {
			return err
		}
		switch staged.Kind {
		case workerstaging.SshContainerMbxLegacy, workerstaging.SshContainerMbxInstalled:
			return nil
		case workerstaging.SshContainerMbxHostMbxUnavailable:
			if unavailable, ok := native.(buildcache.NativeMbxLookupUnavailable); ok {
				return errors.New(unavailable.Value)
			}
			return errors.New("staging found no host mbx although one was supplied")
		}
		panic(fmt.Sprintf("unclassified SSH container mbx staging %d", staged.Kind))
	}
	configuration, err := buildcache.NativeConfigForContainer(backend, cache, executor)
	if err != nil {
		return fmt.Errorf("read the container host's mbx configuration: %w", err)
	}
	legacy, err := p.stage.StagePolicy(configuration)
	if err != nil || legacy {
		return err
	}
	lookup, err := buildcache.NativeMbxForContainer(backend, executor)
	if err != nil {
		return err
	}
	switch native := lookup.(type) {
	case buildcache.NativeMbxLookupReady:
		return p.stage.StageHostMbx(native.Value.Program, native.Value.Version)
	case buildcache.NativeMbxLookupUnavailable:
		return errors.New(native.Value)
	}
	panic("unclassified container mbx lookup")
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
	session := state.Sessions.GetShared(sessionID)
	if session == nil || session.Target == nil {
		return "", false
	}
	backend, err := targets.BackendLocator(session.Target, session, config)
	if err != nil {
		slog.Debug("could not construct a worker diagnostic probe", "session_id", sessionID, "error", err.Error())
		return "", false
	}
	workerRoot, err := core.WorkerRoot(&backend, sessionID)
	if err != nil {
		slog.Debug("could not derive the worker diagnostic root", "session_id", sessionID, "error", err.Error())
		return "", false
	}
	binaryFailure, binaryFailed := workerstaging.WorkerBinaryProbeFailure(executor, &backend, workerRoot)
	var probe string
	if result, err := workerstaging.DiagnoseWorkerEvidence(executor, &backend, workerRoot, sessionID); err != nil {
		probe = "the worker could not be probed: " + err.Error()
	} else {
		probe = result.String()
	}
	if binaryFailed {
		return binaryFailure + "; " + probe, true
	}
	return probe, true
}

// WorkerRecoveryPlan is a non-destructive liveness probe plus commands that
// replace a confirmed dead session worker without touching its durable relay
// files. The session manager runs both off its async actor. ctx carries the
// session's worker permit, when there is one (see WorkerPlacement).
func WorkerRecoveryPlan(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, operation *core.MoveOperation) (sessiontypes.WorkerRecoveryPlan, error) {
	return WorkerRecoveryPlanWithResolver(ctx, config, state, sessionID, operation, nil)
}

func WorkerRecoveryPlanWithResolver(ctx context.Context, config *core.Config, state *core.StateState, sessionID string, operation *core.MoveOperation, resolver *core.CodexProviderResolver) (sessiontypes.WorkerRecoveryPlan, error) {
	fail := func(err error) (sessiontypes.WorkerRecoveryPlan, error) {
		return sessiontypes.WorkerRecoveryPlan{}, err
	}
	backend, workerRoot, err := WorkerPlacement(ctx, config, state, sessionID)
	if err != nil {
		return fail(err)
	}
	launch, err := workerLaunchConfigForMoveWithResolver(config, state, sessionID, &backend, operation, resolver)
	if err != nil {
		return fail(err)
	}
	workspace := workerstaging.WorkerWorkspaceForRecovery(&backend, launch.Cwd)
	record := state.Sessions.Index(sessionID)
	sourceTarget := record.Target
	if sourceTarget == nil {
		return fail(errors.New("session target is missing"))
	}
	storage, err := state.SessionStorage(record, config)
	if err != nil {
		return fail(err)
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

	binaryRefresh, err := workerstaging.WorkerBinaryRefreshPlan(&backend, sessionID)
	if err != nil {
		return fail(err)
	}
	launchRefresh, err := workerstaging.WorkerLaunchRefreshPlan(&backend, sessionID, &launch)
	if err != nil {
		return fail(err)
	}
	return sessiontypes.WorkerRecoveryPlan{
		SourceTarget:     sourceTarget,
		Target:           target,
		Workspace:        workspace,
		Storage:          storage,
		LivenessProbe:    livenessProbe,
		ReadExitFromRoot: workerstaging.WindowsHost(&backend) == nil,
		WindowsProbeLocator: func() *core.TargetsTargetLocator {
			if workerstaging.WindowsHost(&backend) != nil {
				return &backend
			}
			return nil
		}(),
		WindowsProbeRoot: workerRoot,
		BinaryRefresh:    binaryRefresh,
		LaunchRefresh:    &launchRefresh,
		LaunchLocator:    backend,
		LaunchRoot:       workerRoot,
	}, nil
}

// SessionLaunchConfig is the launch config for a session, including what
// depends on its sub-agent role, its project memory configuration (nil when
// it has none), and its target profile home. The first launch and every
// relaunch use this, so a relaunched worker keeps its delegation tools and a
// relaunched child keeps its parent's workspace.
func SessionLaunchConfig(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	return sessionLaunchConfigWithResolver(config, state, sessionID, backend, history, nil)
}

func sessionLaunchConfigWithResolver(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory, resolver *core.CodexProviderResolver) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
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
	awsSource, err := targets.SourceForStagedProfileWithResolver(&profile, backend, targetEnvironment, session.StagedAwsProfile, resolver)
	if err != nil {
		return fail(err)
	}
	return sessionLaunchConfigWithSourceAndResolver(config, state, sessionID, backend, history, targetEnvironment, awsSource, resolver)
}

// sessionLaunchConfigWithSource is SessionLaunchConfig with the AWS
// credential source already resolved (nil when the session receives none)
// and targetEnvironment, the target environment resolved once for this
// launch.
func sessionLaunchConfigWithSource(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory, targetEnvironment map[string]string, awsSource *core.AwsCredentialSource) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	return sessionLaunchConfigWithSourceAndResolver(config, state, sessionID, backend, history, targetEnvironment, awsSource, nil)
}

func sessionLaunchConfigWithSourceAndResolver(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory, targetEnvironment map[string]string, awsSource *core.AwsCredentialSource, resolver *core.CodexProviderResolver) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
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
	launch, projectMemory, targetProfileHome, err := workerstaging.WorkerLaunchConfigWithCheckoutAndResolver(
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
		resolver,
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
			workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, targetProfileHome, awsSource, backend.HostOS())
		}
		launch.ExcludedEnvironment = slices.Clone(reviewer.ExcludedEnvironment)
	}
	// Read by the target-side MCP server from launch.json beside its socket,
	// independently of how each harness starts or registers that server.
	for _, name := range []string{core.ChildReportDirEnv, core.ChildReportLimitEnv} {
		core.RemoveEnvironmentForTarget(launch.Environment, name, backend.HostOS())
	}
	if subagent != nil {
		report, err := store.LoadSubagentReport(sessionID)
		if err != nil {
			return fail(err)
		}
		if report.ReportDir != nil {
			core.SetEnvironmentForTarget(launch.Environment, core.ChildReportDirEnv, *report.ReportDir, backend.HostOS())
			core.SetEnvironmentForTarget(launch.Environment, core.ChildReportLimitEnv, strconv.FormatUint(
				core.MaxChildReportBytes(config.Subagents.MaxConcurrent), 10), backend.HostOS())
		}
	}
	if subagent != nil {
		core.SetEnvironmentForTarget(launch.Environment, core.SessionManagedSubagentEnv, "1", backend.HostOS())
		core.RemoveEnvironmentForTarget(launch.Environment, core.SessionMessageMCPEnv, backend.HostOS())
	} else {
		core.RemoveEnvironmentForTarget(launch.Environment, core.SessionManagedSubagentEnv, backend.HostOS())
		// This controller grants the message-only server to every
		// top-level session; the worker trusts only this marker.
		core.SetEnvironmentForTarget(launch.Environment, core.SessionMessageMCPEnv, "1", backend.HostOS())
	}
	_, attached := checkout.(core.CheckoutAttached)
	_, storedHistory := history.(workerstaging.LaunchHistoryStored)
	if subagent == nil &&
		attached &&
		storedHistory &&
		session.Checkpoint == nil &&
		session.NativeSessionID == nil {
		core.SetEnvironmentForTarget(launch.Environment, core.SessionRawLaunchRecordEnv, "1", backend.HostOS())
	} else {
		core.RemoveEnvironmentForTarget(launch.Environment, core.SessionRawLaunchRecordEnv, backend.HostOS())
	}
	workerstaging.ApplyJevSettingsForTarget(&launch, &config.Jev, backend.HostOS())
	decision := telemetry.StartDecision()
	for _, environment := range []map[string]string{launch.TargetEnvironment, launch.Environment} {
		core.RemoveEnvironmentForTarget(environment, core.WorkerTelemetryCapture, backend.HostOS())
		core.RemoveEnvironmentForTarget(environment, core.WorkerTelemetryConsent, backend.HostOS())
	}
	// Older workers decode this existing map but pass the directives to their
	// harness; these values are not secrets and new workers consume them.
	core.SetEnvironmentForTarget(launch.TargetEnvironment, core.WorkerTelemetryCapture, decision.Capture(), backend.HostOS())
	core.SetEnvironmentForTarget(launch.TargetEnvironment, core.WorkerTelemetryConsent, decision.Consent, backend.HostOS())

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
	// Relay 119 workers grant spawn_worker from this flag alone. Keep the
	// child's identity on the peer record even when it cannot spawn.
	launch.Orchestrator = subagent != nil && subagent.Orchestrator && launch.Subagents.WorkersEnabled()
	launch.OrchestratorsEnabled = subagent == nil && launch.Subagents.OrchestratorsEnabled()
	launch.Subagents = launch.Subagents.ForWorkerLaunch()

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
	return workerLaunchConfigForMoveWithResolver(config, state, sessionID, backend, operation, nil)
}

func workerLaunchConfigForMoveWithResolver(config *core.Config, state *core.StateState, sessionID string, backend *core.TargetsTargetLocator, operation *core.MoveOperation, resolver *core.CodexProviderResolver) (core.WorkerLaunchConfig, error) {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return core.WorkerLaunchConfig{}, fmt.Errorf("unknown session %s", sessionID)
	}
	launch, _, _, err := sessionLaunchConfigWithResolver(config, state, sessionID, backend, workerstaging.LaunchHistoryStored{}, resolver)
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
	launch, err := workerstaging.ProjectMemoryLaunch(session, checkout, bundle, primary, additional, targetHome, &backend, owner.ManagedWorktree, pinnedMemoryKey)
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
	file, ok := harness.MCPConfigFile()
	if !ok {
		return fmt.Errorf("%s does not read MCP servers from its profile", core.HarnessKindDebug(harness))
	}
	kimi := harness == core.HarnessKindKimi
	path := filepath.Join(profileStage, file)
	// Rust reads, edits and rewrites the file exactly as the staging helper
	// does, with this label in each message.
	return workerstaging.EditStagedJSONObject(path, "staged reviewer configuration", func(root map[string]any) error {
		entry, ok := root["mcpServers"]
		if !ok {
			entry = map[string]any{}
			root["mcpServers"] = entry
		}
		configured, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("mcpServers in staged reviewer configuration %s must be a JSON object", path)
		}
		for _, server := range servers {
			args := make([]any, len(server.Args))
			for index, argument := range server.Args {
				args[index] = argument
			}
			entry := map[string]any{
				"command": server.Command,
				"args":    args,
			}
			if kimi {
				entry["transport"] = "stdio"
				entry["runtime_id"] = "local"
			} else {
				entry["type"] = "stdio"
			}
			if len(server.Env) != 0 {
				environment := make(map[string]any, len(server.Env))
				for name, value := range server.Env {
					environment[name] = value
				}
				entry["env"] = environment
			}
			configured[server.Name] = entry
		}
		return nil
	})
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
