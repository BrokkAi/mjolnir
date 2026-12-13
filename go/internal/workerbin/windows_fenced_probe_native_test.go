//go:build windows

package workerbin

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsFencedProbePreservesLegacyModes(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{"worker.lock": "", core.WorkerExitFile: `{"reason":"legacy"}`, core.FencedWorkerExitFile: `{"launch_id":"current","reason":"failed"}`} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	read := func(mode string) map[string]any {
		t.Helper()
		cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE="+mode)
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(data, &value); err != nil {
			t.Fatalf("%s: %s: %v", mode, data, err)
		}
		return value
	}
	if got := read("exit"); got["reason"] != "legacy" {
		t.Fatalf("legacy exit = %v", got)
	}
	if got := read("fenced-exit"); got["launch_id"] != "current" {
		t.Fatalf("fenced exit = %v", got)
	}
	if got := read("fenced-probe"); got["exit"].(map[string]any)["launch_id"] != "current" {
		t.Fatalf("fenced probe = %v", got)
	}
}
