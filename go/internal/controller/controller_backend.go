// Port of mj-controller/src/controller/backend.rs.

// Backend target, locator, and capacity conversion for provisioned sessions.

package controller

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// SessionTerminalProcess is the process that gives a person an interactive
// login shell in the session's working directory at its target, ready to be
// started on a pseudo-terminal. An SSH target's process runs as one session
// on the shared connection, which executor opens when it is not up; nothing
// here reads the process's output, so the session carries no start marker.
func (c *Controller) SessionTerminalProcess(sessionID string, executor core.CommandExecutor) (*exec.Cmd, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session is missing")
	}
	if session.Target == nil {
		return nil, errors.New("target is still starting")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return nil, err
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, &backend)
	if err != nil {
		return nil, err
	}
	command, err := core.LocatorTerminalCommand(&backend, sessionID, launch.Cwd)
	if err != nil {
		return nil, err
	}
	var walk core.SshWalk
	leased, err := command.OpenSSHSessionWithoutMarker(executor, &walk)
	if err != nil {
		return nil, err
	}
	process := buildStdCommand(leased.Command())
	// The agent the person's own login session is using, as every other ssh
	// child of the daemon gets.
	if socket, ok := core.SSHChildSocket(leased.Command()); ok {
		if process.Env == nil {
			process.Env = os.Environ()
		}
		process.Env = append(process.Env, "SSH_AUTH_SOCK="+socket)
	}
	return process, nil
}

// Inspect the actual execution checkout in a background worker.
func (c *Controller) SessionWorkingContext(sessionID string, executor core.CommandExecutor) (string, string, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return "", "", errors.New("session is missing")
	}
	if session.Target == nil {
		return "", "", errors.New("target is still starting")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return "", "", err
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, &backend)
	if err != nil {
		return "", "", err
	}
	if session.Project != nil && session.Project.PrimaryIsPlainDirectory() {
		return launch.Cwd, "not a git checkout", nil
	}
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&backend,
		sessionID,
		[]string{"git", "-C", launch.Cwd, "rev-parse", "--abbrev-ref", "HEAD"},
		"read current session branch",
	)
	if err != nil {
		return "", "", err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return "", "", err
	}
	var branch string
	if output.Status == 0 {
		text, err := stringFromUTF8(output.Stdout)
		if err != nil {
			return "", "", fmt.Errorf("decode session branch: %w", err)
		}
		if strings.TrimSpace(text) == "HEAD" {
			branch = "detached HEAD"
		} else {
			branch = strings.TrimSpace(text)
		}
	} else {
		stderr := core.LossyUTF8(output.Stderr)
		if strings.Contains(stderr, "not a git repository") {
			// An older or untracked session can still be a plain folder.
			// Say so briefly rather than echoing multi-line git stderr,
			// which wraps the banner.
			branch = "not a git checkout"
		} else {
			first, _, _ := strings.Cut(stderr, "\n")
			branch = "unavailable: " + strings.TrimSpace(first)
		}
	}
	return launch.Cwd, branch, nil
}

// The session checkout's branch, distance from upstream, and changed
// files, read with the target's own `git`. Builds on
// [`Self::session_working_context`], so it works wherever that does: a
// local checkout, a container, or an SSH host.
func (c *Controller) SessionGitStatus(sessionID string, executor core.CommandExecutor) (core.SessionGitStatus, error) {
	cwd, branch, err := c.SessionWorkingContext(sessionID, executor)
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	if strings.HasPrefix(branch, "not a git") || strings.HasPrefix(branch, "unavailable") {
		return core.ParseGitStatus(cwd, branch, nil, "", ""), nil
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.SessionGitStatus{}, errors.New("session is missing")
	}
	if session.Target == nil {
		return core.SessionGitStatus{}, errors.New("target is still starting")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	run := func(args []string, purpose string) (*string, error) {
		command := append([]string{"git", "-C", cwd}, args...)
		spec, err := core.CommandOnLocator(core.SshTrafficClassControl, &backend, sessionID, command, purpose)
		if err != nil {
			return nil, err
		}
		output, err := executor.Execute(&spec)
		if err != nil {
			return nil, err
		}
		if output.Status != 0 {
			return nil, nil
		}
		text := core.LossyUTF8(output.Stdout)
		return &text, nil
	}
	// No upstream is an ordinary state, so a failing count is `None`
	// rather than an error.
	aheadBehind, err := run([]string{"rev-list", "--left-right", "--count", "@{upstream}...HEAD"}, "count commits against upstream")
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	// A repository with no commit yet has no HEAD to diff against.
	numstat, err := run(core.NumstatArgs[:], "count changed lines")
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	porcelain, err := run(core.StatusArgs[:], "list changed files")
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	return core.ParseGitStatus(cwd, branch, aheadBehind, stringOrEmpty(numstat), stringOrEmpty(porcelain)), nil
}

func (c *Controller) ReconnectCommand(sessionID string) (core.CommandSpec, error) {
	return workerlaunch.ReconnectCommand(&c.Config, &c.State, sessionID)
}

func (c *Controller) DeploymentCapacityTargets() []core.DeploymentCapacityTarget {
	return targets.DeploymentCapacityTargets(&c.Config, &c.State, buildcache.LocalStoragePaths)
}

func templateSSH(template core.TargetTemplate) core.SshConnection {
	return targets.TemplateSSH(template)
}

func sshTargetsEqual(left, right core.SshTarget) bool { return targets.SSHTargetsEqual(left, right) }

// The full check behind the Targets pane's Test action.
func (c *Controller) TestTarget(targetID string, executor core.CommandExecutor) error {
	template, err := c.configuredTarget(targetID)
	if err != nil {
		return err
	}
	_, _, err = verifyTarget(template, executor, targetCheckBeforeLaunch)
	return err
}

// The check a session wizard runs before it offers a target: the same
// one a launch runs, worded for a launch that has not happened yet.
func (c *Controller) CheckTargetReadiness(targetID string, executor core.CommandExecutor) error {
	template, err := c.configuredTarget(targetID)
	if err != nil {
		return err
	}
	_, _, err = preflightTarget(template, executor, targetCheckBeforeLaunch)
	return err
}

func (c *Controller) configuredTarget(targetID string) (core.TargetTemplate, error) {
	template, ok := c.Config.Targets[targetID]
	if !ok {
		return nil, fmt.Errorf("unknown target template %s", core.RustDebugString(targetID))
	}
	return template, nil
}

// When a target is checked, which decides how its refusal ends.
type targetCheck int

const (
	// Before anything is launched: the session wizard's target row, the
	// Targets pane.
	targetCheckBeforeLaunch targetCheck = iota
	// Inside a launch, resume, or move, whose failure the launch-failure
	// dialog reports with its Retry launch button.
	targetCheckLaunch
)

// The clause that points at the failure dialog's Retry launch. Before a
// launch there is no such dialog to point at (launch finding R6-3).
func (t targetCheck) thenRetry() string {
	switch t {
	case targetCheckBeforeLaunch:
		return ""
	default:
		return ", then Retry launch"
	}
}

// Check a target before a launch, resume, or move uses it.
//
// An SSH host's Podman or Docker runtime is verified by first-run setup, `mj doctor`,
// and the Targets pane's Test action; here it is assumed to still be as
// they left it, and only the host's reachability is checked. That probe
// joins an open shared connection, so it usually costs one SSH channel.
func preflightTarget(template core.TargetTemplate, executor core.CommandExecutor, check targetCheck) (targets.CgroupCapabilities, bool, error) {
	switch template := template.(type) {
	case core.TargetTemplateSshBare, core.TargetTemplateSshPodman, core.TargetTemplateSshDocker:
		ssh := templateSSH(template)
		target := core.SshTargetFromSshConnection(&ssh)
		return targets.CgroupCapabilities{}, false, verifySSHConnectivity(&target, executor)
	default:
		return verifyTarget(template, executor, check)
	}
}

// [`preflight_target`] for a launch that is about to create `target`.
//
// An SSH Podman host that will be asked which limits its engine can enforce
// answers that in the same SSH command as the reachability check, so the
// launch pays one round trip for both.
func preflightLaunchTarget(template core.TargetTemplate, target *core.TargetsTargetTemplate, executor core.CommandExecutor) (targets.CgroupCapabilities, bool, error) {
	if podman, ok := template.(core.TargetTemplateSshPodman); ok && targets.CgroupLimitAnyRequestedBy(target) {
		target := core.SshTargetFromSshConnection(&podman.SSH)
		capabilities, err := targets.VerifySSHPodmanLaunch(&target, executor)
		if err != nil {
			return targets.CgroupCapabilities{}, false, err
		}
		return capabilities, true, nil
	}
	return preflightTarget(template, executor, targetCheckLaunch)
}

// IsMissingCommand is `mj_targets::command_checks::is_missing_command`,
// re-exported by this module in Rust; Go callers use the targets package.

// Check that a target's host and runtime can run sessions.
func verifyTarget(template core.TargetTemplate, executor core.CommandExecutor, check targetCheck) (targets.CgroupCapabilities, bool, error) {
	thenRetry := check.thenRetry()
	capabilities := func(preflight targets.ContainerPreflight, showWarnings bool) (targets.CgroupCapabilities, bool, error) {
		if showWarnings {
			for _, warning := range preflight.Warnings {
				executor.NotifyNotice(warning.Notice())
			}
		}
		return preflight.Cgroups, true, nil
	}
	none := func(err error) (targets.CgroupCapabilities, bool, error) {
		return targets.CgroupCapabilities{}, false, err
	}
	switch template := template.(type) {
	case core.TargetTemplateLocalPodman:
		preflight, err := targets.VerifyLocalPodman(executor)
		if err != nil {
			return none(fmt.Errorf("local Podman is not ready. Fix the problem below%s: %v", thenRetry, err))
		}
		// A launch reports the limits it actually drops.
		return capabilities(preflight, check == targetCheckBeforeLaunch)
	case core.TargetTemplateLocalDocker:
		preflight, err := targets.VerifyLocalDocker(executor)
		if err != nil {
			var problem targets.DockerUnavailable
			if errors.As(err, &problem) {
				// Leads with the sentence the launch options use, so a
				// missing Docker reads "not installed" in the wizard's
				// row too (launch finding R5-3).
				remedy := problem.LaunchRemedy()
				if check == targetCheckBeforeLaunch {
					remedy = problem.Remedy()
				}
				return none(fmt.Errorf("%s %s", problem.Error(), remedy))
			}
			return none(fmt.Errorf("local Docker is not ready. Start Docker or fix the problem below%s: %v", thenRetry, err))
		}
		return capabilities(preflight, check == targetCheckBeforeLaunch)
	case core.TargetTemplateSshPodman:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		preflight, err := targets.VerifySSHPodman(&ssh, executor)
		if err != nil {
			return none(fmt.Errorf("remote Podman is not ready on %s. Fix the problem below%s: %v", ssh.Destination, thenRetry, err))
		}
		return capabilities(preflight, true)
	case core.TargetTemplateSshDocker:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		preflight, err := targets.VerifySSHDocker(&ssh, executor)
		if err != nil {
			return none(fmt.Errorf("remote Docker preflight failed for %s. Fix the problem below%s: %v", ssh.Destination, thenRetry, err))
		}
		return capabilities(preflight, true)
	case core.TargetTemplateAppleContainer:
		if _, err := targets.EnsureAppleContainerRuntime(nil, executor); err != nil {
			return none(fmt.Errorf("Apple container is not ready%s. Fix the problem below: %v", thenRetry, err))
		}
		return none(nil)
	case core.TargetTemplateSshAppleContainer:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		err := core.ValidateSSH(&ssh)
		if err == nil {
			err = verifySSHConnectivity(&ssh, executor)
		}
		if err == nil {
			_, err = targets.EnsureAppleContainerRuntime(&ssh, executor)
		}
		if err != nil {
			return none(fmt.Errorf("remote Apple container preflight failed for %s. Fix the problem below%s: %v", ssh.Destination, thenRetry, err))
		}
		return none(nil)
	case core.TargetTemplateSshNitro:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		// The engine is the worker binary itself, so it is installed
		// before the first command that needs it.
		err := workerstaging.EnsureMicrovmEngine(&ssh, executor)
		if err == nil {
			_, err = targets.VerifySSHNitro(&ssh, executor)
		}
		if err != nil {
			return none(fmt.Errorf("Nitro sandbox host preflight failed for %s. Fix the problem below%s: %v", ssh.Destination, thenRetry, err))
		}
		return none(nil)
	case core.TargetTemplateSshBare:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		return none(verifySSHConnectivity(&ssh, executor))
	case core.TargetTemplateAwsEc2:
		return none(errors.New(core.LegacyEC2TargetNotice))
	case core.TargetTemplateLocalBare:
		return none(nil)
	}
	panic(fmt.Sprintf("unknown target template %T", template))
}

func verifySSHConnectivity(ssh *core.SshTarget, executor core.CommandExecutor) error {
	probe := core.SSHConnectivityProbe(ssh)
	output, err := executor.Execute(&probe)
	if err != nil {
		return err
	}
	return core.EnsureSSHConnectivity(ssh, &output)
}

func backendSessionBundle(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (core.ProjectBundleSpec, error) {
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return core.ProjectBundleSpec{}, errors.New("session bundle is missing")
	}
	var sources *map[string]core.NetworkGitSource
	if session.Project != nil {
		sources = &session.Project.NetworkSources
	}
	return backendBundleWithSources(bundle, sources, executor)
}

func applySessionHistoryCutoff(session *core.SessionRecord, config *core.Config, spec *core.ProjectBundleSpec) error {
	cutoff, ok, err := sessionHistoryCutoff(session)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	checkout := session.Checkout
	destination, err := sessionCheckoutDestination(session, config, checkout.RepositoryID)
	if err != nil {
		return err
	}
	for i := range spec.Repositories {
		if spec.Repositories[i].Destination == destination {
			spec.Repositories[i].HistoryCutoff = &cutoff
			return nil
		}
	}
	return errors.New("cutoff repository is missing from the workspace bundle")
}

func sessionCheckoutDestination(session *core.SessionRecord, config *core.Config, repositoryID string) (string, error) {
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return "", errors.New("session bundle is missing")
	}
	for i := range bundle.Repositories {
		if bundle.Repositories[i].ID == repositoryID {
			return bundle.Repositories[i].Destination, nil
		}
	}
	return "", errors.New("checkout repository is no longer in the configured bundle")
}

// The history a session created with `no_later_history` starts with: its
// exact checkout and the launch base, which must then be a commit ID.
func sessionHistoryCutoff(session *core.SessionRecord) (core.HistoryCutoff, bool, error) {
	checkout := session.Checkout
	if checkout == nil || !checkout.NoLaterHistory {
		return core.HistoryCutoff{}, false, nil
	}
	cutoff := core.HistoryCutoff{Head: checkout.Commit}
	if session.LaunchBase != nil && *session.LaunchBase != checkout.Commit {
		base := *session.LaunchBase
		cutoff.Base = &base
	}
	if err := cutoff.Validate(); err != nil {
		return core.HistoryCutoff{}, false, err
	}
	return cutoff, true, nil
}

func backendBundleWithSources(bundle *core.ProjectBundle, sources *map[string]core.NetworkGitSource, executor core.CommandExecutor) (core.ProjectBundleSpec, error) {
	primary := bundle.Primary()
	if primary == nil {
		return core.ProjectBundleSpec{}, errors.New("bundle primary is missing")
	}
	repositories := make([]core.RepositorySpec, 0, len(bundle.Repositories))
	for i := range bundle.Repositories {
		repository := &bundle.Repositories[i]
		var source core.NetworkGitSource
		known := false
		if sources != nil {
			source, known = (*sources)[repository.ID]
		}
		if !known {
			resolved, err := core.ResolveRepository(repository, executor)
			if err != nil {
				return core.ProjectBundleSpec{}, fmt.Errorf("repository %s: %w", core.RustDebugString(repository.ID), err)
			}
			source = resolved
		}
		fetchURL := source.FetchURL
		repositories = append(repositories, core.RepositorySpec{
			URL:         &fetchURL,
			PushURLs:    source.PushURLs,
			Destination: repository.Destination,
			GitRef:      nil,
			Reference:   nil,
		})
	}
	return core.ProjectBundleSpec{Primary: primary.Destination, Repositories: repositories}, nil
}

// Per-session credential policy applied while creating a container.
//
// Rust derives: Debug, Clone, Copy, Default
type containerOverrides struct {
	NoGithubCredentials bool
}

// Rust: `ContainerOverrides::for_session`.
func containerOverridesForSession(session *core.SessionRecord) containerOverrides {
	return containerOverrides{NoGithubCredentials: session.NoGithubCredentials}
}

// Resolve the project assignment before preflight, creation, or recreation.
// A target without project images does not require an additional host probe.
func SessionTarget(config *core.Config, bundleID string, targetID string, executor core.CommandExecutor) (core.TargetTemplate, error) {
	template, ok := config.Targets[targetID]
	if !ok {
		return nil, errors.New("session target configuration is missing")
	}
	if template.Container() == nil || len(config.Images.Bundles[bundleID]) == 0 {
		return template, nil
	}
	platform, err := targets.SessionImagePlatform(template, executor)
	if err != nil {
		return nil, err
	}
	return config.SessionTarget(&bundleID, targetID, platform)
}

func backendTarget(template core.TargetTemplate, allocation core.SessionResourceAllocation, overrides containerOverrides) (core.TargetsTargetTemplate, error) {
	switch template := template.(type) {
	case core.TargetTemplateLocalBare:
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}, nil
	case core.TargetTemplateLocalPodman:
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		backend.WorkspaceStorage = core.TargetsPodmanWorkspaceStorageFromPodmanWorkspaceStorage(template.ContainerTemplate.WorkspaceStorage)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalPodman, Container: &backend}, nil
	case core.TargetTemplateLocalDocker:
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalDocker, Container: &backend}, nil
	case core.TargetTemplateAppleContainer:
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateAppleContainer, Container: &backend}, nil
	case core.TargetTemplateSshAppleContainer:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshAppleContainer, SSH: &ssh, Container: &backend}, nil
	case core.TargetTemplateAwsEc2:
		return core.TargetsTargetTemplate{}, errors.New(core.LegacyEC2TargetNotice)
	case core.TargetTemplateSshBare:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		return core.TargetsTargetTemplate{
			Kind:            core.TargetsTargetTemplateSshBare,
			SSH:             &ssh,
			WorkspacePrefix: template.WorkspacePrefix,
		}, nil
	case core.TargetTemplateSshPodman:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		backend.WorkspaceStorage = core.TargetsPodmanWorkspaceStorageFromPodmanWorkspaceStorage(template.ContainerTemplate.WorkspaceStorage)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshPodman, SSH: &ssh, Container: &backend}, nil
	case core.TargetTemplateSshDocker:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshDocker, SSH: &ssh, Container: &backend}, nil
	case core.TargetTemplateSshNitro:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		backend := backendContainer(&template.ContainerTemplate, allocation, overrides)
		return core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshNitro, SSH: &ssh, Container: &backend}, nil
	}
	panic(fmt.Sprintf("unknown target template %T", template))
}

func configureGithubTokenEnvironment(target *core.TargetsTargetTemplate) bool {
	switch target.Kind {
	case core.TargetsTargetTemplateLocalBare, core.TargetsTargetTemplateSshBare:
		return false
	case core.TargetsTargetTemplateLocalPodman, core.TargetsTargetTemplateLocalDocker,
		core.TargetsTargetTemplateAppleContainer, core.TargetsTargetTemplateSshPodman,
		core.TargetsTargetTemplateSshDocker, core.TargetsTargetTemplateSshAppleContainer,
		core.TargetsTargetTemplateSshNitro:
	}
	container := target.Container
	container.ExtraRunArgs = append(container.ExtraRunArgs, "--env", "GH_TOKEN")
	return true
}

func useGithubHTTPSURLs(bundle *core.ProjectBundleSpec) {
	rewrite := func(source *string) {
		if github := mjimport.GithubRepositoryFromOrigin(*source); github != nil {
			*source = fmt.Sprintf("https://github.com/%s/%s.git", github.Owner, github.Repository)
		}
	}
	for i := range bundle.Repositories {
		repository := &bundle.Repositories[i]
		if repository.URL != nil {
			rewrite(repository.URL)
		}
		for j := range repository.PushURLs {
			rewrite(&repository.PushURLs[j])
		}
	}
}

// The container engine's `--env` arguments for the template's environment.
//
// Only literal entries become arguments. A value that comes from a reference
// (`from_env`, `from_secret`) would be recorded by the engine in the
// container's configuration, where `inspect` and a later upgrade can read it
// and a rotated secret could never replace it. Referenced values reach the
// worker, the harness, and its shells through the session's `0600`
// `launch.json` instead (see `TargetRuntimeSettings::launch_environment`).
func containerEnvironment(container *core.ContainerTemplate, overrides containerOverrides) []string {
	environment := map[string]string{}
	for key, value := range container.Environment.Sources() {
		if literal, ok := value.(core.EnvironmentValueLiteral); ok {
			environment[key] = literal.Value
		}
	}
	if overrides.NoGithubCredentials {
		core.RemoveGithubAuthenticationEnvironment(environment)
	}
	arguments := []string{}
	for _, key := range sortedKeys(environment) {
		arguments = append(arguments, "--env", key+"="+environment[key])
	}
	return arguments
}

func backendContainer(container *core.ContainerTemplate, allocation core.SessionResourceAllocation, overrides containerOverrides) core.TargetsContainerTemplate {
	extraRunArgs := []string{}
	if container.Platform != nil {
		extraRunArgs = append(extraRunArgs, "--platform="+*container.Platform)
	}
	var cpus, memory *string
	if sized, ok := allocation.(core.SessionResourceAllocationContainer); ok {
		cpusText := fmt.Sprint(sized.Cpus)
		memoryText := fmt.Sprint(sized.MemoryBytes)
		cpus, memory = &cpusText, &memoryText
	} else {
		cpus, memory = container.CPUs, container.Memory
	}
	if cpus != nil {
		extraRunArgs = append(extraRunArgs, "--cpus="+*cpus)
	}
	if memory != nil {
		extraRunArgs = append(extraRunArgs, "--memory="+*memory)
	}
	extraRunArgs = append(extraRunArgs, containerEnvironment(container, overrides)...)
	return core.TargetsContainerTemplate{
		Image:            container.Image,
		Gpus:             container.Gpus,
		ShmSize:          container.ShmSize,
		PullPolicy:       container.PullPolicy,
		ExtraRunArgs:     extraRunArgs,
		WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStorageContainerLayer},
		BuildCache:       container.BuildCache,
	}
}

// How long a freshly launched EC2 instance may take to accept SSH.
const awsSSHReadyTimeout time.Duration = 300 * time.Second

const awsSSHReadyRetryDelay time.Duration = 3 * time.Second

// Poll a remote host until it accepts SSH, or until the deadline passes.
//
// `now` and `sleep` are injected so tests can drive the deadline without
// waiting in real time.
func waitForSSHReady(executor core.CommandExecutor, probe *core.CommandSpec, timeout time.Duration, now func() time.Time, sleep func(time.Duration)) error {
	started := now()
	for {
		if executor.CancellationRequested() {
			return errors.New("cancelled while waiting for SSH on the new instance")
		}
		var failure string
		output, err := executor.Execute(probe)
		if err == nil {
			if output.Status == 0 {
				return nil
			}
			failure = strings.TrimSpace(core.LossyUTF8(output.Stderr))
		} else {
			failure = err.Error()
		}
		if now().Sub(started) >= timeout {
			if failure == "" {
				failure = "the SSH probe reported no error output"
			}
			return fmt.Errorf("%s timed out after %ds: %s", probe.Purpose, int64(timeout/time.Second), failure)
		}
		sleep(awsSSHReadyRetryDelay)
	}
}

// Wait for a newly provisioned EC2 host using the same readiness policy as
// session-owned instances. Call from supervised blocking work.
func WaitForEC2SSH(executor core.CommandExecutor, ssh *core.SshTarget) error {
	probe := core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"true"}).
		WithPurpose("wait for EC2 SSH availability").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageBooting})
	return waitForSSHReady(executor, &probe, awsSSHReadyTimeout, time.Now, time.Sleep)
}

// Wait until a rebooting EC2 host answers SSH from a boot other than
// `previous_boot_id`, so an answer from the old boot, just before it goes
// down, cannot pass for the new one. Call from supervised blocking work.
func WaitForEC2Reboot(executor core.CommandExecutor, ssh *core.SshTarget, previousBootID string) error {
	probe := core.SSHCommand(core.SshTrafficClassControl, ssh, []string{
		"sh",
		"-c",
		"test \"$(cat /proc/sys/kernel/random/boot_id)\" != \"$1\"",
		"sh",
		previousBootID,
	}).
		WithPurpose("wait for the EC2 host to come back from its reboot").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageBooting})
	return waitForSSHReady(executor, &probe, awsSSHReadyTimeout, time.Now, time.Sleep)
}

func locatorAfterProvisionNamed(canonical core.TargetTemplate, backend *core.TargetsTargetTemplate, sessionID string, firstOutput *core.CommandOutput, executor core.CommandExecutor, name string) (core.TargetLocator, error) {
	generated := name
	switch canonical := canonical.(type) {
	case core.TargetTemplateLocalBare:
		return core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(sessionID)}, nil
	case core.TargetTemplateLocalPodman:
		if backend.Kind != core.TargetsTargetTemplateLocalPodman {
			return nil, errors.New("session locator/template mismatch")
		}
		storage, err := core.PodmanWorkspaceLocatorNamed(backend.Container, name)
		if err != nil {
			return nil, err
		}
		return core.TargetLocatorLocalPodman{
			BorrowedFrom:     nil,
			ContainerID:      generated,
			WorkspaceStorage: core.PodmanWorkspaceLocatorFromTargetsPodmanWorkspaceLocator(storage),
		}, nil
	case core.TargetTemplateLocalDocker:
		return core.TargetLocatorLocalDocker{BorrowedFrom: nil, ContainerID: generated}, nil
	case core.TargetTemplateAppleContainer:
		return core.TargetLocatorAppleContainer{BorrowedFrom: nil, ContainerID: generated}, nil
	case core.TargetTemplateSshBare:
		workspace, err := core.WorkspaceFor(backend, sessionID)
		if err != nil {
			return nil, err
		}
		return core.TargetLocatorSshBare{Host: canonical.SSH.Host, Workspace: workspace, WorkerID: nil}, nil
	case core.TargetTemplateSshPodman:
		if backend.Kind != core.TargetsTargetTemplateSshPodman {
			return nil, errors.New("session locator/template mismatch")
		}
		storage, err := core.PodmanWorkspaceLocatorNamed(backend.Container, name)
		if err != nil {
			return nil, err
		}
		return core.TargetLocatorSshPodman{
			BorrowedFrom:     nil,
			Host:             canonical.SSH.Host,
			ContainerID:      generated,
			WorkspaceStorage: core.PodmanWorkspaceLocatorFromTargetsPodmanWorkspaceLocator(storage),
		}, nil
	case core.TargetTemplateSshDocker:
		return core.TargetLocatorSshDocker{BorrowedFrom: nil, Host: canonical.SSH.Host, ContainerID: generated}, nil
	case core.TargetTemplateSshAppleContainer:
		return core.TargetLocatorSshAppleContainer{BorrowedFrom: nil, Host: canonical.SSH.Host, ContainerID: generated}, nil
	case core.TargetTemplateSshNitro:
		return core.TargetLocatorSshNitro{BorrowedFrom: nil, Host: canonical.SSH.Host, ContainerID: generated}, nil
	case core.TargetTemplateAwsEc2:
		return nil, errors.New(core.LegacyEC2TargetNotice)
	}
	panic(fmt.Sprintf("unknown target template %T", canonical))
}

// stringFromUTF8 is Rust's `String::from_utf8`, failing with the text of
// Rust's Utf8Error ("invalid utf-8 sequence of 1 bytes from index 3",
// "incomplete utf-8 byte sequence from index 3").
func stringFromUTF8(text []byte) (string, error) {
	index := 0
	for index < len(text) {
		first := text[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return "", fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(text) {
				return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := text[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return string(text), nil
}

// stringOrEmpty is `Option<String>::unwrap_or_default`.
func stringOrEmpty(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// sortedKeys is the keys of a BTreeMap, in its iteration order.
func sortedKeys[K ~string, V any](entries map[K]V) []K {
	keys := make([]K, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
