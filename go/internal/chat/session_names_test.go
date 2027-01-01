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
