package worker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
	// Let Go probe pidfd support (itself a waitid) before holding waits.
	if _, err := core.Capture(t.Context(), exec.Command("true")); err != nil {
		t.Fatal(err)
	}
	next, release := core.HoldCalls(t, unix.SYS_WAITID, unix.SYS_WAIT4)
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
