package targets

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type recordingOperationsExecutor struct {
	core.ProcessExecutor
	command core.CommandSpec
}

func (e *recordingOperationsExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.command = *command
	return e.ProcessExecutor.Execute(command)
}
func (e *recordingOperationsExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	e.command = *command
	return e.ProcessExecutor.ExecuteCleanup(command)
}

func TestOperationsPOSIXDirectoryAndNotice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX target fixture")
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	executor := &recordingOperationsExecutor{}
	ops := OperationsFor(locator, nil)
	directory := filepath.Join(root, "report with spaces")
	resolved, err := ops.EnsurePrivateDirectory(executor, id, directory, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectedDirectory, err := filepath.EvalSymlinks(directory)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != expectedDirectory {
		t.Fatalf("directory %q: %v", resolved, err)
	}
	expected, err := core.CommandOnLocator(core.SshTrafficClassControl, locator, id, []string{"sh", "-c", prepareReportDirScript, "sh", directory, "", core.ProjectReportRootDir}, "create the sub-agent report directory")
	if err != nil || !reflect.DeepEqual(executor.command, expected) {
		t.Fatalf("directory command = %#v, want %#v, err %v", executor.command, expected, err)
	}
	name := core.DaemonReturnNoticeFile
	file := filepath.Join(root, name)
	if err := os.WriteFile(file, []byte("notice"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ops.RemoveWorkerRootFile(executor, root, name, "remove a parked sub-agent's daemon-return notice"); err != nil {
		t.Fatal(err)
	}
	expected = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", "rm -f -- " + core.PosixQuote(root+"/"+name)}).WithPurpose("remove a parked sub-agent's daemon-return notice")
	if !reflect.DeepEqual(executor.command, expected) {
		t.Fatalf("notice command = %#v, want %#v", executor.command, expected)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("notice remains: %v", err)
	}
	if err := ops.RemoveWorkerRootFile(executor, root, name, "remove a parked sub-agent's daemon-return notice"); err != nil {
		t.Fatalf("missing notice: %v", err)
	}
	for _, invalid := range []string{"", ".", "..", "a/b", `a\b`, "notice.", "notice ", "notice:stream"} {
		if err := ops.RemoveWorkerRootFile(executor, root, invalid, "remove a parked sub-agent's daemon-return notice"); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestOperationsRemotePOSIXReportRemovalUsesWorkerWalk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := "/work/" + id + "/.mj/agents"
	locator := &core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "dev@example.invalid", SSHArgs: []string{}},
		Workspace: "/work/" + id,
	}
	var command core.CommandSpec
	executor := &testExecutor{execute: func(spec *core.CommandSpec) (core.CommandOutput, error) {
		command = *spec
		return core.CommandOutput{}, nil
	}}
	err := OperationsFor(locator, nil).RemoveSubagentReports(executor, id, root, root, []string{"aa"})
	if err != nil {
		t.Fatal(err)
	}
	if command.Purpose != "remove sub-agent report directories" {
		t.Fatalf("purpose = %q", command.Purpose)
	}
	joined := command.Program + " " + strings.Join(command.Args, " ")
	for _, want := range []string{"sh", "worker", "remove-subagent-reports", "--root", root, "--expected-root", root, "--child", "aa"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("remote report removal command lacks %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "rm -rf") {
		t.Fatalf("remote report removal still deletes by path: %s", joined)
	}
}

func TestOperationsWindowsNoticeUsesPinnedStore(t *testing.T) {
	locator := windowsLocator()
	fixture := &windowsCleanupFixture{}
	ops := OperationsFor(locator, fixture)
	root := `C:\worker root`
	if err := ops.RemoveWorkerRootFile(&testExecutor{}, root, core.DaemonReturnNoticeFile, "remove a parked sub-agent's daemon-return notice"); err != nil {
		t.Fatal(err)
	}
	want := []string{"remove-worker-root-file", "--root", root, "--name", core.DaemonReturnNoticeFile}
	if !reflect.DeepEqual(fixture.args, want) {
		t.Fatalf("args = %#v, want %#v", fixture.args, want)
	}
}

func TestOperationsPOSIXReportRemoval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX target fixture")
	}
	const id = "0123456789abcdef0123456789abcdef"
	temp := t.TempDir()
	root := filepath.Join(temp, ".mj", "agents")
	for _, child := range []string{"aa", "bb"} {
		if err := os.MkdirAll(filepath.Join(root, child), 0700); err != nil {
			t.Fatal(err)
		}
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(temp, id)}
	executor := &recordingOperationsExecutor{}
	ops := OperationsFor(locator, nil)
	if err := ops.RemoveSubagentReports(executor, id, root, "", []string{"aa"}); err != nil {
		t.Fatal(err)
	}
	if executor.command.Program != "" {
		t.Fatalf("local POSIX report removal ran a command: %#v", executor.command)
	}
	if _, err := os.Stat(filepath.Join(root, "aa")); !os.IsNotExist(err) {
		t.Fatalf("removed child: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "bb")); err != nil {
		t.Fatalf("sibling: %v", err)
	}
	outside := filepath.Join(temp, "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(temp, "linked", ".mj-agents")
	if err := os.Mkdir(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := ops.RemoveSubagentReports(executor, id, link, "", []string{"aa"}); err == nil {
		t.Fatal("accepted symbolic-link root")
	}
}
