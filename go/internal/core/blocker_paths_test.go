package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestBlockerPathsVisible(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"
	check := func(got string) {
		if !strings.Contains(got, strconv.Quote(name)) || strings.ContainsAny(got, "\x1b\r\t\u009b\u202e") {
			t.Errorf("unsafe or changed name: %q", got)
		}
	}
	b := []SuspendBlocker{{Kind: SuspendBlockerUncopyableKeepFiles, Paths: []string{name}, Remedy: name}}
	for _, got := range []string{SuspendBlockedRefusal(b).Error(), MoveBlockedRefusal(b).Error(), FormatBlockerCleanupPrompt(b)} {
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

var trickyBlockerNames = []string{"a\x1b[2Jb", "\x1b0", "\n7", "x\n\r\t'$`\\\"", "\u009b", "\u202e", "\u2028\u2029", "\u00a0", "\x7f", "\xff", "\ufffd", "notes  draft.txt", " x", "x ", "\"quoted", "café", "a'b$`\\", "\n世界"}
