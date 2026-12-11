// Port of mj-worker/src/worker_runtime/harness_launch.rs.

// Select the concrete executable before starting a harness.
//
// Rust re-exports mj-harness-install's find_command here as
// `harness_launch::find_command`; Go callers use harnessinstall.FindCommand
// directly.

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/workerreview"
)

// finalizeSessionBridge refreshes the accepted model and the
// temporary-directory record for the session bridge that is about to start.
func finalizeSessionBridge(launch *LaunchSpec) error {
	if launch.BridgeSpecPath == nil {
		return nil
	}
	path := *launch.BridgeSpecPath
	root, ok := workerRuntimePathParent(path)
	if !ok {
		return errors.New("ACP supervisor spec needs a worker root")
	}
	spec, err := AcpSupervisorSpecRead(path)
	if err != nil {
		return err
	}
	before := maps.Clone(spec.Environment)
	if spec.Environment == nil {
		spec.Environment = map[string]string{}
	}
	if err := pinAcceptedBridgeSelectors(launch.Harness, spec.Environment, launch.StartupModel()); err != nil {
		return err
	}
	if !maps.Equal(spec.Environment, before) {
		if err := spec.writeSpec(path); err != nil {
			return err
		}
	}

	environment := supervisorEnvironment(&spec, launch.Environment)
	names := []string{"TMPDIR"}
	if runtime.GOOS == "windows" {
		names = []string{"TMP", "TEMP", "USERPROFILE"}
	}
	directory := ""
	for _, name := range names {
		if value, _ := core.LookupEnvironment(environment, name); value != "" {
			directory = value
			break
		}
	}
	if directory == "" {
		directory = defaultTempDirectory()
	}
	if !filepath.IsAbs(directory) {
		// The supervisor applies its spec's cwd from its own launch directory.
		base, err := core.AbsolutePath(launch.Cwd)
		if err != nil {
			return err
		}
		directory = core.Join(core.Join(base, spec.Cwd), directory)
	}
	if !utf8.ValidString(directory) {
		return errors.New("session temporary directory is not UTF-8")
	}
	if err := core.AtomicWrite(core.Join(root, "session-temp-dir"), []byte(directory)); err != nil {
		return fmt.Errorf("record the session temporary directory: %w", err)
	}
	return nil
}

// defaultTempDirectory is the temporary directory a process uses when its
// environment names none (Rust's `std::env::temp_dir` fallback).
func defaultTempDirectory() string {
	if directory, ok := appleUserTempDirectory(); ok {
		return directory
	}
	switch runtime.GOOS {
	case "windows":
		return `C:\Windows\Temp`
	case "android":
		return "/data/local/tmp"
	default:
		return "/tmp"
	}
}

// PreparedHarnessLaunch keeps this preparation alive until the supervisor
// holds its installation lease. Release is Rust's Drop of the leases.
type PreparedHarnessLaunch struct {
	Spec                AcpSupervisorSpec
	harness             core.HarnessKind
	environment         map[string]string
	managed             *harnessinstall.ManagedHarness
	managedNode         *harnessinstall.ManagedNodeRuntime
	usesBridgeProviders bool
}

// harnessLaunch is the directory this launch's harness executables were
// installed under and the harness's declared lazy-helper basenames, or
// the zero value for a launch Mjolnir did not manage (the harness's own
// install, whose root nobody names). ReadyMs is stamped by the relay
// when the session is configured.
func (l *PreparedHarnessLaunch) harnessLaunch() harnessLaunchRecord {
	if l == nil || l.managed == nil {
		return harnessLaunchRecord{}
	}
	return harnessLaunchRecord{
		Root:    l.managed.InstallRoot(),
		Helpers: l.harness.LazyHelperExecutables(),
	}
}

// Release drops the installation leases this preparation holds.
func (l *PreparedHarnessLaunch) Release() {
	if l.managed != nil {
		l.managed.Release()
	}
	if l.managedNode != nil {
		l.managedNode.Release()
	}
}

// PrepareHarnessLaunch resolves the login environment, the managed Node.js
// runtime, the build caches and the harness executable for a bridge launch.
func PrepareHarnessLaunch(ctx context.Context, harness core.HarnessKind, policy core.HarnessRuntimePolicy, executionPolicy core.ExecutionPolicy, spec AcpSupervisorSpec) (*PreparedHarnessLaunch, error) {
	return prepareHarnessLaunchInner(ctx, harness, policy, executionPolicy, spec, true)
}

// prepareHarnessPrivateLaunch is PrepareHarnessLaunch without linking the
// build cache configuration into the live home, which a staged reload does
// only after it commits.
func prepareHarnessPrivateLaunch(ctx context.Context, harness core.HarnessKind, policy core.HarnessRuntimePolicy, executionPolicy core.ExecutionPolicy, spec AcpSupervisorSpec) (*PreparedHarnessLaunch, error) {
	return prepareHarnessLaunchInner(ctx, harness, policy, executionPolicy, spec, false)
}

func prepareHarnessLaunchInner(ctx context.Context, harness core.HarnessKind, policy core.HarnessRuntimePolicy, executionPolicy core.ExecutionPolicy, spec AcpSupervisorSpec, linkCache bool) (*PreparedHarnessLaunch, error) {
	if runtime.GOOS == "windows" && policy == core.HarnessRuntimePolicyManaged {
		return nil, errors.New("managed harness installation is not yet supported on Windows workers; install the harness on PATH and run with Ambient policy")
	}
	if spec.Environment == nil {
		spec.Environment = map[string]string{}
	}
	removeEnvKey(spec.Environment, core.FastinoKeyEnvironment)
	environment, err := launchEnvironment(ctx, spec.Environment)
	if err != nil {
		return nil, err
	}
	excludeFromHarnessEnvironment(harness, spec.ExcludedEnvironment, environment, spec.Environment)
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(spec.Environment, name)
	}
	applyEnvOverrides(environment, spec.Environment)
	removeEnvKey(environment, core.FastinoKeyEnvironment)
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(environment, name)
	}
	// Resolve relative PATH entries against the same directory the bridge uses.
	if name, path, ok := core.LookupEnvironmentKey(environment, "PATH"); ok {
		cwd, err := filepath.Abs(spec.Cwd)
		if err != nil {
			return nil, err
		}
		path, err := resolveRelativePathEntries(path, cwd)
		if err != nil {
			return nil, err
		}
		removeEnvKey(environment, name)
		environment[name] = path
		removeEnvKey(spec.Environment, name)
		spec.Environment[name] = path
	}
	if runtime.GOOS == "windows" {
		return prepareWindowsLaunch(spec, environment)
	}
	if linkCache && supportsToolCache() {
		if err := linkBuildCacheConfiguration(ctx, environment); err != nil {
			return nil, err
		}
	}
	launch := &PreparedHarnessLaunch{harness: harness, usesBridgeProviders: harnessinstall.IsBuiltInHarnessLaunch(harness, executionPolicy, spec.Command, spec.Args)}
	// Image launches select only their image's toolchain; other sources may install.
	if policy.MayInstall() {
		needed, err := needsNodeRuntime(ctx, harness, environment)
		if err != nil {
			return nil, err
		}
		if needed {
			nodeEnvironment := maps.Clone(environment)
			node, err := harnessinstall.SelectNodeRuntimeFor(ctx, harness, nodeEnvironment, policy, harnessinstall.NodeToolchain, true)
			if err != nil {
				return nil, fmt.Errorf("prepare Node.js for %s: %w", harness.DisplayName(), err)
			}
			if node != nil {
				launch.managedNode = node
				spec.NodeLease = node.LeasePath()
			}
		}
	}
	if supportsToolCache() {
		before := maps.Clone(environment)
		if err := toolCachePrepare(spec.Cwd, environment); err != nil {
			launch.Release()
			return nil, err
		}
		for name, value := range environment {
			if previous, ok := before[name]; !ok || previous != value {
				spec.Environment[name] = value
			}
		}
	}
	if launch.managedNode != nil {
		if err := applyHarnessNodePath(environment, &spec, launch.managedNode); err != nil {
			launch.Release()
			return nil, err
		}
	}
	located, err := harnessinstall.LocateWithNode(ctx, policy, harness, executionPolicy, spec.Command, spec.Args, environment, launch.managedNode)
	if err != nil {
		launch.Release()
		return nil, fmt.Errorf("prepare %s: %w", harness.DisplayName(), err)
	}
	if located.Node != nil {
		launch.managedNode = located.Node
		spec.NodeLease = located.Node.LeasePath()
	}
	spec.Command = located.Command
	spec.Args = located.Args
	maps.Copy(spec.Environment, located.Environment)
	maps.Copy(environment, located.Environment)
	launch.managed = located.Managed
	if located.Managed != nil {
		launch.usesBridgeProviders = true
		spec.HarnessLease = located.Managed.LeasePath
	}
	command := spec.Command
	if !filepath.IsAbs(command) && len(workerRuntimePathComponents(command)) > 1 {
		command = core.Join(spec.Cwd, command)
	}
	resolved, err := resolveCommand(command, environment)
	if err != nil {
		launch.Release()
		return nil, err
	}
	spec.Command = resolved
	// Freeze the explicit provider selection as well as the bridge.
	if provider, ok := core.LookupEnvironment(environment, "CODEX_PATH"); launch.usesBridgeProviders && harness == core.HarnessKindCodex && ok && provider != "" {
		if !filepath.IsAbs(provider) && len(workerRuntimePathComponents(provider)) > 1 {
			provider = core.Join(spec.Cwd, provider)
		}
		found, ok, err := harnessinstall.FindCommand(provider, environment)
		if err != nil {
			launch.Release()
			return nil, err
		}
		if ok {
			spec.Environment["CODEX_PATH"] = found
			environment["CODEX_PATH"] = found
		}
	}
	launch.Spec = spec
	launch.environment = environment
	if err := prepareNodeEntrypoints(ctx, launch, policy); err != nil {
		launch.Release()
		return nil, err
	}
	return launch, nil
}

func applyHarnessNodePath(environment map[string]string, spec *AcpSupervisorSpec, node *harnessinstall.ManagedNodeRuntime) error {
	if err := harnessinstall.PrependNodePath(environment, node); err != nil {
		return err
	}
	key, path, ok := core.LookupEnvironmentKey(environment, "PATH")
	if !ok {
		return errors.New("selected Node.js runtime did not produce PATH")
	}
	removeEnvKey(spec.Environment, "PATH")
	spec.Environment[key] = path
	spec.NodeLease = node.LeasePath()
	return nil
}

// harnessProviderVariables are the explicit provider executables each bridge reads.
func harnessProviderVariables(launch *PreparedHarnessLaunch) []string {
	if !launch.usesBridgeProviders {
		return nil
	}
	switch launch.harness {
	case core.HarnessKindCodex:
		return []string{"CODEX_PATH"}
	case core.HarnessKindClaude:
		return []string{"CLAUDE_CODE_EXECUTABLE"}
	case core.HarnessKindMuse:
		return []string{"MUSE_CLI"}
	default:
		return nil
	}
}

// prepareNodeEntrypoints acquires a runtime before any launch spec is written.
func prepareNodeEntrypoints(ctx context.Context, launch *PreparedHarnessLaunch, policy core.HarnessRuntimePolicy) error {
	paths := []string{launch.Spec.Command}
	for _, name := range harnessProviderVariables(launch) {
		path, ok := core.LookupEnvironment(launch.environment, name)
		if !ok || path == "" {
			continue
		}
		if !filepath.IsAbs(path) && len(workerRuntimePathComponents(path)) > 1 {
			path = filepath.Join(launch.Spec.Cwd, path)
		}
		resolved, found, err := harnessinstall.FindCommand(path, launch.environment)
		if err != nil {
			return err
		}
		if found {
			launch.environment[name], launch.Spec.Environment[name] = resolved, resolved
			paths = append(paths, resolved)
		}
	}
	if launch.managedNode != nil {
		return nil
	}
	for _, path := range paths {
		entrypoint, err := harnessinstall.ReadNodeEntrypoint(path)
		if err != nil {
			return err
		}
		if !entrypoint.Uses {
			continue
		}
		node, err := harnessinstall.SelectNodeRuntimeFor(ctx, launch.harness, launch.environment, policy, harnessinstall.NodeInterpreter, false)
		if err != nil {
			return fmt.Errorf("prepare Node.js interpreter for %s: %w", launch.harness.DisplayName(), err)
		}
		launch.managedNode = node
		return applyHarnessNodePath(launch.environment, &launch.Spec, node)
	}
	return nil
}

// launchEnvironment is the environment a launch starts from: the login
// environment with the overrides on Unix, and the worker's own on Windows,
// which has no login shell.
func launchEnvironment(ctx context.Context, overrides map[string]string) (map[string]string, error) {
	if runtime.GOOS != "windows" {
		return loginEnvironmentWith(ctx, overrides)
	}
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, found := strings.Cut(entry, "="); found && name != "" {
			environment[name] = value
		}
	}
	return environment, nil
}

// prepareWindowsLaunch is prepare_platform_launch on Windows: no managed
// runtime and no build cache links; the harness command must already be on
// the PATH.
func prepareWindowsLaunch(spec AcpSupervisorSpec, environment map[string]string) (*PreparedHarnessLaunch, error) {
	if supportsToolCache() {
		if err := toolCachePrepare(spec.Cwd, environment); err != nil {
			return nil, err
		}
	}
	requested := spec.Command
	if !filepath.IsAbs(requested) && len(workerRuntimePathComponents(requested)) > 1 {
		requested = core.Join(spec.Cwd, requested)
	}
	found, ok := findWindowsCommand(requested, environment)
	if !ok {
		return nil, fmt.Errorf("harness command %s not found", requested)
	}
	spec.Command = found
	return &PreparedHarnessLaunch{Spec: spec, environment: environment}, nil
}

// findWindowsCommand is mj-harness-install's Windows find_command: a command
// with a directory part must itself be executable, a bare name is searched
// on the environment's PATH (named in any case).
func findWindowsCommand(command string, environment map[string]string) (string, bool) {
	if filepath.IsAbs(command) || len(workerRuntimePathComponents(command)) > 1 {
		return command, harnessinstall.IsExecutableFile(command)
	}
	path, pathOK := core.LookupEnvironment(environment, "PATH")
	return harnessinstall.FindExecutableOnPath(command, path, pathOK)
}

// resolveRelativePathEntries joins every relative PATH entry onto cwd, as
// Rust's split_paths and join_paths do with Path::join. Windows ignores empty
// PATH entries, so they must not expose cwd.
func resolveRelativePathEntries(path string, cwd string) (string, error) {
	var entries []string
	for _, entry := range toolCacheSplitPaths(path) {
		if runtime.GOOS == "windows" && entry == "" {
			continue
		}
		if !filepath.IsAbs(entry) {
			entry = core.Join(cwd, entry)
		}
		entries = append(entries, entry)
	}
	return toolCacheJoinPaths(entries)
}

// freezeNodeEntrypoints keeps Mjolnir's JavaScript entrypoints independent
// of project-selected Node shims. Provider launch APIs accept an executable
// path, so those get a private launcher rather than depending on the
// bridge's PATH again. The launchers go in setup, the directory of the
// launch's Git setup generation; the caller owns it until this returns, even
// when the preparation stopped waiting.
func freezeNodeEntrypoints(ctx context.Context, setup string, launch *PreparedHarnessLaunch) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	bridgeEntrypoint, err := harnessinstall.ReadNodeEntrypoint(launch.Spec.Command)
	if err != nil {
		return err
	}
	type provider struct {
		name       string
		entrypoint string
		node       harnessinstall.NodeEntrypoint
	}
	var providers []provider
	for _, name := range harnessProviderVariables(launch) {
		path, ok := core.LookupEnvironment(launch.environment, name)
		if !ok {
			continue
		}
		entrypoint, err := harnessinstall.ReadNodeEntrypoint(path)
		if err != nil {
			return err
		}
		if entrypoint.Uses {
			providers = append(providers, provider{name: name, entrypoint: path, node: entrypoint})
		}
	}
	if !bridgeEntrypoint.Uses && len(providers) == 0 {
		return nil
	}
	if launch.managedNode == nil {
		return errors.New("bridge needs a selected Node toolchain")
	}
	node := launch.managedNode.Node
	if !filepath.IsAbs(node) {
		return errors.New("bridge Node executable is not absolute")
	}
	if bridgeEntrypoint.Uses {
		launch.Spec.Args = slices.Insert(launch.Spec.Args, 0, bridgeEntrypoint.Argv(launch.Spec.Command)...)
		launch.Spec.Command = node
	}
	root := filepath.Join(setup, "node-entrypoints")
	type launcher struct {
		name string
		path string
	}
	var launchers []launcher
	if len(providers) > 0 {
		// Rust's "prepare Node entrypoint launchers" names only a failed
		// task; the writer's own errors pass through as they are.
		if err := os.MkdirAll(root, 0o777); err != nil {
			return err
		}
	}
	for _, provider := range providers {
		path := filepath.Join(root, provider.name)
		var words []string
		for _, word := range provider.node.Argv(provider.entrypoint) {
			words = append(words, core.PosixQuote(word))
		}
		script := fmt.Sprintf("#!/bin/sh\nexec %s %s \"$@\"\n", core.PosixQuote(node), strings.Join(words, " "))
		// The shared writer never holds a writable descriptor in this
		// multithreaded process, so a concurrent fork cannot make the
		// published launcher fail with ETXTBSY.
		if err := writeExecutable(path, script); err != nil {
			return err
		}
		launchers = append(launchers, launcher{name: provider.name, path: path})
	}
	if launch.Spec.Environment == nil {
		launch.Spec.Environment = map[string]string{}
	}
	if launch.environment == nil {
		launch.environment = map[string]string{}
	}
	for _, launcher := range launchers {
		launch.environment[launcher.name] = launcher.path
		launch.Spec.Environment[launcher.name] = launcher.path
	}
	return nil
}

// workerRuntimeEnvironmentList is Rust's `env_clear().envs(map)`: the
// child's whole environment, from environment alone.
func workerRuntimeEnvironmentList(environment map[string]string) []string {
	list := make([]string, 0, len(environment))
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		list = append(list, name+"="+environment[name])
	}
	return list
}

// needsNodeRuntime: every Node-using harness needs the runtime even when
// its adapter is already installed. dsh-acp 0.8 always drives the
// JavaScript DSH runtime.
func needsNodeRuntime(_ context.Context, harness core.HarnessKind, _ map[string]string) (bool, error) {
	return core.HarnessUsesNodeRuntime(harness), nil
}

// linkBuildCacheConfiguration: reviewer homes can be created after
// provisioning. Link their mbx lookup to machine policy too, without
// changing XDG_CONFIG_HOME for any other program.
func linkBuildCacheConfiguration(ctx context.Context, environment map[string]string) error {
	sourceDirectory, ok := core.LookupEnvironment(environment, "MJ_MBX_CONFIG_DIR")
	if !ok {
		return nil
	}
	source := filepath.Join(sourceDirectory, "config.toml")
	root, _ := core.LookupEnvironment(environment, "XDG_CONFIG_HOME")
	if root == "" {
		home, ok := core.LookupEnvironment(environment, "HOME")
		if !ok {
			return errors.New("mbx configuration needs HOME")
		}
		root = filepath.Join(home, ".config")
	}
	// The shared cache is optional. The controller reports why it could not
	// prepare the policy and starts the session without the mbx launchers,
	// so a policy that is absent here must not refuse the harness. Report
	// the OS error rather than calling every failure "missing": a host file
	// the container cannot reach is a different problem from one that was
	// never published.
	directory := filepath.Join(root, "mbx")
	destination := filepath.Join(directory, "config.toml")
	metadata, err := os.Stat(source)
	if err != nil {
		removeStaleConfigurationLink(destination, source)
		slog.Warn("shared machine mbx configuration is unavailable; mbx uses its own defaults", "configuration", source, "error", err)
		return nil
	}
	if !metadata.Mode().IsRegular() {
		removeStaleConfigurationLink(destination, source)
		slog.Warn("shared machine mbx configuration is not a file; mbx uses its own defaults", "configuration", source)
		return nil
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return fmt.Errorf("create mbx configuration lookup directory: %w", err)
	}
	if target, err := os.Readlink(destination); err == nil && target == source {
		return nil
	}
	staging, err := os.MkdirTemp(directory, ".tmp")
	if err != nil {
		return fmt.Errorf("stage mbx configuration link: %w", err)
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
	link := filepath.Join(staging, "config.toml")
	if err := os.Symlink(source, link); err != nil {
		return fmt.Errorf("link shared mbx configuration: %w", err)
	}
	if err := os.Rename(link, destination); err != nil {
		return fmt.Errorf("publish mbx configuration link: %w", err)
	}
	return nil
}

// removeStaleConfigurationLink: a policy that existed when the home was
// prepared can disappear, leaving a link to nothing. Remove only Mjolnir's
// own link; a real file belongs to the user.
func removeStaleConfigurationLink(destination string, source string) {
	if target, err := os.Readlink(destination); err != nil || target != source {
		return
	}
	if err := os.Remove(destination); err != nil {
		slog.Warn("could not remove a stale shared mbx configuration link", "configuration", destination, "error", err)
	}
}

func resolveCommand(command string, environment map[string]string) (string, error) {
	found, ok, err := harnessinstall.FindCommand(command, environment)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("runtime command is not executable on the selected PATH")
	}
	return found, nil
}

// primarySupervisorSpec: only a supported primary may enforce the
// repository's review gate.
func primarySupervisorSpec(config *core.WorkerLaunchConfig) AcpSupervisorSpec {
	spec := AcpSupervisorSpecFrom(config)
	delete(spec.Environment, "MJ_REVIEW_GATE")
	if config.ReviewGate() {
		spec.ExcludedEnvironment = slices.DeleteFunc(spec.ExcludedEnvironment, func(name string) bool { return name == "MJ_REVIEW_GATE" })
		spec.Environment["MJ_REVIEW_GATE"] = "1"
	} else if !slices.Contains(spec.ExcludedEnvironment, "MJ_REVIEW_GATE") {
		spec.ExcludedEnvironment = append(spec.ExcludedEnvironment, "MJ_REVIEW_GATE")
	}
	return spec
}

// prepareReviewGate records each repository's session start and, for a
// gated primary, installs the before-push hook; it returns notices for the
// user.
func prepareReviewGate(launch *core.WorkerLaunchConfig) ([]string, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("review gate is not yet supported on Windows workers")
	}
	if !launch.PreparesReview() {
		return []string{}, nil
	}
	notices := []string{}
	if !launch.ReviewTools() {
		notices = append(notices, fmt.Sprintf("Before-push review is not available for %s; this session runs without review.", launch.Harness.DisplayName()))
		return notices, nil
	}
	runner := workerreview.NewBoundedGit(workerreview.WorkspaceStateTimeout)
	cancelRunner := runner.CancellationGuard()
	defer cancelRunner.Cancel()
	roots := append([]string{launch.Cwd}, reviewerWorkspaceDirectories(launch)...)
	for _, repository := range workerreview.DiscoverRepositories(runner, roots) {
		// Every session that may request review records where its work
		// starts, so its first review covers the commits made after it.
		if _, err := workerreview.EnsureSessionStartHead(runner, repository, launch.SessionID); err != nil {
			return nil, err
		}
		// Only a gated primary also holds its pushes to review.
		if !launch.ReviewGate() {
			continue
		}
		var reason *string
		installed, err := workerreview.InstallPrePushHook(runner, repository)
		if err != nil {
			text := err.Error()
			reason = &text
		} else {
			switch installed := installed.(type) {
			case workerreview.HookInstallRefusedExistingBackup:
				text := fmt.Sprintf("%s already exists", installed.Path)
				reason = &text
			case workerreview.HookInstallRefusedWorkTreeHooksDirectory:
				text := fmt.Sprintf("%s is inside the work tree and is not ignored", installed.Path)
				reason = &text
			case workerreview.HookInstallInstalled, workerreview.HookInstallRewritten:
			}
		}
		if reason != nil {
			notices = append(notices, fmt.Sprintf("Before-push review in %s: %s; the gate is not installed.", repository, *reason))
		}
	}
	return notices, nil
}
