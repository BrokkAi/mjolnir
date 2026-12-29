package daemon

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type projectPreflightHost struct {
	core.CommandExecutorDefaults
	t                *testing.T
	linux, cancelled bool
	// hung is a shell that never answers `uname` before the probe's
	// deadline; onProbe runs while the host is being asked.
	hung          bool
	onProbe       func()
	onCancelCheck func()
	uname         int
	present       bool
	ensureErr     error
	publications  int
	commands      int
	ensures       int
}

func (h *projectPreflightHost) CancellationRequested() bool { return h.cancelled || h.hung }
func (h *projectPreflightHost) CancellationRequestedWithoutDeadline() bool {
	if h.onCancelCheck != nil {
		h.onCancelCheck()
	}
	return h.cancelled
}
func (h *projectPreflightHost) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.commands++
	line := command.Args[len(command.Args)-1]
	switch {
	case command.Purpose == "detect target platform":
		if strings.Contains(line, "uname") {
			h.uname++
			if h.onProbe != nil {
				h.onProbe()
			}
			if h.hung {
				return core.CommandOutput{}, &core.CommandTimedOut{Program: command.Program, Purpose: command.Purpose, Timeout: 30 * time.Second}
			}
			if h.linux {
				return core.CommandOutput{Stdout: []byte("Linux x86_64\n")}, nil
			}
			return core.CommandOutput{Status: 1, Stderr: []byte("'uname' is not recognized as an internal or external command.\r\n")}, nil
		}
		if !strings.Contains(line, "%PROCESSOR_ARCHITECTURE%") {
			h.t.Fatalf("unexpected platform command %s", line)
		}
		return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
	case command.Purpose == "verify shared Mjolnir worker":
		h.ensures++
		if h.ensureErr != nil {
			return core.CommandOutput{}, h.ensureErr
		}
		if !h.present {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	case command.Purpose == "publish and link Mjolnir worker":
		h.present = true
		h.publications++
		return core.CommandOutput{}, nil
	case strings.Contains(line, `"windows-git"`):
		if !h.present {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		fields := strings.Fields(line)
		request, err := core.DecodeWindowsGitRequest(strings.Trim(fields[len(fields)-1], `"`))
		if err != nil {
			h.t.Fatal(err)
		}
		status := 0
		stdout := ""
		args := strings.Join(request.Args, " ")
		switch {
		case strings.Contains(args, "--show-toplevel"):
			stdout = "C:\\checkout\n"
		case strings.Contains(args, "--git-common-dir"):
			stdout = "C:\\checkout\\.git\n"
		case strings.Contains(args, "--show-current"):
			stdout = "main\n"
		case strings.Contains(args, "get-url"):
			stdout = "https://example.test/project.git\n"
		case strings.Contains(args, "config"):
			status = 1
		case strings.Contains(args, "remote"):
			stdout = "origin\n"
		}
		return core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: []byte(fmt.Sprintf("hel-run-start\n\nhel-run-exit: %d\n", status))}, nil
	default:
		return core.CommandOutput{}, nil
	}
}
func (h *projectPreflightHost) ExecuteWithoutDeadline(c *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(c)
}
func (h *projectPreflightHost) ExecuteCleanup(c *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(c)
}
func (h *projectPreflightHost) ExecuteCleanupWithTimeout(c *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return h.Execute(c)
}
func (h *projectPreflightHost) ExecuteWithStdin(_ *core.CommandSpec, r io.Reader) (core.CommandOutput, error) {
	_, err := io.Copy(io.Discard, r)
	return core.CommandOutput{}, err
}
func (h *projectPreflightHost) ExecuteWithStdinWithoutDeadline(c *core.CommandSpec, r io.Reader) (core.CommandOutput, error) {
	return h.ExecuteWithStdin(c, r)
}
func (h *projectPreflightHost) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func TestWindowsProjectPreflightAndDiscoveryPrepareMissingHelper(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config := core.DefaultConfig()
	unmarked := template
	unmarked.SSH.Os = core.SshHostOsPosix
	config.Targets["win"] = unmarked
	config.Machines["win"] = core.MachineSsh{SSH: unmarked.SSH, WorkspacePrefix: unmarked.WorkspacePrefix}
	host := &projectPreflightHost{t: t}
	invalid := "relative/path"
	if _, err := runNewPreflightWithExecutor(config, "", "win", &invalid, host); err == nil || host.commands != 0 {
		t.Fatalf("invalid preflight: %v, commands=%d", err, host.commands)
	}
	if _, _, err := mjimport.AcceptDirectory(template, invalid, host); err == nil || host.commands != 0 {
		t.Fatalf("invalid discovery: %v, commands=%d", err, host.commands)
	}
	directory := `C:\checkout`
	result, err := runNewPreflightWithExecutor(config, "", "win", &directory, host)
	if err != nil || result.ProjectDirectory == nil || *result.ProjectDirectory != directory || host.publications != 1 {
		t.Fatalf("preflight=%+v err=%v publications=%d", result, err, host.publications)
	}
	if host.uname != 1 || config.Targets["win"].SSHConnection().Os.IsWindows() {
		t.Fatal("wizard did not isolate detection")
	}
	config.Targets["win"] = template
	config.Machines["win"] = core.MachineSsh{SSH: template.SSH, WorkspacePrefix: template.WorkspacePrefix}
	ensures := host.ensures
	if _, err := runNewPreflightWithExecutor(config, "", "win", &directory, host); err != nil || host.ensures != ensures {
		t.Fatalf("warm preflight: %v, ensures=%d, want=%d", err, host.ensures, ensures)
	}
	host.present = false
	id, _, err := mjimport.AcceptDirectory(template, directory, host)
	if err != nil || id == "" || host.publications != 2 {
		t.Fatalf("discovery id=%q err=%v publications=%d", id, err, host.publications)
	}
}

func TestDetectLaunchWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	config := core.DefaultConfig()
	bare := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win"}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config.Targets["win"] = bare
	config.Machines["win"] = core.MachineSsh{SSH: bare.SSH, WorkspacePrefix: bare.WorkspacePrefix}
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	original := read()
	host := &projectPreflightHost{t: t, linux: true}
	if n, err := detectLaunchWindows(&config, bare, path, host); err != nil || n != nil || host.uname != 1 || read() != original {
		t.Fatalf("Linux notice=%v err=%v probes=%d", n, err, host.uname)
	}
	host.linux = false
	host.cancelled = true
	if _, err := detectLaunchWindows(&config, bare, path, host); !errors.Is(err, core.ErrOperationCancelled) || read() != original {
		t.Fatalf("cancel: %v", err)
	}
	host.cancelled = false
	// The probe's own deadline is not the user stopping the launch: a host
	// whose shell hangs leaves the launch to provisioning, which reports it.
	host.hung = true
	if n, err := detectLaunchWindows(&config, bare, path, host); err != nil || n != nil || config.Targets["win"].SSHConnection().Os.IsWindows() || read() != original {
		t.Fatalf("deadline notice=%v err=%v", n, err)
	}
	t.Run("handoff during probe", func(t *testing.T) {
		gate := core.UpgradeGate()
		defer gate.ExpireDrainForTest()
		h := &projectPreflightHost{t: t, onProbe: gate.BeginDraining}
		n, err := detectLaunchWindows(&config, bare, path, h)
		if !isUpgradeHandoffRefusal(err) || n != nil || read() != original {
			t.Fatalf("draining notice=%v err=%v config=%s", n, err, read())
		}
	})
	host.hung = false
	config.Targets["podman"] = core.TargetTemplateSshPodman{SSH: bare.SSH, ContainerTemplate: core.ContainerTemplate{Image: "example.test/image"}}
	if _, err := detectLaunchWindows(&config, config.Targets["podman"], path, host); err == nil || !strings.Contains(err.Error(), "Remove that runtime") || read() != original {
		t.Fatalf("podman: %v", err)
	}
	// A container runtime removed from the file while the host is asked no
	// longer stands in the way: Create decides against the locked file, and
	// the launch snapshot takes the machine as the file now holds it.
	removed := config
	removed.Targets = maps.Clone(config.Targets)
	removedPath := filepath.Join(t.TempDir(), "config.toml")
	if err := config.SaveTo(removedPath); err != nil {
		t.Fatal(err)
	}
	host.onProbe = func() {
		if _, _, err := core.ConfigUpdateTo(removedPath, func(disk *core.Config) (struct{}, error) {
			delete(disk.Targets, "podman")
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := detectLaunchWindows(&removed, removed.Targets["win"], removedPath, host); err != nil || n == nil || !removed.Targets["win"].SSHConnection().Os.IsWindows() || removed.Targets["podman"] != nil {
		t.Fatalf("removed during probe notice=%v err=%v targets=%v", n, err, removed.Targets)
	}
	host.onProbe = nil
	delete(config.Targets, "podman")
	stale := core.DefaultConfig()
	moved := bare
	moved.SSH.Host = "elsewhere"
	stale.Machines["win"] = core.MachineSsh{SSH: moved.SSH, WorkspacePrefix: moved.WorkspacePrefix}
	stale.Targets["win"] = moved
	if n, err := detectLaunchWindows(&stale, moved, path, host); err != nil || n != nil || stale.Targets["win"].SSHConnection().Os.IsWindows() || read() != original {
		t.Fatalf("stale notice=%v err=%v", n, err)
	}
	concurrent := config
	held := func() bool { return slices.Contains(core.UpgradeActiveLabels(), "windows detection save") }
	sawSave := false
	// ConfigUpdateToCancellable checks cancellation under the config lock.
	host.onCancelCheck = func() { sawSave = sawSave || held() }
	host.onProbe = func() {
		if held() {
			t.Fatal("SSH probe held save admission")
		}
	}
	if n, err := detectLaunchWindows(&config, bare, path, host); err != nil || n == nil || !config.Targets["win"].SSHConnection().Os.IsWindows() {
		t.Fatalf("Windows notice=%v err=%v", n, err)
	}
	if !sawSave || held() {
		t.Fatalf("save admitted=%v remaining work=%v", sawSave, core.UpgradeActiveLabels())
	}
	disk, err := core.ConfigLoadFrom(path)
	if err != nil || !disk.Machines["win"].(core.MachineSsh).SSH.Os.IsWindows() {
		t.Fatalf("saved config: %v %s", err, read())
	}
	if n, err := detectLaunchWindows(&concurrent, bare, path, host); err != nil || n != nil || !concurrent.Targets["win"].SSHConnection().Os.IsWindows() {
		t.Fatalf("concurrent notice=%v err=%v", n, err)
	}
	probes := host.uname
	if n, err := detectLaunchWindows(&disk, disk.Targets["win"], path, host); err != nil || n != nil || host.uname != probes {
		t.Fatalf("repeat notice=%v err=%v probes=%d", n, err, host.uname)
	}
}

func TestWindowsRecordingReportedOnceAfterDestinationPreparation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}}}})

	for _, fail := range []bool{true, false} {
		config := core.DefaultConfig()
		bare := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "user@win"}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
		config.Targets["win"] = bare
		config.Machines["win"] = core.MachineSsh{SSH: bare.SSH, WorkspacePrefix: bare.WorkspacePrefix}
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := config.SaveTo(path); err != nil {
			t.Fatal(err)
		}
		host := &projectPreflightHost{t: t, present: true}
		edit, err := detectLaunchWindows(&config, bare, path, host)
		if err != nil || edit == nil {
			t.Fatalf("recording=%v err=%v", edit, err)
		}
		ssh := core.SshTargetFromSshConnection(config.Targets["win"].SSHConnection())
		locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
		if fail {
			host.ensureErr = errors.New("worker unavailable")
		}
		prepErr := workerstaging.PrepareWindowsCleanupWorker(t.Context(), host, &locator)
		state := RuntimeState{revisions: newRuntimeRevisions(0)}
		notices, err := edit.report(&state, nil, prepErr)
		feed := *state.notices.Lock()
		state.notices.Unlock()
		if fail {
			const public = "Recorded that machine win runs Windows."
			if err == nil || !strings.Contains(err.Error(), public) || !strings.Contains(err.Error(), "worker unavailable") || len(notices) != 0 || len(feed) != 1 || !strings.Contains(feed[0].notice.Text, "user@win") || feed[0].publicText == nil || *feed[0].publicText != public {
				t.Fatalf("failed preparation: %v notices=%v feed=%+v", err, notices, feed)
			}
		} else if err != nil || len(feed) != 0 || len(notices) != 1 || !strings.Contains(notices[0].English(), "user@win") {
			t.Fatalf("successful preparation: %v notices=%v feed=%+v", err, notices, feed)
		}
	}
}
