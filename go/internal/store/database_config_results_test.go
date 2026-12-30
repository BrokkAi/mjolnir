package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// projectingConfigSession is a session whose worker queues the submitted
// configuration command behind a prompt and then drops it from the queue, the
// way RemoveQueuedPrompt and ClearQueuedPrompts do. The queue changes are
// projected into the store by the real projector, and ConfigResult reads the
// store, as the daemon's session handle does. The embedded interface is nil:
// a waiter that calls anything else fails the test by panicking.
type projectingConfigSession struct {
	client.SessionHandleBackend
	t         *testing.T
	sessionID string
	clear     bool
	// currentMode is the session mode the view reports; empty reports none.
	currentMode string
}

func (s *projectingConfigSession) CloneBox() client.SessionHandleBackend { return s }
func (s *projectingConfigSession) SessionID() string                     { return s.sessionID }
func (s *projectingConfigSession) IsStopped() bool                       { return false }
func (s *projectingConfigSession) View() client.ManagedSessionView {
	if s.currentMode == "" {
		return client.ManagedSessionView{}
	}
	// The relay fold holds the mode in Config; the legacy list repeats it.
	operational := core.RelayOperationalState{
		Config: map[string]string{"mode": s.currentMode},
		Modes:  &acpschema.SessionModeState{CurrentModeID: acpschema.SessionModeId(s.currentMode)},
	}
	return client.ManagedSessionView{Snapshot: &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(operational)}}
}

func (s *projectingConfigSession) EnqueueSync(context.Context) (client.PendingRelaySync, error) {
	return client.NewPendingRelaySync(func(context.Context) error { return nil }), nil
}

func (s *projectingConfigSession) ConfigResult(_ context.Context, commandID string) (*l10n.Message, bool, error) {
	return LoadConfigResult(s.sessionID, commandID)
}

func (s *projectingConfigSession) EnqueueSubmit(_ context.Context, commandID string, command core.RelayCommand) (client.PendingRelaySubmit, error) {
	remove := core.RelayCommand(core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: commandID})
	if s.clear {
		remove = core.RelayCommandClearQueuedPrompts{}
	}
	removed := []string{commandID}
	if s.clear {
		removed = append(removed, "queued-prompt")
	}
	prompt := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{}}
	schemaTestMust(s.t, eventsTestPageFor(s.t, DatabasePath(), s.sessionID, []core.RelayObservation{
		core.RelayObservationCommandQueued{CommandID: "queued-prompt", Command: prompt, CreatedAtMs: 1},
		core.RelayObservationCommandQueued{CommandID: commandID, Command: command, CreatedAtMs: 2},
		core.RelayObservationCommandQueued{CommandID: "remove-" + commandID, Command: remove, CreatedAtMs: 3},
		core.RelayObservationCommandCompleted{
			CommandID: "remove-" + commandID,
			Outcome:   core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: removed},
		},
	}, false))
	return client.NewPendingRelaySubmit(func(context.Context) (uint64, error) { return 1, nil }), nil
}

// A configuration command removed from the queue is answered with a
// rejection, so SetConfig and plan controls return at once instead of polling
// to their 60 second deadline (#3095).
func TestRemovedQueuedConfigurationChangesAnswerTheirWaiters(t *testing.T) {
	const child = "MJ_TEST_REMOVED_QUEUED_CONFIGURATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestRemovedQueuedConfigurationChangesAnswerTheirWaiters")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()

	type waiter struct {
		wait func(context.Context, client.SessionHandle, string) error
		// currentMode is the session mode before the command is submitted.
		currentMode string
	}
	setPlanMode := func(ctx context.Context, handle client.SessionHandle, id string) error {
		return handle.ApplyPlanControl(ctx, id, core.PlanControlSetSessionMode{ModeID: "plan"})
	}
	waiters := map[string]waiter{
		"SetConfigWithID": {wait: func(ctx context.Context, handle client.SessionHandle, id string) error {
			_, err := handle.SetConfigWithID(ctx, id, "model", "gpt-9")
			return err
		}},
		"RestoreExecutionMode": {wait: func(ctx context.Context, handle client.SessionHandle, id string) error {
			return handle.ApplyPlanControl(ctx, id, core.PlanControlRestoreExecutionMode{})
		}},
		"SetSessionMode": {wait: setPlanMode},
		// The session already shows the requested mode, but this command
		// never applied: its own result decides, not the current mode.
		"SetSessionModeAlreadyCurrent": {wait: setPlanMode, currentMode: "plan"},
	}
	for name, w := range waiters {
		for _, clear := range []bool{false, true} {
			removal := map[bool]string{false: "RemoveQueuedPrompt", true: "ClearQueuedPrompts"}[clear]
			sessionID := fmt.Sprintf("%s-%s", name, removal)
			t.Run(sessionID, func(t *testing.T) {
				record := session(sessionID, "project")
				if err := SaveSession(&record); err != nil {
					t.Fatal(err)
				}
				handle := client.NewSessionHandle(&projectingConfigSession{t: t, sessionID: sessionID, clear: clear, currentMode: w.currentMode})
				// The unfixed waiter polls to its own 60 second deadline.
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				err := w.wait(ctx, handle, "config-"+sessionID)
				if err != nil && l10n.For("fr").Reason(err) == err.Error() {
					t.Errorf("untranslated rejection: %v", err)
				}
				if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "was removed") {
					t.Fatalf("waiter returned %v, want the removal rejection", err)
				}
			})
		}
	}
}

func TestConfigResultReadsLegacyAndMismatchedRejections(t *testing.T) {
	const child = "MJ_TEST_LEGACY_CONFIG_RESULT"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestConfigResultReadsLegacyAndMismatchedRejections")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("legacy", "project")
	schemaTestMust(t, SaveSession(&record))
	for _, frame := range []string{
		`{"command_id":"old","command":"set_config","message":"raw English"}`,
		`{"command_id":"stale","command":"set_config","message":"raw English","words":{"format":"the queued configuration change was removed"}}`,
	} {
		var rejection core.RelayObservationCommandRejected
		schemaTestMust(t, json.Unmarshal([]byte(frame), &rejection))
		schemaTestMust(t, eventsTestPageFor(t, DatabasePath(), record.ID, []core.RelayObservation{rejection}, false))
		words, done, err := LoadConfigResult(record.ID, rejection.CommandID)
		if err != nil || !done || words == nil || words.In(l10n.For("fr")) != "raw English" {
			t.Fatalf("%s: %v %v %v", frame, words, done, err)
		}
	}
}
