//go:build windows

package workerbin

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"golang.org/x/sys/windows"
)

func TestWindowsProbeNativeHelper(t *testing.T) {
	root := os.Getenv("MJ_TEST_COHERENT_ROOT")
	if root == "" {
		return
	}
	// The test host may run with SeBackupPrivilege enabled; a read-only Go
	// open uses BACKUP_SEMANTICS, which bypasses deny ACLs with that privilege.
	// Disable privileges only in this disposable helper process.
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(4)
	}
	if err := windows.AdjustTokenPrivileges(token, true, nil, 0, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(4)
	}
	_ = token.Close()
	mode := os.Getenv("MJ_TEST_COHERENT_MODE")
	if mode == "race-owner" {
		id := os.Getenv("MJ_TEST_COHERENT_ID")
		if err := os.WriteFile(filepath.Join(root, "ready-"+id), []byte("ready"), 0600); err != nil {
			os.Exit(5)
		}
		for {
			if _, err := os.Stat(filepath.Join(root, "go")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		owner, err := worker.WorkerRootOwnerAcquire(root)
		if err != nil {
			_ = os.WriteFile(filepath.Join(root, "lost-"+id), []byte(err.Error()), 0600)
			os.Exit(0)
		}
		owner.ClearStartupRecords()
		if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), []byte(id), 0600); err != nil {
			owner.Release()
			os.Exit(6)
		}
		if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), []byte("exit-"+id), 0600); err != nil {
			owner.Release()
			os.Exit(6)
		}
		if err := os.WriteFile(filepath.Join(root, "won-"+id), []byte("held"), 0600); err != nil {
			owner.Release()
			os.Exit(7)
		}
		for {
			if _, err := os.Stat(filepath.Join(root, "release-owner")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		owner.Release()
		os.Exit(0)
	}
	if mode == "paused-launch" {
		if err := os.WriteFile(filepath.Join(root, "paused"), []byte("ready"), 0600); err != nil {
			os.Exit(2)
		}
		for {
			if _, err := os.Stat(filepath.Join(root, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		owner, err := worker.WorkerRootOwnerAcquire(root)
		if err != nil {
			os.Exit(3)
		}
		owner.Release()
		os.Exit(0)
	}
	if err := runWindowsProbe(workerCommandWindowsProbe{root: root, mode: mode, settingsName: os.Getenv("MJ_TEST_SETTINGS_NAME"), startupName: os.Getenv("MJ_TEST_STARTUP_NAME"), exitName: os.Getenv("MJ_TEST_EXIT_NAME")}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWindowsProbeSettingsSelectsRootState(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{"launch.json": "legacy", core.FencedWorkerSettingsFile: "fenced"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"legacy", "fenced"} {
		if want == "fenced" {
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"accepted","operation_id":"op","build_id":"build","boot_inputs":"boot"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE=settings")
		out, err := core.RunWithInput(cmd, nil)
		if err != nil || !out.Status.Success() || string(out.Stdout) != want {
			t.Fatalf("got %q stderr=%q err=%v, want %q", out.Stdout, out.Stderr, err, want)
		}
	}
	for _, mode := range []string{"settings-legacy", "settings-fenced"} {
		cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE="+mode)
		out, err := core.RunWithInput(cmd, nil)
		want := strings.TrimPrefix(mode, "settings-")
		if err != nil || !out.Status.Success() || string(out.Stdout) != want {
			t.Fatalf("%s: got %q stderr=%q err=%v, want %q", mode, out.Stdout, out.Stderr, err, want)
		}
	}

}

func TestWindowsProbeSettingsFinishesCutover(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "launch.json"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
	cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE=settings")
	out, err := core.RunWithInput(cmd, nil)
	if err != nil || !out.Status.Success() || string(out.Stdout) != "legacy" {
		t.Fatalf("stdout=%q stderr=%q err=%v", out.Stdout, out.Stderr, err)
	}
}

func TestWindowsProbePausedLaunchAndDeniedAccess(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{core.WorkerStartupFile: `{"step":"old"}`, core.WorkerExitFile: `{"reason":"previous"}`, "worker.lock": ""} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(mode string) core.ProcessOutput {
		t.Helper()
		cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE="+mode)
		out, err := core.RunWithInput(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	paused := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
	paused.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE=paused-launch")
	if err := core.SpawnChild(paused); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = paused.Process.Kill(); _ = paused.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "paused")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("launch did not pause")
		}
		time.Sleep(10 * time.Millisecond)
	}
	output := run("probe")
	if output.Status.ExitCode() != 0 {
		t.Fatalf("probe: %s", output.Stderr)
	}
	var document struct {
		Holder string          `json:"holder"`
		Exit   json.RawMessage `json:"exit"`
	}
	if err := json.Unmarshal(output.Stdout, &document); err != nil || document.Holder != "free" || !strings.Contains(string(document.Exit), "previous") {
		t.Fatalf("stale evidence: %s %v", output.Stdout, err)
	}
	// A share-denying handle makes lock access fail; this must not look free.
	lock := filepath.Join(root, "worker.lock")
	name, err := windows.UTF16PtrFromString(lock)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	output = run("probe")
	_ = windows.CloseHandle(handle)
	if output.Status.ExitCode() == 0 {
		t.Fatalf("denied lock was accepted: %s", output.Stdout)
	}
	exe := filepath.Join(root, "hel.exe")
	if err := os.WriteFile(exe, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	name, err = windows.UTF16PtrFromString(exe)
	if err != nil {
		t.Fatal(err)
	}
	handle, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	output = run("missing-control")
	_ = windows.CloseHandle(handle)
	if output.Status.ExitCode() == 0 {
		t.Fatalf("denied executable was treated missing: %s", output.Stdout)
	}
	who, err := core.RunWithInput(exec.Command("whoami"), nil)
	if err != nil || who.Status.ExitCode() != 0 {
		t.Fatalf("whoami: %s %v", who.Stderr, err)
	}
	account := strings.TrimSpace(string(who.Stdout))
	deny := func(path string) func() {
		t.Helper()
		out, err := core.RunWithInput(exec.Command("icacls", path, "/deny", account+":(R)"), nil)
		if err != nil || out.Status.ExitCode() != 0 {
			t.Fatalf("deny %s: %s %v", path, out.Stderr, err)
		}
		return func() {
			out, err := core.RunWithInput(exec.Command("icacls", path, "/remove:d", account), nil)
			if err != nil || out.Status.ExitCode() != 0 {
				t.Errorf("restore ACL %s: %s %v", path, out.Stderr, err)
			}
		}
	}
	restoreLock := deny(lock)
	output = run("probe")
	acl, aclErr := core.RunWithInput(exec.Command("icacls", lock), nil)
	restoreLock()
	if output.Status.ExitCode() == 0 {
		t.Fatalf("access-denied lock was accepted: %s; ACL=%s %v", output.Stdout, acl.Stdout, aclErr)
	}
	restoreExe := deny(exe)
	output = run("missing-control")
	restoreExe()
	if output.Status.ExitCode() == 0 {
		t.Fatalf("access-denied executable was treated missing: %s", output.Stdout)
	}
	if err := os.WriteFile(filepath.Join(root, "release"), []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := paused.Wait(); err != nil {
		t.Fatal(err)
	}
}

// Both detached candidates wait at the same barrier, then contend for one
// root. The owner keeps its lock until the other has lost, so the loser
// cannot alter either startup or exit evidence.
func TestWindowsTwoLaunchesHaveOneRootOwner(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var children []*exec.Cmd
	for _, id := range []string{"a", "b"} {
		cmd := exec.Command(exe, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE=race-owner", "MJ_TEST_COHERENT_ID="+id)
		if err := core.SpawnChild(cmd); err != nil {
			t.Fatal(err)
		}
		children = append(children, cmd)
	}
	defer func() {
		for _, cmd := range children {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	wait := func(condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !condition() {
			if time.Now().After(deadline) {
				t.Fatal("launch race did not reach the barrier")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }
	wait(func() bool { return exists("ready-a") && exists("ready-b") })
	if err := os.WriteFile(filepath.Join(root, "go"), []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return (exists("won-a") && exists("lost-b")) || (exists("won-b") && exists("lost-a")) })
	winner := "a"
	if exists("won-b") {
		winner = "b"
	}
	data, err := os.ReadFile(filepath.Join(root, core.WorkerStartupFile))
	if err != nil || string(data) != winner {
		t.Fatalf("startup record %q, winner %s, error %v", data, winner, err)
	}
	exit, err := os.ReadFile(filepath.Join(root, core.WorkerExitFile))
	if err != nil || string(exit) != "exit-"+winner {
		t.Fatalf("exit record %q, winner %s, error %v", exit, winner, err)
	}
	if err := os.WriteFile(filepath.Join(root, "release-owner"), []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range children {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsProbeExplicitNames(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{"worker.lock": "", "chosen-settings": "settings", "chosen-startup": `{"step":"chosen"}`, "chosen-exit": `{"reason":"chosen"}`} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mode, want string }{{"settings", "settings"}, {"exit", `{"reason":"chosen"}`}, {"probe", `"step":"chosen"`}} {
		cmd := exec.Command(executable, "-test.run=^TestWindowsProbeNativeHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_COHERENT_ROOT="+root, "MJ_TEST_COHERENT_MODE="+tc.mode, "MJ_TEST_SETTINGS_NAME=chosen-settings", "MJ_TEST_STARTUP_NAME=chosen-startup", "MJ_TEST_EXIT_NAME=chosen-exit")
		out, err := core.RunWithInput(cmd, nil)
		if err != nil || !out.Status.Success() || !strings.Contains(string(out.Stdout), tc.want) {
			t.Fatalf("%s: stdout=%q stderr=%q err=%v", tc.mode, out.Stdout, out.Stderr, err)
		}
	}
}
