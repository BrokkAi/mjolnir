package worker

import (
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStopIgnoresUnlockedRecordWithoutJobEvenForSystemPid(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), []byte(`{"pid":4,"process_birth":"win:1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WorkerStopStop(root, 0); err != nil {
		t.Fatal(err)
	}
}

const parityRoot = "MJ_PARITY_STOP_ROOT"
const parityGrandchild = "MJ_PARITY_STOP_GRANDCHILD"
const parityUnlock = "MJ_PARITY_STOP_UNLOCK"
const parityPhase = "MJ_PARITY_STOP_PHASE"

func parityWaitPath(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(workerStopPollInterval)
	}
}
func parityWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func parityHelper(t *testing.T) bool {
	if os.Getenv(parityGrandchild) != "" {
		time.Sleep(60 * time.Second)
		return true
	}
	root := os.Getenv(parityRoot)
	if root == "" {
		return false
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	pid := uint32(os.Getpid())
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	job, err := core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(pid, birth))
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	phased := os.Getenv(parityPhase) != ""
	if phased {
		parityWrite(t, filepath.Join(root, "locked"), []byte("ready"))
		parityWaitPath(t, filepath.Join(root, "allow-record"))
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), parityGrandchild+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	parityWrite(t, filepath.Join(root, "grandchild"), []byte(strconv.Itoa(cmd.Process.Pid)))
	body, err := json.Marshal(map[string]any{"pid": pid, "process_birth": birth})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(root, core.WorkerStartupFile), body); err != nil {
		t.Fatal(err)
	}
	if phased {
		parityWaitPath(t, filepath.Join(root, "allow-socket"))
		if err := os.Remove(filepath.Join(root, "control.sock")); err != nil {
			t.Fatal(err)
		}
		listener, guard, err := core.BindOwnedLocalListener(filepath.Join(root, "control.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		defer guard.Drop()
		parityWrite(t, filepath.Join(root, "bound"), []byte("ready"))
	}
	if os.Getenv(parityUnlock) != "" {
		owner.Release()
		parityWrite(t, filepath.Join(root, "unlocked"), []byte("ready"))
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return true
}

type parityProcess struct {
	cmd        *exec.Cmd
	grandchild windows.Handle
}

func parityStart(t *testing.T, root string, unlock, phase bool) *parityProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), parityRoot+"="+root)
	if unlock {
		cmd.Env = append(cmd.Env, parityUnlock+"=1")
	}
	if phase {
		cmd.Env = append(cmd.Env, parityPhase+"=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &parityProcess{cmd: cmd}
	t.Cleanup(func() {
		if p.grandchild != 0 {
			windows.CloseHandle(p.grandchild)
		}
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	if phase {
		return p
	}
	marker := core.WorkerStartupFile
	if unlock {
		marker = "unlocked"
	}
	parityWaitPath(t, filepath.Join(root, marker))
	p.openGrandchild(t, root)
	return p
}
func (p *parityProcess) openGrandchild(t *testing.T, root string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "grandchild"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.ParseUint(string(data), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	p.grandchild, err = windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
}
func paritySignaled(t *testing.T, h windows.Handle) {
	t.Helper()
	status, err := windows.WaitForSingleObject(h, 0)
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("wait = %d, %v", status, err)
	}
}
func (p *parityProcess) assertStopped(t *testing.T) {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(p.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	paritySignaled(t, h)
	paritySignaled(t, p.grandchild)
	if err := p.cmd.Wait(); err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatal(err)
		}
	}
}

func TestStopDrainsLiveJobAfterLockReleased(t *testing.T) {
	if parityHelper(t) {
		return
	}
	root := t.TempDir()
	p := parityStart(t, root, true, false)
	held, err := WorkerRootOwnerIsHeld(root)
	if err != nil || held {
		t.Fatalf("held=%v err=%v", held, err)
	}
	if err := WorkerStopStop(root, 0); err != nil {
		t.Fatal(err)
	}
	p.assertStopped(t)
}
func TestLivenessHolderAndStopWaitForJobAndLock(t *testing.T) {
	if parityHelper(t) {
		return
	}
	root := t.TempDir()
	socket := filepath.Join(root, "control.sock")
	parityWrite(t, socket, []byte("stale"))
	parityLiveness(t, root, LivenessDead)
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	p := parityStart(t, root, false, false)
	parityLiveness(t, root, LivenessStarting)
	pid, ok, err := Holder(root)
	if err != nil || !ok || pid != uint32(p.cmd.Process.Pid) {
		t.Fatalf("holder=%d %v %v", pid, ok, err)
	}
	record := rawWorkerStartupRecord(root)
	if record == nil {
		t.Fatal("missing record")
	}
	data, err := json.Marshal(map[string]any{"port": 1, "token": strings.Repeat("a", 64), "pid": record.pid, "birth": record.birth})
	if err != nil {
		t.Fatal(err)
	}
	parityWrite(t, socket, data)
	parityLiveness(t, root, LivenessAlive)
	if err := WorkerStopStop(root, 0); err != nil {
		t.Fatal(err)
	}
	p.assertStopped(t)
	held, err := WorkerRootOwnerIsHeld(root)
	if err != nil || held {
		t.Fatalf("held=%v err=%v", held, err)
	}
	parityLiveness(t, root, LivenessDead)
}
func parityLiveness(t *testing.T, root string, want Liveness) {
	t.Helper()
	got, err := WorkerStopLiveness(root)
	if err != nil || got != want {
		t.Fatalf("liveness=%s err=%v want=%s", got, err, want)
	}
}
func TestStaleDescriptorDoesNotMarkReplacementWorkerReady(t *testing.T) {
	if parityHelper(t) {
		return
	}
	root := t.TempDir()
	data, err := json.Marshal(map[string]any{"port": 1, "token": strings.Repeat("a", 64), "pid": uint32(0xffffffff), "birth": "win:1"})
	if err != nil {
		t.Fatal(err)
	}
	parityWrite(t, filepath.Join(root, "control.sock"), data)
	p := parityStart(t, root, false, true)
	parityWaitPath(t, filepath.Join(root, "locked"))
	parityLiveness(t, root, LivenessStarting)
	parityWrite(t, filepath.Join(root, "allow-record"), []byte("go"))
	parityWaitPath(t, filepath.Join(root, core.WorkerStartupFile))
	parityLiveness(t, root, LivenessStarting)
	parityWrite(t, filepath.Join(root, "allow-socket"), []byte("go"))
	parityWaitPath(t, filepath.Join(root, "bound"))
	parityLiveness(t, root, LivenessAlive)
	p.openGrandchild(t, root)
	if err := WorkerStopStop(root, 0); err != nil {
		t.Fatal(err)
	}
	p.assertStopped(t)
}
func TestUnlockedProbeKeepsRecordBoundToGeneration(t *testing.T) {
	if parityHelper(t) {
		return
	}
	root := t.TempDir()
	old := parityStart(t, root, true, false)
	missing := t.TempDir()
	recordBytes, err := os.ReadFile(filepath.Join(root, core.WorkerStartupFile))
	if err != nil {
		t.Fatal(err)
	}
	parityWrite(t, filepath.Join(missing, core.WorkerStartupFile), recordBytes)
	if err := WorkerStopStop(missing, 0); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(old.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	status, err := windows.WaitForSingleObject(h, 0)
	if err != nil || status != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("old worker wait=%d %v", status, err)
	}
	started := make(chan struct{})
	acquired := make(chan error, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	probe, err := WorkerRootOwnerProbeUnlocked(root, func() *rawWorkerRecord {
		record := rawWorkerStartupRecord(root)
		go func() {
			defer close(done)
			close(started)
			owner, err := WorkerRootOwnerAcquire(root)
			if err != nil {
				acquired <- err
				return
			}
			defer owner.Release()
			err = os.WriteFile(filepath.Join(root, core.WorkerStartupFile), []byte("replacement"), 0600)
			acquired <- err
			if err == nil {
				<-release
			}
		}()
		<-started
		select {
		case err := <-acquired:
			t.Fatalf("replacement acquired under probe: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		return record
	})
	if err != nil || probe.Kind != RootLockUnlocked {
		t.Fatalf("probe=%v err=%v", probe.Kind, err)
	}
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replacement did not acquire")
	}
	defer func() { close(release); <-done }()
	if err := drainRecordedWorkerAfterUnlock(probe.Value, workerStopKillWait); err != nil {
		t.Fatal(err)
	}
	old.assertStopped(t)
	held, err := WorkerRootOwnerIsHeld(root)
	if err != nil || !held {
		t.Fatalf("held=%v err=%v", held, err)
	}
	data, err := os.ReadFile(filepath.Join(root, core.WorkerStartupFile))
	if err != nil || string(data) != "replacement" {
		t.Fatalf("record=%q err=%v", data, err)
	}
}
