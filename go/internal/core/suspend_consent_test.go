// Port of the tests in mj-core/src/suspend_consent.rs.

package core

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSuspendBlockerWireSchemaPreservesLegacyKindsAndRejectsUnknownFields(t *testing.T) {
	legacy := `{"kind":"HiddenTrackedEdits([Scoped { value: \"linked/file\" }])","paths":["linked/file"],"remedy":"preserve work"}`
	var blocker SuspendBlocker
	if err := json.Unmarshal([]byte(legacy), &blocker); err != nil {
		t.Fatal(err)
	}
	if blocker.NormalizedKind() != "hidden_tracked_edits" || blocker.Title() != "Hidden tracked edits" || !blocker.IsAutoFixable() {
		t.Fatalf("%q %q", blocker.NormalizedKind(), blocker.Title())
	}
	encoded, err := json.Marshal(blocker)
	if err != nil {
		t.Fatal(err)
	}
	var again SuspendBlocker
	if err := json.Unmarshal(encoded, &again); err != nil || !reflect.DeepEqual(again, blocker) {
		t.Fatalf("%+v %v", again, err)
	}
	var unknown SuspendBlocker
	if err := json.Unmarshal([]byte(`{"kind":"future_custom_blocker","paths":[],"remedy":"fix it"}`), &unknown); err != nil {
		t.Fatal(err)
	}
	if unknown.Title() != "future_custom_blocker" || unknown.IsAutoFixable() {
		t.Fatal(unknown.Title())
	}
	var extra SuspendBlocker
	if err := json.Unmarshal([]byte(`{"kind":"hidden_tracked_edits","paths":[],"remedy":"","extra":true}`), &extra); err == nil {
		t.Fatal("an unknown field was accepted")
	}
}
