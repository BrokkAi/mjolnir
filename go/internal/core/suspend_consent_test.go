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
	unreadable := SuspendBlocker{Kind: "unreadable_checkout"}
	if unreadable.NormalizedKind() != "unreadable_checkout" || unreadable.Title() != "Folders Git cannot read" || unreadable.IsAutoFixable() {
		t.Fatalf("%q %q", unreadable.NormalizedKind(), unreadable.Title())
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
	formatted := SuspendBlockedRefusal([]SuspendBlocker{
		blocker,
		{Kind: "missing_managed_origin", Paths: []string{}, Remedy: "set an origin"},
	}).Message()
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

func TestSuspendConsentInterruptPreflight(t *testing.T) {
	var preflight SuspendPreflight
	if preflight.ShownConsent().Interrupt {
		t.Fatal("the shown consent interrupts")
	}
	preflight.Interrupting = true
	if preflight.ShownConsent().Interrupt {
		t.Fatal("an interrupting preflight shows consent that interrupts")
	}
}

func TestSuspendConsentInterruptWireCompatibility(t *testing.T) {
	var base SuspendConsent
	encoded, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatal(err)
	}
	if _, present := members["interrupt"]; present {
		t.Fatalf("a default consent writes interrupt: %s", encoded)
	}
	enabled := base
	enabled.Interrupt = true
	text, err := json.Marshal(enabled)
	if err != nil {
		t.Fatal(err)
	}
	var decoded SuspendConsent
	if err := json.Unmarshal(text, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, enabled) {
		t.Fatalf("decoded %+v, want %+v", decoded, enabled)
	}
}

func TestMoveKeepExclusionsReachTheSourceUnchanged(t *testing.T) {
	spec := WorkerSuspendPreflightSpec{SessionID: "s", MoveKeep: &MoveKeepSpec{Directory: "/repo/.mj/keep/s", Skipped: []string{"build/cache", "./a//b"}}}
	encoded, err := json.Marshal(spec)
	const want = `{"session_id":"s","repositories":[],"dry_run":false,"move_keep":{"directory":"/repo/.mj/keep/s","skipped":["build/cache","./a//b"]}}`
	if err != nil || string(encoded) != want {
		t.Fatalf("preflight %s, error %v", encoded, err)
	}
	var decoded WorkerSuspendPreflightSpec
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.MoveKeep, spec.MoveKeep) {
		t.Fatalf("changed paths: %+v", decoded.MoveKeep)
	}
	capture, err := json.Marshal(CaptureConsent{MoveKeep: decoded.MoveKeep})
	if err != nil || !strings.Contains(string(capture), `"move_keep":{"directory":"/repo/.mj/keep/s","skipped":["build/cache","./a//b"]}`) {
		t.Fatalf("capture %s, error %v", capture, err)
	}
}

func TestDiscardPreviewNamesEachCheckout(t *testing.T) {
	a := CheckoutKey{RepositoryID: "api"}
	b := CheckoutKey{RepositoryID: "web", CheckoutPath: "trees/test"}
	p := SuspendPreflight{
		Untracked:          []UntrackedPath{{Checkout: a, Path: "notes.txt"}, {Checkout: b, Path: "notes.txt"}},
		NestedRepositories: []UntrackedPath{{Checkout: b, Path: "vendor"}},
		UntrackedStashes:   []SuspendUntrackedStash{{Checkout: a, Commit: "123456789", Message: "draft"}},
		KeepDirs:           []KeepDir{{Checkout: a}},
	}
	want := []string{"api:notes.txt", "web:trees/test:notes.txt", "web:trees/test:vendor (nested repository)", "api: stash 12345678 (draft)"}
	if got := p.UntrackedDisplayPaths(); !reflect.DeepEqual(got, want) {
		t.Errorf("preview = %q, want %q", got, want)
	}
	op := GitOperation{Checkout: b, Kind: GitOperationKindMerge}
	if got := op.DisplayName(); got != "web:trees/test: merge" {
		t.Errorf("operation = %q", got)
	}
	if got := FormatDroppedUntracked(p.UntrackedItems()); !strings.Contains(got, "api:.mj/keep/") || !strings.Contains(got, "web:trees/test:notes.txt") {
		t.Errorf("discard summary = %q", got)
	}
}
