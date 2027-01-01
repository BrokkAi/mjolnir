package tui

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Two sessions whose titles agree in the first 40 cells are told apart by
// their short IDs. The one-row footer of the dashboard and of the focused
// composer must keep that ID when it has to clip the notice, at every width
// the window is resized through.
func TestFooterNoticesKeepTheShortIDOfASessionNameWhenClipped(t *testing.T) {
	const firstID, secondID = "a1b2c3d4-0001", "e5f6a7b8-0002"
	titles := [2]string{
		"Investigate the flaky checkpoint restore in CI, run A",
		"Investigate the flaky checkpoint restore in CI, run B",
	}
	build := func() (*DashboardState, map[string]*chat.ActiveChat) {
		state := core.StateState{Version: core.StateVersion}
		for i, id := range []string{firstID, secondID} {
			session := runningSession()
			session.ID, session.Title = id, titles[i]
			session.SessionTitleOverride, session.ACPSessionTitle = nil, nil
			session.UpdatedAt = "2026-08-09T01:00:00Z"
			state.EnvironmentOwners.Insert(id, id)
			state.Sessions.Insert(id, session)
		}
		dashboard := NewDashboardState(config(), state, map[string]wiretypes.ProfileQuota{})
		publishFixtureVerdicts(dashboard)
		dashboard.quotaProviders.settle()
		serveAttention(dashboard, []string{firstID}, core.SessionAttentionIdle)
		sessionID := firstID
		dashboard.navigation.assign(dashboard.FocusedPane(), &sessionID)
		fixture := client.NewReplacementSessionTestFixture(firstID, 1)
		chats := map[string]*chat.ActiveChat{firstID: chat.ActiveChatOpen(
			fixture.Stopped, "hel", nil, fixture.Control, chat.SessionHeaderIdentity{}, "", dashboard.notices,
		)}
		return dashboard, chats
	}
	footer := func(dashboard *DashboardState, chats map[string]*chat.ActiveChat, width int) string {
		buffer, _ := combinedDraw(width, 40, func(frame *chat.Frame) {
			renderCombinedForTest(frame, dashboard, chats, map[PaneId]string{}, false)
		})
		lines := bufferLines(buffer)
		return strings.TrimRight(lines[len(lines)-1], " ")
	}

	notices := map[string]func(*DashboardState){
		"unreachable": func(d *DashboardState) {
			d.ReportSessionUnreachable(secondID)
		},
		// The second failure lands within the display time of the first, so
		// the bar counts them and shows the latest one.
		"stacked failures": func(d *DashboardState) {
			d.ReportNotificationReplyFailure(firstID, "hello", "offline", "Try again.")
			d.ReportNotificationReplyFailure(secondID, "hello", "offline", "Try again.")
		},
	}
	for noticeName, report := range notices {
		for _, focusPrompt := range []bool{false, true} {
			name := noticeName + "/bare"
			if focusPrompt {
				name = noticeName + "/composer"
			}
			t.Run(name, func(t *testing.T) {
				dashboard, chats := build()
				if focusPrompt {
					dashboard.focus = FocusPrompt
				}
				report(dashboard)
				for _, width := range []int{70, 120, 80} { // resized narrow, wide, then in between
					got := footer(dashboard, chats, width)
					if !strings.Contains(got, core.ShortID(secondID)) || chat.RawLine(got).Width() > width {
						t.Errorf("footer at %d cells = %q, want it to show the short ID %q", width, got, core.ShortID(secondID))
					}
				}
			})
		}
	}
}
