// Port of the inline test module `role_sync_tests` of
// mj-daemon/src/daemon/state.rs.

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func roleSyncTestOwner() *controller.Mutex[runtimeStateOwner] {
	return controller.NewMutex(newRuntimeStateOwner(
		controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
		func(string, string) {},
	))
}

func roleSyncConfigured(model string) core.Config {
	config := core.DefaultConfig()
	config.Subagents.Primary = []core.SubagentChoice{{Model: model}}
	return config
}

// installRoleConfig is `owner.lock().install_config(config)`.
func installRoleConfig(owner *controller.Mutex[runtimeStateOwner], config core.Config) *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]] {
	held := owner.Lock()
	defer owner.Unlock()
	return held.installConfig(config)
}

func TestRoleSyncDrainsInOwnerInstallOrderAndAckIsDurable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "roles.sqlite")
	config := core.DefaultConfig()
	snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
	if _, err := store.SyncRoleAssignmentSnapshotAt(path, &snapshot, 0); err != nil {
		t.Fatal(err)
	}
	owner := roleSyncTestOwner()
	requests, task := spawnRoleSync(path, owner)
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
	var barrier *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]]
	owner.With(func(held *runtimeStateOwner) { barrier = held.roleSyncBarrier() })
	if barrier == nil {
		t.Fatal("the barrier queued no write")
	}
	mustAck := func(ack *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]]) {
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
	changes, err := store.LoadRoleAssignmentChangesAt(path, 0, int64(^uint64(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) == 0 {
		t.Fatal("the first acknowledgement came before the write was durable")
	}
	mustAck(secondAck)
	mustAck(barrier)
	changes, err = store.LoadRoleAssignmentChangesAt(path, 0, int64(^uint64(0)>>1))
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
	changes, err = store.LoadRoleAssignmentChangesAt(path, 0, int64(^uint64(0)>>1))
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
	requests := core.NewUnbounded[roleSyncRequest]()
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
	dir := t.TempDir()
	// A regular file blocks directory creation, so opening the store fails.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o666); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "roles.sqlite")
	owner := roleSyncTestOwner()
	requests, task := spawnRoleSync(path, owner)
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
