// Port of mj-targets/src/targets/preflight.rs.

package targets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// managedResourceKind is a kind of resource Hel owns for a session.
type managedResourceKind int

const (
	managedResourceKindContainer managedResourceKind = iota
)

// SetupSmokeInstance is the `dev.mj.instance` label on disposable setup
// smoke containers. `mj setup` and `mj doctor` run without a daemon, so there
// is no store identity to stamp; no instance owns these containers, and each
// smoke test removes its own.
const SetupSmokeInstance = "setup-smoke"

// managedResourceIdentityArgs builds command-line fragments that identify
// resources Hel owns for a session. instance is the owning daemon's
// ownership identity, resolved once by its controller guard; setup smoke
// tests pass SetupSmokeInstance.
func managedResourceIdentityArgs(kind managedResourceKind, sessionID string, instance string) []string {
	switch kind {
	case managedResourceKindContainer:
		return []string{
			"--label", core.SessionLabel + "=" + sessionID,
			"--label", core.ManagedLabel + "=true",
			"--label", core.InstanceLabel + "=" + instance,
		}
	}
	panic(fmt.Sprintf("unknown managed resource kind %d", kind))
}

// ContainerPreflight is what a passing container engine preflight found.
type ContainerPreflight struct {
	Version string
	// Warnings are non-fatal host configuration problems that can make
	// sessions fragile.
	Warnings []ContainerPreflightWarning
	Cgroups  CgroupCapabilities
}

// ContainerPreflightWarning is one non-fatal host configuration problem.
type ContainerPreflightWarning struct {
	Detail      string
	Remediation string
}

// Notice is the warning as one notice line.
func (w ContainerPreflightWarning) Notice() string {
	return w.Detail + " " + w.Remediation
}

// podmanHost is where the Podman prerequisite probes run: this host when ssh
// is nil (Rust PodmanHost::Local), else the SSH host (PodmanHost::Ssh).
//
// The same postconditions apply locally and over SSH; only the command
// wrapping and the wording of a failure differ.
type podmanHost struct {
	ssh *core.SshTarget
	// windows: this Windows computer, whose Podman engine is a virtual
	// machine that shares its drives.
	windows bool
}

// failure is the sentence opener for every failure raised by these probes.
func (h podmanHost) failure() string {
	if h.ssh == nil {
		return "Podman preflight failed"
	}
	return "Remote Podman preflight failed on " + h.ssh.Destination
}

// remediationScope is the prefix that says where a remediation must be
// applied.
func (h podmanHost) remediationScope() string {
	if h.ssh == nil {
		return ""
	}
	return fmt.Sprintf("On %s: ", h.ssh.Destination)
}

// command runs args (program first) on this host. It ports both of Rust's
// `command` and `command_owned`, which differ only in how they borrow args.
func (h podmanHost) command(args []string, purpose string) core.CommandSpec {
	var command core.CommandSpec
	if h.ssh == nil {
		command = core.NewCommandSpec(args[0], args[1:]).WithPurpose(purpose)
	} else {
		command = core.SSHValidationCommand(h.ssh, args, purpose)
	}
	return command.WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning})
}

// VerifyLocalPodman verifies the fast local preconditions for Hel's rootless
// Podman target.
//
// This intentionally never pulls an image. Image availability is verified by
// `mj doctor --smoke` and by the subsequent target creation command.
func VerifyLocalPodman(executor core.CommandExecutor) (ContainerPreflight, error) {
	if runtime.GOOS == "darwin" {
		return ContainerPreflight{}, PodmanUnsupportedOnMacos{}
	}
	return verifyPodman(podmanHost{windows: runtime.GOOS == "windows"}, executor)
}

// VerifyLocalDocker verifies that the Docker CLI can reach a Linux Docker
// daemon.
//
// Image and OverlayFS support are exercised by `mj doctor --smoke`; this fast
// probe runs before every launch and never pulls an image.
func VerifyLocalDocker(executor core.CommandExecutor) (ContainerPreflight, error) {
	return verifyDocker(nil, executor)
}

var localAppleContainerEnsure sync.Mutex

// sshAppleContainerRuntimeGates holds one gate per SSH destination while any
// caller holds it (Rust: a map of Weak references).
var sshAppleContainerRuntimeGates struct {
	sync.Mutex
	gates map[string]weak.Pointer[sync.Mutex]
}

func sshAppleContainerRuntimeGate(destination string) *sync.Mutex {
	sshAppleContainerRuntimeGates.Lock()
	defer sshAppleContainerRuntimeGates.Unlock()
	if sshAppleContainerRuntimeGates.gates == nil {
		sshAppleContainerRuntimeGates.gates = map[string]weak.Pointer[sync.Mutex]{}
	}
	gates := sshAppleContainerRuntimeGates.gates
	maps.DeleteFunc(gates, func(_ string, gate weak.Pointer[sync.Mutex]) bool { return gate.Value() == nil })
	if gate, ok := gates[destination]; ok {
		if held := gate.Value(); held != nil {
			return held
		}
	}
	gate := &sync.Mutex{}
	gates[destination] = weak.Make(gate)
	return gate
}

// appleContainerRuntimeGate is the local gate. Tests hold it to stand in for
// a concurrent caller.
func appleContainerRuntimeGate() *sync.Mutex {
	return &localAppleContainerEnsure
}

// appleContainerCommand builds the same probe locally or on the SSH host.
func appleContainerCommand(ssh *core.SshTarget, args []string, purpose string) core.CommandSpec {
	var command core.CommandSpec
	if ssh != nil {
		command = core.SSHValidationCommand(ssh, slices.Clone(args), purpose)
	} else {
		command = core.NewCommandSpec(args[0], args[1:]).WithPurpose(purpose)
	}
	return command.WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning})
}

func runAppleContainerCommand(ssh *core.SshTarget, args []string, purpose string, executor core.CommandExecutor) (core.CommandOutput, error) {
	command := appleContainerCommand(ssh, args, purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if ssh != nil && output.Status == 255 {
		return core.CommandOutput{}, fmt.Errorf("SSH failed on %s while trying to %s: %s", ssh.Destination, purpose, appleContainerOutput(&output))
	}
	return output, nil
}

// AppleContainerRuntime is what ensuring Apple's runtime did.
type AppleContainerRuntime int

const (
	// AppleContainerRuntimeRunning: the service was already answering health
	// checks.
	AppleContainerRuntimeRunning AppleContainerRuntime = iota
	// AppleContainerRuntimeStarted: the service was stopped, and Mjolnir
	// started it.
	AppleContainerRuntimeStarted
)

// EnsureAppleContainerRuntime serializes the check and start per host so
// concurrent launches cannot both register the same service. The start flag
// installs the default kernel if needed without prompting.
func EnsureAppleContainerRuntime(ssh *core.SshTarget, executor core.CommandExecutor) (AppleContainerRuntime, error) {
	gate := &localAppleContainerEnsure
	if ssh != nil {
		gate = sshAppleContainerRuntimeGate(ssh.Destination)
	}
	// Daemon shutdown can cancel a waiter even when a launch owns the gate.
	backoff := time.Millisecond
	for {
		if executor.CancellationRequested() {
			return 0, fmt.Errorf("%w while waiting to check Apple container runtime", core.ErrOperationCancelled)
		}
		if gate.TryLock() {
			break
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 50*time.Millisecond)
	}
	defer gate.Unlock()
	if executor.CancellationRequested() {
		return 0, fmt.Errorf("%w while checking Apple container runtime", core.ErrOperationCancelled)
	}

	status, err := AppleContainerRuntimeStatus(ssh, executor)
	if err != nil {
		return 0, err
	}
	switch status.Kind {
	case AppleContainerStatusRunning:
		return AppleContainerRuntimeRunning, nil
	case AppleContainerStatusBroken:
		return 0, fmt.Errorf("container system status failed with status %d: %s", status.Status, status.Detail)
	case AppleContainerStatusStopped:
	}

	output, err := runAppleContainerCommand(ssh, []string{"container", "system", "start", "--enable-kernel-install"},
		"start Apple container runtime", executor)
	if err != nil {
		return 0, err
	}
	if output.Status != 0 {
		return 0, fmt.Errorf("container system start failed with status %d: %s", output.Status, appleContainerOutput(&output))
	}

	status, err = AppleContainerRuntimeStatus(ssh, executor)
	if err != nil {
		return 0, err
	}
	switch status.Kind {
	case AppleContainerStatusRunning:
		return AppleContainerRuntimeStarted, nil
	case AppleContainerStatusStopped:
		return 0, fmt.Errorf("Apple container service is still stopped after start: %s", status.Detail)
	case AppleContainerStatusBroken:
		return 0, fmt.Errorf("container system status failed after start with status %d: %s", status.Status, status.Detail)
	}
	panic(fmt.Sprintf("unclassified Apple container status %d", status.Kind))
}

// AppleContainerStatusKind names an AppleContainerStatus variant.
type AppleContainerStatusKind int

const (
	AppleContainerStatusRunning AppleContainerStatusKind = iota
	AppleContainerStatusStopped
	AppleContainerStatusBroken
)

// AppleContainerStatus is what `container system status --format json`
// reports about the service. One struct with a kind field: Detail is set for
// Stopped and Broken, Status only for Broken.
type AppleContainerStatus struct {
	Kind   AppleContainerStatusKind
	Status int
	Detail string
}

// AppleContainerRuntimeStatus observes the service without changing it. An
// error means the service could not be queried, for example because SSH
// failed or the probe timed out.
func AppleContainerRuntimeStatus(ssh *core.SshTarget, executor core.CommandExecutor) (AppleContainerStatus, error) {
	output, err := runAppleContainerCommand(ssh, AppleContainerStatusProbe[:], "check Apple container runtime", executor)
	if err != nil {
		return AppleContainerStatus{}, err
	}
	// serde_json's Value indexing: any value but an object with a string
	// `status` reads as no state.
	var state *string
	var report any
	if json.Unmarshal(output.Stdout, &report) == nil {
		if object, ok := report.(map[string]any); ok {
			if text, ok := object["status"].(string); ok {
				state = &text
			}
		}
	}
	switch {
	case output.Status == 0 && state != nil && *state == "running":
		return AppleContainerStatus{Kind: AppleContainerStatusRunning}, nil
	case output.Status != 0 && state != nil && (*state == "unregistered" || *state == "stopped"):
		return AppleContainerStatus{Kind: AppleContainerStatusStopped, Detail: appleContainerOutput(&output)}, nil
	}
	return AppleContainerStatus{Kind: AppleContainerStatusBroken, Status: output.Status, Detail: appleContainerOutput(&output)}, nil
}

func appleContainerOutput(output *core.CommandOutput) string {
	stdout, stderr := preflightLossy(output.Stdout), preflightLossy(output.Stderr)
	var messages []string
	for _, message := range []string{strings.TrimSpace(stdout), strings.TrimSpace(stderr)} {
		if message != "" {
			messages = append(messages, message)
		}
	}
	if len(messages) == 0 {
		return stdout + stderr
	}
	return strings.Join(messages, "\n")
}

// VerifySSHDocker verifies that the Docker CLI on an SSH host can reach a
// Linux Docker daemon.
func VerifySSHDocker(ssh *core.SshTarget, executor core.CommandExecutor) (ContainerPreflight, error) {
	if err := core.ValidateSSH(ssh); err != nil {
		return ContainerPreflight{}, err
	}
	preflight, err := verifyDocker(ssh, executor)
	if err != nil {
		return ContainerPreflight{}, fmt.Errorf("Docker preflight on %s failed; run docker info on that SSH host: %w", ssh.Destination, err)
	}
	return preflight, nil
}

// The remote commands the Apple container check runs on an SSH host, in
// order. The machine probe sends the same command lines in its one batch.
var (
	PreflightPlatformProbe     = [2]string{"uname", "-sm"}
	AppleContainerMacosProbe   = [2]string{"sw_vers", "-productVersion"}
	AppleContainerVersionProbe = [2]string{"container", "--version"}
	AppleContainerStatusProbe  = [5]string{"container", "system", "status", "--format", "json"}
)

// ApplePlatformKind names an ApplePlatform variant.
type ApplePlatformKind int

const (
	ApplePlatformLinux ApplePlatformKind = iota
	ApplePlatformMacos
	ApplePlatformOther
)

// ApplePlatform is the platform a host runs. One struct with a kind field:
// Architecture and MajorVersion are set for Macos, Other for Other.
type ApplePlatform struct {
	Kind         ApplePlatformKind
	Architecture string
	MajorVersion uint32
	Other        string
}

func CurrentApplePlatform(executor core.CommandExecutor) ApplePlatform {
	switch runtime.GOOS {
	case "linux":
		return ApplePlatform{Kind: ApplePlatformLinux}
	case "darwin":
	default:
		// Rust's std::env::consts::OS, which spells every other platform as
		// Go does.
		return ApplePlatform{Kind: ApplePlatformOther, Other: runtime.GOOS}
	}
	var majorVersion uint32
	command := appleContainerCommand(nil, AppleContainerMacosProbe[:], "detect macOS version")
	if output, err := executor.Execute(&command); err == nil && output.Status == 0 {
		if major, ok := macosMajorVersion(output.Stdout); ok {
			majorVersion = major
		}
	}
	return ApplePlatform{Kind: ApplePlatformMacos, Architecture: preflightRustArch(), MajorVersion: majorVersion}
}

// preflightRustArch is Rust's std::env::consts::ARCH.
func preflightRustArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	}
	return runtime.GOARCH
}

func macosMajorVersion(output []byte) (uint32, bool) {
	if !utf8.Valid(output) {
		return 0, false
	}
	major, _, _ := strings.Cut(strings.TrimSpace(string(output)), ".")
	return preflightParseU32(major)
}

// AppleContainerObservationKind names an AppleContainerObservation variant.
type AppleContainerObservationKind int

const (
	AppleContainerObservationUnsupportedPlatform AppleContainerObservationKind = iota
	AppleContainerObservationNotInstalled
	AppleContainerObservationRunning
	AppleContainerObservationStopped
	AppleContainerObservationBroken
)

// AppleContainerObservation is what a host's Apple container installation
// looks like. One struct with a kind field: Detail is set for
// UnsupportedPlatform, NotInstalled and Broken, Version for Running, Status
// for Broken.
type AppleContainerObservation struct {
	Kind    AppleContainerObservationKind
	Detail  string
	Version string
	Status  int
}

func ObserveAppleContainer(platform *ApplePlatform, executor core.CommandExecutor) (AppleContainerObservation, error) {
	return observeAppleContainerOnHost(platform, nil, executor)
}

func ObserveSSHAppleContainer(ssh *core.SshTarget, executor core.CommandExecutor) (AppleContainerObservation, error) {
	if err := core.ValidateSSH(ssh); err != nil {
		return AppleContainerObservation{}, err
	}
	output, err := runAppleContainerCommand(ssh, PreflightPlatformProbe[:], "detect the Apple container host platform", executor)
	if err != nil {
		return AppleContainerObservation{}, err
	}
	if output.Status != 0 {
		return AppleContainerObservation{}, fmt.Errorf("uname -sm failed with status %d: %s", output.Status, appleContainerOutput(&output))
	}
	uname := preflightLossy(output.Stdout)
	platform, err := TargetPlatformParse(uname)
	if err != nil {
		return AppleContainerObservation{
			Kind:   AppleContainerObservationUnsupportedPlatform,
			Detail: fmt.Sprintf("%s reported %s: %v", ssh.Destination, core.RustDebugString(strings.TrimSpace(uname)), err),
		}, nil
	}
	return ObserveSSHAppleContainerOnPlatform(ssh, platform, executor)
}

// ObserveSSHAppleContainerOnPlatform observes an SSH host whose platform the
// caller has already probed.
func ObserveSSHAppleContainerOnPlatform(ssh *core.SshTarget, platform TargetPlatform, executor core.CommandExecutor) (AppleContainerObservation, error) {
	var host ApplePlatform
	switch platform.Os {
	case TargetOsLinux:
		host = ApplePlatform{Kind: ApplePlatformLinux}
	case TargetOsWindows:
		host = ApplePlatform{Kind: ApplePlatformOther, Other: "windows"}
	case TargetOsDarwin:
		var majorVersion uint32
		if platform.Architecture == "aarch64" {
			output, err := runAppleContainerCommand(ssh, AppleContainerMacosProbe[:], "detect the remote macOS release", executor)
			if err != nil {
				return AppleContainerObservation{}, err
			}
			if output.Status != 0 {
				return AppleContainerObservation{}, fmt.Errorf("sw_vers failed with status %d: %s", output.Status, appleContainerOutput(&output))
			}
			major, ok := macosMajorVersion(output.Stdout)
			if !ok {
				return AppleContainerObservation{}, fmt.Errorf("sw_vers printed an invalid macOS release: %s", appleContainerOutput(&output))
			}
			majorVersion = major
		}
		host = ApplePlatform{Kind: ApplePlatformMacos, Architecture: platform.Architecture, MajorVersion: majorVersion}
	}
	return observeAppleContainerOnHost(&host, ssh, executor)
}

func observeAppleContainerOnHost(platform *ApplePlatform, ssh *core.SshTarget, executor core.CommandExecutor) (AppleContainerObservation, error) {
	var unsupported string
	switch platform.Kind {
	case ApplePlatformLinux:
		unsupported = l10n.T("macOS only")
	case ApplePlatformOther:
		unsupported = l10n.F("macOS only (current platform: %s)", platform.Other)
	case ApplePlatformMacos:
		if architecture, err := NormalizeArchitecture(platform.Architecture); err != nil || architecture != "aarch64" {
			unsupported = l10n.T("Apple container requires Apple silicon; Intel Macs are unsupported.")
		} else if platform.MajorVersion < AppleContainerMinimumMacos {
			unsupported = l10n.F("Apple container requires macOS %d or newer (found %d).", AppleContainerMinimumMacos, platform.MajorVersion)
		}
	}
	if unsupported != "" {
		return AppleContainerObservation{Kind: AppleContainerObservationUnsupportedPlatform, Detail: unsupported}, nil
	}

	output, err := runAppleContainerCommand(ssh, AppleContainerVersionProbe[:], "check Apple container installation", executor)
	switch {
	case err != nil && ssh == nil && IsMissingCommand(err):
		return AppleContainerObservation{Kind: AppleContainerObservationNotInstalled, Detail: preflightRootCause(err).Error()}, nil
	case err != nil:
		return AppleContainerObservation{}, err
	case ssh != nil && output.Status == 127:
		return AppleContainerObservation{Kind: AppleContainerObservationNotInstalled, Detail: appleContainerOutput(&output)}, nil
	case output.Status != 0:
		return AppleContainerObservation{Kind: AppleContainerObservationBroken, Status: output.Status, Detail: appleContainerOutput(&output)}, nil
	}
	version := strings.TrimSpace(preflightLossy(output.Stdout))
	status, err := AppleContainerRuntimeStatus(ssh, executor)
	if err != nil {
		return AppleContainerObservation{}, err
	}
	switch status.Kind {
	case AppleContainerStatusRunning:
		return AppleContainerObservation{Kind: AppleContainerObservationRunning, Version: version}, nil
	case AppleContainerStatusStopped:
		return AppleContainerObservation{Kind: AppleContainerObservationStopped}, nil
	case AppleContainerStatusBroken:
		return AppleContainerObservation{Kind: AppleContainerObservationBroken, Status: status.Status, Detail: status.Detail}, nil
	}
	panic(fmt.Sprintf("unclassified Apple container status %d", status.Kind))
}

// preflightRootCause is anyhow's root_cause: the innermost wrapped error.
func preflightRootCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// preflightParseU32 is Rust's `str::parse::<u32>`: decimal digits with an
// optional leading `+`.
func preflightParseU32(text string) (uint32, bool) {
	text = strings.TrimPrefix(text, "+")
	if text == "" || strings.HasPrefix(text, "+") || strings.HasPrefix(text, "-") {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(value), true
}

// AppleContainerMinimumMacos is the oldest macOS release Apple's official
// signed `container` package supports.
const AppleContainerMinimumMacos uint32 = 26

// DockerAttachmentMode is the attachment mode verified by the Docker smoke
// test and used at launch: the copy-on-write overlay, or read-only
// attachments for Reason.
type DockerAttachmentMode struct {
	ReadOnly bool
	Reason   string
}

const dockerVMShareReason = "Docker runs in a VM that reaches host directories through a file share, which cannot back the copy-on-write overlay"

const appleOverlayReason = "Apple container does not support copy-on-write directory overlays"

// dockerAttachmentMode identifies how the daemon reaches its host
// directories. The Darwin flag selects a smoke source under the host's home
// directory, shared into the VM.
func dockerAttachmentMode(ssh *core.SshTarget, executor core.CommandExecutor) (DockerAttachmentMode, bool, error) {
	readOnly := DockerAttachmentMode{ReadOnly: true, Reason: dockerVMShareReason}
	var command core.CommandSpec
	switch {
	case ssh != nil:
		command = core.SSHValidationCommand(ssh, []string{
			"sh",
			"-c",
			`os=$(uname -s) || exit; printf '%s\n' "$os"
if [ "$os" = Linux ]; then docker version --format '{{.Server.Platform.Name}}'; fi`,
		}, "identify the SSH Docker host and daemon platform")
	case runtime.GOOS != "linux":
		return readOnly, runtime.GOOS == "darwin", nil
	default:
		command = core.NewCommandSpec("docker", []string{"version", "--format", "{{.Server.Platform.Name}}"}).
			WithPurpose("identify the Docker daemon platform").
			WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning})
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return DockerAttachmentMode{}, false, err
	}
	if output.Status != 0 {
		return DockerAttachmentMode{}, false, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(preflightLossy(output.Stderr)))
	}
	stdout := preflightLossy(output.Stdout)
	platform := stdout
	if ssh != nil {
		hostOS, rest, found := strings.Cut(strings.TrimSpace(stdout), "\n")
		if !found {
			hostOS, rest = strings.TrimSpace(stdout), ""
		}
		hostOS = strings.TrimSpace(hostOS)
		if hostOS == "" {
			return DockerAttachmentMode{}, false, errors.New("SSH Docker host did not report its operating system")
		}
		if hostOS != "Linux" {
			return readOnly, hostOS == "Darwin", nil
		}
		platform = rest
	}
	if strings.HasPrefix(strings.TrimSpace(platform), "Docker Desktop") {
		return readOnly, false, nil
	}
	return DockerAttachmentMode{}, false, nil
}

// OverlayReadOnlyReasons is the reasons to mount copy-on-write sources
// read-only, in source order (false for none). Native engines can use
// OverlayFS only over supported lower filesystems.
func OverlayReadOnlyReasons(target *core.TargetsTargetTemplate, sources []string, executor core.CommandExecutor) ([]*string, error) {
	if len(sources) == 0 {
		return []*string{}, nil
	}
	same := func(reason *string) []*string {
		reasons := make([]*string, len(sources))
		for i := range reasons {
			if reason != nil {
				text := *reason
				reasons[i] = &text
			}
		}
		return reasons
	}
	var ssh *core.SshTarget
	docker := false
	switch target.Kind {
	case core.TargetsTargetTemplateAppleContainer, core.TargetsTargetTemplateSshAppleContainer:
		reason := appleOverlayReason
		return same(&reason), nil
	case core.TargetsTargetTemplateLocalDocker:
		docker = true
	case core.TargetsTargetTemplateSshDocker:
		ssh, docker = target.SSH, true
	case core.TargetsTargetTemplateLocalPodman:
		if runtime.GOOS == "windows" {
			// The sources are Windows folders, which this computer cannot
			// probe; the Podman machine's copy-on-write overlay works on them.
			return same(nil), nil
		}
	case core.TargetsTargetTemplateSshPodman:
		ssh = target.SSH
	default:
		return same(nil), nil
	}
	if docker {
		mode, _, err := dockerAttachmentMode(ssh, executor)
		if err != nil {
			return nil, err
		}
		if mode.ReadOnly {
			return same(&mode.Reason), nil
		}
	}
	filesystems, err := ProbeFilesystemTypes(ssh, sources, executor)
	if err != nil {
		return nil, err
	}
	reasons := make([]*string, 0, len(filesystems))
	for _, filesystem := range filesystems {
		var reason *string
		if unsupported, ok := core.OverlayUnsupportedFilesystem(filesystem); ok {
			text := fmt.Sprintf("the overlay is unreliable on %s (%s)", filesystem, unsupported)
			reason = &text
		}
		reasons = append(reasons, reason)
	}
	return reasons, nil
}

// EngineNotInstalled is how the launch options, the session wizard, doctor
// and Setup say that a local container engine's command is not on this host.
func EngineNotInstalled(engine string) string {
	return engine + " is not installed on this host"
}

// LocalEngineCommand is the command a local container target's engine runs
// as. False for any other target, whose readiness is not a local engine's.
func LocalEngineCommand(template core.TargetTemplate) (string, bool) {
	switch template.(type) {
	case core.TargetTemplateLocalPodman, *core.TargetTemplateLocalPodman:
		return "podman", true
	case core.TargetTemplateLocalDocker, *core.TargetTemplateLocalDocker:
		return "docker", true
	case core.TargetTemplateAppleContainer, *core.TargetTemplateAppleContainer:
		return "container", true
	default:
		return "", false
	}
}

// RuntimeMissingOnHost reports whether template needs a local container
// engine whose command is not on path, a PATH value (pathOK false: no PATH).
// That is a fact about this host and stays true until the engine is
// installed, unlike a host that did not answer its last check. Every place
// that decides whether to offer a target reads this one answer: the terminal
// wizards, the web viewer's snapshot, and the launch options.
func RuntimeMissingOnHost(template core.TargetTemplate, path string, pathOK bool) bool {
	engine, ok := LocalEngineCommand(template)
	return ok && !ProgramOnPath(engine, path, pathOK)
}

// SignInSites is the launch sites (Config.SessionSites) at which sessions of
// harness can use a profile, as Settings' login status, its Sign in and
// `mj login` judge whether signing in helps (#2647): without the standard
// local container runtimes whose engine is not installed on this host
// (RuntimeMissingOnHost), which no session can use.
func SignInSites(config core.Config, harness core.HarnessKind) []core.SessionSite {
	path, pathOK := os.LookupEnv("PATH")
	config.Targets = maps.Clone(config.Targets)
	for id, target := range config.Targets {
		if config.IsDefaultTarget(id) && RuntimeMissingOnHost(target, path, pathOK) {
			delete(config.Targets, id)
		}
	}
	return config.SessionSites(harness)
}

// ProgramOnPath reports whether program is found in one of the directories
// of path, a PATH value, under the platform's executable extensions
// (`docker.exe` on Windows). A missing PATH (pathOK false) finds nothing.
func ProgramOnPath(program string, path string, pathOK bool) bool {
	_, found := harnessinstall.FindProgramOnPath(program, path, pathOK)
	return found
}

// DockerUnavailableKind names a DockerUnavailable variant.
type DockerUnavailableKind int

const (
	// DockerUnavailableNotInstalled: `docker` is not on PATH.
	DockerUnavailableNotInstalled DockerUnavailableKind = iota
	// DockerUnavailableNotRunning: the CLI ran but found no daemon to talk
	// to. Carries Reported.
	DockerUnavailableNotRunning
	// DockerUnavailableNotAnswering: the CLI ran and failed for another
	// reason, such as a socket the user may not open. Carries Status and
	// Reported.
	DockerUnavailableNotAnswering
)

// DockerUnavailable is why local Docker cannot run sessions: one sentence
// per case, where the raw error chain said "run docker for check Docker
// daemon: No such file or directory (os error 2)" (launch finding R5-3).
type DockerUnavailable struct {
	Kind     DockerUnavailableKind
	Status   int
	Reported string
	// source is the error this reason was attached to as context, the way
	// anyhow's `.context(DockerUnavailable::NotInstalled)` keeps the failed
	// spawn on the chain for callers that classify it. Never shown.
	source error
}

// Unwrap is the error the reason was attached to, if any.
func (d DockerUnavailable) Unwrap() error { return d.source }

// Remedy is what to do before Docker can run sessions, for a check made
// before anything is launched, such as the session wizard's target row. It
// does not mention Retry launch, which only the launch-failure dialog offers
// (launch finding R6-3).
func (d DockerUnavailable) Remedy() string {
	switch d.Kind {
	case DockerUnavailableNotInstalled:
		return "Install Docker or choose another target."
	case DockerUnavailableNotRunning:
		return "Start Docker."
	default:
		return "Fix what it reports."
	}
}

// LaunchRemedy is what to do after a launch failed this check: the same
// advice, then the failure dialog's Retry launch.
func (d DockerUnavailable) LaunchRemedy() string {
	switch d.Kind {
	case DockerUnavailableNotInstalled:
		return "Install Docker or choose another target, then Retry launch."
	case DockerUnavailableNotRunning:
		return "Start Docker, then Retry launch."
	default:
		return "Fix what it reports, then Retry launch."
	}
}

// Remediation is what doctor and Setup advise.
func (d DockerUnavailable) Remediation() string {
	switch d.Kind {
	case DockerUnavailableNotInstalled:
		return fmt.Sprintf("Install Docker (%s), or use another target.", DockerDocumentationURL)
	case DockerUnavailableNotRunning:
		return "Start Docker, then make sure `docker info` succeeds as the user running Mjolnir."
	default:
		return fmt.Sprintf("Make sure `docker info` succeeds as the user running Mjolnir. See %s.", DockerDocumentationURL)
	}
}

// Error is the one-sentence reason (Rust's Display).
func (d DockerUnavailable) Error() string {
	switch d.Kind {
	case DockerUnavailableNotInstalled:
		return EngineNotInstalled("Docker") + "."
	case DockerUnavailableNotRunning:
		message := "Docker is installed, but its daemon is not running."
		if d.Reported != "" {
			message += " `docker info` said: " + d.Reported
		}
		return message
	default:
		message := fmt.Sprintf("Docker did not answer its check on this host: `docker info` exited with status %d", d.Status)
		if d.Reported != "" {
			message += ": " + d.Reported
		}
		return message + ". Run `docker info` as the user running Mjolnir to see why."
	}
}

// dockerDaemonNotRunning reports whether the Docker CLI's own words say it
// found no daemon to talk to.
func dockerDaemonNotRunning(reported string) bool {
	return strings.Contains(reported, "Cannot connect to the Docker daemon") ||
		strings.Contains(reported, "Is the docker daemon running")
}

// isMissingProgram reports whether a command could not start because its
// program is not on PATH.
func isMissingProgram(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// DockerServerInfo is the command the Docker check runs: it answers only when
// a daemon does.
var DockerServerInfo = [4]string{"docker", "info", "--format", "{{json .}}"}

func verifyDocker(ssh *core.SshTarget, executor core.CommandExecutor) (ContainerPreflight, error) {
	command := core.NewCommandSpec(DockerServerInfo[0], DockerServerInfo[1:]).
		WithPurpose("check Docker daemon").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageProvisioning})
	if ssh != nil {
		command = core.CommandOverSSH(core.SshTrafficClassControl, command, ssh)
	}
	output, err := executor.Execute(&command)
	if err != nil {
		// Over SSH a missing program would be `ssh` itself, which the SSH
		// checks report; only a local one means Docker is not installed.
		// The cause stays in the chain for callers that classify it.
		if ssh == nil && isMissingProgram(err) {
			return ContainerPreflight{}, DockerUnavailable{Kind: DockerUnavailableNotInstalled, source: err}
		}
		return ContainerPreflight{}, fmt.Errorf("Docker preflight failed: run `docker info` as the user running Mjolnir: %w", err)
	}
	if output.Status != 0 {
		reported := strings.TrimSpace(preflightLossy(output.Stderr))
		if ssh == nil {
			if dockerDaemonNotRunning(reported) {
				return ContainerPreflight{}, DockerUnavailable{Kind: DockerUnavailableNotRunning, Reported: reported}
			}
			return ContainerPreflight{}, DockerUnavailable{Kind: DockerUnavailableNotAnswering, Status: output.Status, Reported: reported}
		}
		return ContainerPreflight{}, fmt.Errorf("Docker preflight failed: `docker info` exited with status %d: %s. Run `docker info` as the user running Mjolnir. See %s.",
			output.Status, reported, DockerDocumentationURL)
	}
	info, err := preflightDecodeJSON(output.Stdout)
	if err != nil {
		return ContainerPreflight{}, fmt.Errorf("Docker preflight failed: `docker info` returned unparsable JSON: %w", err)
	}
	version, _ := preflightPointer(info, "ServerVersion").(string)
	if os, _ := preflightPointer(info, "OSType").(string); version == "" || os != "linux" {
		return ContainerPreflight{}, fmt.Errorf("Docker preflight failed: expected a Linux Docker daemon, got version %s and OS %s. See %s.",
			core.RustDebugString(version), preflightDisplayJSON(preflightPointer(info, "OSType")), DockerDocumentationURL)
	}
	driver, _ := preflightPointer(info, "CgroupDriver").(string)
	noDriver := driver == "none"
	rootless := noDriver
	if options, ok := preflightPointer(info, "SecurityOptions").([]any); ok && !rootless {
		for _, option := range options {
			if name, ok := option.(string); ok && name == "name=rootless" {
				rootless = true
				break
			}
		}
	}
	cgroupVersion, _ := preflightPointer(info, "CgroupVersion").(string)
	var cgroups CgroupCapabilities
	if rootless && (cgroupVersion == "2" || noDriver) {
		unsupported := func(field string) bool {
			supported, ok := preflightPointer(info, field).(bool)
			return ok && !supported
		}
		if unsupported("CpuCfsQuota") || unsupported("CpuCfsPeriod") {
			cgroups.UnenforceableLimits = append(cgroups.UnenforceableLimits, CgroupLimitCPU)
		}
		if unsupported("MemoryLimit") {
			cgroups.UnenforceableLimits = append(cgroups.UnenforceableLimits, CgroupLimitMemory)
		}
		cgroups.needsCgroupV2 = cgroupVersion == "1"
	}
	var warnings []ContainerPreflightWarning
	if warning := cgroups.warning("Docker", ssh); warning != nil {
		warnings = append(warnings, *warning)
	}
	return ContainerPreflight{Version: version, Warnings: warnings, Cgroups: cgroups}, nil
}

// preflightDisplayJSON is serde_json::Value's Display: compact JSON, `null`
// for an absent member.
func preflightDisplayJSON(value any) string {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		panic(fmt.Sprintf("a decoded JSON value serializes: %v", err))
	}
	return string(encoded)
}

// VerifySSHPodman verifies the same rootless Podman preconditions on an SSH
// host.
//
// The probes run through the noninteractive SSH options, so an unreachable
// host fails fast instead of blocking doctor or session preflight.
func VerifySSHPodman(ssh *core.SshTarget, executor core.CommandExecutor) (ContainerPreflight, error) {
	host := podmanHost{ssh: ssh}
	if err := core.ValidateSSH(ssh); err != nil {
		return ContainerPreflight{}, fmt.Errorf("%s: the configured SSH destination is unusable (%s). Set a valid `host` (and optional `user`) for this ssh-podman target. See %s.",
			host.failure(), err, PodmanDocumentationURL)
	}
	// One SSH round trip carries every probe; a remote shell runs them in
	// sequence and frames each result so the checks below stay unchanged.
	probes, err := runSSHPodmanProbes(host, executor)
	if err != nil {
		return ContainerPreflight{}, err
	}
	if platform, ok := probes[platformProbeKey]; ok {
		switch reported := string(preflightTrimASCII(platform.Stdout)); {
		case platform.Status == 0 && reported == "Darwin":
			return ContainerPreflight{}, PodmanUnsupportedOnMacos{}
		case platform.Status == 0 && reported == "Linux":
		default:
			return ContainerPreflight{}, fmt.Errorf("%s: Podman requires a Linux host; uname reported %s.",
				host.failure(), core.RustDebugString(strings.TrimSpace(preflightLossy(platform.Stdout))))
		}
	}
	preflight, err := verifyPodmanProbes(host, func(probe PodmanProbe) (core.CommandOutput, error) {
		output, ok := probes[probe.Key()]
		if !ok {
			message, _ := sshTransportFailure(host, fmt.Sprintf("the preflight output ended before the %s probe", probe.Key()))
			return core.CommandOutput{}, errors.New(message)
		}
		return checkPodmanProbeStatus(host, probe, output)
	})
	if err != nil {
		return ContainerPreflight{}, err
	}
	var linger *core.CommandOutput
	if output, ok := probes[lingerProbeKey]; ok {
		linger = &output
	}
	if warning := sshPodmanLingerWarning(ssh, linger); warning != nil {
		preflight.Warnings = append(preflight.Warnings, *warning)
	}
	return preflight, nil
}

// preflightTrimASCII is Rust's `<[u8]>::trim_ascii`.
func preflightTrimASCII(data []byte) []byte {
	isSpace := func(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r' }
	for len(data) > 0 && isSpace(data[0]) {
		data = data[1:]
	}
	for len(data) > 0 && isSpace(data[len(data)-1]) {
		data = data[:len(data)-1]
	}
	return data
}

// PodmanPostcondition is one rootless Podman postcondition, with the wording
// used to report it.
type PodmanPostcondition int

const (
	PodmanPostconditionVersion PodmanPostcondition = iota
	PodmanPostconditionRootless
	PodmanPostconditionRemote
	PodmanPostconditionInfo
	PodmanPostconditionUIDMap
)

// PodmanUnsupportedOnMacosMessage is Rust's PODMAN_UNSUPPORTED_ON_MACOS.
const PodmanUnsupportedOnMacosMessage = "Podman is supported on Linux hosts only; on macOS use Apple container or Docker."

// PodmanUnsupportedOnMacos refuses a Podman target on a macOS host, local or
// over SSH.
type PodmanUnsupportedOnMacos struct{}

func (PodmanUnsupportedOnMacos) Error() string { return PodmanUnsupportedOnMacosMessage }

// PodmanProbe is one Podman command whose result is checked.
type PodmanProbe int

const (
	PodmanProbeVersion PodmanProbe = iota
	PodmanProbeInfo
	// PodmanProbeConnections runs on Windows only, to see whether a remote
	// engine is this computer's own Podman machine.
	PodmanProbeConnections
)

// PodmanProbeFailure is a rootless Podman postcondition that was not met,
// carrying which one.
//
// `mj doctor` needs the postcondition, not its wording, to name the fix.
// Carrying it on the error means the diagnosis never depends on matching
// message text that this repository itself produces.
type PodmanProbeFailure struct {
	postcondition PodmanPostcondition
	// observation is what was observed, without the fix.
	observation string
	// remediation is the fix, worded for the host that was probed.
	remediation string
	// message is the observation followed by the fix and the guide link.
	message string
}

func (f *PodmanProbeFailure) Error() string {
	return f.message
}

// FailedPodmanPostcondition is the postcondition that failed, when the error
// came from a probe.
func FailedPodmanPostcondition(err error) (PodmanPostcondition, bool) {
	var failure *PodmanProbeFailure
	if errors.As(err, &failure) {
		return failure.postcondition, true
	}
	return 0, false
}

// PodmanProbeObservation is what a failed probe observed, without the fix,
// so a report that prints the fix separately does not repeat it.
func PodmanProbeObservation(err error) (string, bool) {
	var failure *PodmanProbeFailure
	if errors.As(err, &failure) {
		return failure.observation, true
	}
	return "", false
}

// PodmanProbeRemediation is the fix for a failed probe, worded for the host
// that was probed.
func PodmanProbeRemediation(err error) (string, bool) {
	var failure *PodmanProbeFailure
	if errors.As(err, &failure) {
		return failure.remediation, true
	}
	return "", false
}

// probeFailure fails a postcondition with what was observed, followed by its
// fix and the published guide, keeping the postcondition machine-readable.
func probeFailure(host podmanHost, postcondition PodmanPostcondition, observation string) error {
	remediation := host.remediation(postcondition)
	message := fmt.Sprintf("%s %s%s See %s.", observation, host.remediationScope(), remediation, PodmanDocumentationURL)
	return &PodmanProbeFailure{postcondition: postcondition, observation: observation, remediation: remediation, message: message}
}

// remediation is the fix for a postcondition on this host: a Windows computer
// is fixed through its Podman machine, not with Linux packages.
func (h podmanHost) remediation(c PodmanPostcondition) string {
	if !h.windows {
		return c.Remediation()
	}
	switch c {
	case PodmanPostconditionVersion:
		return "Install Podman Desktop and let it set up Podman, or run `winget install -e --id RedHat.Podman`, then start a new terminal."
	case PodmanPostconditionRootless, PodmanPostconditionRemote:
		return "Unset `CONTAINER_HOST` and `CONTAINER_CONNECTION` so Mjolnir can use your Podman machine's rootless connection; if this computer has no Podman machine, run `podman machine init`."
	case PodmanPostconditionInfo:
		return "Start the Podman machine with `podman machine start` or from Podman Desktop; create one first with `podman machine init` if this computer has none."
	default:
		return "Restart the Podman machine with `podman machine stop` and `podman machine start`; if the map is still missing, create a new one with `podman machine init`."
	}
}

// Key is the name of this probe in the batched remote script's output.
func (p PodmanProbe) Key() string {
	switch p {
	case PodmanProbeVersion:
		return "version"
	case PodmanProbeConnections:
		return "connections"
	default:
		return "info"
	}
}

// Args is the probe's command line.
func (p PodmanProbe) Args() []string {
	switch p {
	case PodmanProbeVersion:
		return []string{"podman", "--version"}
	case PodmanProbeConnections:
		return append([]string{"podman"}, core.PodmanConnectionListArgs...)
	default:
		return []string{"podman", "info", "--format", "json"}
	}
}

// Purpose is the probe command's purpose.
func (p PodmanProbe) Purpose() string {
	switch p {
	case PodmanProbeVersion:
		return "check Podman version"
	case PodmanProbeConnections:
		return "find the Podman machine connection"
	default:
		return "check rootless Podman mode and UID map"
	}
}

func (p PodmanProbe) postcondition() PodmanPostcondition {
	switch p {
	case PodmanProbeVersion:
		return PodmanPostconditionVersion
	case PodmanProbeConnections:
		return PodmanPostconditionRemote
	default:
		return PodmanPostconditionInfo
	}
}

// checks is what running this probe checks, in words that follow "to
// check".
func (p PodmanProbe) checks() string {
	switch p {
	case PodmanProbeVersion:
		return "that Podman 4.0.0 or newer is installed"
	case PodmanProbeConnections:
		return "that Podman runs in this computer's Podman machine"
	default:
		return "that Podman is rootless and maps container UIDs 0 and 1"
	}
}

func (c PodmanPostcondition) statement() string {
	switch c {
	case PodmanPostconditionVersion:
		return "Postcondition `podman --version` succeeds with Podman 4.0.0 or newer"
	case PodmanPostconditionRootless:
		return "Postcondition Podman is rootless"
	case PodmanPostconditionRemote:
		return "Postcondition Podman uses a local engine"
	case PodmanPostconditionInfo:
		return "Postcondition `podman info` succeeds"
	default:
		return "Postcondition `podman info` maps container UIDs 0 and 1"
	}
}

// Remediation is the fix for this postcondition.
func (c PodmanPostcondition) Remediation() string {
	switch c {
	case PodmanPostconditionVersion:
		return "Install or upgrade Podman: Debian/Ubuntu `sudo apt update && sudo apt install -y podman uidmap`; Fedora `sudo dnf install -y podman shadow-utils`."
	case PodmanPostconditionRootless:
		return "Run Mjolnir as the ordinary user without `sudo`, and use a rootless Podman. Unset `CONTAINER_HOST` if a remote connection is selected."
	case PodmanPostconditionRemote:
		return "Unset `CONTAINER_HOST` and `CONTAINER_CONNECTION`, then select the local rootless Podman connection."
	case PodmanPostconditionInfo:
		return "Make sure `podman info` succeeds as the user running Mjolnir. Install the UID-map helpers (`sudo apt install -y uidmap` on Debian/Ubuntu or `sudo dnf install -y shadow-utils` on Fedora) if Podman reports one is missing."
	default:
		return "Install UID-map helpers (`sudo apt install -y uidmap` on Debian/Ubuntu or `sudo dnf install -y shadow-utils` on Fedora), then add subordinate ranges with `sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 \"$USER\"` and start a fresh login session."
	}
}

func verifyPodman(host podmanHost, executor core.CommandExecutor) (ContainerPreflight, error) {
	return verifyPodmanProbes(host, func(probe PodmanProbe) (core.CommandOutput, error) {
		return executePodmanProbe(executor, host, probe)
	})
}

// verifyPodmanProbes applies the rootless Podman postconditions to probe
// results, however they were obtained: one command each locally, one
// batched command over SSH.
func verifyPodmanProbes(host podmanHost, probeOutput func(PodmanProbe) (core.CommandOutput, error)) (ContainerPreflight, error) {
	versionOutput, err := probeOutput(PodmanProbeVersion)
	if err != nil {
		return ContainerPreflight{}, err
	}
	version, err := parsePodmanVersion(host, versionOutput.Stdout)
	if err != nil {
		return ContainerPreflight{}, err
	}

	infoOutput, err := probeOutput(PodmanProbeInfo)
	if err != nil {
		return ContainerPreflight{}, err
	}
	info, err := parsePodmanInfo(host, infoOutput.Stdout)
	if err != nil {
		return ContainerPreflight{}, err
	}

	if !info.rootless {
		return ContainerPreflight{}, probeFailure(host, PodmanPostconditionRootless, fmt.Sprintf(
			"%s: %s was not met. `podman info` reports rootful mode.",
			host.failure(), PodmanPostconditionRootless.statement()))
	}

	// A remote engine owns different paths and containers than this host,
	// except a Windows computer's own Podman machine, which shares its drives.
	if info.serviceIsRemote {
		machine := false
		if host.windows {
			output, err := probeOutput(PodmanProbeConnections)
			if err != nil {
				return ContainerPreflight{}, err
			}
			machine = usesPodmanMachine(output.Stdout, os.Environ())
		}
		if !machine {
			return ContainerPreflight{}, probeFailure(host, PodmanPostconditionRemote, fmt.Sprintf(
				"%s: %s was not met. `podman info` reports serviceIsRemote=true.",
				host.failure(), PodmanPostconditionRemote.statement()))
		}
	}

	for _, containerID := range []uint64{0, 1} {
		if !info.coversUID(containerID) {
			return ContainerPreflight{}, probeFailure(host, PodmanPostconditionUIDMap, fmt.Sprintf(
				"%s: %s was not met. `podman info` reports UID map %s.",
				host.failure(), PodmanPostconditionUIDMap.statement(), info.uidMapDescription()))
		}
	}

	var warnings []ContainerPreflightWarning
	cgroups := CgroupCapabilities{UnenforceableLimits: info.unenforceableLimits}
	if warning := cgroups.warning("Podman", host.ssh); warning != nil {
		warnings = append(warnings, *warning)
	}
	return ContainerPreflight{Version: version, Warnings: warnings, Cgroups: cgroups}, nil
}

// usesPodmanMachine is whether the engine Mjolnir's commands reach is one of
// this computer's Podman machines, given the connection list and environment.
func usesPodmanMachine(connectionList []byte, environment []string) bool {
	connections, err := core.ParsePodmanConnections(connectionList)
	if err != nil {
		return false
	}
	var name string
	for _, entry := range environment {
		variable, value, _ := strings.Cut(entry, "=")
		switch {
		case strings.EqualFold(variable, "CONTAINER_HOST") && value != "":
			return false
		case strings.EqualFold(variable, "CONTAINER_CONNECTION") && value != "":
			name = value
		}
	}
	if name == "" {
		name, _ = core.RootlessMachineConnection(connections)
	}
	return slices.ContainsFunc(connections, func(c core.PodmanConnection) bool { return c.Name == name && c.IsMachine })
}

// CgroupLimit is a session container limit that a rootless engine applies
// through a cgroup v2 controller, which systemd must delegate to the user's
// session.
type CgroupLimit int

const (
	CgroupLimitCPU CgroupLimit = iota
	CgroupLimitMemory
)

// CgroupLimitAll is every limit, in declaration order.
var CgroupLimitAll = [2]CgroupLimit{CgroupLimitCPU, CgroupLimitMemory}

func (l CgroupLimit) controller() string {
	switch l {
	case CgroupLimitCPU:
		return "cpu"
	default:
		return "memory"
	}
}

// RunFlagPrefix is the run flag prefix used by `backend_container`.
func (l CgroupLimit) RunFlagPrefix() string {
	switch l {
	case CgroupLimitCPU:
		return "--cpus="
	default:
		return "--memory="
	}
}

// IsRequestedBy is whether runArgs ask for this limit.
func (l CgroupLimit) IsRequestedBy(runArgs []string) bool {
	return slices.ContainsFunc(runArgs, func(arg string) bool { return strings.HasPrefix(arg, l.RunFlagPrefix()) })
}

// CgroupLimitAnyRequestedBy is whether target is a container target whose
// run arguments ask for any limit.
func CgroupLimitAnyRequestedBy(target *core.TargetsTargetTemplate) bool {
	_, container, ok := target.ImageHost()
	if !ok {
		return false
	}
	return slices.ContainsFunc(CgroupLimitAll[:], func(limit CgroupLimit) bool {
		return limit.IsRequestedBy(container.ExtraRunArgs)
	})
}

// cgroupDelegationRemediation: openSUSE and SLE ship `Delegate=` for
// `user@.service`, so their rootless Podman runs with only the pids
// controller. runc then fails every container that sets `--cpus` or
// `--memory`, naming a missing `cpu.max` or `memory.swap.max`.
const cgroupDelegationRemediation = "Have systemd delegate the controllers to user sessions: create `/etc/systemd/system/user@.service.d/80-delegate.conf` containing `[Service]` and `Delegate=pids memory cpu`, run `sudo systemctl daemon-reload`, then log in again."

// CgroupCapabilities is what an engine's preflight learned about the cgroup
// limits it can enforce.
type CgroupCapabilities struct {
	UnenforceableLimits []CgroupLimit
	needsCgroupV2       bool
	// unreadable is why the engine's report could not be read. The limits
	// are then unknown, not enforceable.
	unreadable *string
}

// warning is the preflight warning for the limits engine cannot enforce, or
// nil when it enforces them all. A nil ssh is this host.
func (c *CgroupCapabilities) warning(engine string, ssh *core.SshTarget) *ContainerPreflightWarning {
	if len(c.UnenforceableLimits) == 0 {
		return nil
	}
	names := make([]string, len(c.UnenforceableLimits))
	for i, limit := range c.UnenforceableLimits {
		names[i] = limit.controller()
	}
	controllers := strings.Join(names, " and ")
	scope := ""
	if ssh != nil {
		scope = fmt.Sprintf("On %s: ", ssh.Destination)
	}
	upgrade := ""
	if c.needsCgroupV2 {
		upgrade = "Enable cgroup v2, then configure delegation. "
	}
	restart := ""
	if engine == "Docker" {
		restart = " Restart the user Docker service after changing delegation."
	}
	return &ContainerPreflightWarning{
		Detail:      fmt.Sprintf("Rootless %s cannot enforce session %s limits with its current cgroup configuration, so sessions start without them.", engine, controllers),
		Remediation: scope + upgrade + cgroupDelegationRemediation + restart,
	}
}

// UnenforceableContainerLimits identifies and reports requested limits the
// destination engine cannot enforce. Reuse capabilities from launch preflight
// when the engine was just checked; a nil preflight asks the engine.
func UnenforceableContainerLimits(host *core.ImageHost, preflight *CgroupCapabilities, requested func(CgroupLimit) bool, executor core.CommandExecutor) []CgroupLimit {
	var engine string
	var ssh *core.SshTarget
	switch host.Kind {
	case core.ImageHostLocalPodman:
		engine = "Podman"
	case core.ImageHostSshPodman:
		engine, ssh = "Podman", host.SSH
	case core.ImageHostLocalDocker:
		engine = "Docker"
	case core.ImageHostSshDocker:
		engine, ssh = "Docker", host.SSH
	default:
		return nil
	}
	if !slices.ContainsFunc(CgroupLimitAll[:], requested) {
		return nil
	}
	report := func(err string) {
		slog.Warn("could not read cgroup capabilities; keeping container limits", "host", host.Label(), "error", err)
		executor.NotifyNotice(fmt.Sprintf("Could not read cgroup capabilities for %s, so the session keeps its CPU and memory limits: %s", host.Label(), err))
	}
	var cgroups CgroupCapabilities
	if preflight != nil {
		cgroups = CgroupCapabilities{
			UnenforceableLimits: slices.Clone(preflight.UnenforceableLimits),
			needsCgroupV2:       preflight.needsCgroupV2,
			unreadable:          preflight.unreadable,
		}
	} else {
		probed, err := probeContainerUnenforceableLimits(host, executor)
		if err != nil {
			report(err.Error())
			return nil
		}
		cgroups = probed
	}
	if cgroups.unreadable != nil {
		report(*cgroups.unreadable)
		return nil
	}
	cgroups.UnenforceableLimits = slices.DeleteFunc(cgroups.UnenforceableLimits, func(limit CgroupLimit) bool {
		return !requested(limit)
	})
	if warning := cgroups.warning(engine, ssh); warning != nil {
		executor.NotifyNotice(warning.Notice())
	}
	return cgroups.UnenforceableLimits
}

// unenforceableLimits is the limits Podman cannot enforce, read from the
// `host` object of `podman info` (decoded JSON). Only cgroup v2 is judged:
// rootless Podman on v1 already ignores resource limits itself, and an
// absent controller list is unknown, not empty.
func unenforceableLimits(host any) []CgroupLimit {
	object, _ := host.(map[string]any)
	if version, _ := object["cgroupVersion"].(string); version != "v2" {
		return nil
	}
	controllers, ok := object["cgroupControllers"].([]any)
	if !ok {
		return nil
	}
	var limits []CgroupLimit
	for _, limit := range CgroupLimitAll {
		delegated := false
		for _, controller := range controllers {
			if name, ok := controller.(string); ok && name == limit.controller() {
				delegated = true
				break
			}
		}
		if !delegated {
			limits = append(limits, limit)
		}
	}
	return limits
}

// probeContainerUnenforceableLimits asks the engine that will run the
// container which limits it can enforce.
func probeContainerUnenforceableLimits(host *core.ImageHost, executor core.CommandExecutor) (CgroupCapabilities, error) {
	var podman podmanHost
	switch host.Kind {
	case core.ImageHostLocalPodman:
	case core.ImageHostSshPodman:
		podman = podmanHost{ssh: host.SSH}
	case core.ImageHostLocalDocker:
		preflight, err := verifyDocker(nil, executor)
		if err != nil {
			return CgroupCapabilities{}, err
		}
		return preflight.Cgroups, nil
	case core.ImageHostSshDocker:
		preflight, err := verifyDocker(host.SSH, executor)
		if err != nil {
			return CgroupCapabilities{}, err
		}
		return preflight.Cgroups, nil
	default:
		return CgroupCapabilities{}, nil
	}
	command := podman.command([]string{"podman", "info", "--format", "{{json .Host}}"}, "check Podman cgroup controllers")
	output, err := executor.Execute(&command)
	if err != nil {
		return CgroupCapabilities{}, err
	}
	if output.Status != 0 {
		return CgroupCapabilities{}, fmt.Errorf("`podman info` failed with status %d: %s", output.Status, strings.TrimSpace(preflightLossy(output.Stderr)))
	}
	var info any
	if err := json.Unmarshal(output.Stdout, &info); err != nil {
		return CgroupCapabilities{}, fmt.Errorf("`podman info --format '{{json .Host}}'` returned unparsable output: %w", err)
	}
	return CgroupCapabilities{UnenforceableLimits: unenforceableLimits(info)}, nil
}

// podmanInfo is the parts of `podman info` the preflight checks.
type podmanInfo struct {
	rootless        bool
	serviceIsRemote bool
	// uidMap holds (container_id, host_id, size) triples from
	// `host.idMappings.uidmap`.
	uidMap              [][3]uint64
	unenforceableLimits []CgroupLimit
}

func (i *podmanInfo) coversUID(containerID uint64) bool {
	for _, mapping := range i.uidMap {
		start, size := mapping[0], mapping[2]
		end := start + size
		if end < start {
			// Rust's checked_add: an overflowing range covers nothing.
			continue
		}
		if start <= containerID && containerID < end {
			return true
		}
	}
	return false
}

func (i *podmanInfo) uidMapDescription() string {
	if len(i.uidMap) == 0 {
		return "no UID mappings"
	}
	parts := make([]string, len(i.uidMap))
	for k, mapping := range i.uidMap {
		parts[k] = fmt.Sprintf("%d:%d:%d", mapping[0], mapping[1], mapping[2])
	}
	return strings.Join(parts, ", ")
}

// parsePodmanInfo reads rootless mode and the UID map from
// `podman info --format json`.
//
// `podman info` reports the server's view, so it works for local Rootless
// Podman, a remote Podman machine, and an SSH host alike.
func parsePodmanInfo(host podmanHost, stdout []byte) (podmanInfo, error) {
	value, err := preflightDecodeJSON(stdout)
	if err != nil {
		return podmanInfo{}, probeFailure(host, PodmanPostconditionInfo, fmt.Sprintf(
			"%s: `podman info --format json` returned unparsable output: %s.", host.failure(), err))
	}
	rootless, ok := preflightPointer(value, "host", "security", "rootless").(bool)
	if !ok {
		return podmanInfo{}, podmanInfoFailure(host, "it did not report rootless mode")
	}
	serviceIsRemote, _ := preflightPointer(value, "host", "serviceIsRemote").(bool)
	entries, ok := preflightPointer(value, "host", "idMappings", "uidmap").([]any)
	if !ok {
		return podmanInfo{}, podmanInfoFailure(host, "it did not report a UID map")
	}
	uidMap := make([][3]uint64, 0, len(entries))
	for _, entry := range entries {
		var mapping [3]uint64
		for i, name := range []string{"container_id", "host_id", "size"} {
			number, ok := preflightU64(preflightPointer(entry, name))
			if !ok {
				return podmanInfo{}, podmanInfoFailure(host, "it reported a UID mapping without "+name)
			}
			mapping[i] = number
		}
		uidMap = append(uidMap, mapping)
	}
	var limits []CgroupLimit
	if object, ok := value.(map[string]any); ok {
		if hostValue, ok := object["host"]; ok {
			limits = unenforceableLimits(hostValue)
		}
	}
	return podmanInfo{
		rootless:            rootless,
		serviceIsRemote:     serviceIsRemote,
		uidMap:              uidMap,
		unenforceableLimits: limits,
	}, nil
}

// preflightDecodeJSON decodes one JSON value as serde_json::Value does,
// keeping integers exact.
func preflightDecodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing characters after the JSON value")
	}
	return value, nil
}

// preflightPointer is serde_json's `Value::pointer` over object keys: nil
// when any step is missing or not an object.
func preflightPointer(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// preflightU64 is serde_json's `Value::as_u64`.
func preflightU64(value any) (uint64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseUint(number.String(), 10, 64)
	return parsed, err == nil
}

func podmanInfoFailure(host podmanHost, observation string) error {
	return probeFailure(host, PodmanPostconditionInfo, fmt.Sprintf("%s: `podman info` could not be used: %s.", host.failure(), observation))
}

// sshPodmanLingerWarning reports either an explicitly unsafe systemd setting
// or an unavailable durability check. Neither condition makes an otherwise
// usable target fail. A nil output means the probe's result was missing.
func sshPodmanLingerWarning(ssh *core.SshTarget, output *core.CommandOutput) *ContainerPreflightWarning {
	if output == nil {
		warning := lingerUnavailableWarning(ssh, "the probe could not run: the preflight output did not include it")
		return &warning
	}
	linger := preflightLossy(output.Stdout)
	value := preflightASCIILower(strings.TrimSpace(linger))
	switch {
	case output.Status == 0 && value == "yes":
		return nil
	case output.Status == 0 && value == "no":
		return &ContainerPreflightWarning{
			Detail:      fmt.Sprintf("Remote user lingering is disabled on %s; SSH-Podman sessions may be terminated when the last SSH connection closes.", ssh.Destination),
			Remediation: fmt.Sprintf("On %s, run `sudo loginctl enable-linger \"$(id -un)\"`.", ssh.Destination),
		}
	}
	status := output.Status
	stderr := strings.TrimSpace(preflightLossy(output.Stderr))
	var reason string
	switch {
	case status == 127 || strings.Contains(stderr, "loginctl: not found"):
		reason = "`loginctl` was not found; this host may not use systemd"
	case status != 0:
		reason = fmt.Sprintf("`loginctl` exited with status %d: %s", status, stderr)
	default:
		reason = fmt.Sprintf("`loginctl` returned an unrecognized Linger value %s", core.RustDebugString(linger))
	}
	warning := lingerUnavailableWarning(ssh, reason)
	return &warning
}

// preflightASCIILower is Rust's `str::to_ascii_lowercase`.
func preflightASCIILower(text string) string {
	lowered := []byte(text)
	for i, b := range lowered {
		if 'A' <= b && b <= 'Z' {
			lowered[i] = b + ('a' - 'A')
		}
	}
	return string(lowered)
}

func lingerUnavailableWarning(ssh *core.SshTarget, reason string) ContainerPreflightWarning {
	return ContainerPreflightWarning{
		Detail:      fmt.Sprintf("Remote user-manager durability check is unavailable on %s because %s. Mjolnir cannot verify whether rootless Podman sessions survive logout.", ssh.Destination, reason),
		Remediation: fmt.Sprintf("Configure %s's service manager to keep the user and rootless Podman services running after logout; if it uses systemd, make `loginctl` available and enable lingering.", ssh.Destination),
	}
}

func executePodmanProbe(executor core.CommandExecutor, host podmanHost, probe PodmanProbe) (core.CommandOutput, error) {
	command := host.command(probe.Args(), probe.Purpose())
	output, err := executor.Execute(&command)
	if err != nil {
		return core.CommandOutput{}, podmanProbeRunFailure(host, probe, probeRunReason(err))
	}
	return checkPodmanProbeStatus(host, probe, output)
}

// probeRunReason is why a probe command could not be started: a missing
// `podman` in plain words, else the whole error chain, whose outer layer
// ("run podman for check Podman version") says nothing on its own.
func probeRunReason(err error) string {
	if isMissingProgram(err) {
		return "`podman` is not installed or not on PATH"
	}
	return err.Error()
}

// podmanProbeRunFailure is the failure for a probe that could not be run at
// all.
func podmanProbeRunFailure(host podmanHost, probe PodmanProbe, reported string) error {
	if message, ok := sshTransportFailure(host, reported); ok {
		return errors.New(message)
	}
	return probeFailure(host, probe.postcondition(), fmt.Sprintf("%s: could not run `%s` to check %s: %s.", host.failure(), strings.Join(probe.Args(), " "), probe.checks(), reported))
}

func checkPodmanProbeStatus(host podmanHost, probe PodmanProbe, output core.CommandOutput) (core.CommandOutput, error) {
	// `ssh` reserves this status for its own connection failures; the Podman
	// probes never produce it. Reporting that case separately keeps an
	// unreachable host from being mistaken for a broken Podman installation.
	if output.Status == core.SSHTransportExitStatus {
		if message, ok := sshTransportFailure(host, strings.TrimSpace(preflightLossy(output.Stderr))); ok {
			return core.CommandOutput{}, errors.New(message)
		}
	}
	if output.Status != 0 {
		stderr := strings.TrimSpace(preflightLossy(output.Stderr))
		postcondition := probe.postcondition()
		// Podman's message is usually a sentence without a final period.
		// End it before the remediation starts, so the fix does not read as
		// part of the command output.
		reported := stderr + "."
		if strings.HasSuffix(stderr, ".") || strings.HasSuffix(stderr, "!") || strings.HasSuffix(stderr, "?") {
			reported = stderr
		}
		return core.CommandOutput{}, probeFailure(host, postcondition, fmt.Sprintf(
			"%s: %s failed. Podman reported: %s", host.failure(), postcondition.statement(), reported))
	}
	return output, nil
}

const (
	lingerProbeKey    = "linger"
	platformProbeKey  = "platform"
	probeBlockBegin   = "__mj_probe_begin__"
	probeBlockEnd     = "__mj_probe_end__"
	probeStatusPrefix = "__mj_probe_status__"
)

// ProbeFrames is the markers a batched probe script frames each result
// with. A script that runs another batched script as one of its probes uses
// different markers, so the inner script's frames stay opaque inside the
// outer one's.
type ProbeFrames struct {
	Begin  string
	End    string
	Status string
}

// DefaultProbeFrames is the frames ProbeHelperSh prints and
// ParseFramedProbes reads.
var DefaultProbeFrames = ProbeFrames{
	Begin:  probeBlockBegin,
	End:    probeBlockEnd,
	Status: probeStatusPrefix,
}

// ProbeHelperSh is the shell function every batched remote probe script
// shares. A script that starts with it runs `probe <name> <command...>` for
// each question and parses the output with ParseFramedProbes and
// DefaultProbeFrames. Each probe's stdout is captured in `$out`, reprinted
// between framing markers, and its stderr is written straight to the saved
// stdout inside its own frame, so multi-line and arbitrary output survives
// intact. The function returns the probe's status, so a script can stop
// where later probes could only repeat an earlier failure.
const ProbeHelperSh = `exec 3>&1
probe() {
    name=$1
    shift
    printf '__mj_probe_begin__ %s.stderr\n' "$name"
    out=$("$@" 2>&3)
    status=$?
    printf '\n__mj_probe_end__\n'
    printf '__mj_probe_begin__ %s.stdout\n%s\n__mj_probe_end__\n' "$name" "$out"
    printf '__mj_probe_status__ %s %s\n' "$name" "$status"
    return "$status"
}
`

// SSHPodmanPreflightScript runs every remote Podman probe in one SSH round
// trip.
//
// The version probe short-circuits the rest: without Podman the later probes
// can only repeat its failure. See ProbeHelperSh for the framing.
const SSHPodmanPreflightScript = "\n" + ProbeHelperSh + `probe platform uname -s || exit 0
[ "$out" = Linux ] || exit 0
probe version podman --version || exit 0
probe info podman info --format json
probe linger sh -c 'loginctl show-user "$(id -u)" --property=Linger --value'
exit 0
`

// sshPodmanLaunchProbeScript is what a launch on an SSH Podman host asks the
// host before it creates anything, besides whether it is reachable: the
// engine's cgroup report. Each answer is framed, so a failing `podman info`
// cannot be mistaken for a failing connection. The engine's report is
// fetched on every launch; the host's delegation can change between
// launches.
const sshPodmanLaunchProbeScript = "\n" + ProbeHelperSh + `probe cgroups podman info --format json
exit 0
`

// VerifySSHPodmanLaunch checks that an SSH Podman host is reachable and
// reads which limits its engine can enforce, in one SSH command.
//
// The command runs as a probe session (see core.SSHProbeCommand), so a host
// that is down, has an unknown host key, or asks for a password fails with
// core.EnsureSSHConnectivity's message, as the connectivity check alone
// does. An engine that cannot report its cgroups is not a launch failure:
// the result says so, and the launch keeps the limits it was asked for.
func VerifySSHPodmanLaunch(ssh *core.SshTarget, executor core.CommandExecutor) (CgroupCapabilities, error) {
	command := core.SSHProbeCommand(ssh, []string{"sh", "-c", sshPodmanLaunchProbeScript},
		"verify SSH connectivity and read Podman cgroup controllers")
	output, err := executor.Execute(&command)
	if err != nil {
		return CgroupCapabilities{}, err
	}
	if err := core.EnsureSSHConnectivity(ssh, &output); err != nil {
		return CgroupCapabilities{}, err
	}
	probes := parsePodmanProbeOutput(output.Stdout)
	info, ok := probes["cgroups"]
	if !ok {
		reason := fmt.Sprintf("the launch probe returned unparsable output (status %d): %s",
			output.Status, strings.TrimSpace(preflightLossy(output.Stderr)))
		return CgroupCapabilities{unreadable: &reason}, nil
	}
	return cgroupsFromPodmanInfo(&info), nil
}

// cgroupsFromPodmanInfo is the limits Podman can enforce, from the result of
// `podman info --format json`.
func cgroupsFromPodmanInfo(info *core.CommandOutput) CgroupCapabilities {
	unreadable := func(reason string) CgroupCapabilities {
		return CgroupCapabilities{unreadable: &reason}
	}
	if info.Status != 0 {
		return unreadable(fmt.Sprintf("`podman info` failed with status %d: %s",
			info.Status, strings.TrimSpace(preflightLossy(info.Stderr))))
	}
	value, err := preflightDecodeJSON(info.Stdout)
	if err != nil {
		return unreadable(fmt.Sprintf("`podman info --format json` returned unparsable output: %s", err))
	}
	var host any
	if object, ok := value.(map[string]any); ok {
		host = object["host"]
	}
	return CgroupCapabilities{UnenforceableLimits: unenforceableLimits(host)}
}

func runSSHPodmanProbes(host podmanHost, executor core.CommandExecutor) (map[string]core.CommandOutput, error) {
	command := host.command([]string{"sh", "-c", SSHPodmanPreflightScript}, "check remote Podman prerequisites")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, podmanProbeRunFailure(host, PodmanProbeVersion, err.Error())
	}
	if output.Status == core.SSHTransportExitStatus {
		if message, ok := sshTransportFailure(host, strings.TrimSpace(preflightLossy(output.Stderr))); ok {
			return nil, errors.New(message)
		}
	}
	probes := parsePodmanProbeOutput(output.Stdout)
	_, version := probes[PodmanProbeVersion.Key()]
	_, platform := probes[platformProbeKey]
	if !version && !platform {
		return nil, podmanProbeRunFailure(host, PodmanProbeVersion, fmt.Sprintf(
			"the preflight probes returned unparsable output (status %d): %s",
			output.Status, strings.TrimSpace(preflightLossy(output.Stderr))))
	}
	return probes, nil
}

// ProbeFixture is one probe result for SSHPodmanProbeFixture (Rust passes a
// `(name, status, stdout, stderr)` tuple).
type ProbeFixture struct {
	Name   string
	Status int
	Stdout string
	Stderr string
}

// SSHPodmanProbeFixture builds what the batched remote script prints for
// the given probe results.
//
// Tests across this crate stand in for a remote host, so they need the real
// framing rather than a second, drifting description of it.
func SSHPodmanProbeFixture(probes []ProbeFixture) []byte {
	var output strings.Builder
	for _, probe := range probes {
		fmt.Fprintf(&output, "%s %s.stderr\n", probeBlockBegin, probe.Name)
		output.WriteString(probe.Stderr)
		fmt.Fprintf(&output, "\n%s\n", probeBlockEnd)
		fmt.Fprintf(&output, "%s %s.stdout\n", probeBlockBegin, probe.Name)
		output.WriteString(strings.TrimSuffix(probe.Stdout, "\n"))
		fmt.Fprintf(&output, "\n%s\n", probeBlockEnd)
		fmt.Fprintf(&output, "%s %s %d\n", probeStatusPrefix, probe.Name, probe.Status)
	}
	return []byte(output.String())
}

// parsePodmanProbeOutput splits the batched script's framed output into one
// result per probe.
//
// A probe appears only once its status line has been read, so output
// truncated mid-probe is reported as a missing probe rather than a partial
// result.
func parsePodmanProbeOutput(stdout []byte) map[string]core.CommandOutput {
	return ParseFramedProbes(stdout, DefaultProbeFrames)
}

// ParseFramedProbes splits framed output into one result per probe, as
// parsePodmanProbeOutput does for frames.
func ParseFramedProbes(stdout []byte, frames ProbeFrames) map[string]core.CommandOutput {
	lines := preflightLines(preflightLossy(stdout))
	blocks := map[string]string{}
	probes := map[string]core.CommandOutput{}
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		if rest, ok := strings.CutPrefix(line, frames.Begin); ok {
			if name, ok := strings.CutPrefix(rest, " "); ok && name != "" {
				var body []string
				closed := false
				for index++; index < len(lines); index++ {
					if lines[index] == frames.End {
						closed = true
						break
					}
					body = append(body, lines[index])
				}
				if closed {
					blocks[name] = strings.Join(body, "\n")
				}
				continue
			}
		}
		rest, ok := strings.CutPrefix(line, frames.Status)
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		status, err := strconv.ParseInt(fields[1], 10, 32)
		out, outOK := blocks[name+".stdout"]
		if outOK {
			delete(blocks, name+".stdout")
		}
		errText, errOK := blocks[name+".stderr"]
		if errOK {
			delete(blocks, name+".stderr")
		}
		if err != nil || !outOK || !errOK {
			continue
		}
		probes[name] = core.CommandOutput{Status: int(status), Stdout: []byte(out), Stderr: []byte(errText)}
	}
	return probes
}

// preflightLines is Rust's `str::lines`: lines end at `\n` or `\r\n`, and a
// final line ending adds no empty line.
func preflightLines(text string) []string {
	var lines []string
	for text != "" {
		line := text
		next := ""
		if index := strings.IndexByte(text, '\n'); index >= 0 {
			line = text[:index]
			next = text[index+1:]
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = next
	}
	return lines
}

func sshTransportFailure(host podmanHost, reported string) (string, bool) {
	if host.ssh == nil {
		return "", false
	}
	destination := host.ssh.Destination
	return fmt.Sprintf("%s: SSH could not run the probes on %s. Verify that `ssh %s` succeeds noninteractively from this host. See %s. ssh reported: %s",
		host.failure(), destination, destination, PodmanDocumentationURL, reported), true
}

func parsePodmanVersion(host podmanHost, stdout []byte) (string, error) {
	failure := host.failure()
	version := strings.TrimSpace(preflightLossy(stdout))
	unreadable := func() error {
		return probeFailure(host, PodmanPostconditionVersion, fmt.Sprintf(
			"%s: %s returned %s.", failure, PodmanPostconditionVersion.statement(), core.RustDebugString(version)))
	}
	candidate := ""
	for _, part := range strings.Fields(version) {
		if part[0] >= '0' && part[0] <= '9' {
			candidate = part
			break
		}
	}
	if candidate == "" {
		return "", unreadable()
	}
	numbers := strings.Split(candidate, ".")
	major, ok := preflightParseU32(numbers[0])
	if !ok {
		return "", unreadable()
	}
	// A version with no minor component, such as `podman version 4`, names
	// the earliest release of that series.
	var minor uint32
	if len(numbers) > 1 {
		if parsed, ok := preflightParseU32(numbers[1]); ok {
			minor = parsed
		}
	}
	if major < podmanMinimumVersion[0] || (major == podmanMinimumVersion[0] && minor < podmanMinimumVersion[1]) {
		return "", probeFailure(host, PodmanPostconditionVersion, fmt.Sprintf(
			"%s: %s was not met (found %s).", failure, PodmanPostconditionVersion.statement(), candidate))
	}
	return candidate, nil
}

// filesystemTypesScript prints the filesystem type of each argument, one per
// line. macOS `stat` cannot name one, so there each `mount` entry,
// `<device> on <point> (<type>, ...)`, is matched against the end of the
// path's `df` line: the longest point it ends with holds the path, and among
// entries for that point the last, the one on top, names the type. Both
// device names and mount points can contain spaces and `%`, so no `df`
// column is parsed. That match is a function rather than inline in `$(...)`:
// macOS `/bin/sh` is bash 3.2, which ends a command substitution at the
// first `)`, so it cannot parse a `case` pattern inside one.
const filesystemTypesScript = `if [ "$(uname -s)" != Darwin ]; then
    exec stat -f -c %T -- "$@"
fi
mounted_type() {
    best= found=
    while IFS= read -r line; do
        head=${line% (*}
        [ "$head" != "$line" ] || continue
        case $head in *" on /"*) ;; *) continue ;; esac
        point=/${head#* on /}
        case $1 in *" $point") ;; *) continue ;; esac
        [ "${#point}" -ge "${#best}" ] || continue
        options=${line#"$head ("}
        best=$point found=${options%%[,)]*}
    done
    printf '%s' "$found"
}
mounts=$(mount) || exit 1
for path do
    usage=$(df -P -- "$path" | sed -n 2p)
    [ -n "$usage" ] || { printf 'df reported no filesystem for %s\n' "$path" >&2; exit 1; }
    filesystem=$(printf '%s\n' "$mounts" | mounted_type "$usage")
    [ -n "$filesystem" ] || { printf 'mount lists no filesystem holding %s\n' "$path" >&2; exit 1; }
    printf '%s\n' "$filesystem"
done`

// ProbeFilesystemTypes is the filesystem type of each directory, probed on
// the host that owns it: the one that runs the container engine, or a bare
// session's own machine. ssh names that host; nil probes this machine.
//
// The reply is positional, so the whole batch fails unless the host answered
// for every directory in order.
func ProbeFilesystemTypes(ssh *core.SshTarget, paths []string, executor core.CommandExecutor) ([]string, error) {
	if len(paths) == 0 {
		return []string{}, nil
	}
	args := []string{"sh", "-c", filesystemTypesScript, "hel-filesystem"}
	args = append(args, paths...)
	command := podmanHost{ssh: ssh}.command(args, "probe mount source filesystem")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("filesystem probe failed with status %d: %s", output.Status, strings.TrimSpace(preflightLossy(output.Stderr)))
	}
	lines := preflightLines(preflightLossy(output.Stdout))
	types := make([]string, 0, len(lines))
	for _, line := range lines {
		types = append(types, strings.TrimSpace(line))
	}
	if len(types) != len(paths) {
		return nil, fmt.Errorf("filesystem probe named %d filesystems for %d directories", len(types), len(paths))
	}
	return types, nil
}

// preflightLossy is Rust's String::from_utf8_lossy.
func preflightLossy(data []byte) string {
	return strings.ToValidUTF8(string(data), "�")
}
