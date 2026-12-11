//go:build windows

package workerbin

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsCleanupDispatchHelper(t *testing.T) {
	if os.Getenv("MJ_TEST_CLEANUP_DISPATCH") != "1" {
		return
	}
	os.Args = []string{"hel.exe", "worker", "--hel-run", "windows-cleanup", "--root", os.Getenv("MJ_TEST_CLEANUP_ROOT"), "--path", os.Getenv("MJ_TEST_CLEANUP_PATH")}
	os.Exit(Main())
}

func TestWindowsCleanupDispatchReportsMarkers(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "owned")
	if err := os.WriteFile(path, []byte("owned"), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(exe, "-test.run=^TestWindowsCleanupDispatchHelper$")
	command.Env = append(os.Environ(), "MJ_TEST_CLEANUP_DISPATCH=1", "MJ_TEST_CLEANUP_ROOT="+root, "MJ_TEST_CLEANUP_PATH="+path)
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() || string(output.Stderr) != "hel-run-start\n\nhel-run-exit: 0\n" || len(output.Stdout) != 0 {
		t.Fatalf("status=%v stdout=%q stderr=%q err=%v", output.Status, output.Stdout, output.Stderr, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("path not removed: %v", err)
	}
}
