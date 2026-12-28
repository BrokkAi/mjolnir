// Port of mj-targets/src/targets/container_upgrade.rs.

// Container replacement has no storage-destruction capability. In
// particular, none of these commands use provisioning traps, close plans, or
// `rm -v`.

package targets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// RetainedContainer is a confirmed storage-preserving container upgrade: the
// source container's identity and the settings its replacement is created
// with. It is persisted as JSON (serde field names, declaration order).
type RetainedContainer struct {
	Locator              core.TargetsTargetLocator
	SourceID             string
	Name                 string
	BackupName           string
	CurrentImage         string
	currentImageID       string
	TargetImage          string
	PreparedImage        *string
	ImagePinReserved     bool
	selectedImageID      *string
	controlState         *controlState
	ControlStateRestored bool
	OperationID          string
	mounts               []retainedMount
	user                 string
	environment          []string
	workingDirectory     string
	gpus                 *core.ContainerGpus
	shmSize              int64
	memory               int64
	nanoCpus             int64
	pidsLimit            int64
	networkMode          string
}

// retainedContainerWire is RetainedContainer's serialized shape, in serde
// field order.
type retainedContainerWire struct {
	Locator              core.TargetsTargetLocator `json:"locator"`
	SourceID             string                    `json:"source_id"`
	Name                 string                    `json:"name"`
	BackupName           string                    `json:"backup_name"`
	CurrentImage         string                    `json:"current_image"`
	CurrentImageID       string                    `json:"current_image_id"`
	TargetImage          string                    `json:"target_image"`
	PreparedImage        *string                   `json:"prepared_image"`
	ImagePinReserved     bool                      `json:"image_pin_reserved"`
	SelectedImageID      *string                   `json:"selected_image_id"`
	ControlState         *controlState             `json:"control_state"`
	ControlStateRestored bool                      `json:"control_state_restored"`
	OperationID          string                    `json:"operation_id"`
	Mounts               []retainedMount           `json:"mounts"`
	User                 string                    `json:"user"`
	Environment          []string                  `json:"environment"`
	WorkingDirectory     string                    `json:"working_directory"`
	Gpus                 *core.ContainerGpus       `json:"gpus"`
	ShmSize              int64                     `json:"shm_size"`
	Memory               int64                     `json:"memory"`
	NanoCpus             int64                     `json:"nano_cpus"`
	PidsLimit            int64                     `json:"pids_limit"`
	NetworkMode          string                    `json:"network_mode"`
}

// MarshalJSON writes serde's shape, private fields included, with empty
// lists as [].
func (r RetainedContainer) MarshalJSON() ([]byte, error) {
	wire := retainedContainerWire{
		Locator: r.Locator, SourceID: r.SourceID, Name: r.Name, BackupName: r.BackupName,
		CurrentImage: r.CurrentImage, CurrentImageID: r.currentImageID, TargetImage: r.TargetImage,
		PreparedImage: r.PreparedImage, ImagePinReserved: r.ImagePinReserved,
		SelectedImageID: r.selectedImageID, ControlState: r.controlState,
		ControlStateRestored: r.ControlStateRestored, OperationID: r.OperationID,
		Mounts: r.mounts, User: r.user, Environment: r.environment,
		WorkingDirectory: r.workingDirectory, Gpus: r.gpus, ShmSize: r.shmSize,
		Memory: r.memory, NanoCpus: r.nanoCpus,
		PidsLimit: r.pidsLimit, NetworkMode: r.networkMode,
	}
	if wire.Mounts == nil {
		wire.Mounts = []retainedMount{}
	}
	if wire.Environment == nil {
		wire.Environment = []string{}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON reads serde's shape: every field except the Options is
// required and may not be null.
func (r *RetainedContainer) UnmarshalJSON(data []byte) error {
	required := []string{
		"locator", "source_id", "name", "backup_name", "current_image", "current_image_id",
		"target_image", "image_pin_reserved", "control_state_restored", "operation_id", "mounts",
		"user", "environment", "working_directory", "memory", "nano_cpus", "pids_limit", "network_mode",
	}
	// gpus and shm_size default when absent, as archives from before they
	// existed are; shm_size may not be null once present.
	if _, err := containerUpgradeCheckFields(data, required, append(slices.Clone(required), "shm_size")); err != nil {
		return err
	}
	var wire retainedContainerWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = RetainedContainer{
		Locator: wire.Locator, SourceID: wire.SourceID, Name: wire.Name, BackupName: wire.BackupName,
		CurrentImage: wire.CurrentImage, currentImageID: wire.CurrentImageID, TargetImage: wire.TargetImage,
		PreparedImage: wire.PreparedImage, ImagePinReserved: wire.ImagePinReserved,
		selectedImageID: wire.SelectedImageID, controlState: wire.ControlState,
		ControlStateRestored: wire.ControlStateRestored, OperationID: wire.OperationID,
		mounts: wire.Mounts, user: wire.User, environment: wire.Environment,
		workingDirectory: wire.WorkingDirectory, gpus: wire.Gpus, shmSize: wire.ShmSize,
		memory: wire.Memory, nanoCpus: wire.NanoCpus,
		pidsLimit: wire.PidsLimit, networkMode: wire.NetworkMode,
	}
	return nil
}

type controlState struct {
	Root             string   `json:"root"`
	StagingDirectory string   `json:"staging_directory"`
	Excludes         []string `json:"excludes"`
}

func (c controlState) MarshalJSON() ([]byte, error) {
	type plain controlState
	if c.Excludes == nil {
		c.Excludes = []string{}
	}
	return json.Marshal(plain(c))
}

func (c *controlState) UnmarshalJSON(data []byte) error {
	required := []string{"root", "staging_directory", "excludes"}
	if _, err := containerUpgradeCheckFields(data, required, required); err != nil {
		return err
	}
	type plain controlState
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*c = controlState(decoded)
	return nil
}

type retainedMount struct {
	Kind        string `json:"kind"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Writable    bool   `json:"writable"`
}

func (m *retainedMount) UnmarshalJSON(data []byte) error {
	required := []string{"kind", "source", "destination", "writable"}
	if _, err := containerUpgradeCheckFields(data, required, required); err != nil {
		return err
	}
	type plain retainedMount
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*m = retainedMount(decoded)
	return nil
}

// inspection is the parts of `container inspect` an upgrade reads (serde
// rename_all = "PascalCase"; Id also accepts "ID").
type inspection struct {
	ID         string         `json:"Id"`
	Name       string         `json:"Name"`
	Image      string         `json:"Image"`
	ImageName  string         `json:"ImageName"`
	Config     inspectConfig  `json:"Config"`
	HostConfig inspectHost    `json:"HostConfig"`
	Mounts     []inspectMount `json:"Mounts"`
	State      inspectState   `json:"State"`
}

func (i *inspection) UnmarshalJSON(data []byte) error {
	fields, err := containerUpgradeCheckFields(data,
		[]string{"Name", "Image", "Config", "HostConfig", "Mounts", "State"},
		[]string{"Id", "ID", "Name", "Image", "ImageName", "Config", "HostConfig", "Mounts", "State"})
	if err != nil {
		return err
	}
	_, id := fields["Id"]
	_, alias := fields["ID"]
	if !id && !alias {
		return errors.New("missing field `Id`")
	}
	type plain inspection
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*i = inspection(decoded)
	return nil
}

type inspectConfig struct {
	Image      string            `json:"Image"`
	Labels     map[string]string `json:"Labels"`
	User       string            `json:"User"`
	Env        []string          `json:"Env"`
	WorkingDir string            `json:"WorkingDir"`
	// CreateCommand is the command line Podman recorded for the container.
	CreateCommand []string          `json:"CreateCommand"`
	Cmd           []string          `json:"Cmd"`
	Entrypoint    inspectEntrypoint `json:"Entrypoint"`
}

// inspectEntrypoint is a container's entrypoint, empty when it has none.
// Docker and Podman 5 write a list or null. Podman 4 writes one string, the
// words joined with spaces. The string is kept as one word, because joining
// loses where a word ends: an entrypoint of several words then matches
// nothing Mjolnir starts, as its list does not either.
//
// An entrypoint cleared with --entrypoint "" is one empty word, which every
// engine skips when it starts the container: "" on Podman 4, [""] on Podman 5
// (#2561). An empty word among others is not skipped, so it stays.
type inspectEntrypoint []string

func (e *inspectEntrypoint) UnmarshalJSON(data []byte) error {
	var words []string
	var err error
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '"' {
		var joined string
		err = json.Unmarshal(trimmed, &joined)
		words = []string{joined}
	} else {
		err = json.Unmarshal(data, &words)
	}
	if err != nil {
		return fmt.Errorf("container entrypoint: %w", err)
	}
	if len(words) == 1 && words[0] == "" {
		words = nil
	}
	*e = words
	return nil
}

func (c *inspectConfig) UnmarshalJSON(data []byte) error {
	if _, err := containerUpgradeCheckFields(data,
		[]string{"Image"},
		[]string{"Image", "Labels", "User", "Env", "WorkingDir", "CreateCommand"}); err != nil {
		return err
	}
	type plain inspectConfig
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*c = inspectConfig(decoded)
	return nil
}

// inspectHost is HostConfig; every field defaults when missing (serde
// default on the struct).
type inspectHost struct {
	AutoRemove     bool     `json:"AutoRemove"`
	Memory         int64    `json:"Memory"`
	MemorySwap     int64    `json:"MemorySwap"`
	NanoCpus       int64    `json:"NanoCpus"`
	PidsLimit      *int64   `json:"PidsLimit"`
	NetworkMode    string   `json:"NetworkMode"`
	Privileged     bool     `json:"Privileged"`
	ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
	Devices        any      `json:"Devices"`
	DeviceRequests any      `json:"DeviceRequests"`
	ShmSize        int64    `json:"ShmSize"`
	PortBindings   any      `json:"PortBindings"`
	UsernsMode     string   `json:"UsernsMode"`
	SecurityOpt    []string `json:"SecurityOpt"`
	CapAdd         []string `json:"CapAdd"`
	CapDrop        []string `json:"CapDrop"`
}

func (h *inspectHost) UnmarshalJSON(data []byte) error {
	fields, err := containerUpgradeCheckFields(data, nil,
		[]string{"AutoRemove", "Memory", "NanoCpus", "NetworkMode", "Privileged", "ReadonlyRootfs", "ShmSize", "UsernsMode"})
	if err != nil {
		return err
	}
	type plain inspectHost
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	// The GPU request's Count must stay the integer the engine wrote: a
	// float64 cannot tell -1 from -1.0, and serde_json reads only the first
	// as an i64.
	if raw, ok := fields["DeviceRequests"]; ok {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		decoded.DeviceRequests = nil
		if err := decoder.Decode(&decoded.DeviceRequests); err != nil {
			return err
		}
	}
	*h = inspectHost(decoded)
	return nil
}

type inspectMount struct {
	Kind        string   `json:"Type"`
	Name        string   `json:"Name"`
	Source      string   `json:"Source"`
	Destination string   `json:"Destination"`
	Writable    bool     `json:"RW"`
	Options     []string `json:"Options"`
	Propagation string   `json:"Propagation"`
}

func (m *inspectMount) UnmarshalJSON(data []byte) error {
	if _, err := containerUpgradeCheckFields(data,
		[]string{"Type", "Source", "Destination", "RW"},
		[]string{"Type", "Name", "Source", "Destination", "RW", "Options", "Propagation"}); err != nil {
		return err
	}
	type plain inspectMount
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*m = inspectMount(decoded)
	return nil
}

type inspectState struct {
	Running bool   `json:"Running"`
	Status  string `json:"Status"`
}

// mayRunProcesses is whether the container can still write to its storage.
// Podman reports a container that is stopping or paused as not running, but it
// still has processes.
func (s inspectState) mayRunProcesses() bool {
	return s.Running || s.Status == "stopping" || s.Status == "paused"
}

func (s *inspectState) UnmarshalJSON(data []byte) error {
	required := []string{"Running"}
	if _, err := containerUpgradeCheckFields(data, required, required); err != nil {
		return err
	}
	type plain inspectState
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*s = inspectState(decoded)
	return nil
}

// containerUpgradeCheckFields makes the checks serde's derived Deserialize
// makes that encoding/json does not: each required field is present, and a
// field that is not an Option is not null. It returns the object's members.
func containerUpgradeCheckFields(data []byte, required []string, nonNull []string) (map[string]json.RawMessage, error) {
	return serdejson.Check(data, nil, serdejson.Options{
		Required: required, NonNull: nonNull, RejectNull: true, Noun: "struct",
	})
}

// isNvidiaGpuDevicePath is a device an NVIDIA GPU request adds: its CDI name,
// WSL2's /dev/dxg, an /dev/nvidia* node, or the DRM card and render nodes the
// CDI spec lists.
func isNvidiaGpuDevicePath(path string) bool {
	if strings.HasPrefix(path, "nvidia.com/gpu=") || path == "/dev/dxg" {
		return true
	}
	if strings.Contains(path, "..") {
		return false
	}
	if strings.HasPrefix(path, "/dev/nvidia") {
		return true
	}
	for _, prefix := range []string{"/dev/dri/card", "/dev/dri/renderD"} {
		if number, found := strings.CutPrefix(path, prefix); found && number != "" &&
			!strings.ContainsFunc(number, func(r rune) bool { return r < '0' || r > '9' }) {
			return true
		}
	}
	return false
}

// dockerRequestsMatch is whether Docker's recorded device requests are
// exactly the one the label's GPUs would make.
func dockerRequestsMatch(requests any, gpus core.ContainerGpus) bool {
	entries, isArray := requests.([]any)
	if !isArray || len(entries) != 1 {
		return false
	}
	entry, isObject := entries[0].(map[string]any)
	if !isObject {
		return false
	}
	if driver, present := entry["Driver"]; present && driver != nil {
		if text, isString := driver.(string); !isString || (text != "" && text != "nvidia") {
			return false
		}
	}
	groups, isArray := entry["Capabilities"].([]any)
	if !isArray || len(groups) == 0 ||
		slices.ContainsFunc(groups, func(group any) bool {
			items, isArray := group.([]any)
			return !isArray || !slices.Contains(items, any("gpu"))
		}) {
		return false
	}
	asInt64 := func(value any) (int64, bool) {
		number, isNumber := value.(json.Number)
		if !isNumber {
			return 0, false
		}
		parsed, err := number.Int64()
		return parsed, err == nil
	}
	count := entry["Count"]
	ids := entry["DeviceIDs"]
	if gpus.All {
		if parsed, ok := asInt64(count); !ok || parsed != -1 {
			return false
		}
		list, isArray := ids.([]any)
		return ids == nil || (isArray && len(list) == 0)
	}
	if count != nil {
		if parsed, ok := asInt64(count); !ok || parsed != 0 {
			return false
		}
	}
	list, isArray := ids.([]any)
	if !isArray || len(list) != len(gpus.Devices) {
		return false
	}
	for index, value := range list {
		if text, isString := value.(string); !isString || text != gpus.Devices[index] {
			return false
		}
	}
	return true
}

// validateRetainedEnvironment: the engine env-file parser has a 64 KiB line
// buffer. A total environment may exceed that, but an individual assignment
// must fit before acceptance.
func validateRetainedEnvironment(assignment string) error {
	name, value, ok := strings.Cut(assignment, "=")
	if !ok {
		return errors.New("container environment is not an assignment")
	}
	if err := core.ValidateInheritedEnvironmentName(name); err != nil {
		return err
	}
	if strings.ContainsAny(value, "\n\r") || len(assignment) >= 64*1024-1 {
		return core.RefusalPreconditionf("this container has a multiline or oversized environment entry that the engine env-file format cannot preserve; the existing container is unchanged")
	}
	return nil
}

func hostAndName(locator *core.TargetsTargetLocator) (core.ImageHost, string, error) {
	if core.IsBorrowed(locator) {
		return core.ImageHost{}, "", core.RefusalPreconditionf("a borrowed container must be upgraded through its owning session")
	}
	sshHost := func(kind core.ImageHostKind) core.ImageHost {
		ssh := locator.SSH.Clone()
		return core.ImageHost{Kind: kind, SSH: &ssh}
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman:
		return core.ImageHost{Kind: core.ImageHostLocalPodman}, locator.ContainerID, nil
	case core.TargetsTargetLocatorLocalDocker:
		return core.ImageHost{Kind: core.ImageHostLocalDocker}, locator.ContainerID, nil
	case core.TargetsTargetLocatorSshPodman:
		return sshHost(core.ImageHostSshPodman), locator.ContainerID, nil
	case core.TargetsTargetLocatorSshDocker:
		return sshHost(core.ImageHostSshDocker), locator.ContainerID, nil
	case core.TargetsTargetLocatorSshNitro:
		return sshHost(core.ImageHostSshNitro), locator.ContainerID, nil
	default:
		return core.ImageHost{}, "", core.RefusalPreconditionf("storage-preserving container upgrades support owned Podman, Docker and Nitro sandbox containers; this target is unsupported")
	}
}

// inspect reads the named container, or nil when the engine says it does
// not exist.
func inspect(host *core.ImageHost, name string, executor core.CommandExecutor) (*inspection, error) {
	// `container exists` is Podman-specific. Both engines use inspect's exit 1
	// for absence; any other failure remains an error rather than a fallback.
	command := host.Command([]string{host.Engine(), "container", "inspect", name}, "inspect retained session container")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	missing := preflightASCIILower(preflightLossy(output.Stderr))
	if output.Status != 0 &&
		(strings.Contains(missing, "no such container") ||
			strings.Contains(missing, "no such object") ||
			strings.Contains(missing, "no container with name or id")) {
		return nil, nil
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("inspect retained container %s: %s", name, preflightLossy(output.Stderr))
	}
	var records []inspection
	if err := json.Unmarshal(output.Stdout, &records); err != nil {
		return nil, fmt.Errorf("decode container inspection: %w", err)
	}
	if len(records) != 1 {
		return nil, errors.New("container inspection did not identify exactly one container")
	}
	return &records[0], nil
}

func owned(record *inspection, sessionID string) error {
	managed, managedOK := record.Config.Labels["dev.mj.managed"]
	session, sessionOK := record.Config.Labels["dev.mj.session"]
	if !managedOK || managed != "true" || !sessionOK || session != sessionID {
		return errors.New("refusing to modify a foreign container")
	}
	return nil
}

func storageUnavailable(format l10n.Text, args ...any) core.Refusal {
	return core.RefusalPreconditionf(format, args...).WithCode("container-storage-not-preserved")
}

// ErrRetainedContainerMissing says that the engine answered and the session's
// container does not exist, so there is nothing to replace.
var ErrRetainedContainerMissing = errors.New("the existing container is missing; Restart and upgrade cannot reconstruct its filesystem")

// InspectRetainedContainer inspects the session's container and plans its
// storage-preserving replacement with targetImage, refusing anything the
// replacement could not reproduce. workspace and workerRoot are target-side
// paths.
//
// referencedEnvironment names the variables whose values the session
// delivers through launch.json from a secret reference. A container created
// before that may still carry a copy in its environment; the replacement
// sheds it rather than preserving a stale secret in the engine's metadata.
//
// parked says that the session's worker is parked. Its container may be
// stopped, and nothing can run there until the upgrade wakes the session and
// plans again, so that plan checks the container's tools.
func InspectRetainedContainer(locator *core.TargetsTargetLocator, sessionID string, targetImage string, operationID string, workspace string, workerRoot string, referencedEnvironment map[string]struct{}, parked bool, executor core.CommandExecutor) (RetainedContainer, error) {
	host, name, err := hostAndName(locator)
	if err != nil {
		return RetainedContainer{}, err
	}
	record, err := inspect(&host, name, executor)
	if err != nil {
		return RetainedContainer{}, err
	}
	if record == nil {
		return RetainedContainer{}, ErrRetainedContainerMissing
	}
	if err := owned(record, sessionID); err != nil {
		return RetainedContainer{}, err
	}
	entrypoint := record.Config.Entrypoint
	command := record.Config.Cmd
	if !((len(entrypoint) == 0 &&
		(slices.Equal(command, []string{"sh", "-c", KeepaliveScript}) ||
			slices.Equal(command, []string{"sleep", "infinity"}))) ||
		(slices.Equal(entrypoint, []string{"sh"}) && slices.Equal(command, []string{"-c", KeepaliveScript}))) {
		return RetainedContainer{}, storageUnavailable("container upgrade cannot safely restart this custom container entrypoint; retain the current environment")
	}
	nonempty := func(value any) bool {
		switch value := value.(type) {
		case nil:
			return false
		case []any:
			return len(value) != 0
		case map[string]any:
			return len(value) != 0
		default:
			return true
		}
	}
	devices := record.HostConfig.Devices
	requests := record.HostConfig.DeviceRequests
	invalidGpu := func() error {
		return storageUnavailable("storage-preserving upgrades do not support this container's device, privilege, port, or namespace overrides; the existing container is unchanged")
	}
	// The label alone grants nothing: an image can inherit it. The GPUs the
	// engine recorded for this container must match it.
	label := func() (core.ContainerGpus, error) {
		value, labelled := record.Config.Labels[containerGpusLabel]
		if !labelled {
			return core.ContainerGpus{}, invalidGpu()
		}
		gpus, err := core.ParseContainerGpus(value)
		if err != nil {
			return core.ContainerGpus{}, invalidGpu()
		}
		return gpus, nil
	}
	var gpus *core.ContainerGpus
	switch host.Engine() {
	case "docker":
		if nonempty(devices) {
			return RetainedContainer{}, invalidGpu()
		}
		if nonempty(requests) {
			labelled, err := label()
			if err != nil {
				return RetainedContainer{}, err
			}
			if !dockerRequestsMatch(requests, labelled) {
				return RetainedContainer{}, invalidGpu()
			}
			gpus = &labelled
		}
	case "podman":
		if nonempty(requests) {
			return RetainedContainer{}, invalidGpu()
		}
		// The recorded create command is checked even when the engine lists
		// no devices (the nodes may be unresolved just now), so an upgrade
		// never drops a GPU request silently.
		var createDevices []string
		arguments := record.Config.CreateCommand
		for index := 0; index < len(arguments); index++ {
			argument := arguments[index]
			if argument == "--" {
				break
			}
			if argument == "--device" {
				index++
				if index >= len(arguments) {
					return RetainedContainer{}, invalidGpu()
				}
				createDevices = append(createDevices, arguments[index])
			} else if value, found := strings.CutPrefix(argument, "--device="); found {
				createDevices = append(createDevices, value)
			}
		}
		if nonempty(devices) || len(createDevices) != 0 {
			labelled, err := label()
			if err != nil {
				return RetainedContainer{}, err
			}
			if nonempty(devices) {
				entries, isArray := devices.([]any)
				if !isArray || slices.IndexFunc(entries, func(entry any) bool {
					path, isString := entry.(string)
					if object, isObject := entry.(map[string]any); isObject {
						path, isString = object["PathOnHost"].(string)
					}
					return !(isString && isNvidiaGpuDevicePath(path))
				}) >= 0 {
					return RetainedContainer{}, invalidGpu()
				}
			}
			if len(record.Config.CreateCommand) != 0 {
				var expected []string
				if labelled.All {
					expected = []string{"nvidia.com/gpu=all"}
				} else {
					for _, device := range labelled.Devices {
						expected = append(expected, "nvidia.com/gpu="+device)
					}
				}
				if !slices.Equal(createDevices, expected) {
					return RetainedContainer{}, invalidGpu()
				}
			}
			gpus = &labelled
		}
	default:
		if nonempty(devices) || nonempty(requests) {
			return RetainedContainer{}, invalidGpu()
		}
	}
	hostConfig := &record.HostConfig
	capabilitiesKept := true
	for _, capability := range hostConfig.CapAdd {
		if !slices.Contains(containerCapabilities(host.Engine()), strings.TrimPrefix(capability, "CAP_")) {
			capabilitiesKept = false
		}
	}
	optionsKept := true
	for _, option := range hostConfig.SecurityOpt {
		if !slices.Contains(containerSecurityOpts(host.Engine()), option) {
			optionsKept = false
		}
	}
	if hostConfig.Privileged ||
		hostConfig.ReadonlyRootfs ||
		nonempty(hostConfig.PortBindings) ||
		hostConfig.UsernsMode != "" ||
		!capabilitiesKept ||
		len(hostConfig.CapDrop) != 0 ||
		!optionsKept ||
		strings.HasPrefix(hostConfig.NetworkMode, "container:") {
		return RetainedContainer{}, storageUnavailable("storage-preserving upgrades do not support this container's device, privilege, port, or namespace overrides; the existing container is unchanged")
	}
	environment := []string{}
	for _, assignment := range record.Config.Env {
		if name, _, found := strings.Cut(assignment, "="); found {
			if _, referenced := referencedEnvironment[name]; referenced {
				continue
			}
		}
		environment = append(environment, assignment)
	}
	for _, assignment := range environment {
		if err := validateRetainedEnvironment(assignment); err != nil {
			return RetainedContainer{}, err
		}
	}
	if hostConfig.AutoRemove {
		return RetainedContainer{}, storageUnavailable("cannot preserve storage of an auto-remove container")
	}
	if strings.TrimLeft(record.Name, "/") != name {
		return RetainedContainer{}, errors.New("container locator must name its managed container")
	}
	mounts := make([]retainedMount, 0, len(record.Mounts))
	for _, mount := range record.Mounts {
		unsupportedOption := slices.ContainsFunc(mount.Options, func(option string) bool {
			return option == "O" || option == "z" || option == "Z" || option == "noexec" ||
				strings.Contains(option, "overlay") || strings.Contains(option, "idmap")
		})
		if !((mount.Kind == "volume" || mount.Kind == "bind") &&
			!unsupportedOption &&
			(mount.Propagation == "" || mount.Propagation == "private" || mount.Propagation == "rprivate")) {
			return RetainedContainer{}, storageUnavailable("cannot preserve transient or unsupported mount at %s (%s)", mount.Destination, mount.Kind)
		}
		source := mount.Source
		if mount.Kind == "volume" {
			source = mount.Name
		}
		if source == "" || strings.ContainsAny(source, ",\n") || strings.ContainsAny(mount.Destination, ",\n") {
			return RetainedContainer{}, fmt.Errorf("mount at %s cannot be represented safely for replacement", mount.Destination)
		}
		mounts = append(mounts, retainedMount{
			Kind:        mount.Kind,
			Source:      source,
			Destination: mount.Destination,
			Writable:    mount.Writable,
		})
	}
	slices.SortStableFunc(mounts, func(left, right retainedMount) int {
		return strings.Compare(left.Destination, right.Destination)
	})
	retainedPath := func(path string) bool {
		return slices.ContainsFunc(mounts, func(mount retainedMount) bool {
			return mount.Writable && upgradePathStartsWith(path, mount.Destination)
		})
	}
	if !retainedPath(workspace) {
		return RetainedContainer{}, storageUnavailable("cannot preserve workspace: %s lives in the container writable layer; use independent workspace storage before upgrading", workspace)
	}
	const controlRoot = "/var/lib/hel"
	var control *controlState
	if !(retainedPath(workerRoot) && retainedPath(core.Join(controlRoot, "profiles"))) {
		if !upgradePathStartsWith(workerRoot, controlRoot) {
			return RetainedContainer{}, errors.New("cannot transfer this worker's unsupported control-state layout")
		}
		base := workspace
		if retainedPath("/tmp") {
			base = "/tmp"
		}
		excludes := []string{}
		for _, mount := range mounts {
			relative, ok := upgradePathStripPrefix(mount.Destination, controlRoot)
			if ok && relative != "" {
				excludes = append(excludes, "./"+core.Text(relative))
			}
		}
		control = &controlState{
			Root:             controlRoot,
			StagingDirectory: core.Text(core.Join(base, ".mj-container-upgrade-"+operationID)),
			Excludes:         excludes,
		}
	}
	if control != nil && (record.State.Running || !parked) {
		probe := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", "tar --help 2>&1"}).
			WithPurpose("verify control-state transfer support")
		output, err := executor.Execute(&probe)
		if err != nil {
			return RetainedContainer{}, err
		}
		help := preflightLossy(output.Stdout)
		supported := output.Status == 0
		for _, option := range []string{"--one-file-system", "--unlink-first", "--strip-components", "--no-recursion", "--occurrence"} {
			if !strings.Contains(help, option) {
				supported = false
			}
		}
		if !supported {
			return RetainedContainer{}, storageUnavailable("this container lacks the tar support needed to preserve worker state; the source is unchanged")
		}
	}
	cachedCommand := host.Command([]string{host.Engine(), "image", "inspect", "--format", "{{.Id}}", targetImage}, "inspect selected upgrade image")
	cached, err := executor.Execute(&cachedCommand)
	if err != nil {
		return RetainedContainer{}, err
	}
	var preparedImage *string
	if cached.Status == 0 {
		text, err := upgradeUTF8(cached.Stdout)
		if err != nil {
			return RetainedContainer{}, err
		}
		id := strings.TrimSpace(text)
		preparedImage = &id
	} else {
		message := strings.ToLower(preflightLossy(cached.Stderr))
		if !(strings.Contains(message, "no such image") ||
			strings.Contains(message, "image not known") ||
			strings.Contains(message, "image not found")) {
			return RetainedContainer{}, fmt.Errorf("cannot inspect selected image: %s", message)
		}
	}
	currentImage := record.Config.Image
	if selected, ok := record.Config.Labels["dev.mj.container-image"]; ok {
		currentImage = selected
	} else if record.ImageName != "" {
		currentImage = record.ImageName
	}
	var selectedImageID *string
	if preparedImage != nil {
		selected := *preparedImage
		selectedImageID = &selected
	}
	var pidsLimit int64
	if hostConfig.PidsLimit != nil {
		pidsLimit = *hostConfig.PidsLimit
	}
	return RetainedContainer{
		Locator:              upgradeCloneLocator(locator),
		SourceID:             record.ID,
		Name:                 name,
		BackupName:           name + "-upgrade-" + operationID,
		currentImageID:       record.Image,
		CurrentImage:         currentImage,
		TargetImage:          targetImage,
		controlState:         control,
		ControlStateRestored: false,
		selectedImageID:      selectedImageID,
		PreparedImage:        preparedImage,
		ImagePinReserved:     false,
		OperationID:          operationID,
		mounts:               mounts,
		user:                 record.Config.User,
		environment:          environment,
		workingDirectory:     record.Config.WorkingDir,
		gpus:                 gpus,
		shmSize:              hostConfig.ShmSize,
		memory:               hostConfig.Memory,
		nanoCpus:             hostConfig.NanoCpus,
		pidsLimit:            pidsLimit,
		networkMode:          hostConfig.NetworkMode,
	}, nil
}

func mountConflict(destination string, retained string) core.Refusal {
	return core.RefusalPreconditionf("attachment %s overlaps %s", destination, retained).
		WithCode("container-mount-conflict")
}

// trimSha256Prefixes is Rust's `trim_start_matches("sha256:")`, which
// removes every leading repetition.
func trimSha256Prefixes(id string) string {
	for strings.HasPrefix(id, "sha256:") {
		id = id[len("sha256:"):]
	}
	return id
}

// ReplacementSize reports the limits selected by ApplySettings or retained
// from the inspected container. Partial or fractional limits have no recorded size.
func (r *RetainedContainer) ReplacementSize() core.SessionResourceAllocation {
	limits := inspectHost{NanoCpus: r.nanoCpus, Memory: r.memory}
	if size, known := limits.containerSize(); known {
		return size
	}
	return nil
}

// ReplacesSettings reports whether this is a settings change on the same
// image: explicit image upgrades only accept a different immutable image.
func (r *RetainedContainer) ReplacesSettings() bool {
	return r.selectedImageID != nil && trimSha256Prefixes(*r.selectedImageID) == trimSha256Prefixes(r.currentImageID)
}

// ApplySettings turns this plan into a settings change on the current image:
// applied are the attachments the running container has, change the ones
// and the allocation the replacement gets. workspace is a target-side path.
func (r *RetainedContainer) ApplySettings(applied []core.AdditionalMount, change *core.ContainerSettingsChange, workspace string, template *core.ContainerTemplate) error {
	overlaps := func(a, b string) bool { return upgradePathStartsWith(a, b) || upgradePathStartsWith(b, a) }
	protect := func(destination string) error {
		for _, path := range []string{workspace, "/var/lib/hel"} {
			if overlaps(destination, path) {
				return mountConflict(destination, path)
			}
		}
		return nil
	}
	containsMount := func(mounts []core.AdditionalMount, mount core.AdditionalMount) bool {
		return slices.ContainsFunc(mounts, func(candidate core.AdditionalMount) bool {
			return upgradeSameMount(candidate, mount)
		})
	}
	for _, mount := range applied {
		if containsMount(change.Mounts, mount) {
			continue
		}
		index := slices.IndexFunc(r.mounts, func(retained retainedMount) bool {
			return retained.Destination == core.Text(mount.Destination) &&
				retained.Kind == "bind" &&
				retained.Source == core.Text(mount.Source) &&
				retained.Writable == (mount.Access == core.MountAccessRw)
		})
		if index < 0 {
			return fmt.Errorf("the attached directory at %s no longer matches the running container", mount.Destination)
		}
		if err := protect(mount.Destination); err != nil {
			return err
		}
		if r.controlState != nil && upgradePathStartsWith(r.controlState.StagingDirectory, mount.Destination) {
			return mountConflict(mount.Destination, "the worker staging directory")
		}
		r.mounts = slices.Delete(r.mounts, index, index+1)
	}
	for _, mount := range change.Mounts {
		if containsMount(applied, mount) {
			continue
		}
		if err := protect(mount.Destination); err != nil {
			return err
		}
		for _, retained := range r.mounts {
			if overlaps(mount.Destination, retained.Destination) {
				return mountConflict(mount.Destination, retained.Destination)
			}
		}
		source := core.Text(mount.Source)
		destination := core.Text(mount.Destination)
		if strings.ContainsAny(source, ",\n") || strings.ContainsAny(destination, ",\n") {
			return fmt.Errorf("mount at %s cannot be represented safely for replacement", destination)
		}
		r.mounts = append(r.mounts, retainedMount{
			Kind:        "bind",
			Source:      source,
			Destination: destination,
			Writable:    mount.Access == core.MountAccessRw,
		})
	}
	if change.ResourceAllocation != nil {
		memory := core.AllocationMemory(change.ResourceAllocation)
		if memory > math.MaxInt64 {
			return errors.New("out of range integral type conversion attempted")
		}
		r.memory = int64(memory)
		cpus := core.AllocationCpus(change.ResourceAllocation)
		if cpus > math.MaxInt64 {
			return errors.New("out of range integral type conversion attempted")
		}
		if cpus > math.MaxInt64/1_000_000_000 {
			return errors.New("container CPU limit is too large")
		}
		r.nanoCpus = int64(cpus) * 1_000_000_000
	} else {
		var memory int64
		if template.Memory != nil {
			limit, err := core.ContainerMemoryLimit(*template.Memory)
			if err != nil {
				return err
			}
			memory = limit
		}
		r.memory = memory
		var nanoCpus int64
		if template.CPUs != nil {
			cpus, err := upgradeParseFloat(*template.CPUs)
			if err != nil {
				return err
			}
			nanos := float64(cpus * 1e9)
			if !(nanos >= 0 && nanos < float64(math.MaxInt64)) {
				return fmt.Errorf("invalid container CPU limit %s", core.RustDebugString(*template.CPUs))
			}
			nanoCpus = int64(math.Round(nanos))
		}
		r.nanoCpus = nanoCpus
	}
	prepared := r.currentImageID
	r.PreparedImage = &prepared
	selected := prepared
	r.selectedImageID = &selected
	r.TargetImage = r.CurrentImage
	return nil
}

// SettingsPreview is Preview for a settings change.
func (r *RetainedContainer) SettingsPreview(sessionID string, settings core.ContainerSettingsChange) core.ContainerUpgradePreview {
	preview := r.Preview(sessionID)
	preview.Settings = &settings
	preview.Available = true
	return preview
}

// Preview is what the upgrade confirmation shows.
func (r *RetainedContainer) Preview(sessionID string) core.ContainerUpgradePreview {
	available := r.CurrentImage != r.TargetImage
	if r.PreparedImage != nil {
		available = trimSha256Prefixes(*r.PreparedImage) != trimSha256Prefixes(r.currentImageID)
	}
	retainedMounts := make([]string, 0, len(r.mounts))
	for _, mount := range r.mounts {
		retainedMounts = append(retainedMounts, mount.Destination)
	}
	return core.ContainerUpgradePreview{
		Warning:           core.ContainerUpgradeWarning,
		Settings:          nil,
		SessionID:         sessionID,
		SourceContainerID: r.SourceID,
		CurrentImage:      r.CurrentImage,
		TargetImage:       r.TargetImage,
		CurrentImageID:    r.currentImageID,
		TargetImageID:     r.selectedImageID,
		Available:         available,
		RetainedMounts:    retainedMounts,
	}
}

// CaptureControlState copies only the stopped worker's private control tree.
// Every independent mount beneath it is excluded, including build caches.
func (r *RetainedContainer) CaptureControlState(executor core.CommandExecutor) error {
	state := r.controlState
	if state == nil {
		return nil
	}
	id, err := core.NewCommandID("capture")
	if err != nil {
		return err
	}
	next := fmt.Sprintf("%s/state.tar.%s", state.StagingDirectory, id)
	args := []string{
		"sh",
		"-c",
		`export LC_ALL=C; set -eu; mkdir -p -- "$1"; chmod -- 700 "$1"; shift; exec "$@"`,
		"mj-container-control-state",
		state.StagingDirectory,
		"tar",
		"--one-file-system",
	}
	for _, path := range state.Excludes {
		args = append(args, "--exclude", path)
	}
	args = append(args, "-C", state.Root, "-cf", next, ".")
	capture := core.LocatorCommand(core.SshTrafficClassBulk, &r.Locator, args).
		WithPurpose("capture stopped worker journal and harness state")
	output, err := executor.Execute(&capture)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("cannot transfer worker control state; source and storage retained: %s", preflightLossy(output.Stderr))
	}
	seal := core.LocatorCommand(core.SshTrafficClassBulk, &r.Locator, []string{
		"mv",
		"--",
		next,
		state.StagingDirectory + "/state.tar",
	}).WithPurpose("seal private control-state transfer")
	output, err = executor.Execute(&seal)
	if err != nil {
		return err
	}
	if _, err := CheckOutput(&seal, output); err != nil {
		return fmt.Errorf("cannot seal worker control-state transfer; source retained: %w", err)
	}
	return nil
}

// RestoreControlState extracts the captured control tree into the
// replacement, once.
func (r *RetainedContainer) RestoreControlState(executor core.CommandExecutor) error {
	state := r.controlState
	if state == nil {
		return nil
	}
	// A disconnected engine client may leave its extractor alive. The lock
	// and durable completion marker make every later extractor wait and then
	// skip, even after the new worker starts accepted work. Capture prefixes
	// every member with './'. Strip that component so --unlink-first never
	// tries to unlink the root '.' directory, then restore just that
	// directory's metadata without extracting files.
	const script = `export LC_ALL=C; set -eu; state=$1; root=$2; exec flock -x "$state/restore.lock" sh -c 'set -eu; [ ! -f "$1/restore-complete" ] || exit 0; mkdir -p -- "$2"; tar --unlink-first --strip-components=1 -C "$2" -xf "$1/state.tar"; tar --no-recursion --occurrence=1 -C "$2" -xf "$1/state.tar" .; touch "$1/restore-complete"' mj-control-restore "$state" "$root"`
	restore := core.LocatorCommand(core.SshTrafficClassBulk, &r.Locator, []string{
		"sh",
		"-c",
		script,
		"mj-container-control-state",
		state.StagingDirectory,
		state.Root,
	}).WithPurpose("transfer preserved worker journal and harness state")
	output, err := executor.Execute(&restore)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("cannot restore private worker state; source and all mounts retained: %s", preflightLossy(output.Stderr))
	}
	return nil
}

// SourceIsCurrent reports whether the container under this plan's name is
// still the confirmed source.
func (r *RetainedContainer) SourceIsCurrent(executor core.CommandExecutor) (bool, error) {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return false, err
	}
	record, err := inspect(&host, r.Name, executor)
	if err != nil {
		return false, err
	}
	return record != nil && record.ID == r.SourceID, nil
}

func (r *RetainedContainer) imagePin() string {
	return fmt.Sprintf("localhost/mj-container-upgrade/%s:%s", r.Name, r.OperationID)
}

// Release ends the operation even when Finish never ran. A renamed source
// may still be the only copy, so require this operation's replacement first.
func (r *RetainedContainer) Release(sessionID string, executor core.CommandExecutor) error {
	// The daemon records the reservation before Prepare, and nothing reaches
	// the host before Prepare, so an unreserved plan left nothing there.
	if !r.ImagePinReserved {
		return nil
	}
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return err
	}
	if host.Kind == core.ImageHostSshNitro {
		return r.nitroRelease(&host, executor)
	}
	replacement, err := inspect(&host, r.Name, executor)
	if err == nil && replacement != nil && replacement.ID != r.SourceID {
		if op, ok := replacement.Config.Labels["dev.mj.container-upgrade"]; ok && op == r.OperationID {
			if err = owned(replacement, sessionID); err == nil {
				err = r.retireBackup(&host, sessionID, "backup", executor)
			}
		}
	}
	return errors.Join(err, r.releaseImagePin(host, executor))
}

func (r *RetainedContainer) releaseImagePin(host core.ImageHost, executor core.CommandExecutor) error {
	pin := r.imagePin()
	inspectPin := host.Command([]string{host.Engine(), "image", "inspect", "--format", "{{.Id}}", pin}, "inspect private upgrade image pin")
	inspected, err := executor.Execute(&inspectPin)
	if err != nil {
		return err
	}
	if inspected.Status != 0 {
		message := preflightASCIILower(preflightLossy(inspected.Stderr))
		if !(strings.Contains(message, "no such image") ||
			strings.Contains(message, "image not known") ||
			strings.Contains(message, "image not found")) {
			return fmt.Errorf("cannot inspect private upgrade image pin: %s", message)
		}
		return nil
	}
	text, err := upgradeUTF8(inspected.Stdout)
	if err != nil {
		return err
	}
	image := strings.TrimSpace(text)
	if r.PreparedImage != nil && trimSha256Prefixes(image) != trimSha256Prefixes(*r.PreparedImage) {
		return errors.New("private upgrade image pin changed ownership")
	}
	var args []string
	if host.Engine() == "podman" {
		args = []string{"untag", image, pin}
	} else {
		args = []string{"image", "rm", "--force", "--no-prune", pin}
	}
	_, err = checked(&host, args, executor)
	return err
}

// Prepare pulls and pins the target image. Before the replacement is committed
// it also checks that the image can receive the control state. A committed
// upgrade passed that check and cannot be cancelled, so a new reason to refuse
// could only keep the session from coming back.
func (r *RetainedContainer) Prepare(committed bool, executor core.CommandExecutor) error {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return err
	}
	if r.PreparedImage == nil {
		if err := r.pullTargetImage(&host, executor); err != nil {
			return err
		}
	}
	if host.Kind == core.ImageHostSshNitro {
		return r.nitroStage(&host, executor)
	}
	if _, err := checked(&host, []string{"image", "tag", *r.PreparedImage, r.imagePin()}, executor); err != nil {
		return err
	}
	if r.controlState != nil && !committed {
		user := r.user
		if user == "" {
			user = "0"
		}
		output, err := r.runImageCheck(&host, []string{"--user", user}, controlStateImageCheck, executor)
		if err != nil {
			return err
		}
		// Only the first line is the check's answer: `mkdir` may print too.
		answer, _, _ := strings.Cut(preflightLossy(output.Stdout), "\n")
		if missing := strings.Fields(answer); len(missing) != 0 {
			return r.MissingInPreparedImage(nil, missing...)
		}
	}
	return nil
}

// controlStateImageCheck prints one line with the commands the image lacks for
// receiving the control state, empty when it has them all. Only a check that
// could look for them all and then fails exits nonzero.
const controlStateImageCheck = `missing=
for name in tar flock mkdir; do command -v "$name" >/dev/null || missing="$missing $name"; done
echo "$missing"
[ -z "$missing" ] || exit 0
mkdir -p /var/lib/hel && test -w /var/lib/hel || { echo "the container's user cannot write to /var/lib/hel" >&2; exit 1; }`

// MissingImageCommands reports commands that the image of a replacement must
// contain and does not. The caller knows whether the upgrade can still be
// cancelled, so it writes the guidance for the user.
type MissingImageCommands struct {
	Image    string
	Commands []string
	// SearchPath is the PATH that the replacement takes over from the old
	// container, or nil when the image's own applies.
	SearchPath *string
	cause      error
}

func (m *MissingImageCommands) Error() string {
	text := fmt.Sprintf("image %s has no working copy of: %s", m.Image, strings.Join(m.Commands, ", "))
	if m.SearchPath != nil {
		text += fmt.Sprintf(" (searched the old container's PATH %q)", *m.SearchPath)
	}
	if m.cause != nil {
		text += ": " + m.cause.Error()
	}
	return text
}

// runImageCheck runs a shell script in a temporary container of the pinned
// image. It searches the PATH that the replacement will have, so it finds the
// commands that the replacement will find in the image. It does not have the
// session's mounts, which its running container still uses, so it cannot find
// a command that exists only on one of them (#2407). The script must print a
// line before anything in it can exit 127: an engine exits 127 when the image
// has no `sh`, and the output tells the two apart.
func (r *RetainedContainer) runImageCheck(host *core.ImageHost, options []string, script string, executor core.CommandExecutor) (core.CommandOutput, error) {
	args := append([]string{"run", "--rm", "--entrypoint", "sh"}, options...)
	if path := r.retainedPath(); path != nil {
		args = append(args, "--env", "PATH="+*path)
	}
	output, err := checked(host, append(args, *r.PreparedImage, "-c", script), executor)
	if err != nil {
		if output.Status == 127 && len(output.Stdout) == 0 {
			err = r.MissingInPreparedImage(err, "sh")
		}
		return core.CommandOutput{}, err
	}
	return output, nil
}

// InspectPreparedImage reads the pinned image of a Nitro replacement.
func (r *RetainedContainer) InspectPreparedImage(executor core.CommandExecutor) ([]byte, error) {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return nil, err
	}
	if r.PreparedImage == nil {
		return nil, errors.New("container image has not been prepared")
	}
	out, err := checked(&host, []string{"image", "inspect", trimSha256Prefixes(*r.PreparedImage)}, executor)
	return out.Stdout, err
}

// RunInPreparedImage runs a shell script in a temporary container of the
// pinned image, with the replacement's user. The script follows
// runImageCheck's rule about its first line.
func (r *RetainedContainer) RunInPreparedImage(script string, executor core.CommandExecutor) (core.CommandOutput, error) {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if r.PreparedImage == nil {
		return core.CommandOutput{}, errors.New("container image has not been prepared")
	}
	options := []string{"--pull=never"}
	if r.user != "" {
		options = append(options, "--user", r.user)
	}
	return r.runImageCheck(&host, options, script, executor)
}

// MissingInPreparedImage is the error for commands of which a check of the
// pinned image found no working copy. The cause, if known, is for the log.
func (r *RetainedContainer) MissingInPreparedImage(cause error, commands ...string) error {
	return &MissingImageCommands{Image: r.TargetImage, Commands: commands, SearchPath: r.retainedPath(), cause: cause}
}

// retainedPath is the PATH that the replacement takes over from the old
// container, even an empty one. It is nil when the old container set none, so
// the image's own applies.
func (r *RetainedContainer) retainedPath() *string {
	var path *string
	for _, assignment := range r.environment {
		if value, found := strings.CutPrefix(assignment, "PATH="); found {
			path = &value
		}
	}
	return path
}

// pullTargetImage downloads the target image and records its immutable
// identity, holding the image's pull gate for the download (Rust holds the
// guard for the rest of the `if` block in Prepare).
func (r *RetainedContainer) pullTargetImage(host *core.ImageHost, executor core.CommandExecutor) error {
	lock := ImagePullMutex(host, r.TargetImage)
	pull, err := HoldImagePull(lock, executor.CancellationRequested, func() {})
	if err != nil {
		return err
	}
	defer pull.Release()
	if _, err := checked(host, []string{"pull", r.TargetImage}, executor); err != nil {
		return err
	}
	output, err := checked(host, []string{"image", "inspect", "--format", "{{.Id}}", r.TargetImage}, executor)
	if err != nil {
		return err
	}
	text, err := upgradeUTF8(output.Stdout)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(text)
	if id == "" {
		return errors.New("image preparation returned no immutable image identity")
	}
	r.PreparedImage = &id
	return nil
}

// Replace is idempotent after the durable replacement boundary. The stopped
// source remains a rollback resource until the new worker is ready.
func (r *RetainedContainer) Replace(sessionID string, instance string, executor core.CommandExecutor) error {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return err
	}
	if r.PreparedImage == nil {
		return errors.New("container image has not been prepared")
	}
	image := *r.PreparedImage
	if host.Kind == core.ImageHostSshNitro {
		if err := r.nitroReplace(&host, sessionID, executor); err != nil {
			return err
		}
		return InitializeContainerHome(&r.Locator, executor)
	}
	current, err := inspect(&host, r.Name, executor)
	if err != nil {
		return err
	}
	if current != nil {
		if err := owned(current, sessionID); err != nil {
			return err
		}
		if operation, ok := current.Config.Labels["dev.mj.container-upgrade"]; ok && operation == r.OperationID {
			if !current.State.Running {
				if current.State.mayRunProcesses() {
					if err := checkedContainerStateChange(&host, "kill", current.ID, containerStateGoalNotRunning, executor); err != nil {
						return err
					}
				}
				if _, err := checked(&host, []string{"start", r.Name}, executor); err != nil {
					return err
				}
			}
			return InitializeContainerHome(&r.Locator, executor)
		}
		if current.ID != r.SourceID {
			return errors.New("container identity changed since upgrade confirmation; refusing replacement")
		}
		if current.State.mayRunProcesses() {
			if err := checkedContainerStateChange(&host, "kill", r.SourceID, containerStateGoalNotRunning, executor); err != nil {
				return err
			}
		}
		if _, err := checked(&host, []string{"rename", r.SourceID, r.BackupName}, executor); err != nil {
			return err
		}
	}
	if r.ControlStateRestored {
		return errors.New("replacement container is missing after its worker state was restored; retaining the source and refusing to replay older work")
	}
	backup, err := inspect(&host, r.BackupName, executor)
	if err != nil {
		return err
	}
	if backup == nil {
		return errors.New("retained source container disappeared; refusing to create another worker")
	}
	if err := owned(backup, sessionID); err != nil {
		return err
	}
	if backup.ID != r.SourceID {
		return errors.New("retained source identity changed")
	}
	// A sub-agent's wake that found the container stopped may have started it
	// by name just before the rename. It runs no worker: the wake is refused
	// before it launches one.
	if backup.State.mayRunProcesses() {
		if err := checkedContainerStateChange(&host, "kill", r.SourceID, containerStateGoalNotRunning, executor); err != nil {
			return err
		}
	}
	if err := core.ReachTestHook("container_upgrade_source_retained_before_replacement"); err != nil {
		return err
	}
	for _, mount := range r.mounts {
		if mount.Kind == "volume" {
			if _, err := checked(&host, []string{"volume", "inspect", mount.Source}, executor); err != nil {
				return err
			}
		}
	}
	args := []string{
		"run",
		"--detach",
		"--name",
		r.Name,
		"--pull=never",
		"--init",
		"--stop-signal=KILL",
	}
	for _, capability := range containerCapabilities(host.Engine()) {
		args = append(args, "--cap-add="+capability)
	}
	for _, option := range containerSecurityOpts(host.Engine()) {
		args = append(args, "--security-opt", option)
	}
	args = append(args, managedResourceIdentityArgs(managedResourceKindContainer, sessionID, instance)...)
	args = append(args,
		"--label", "dev.mj.container-upgrade="+r.OperationID,
		"--label", "dev.mj.container-image="+r.TargetImage,
	)
	if r.user != "" {
		args = append(args, "--user", r.user)
	}
	if r.workingDirectory != "" {
		args = append(args, "--workdir", r.workingDirectory)
	}
	// The CLI reads environment files on its own host, without changing
	// HOME or putting values in argv. SSH hosts read their forwarded stdin.
	var input []byte
	for _, assignment := range r.environment {
		if err := validateRetainedEnvironment(assignment); err != nil {
			return err
		}
		input = append(input, assignment...)
		input = append(input, '\n')
	}
	environmentPath := "/dev/stdin"
	environmentOnStdin := true
	// dropEnvironment removes the private environment file. Repeating it is
	// safe.
	dropEnvironment := func() {}
	switch host.Kind {
	case core.ImageHostSshPodman, core.ImageHostSshDocker:
	default:
		staging, err := core.CreateSecretStaging()
		if err != nil {
			return fmt.Errorf("create private container environment file: %w", err)
		}
		dropEnvironment = func() { core.RemoveAllLeftover(staging, core.LeftoverSecret) }
		defer dropEnvironment()
		environmentPath, environmentOnStdin = filepath.Join(staging, "environment"), false
		if err := os.WriteFile(environmentPath, input, 0o600); err != nil {
			return fmt.Errorf("write private container environment: %w", err)
		}
	}
	args = append(args, "--env-file", environmentPath)
	if r.networkMode != "" {
		args = append(args, "--network", r.networkMode)
	}
	// The source's limits were enforceable when it was created; the host may
	// have stopped delegating their controllers since.
	dropped := UnenforceableContainerLimits(&host, nil, func(limit CgroupLimit) bool {
		switch limit {
		case CgroupLimitMemory:
			return r.memory > 0
		default:
			return r.nanoCpus > 0
		}
	}, executor)
	if r.gpus != nil {
		gpuArgs, err := containerGpuArgs(host.Engine(), *r.gpus)
		if err != nil {
			return err
		}
		args = append(args, gpuArgs...)
	}
	if r.shmSize > 0 {
		shmArgs, err := containerShmSizeArgs(host.Engine(), r.shmSize)
		if err != nil {
			return err
		}
		args = append(args, shmArgs...)
	}
	if r.memory > 0 && !slices.Contains(dropped, CgroupLimitMemory) {
		args = append(args, "--memory", strconv.FormatInt(r.memory, 10))
	}
	if r.nanoCpus > 0 && !slices.Contains(dropped, CgroupLimitCPU) {
		args = append(args, "--cpus", strconv.FormatFloat(float64(r.nanoCpus)/1e9, 'f', -1, 64))
	}
	args = append(args, "--pids-limit", strconv.FormatInt(r.pidsLimit, 10))
	for _, mount := range r.mounts {
		readonly := ""
		if !mount.Writable {
			readonly = ",readonly"
		}
		args = append(args, "--mount", fmt.Sprintf("type=%s,source=%s,target=%s%s", mount.Kind, mount.Source, mount.Destination, readonly))
	}
	args = append(args, "--entrypoint", "sh", image, "-c", KeepaliveScript)
	args = append([]string{host.Engine()}, args...)
	command := host.Command(args, "start replacement on retained storage")
	if environmentOnStdin {
		command = command.WithSensitiveStdin(input)
	}
	result, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	dropEnvironment()
	if result.Status != 0 {
		detail := preflightLossy(result.Stderr)
		failure := fmt.Errorf("replacement start failed; source and all storage retained: %s%s",
			strings.TrimRightFunc(detail, unicode.IsSpace), core.CdiGpuRemediationHint(detail))
		for _, mount := range r.mounts {
			if mount.Kind == "bind" &&
				(strings.Contains(detail, fmt.Sprintf("statfs %s: no such file or directory", mount.Source)) ||
					strings.Contains(detail, fmt.Sprintf("bind source path does not exist: %s", mount.Source))) {
				return core.RefusalPreconditionf(
					"The bind source for %s is missing. Recreate the source to retry this replacement, or remove the mount before the next container creation.",
					mount.Destination).Final().Wrap(failure)
			}
		}
		return failure
	}
	return InitializeContainerHome(&r.Locator, executor)
}

// RetireForDestroy removes the stopped source and releases the image pin.
// Either resource may still exist after an interrupted destroy.
func (r *RetainedContainer) RetireForDestroy(sessionID string, executor core.CommandExecutor) error {
	// As in Release: an unreserved plan never reached the host.
	if !r.ImagePinReserved {
		return nil
	}
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return err
	}
	if host.Kind == core.ImageHostSshNitro {
		// VM deletion removes the pin and set-aside disk. After an interrupted
		// swap, release refuses to remove that disk if it is the only root.
		return nil
	}
	return errors.Join(r.retireBackup(&host, sessionID, "backup", executor), r.releaseImagePin(host, executor))
}

func (r *RetainedContainer) retireBackup(host *core.ImageHost, sessionID, role string, executor core.CommandExecutor) error {
	if err := finishContainerRemoval(host, r.SourceID, sessionID, executor); err != nil {
		return err
	}
	backup, err := inspect(host, r.BackupName, executor)
	if err != nil || backup == nil {
		return err
	}
	if err := owned(backup, sessionID); err != nil {
		return err
	}
	if backup.ID != r.SourceID || backup.State.mayRunProcesses() {
		return fmt.Errorf("refusing to retire a changed or running %s", role)
	}
	return checkedContainerStateChange(host, "rm", r.SourceID, containerStateGoalAbsent, executor)
}

// Finish retires the source and the control-state transfer once the
// replacement's worker is ready.
func (r *RetainedContainer) Finish(sessionID string, executor core.CommandExecutor) error {
	host, _, err := hostAndName(&r.Locator)
	if err != nil {
		return err
	}
	replacement, err := inspect(&host, r.Name, executor)
	if err != nil {
		return err
	}
	if replacement == nil {
		return errors.New("replacement container disappeared")
	}
	if err := owned(replacement, sessionID); err != nil {
		return err
	}
	if operation, ok := replacement.Config.Labels["dev.mj.container-upgrade"]; !ok || operation != r.OperationID {
		return errors.New("replacement ownership changed")
	}
	if host.Kind == core.ImageHostSshNitro {
		if err := r.nitroRelease(&host, executor); err != nil {
			return err
		}
	} else if err := r.retireBackup(&host, sessionID, "source", executor); err != nil {
		return err
	}
	if state := r.controlState; state != nil {
		cleanup := core.LocatorCommand(core.SshTrafficClassControl, &r.Locator, []string{
			"sh",
			"-c",
			`set -eu; [ -f "$1/restore-complete" ] || exit 0; rm -f -- "$1/state.tar" "$1"/state.tar.capture-*`,
			"mj-control-transfer-cleanup",
			state.StagingDirectory,
		}).WithPurpose("retire completed private control-state transfer")
		output, err := executor.Execute(&cleanup)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return errors.New("cannot retire completed private control-state transfer")
		}
	}
	return nil
}

// The Nitro engine replaces the root disk of the one VM in place. Two VMs
// may not list a volume (two kernels would corrupt its ext4 image), so the
// Podman sequence of renaming the source and creating a second container on
// its volumes has no engine equivalent. The engine's `replace-root` verbs
// keep the same guarantees: the old root disk stays beside the new one until
// `release`, the staged image is pinned against `image prune`, every step is
// repeatable, and the VM's id changes at the swap, so SourceIsCurrent and
// the label check in Replace tell source from replacement as they do for
// Podman.

func (r *RetainedContainer) nitroVerb(verb string, extra []string) []string {
	args := []string{"container", "replace-root", verb, "--operation", r.OperationID}
	args = append(args, extra...)
	return append(args, r.Name)
}

// nitroStage pins the prepared image in the VM's record. Unlike the Podman
// tag, the pin cannot outlive the VM. The engine also checks the image's root
// filesystem for what the control-state transfer needs (the Podman
// preflight's `run --rm` probe) and refuses before anything is stopped.
func (r *RetainedContainer) nitroStage(host *core.ImageHost, executor core.CommandExecutor) error {
	if r.PreparedImage == nil {
		return errors.New("container image has not been prepared")
	}
	var extra []string
	for _, label := range []string{"dev.mj.container-upgrade=" + r.OperationID, "dev.mj.container-image=" + r.TargetImage} {
		extra = append(extra, "--label", label)
	}
	args := append(r.nitroVerb("stage", extra), trimSha256Prefixes(*r.PreparedImage))
	_, err := checked(host, args, executor)
	return err
}

// nitroRelease ends the operation: drops the previous root disk once the
// replacement is swapped in, or just the pin when it never was. Repeating it
// is safe.
func (r *RetainedContainer) nitroRelease(host *core.ImageHost, executor core.CommandExecutor) error {
	_, err := checked(host, r.nitroVerb("release", nil), executor)
	return err
}

func (r *RetainedContainer) nitroReplace(host *core.ImageHost, sessionID string, executor core.CommandExecutor) error {
	current, err := inspect(host, r.Name, executor)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("the session's sandbox is missing; refusing to create another worker over its volumes")
	}
	if err := owned(current, sessionID); err != nil {
		return err
	}
	if operation, ok := current.Config.Labels["dev.mj.container-upgrade"]; ok && operation == r.OperationID {
		if !current.State.Running {
			if _, err := checked(host, []string{"start", r.Name}, executor); err != nil {
				return err
			}
		}
		return nil
	}
	if current.ID != r.SourceID {
		return errors.New("container identity changed since upgrade confirmation; refusing replacement")
	}
	if r.ControlStateRestored {
		return errors.New("replacement container is missing after its worker state was restored; retaining the source and refusing to replay older work")
	}
	if current.State.Running {
		// The worker is already stopped. A stop gives the guest the chance to
		// flush the volumes, which hold the captured control state.
		if _, err := checked(host, []string{"stop", "--time", "0", r.Name}, executor); err != nil {
			return err
		}
	}
	if err := core.ReachTestHook("container_upgrade_source_retained_before_replacement"); err != nil {
		return err
	}
	if _, err := checked(host, r.nitroVerb("apply", nil), executor); err != nil {
		return err
	}
	_, err = checked(host, []string{"start", r.Name}, executor)
	return err
}

type containerStateGoal int

const (
	containerStateGoalNotRunning containerStateGoal = iota
	containerStateGoalAbsent
)

func checkedContainerStateChange(host *core.ImageHost, verb string, containerID string, goal containerStateGoal, executor core.CommandExecutor) error {
	// Podman exits nonzero when a dead exec session's conmon never wrote its
	// exit file, even though the container did stop; the state decides.
	command := host.Command([]string{host.Engine(), verb, containerID}, "upgrade container while retaining storage")
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	inspected, err := inspect(host, containerID, executor)
	if err != nil {
		return err
	}
	var achieved bool
	switch goal {
	case containerStateGoalNotRunning:
		achieved = inspected == nil || !inspected.State.mayRunProcesses()
	case containerStateGoalAbsent:
		achieved = inspected == nil
	}
	if achieved {
		warning := strings.TrimSpace(preflightLossy(output.Stderr))
		if output.Status != 0 || warning != "" {
			slog.Warn("container state-change command succeeded by post-command state",
				"container_id", containerID, "verb", verb, "status", output.Status, "stderr", warning)
		}
		return nil
	}
	detail := CommandErrorDetail(output.Stderr)
	if detail == "" {
		detail = fmt.Sprintf("`%s` exited with status %d and did not change the container's state", verb, output.Status)
	}
	return fmt.Errorf("container upgrade failed; storage retained: %s", detail)
}

// checked runs an engine command. A failure also returns the command's output,
// for a caller that reads its status.
func checked(host *core.ImageHost, args []string, executor core.CommandExecutor) (core.CommandOutput, error) {
	args = append([]string{host.Engine()}, args...)
	command := host.Command(args, "upgrade container while retaining storage")
	output, err := executor.Execute(&command)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if _, err := CheckOutput(&command, output); err != nil {
		return output, fmt.Errorf("container upgrade failed; storage retained: %w", err)
	}
	return output, nil
}

// ContainerUpgradeTestPlan is a confirmed upgrade of a local Podman session
// container, for tests.
func ContainerUpgradeTestPlan(sessionID string) RetainedContainer {
	name, err := core.ResourceName(sessionID)
	if err != nil {
		panic(err)
	}
	prepared := "sha256:target"
	selected := "sha256:target"
	return RetainedContainer{
		Locator: core.TargetsTargetLocator{
			Kind:        core.TargetsTargetLocatorLocalPodman,
			ContainerID: name,
			WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
				Kind: core.TargetsPodmanWorkspaceLocatorVolume,
				Name: name + "-workspace",
			},
		},
		SourceID:         "source-container",
		Name:             name,
		BackupName:       name + "-upgrade-upgrade-test",
		CurrentImage:     "session-base:2.51.0",
		currentImageID:   "sha256:source",
		TargetImage:      "session-base:2.52.0",
		PreparedImage:    &prepared,
		ImagePinReserved: false,
		selectedImageID:  &selected,
		controlState: &controlState{
			Root:             "/var/lib/hel",
			StagingDirectory: "/tmp/.mj-container-upgrade-test",
			Excludes:         []string{},
		},
		ControlStateRestored: false,
		OperationID:          "upgrade-test",
		mounts: []retainedMount{{
			Kind:        "volume",
			Source:      name + "-workspace",
			Destination: "/workspace",
			Writable:    true,
		}},
		user:             "0:0",
		environment:      []string{},
		workingDirectory: "/workspace",
		gpus:             nil,
		shmSize:          0,
		memory:           0,
		nanoCpus:         0,
		pidsLimit:        16384,
		networkMode:      "bridge",
	}
}

// retainedVolumeExists proves absence before creating, and ownership before
// reattaching. Engine failure never turns surviving workspace data into a
// checkpoint restore.
func retainedVolumeExists(host *core.ImageHost, name string, session string, executor core.CommandExecutor) (bool, error) {
	command := host.Command([]string{host.Engine(), "volume", "inspect", name}, "inspect retained legacy volume")
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		message := preflightASCIILower(preflightLossy(output.Stderr))
		if !(strings.Contains(message, "no such volume") || strings.Contains(message, "no volume with name")) {
			return false, fmt.Errorf("cannot establish retained volume absence: %s; checkpoint and storage retained", message)
		}
		return false, nil
	}
	var records []any
	if err := json.Unmarshal(output.Stdout, &records); err != nil {
		return false, err
	}
	if len(records) == 0 {
		return false, errors.New("volume inspection is empty")
	}
	record, _ := records[0].(map[string]any)
	labels, _ := record["Labels"].(map[string]any)
	recordName, nameOK := record["Name"].(string)
	managed, managedOK := labels["dev.mj.managed"].(string)
	owner, ownerOK := labels["dev.mj.session"].(string)
	if !(nameOK && recordName == name && managedOK && managed == "true" && ownerOK && owner == session) {
		return false, errors.New("legacy volume ownership changed; refusing checkpoint restore over retained storage")
	}
	return true, nil
}

func retainLegacyVolume(host *core.ImageHost, name string, session string, executor core.CommandExecutor) (bool, error) {
	existed, err := retainedVolumeExists(host, name, session, executor)
	if err != nil || existed {
		return existed, err
	}
	if _, err := checked(host, []string{"volume", "create", "--label=dev.mj.managed=true", "--label=dev.mj.session=" + session, name}, executor); err != nil {
		return false, err
	}
	exists, err := retainedVolumeExists(host, name, session, executor)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, errors.New("cannot verify created volume ownership")
	}
	return false, nil
}

// RetainedWorkspaceVolumeExists is read-only evidence for Resume; the
// replacement uses this same volume owner.
func RetainedWorkspaceVolumeExists(locator *core.TargetsTargetLocator, session string, executor core.CommandExecutor) (bool, error) {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		if locator.WorkspaceStorage.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorVolume {
			host, _, err := hostAndName(locator)
			if err != nil {
				return false, err
			}
			return retainedVolumeExists(&host, locator.WorkspaceStorage.Name, session, executor)
		}
	default:
	}
	return false, nil
}

// RecoverRemovedContainer is recovery only for a shipped recreation that
// already removed its source. Existing workspace storage wins over the
// archive, even if it contains files the archive never covered. No failure
// cleanup removes any storage. It reports whether the repositories must be
// restored from the checkpoint.
func RecoverRemovedContainer(locator *core.TargetsTargetLocator, template *core.TargetsContainerTemplate, sessionID string, instance string, mounts []core.AdditionalMount, workspace string, requireExistingWorkspace bool, executor core.CommandExecutor) (bool, error) {
	host, name, err := hostAndName(locator)
	if err != nil {
		return false, err
	}
	if requireExistingWorkspace {
		// The user's Resume replaces a container whose removal was
		// interrupted. Its workspace is in the storage that is kept.
		if err := finishContainerRemoval(&host, name, sessionID, executor); err != nil {
			return false, err
		}
	}
	existing, err := inspect(&host, name, executor)
	if err != nil {
		return false, err
	}
	if existing != nil {
		return false, errors.New("legacy recovery target already exists")
	}
	var storage *core.TargetsPodmanWorkspaceLocator
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		storage = &locator.WorkspaceStorage
	default:
	}
	var restoreRepositories bool
	switch {
	case storage != nil && storage.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorVolume:
		if requireExistingWorkspace {
			exists, err := retainedVolumeExists(&host, storage.Name, sessionID, executor)
			if err != nil {
				return false, err
			}
			if !exists {
				return false, errors.New("retained workspace disappeared before replacement; no storage was created or removed; retry Resume")
			}
			restoreRepositories = false
		} else {
			existed, err := retainLegacyVolume(&host, storage.Name, sessionID, executor)
			if err != nil {
				return false, err
			}
			restoreRepositories = !existed
		}
	case storage != nil && storage.EffectiveKind() == core.TargetsPodmanWorkspaceLocatorHostPath:
		command := requireDirectory(&host, []string{
			"sh",
			"-c",
			`test -d "$1"`,
			"mj-retained-workspace",
			storage.Path,
		}, storage.Path, "find surviving helper workspace")
		result, err := executor.Execute(&command)
		if err != nil {
			return false, err
		}
		if result.Status != 0 {
			return false, errors.New("legacy helper workspace is absent or inaccessible; checkpoint retained; restore the helper resource before retrying")
		}
		restoreRepositories = false
	default:
		var chosen *core.AdditionalMount
		chosenDepth := -1
		for i := range mounts {
			mount := &mounts[i]
			if !(upgradePathStartsWith(workspace, mount.Destination) || upgradePathStartsWith(mount.Destination, workspace)) {
				continue
			}
			// Rust's max_by_key keeps the last of equally deep mounts.
			if depth := upgradePathComponentCount(mount.Destination); depth >= chosenDepth {
				chosen, chosenDepth = mount, depth
			}
		}
		if chosen == nil {
			restoreRepositories = true
			break
		}
		if chosen.Access != core.MountAccessRw {
			return false, errors.New("legacy workspace uses an unsupported read-only or transient attachment; checkpoint retained")
		}
		// A surviving repository mounted inside the workspace also forbids a
		// whole-workspace archive restore.
		source := chosen.Source
		if rest, ok := upgradePathStripPrefix(workspace, chosen.Destination); ok {
			source = core.Join(chosen.Source, rest)
		}
		command := requireDirectory(&host, []string{"test", "-d", source}, source, "verify surviving legacy workspace attachment")
		result, err := executor.Execute(&command)
		if err != nil {
			return false, err
		}
		if result.Status != 0 {
			return false, errors.New("retained legacy workspace attachment is inaccessible; refusing checkpoint restore over its storage")
		}
		restoreRepositories = false
	}
	temporary := ContainerTemporaryVolumeName(name)
	if _, err := retainLegacyVolume(&host, temporary, sessionID, executor); err != nil {
		return false, err
	}
	// Captured historical mounts are retained; provisioning's destructive
	// error traps and repository clone plan are deliberately absent.
	args, err := containerRunArgs(host.Engine(), template, name, sessionID, instance, mounts, storage, workspace, false)
	if err != nil {
		return false, err
	}
	if _, err := checked(&host, args, executor); err != nil {
		return false, err
	}
	return restoreRepositories, nil
}

// requireDirectory is the command that succeeds only when path is a directory
// on the container host; args is its POSIX form.
func requireDirectory(host *core.ImageHost, args []string, path, purpose string) core.CommandSpec {
	command := host.Command(args, purpose)
	if host.SSH == nil {
		command = command.WithWindowsHostSteps(core.HostRequireDirectory{Path: path})
	}
	return command
}

// upgradeCloneLocator copies a locator without sharing its pointers or
// slices.
func upgradeCloneLocator(locator *core.TargetsTargetLocator) core.TargetsTargetLocator {
	clone := *locator
	clone.WorkspaceStorage.Helper = slices.Clone(locator.WorkspaceStorage.Helper)
	if locator.BorrowedFrom != nil {
		borrowed := *locator.BorrowedFrom
		clone.BorrowedFrom = &borrowed
	}
	if locator.SSH != nil {
		ssh := locator.SSH.Clone()
		clone.SSH = &ssh
	}
	if locator.WorkerID != nil {
		worker := *locator.WorkerID
		clone.WorkerID = &worker
	}
	return clone
}

// upgradeSameMount is Rust's derived AdditionalMount equality, which compares
// the paths by component.
func upgradeSameMount(a, b core.AdditionalMount) bool {
	return a.Access == b.Access &&
		slices.Equal(upgradePathComponents(a.Source), upgradePathComponents(b.Source)) &&
		slices.Equal(upgradePathComponents(a.Destination), upgradePathComponents(b.Destination))
}

// upgradePathComponents is Rust's `Path::components` for a target path: the
// root, then each name, with empty and `.` components after the first
// dropped. Target paths are POSIX; a Windows controller also splits on `\`.
func upgradePathComponents(path string) []string {
	separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	var components []string
	rest := path
	if rest != "" && separator(rune(rest[0])) {
		components = append(components, "/")
		rest = rest[1:]
	}
	for index, part := range strings.FieldsFunc(rest, separator) {
		if part == "." && (index != 0 || len(components) != 0 || !strings.HasPrefix(rest, ".")) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// upgradePathComponentCount is `Path::components().count()`.
func upgradePathComponentCount(path string) int {
	return len(upgradePathComponents(path))
}

// upgradePathStartsWith is Rust's `Path::starts_with`: whether base is a
// component prefix of path.
func upgradePathStartsWith(path, base string) bool {
	left, right := upgradePathComponents(path), upgradePathComponents(base)
	return len(right) <= len(left) && slices.Equal(left[:len(right)], right)
}

// upgradePathStripPrefix is Rust's `Path::strip_prefix`: the components of
// path after base, joined with `/`, or false when base is not a component
// prefix of path.
func upgradePathStripPrefix(path, base string) (string, bool) {
	if !upgradePathStartsWith(path, base) {
		return "", false
	}
	left, right := upgradePathComponents(path), upgradePathComponents(base)
	return strings.Join(left[len(right):], "/"), true
}

// upgradeUTF8 is Rust's `String::from_utf8`.
func upgradeUTF8(data []byte) (string, error) {
	if !utf8.Valid(data) {
		index := 0
		for index < len(data) {
			r, size := utf8.DecodeRune(data[index:])
			if r == utf8.RuneError && size <= 1 {
				break
			}
			index += size
		}
		return "", fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
	}
	return string(data), nil
}

// upgradeParseFloat is Rust's `str::parse::<f64>`, which takes decimal
// notation, `inf`, `infinity` and `nan`, but not Go's hexadecimal floats or
// digit separators.
func upgradeParseFloat(text string) (float64, error) {
	if strings.ContainsAny(text, "_xX") {
		return 0, errors.New("invalid float literal")
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, errors.New("invalid float literal")
	}
	return value, nil
}
