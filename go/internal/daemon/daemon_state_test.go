// Port of the inline test module `role_sync_tests` of
// mj-daemon/src/daemon/state.rs.

package daemon

import (
	"context"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func roleSyncTestOwner() *async.Mutex[runtimeStateOwner] {
	return async.NewMutex(newRuntimeStateOwner(
		controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
		func(string, l10n.Message) {},
	))
}

func roleSyncConfigured(model string) core.Config {
	config := core.DefaultConfig()
	config.Subagents.Primary = []core.SubagentChoice{{Model: model}}
	return config
}

// installRoleConfig is `owner.lock().install_config(config)`.
func installRoleConfig(owner *async.Mutex[runtimeStateOwner], config core.Config) *async.OneshotReceiver[async.Result[struct{}]] {
	held := owner.Lock()
	defer owner.Unlock()
	return held.installConfig(config)
}

func TestRoleSyncDrainsInOwnerInstallOrderAndAckIsDurable(t *testing.T) {
	// The role sync writes through the daemon's write lane, which a test
	// installs only alone in its process.
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
	ctx := context.Background()
	config := core.DefaultConfig()
	snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
	if _, err := store.SyncRoleAssignmentSnapshot(&snapshot, 0); err != nil {
		t.Fatal(err)
	}
	owner := roleSyncTestOwner()
	requests, task := spawnRoleSync(owner)
	owner.With(func(held *runtimeStateOwner) { held.setRoleSync(requests) })
	first := roleSyncConfigured("a")
	firstAck := installRoleConfig(owner, first)
	if firstAck == nil {
		t.Fatal("the first install queued no write")
	}
	second := first
	second.Subagents.Primary = []core.SubagentChoice{{Model: "b"}}
	secondAck := installRoleConfig(owner, second)
	if secondAck == nil {
		t.Fatal("the second install queued no write")
	}
	if installRoleConfig(owner, second) != nil {
		t.Fatal("an unchanged install queued a write")
	}
	var barrier *async.OneshotReceiver[async.Result[struct{}]]
	owner.With(func(held *runtimeStateOwner) { barrier = held.roleSyncBarrier() })
	if barrier == nil {
		t.Fatal("the barrier queued no write")
	}
	mustAck := func(ack *async.OneshotReceiver[async.Result[struct{}]]) {
		t.Helper()
		result, err := ack.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Err != nil {
			t.Fatal(result.Err)
		}
	}
	mustAck(firstAck)
	changes, err := store.LoadRoleAssignmentChanges(0, int64(^uint64(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) == 0 {
		t.Fatal("the first acknowledgement came before the write was durable")
	}
	mustAck(secondAck)
	mustAck(barrier)
	changes, err = store.LoadRoleAssignmentChanges(0, int64(^uint64(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	var summaries []string
	for _, change := range changes {
		summaries = append(summaries, change.Summary)
	}
	if want := []string{"Primary: off → a", "Primary: a → b"}; !slices.Equal(summaries, want) {
		t.Fatalf("summaries = %q, want %q", summaries, want)
	}
	third := second
	third.Subagents.Primary = []core.SubagentChoice{{Model: "c"}}
	pending := installRoleConfig(owner, third)
	owner.With(func(held *runtimeStateOwner) { held.closeRoleSync() })
	if _, err := task.Join(ctx); err != nil {
		t.Fatal(err)
	}
	mustAck(pending)
	changes, err = store.LoadRoleAssignmentChanges(0, int64(^uint64(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	if last := changes[len(changes)-1].Summary; last != "Primary: b → c" {
		t.Fatalf("last summary = %q", last)
	}
}

// A queued role-change write holds daemon admission until SQLite answers,
// so a handoff waits for the persistence it cannot redo. The upgrade gate
// is process-wide; only this test names the label.
func TestRoleSyncWriteHoldsDaemonAdmissionUntilPersisted(t *testing.T) {
	owner := roleSyncTestOwner()
	requests := async.NewUnbounded[roleSyncRequest]()
	owner.With(func(held *runtimeStateOwner) { held.setRoleSync(requests) })
	ack := installRoleConfig(owner, roleSyncConfigured("a"))
	if ack == nil {
		t.Fatal("the install queued no write")
	}
	request, ok := requests.Recv(context.Background())
	if !ok {
		t.Fatal("no request was queued")
	}
	if request.admission == nil {
		t.Fatal("a queued write must hold admission")
	}
	held := func() bool { return slices.Contains(core.UpgradeActiveLabels(), "role assignment sync") }
	if !held() {
		t.Fatal("the queued write is named while it is held")
	}
	// Rust drops the request: its admission and its acknowledgement go with it.
	request.admission.Release()
	request.ack.Drop()
	if held() {
		t.Fatal("the hold ends when the request is dropped")
	}
	if _, err := ack.Recv(context.Background()); err == nil {
		t.Fatal("a dropped request never acknowledges persistence")
	}
}

// A failed SQLite write answers `Err` on the ack and forgets the
// snapshot, so the next install of the same configuration retries the
// transition instead of believing it persisted.
func TestRoleSyncWriteFailureIsAcknowledgedAndRetried(t *testing.T) {
	ctx := context.Background()
	// With no write lane installed in this process, the write is refused.
	if store.DatabaseWriterInstalled() {
		t.Fatal("a database writer is installed")
	}
	owner := roleSyncTestOwner()
	requests, task := spawnRoleSync(owner)
	owner.With(func(held *runtimeStateOwner) { held.setRoleSync(requests) })
	config := roleSyncConfigured("a")
	ack := installRoleConfig(owner, config)
	if ack == nil {
		t.Fatal("the install queued no write")
	}
	outcome, err := ack.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Err == nil {
		t.Fatal("a failed write reports on the ack")
	}
	if installRoleConfig(owner, config) == nil {
		t.Fatal("the failed transition is retried by the next install")
	}
	owner.With(func(held *runtimeStateOwner) { held.closeRoleSync() })
	if _, err := task.Join(ctx); err != nil {
		t.Fatal(err)
	}
}
