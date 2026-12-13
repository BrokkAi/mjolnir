// Port of the tests in mj-checkpoint/src/checkpoint/capture.rs
// (suspend_scope_tests and external_worktree_audit_tests).

package checkpoint

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCaptureAcceptsLegacyAndScopedSuspendAndRejectsMismatchedScope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := core.SuspendCapture{
		Operation:     "op",
		Checkout:      root,
		ChildSessions: []string{"child-a", "child-b"},
	}
	launch, err := json.Marshal(map[string]any{
		"session_id": "session", "harness": "codex", "bridge_command": "codex-acp",
		"bridge_args": []any{}, "environment": map[string]any{}, "cwd": root,
		"execution_policy": "configured_approvals", "run_mode": "checkpoint_only",
		"suspend_capture": scope,
	})
	checkpointNoError(t, err)
	checkpointWriteFile(t, filepath.Join(root, "launch.json"), launch)
	check := func() error {
		return verifyOriginDeltaCaptureScope(root, root, "session", nil, SystemGit{})
	}
	checkpointNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "op"))
	checkpointNoError(t, check())
	accepted := scope
	accepted.ChildSessions = slices.Clone(scope.ChildSessions)
	slices.Reverse(accepted.ChildSessions)
	checkpointNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, accepted))
	checkpointNoError(t, check())
	for _, field := range []string{"operation", "checkout", "children"} {
		bad := scope
		bad.ChildSessions = slices.Clone(scope.ChildSessions)
		switch field {
		case "operation":
			bad.Operation = "other"
		case "checkout":
			bad.Checkout = filepath.Join(root, "other")
		default:
			bad.ChildSessions = append(bad.ChildSessions, "other")
		}
		checkpointNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, bad))
		if check() == nil {
			t.Fatalf("%s: a mismatched scope was accepted", field)
		}
	}
}

func TestCaptureCheckpointFromFencedRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	t.Parallel()
	spec, _ := checkpointFixture(t, t.TempDir())
	checkpointWriteFile(t, filepath.Join(spec.RelayRoot, "launch.json"), []byte(`{invalid`))
	checkpointWriteFile(t, filepath.Join(spec.RelayRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`))
	core.InstallFakeWorker(spec.RelayRoot, "hel", "#!/bin/sh\nprintf '%s' '{\"revision\":1,\"state\":\"cutover\"}'\n")
	settings, err := json.Marshal(map[string]any{"harness_home": spec.HarnessHome})
	checkpointNoError(t, err)
	checkpointWriteFile(t, filepath.Join(spec.RelayRoot, core.FencedWorkerSettingsFile), settings)
	capture := captureSpecFromExport(&spec, filepath.Join(spec.RelayRoot, "fenced-stage"))
	checkpointMust(CaptureCheckpoint(&capture, SystemGit{}))(t)
}

func TestLegacyCloneRefusesDirtySubmoduleInExternalWorktree(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	root := filepath.Join(temp, "root")
	module := filepath.Join(temp, "module")
	external := filepath.Join(temp, "external")
	checkpointMkdirAll(t, root)
	checkpointMkdirAll(t, module)
	run := func(path string, args ...string) string {
		t.Helper()
		output, err := SystemGit{}.Run(path, &GitCommand{Arguments: append([]string{
			"-c", "protocol.file.allow=always",
			"-c", "user.name=Test",
			"-c", "user.email=test@example.invalid",
		}, args...)})
		checkpointNoError(t, err)
		if output.Status != 0 {
			t.Fatalf("git %q: %s", args, output.Stderr)
		}
		return strings.TrimSpace(string(output.Stdout))
	}
	run(module, "init")
	checkpointWriteFile(t, filepath.Join(module, "file"), []byte("clean\n"))
	run(module, "add", "file")
	run(module, "commit", "-m", "module")
	run(root, "init")
	run(root, "submodule", "add", module, "sub")
	run(root, "commit", "-am", "root")
	base := run(root, "rev-parse", "HEAD")
	run(root, "worktree", "add", "--detach", external, "HEAD")
	run(external, "submodule", "update", "--init", "sub")
	checkpointWriteFile(t, filepath.Join(external, "sub/file"), []byte("dirty\n"))
	repository := CheckpointRepositorySpec{
		ID:                  "root",
		RelativeDestination: "root",
		Capture:             CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: base},
		OriginOverride:      nil,
	}
	_, err := collectCheckpointRepositories(temp, []CheckpointRepositorySpec{repository}, SystemGit{}, temp)
	if err == nil {
		t.Fatal("a dirty submodule in an external worktree was captured")
	}
	message := err.Error()
	if !strings.Contains(message, "submodule sub has uncommitted changes") || !strings.Contains(message, external) {
		t.Fatalf("error = %v", err)
	}
}
