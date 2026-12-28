package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWikiRestoreLeavesStartupQueueFreeDuringDiscoveryAndQueuesHandoffFirst(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspace, state := restoreFixture(t, func(*core.Config, string) {})
	source := store.HistorySource{ID: "wiki", Native: "thread", Harness: "codex", Tool: "codex", Title: "Pomegranate work", Project: project,
		Messages: []store.HistoryMessage{{Key: "a", Position: 1, Role: "user", Text: "Review the parser"}}}
	if err := store.UpsertPolledNativeSession(t.Context(), &source); err != nil {
		t.Fatal(err)
	}

	// Stop after discovery. The missing workspace refuses registration before provisioning.
	request := client.WikiRestoreRequest{WikiID: source.ID, WorkspaceID: "missing", ProfileID: "codex", TargetTemplateID: "podman"}
	core.EnableTestHooks()
	dir := t.TempDir()
	const hook = "fresh_create_before_capacity"
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK_DIR", dir)
	t.Setenv("MJ_TEST_HOOK", hook)
	done := make(chan error, 1)
	go func() {
		_, _, err := state.RestoreWikiSession(t.Context(), request)
		done <- err
	}()
	func() {
		defer func() {
			if err := os.WriteFile(filepath.Join(dir, hook+".continue"), nil, 0600); err != nil {
				t.Error(err)
			}
		}()
		pollDaemonTest(t, 30*time.Second, "restore to prepare its Git project", func() bool {
			select {
			case err := <-done:
				t.Fatalf("restore ended before discovery: %v", err)
			default:
			}
			_, err := os.Stat(filepath.Join(dir, hook+".reached"))
			return err == nil
		})
		if _, ok := state.startupEnqueue.TryLock(); !ok {
			t.Error("restore locked the startup queue before registration")
		} else {
			state.startupEnqueue.Unlock()
		}
	}()
	if err := waitForResult(t, done, "restore refusal"); err == nil || !strings.Contains(err.Error(), "unknown workspace") {
		t.Fatalf("expected unknown workspace, got %v", err)
	}
	t.Setenv("MJ_TEST_HOOK", "")

	// Hold publication so the new session cannot start consuming its queue.
	request.WorkspaceID = workspace
	archived, err := history.LoadArchivedSession(source.ID)
	if err != nil || archived == nil {
		t.Fatalf("load archive: %v", err)
	}
	create, err := wikiRestoreCreateRequest(request, archived)
	if err != nil {
		t.Fatal(err)
	}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	defer func() {
		control.RequestCancel("queue inspected")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		for id := range state.sessionRecords().Keys() {
			state.waitCreateOutcome(ctx, id)
		}
	}()
	handoff := startupStepWithID{"restore", store.StartupStepInstallHandoff{Value: &archived.Snapshot}}
	// Pause drain registration to observe the queue lock while the session is visible.
	state.startupPrompts.Lock()
	go func() {
		_, _, _, err := state.startCreateSessionInner(t.Context(), create, control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false, handoff)
		done <- err
	}()
	var id string
	prompt := make(chan error, 1)
	func() {
		defer state.startupPrompts.Unlock()
		pollDaemonTest(t, 30*time.Second, "handoff drain registration", func() bool {
			select {
			case err := <-done:
				t.Fatalf("registration ended before handoff: %v", err)
			default:
			}
			return goroutineBlockedOnMutex("startPersistedStartupDelivery")
		})
		for key := range state.sessionRecords().Keys() {
			id = key
		}
		if id == "" {
			t.Fatal("session not visible at handoff")
		}
		if _, ok := state.startupEnqueue.TryLock(); ok {
			state.startupEnqueue.Unlock()
			t.Error("queue unlocked before handoff drain registration")
		}
		go func() { prompt <- queueStartupPromptStep(t.Context(), state, id, "continue") }()
		waitForGoroutineBlockedOnMutex(t, "queueStartupStepsWithIDs")
	}()
	if err := waitForResult(t, done, "restore registration"); err != nil {
		t.Fatal(err)
	}
	if err := waitForResult(t, prompt, "queued prompt"); err != nil {
		t.Fatal(err)
	}
	steps, err := store.LoadStartupDeliveries()
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || steps[0].CommandID != "restore" || steps[0].SessionID != id || steps[1].SessionID != id {
		t.Fatalf("want handoff before prompt, got %+v", steps)
	}
}
