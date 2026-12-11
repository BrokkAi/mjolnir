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

func TestSuspendConsentDetectsUnreadablePreflightEntries(t *testing.T) {
	for _, identity := range []string{"readable", "unreadable:file"} {
		for kind := range 3 {
			var preflight SuspendPreflight
			path := UntrackedPath{Checkout: DefaultCheckoutKey(), Path: "file", Bytes: 0, Identity: NewFileIdentity(identity)}
			switch kind {
			case 0:
				preflight.Untracked = append(preflight.Untracked, path)
			case 1:
				preflight.NestedRepositories = append(preflight.NestedRepositories, path)
			default:
				preflight.KeepDirEntries = append(preflight.KeepDirEntries, KeepDirEntry{
					Checkout: path.Checkout, Path: path.Path, Bytes: path.Bytes, Identity: path.Identity,
				})
			}
			if got, want := preflight.HasUnreadableUntracked(), strings.HasPrefix(identity, "unreadable:"); got != want {
				t.Fatalf("%s %d: unreadable = %v, want %v", identity, kind, got, want)
			}
			preflight.Raw = true
			if preflight.HasUnreadableUntracked() {
				t.Fatalf("%s %d: a raw preflight reports unreadable entries", identity, kind)
			}
		}
	}
}

// Hard-won: #1765: shown consent cannot authorize an unverifiable identity.
func TestSuspendConsentUnreadableIdentitiesRequireAny(t *testing.T) {
	for _, identity := range []string{"unreadable:missing", "readable"} {
		build := func(kind UntrackedItemKind) UntrackedItem {
			return UntrackedItem{Kind: kind, Checkout: DefaultCheckoutKey(), Path: "file", Identity: NewFileIdentity(identity)}
		}
		items := []UntrackedItem{
			build(UntrackedItemPath),
			build(UntrackedItemNestedRepository),
			build(UntrackedItemKeepDirFile),
		}
		for _, item := range items {
			anyConsent := UntrackedConsent{Kind: ConsentAny}
			if !anyConsent.Covers(&item) {
				t.Fatalf("%s %s: any does not cover the item", identity, item.Kind)
			}
			shown := UntrackedConsent{Kind: ConsentShown, Shown: []UntrackedItem{item}}
			if got, want := shown.Covers(&item), identity == "readable"; got != want {
				t.Fatalf("%s %s: shown covers = %v, want %v", identity, item.Kind, got, want)
			}
		}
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
