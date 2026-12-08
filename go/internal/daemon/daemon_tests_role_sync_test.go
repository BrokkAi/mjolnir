// Port of mj-daemon/src/daemon/tests.rs, lines 8296-8397 (dmn-t): the role
// assignment sync reload and the report parent candidates.

package daemon

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// daemonTestWait bounds every wait of these tests, so a daemon that never
// answers fails the test instead of hanging it. It is not a production
// timeout.
const daemonTestWait = 60 * time.Second

// Hard-won: review-group-3e97d4ef: dashboard history failures falsely failed lifecycle reloads.
func TestRoleSyncReloadSucceedsOnFailedOrDroppedAck(t *testing.T) {
	const child = "MJ_TEST_ROLE_SYNC_RELOAD_FAILURE"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "role-sync-reload").
			IsolatedStore(t.TempDir()))
		return
	}
	state := testRuntimeStateLoadingTheStore(t)
	requests := core.NewUnbounded[roleSyncRequest]()
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.setRoleSync(requests)
		return struct{}{}
	})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	task := core.Spawn(func() struct{} {
		first, ok := requests.Recv(ctx)
		if !ok {
			t.Error("the first reload queued no role sync request")
			return struct{}{}
		}
		// Rust's request lives to the end of the task; its admission goes
		// with it.
		defer first.admission.Release()
		if first.ack == nil {
			t.Error("the first request carries no acknowledgement")
			return struct{}{}
		}
		if !first.ack.Send(sessionruntime.Result[struct{}]{Err: errors.New("write failed")}) {
			t.Error("the reload dropped its acknowledgement before the failure arrived")
		}
		second, ok := requests.Recv(ctx)
		if !ok {
			t.Error("the second reload queued no role sync request")
			return struct{}{}
		}
		defer second.admission.Release()
		second.ack.Drop()
		return struct{}{}
	})
	if err := state.ReloadController(ctx); err != nil {
		t.Fatalf("a failed role sync write must not fail the reload: %v", err)
	}
	if err := state.ReloadController(ctx); err != nil {
		t.Fatalf("a dropped role sync acknowledgement must not fail the reload: %v", err)
	}
	if _, err := task.Join(ctx); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 1d746fab4: each sweep rebuilt reports for every historical parent.
func TestReportCandidatesFollowCommittedChildLifecycleWithoutLosingFailedResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	const child = "MJ_TEST_REPORT_PARENT_MEMBERSHIP"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "report-parent-membership").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	parent := store.CheckpointTestSession("report-parent")
	parent.State = core.SessionStateRunning
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	member := store.CheckpointTestSession("report-child")
	member.State = core.SessionStateStopped
	member.LastError = nil
	relation := runtimeTestSubagent(member.ID, parent.ID)
	if err := store.SaveSubagentSession(&member, &relation); err != nil {
		t.Fatal(err)
	}
	parent.State = core.SessionStateStopped
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	if parents := state.subagentReportParentIDs(); len(parents) != 0 {
		t.Fatalf("a stopped child of a stopped parent has no report to deliver: %q", parents)
	}
	save := func() {
		t.Helper()
		if err := store.SaveSession(&member); err != nil {
			t.Fatal(err)
		}
	}
	for _, lifecycle := range []core.SessionState{
		core.SessionStateRunning,
		core.SessionStateParked,
		core.SessionStateLost,
		core.SessionStateError,
	} {
		member.State = lifecycle
		save()
		if got := state.subagentReportParentIDs(); !slices.Equal(got, []string{parent.ID}) {
			t.Fatalf("a stopped parent must still get its child's report (child %v): %q", lifecycle, got)
		}
	}
	member.State = core.SessionStateStopped
	resumeFailed := "resume failed"
	member.LastError = &resumeFailed
	save()
	if got := state.subagentReportParentIDs(); !slices.Equal(got, []string{parent.ID}) {
		t.Fatalf("a failed resume keeps its parent as a candidate: %q", got)
	}
	member.LastError = nil
	save()
	if parents := state.subagentReportParentIDs(); len(parents) != 0 {
		t.Fatalf("a settled stopped child has no report to deliver: %q", parents)
	}
	member.State = core.SessionStateProvisioning
	save()
	if got := state.subagentReportParentIDs(); !slices.Equal(got, []string{parent.ID}) {
		t.Fatalf("a provisioning child makes its parent a candidate: %q", got)
	}
}
