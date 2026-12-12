package core

import "testing"

func TestAutoSuspendPredicatesAndMetadataOwnership(t *testing.T) {
	suspend, closeKind := CloseKindSuspend, CloseKindClose
	for _, tc := range []struct {
		state                       SessionState
		kind                        *CloseKind
		auto, suspended, suspending bool
	}{
		{SessionStateStopped, nil, true, false, false},
		{SessionStateStopped, &suspend, true, true, false},
		{SessionStateStopped, &closeKind, true, false, false},
		{SessionStateClosing, nil, true, false, true},
		{SessionStateDestroying, &closeKind, true, false, false},
		{SessionStateClosing, nil, false, false, false},
	} {
		r := &SessionRecord{State: tc.state}
		if IsAutoSuspendedChild(r, tc.kind, tc.auto) != tc.suspended || IsAutoSuspendingChild(r, tc.kind, tc.auto) != tc.suspending {
			t.Fatalf("unexpected predicate: %+v", tc)
		}
	}
	parked := "2026-12-12T01:02:03.123Z"
	source := SubagentRecord{ParkedAt: &parked, AutoSuspended: true}
	view := SubagentMetadataFrom(&source)
	*view.ParkedAt = "changed"
	view.AutoSuspended = false
	view.ApplyTo(&source)
	if *source.ParkedAt != parked || !source.AutoSuspended {
		t.Fatal("snapshot overwrote store-owned values")
	}
	if kind, permanent := RecoverySubagentCloseKind(nil, true, false, true); kind != suspend || permanent {
		t.Fatal("interrupted auto suspend recovered as permanent close")
	}
	if ChildLifeOfWithAutoSuspend(SessionStateStopped, false, false, true, nil) != ChildLifeOther {
		t.Fatal("nil close kind cannot prove auto suspension")
	}
	if ChildLifeOfWithAutoSuspend(SessionStateClosing, false, true, true, &closeKind) != ChildLifeClosing {
		t.Fatal("permanent close must win")
	}
}
