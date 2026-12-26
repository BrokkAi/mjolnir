package l10n

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

// directive is one formatting directive of a message: an optional explicit
// argument index, flags, width and precision, then the verb.
var directive = regexp.MustCompile(`%(?:\[(\d+)\])?[-+# 0]*(?:\d+)?(?:\.\d+)?([a-zA-Z%])`)

// directives is the arguments a message formats, as "<position><verb>" in
// position order, so a translation may reorder them with explicit indexes
// but may not drop, add or retype one.
func directives(message string) []string {
	var found []string
	next := 1
	for _, match := range directive.FindAllStringSubmatch(message, -1) {
		if match[2] == "%" {
			continue
		}
		position := next
		if match[1] != "" {
			fmt.Sscanf(match[1], "%d", &position) //nolint:errcheck // the pattern matched digits
		}
		next = position + 1
		found = append(found, fmt.Sprintf("%d%s", position, match[2]))
	}
	sort.Strings(found)
	return found
}

// edges is the whitespace a message starts and ends with, which layout
// around it relies on.
func edges(message string) [2]string {
	trimmedLeft := strings.TrimLeft(message, " \n")
	trimmedRight := strings.TrimRight(message, " \n")
	return [2]string{message[:len(message)-len(trimmedLeft)], message[len(trimmedRight):]}
}

// A catalog and the source change independently: someone edits English copy
// in one commit and a translation in another. Every shipped language must
// translate exactly the messages the source has, with the same arguments.
func TestEveryCatalogTranslatesEveryMessageOfTheSource(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("catalogs", sourceFile))
	if err != nil {
		t.Fatal(err)
	}
	type described struct {
		Other string `json:"other"`
	}
	var source struct {
		Messages map[string]described            `json:"messages"`
		Contexts map[string]map[string]described `json:"contexts"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		t.Fatal(err)
	}
	for context, messages := range source.Contexts {
		for message, entry := range messages {
			source.Messages[context+contextSeparator+message] = entry
		}
	}
	if len(catalogs()) == 0 {
		t.Fatal("no catalog is embedded")
	}
	// The pseudo-language is built from the source, so it must hold to the
	// same rules: it is how a test sees text that bypasses the catalogs.
	for _, catalog := range append(slices.Clone(catalogs()), pseudoCatalog()) {
		// The plural categories whole numbers take in this language. A
		// counted message needs each of the ordinary ones; `many` in French,
		// Spanish and Portuguese is only for millions and may be left to
		// `other`.
		var needed, allowed []string
		for n := range uint64(200) {
			if name := pluralNames[pluralForm(catalog.tag, n)]; !slices.Contains(needed, name) {
				needed = append(needed, name)
			}
		}
		allowed = append(allowed, needed...)
		for _, n := range []uint64{1_000_000, 2_000_000} {
			if name := pluralNames[pluralForm(catalog.tag, n)]; !slices.Contains(allowed, name) {
				allowed = append(allowed, name)
			}
		}
		check := func(key, english, translated string) {
			t.Helper()
			if strings.TrimSpace(translated) == "" {
				t.Errorf("%s: %q is not translated", catalog.language, key)
				return
			}
			if want, got := directives(english), directives(translated); !slices.Equal(want, got) {
				t.Errorf("%s: %q formats %v but its translation %q formats %v", catalog.language, english, want, translated, got)
			}
			// ErrorChain (go/internal/core/main_error.go) splits a wrapped
			// error at ": " + the cause, so a message that wraps one ends
			// with it in every language: no space before the colon.
			if strings.Contains(english, "%w") && !strings.HasSuffix(translated, ": %w") {
				t.Errorf("%s: %q wraps an error, so its translation %q must end with \": %%w\"", catalog.language, english, translated)
			}
			if want, got := edges(english), edges(translated); want != got {
				t.Errorf("%s: %q and its translation %q do not start and end with the same spaces", catalog.language, english, translated)
			}
			// Hard-won: #2567: an encoding that lost accented letters left "?" in their place.
			if strings.Count(translated, "?") > strings.Count(english, "?") || strings.ContainsRune(translated, '\uFFFD') {
				t.Errorf("%s: the translation %q of %q has a \"?\" the English does not, or U+FFFD: characters were lost", catalog.language, translated, english)
			}
		}
		for key, entry := range source.Messages {
			if entry.Other == "" {
				translated, ok := catalog.messages[Text(key)]
				if !ok {
					t.Errorf("%s: lacks %q", catalog.language, key)
					continue
				}
				english := key
				if _, message, found := strings.Cut(key, contextSeparator); found {
					english = message
				}
				check(key, english, translated)
				continue
			}
			forms, ok := catalog.forms[Text(key)]
			if !ok {
				t.Errorf("%s: lacks the plural forms of %q", catalog.language, key)
				continue
			}
			for form, translated := range forms {
				name := pluralNames[form]
				switch {
				case translated == "" && slices.Contains(needed, name):
					t.Errorf("%s: %q lacks its %q form", catalog.language, key, name)
				case translated != "" && !slices.Contains(allowed, name):
					t.Errorf("%s: %q has a %q form, which the language never uses", catalog.language, key, name)
				case translated != "":
					check(key, entry.Other, translated)
				}
			}
		}
		for key := range catalog.messages {
			if _, ok := source.Messages[string(key)]; !ok {
				t.Errorf("%s: has %q, which the source no longer has", catalog.language, key)
			}
		}
		for key := range catalog.forms {
			if entry, ok := source.Messages[string(key)]; !ok || entry.Other == "" {
				t.Errorf("%s: has plural forms for %q, which the source does not count", catalog.language, key)
			}
		}
	}
}

// useCatalog makes a catalog the active one for the test.
func useCatalog(t *testing.T, data string) {
	t.Helper()
	parsed, err := parseCatalog([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	previous := active.Swap(parsed)
	t.Cleanup(func() { active.Store(previous) })
}

// English has two plural forms and its rule (1 is singular) is wrong for
// most languages: French counts 0 as singular, and Russian has three forms
// chosen by the last digits.
func TestCountChoosesThePluralFormOfTheActiveLanguage(t *testing.T) {
	count := func(n int) string { return Count(n, "%d file", "%d files", n) }
	for n, want := range map[int]string{0: "0 files", 1: "1 file", 2: "2 files"} {
		if got := count(n); got != want {
			t.Errorf("English %d: got %q, want %q", n, got, want)
		}
	}

	useCatalog(t, `{"language": "fr", "name": "Français", "messages": {
		"%d file": {"one": "%d fichier", "other": "%d fichiers"}}}`)
	for n, want := range map[int]string{0: "0 fichier", 1: "1 fichier", 2: "2 fichiers", 1_000_000: "1000000 fichiers"} {
		if got := count(n); got != want {
			t.Errorf("French %d: got %q, want %q", n, got, want)
		}
	}

	useCatalog(t, `{"language": "ru", "name": "Русский", "messages": {
		"%d file": {"one": "%d файл", "few": "%d файла", "many": "%d файлов", "other": "%d файла"}}}`)
	for n, want := range map[int]string{
		1: "1 файл", 2: "2 файла", 5: "5 файлов", 11: "11 файлов", 21: "21 файл", 22: "22 файла", 112: "112 файлов",
	} {
		if got := count(n); got != want {
			t.Errorf("Russian %d: got %q, want %q", n, got, want)
		}
	}
}

// The language comes from the configuration first, and from the environment
// only for `auto` and only for a language that is finished: a partly
// translated language is never chosen for someone who did not ask for it.
func TestTheConfigurationDecidesTheLanguageAndAutoFollowsTheEnvironment(t *testing.T) {
	restore := func() {
		state.Lock()
		defer state.Unlock()
		state.choice, state.environment = "", nil
		apply()
	}
	t.Cleanup(restore)
	previous := detected
	t.Cleanup(func() { detected = previous })
	// A language that is not detected is never chosen for auto, however well
	// the environment matches it.
	detected = nil

	environment := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	UseEnvironment(environment(map[string]string{"LANG": "fr_FR.UTF-8"}))
	Configure(Auto)
	if got := Active(); got != English {
		t.Errorf("auto chose %s while French is not a detected language", got)
	}
	Configure("fr")
	if got := Active(); got != "fr" {
		t.Errorf("language = fr shows %s", got)
	}
	Configure("tlh")
	if got := Active(); got != English {
		t.Errorf("a language with no catalog shows %s, want English", got)
	}

	detected = []Language{"fr", "pt-BR"}
	for _, test := range []struct {
		environment map[string]string
		want        Language
	}{
		{map[string]string{"LANG": "fr_FR.UTF-8"}, "fr"},
		{map[string]string{"LANG": "fr_CA.UTF-8@euro"}, "fr"},
		// A locale of another region is served by the catalog there is.
		{map[string]string{"LANG": "pt_PT.UTF-8"}, "pt-BR"},
		{map[string]string{"LANG": "de_DE.UTF-8"}, English},
		{map[string]string{"LANG": "es_ES.UTF-8"}, English},
		// LC_ALL overrides LANG, and LANGUAGE both, except in the C locale.
		{map[string]string{"LANG": "fr_FR.UTF-8", "LC_ALL": "en_US.UTF-8"}, English},
		{map[string]string{"LANG": "fr_FR.UTF-8", "LC_MESSAGES": "pt_BR.UTF-8"}, "pt-BR"},
		{map[string]string{"LANG": "fr_FR.UTF-8", "LANGUAGE": "en"}, English},
		{map[string]string{"LANG": "en_US.UTF-8", "LANGUAGE": "de:fr:en"}, "fr"},
		{map[string]string{"LANG": "C.UTF-8", "LANGUAGE": "fr"}, English},
		{map[string]string{}, English},
	} {
		Configure(Auto)
		UseEnvironment(environment(test.environment))
		if got := Active(); got != test.want {
			t.Errorf("environment %v: auto chose %s, want %s", test.environment, got, test.want)
		}
	}
}

// The same English can need two translations, and the daemon must render a
// browser's page in that browser's language without changing the process's.
func TestContextsAndLocalizersTranslateIndependently(t *testing.T) {
	useCatalog(t, `{"language": "fr", "name": "Français",
		"messages": {"None": "Aucun"},
		"contexts": {"file list": {"None": "Aucune"}}}`)
	if got := T("None"); got != "Aucun" {
		t.Errorf("T(None) = %q", got)
	}
	if got := Tc("file list", "None"); got != "Aucune" {
		t.Errorf("Tc(file list, None) = %q", got)
	}
	if got := Tc("unknown context", "None"); got != "None" {
		t.Errorf("a context the catalog lacks reads %q, want the English", got)
	}
	english := For(English)
	if got := english.T("None"); got != "None" {
		t.Errorf("For(English).T(None) = %q while the process is French", got)
	}
	// No catalog holds this message; a real one such as "%d file" would be
	// translated as soon as some screen used it.
	if got := For("fr").Count(2, "%d untranslated thing", "%d untranslated things", 2); got != "2 untranslated things" {
		t.Errorf("an untranslated count reads %q", got)
	}
}

// The system's own languages (Windows, a macOS app started from the Dock)
// count only when the environment names no locale at all: an explicit LANG,
// even the C locale, is the person's answer.
func TestSystemLanguagesCountOnlyWhenTheEnvironmentNamesNone(t *testing.T) {
	was := detected
	detected = []Language{"fr"}
	t.Cleanup(func() {
		detected = was
		state.Lock()
		state.choice, state.environment, state.environmentSet, state.system = "", nil, false, nil
		apply()
		state.Unlock()
	})
	system := func() []string { return []string{"fr-FR", "en-US"} }
	for _, test := range []struct {
		name string
		env  map[string]string
		want Language
	}{
		{"no locale at all", nil, "fr"},
		{"an explicit English locale", map[string]string{"LANG": "en_US.UTF-8"}, English},
		{"the C locale", map[string]string{"LANG": "C"}, English},
		{"a LANGUAGE list alone", map[string]string{"LANGUAGE": "de:en"}, English},
	} {
		UseEnvironment(func(name string) string { return test.env[name] })
		UseSystem(system)
		if got := Active(); got != test.want {
			t.Errorf("%s: language %q, want %q", test.name, got, test.want)
		}
	}
}

// A message is stored as its English format and arguments and worded later, by
// whichever client reads it: it must come back from storage saying the same
// thing in every language, counted or in a context or not.
func TestAMessageStoredAsJSONSaysTheSameThingWhenReadBack(t *testing.T) {
	french := For("fr")
	for _, words := range []Message{
		Msg("Settings"),
		Msg("%s (current)", "main"),
		MsgC("workspace", "%s (current)", "main"),
		CountMsg(3, "%d command", "%d commands", 3),
		CountMsg(1, "%d command", "%d commands", 1),
		Msg("Go to Session"),
		Msg("Answer was not sent: %s", Msg("unknown session")),
	} {
		stored, err := json.Marshal(words)
		if err != nil {
			t.Fatal(err)
		}
		var read Message
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		if words.English() != read.English() || words.In(french) != read.In(french) {
			t.Errorf("%s read back as %q (English %q), was %q (English %q)", stored, read.In(french), read.English(), words.In(french), words.English())
		}
	}
	// A sentence inside a sentence is worded in the reader's language too.
	nested := Msg("Answer was not sent: %s", Msg("unknown session"))
	if got, want := nested.In(french), "La réponse n'a pas été envoyée : session inconnue"; got != want {
		t.Errorf("a nested message in French is %q, want %q", got, want)
	}
	if got, want := nested.English(), "Answer was not sent: unknown session"; got != want {
		t.Errorf("a nested message in English is %q, want %q", got, want)
	}
	// Shortening treats a quote and its translated last line as one text,
	// even after storage. An unchanged quote still translates.
	quoted := Msg("Answer was not sent: %s", CutQuote("gone", Msg("unknown session")))
	data, err := json.Marshal(quoted)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if got := restored.WithQuotes(func(s string) string { return s }).In(french); got != "La réponse n'a pas été envoyée : gone\nsession inconnue" {
		t.Errorf("unchanged: %q", got)
	}
	if got := restored.WithQuotes(func(s string) string { line, _, _ := strings.Cut(s, "\n"); return line }).In(french); got != "La réponse n'a pas été envoyée : gone" {
		t.Errorf("shortened: %q", got)
	}
	// An older reader's field and a message with no format both read as empty.
	var empty Message
	if err := json.Unmarshal([]byte(`{}`), &empty); err != nil || !empty.IsZero() {
		t.Errorf("an empty object read as %+v (%v)", empty, err)
	}
}

// A long text of nested sentences is cut where a cut of its English would
// fall, at every byte, on a UTF-8 boundary, but never inside a sentence: one
// the cut would split is left out, unless the cut falls in the quote that
// ends it. Stored and read back, the cut says the same in every language.
func TestWithinCutsQuotesNeverSentences(t *testing.T) {
	const preamble = "Independent reviewer reports may overlap. Check each finding against the source.\n\n"
	heading := func(n int, session string) Message { return Msg("Reviewer %d (session %s)", n, session) }
	words := Msg("Independent reviewer reports may overlap. Check each finding against the source.\n\n%s",
		Msg("%s\n\n%s",
			Msg("%s\n%s", heading(1, "alpha"), "[P2] perte é 支持\nde mise à jour"),
			Msg("%s\n%s", heading(2, "beta"), Msg("Review failed: %s", CutQuote("blocked: ü 支持", Msg("…[review failure truncated]…"))))))
	english := words.English()
	// The sentences Mjolnir wrote, which a cut leaves out whole.
	var sentences [][2]int
	for _, sentence := range []string{preamble, "Reviewer 1 (session alpha)", "Reviewer 2 (session beta)", "Review failed: ", "…[review failure truncated]…"} {
		start := strings.Index(english, sentence)
		sentences = append(sentences, [2]int{start, start + len(sentence)})
	}
	cut := Msg("…[overridden findings truncated]…")
	french := For("fr")
	line := len("\n" + cut.English())
	for n := 0; n+line <= len(english); n++ {
		within := words.Within(n+line, cut)
		if n+line == len(english) {
			if within.English() != english {
				t.Fatalf("a text that fits was changed: %q", within.English())
			}
			break
		}
		end := n
		for end > 0 && !utf8.RuneStart(english[end]) {
			end--
		}
		for _, sentence := range sentences {
			if sentence[0] < end && end < sentence[1] {
				end = sentence[0]
			}
		}
		if got, want := within.English(), english[:end]+"\n"+cut.English(); got != want {
			t.Fatalf("cut at %d: English %q, want %q", n, got, want)
		}
		stored, err := json.Marshal(within)
		if err != nil {
			t.Fatal(err)
		}
		var read Message
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		worded := read.In(french)
		if read.English() != within.English() || worded != within.In(french) {
			t.Fatalf("cut at %d: read back as %q", n, worded)
		}
		for _, english := range []string{"Independent", "Reviewer", "Review failed", "truncated"} {
			if strings.Contains(worded, english) {
				t.Fatalf("cut at %d: the French keeps %q in English: %q", n, english, worded)
			}
		}
		if !strings.HasSuffix(worded, "\n"+french.T("…[overridden findings truncated]…")) {
			t.Fatalf("cut at %d: the French does not say it was cut: %q", n, worded)
		}
	}
}
