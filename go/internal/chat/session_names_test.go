package chat

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A two-cell ASCII ellipsis hides the 39th cell. The same peers must be
// identified in both themes, even when the index predates a theme change.
func TestSessionNamesIncludeASCIINoticeCollisions(t *testing.T) {
	prefix := strings.Repeat("x", 38)
	first := core.SessionRecord{ID: "aaaaaaaa-1", Title: prefix + "Alpha"}
	peer := core.SessionRecord{ID: "bbbbbbbb-2", Title: prefix + "Bravo"}
	state := core.NewStateState()
	state.Sessions.Insert(first.ID, first)
	names := NewSessionNames(&state)
	state.Sessions.Insert(peer.ID, peer)
	names.Update(&state)
	check := func() {
		t.Helper()
		for _, id := range []string{first.ID, peer.ID} {
			got := names.NoticeTitle(id)
			if !strings.HasSuffix(got, " · "+core.ShortID(id)) || displayWidth(got) != NoticeNameCells {
				t.Errorf("notice for %s = %q", id, got)
			}
		}
	}
	check()
	WithSymbols(core.SymbolSetAscii, check)
	state.Sessions.Remove(peer.ID)
	names.Update(&state)
	if got := names.NoticeTitle(first.ID); got != prefix+"A…" {
		t.Errorf("without peer got %q", got)
	}
}

func TestNoticeFooterKeepsCapturedIDsAndOriginalHistory(t *testing.T) {
	first := SessionName{Title: strings.Repeat("界", 24), Suffix: " · 1234abcd"}.noticeLabel()
	second := SessionName{Title: first.Title, Suffix: " · 5678cdef"}
	const hint = "Ctrl-B Recent messages"
	text := "Could not confirm saved draft for " + first.String() + ": connection closed"
	notices := NewNotices()
	id := notices.Set(text, first)
	check := func(width int, want ...string) {
		t.Helper()
		got, ok := notices.Fitted(width, hint)
		if !ok || displayWidth(got) > width {
			t.Fatalf("width %d: %q", width, got)
		}
		for _, part := range want {
			if !strings.Contains(got, part) {
				t.Fatalf("width %d: %q is missing %q", width, got, part)
			}
		}
	}
	for width := 0; width < 100; width++ {
		if width < 8 {
			check(width)
		} else {
			check(width, "1234abcd")
		}
	}
	check(200, text)
	if got := notices.History()[0].Text; got != text {
		t.Fatalf("history was clipped: %q", got)
	}
	// A literal ID in ordinary prose carries no layout metadata.
	plain := "Reference " + strings.Repeat("x", 80) + " · deadbeef"
	if !notices.Replace(id, plain) {
		t.Fatal("could not replace transient notice")
	}
	check(55, FitNotice(plain, 55, hint))
	notices.SetFailure("first failure")
	notices.SetFailure("Failed for "+first.String()+" and "+second.String()+".", first, second)
	check(70, "2 failures", "1234abcd", "5678cdef")
	check(200, first.String(), second.String())
}
