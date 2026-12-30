// Port of mj-targets/src/targets/container.rs.

package targets

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// containerGpusLabel records the GPUs a container was given, so a
// storage-preserving upgrade can give the replacement the same ones.
const containerGpusLabel = "dev.mj.container-gpus"

// containerGpuArgs is the engine arguments that give a container its GPUs,
// with the label that records them. Podman takes CDI devices, Docker its
// --gpus request.
func containerGpuArgs(engine string, gpus core.ContainerGpus) ([]string, error) {
	var args []string
	switch {
	case engine == "podman" && gpus.All:
		args = append(args, "--device", "nvidia.com/gpu=all")
	case engine == "podman":
		for _, device := range gpus.Devices {
			args = append(args, "--device", "nvidia.com/gpu="+device)
		}
	case engine == "docker" && gpus.All:
		args = append(args, "--gpus", "all")
	case engine == "docker":
		args = append(args, "--gpus", "\"device="+strings.Join(gpus.Devices, ",")+"\"")
	default:
		return nil, fmt.Errorf("GPU passthrough is unsupported by container engine %s", core.RustDebugString(engine))
	}
	return append(args, "--label", containerGpusLabel+"="+gpus.AsConfigValue()), nil
}

// containerShmSizeArgs sizes /dev/shm.
func containerShmSizeArgs(engine string, bytes int64) ([]string, error) {
	if engine != "podman" && engine != "docker" {
		return nil, fmt.Errorf("shm_size is unsupported by container engine %s", core.RustDebugString(engine))
	}
	if bytes <= 0 {
		return nil, errors.New("container shm_size must be positive")
	}
	return []string{"--shm-size", strconv.FormatInt(bytes, 10)}, nil
}

func ContainerTemporaryVolumeName(container string) string {
	return container + "-tmp"
}

type ContainerStorage struct {
	ManagedTemporaryVolume bool
	Attachments            []core.AdditionalMount
}

// CreationObservation is what the creation command of an SSH Podman
// container reported about the container it made: the mounts the engine
// gave it.
type CreationObservation struct {
	mounts []byte
}

// CreationObservationOf is the observation in the output of a creation
// command, or nil when the command did not report one (Rust:
// creation_observation). A creation script reports it only after the
// container is running and its HOME exists (see sshPodmanStartedHook), so
// its presence also says the HOME step is done.
func CreationObservationOf(output *core.CommandOutput) *CreationObservation {
	for _, line := range libLines(lossyText(output.Stdout)) {
		if mounts, ok := strings.CutPrefix(line, ContainerMountsPrefix); ok {
			return &CreationObservation{mounts: []byte(mounts)}
		}
	}
	return nil
}

// InspectContainerStorage reads the mounts the engine reports for a session
// container: whether it carries the managed /tmp volume, and the effective
// access of each recorded attachment.
func InspectContainerStorage(locator *core.TargetsTargetLocator, attachments []core.AdditionalMount, executor core.CommandExecutor) (ContainerStorage, error) {
	return InspectContainerStorageObserved(locator, attachments, nil, executor)
}

// InspectContainerStorageObserved is InspectContainerStorage that reads the
// mounts from observed, which the creation of this same container reported,
// instead of asking the engine.
func InspectContainerStorageObserved(locator *core.TargetsTargetLocator, attachments []core.AdditionalMount, observed *CreationObservation, executor core.CommandExecutor) (ContainerStorage, error) {
	mounts, read, err := inspectedMounts(locator, observed, executor)
	if err != nil {
		return ContainerStorage{}, err
	}
	if !read {
		storage := ContainerStorage{Attachments: []core.AdditionalMount{}}
		if containerEngine, ok := locator.ContainerEngine(); ok && containerEngine == "container" {
			for _, mount := range attachments {
				mount.Access = mount.Access.WithoutOverlay()
				storage.Attachments = append(storage.Attachments, mount)
			}
		}
		return storage, nil
	}
	container := locator.ContainerID
	if locator.Kind == core.TargetsTargetLocatorSshNitro {
		// The session may still record attachments the user chose; a launch
		// dropped them (with a notice), so the sandbox has none to verify.
		return ContainerStorage{
			ManagedTemporaryVolume: hasManagedTemporaryVolume(mounts, container),
			Attachments:            []core.AdditionalMount{},
		}, nil
	}
	effective := make([]core.AdditionalMount, 0, len(attachments))
	for _, attachment := range attachments {
		index := slices.IndexFunc(mounts, func(mount containerInspectedMount) bool {
			return libSamePath(*mount.Destination, attachment.Destination)
		})
		if index < 0 {
			return ContainerStorage{}, fmt.Errorf("external attachment %s is missing from container %s", attachment.Destination, container)
		}
		// The engine owns the effective permissions: provisioning can
		// downgrade a requested overlay without changing the saved choice.
		if !*mounts[index].Writable {
			attachment.Access = core.MountAccessRo
		}
		effective = append(effective, attachment)
	}
	return ContainerStorage{
		ManagedTemporaryVolume: hasManagedTemporaryVolume(mounts, container),
		Attachments:            effective,
	}, nil
}

// inspectedMounts is the mounts the engine reports for the container locator
// names, or observed holds for a Podman or Docker one. read is false for a
// locator whose engine Mjolnir reads no mounts from: a bare machine or an
// Apple container.
func inspectedMounts(locator *core.TargetsTargetLocator, observed *CreationObservation, executor core.CommandExecutor) (mounts []containerInspectedMount, read bool, err error) {
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		return nil, false, nil
	}
	switch endpoint.Engine {
	case core.MicrovmEngine:
		mounts, err = nitroMounts(endpoint, executor)
	case "podman", "docker":
		mounts, err = containerMounts(endpoint, observed, executor)
	default:
		return nil, false, nil
	}
	return mounts, err == nil, err
}

// nitroMounts is the mounts of a sandbox. The engine's full `container
// inspect` JSON carries them, so they are read from that instead of a
// `--format` template.
func nitroMounts(endpoint core.ContainerEndpoint, executor core.CommandExecutor) ([]containerInspectedMount, error) {
	command := nitroInspectCommand(endpoint.SSH, endpoint.ContainerID)
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("inspect session container storage failed: %s", lossyText(output.Stderr))
	}
	var inspected []struct {
		Mounts []containerInspectedMount `json:"Mounts"`
	}
	if err := json.Unmarshal(output.Stdout, &inspected); err != nil {
		return nil, fmt.Errorf("decode session container inspection: %w", err)
	}
	for _, sandbox := range inspected {
		if err := requireMountDestinations(sandbox.Mounts, false); err != nil {
			return nil, fmt.Errorf("decode session container inspection: %w", err)
		}
	}
	if len(inspected) != 1 {
		return nil, fmt.Errorf("container inspection returned %d sandboxes instead of one", len(inspected))
	}
	return inspected[0].Mounts, nil
}

// containerMounts is the mounts a Podman or Docker container has: those
// observed holds, or else what the engine says.
func containerMounts(endpoint core.ContainerEndpoint, observed *CreationObservation, executor core.CommandExecutor) ([]containerInspectedMount, error) {
	var output core.CommandOutput
	if observed != nil {
		output = core.CommandOutput{Status: 0, Stdout: slices.Clone(observed.mounts), Stderr: []byte{}}
	} else {
		command := endpoint.HostCommand(core.SshTrafficClassControl,
			core.NewCommandSpec(endpoint.Engine, []string{"container", "inspect", "--format", "{{json .Mounts}}", endpoint.ContainerID}).
				WithPurpose("inspect session container storage"))
		var err error
		output, err = executor.Execute(&command)
		if err != nil {
			return nil, err
		}
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("inspect session container storage failed: %s", lossyText(output.Stderr))
	}
	var mounts []containerInspectedMount
	if err := json.Unmarshal(output.Stdout, &mounts); err != nil {
		return nil, fmt.Errorf("decode session container mounts: %w", err)
	}
	if err := requireMountDestinations(mounts, true); err != nil {
		return nil, fmt.Errorf("decode session container mounts: %w", err)
	}
	return mounts, nil
}

// UnmanagedWorkspaceDirectoryError says that a container's workspace is a host
// directory that a helper made, and that the target's settings name no helper
// for it.
type UnmanagedWorkspaceDirectoryError struct {
	// Path is the directory as the container host names it, Root its parent.
	Path, Root string
}

func (e *UnmanagedWorkspaceDirectoryError) Error() string {
	return fmt.Sprintf("the target's settings do not manage the workspace directory %s", e.Path)
}

// InspectPodmanWorkspaceStorage reads where an existing Podman container keeps
// its session's workspace. Provisioning gives a workspace volume or directory
// the name core.PodmanWorkspaceLocatorNamed derives from the container's, and
// mounts it at the session's workspace or, for a session older than those, at
// the shared one. A container without such a mount keeps its workspace in its
// own layer, or in a directory or volume the user mounted there, which cleanup
// must leave alone.
//
// The container does not record the helper that made a host directory. template
// supplies it, and only when it describes the directory the container mounts.
func InspectPodmanWorkspaceStorage(locator *core.TargetsTargetLocator, sessionID string, template *core.TargetsContainerTemplate, executor core.CommandExecutor) (core.TargetsPodmanWorkspaceLocator, error) {
	name := locator.ContainerID
	workspace, err := core.NewContainerWorkspace(sessionID)
	if err != nil {
		return core.TargetsPodmanWorkspaceLocator{}, err
	}
	endpoint := core.ContainerEndpoint{Engine: "podman", SSH: locator.SSH, ContainerID: name}
	mounts, err := containerMounts(endpoint, nil, executor)
	if err != nil {
		return core.TargetsPodmanWorkspaceLocator{}, err
	}
	for _, mount := range mounts {
		if storage, ok, err := podmanWorkspaceStorageOf(mount, workspace, name, template); ok || err != nil {
			return storage, err
		}
	}
	return core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer}, nil
}

// podmanWorkspaceStorageOf is the workspace storage that mount is, when
// provisioning made it for container on a target with template: the volume
// named after the container, or the host directory that template's helper
// gives it. ok is false for any other mount. A host directory that has the
// name but not the path template's helper gives is an
// UnmanagedWorkspaceDirectoryError, because the container does not record which
// helper made it.
func podmanWorkspaceStorageOf(mount containerInspectedMount, workspace, container string, template *core.TargetsContainerTemplate) (core.TargetsPodmanWorkspaceLocator, bool, error) {
	volume, err := podmanWorkspaceVolume(container)
	if err != nil || !isWorkspaceMount(mount, workspace, volume.Name) {
		return core.TargetsPodmanWorkspaceLocator{}, false, err
	}
	if mount.Kind == "volume" {
		return volume, true, nil
	}
	source := path.Clean(mount.Source)
	configured, err := core.PodmanWorkspaceLocatorNamed(template, container)
	if err != nil {
		return core.TargetsPodmanWorkspaceLocator{}, false, err
	}
	// Podman reports the source without the `..` a configured root may have.
	if configured.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorHostPath &&
		path.Clean(configured.Path) == source {
		return configured, true, nil
	}
	return core.TargetsPodmanWorkspaceLocator{}, false, &UnmanagedWorkspaceDirectoryError{Path: source, Root: path.Dir(source)}
}

// podmanWorkspaceVolume is the volume Mjolnir names the workspace of a Podman
// container after.
func podmanWorkspaceVolume(container string) (core.TargetsPodmanWorkspaceLocator, error) {
	return core.PodmanWorkspaceLocatorNamed(&core.TargetsContainerTemplate{
		WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume},
	}, container)
}

// isWorkspaceMount reports whether mount holds a session's workspace as
// provisioning makes it: at the session's workspace or, for a session older
// than that, the shared one, a volume named volumeName or a host directory
// with that base name.
func isWorkspaceMount(mount containerInspectedMount, workspace, volumeName string) bool {
	if !libSamePath(*mount.Destination, workspace) && !libSamePath(*mount.Destination, core.ContainerWorkspace) {
		return false
	}
	return mount.Kind == "volume" && mount.Name == volumeName ||
		mount.Kind == "bind" && path.Base(path.Clean(mount.Source)) == volumeName
}

// InspectRecoveryMounts is the mounts of the container locator names, as its
// engine reports them, with the storage that provisioning made for the session
// marked. A workspace is marked only where Mjolnir makes one: a Podman or Nitro
// volume, or a Podman host directory at the path that template, the target's
// container settings, gives it. Docker makes none. read is false when Mjolnir
// reads no mounts from this kind of container.
func InspectRecoveryMounts(locator *core.TargetsTargetLocator, sessionID string, template *core.TargetsContainerTemplate, executor core.CommandExecutor) (recovered []core.RecoveryMount, read bool, err error) {
	mounts, read, err := inspectedMounts(locator, nil, executor)
	if err != nil || !read {
		return nil, false, err
	}
	workspace, err := core.NewContainerWorkspace(sessionID)
	if err != nil {
		return nil, false, err
	}
	// settings is nil where Mjolnir makes no workspace storage. A sandbox's
	// workspace volume has the Podman name (NitroWorkspaceVolume), and settings
	// without a helper mark no host directory, as a sandbox has none.
	var settings *core.TargetsContainerTemplate
	switch engine, _ := locator.ContainerEngine(); engine {
	case "podman":
		settings = cmp.Or(template, &core.TargetsContainerTemplate{})
	case core.MicrovmEngine:
		settings = &core.TargetsContainerTemplate{}
	}
	container := locator.ContainerID
	recovered = make([]core.RecoveryMount, 0, len(mounts))
	for _, mount := range mounts {
		recovery := core.RecoveryMount{Type: mount.Kind, Name: mount.Name, Source: mount.Source, Destination: *mount.Destination}
		if isManagedTemporaryMount(mount, container) {
			recovery.SessionStorage = core.RecoveryMountTemporary
		} else if settings != nil {
			_, ok, err := podmanWorkspaceStorageOf(mount, workspace, container, settings)
			var unmanaged *UnmanagedWorkspaceDirectoryError
			if err != nil && !errors.As(err, &unmanaged) {
				return nil, false, err
			}
			if ok {
				recovery.SessionStorage = core.RecoveryMountWorkspace
			}
		}
		recovered = append(recovered, recovery)
	}
	return recovered, true, nil
}

// containerInspectedMount is one mount an engine reports for a container, in its
// PascalCase JSON.
type containerInspectedMount struct {
	Kind        string  `json:"Type"`
	Name        string  `json:"Name"`
	Source      string  `json:"Source"`
	Destination *string `json:"Destination"`
	Writable    *bool   `json:"RW"`
}

// requireMountDestinations fails as serde does for a mount without the
// fields it requires: Destination always, RW when the engine's mount
// listing is read.
func requireMountDestinations(mounts []containerInspectedMount, writable bool) error {
	for _, mount := range mounts {
		if mount.Destination == nil {
			return errors.New("missing field `Destination`")
		}
		if writable && mount.Writable == nil {
			return errors.New("missing field `RW`")
		}
	}
	return nil
}

// hasManagedTemporaryVolume reports whether the container's /tmp is the
// managed temporary volume Mjolnir created for it.
func hasManagedTemporaryVolume(mounts []containerInspectedMount, container string) bool {
	return slices.ContainsFunc(mounts, func(mount containerInspectedMount) bool {
		return isManagedTemporaryMount(mount, container)
	})
}

// isManagedTemporaryMount reports whether mount is the managed temporary
// volume Mjolnir created for container, at /tmp.
func isManagedTemporaryMount(mount containerInspectedMount, container string) bool {
	return libSamePath(*mount.Destination, "/tmp") && mount.Name == ContainerTemporaryVolumeName(container)
}

// Podman exec leaves `--user` unset, so each container's stored configured
// user controls initialization as well as later worker commands. Shared by
// all Podman workspace policies and Docker attachment launches. Storage is
// released only after its owning container has been removed.

var temporaryVolumeFunctions = resourceExistsScript + `
prepare_temporary_volume() {
    [ -n "$temporary_volume" ] || return 0
    if ! identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume" 2>/dev/null); then
        "$engine" volume create --driver local --label "dev.mj.managed=true" --label "dev.mj.session=$session" "$temporary_volume" >/dev/null
        # Another process may have created the name between the two commands;
        # the engine then succeeds without applying these labels.
        identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume")
    fi
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign $engine temporary volume $temporary_volume" >&2
        return 1
    }
}
remove_temporary_volume() {
    [ -n "$temporary_volume" ] || return 0
    if identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing to remove foreign $engine temporary volume $temporary_volume" >&2
            return 1
        }
        "$engine" volume rm --force "$temporary_volume" >/dev/null
    elif ! resource_absent "$engine" volume "$temporary_volume"; then
        echo "could not determine whether $engine temporary volume $temporary_volume exists" >&2
        return 1
    fi
}
remove_failed_container() {
    if identity=$("$engine" container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$container" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing to remove foreign $engine container $container" >&2
            return 1
        }
        "$engine" rm --force "$container" >/dev/null
    elif ! resource_absent "$engine" container "$container"; then
        echo "could not determine whether $engine container $container exists" >&2
        return 1
    fi
}
after_container_started() { :; }
start_container() {
    "$@"
    if [ -n "$temporary_volume" ]; then
        if [ -n "$exec_user" ]; then
            "$engine" exec --user "$exec_user" "$container" ` + core.ContainerShellWords("sh") + ` -c 'set -eu; chown 0:0 /tmp; chmod 1777 /tmp'
        else
            "$engine" exec "$container" ` + core.ContainerShellWords("sh") + ` -c 'set -eu; chown 0:0 /tmp; chmod 1777 /tmp'
        fi
    fi
    after_container_started
}
`

// ContainerMountsPrefix is what the creation script of an SSH Podman
// container prints on stdout after the container id: the container's
// mounts, as the one line `MJ_CONTAINER_MOUNTS=<json>`. The script reads
// them in the same SSH command that creates the container, because the
// launch needs them before it starts the worker.
const ContainerMountsPrefix = "MJ_CONTAINER_MOUNTS="

// sshPodmanStartedHook is the steps an SSH Podman creation runs once the
// container is up, in the same script and under the same rollback: the
// user's HOME is made to exist (containerHomeInitSteps), then the
// container's mounts are reported. A failure of either removes the
// container and its new volumes, as a failure of the start itself does.
func sshPodmanStartedHook() string {
	return `mj_home_engine() { "$engine" "$@"; }
after_container_started() {
` + containerHomeInitSteps + `mounts=$("$engine" container inspect --format '{{json .Mounts}}' "$container")
printf '` + ContainerMountsPrefix + `%s\n' "$mounts"
}
`
}

func containerLaunchScript(engine string, script string) string {
	return launchScript(engine, script, "")
}

// launchScript is containerLaunchScript with beforeScript between the shared
// functions and script: shell text that redefines those functions or checks
// the launch's preconditions before anything is created.
func launchScript(engine, script, beforeScript string) string {
	return fmt.Sprintf("set -eu\nengine=%s\nexec_user=%s\n%s\n%s\n%s", engine, temporaryVolumeExecUser(engine), temporaryVolumeFunctions, beforeScript, script)
}

// temporaryVolumeExecUser is the user that makes a new container's /tmp
// usable, or empty for the container's own user. Docker's own user is not
// root, which the volume's ownership needs; Podman's root is mapped to ours.
// The launch script and its Windows form both read it here.
func temporaryVolumeExecUser(engine string) string {
	if engine == "docker" {
		return "0"
	}
	return ""
}

// temporaryVolumeArgument is the managed /tmp volume for a container, or
// empty when an attachment already mounts /tmp (compared as paths, by
// component).
func temporaryVolumeArgument(name string, mounts []core.AdditionalMount) string {
	if slices.ContainsFunc(mounts, func(mount core.AdditionalMount) bool { return libSamePath(mount.Destination, "/tmp") }) {
		return ""
	}
	return ContainerTemporaryVolumeName(name)
}

// containerCapabilities is shared by provisioning and replacements on
// retained storage.
func containerCapabilities(engine string) []string {
	switch engine {
	case "podman":
		return []string{"PERFMON"}
	default:
		return nil
	}
}

// containerSecurityOpts is the security options Mjolnir itself puts on a
// session container. The retained container guard and the replacement
// builder both read this list so a storage-preserving upgrade cannot
// silently drop an option the new container needs.
func containerSecurityOpts(engine string) []string {
	switch engine {
	// Host bind mounts carry the host's SELinux label (`cache_home_t` or
	// `user_home_t`), which a `container_t` process is denied. Relabeling the
	// shared mbx cache on every start would walk every object in it, and
	// Docker targets already run without that separation; keep the rootless
	// user namespace and drop only the SELinux layer that cannot see these
	// mounts.
	case "podman":
		return []string{"label=disable"}
	default:
		return nil
	}
}

func containerRun(engine string, template *core.TargetsContainerTemplate, name string, sessionID string, instance string, additionalMounts []core.AdditionalMount, workspaceRoot string) (core.CommandSpec, error) {
	args, err := containerRunArgs(engine, template, name, sessionID, instance, additionalMounts, nil, workspaceRoot, true)
	if err != nil {
		return core.CommandSpec{}, err
	}
	return core.NewCommandSpec(engine, args).
		WithPurpose("start session container").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning}).
		WithCreatesTarget(), nil
}

const podmanVolumeRunScript = `set -eu
session=$1
container=$2
volume=$3
temporary_volume=$4
shift 4
cleanup() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        if remove_failed_container; then
            remove_temporary_volume || echo "Podman temporary storage cleanup failed for session $session" >&2
            if [ -n "$volume" ] && identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume" 2>/dev/null) && [ "$identity" = "true|$session" ]; then
                podman volume rm --force "$volume" >/dev/null || echo "Podman workspace cleanup failed for session $session" >&2
            fi
        else
            echo "Podman container cleanup failed; retained storage for session $session" >&2
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
if [ -z "$volume" ]; then
    start_container "$@"
    exit 0
elif identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume" 2>/dev/null); then
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign Podman volume $volume" >&2
        exit 1
    }
else
    podman volume create --label "dev.mj.managed=true" --label "dev.mj.session=$session" "$volume" >/dev/null
    # Another process may have created the name between the two commands; the
    # engine then succeeds without applying these labels.
    identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume")
    [ "$identity" = "true|$session" ] || {
        echo "Podman volume $volume does not carry the expected Mjolnir identity" >&2
        exit 1
    }
fi
start_container "$@"
`

func podmanHostHelperRunScript(helper []string) string {
	joined := core.JoinRemoteCommand(helper)
	return strings.ReplaceAll(`set -eu
session=$1
container=$2
resource=$3
temporary_volume=$4
shift 4
cleanup() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        if remove_failed_container; then
            remove_temporary_volume || echo "Podman temporary storage cleanup failed for session $session" >&2
            {helper} destroy "$resource" >/dev/null || echo "Podman workspace cleanup failed for session $session" >&2
        else
            echo "Podman container cleanup failed; retained storage for session $session" >&2
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
state=$({helper} status "$resource")
case $state in
    absent) {helper} create "$resource" ;;
    present) ;;
    *) echo "workspace helper returned invalid status $state for $resource" >&2; exit 1 ;;
esac
[ "$({helper} status "$resource")" = present ] || {
    echo "workspace helper did not create $resource" >&2
    exit 1
}
start_container "$@"
`, "{helper}", joined)
}

func podmanContainerRun(
	template *core.TargetsContainerTemplate,
	name string,
	sessionID string,
	instance string,
	additionalMounts []core.AdditionalMount,
	ssh *core.SshTarget,
	workspaceRoot string,
) (core.CommandSpec, error) {
	return podmanContainerRunGated(template, name, sessionID, instance, additionalMounts, ssh, workspaceRoot, LaunchImageGateExclusive)
}

// imagePresenceCheck is the shell text that makes a creation report an
// absent image instead of downloading it: status ImageMissingStatus and
// ImageMissingMarker on stderr, before anything is created. Only an exit
// status of 1 from `image exists` means absent; any other failure is the
// engine's own and is reported as such.
func imagePresenceCheck(image string) string {
	return fmt.Sprintf(`mj_image=%s
if "$engine" image exists "$mj_image"; then :; else
    status=$?
    if [ "$status" -eq 1 ]; then
        echo '%s' >&2
        exit %d
    fi
    exit "$status"
fi
`, core.PosixQuote(image), ImageMissingMarker, ImageMissingStatus)
}

// podmanContainerRunGated is podmanContainerRun for a creation that holds
// the image lock as gate says. LaunchImageGateSharedPullOnMiss never lets
// `podman run` download the image: the script reports an absent image, and
// the launch downloads it under the exclusive lock and runs the script
// again. On an SSH host the script also finishes what a launch needs from
// the new container (see sshPodmanStartedHook).
func podmanContainerRunGated(
	template *core.TargetsContainerTemplate,
	name string,
	sessionID string,
	instance string,
	additionalMounts []core.AdditionalMount,
	ssh *core.SshTarget,
	workspaceRoot string,
	gate LaunchImageGate,
) (core.CommandSpec, error) {
	workspace, err := core.PodmanWorkspaceLocatorNamed(template, name)
	if err != nil {
		return core.CommandSpec{}, err
	}
	runArgs, err := containerRunArgs("podman", template, name, sessionID, instance, additionalMounts, &workspace, workspaceRoot, true)
	if err != nil {
		return core.CommandSpec{}, err
	}
	beforeScript := ""
	if gate == LaunchImageGateSharedPullOnMiss {
		// The default policy is the one that downloads a missing image,
		// and it adds no flag of its own.
		if slices.ContainsFunc(runArgs, func(arg string) bool { return strings.HasPrefix(arg, "--pull") }) {
			return core.CommandSpec{}, errors.New("a creation that may not download its image must not choose a pull policy")
		}
		detach := slices.Index(runArgs, "--detach")
		if detach < 0 {
			return core.CommandSpec{}, errors.New("the Podman run arguments have no --detach")
		}
		runArgs = slices.Insert(runArgs, detach, "--pull=never")
		beforeScript += imagePresenceCheck(template.Image)
	}
	if ssh != nil {
		beforeScript += sshPodmanStartedHook()
	}
	// The same launch, for a Windows controller's own Podman.
	windowsLaunch := core.HostLaunch{
		Engine:          "podman",
		Session:         sessionID,
		Container:       name,
		TemporaryVolume: temporaryVolumeArgument(name, additionalMounts),
		Run:             runArgs,
	}
	if gate == LaunchImageGateSharedPullOnMiss {
		windowsLaunch.Image = template.Image
		windowsLaunch.MissingStatus = ImageMissingStatus
		windowsLaunch.MissingMarker = ImageMissingMarker
	}
	var wrapped []string
	switch workspace.EffectiveKind() {
	case core.TargetsPodmanWorkspaceLocatorHostPath:
		windowsLaunch.Helper, windowsLaunch.Resource = workspace.Helper, workspace.Resource
		wrapped = []string{
			"sh",
			"-c",
			launchScript("podman", podmanHostHelperRunScript(workspace.Helper), beforeScript),
			"mj-podman-run",
			sessionID,
			name,
			workspace.Resource,
			temporaryVolumeArgument(name, additionalMounts),
			"podman",
		}
	default:
		volume := ""
		if workspace.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorVolume {
			volume = workspace.Name
		}
		windowsLaunch.Volume = volume
		wrapped = []string{
			"sh",
			"-c",
			launchScript("podman", podmanVolumeRunScript, beforeScript),
			"mj-podman-run",
			sessionID,
			name,
			volume,
			temporaryVolumeArgument(name, additionalMounts),
			"podman",
		}
	}
	wrapped = append(wrapped, runArgs...)
	var command core.CommandSpec
	if ssh != nil {
		command = core.SSHCommandOwned(core.SshTrafficClassControl, ssh, wrapped)
	} else {
		command = core.NewCommandSpec(wrapped[0], wrapped[1:]).WithWindowsHostSteps(windowsLaunch)
	}
	layer := workspace.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorContainerLayer
	var purpose string
	switch {
	case layer && ssh != nil:
		purpose = "start remote Podman container"
	case layer:
		purpose = "start session container"
	case ssh != nil:
		purpose = "start remote Podman container with isolated workspace storage"
	default:
		purpose = "start Podman container with isolated workspace storage"
	}
	return command.WithPurpose(purpose).
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning}).
		WithCreatesTarget(), nil
}

const dockerOverlayRunScript = `set -eu
session=$1
container=$2
image=$3
pull=$4
temporary_volume=$5
shift 5
helper="$container-mount-init"
volumes=
backings=
remove_helper() {
    if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.attachment-helper"}}|{{index .Config.Labels "dev.mj.session"}}' "$helper" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing foreign Docker attachment helper $helper" >&2
            return 1
        }
        docker rm --force "$helper" >/dev/null
    elif ! resource_absent docker container "$helper"; then
        echo "could not determine whether Docker attachment helper $helper exists" >&2
        return 1
    fi
}
cleanup() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        released=true
        remove_helper || released=false
        remove_failed_container || released=false
        if [ "$released" = true ]; then
            remove_temporary_volume || released=false
        fi
        if [ "$released" = true ]; then
            for volume in $volumes; do
                docker volume rm --force "$volume" >/dev/null || released=false
            done
        fi
        if [ "$released" = true ]; then
            for backing in $backings; do
                docker volume rm --force "$backing" >/dev/null || released=false
            done
        fi
        if [ "$released" != true ]; then
            echo "Docker attachment cleanup failed; retained backing storage for session $session" >&2
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
owned_volume() {
    identity=$(docker volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$1")
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign Docker volume $1" >&2
        return 1
    }
}
remove_helper
while [ "$1" != -- ]; do
    ordinal=$1
    source=$2
    volume=$3
    shift 3
    backing="$volume-backing"
    if docker volume inspect "$volume" >/dev/null 2>&1; then
        owned_volume "$volume"
        owned_volume "$backing"
        volumes="$volumes $volume"
        backings="$backings $backing"
        continue
    fi
    if ! docker volume inspect "$backing" >/dev/null 2>&1; then
        docker volume create --driver local \
            --label "dev.mj.managed=true" --label "dev.mj.session=$session" \
            --label "dev.mj.attachment-backing=true" "$backing" >/dev/null
    fi
    owned_volume "$backing"
    backings="$backings $backing"
    docker run --name "$helper" --pull="$pull" --network none --user 0 \
        --label "dev.mj.attachment-helper=true" --label "dev.mj.session=$session" \
        --volume "$backing:/mj-attachment" \
        --mount "type=bind,source=$source,target=/mj-source,readonly" \
        --entrypoint sh "$image" -c '
            set -eu
            mkdir -p /mj-attachment/upper /mj-attachment/work
            chown "$(stat -c %u:%g /mj-source)" /mj-attachment/upper
            chmod "$(stat -c %a /mj-source)" /mj-attachment/upper
        ' >/dev/null
    remove_helper
    root=$(docker volume inspect --format '{{.Mountpoint}}' "$backing")
    case $root in /*) ;; *) echo "invalid Docker backing volume mountpoint: $root" >&2; exit 1 ;; esac
    upper="$root/upper"
    work="$root/work"
    docker volume create \
        --driver local \
        --label "dev.mj.managed=true" \
        --label "dev.mj.session=$session" \
        --opt type=overlay \
        --opt device=overlay \
        --opt "o=lowerdir=$source,upperdir=$upper,workdir=$work" \
        "$volume" >/dev/null
    owned_volume "$volume"
    volumes="$volumes $volume"
done
shift
start_container "$@"
`

func dockerOverlayVolumeName(containerName string, ordinal int) string {
	return fmt.Sprintf("%s-mount-%d", containerName, ordinal)
}

func dockerPullPolicy(template *core.TargetsContainerTemplate) string {
	switch template.PullPolicy.AtLaunch(template.Image) {
	case core.ImagePullPolicyAlways, core.ImagePullPolicyNewer:
		return "always"
	case core.ImagePullPolicyMissing:
		return "missing"
	case core.ImagePullPolicyNever:
		return "never"
	default:
		panic("at_launch resolves auto")
	}
}

func dockerContainerRun(
	template *core.TargetsContainerTemplate,
	name string,
	sessionID string,
	instance string,
	additionalMounts []core.AdditionalMount,
	workspaceRoot string,
) (core.CommandSpec, error) {
	runArgs, err := containerRunArgs("docker", template, name, sessionID, instance, additionalMounts, nil, workspaceRoot, true)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{
		"-c",
		containerLaunchScript("docker", dockerOverlayRunScript),
		"hel-docker-run",
		sessionID,
		name,
		template.Image,
		dockerPullPolicy(template),
		temporaryVolumeArgument(name, additionalMounts),
	}
	overlaid := false
	for ordinal, mount := range additionalMounts {
		if mount.Access != core.MountAccessCow {
			continue
		}
		overlaid = true
		args = append(args, strconv.Itoa(ordinal), mount.Source, dockerOverlayVolumeName(name, ordinal))
	}
	args = append(args, "--", "docker")
	args = append(args, runArgs...)
	purpose := "start session container"
	command := core.NewCommandSpec("sh", args)
	if overlaid {
		purpose = "start Docker session container with isolated attachments"
	} else {
		// A Windows controller launches the same container itself. Its
		// attachments are never copy-on-write: Docker Desktop reaches host
		// directories through a file share, which cannot back the overlay
		// (dockerAttachmentMode), so the overlay script has no Windows form.
		command = command.WithWindowsHostSteps(core.HostLaunch{
			Engine:          "docker",
			Session:         sessionID,
			Container:       name,
			TemporaryVolume: temporaryVolumeArgument(name, additionalMounts),
			Run:             runArgs,
			ExecUser:        temporaryVolumeExecUser("docker"),
		})
	}
	return command.
		WithPurpose(purpose).
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning}).
		WithCreatesTarget(), nil
}

// podmanPullArgument is Podman's `--pull` flag for this template, or false
// when the resolved policy is Podman's own default. Every `podman run` Hel
// issues for a template uses this one answer.
func podmanPullArgument(template *core.TargetsContainerTemplate) (string, bool) {
	pullPolicy := template.PullPolicy.AtLaunch(template.Image)
	if pullPolicy == core.ImagePullPolicyMissing {
		return "", false
	}
	return "--pull=" + pullPolicy.PodmanValue(), true
}

// containerPidsLimit is the processes and threads a Mjolnir session
// container may hold.
//
// Podman and Docker default to 2048, which was never a choice Mjolnir made
// and is far too small for what it puts in one container. Measured on a
// local Podman target: one session's tree is about 700 threads, because its
// worker, its ACP supervisor and the harness's own Node process each hold a
// thread pool sized to the host's CPU count. Two sessions in a container had
// already taken 1521 of the 2048, and a parent may hold six sub-agent
// children by default, which needs roughly 4,900.
//
// Past the limit every `fork` fails with EAGAIN, which reached users as
// "sh: 1: Cannot fork", as "Resource temporarily unavailable" launching the
// ACP bridge, and as sub-agent starts that simply never reported a harness
// inside their 300-second wait. A limit is not a reservation, so this costs
// nothing until the container actually needs the room.
const containerPidsLimit uint32 = 8192

// containerPidsLimitArgs is the pids-limit flag for a Mjolnir-created
// container, unless the template already sets one: an operator who chose a
// number keeps it.
func containerPidsLimitArgs(engine string, template *core.TargetsContainerTemplate) []string {
	if engine != "podman" && engine != "docker" {
		return nil
	}
	if slices.ContainsFunc(template.ExtraRunArgs, func(argument string) bool {
		return strings.HasPrefix(argument, "--pids-limit")
	}) {
		return nil
	}
	return []string{fmt.Sprintf("--pids-limit=%d", containerPidsLimit)}
}

// KeepaliveScript is the command that keeps a Podman or Docker session
// container, and the daemon's own container, alive.
//
// With `--init`, PID 1 is the engine's init and its only child is this
// `sleep`. The init forwards SIGTERM and similar signals to that child, and
// the child's exit stops the container and the worker with it. An agent that
// walks a build's parent chain (`ps -o ppid=`) and kills what it finds
// reaches PID 1 this way. So `sleep` starts with every catchable signal whose
// default action ends or stops it set to ignore, and an ignored signal stays
// ignored across `exec`. The numbers are Linux's: HUP INT QUIT ILL TRAP ABRT
// BUS FPE USR1 SEGV USR2 PIPE ALRM TERM STKFLT TSTP TTIN TTOU XCPU XFSZ
// VTALRM PROF IO PWR SYS. The kernel already drops SIGKILL and SIGSTOP that a
// process in the container sends to PID 1. The run arguments set
// `--stop-signal KILL` so that stopping or removing the container does not
// wait out the grace period for a signal that is now ignored.
const KeepaliveScript = "trap '' 1 2 3 4 5 6 7 8 10 11 12 13 14 15 16 20 21 22 24 25 26 27 29 30 31; exec sleep infinity"

// containerRunArgs builds the engine's `run` arguments. Every argument is an
// independent input the engine needs: the template, the resource identity,
// the mounts, and the workspace the session runs in.
func containerRunArgs(
	engine string,
	template *core.TargetsContainerTemplate,
	name string,
	sessionID string,
	instance string,
	additionalMounts []core.AdditionalMount,
	podmanWorkspace *core.TargetsPodmanWorkspaceLocator,
	workspaceRoot string,
	initializeWorkspace bool,
) ([]string, error) {
	if err := core.ValidateAdditionalMounts(additionalMounts); err != nil {
		return nil, err
	}
	args := []string{"run"}
	if template.Gpus != nil {
		gpus, err := core.ParseContainerGpus(*template.Gpus)
		if err != nil {
			return nil, err
		}
		gpuArgs, err := containerGpuArgs(engine, gpus)
		if err != nil {
			return nil, err
		}
		args = append(args, gpuArgs...)
	}
	if template.ShmSize != nil {
		size, err := core.ContainerShmSize(*template.ShmSize)
		if err != nil {
			return nil, err
		}
		shmArgs, err := containerShmSizeArgs(engine, size)
		if err != nil {
			return nil, err
		}
		args = append(args, shmArgs...)
	}
	switch engine {
	case "podman":
		if pull, ok := podmanPullArgument(template); ok {
			args = append(args, pull)
		}
		// PID 1 is `sleep infinity`, which reaps nothing, so every exec that
		// outlives its parent leaves a zombie behind. Apple's `container`
		// engine is left alone: its support for `--init` and `--stop-signal`
		// is unverified, and its PID 1 is `sleep` itself, which the kernel
		// shields from signals sent from inside the container.
		args = append(args, "--init", "--stop-signal", "KILL")
	case "docker":
		args = append(args, "--pull="+dockerPullPolicy(template), "--init", "--stop-signal", "KILL")
	}
	args = append(args, containerPidsLimitArgs(engine, template)...)
	args = append(args, "--detach", "--name", name)
	args = append(args, managedResourceIdentityArgs(managedResourceKindContainer, sessionID, instance)...)
	args = append(args, template.ExtraRunArgs...)
	for _, capability := range containerCapabilities(engine) {
		args = append(args, "--cap-add="+capability)
	}
	if engine == "podman" {
		// Rootless Podman maps container uid 0 to the host user. Keeping the
		// image user's uid mapping would force Podman to chown every image
		// layer on storage drivers that cannot shift ids. Keep these after
		// custom args so the session identity and HOME remain deliberate.
		args = append(args, "--user", "0:0", "--env", "HOME=/home/hel")
		for _, option := range containerSecurityOpts(engine) {
			args = append(args, "--security-opt", option)
		}
	}
	if temporaryVolume := temporaryVolumeArgument(name, additionalMounts); temporaryVolume != "" {
		switch engine {
		// No `nocopy`: Podman passes it to the OCI runtime as bind-mount
		// data, which runc rejects. The volume is new, so copy-up is
		// harmless, and `start_container` resets /tmp ownership and mode.
		case "podman":
			args = append(args, "--volume", temporaryVolume+":/tmp:rw")
		case "docker":
			args = append(args, "--mount", "type=volume,source="+temporaryVolume+",target=/tmp,volume-nocopy")
		}
	}
	if engine == "podman" {
		workspace := core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer}
		if podmanWorkspace != nil {
			workspace = *podmanWorkspace
		}
		switch workspace.EffectiveKind() {
		case core.TargetsPodmanWorkspaceLocatorVolume:
			// `:U` chowns the volume to container root, which maps to the
			// host user in rootless Podman's default namespace.
			suffix := ""
			if initializeWorkspace {
				suffix = ",U"
			}
			args = append(args, "--volume", fmt.Sprintf("%s:%s:rw%s", workspace.Name, workspaceRoot, suffix))
		case core.TargetsPodmanWorkspaceLocatorHostPath:
			// The host directory belongs to the host user, which rootless
			// Podman's default namespace maps to container uid 0.
			args = append(args, "--volume", fmt.Sprintf("%s:%s:rw", workspace.Path, workspaceRoot))
		case core.TargetsPodmanWorkspaceLocatorContainerLayer:
		}
	}
	for ordinal, mount := range additionalMounts {
		source, destination := mount.Source, mount.Destination
		// ValidateAdditionalMounts has refused any other access, so each
		// engine states what every defined mode means and an undefined one
		// fails rather than becoming read-write.
		switch engine {
		case "podman":
			var mode string
			switch mount.Access {
			case core.MountAccessRo:
				mode = "ro"
			case core.MountAccessCow:
				mode = "O"
			case core.MountAccessRw:
				mode = "rw"
			default:
				return nil, fmt.Errorf("additional mount access %s is not defined", core.RustDebugString(string(mount.Access)))
			}
			args = append(args, "--volume", fmt.Sprintf("%s:%s:%s", source, destination, mode))
		case "docker":
			suffix := ""
			switch mount.Access {
			case core.MountAccessRo:
				suffix = ":ro"
			case core.MountAccessCow:
				source = dockerOverlayVolumeName(name, ordinal)
			case core.MountAccessRw:
			default:
				return nil, fmt.Errorf("additional mount access %s is not defined", core.RustDebugString(string(mount.Access)))
			}
			args = append(args, "--volume", fmt.Sprintf("%s:%s%s", source, destination, suffix))
		case "container":
			// Apple's runtime has no copy-on-write overlay, so those mounts
			// stay read-only rather than silently writing through.
			switch mount.Access {
			case core.MountAccessRw:
				args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=%s", source, destination))
			case core.MountAccessRo, core.MountAccessCow:
				args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=%s,readonly", source, destination))
			default:
				return nil, fmt.Errorf("additional mount access %s is not defined", core.RustDebugString(string(mount.Access)))
			}
		default:
			return nil, fmt.Errorf("additional mounts are unsupported for container engine %s", core.RustDebugString(engine))
		}
	}
	args = append(args, template.Image)
	if engine == "podman" || engine == "docker" {
		args = append(args, "sh", "-c", KeepaliveScript)
	} else {
		args = append(args, "sleep", "infinity")
	}
	return args, nil
}

func appleImagePrepareCommands(template *core.TargetsContainerTemplate) []core.CommandSpec {
	var command core.CommandSpec
	switch template.PullPolicy.Resolve(template.Image) {
	case core.ImagePullPolicyAlways, core.ImagePullPolicyNewer:
		command = core.NewCommandSpec("container", []string{"image", "pull", template.Image}).
			WithPurpose("refresh container image " + template.Image)
	case core.ImagePullPolicyNever:
		command = core.NewCommandSpec("container", []string{"image", "inspect", template.Image}).
			WithPurpose("find pinned container image " + template.Image)
	case core.ImagePullPolicyMissing:
		return nil
	default:
		panic("auto pull policy must resolve")
	}
	return []core.CommandSpec{command.WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning})}
}

func atBoundary(class core.SshTrafficClass, boundary ExecutionBoundary, args []string) core.CommandSpec {
	switch boundary := boundary.(type) {
	case ExecutionBoundaryContainer:
		return core.ContainerExec(boundary.Engine, boundary.ContainerID, args)
	case ExecutionBoundarySsh:
		return core.SSHCommandOwned(class, boundary.SSH, args)
	case ExecutionBoundarySshContainer:
		return core.CommandOverSSH(class, core.ContainerExec(boundary.Engine, boundary.ContainerID, args), boundary.SSH)
	default:
		return core.NewCommandSpec(args[0], slices.Clone(args[1:]))
	}
}
