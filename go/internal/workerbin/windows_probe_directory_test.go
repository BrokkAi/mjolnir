package workerbin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsDirectoryProbeReportsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("unsaved"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(file, "below")} {
		if got, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: path, mode: "directory"}); err != nil || got != "not-directory\n" {
			t.Errorf("%s: got %q, %v", path, got, err)
		}
	}
}

type stagedLoginExecutor struct {
	core.ProcessExecutor
	executable string
}

func (e stagedLoginExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	// Run the installed worker argv from the SSH command on this host.
	commands, err := core.FakeWindowsCommandLine(command.Args[len(command.Args)-1], nil)
	if err != nil {
		return core.CommandOutput{}, err
	}
	args := commands[len(commands)-1][1:]
	for i, arg := range args {
		args[i] = strings.ReplaceAll(arg, `\`, string(filepath.Separator))
	}
	local := core.NewCommandSpec(e.executable, args)
	local.SensitiveOutput = command.SensitiveOutput
	return e.ProcessExecutor.Execute(&local)
}

func checkStagedLogin(t *testing.T, root, home, owner, login string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	ops := targets.OperationsFor(locator, nil)
	gotOwner, gotLogin, err := ops.ReadStagedLogin(stagedLoginExecutor{executable: exe}, root, home, core.HarnessKindCodex)
	if err != nil || string(gotOwner) != owner || string(gotLogin) != login || (login == "" && gotLogin != nil) {
		t.Fatalf("ownership=%q login=%q err=%v", gotOwner, gotLogin, err)
	}
}

func TestWindowsProbeStagedLogin(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	path := filepath.Join(home, "auth.json")
	if err := os.WriteFile(path, []byte("login"), 0600); err != nil {
		t.Fatal(err)
	}
	checkStagedLogin(t, root, home, "", "login")
	ownership := filepath.Join(root, "ownership.json")
	if err := os.WriteFile(ownership, []byte("owner"), 0600); err != nil {
		t.Fatal(err)
	}
	checkStagedLogin(t, root, home, "owner", "login")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkStagedLogin(t, root, home, "owner", "")
}
