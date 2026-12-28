package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func holdWorkerWaits(t *testing.T) (<-chan core.HeldCall, func(core.HeldCall)) {
	t.Helper()
	// Let Go probe pidfd support (itself a waitid) before holding waits.
	if _, err := core.Capture(t.Context(), exec.Command("true")); err != nil {
		t.Fatal(err)
	}
	return core.HoldCalls(t, unix.SYS_WAITID, unix.SYS_WAIT4)
}

// Hold the worker's wait for an actual monitor. The kernel may leave a
// process in a filesystem call after the supervisor has asked it to stop.
func TestMonitorStopAndShutdownWithReapingStalled(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	s := guard.service
	next, release := holdWorkerWaits(t)
	start := func(timeout int64) (string, core.HeldCall) {
		view, err := utilMCPMonitorStart(s.ctx, s, jsonvalue.Object{
			{Key: "description", Value: "stalled"},
			{Key: "command", Value: "exec tail -f /dev/null"},
			{Key: "timeout_ms", Value: timeout},
		})
		if err != nil {
			t.Fatal(err)
		}
		id, _ := view.(jsonvalue.Object).Get("task_id")
		return id.(string), <-next
	}
	id, held := start(0)
	expired, timed := start(1)
	delayed, delivery := start(1)
	stop := func(ctx context.Context, id string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := s.call(s.ctx, ctx, core.UtilMcpRpcRequest{Tool: "monitor_stop", Arguments: []byte(fmt.Sprintf(`{"task_id":%q}`, id))})
			done <- err
		}()
		return done
	}
	connected, leave := context.WithCancel(s.ctx)
	first := stop(connected, id)
	leave()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("disconnect: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("monitor_stop outlived the connection")
	}
	select {
	case err := <-stop(s.ctx, id):
		if err == nil {
			t.Error("reported stopped before exit")
		}
	case <-time.After(workerStopKillWait + time.Second):
		t.Error("monitor_stop waited past the worker stop allowance")
	}
	if !RelayWriteValue(relay, func(r *DurableRelay) bool { return r.activeMonitors[id].cancelled }) {
		t.Error("lost the pending monitor before exit")
	}
	// Hold completion delivery behind a checkpoint after a late exit.
	// A stop must cancel the wake and wait for retirement without
	// reporting the earlier delay as a process still running.
	relay.Write(func(r *DurableRelay) { readyCheckpoint(r, "barrier-1") })
	s.monitorsMu.Lock()
	monitor := s.monitors[delayed]
	s.monitorsMu.Unlock()
	<-monitor.overdue
	release(delivery)
	go func() {
		for call := range next {
			release(call)
		}
	}()
	<-monitor.exited
	if err := <-stop(s.ctx, delayed); err != nil {
		t.Errorf("stop after late exit: %v", err)
	}
	select {
	case <-monitor.done:
	default:
		t.Error("stop returned before retirement")
	}
	if RelayWriteValue(relay, func(r *DurableRelay) bool { return len(r.snapshot.PendingMailboxEvents) != 0 }) {
		t.Error("completion wake delivered despite stop")
	}
	stopped := make(chan struct{})
	go func() { guard.Shutdown(); close(stopped) }()
	select {
	case <-stopped:
		if !RelayWriteValue(relay, func(r *DurableRelay) bool {
			return r.activeMonitors[id].cancelled && r.activeMonitors[expired].cancelled
		}) {
			t.Error("shutdown lost a pending monitor or still offered to stop it")
		}
	case <-time.After(workerStopKillWait + time.Second):
		t.Error("utility service shutdown still waits for the monitor")
	}
	// A bounded shutdown must not free the worker root or drop the
	// registration while the process may still be writing.
	closed := make(chan struct{})
	go func() { relay.Close(); close(closed) }()
	select {
	case <-closed:
		t.Error("worker closed its relay before monitor exit")
	case <-time.After(100 * time.Millisecond):
	}
	release(held)
	release(timed)
	<-stopped
	<-closed
}

func TestProjectToolsSuspendWithReapingStalled(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	defer relay.Close()
	pid := uint32(os.Getpid())
	entry, found, err := processTableLookup(pid)
	if err != nil || !found {
		t.Fatalf("worker lookup: found=%v err=%v", found, err)
	}
	capture := core.SuspendCapture{Operation: "install-stop", Checkout: root}
	req := core.SuspendRequest{Operation: capture.Operation, Checkout: root, Worker: core.WorkerIdentity{Pid: pid, Start: entry.start}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}
	mise := filepath.Join(root, "mise")
	if err := os.WriteFile(mise, []byte(`#!/bin/sh
echo $$ > "${1#--cd=}/pid"
exec /bin/sleep 60
`), 0700); err != nil {
		t.Fatal(err)
	}
	next, release := holdWorkerWaits(t)
	install := projectToolsInstall{mise: mise, missing: []projectToolsMissing{{root: root, tools: []string{"go"}}}}
	h := runningHarness{projectTools: backgroundInstallSpawn(&install, root, relay), shellCleanup: new(sync.WaitGroup)}
	h.suspendProgress = newSuspendProgressPublisher(root, &SuspendSignal{root: root, worker: req.Worker})
	t.Cleanup(h.suspendProgress.close)
	// Publish the request only after the harness has begun teardown.
	cancelled := make(chan struct{})
	cancel := h.projectTools.cancel
	h.projectTools.cancel = func() { cancel(); close(cancelled) }
	finish := sync.OnceFunc(h.finishAfterBridge)
	finishWaits := sync.OnceFunc(func() {
		go func() {
			for call := range next {
				release(call)
			}
		}()
		finish()
	})
	defer finishWaits()
	var installer uint32
	for deadline := time.Now().Add(3 * time.Second); installer == 0; time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(filepath.Join(root, "pid"))
		if _, err := fmt.Sscan(string(data), &installer); err != nil && time.Now().After(deadline) {
			t.Fatal("mise did not publish its PID")
		}
	}
	held := <-next
	resume := sync.OnceFunc(func() { release(held); finishWaits() })
	defer resume()
	done := make(chan struct{})
	go func() { finish(); close(done) }()
	<-cancelled
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, req); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("harness shutdown returned before installer was reaped")
	case <-time.After(workerStopKillWait + time.Second):
	}
	progress, found, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
	if err != nil || !found || progress.Operation != req.Operation || progress.InstallRoot != root || !progress.WaitingForWriters || !slices.Equal(progress.RemainingPids, []uint32{installer}) || len(progress.KernelWaitPids) != 0 {
		t.Errorf("want suspend progress for %s with stalled installer PID %d, got %+v found=%v err=%v", req.Operation, installer, progress, found, err)
	}
	resume()
	h.suspendProgress.close()
	progress, found, err = core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
	if err != nil || !found || progress.WaitingForWriters || len(progress.RemainingPids) != 0 || progress.InstallRoot != "" {
		t.Fatalf("stale progress after installer exit: %+v found=%v err=%v", progress, found, err)
	}
}

func TestHarnessCleanupReturnsWhileSuspendRequestReadStalls(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, core.WorkerSuspendRequest)
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	h := runningHarness{
		suspendProgress: newSuspendProgressPublisher(root, &SuspendSignal{root: root}),
		shellCleanup:    new(sync.WaitGroup),
	}
	defer h.suspendProgress.close()
	h.shellCleanup.Add(1)
	done := make(chan struct{})
	go func() {
		h.finishAfterBridge()
		close(done)
	}()

	// A nonblocking writer opens only once the progress watcher has
	// opened the FIFO for reading. Hold EOF until after teardown.
	deadline := time.Now().Add(workerStopKillWait + 3*time.Second)
	var writer *os.File
	for {
		var err error
		writer, err = os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.ENXIO) || time.Now().After(deadline) {
			h.shellCleanup.Done()
			t.Fatalf("waiting for Suspend request reader: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Prevent a second poll from opening the FIFO after release.
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
	h.shellCleanup.Done()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("harness teardown waited for the Suspend request read after shell cleanup finished")
	}
	if err := writer.Close(); err != nil {
		t.Error(err)
	}
	<-done
}
