package tui

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: #3114: sessions with the same name read the same in the Sessions
// list and in notices.
//
// A launch without a name shares its default title with the next launch in
// that folder, and long titles agree in the first 40 cells a notice gives
// them (double-width characters included). Each colliding name ends with the
// session's short ID, the ID survives a narrow list, and a name that no
// longer collides goes back to the plain title.
func TestCollidingSessionNamesCarryTheShortIDInListsAndNotices(t *testing.T) {
	const firstID, secondID = "a1b2c3d4-0001", "e5f6a7b8-0002"
	wide := strings.Repeat("調査", 15) // 60 cells; the first 40 are shared
	for name, titles := range map[string][2]string{
		"exact default titles": {"hel via codex-1", "hel via codex-1"},
		"first 40 cells":       {"Investigate the flaky checkpoint restore in CI, run A", "Investigate the flaky checkpoint restore in CI, run B"},
		"wide cells":           {wide + "甲", wide + "乙"},
	} {
		t.Run(name, func(t *testing.T) {
			var sessions []core.SessionRecord
			for i, id := range []string{firstID, secondID} {
				session := runningSession()
				session.ID, session.Title = id, titles[i]
				session.SessionTitleOverride, session.ACPSessionTitle = nil, nil
				sessions = append(sessions, session)
			}
			dashboard := NewDashboardState(config(), stateWith(sessions, nil), map[string]wiretypes.ProfileQuota{})
			publishFixtureVerdicts(dashboard)

			noticeName := func(id string) string {
				dashboard.ReportSessionReachable(id)
				dashboard.ReportSessionUnreachable(id)
				notice, _ := dashboard.Notice()
				return strings.TrimSuffix(strings.TrimPrefix(notice, "Session "), " cannot be reached. The log has the worker's details.")
			}
			rowLine := func(id string, width int) string {
				for _, row := range drawnSessionRows(dashboard, width) {
					if row.sessionID == id && row.heading != nil {
						return row.lines[1].String()
					} else if row.sessionID == id {
						return row.lines[0].String()
					}
				}
				t.Fatalf("no row for %s", id)
				return ""
			}

			for _, id := range []string{firstID, secondID} {
				suffix := " · " + core.ShortID(id)
				if got := noticeName(id); !strings.HasSuffix(got, suffix) || chat.RawLine(got).Width() > NoticeNameCells {
					t.Errorf("notice name for %s = %q, want it within %d cells and ending %q", id, got, NoticeNameCells, suffix)
				}
				dashboard.ApplyUIRequest(wiretypes.UiRequest{
					FromSessionID: &id,
					Action:        wiretypes.UiActionPaneSize{Pane: wiretypes.UiPaneSessions, Size: core.PaneSizeStandard},
				})
				if got, _ := dashboard.Notice(); !strings.Contains(got, dashboard.SessionNoticeTitle(id)+" set the") {
					t.Errorf("request notice for %s = %q", id, got)
				}
				for _, width := range []int{40, 24, 12} { // 12 leaves room for the ID alone
					if got := rowLine(id, width); !strings.Contains(got, core.ShortID(id)) || chat.RawLine(got).Width() > width {
						t.Errorf("row for %s at %d cells = %q, want it to show the short ID", id, width, got)
					}
				}
			}
			if noticeName(firstID) == noticeName(secondID) {
				t.Errorf("both sessions are named %q in notices", noticeName(firstID))
			}

			// Control: without a peer of the same name, the first session
			// goes back to its plain title.
			renamed, removed := *dashboard.state.Get(), *dashboard.state.Get()
			peer, _ := renamed.Sessions.Get(secondID)
			other := "Something else entirely"
			peer.SessionTitleOverride = &other
			renamed.Sessions.Insert(secondID, peer)
			removed.Sessions.Remove(secondID)
			for label, state := range map[string]core.StateState{"renamed": renamed, "removed": removed} {
				dashboard.SetState(state)
				publishFixtureVerdicts(dashboard)
				if got, want := noticeName(firstID), FitSessionName(titles[0], NoticeNameCells); got != want {
					t.Errorf("peer %s: notice name = %q, want %q", label, got, want)
				}
				if got := rowLine(firstID, 40); strings.Contains(got, core.ShortID(firstID)) {
					t.Errorf("peer %s: row = %q, want no short ID", label, got)
				}
			}
		})
	}
}

// A new peer can match either form of an ID-only session. Archiving the
// peer must retire its suffix without changing the original ID.
func TestSessionNamesTrackPeersOfAnIDOnlySession(t *testing.T) {
	first, peer := runningSession(), runningSession()
	first.ID, peer.ID = "11223344-0001", "55667788-0002"
	first.Title, first.SessionTitleOverride, first.ACPSessionTitle = "", nil, nil
	state := stateWith([]core.SessionRecord{first, peer}, nil)
	dashboard := NewDashboardState(config(), state, map[string]wiretypes.ProfileQuota{})
	for _, title := range []string{first.ID, core.ShortID(first.ID), core.ShortID(peer.ID)} {
		record := state.Sessions.GetMut(peer.ID)
		record.SessionTitleOverride = &title
		record.Archived = false
		dashboard.SetState(state)
		if got := dashboard.SessionNoticeTitle(first.ID); got != core.ShortID(first.ID) {
			t.Errorf("ID-only notice = %q", got)
		}
		want := title
		if title != core.ShortID(peer.ID) {
			want += " · " + core.ShortID(peer.ID)
		}
		if got := dashboard.SessionNoticeTitle(peer.ID); got != want {
			t.Errorf("peer notice = %q, want %q", got, want)
		}
		state.Sessions.GetMut(peer.ID).Archived = true
		dashboard.SetState(state)
		if got := dashboard.SessionNoticeTitle(peer.ID); got != title {
			t.Errorf("archived peer notice = %q, want %q", got, title)
		}
	}
}

func TestNarrowPriorityHeadersKeepCollidingSessionIDs(t *testing.T) {
	var sessions []core.SessionRecord
	var items []core.PriorityItem
	var cards []core.DecisionCard
	for _, id := range []string{"a1b2c3d4-0001", "e5f6a7b8-0002"} {
		s := runningSession()
		s.ID, s.Title = id, strings.Repeat("調査", 15)+id
		s.SessionTitleOverride, s.ACPSessionTitle = nil, nil
		sessions = append(sessions, s)
		card := decisionFixtureCard("decision-"+id, id)
		cards = append(cards, card)
		items = append(items, core.PriorityItem{ID: core.PriorityDecisionItemID(card.DecisionID), SessionID: id, Kind: core.PriorityKindDecision, DecisionID: card.DecisionID})
	}
	d := NewDashboardState(config(), stateWith(sessions, nil), map[string]wiretypes.ProfileQuota{})
	d.ShowPriority()
	setTestPriority(d, items, items)
	check := func(tab PriorityTab, count int) {
		t.Helper()
		d.SetPriorityTab(tab)
		lines := newRatatuiTestTerminal(34, 160).drawPriority(d, nil)
		text := strings.Join(lines, "\n")
		for _, s := range sessions {
			if strings.Count(text, core.ShortID(s.ID)) != count {
				t.Fatalf("expected %d headers with %s:\n%s", count, core.ShortID(s.ID), strings.TrimSpace(text))
			}
		}
	}
	check(PriorityTabActivity, 1)
	check(PriorityTabNotifications, 2) // group and loading decision
	d.SetDecisionCards(cards)
	check(PriorityTabNotifications, 2) // group and loaded decision
}
