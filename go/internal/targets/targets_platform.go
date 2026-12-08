// Port of mj-targets/src/targets/platform.rs.

package targets

import (
	"errors"
	"fmt"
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

// windowsPlatformScript reports `Windows <architecture>` for a host whose
// OpenSSH default shell is `cmd.exe` (an unset `DefaultShell` is `cmd.exe`),
// and fails for any other shell: every command line Mjolnir sends a Windows
// host is `cmd.exe` syntax.
const windowsPlatformScript = "try { $s = (Get-ItemProperty -LiteralPath 'HKLM:\\SOFTWARE\\OpenSSH' -Name DefaultShell).DefaultShell } catch { $s = '' }; " +
	"if ($s -and -not $s.Trim().ToLowerInvariant().EndsWith('cmd.exe')) { [Console]::Error.WriteLine('the OpenSSH DefaultShell is ' + $s + ', but Mjolnir needs cmd.exe (the default); remove HKLM:\\SOFTWARE\\OpenSSH\\DefaultShell'); exit 1 }; " +
	"[Console]::Out.Write('Windows ' + $env:PROCESSOR_ARCHITECTURE)"

// SSHPlatformProbe is the platform probe for a host configured as ssh.Os.
func SSHPlatformProbe(ssh *core.SshTarget) core.CommandSpec {
	var command core.CommandSpec
	switch ssh.Os {
	case core.SshHostOsWindows:
		command = core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, windowsPlatformScript, nil)
	case core.SshHostOsPosix:
		command = core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"uname", "-sm"})
	default:
		panic(fmt.Sprintf("unclassified SSH host os %q", string(ssh.Os)))
	}
	return command.WithPurpose("detect target platform")
}

func PlatformProbe(locator *core.TargetsTargetLocator) core.CommandSpec {
	if locator.Kind == core.TargetsTargetLocatorSshBare {
		return SSHPlatformProbe(locator.SSH)
	}
	return core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"uname", "-sm"}).
		WithPurpose("detect target platform")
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
		return TargetPlatformParse(text)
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

// SessionImagePlatform is the OCI platform of a container target, before its
// container exists.
func SessionImagePlatform(template core.TargetTemplate, executor core.CommandExecutor) (string, error) {
	host, container, ok := core.TargetTemplateImageHost(template)
	if !ok {
		return "", errors.New("image operation requires a container target")
	}
	var architecture string
	switch {
	case container.Platform != nil:
		for _, part := range strings.Split(*container.Platform, "/") {
			if normalized, err := NormalizeArchitecture(part); err == nil {
				architecture = normalized
				break
			}
		}
		if architecture == "" {
			return "", errors.New("unsupported container platform")
		}
	case host.Kind == core.ImageHostAppleContainer || host.Kind == core.ImageHostSshAppleContainer:
		architecture = "aarch64"
	default:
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
	}
	switch architecture {
	case "x86_64":
		return "linux/amd64", nil
	case "aarch64":
		return "linux/arm64", nil
	}
	panic("unreachable: NormalizeArchitecture names only x86_64 and aarch64")
}
