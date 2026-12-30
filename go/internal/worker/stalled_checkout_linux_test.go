package worker

import (
	"context"
	"errors"

	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2384: a command started in a checkout whose file system did not
// answer stopped every other command of the worker, and then its garbage
// collector.
func TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	// A collection waits for a start whose child is in chdir, and nothing would
	// let that chdir happen meanwhile. This test collects only between starts.
	debug.SetGCPercent(-1)
	checkout := t.TempDir()
	relay := utilMCPTestRelay(t, checkout)
	t.Cleanup(relay.Close)
	queue := newRuntimeEventQueue(64)
	events := RuntimeEventSenderFrom(queue)
	service := utilMCPTestService(t, checkout, relay, newDispatchWakeChannel())
	terminals, err := NewTerminalRegistry(events)
	if err != nil {
		t.Fatal(err)
	}
	shells := NewUserShellRegistry(checkout, map[string]string{}, events)
	defer shells.Close()
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	shell, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	mbx := filepath.Join(checkout, "mbx")
	if err := os.WriteFile(mbx, []byte("#!/bin/sh\n[ \"$*\" = 'exec --help' ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	next, letGo := core.HoldCalls(t, unix.SYS_CHDIR)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := map[string]chan error{}
	start := func(name string, run func() error) {
		done := make(chan error, 1)
		ended[name] = done
		go func() { done <- run() }()
		<-next
		t.Logf("%s is stuck", name)
		// A collection stops every thread, and the next start takes the lock
		// that a start holds.
		runtime.GC()
		if output, err := core.Capture(t.Context(), exec.Command(shell, "-c", "echo ran")); err != nil || string(output.Stdout) != "ran\n" {
			t.Errorf("beside a stuck %s: %q, %v", name, output.Stdout, err)
		}
	}
	start("ACP bridge", func() error {
		_, _, _, _, err := startBridgeProcess(ctx, &LaunchSpec{Command: shell, Cwd: checkout})
		return err
	})
	start("supervised bridge", func() error {
		_, err := startSupervisedBridge(ctx, &AcpSupervisorSpec{Command: shell, Cwd: checkout})
		return err
	})
	start("terminal", func() error {
		_, err := terminals.Create(ctx, TerminalSpawn{Command: "true", Cwd: checkout})
		return err
	})
	if supported, err := supportsMbxExec(mbx, map[string]string{}); err != nil || !supported {
		t.Errorf("the mbx probe answered %t, %v", supported, err)
	}
	start("monitor", func() error {
		_, err := utilMCPMonitorStart(service.service.ctx, service.service, jsonvalue.Object{
			{Key: "description", Value: "stuck"}, {Key: "command", Value: "true"},
		})
		return err
	})
	// A second one, so the first does not keep the monitors.
	start("second monitor", func() error {
		_, err := utilMCPMonitorStart(service.service.ctx, service.service, jsonvalue.Object{
			{Key: "description", Value: "stuck"}, {Key: "command", Value: "true"},
		})
		return err
	})
	// Both can be stopped, and stopping one ends its start.
	service.service.monitorsMu.Lock()
	stuckMonitors := slices.Collect(maps.Keys(service.service.monitors))
	service.service.monitorsMu.Unlock()
	if len(stuckMonitors) != 2 {
		t.Fatalf("%d stuck monitors are listed, not 2", len(stuckMonitors))
	}
	stopping, giveUp := context.WithTimeout(t.Context(), 10*time.Second)
	defer giveUp()
	if _, err := utilMCPMonitorStop(stopping, service.service, stuckMonitors[0]); err != nil {
		t.Errorf("stop a stuck monitor: %v", err)
	}
	// The client of a monitor call gives up, and never learns the monitor's ID.
	listed := func() int {
		return RelayWriteValue(relay, func(state *DurableRelay) int { return len(state.activeMonitors) })
	}
	others := listed()
	client, err := core.ConnectLocalStream(filepath.Join(checkout, UtilMCPSocket))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte(`{"tool":"monitor","arguments":{"description":"given up","command":"touch ran"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	stuck := <-next
	if listed() != others+1 {
		t.Errorf("%d monitors are registered, not %d", listed(), others+1)
	}
	client.Close() //nolint:errcheck // closing it is the point; nothing is unwritten
	for deadline := time.Now().Add(10 * time.Second); listed() != others; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the monitor still starts after its client has gone")
		}
	}
	letGo(stuck)

	// The coordinator starts a user shell and must get back to its events.
	shells.Start("shell", "true")
	<-next
	runtime.GC()
	shells.Cancel("shell")
	if result := userShellFinished(t, queue.rx, 5*time.Second, "the user shell was not cancelled"); result.Status != core.UserShellStatusCancelled {
		t.Errorf("user shell: %+v", result)
	}

	cancel()
	service.Shutdown()
	for name, done := range ended {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), context.Canceled.Error()) {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s still waits after it was cancelled", name)
		}
	}
	// Every child was killed and is reaped.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		none, err := suspendNoChildren()
		if err != nil {
			t.Fatal(err)
		}
		if none {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a stuck command is still there")
		}
	}
	if _, err := os.Stat(filepath.Join(checkout, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command of the monitor nobody waited for ran: %v", err)
	}
}

// Cancelling a start ends it while the command cannot have run. Once it may
// run, it is its caller's, who would otherwise never stop and reap it.
func TestACancelledStartNeverRanItsCommand(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	// See TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse.
	debug.SetGCPercent(-1)
	shell, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	next, letGo := core.HoldCalls(t, unix.SYS_CHDIR, unix.SYS_EXECVE)
	for _, permitted := range []bool{false, true} {
		directory := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		command := exec.Command(shell, "-c", ": > ran")
		command.Dir = directory
		started := make(chan error, 1)
		go func() { started <- core.SpawnChildInDirectory(ctx, command) }()
		// The process that enters the directory starts first. A program built
		// with the race detector can start itself once more.
		held := <-next
		for ; held.Call != unix.SYS_CHDIR; held = <-next {
			letGo(held)
		}
		if permitted {
			letGo(held)
			held = <-next // that process becomes the command
		}
		cancel()
		select {
		case err := <-started:
			if permitted && err != nil || !permitted && !errors.Is(err, context.Canceled) {
				t.Fatalf("permitted %t: %v", permitted, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("permitted %t: the start still waits", permitted)
		}
		if permitted {
			if err := command.Process.Kill(); err != nil {
				t.Errorf("stop the caller's process: %v", err)
			}
			if err := command.Wait(); command.ProcessState.ExitCode() != -1 {
				t.Errorf("the caller's process ended with %v", err)
			}
		}
		letGo(held)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if none, err := suspendNoChildren(); err != nil {
				t.Fatal(err)
			} else if none {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("permitted %t: the start left a process", permitted)
			}
		}
		if _, err := os.Stat(filepath.Join(directory, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("permitted %t: the command ran: %v", permitted, err)
		}
	}
}

// Whatever ends a client terminal also ends its start. A terminal whose command
// could already run then is killed, reaped and reported; any other one is
// forgotten.
func TestATerminalStoppedWhileItStartsLeavesNothingBehind(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	// See TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse.
	debug.SetGCPercent(-1)
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	next, letGo := core.HoldCalls(t, unix.SYS_CHDIR, unix.SYS_EXECVE)
	attempt := func(stop string, permitted bool) {
		queue := newRuntimeEventQueue(64)
		terminals, err := NewTerminalRegistry(RuntimeEventSenderFrom(queue))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		spawn := TerminalSpawn{
			Command: ": > ran; kill -STOP $$", Cwd: t.TempDir(), OutputByteLimit: 1024,
			Env: [][2]string{{"PATH", os.Getenv("PATH")}},
		}
		started := make(chan error, 1)
		go func() {
			_, err := terminals.Create(ctx, spawn)
			started <- err
		}()
		held := <-next
		for ; held.Call != unix.SYS_CHDIR; held = <-next {
			letGo(held)
		}
		if permitted {
			letGo(held)
			held = <-next // the command may run now
		}
		// It is the registry's first terminal.
		id := "term-" + terminals.connectionID() + "-1"
		if snapshot, ok := terminals.Output(id); !ok || snapshot != (TerminalSnapshot{}) {
			t.Errorf("the output of a starting terminal is %+v, %t", snapshot, ok)
		}
		exit, ok := terminals.ExitReceiver(id)
		if !ok {
			t.Errorf("a starting terminal cannot be waited for")
		}
		switch stop {
		case "kill":
			if !terminals.Kill(id) {
				t.Errorf("a starting terminal cannot be killed")
			}
		case "turn":
			terminals.KillLive()
		case "release":
			if !terminals.Release(id) {
				t.Fatalf("a starting terminal cannot be released")
			}
		case "connection":
			terminals.Shutdown(t.Context())
		case "request":
			cancel()
		}
		select {
		case err := <-started:
			if permitted && err != nil || !permitted && err == nil {
				t.Errorf("the start answered %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the start still waits")
		}
		waiting, giveUp := context.WithTimeout(t.Context(), 10*time.Second)
		defer giveUp()
		status := WaitForExit(waiting, exit)
		if waiting.Err() != nil || permitted != (status.Signal != nil) {
			t.Errorf("the terminal's exit is %+v, %v", status, waiting.Err())
		}
		if _, ok := terminals.Output(id); ok != (permitted && stop != "release" && stop != "connection") {
			t.Errorf("the terminal is registered: %t", ok)
		}
		letGo(held)
		closed := 0
		for {
			wait := 200 * time.Millisecond
			if permitted && closed == 0 {
				wait = 10 * time.Second
			}
			receiving, giveUp := context.WithTimeout(t.Context(), wait)
			event, ok := queue.rx.Recv(receiving)
			giveUp()
			if !ok {
				break
			}
			if _, ok := event.(core.RuntimeEventTerminalClosed); !ok {
				t.Errorf("reported %#v", event)
			}
			closed++
		}
		if permitted && closed != 1 || !permitted && closed != 0 {
			t.Errorf("the terminal's end was reported %d times", closed)
		}
		if _, err := os.Stat(filepath.Join(spawn.Cwd, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the command ran: %v", err)
		}
	}
	for _, stop := range []string{"kill", "turn", "release", "connection", "request"} {
		for _, permitted := range []bool{false, true} {
			t.Logf("%s, permitted %t", stop, permitted)
			attempt(stop, permitted)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if none, err := suspendNoChildren(); err != nil {
			t.Fatal(err)
		} else if none {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a stopped terminal left a process")
		}
	}
}

// Close ends and reaps a shell that it finds in the middle of its start, so
// nothing of it can write in a checkout that is then reported quiet. The caller
// that asked for the shell is refused (#2650).
func TestClosingSessionTerminalsReapsAShellThatIsStarting(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	// See TestACommandStuckEnteringTheCheckoutHoldsUpNothingElse.
	debug.SetGCPercent(-1)
	home := t.TempDir()
	shell := filepath.Join(home, "shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\ntrap '' HUP\nread line\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	var released atomic.Bool
	terminals := NewSessionTerminals(home, func(core.RelaySessionTerminalOperation) (func(), error) {
		return func() { released.Store(true) }, nil
	})
	next, letGo := core.HoldCalls(t, unix.SYS_EXECVE)
	started := make(chan error, 1)
	go func() {
		_, err := terminals.ensure(80, 24)
		started <- err
	}()
	held := <-next
	closed := make(chan struct{})
	closeSessionTerminalsDuringAStart(t, terminals, closed)
	go func() {
		for ; ; held = <-next {
			letGo(held)
		}
	}()
	acpTestsReceive(t, closed, 10*time.Second, "the terminals do not close")
	if none, err := suspendNoChildren(); err != nil || !none {
		t.Errorf("the closed terminals left a process: %v", err)
	}
	if !released.Load() {
		t.Error("the shell kept its admission")
	}
	if err := acpTestsReceive(t, started, 10*time.Second, "the start does not end"); err == nil {
		t.Error("the start that Close overtook answered a shell")
	}
}

func TestGoCacheProbeDoesNotWaitToEnterHome(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	debug.SetGCPercent(-1)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":   "module probe\n",
		"go":       "#!/bin/sh\necho \"$HOME/settings\"\n",
		"settings": "GOCACHE=/custom\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": dir, "PATH": dir, "MJ_TOOL_CACHE_DIR": dir, "MJ_TOOL_CACHE_HOME": dir, "MJ_TOOL_CACHE_PROJECT": "probe"}
	next, release := core.HoldCalls(t, unix.SYS_CHDIR)
	done := make(chan error, 1)
	go func() { done <- toolCachePrepare(dir, env) }()
	select {
	case held := <-next:
		release(held)
		t.Errorf("go env waited to enter the stalled home directory: %v", <-done)
	case err := <-done:
		if err != nil || env["GOCACHE"] != "/custom" {
			t.Fatalf("cache %q, %v", env["GOCACHE"], err)
		}
	}
}

func TestSuspendDrainSurvivesProgressWriteFailure(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	renames, release := core.HoldCalls(t, unix.SYS_RENAMEAT)
	for _, phase := range []string{"publish", "clear"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			capture := core.SuspendCapture{Operation: "op", Checkout: t.TempDir()}
			if phase == "clear" {
				// The worker itself holds this checkout even after its child exits.
				t.Chdir(capture.Checkout)
			}
			child := exec.CommandContext(t.Context(), "sleep", "60")
			if err := core.SpawnChild(child); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, core.WorkerSuspendProgress)
			publisher := newSuspendProgressPublisher(root, nil)
			// Start the PID write before the drain can coalesce it with
			// the final empty snapshot. Hold either this write or its clear.
			publisher.send(core.SuspendProgress{Operation: capture.Operation, RemainingPids: []uint32{uint32(child.Process.Pid)}})
			call := <-renames
			if phase == "clear" {
				release(call)
				waitUntil(t, func() bool {
					progress, ok, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
					return err == nil && ok && slices.Equal(progress.RemainingPids, []uint32{uint32(child.Process.Pid)})
				}, "child PID was not published")
			}
			done := make(chan error, 1)
			go func() {
				done <- terminateSessionProcesses(root, "test-progress", &capture, drainLiveCheckout, publisher, nil)
			}()
			if err := child.Wait(); err == nil {
				t.Fatal("child finished without being stopped")
			}
			if phase == "clear" {
				call = <-renames
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			err := <-done
			release(call)
			go publisher.close()
		drain:
			for {
				select {
				case retry := <-renames:
					release(retry)
				case <-publisher.done:
					break drain
				}
			}
			if phase == "clear" {
				if err == nil || !strings.Contains(err.Error(), "cannot prove these processes belong") {
					t.Fatalf("expected checkout holder refusal, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("drain failed: %v", err)
			}
			if none, err := suspendNoChildren(); err != nil || !none {
				t.Fatalf("drain left children: none=%v, err=%v", none, err)
			}
		})
	}
}

func TestSuspendProgressDoesNotDelayCheckoutHolders(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	capture := core.SuspendCapture{Operation: "op", Checkout: t.TempDir()}
	t.Chdir(capture.Checkout)
	renames, release := core.HoldCalls(t, unix.SYS_RENAMEAT)
	publisher := newSuspendProgressPublisher(root, nil)
	stop := publisher.watchWriters(func(context.Context) (core.SuspendProgress, error) {
		return core.SuspendProgress{Operation: capture.Operation}, nil
	})
	held := <-renames
	done := make(chan error, 1)
	go func() {
		stop()
		done <- terminateSessionProcesses(root, "test-progress", &capture, drainLiveCheckout, publisher, nil)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cannot prove these processes belong") {
			t.Errorf("expected checkout holder refusal, got %v", err)
		}
	case <-time.After(workerStopKillWait):
		t.Fatal("diagnostic write blocked writer cleanup and checkout holder check")
	}
	release(held)
	release(<-renames)
	publisher.close()
	got, found, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
	if err != nil || !found || got.Operation != capture.Operation || got.WaitingForWriters || len(got.RemainingPids) != 0 {
		t.Fatalf("stale writer after publisher shutdown: %+v, found=%v, err=%v", got, found, err)
	}
}

func TestQuickSuspendDrainWritesNoProgress(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	capture := core.SuspendCapture{Operation: "quick", Checkout: t.TempDir()}
	publisher := newSuspendProgressPublisher(root, nil)
	err := terminateSessionProcesses(root, "test-progress", &capture, drainLiveCheckout, publisher, nil)
	publisher.close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendProgress)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quick drain should leave the progress file absent, got %v", err)
	}
}

func TestSuspendReportsStalledRelayFlushUntilProcessDrain(t *testing.T) {
	if !core.InAProcessOfItsOwn(t) {
		return
	}
	relayTestsOwnOrphans(t)
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	defer relay.Close()
	relay.suspendProgress = newSuspendProgressPublisher(root, nil)
	defer relay.suspendProgress.close()
	request := core.SuspendRequest{Operation: "flush", Checkout: t.TempDir()}
	capture := core.SuspendCapture{Operation: request.Operation, Checkout: request.Checkout}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, capture); err != nil {
		t.Fatal(err)
	}

	// Queue the flush behind a held relay write. Pause the drain at its
	// first child check, before it can publish a snapshot of its own.
	next, release := core.HoldCalls(t, unix.SYS_WAITID)
	resume := make(chan struct{})
	relay.WriteDetached(func(*DurableRelay) { <-resume })
	clients, cancel := context.WithCancel(t.Context())
	defer cancel()
	clientDone := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- finishAcceptedSuspendOf(relay, cancel, clientDone, root, "test-flush", request, nil)
	}()
	checkProgress := func(phase string) {
		t.Helper()
		time.Sleep(workerStopKillWait + time.Second)
		progress, found, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
		if err != nil || !found || progress.Operation != request.Operation || !progress.WaitingForWriters {
			t.Errorf("missing %s progress: %+v, found=%v, err=%v", phase, progress, found, err)
		}
	}
	<-clients.Done()
	checkProgress("client join")
	close(clientDone)
	checkProgress("relay flush")
	close(resume)
	select {
	case call := <-next:
		progress := relay.suspendProgress.latest.Borrow()
		if progress.Operation != request.Operation || progress.WaitingForWriters {
			t.Errorf("writer progress not cleared before drain: %+v", progress)
		}
		release(call)
	case err := <-done:
		t.Fatalf("shutdown returned before the process drain: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
