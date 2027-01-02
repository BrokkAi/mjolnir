//go:build unix

package daemon

import (
	"context"
	"errors"
	"path/filepath"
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

// A create that registered but that no lifecycle admits must not stay
// Provisioning until the next daemon restart: it ends Error, its intent is
// settled, the receipt stays for replay, and the queued first prompt settles
// as failed. A refusal by daemon shutdown leaves the create for the next
// daemon instead.
func TestKeyedCreateRefusedAfterRegistration(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "cancelled"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			if !isolatedTestStore(t, "mj_daemon::daemon::create::refused_after_registration") {
				return
			}
			project := t.TempDir()
			config := core.DefaultConfig()
			config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
			config.Targets["localhost"] = core.TargetTemplateLocalBare{}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			workspace, err := store.CreateWorkspace("refused after registration")
			if err != nil {
				t.Fatal(err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
				t.Fatal("catalog already set")
			}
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
			group, prompt := "api-startup-refused", "read the brief"
			command := store.CreateCommand{ID: "refused-job", Digest: "digest"}
			managed := false
			_, _, _, err = state.startCreateSessionInner(t.Context(), client.CreateSessionRequest{
				WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
				TargetTemplateID: "localhost", CreateManagedWorktree: &managed, Title: "refused after registration",
				Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
			}, control, nil, createDefaultsHarness, false,
				&createPlacement{createCommand: &command, startupGroup: &group}, core.ContainerSizeOverride{}, false,
				store.APIFollowupSteps(group, store.StartFollowup{Prompt: &prompt})...)
			if !errors.Is(err, core.ErrOperationCancelled) {
				t.Fatalf("create error = %v, want the admission cancellation", err)
			}
			receipt, err := store.LookupCreateCommand(command.ID)
			if err != nil || receipt == nil {
				t.Fatalf("receipt after the refused admission: %+v %v", receipt, err)
			}
			sessionID := receipt.SessionID
			record, err := store.LoadSessionRecord(sessionID)
			if err != nil || record == nil {
				t.Fatalf("record after the refused admission: %+v %v", record, err)
			}
			creating, err := store.HasSessionCreateIntent(sessionID)
			if err != nil {
				t.Fatal(err)
			}
			if shutdown {
				if record.State != core.SessionStateProvisioning || !creating {
					t.Fatalf("shutdown must leave the create for the next daemon: state %s, intent %v", record.State, creating)
				}
				if steps, err := store.LoadLatestStartupGroup(sessionID); err != nil || len(steps) != 1 || steps[0].Phase != "pending" {
					t.Fatalf("shutdown must leave the prompt pending: %+v %v", steps, err)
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
				t.Fatalf("a refused create must end Error with its intent settled: state %s, intent %v, error %v", record.State, creating, record.LastError)
			}
			startupPollUntil(t, daemonTestWait, 10*time.Millisecond, "the queued prompt settles as failed", func() bool {
				steps, err := store.LoadLatestStartupGroup(sessionID)
				if err != nil {
					t.Fatal(err)
				}
				return len(steps) == 1 && steps[0].Phase == "failed"
			})
			if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
