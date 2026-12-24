package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// uploadingWakeTarget also takes the project-memory files a wake uploads.
type uploadingWakeTarget struct{ *wakeTarget }

func (w uploadingWakeTarget) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "publish-launch") {
		return w.wakeTarget.ExecuteWithStdin(command, input)
	}
	_, err := io.Copy(io.Discard, input)
	return core.CommandOutput{}, err
}

func (w uploadingWakeTarget) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return w.ExecuteWithStdin(command, input)
}

// A wake that cannot use one of the store's tables says that this daemon's
// store failed, whichever table it is.
func TestAWakeReportsEveryUnreadableTableAsAStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.NoProjectMemory = false
	requireNoError(t, store.SaveSession(session))
	met, err := store.MeetMissingTables(func() (bool, error) {
		target := newWakeTarget(t)
		target.deadBeforeStart.Store(true)
		target.failedBootJournal = &failedBootJournal{path: filepath.Join(t.TempDir(), core.RelayStateFile), marker: failedBootMarkerAbsent}
		executor := uploadingWakeTarget{target}
		admission := store.SessionAdmission(core.LatchRelaySession)
		defer admission.Release()
		err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, t.Context(), executor))
		started := err != nil && strings.Contains(err.Error(), "simulated destination harness startup failure")
		return started && !store.IsLocalFailure(err), err
	})
	requireNoError(t, err)
	for _, table := range []string{"worker_restart_intents", "environment_workers", "session_memory_keys", "session_restart_intents", "sessions"} {
		if !slices.Contains(met, table) {
			t.Errorf("the wake did not need %s", table)
		}
	}
}

// A wake whose worker did not run is undone. When the store stopped the wake,
// it can be tried again and the session records no error, unless the worker
// left a failure of its own or what it left cannot be read.
func TestAnUndoneWakeKeepsItsStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	unreadable := fmt.Errorf("observe the worker: %w", &store.LocalFailure{Cause: errors.New("disk I/O error")})
	for _, wake := range []struct {
		name    string
		failure error
		exit    string
		want    string
		local   bool
	}{
		{"the store failed", unreadable, `{"launch_id":"an-earlier-launch","reason":"startup failed"}`, unreadable.Error(), true},
		{"the store and the worker failed", unreadable, `{"launch_id":"this-launch","reason":"startup failed"}`, "the worker exited: startup failed", false},
		{"the store failed and the exit record is unreadable", unreadable, `{"launch_id":`, unreadable.Error(), false},
		{"the connection failed", errors.New("connection failed"), `{"launch_id":"an-earlier-launch","reason":"startup failed"}`, "connection failed", false},
	} {
		t.Run(wake.name, func(t *testing.T) {
			owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "undone wake")
			requireNoError(t, err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(context.Background())
			target := controller.State.Sessions.Index(core.LatchRelaySession).Target
			requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
			exit := strings.ReplaceAll(wake.exit, "this-launch", owner.OperationID())
			requireNoError(t, os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte(exit), 0o600))
			pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
			record, err := json.Marshal(pending)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), record, 0o600))
			executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
			executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })
			outcome, err := controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, wake.failure, executor, &backend, root)
			if outcome != failedWakeSettled || err == nil || err.Error() != wake.want {
				t.Fatalf("settled = %v, %v, want the wake undone with %q", outcome, err, wake.want)
			}
			if local := store.IsLocalFailure(err); local != wake.local {
				t.Errorf("local store failure = %v, want %v", local, wake.local)
			}
			undone, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
			requireNoError(t, err)
			if undone.State != core.SessionStateParked || (undone.LastError == nil) != wake.local || undone.LastError != nil && *undone.LastError != wake.want {
				t.Errorf("the undone wake left state %v and error %v", undone.State, undone.LastError)
			}
		})
	}
}

// OpenCode's logins are in a database of its own. A wake that cannot read that
// one fails; waiting for this daemon's store would not help.
func TestAnUnreadableOpenCodeDatabaseIsNoStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	home := filepath.Join(root, "opencode")
	data, _ := core.HarnessKindOpenCode.NestedDataDir(home)
	requireNoError(t, os.MkdirAll(data, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(data, "opencode.db"), []byte(strings.Repeat("this is no database ", 100)), 0o600))
	controller.Config.Profiles["opencode"] = core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.LastProfile, session.HarnessKind = "opencode", core.HarnessKindOpenCode
	requireNoError(t, store.SaveSession(session))
	executor := newWakeTarget(t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, t.Context(), executor))
	if err == nil || !strings.Contains(err.Error(), "read OpenCode logins") || store.IsLocalFailure(err) {
		t.Fatalf("wake = %v; local store failure = %v, want OpenCode's own failure", err, store.IsLocalFailure(err))
	}
}
