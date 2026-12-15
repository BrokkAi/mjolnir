package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func testRuntimeStateFollowingStore(t *testing.T) *RuntimeState {
	t.Helper()
	state := testRuntimeStateLoadingTheStore(t)
	followActiveTestStore(t, state)
	return state
}

func followActiveTestStore(t *testing.T, state *RuntimeState) {
	t.Helper()
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
}

func TestActiveRecordsFollowSessionTransitions(t *testing.T) {
	state := core.NewStateState()
	for _, entry := range []struct {
		id    string
		state core.SessionState
	}{
		{"cleanup", core.SessionStateStartupCleanup},
		{"parked", core.SessionStateParked},
		{"stopped", core.SessionStateStopped},
	} {
		state.Sessions.Insert(entry.id, ownerTestSession(entry.id, "workspace", entry.state))
	}
	owner := runtimeStateOwner{controllerField: controller.Controller{State: state}, indexes: recordIndexesBootstrap(&state)}
	ids := func() []string {
		var result []string
		for record := range owner.activeRecords() {
			result = append(result, record.ID)
		}
		slices.Sort(result)
		return result
	}
	if got := ids(); !slices.Equal(got, []string{"cleanup", "parked"}) {
		t.Fatalf("active records = %v", got)
	}
	frozen := owner.activeRecords()
	before := owner.controllerField.State
	owner.controllerField.State.Sessions.GetMut("cleanup").State = core.SessionStateStopped
	owner.controllerField.State.Sessions.GetMut("stopped").State = core.SessionStateDisconnected
	owner.indexes.apply(&before, &owner.controllerField.State)
	if got := ids(); !slices.Equal(got, []string{"parked", "stopped"}) {
		t.Fatalf("active records after transitions = %v", got)
	}
	var earlier []string
	for record := range frozen {
		earlier = append(earlier, record.ID+":"+record.State.AsStr())
	}
	slices.Sort(earlier)
	want := []string{"cleanup:" + core.SessionStateStartupCleanup.AsStr(), "parked:" + core.SessionStateParked.AsStr()}
	if !slices.Equal(earlier, want) {
		t.Fatalf("captured active records after transitions = %v, want %v", earlier, want)
	}
}

func TestActiveStateFollowsCommittedTransitions(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("active-snapshot", core.DefaultWorkspaceID, core.SessionStateParked)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateFollowingStore(t)
	before, err := runtime.indexedState()
	if err != nil {
		t.Fatal(err)
	}
	record.State = core.SessionStateStopped
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	after, err := runtime.indexedState()
	if err != nil {
		t.Fatal(err)
	}
	if got := before.state.Sessions.Index(record.ID).State; got != core.SessionStateParked {
		t.Fatalf("captured state = %v", got)
	}
	if got := after.state.Sessions.Index(record.ID).State; got != core.SessionStateStopped {
		t.Fatalf("current state = %v", got)
	}
	var ids []string
	for held := range before.records(before.indexes.active) {
		ids = append(ids, held.ID)
	}
	if !slices.Contains(ids, record.ID) {
		t.Fatalf("captured active records = %v", ids)
	}
	for held := range after.records(after.indexes.active) {
		if held.ID == record.ID {
			t.Fatal("stopped session remains in current active records")
		}
	}
}
