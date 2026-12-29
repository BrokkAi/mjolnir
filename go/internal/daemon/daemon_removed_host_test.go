package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The host name cannot resolve, so every command for it fails without a server.
const goneHostConfig = "[machines.gone]\nkind = \"ssh\"\nhost = \"gone.invalid\"\n"

func writeGoneHostConfig(t *testing.T, machines string) {
	t.Helper()
	resumeMust(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"+machines), 0o600))
}

func goneHostSession(t *testing.T, id string, state core.SessionState) core.SessionRecord {
	t.Helper()
	machine, err := core.NewMachineID("gone")
	resumeMust(t, err)
	session := runtimeTestSession(id, core.DefaultWorkspaceID, state)
	session.TargetTemplateID = "gone"
	session.MachineID = &machine
	session.Target = core.TargetLocatorSshPodman{Host: "gone.invalid", ContainerID: strings.Repeat("c", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.TargetRuntime = &core.TargetRuntimeSettings{Kind: "ssh-podman", Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "gone.invalid"}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	return session
}

// Hard-won: #2418: every hourly pass tried again to stop workers of closed children on hosts that were gone.
func TestArchiveSettlesClosedBorrowersOfAnUnreachableHost(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	writeGoneHostConfig(t, goneHostConfig)
	parent := goneHostSession(t, "11111111111111111111111111111111", core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	const closedID, leftoverID = "22222222222222222222222222222222", "33333333333333333333333333333333"
	for _, id := range []string{closedID, leftoverID} {
		child := parent
		child.ID = id
		target := parent.Target.(core.TargetLocatorSshPodman)
		target.BorrowedFrom = &parent.ID
		child.Target = target
		child.UpdatedAt = "2000-01-01T00:00:00Z"
		resumeRegisterSubagent(t, &child, runtimeTestSubagent(id, parent.ID), false)
		child.State = core.SessionStateStopped
		// A close that stopped the worker gave up the target. One whose
		// cleanup failed kept it.
		if id == closedID {
			child.Target = nil
		}
		resumeMust(t, store.SaveLifecycleSessionWithCloseKind(&child, core.CloseKindClose))
	}
	state := testRuntimeStateLoadingTheStore(t)

	archived, err := state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	if archived != 1 || resumeDurableRecord(t, closedID) != nil {
		t.Fatalf("archived %d sessions, want the closed borrower", archived)
	}
	leftover := resumeDurableRecord(t, leftoverID)
	if leftover == nil || leftover.State != core.SessionStateStopped || leftover.Target == nil || leftover.FailureKind() != core.SessionFailureDeferredCleanup {
		t.Fatalf("a worker that could not be stopped = %+v, want its cleanup deferred", leftover)
	}
	archived, err = state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	if again := resumeDurableRecord(t, leftoverID); archived != 0 || again == nil || again.UpdatedAt != leftover.UpdatedAt {
		t.Fatalf("the next pass tried the same host again: archived %d, record %+v", archived, again)
	}
}

// Hard-won: #2418: a failed child on a destroyed EC2 host had its worker stopped about 590 times in 7.5 hours.
func TestRemovedHostEndsFailedStartsThatAnOfflineHostKeepsRetrying(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	writeGoneHostConfig(t, goneHostConfig)
	parent := runtimeTestSession("parent-session", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	model := "requested-model"
	const failure = "the worker did not become ready"
	commands := map[string]string{}
	for id, sessionState := range map[string]core.SessionState{
		"told-child": core.SessionStateError, "untold-child": core.SessionStateError, "starting-child": core.SessionStateStartupCleanup,
	} {
		child := goneHostSession(t, id, core.SessionStateRunning)
		relation := runtimeTestSubagent(id, parent.ID)
		group := relation.StartupGroupID()
		first := store.APIFollowupSteps(group, store.StartFollowup{Model: &model})[0]
		commands[id] = first.CommandID
		resumeMust(t, store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{{
			SessionID: id, CommandID: first.CommandID, StepJSON: string(mustJSON(t, first.Step)), Phase: "pending", GroupID: &group,
		}}, nil, nil, true))
		child.State = sessionState
		child.SetLastFailure("", failure)
		resumeMust(t, store.SaveLifecycleSession(&child))
	}
	// Top-level sessions have no parent. One can still be resumed as it is.
	launch := goneHostSession(t, "launch-session", core.SessionStateStartupCleanup)
	resumeSaveSession(t, &launch)
	lead := goneHostSession(t, "lead-session", core.SessionStateError)
	lead.SetLastFailure("", failure)
	resumeSaveSession(t, &lead)

	manager := newTestRemoteManager(t)
	state := durableRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	backend := NewApiBackend(manager.control.Client(), state.SessionState, reconcileTestExports{delegationExports{state}})
	state.installReportBackend(&backend)
	finishes := func() map[string]int {
		t.Helper()
		entries, err := store.PendingMailboxEvents(100)
		resumeMust(t, err)
		counts := map[string]int{}
		for _, entry := range entries {
			for id := range commands {
				if strings.Contains(entry.EventJSON, `"child_session_id":"`+id+`"`) {
					counts[id]++
				}
			}
		}
		return counts
	}
	_, err := backend.reconcileExamined(t.Context(), parent.ID, []string{"told-child"})
	resumeMust(t, err)
	if got := finishes(); got["told-child"] != 1 || len(got) != 1 {
		t.Fatalf("finishes before the host was removed = %v", got)
	}

	// The configured host only stops answering. Its sessions keep their state
	// and each cause is reported once.
	resumeMust(t, state.restoreStartupDeliveries(t.Context()))
	cleanupPass := func() {
		t.Helper()
		state.resumeStartupCleanups(t.Context(), t.Context(), true)
		startupTestWaitUntil(t, 60*time.Second, "the startup cleanups to end", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				return owner.lifecycle["starting-child"] == nil && owner.lifecycle["launch-session"] == nil
			})
		})
	}
	cleanupPass()
	cleanupPass()
	for _, id := range []string{"told-child", "untold-child"} {
		startupTestWaitUntil(t, 60*time.Second, "the stop of "+id+" to be retried", func() bool {
			return startupLogLines(logs, "DEBUG", "command_id="+commands[id]+" ") >= 2*int(startupStepAttempts)
		})
		// The worker's death cannot be confirmed on an offline host, so the
		// last report says acceptance is unknown rather than blocked.
		for level, want := range map[string]int{"WARN": 2, "ERROR": 0} {
			if got := startupLogLines(logs, level, "command_id="+commands[id]+" "); got != want {
				t.Errorf("%d %s lines for the stop of %s, want %d", got, level, id, want)
			}
		}
		unknown := 0
		for line := range strings.Lines(logs.String()) {
			if strings.Contains(line, "level=WARN ") && strings.Contains(line, "command_id="+commands[id]+" ") && strings.Contains(line, "worker acceptance is still unknown") {
				unknown++
			}
		}
		if unknown != 1 {
			t.Errorf("%d WARN lines saying acceptance of %s is unknown, want 1", unknown, id)
		}
	}
	for _, id := range []string{"starting-child", "launch-session"} {
		pending := 0
		for line := range strings.Lines(logs.String()) {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "startup cleanup remains pending") && strings.Contains(line, "session_id="+id+" ") {
				pending++
			}
		}
		if pending != 1 {
			t.Errorf("%d warnings for two failed cleanups of %s, want 1", pending, id)
		}
	}
	if strings.Contains(logs.String(), "lifecycle operation failed") {
		t.Errorf("a retry was reported as a failed operation:\n%s", logs.String())
	}
	if got := state.removedHostObservations(); len(got) != 0 {
		t.Fatalf("an offline host was taken for a removed one: %v", got)
	}
	for id, want := range map[string]core.SessionState{
		"told-child": core.SessionStateError, "untold-child": core.SessionStateError, "lead-session": core.SessionStateError,
		"starting-child": core.SessionStateStartupCleanup, "launch-session": core.SessionStateStartupCleanup,
	} {
		if got := resumeDurableRecord(t, id).State; got != want {
			t.Errorf("%s = %s on an offline host, want %s", id, got, want)
		}
	}

	writeGoneHostConfig(t, "")
	resumeMust(t, state.ReloadController(t.Context()))
	inflight := removedHostRefreshes{}
	startupTestWaitUntil(t, 60*time.Second, "the watcher to retire every session it owns", func() bool {
		tasks := async.NewJoinSet[string]()
		enqueueRemovedHosts(state, tasks, inflight)
		for result, ok := tasks.JoinNext(t.Context()); ok; result, ok = tasks.JoinNext(t.Context()) {
			resumeMust(t, result.Err)
		}
		clear(inflight)
		return len(state.removedHostObservations()) == 0 && resumeDurableRecord(t, "told-child").State == core.SessionStateLost &&
			resumeDurableRecord(t, "untold-child").State == core.SessionStateLost
	})
	for _, id := range []string{"told-child", "untold-child", "starting-child", "launch-session"} {
		saved := resumeDurableRecord(t, id)
		if saved.State != core.SessionStateLost || saved.Target == nil || saved.FailureKind() != core.SessionFailureHostRemoved {
			t.Errorf("%s on a removed host = %+v", id, saved)
		}
		if id != "launch-session" && !strings.HasPrefix(*saved.LastError, failure) {
			t.Errorf("%s lost the cause of its failure: %q", id, *saved.LastError)
		}
	}
	if saved := resumeDurableRecord(t, "lead-session"); saved.State != core.SessionStateError || *saved.LastError != failure {
		t.Errorf("the top-level failure was rewritten: %+v", saved)
	}
	startupTestWaitUntil(t, 60*time.Second, "every startup queue to end", func() bool {
		for _, command := range commands {
			if step, err := store.LoadStartupDelivery(command); err != nil || step == nil || step.Phase != "failed" {
				return false
			}
		}
		return true
	})
	startupTestCancelAndJoin(t, state)
	_, err = backend.reconcileExamined(t.Context(), parent.ID, []string{"told-child", "untold-child", "starting-child"})
	resumeMust(t, err)
	if got := finishes(); got["told-child"] != 1 || got["untold-child"] != 1 || got["starting-child"] != 1 {
		t.Errorf("finishes told to the parent = %v, want one for each child", got)
	}
}
