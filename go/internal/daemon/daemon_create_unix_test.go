//go:build unix

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestCreateSucceedsWhenTheReloadAfterRegistrationFails(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::reload_after_registration") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("reload after registration")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	// Registration and the create lifecycle load the controller directly, so
	// only the runtime's reload reaches this loader.
	state.controllerLoader = failingControllerLoader

	// Hold publication until the loader is healthy again so the lifecycle
	// can run its own reload during cleanup.
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	defer func() {
		failControllerReload.Store(false)
		control.RequestCancel("the registration is recorded")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Error(err)
		}
	}()
	failControllerReload.Store(true)
	managed := false
	registered, _, _, err := state.StartCreateSessionControlled(t.Context(), client.CreateSessionRequest{
		WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
		TargetTemplateID: "localhost", CreateManagedWorktree: &managed, Title: "reload after registration",
		Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
	}, control, publication, nil, false, core.ContainerSizeOverride{}, false)
	if err != nil {
		t.Fatalf("create after a failed reload = %v, want the registered session", err)
	}
	if stored, err := store.LoadSessionRecord(registered.Session.ID); err != nil || stored == nil {
		t.Fatalf("the registered session %q is not stored: %v", registered.Session.ID, err)
	}
}

// localCreateFixture is a runtime over an isolated store and the request that
// creates a session on its local target. The runtime's queues and lifecycles
// are joined when the test ends, whether or not it passed.
func localCreateFixture(t *testing.T, name string) (*RuntimeState, client.CreateSessionRequest) {
	t.Helper()
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace(name)
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), daemonTestWait)
		defer cancel()
		state.stopStartupQueues()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Error(err)
		}
		if err := state.cancelAndJoinStartupPrompts(ctx); err != nil {
			t.Error(err)
		}
	})
	managed := false
	return state, client.CreateSessionRequest{
		WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
		TargetTemplateID: "localhost", CreateManagedWorktree: &managed, Title: name,
		Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
	}
}

// keyedCreate is the receipt and first prompt an API create with a command ID
// registers with the session.
func keyedCreate(name string) (*createPlacement, store.CreateCommand, []store.StartupStepEntry) {
	id := strings.ReplaceAll(name, " ", "-")
	group, prompt := "api-startup-"+id, "read the brief"
	command := store.CreateCommand{ID: "job-" + id, Digest: "digest"}
	return &createPlacement{createCommand: &command, startupGroup: &group}, command,
		store.APIFollowupSteps(group, store.StartFollowup{Prompt: &prompt})
}

// The startup steps of the session, when it has exactly one.
func onlyStartupPhase(t *testing.T, sessionID string) string {
	t.Helper()
	steps, err := store.LoadLatestStartupGroup(sessionID)
	if err != nil || len(steps) != 1 {
		t.Fatalf("startup steps: %+v %v", steps, err)
	}
	return steps[0].Phase
}

// A registered create that no lifecycle admits ends in Error with its intent
// settled and its prompt failed; the receipt stays for replay. Shutdown leaves
// the create and its pending prompt for the next daemon instead.
func TestKeyedCreateRefusedAfterRegistration(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::refused_after_registration") {
		return
	}
	for _, shutdown := range []bool{false, true} {
		name := "cancelled"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			state, request := localCreateFixture(t, name)
			control := NewLifecycleControl()
			// The cancel lands after registration, before admission decides.
			lifecycleAdmissionPassStarted = func(string) {
				if shutdown {
					control.cancelForShutdown()
				} else {
					control.RequestCancel("test cancel before admission")
				}
			}
			t.Cleanup(func() { lifecycleAdmissionPassStarted = nil })
			placement, command, initial := keyedCreate(name)
			_, _, _, err := state.startCreateSessionInner(t.Context(), request, control, nil, createDefaultsHarness, false, placement, core.ContainerSizeOverride{}, false, initial...)
			if !errors.Is(err, core.ErrOperationCancelled) {
				t.Fatalf("create error = %v, want the admission cancellation", err)
			}
			receipt, err := store.LookupCreateCommand(command.ID)
			if err != nil || receipt == nil {
				t.Fatalf("receipt: %+v %v", receipt, err)
			}
			sessionID := receipt.SessionID
			record, err := store.LoadSessionRecord(sessionID)
			if err != nil || record == nil {
				t.Fatalf("record: %+v %v", record, err)
			}
			creating, err := store.HasSessionCreateIntent(sessionID)
			if err != nil {
				t.Fatal(err)
			}
			if shutdown {
				if record.State != core.SessionStateProvisioning || !creating || onlyStartupPhase(t, sessionID) != "pending" {
					t.Fatalf("shutdown must leave the create and its prompt: state %s, intent %v", record.State, creating)
				}
				queues := state.startupPrompts.Lock()
				running := len(queues.running)
				state.startupPrompts.Unlock()
				if running != 0 {
					t.Fatalf("shutdown started a startup queue: %d", running)
				}
				return
			}
			if record.State != core.SessionStateError || record.LastError == nil || creating {
				t.Fatalf("a refused create must end Error with its intent settled: state %s, intent %v", record.State, creating)
			}
			startupPollUntil(t, daemonTestWait, 10*time.Millisecond, "the queued prompt settles as failed", func() bool {
				steps, err := store.LoadLatestStartupGroup(sessionID)
				if err != nil {
					t.Fatal(err)
				}
				return len(steps) == 1 && steps[0].Phase == "failed"
			})
		})
	}
}

// An admitted create waits for the phone to publish its session. Shutdown
// during that wait keeps a keyed create, accepted at registration, for the
// next daemon; an unkeyed create, or one whose publication failed, ends in
// Error.
func TestCreateHeldForPublicationAcrossShutdown(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::held_for_publication") {
		return
	}
	for _, tc := range []struct {
		name             string
		keyed            bool
		publicationFails bool
	}{
		{name: "keyed shutdown", keyed: true},
		{name: "unkeyed shutdown"},
		{name: "keyed publication failure", keyed: true, publicationFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, request := localCreateFixture(t, tc.name)
			publisher, publication := async.NewOneshot[async.Result[struct{}]]()
			defer publisher.Drop()
			control := NewLifecycleControl()
			placement, command, initial := &createPlacement{}, store.CreateCommand{}, []store.StartupStepEntry(nil)
			if tc.keyed {
				placement, command, initial = keyedCreate(tc.name)
			}
			registered, _, _, err := state.startCreateSessionInner(t.Context(), request, control, publication, createDefaultsHarness, false, placement, core.ContainerSizeOverride{}, false, initial...)
			if err != nil {
				t.Fatalf("admitted create = %v", err)
			}
			sessionID := registered.Session.ID
			// Cancelling before foreground admission would skip the
			// publication wait and exercise a different shutdown path.
			pollDaemonTest(t, daemonTestWait, "the create to take its session", func() bool {
				return len(state.sessionGate().ForegroundReservationLabels(sessionID)) > 0
			})
			if tc.publicationFails {
				// The phone loop cancels for the failure, then reports it.
				cause := "another operation is already running for the new session"
				control.RequestCancelForFailure(cause)
				publisher.Send(async.Result[struct{}]{Err: errors.New(cause)})
			} else {
				// Production shutdown order: queues first, then lifecycles.
				state.stopStartupQueues()
				ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
				defer cancel()
				if err := state.cancelAndWaitLifecycles(ctx); err != nil {
					t.Fatal(err)
				}
			}
			creating := func() bool {
				held, err := store.HasSessionCreateIntent(sessionID)
				if err != nil {
					t.Fatal(err)
				}
				return held
			}
			if tc.keyed && !tc.publicationFails {
				record, err := store.LoadSessionRecord(sessionID)
				if err != nil || record == nil || !store.HoldsCreateIntent(record.State) || !creating() || onlyStartupPhase(t, sessionID) != "pending" {
					t.Fatalf("shutdown must leave the create and its prompt: %+v %v", record, err)
				}
				if receipt, err := store.LookupCreateCommand(command.ID); err != nil || receipt == nil || receipt.SessionID != sessionID {
					t.Fatalf("the replay must find the session: %+v %v", receipt, err)
				}
				return
			}
			startupPollUntil(t, daemonTestWait, 10*time.Millisecond, "the create ends in Error", func() bool {
				record, err := store.LoadSessionRecord(sessionID)
				if err != nil || record == nil {
					t.Fatalf("record: %+v %v", record, err)
				}
				return record.State == core.SessionStateError && !creating()
			})
		})
	}
}

// Hold a prepared launch just before registration.
func TestCancelledCreateCommandLeavesNothingBehind(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::cancelled_command") {
		return
	}
	state, request := localCreateFixture(t, "cancelled command")
	placement, command, initial := keyedCreate("cancelled-command")
	const hook = "fresh_create_after_capacity"
	hooks := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", hooks)
	created := make(chan error, 1)
	go func() {
		_, _, _, err := state.startCreateSessionInner(t.Context(), request, NewLifecycleControl(), nil, createDefaultsHarness, false, placement, core.ContainerSizeOverride{}, false, initial...)
		created <- err
	}()
	finish := sync.OnceFunc(func() {
		if err := os.WriteFile(filepath.Join(hooks, hook+".continue"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := waitForResult(t, created, "held create"); !errors.Is(err, store.ErrCreateCommandTaken) {
			t.Errorf("create with a cancelled creation ID = %v, want %v", err, store.ErrCreateCommandTaken)
		}
	})
	t.Cleanup(finish)
	pollDaemonTest(t, daemonTestWait, "launch held before registration", func() bool {
		_, err := os.Stat(filepath.Join(hooks, hook+".reached"))
		return err == nil
	})
	if _, err := store.CancelCreateCommand(command.ID); err != nil {
		t.Fatal(err)
	}
	finish()
	receipt, err := store.LookupCreateCommand(command.ID)
	if err != nil || receipt == nil || receipt.Status != store.CreateStatusCancelled {
		t.Fatalf("receipt: %+v %v, want cancelled", receipt, err)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	intents, intentErr := store.LoadSessionCreateIntents()
	steps, stepErr := store.LoadStartupDeliveries()
	if intentErr != nil || stepErr != nil {
		t.Fatalf("durable rows: %v %v", intentErr, stepErr)
	}
	if loaded.Sessions.Len() != 0 || len(intents) != 0 || len(steps) != 0 {
		t.Fatalf("left behind: %d sessions, %d intents, %d startup steps", loaded.Sessions.Len(), len(intents), len(steps))
	}
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("a cancelled create holds handoff admission: %v", labels)
	}
}
