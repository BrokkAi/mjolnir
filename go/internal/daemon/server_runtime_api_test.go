package daemon

import (
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"testing"
)

func TestIncludePendingFinishedSkipsStoreForLiveChildren(t *testing.T) {
	for _, children := range [][]activeChildSummary{nil, {{ChildSessionID: "live"}}} {
		got, err := includePendingFinished("unused", children, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(children) {
			t.Fatalf("got %v, want %v", got, children)
		}
	}
}

func TestScopedReportReconcileOnlyExaminesNamedChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, exports := parkedReportedChildren(t, "child-1", "child-2")
	if _, err := backend.reconcileChildrenScope(t.Context(), "parent-1", true, "child-1"); err != nil {
		t.Fatal(err)
	}
	if got := exports.loaded(); len(got) != 1 || got[0] != "child-1" {
		t.Fatalf("loaded %v", got)
	}
	if _, err := backend.reconcileChildren(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	got := exports.loaded()
	found := false
	for _, id := range got {
		if id == "child-2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("full reconcile did not load sibling: %v", got)
	}
}

func TestIncludePendingFinishedIncludesStoppedChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	var report core.SubagentFinishedReport
	if err := json.Unmarshal([]byte(`{"child_session_id":"child-1","task_name":"task","state":"completed","finished":true,"output":"done"}`), &report); err != nil {
		t.Fatal(err)
	}
	event := core.MailboxEvent{Key: "subagent-finished:child-1:1", Source: "mjolnir", Wake: true, Body: core.MailboxEventBodySubagentFinished{Report: &report}}
	encoded, err := core.SerdeJSON(&event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "parent-1", string(encoded), true, false); err != nil {
		t.Fatal(err)
	}
	got, err := includePendingFinished("parent-1", nil, []activeChildSummary{{ChildSessionID: "child-1", TaskName: "task"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ChildSessionID != "child-1" {
		t.Fatalf("got %v", got)
	}
}
