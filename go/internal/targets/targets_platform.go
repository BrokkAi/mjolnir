// Port of mj-targets/src/targets/platform.rs.

package targets

import (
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

// ProbeSSHPlatform probes a bare SSH host's platform as configured. When a
// host configured as POSIX fails `uname`, it asks once whether it is a
// Windows host, and if so says which setting to change instead of reporting a
// failed `uname`.
func ProbeSSHPlatform(executor core.CommandExecutor, ssh *core.SshTarget) (TargetPlatform, error) {
	probe := func(ssh *core.SshTarget) (TargetPlatform, error) {
		output, err := ExecuteChecked(executor, SSHPlatformProbe(ssh))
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
	platform, err := probe(ssh)
	if err != nil && ssh.Os == core.SshHostOsPosix {
		asWindows := ssh.Clone()
		asWindows.Os = core.SshHostOsWindows
		if windows, windowsErr := probe(&asWindows); windowsErr == nil && windows.Os == TargetOsWindows {
			return TargetPlatform{}, fmt.Errorf("%s is a Windows host; set os = \"windows\" on its machine in config.toml", ssh.Destination)
		}
	}
	return platform, err
}

// ConfiguredSessionImagePlatform returns the OCI platform when the template
// determines it. An empty platform means only the engine can tell.
func ConfiguredSessionImagePlatform(host core.ImageHost, container *core.ContainerTemplate) (string, error) {
	if container.Platform != nil {
		for _, part := range strings.Split(*container.Platform, "/") {
			if normalized, err := NormalizeArchitecture(part); err == nil {
				return core.CanonicalImagePlatform(normalized), nil
			}
		}
		return "", errors.New("unsupported container platform")
	}
	if host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer {
		return "linux/arm64", nil
	}
	return "", nil
}

// SessionImagePlatform is the OCI platform of a container target, before its
// container exists.
func SessionImagePlatform(template core.TargetTemplate, executor core.CommandExecutor) (string, error) {
	host, container, ok := core.TargetTemplateImageHost(template)
	if !ok {
		return "", errors.New("image operation requires a container target")
	}
	if platform, err := ConfiguredSessionImagePlatform(host, container); err != nil || platform != "" {
		return platform, err
	}

	var architecture string
	// The engine owns its native architecture, including Docker Desktop
	// on a Windows daemon host where uname is not available.
	var args []string
	switch host.Engine() {
	case "podman":
		args = []string{"podman", "info", "--format", "{{.Host.Arch}}"}
	case "docker":
		args = []string{"docker", "info", "--format", "{{.Architecture}}"}
	default:
		args = []string{"uname", "-sm"} // Nitro hosts run Linux.
	}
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
		if err != nil {
			return "", err
		}
		architecture = platform.Architecture
	} else if architecture, err = NormalizeArchitecture(strings.TrimSpace(text)); err != nil {
		return "", err
	}
	return core.CanonicalImagePlatform(architecture), nil
}
