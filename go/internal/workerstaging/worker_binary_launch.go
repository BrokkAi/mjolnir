// Port of mj-worker-staging/src/worker_binary/launch.rs.

package workerstaging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// OracleLaunchEnabled: workspace owners can use their configured oracle.
func OracleLaunchEnabled(session *core.SessionRecord, ownsEnvironment bool, choices *core.SubagentConfig) bool {
	return ownsEnvironment && len(session.EffectiveOracle(choices)) != 0
}

// WorkerFilePreparationKind names a WorkerFilePreparation variant.
type WorkerFilePreparationKind int

// WorkerFilePreparation is how a worker's files are prepared (Rust enum
// WorkerFilePreparation). OperationID, ExpectedStoreID, CandidateID and
// WorkerProtocol are set only for WorkerFilePreparationStageCandidate.
type WorkerFilePreparation struct {
	// DirectoryChange uses the relay's one-shot launch prefix before queued prompts run.
	DirectoryChange *core.ResumeDirectoryLaunch
	// BinaryInstalled means this operation already installed its current
	// worker. Otherwise staging installs it before changing any live file.
	BinaryInstalled bool
	// CacheInstalled means this operation already published the session's mbx
	// and its configuration, so a refresh does not stage them again.
	CacheInstalled bool
	// Only an unpark retaining its profile may reuse verified project memory.
	CheckMemoryReplica bool
	Kind               WorkerFilePreparationKind
	OperationID        string
	ExpectedStoreID    string
	CandidateID        string
	WorkerProtocol     uint32
	// CatalogWorker is the verified executable for a live reload except on Windows over SSH.
	CatalogWorker string
	// WindowsMemorySeedRunner also serves catalog requests during a live reload.
	// It is published before the session permit for refresh or candidate staging.
	WindowsMemorySeedRunner *WindowsStoreRunner
}

const (
	WorkerFilePreparationInstall WorkerFilePreparationKind = iota
	// WorkerFilePreparationStageCandidate stages the profile privately as
	// reload candidate CandidateID for in-place Move OperationID, without
	// touching live files.
	WorkerFilePreparationStageCandidate
	// WorkerFilePreparationRefreshProfile restages the profile into a
	// retained home before a stopped worker starts, so it starts with the
	// profile's current login (#1547).
	WorkerFilePreparationRefreshProfile
)

// LaunchHistory is the session history a launch continues:
// LaunchHistoryStored or LaunchHistoryRestored. A restore deletes the
// worker's relay state, so the history the restore brings back decides what
// the launch must not repeat. Everywhere else the stored projection is the
// live history.
//
//sumtype:decl
type LaunchHistory interface {
	isLaunchHistory()
}

type LaunchHistoryStored struct{}

type LaunchHistoryRestored struct {
	Snapshot *core.CanonicalSessionSnapshot
}

func (LaunchHistoryStored) isLaunchHistory()   {}
func (LaunchHistoryRestored) isLaunchHistory() {}

// PromptStarted is whether this history shows the prompt with commandID as
// started. A transcript item `user:<command id>` appears when a prompt
// starts; a prompt that was only queued has none, so its input never ran.
func PromptStarted(sessionID string, history LaunchHistory, commandID string) (bool, error) {
	stableID := "user:" + commandID
	if restored, ok := history.(LaunchHistoryRestored); ok {
		for _, item := range restored.Snapshot.Transcript {
			if item.StableID == stableID {
				return true, nil
			}
		}
		return false, nil
	}
	return store.MaterializedTranscriptItemExists(sessionID, stableID)
}

func DisableMbxCacheShims(sessionID string, backend *core.TargetsTargetLocator, workerRoot string, executor core.CommandExecutor, reason string) {
	cleanup := RemoveGeneratedMbxShims(executor, backend, workerRoot)
	switch {
	case errors.Is(cleanup, core.ErrOperationCancelled):
		slog.Debug("removing marked shared-mbx launchers was cancelled", "error", cleanup, "session_id", sessionID)
	case cleanup != nil:
		slog.Warn("could not remove marked shared-mbx launchers", "error", cleanup, "session_id", sessionID)
	}
	slog.Warn("shared mbx is unavailable in this container", "reason", reason, "session_id", sessionID)
	if cleanup != nil {
		executor.NotifyNotice(l10n.Msg("The Rust build cache is unavailable in this container: %s. Mjolnir could not remove its marked launchers: %s. The session will start without it.", reason, cleanup))
		return
	}
	executor.NotifyNotice(l10n.Msg("The Rust build cache is unavailable in this container: %s. The session will start without it.", reason))
}

// BuildCacheConfigRoots is the distinct `XDG_CONFIG_HOME` values of the
// launch's target and harness environments, in Rust path order.
func BuildCacheConfigRoots(launch *core.WorkerLaunchConfig) []string {
	target := core.SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = core.SshHostOsWindows
	}
	return BuildCacheConfigRootsForTarget(launch, target)
}

func BuildCacheConfigRootsForTarget(launch *core.WorkerLaunchConfig, target core.SshHostOs) []string {
	var roots []string
	for _, environment := range []map[string]string{launch.TargetEnvironment, launch.Environment} {
		root, ok := core.LookupEnvironmentForTarget(environment, "XDG_CONFIG_HOME", target)
		if !ok || slices.ContainsFunc(roots, func(existing string) bool { return comparePathOrder(existing, root) == 0 }) {
			continue
		}
		roots = append(roots, root)
	}
	slices.SortFunc(roots, comparePathOrder)
	return roots
}

// comparePathOrder is Rust's `Path` ordering, which compares by component.
func comparePathOrder(a, b string) int {
	left, right := stagingComponents(a), stagingComponents(b)
	for index := 0; index < len(left) && index < len(right); index++ {
		if left[index].kind != right[index].kind {
			return int(left[index].kind) - int(right[index].kind)
		}
		if order := strings.Compare(left[index].text, right[index].text); order != 0 {
			return order
		}
	}
	return len(left) - len(right)
}

// ApplyJevSettings carries the Jev settings to the worker's launch
// environment. The harness supervisor excludes the worker's keys.
func ApplyJevSettings(launch *core.WorkerLaunchConfig, config *core.JevConfig) {
	target := core.SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = core.SshHostOsWindows
	}
	ApplyJevSettingsForTarget(launch, config, target)
}

func ApplyJevSettingsForTarget(launch *core.WorkerLaunchConfig, config *core.JevConfig, target core.SshHostOs) {
	if launch.TargetEnvironment == nil {
		launch.TargetEnvironment = map[string]string{}
	}
	if launch.Environment == nil {
		launch.Environment = map[string]string{}
	}
	for _, environment := range []map[string]string{launch.TargetEnvironment, launch.Environment} {
		for _, name := range core.JevPrivateEnvironment {
			core.RemoveEnvironmentForTarget(environment, name, target)
		}
		if !config.Enabled {
			core.SetEnvironmentForTarget(environment, core.DisabledEnvironment, "1", target)
		}
	}
	if config.Enabled && config.Provider.IsOwn() {
		provider, err := config.ResolveProvider()
		if err != nil {
			// Turn text goes only where the user sent it: a provider that
			// cannot be used turns the classifier off for this session
			// instead of falling back to the hosted proxy.
			slog.Warn("Jev is off for this session: its own provider cannot be used", "provider", string(config.Provider), "error", err.Error())
			for _, environment := range []map[string]string{launch.TargetEnvironment, launch.Environment} {
				core.SetEnvironmentForTarget(environment, core.DisabledEnvironment, "1", target)
			}
			return
		}
		encoded, err := json.Marshal(provider)
		if err != nil {
			panic("a Jev provider serializes: " + err.Error())
		}
		// The worker takes the provider from its target launch environment.
		core.SetEnvironmentForTarget(launch.TargetEnvironment, core.JevProviderEnvironment, string(encoded), target)
		// A worker that predates the variable does not consume it, but every
		// worker removes the excluded names from its harness, so the key
		// cannot reach the agent while such a worker reloads this launch.
		if !slices.Contains(launch.ExcludedEnvironment, core.JevProviderEnvironment) {
			launch.ExcludedEnvironment = append(slices.Clone(launch.ExcludedEnvironment), core.JevProviderEnvironment)
		}
		return
	}
	key, err := config.ResolveFastinoKey()
	switch {
	case err != nil:
		slog.Warn("Jev will use the shared proxy key", "error", err.Error())
	case key != nil:
		// The worker takes the key from its target launch environment.
		core.SetEnvironmentForTarget(launch.TargetEnvironment, core.FastinoKeyEnvironment, *key, target)
	}
}

// WorkerWorkspaceForRecovery is the workspace a bare-target worker must be
// able to enter; nil for container and EC2 targets.
func WorkerWorkspaceForRecovery(backend *core.TargetsTargetLocator, directory string) *sessiontypes.WorkerWorkspace {
	var target core.ManagedWorktreeTarget
	switch backend.Kind {
	case core.TargetsTargetLocatorLocalBare:
		target = core.ManagedWorktreeTargetLocal{}
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		target = core.ManagedWorktreeTargetSsh{
			Destination: backend.SSH.Destination,
			Os:          backend.SSH.Os,
			SSHArgs:     slices.Clone(backend.SSH.SSHArgs),
		}
	default:
		return nil
	}
	return &sessiontypes.WorkerWorkspace{Target: target, Directory: directory}
}

// LaunchWorkspace is the workspace a launch uses and what decides it.
type LaunchWorkspace struct {
	SessionID string
	// Container is the session's recorded container workspace; nil when
	// none.
	Container *string
	// ParentWorktree is the parent's managed worktree for a sub-agent child;
	// nil otherwise.
	ParentWorktree *core.ManagedWorktree
	// Owner is the record that owns the environment, for a borrowing child;
	// nil when the session owns it.
	Owner              *core.SessionRecord
	WorkingDirectories []string
}

// LaunchWorkspacePaths is the primary workspace path and the additional
// repository paths of a launch.
func LaunchWorkspacePaths(checkout core.Checkout, bundle *core.ProjectBundle, backend *core.TargetsTargetLocator, workerWorkspace *LaunchWorkspace) (string, []string, error) {
	if projectDirectory, ok := checkout.ProjectDirectory(); ok {
		return projectDirectory, nil, nil
	}
	if bundle == nil {
		return "", nil, errors.New("session bundle is missing")
	}
	return WorkspacePaths(backend, bundle, workerWorkspace.SessionID, workerWorkspace.Container)
}

// ApplyAwsLaunchEnvironment points the harness at the AWS provider files
// installed by staging.
func ApplyAwsLaunchEnvironment(environment map[string]string, targetProfileHome string, source *core.AwsCredentialSource, targetOS core.SshHostOs) {
	core.RemoveEnvironmentForTarget(environment, "AWS_DEFAULT_PROFILE", targetOS)
	core.SetEnvironmentForTarget(environment, "AWS_PROFILE", source.Environment["AWS_PROFILE"], targetOS)
	for key, path := range core.AwsLaunchFiles(targetProfileHome, targetOS) {
		core.SetEnvironmentForTarget(environment, key, path, targetOS)
	}
}

// WorkerLaunchConfig is the launch configuration of session's worker, its
// project memory configuration (nil when the session has none), and the
// target profile home.
func WorkerLaunchConfig(session *core.SessionRecord, profile *core.HarnessProfile, bundle *core.ProjectBundle, backend *core.TargetsTargetLocator, workerWorkspace LaunchWorkspace, target *core.TargetRuntimeSettings, config *core.Config) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	// One resolution per launch: the AWS decision and the worker's
	// environment must see the same secret values.
	targetEnvironment, err := target.LaunchEnvironment()
	if err != nil {
		return core.WorkerLaunchConfig{}, nil, "", err
	}
	awsSource, err := targets.SourceForStagedProfile(profile, backend, targetEnvironment, session.StagedAwsProfile)
	if err != nil {
		return core.WorkerLaunchConfig{}, nil, "", err
	}
	return WorkerLaunchConfigWithCheckout(session, session.RecordCheckout(), profile, bundle, backend, workerWorkspace, target, targetEnvironment, config, awsSource, nil)
}

// WorkerLaunchConfigWithCheckout is WorkerLaunchConfig for checkout, with
// the AWS credential source already resolved (nil when the session receives
// none). targetEnvironment is target.LaunchEnvironment(), resolved once by
// the caller; this function takes ownership of it. pinnedMemoryKey is the
// legacy project-memory key a host migration pinned; nil when none is.
func WorkerLaunchConfigWithCheckout(session *core.SessionRecord, checkout core.Checkout, profile *core.HarnessProfile, bundle *core.ProjectBundle, backend *core.TargetsTargetLocator, workerWorkspace LaunchWorkspace, target *core.TargetRuntimeSettings, targetEnvironment map[string]string, config *core.Config, awsSource *core.AwsCredentialSource, pinnedMemoryKey *string) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	return WorkerLaunchConfigWithCheckoutAndResolver(session, checkout, profile, bundle, backend, workerWorkspace, target, targetEnvironment, config, awsSource, pinnedMemoryKey, nil)
}

// ConfiguredWritablePaths is the writable_paths setting that applies to the
// session at backend when its agent works under configured approvals. An
// unconstrained agent needs no grant.
func ConfiguredWritablePaths(config *core.Config, session *core.SessionRecord, backend *core.TargetsTargetLocator, policy core.ExecutionPolicy) []string {
	if policy != core.ExecutionPolicyConfiguredApprovals {
		return nil
	}
	return core.TargetWritablePaths(config.Targets[session.TargetTemplateID], backend)
}

// launchWritablePath is a writable_paths entry as the launch file names it.
// The worker on an SSH machine starts in the login's home and resolves a
// relative path there; a local worker does not, so this process does it.
func launchWritablePath(backend *core.TargetsTargetLocator, entry string) (string, error) {
	hostOS := backend.HostOS()
	path, belowHome, ok := core.WritablePathForSSH(hostOS, entry)
	if !ok {
		return "", fmt.Errorf("invalid writable path %q", entry)
	}
	if !belowHome || backend.Kind != core.TargetsTargetLocatorLocalBare {
		return path, nil
	}
	home, ok := core.UserHome()
	if !ok {
		return "", errors.New("Cannot expand ~: the home directory is unavailable.")
	}
	return core.JoinForSSH(hostOS, home, path), nil
}

func WorkerLaunchConfigWithCheckoutAndResolver(session *core.SessionRecord, checkout core.Checkout, profile *core.HarnessProfile, bundle *core.ProjectBundle, backend *core.TargetsTargetLocator, workerWorkspace LaunchWorkspace, target *core.TargetRuntimeSettings, targetEnvironment map[string]string, config *core.Config, awsSource *core.AwsCredentialSource, pinnedMemoryKey *string, resolver *core.CodexProviderResolver) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	fail := func(err error) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
		return core.WorkerLaunchConfig{}, nil, "", err
	}
	sessionID := session.ID
	if profile.Kind == core.HarnessKindRiver {
		_, container := backend.ContainerEngine()
		if err := profile.CheckRiverPlacement(session.TargetTemplateID, container); err != nil {
			return fail(err)
		}
		if backend.Kind != core.TargetsTargetLocatorLocalBare && (!container || backend.Kind == core.TargetsTargetLocatorSshNitro) {
			return fail(errors.New(core.RiverTargetError))
		}
		if err := profile.ValidateRiverProfile(); err != nil {
			return fail(err)
		}
	}
	executionPolicy := target.ExecutionPolicy
	targetProfileHome := targets.TargetProfileHome(backend, sessionID, profile)
	primary, additional, err := LaunchWorkspacePaths(checkout, bundle, backend, &workerWorkspace)
	if err != nil {
		return fail(err)
	}
	// A borrowed child's working directory moves cwd below (or away from)
	// its owner's checkout. Every directory the fold leaves, the owner's root
	// included, stays writable so the repository the child works in keeps a
	// writable Git directory. They are not additional directories: review
	// discovery and Muse's single-repository check read that list.
	visited := []string{primary}
	for _, directory := range workerWorkspace.WorkingDirectories {
		visited = append(visited, core.ResolveChildDirectoryForSSH(backend.HostOS(), visited[len(visited)-1], directory))
	}
	cwd := visited[len(visited)-1]
	visited = visited[:len(visited)-1]
	additionalDirectories := slices.Clone(additional)
	if additionalDirectories == nil {
		additionalDirectories = []string{}
	}
	owner := session
	if workerWorkspace.Owner != nil {
		owner = workerWorkspace.Owner
	}
	for _, resource := range owner.AttachedDirectories(config) {
		additionalDirectories = append(additionalDirectories, resource.Destination)
	}
	writableDirectories := []string{}
	contains := func(list []string, path string) bool {
		return slices.ContainsFunc(list, func(entry string) bool { return core.PathEqual(entry, path) })
	}
	for _, directory := range visited {
		if !core.PathEqual(directory, cwd) && !contains(additionalDirectories, directory) && !contains(writableDirectories, directory) {
			writableDirectories = append(writableDirectories, directory)
		}
	}
	// Muse and River Pilot accept a single workspace root.
	// The worker leaves out one that repeats another directory.
	if profile.Kind != core.HarnessKindMuse && profile.Kind != core.HarnessKindRiver {
		for _, entry := range ConfiguredWritablePaths(config, session, backend, executionPolicy) {
			path, err := launchWritablePath(backend, entry)
			if err != nil {
				return fail(err)
			}
			writableDirectories = append(writableDirectories, path)
		}
	}
	if (profile.Kind == core.HarnessKindMuse || profile.Kind == core.HarnessKindRiver) && len(additionalDirectories) != 0 {
		return fail(fmt.Errorf("%s ACP does not support multiple workspace roots; use a single-repository bundle",
			profile.Kind.DisplayName()))
	}
	bridgeCommand, bridgeArgs := BridgeLaunch(profile.Kind, executionPolicy)
	if targetEnvironment == nil {
		targetEnvironment = map[string]string{}
	}
	if backend.HostOS().IsWindows() {
		normalized := make(map[string]string, len(targetEnvironment))
		core.ApplyEnvironmentForTarget(normalized, targetEnvironment, backend.HostOS())
		targetEnvironment = normalized
	}
	_, isContainer := backend.ContainerEngine()
	nitroBuildCache := session.BuildCache != nil && backend.Kind == core.TargetsTargetLocatorSshNitro
	// The turn bounds are read by the worker process, which re-execs with a
	// cleared environment, so a value set for the daemon cannot reach it by
	// inheritance. Carry the two knobs explicitly when the daemon was started
	// with them, so shortening a timeout for a test works on every target
	// and not only on the container targets that can set it in
	// configuration. `RUST_LOG` travels the same way and for the same
	// reason: a worker that has gone quiet is diagnosed from its own log,
	// and the log level cannot be raised after the fact on a worker that
	// re-execs with a cleared environment.
	for _, name := range []string{"MJ_TURN_STALL_TIMEOUT_MS", "MJ_TURN_TOOL_STALL_TIMEOUT_MS", "RUST_LOG"} {
		if value, ok := os.LookupEnv(name); ok && utf8.ValidString(value) {
			core.SetEnvironmentForTarget(targetEnvironment, name, value, backend.HostOS())
		}
	}
	// The build cache reaches the harness, its terminals, and the reviewer
	// sidecar, all of which run Cargo through the mbx shim.
	if buildCache := session.BuildCache; buildCache != nil {
		core.SetEnvironmentForTarget(targetEnvironment, "MBX_CACHE_DIR", buildCache.Directory, backend.HostOS())
		if nitroBuildCache {
			core.RemoveEnvironmentForTarget(targetEnvironment, "MJ_MBX_CONFIG_DIR", backend.HostOS())
		} else {
			// A private snapshot of the host's policy, staged before launch.
			core.SetEnvironmentForTarget(targetEnvironment, "MJ_MBX_CONFIG_DIR", ContainerMbxConfigDirectory, backend.HostOS())
			// The root the container was created with, whatever the host's
			// configuration says now.
			if root := buildCache.TargetRoot; root != nil {
				core.SetEnvironmentForTarget(targetEnvironment, "MBX_TARGET_ROOT", core.Text(*root), backend.HostOS())
			}
		}
		// Compiler symlinks name this worker's private executable. Sharing
		// them lets another container replace them with an unreachable path.
		workerRoot, err := core.WorkerRoot(backend, sessionID)
		if err != nil {
			return fail(err)
		}
		core.SetEnvironmentForTarget(targetEnvironment, core.SessionMbxBinEnv, core.Text(core.Join(workerRoot, "bin")), backend.HostOS())
		core.SetEnvironmentForTarget(targetEnvironment, "MBX_SHIMS_DIR", core.Text(core.Join(workerRoot, "mbx-shims")), backend.HostOS())
		// The per-build summary and savings lines are for a human at a
		// terminal; in a harness session they only add noise to Cargo
		// output.
		core.SetEnvironmentForTarget(targetEnvironment, "MBX_SUMMARY", "off", backend.HostOS())
		core.SetEnvironmentForTarget(targetEnvironment, "MBX_SAVINGS", "off", backend.HostOS())
	}
	site := core.LaunchSite{OS: backend.HostOS(), Environment: targetEnvironment, NoGithubCredentials: session.NoGithubCredentials}
	environment := profile.EnvironmentAt(site)
	// The worker chooses a mise directory after applying the target. Keep
	// only the profile's override in the layer above that choice, including
	// an explicit clear even when the target also set an empty value.
	if profile.OriginAt("MISE_CONFIG_DIR", site).Origin == core.ValueOriginTarget {
		core.RemoveEnvironmentForTarget(environment, "MISE_CONFIG_DIR", site.OS)
	}
	// Only the placement may set the Nitro mbx launch directive.
	nitroMbxDirective := core.SessionNitroMbxEnv
	core.RemoveEnvironmentForTarget(targetEnvironment, nitroMbxDirective, backend.HostOS())
	core.RemoveEnvironmentForTarget(environment, nitroMbxDirective, backend.HostOS())
	if nitroBuildCache {
		core.SetEnvironmentForTarget(targetEnvironment, nitroMbxDirective, "1", backend.HostOS())
		// The engine owns the remote settings in the guest process
		// environment.
		remotePrefix := core.MbxRemoteEnvPrefix
		maps.DeleteFunc(targetEnvironment, func(name, _ string) bool { return strings.HasPrefix(name, remotePrefix) })
		maps.DeleteFunc(environment, func(name, _ string) bool { return strings.HasPrefix(name, remotePrefix) })
		for _, key := range []string{"MBX_CACHE_DIR", "MBX_SHIMS_DIR", "MJ_MBX_BIN"} {
			core.SetEnvironmentForTarget(environment, key, targetEnvironment[key], backend.HostOS())
		}
		core.RemoveEnvironmentForTarget(environment, "MJ_MBX_CONFIG_DIR", backend.HostOS())
	}
	if awsSource != nil {
		ApplyAwsLaunchEnvironment(environment, targetProfileHome, awsSource, backend.HostOS())
	}
	// This ownership fact is generated by the controller, so a profile
	// cannot impersonate another session or turn a child into a top-level
	// sender.
	core.SetEnvironmentForTarget(environment, "MJ_SESSION_ID", sessionID, backend.HostOS())
	if session.Target != nil && session.Target.SkillsScope() == core.SkillsScopeLocalhost {
		// Harnesses clear their environment. Host CLI commands must still
		// address the daemon that created this session, including named
		// instances.
		configDir, err := core.AbsolutePath(core.CurrentConfigLayout().Root())
		if err != nil {
			return fail(fmt.Errorf("resolve host Mjolnir configuration directory: %w", err))
		}
		core.SetEnvironmentForTarget(environment, "MJ_CONFIG_DIR", configDir, backend.HostOS())
		dataDir, err := core.AbsolutePath(core.CurrentDataLayout().Root())
		if err != nil {
			return fail(fmt.Errorf("resolve host Mjolnir data directory: %w", err))
		}
		core.SetEnvironmentForTarget(environment, "MJ_DATA_DIR", dataDir, backend.HostOS())
		if instance, ok := core.InstanceName(); ok {
			core.SetEnvironmentForTarget(environment, "MJ_INSTANCE", instance, backend.HostOS())
		} else {
			core.RemoveEnvironmentForTarget(environment, "MJ_INSTANCE", backend.HostOS())
		}
	}
	profile.Kind.ConfigureStagedHomeEnvironmentForTarget(targetProfileHome, backend.HostOS(), environment)
	if r, bound, err := profile.RiverContainer(); err != nil {
		return fail(err)
	} else if bound {
		r.Environment(environment)
	}
	if err := profile.ConfigureExecutionEnvironmentForTarget(executionPolicy, environment, backend.HostOS()); err != nil {
		return fail(err)
	}
	// The project's identity also keys the shared tool cache and names the
	// Claude project directory, so it is worked out for every session. Only
	// the memory launch config below depends on the session's choice.
	projectMemory, err := ProjectMemoryLaunch(session, checkout, bundle, primary, additional, targetProfileHome, backend, workerWorkspace.ParentWorktree, pinnedMemoryKey)
	if err != nil {
		return fail(err)
	}
	sessionWorkerRoot, err := core.WorkerRoot(backend, session.ID)
	if err != nil {
		return fail(err)
	}
	historyOS := core.SshHostOsPosix
	if _, windows := targets.WindowsTargetOf(backend); windows {
		historyOS = core.SshHostOsWindows
	}
	historySocket := core.JoinForSSH(historyOS, sessionWorkerRoot, "control.sock")
	projectMemory.HistorySocket = &historySocket
	if cache := target.ToolCache; cache != nil {
		private := core.JoinForSSH(backend.HostOS(), sessionWorkerRoot, "tool-cache")
		for _, setting := range [][2]string{
			{"MJ_TOOL_CACHE_DIR", cache.Directory},
			{"MJ_TOOL_CACHE_PROJECT", projectMemory.ProjectKey},
			{"MJ_TOOL_CACHE_HOME", private},
			{"MJ_NX_HOME_DIR", cache.NxHome},
		} {
			core.SetEnvironmentForTarget(targetEnvironment, setting[0], setting[1], backend.HostOS())
			core.SetEnvironmentForTarget(environment, setting[0], setting[1], backend.HostOS())
		}
	}
	if profile.Kind == core.HarnessKindClaude {
		core.SetEnvironmentForTarget(environment, "CLAUDE_CODE_PROJECT_DIR_NAME", ProjectMemoryReplicaSlug(projectMemory.ProjectKey, sessionID), backend.HostOS())
		if session.NoProjectMemory {
			// Claude Code reads and offers its auto-memory directory unless
			// told not to. Set after the profile's own environment so the
			// session's choice wins.
			core.SetEnvironmentForTarget(environment, ClaudeDisableAutoMemoryEnv, "1", backend.HostOS())
		}
	}
	var memory *core.ProjectMemoryLaunchConfig
	if !session.NoProjectMemory {
		memory = &projectMemory
	}
	ApplyClaudeSetupToken(environment, profile, core.ClaudeOauthTokenPath(session.LastProfile), site)
	excludedEnvironment := excludeHarnessEnvironmentWithResolverForTarget(session.LastProfile, profile, environment, resolver, backend.HostOS())
	if session.NoGithubCredentials {
		core.RemoveGithubAuthenticationEnvironmentForTarget(environment, backend.HostOS())
		core.RemoveGithubAuthenticationEnvironmentForTarget(targetEnvironment, backend.HostOS())
	}
	if isContainer && profile.Kind == core.HarnessKindClaude {
		// Claude Code rejects bypassPermissions under uid 0 unless it is
		// told the process is already running in an isolated sandbox. Every
		// container engine can run the session as root. Podman and Nitro
		// always do. Docker and Apple container do when the image user is
		// root, as on the default session-base image.
		core.SetEnvironmentForTarget(environment, "IS_SANDBOX", "1", backend.HostOS())
	}
	if backend.HostOS().IsWindows() {
		normalized := make(map[string]string, len(environment))
		core.ApplyEnvironmentForTarget(normalized, environment, backend.HostOS())
		environment = normalized
		normalizedTarget := make(map[string]string, len(targetEnvironment))
		core.ApplyEnvironmentForTarget(normalizedTarget, targetEnvironment, backend.HostOS())
		targetEnvironment = normalizedTarget
	}
	approvalChoices := config.ProfileApprovalChoices(*profile)
	var authenticationMarker *string
	if name, ok := pathStripPrefix(profile.AuthenticationMarkerAt(resolver, core.ProfileOnlySite(backend.HostOS())), profile.Home); ok {
		authenticationMarker = &name
	}
	// A Windows host spells every path with `\`.
	hostOS := backend.HostOS()
	spell := func(path string) string {
		if hostOS.IsWindows() {
			return core.TextForSSH(hostOS, path)
		}
		return path
	}
	// Only placement can authorize project tools, and only for checkout roots.
	core.RemoveEnvironmentForTarget(environment, core.SessionProjectToolsRoots, hostOS)
	core.RemoveEnvironmentForTarget(targetEnvironment, core.SessionProjectToolsRoots, hostOS)
	if isContainer || hostOS.IsWindows() {
		paths := []string{spell(primary)}
		for _, directory := range additional {
			paths = append(paths, spell(directory))
		}
		roots, err := launchJSONString(paths)
		if err != nil {
			return fail(err)
		}
		core.SetEnvironmentForTarget(environment, core.SessionProjectToolsRoots, roots, hostOS)
	}
	cwd = spell(cwd)
	for index := range additionalDirectories {
		additionalDirectories[index] = spell(additionalDirectories[index])
	}
	for index := range writableDirectories {
		writableDirectories[index] = spell(writableDirectories[index])
	}
	harnessHome := spell(targetProfileHome)
	var launchMemory *core.ProjectMemoryLaunchConfig
	if memory != nil {
		copied := *memory
		copied.RepositoryRoots = maps.Clone(memory.RepositoryRoots)
		launchMemory = &copied
	}
	var windowsWorkerStore string
	if _, windows := targets.WindowsTargetOf(backend); windows {
		windowsWorkerStore, err = StoreRoot(backend, sessionID)
		if err != nil {
			return fail(err)
		}
	}
	launch := core.WorkerLaunchConfig{
		WindowsWorkerStore:    windowsWorkerStore,
		CPUAccounting:         backend.CPUAccounting(),
		NoGithubCredentials:   session.NoGithubCredentials,
		Oracle:                false,
		InitialCommands:       []core.InitialWorkerCommand{},
		McpServers:            config.Mcp.LaunchServers(),
		TargetEnvironment:     targetEnvironment,
		SeedImageEnvironment:  WorkerRunsInImage(backend),
		RunMode:               core.WorkerRunModeHarness,
		SessionID:             sessionID,
		Subagents:             core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		AgentMailboxesEnabled: true,
		SubtleSubagents:       true,
		ReviewTrigger:         core.ReviewTriggerOff,
		Harness:               profile.Kind,
		// The staged home mirrors the profile home, so the marker's path
		// within the profile home is the one the worker must check and the
		// credential sync must write. Kimi's is nested
		// (`credentials/kimi-code.json`); its file name alone named a file
		// at the top of the staged home that Kimi never reads.
		HarnessHome:           harnessHome,
		AuthenticationMarker:  authenticationMarker,
		BridgeCommand:         bridgeCommand,
		BridgeArgs:            bridgeArgs,
		HarnessRuntime:        HarnessRuntimePolicy(backend),
		Environment:           environment,
		ExcludedEnvironment:   excludedEnvironment,
		Cwd:                   cwd,
		AdditionalDirectories: additionalDirectories,
		WritableDirectories:   writableDirectories,
		NativeSessionID:       session.NativeSessionID,
		ProjectMemory:         launchMemory,
		ExecutionPolicy:       executionPolicy,
		ClaudePermissionMode:  approvalChoices.ClaudePermissionMode,
		MjolnirGuardian:       approvalChoices.MjolnirGuardian,
	}
	return launch, memory, targetProfileHome, nil
}

// launchJSONString is serde_json::to_string of a string list: compact, no
// HTML escapes.
func launchJSONString(values []string) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(values); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buffer.String(), "\n"), nil
}

// reportedExclusions is the profiles ExcludeHarnessEnvironment has already
// reported removals for (Rust: its REPORTED static).
var reportedExclusions struct {
	mu       sync.Mutex
	profiles map[string]struct{}
}

// ExcludeHarnessEnvironment leaves out of a launch every variable the
// profile's harness must never see, and names them for the worker, which
// removes them again once it has added the target's own login environment.
//
// Saying so once per profile is enough: the launch config is rebuilt for
// every recovery check, and the variables do not change between them.
func ExcludeHarnessEnvironment(profileID string, profile *core.HarnessProfile, environment map[string]string) []string {
	return excludeHarnessEnvironmentWithResolver(profileID, profile, environment, nil)
}

func excludeHarnessEnvironmentWithResolver(profileID string, profile *core.HarnessProfile, environment map[string]string, resolver *core.CodexProviderResolver) []string {
	target := core.SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = core.SshHostOsWindows
	}
	return excludeHarnessEnvironmentWithResolverForTarget(profileID, profile, environment, resolver, target)
}

func excludeHarnessEnvironmentWithResolverForTarget(profileID string, profile *core.HarnessProfile, environment map[string]string, resolver *core.CodexProviderResolver, target core.SshHostOs) []string {
	before := maps.Clone(environment)
	excluded := profile.ExcludeHarnessEnvironmentForTarget(environment, resolver, target)
	var removed []string
	for _, name := range excluded {
		if _, _, ok := core.LookupEnvironmentKeyForTarget(before, name, target); ok {
			removed = append(removed, name)
		}
	}
	if len(removed) == 0 {
		return excluded
	}
	reportedExclusions.mu.Lock()
	_, reported := reportedExclusions.profiles[profileID]
	if !reported {
		if reportedExclusions.profiles == nil {
			reportedExclusions.profiles = map[string]struct{}{}
		}
		reportedExclusions.profiles[profileID] = struct{}{}
	}
	reportedExclusions.mu.Unlock()
	if !reported {
		slog.Info("left API key settings out of the harness environment: this Codex profile must not use an OpenAI API key",
			"profile_id", profileID, "removed", strings.Join(removed, ", "))
	}
	return excluded
}

// HarnessRuntimePolicy is where a worker on backend gets its harness. Local
// work follows core.LocalHarnessRuntime.
func HarnessRuntimePolicy(backend *core.TargetsTargetLocator) core.HarnessRuntimePolicy {
	if _, ok := targets.WindowsTargetOf(backend); ok {
		return core.HarnessRuntimePolicyManaged
	}
	host := harnessHostImage
	switch backend.Kind {
	case core.TargetsTargetLocatorLocalBare:
		host = harnessHostThisMachine
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		host = harnessHostBareMachine
	default:
	}
	return harnessRuntimeOn(backend.HostOS(), host)
}

// TemplateHarnessRuntimePolicy is HarnessRuntimePolicy for the sessions
// template places, before any of them has a locator.
func TemplateHarnessRuntimePolicy(template core.TargetTemplate) core.HarnessRuntimePolicy {
	host := harnessHostImage
	switch template.(type) {
	case core.TargetTemplateLocalBare:
		host = harnessHostThisMachine
	case core.TargetTemplateSshBare, core.TargetTemplateAwsEc2:
		host = harnessHostBareMachine
	case core.TargetTemplateAppleContainer, core.TargetTemplateLocalDocker, core.TargetTemplateLocalPodman,
		core.TargetTemplateSshAppleContainer, core.TargetTemplateSshDocker, core.TargetTemplateSshNitro,
		core.TargetTemplateSshPodman:
	}
	return harnessRuntimeOn(template.HostOS(), host)
}

// harnessHost is where a worker runs, as far as where its harness comes from
// goes.
type harnessHost int

const (
	// harnessHostThisMachine is this controller's machine: a local bare
	// session.
	harnessHostThisMachine harnessHost = iota
	// harnessHostBareMachine is another machine the worker runs on directly:
	// an SSH host or an EC2 instance.
	harnessHostBareMachine
	// harnessHostImage is a container, whose image provides the harness.
	harnessHostImage
)

// harnessRuntimeOn is the one answer HarnessRuntimePolicy and
// TemplateHarnessRuntimePolicy give.
func harnessRuntimeOn(os core.SshHostOs, host harnessHost) core.HarnessRuntimePolicy {
	// Windows bare hosts prepare the same managed harness as other bare hosts.
	if os.IsWindows() && host != harnessHostImage {
		return core.HarnessRuntimePolicyManaged
	}
	switch host {
	case harnessHostThisMachine:
		return core.LocalHarnessRuntime()
	case harnessHostBareMachine:
		return core.HarnessRuntimePolicyManaged
	case harnessHostImage:
		return core.HarnessRuntimePolicyAmbient
	}
	panic("unclassified harness host")
}

// WorkerRunsInImage is whether the worker's own environment is an image's:
// a container target, or a local worker beside a daemon in its container.
func WorkerRunsInImage(backend *core.TargetsTargetLocator) bool {
	if _, ok := backend.ContainerEngine(); ok {
		return true
	}
	_, inDaemonContainer := core.DaemonContainer()
	return backend.Kind == core.TargetsTargetLocatorLocalBare && inDaemonContainer
}
