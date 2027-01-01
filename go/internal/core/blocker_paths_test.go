package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func TestBlockerPathsVisible(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"
	check := func(got string) {
		if !strings.Contains(got, strconv.Quote(name)) || strings.ContainsAny(got, "\x1b\r\t\u009b\u202e") {
			t.Errorf("unsafe or changed name: %q", got)
		}
	}
	b := []SuspendBlocker{{Kind: SuspendBlockerUncopyableKeepFiles, Paths: []string{name}, Remedy: name}}
	for _, got := range []string{SuspendBlockedRefusal(b).Error(), StopBlockedRefusal(b).Error(), MoveBlockedRefusal(b).Error(), FormatBlockerCleanupPrompt(b)} {
		check(got)
	}
}

func TestBlockerJSONPreservesNames(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"
	data, err := json.Marshal(SuspendPreflight{Blockers: []SuspendBlocker{{Kind: SuspendBlockerUncopyableKeepFiles, Paths: []string{name}}}})
	if err != nil {
		t.Fatal(err)
	}
	var got SuspendPreflight
	if err = json.Unmarshal(data, &got); err != nil || got.Blockers[0].Paths[0] != name {
		t.Fatalf("%s: %v", data, err)
	}
}

func TestVisiblePathRoundTrip(t *testing.T) {
	for _, name := range trickyBlockerNames {
		shown := VisiblePath(name)
		got := shown
		if strings.HasPrefix(shown, "\"") {
			var err error
			got, err = strconv.Unquote(shown)
			if err != nil {
				t.Fatal(err)
			}
		}
		if got != name || VisibleText(shown) != shown || (name == "notes  draft.txt" && shown != name) {
			t.Errorf("%q shown as %q", name, shown)
		}
	}
}

var trickyBlockerNames = []string{"a\x1b[2Jb", "\x1b0", "\n7", "x\n\r\t'$`\\\"", "\u009b", "\u202e", "\u2028\u2029", "\u00a0", "\x7f", "\xff", "\ufffd", "notes  draft.txt", " x", "x ", "\"quoted", "café", "a'b$`\\", "\n世界", "a\u034fb", "\u2764\ufe0f", "\u6f22\U000e0100", "\u3164"}

// strconv.IsPrint accepts some default-ignorable runes that draw nothing:
// U+034F COMBINING GRAPHEME JOINER, the variation selectors and the Hangul
// fillers. Two names that differ only by one of them look the same, so every
// function that draws exact text escapes each one, the escape decodes back,
// and prose (SanitizeTerminalText) still keeps it.
func TestExactTextEscapesPrintableDefaultIgnorableRunes(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !strconv.IsPrint(r) || !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			continue
		}
		raw := "a" + string(r) + "b"
		word, ansiC := ShellQuoteVisible(raw)
		path := VisiblePath(raw)
		for name, got := range map[string]string{"VisiblePath": path, "VisibleText": VisibleText(raw), "VisibleReport": VisibleReport(raw), "ShellQuoteVisible": word} {
			if strings.ContainsRune(got, r) {
				t.Errorf("%s(%q) = %q keeps U+%04X raw", name, raw, got, r)
			}
		}
		if back, err := strconv.Unquote(path); err != nil || back != raw {
			t.Errorf("VisiblePath(%q) = %q decodes to %q, %v", raw, path, back, err)
		}
		if !ansiC {
			t.Errorf("ShellQuoteVisible(%q) = %q without ANSI-C quoting", raw, word)
		}
		if got := SanitizeTerminalText(raw); got != raw {
			t.Errorf("SanitizeTerminalText(%q) = %q", raw, got)
		}
	}
	word, _ := ShellQuoteVisible("a\u034fb")
	for _, c := range []struct{ got, want string }{
		{VisiblePath("a\u034fb"), `"a\u034fb"`},
		{VisiblePath("\u6f22\U000e0100\"\\"), `"漢\U000e0100\"\\"`},
		{VisibleText("\u3164x \u6f22"), `\u3164x 漢`},
		{VisibleReport("\u26a0\ufe0f caf\u00e9\u00a0!\n"), "\u26a0\\ufe0f caf\u00e9\u00a0!\n"},
		{word, `$'a\315\217b'`},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}
