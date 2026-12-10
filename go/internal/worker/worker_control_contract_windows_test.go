//go:build windows

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// TestWindowsControlContractGolden freezes the commands and startup record a
// newer controller needs to stop an older worker without staging another one.
func TestWindowsControlContractGolden(t *testing.T) {
	root := `.local\share\hel\workers\contract`
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "dev@win.test", Os: core.SshHostOsWindows}}
	var out strings.Builder
	for _, item := range []struct {
		name    string
		command targets.ControlScript
	}{
		{"liveness", targets.WorkerDaemonLivenessScript(root)},
		{"holder", targets.WorkerDaemonHolderScript(root)},
		{"stop", targets.StopWorkerDaemonScript(root)},
		{"stop --kill", targets.KillWorkerDaemonScript(root)},
	} {
		command := item.command.IntoLocatorCommand(core.SshTrafficClassControl, locator, "control").UnstagedCommand()
		line := command.Args[len(command.Args)-1]
		if item.name == "stop --kill" {
			var err error
			line, err = core.DecodePowershellCommand(line)
			if err != nil {
				t.Fatal(err)
			}
		}
		fmt.Fprintf(&out, "%s: %s\n", item.name, line)
	}
	scratch := t.TempDir()
	record := `{"pid":1234,"process_birth":"birth/one"}`
	if err := os.WriteFile(filepath.Join(scratch, core.WorkerStartupFile), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	pid, birth, ok := rawStartupRecord(scratch)
	if !ok {
		t.Fatal("startup record rejected")
	}
	fmt.Fprintf(&out, "startup: %s\njob: %s\n", record, core.WorkerJobName(pid, birth))
	core.AssertGolden(t, "testdata", "windows_worker_control_contract", out.String())
}

// TestWindowsOlderWorkerControl is also run once against the pre-change build
// on the Windows test host. CI exercises the golden above without these paths.
func TestWindowsOlderWorkerControl(t *testing.T) {
	old, okOld := os.LookupEnv("MJ_OLD_WINDOWS_WORKER")
	current, okCurrent := os.LookupEnv("MJ_NEW_WINDOWS_WORKER")
	if !okOld || !okCurrent {
		t.Skip("set MJ_OLD_WINDOWS_WORKER and MJ_NEW_WINDOWS_WORKER for the live compatibility check")
	}
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	scratch := t.TempDir()
	root := filepath.Join(scratch, "root")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	relay, err := DurableRelayOpen(root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	config := filepath.Join(scratch, "launch.json")
	body, err := json.Marshal(map[string]any{"run_mode": "checkpoint_only", "session_id": session, "harness": "codex", "bridge_command": "missing", "bridge_args": []string{}, "environment": map[string]string{"CODEX_HOME": filepath.Join(scratch, "profile")}, "target_environment": map[string]string{"MJ_INSTANCE": "win-upgrade-compat"}, "cwd": scratch, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, body, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(old, "worker", "run", "--root", root, "--config", config)
	cmd.Env = append(os.Environ(), "MJ_INSTANCE=win-upgrade-compat")
	if err := core.SpawnChild(cmd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		output, err := exec.Command(current, "worker", "holder", "--root", root).CombinedOutput()
		if err == nil && strings.TrimSpace(string(output)) == strconv.Itoa(cmd.Process.Pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("older worker never held root: %s %v", output, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	output, err := exec.Command(current, "worker", "liveness", "--root", root).CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) == "" {
		t.Fatalf("liveness: %s %v", output, err)
	}
	output, err = exec.Command(current, "worker", "stop", "--root", root).CombinedOutput()
	if err != nil {
		t.Fatalf("stop: %s %v", output, err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("old worker unexpectedly exited successfully")
	}
	output, err = exec.Command(current, "worker", "holder", "--root", root).CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "" {
		t.Fatalf("holder after stop: %s %v", output, err)
	}
}
