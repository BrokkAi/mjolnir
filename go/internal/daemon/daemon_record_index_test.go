// Port of the inline test module of mj-daemon/src/daemon/record_index.rs.

package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestClosingMembershipTracksBootstrapAndTransitions(t *testing.T) {
	before := core.NewStateState()
	for _, entry := range []struct {
		id    string
		state core.SessionState
	}{
		{"closing", core.SessionStateClosing},
		{"destroying", core.SessionStateDestroying},
		{"running", core.SessionStateRunning},
	} {
		before.Sessions.Insert(entry.id, ownerTestSession(entry.id, "workspace", entry.state))
	}
	indexes := recordIndexesBootstrap(&before)
	members := func() []string { return slices.Sorted(indexes.closing.Keys()) }
	if got := members(); !slices.Equal(got, []string{"closing", "destroying"}) {
		t.Fatalf("closing = %v, want [closing destroying]", got)
	}
	after := core.NewStateState()
	for id, record := range before.Sessions.All() {
		after.Sessions.Insert(id, *record)
	}
	after.Sessions.GetMut("closing").State = core.SessionStateStopped
	after.Sessions.GetMut("destroying").State = core.SessionStateRunning
	after.Sessions.GetMut("running").State = core.SessionStateClosing
	after.Sessions.Insert("new", ownerTestSession("new", "workspace", core.SessionStateDestroying))
	indexes.apply(&before, &after)
	if got := members(); !slices.Equal(got, []string{"new", "running"}) {
		t.Fatalf("closing = %v, want [new running]", got)
	}
	empty := core.NewStateState()
	indexes.apply(&after, &empty)
	if !indexes.closing.IsEmpty() {
		t.Fatal("the closing index is not empty")
	}
}

func TestCleanupMembershipTracksStateAndTargetTransitions(t *testing.T) {
	before := core.NewStateState()
	cleanup := ownerTestSession("cleanup", "workspace", core.SessionStateStartupCleanup)
	retained := ownerTestSession("retained", "workspace", core.SessionStateStopped)
	retained.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker"}
	before.Sessions.Insert(cleanup.ID, cleanup)
	before.Sessions.Insert(retained.ID, retained)
	before.Sessions.Insert("stopped", ownerTestSession("stopped", "workspace", core.SessionStateStopped))
	indexes := recordIndexesBootstrap(&before)
	if got := slices.Collect(indexes.startupCleanup.Keys()); !slices.Equal(got, []string{"cleanup"}) {
		t.Fatalf("startup cleanup = %v", got)
	}
	if got := slices.Collect(indexes.retainedCleanup.Keys()); !slices.Equal(got, []string{"retained"}) {
		t.Fatalf("retained cleanup = %v", got)
	}
	after := before
	after.Sessions.GetMut("cleanup").State = core.SessionStateStopped
	after.Sessions.GetMut("retained").Target = nil
	stopped := after.Sessions.GetMut("stopped")
	stopped.Target = core.TargetLocatorLocalBare{WorkerRoot: "/other"}
	after.Sessions.Insert("new", ownerTestSession("new", "workspace", core.SessionStateStartupCleanup))
	indexes.apply(&before, &after)
	if got := slices.Collect(indexes.startupCleanup.Keys()); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("startup cleanup after changes = %v", got)
	}
	if got := slices.Collect(indexes.retainedCleanup.Keys()); !slices.Equal(got, []string{"stopped"}) {
		t.Fatalf("retained cleanup after changes = %v", got)
	}
	empty := core.NewStateState()
	indexes.apply(&after, &empty)
	if !indexes.startupCleanup.IsEmpty() || !indexes.retainedCleanup.IsEmpty() {
		t.Fatal("cleanup indexes must be empty after deletion")
	}
}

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

func TestReportParentsKeepsAutoSuspendedChildUntilPermanentClose(t *testing.T) {
	before := core.NewStateState()
	child := ownerTestSession("child", "workspace", core.SessionStateStopped)
	before.Sessions.Insert(child.ID, child)
	before.Subagents.Insert(child.ID, core.SubagentMetadata{
		ParentSessionID: "parent",
		AutoSuspended:   true,
	})
	before.CloseKinds.Insert(child.ID, core.CloseKindSuspend)

	indexes := recordIndexesBootstrap(&before)
	if !indexes.reportParents.ContainsKey("parent") {
		t.Fatal("bootstrap must keep parent reportable while its child is auto-suspended")
	}

	// Changing CloseKind alone (even if AutoSuspended has not cleared yet) drops
	// the parent once the child is no longer auto-suspended.
	afterKind := before
	afterKind.CloseKinds.Insert(child.ID, core.CloseKindClose)
	indexes.apply(&before, &afterKind)
	if indexes.reportParents.ContainsKey("parent") {
		t.Fatal("promoting close_kind to close must remove cleanly stopped child from reportParents")
	}

	// Restoring CloseKindSuspend re-adds the parent, then clearing AutoSuspended removes it again.
	restored := afterKind
	restored.CloseKinds.Insert(child.ID, core.CloseKindSuspend)
	indexes.apply(&afterKind, &restored)
	if !indexes.reportParents.ContainsKey("parent") {
		t.Fatal("restoring auto-suspended close_kind must re-add parent to reportParents")
	}
	cleared := restored
	cleared.Subagents.GetMut(child.ID).AutoSuspended = false
	indexes.apply(&restored, &cleared)
	if indexes.reportParents.ContainsKey("parent") {
		t.Fatal("clearing auto_suspended on a stopped child must remove parent from reportParents")
	}
}
