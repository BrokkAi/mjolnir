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
// newer controller needs to stop an older worker without staging another one,
// and the names of the job and stop event a stop derives from that record.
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
	fmt.Fprintf(&out, "startup: %s\njob: %s\nstop event: %s\n", record, core.WorkerJobName(pid, birth), core.WorkerStopEventName(pid, birth))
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
	config := filepath.Join(scratch, "launch.json")
	body, err := json.Marshal(map[string]any{"run_mode": "harness", "session_id": session, "harness": "codex", "bridge_command": "cmd.exe", "bridge_args": []string{"/d", "/c", "ping -n 1000 127.0.0.1 >nul"}, "environment": map[string]string{"CODEX_HOME": filepath.Join(scratch, "profile")}, "target_environment": map[string]string{"MJ_INSTANCE": "win-upgrade-compat"}, "cwd": scratch, "execution_policy": "configured_approvals"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, body, 0600); err != nil {
		t.Fatal(err)
	}
	rootExe := filepath.Join(root, "hel.exe")
	if err := os.Link(old, rootExe); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(rootExe, "worker", "run", "--root", root, "--config", config)
	diagnostic, err := os.Create(filepath.Join(scratch, "old-worker.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer diagnostic.Close()
	cmd.Stdout, cmd.Stderr = diagnostic, diagnostic
	defer func() {
		if t.Failed() {
			for _, path := range []string{filepath.Join(root, core.WorkerStartupFile), filepath.Join(root, core.WorkerExitFile), diagnostic.Name()} {
				data, err := os.ReadFile(path)
				t.Logf("%s: %s (%v)", path, data, err)
			}
		}
	}()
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
	oldHolder, err := exec.Command(rootExe, "worker", "holder", "--root", root).Output()
	if err != nil || strings.TrimSpace(string(oldHolder)) != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("old installed holder: %s %v", oldHolder, err)
	}
	oldLiveness, err := exec.Command(rootExe, "worker", "liveness", "--root", root).Output()
	if got := strings.TrimSpace(string(oldLiveness)); err != nil || (got != "starting" && got != "alive") {
		t.Fatalf("old installed liveness: %s %v", oldLiveness, err)
	}
	output, err := exec.Command(current, "worker", "liveness", "--root", root).CombinedOutput()
	if got := strings.TrimSpace(string(output)); err != nil || (got != "starting" && got != "alive") {
		t.Fatalf("liveness: %s %v", output, err)
	}
	// The new executable reads evidence without modifying the old relay.
	evidence, err := exec.Command(current, "worker", "windows-probe", "--root", root, "--mode", "probe").Output()
	if err != nil {
		t.Fatalf("read old worker evidence: %s %v", evidence, err)
	}
	var records struct {
		Holder string   `json:"holder"`
		Pids   []uint32 `json:"pids"`
	}
	if err := json.Unmarshal(evidence, &records); err != nil || records.Holder != "held" {
		t.Fatalf("old worker ownership: %s %v", evidence, err)
	}
	output, err = exec.Command(current, "worker", "stop", "--root", root).CombinedOutput()
	if err != nil {
		t.Fatalf("stop: %s %v", output, err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("old worker unexpectedly exited successfully")
	}
	// Exit-only mode must not parse a damaged startup record.
	if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	exitData := []byte(`{"reason":"exit survives"}`)
	if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), exitData, 0600); err != nil {
		t.Fatal(err)
	}
	exitOutput, err := exec.Command(current, "worker", "windows-probe", "--root", root, "--mode", "exit").Output()
	if err != nil || strings.TrimSpace(string(exitOutput)) != string(exitData) {
		t.Fatalf("exit-only: %q %v", exitOutput, err)
	}
	unknownRoot := filepath.Join(scratch, "unknown")
	owner, err := WorkerRootOwnerAcquire(unknownRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	unknownOutput, unknownErr := exec.Command(current, "worker", "holder", "--root", unknownRoot).CombinedOutput()
	if unknownErr == nil {
		t.Fatalf("unidentified holder was accepted: %s", unknownOutput)
	}
	heldOutput, heldErr := exec.Command(current, "worker", "liveness", "--root", unknownRoot).Output()
	if heldErr != nil || strings.TrimSpace(string(heldOutput)) != "starting" {
		t.Fatalf("unidentified holder liveness: %q %v", heldOutput, heldErr)
	}
	output, err = exec.Command(current, "worker", "holder", "--root", root).CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "" {
		t.Fatalf("holder after stop: %s %v", output, err)
	}
}
