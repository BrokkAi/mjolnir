package targets

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Suspend may remove a managed checkout that this check reports missing.
func TestDirectoryExistsNativeWindowsReportsAFileAsAnError(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("unsaved"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := OperationsFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, nil)
	for _, path := range []string{file, filepath.Join(file, "below")} {
		if exists, err := ops.DirectoryExists(core.ProcessExecutor{}, "", path); err == nil {
			t.Errorf("%s: exists=%v, want an error", path, exists)
		}
	}
	if exists, err := ops.DirectoryExists(core.ProcessExecutor{}, "", filepath.Join(root, "missing")); err != nil || exists {
		t.Errorf("missing: exists=%v err=%v", exists, err)
	}
}

func TestWorkerOperationsNativeWindows(t *testing.T) {
	worker := os.Getenv("MJ_TEST_WORKER_EXE")
	if worker == "" {
		t.Skip("MJ_TEST_WORKER_EXE is not set")
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(worker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), data, 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	ops := OperationsFor(locator, nil)
	exists, err := ops.DirectoryExists(core.ProcessExecutor{}, id, root)
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	exists, err = ops.DirectoryExists(core.ProcessExecutor{}, id, filepath.Join(root, "missing"))
	if err != nil || exists {
		t.Fatalf("missing exists=%v err=%v", exists, err)
	}
	probe := core.NewCommandSpec(filepath.Join(root, "hel.exe"), []string{"worker", "windows-probe", "--root", root, "--mode", "directory"})
	probeOutput, err := (core.ProcessExecutor{}).Execute(&probe)
	if err != nil || probeOutput.Status != 0 || string(probeOutput.Stdout) != "present\n" {
		t.Fatalf("directory probe status=%d stdout=%q stderr=%s err=%v", probeOutput.Status, probeOutput.Stdout, probeOutput.Stderr, err)
	}
	command, err := ops.WorkerStdinCommand(id, "hel", "resolve-suspend-blockers", false)
	if err != nil {
		t.Fatal(err)
	}
	output, err := (core.ProcessExecutor{}).ExecuteWithStdin(&command, bytes.NewBufferString(`{"repositories":[]}`))
	if err != nil || output.Status != 0 {
		t.Fatalf("status=%d stderr=%s err=%v", output.Status, output.Stderr, err)
	}
}
