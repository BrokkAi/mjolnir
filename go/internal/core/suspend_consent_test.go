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

var blockerRefusals = []struct {
	name string
	make func([]SuspendBlocker) Refusal
	lead l10n.Text
}{
	{"suspend", SuspendBlockedRefusal, "Cannot suspend until these blockers are resolved:\n%s"},
	{"stop", StopBlockedRefusal, "cannot stop the session until these blockers are resolved:\n%s"},
	{"move", MoveBlockedRefusal, "cannot move until these blockers are resolved:\n%s"},
}

func TestBlockedRefusalsKeepEnglishLayout(t *testing.T) {
	stale := l10n.Msg("Hidden tracked edits")
	blockers := []SuspendBlocker{
		{Kind: "missing_managed_origin", Remedy: "set an origin", RemedyMessage: &l10n.Message{}},
		{Kind: "OperationInProgress(Rebase)", Paths: []string{"linked/file"}, Remedy: "edited", RemedyMessage: &stale},
		{Kind: "custom", Paths: []string{"a\nb", "100% %s"}, Remedy: "check\nfirst\x1b"},
	}
	const list = "\n1. Missing Git origin\n  Fix: set an origin\n" +
		"\n2. Git operation in progress (1 item)\n  - linked/file\n  Fix: edited\n" +
		"\n3. custom (2 items)\n  - \"a\\nb\"\n  - 100% %s\n  Fix: check\\nfirst\\x1b\n"
	for _, tc := range blockerRefusals {
		head := strings.TrimSuffix(string(tc.lead), "%s")
		if got := tc.make(nil).Message(); got != head {
			t.Errorf("%s without blockers: got %q, want %q", tc.name, got, head)
		}
		if got := tc.make(blockers).Message(); got != head+list {
			t.Errorf("%s: got %q, want %q", tc.name, got, head+list)
		}
	}
}

func TestBlockedRefusalsTranslateForEachReader(t *testing.T) {
	remedy := l10n.Msg("%s cannot be read; fix the file's permissions or contents", "a\nb")
	blockers := []SuspendBlocker{
		{Kind: "untracked", Paths: []string{"a\nb", "c"}, Remedy: remedy.English(), RemedyMessage: &remedy},
		{Kind: "untracked", Paths: []string{"d"}, RemedyMessage: &remedy},
	}
	for _, tc := range blockerRefusals {
		refusal := tc.make(blockers)
		data, err := json.Marshal(refusal.Words())
		if err != nil {
			t.Fatal(err)
		}
		var stored l10n.Message
		if err := json.Unmarshal(data, &stored); err != nil {
			t.Fatal(err)
		}
		for _, client := range []struct {
			lang                                 l10n.Language
			title, plural, singular, fix, remedy string
		}{
			{l10n.English, "Untracked items", "2 items", "1 item", "Fix:", "cannot be read"},
			{"es", "Elementos sin seguimiento", "2 elementos", "1 elemento", "Solución:", "no se puede leer"},
			{"fr", "Éléments non suivis", "2 éléments", "1 élément", "Solution :", "est illisible"},
			{"pt-BR", "Itens não rastreados", "2 itens", "1 item", "Correção:", "não pode ser lido"},
			{l10n.Pseudo, "Úñţŕáçķéð íţémš", "2 íţémš", "1 íţém", "Fíx:", "çáññóţ ƀé ŕéáð"},
		} {
			loc := l10n.For(client.lang)
			got := refusal.MessageIn(loc)
			if back := stored.In(loc); back != got {
				t.Errorf("%s/%s: JSON changed %q to %q", tc.name, client.lang, got, back)
			}
			head, _, _ := strings.Cut(loc.T(tc.lead), "%s")
			if !strings.HasPrefix(got, head) || strings.Contains(got, "a\nb") {
				t.Errorf("%s/%s: unexpected heading or unescaped name in %q", tc.name, client.lang, got)
			}
			// Check each row in order, ignoring pseudo-language padding.
			rest := got
			for _, part := range []string{
				client.title, client.plural, "  - \"a\\nb\"\n  - c\n", client.fix, "a\\nb", client.remedy,
				client.title, client.singular, "  - d\n", client.fix, "a\\nb", client.remedy,
			} {
				var ok bool
				_, rest, ok = strings.Cut(rest, part)
				if !ok {
					t.Errorf("%s/%s: missing or misplaced %q in %q", tc.name, client.lang, part, got)
					break
				}
			}
		}
	}
}

func TestUntrackedRefusalsKeepEnglishWording(t *testing.T) {
	api := CheckoutKey{RepositoryID: "api"}
	web := CheckoutKey{RepositoryID: "web", CheckoutPath: "trees/test"}
	p := SuspendPreflight{
		Untracked:          []UntrackedPath{{Path: "a\nb"}, {Checkout: api, Path: "100% %s"}},
		NestedRepositories: []UntrackedPath{{Checkout: web, Path: "vendor"}},
		UntrackedStashes:   []SuspendUntrackedStash{{Checkout: api, Commit: "123456789", Message: "draft"}},
		KeepDirs:           []KeepDir{{Checkout: api}, {Checkout: api}},
	}
	const sample = `"a\nb", api:100% %s, web:trees/test:vendor (nested repository), api: stash 12345678 (draft), api:.mj/keep/`
	const discard = " `git add` (or commit) anything you want to keep, or pass `--discard-untracked`."
	if got, want := p.MoveUntrackedRefusal().English(), "5 untracked files will not be kept: "+sample+discard; got != want {
		t.Errorf("Move: got %q, want %q", got, want)
	}
	// Only a different checkout contributes a sixth item.
	p.KeepDirs = append(p.KeepDirs, KeepDir{Checkout: web})
	if got, want := p.SuspendUntrackedRefusal().English(), "6 untracked files will not be kept: "+sample+"…"+discard+" Ignored files are never kept."; got != want {
		t.Errorf("Suspend: got %q, want %q", got, want)
	}
	if got := p.StopUntrackedRefusal().English(); !strings.HasPrefix(got, "6 untracked items will not be kept: "+sample+"…\nCommit files") || strings.Contains(got, "--discard-untracked") {
		t.Errorf("unexpected repair advice: %q", got)
	}
}

func TestStopUntrackedRefusalKeepsRoomForStashes(t *testing.T) {
	stash := SuspendUntrackedStash{Checkout: CheckoutKey{RepositoryID: "api"}, Commit: "123456789", Message: "draft"}
	files := []UntrackedPath{{Path: "f1"}, {Path: "f2"}, {Path: "f3"}, {Path: "f4"}, {Path: "f5"}, {Path: "f6"}}
	const stashName = "api: stash 12345678 (draft)"
	for _, tc := range []struct {
		name    string
		files   []UntrackedPath
		preview string
		many    bool
	}{
		{"stash alone", nil, stashName, false},
		// Six files fill the preview, so the stash replaces the fifth name.
		{"six files and a stash", files, "f1, f2, f3, f4, " + stashName + "…", true},
	} {
		p := SuspendPreflight{Untracked: tc.files, UntrackedStashes: []SuspendUntrackedStash{stash}}
		stop := p.StopUntrackedRefusal()
		for _, client := range []struct {
			lang            l10n.Language
			one, many, save string
		}{
			{l10n.English, "1 untracked item will not be kept: ", "7 untracked items will not be kept: ",
				"Save the contents of any Git stashes with untracked files, then drop those stashes."},
			{"es", "1 elemento sin seguimiento no se conservará: ", "7 elementos sin seguimiento no se conservarán: ",
				"Guarda el contenido de los stashes de Git que contengan archivos sin seguimiento y luego elimina esos stashes."},
			{"fr", "1 élément non suivi ne sera pas conservé : ", "7 éléments non suivis ne seront pas conservés : ",
				"Sauvegardez le contenu des stashes Git qui contiennent des fichiers non suivis, puis supprimez ces stashes."},
			{"pt-BR", "1 item não rastreado não será mantido: ", "7 itens não rastreados não serão mantidos: ",
				"Salve o conteúdo dos stashes do Git que contêm arquivos não rastreados e depois remova esses stashes."},
		} {
			heading := client.one
			if tc.many {
				heading = client.many
			}
			got := stop.In(l10n.For(client.lang))
			if !strings.HasPrefix(got, heading+tc.preview+"\n") || !strings.Contains(got, client.save) {
				t.Errorf("%s/%s: got %q, want heading %q, preview %q and %q", tc.name, client.lang, got, heading, tc.preview, client.save)
			}
		}
		if !tc.many {
			continue
		}
		// Move and Suspend keep the first five names; the stash is the seventh item.
		const moveHead = "7 untracked files will not be kept: f1, f2, f3, f4, f5… `git add`"
		for name, got := range map[string]string{"Move": p.MoveUntrackedRefusal().English(), "Suspend": p.SuspendUntrackedRefusal().English()} {
			if !strings.HasPrefix(got, moveHead) || strings.Contains(got, "stash") {
				t.Errorf("%s/%s: got %q, want prefix %q", tc.name, name, got, moveHead)
			}
		}
	}
}

func TestUntrackedRefusalsTranslateForEachReader(t *testing.T) {
	p := SuspendPreflight{NestedRepositories: []UntrackedPath{{Path: "vendor"}}}
	for _, words := range []l10n.Message{p.MoveUntrackedRefusal(), p.SuspendUntrackedRefusal(), p.StopUntrackedRefusal()} {
		data, err := json.Marshal(words)
		if err != nil {
			t.Fatal(err)
		}
		var stored l10n.Message
		if err := json.Unmarshal(data, &stored); err != nil {
			t.Fatal(err)
		}
		for _, client := range []struct {
			lang           l10n.Language
			singular, path string
		}{
			{"es", "no se conservará", "vendor (repositorio anidado)"},
			{"fr", "ne sera pas conservé", "vendor (dépôt imbriqué)"},
			{"pt-BR", "não será mantido", "vendor (repositório aninhado)"},
		} {
			loc := l10n.For(client.lang)
			got := stored.In(loc)
			if got != words.In(loc) || !strings.Contains(got, client.singular) || !strings.Contains(got, client.path) {
				t.Errorf("%s: %q translated to %q", client.lang, words.English(), got)
			}
		}
	}
}
