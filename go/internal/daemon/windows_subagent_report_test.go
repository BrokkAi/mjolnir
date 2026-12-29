package daemon

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsReportReadUsesTargetAbsolutePathAndDirectWorker(t *testing.T) {
	layout := controller.SessionExportLayout{
		Backend:       core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: `.local\share\hel\workspaces\` + workerCommandTestSession},
		WorkspaceRoot: `C:\Users\dev`, ReportRoot: `C:\Users\dev\project\.mj\agents`, PrimaryRepository: "project",
		Repositories: []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}},
	}
	report := `C:\Users\dev\project\.mj\agents\0123456789abcdef0123456789abcdef\report.txt`
	args, err := readLinesArguments(&layout, report, &core.SubagentToolActionReadRemote{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, core.EncodePath(report)) || !slices.Contains(args, layout.ReportRoot) {
		t.Fatalf("read arguments %q", args)
	}
	command, err := workerCommandSpecFor(&layout, workerCommandTestSession, "hel", args, "read report")
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(command.Args, " ")
	if !strings.Contains(line, `hel.exe`) || !strings.Contains(line, "read-lines") || !strings.Contains(strings.ReplaceAll(line, `"^%"`, "%"), core.EncodePath(report)) || strings.Contains(line, "sh -c") {
		t.Fatalf("read command %s %s", command.Program, line)
	}
}

func TestWindowsFileTransfersUseDirectSSHAndTheStagedControlName(t *testing.T) {
	layout := controller.SessionExportLayout{Backend: core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows},
		Workspace: `.local\share\hel\workspaces\` + workerCommandTestSession,
	}}
	if sameHostPipelineSSH(&layout.Backend) != nil {
		t.Fatal("Windows SSH transfers must not use the POSIX same-host pipeline")
	}
	upload, err := workerCommandSpec(layout, workerCommandTestSession, []string{"write-file", "--path", "test"}, "session file write")
	if err != nil || !strings.Contains(strings.Join(upload.Args, " "), `\hel.exe"`) {
		t.Fatalf("Windows workspace upload must run hel.exe: %+v, %v", upload, err)
	}
	read, err := readCommand(layout, workerCommandTestSession, "hel", []string{"fetch"})
	if err != nil {
		t.Fatal(err)
	}
	if read.SSHGzipStdout || read.SSHGzipStdin || read.SSHSession == nil {
		t.Fatalf("Windows fetch must use direct SSH without gzip: %+v", read)
	}
	for _, kind := range []checkpoint.FetchedKind{checkpoint.FetchedKindFile, checkpoint.FetchedKindDirectory} {
		write, err := storeCommand(layout, workerCommandTestSession, workerCommandTestSession, fetchTransferFetched(t, kind), "/w/out")
		if err != nil {
			t.Fatal(err)
		}
		if write.SSHGzipStdin || write.SSHGzipStdout || write.SSHSession == nil {
			t.Fatalf("Windows store-fetch %v must use direct SSH without gzip: %+v", kind, write)
		}
	}
	control, err := workerCommandSpecFor(&layout, workerCommandTestSession, targets.ControlWorkerName, []string{"fetch"}, "fetch")
	if err != nil {
		t.Fatal(err)
	}
	name := workerstaging.WorkerBinaryNameForTarget(&layout.Backend, targets.ControlWorkerName)
	if name != targets.ControlWorkerName+".exe" || !strings.Contains(strings.Join(control.Args, " "), `\`+name+`"`) {
		t.Fatalf("retry must run the staged control worker %q: %q", name, control.Args)
	}
}

func TestPosixReportReadKeepsAbsoluteAndRelativePaths(t *testing.T) {
	layout := controller.SessionExportLayout{
		Backend:       core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsPosix}},
		WorkspaceRoot: "/home/dev", ReportRoot: "/home/dev/project/.mj/agents", PrimaryRepository: "project",
		Repositories: []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}},
	}
	for path, want := range map[string]string{"/home/dev/project/.mj/agents/child/report": "/home/dev/project/.mj/agents/child/report", "notes.txt": "/home/dev/project/notes.txt"} {
		_, got, err := fetchTargetPath(&layout, path)
		if err != nil || got != want {
			t.Fatalf("%q => %q, want %q: %v", path, got, want, err)
		}
	}
}

// A Windows worker may answer a network path inside an allowed root, such as
// a temporary folder on a share (#2046); it is absolute as the target reads it.
func TestWindowsReportReadKeepsANetworkPathAbsolute(t *testing.T) {
	layout := controller.SessionExportLayout{
		Backend:       core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: `.local\share\hel\workspaces\` + workerCommandTestSession},
		WorkspaceRoot: `\\server\share\dev`, ReportRoot: `\\server\share\dev\project\.mj\agents`, PrimaryRepository: "project",
		Repositories: []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}},
	}
	for _, path := range []string{`\\server\share\tmp\notes.txt`, `//server/share/tmp/notes.txt`, `\\?\UNC\server\share\tmp\notes.txt`, `C:\Users\dev\notes.txt`} {
		_, got, err := fetchTargetPath(&layout, path)
		if err != nil || got != path {
			t.Fatalf("%q => %q, %v; want it unchanged", path, got, err)
		}
	}
}
