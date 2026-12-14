package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestNewTerminalJoinsWakeButStaleTerminalDoesNot(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	repo := t.TempDir()
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
		config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Local: &repo, Destination: "app"}}}
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	record := runtimeTestSession("terminal-parked", "default", core.SessionStateParked)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	watch, err := state.startOrJoinLifecycle(t.Context(), record.ID, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		select {
		case <-release:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	parkTestWait(t, started, "wake lifecycle")
	id := "stale-terminal"
	stale := make(chan error, 1)
	go func() {
		_, _, err := state.ViewerAttachSessionTerminal(t.Context(), record.ID, server.SessionTerminalAttach{TerminalID: &id}, t.Context())
		stale <- err
	}()
	select {
	case err := <-stale:
		if err == nil {
			t.Fatal("stale terminal unexpectedly attached")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale terminal waited for wake")
	}
	fresh := make(chan error, 1)
	go func() {
		_, _, err := state.ViewerAttachSessionTerminal(t.Context(), record.ID, server.SessionTerminalAttach{}, t.Context())
		fresh <- err
	}()
	select {
	case err := <-fresh:
		t.Fatalf("new terminal did not wait for wake: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	select {
	case err := <-fresh:
		// The fake wake has no worker; reaching the relay is the expected
		// failure after the attach has joined and waited for that wake.
		if err == nil || !strings.Contains(err.Error(), "could not reach the session's worker") {
			t.Fatalf("new terminal did not reach worker after wake: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("new terminal did not finish")
	}
}

func TestPromptAndShellInputPathsJoinWakeBeforeWorkerLookup(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for _, kind := range []string{"terminal-prompt", "terminal-shell", "web-prompt", "web-shell"} {
		t.Run(kind, func(t *testing.T) {
			id := "wake-" + kind
			record := runtimeTestSession(id, "default", core.SessionStateParked)
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
			if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			watch, err := state.startOrJoinLifecycle(t.Context(), id, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				close(started)
				select {
				case <-release:
					return daemonLifecycleResultDone{}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			defer watch.Close()
			parkTestWait(t, started, "wake lifecycle")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				switch kind {
				case "terminal-prompt":
					_, err = state.TerminalSubmitSessionCommand(ctx, id, client.SessionCommandRequest{CommandID: "prompt", Command: core.RelayCommandPrompt{}})
				case "terminal-shell":
					_, err = state.TerminalSubmitSessionCommand(ctx, id, client.SessionCommandRequest{CommandID: "shell", Command: core.RelayCommandRunUserShell{Command: "true"}})
				case "web-prompt":
					err = applyPhoneAction(ctx, nil, phoneActionServices{sessions: &state.sessionManager, daemonRuntime: state}, server.ControllerActionPrompt{SessionID: id, Text: "hello"}, 0, nil, nil)
				case "web-shell":
					err = applyPhoneAction(ctx, nil, phoneActionServices{sessions: &state.sessionManager, daemonRuntime: state}, server.ControllerActionRunShell{SessionID: id, Command: "true"}, 0, nil, nil)
				}
				result <- err
			}()
			select {
			case err := <-result:
				t.Fatalf("input returned before wake: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			once.Do(func() { close(release) })
			cancel()
			select {
			case err := <-result:
				_ = err
			case <-time.After(10 * time.Second):
				t.Fatal("cancelled input did not finish")
			}
		})
	}
}

func TestQueuedPromptForParkedTopLevelJoinsWakeOutsideDeliveryGate(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("queued-parked", "default", core.SessionStateParked)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	watch, err := state.startOrJoinLifecycle(t.Context(), record.ID, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		select {
		case <-release:
			return daemonLifecycleResultDone{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	parkTestWait(t, started, "wake lifecycle")
	drainCtx, cancelDrain := context.WithCancel(t.Context())
	defer cancelDrain()
	if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, queuedPromptAction("wake on startup"), drainCtx); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "queued prompt joins wake", func() bool { return state.childInputRouting(record.ID) })
	gate := state.startupDeliveryGate(record.ID)
	locked := make(chan struct{})
	go func() { gate.Lock(); gate.Unlock(); close(locked) }()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("wake held the delivery gate")
	}
	cancelDrain()
	once.Do(func() { close(release) })
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	pending, err := store.NextStartupDelivery(record.ID)
	if err != nil || pending == nil {
		t.Fatalf("durable prompt = %#v, %v", pending, err)
	}
}

func TestQueuedParkedPromptSettlesDefiniteWakeFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("failed-parked", "default", core.SessionStateParked)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	watch, err := state.startOrJoinLifecycle(t.Context(), record.ID, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		select {
		case <-release:
			return nil, errors.New("wake failure")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	parkTestWait(t, started, "wake")
	request := queuedPromptAction("return to draft")
	if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request, startupCancellation(t)); err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "prompt joins wake", func() bool { return state.childInputRouting(record.ID) })
	once.Do(func() { close(release) })
	pollDaemonTest(t, daemonTestWait, "failed prompt settles", func() bool {
		outcomes, err := store.StartupPromptOutcomes(record.ID, []string{request.CommandID})
		if err != nil {
			t.Fatal(err)
		}
		_, ok := outcomes[request.CommandID].(wiretypes.StartupPromptOutcomeRefused)
		return ok
	})
}
