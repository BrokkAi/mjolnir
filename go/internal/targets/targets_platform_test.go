// Port of the tests in mj-targets/src/targets/platform.rs.

package targets

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDetectsSupportedPlatformsAndRejectsUnknownResponses(t *testing.T) {
	for _, supported := range []struct {
		text         string
		os           TargetOs
		architecture string
	}{
		{"Darwin arm64\n", TargetOsDarwin, "aarch64"},
		{"Darwin x86_64\n", TargetOsDarwin, "x86_64"},
		{"Linux aarch64\n", TargetOsLinux, "aarch64"},
		{"Linux x86_64\n", TargetOsLinux, "x86_64"},
		{"Windows AMD64", TargetOsWindows, "x86_64"},
		{"Windows ARM64\r\n", TargetOsWindows, "aarch64"},
		{"AutoRun output\r\nAMD64\r\n", TargetOsWindows, "x86_64"},
	} {
		platform, err := TargetPlatformParse(supported.text)
		if err != nil {
			t.Fatalf("%q: %v", supported.text, err)
		}
		if want := (TargetPlatform{Os: supported.os, Architecture: supported.architecture}); platform != want {
			t.Fatalf("%q = %+v, want %+v", supported.text, platform, want)
		}
	}
	for _, text := range []string{"FreeBSD arm64", "Linux riscv64", "Darwin", "", "Linux x86_64 junk"} {
		if _, err := TargetPlatformParse(text); err == nil {
			t.Fatalf("%q was accepted", text)
		}
	}
}

func TestWindowsHostDetectionAndRecordedPlatformMismatch(t *testing.T) {
	// A host that answers the way `cmd.exe` does: `uname` is not a command,
	// and cmd reports the processor architecture Windows names.
	var commands []string
	host := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := ""
		if len(command.Args) > 0 {
			line = command.Args[len(command.Args)-1]
		}
		commands = append(commands, line)
		if line == "echo %PROCESSOR_ARCHITECTURE%" {
			return core.CommandOutput{Status: 0, Stdout: []byte("AMD64\r\n"), Stderr: []byte{}}, nil
		}
		return core.CommandOutput{
			Status: 1,
			Stdout: []byte{},
			Stderr: []byte("'uname' is not recognized as an internal or external command"),
		}, nil
	}}
	ssh := core.SshTarget{Destination: "dev@win.test", SSHArgs: nil, Os: core.SshHostOsWindows}
	platform, err := ProbeSSHPlatform(host, &ssh)
	if err != nil {
		t.Fatal(err)
	}
	if want := (TargetPlatform{Os: TargetOsWindows, Architecture: "x86_64"}); platform != want {
		t.Fatalf("%+v", platform)
	}
	if commands[0] != "echo %PROCESSOR_ARCHITECTURE%" {
		t.Fatal(commands[0])
	}

	// Configured as POSIX, `uname` fails once, cmd answers once.
	commands = nil
	ssh.Os = core.SshHostOsPosix
	detected, err := DetectSSHPlatform(host, &ssh)
	if err != nil || detected != platform || len(commands) != 2 {
		t.Fatalf("%v %v %v", detected, err, commands)
	}
	commands = nil
	_, err = ProbeSSHPlatform(host, &ssh)
	var mismatch *WindowsHostRecordedAsPosixError
	if !errors.As(err, &mismatch) || mismatch.Platform != platform || strings.Contains(err.Error(), "config.toml") || strings.Contains(err.Error(), "os = ") {
		t.Fatal(err)
	}
	if len(commands) != 2 {
		t.Fatal(commands)
	}

	for _, test := range []struct {
		uname     string
		diagnosis string
	}{
		{"MINGW64_NT-10.0 x86_64", "MINGW64_NT"},
		{"", "operating system None"},
		{"AMD64", "invalid target platform"},
		{"ARM64", "invalid target platform"},
		{"Windows x86_64", "invalid target platform"},
		{"Linux x86_64", ""},
		{"Darwin arm64", ""},
	} {
		for _, reply := range []string{"AMD64", "%PROCESSOR_ARCHITECTURE%"} {
			calls := 0
			ex := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if command.Args[len(command.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
					return core.CommandOutput{Stdout: []byte(reply)}, nil
				}
				return core.CommandOutput{Stdout: []byte(test.uname)}, nil
			}}
			got, err := DetectSSHPlatform(ex, &ssh)
			if test.diagnosis == "" {
				if calls != 1 || err != nil || got.Os == TargetOsWindows {
					t.Fatal(test, calls, got, err)
				}
			} else if calls != 2 || (reply == "AMD64" && (err != nil || got != platform)) || (reply != "AMD64" && (err == nil || !strings.Contains(err.Error(), test.diagnosis))) {
				t.Fatal(test, reply, calls, got, err)
			}
		}
	}
	for _, failure := range []error{nil, context.Canceled, &core.CommandTimedOut{Program: "ssh"}} {
		calls := 0
		answers := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			calls++
			if failure != nil {
				return core.CommandOutput{}, failure
			}
			return core.CommandOutput{Status: core.SSHTransportExitStatus, Stderr: []byte("Connection refused")}, nil
		}}
		if _, err := DetectSSHPlatform(answers, &ssh); err == nil || calls != 1 || (failure != nil && err != failure) {
			t.Fatal(calls, err)
		}
	}
}

func TestWindowsPlatformProbeRefusesNonCmdShell(t *testing.T) {
	host := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 0, Stdout: []byte("%PROCESSOR_ARCHITECTURE%\n")}, nil
	}}
	ssh := core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}
	_, err := ProbeSSHPlatform(host, &ssh)
	if err == nil || !strings.Contains(err.Error(), "reg delete") {
		t.Fatalf("%v", err)
	}
}

func TestSessionImageArchitectureProbe(t *testing.T) {
	const private = "/private/socket"
	var output core.CommandOutput
	var failure error
	calls := 0
	executor := &testExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		calls++
		return output, failure
	}}
	docker := core.TargetTemplateLocalDocker{}
	output.Stdout = []byte("AMD64\n")
	if platform, err := SessionImagePlatform(docker, executor); err != nil || platform != "linux/amd64" || calls != 1 {
		t.Fatalf("platform %q after %d probes: %v", platform, calls, err)
	}
	for _, result := range []core.CommandOutput{
		{Status: 1, Stderr: []byte(private)},
		{Stdout: []byte(private)},
	} {
		output = result
		_, err := SessionImageArchitecture(docker, executor)
		if _, ok := core.RefusalOf(err); !ok || !strings.Contains(err.Error(), "Docker") || strings.Contains(err.Error(), private) || !strings.Contains(errors.Unwrap(err).Error(), private) {
			t.Fatalf("expected safe Docker refusal with private cause, got %v", err)
		}
	}
	failure = errors.New(private)
	_, err := SessionImageArchitecture(core.TargetTemplateLocalPodman{}, executor)
	if _, ok := core.RefusalOf(err); !ok || !errors.Is(err, failure) || !strings.Contains(err.Error(), "Podman") || strings.Contains(err.Error(), private) {
		t.Fatalf("expected safe Podman refusal wrapping executor failure, got %v", err)
	}
	for _, cancel := range []error{core.OperationCancelled("cancelled"), context.Canceled, context.DeadlineExceeded} {
		failure = cancel
		_, err := SessionImageArchitecture(docker, executor)
		if _, ok := core.RefusalOf(err); ok || !errors.Is(err, cancel) {
			t.Fatalf("cancellation became %v", err)
		}
	}
}

func TestSessionImageArchitectureWithoutProbe(t *testing.T) {
	platform := "linux/ ARM64 /v8"
	docker := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Platform: &platform}}
	for _, template := range []core.TargetTemplate{docker, core.TargetTemplateAppleContainer{}} {
		if arch, err := SessionImageArchitecture(template, nil); arch != "aarch64" || err != nil {
			t.Fatalf("architecture %q: %v", arch, err)
		}
	}
	platform = "linux/unknown"
	_, err := SessionImageArchitecture(docker, nil)
	if _, ok := core.RefusalOf(err); ok || err == nil {
		t.Fatalf("expected distinct configuration error, got %v", err)
	}
}
