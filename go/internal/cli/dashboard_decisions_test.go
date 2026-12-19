// Tests for Decision Card responses and alerts on the dashboard host (#1889).

package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func decisionsTestCard(id string) core.DecisionCard {
	return core.DecisionCard{
		DecisionID: id,
		SessionID:  "session-1",
		Status:     core.DecisionCardStatusOpen,
		Headline:   "Pick a backend",
		Options:    []core.DecisionOption{{ID: "pg", Label: "Postgres"}, {ID: "redis", Label: "Redis"}},
	}
}

// decisionsTestDashboard is a dashboard that alerts at once and has focus
// on the Notifications pane.
func decisionsTestDashboard(t *testing.T) *tui.DashboardState {
	t.Helper()
	dashboard := actionsPopulatedDashboard()
	config := core.DefaultConfig()
	config.Notify.DelaySeconds = 0
	dashboard.SetConfig(config)
	dashboard.SetCurrentSession(nil)
	return dashboard
}

func focusNotifications(t *testing.T, dashboard *tui.DashboardState) {
	t.Helper()
	dashboard.ShowPriority()
	for range 10 {
		if dashboard.Focus() == tui.FocusNotifications {
			return
		}
		dashboard.CycleFocus(false)
	}
	t.Fatalf("the Notifications pane never took focus: %v", dashboard.Focus())
}

func decisionsTestKey(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code, Text: string(code)}
}

// A card note travels to the daemon's respond endpoint as a note, off the
// caller's thread, and its failure comes back to the card with the draft
// intact. It is never a startup prompt.
func TestDecisionCardNoteIsRespondedOffTheLoopAndAFailureKeepsTheDraft(t *testing.T) {
	dashboard := decisionsTestDashboard(t)
	dashboard.SetDecisionCards(nil)
	dashboard.SetDecisionCards([]core.DecisionCard{decisionsTestCard("dec_1")})
	dashboard.SetPriority(&core.PriorityNotifications{Incarnation: "test", Items: []core.PriorityItem{{ID: core.PriorityDecisionItemID("dec_1"), SessionID: "session-1", Kind: core.PriorityKindDecision, DecisionID: "dec_1", Actions: core.PriorityActions{Skip: true, OpenSession: true}}}, Count: 1, WaitingSessionIDs: []string{"session-1"}}, nil)
	focusNotifications(t, dashboard)
	dashboard.SetPriorityTab(tui.PriorityTabNotifications)
	for _, character := range "use pg" {
		dashboard.HandleKey(decisionsTestKey(character))
	}
	steer := func() (tui.DashboardActionRespondDecision, bool) {
		dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab}) // Ask
		dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab}) // Steer
		action, ok := dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionRespondDecision)
		return action, ok
	}
	action, ok := steer()
	if !ok {
		t.Fatal("a card note is a decision response, not a notification reply")
	}
	if action.Kind != core.DecisionResponseKindNote || action.Note != "use pg" || action.OptionID != "" ||
		action.SessionID != "session-1" || action.DecisionID != "dec_1" {
		t.Fatalf("action %#v", action)
	}

	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	release := make(chan struct{})
	reached := make(chan struct{})
	spawnDecisionResponseWith(action.DecisionID, action.CommandID, updates, tracker, func(context.Context) error {
		close(reached)
		<-release
		return &client.HttpApiError{Status: http.StatusConflict, Message: "resume it before sending a message"}
	})
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the response never left the loop")
	}
	if _, ready, _ := updates.TryRecv(); ready {
		t.Fatal("the loop was handed an answer before the daemon gave one")
	}
	// While delivery is in flight the disabled buttons leave the Tab order.
	dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
	if dashboard.Focus() == tui.FocusPriorityButton {
		t.Fatal("an action is still reachable while delivery is in flight")
	}
	focusNotifications(t, dashboard)
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	received, ok := updates.Recv(ctx)
	if !ok {
		t.Fatal("no outcome reported")
	}
	update, ok := received.(dashboardIoUpdateDecisionResponse)
	if !ok || update.decisionID != "dec_1" || update.commandID != action.CommandID || update.err == nil {
		t.Fatalf("update %#v", received)
	}
	applyDecisionResponse(dashboard, update)
	retry, ok := steer()
	if !ok || retry.Note != "use pg" || retry.Kind != core.DecisionResponseKindNote {
		t.Fatalf("the draft was lost after a failure: %#v", retry)
	}
}

// A response for a card that is gone is still reported rather than dropped.
func TestUnclaimedDecisionResponseFailureIsReported(t *testing.T) {
	dashboard := actionsPopulatedDashboard()
	applyDecisionResponse(dashboard, dashboardIoUpdateDecisionResponse{
		decisionID: "dec_gone", commandID: "x", err: errors.New("daemon unreachable"),
	})
	notice, ok := dashboard.Notice()
	if !ok || notice != "Could not answer a decision card: daemon unreachable" {
		t.Fatalf("notice %q %v", notice, ok)
	}
}

// Cards open at attach do not alert, a new decision id alerts once, and an
// append that republishes the card does not alert again.
func TestDecisionCardFeedAlertsOncePerDecisionID(t *testing.T) {
	dashboard := decisionsTestDashboard(t)
	watch := async.NewWatchCell([]core.DecisionCard{decisionsTestCard("dec_old")})
	feed := daemonfeed.NewFeed[[]core.DecisionCard](daemonfeed.NewWatchSource(watch))
	dashboard.SetDecisionCards(watch.Borrow())
	dashboard.SetAlertEvents(0, nil)

	publish := func(cards ...core.DecisionCard) {
		watch.SendReplace(cards)
		drainDecisionCards(feed, dashboard)
	}
	publish(decisionsTestCard("dec_old"), decisionsTestCard("dec_new"))
	dashboard.SetAlertEvents(1, []wiretypes.AlertEvent{{Sequence: 1, Identity: "decision:dec_new", Destination: "session-1", Kind: core.NotificationKindNeedsInput, Text: "Pick a backend"}})
	events := dashboard.NotificationEvents()
	if len(events) != 1 || events[0].SessionID != "session-1" || events[0].Body != "Pick a backend" {
		t.Fatalf("events %+v", events)
	}
	appended := decisionsTestCard("dec_new")
	appended.ContextQA = []core.DecisionQA{{ID: "q", Question: "Why?", Answer: "Because."}}
	publish(decisionsTestCard("dec_old"), appended)
	if events := dashboard.NotificationEvents(); len(events) != 0 {
		t.Fatalf("an append alerted again: %+v", events)
	}
}

func TestDecisionDrainPreservesAcceptedPublicationOrder(t *testing.T) {
	state := core.NewStateState()
	state.Sessions.Insert("session-1", core.SessionRecord{ID: "session-1", Title: "Worker", State: core.SessionStateRunning})
	dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	dashboard.SetNotificationCards(&cards)
	first, second := decisionsTestCard("first"), decisionsTestCard("second")
	first.Headline, first.CreatedAtMs = "First observed decision", 200_000
	second.Headline, second.CreatedAtMs = "Later observed decision", 1
	watch := async.NewWatchCell([]core.DecisionCard(nil))
	feed := daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))
	watch.SendReplace([]core.DecisionCard{first})
	accepted, ok := feed.Wait(context.Background())
	if !feed.Accept(accepted, ok) {
		t.Fatal("first decision publication not accepted")
	}
	watch.SendReplace([]core.DecisionCard{first, second})
	drainDecisionCards(feed, dashboard)
	dashboard.SetPriority(nil, &core.PriorityActivity{Incarnation: "test", HighWaterSeq: 2, Items: []core.PriorityItem{
		{ID: core.PriorityDecisionItemID(first.DecisionID), Seq: 1, UnreadSeq: 1, SessionID: first.SessionID, Kind: core.PriorityKindDecision, DecisionID: first.DecisionID, Headline: first.Headline},
		{ID: core.PriorityDecisionItemID(second.DecisionID), Seq: 2, UnreadSeq: 2, SessionID: second.SessionID, Kind: core.PriorityKindDecision, DecisionID: second.DecisionID, Headline: second.Headline},
	}})
	dashboard.ShowPriority()
	terminal := newDashboardTerminal(120, 35)
	terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, nil, nil, false) })
	firstRow, secondRow := -1, -1
	for row, line := range terminal.rows() {
		separator := strings.Index(line, "││")
		if separator < 0 {
			continue
		}
		viewport := line[separator+len("││"):]
		if strings.Contains(viewport, first.Headline) {
			firstRow = row
		}
		if strings.Contains(viewport, second.Headline) {
			secondRow = row
		}
	}
	if firstRow < 0 || secondRow < 0 || firstRow >= secondRow {
		t.Fatalf("decision Activity order is %d then %d:\n%s", firstRow, secondRow, strings.Join(terminal.rows(), "\n"))
	}
}
