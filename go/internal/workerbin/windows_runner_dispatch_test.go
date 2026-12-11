//go:build windows

package workerbin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsRunnerDispatchHelper(t *testing.T) {
	if os.Getenv("MJ_RUNNER_DISPATCH_HELPER") != "1" {
		return
	}
	args := []string{"hel.exe", "worker"}
	if os.Getenv("MJ_RUNNER_MODE") == "1" {
		args = append(args, "--hel-run")
	}
	os.Args = append(args, "windows-store", "--operation", "remove-pin", "--store", os.Getenv("MJ_TEST_STORE"), "--root", os.Getenv("MJ_TEST_PIN"))
	os.Exit(Main())
}

func TestWindowsRunnerDispatchRemovesPin(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, runner := range []bool{true, false} {
		t.Run(map[bool]string{true: "runner", false: "direct"}[runner], func(t *testing.T) {
			dir := t.TempDir()
			pin := filepath.Join(dir, "pin.exe")
			if err := os.WriteFile(pin, []byte("pin"), 0600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(executable, "-test.run=^TestWindowsRunnerDispatchHelper$")
			mode := "0"
			if runner {
				mode = "1"
			}
			command.Env = append(os.Environ(), "MJ_RUNNER_DISPATCH_HELPER=1", "MJ_RUNNER_MODE="+mode, "MJ_TEST_STORE="+filepath.Join(dir, "store"), "MJ_TEST_PIN="+pin)
			output, err := core.RunWithInput(command, nil)
			if err != nil || !output.Status.Success() {
				t.Fatalf("dispatch: %s %v", output.Stderr, err)
			}
			if _, err := os.Stat(pin); !os.IsNotExist(err) {
				t.Fatalf("pin still exists: %v", err)
			}
			stderr := string(output.Stderr)
			if runner && (!strings.HasPrefix(stderr, "hel-run-start\n") || !strings.HasSuffix(stderr, "hel-run-exit: 0\n")) {
				t.Fatalf("missing runner markers: %q", stderr)
			}
			if !runner && strings.Contains(stderr, "hel-run-") {
				t.Fatalf("direct command emitted markers: %q", stderr)
			}
		})
	}
}
