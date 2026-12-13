package workerstaging

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsSSHRefreshAndCandidateUseDirectWorkerCommands(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: "workspace/" + id}
	workerRoot, err := core.WorkerRoot(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	var clear, manifest bool
	check := func(command *core.CommandSpec) {
		args := strings.ToLower(strings.Join(command.Args, " "))
		if strings.Contains(args, "powershell") || strings.Contains(args, "sh -c") {
			t.Fatalf("shell command: %v", command.Args)
		}
		if command.Purpose == "replace profile configuration while retaining native state" {
			clear = strings.Contains(args, "clear-windows-profile") && strings.Contains(args, "--protected")
		}
		if command.Purpose == "upload reload candidate manifest" {
			manifest = strings.Contains(args, "write-private-file") && strings.Contains(args, "manifest.json")
		}
	}
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		check(command)
		if strings.Contains(strings.Join(command.Args, " "), "read-launch") {
			return core.CommandOutput{Stdout: []byte(`{}`)}, nil
		}
		return core.CommandOutput{}, nil
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		check(command)
		_, err := io.Copy(io.Discard, input)
		return core.CommandOutput{}, err
	}
	stage := t.TempDir()
	profile := filepath.Join(stage, "profile")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"launch.json", "ownership.json", core.WorkerPeerFile, "manifest.json"} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := ClearProfileConfiguration(executor, locator, id, `.local\share\hel\profiles\session`, core.HarnessKindCodex); err != nil {
		t.Fatal(err)
	}
	staged := StagedWorkerProfile{Launch: filepath.Join(stage, "launch.json"), Ownership: filepath.Join(stage, "ownership.json"), Profile: profile}
	if err := InstallReloadCandidate(executor, locator, id, workerRoot, "candidate", filepath.Join(stage, "manifest.json"), staged); err != nil {
		t.Fatal(err)
	}
	if !clear || !manifest {
		t.Fatalf("clear command=%v manifest command=%v", clear, manifest)
	}
}
