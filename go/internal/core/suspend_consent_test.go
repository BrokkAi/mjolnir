// Port of the tests in mj-core/src/suspend_consent.rs.

package core

import (
	"encoding/json"
	"reflect"
	"strings"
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
	formatted := FormatSuspendBlockers([]SuspendBlocker{
		blocker,
		{Kind: "missing_managed_origin", Paths: []string{}, Remedy: "set an origin"},
	})
	if !strings.HasPrefix(formatted, "Cannot suspend until these blockers are resolved:\n") {
		t.Fatalf("%q", formatted)
	}
	if !strings.Contains(formatted, "\n1. Hidden tracked edits (1 item)\n  - linked/file\n  Fix: preserve work\n") {
		t.Fatalf("%q", formatted)
	}
	if !strings.Contains(formatted, "\n2. Missing Git origin\n  Fix: set an origin\n") {
		t.Fatalf("%q", formatted)
	}
	if strings.Contains(formatted, "(0 ") {
		t.Fatalf("%q", formatted)
	}
	var extra SuspendBlocker
	if err := json.Unmarshal([]byte(`{"kind":"hidden_tracked_edits","paths":[],"remedy":"","extra":true}`), &extra); err == nil {
		t.Fatal("an unknown field was accepted")
	}
}

func TestRawCheckoutRequiresConfirmationWithoutCountingAsWarning(t *testing.T) {
	clean := SuspendPreflight{}
	if clean.HasWarnings() {
		t.Fatal("a clean preflight has warnings")
	}
	if clean.RequiresConfirmation() {
		t.Fatal("a clean preflight requires confirmation")
	}

	rawOnly := SuspendPreflight{Raw: true}
	if rawOnly.HasWarnings() {
		t.Fatal("a raw checkout counts as a warning")
	}
	if !rawOnly.RequiresConfirmation() {
		t.Fatal("a raw checkout requires no confirmation")
	}

	rawWithWarning := SuspendPreflight{Raw: true, Interrupting: true}
	if !rawWithWarning.HasWarnings() {
		t.Fatal("an interrupting suspend has no warning")
	}
	if !rawWithWarning.RequiresConfirmation() {
		t.Fatal("a raw checkout with a warning requires no confirmation")
	}
}
