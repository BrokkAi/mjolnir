package cli

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func startupQuickReplyDashboard(kind string) *tui.DashboardState {
	dashboard := populatedDashboard()
	switch kind {
	case "Answer":
		entry := core.ActivityFeedEntry{
			Seq:       1,
			SessionID: "session-1",
			Kind:      core.ActivityCompletion,
			Completion: &core.NotificationStackEntry{
				CompletedOrdinal: 7,
				CompletedAtMs:    10,
				Kind:             core.NotificationKindImportant,
				Message:          core.EntryMessageNone{},
				Relevance:        &core.TurnRelevance{Answer: true},
			},
		}
		dashboard.SetActivityFeed(&core.ActivityFeed{
			Revision:     1,
			HighWaterSeq: 1,
			Entries:      []core.ActivityFeedEntry{entry},
			Answers:      []core.ActivityFeedEntry{entry},
		})
	case "WorkComplete":
		verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
		verdicts.Insert("session-1", wiretypes.SessionVerdict{WorkComplete: &core.WorkCompleteNotice{
			EpisodeID:   "episode-1",
			IdleSinceMs: 10,
		}})
		dashboard.SetSessionVerdicts(verdicts)
	}
	dashboard.SetPriorityTab(tui.PriorityTabDecisions)
	dashboard.FocusSessions()
	dashboard.ShowPriority()
	dashboard.HandleKey(pressKey(tea.KeyTab))
	for _, ch := range "Quick response" {
		dashboard.HandleKey(tea.KeyPressMsg{Code: ch, Text: string(ch)})
	}
	return dashboard
}

func TestStartupPromptQuickReplyReturnsFollowUpDismissal(t *testing.T) {
	for _, kind := range []string{"Answer", "WorkComplete"} {
		for _, refused := range []bool{false, true} {
			name := kind + "/Accepted"
			if refused {
				name = kind + "/Refused"
			}
			t.Run(name, func(t *testing.T) {
				dashboard := startupQuickReplyDashboard(kind)
				action, ok := dashboard.HandleKey(pressKey(tea.KeyEnter)).(tui.DashboardActionNotificationReply)
				if !ok {
					t.Fatal("quick reply submission")
				}
				prompt := action.Prompt
				var pending startupPrompts
				pending.insertPending(action.SessionID, prompt.CommandID, waitingPrompt(prompt, nil, false, 0))
				var outcome wiretypes.StartupPromptOutcome = wiretypes.StartupPromptOutcomeAccepted{}
				if refused {
					outcome = wiretypes.StartupPromptOutcomeRefused{
						EncodedDraft: prompt.Payload.EncodeDraft(),
						Reason:       "reply rejected",
					}
				}
				dismissals := pending.applyOutcomes(action.SessionID, map[string]wiretypes.StartupPromptOutcome{
					prompt.CommandID: outcome,
				}, dashboard, map[string]*chat.ActiveChat{})
				if refused {
					if len(dismissals) != 0 {
						t.Fatalf("refused reply dismissals = %#v", dismissals)
					}
					return
				}
				if len(dismissals) != 1 {
					t.Fatalf("accepted reply dismissals = %#v", dismissals)
				}
				dismissal := dismissals[0]
				if dismissal.SessionID != "session-1" || !dismissal.Quiet {
					t.Fatalf("dismissal = %#v", dismissal)
				}
				switch kind {
				case "Answer":
					want := core.NotificationDismissalAnswer{CompletedOrdinal: 7}
					if dismissal.Target != want {
						t.Fatalf("answer target = %#v", dismissal.Target)
					}
				case "WorkComplete":
					want := core.NotificationDismissalWorkComplete{EpisodeID: "episode-1"}
					if dismissal.Target != want {
						t.Fatalf("work-complete target = %#v", dismissal.Target)
					}
				}
			})
		}
	}
}
