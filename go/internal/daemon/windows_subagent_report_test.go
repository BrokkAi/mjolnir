package daemon

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	if !slices.Contains(args, report) || !slices.Contains(args, layout.ReportRoot) {
		t.Fatalf("read arguments %q", args)
	}
	command, err := workerCommandSpecFor(&layout, workerCommandTestSession, "hel", args, "read report")
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(command.Args, " ")
	if !strings.Contains(line, `hel.exe`) || !strings.Contains(line, "read-lines") || !strings.Contains(line, report) || strings.Contains(line, "sh -c") {
		t.Fatalf("read command %s %s", command.Program, line)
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
