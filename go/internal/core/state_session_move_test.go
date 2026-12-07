// Port of the in_place_state_tests of mj-core/src/state/session_move.rs.

package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func inPlaceStateWire(store *string, held []string, harnessRestarted, destinationCommitted bool) string {
	storeJSON := "null"
	if store != nil {
		storeJSON = fmt.Sprintf("%q", *store)
	}
	quoted := make([]string, 0, len(held))
	for _, id := range held {
		quoted = append(quoted, fmt.Sprintf("%q", id))
	}
	return fmt.Sprintf(`{"operation_id":"op","selection":{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"capturing","queue_admission_started":false,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true,"in_place_expected_store_id":%s,"in_place_held_command_ids":[%s],"in_place_harness_restarted":%t,"in_place_destination_committed":%t}`,
		storeJSON, strings.Join(quoted, ","), harnessRestarted, destinationCommitted)
}

func inPlaceStateDecode(t *testing.T, text string) MoveOperation {
	t.Helper()
	var operation MoveOperation
	if err := json.Unmarshal([]byte(text), &operation); err != nil {
		t.Fatal(err)
	}
	return operation
}

func TestWireRoundTripsEveryState(t *testing.T) {
	store := "store"
	for _, entry := range []struct {
		state     InPlaceMoveState
		store     *string
		held      []string
		restarted bool
		committed bool
	}{
		{InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}, nil, []string{}, false, false},
		{InPlaceMoveState{Kind: InPlaceMoveStateHoldingDispatch, ExpectedStoreID: "store", HeldCommandIDsList: []string{"held"}}, &store, []string{"held"}, false, false},
		{InPlaceMoveState{Kind: InPlaceMoveStateDestinationCommitted, ExpectedStoreID: "store", HeldCommandIDsList: []string{"held"}}, &store, []string{"held"}, false, true},
		{InPlaceMoveState{Kind: InPlaceMoveStateHandoffComplete, ExpectedStoreID: "store", HeldCommandIDsList: []string{"held"}}, &store, []string{"held"}, true, false},
		{InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}, nil, []string{}, true, false},
	} {
		operation := inPlaceStateDecode(t, inPlaceStateWire(entry.store, entry.held, entry.restarted, entry.committed))
		if !ValueEqual(operation.InPlaceState, entry.state) {
			t.Fatalf("%+v != %+v", operation.InPlaceState, entry.state)
		}
		encodedBytes, err := json.Marshal(&operation)
		if err != nil {
			t.Fatal(err)
		}
		var encoded map[string]any
		if err := json.Unmarshal(encodedBytes, &encoded); err != nil {
			t.Fatal(err)
		}
		storeValue, isString := encoded["in_place_expected_store_id"].(string)
		if (entry.store == nil) == isString || (entry.store != nil && storeValue != *entry.store) {
			t.Fatalf("%+v: in_place_expected_store_id = %v", entry.state, encoded["in_place_expected_store_id"])
		}
		heldValue, _ := encoded["in_place_held_command_ids"].([]any)
		if len(heldValue) != len(entry.held) {
			t.Fatalf("%+v: in_place_held_command_ids = %v", entry.state, encoded["in_place_held_command_ids"])
		}
		if restarted, ok := encoded["in_place_harness_restarted"].(bool); !ok || restarted != entry.restarted {
			t.Fatalf("%+v: in_place_harness_restarted = %v", entry.state, encoded["in_place_harness_restarted"])
		}
		committed, present := encoded["in_place_destination_committed"]
		if entry.committed {
			if committed != true {
				t.Fatalf("%+v: in_place_destination_committed = %v", entry.state, committed)
			}
		} else if present {
			t.Fatalf("%+v: in_place_destination_committed = %v", entry.state, committed)
		}
		reparsed := inPlaceStateDecode(t, string(encodedBytes))
		if !ValueEqual(reparsed, operation) {
			t.Fatalf("reparsed %+v != %+v", reparsed, operation)
		}
	}
}

func TestWireRejectsCommittedWithoutAStore(t *testing.T) {
	var operation MoveOperation
	err := json.Unmarshal([]byte(inPlaceStateWire(nil, nil, false, true)), &operation)
	if err == nil || !strings.Contains(err.Error(), "in_place_destination_committed requires in_place_expected_store_id") {
		t.Fatalf("%v", err)
	}
}

// serde reads in_place_held_command_ids, in_place_harness_restarted and
// in_place_destination_committed as Vec and bool members with a default, so a
// present null is refused while an absent member is not.
func TestWireRefusesNullForTheDefaultedInPlaceMembers(t *testing.T) {
	for _, entry := range []struct{ member, wire, expected string }{
		{"in_place_held_command_ids", `"in_place_held_command_ids":[]`, "a sequence"},
		{"in_place_harness_restarted", `"in_place_harness_restarted":false`, "a boolean"},
		{"in_place_destination_committed", `"in_place_destination_committed":false`, "a boolean"},
	} {
		wire := inPlaceStateWire(nil, nil, false, false)
		if !strings.Contains(wire, entry.wire) {
			t.Fatalf("%s: fixture lacks %s", entry.member, entry.wire)
		}
		var operation MoveOperation
		err := json.Unmarshal([]byte(strings.Replace(wire, entry.wire, fmt.Sprintf(`"%s":null`, entry.member), 1)), &operation)
		if err == nil || !strings.Contains(err.Error(), "invalid type: null, expected "+entry.expected) {
			t.Fatalf("%s: %v", entry.member, err)
		}
		absent := strings.Replace(wire, ","+entry.wire, "", 1)
		absent = strings.Replace(absent, entry.wire+",", "", 1)
		if err := json.Unmarshal([]byte(absent), &operation); err != nil {
			t.Fatalf("%s absent: %v", entry.member, err)
		}
	}
}

func TestStoredMoveOperationStillFallsBackToLegacyHandoffRows(t *testing.T) {
	legacy := `{"operation_id":"op","source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"queue":"start","phase":"failed","created_at":"now","updated_at":"now","handoff":null}`
	stored, err := DecodeStoredMoveOperationJSON(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Legacy == nil {
		t.Fatal("legacy handoff row decoded as current")
	}
	if stored.Legacy.OperationID != "op" {
		t.Fatal(stored.Legacy.OperationID)
	}
	stored, err = DecodeStoredMoveOperationJSON(inPlaceStateWire(nil, nil, false, false))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Current == nil {
		t.Fatal("current row decoded as legacy")
	}
	if !ValueEqual(stored.Current.InPlaceState, InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}) {
		t.Fatalf("%+v", stored.Current.InPlaceState)
	}
}

func TestTransitionsOwnTheHoldCommitAndHandoffStages(t *testing.T) {
	state := InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	if _, ok := state.ExpectedStoreIDOf(); ok || state.IsFenced() || state.DestinationCommitted() ||
		state.HandoffComplete() || state.FencesCredentials() {
		t.Fatalf("%+v", state)
	}

	state.FenceDispatch("store-a")
	if !ValueEqual(state, InPlaceMoveState{Kind: InPlaceMoveStateHoldingDispatch, ExpectedStoreID: "store-a", HeldCommandIDsList: []string{}}) {
		t.Fatalf("%+v", state)
	}
	if !state.IsFenced() || !state.FencesCredentials() {
		t.Fatalf("%+v", state)
	}
	state.RecordHeldCommandIDs([]string{"one"})
	state.RecordHeldCommandIDs([]string{"two"})
	if !slices.Equal(state.HeldCommandIDs(), []string{"one"}) {
		t.Fatalf("%q", state.HeldCommandIDs())
	}

	state.FenceDispatch("store-b")
	if state.Kind != InPlaceMoveStateHoldingDispatch {
		t.Fatal("re-fencing must keep the stage")
	}
	if state.ExpectedStoreID != "store-b" || !slices.Equal(state.HeldCommandIDsList, []string{"one"}) {
		t.Fatalf("%+v", state)
	}

	state.MarkDestinationCommitted()
	if state.Kind != InPlaceMoveStateDestinationCommitted {
		t.Fatalf("%+v", state)
	}
	if !state.DestinationCommitted() || state.HandoffComplete() || !state.FencesCredentials() {
		t.Fatalf("%+v", state)
	}
	// Monotonic.
	state.MarkDestinationCommitted()
	if state.Kind != InPlaceMoveStateDestinationCommitted {
		t.Fatalf("%+v", state)
	}

	state.MarkHandoffComplete()
	if state.Kind != InPlaceMoveStateHandoffComplete || !state.HandoffComplete() || state.FencesCredentials() {
		t.Fatalf("%+v", state)
	}
	if !slices.Equal(state.HeldCommandIDs(), []string{"one"}) {
		t.Fatalf("%q", state.HeldCommandIDs())
	}

	state.MarkHandoffComplete()
	if state.Kind != InPlaceMoveStateHandoffComplete {
		t.Fatalf("%+v", state)
	}
	settled := InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}
	state.ReleaseFence()
	if !ValueEqual(state, settled) {
		t.Fatalf("%+v", state)
	}
	state.ReleaseFence()
	if !ValueEqual(state, settled) {
		t.Fatalf("%+v", state)
	}

	// Unfenced -> HandoffComplete when switching from a settled state.
	state.FenceDispatch("store-c")
	if state.Kind != InPlaceMoveStateHandoffComplete {
		t.Fatalf("%+v", state)
	}
	state.AbortFence()
	if !ValueEqual(state, settled) {
		t.Fatalf("%+v", state)
	}

	// A fresh hold aborts back to unfenced; a held handoff stays settled.
	state = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	state.FenceDispatch("store")
	state.AbortFence()
	if !ValueEqual(state, InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}) {
		t.Fatalf("%+v", state)
	}
	state.FenceDispatch("store")
	state.MarkHandoffComplete()
	state.AbortFence()
	if !ValueEqual(state, settled) {
		t.Fatalf("%+v", state)
	}

	// Parked in-place Moves may complete the handoff without a hold.
	state = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	state.MarkHandoffComplete()
	if !ValueEqual(state, settled) || !state.DestinationCommitted() {
		t.Fatalf("%+v", state)
	}

	// Releasing a hold without a destination start is the abort path.
	state = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	state.FenceDispatch("store")
	state.ReleaseFence()
	if !ValueEqual(state, InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}) {
		t.Fatalf("%+v", state)
	}
}

// MoveRecoveryNotice is deny_unknown_fields with no defaults: serde refuses
// a missing member, a null for either member, a member in another case and a
// member it does not declare.
func TestMoveRecoveryNoticeDecodesAsSerdeDoes(t *testing.T) {
	var notice MoveRecoveryNotice
	if err := json.Unmarshal([]byte(`{"created_at":"now","live_checkpoint":true}`), &notice); err != nil {
		t.Fatal(err)
	}
	if notice != (MoveRecoveryNotice{CreatedAt: "now", LiveCheckpoint: true}) {
		t.Fatalf("%+v", notice)
	}
	for _, wire := range []string{
		`{"live_checkpoint":true}`,
		`{"created_at":"now"}`,
		`{"created_at":null,"live_checkpoint":true}`,
		`{"created_at":"now","live_checkpoint":null}`,
		`{"CREATED_AT":"now","live_checkpoint":true}`,
		`{"created_at":"now","live_checkpoint":true,"extra":1}`,
	} {
		var refused MoveRecoveryNotice
		if err := json.Unmarshal([]byte(wire), &refused); err == nil {
			t.Errorf("%s decoded as %+v", wire, refused)
		}
	}
}
