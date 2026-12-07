// Port of the inline test module of mj-daemon/src/daemon/record_index.rs.

package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestTransitionsMoveMembershipAndDeletionRemovesEveryReference(t *testing.T) {
	before := core.NewStateState()
	record := ownerTestSession("session", "first", core.SessionStateRunning)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker"}
	before.Sessions.Insert(record.ID, record)
	indexes := recordIndexesBootstrap(&before)
	if !indexes.pollable.ContainsKey("session") {
		t.Fatal("a running local session with a target must be pollable")
	}
	held := indexes
	after := before
	changed := after.Sessions.GetMut("session")
	if changed == nil {
		t.Fatal("session must exist in the copied state")
	}
	changed.State = core.SessionStateParked
	changed.WorkspaceID = "second"
	indexes.apply(&before, &after)
	if indexes.pollable.ContainsKey("session") {
		t.Fatal("a parked session must leave the pollable index")
	}
	if !held.pollable.ContainsKey("session") {
		t.Fatal("a copy held before the change must keep its membership")
	}
	if indexes.workspaces.ContainsKey("first") {
		t.Fatal("the emptied workspace group must be removed")
	}
	second, ok := indexes.workspaces.Get("second")
	if !ok || !second.ContainsKey("session") {
		t.Fatalf("workspace second must hold the session, found group: %v", ok)
	}
	empty := core.NewStateState()
	indexes.apply(&after, &empty)
	if !indexes.active.IsEmpty() {
		t.Fatal("active must be empty after deletion")
	}
	if !indexes.running.IsEmpty() {
		t.Fatal("running must be empty after deletion")
	}
	if !indexes.workspaces.IsEmpty() {
		t.Fatal("workspaces must be empty after deletion")
	}
	if !indexes.profiles.IsEmpty() {
		t.Fatal("profiles must be empty after deletion")
	}
	if !indexes.targets.IsEmpty() {
		t.Fatal("targets must be empty after deletion")
	}
	if !indexes.bundles.IsEmpty() {
		t.Fatal("bundles must be empty after deletion")
	}
}
