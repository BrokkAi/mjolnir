package tui

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #3114: interrupt and suspend notices used unbounded titles,
// pushing the disambiguating ID beyond the space reserved for the name.
func TestCollidingSubagentNoticeNames(t *testing.T) {
	dashboard, parent := dashboardWithOneSubagent()
	const id = "child-session"
	state := *dashboard.state.Get()
	child := state.Sessions.GetMut(id)
	child.Title = strings.Repeat("調査", 15)
	child.SessionTitleOverride, child.ACPSessionTitle = nil, nil
	peer := *child
	peer.ID = "other-session"
	relation := *state.Subagents.GetShared(id)
	relation.ChildSessionID = peer.ID
	state.Sessions.Insert(peer.ID, peer)
	state.Subagents.Insert(peer.ID, relation)
	dashboard.SetState(state)
	dashboard.OpenSubagentWorkspace(parent)

	want := dashboard.SessionNoticeTitle(id)
	if !strings.HasSuffix(want, core.ShortID(id)) || chat.RawLine(want).Width() > chat.NoticeNameCells {
		t.Fatalf("notice name %q", want)
	}
	dashboard.InterruptAllFinished(1, []InterruptFailure{{SessionID: id, Error: "failed"}})
	if got, _ := dashboard.Notice(); !strings.Contains(got, want+": failed") {
		t.Fatalf("interrupt notice %q, want name %q", got, want)
	}

	// The peer stops colliding as soon as the child disappears.
	dashboard.SetState(stoppedByTheParentsSuspend(dashboard, parent))
	if got, _ := dashboard.Notice(); !strings.Contains(got, "\""+want+"\" was stopped") {
		t.Fatalf("suspend notice %q, want name %q", got, want)
	}
}
