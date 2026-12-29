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

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerreview"
)

// finalizeSessionBridge refreshes the accepted model, native grants and
// temporary-directory record for the session bridge that is about to start.
func finalizeSessionBridge(launch *LaunchSpec) error {
	if launch.BridgeSpecPath == nil {
		return nil
	}
	path := *launch.BridgeSpecPath
	root, ok := launch.workerRoot()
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
	if launch.Harness == core.HarnessKindKimi {
		// Only the completed launch knows which tools this session will
		// register over ACP. Reconcile before Kimi reads its private home,
		// including when a reload changes the available servers.
		home, _ := core.LookupEnvironment(environment, launch.Harness.HomeEnv())
		sessionID, _ := core.LookupEnvironment(environment, "MJ_SESSION_ID")
		launch.KimiRulesStaged = privateStagedHome(root, sessionID, home)
		if launch.KimiRulesStaged {
			if err := configureKimiMCPRules(home, launch); err != nil {
				return err
			}
		}
	}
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
	// notices are what the person should know about this launch's
	// preparation, recorded by the session that launches it.
	notices []l10n.Message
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
	if spec.Environment == nil {
		spec.Environment = map[string]string{}
	}
	for _, name := range append([]string{core.WorkerTelemetryCapture, core.WorkerTelemetryConsent}, core.JevPrivateEnvironment...) {
		removeEnvKey(spec.Environment, name)
	}
	environment, err := launchEnvironment(ctx, spec.Environment)
	if err != nil {
		return nil, err
	}
	excludeFromHarnessEnvironment(harness, spec.ExcludedEnvironment, environment, spec.Environment)
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(spec.Environment, name)
	}
	applyEnvOverrides(environment, spec.Environment)
	account, err := resolveLoginEnvironment(ctx)
	if err != nil {
		return nil, err
	}
	miseData := accountMiseData(core.ThisMachineOS(), harness, account, environment, harnessinstall.ContainerHome())
	applyEnvOverrides(environment, miseData)
	applyEnvOverrides(spec.Environment, miseData)
	for _, name := range append([]string{core.WorkerTelemetryCapture, core.WorkerTelemetryConsent}, core.JevPrivateEnvironment...) {
		removeEnvKey(environment, name)
	}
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
		applyEnvOverrides(environment, map[string]string{name: path})
		applyEnvOverrides(spec.Environment, map[string]string{name: path})
	}
	if linkCache {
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
	before := maps.Clone(environment)
	launch.notices = restoreToolCacheRoots(environment)
	if err := toolCachePrepare(spec.Cwd, environment); err != nil {
		launch.Release()
		return nil, err
	}
	for name, value := range environment {
		if previous, ok := core.LookupEnvironment(before, name); !ok || previous != value {
			applyEnvOverrides(spec.Environment, map[string]string{name: value})
		}
	}
	// A cache directory that could not be restored leaves the harness's
	// environment too.
	for name := range before {
		if _, ok := core.LookupEnvironment(environment, name); !ok {
			removeEnvKey(spec.Environment, name)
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
	applyEnvOverrides(spec.Environment, located.Environment)
	applyEnvOverrides(environment, located.Environment)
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
			applyEnvOverrides(spec.Environment, map[string]string{"CODEX_PATH": found})
			applyEnvOverrides(environment, map[string]string{"CODEX_PATH": found})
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
	applyEnvOverrides(spec.Environment, map[string]string{key: path})
	spec.NodeLease = node.LeasePath()
	return nil
}

// These bridges receive mj-agents over ACP or through their profile.
// Only the worker's own launchers accept the corresponding flags.
func (l *PreparedHarnessLaunch) setDecisionGrant(role *core.SubagentMcpRole) {
	if l.usesBridgeProviders && role.OffersDecisions() && !l.harness.MCPServersNeedAdvertisedHTTP() {
		l.Spec.DecisionHarness = l.harness
	}
}

// Apply only to the executing bridge. A reviewer reuses the saved spec
// without the session's decision tools.
func (s *AcpSupervisorSpec) prepareBridgeProcess(inherited map[string]string) error {
	s.Environment = supervisorEnvironment(s, inherited)
	switch s.DecisionHarness {
	case core.HarnessKindMuseNative:
		s.Args = bridgeFlags(s.Args, "--trust-workspace", "--disable-request-user-input")
	case core.HarnessKindCopilot:
		// --no-ask-user has no effect in ACP.
		s.Args = bridgeFlags(s.Args, "--acp", "--excluded-tools", "ask_user")
	case core.HarnessKindOpenCode:
		return appendOpencodeRules(s.Environment, []jsonGhRulesRule{{"question", "*", "deny"}}, false)
	case core.HarnessKindGrok:
		applyEnvOverrides(s.Environment, map[string]string{"GROK_ASK_USER_QUESTION": "false"})
	case core.HarnessKindCodex:
		return updateCodexConfig(s.Environment, func(config *jsonvalue.Object) error {
			const tool = "experimental_request_user_input"
			const dotted = "tools." + tool + ".enabled"
			if _, ok := config.Get(dotted); ok {
				config.Set(dotted, false)
			}
			tools, err := subagentsObjectEntry(config, "tools", "tools in CODEX_CONFIG must be a JSON object")
			if err != nil {
				return err
			}
			question, err := subagentsObjectEntry(&tools, tool, "tools."+tool+" in CODEX_CONFIG must be a JSON object")
			if err != nil {
				return err
			}
			question.Set("enabled", false)
			tools.Set(tool, question)
			config.Set("tools", tools)
			return nil
		})
	default:
	}
	return nil
}

// FallbackLaunch embeds both exec commands in a shell script.
func bridgeFlags(args []string, after string, flags ...string) []string {
	if len(args) == 2 && args[0] == "-c" {
		return []string{args[0], strings.ReplaceAll(args[1], " "+after, " "+after+" "+strings.Join(flags, " "))}
	}
	return append(slices.Clone(args), flags...)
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
			applyEnvOverrides(launch.environment, map[string]string{name: resolved})
			applyEnvOverrides(launch.Spec.Environment, map[string]string{name: resolved})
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

// accountMiseData is what a harness needs so that mise keeps finding the
// tools installed outside the session:
//
//   - MISE_DATA_DIR for Muse and OpenCode, which run with XDG_DATA_HOME in
//     their staged home, where mise would otherwise look (#2225).
//   - MISE_SHARED_INSTALL_DIRS for tools under a container's own home, unless
//     environment already names shared directories (#2254).
//
// It is empty when environment already names a data directory.
//
// It is decided at launch because only then is it known whether the checkout
// has a recipe: projectToolsApplyEnvironment has already named the project
// tools' directory if it does. Such a session must not get the shared tools
// either: mise would report the recipe's tools as present and never create
// the shims that session has on PATH. The result goes into the launch and
// never into the session's config, where a recipe added later would take it
// for the image's choice.
func accountMiseData(host core.SshHostOs, harness core.HarnessKind, account, environment map[string]string, containerHome string) map[string]string {
	settings := map[string]string{}
	if directory, _ := core.LookupEnvironmentForTarget(environment, "MISE_DATA_DIR", host); directory != "" {
		return settings
	}
	if harness.NestedHome() {
		if directory := harnessinstall.MiseDataDirectory(host, account); directory != "" {
			settings["MISE_DATA_DIR"] = directory
		}
	}
	if shared, _ := core.LookupEnvironmentForTarget(environment, "MISE_SHARED_INSTALL_DIRS", host); shared == "" {
		if installs := harnessinstall.ContainerMiseInstalls(account, containerHome); installs != "" {
			settings["MISE_SHARED_INSTALL_DIRS"] = installs
		}
	}
	return settings
}

// launchEnvironment is the environment a launch starts from: the login
// environment with the overrides on Unix, and the account's environment on
// Windows, which has no login shell. The caller applies overrides on Windows.
func launchEnvironment(ctx context.Context, overrides map[string]string) (map[string]string, error) {
	if runtime.GOOS != "windows" {
		return loginEnvironmentWith(ctx, overrides)
	}
	account, err := resolveLoginEnvironment(ctx)
	if err != nil {
		return nil, err
	}
	environment := map[string]string{}
	applyEnvOverrides(environment, account)
	return environment, nil
}

// resolveRelativePathEntries joins every relative PATH entry onto cwd, as
// Rust's split_paths and join_paths do with Path::join. Windows ignores empty
// PATH entries, so they must not expose cwd.
func resolveRelativePathEntries(path string, cwd string) (string, error) {
	var entries []string
	for _, entry := range core.SplitPathListForTarget(path, core.ThisMachineOS()) {
		if runtime.GOOS == "windows" && entry == "" {
			continue
		}
		if !filepath.IsAbs(entry) {
			entry = core.Join(cwd, entry)
		}
		entries = append(entries, entry)
	}
	return core.JoinPathListForTarget(entries, core.ThisMachineOS())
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
		applyEnvOverrides(launch.environment, map[string]string{launcher.name: launcher.path})
		applyEnvOverrides(launch.Spec.Environment, map[string]string{launcher.name: launcher.path})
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
	if runtime.GOOS == "windows" {
		root, _ = core.LookupEnvironment(environment, "APPDATA")
		if !filepath.IsAbs(root) {
			slog.Warn("no absolute APPDATA for shared mbx configuration; mbx uses its own defaults")
			return nil
		}
	} else if root == "" {
		home, ok := core.LookupEnvironment(environment, "HOME")
		if !ok {
			return errors.New("mbx configuration needs HOME")
		}
		root = filepath.Join(core.LocalDirectory(home), ".config")
	} else {
		root = core.LocalDirectory(root)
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
	if runtime.GOOS == "windows" {
		// A directory junction follows atomic replacements of config.toml
		// without the privilege needed for a file symlink. Never replace a
		// Windows account's existing mbx directory.
		if err := linkConfigurationDirectory(sourceDirectory, directory); err != nil {
			slog.Warn("shared mbx configuration is unavailable; retaining the account configuration", "configuration", directory, "error", err)
		}
		return nil
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return fmt.Errorf("create mbx configuration lookup directory: %w", err)
	}
	if err := linkConfiguration(source, destination); err != nil {
		return fmt.Errorf("link shared mbx configuration: %w", err)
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
		return "", fmt.Errorf("runtime command %s is not executable on the selected PATH", command)
	}
	return found, nil
}

// primarySupervisorSpec: only a supported primary may enforce the
// repository's review gate.
func primarySupervisorSpec(config *core.WorkerLaunchConfig) AcpSupervisorSpec {
	spec := AcpSupervisorSpecFrom(config)
	removeEnvKey(spec.Environment, "MJ_REVIEW_GATE")
	if config.ReviewGate() {
		spec.ExcludedEnvironment = slices.DeleteFunc(spec.ExcludedEnvironment, func(name string) bool { return envKeyMatches(name, "MJ_REVIEW_GATE") })
		applyEnvOverrides(spec.Environment, map[string]string{"MJ_REVIEW_GATE": "1"})
	} else if !slices.ContainsFunc(spec.ExcludedEnvironment, func(name string) bool { return envKeyMatches(name, "MJ_REVIEW_GATE") }) {
		spec.ExcludedEnvironment = append(spec.ExcludedEnvironment, "MJ_REVIEW_GATE")
	}
	return spec
}

// reviewRepository is a repository whose review a launch prepares.
type reviewRepository struct {
	// name is what a message calls it, or empty for a directory that is in no
	// repository.
	name string
	// unreadable is why Git could not tell whether name is in a repository.
	unreadable error
}

// prepareReviewGate records each repository's session start, so that its first
// review covers the commits made after it, and installs the before-push hook.
// It returns notices for the user.
//
// The repositories are looked up at the same time, by reads that hold nothing.
// They are written to in turn, because they can share what is written:
// linked worktrees have one ref store and one hooks directory, and
// core.hooksPath can give any repositories the same one. Each has a step of
// its own, so a slow one does not use up the time of the next. One that does
// not answer stops the launch and is named; its write may still be running, so
// no other may start.
func prepareReviewGate(
	ctx context.Context,
	root string,
	launch *core.WorkerLaunchConfig,
	status *async.WatchCell[preparationSnapshot],
	reads harnessPreparationReads,
) ([]l10n.Message, error) {
	if !launch.PreparesReview() {
		return nil, nil
	}
	if !launch.ReviewTools() {
		return []l10n.Message{l10n.Msg("Before-push review is not available for %s; this session runs without review.", launch.Harness.DisplayName())}, nil
	}
	stalled := func(stuckAt string, err error) error {
		return fmt.Errorf("%s did not respond, so before-push review cannot be prepared there: %w. Make sure the file system responds, or use a workspace without that directory, then try again", stuckAt, err)
	}
	budget, err := preparationStep(ctx, root, status, "review-gate-repositories", reads.workspaceTimeout)
	if err != nil {
		return nil, err
	}
	directories := append([]string{launch.Cwd}, reviewerWorkspaceDirectories(launch)...)
	found, stuckAt, err := allAnswered(readDirectories(ctx, &budget, directories, func(ctx context.Context, directory string, _ func(string)) (reviewRepository, error) {
		toplevel, _, err := workerreview.RepositoryRoot(reads.git(ctx), directory)
		if ctx.Err() != nil {
			return reviewRepository{}, ctx.Err()
		}
		if err != nil {
			return reviewRepository{name: directory, unreadable: err}, nil
		}
		return reviewRepository{name: toplevel}, nil
	}))
	if stuckAt != "" {
		return nil, stalled(stuckAt, err)
	}
	if err != nil {
		return nil, err
	}
	var notices []l10n.Message
	var prepared []string
	for _, repository := range found {
		if repository.name == "" || slices.ContainsFunc(prepared, func(name string) bool { return workerRuntimePathEqual(name, repository.name) }) {
			continue
		}
		prepared = append(prepared, repository.name)
		var refused *l10n.Message
		if repository.unreadable != nil {
			// The session can be used without the gate.
			words := l10n.Msg("%s", repository.unreadable.Error())
			refused = &words
		} else {
			budget, err := preparationStep(ctx, root, status, "review-gate", reads.workspaceTimeout)
			if err != nil {
				return nil, err
			}
			session := launch.SessionID
			refused, err = boundedBlockingPreparationStep(ctx, &budget, func(ctx context.Context) (*l10n.Message, error) {
				return prepareRepositoryReview(ctx, reads.git(ctx), repository.name, session)
			})
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, stalled(repository.name, err)
			}
			if err != nil {
				return nil, err
			}
		}
		if refused != nil {
			notices = append(notices, l10n.Msg("Before-push review in %s: %s; the gate is not installed.", repository.name, *refused))
		}
	}
	return notices, nil
}

// prepareRepositoryReview records repository's session start and installs the
// push hook. It returns why the hook is not installed, or nil.
func prepareRepositoryReview(ctx context.Context, git checkpoint.GitCommandRunner, repository, session string) (*l10n.Message, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if _, err := workerreview.EnsureSessionStartHead(git, repository, session); err != nil {
		return nil, fmt.Errorf("record where the session starts in %s: %w", repository, err)
	}
	var reason l10n.Message
	installed, err := workerreview.InstallPrePushHook(git, repository)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		reason = l10n.Msg("%s", err.Error())
		return &reason, nil
	}
	switch installed := installed.(type) {
	case workerreview.HookInstallRefusedExistingBackup:
		reason = l10n.Msg("%s already exists", installed.Path)
	case workerreview.HookInstallRefusedWorkTreeHooksDirectory:
		reason = l10n.Msg("%s is inside the work tree and is not ignored", installed.Path)
	case workerreview.HookInstallInstalled, workerreview.HookInstallRewritten:
		return nil, nil
	}
	return &reason, nil
}
