// Port of the tests in mj-core/src/suspend_consent.rs.

package core

import (
	"encoding/json"
	"reflect"

	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func TestSuspendConsentInterruptPreflightAndRefusalHint(t *testing.T) {
	var preflight SuspendPreflight
	if preflight.ShownConsent().Interrupt {
		t.Fatal("the shown consent interrupts")
	}
	preflight.Interrupting = true
	if preflight.ShownConsent().Interrupt {
		t.Fatal("an interrupting preflight shows consent that interrupts")
	}
	if !IsInterruptSuspendRefusal("retry later or pass --interrupt") {
		t.Fatal("the interrupt hint is not recognized")
	}
	if IsInterruptSuspendRefusal("other failure") {
		t.Fatal("another failure is taken for the interrupt hint")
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

// The dashboard offers the interrupt confirmation when a suspend refusal names
// the flag, and the refusal reaches it worded in the dashboard's own language:
// every language's wording must keep the flag, or the confirmation would be
// offered in English only.
func TestEveryInterruptSuspendRefusalNamesTheFlagInEveryLanguage(t *testing.T) {
	for _, message := range []l10n.Text{
		"cannot suspend: %s; retry later or pass --interrupt",
		"cannot suspend: session has queued startup prompts; retry later or pass --interrupt",
		"cannot suspend: session has undelivered mailbox events; retry later or pass --interrupt",
		"cannot suspend: session has a review in progress; retry later or pass --interrupt",
		"cannot suspend atomically: worker predates atomic suspend refusal; restart or upgrade the worker, or pass --interrupt",
	} {
		for _, language := range l10n.Languages() {
			if text := l10n.For(language).T(message); !IsInterruptSuspendRefusal(text) {
				t.Errorf("%s: %q does not name %s", language, text, InterruptRefusalHint)
			}
		}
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
