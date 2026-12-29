// Port of mj-targets/src/targets/platform.rs.

package targets

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type TargetOs int

const (
	TargetOsLinux TargetOs = iota
	TargetOsDarwin
	TargetOsWindows
)

// TargetPlatform is the platform of the execution boundary, which may differ
// from both the controller and the host of a Linux container.
type TargetPlatform struct {
	Os           TargetOs
	Architecture string
}

// TargetPlatformParse reads `uname -sm` output (Rust: TargetPlatform::parse).
func TargetPlatformParse(uname string) (TargetPlatform, error) {
	// Windows SSH reports only the architecture, unlike uname.
	windowsArch := ""
	for _, line := range strings.Split(uname, "\n") {
		if strings.TrimSpace(line) != "" {
			windowsArch = strings.TrimSpace(line)
		}
	}
	if windowsArch == "%PROCESSOR_ARCHITECTURE%" {
		return TargetPlatform{}, errors.New(`The host is not Windows (set os = "posix"), or its OpenSSH default shell is not cmd.exe; remove DefaultShell under HKLM\SOFTWARE\OpenSSH with: reg delete HKLM\SOFTWARE\OpenSSH /v DefaultShell /f`)
	}
	switch strings.ToUpper(windowsArch) {
	case "AMD64", "ARM64", "X86":
		arch, err := NormalizeArchitecture(windowsArch)
		if err != nil {
			return TargetPlatform{}, fmt.Errorf("unsupported Windows platform response %s: %w", core.RustDebugString(uname), err)
		}
		return TargetPlatform{Os: TargetOsWindows, Architecture: arch}, nil
	}
	fields := strings.Fields(uname)
	field := func(index int) (string, bool) {
		if index < len(fields) {
			return fields[index], true
		}
		return "", false
	}
	var os TargetOs
	switch first, ok := field(0); {
	case ok && first == "Linux":
		os = TargetOsLinux
	case ok && first == "Darwin":
		os = TargetOsDarwin
	case ok && first == "Windows":
		os = TargetOsWindows
	case ok:
		return TargetPlatform{}, fmt.Errorf("unsupported target operating system Some(%s)", core.RustDebugString(first))
	default:
		return TargetPlatform{}, errors.New("unsupported target operating system None")
	}
	second, _ := field(1)
	architecture, err := NormalizeArchitecture(second)
	if err != nil {
		return TargetPlatform{}, err
	}
	if len(fields) > 2 {
		return TargetPlatform{}, fmt.Errorf("invalid target platform response %s", core.RustDebugString(uname))
	}
	return TargetPlatform{Os: os, Architecture: architecture}, nil
}

// NormalizeArchitecture is the architecture name Mjolnir uses. ASCII case is
// folded because Windows reports `AMD64` and `ARM64`.
func NormalizeArchitecture(architecture string) (string, error) {
	switch strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, architecture) {
	case "x86_64", "amd64":
		return "x86_64", nil
	case "aarch64", "arm64":
		return "aarch64", nil
	default:
		return "", fmt.Errorf("unsupported target architecture %s", core.RustDebugString(architecture))
	}
}

// SSHPlatformProbe is the platform probe for a host configured as ssh.Os.
func SSHPlatformProbe(ssh *core.SshTarget) core.CommandSpec {
	var command core.CommandSpec
	switch ssh.Os {
	case core.SshHostOsWindows:
		command = core.SSHWindowsEnvironmentProbe(core.SshTrafficClassControl, ssh, false)
	case core.SshHostOsPosix:
		command = core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"uname", "-sm"})
	default:
		panic(fmt.Sprintf("unclassified SSH host os %q", string(ssh.Os)))
	}
	return command.WithPurpose("detect target platform")
}

// PlatformProbe asks a target that is not this machine what it runs; a local
// bare target answers with LocalPlatform.
func PlatformProbe(locator *core.TargetsTargetLocator) core.CommandSpec {
	if locator.Kind == core.TargetsTargetLocatorSshBare {
		return SSHPlatformProbe(locator.SSH)
	}
	return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"uname", "-sm"}).
		WithPurpose("detect target platform")
}

// LocalPlatform is the platform of this machine, where a local bare session
// runs: this build's GOOS and GOARCH, which need no `uname` (Windows has
// none), and which name the native worker built beside `mj` for it.
func LocalPlatform() (TargetPlatform, error) {
	var os TargetOs
	switch runtime.GOOS {
	case "linux":
		os = TargetOsLinux
	case "darwin":
		os = TargetOsDarwin
	case "windows":
		os = TargetOsWindows
	default:
		return TargetPlatform{}, fmt.Errorf("unsupported target operating system Some(%s)", core.RustDebugString(runtime.GOOS))
	}
	architecture, err := NormalizeArchitecture(runtime.GOARCH)
	if err != nil {
		return TargetPlatform{}, err
	}
	return TargetPlatform{Os: os, Architecture: architecture}, nil
}

func parseSSHPlatform(command *core.CommandSpec, raw core.CommandOutput, ssh *core.SshTarget) (TargetPlatform, error) {
	output, err := CheckOutput(command, raw)
	if err != nil {
		return TargetPlatform{}, err
	}
	text, err := libFromUTF8(output.Stdout)
	if err != nil {
		return TargetPlatform{}, err
	}
	platform, parseErr := TargetPlatformParse(text)
	if parseErr != nil && ssh.Os == core.SshHostOsWindows {
		return TargetPlatform{}, fmt.Errorf("Windows platform probe returned %s: %w", core.RustDebugString(text), parseErr)
	}
	return platform, parseErr
}

// ResolvePOSIXPlatform checks an inconclusive uname result after SSH completed.
// Only the outer SSH status indicates transport failure, never a batch frame.
func ResolvePOSIXPlatform(executor core.CommandExecutor, ssh *core.SshTarget, sshStatus int, platform TargetPlatform, err error) (TargetPlatform, error) {
	if err == nil && platform.Os != TargetOsWindows {
		return platform, nil
	}
	if sshStatus != core.SSHTransportExitStatus {
		if windows, ok := ConfirmWindowsSSHHost(executor, ssh); ok {
			return windows, nil
		}
	}
	if err == nil {
		err = errors.New("invalid target platform response: uname reported Windows")
	}
	return TargetPlatform{}, err
}

// ConfirmWindowsSSHHost asks a host recorded as POSIX, whose POSIX probe
// was inconclusive, whether it is a Windows host
// whose OpenSSH default shell is cmd.exe. Only an answer naming a supported
// Windows architecture confirms it; any other answer or failure leaves the
// caller's own diagnosis standing.
func ConfirmWindowsSSHHost(executor core.CommandExecutor, ssh *core.SshTarget) (TargetPlatform, bool) {
	asWindows := ssh.Clone()
	asWindows.Os = core.SshHostOsWindows
	platform, err := DetectSSHPlatform(executor, &asWindows)
	return platform, err == nil && platform.Os == TargetOsWindows
}

// DetectSSHPlatform is the one place Mjolnir learns what a bare SSH host
// runs. It asks as the host is recorded; a host recorded as POSIX whose
// `uname` is inconclusive is asked once whether it runs Windows. The platform's Os
// says which, so a caller that owns the machine's record can correct it.
func DetectSSHPlatform(executor core.CommandExecutor, ssh *core.SshTarget) (TargetPlatform, error) {
	command := SSHPlatformProbe(ssh)
	output, err := executor.Execute(&command)
	if err != nil {
		return TargetPlatform{}, err
	}
	platform, err := parseSSHPlatform(&command, output, ssh)
	if ssh.Os.IsPosix() {
		return ResolvePOSIXPlatform(executor, ssh, output.Status, platform, err)
	}
	return platform, err
}

// WindowsHostRecordedAsPosixError is a host that answered as Windows while
// its machine is still recorded as Linux or macOS. Creating a session and
// probing the machine record the answer; this is what an operation that runs
// on the record as it stands reports instead of acting on the wrong one.
type WindowsHostRecordedAsPosixError struct {
	Destination string
	Platform    TargetPlatform
}

func (e *WindowsHostRecordedAsPosixError) Error() string {
	return fmt.Sprintf("%s runs Windows, but its machine is recorded as a Linux or macOS host; open the machine in Settings and choose Detect runtimes to record it", e.Destination)
}

// ProbeSSHPlatform is DetectSSHPlatform for an operation that runs on the
// host as recorded: a Windows answer from a host recorded as POSIX is a
// WindowsHostRecordedAsPosixError, never a Windows plan for POSIX commands.
func ProbeSSHPlatform(executor core.CommandExecutor, ssh *core.SshTarget) (TargetPlatform, error) {
	platform, err := DetectSSHPlatform(executor, ssh)
	if err == nil && platform.Os == TargetOsWindows && ssh.Os.IsPosix() {
		return TargetPlatform{}, &WindowsHostRecordedAsPosixError{Destination: ssh.Destination, Platform: platform}
	}
	return platform, err
}

// ConfiguredSessionImageArchitecture returns the normalized worker architecture
// or an empty string when only the engine can tell.
func ConfiguredSessionImageArchitecture(host core.ImageHost, container *core.ContainerTemplate) (string, error) {
	if container.Platform != nil {
		for _, part := range strings.Split(*container.Platform, "/") {
			if normalized, err := NormalizeArchitecture(strings.TrimSpace(part)); err == nil {
				return normalized, nil
			}
		}
		return "", errors.New("unsupported container platform")
	}
	if host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer {
		return "aarch64", nil
	}
	return "", nil
}

// SessionImagePlatform is the OCI platform of a container target, before its
// container exists.
func SessionImagePlatform(template core.TargetTemplate, executor core.CommandExecutor) (string, error) {
	arch, err := SessionImageArchitecture(template, executor)
	if err != nil {
		return "", err
	}
	return core.CanonicalImagePlatform(arch), nil
}

// SessionImageArchitecture returns the normalized architecture of the image
// before the container exists, probing only when the template leaves it open.
func SessionImageArchitecture(template core.TargetTemplate, executor core.CommandExecutor) (string, error) {
	host, container, ok := core.TargetTemplateImageHost(template)
	if !ok {
		return "", errors.New("image operation requires a container target")
	}
	if arch, err := ConfiguredSessionImageArchitecture(host, container); err != nil || arch != "" {
		return arch, err
	}

	var name string
	// The engine owns its native architecture, including Docker Desktop
	// on a Windows daemon host where uname is not available.
	var args []string
	switch host.Engine() {
	case "podman":
		name = "Podman"
		args = []string{"podman", "info", "--format", "{{.Host.Arch}}"}
	case "docker":
		name = "Docker"
		args = []string{"docker", "info", "--format", "{{.Architecture}}"}
	default:
		name = "Nitro"
		args = []string{"uname", "-sm"} // Nitro hosts run Linux.
	}
	arch, err := probeImageArchitecture(host, executor, args)
	if err == nil || errors.Is(err, core.ErrOperationCancelled) || core.IsPreparationCancelled(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return arch, err
	}
	return "", core.RefusalPreconditionf("Could not detect the image architecture for %s. Check that the runtime is installed on its host and start it if needed. Try again or choose another runtime.", name).Wrap(err)
}

func probeImageArchitecture(host core.ImageHost, executor core.CommandExecutor, args []string) (string, error) {
	output, err := ExecuteChecked(executor, host.Command(args, "detect image platform"))
	if err != nil {
		return "", err
	}
	text, err := libFromUTF8(output.Stdout)
	if err != nil {
		return "", err
	}
	if host.Kind == core.ImageHostSshNitro {
		platform, err := TargetPlatformParse(text)
		return platform.Architecture, err
	}
	return NormalizeArchitecture(strings.TrimSpace(text))
}
