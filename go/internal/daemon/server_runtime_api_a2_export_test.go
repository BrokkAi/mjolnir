// Tests of mj-daemon/src/server_runtime/api/tests.rs for the export helpers of
// api.rs (agent_working_directory, export_root_and_path, fetch_arguments,
// worker_output), as of Rust 1087a9799.

package daemon

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// refusedMessage is the English message of the core.Refusal err is.
func refusedMessage(t *testing.T, err error) string {
	t.Helper()
	var refused core.Refusal
	if !errors.As(err, &refused) {
		t.Fatalf("expected a refusal, got %#v", err)
	}
	return refused.Message()
}

func exportRootAndPathOf(t *testing.T, layout *controller.SessionExportLayout, path string) [2]string {
	t.Helper()
	root, resolved, err := exportRootAndPath(layout, path)
	if err != nil {
		t.Fatalf("export_root_and_path(%q): %v", path, err)
	}
	return [2]string{root, resolved}
}

// Hard-won: f870729d: relative export paths were searched one directory above the agent working directory.
func TestAFileExportResolvesARelativePathAgainstTheAgentsDirectory(t *testing.T) {
	// The shape `session_export_layout` builds for a bare project session whose
	// agent is launched in `/home/dev/project`.
	bare := controller.SessionExportLayout{
		Backend: core.TargetsTargetLocator{
			Kind:       core.TargetsTargetLocatorSshBare,
			SSH:        &core.SshTarget{Os: core.SshHostOsPosix},
			WorkerRoot: "/home/dev/.local/share/hel/workers/session",
		},
		WorkspaceRoot:     "/home/dev",
		ReportRoot:        "/home/dev/project/.mj/agents",
		PrimaryRepository: "project",
		Repositories: []checkpoint.CheckpointRepositorySpec{{
			ID:                  "project",
			RelativeDestination: "project",
			Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureMetadataOnly},
			OriginOverride:      nil,
		}},
		ManagedWorktree: nil,
	}
	directory, err := agentWorkingDirectory(&bare)
	if err != nil {
		t.Fatal(err)
	}
	if directory != "/home/dev/project" {
		t.Errorf("the workspace root is the project's parent, not where the agent runs: %q", directory)
	}

	// The shape it builds for a bundle session, whose agent is launched in the
	// primary repository under the target's workspace directory.
	bundle := controller.SessionExportLayout{
		Backend: core.TargetsTargetLocator{
			Kind:        core.TargetsTargetLocatorLocalPodman,
			ContainerID: "hel-session",
		},
		WorkspaceRoot:     "/workspace",
		ReportRoot:        "/workspace/.mj-agents",
		PrimaryRepository: "app",
		Repositories: []checkpoint.CheckpointRepositorySpec{
			{
				ID:                  "app",
				RelativeDestination: "app",
				Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureRemoteWorkspace},
			},
			{
				ID:                  "lib",
				RelativeDestination: "lib",
				Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureRemoteWorkspace},
			},
		},
		ManagedWorktree: nil,
	}
	directory, err = agentWorkingDirectory(&bundle)
	if err != nil {
		t.Fatal(err)
	}
	if directory != "/workspace/app" {
		t.Errorf("bundle agent directory = %q", directory)
	}

	// What the target is actually asked to read. The one-repository layout is
	// bounded by the agent's own directory, so the path it is handed is the one
	// the caller typed.
	if got := exportRootAndPathOf(t, &bare, "secret.txt"); got != [2]string{"/home/dev/project", "secret.txt"} {
		t.Errorf("bare secret.txt = %v", got)
	}
	// The bundle is bounded by the workspace root the repositories share, so
	// the path is rewritten to start at the primary repository.
	if got := exportRootAndPathOf(t, &bundle, "src/main.rs"); got != [2]string{"/workspace", "app/src/main.rs"} {
		t.Errorf("bundle src/main.rs = %v", got)
	}

	// A secondary repository sits beside the primary one under the workspace
	// root, so `..` reaches it. Before paths resolved in the agent's directory
	// this was `lib/README.md`; it must not have become unreachable (#1079).
	if got := exportRootAndPathOf(t, &bundle, "../lib/README.md"); got != [2]string{"/workspace", "lib/README.md"} {
		t.Errorf("bundle ../lib/README.md = %v", got)
	}
	if got := exportRootAndPathOf(t, &bundle, "./src/../src/main.rs"); got != [2]string{"/workspace", "app/src/main.rs"} {
		t.Errorf("bundle ./src/../src/main.rs = %v", got)
	}

	// Above the workspace root is refused, naming the directory the path was
	// resolved in relative to the workspace, and no absolute path.
	for _, escape := range []string{"../../etc/passwd", "../.."} {
		_, _, err := exportRootAndPath(&bundle, escape)
		if err == nil {
			t.Fatalf("%s must be refused, not attempted", escape)
		}
		message := refusedMessage(t, err)
		if message != escape+" climbs above the session workspace; it was resolved in app" {
			t.Errorf("unexpected refusal: %s", message)
		}
	}
	// A one-repository layout has no sibling to reach, and its workspace root
	// is the parent directory holding the user's other projects, not a boundary
	// Hel owns. `..` stops at the agent's directory there.
	_, _, err = exportRootAndPath(&bare, "../other-project/.env")
	if err == nil {
		t.Fatal("a single-repository layout must not reach outside its own directory")
	}
	message := refusedMessage(t, err)
	if message != "../other-project/.env climbs above the directory the agent runs in" {
		t.Errorf("unexpected refusal: %s", message)
	}
	for _, path := range []string{"../x", "/etc/x"} {
		_, _, err := exportRootAndPath(&bare, path)
		if message := refusedMessage(t, err); strings.Contains(message, "/home/dev") {
			t.Errorf("the refusal of %q names the agent directory: %s", path, message)
		}
	}
	// The boundary itself is a directory a fetch can archive.
	for _, boundary := range []struct {
		layout *controller.SessionExportLayout
		path   string
		root   string
	}{
		{&bundle, "..", "/workspace"},
		{&bare, ".", "/home/dev/project"},
	} {
		if got := exportRootAndPathOf(t, boundary.layout, boundary.path); got != [2]string{boundary.root, ""} {
			t.Errorf("boundary %q = %v", boundary.path, got)
		}
	}

	// What the worker is asked to fetch. A relative path arrives joined onto
	// its boundary; an absolute one, such as a report under the workspace root
	// or a probe in scratch, arrives as typed (#1327). Both may resolve only
	// inside the boundary, the report root or the target's temporary
	// directory, so a bare session's `/home/dev/other-project` stays out.
	fetch := func(layout *controller.SessionExportLayout, path string, mode checkpoint.FetchMode) string {
		arguments, err := fetchArguments(layout, path, mode)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(arguments, " ")
	}
	if got := fetch(&bundle, "../lib/README.md", checkpoint.FetchMode{}); got != "fetch --path /workspace/lib/README.md --encoded --requested-path=../lib/README.md --root /workspace --root /workspace/.mj-agents --temp" {
		t.Errorf("bundle fetch = %q", got)
	}
	if got := fetch(&bare, "/tmp/rust-veto-cf", checkpoint.FetchMode{List: true}); got != "fetch --path /tmp/rust-veto-cf --encoded --requested-path=/tmp/rust-veto-cf --root /home/dev/project --root /home/dev/project/.mj/agents --temp --list" {
		t.Errorf("bare fetch = %q", got)
	}
}

// Hard-won: 983f5078: DEBUG stderr lines contaminated the worker refusal returned to the caller.
func TestAWorkerRefusalIsReadWithoutTheLogLinesBesideIt(t *testing.T) {
	// F-13: with `RUST_LOG=debug` the worker's log shared standard error with
	// its refusal, and the 409 began with a DEBUG line.
	refused := func(stdout string, stderr string, worded bool) string {
		t.Helper()
		_, err := workerOutput(core.CommandOutput{
			Status: checkpoint.ExportRefusedExitCode,
			Stdout: []byte(stdout),
			Stderr: []byte(stderr),
		}, "branch export")
		var refusal core.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("a refusal, not %#v", err)
		}
		if refusal.Words().IsZero() == worded || server.ApiFailureFromError(t.Context(), err).Status != 409 {
			t.Fatalf("unexpected refusal for %q: %#v", stdout, refusal)
		}
		return refusal.Message()
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const log = "2026-09-23T19:52:35Z DEBUG mj_core::targets: target command finished\n"
	if got := refused("no push remote configured\n", log+"no push remote configured\n", false); got != "no push remote configured" {
		t.Errorf("stdout reason = %q", got)
	}
	// A worker from before the change says it only on standard error.
	if got := refused("", "no push remote configured\n", false); got != "no push remote configured" {
		t.Errorf("stderr reason = %q", got)
	}
	if got := refused("", "", true); got != "the target refused this request" {
		t.Errorf("no reason = %q", got)
	}
	const legacy = `{"refusal":{"format":"x"}} is not a regular file`
	if got := refused(legacy, "", false); got != legacy {
		t.Errorf("legacy reason = %q", got)
	}
	if got := refused("", log+legacy, false); got != log+legacy {
		t.Errorf("legacy stderr = %q", got)
	}
	if logged := logs.String(); logged != "" {
		t.Errorf("a refusal with nothing more to say was logged: %s", logged)
	}
	// A private diagnostic belongs only in the daemon log.
	const reason = "a\nb is not a regular file"
	const fixture = `{"refusal":{"format":"%s is not a regular file","args":[{"s":"a\nb"}]}}` + "\n"
	const git = "push the session branch: ! [rejected] HEAD -> work (fetch first)\nerror: failed to push some refs to '/home/private/origin.git'"
	if got := refused(fixture, log+git+"\n", true); got != reason {
		t.Errorf("structured reason = %q", got)
	}
	if logged := logs.String(); strings.Count(logged, "level=") != 1 || !strings.Contains(logged, "level=INFO") || !strings.Contains(logged, "/home/private/origin.git") {
		t.Errorf("the diagnostic is not logged once at INFO: %s", logged)
	}
}

func TestSessionDiffReportsAnOlderWorkersUsageErrorAsAnUpgradeRefusal(t *testing.T) {
	output := core.CommandOutput{
		Status: 2,
		Stdout: nil,
		Stderr: []byte("error: unexpected argument '--path=-literal' found"),
	}
	_, err := workerOutput(output, "session diff")
	var refusal core.Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("expected an upgrade refusal, got %#v", err)
	}
	if !strings.Contains(refusal.Message(), "resume the session to upgrade") {
		t.Errorf("the refusal does not say how to proceed: %s", refusal.Message())
	}
}
