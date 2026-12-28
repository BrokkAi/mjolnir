package daemon

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type projectPreflightHost struct {
	core.CommandExecutorDefaults
	t            *testing.T
	present      bool
	publications int
	commands     int
	ensures      int
}

func (h *projectPreflightHost) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.commands++
	line := command.Args[len(command.Args)-1]
	switch {
	case command.Purpose == "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case command.Purpose == "verify shared Mjolnir worker":
		h.ensures++
		if !h.present {
			return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	case command.Purpose == "publish and link Mjolnir worker":
		h.present = true
		h.publications++
		return core.CommandOutput{}, nil
	case strings.Contains(line, `"windows-git"`):
		if !h.present {
			return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-missing\r\n")}, nil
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
func (h *projectPreflightHost) CancellationRequestedWithoutDeadline() bool { return false }
func (h *projectPreflightHost) PauseDeadline() *core.DeadlinePause         { return core.DeadlinePauseNone() }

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
	config.Targets["win"] = template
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
