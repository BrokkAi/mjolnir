//go:build unix

package workerbin

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBranchExportReadsPreCutoverSettings(t *testing.T) {
	root := t.TempDir()
	settings := []byte(`{"session_id":"legacy","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	config, err := branchExportSettings(root)
	if err != nil {
		t.Fatal(err)
	}
	if config.SessionID != "legacy" {
		t.Fatalf("session ID = %s", config.SessionID)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"accepted","operation_id":"op","build_id":"build","boot_inputs":"boot"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := branchExportSettings(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fenced settings read = %v", err)
	}
}

func TestBranchExportFinishesInterruptedCutover(t *testing.T) {
	root := t.TempDir()
	settings := []byte(`{"session_id":"legacy","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := branchExportSettings(root)
	if err != nil || config.SessionID != "legacy" {
		t.Fatalf("config=%+v error=%v", config, err)
	}
}
