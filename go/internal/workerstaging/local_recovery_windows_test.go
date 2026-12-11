//go:build windows

package workerstaging

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
	"golang.org/x/sys/windows"
)

func TestLocalWindowsOwnerHelper(t *testing.T) {
	root := os.Getenv("MJ_TEST_LOCAL_OWNER_ROOT")
	if root == "" {
		return
	}
	owner, err := worker.WorkerRootOwnerAcquire(root)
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
	if os.Getenv("MJ_TEST_SKIP_RECORD") == "1" {
		if err := os.WriteFile(filepath.Join(root, "ready"), []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		return
	}
	data, err := json.Marshal(map[string]any{"pid": pid, "process_birth": birth})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), data, 0600); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MJ_TEST_RELEASE_LOCK") == "1" {
		owner.Release()
	}
	if err := os.WriteFile(filepath.Join(root, "ready"), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Minute)
}

func TestLocalWindowsMissingExecutableDestroy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		held, live bool
	}{
		{"failed-create", false, false}, {"held-owner", true, true}, {"unlocked-live-job", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := tc.held
			data := t.TempDir()
			t.Setenv("MJ_DATA_DIR", data)
			const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
			root := filepath.Join(data, "workers", id)
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			var child *exec.Cmd
			if tc.live {
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				child = exec.Command(exe, "-test.run=^TestLocalWindowsOwnerHelper$")
				child.Env = append(os.Environ(), "MJ_TEST_LOCAL_OWNER_ROOT="+root)
				if !held {
					child.Env = append(child.Env, "MJ_TEST_RELEASE_LOCK=1")
				}
				if err := child.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if child != nil {
						_ = child.Process.Kill()
						_ = child.Wait()
					}
				}()
				deadline := time.Now().Add(20 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("owner did not start")
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			if tc.live {
				handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child.Process.Pid))
				if err != nil {
					t.Fatal(err)
				}
				status, err := windows.WaitForSingleObject(handle, 0)
				_ = windows.CloseHandle(handle)
				if err != nil || status != uint32(windows.WAIT_TIMEOUT) {
					t.Fatalf("job was not live before destroy: status=%d err=%v", status, err)
				}
			}
			if held {
				probe, err := localWindowsWorkerProbe(core.ProcessExecutor{}, root)
				if err != nil || probe.Holder != "held" || !probe.Alive() || len(probe.Pids) != 0 {
					t.Fatalf("probe=%+v err=%v", probe, err)
				}
			}
			out, err := ProbeWorkerLiveness(core.ProcessExecutor{}, locator, id, root)
			if held {
				if err == nil || !strings.Contains(err.Error(), "destroy the session") {
					t.Fatalf("output=%+v err=%v", out, err)
				}
			} else if err != nil || strings.TrimSpace(string(out.Stdout)) != "dead" {
				t.Fatalf("output=%+v err=%v", out, err)
			}
			plan, err := targets.ClosePlan(locator, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := plan.Execute(core.ProcessExecutor{}, ControlWorker{}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("root remains: %v", err)
			}
			if tc.live {
				handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child.Process.Pid))
				if err != nil {
					t.Fatal(err)
				}
				status, err := windows.WaitForSingleObject(handle, 1000)
				_ = windows.CloseHandle(handle)
				if err != nil || status != windows.WAIT_OBJECT_0 {
					t.Fatalf("recorded job remains live: status=%d err=%v", status, err)
				}
				if err := child.Wait(); err == nil {
					t.Fatal("owner was not terminated")
				}
				child = nil
			}
		})
	}
}

func TestLocalWindowsPreparedPinPromotesWithoutStoreLock(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "worker-binaries")
	root := filepath.Join(dir, "workers", "session")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte("new worker"), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	name := "hel.prepared-test.exe"
	if err := installLocalWindowsWorkerAt(core.ProcessExecutor{}, storePath, root, filepath.Join(root, name), source, digest, []string{name}, true); err != nil {
		t.Fatal(err)
	}
	locked, release, lockDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		lockDone <- withWindowsStoreLock(storePath, func() error { close(locked); <-release; return nil })
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("store lock was not acquired")
	}
	promoted := make(chan error, 1)
	go func() { promoted <- promoteLocalWindowsWorker(root, name) }()
	select {
	case err := <-promoted:
		if err != nil {
			close(release)
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("promotion waited for the store lock")
	}
	close(release)
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	actual, err := workerstore.WindowsFileDigest(filepath.Join(root, "hel.exe"))
	if err != nil || actual != digest {
		t.Fatalf("digest=%s err=%v", actual, err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := installLocalWindowsWorkerAt(core.ProcessExecutor{}, storePath, root, filepath.Join(root, name), source, digest, []string{name}, true); err == nil {
		t.Fatal("staged into removed root")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root recreated: %v", err)
	}
}

func TestLocalWindowsUnloadableExecutableCanBeDestroyed(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalid-file", true: "directory"}[directory], func(t *testing.T) {
			data := t.TempDir()
			t.Setenv("MJ_DATA_DIR", data)
			const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
			root := filepath.Join(data, "workers", id)
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(root, "hel.exe")
			if directory {
				if err := os.Mkdir(exe, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(exe, []byte("not an executable"), 0600); err != nil {
				t.Fatal(err)
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			_, err := ProbeWorkerLiveness(core.ProcessExecutor{}, locator, id, root)
			if err == nil || !strings.Contains(err.Error(), "unknown") || !strings.Contains(err.Error(), "destroy the session") {
				t.Fatalf("liveness error: %v", err)
			}
			plan, err := targets.ClosePlan(locator, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := plan.Execute(core.ProcessExecutor{}, ControlWorker{}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("root remains: %v", err)
			}
		})
	}
}

func TestLocalWindowsDestroyKeepsFilesIfOwnerCannotBeStopped(t *testing.T) {
	data := t.TempDir()
	t.Setenv("MJ_DATA_DIR", data)
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	root := filepath.Join(data, "workers", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestLocalWindowsOwnerHelper$")
	child.Env = append(os.Environ(), "MJ_TEST_LOCAL_OWNER_ROOT="+root, "MJ_TEST_SKIP_RECORD=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("owner did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	plan, err := targets.ClosePlan(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Execute(core.ProcessExecutor{}, ControlWorker{}); err == nil {
		t.Fatal("destroy succeeded without identifying the lock owner")
	}
	if _, err := os.Stat(filepath.Join(root, "ready")); err != nil {
		t.Fatalf("destroy removed live owner's files: %v", err)
	}
}

func TestLocalWindowsRefreshUsesInProcessFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workers", "test-session")
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	launch, err := WorkerLaunchRefreshPlan(locator, "test-session", &core.WorkerLaunchConfig{WindowsWorkerStore: "selected-store"})
	if err != nil {
		t.Fatal(err)
	}
	if launch.LocalPath != filepath.Join(root, "launch.json") || !strings.Contains(string(launch.LocalBody), "selected-store") || len(launch.Replace.Commands) != 0 {
		t.Fatalf("local launch plan: %+v", launch)
	}
	refresh, err := WorkerBinaryRefreshPlan(locator, "test-session")
	if err != nil {
		t.Fatal(err)
	}
	deferred := refresh.(sessiontypes.WorkerBinaryRefreshDeferred)
	if deferred.Refresh.InstalledDigest.Program != "" {
		t.Fatalf("local binary digest invokes %q", deferred.Refresh.InstalledDigest.Program)
	}
}

func TestLocalWindowsStoreLockHolder(t *testing.T) {
	path := os.Getenv("MJ_TEST_HELD_STORE")
	if path == "" {
		return
	}
	ready := os.Getenv("MJ_TEST_HELD_READY")
	release := os.Getenv("MJ_TEST_HELD_RELEASE")
	if err := withWindowsStoreLock(path, func() error {
		if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
			return err
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(release); err == nil {
				return nil
			}
			if time.Now().After(deadline) {
				return errors.New("lock holder timed out")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

type observedLocalCancelExecutor struct {
	core.CancellableProcessExecutor
	checks  atomic.Int32
	waitAt  int32
	waiting chan struct{}
}

func (e *observedLocalCancelExecutor) CancellationRequestedWithoutDeadline() bool {
	if e.checks.Add(1) == e.waitAt {
		close(e.waiting)
	}
	return e.CancellableProcessExecutor.CancellationRequestedWithoutDeadline()
}

func TestLocalWindowsPreparationCancelsWhileStoreLocked(t *testing.T) {
	data := t.TempDir()
	t.Setenv("MJ_DATA_DIR", data)
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	root := filepath.Join(data, "workers", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	storePath, err := StoreRoot(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(data, "lock-ready")
	release := filepath.Join(data, "lock-release")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestLocalWindowsStoreLockHolder$")
	child.Env = append(os.Environ(), "MJ_TEST_HELD_STORE="+storePath, "MJ_TEST_HELD_READY="+ready, "MJ_TEST_HELD_RELEASE="+release)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("other process did not lock store")
		}
		time.Sleep(10 * time.Millisecond)
	}
	source := filepath.Join(data, "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		t.Fatal(refusal)
	}
	executor := &observedLocalCancelExecutor{CancellableProcessExecutor: core.NewCancellableProcessExecutor(attempt.Cancellation()), waiting: make(chan struct{}), waitAt: 3}
	done := make(chan error, 1)
	go func() {
		prepared, err := stageWorkerBinaryForUpgrade(executor, locator, id, WorkerInstallHost{Path: source}, true)
		if prepared != nil {
			prepared.Close()
		}
		attempt.Release()
		done <- err
	}()
	select {
	case <-executor.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("preparation never waited on the store lock")
	}
	gate.CancelBusy(id)
	select {
	case err := <-done:
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled preparation did not release its slot")
	}
	admission, refusal := gate.TryEnterForeground(id, "destroy", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("foreground blocked: %v", refusal)
	}
	admission.Release()
	var createCancelled atomic.Bool
	createExecutor := &observedLocalCancelExecutor{CancellableProcessExecutor: core.NewCancellableProcessExecutor(&createCancelled), waiting: make(chan struct{}), waitAt: 4}
	createDone := make(chan error, 1)
	go func() {
		createDone <- installLocalWindowsWorkerBinary(createExecutor, locator, id, source, filepath.Join(root, "hel.exe"))
	}()
	select {
	case <-createExecutor.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("create never waited on the store lock")
	}
	createCancelled.Store(true)
	select {
	case err := <-createDone:
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("create cancellation: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled create did not return")
	}
	entries, err := os.ReadDir(storePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".upload-") {
			t.Fatalf("partial upload remains: %s", entry.Name())
		}
	}
	if err := os.WriteFile(release, []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	child = nil
}

type cancelDuringCopyReader struct {
	cancelled *atomic.Bool
	reads     int
}

func (r *cancelDuringCopyReader) Read(buffer []byte) (int, error) {
	r.reads++
	if r.reads > 1 {
		return 0, errors.New("copy read after cancellation")
	}
	n := copy(buffer, []byte("partial worker"))
	r.cancelled.Store(true)
	return n, nil
}
func TestLocalWindowsCancelledCopyRemovesPartialUpload(t *testing.T) {
	upload := filepath.Join(t.TempDir(), "hel.exe")
	var cancelled atomic.Bool
	reader := &cancelDuringCopyReader{cancelled: &cancelled}
	err := workerstore.CopyWindowsUpload(upload, reader, cancelled.Load)
	if !errors.Is(err, core.ErrOperationCancelled) || reader.reads != 1 {
		t.Fatalf("copy err=%v reads=%d", err, reader.reads)
	}
	if _, err := os.Stat(upload); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial upload remains: %v", err)
	}
}

func TestLocalWindowsCreateHonorsCancellation(t *testing.T) {
	data := t.TempDir()
	t.Setenv("MJ_DATA_DIR", data)
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	root := filepath.Join(data, "workers", id)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	source := filepath.Join(data, "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	var cancelled atomic.Bool
	cancelled.Store(true)
	executor := core.NewCancellableProcessExecutor(&cancelled)
	err := installLocalWindowsWorkerBinary(executor, locator, id, source, filepath.Join(root, "hel.exe"))
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("create error: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled create made root: %v", err)
	}
}

// withWindowsStoreLock holds the real cross-process store lock for the fixture.
func withWindowsStoreLock(path string, fn func() error) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(path, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	ov := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ov); err != nil {
		return err
	}
	defer windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ov)
	return fn()
}

type cancelLocalDigestExecutor struct {
	core.ProcessExecutor
	checks atomic.Int32
}

func (e *cancelLocalDigestExecutor) CancellationRequested() bool { return e.checks.Add(1) > 1 }

func TestLocalWindowsRecoveryDigestCancellation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workers", "session1")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), make([]byte, 256*1024), 0600); err != nil {
		t.Fatal(err)
	}
	executor := &cancelLocalDigestExecutor{}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, SessionID: "session1"}
	prepared, err := PrepareRecoveryWorkerBinaryWithSource(executor, &refresh, RecoveryWorkerSource{Path: "unused", Digest: strings.Repeat("a", 64)})
	if prepared != nil {
		prepared.Close()
	}
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("expected cancelled digest, got %v", err)
	}
	if got := executor.checks.Load(); got < 2 {
		t.Fatalf("digest did not check between reads: %d", got)
	}
}
