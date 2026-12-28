// Port of mj-targets/src/targets/provision.rs.

package targets

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProvisionPlan provisions a session's target. containerWorkspace is the
// session record's recorded container workspace. Container targets clone
// into it and mount their workspace storage there; a session that predates
// per-session workspaces records none (nil) and keeps the shared
// `/workspace`.
func ProvisionPlan(
	template *core.TargetsTargetTemplate,
	sessionID string,
	instance string,
	bundle *core.ProjectBundleSpec,
	additionalMounts []core.AdditionalMount,
	containerWorkspace *string,
) (core.CommandPlan, error) {
	name, err := core.ResourceName(sessionID)
	if err != nil {
		return core.CommandPlan{}, err
	}
	return ProvisionPlanNamed(template, sessionID, instance, bundle, additionalMounts, containerWorkspace, name, ProvisionOptions{})
}

type ProvisionOptions struct {
	MachineFingerprint string
	GithubToken        core.GithubTokenSource
	NitroMbxRemote     *NitroMbxRemote
}

// ProvisionPlanNamed builds the plan for the resource name. instance is the
// owning daemon's ownership identity, stamped on the session's container.
func ProvisionPlanNamed(
	template *core.TargetsTargetTemplate,
	sessionID string,
	instance string,
	bundle *core.ProjectBundleSpec,
	additionalMounts []core.AdditionalMount,
	containerWorkspace *string,
	name string,
	options ProvisionOptions,
) (core.CommandPlan, error) {
	githubToken := options.GithubToken
	belongs, err := core.ResourceNameBelongsTo(name, sessionID)
	if err != nil {
		return core.CommandPlan{}, err
	}
	if !belongs {
		return core.CommandPlan{}, errors.New("invalid target resource generation")
	}
	if err := bundle.Validate(); err != nil {
		return core.CommandPlan{}, err
	}
	if _, container := template.ContainerEngine(); container {
		for _, repository := range bundle.Repositories {
			if repository.URL != nil && repository.Reference == nil && core.IsHostOnlyGitSource(*repository.URL) {
				return core.CommandPlan{}, core.RefusalPreconditionf(
					"Git source %s is host-only and needs a container host with the Git cache. Choose a target that can mount the cache or configure a reachable Git source.",
					core.DisplayURL(*repository.URL))
			}
		}
	}
	workspace := core.ContainerWorkspaceRoot(containerWorkspace)
	if _, container := template.ContainerEngine(); len(additionalMounts) > 0 && !container {
		return core.CommandPlan{}, errors.New("additional mounts require a container-backed target")
	}
	var commands []core.CommandSpec
	provisioning := core.ProvisionStage{Kind: core.ProvisionStageProvisioning}
	inContainer := func(engine string) func(args []string) core.CommandSpec {
		return func(args []string) core.CommandSpec { return core.ContainerExec(engine, name, core.InEnglish(args)) }
	}
	switch template.Kind {
	case core.TargetsTargetTemplateLocalBare:
		return core.CommandPlan{}, errors.New("local bare projects must use the existing-project provisioning path")
	case core.TargetsTargetTemplateLocalPodman:
		if err := core.ValidateContainerTemplate(template.Container); err != nil {
			return core.CommandPlan{}, err
		}
		run, err := podmanContainerRunGated(template.Container, name, sessionID, instance, additionalMounts, nil, workspace,
			LaunchImageGateFor(template))
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, run)
		commands = append(commands, InstallGitPlan(ExecutionBoundaryContainer{Engine: "podman", ContainerID: name}).Commands...)
		clones, err := CloneCommands(bundle, workspace, githubToken, inContainer("podman"))
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, clones...)
	case core.TargetsTargetTemplateLocalDocker, core.TargetsTargetTemplateSshDocker,
		core.TargetsTargetTemplateAppleContainer, core.TargetsTargetTemplateSshAppleContainer:
		var ssh *core.SshTarget
		if template.Kind == core.TargetsTargetTemplateSshDocker || template.Kind == core.TargetsTargetTemplateSshAppleContainer {
			if err := core.ValidateSSH(template.SSH); err != nil {
				return core.CommandPlan{}, err
			}
			ssh = template.SSH
		}
		if err := core.ValidateContainerTemplate(template.Container); err != nil {
			return core.CommandPlan{}, err
		}
		engine, ok := template.ContainerEngine()
		if !ok {
			panic("Docker or Apple container")
		}
		var run core.CommandSpec
		var err error
		if engine == "container" {
			commands = append(commands, appleImagePrepareCommands(template.Container)...)
			run, err = containerRun(engine, template.Container, name, sessionID, instance, additionalMounts, workspace)
		} else {
			run, err = dockerContainerRun(template.Container, name, sessionID, instance, additionalMounts, workspace)
		}
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, run)
		commands = append(commands, InstallGitPlan(ExecutionBoundaryContainer{Engine: engine, ContainerID: name}).Commands...)
		if ssh != nil {
			for i, command := range commands {
				commands[i] = core.CommandOverSSH(core.SshTrafficClassBulk, command, ssh)
			}
		}
		// CloneCommands also builds nested retry reset commands through wrap,
		// so a remote host must be applied through this wrapper too.
		cloneWrap := inContainer(engine)
		if ssh != nil {
			cloneWrap = func(args []string) core.CommandSpec {
				return core.CommandOverSSH(core.SshTrafficClassBulk, inContainer(engine)(args), ssh)
			}
		}
		clones, err := CloneCommands(bundle, workspace, githubToken, cloneWrap)
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, clones...)
	case core.TargetsTargetTemplateSshBare:
		ssh := template.SSH
		if err := core.ValidateSSH(ssh); err != nil {
			return core.CommandPlan{}, err
		}
		if !core.TargetsTargetTemplateManagedCloneSupported(template) {
			return core.CommandPlan{}, errors.New("a Windows host reached over SSH cannot have a managed clone yet (#1791); " +
				"the session runs in the selected checkout")
		}
		workspace, err := core.WorkspaceFor(template, sessionID)
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"mkdir", "-p", workspace}).
			WithPurpose("create SSH session workspace").
			WithStage(provisioning).
			WithCreatesTarget())
		commands = append(commands, InstallGitPlan(ExecutionBoundarySsh{SSH: ssh}).Commands...)
		clones, err := CloneCommands(bundle, workspace, githubToken, func(args []string) core.CommandSpec {
			return core.SSHCommandOwned(core.SshTrafficClassBulk, ssh, core.InEnglish(args)).WithWritesPath(workspace)
		})
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, clones...)
	case core.TargetsTargetTemplateSshNitro:
		ssh := template.SSH
		if err := core.ValidateSSH(ssh); err != nil {
			return core.CommandPlan{}, err
		}
		if err := core.ValidateContainerTemplate(template.Container); err != nil {
			return core.CommandPlan{}, err
		}
		// The engine creates the workspace and /tmp volumes and removes them
		// again if the launch fails, so the plan is the engine's `run`
		// directly, not a shell wrapper that does that itself.
		run, err := nitroContainerRun(template.Container, name, sessionID, instance, additionalMounts, ssh, workspace, options.NitroMbxRemote)
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, run...)
		commands = append(commands, InstallGitPlan(ExecutionBoundarySshContainer{Engine: core.MicrovmEngine, SSH: ssh, ContainerID: name}).Commands...)
		clones, err := CloneCommands(bundle, workspace, githubToken, func(args []string) core.CommandSpec {
			return core.CommandOverSSH(core.SshTrafficClassBulk, core.ContainerExec(core.MicrovmEngine, name, core.InEnglish(args)), ssh)
		})
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, clones...)
	case core.TargetsTargetTemplateSshPodman:
		ssh := template.SSH
		if err := core.ValidateSSH(ssh); err != nil {
			return core.CommandPlan{}, err
		}
		if err := core.ValidateContainerTemplate(template.Container); err != nil {
			return core.CommandPlan{}, err
		}
		run, err := podmanContainerRunGated(template.Container, name, sessionID, instance, additionalMounts, ssh, workspace,
			LaunchImageGateFor(template))
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, run)
		commands = append(commands, InstallGitPlan(ExecutionBoundarySshContainer{Engine: "podman", SSH: ssh, ContainerID: name}).Commands...)
		clones, err := CloneCommands(bundle, workspace, githubToken, func(args []string) core.CommandSpec {
			return core.CommandOverSSH(core.SshTrafficClassBulk, core.ContainerExec("podman", name, core.InEnglish(args)), ssh)
		})
		if err != nil {
			return core.CommandPlan{}, err
		}
		commands = append(commands, clones...)
	default:
		return core.CommandPlan{}, fmt.Errorf("unknown target kind %s", core.RustDebugString(string(template.Kind)))
	}
	// Check the admitted machine in the same SSH invocation as creation,
	// including each retry after a Podman image miss.
	if _, container := template.ContainerEngine(); container && template.SSH != nil && !template.SSH.Os.IsWindows() && options.MachineFingerprint != "" {
		const guard = `actual=$(` + machineFingerprintScript + `)
if [ "$actual" != "machine.fingerprint=$1" ]; then
    echo "Could not confirm the SSH host selected for creation. Refresh host capacity and retry." >&2
    exit 1
fi
shift
exec "$@"`
		for i := range commands {
			if commands[i].CreatesTarget {
				args := commands[i].Args
				last := len(args) - 1
				args[last] = core.RemoteCommandLine([]string{"sh", "-c", guard, "mj-create", options.MachineFingerprint}) + " " + args[last]
				break
			}
		}
	}
	return core.CommandPlan{
		Description: "provision Mjolnir session " + sessionID,
		Commands:    commands,
	}, nil
}

// ProvisionLocalBundlePlan is an independent bundle workspace on the
// controller's host. The controller supplies the recorded worker root so
// provisioning and restoration agree.
func ProvisionLocalBundlePlan(bundle *core.ProjectBundleSpec, workerRoot string, githubToken core.GithubTokenSource) (core.CommandPlan, error) {
	if err := bundle.Validate(); err != nil {
		return core.CommandPlan{}, err
	}
	commands, err := CloneCommands(bundle, workerRoot, githubToken, func(args []string) core.CommandSpec {
		return checkoutStepOnThisMachine(core.NewCommandSpec(args[0], append([]string(nil), args[1:]...)))
	})
	if err != nil {
		return core.CommandPlan{}, err
	}
	return core.CommandPlan{Description: "provision local bundle workspace", Commands: commands}, nil
}

// checkoutStepOnThisMachine is command, a step of CloneCommands that runs on
// the controller's host, prepared for no one to answer it: Git and SSH must
// not wait on a terminal the daemon inherited (#3167). The GitHub token
// wrapper's shell passes the environment on to Git. Mjolnir names no SSH
// command: Git reads a clone's configuration in the repository the clone
// creates, and the cutoff fetch's in the one `git init` has just created, so
// a core.sshCommand read while the plan is built could not see what Git uses
// (#3139, #3168).
func checkoutStepOnThisMachine(command core.CommandSpec) core.CommandSpec {
	core.UnattendedGitEnvironment(&command)
	return command
}

// ProvisionBareProjectPlan builds the no-op infrastructure plan for an
// existing bare project. The wizard validates the project for early
// feedback; worker/ACP startup is authoritative if it changes before launch.
// Worker state is installed later under the dedicated worker and profile
// roots, not under a cloned workspace.
func ProvisionBareProjectPlan(template *core.TargetsTargetTemplate, sessionID string, projectDirectory string) (core.CommandPlan, error) {
	switch template.Kind {
	case core.TargetsTargetTemplateLocalBare:
		if err := core.ValidateLocalBareProjectPath(projectDirectory); err != nil {
			return core.CommandPlan{}, err
		}
	case core.TargetsTargetTemplateSshBare:
		if err := core.ValidateBareProjectPath(template.SSH.Os, projectDirectory); err != nil {
			return core.CommandPlan{}, err
		}
		if err := core.ValidateSSH(template.SSH); err != nil {
			return core.CommandPlan{}, err
		}
		if _, err := core.WorkspaceFor(template, sessionID); err != nil {
			return core.CommandPlan{}, err
		}
	default:
		if err := core.ValidateBareProjectPath(core.SshHostOsPosix, projectDirectory); err != nil {
			return core.CommandPlan{}, err
		}
		return core.CommandPlan{}, errors.New("raw project directories require a bare target")
	}
	return core.CommandPlan{
		Description: "provision Mjolnir session " + sessionID,
		Commands:    []core.CommandSpec{},
	}, nil
}

// SetupSmokePlan creates the short-lived local container used to verify a
// setup target.
//
// This deliberately shares the same argv construction as session targets so
// setup catches an unusable image or runtime before the first session
// exists.
func SetupSmokePlan(template *core.TargetsTargetTemplate, smokeID string) (core.CommandPlan, error) {
	name, err := core.ResourceName(smokeID)
	if err != nil {
		return core.CommandPlan{}, err
	}
	description := "smoke test Mjolnir setup target " + smokeID
	if template.Kind == core.TargetsTargetTemplateSshNitro {
		ssh := template.SSH
		if err := core.ValidateSSH(ssh); err != nil {
			return core.CommandPlan{}, err
		}
		if err := core.ValidateContainerTemplate(template.Container); err != nil {
			return core.CommandPlan{}, err
		}
		create, err := nitroContainerRun(template.Container, name, smokeID, SetupSmokeInstance, nil, ssh, core.ContainerWorkspace, nil)
		if err != nil {
			return core.CommandPlan{}, err
		}
		return core.CommandPlan{
			Description: description,
			Commands: []core.CommandSpec{
				create[0].WithPurpose("create disposable setup sandbox"),
				core.SSHEngineCommand(core.SshTrafficClassControl, ssh, core.MicrovmEngine, []string{"exec", "-i", name, "true"}).
					WithPurpose("execute setup smoke command"),
				nitroDestroyInOneCommand(ssh, name),
			},
		}, nil
	}
	var engine string
	var boundary ExecutionBoundary = ExecutionBoundaryDirect{}
	switch template.Kind {
	case core.TargetsTargetTemplateLocalPodman:
		engine = "podman"
	case core.TargetsTargetTemplateLocalDocker:
		engine = "docker"
	case core.TargetsTargetTemplateAppleContainer:
		engine = "container"
	case core.TargetsTargetTemplateSshPodman, core.TargetsTargetTemplateSshDocker, core.TargetsTargetTemplateSshAppleContainer:
		if err := core.ValidateSSH(template.SSH); err != nil {
			return core.CommandPlan{}, err
		}
		engine, _ = template.ContainerEngine()
		boundary = ExecutionBoundarySsh{SSH: template.SSH}
	default:
		return core.CommandPlan{}, errors.New("setup smoke tests require a local or SSH container target")
	}
	container := template.Container
	if err := core.ValidateContainerTemplate(container); err != nil {
		return core.CommandPlan{}, err
	}

	var run core.CommandSpec
	var locator *core.TargetsTargetLocator
	switch engine {
	case "podman":
		run, err = podmanContainerRun(container, name, smokeID, SetupSmokeInstance, nil, nil, core.ContainerWorkspace)
		if err != nil {
			return core.CommandPlan{}, err
		}
		storage, err := core.PodmanWorkspaceLocatorNamed(container, name)
		if err != nil {
			return core.CommandPlan{}, err
		}
		locator = &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name, WorkspaceStorage: storage}
	case "docker":
		run, err = dockerContainerRun(container, name, smokeID, SetupSmokeInstance, nil, core.ContainerWorkspace)
		if err != nil {
			return core.CommandPlan{}, err
		}
		locator = &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}
	default:
		run, err = containerRun(engine, container, name, smokeID, SetupSmokeInstance, nil, core.ContainerWorkspace)
		if err != nil {
			return core.CommandPlan{}, err
		}
	}
	exec := []string{engine, "exec", "-i", name, "true"}
	remove := []string{engine, "rm", "--force", name}
	var windowsRemove []core.HostStep
	if locator != nil {
		cleanup, err := RetireMoveTargetPlan(locator, smokeID)
		if err != nil {
			return core.CommandPlan{}, err
		}
		cleanupCommands, err := cleanup.CommandsWithoutStaging()
		if err != nil {
			return core.CommandPlan{}, err
		}
		script := "set -eu\n"
		for _, command := range cleanupCommands {
			script += core.JoinRemoteCommand(append([]string{command.Program}, command.Args...)) + "\n"
		}
		remove = []string{"sh", "-c", script}
		// A Windows controller runs the same cleanup steps in turn.
		for _, command := range cleanupCommands {
			steps := command.WindowsHostSteps()
			if len(steps) == 0 {
				windowsRemove = nil
				break
			}
			windowsRemove = append(windowsRemove, steps...)
		}
	}
	removal := atBoundary(core.SshTrafficClassControl, boundary, remove)
	if ssh, remote := boundary.(ExecutionBoundarySsh); remote {
		run = core.CommandOverSSH(core.SshTrafficClassControl, run, ssh.SSH)
	} else if len(windowsRemove) > 0 {
		removal = removal.WithWindowsHostSteps(windowsRemove...)
	}
	return core.CommandPlan{
		Description: description,
		Commands: []core.CommandSpec{
			run.WithPurpose("create disposable setup container"),
			atBoundary(core.SshTrafficClassControl, boundary, exec).WithPurpose("execute setup smoke command"),
			removal.WithPurpose("remove disposable setup container"),
		},
	}, nil
}

// RunSetupSmokeTest runs the disposable setup smoke test and always attempts
// container cleanup after a successful create step. For a Docker target it
// returns the attachment mode the test verified, so callers need not probe
// the Docker platform again; nil for other targets.
//
// The test runs the target's image, which the engine pulls if it is missing.
// It holds the image download lock while it runs, so it waits for a daemon
// that is downloading the same image instead of pulling it a second time at
// once (J-13).
func RunSetupSmokeTest(template *core.TargetsTargetTemplate, smokeID string, executor core.CommandExecutor) (*DockerAttachmentMode, error) {
	return WithImageReady(template, executor, func() (*DockerAttachmentMode, error) {
		switch template.Kind {
		case core.TargetsTargetTemplateLocalDocker:
			mode, err := runDockerAttachmentSmokeTest(nil, template.Container, smokeID, executor)
			if err != nil {
				return nil, err
			}
			return &mode, nil
		case core.TargetsTargetTemplateSshDocker:
			mode, err := runDockerAttachmentSmokeTest(template.SSH, template.Container, smokeID, executor)
			if err != nil {
				return nil, err
			}
			return &mode, nil
		default:
		}
		plan, err := SetupSmokePlan(template, smokeID)
		if err != nil {
			return nil, err
		}
		if err := executeChecked(executor, &plan.Commands[0]); err != nil {
			return nil, err
		}
		smokeResult := executeChecked(executor, &plan.Commands[1])
		cleanupResult := executeChecked(executor, &plan.Commands[2])
		if smokeResult != nil {
			return nil, smokeResult
		}
		if cleanupResult != nil {
			return nil, cleanupResult
		}
		return nil, nil
	})
}

const dockerOverlaySmokeProbe = "test \"$(cat /mnt/hel-overlay-smoke/original.txt)\" = lower && printf 'changed\\n' >/mnt/hel-overlay-smoke/original.txt && printf 'created\\n' >/mnt/hel-overlay-smoke/container-created.txt"

// dockerReadOnlySmokeProbe is the attachment a VM-hosted Docker daemon gets
// instead of the overlay: the container reads the host directory and cannot
// write to it.
const dockerReadOnlySmokeProbe = "test \"$(cat /mnt/hel-overlay-smoke/original.txt)\" = lower && ! printf 'created\\n' >/mnt/hel-overlay-smoke/container-created.txt 2>/dev/null"

// dockerOverlaySmokeDirectory creates the smoke test's source directory and
// returns its path. macOS temporary directories are not normally shared into
// Docker VMs. The home directory is shared by Colima's default
// configuration.
func dockerOverlaySmokeDirectory(darwin bool) (string, error) {
	parent := os.TempDir()
	if darwin {
		home, ok := core.UserHome()
		if !ok {
			return "", errors.New("locate shared home directory for Docker smoke test")
		}
		parent = home
	}
	directory, err := os.MkdirTemp(parent, ".mj-docker-overlay-smoke-*")
	if err != nil {
		return "", fmt.Errorf("create Docker OverlayFS smoke directory: %w", err)
	}
	return directory, nil
}

// dockerSmokeSource is the directory the Docker attachment smoke test
// mounts: a local temporary directory, or one on the SSH host (host set).
type dockerSmokeSource struct {
	host *core.SshTarget
	path string
}

func prepareDockerSmokeSource(ssh *core.SshTarget, darwin bool, executor core.CommandExecutor) (dockerSmokeSource, error) {
	if ssh != nil {
		template := "/tmp/mj-docker-overlay-smoke.XXXXXXXXXX"
		if darwin {
			template = `"$HOME/.mj-docker-overlay-smoke-XXXXXXXXXX"`
		}
		script := fmt.Sprintf(`set -eu
root=$(mktemp -d %s)
trap 'rm -rf -- "$root"' EXIT
printf 'lower\n' >"$root/original.txt"
chmod 777 "$root"
chmod 666 "$root/original.txt"
printf '%%s\n' "$root"
trap - EXIT`, template)
		prepare := core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"sh", "-c", script}).
			WithPurpose("create remote Docker attachment smoke source")
		output, err := executor.Execute(&prepare)
		if err != nil {
			return dockerSmokeSource{}, err
		}
		if output.Status != 0 {
			return dockerSmokeSource{}, fmt.Errorf("%s failed on %s: %s", prepare.Purpose, ssh.Destination, lossyText(output.Stderr))
		}
		decoded, err := libFromUTF8(output.Stdout)
		if err != nil {
			return dockerSmokeSource{}, fmt.Errorf("decode remote smoke directory: %w", err)
		}
		path := strings.TrimRight(decoded, "\n")
		prefix := "mj-docker-overlay-smoke."
		if darwin {
			prefix = ".mj-docker-overlay-smoke-"
		}
		valid := strings.HasPrefix(path, "/") &&
			(darwin || strings.HasPrefix(path, "/tmp/")) &&
			!strings.ContainsAny(path, "\n\r") &&
			!slices.Contains(strings.Split(path, "/"), "..") &&
			strings.HasPrefix(path[strings.LastIndex(path, "/")+1:], prefix)
		if !valid {
			return dockerSmokeSource{}, fmt.Errorf("unexpected remote smoke directory %s", core.RustDebugString(path))
		}
		return dockerSmokeSource{host: ssh, path: path}, nil
	}

	lower, err := dockerOverlaySmokeDirectory(darwin)
	if err != nil {
		return dockerSmokeSource{}, err
	}
	// Until it is handed over, the directory goes on failure, as Rust's
	// TempDir does when it is dropped.
	prepared := false
	defer func() {
		if !prepared {
			if err := os.RemoveAll(lower); err != nil {
				slog.Warn("could not remove the Docker smoke source", "path", lower, "error", err)
			}
		}
	}()
	original := filepath.Join(lower, "original.txt")
	if err := os.WriteFile(original, []byte("lower\n"), 0o666); err != nil {
		return dockerSmokeSource{}, fmt.Errorf("write Docker attachment smoke source: %w", err)
	}
	if runtime.GOOS != "windows" {
		// Test the mount independently of host and image UIDs.
		if err := os.Chmod(lower, 0o777); err != nil {
			return dockerSmokeSource{}, err
		}
		if err := os.Chmod(original, 0o666); err != nil {
			return dockerSmokeSource{}, err
		}
	}
	prepared = true
	return dockerSmokeSource{path: lower}, nil
}

func (s dockerSmokeSource) verify(executor core.CommandExecutor) error {
	if s.host == nil {
		contents, err := os.ReadFile(filepath.Join(s.path, "original.txt"))
		if err != nil {
			return fmt.Errorf("read Docker attachment smoke source after container write: %w", err)
		}
		_, statErr := os.Stat(filepath.Join(s.path, "container-created.txt"))
		if string(contents) != "lower\n" || statErr == nil {
			return errors.New("Docker attachment smoke test changed its source directory")
		}
		return nil
	}
	check := core.SSHCommand(core.SshTrafficClassControl, s.host, []string{"sh", "-c",
		`test "$(cat "$1/original.txt")" = lower && test ! -e "$1/container-created.txt"`,
		"mj-check-smoke-source", s.path}).
		WithPurpose("verify original remote attachment is unchanged")
	return executeChecked(executor, &check)
}

func (s dockerSmokeSource) remove(executor core.CommandExecutor) error {
	if s.host == nil {
		if err := os.RemoveAll(s.path); err != nil {
			return fmt.Errorf("remove Docker smoke source: %w", err)
		}
		return nil
	}
	remove := core.SSHCommand(core.SshTrafficClassControl, s.host, []string{"rm", "-rf", "--", s.path}).
		WithPurpose("remove remote Docker smoke source")
	return executeChecked(executor, &remove)
}

func runDockerAttachmentSmokeTest(ssh *core.SshTarget, container *core.TargetsContainerTemplate, smokeID string, executor core.CommandExecutor) (DockerAttachmentMode, error) {
	if ssh != nil {
		if err := core.ValidateSSH(ssh); err != nil {
			return DockerAttachmentMode{}, err
		}
	}
	if err := core.ValidateContainerTemplate(container); err != nil {
		return DockerAttachmentMode{}, err
	}
	name, err := core.ResourceName(smokeID)
	if err != nil {
		return DockerAttachmentMode{}, err
	}
	mode, darwin, err := dockerAttachmentMode(ssh, executor)
	if err != nil {
		return DockerAttachmentMode{}, err
	}
	access, probeScript, probePurpose := core.MountAccessCow, dockerOverlaySmokeProbe, "verify Docker OverlayFS copy-on-write attachment"
	if mode.ReadOnly {
		access, probeScript, probePurpose = core.MountAccessRo, dockerReadOnlySmokeProbe, "verify Docker read-only attachment"
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}
	if ssh != nil {
		clone := ssh.Clone()
		locator = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: &clone, ContainerID: name}
	}
	plan, err := ClosePlan(&locator, smokeID)
	if err != nil {
		return DockerAttachmentMode{}, err
	}
	cleanupCommands, err := plan.CommandsWithoutStaging()
	if err != nil {
		return DockerAttachmentMode{}, err
	}
	source, err := prepareDockerSmokeSource(ssh, darwin, executor)
	if err != nil {
		return DockerAttachmentMode{}, err
	}
	mount := core.AdditionalMount{Source: source.path, Destination: "/mnt/hel-overlay-smoke", Access: access}
	atHost := func(command core.CommandSpec) core.CommandSpec {
		if ssh != nil {
			return core.CommandOverSSH(core.SshTrafficClassControl, command, ssh)
		}
		return command
	}
	result := func() error {
		run, err := dockerContainerRun(container, name, smokeID, SetupSmokeInstance, []core.AdditionalMount{mount}, core.ContainerWorkspace)
		if err != nil {
			return err
		}
		create := atHost(run).WithPurpose("create disposable Docker attachment smoke container")
		if err := executeChecked(executor, &create); err != nil {
			return err
		}
		probe := atHost(core.ContainerExec("docker", name, []string{"sh", "-c", probeScript})).WithPurpose(probePurpose)
		if err := executeChecked(executor, &probe); err != nil {
			return err
		}
		return source.verify(executor)
	}()
	var cleanup error
	for i := range cleanupCommands {
		if cleanup = executeChecked(executor, &cleanupCommands[i]); cleanup != nil {
			break
		}
	}
	if cleanup == nil {
		cleanup = source.remove(executor)
	} else {
		// A surviving overlay still references its lower directory.
		cleanup = fmt.Errorf("Docker smoke cleanup failed; retained source at %s: %w", source.path, cleanup)
	}
	switch {
	case result != nil && cleanup != nil:
		return DockerAttachmentMode{}, fmt.Errorf("Docker smoke cleanup also failed: %s: %w", cleanup.Error(), result)
	case result != nil:
		return DockerAttachmentMode{}, result
	case cleanup != nil:
		return DockerAttachmentMode{}, cleanup
	}
	return mode, nil
}

func executeChecked(executor core.CommandExecutor, command *core.CommandSpec) error {
	output, err := executor.Execute(command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("%s failed with status %d: %s%s", command.Purpose, output.Status,
			strings.TrimSpace(lossyText(output.Stderr)), core.CdiGpuRemediationHint(lossyText(output.Stderr)))
	}
	core.LogCommandWarnings(command, &output)
	return nil
}
