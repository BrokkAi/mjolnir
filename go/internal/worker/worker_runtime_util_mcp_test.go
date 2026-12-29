// Port of the tests in mj-worker/src/worker_runtime/util_mcp/mod.rs,
// cron.rs, monitor.rs and web_fetch.rs.
//
// Unix-only monitor process and HTTP fixtures. Shared utility service tests
// run on both Unix and Windows in worker_runtime_util_mcp_service_test.go.

//go:build unix

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// startUtilMCPService starts a service for a test (Rust's test-only
// start_util_mcp_service).
func utilMCPTestWaitGone(t *testing.T, guard *UtilMCPShutdownGuard, id string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		guard.service.monitorsMu.Lock()
		_, running := guard.service.monitors[id]
		guard.service.monitorsMu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor %s still running", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUtilMcpSocketTimersSessionCronAndMonitorPipes(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, relay, wake)
	path := filepath.Join(root, UtilMCPSocket)
	utilMCPTestRPC(t, path, "cron_create", map[string]any{"cron": "0 0 29 2 *", "prompt": "leap", "recurring": false})
	var ordinal uint64
	var digest string
	relay.Write(func(observed *DurableRelay) {
		ordinal, digest = observed.LatestOrdinal(), observed.LatestDigest()
	})
	if _, err := guard.service.schedule(jsonvalue.Object{{Key: "delay_seconds", Value: int64(3600)}, {Key: "prompt", Value: "replaced"}, {Key: "reason", Value: "test"}}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.service.schedule(jsonvalue.Object{{Key: "delay_seconds", Value: int64(60)}, {Key: "prompt", Value: "kept"}, {Key: "reason", Value: "test"}}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake.wakes:
	case <-time.After(2 * time.Second):
		t.Fatal("no dispatch wake")
	}
	var events []core.RelayEvent
	var err error
	relay.Write(func(reader *DurableRelay) {
		events, err = reader.EventsAfter(ordinal, digest)
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	if !strings.Contains(text, "kept") || strings.Contains(text, "replaced") || !strings.Contains(text, `"wake":true`) {
		t.Fatal(text)
	}
	utilMCPTestRPC(t, path, "schedule_wakeup", map[string]any{"stop": true})
	if jobs := utilMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("%v", jobs)
	}
	// Each wake rewrites a mailbox that holds all the output so far, so
	// reloading and comparing the snapshot after every commit is quadratic.
	// Compare once at the end instead. The output is text because each NUL
	// would be six bytes of JSON.
	relay.Write(func(durable *DurableRelay) { durable.db.skipVerify = true })
	monitor := utilMCPTestRPC(t, path, "monitor", map[string]any{"description": "pipes", "command": "head -c 131072 /dev/zero | tr '\\0' x & head -c 131072 /dev/zero >&2; wait"})
	utilMCPTestWaitGone(t, guard, monitor["task_id"].(string), 10*time.Second)
	relay.Write(func(durable *DurableRelay) {
		durable.db.skipVerify = false
		durable.db.verifyCommittedSnapshot(durable.db.committedSnapshot())
	})
	guard.Shutdown()

	guard = utilMCPTestService(t, root, relay, wake)
	defer guard.Shutdown()
	if jobs := utilMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("expected one cron job after service restart, got %v", jobs)
	}
	timed := utilMCPTestRPC(t, path, "monitor", map[string]any{"description": "timeout", "command": "sleep 30", "timeout_ms": 5})
	utilMCPTestWaitGone(t, guard, timed["task_id"].(string), 3*time.Second)
}

func TestQuiescenceMonitorSpawnCrossingCutWaitsAndSpoilsIt(t *testing.T) {
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	t.Cleanup(relay.Close)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	guard.service.monitorBeforeSpawnMu.Lock()
	guard.service.monitorBeforeSpawn = gate
	guard.service.monitorBeforeSpawnMu.Unlock()
	type started struct {
		result any
		err    error
	}
	startedMonitor := make(chan started, 1)
	go func() {
		result, err := utilMCPMonitorStart(guard.service.ctx, guard.service, jsonvalue.Object{
			{Key: "description", Value: "cut race"},
			{Key: "command", Value: "sleep 30"},
			{Key: "persistent", Value: true},
		})
		startedMonitor <- started{result, err}
	}()
	select {
	case <-gate.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the monitor start never reached its gate")
	}
	cut := RelayWriteValue(relay, func(state *DurableRelay) core.RelayCursor { return readyCheckpoint(state, "barrier-1") })
	_, receiver := newRuntimeEventChannel(1)
	eventGate := receiver.gate
	mutation := relay.mutationGate
	request := core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: root, ChildSessions: []string{},
		BarrierCommandID: "barrier-1", Expected: cut,
	}
	attempt := RelayWriteValue(relay, func(state *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(state, eventGate, mutation, request)
	})
	if !attempt.drainMore {
		t.Fatalf("a monitor start in flight must be waited for: %#v", attempt)
	}
	gate.release <- struct{}{}
	var result any
	select {
	case outcome := <-startedMonitor:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		result = outcome.result
	case <-time.After(5 * time.Second):
		t.Fatal("the monitor start never finished")
	}
	decision := RelayWriteValue(relay, func(state *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(state, eventGate, mutation, request)
	})
	if decision.drainMore || decision.accepted != nil || !quiesceInvalidState(decision.answer) {
		t.Fatalf("a monitor spawned across the cut must spoil it: %#v", decision)
	}
	id, _ := result.(jsonvalue.Object).Get("task_id")
	stopped := make(chan error, 1)
	go func() {
		_, err := utilMCPMonitorStop(context.Background(), guard.service, id.(string))
		stopped <- err
	}()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the monitor never stopped")
	}
}

func TestQuiescenceMonitorRefusesExistingBarrierAndClosedGate(t *testing.T) {
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	t.Cleanup(relay.Close)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	cut := RelayWriteValue(relay, func(state *DurableRelay) core.RelayCursor { return readyCheckpoint(state, "barrier-1") })
	arguments := jsonvalue.Object{
		{Key: "description", Value: "refused"},
		{Key: "command", Value: "touch should-not-exist"},
		{Key: "persistent", Value: true},
	}
	if _, err := utilMCPMonitorStart(guard.service.ctx, guard.service, arguments); err == nil || !strings.Contains(err.Error(), "checkpoint barrier is active") {
		t.Fatalf("a monitor start behind a barrier: %v", err)
	}
	if !RelayReadValue(relay, func(state *DurableRelay) bool {
		_, refused := state.closeCutRefusal("barrier-1", &cut)
		return !refused
	}) {
		t.Fatal("a refused monitor spoiled the cut")
	}
	relay.mutationGate.mu.Lock()
	relay.mutationGate.quiesced = true
	relay.mutationGate.mu.Unlock()
	RelayWriteValue(relay, func(state *DurableRelay) struct{} {
		operation := "operation"
		state.setQuiescedOperation(&operation)
		return struct{}{}
	})
	if _, err := utilMCPMonitorStart(guard.service.ctx, guard.service, arguments); err == nil || !strings.Contains(err.Error(), "relay session is quiescing") {
		t.Fatalf("a monitor start in a quiescing relay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "should-not-exist")); err == nil {
		t.Fatal("a refused monitor ran")
	}
	guard.service.monitorsMu.Lock()
	registered := len(guard.service.monitors)
	guard.service.monitorsMu.Unlock()
	if registered != 0 {
		t.Fatalf("%d monitors registered", registered)
	}
	if _, err := RelayWriteResult(relay, func(state *DurableRelay) (bool, error) {
		return state.registerMonitor("late", "late")
	}); err == nil {
		t.Fatal("a monitor registered in a quiescing relay")
	}
}

func TestUtilMcpMonitorStopDrainsEscapedDescendantPipes(t *testing.T) {
	root := t.TempDir()
	guard := utilMCPTestService(t, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
	defer guard.Shutdown()
	result, err := utilMCPMonitorStart(guard.service.ctx, guard.service, jsonvalue.Object{
		{Key: "description", Value: "escaped pipes"},
		{Key: "command", Value: `python3 -c 'import os,time; os.setsid(); open("escaped.pid","w").write(str(os.getpid())); time.sleep(30)' & wait`},
		{Key: "persistent", Value: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for deadline := time.Now().Add(3 * time.Second); pid == 0; {
		if text, err := os.ReadFile(filepath.Join(root, "escaped.pid")); err == nil {
			if parsed, err := strconv.Atoi(string(text)); err == nil {
				pid = parsed
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no escaped pid")
		}
		time.Sleep(5 * time.Millisecond)
	}
	id, _ := result.(jsonvalue.Object).Get("task_id")
	stopped := make(chan error, 1)
	go func() {
		_, err := utilMCPMonitorStop(context.Background(), guard.service, id.(string))
		stopped <- err
	}()
	var stopErr error
	timedOut := false
	select {
	case stopErr = <-stopped:
	case <-time.After(2 * time.Second):
		timedOut = true
	}
	// The escaped session is intentionally outside the monitor's process
	// group.
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Errorf("kill the escaped descendant %d: %v", pid, err)
	}
	if timedOut {
		t.Fatal("monitor_stop waited on the escaped descendant's pipes")
	}
	if stopErr != nil {
		t.Fatal(stopErr)
	}
}

func TestUtilMcpMonitorStopAndDropKillDescendants(t *testing.T) {
	for mode := range 3 {
		root := t.TempDir()
		guard := utilMCPTestService(t, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
		command := "sleep 30 & echo $! > descendant.pid; wait"
		if mode == 2 {
			command = "sleep 30 & echo $! > descendant.pid"
		}
		result, err := utilMCPMonitorStart(guard.service.ctx, guard.service, jsonvalue.Object{
			{Key: "description", Value: "descendant"},
			{Key: "command", Value: command},
			{Key: "persistent", Value: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "descendant.pid")
		pid := 0
		for deadline := time.Now().Add(3 * time.Second); pid == 0; {
			if text, err := os.ReadFile(file); err == nil {
				if parsed, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
					pid = parsed
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("no descendant pid")
			}
			time.Sleep(5 * time.Millisecond)
		}
		id, _ := result.(jsonvalue.Object).Get("task_id")
		if mode == 0 {
			// Stop the way a background-task stop does: through the
			// controller the LaunchSpec stopper delegates to.
			controller := &UtilMCPController{service: guard}
			if err := controller.stopMonitor(context.Background(), id.(string)); err != nil {
				t.Fatal(err)
			}
		}
		if mode == 2 {
			// The shell exits on its own; its group goes with it.
			utilMCPTestWaitGone(t, guard, id.(string), 3*time.Second)
		}
		guard.Shutdown()
		awaitMonitorDescendantExit(t, pid)
	}
}

func awaitMonitorDescendantExit(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; {
		// Linux may retain an orphan zombie until PID 1 reaps it: it is
		// no longer running.
		if !client.ProcessIsAlive(uint32(pid)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendant %d survived", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Shutdown returns only after every monitor has killed and reaped its
// process group, so a worker that exits right after leaves no persistent
// monitor running (Rust kills the group when the runtime drops the task).
func TestUtilMcpShutdownJoinsPersistentMonitorProcessGroups(t *testing.T) {
	root := t.TempDir()
	guard := utilMCPTestService(t, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
	defer guard.Shutdown()
	if _, err := utilMCPMonitorStart(guard.service.ctx, guard.service, jsonvalue.Object{
		{Key: "description", Value: "persistent"},
		{Key: "command", Value: "echo $$ > leader.pid; exec tail -f /dev/null"},
		{Key: "persistent", Value: true},
	}); err != nil {
		t.Fatal(err)
	}
	group := 0
	for deadline := time.Now().Add(3 * time.Second); group == 0; {
		if text, err := os.ReadFile(filepath.Join(root, "leader.pid")); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
				group = parsed
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no monitor pid")
		}
		time.Sleep(5 * time.Millisecond)
	}
	guard.Shutdown()
	if err := syscall.Kill(-group, 0); err != syscall.ESRCH {
		if killErr := syscall.Kill(-group, syscall.SIGKILL); killErr != nil {
			t.Errorf("kill process group %d: %v", group, killErr)
		}
		t.Fatalf("the monitor's process group %d outlived Shutdown: %v", group, err)
	}
}

// The relay offers to stop a monitor before its command starts. Whatever ends
// the monitor from then on also ends its start, its command and its entries. A
// checkpoint takes the state from before for current only if no command ran.
func TestUtilMcpMonitorEndedWhileItStartsIsGone(t *testing.T) {
	for name, test := range map[string]struct {
		end     string
		running bool
	}{
		"stopped before its command runs":           {end: "monitor_stop"},
		"its caller leaves before its command runs": {end: "caller"},
		"Shutdown before its command runs":          {end: "Shutdown"},
		"its caller leaves as its command runs":     {end: "caller", running: true},
		"Shutdown as its command runs":              {end: "Shutdown", running: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			relay := utilMCPTestRelay(t, root)
			t.Cleanup(relay.Close)
			guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
			defer guard.Shutdown()
			service := guard.service
			gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
			service.monitorBeforeSpawnMu.Lock()
			service.monitorBeforeSpawn = gate
			service.monitorBeforeSpawnMu.Unlock()
			caller, leave := context.WithCancel(service.ctx)
			defer leave()
			started := make(chan error, 1)
			go func() {
				_, err := utilMCPMonitorStart(caller, service, jsonvalue.Object{
					{Key: "description", Value: "ended"},
					{Key: "command", Value: "echo $$ > new.pid; mv new.pid leader.pid; exec tail -f /dev/null"},
					{Key: "persistent", Value: true},
				})
				started <- err
			}()
			<-gate.reached
			cut := RelayWriteValue(relay, func(state *DurableRelay) core.RelayCursor { return readyCheckpoint(state, "barrier-1") })
			proceed := func() { gate.release <- struct{}{} }
			group := 0
			if test.running {
				// The start needs the relay once its command runs.
				held, letGo := make(chan struct{}), make(chan struct{})
				go relay.Write(func(*DurableRelay) { close(held); <-letGo })
				<-held
				proceed()
				proceed = func() { close(letGo) }
				for deadline := time.Now().Add(10 * time.Second); group == 0; time.Sleep(5 * time.Millisecond) {
					if text, err := os.ReadFile(filepath.Join(root, "leader.pid")); err == nil {
						if group, err = strconv.Atoi(strings.TrimSpace(string(text))); err != nil {
							t.Fatal(err)
						}
					} else if time.Now().After(deadline) {
						close(letGo)
						t.Fatal("the monitor's command never started")
					}
				}
			}
			ended := make(chan error, 1)
			switch test.end {
			case "monitor_stop":
				cancelled := make(chan struct{})
				id := ""
				service.monitorsMu.Lock()
				for listed, monitor := range service.monitors {
					id = listed
					cancel := monitor.cancel
					monitor.cancel = func() { cancel(); close(cancelled) }
				}
				service.monitorsMu.Unlock()
				go func() {
					_, err := utilMCPMonitorStop(context.Background(), service, id)
					ended <- err
				}()
				select {
				case <-cancelled:
				case err := <-ended:
					t.Errorf("monitor_stop answered before the start had ended: %v", err)
					ended <- err
				}
			case "caller":
				leave()
				ended <- nil
			case "Shutdown":
				go func() {
					guard.Shutdown()
					ended <- nil
				}()
				select {
				case err := <-ended:
					t.Error("Shutdown returned while a monitor was still starting")
					ended <- err
				case <-time.After(200 * time.Millisecond):
				}
			}
			proceed()
			select {
			case err := <-started:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("the start answered %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the start did not return")
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Errorf("%s: %v", test.end, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not return", test.end)
			}
			service.supervisors.Wait()
			if test.running {
				if err := syscall.Kill(-group, 0); err != syscall.ESRCH {
					_ = syscall.Kill(-group, syscall.SIGKILL)
					t.Errorf("the monitor's process group %d is still there: %v", group, err)
				}
			} else if _, err := os.Stat(filepath.Join(root, "leader.pid")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the monitor's command ran: %v", err)
			}
			service.monitorsMu.Lock()
			listed := len(service.monitors)
			service.monitorsMu.Unlock()
			registered, spoiled := 0, false
			relay.Write(func(state *DurableRelay) {
				registered = len(state.activeMonitors)
				_, spoiled = state.closeCutRefusal("barrier-1", &cut)
			})
			if listed != 0 || registered != 0 || spoiled != test.running {
				t.Errorf("%d monitors listed, %d registered, checkpoint cut spoiled: %t", listed, registered, spoiled)
			}
		})
	}
}

// Shutdown joins a monitor whose output delivery already passed its
// cancellation check, so the worker can close the relay right after it.
func TestUtilMcpShutdownWaitsForAnOutputDeliveryInFlight(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	t.Cleanup(relay.Close)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	guard.service.monitorBeforeOutputMu.Lock()
	guard.service.monitorBeforeOutput = gate
	guard.service.monitorBeforeOutputMu.Unlock()
	utilMCPTestRPC(t, filepath.Join(root, UtilMCPSocket), "monitor", map[string]any{"description": "output", "command": "echo line; sleep 30"})
	select {
	case <-gate.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the monitor's output never reached its delivery")
	}
	stopped := make(chan struct{})
	go func() {
		guard.Shutdown()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Shutdown returned while a monitor was still delivering output")
	case <-time.After(500 * time.Millisecond):
	}
	close(gate.release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not finish after the delivery")
	}
	// A delivery still running would now write to a closed relay and panic.
	relay.Close()
}

func TestUtilMcpOversizedMonitorRefusedBeforeLaunch(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()

	// Each control byte takes six bytes in the serialized wake.
	result, err := utilMCPMonitorStart(guard.service.ctx, guard.service, jsonvalue.Object{
		{Key: "description", Value: strings.Repeat("\x01", core.RelayCommandByteBudget/4)},
		{Key: "command", Value: "echo ran > marker; echo output"},
	})
	if err == nil {
		id, _ := result.(jsonvalue.Object).Get("task_id")
		t.Errorf("oversized monitor accepted as %s", id)
		utilMCPTestWaitGone(t, guard, id.(string), ioTimeout)
	} else if !strings.Contains(err.Error(), "shorten") || !strings.Contains(err.Error(), "description") {
		t.Errorf("expected advice to shorten the description, got %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "marker")); err == nil {
		t.Errorf("monitor command wrote marker %q", data)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	guard.service.monitorsMu.Lock()
	listed := len(guard.service.monitors)
	guard.service.monitorsMu.Unlock()
	relay.Write(func(state *DurableRelay) {
		if listed != 0 || len(state.activeMonitors) != 0 || state.unjournaledAdmissions != 0 {
			t.Errorf("%d monitors listed, %d registered, %d admissions", listed, len(state.activeMonitors), state.unjournaledAdmissions)
		}
	})
}

// The time a monitor allows for reading its pipe after the command exits is
// not spent on delivery, so a slow delivery loses no output (#2257).
func TestUtilMcpMonitorDeliversAllOutputWhenDeliveryOutlastsTheCommand(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	// Comparing the growing mailbox after every commit is quadratic.
	relay.Write(func(durable *DurableRelay) { durable.db.skipVerify = true })
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	// More than a pipe holds; then a line whose delivery the test holds; then
	// what fits in the smallest pipe Linux gives (two pages), so the command
	// can exit while that delivery is held.
	monitor := utilMCPTestRPC(t, filepath.Join(root, UtilMCPSocket), "monitor", map[string]any{
		"description": "held",
		"command": `seq 15000
` + core.TestShellGate(t, "armed") + `; echo held
` + core.TestShellGate(t, "holding") + `; seq 15001 16200; touch exiting`,
	})
	id := monitor["task_id"].(string)
	var first, rest strings.Builder
	for line := 1; line <= 15000; line++ {
		fmt.Fprintln(&first, line)
	}
	for line := 15001; line <= 16200; line++ {
		fmt.Fprintln(&rest, line)
	}
	header := fmt.Sprintf("[mj-util monitor %s: held]\n", id)
	delivered := func() string {
		var got strings.Builder
		relay.Write(func(durable *DurableRelay) {
			for _, event := range durable.snapshot.PendingMailboxEvents {
				if output, ok := strings.CutPrefix(event.Body.(core.MailboxEventBodyPlainText).Text, header); ok {
					got.WriteString(output)
				}
			}
		})
		return got.String()
	}
	await := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	touch := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	await("the first output", func() bool { return delivered() == first.String() })
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	guard.service.monitorBeforeOutputMu.Lock()
	guard.service.monitorBeforeOutput = gate
	guard.service.monitorBeforeOutputMu.Unlock()
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	touch("armed")
	select {
	case <-gate.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the held output never reached its delivery")
	}
	touch("holding")
	await("the command to end", func() bool {
		_, err := os.Stat(filepath.Join(root, "exiting"))
		return err == nil
	})
	// Longer than the second the monitor allows after the exit.
	time.Sleep(1500 * time.Millisecond)
	release()
	utilMCPTestWaitGone(t, guard, id, 30*time.Second)
	if got, want := delivered(), first.String()+"held\n"+rest.String(); got != want {
		t.Fatalf("delivered %d bytes ending %q, want %d ending %q", len(got), tail(got), len(want), tail(want))
	}
}

// A descendant that left the process group and never stops printing keeps the
// pipe open and full. The monitor still ends once its command has exited.
func TestUtilMcpMonitorEndsWhileAnEscapedDescendantKeepsPrinting(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	// Comparing the growing mailbox after every commit is quadratic.
	relay.Write(func(durable *DurableRelay) { durable.db.skipVerify = true })
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	// The descendant ends when the monitor closes the pipe under it.
	monitor := utilMCPTestRPC(t, filepath.Join(root, UtilMCPSocket), "monitor", map[string]any{
		"description": "escaped",
		"command": `python3 -c 'import os
os.setsid()
open("escaped","w").close()
while True: os.write(1, b"y"*4096)' 2>/dev/null &
while [ ! -e escaped ]; do sleep 0.01; done`,
	})
	utilMCPTestWaitGone(t, guard, monitor["task_id"].(string), 30*time.Second)
}
