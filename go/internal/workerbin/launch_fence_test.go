package workerbin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// TestMain lets the test binary stand in for the worker executable, including
// as the session launchers that are links of it on Windows.
func TestMain(m *testing.M) {
	if _, launcher := worker.LauncherName(os.Args[0]); launcher || len(os.Args) > 1 && os.Args[1] == "worker" {
		os.Exit(Main())
	}
	os.Exit(m.Run())
}

func TestFenceRejectedProcess(t *testing.T) {
	if root := os.Getenv("MJ_FENCE_TEST_ROOT"); root != "" {
		os.Exit(workerMain([]string{"hel", "worker", "run", "--root", root, "--config", filepath.Join(root, "wrong"), "--launch-id", "stale", "--launch-revision", "1"}))
	}
	root := t.TempDir()
	settings := []byte(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	digest := sha256.Sum256(settings)
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-current", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	candidates := makeCandidateCleanupFixture(t, root)
	before, err := os.ReadFile(filepath.Join(root, worker.WorkerLaunchStateFile))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFenceRejectedProcess$")
	cmd.Env = append(os.Environ(), "MJ_FENCE_TEST_ROOT="+root)
	err = cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 75 {
		t.Fatalf("rejected process: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, worker.WorkerLaunchStateFile))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("launch record changed: %v", err)
	}
	for _, path := range candidates {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("rejected launch changed candidate %s: %v", path, err)
		}
	}
	for _, name := range []string{core.FencedWorkerStartupFile, core.FencedWorkerExitFile, core.WorkerStartupFile, core.WorkerExitFile, "worker.log"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("rejected worker touched %s: %v", name, err)
		}
	}
}

func makeCandidateCleanupFixture(t *testing.T, root string) []string {
	t.Helper()
	layout := core.WorkerRootLayouts(true)
	paths := []string{
		filepath.Join(root, layout.ReloadCandidates, "uncommitted"),
		filepath.Join(root, layout.ReloadCandidates, ".retired-old"),
		filepath.Join(root, layout.ReloadCandidates, "pending"),
		filepath.Join(root, layout.AbandonedCandidates, "previous"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, layout.PendingReload), []byte(`{"operation_id":"move","expected_store_id":"store","candidate_id":"pending"}`), 0600); err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestFenceAcceptedProcessKeepsRoot(t *testing.T) {
	t.Run("invalid reload records full accepted launch failure", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("reload candidate cleanup runs only on Unix")
		}
		root := t.TempDir()
		settings := []byte(fmt.Sprintf(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":%q,"execution_policy":"configured_approvals"}`, root))
		digest := sha256.Sum256(settings)
		result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-live", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
		if err != nil || result != worker.LaunchPublished {
			t.Fatalf("publish: %s %v", result, err)
		}
		record, err := worker.ReadLaunchRecord(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, core.FencedPendingReloadFile), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "worker", "run", "--root", root, "--config", record.BootInputs, "--launch-id", record.OperationID, "--launch-revision", fmt.Sprint(record.Revision))
		if output, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("invalid reload started worker: %s", output)
		}
		accepted, err := worker.ReadLaunchRecord(root)
		if err != nil || accepted.State != worker.LaunchAccepted {
			t.Fatalf("launch = %+v, %v", accepted, err)
		}
		data, err := os.ReadFile(filepath.Join(root, core.FencedWorkerExitFile))
		if err != nil {
			t.Fatal(err)
		}
		var exit struct {
			LaunchID string `json:"launch_id"`
			Reason   string `json:"reason"`
		}
		if err := json.Unmarshal(data, &exit); err != nil || exit.LaunchID != record.OperationID || exit.Reason != "clean fenced reload candidates: unexpected end of JSON input" {
			t.Fatalf("exit = %s, %v", data, err)
		}
		if _, err := os.Stat(filepath.Join(root, core.FencedWorkerStartupFile)); !os.IsNotExist(err) {
			t.Fatalf("startup record exists or cannot be inspected: %v", err)
		}
	})
	root := t.TempDir()
	relay, err := worker.DurableRelayOpen(root, "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
	if err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	settings := []byte(fmt.Sprintf(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":%q,"execution_policy":"configured_approvals","run_mode":"checkpoint_only"}`, root))
	digest := sha256.Sum256(settings)
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-live", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	candidates := makeCandidateCleanupFixture(t, root)
	record, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "worker", "run", "--root", root, "--config", record.BootInputs, "--launch-id", record.OperationID, "--launch-revision", fmt.Sprint(record.Revision))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		held, err := worker.WorkerRootOwnerIsHeld(root)
		if err != nil {
			t.Fatal(err)
		}
		current, err := worker.ReadLaunchRecord(root)
		if err != nil {
			t.Fatal(err)
		}
		startup, _ := os.ReadFile(filepath.Join(root, core.FencedWorkerStartupFile))
		if held && current.State == worker.LaunchAccepted && bytes.Contains(startup, []byte(`"step": "runtime"`)) {
			if runtime.GOOS != "windows" {
				for _, index := range []int{0, 1, 3} {
					for {
						_, err := os.Stat(candidates[index])
						if os.IsNotExist(err) {
							break
						}
						if err != nil || time.Now().After(deadline) {
							t.Fatalf("candidate not removed: %s: %v", candidates[index], err)
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
			}
			if _, err := os.Stat(candidates[2]); err != nil {
				t.Fatalf("pending candidate lost: %v", err)
			}
			if !bytes.Contains(startup, []byte(`"launch_id": "worker-owner-live"`)) {
				t.Fatalf("startup missing launch identity: %s", startup)
			}
			if runtime.GOOS != "windows" && bytes.Count(startup, []byte(`"step": "start"`)) < 2 {
				t.Fatalf("startup did not preserve re-exec history: %s", startup)
			}
			result, err = worker.PublishSettingsLaunch(root, current.Revision, current.State, "worker-owner-next", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
			if err != nil || result != worker.LaunchOccupied {
				log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
				t.Fatalf("publish while accepted: %s %v log=%s", result, err, log)
			}
			if old := os.Getenv("MJ_FENCE_PREVIOUS_WORKER"); old != "" {
				for {
					output, err := exec.Command(old, "worker", "liveness", "--root", root).CombinedOutput()
					if err == nil && strings.TrimSpace(string(output)) == "alive" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("previous liveness: %s %v", output, err)
					}
					time.Sleep(10 * time.Millisecond)
				}
				output, err := exec.Command(old, "worker", "holder", "--root", root).CombinedOutput()
				if err != nil || strings.TrimSpace(string(output)) != fmt.Sprint(cmd.Process.Pid) {
					t.Fatalf("previous holder: %s %v", output, err)
				}
				if runtime.GOOS == "windows" {
					output, err = exec.Command(old, "worker", "windows-probe", "--root", root, "--mode", "probe").CombinedOutput()
					if err != nil || !bytes.Contains(output, []byte(`"holder":"held"`)) {
						t.Fatalf("previous probe: %s %v", output, err)
					}
				}
				output, err = exec.Command(old, "worker", "stop", "--root", root).CombinedOutput()
				if err != nil {
					t.Fatalf("previous stop: %s %v", output, err)
				}
				held, err := worker.WorkerRootOwnerIsHeld(root)
				if err != nil || held {
					t.Fatalf("root after previous stop: held=%v error=%v", held, err)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
			t.Fatalf("worker never accepted with lock, record=%+v log=%s", current, log)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFenceDelayedProcess(t *testing.T) {
	if root := os.Getenv("MJ_FENCE_DELAY_ROOT"); root != "" {
		gate := os.Getenv("MJ_FENCE_DELAY_GATE")
		if err := os.WriteFile(gate+".ready", []byte("ready"), 0600); err != nil {
			os.Exit(3)
		}
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		os.Exit(workerMain([]string{"hel", "worker", "run", "--root", root, "--config", os.Getenv("MJ_FENCE_DELAY_INPUT"), "--launch-id", "worker-owner-old", "--launch-revision", "1"}))
	}
	root := t.TempDir()
	relay, err := worker.DurableRelayOpen(root, "018f9dd2-a3b4-7c8d-9000-123456789abc", "test")
	if err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	settings := []byte(fmt.Sprintf(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":%q,"execution_policy":"configured_approvals","run_mode":"checkpoint_only"}`, root))
	digest := sha256.Sum256(settings)
	digestText := hex.EncodeToString(digest[:])
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-old", core.WorkerBuildID(), settings, digestText)
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish old: %s %v", result, err)
	}
	old, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "release")
	cmd := exec.Command(os.Args[0], "-test.run=^TestFenceDelayedProcess$")
	cmd.Env = append(os.Environ(), "MJ_FENCE_DELAY_ROOT="+root, "MJ_FENCE_DELAY_GATE="+gate, "MJ_FENCE_DELAY_INPUT="+old.BootInputs)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(gate + ".ready"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old process did not pause")
		}
		time.Sleep(10 * time.Millisecond)
	}
	result, err = worker.RevokeLaunch(root, old.Revision, old.State, old.OperationID)
	if err != nil || result != worker.LaunchDidRevoke {
		t.Fatalf("revoke old: %s %v", result, err)
	}
	result, err = worker.PublishSettingsLaunch(root, old.Revision+1, worker.LaunchRevoked, "worker-owner-new", core.WorkerBuildID(), settings, digestText)
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish new: %s %v", result, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	before := map[string][]byte{}
	for _, entry := range entries {
		if !entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(root, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			before[entry.Name()] = data
		}
	}
	if err := os.WriteFile(gate, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 75 {
		t.Fatalf("old process: %v", err)
	}
	entries, err = os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(root, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			previous, ok := before[entry.Name()]
			if !ok || !bytes.Equal(data, previous) {
				t.Fatalf("old launch changed %s", entry.Name())
			}
			delete(before, entry.Name())
		}
	}
	if len(before) != 0 {
		t.Fatalf("old launch removed files: %v", before)
	}
	current, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	successor := exec.Command(os.Args[0], "worker", "run", "--root", root, "--config", current.BootInputs, "--launch-id", current.OperationID, "--launch-revision", fmt.Sprint(current.Revision))
	if err := successor.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = successor.Process.Kill(); _ = successor.Wait() }()
	deadline = time.Now().Add(15 * time.Second)
	for {
		current, err = worker.ReadLaunchRecord(root)
		if err != nil {
			t.Fatal(err)
		}
		startup, _ := os.ReadFile(filepath.Join(root, core.FencedWorkerStartupFile))
		if current.State == worker.LaunchAccepted && bytes.Contains(startup, []byte(`"step": "runtime"`)) {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
			t.Fatalf("successor did not start: %+v %s", current, log)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFenceCrashAfterAcceptance(t *testing.T) {
	if root := os.Getenv("MJ_FENCE_CRASH_ROOT"); root != "" {
		owner, err := worker.WorkerRootOwnerAcquire(root)
		if err != nil {
			os.Exit(2)
		}
		record, err := worker.ReadLaunchRecord(root)
		if err != nil {
			os.Exit(4)
		}
		result, err := owner.AcceptLaunch(record.Revision, "worker-owner-crash", core.WorkerBuildID(), os.Getenv("MJ_FENCE_CRASH_INPUT"))
		if err != nil || result != worker.LaunchDidAccept {
			os.Exit(3)
		}
		os.Exit(91)
	}
	root := t.TempDir()
	settings := []byte(`{"session_id":"018f9dd2-a3b4-7c8d-9000-123456789abc","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	digest := sha256.Sum256(settings)
	result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-crash", core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
	if err != nil || result != worker.LaunchPublished {
		t.Fatalf("publish: %s %v", result, err)
	}
	before, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFenceCrashAfterAcceptance$")
	cmd.Env = append(os.Environ(), "MJ_FENCE_CRASH_ROOT="+root, "MJ_FENCE_CRASH_INPUT="+before.BootInputs)
	err = cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 91 {
		t.Fatalf("crashed process: %v", err)
	}
	after, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != worker.LaunchAccepted || after.OperationID != before.OperationID {
		t.Fatalf("launch after crash: %+v", after)
	}
	if _, err := os.Stat(filepath.Join(root, core.FencedWorkerStartupFile)); !os.IsNotExist(err) {
		t.Fatalf("startup record after crash: %v", err)
	}
}

func TestFenceMissingRootIsNotCreated(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	cmd := exec.Command(os.Args[0], "worker", "run", "--root", root, "--config", filepath.Join(root, "inputs"), "--launch-id", "worker-owner-missing", "--launch-revision", "1")
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 75 {
		t.Fatalf("missing launch: %v", err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("rejected launch created root: %v", err)
	}
}
