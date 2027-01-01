// Tests for Decision Cards in the Notifications pane (#1889).

package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// decisionFixtureNow is the fixed render clock paired with decisionFixtureCard
// so consecutive fixture cards share an exact CreatedAtMs instead of racing
// across millisecond boundaries.
var decisionFixtureNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func decisionFixtureCard(id, sessionID string) core.DecisionCard {
	return core.DecisionCard{
		DecisionID:     id,
		SessionID:      sessionID,
		Status:         core.DecisionCardStatusOpen,
		CreatedAtMs:    decisionFixtureNow.Add(-5*time.Minute - 20*time.Second).UnixMilli(),
		Headline:       "Which storage backend should the cache use?",
		Summary:        "Both pass the load test; they differ in what they cost to run.",
		Recommendation: "Postgres, because it is one fewer service to operate.",
		Options: []core.DecisionOption{
			{ID: "postgres", Label: "Use Postgres", Consequence: "No new service; p99 is 4 ms slower.", Recommended: true},
			{ID: "redis", Label: "Use Redis", Consequence: "Faster, but adds a service to run."},
			{ID: "defer", Label: "Decide later", Consequence: "Blocks the migration."},
		},
		Evidence: []core.DecisionEvidenceBlock{
			core.DecisionEvidenceTable{
				Title:   "Load test",
				Headers: []string{"Backend", "p50", "p99"},
				Rows:    [][]string{{"Postgres", "2 ms", "14 ms"}, {"Redis", "1 ms", "10 ms"}},
				Note:    "1M keys, 8 clients.",
			},
			core.DecisionEvidenceMarkdown{Title: "Notes", Text: "# Risk\nRedis needs a **new** on-call runbook."},
		},
		ContextQA: []core.DecisionQA{
			{ID: "cost", Question: "What does Redis cost per month?", Answer: "About $180 for the smallest HA pair.", Citation: "infra/pricing.md"},
			{ID: "rollback", Question: "Can we roll back?", Answer: "Yes, within a release."},
		},
	}
}

// decisionFixtureDashboard has the published notification cards of
// publishedDashboard, a working session "d1" and an idle session "d2" with
// open Decision Cards, and a failed session "f1" that also has one.
func decisionFixtureDashboard() *DashboardState {
	dashboard := publishedDashboard()
	dashboard.nowFunc = func() time.Time { return decisionFixtureNow }
	for _, fixture := range []struct {
		id, title string
		attention core.SessionAttention
		working   bool
	}{
		{"d1", "Migrate the cache", core.SessionAttentionWorking, true},
		{"d2", "Refactor billing", core.SessionAttentionIdle, false},
		{"f1", "Broken build", core.SessionAttentionFailed, false},
	} {
		session := runningSession()
		session.ID = fixture.id
		session.Title = fixture.title
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(fixture.id, session)
		serveAttention(dashboard, []string{fixture.id}, fixture.attention)
		verdict := dashboard.verdict(fixture.id)
		verdict.Working = fixture.working
		verdict.LiveDashboard = true
		dashboard.sessionVerdicts.Mut().Insert(fixture.id, verdict)
	}
	dashboard.config.Mut().Notify.Mode = core.NotifyModeSystem
	dashboard.config.Mut().Notify.DelaySeconds = 0
	setDecisionCardsForTest(dashboard, nil)
	return dashboard
}

func entryIDs(dashboard *DashboardState) []string {
	var ids []string
	for _, entry := range dashboard.priorityDeck() {
		if id := entry.decisionID(); id != "" {
			ids = append(ids, id)
		} else {
			ids = append(ids, entry.item.SessionID)
		}
	}
	return ids
}

func typeDecisionText(dashboard *DashboardState, text string) {
	for _, character := range text {
		dashboard.HandleKey(key(character))
	}
}

func tabDecisionAction(d *DashboardState, tabs int) DashboardAction {
	for range tabs {
		d.HandleKey(key(tea.KeyTab))
	}
	return d.HandleKey(key(tea.KeyEnter))
}

func TestDecisionCardsLeadNotificationsAndSkipIsForTheDecisionsTab(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionFixtureCard("dec_1", "d1"), decisionFixtureCard("dec_2", "d2")})
	got := entryIDs(dashboard)
	want := []string{"f1", "i1", "q1", "q1", "dec_2", "dec_1"}
	if !slices.Equal(got, want) {
		t.Fatalf("entries %q, want cards ahead of the unchanged notifications %q", got, want)
	}

	// Activity keeps the order things happened in and offers no Skip, so
	// nothing moves there.
	dashboard.HandleKey(altKey('s'))
	if got = entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("after Skip on Activity %q, want %q", got, want)
	}
	// The Decisions tab defers the card behind the others.
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.HandleKey(altKey('s'))
	// q1's published elicitation sits on Decisions too, in its own session
	// group; the skipped dec_1 falls behind every unskipped group.
	if got, want := entryIDs(dashboard), []string{"dec_1", "q1", "dec_2"}; !slices.Equal(got, want) {
		t.Fatalf("after Skip on Decisions %q, want %q", got, want)
	}
	dashboard.SetPriorityTab(PriorityTabActivity)

	dashboard.state.Mut().Sessions.GetMut("d2").NotificationsIgnored = true
	projectTestPriority(dashboard)
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("muted session's card missing: %q", got)
	}
}

func TestDecisionCardOptionsNeedExplicitConfirmation(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionFixtureCard("dec_1", "d1")})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID("dec_1")))
	dashboard.focus = FocusNotifications

	// Typing a note first: digits belong to the editor, not the choice.
	typeDecisionText(dashboard, "a1")
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); chosen {
		t.Fatal("a digit typed into a draft chose an option")
	}
	if got := dashboard.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != "a1" {
		t.Fatalf("draft %q", got)
	}
	dashboard.decisionReplyMut("dec_1", "d1").editor.ClearDraft()

	// Scrolling and drawing never submit.
	for range 3 {
		dashboard.scrollNotification(1)
		drawn(dashboard, 120, 40)
	}
	requireDashboardAction(t, dashboard.HandleKey(altKey('2')), DashboardActionNone{}, "choosing is not submitting")
	option, index, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1"))
	if !chosen || option.ID != "redis" || index != 1 {
		t.Fatalf("selected %v %d %v", option, index, chosen)
	}

	action, ok := tabDecisionAction(dashboard, 1).(DashboardActionRespondDecision)
	if !ok {
		t.Fatal("Enter confirms the chosen option")
	}
	if action.SessionID != "d1" || action.DecisionID != "dec_1" || action.Kind != core.DecisionResponseKindOption || action.OptionID != "redis" {
		t.Fatalf("action %#v", action)
	}
	requireDashboardAction(t, dashboard.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "one response in flight at a time")
	dashboard.scrollPriorityTo(0, true)
	if text := strings.Join(drawn(dashboard, 120, 40), "\n"); !strings.Contains(text, "Sending your answer…") || !strings.Contains(text, "Sending…") {
		t.Fatalf("in-flight state not shown:\n%s", text)
	}

	// A conflict is reported on the card and the option can be chosen again.
	conflict := &client.HttpApiError{Status: http.StatusConflict, Message: "decision card already answered differently"}
	if !dashboard.DecisionResponseFinished("dec_1", action.CommandID, conflict) {
		t.Fatal("the failure belongs to the card's response")
	}
	if text := strings.Join(drawn(dashboard, 120, 40), "\n"); !strings.Contains(text, "Not sent — decision card already answered differently") {
		t.Fatalf("conflict not shown:\n%s", text)
	}
	if dashboard.DecisionResponseFinished("dec_1", action.CommandID, nil) {
		t.Fatal("a response finishes once")
	}
	dashboard.HandleKey(altKey('3'))
	dashboard.HandleKey(altKey('3'))
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); chosen {
		t.Fatal("choosing the same option again clears it")
	}

	// Clicking an option only highlights it; Confirm sends it with the note.
	typeDecisionText(dashboard, "ship it")
	drawn(dashboard, 120, 40)
	requireDashboardAction(t, dashboard.activateSurfaceControl(SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlOption, Index: 0}),
		DashboardActionNone{}, "clicking an option does not submit")
	confirm, ok := dashboard.activateSurfaceControl(SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlConfirm}).(DashboardActionRespondDecision)
	if !ok || confirm.OptionID != "postgres" || confirm.Note != "ship it" || confirm.Kind != core.DecisionResponseKindOption {
		t.Fatalf("confirm %#v", confirm)
	}
	if !dashboard.DecisionResponseFinished("dec_1", confirm.CommandID, nil) {
		t.Fatal("success finishes the response")
	}
	if got := dashboard.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != "" {
		t.Fatalf("a sent note stays in the draft: %q", got)
	}
	// A control drawn for another card is dropped.
	requireDashboardAction(t, dashboard.activateSurfaceControl(SurfaceControlDecision{DecisionID: "dec_other", Kind: decisionControlConfirm}),
		DashboardActionNone{}, "stale control")
}

func TestDecisionCardQuickReplyAndDismissNeverBecomeAPrompt(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionFixtureCard("dec_1", "d1"), decisionFixtureCard("dec_2", "d2")})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications

	typeDecisionText(dashboard, "first")
	dashboard.HandleKey(altKey('['))
	typeDecisionText(dashboard, "second")
	// Stepping back brings the first card to the front.
	dashboard.HandleKey(altKey(']'))
	if got := dashboard.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != "first" {
		t.Fatalf("draft after switching cards %q", got)
	}
	if got := dashboard.decisionReplyMut("dec_2", "d2").editor.SingleLinePromptText(); got != "second" {
		t.Fatalf("other card's draft %q", got)
	}
	// An unrelated republish keeps unsent text.
	appended := decisionFixtureCard("dec_1", "d1")
	appended.ContextQA = append(appended.ContextQA, core.DecisionQA{ID: "extra", Question: "More?", Answer: "More."})
	setDecisionCardsForTest(dashboard, []core.DecisionCard{appended, decisionFixtureCard("dec_2", "d2")})
	if got := dashboard.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != "first" {
		t.Fatalf("draft after a refresh %q", got)
	}

	requireDashboardAction(t, dashboard.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "Enter in the field")
	switch tabDecisionAction(dashboard, 2).(type) {
	case DashboardActionRespondDecision:
	case DashboardActionNotificationReply:
		t.Fatal("a card reply must not be a notification reply or startup prompt")
	default:
		t.Fatal("Enter sends the note")
	}
	dashboard.DecisionResponseFinished("dec_1", dashboard.notifications.decisions.inFlight["dec_1"].commandID, fmt.Errorf("daemon unreachable"))
	note, ok := tabDecisionAction(dashboard, 2).(DashboardActionRespondDecision)
	if !ok || note.Kind != core.DecisionResponseKindNote || note.Note != "first" || note.OptionID != "" || note.DecisionID != "dec_1" || note.SessionID != "d1" {
		t.Fatalf("note %#v", note)
	}
	if got := dashboard.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != "first" {
		t.Fatalf("a failed or in-flight note is kept in the draft: %q", got)
	}
	dashboard.DecisionResponseFinished("dec_1", note.CommandID, fmt.Errorf("daemon unreachable"))

	dismiss, ok := dashboard.notificationAction(CommandIdNotificationClear).(DashboardActionRespondDecision)
	if !ok || dismiss.Kind != core.DecisionResponseKindDismiss || dismiss.DecisionID != "dec_1" || dismiss.Note != "" {
		t.Fatalf("dismiss %#v", dismiss)
	}
	requireDashboardAction(t, dashboard.notificationAction(CommandIdNotificationClear), DashboardActionNone{}, "dismiss is in flight")
}

func TestDecisionCardOffersActions(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d2")
	setDecisionCardsForTest(dashboard, []core.DecisionCard{card})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications
	dashboard.HandleKey(altKey('1'))
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); !chosen {
		t.Fatal("option was not chosen")
	}
	text := strings.Join(drawn(dashboard, 120, 70), "\n")
	if strings.Contains(text, "resume to answer") {
		t.Fatal("decision offered a suspended action")
	}
}

func TestDecisionCardContextOpensInlineWithoutSubmitting(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionFixtureCard("dec_1", "d2")})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications

	if text := strings.Join(drawn(dashboard, 120, 50), "\n"); strings.Contains(text, "infra/pricing.md") {
		t.Fatal("context starts collapsed")
	}
	requireDashboardAction(t, dashboard.HandleKey(altKey('q')), DashboardActionNone{})
	requireDashboardAction(t, dashboard.HandleKey(key('1')), DashboardActionNone{})
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); chosen {
		t.Fatal("?1 chose option 1")
	}
	text := strings.Join(drawn(dashboard, 120, 50), "\n")
	for _, want := range []string{"About $180 for the smallest HA pair.", "infra/pricing.md"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
	dashboard.activateSurfaceControl(SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlQA, Index: 0})
	if text := strings.Join(drawn(dashboard, 120, 50), "\n"); strings.Contains(text, "infra/pricing.md") {
		t.Fatal("a second toggle collapses it")
	}
}

func TestOpenDecisionCardsShowTheQuestionBadgeWithoutMaskingFailure(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	serveAttention(dashboard, []string{"d1", "d2"}, core.SessionAttentionNeedsInput)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{
		decisionFixtureCard("dec_1", "d1"),
		decisionFixtureCard("dec_2", "d2"),
		decisionFixtureCard("dec_3", "f1"),
	})
	for _, test := range []struct {
		session string
		want    AttentionLevel
	}{
		{"d1", AttentionLevelWaiting}, // working
		{"d2", AttentionLevelWaiting}, // idle
		{"f1", AttentionLevelFailed},  // × stays
		{"q1", AttentionLevelWaiting}, // legacy needs_input
		{"i1", AttentionLevelImportant},
	} {
		if got := dashboard.AttentionLevel(test.session); got != test.want {
			t.Errorf("%s attention %v, want %v", test.session, got, test.want)
		}
	}
	setDecisionCardsForTest(dashboard, nil)
	serveAttention(dashboard, []string{"d2"}, core.SessionAttentionIdle)
	if got := dashboard.AttentionLevel("d2"); got != AttentionLevelIdle {
		t.Errorf("answered card left the badge: %v", got)
	}
}

func TestDecisionDurableAlerts(t *testing.T) {
	for _, scenario := range []string{"immediate", "open", "removed", "muted", "visible"} {
		t.Run(scenario, func(t *testing.T) {
			d := decisionFixtureDashboard()
			d.notificationCards = nil
			d.SetCurrentSession(nil)
			if scenario != "immediate" {
				d.config.Mut().Notify.DelaySeconds = 5
			}
			d.SetAlertEvents(0, nil)
			card := decisionFixtureCard("dec_1", "d1")
			setDecisionCardsForTest(d, []core.DecisionCard{card})
			d.SetAlertEvents(1, []wiretypes.AlertEvent{{Sequence: 1, Identity: "decision:dec_1", Destination: "d1", Kind: core.NotificationKindNeedsInput, Text: card.Headline}})
			if scenario != "immediate" && len(d.NotificationEvents()) != 0 {
				t.Fatal("alert ignored delay")
			}
			switch scenario {
			case "removed":
				d.SetDecisionCards(nil)
			case "muted":
				d.state.Mut().Sessions.GetMut("d1").NotificationsIgnored = true
			case "visible":
				id := "d1"
				d.SetCurrentSession(&id)
				// The fixture shows Priority, which hides the conversation.
				d.ShowSession()
			}
			got := d.notificationEventsAt(time.Now().Add(10 * time.Second))
			want := 0
			if scenario == "immediate" || scenario == "open" {
				want = 1
			}
			if len(got) != want {
				t.Fatalf("alerts %+v, want %d", got, want)
			}
			card.ContextQA = append(card.ContextQA, core.DecisionQA{ID: "more"})
			setDecisionCardsForTest(d, []core.DecisionCard{card})
			if got := d.notificationEventsAt(time.Now().Add(10 * time.Second)); len(got) != 0 {
				t.Fatalf("duplicate: %+v", got)
			}
		})
	}
}

func TestDecisionLiteralAndShortcuts(t *testing.T) {
	for _, input := range []string{"2 weeks should be enough", "? why not sqlite"} {
		d := decisionFixtureDashboard()
		setDecisionCardsForTest(d, []core.DecisionCard{decisionFixtureCard("dec_1", "d1")})
		d.ShowPriority()
		d.SetPriorityTab(PriorityTabNotifications)
		d.focus = FocusNotifications
		typeDecisionText(d, input)
		if got := d.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText(); got != input {
			t.Fatalf("draft %q", got)
		}
		if d.notifications.decisions.qaArmed != "" || len(d.notifications.decisions.expanded) != 0 {
			t.Fatal("context changed")
		}
		if _, _, chosen := d.selectedDecisionOption(d.decisionCard("dec_1")); chosen {
			t.Fatal("option selected")
		}
		action, ok := tabDecisionAction(d, 2).(DashboardActionRespondDecision)
		if !ok || action.Kind != core.DecisionResponseKindNote || action.OptionID != "" || action.Note != input {
			t.Fatalf("action %#v", action)
		}
	}
	d := decisionFixtureDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionFixtureCard("dec_1", "d1")})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	typeDecisionText(d, "note")
	d.HandleKey(altKey('2'))
	d.HandleKey(altKey('2'))
	if _, _, chosen := d.selectedDecisionOption(d.decisionCard("dec_1")); chosen {
		t.Fatal("option not cleared")
	}
	d.HandleKey(altKey('q'))
	d.HandleKey(key('1'))
	if !d.notifications.decisions.expanded["dec_1"]["id:cost"] {
		t.Fatal("context not opened")
	}
	d.HandleKey(altKey('q'))
	d.HandleKey(key(tea.KeyEscape))
	if d.notifications.decisions.qaArmed != "" || d.focus != FocusNotifications {
		t.Fatal("escape did not cancel")
	}
	d.HandleKey(altKey('2'))
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "Enter with an option and draft")
	action, ok := tabDecisionAction(d, 3).(DashboardActionRespondDecision)
	if !ok || action.OptionID != "redis" || action.Note != "note" {
		t.Fatalf("action %#v", action)
	}
}

func TestDecisionContextKeysRemainIndependent(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	card.ContextQA = []core.DecisionQA{{ID: "duplicate"}, {ID: "duplicate"}, {}, {}, {ID: "unique"}}
	for i := range card.ContextQA {
		d.toggleDecisionContext(&card, i)
		if !d.notifications.decisions.expanded[card.DecisionID][decisionQAKey(card.ContextQA, i)] {
			t.Fatalf("item %d did not open", i)
		}
	}
	d.toggleDecisionContext(&card, 0)
	d.toggleDecisionContext(&card, 2)
	for _, i := range []int{1, 3, 4} {
		if !d.notifications.decisions.expanded[card.DecisionID][decisionQAKey(card.ContextQA, i)] {
			t.Fatalf("item %d changed", i)
		}
	}
	card.ContextQA = append(card.ContextQA, core.DecisionQA{ID: "appended"})
	if !d.notifications.decisions.expanded[card.DecisionID][decisionQAKey(card.ContextQA, 4)] {
		t.Fatal("unique ID lost after append")
	}
}

// The checked-in golden: Decision Cards on the Notifications tab with their
// evidence, options and context, the Sessions `?` badge beside a failed
// session that keeps its `×`, and multiple cards.
func TestGoldenDecisionCards(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	now := decisionFixtureNow
	primary := decisionFixtureCard("dec_1", "d1")
	primary.Kind = core.DecisionCardKindReviewCheckin
	primary.ReviewRound = 3
	primary.UserQuestions = []core.DecisionUserQuestion{{Question: "What changes?"}}
	primary.CreatedAtMs = now.Add(-5*time.Minute - 10*time.Second).UnixMilli()
	second := decisionFixtureCard("dec_2", "d2")
	second.CreatedAtMs = now.Add(-5*time.Minute - 20*time.Second).UnixMilli()
	failed := decisionFixtureCard("dec_3", "f1")
	failed.CreatedAtMs = now.Add(-5*time.Minute - 30*time.Second).UnixMilli()
	failed.Headline = "Retry the flaky build?"
	failed.Evidence = append(failed.Evidence,
		core.DecisionEvidenceImage{Title: "Dashboard", ArtifactID: "img0", Path: "out/dashboard.png"},
		core.DecisionEvidenceImagePair{Title: "Latency", Left: core.DecisionImageRef{ArtifactID: "img1", Path: "out/before.png", Label: "Before"}, Right: core.DecisionImageRef{ArtifactID: "img2", Path: "out/after.png"}})
	failed.Artifacts = []core.DecisionArtifact{{ArtifactID: "img0", Status: core.DecisionArtifactStatusPending}, {ArtifactID: "img1", Status: core.DecisionArtifactStatusReady}, {ArtifactID: "img2", Status: core.DecisionArtifactStatusFailed, Error: "file missing"}}
	serveAttention(dashboard, []string{"d1", "d2"}, core.SessionAttentionNeedsInput)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{primary, second, failed})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications

	var output strings.Builder
	renderAppendDashboardGolden(&output, "decision cards on the Notifications tab", 120, 60, dashboard)

	dashboard.HandleKey(altKey('2'))
	dashboard.HandleKey(altKey('q'))
	dashboard.HandleKey(key('1'))
	typeDecisionText(dashboard, "Prefer the cheaper one.")
	renderAppendDashboardGolden(&output, "option 2 chosen, ?1 open, note typed", 120, 60, dashboard)

	dashboard.HandleKey(altKey('s'))
	renderAppendDashboardGolden(&output, "second card", 120, 60, dashboard)

	dashboard.HandleKey(altKey('s'))
	renderAppendDashboardGolden(&output, "failed session's card at a narrow width", 80, 85, dashboard)

	failed.Artifacts = slices.Clone(failed.Artifacts)
	failed.Artifacts[0].Status = core.DecisionArtifactStatusReady
	setDecisionCardsForTest(dashboard, []core.DecisionCard{primary, second, failed})
	var updated strings.Builder
	renderAppendDashboardGolden(&updated, "image copied", 80, 85, dashboard)
	if strings.Contains(updated.String(), "Copying image…") || strings.Count(updated.String(), "Loading image…") != 2 {
		t.Fatalf("stale image status:\n%s", updated.String())
	}

	failed.Artifacts = slices.Clone(failed.Artifacts)
	failed.Artifacts[2].Status = core.DecisionArtifactStatusReady
	setDecisionCardsForTest(dashboard, []core.DecisionCard{primary, second, failed})
	renderAppendDashboardGolden(&output, "loading images", 120, 80, dashboard)
	requests := dashboard.TakeDecisionImageRequests()
	if len(requests) != 3 {
		t.Fatalf("got %d image requests", len(requests))
	}
	for _, req := range requests {
		img, err := req.Load(previewFixture{})
		if err != nil {
			t.Fatal(err)
		}
		dashboard.ApplyDecisionImage(req, img, err)
	}
	renderAppendDashboardGolden(&output, "ready images", 120, 80, dashboard)
	typeDecisionText(dashboard, "zv")
	if draft := dashboard.decisionReplyMut(failed.DecisionID, failed.SessionID).editor.SingleLinePromptText(); draft != "zv" {
		t.Fatal(draft)
	}
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key('z'))
	if dashboard.notifications.decisions.images.zoom != failed.DecisionID {
		t.Fatal("zoom did not toggle")
	}
	renderAppendDashboardGolden(&output, "zoom images", 120, 80, dashboard)
	dashboard.HandleKey(key('z'))
	for _, enabled := range []bool{true, false} {
		if _, ok := dashboard.HandleKey(key('v')).(DashboardActionLoadWebAccess); !ok {
			t.Fatal("expected viewer request")
		}
		if enabled {
			ready := client.WebViewerAccessReady{ViewerURL: "https://host.ts.net/", ViewerCode: "123-456"}
			if link := dashboard.ApplyWebAccess(ready); link != "https://host.ts.net/#priority/decision:dec_3/img0/fit" {
				t.Fatal(link)
			}
			// The sign-in code stays on screen while the browser opens.
			renderAppendDashboardGolden(&output, "image opened with viewer code", 120, 48, dashboard)
			if link := dashboard.ApplyWebAccess(ready); link != "" {
				t.Fatalf("a refreshed viewer dialog opened the image again: %s", link)
			}
			dashboard.HandleKey(key(tea.KeyEscape))
		} else {
			if link := dashboard.ApplyWebAccess(client.WebViewerAccessUnavailable{Message: "Viewer disabled"}); link != "" {
				t.Fatal(link)
			}
			renderAppendDashboardGolden(&output, "viewer disabled", 120, 48, dashboard)
			// Recovering the viewer from that dialog still opens the image.
			if link := dashboard.ApplyWebAccess(client.WebViewerAccessReady{ViewerURL: "https://host.ts.net/"}); link != "https://host.ts.net/#priority/decision:dec_3/img0/fit" {
				t.Fatal(link)
			}
			dashboard.HandleKey(key(tea.KeyEscape))
		}
	}
	if len(dashboard.TakeDecisionImageRequests()) != 0 {
		t.Fatal("refetched ready image")
	}

	dashboard.HandleKey(altKey('s'))
	renderAppendDashboardGolden(&output, "every decision card skipped", 120, 44, dashboard)
	core.AssertGolden(t, "testdata", "decision-cards", output.String())
}

func TestDecisionEvidenceTableResponsive(t *testing.T) {
	text := func(lines []chat.Line, width int) string {
		t.Helper()
		var out strings.Builder
		for _, line := range lines {
			if line.Width() > width {
				t.Errorf("line width %d > %d: %q", line.Width(), width, line.String())
			}
			out.WriteString(line.String())
			out.WriteByte('\n')
		}
		return out.String()
	}
	t.Run("natural", func(t *testing.T) {
		table := core.DecisionEvidenceTable{Headers: []string{"ID", "Name"}, Rows: [][]string{{"1", "Alpha"}, {"2", "Beta"}}}
		got := text(decisionTableLines(table, 40), 40)
		want := "ID  Name\n──  ─────\n1   Alpha\n2   Beta\n"
		if got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	})
	t.Run("wrapped columns", func(t *testing.T) {
		token := "abcdefghijklmnopqrstuvwxyz0123456789"
		table := core.DecisionEvidenceTable{Headers: []string{"ID", "Description"}, Rows: [][]string{{"7", "beginning " + token + " tailword"}}}
		lines := decisionTableLines(table, 20)
		got := text(lines, 20)
		var column strings.Builder
		for _, line := range lines[2:] {
			str := line.String()
			if len(str) > 4 {
				column.WriteString(strings.TrimSpace(str[4:]))
			}
		}
		if len(lines) <= 3 || column.String() != "beginning "+token+"tailword" {
			t.Fatalf("lost wrapped content: %q (%q)", column.String(), got)
		}
	})
	t.Run("stacked", func(t *testing.T) {
		table := core.DecisionEvidenceTable{Headers: []string{"First", "Second", "Third", "Fourth", "Fifth"}, Rows: [][]string{{"alphavalue", "bravovalue", "charlievalue", "deltavalue", "echovalue"}, {"otherone", "othertwo"}}}
		for _, width := range []int{36, 20} {
			got := text(decisionTableLines(table, width), width)
			for _, word := range []string{"First", "Second", "Third", "Fourth", "Fifth", "alphavalue", "bravovalue", "charlievalue", "deltavalue", "echovalue", "otherone", "othertwo"} {
				if !strings.Contains(got, word) {
					t.Errorf("width %d missing %q: %s", width, word, got)
				}
			}
			headers := table
			headers.Rows = nil
			got = text(decisionTableLines(headers, width), width)
			for _, header := range table.Headers {
				if !strings.Contains(got, header) {
					t.Errorf("missing header %q: %s", header, got)
				}
			}
		}
	})
}

func TestDecisionEvidenceTableScrollRevealsValues(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	card.Evidence = []core.DecisionEvidenceBlock{core.DecisionEvidenceTable{Title: "Wide evidence", Headers: []string{"First", "Second", "Third", "Fourth", "Fifth"}, Rows: [][]string{{"alphaunique", "bravounique", "charlieunique", "deltaunique", "echounique"}}}}
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	initial := strings.Join(drawn(d, 80, 24), "\n")
	if strings.Contains(initial, "echounique") {
		t.Fatal("tail was already visible before scrolling")
	}
	var screens strings.Builder
	for range 80 {
		screens.WriteString(strings.Join(drawn(d, 80, 24), "\n"))
		screens.WriteByte('\n')
		d.scrollNotification(1)
	}
	got := screens.String()
	for _, word := range []string{"alphaunique", "bravounique", "charlieunique", "deltaunique", "echounique"} {
		if !strings.Contains(got, word) {
			t.Errorf("scroll never revealed %q", word)
		}
	}
}

// Steer sends only the draft, even with a highlighted option.
func TestDecisionQuickReplySendNeverConfirmsAHighlightedOption(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionFixtureCard("dec_1", "d1")})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications
	send := SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlSteer}
	click := func() DashboardAction {
		return dashboard.activateSurfaceControl(send)
	}
	enabled := func(control SurfaceControl) bool {
		t.Helper()
		drawn(dashboard, 120, 70)
		return dashboard.surfaceForm.IsEnabled(control)
	}

	requireDashboardAction(t, dashboard.HandleKey(altKey('2')), DashboardActionNone{}, "choosing is not submitting")
	confirm := SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlConfirm}
	if enabled(send) || !enabled(confirm) {
		t.Fatalf("with an option highlighted and no draft, Send is enabled: %v, Confirm: %v", enabled(send), enabled(confirm))
	}
	requireDashboardAction(t, click(), DashboardActionNone{}, "Send with no draft")
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); !chosen {
		t.Fatal("clicking Send dropped the highlight")
	}

	typeDecisionText(dashboard, "why not both")
	if !enabled(send) {
		t.Fatal("Send is disabled with a draft")
	}
	note, ok := click().(DashboardActionRespondDecision)
	if !ok || note.Kind != core.DecisionResponseKindNote || note.OptionID != "" || note.Note != "why not both" {
		t.Fatalf("Send with a highlighted option and a draft: %#v", note)
	}
	dashboard.DecisionResponseFinished("dec_1", note.CommandID, fmt.Errorf("daemon unreachable"))

	// Confirm the highlighted option by click or by tabbing to Confirm.
	option, ok := dashboard.activateSurfaceControl(confirm).(DashboardActionRespondDecision)
	if !ok || option.Kind != core.DecisionResponseKindOption || option.OptionID != "redis" {
		t.Fatalf("Confirm: %#v", option)
	}
	dashboard.DecisionResponseFinished("dec_1", option.CommandID, fmt.Errorf("daemon unreachable"))
	enter, ok := tabDecisionAction(dashboard, 3).(DashboardActionRespondDecision)
	if !ok || enter.Kind != core.DecisionResponseKindOption || enter.OptionID != "redis" {
		t.Fatalf("Enter: %#v", enter)
	}
}

func TestDecisionAskKeepsNarrowCardActionsVisible(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	card.Kind = core.DecisionCardKindReviewCheckin
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	text := strings.Join(drawn(d, 80, 110), "\n")
	for _, label := range []string{"Go to Session", "Skip", "Ask (keep paused)"} {
		if !strings.Contains(text, label) {
			t.Fatalf("missing %s on narrow card:\n%s", label, text)
		}
	}
	t.Cleanup(func() { l10n.Configure("") })
	d.config.Mut().Language = "fr"
	typeDecisionText(d, "bonjour")
	text = strings.Join(drawn(d, 80, 110), "\n")
	for _, label := range []string{"bonjour", "Demander (maintenir la pause)", "Guider et reprendre"} {
		if !strings.Contains(text, label) {
			t.Fatalf("missing %s on narrow French card:\n%s", label, text)
		}
	}
	control := priorityCardControl(priorityCardKey(core.PriorityDecisionItemID(card.DecisionID)))
	control.Index = priorityCardReply
	if area, ok := d.surfaceForm.ControlArea(control); !ok || area.Dx() < len("bonjour") {
		t.Fatal("no usable draft input on narrow French card")
	}
	d.HandleKey(altKey('2'))

}

func TestDecisionWrappedReviewActions(t *testing.T) {
	d := decisionFixtureDashboard()
	d.config.Mut().Language = "fr"
	l10n.Configure("fr")
	t.Cleanup(func() { l10n.Configure("") })
	card := decisionFixtureCard("dec_1", "d1")
	card.Kind = core.DecisionCardKindReviewCheckin
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	typeDecisionText(d, "Pourquoi ?")

	const width = 22
	rows := newRatatuiTestTerminal(width, 160).drawPriority(d, nil)
	ask := SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlAsk}
	send := SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlSteer}
	for _, action := range []struct {
		control SurfaceControl
		label   string
	}{{ask, "Demander (maintenir la pause)"}, {send, "Guider et reprendre"}} {
		area, ok := d.surfaceForm.ControlArea(action.control)
		if !ok || area.Dy() < 2 || !d.surfaceForm.IsEnabled(action.control) {
			t.Fatalf("%s missing or disabled at %v", action.label, area)
		}
		var parts []string
		for y := area.Min.Y; y < area.Max.Y; y++ {
			parts = append(parts, strings.TrimSpace(string([]rune(rows[y])[area.Min.X:area.Max.X])))
			if hit, ok := d.surfaceForm.ControlAt(area.Min.X+1, y); !ok || hit != action.control {
				t.Fatalf("row %d of %s hits %v", y, action.label, hit)
			}
		}
		if strings.Join(parts, " ") != action.label {
			t.Fatalf("wrapped %q as %q", action.label, parts)
		}
	}

	// Scroll to the second line of Ask, leaving its first line above the pane.
	full, _ := d.surfaceForm.ControlArea(ask)
	terminal := newRatatuiTestTerminal(width, 8)
	viewport := priorityStreamArea(d, uv.Rect(0, 0, width, terminal.height))
	state := d.notifications.priority.current()
	state.scroll = full.Min.Y + 1 - viewport.Min.Y
	state.scrollPending = true
	terminal.drawPriority(d, nil)
	clipped, ok := d.surfaceForm.ControlArea(ask)
	if !ok || clipped.Min.Y != viewport.Min.Y || clipped.Dy() != full.Dy()-1 {
		t.Fatalf("wrapped button %v clipped to %v in %v", full, clipped, viewport)
	}
	action := paneControlsClick(d, uv.Pos(clipped.Min.X+1, clipped.Min.Y))
	if sent, ok := action.(DashboardActionAskDecisionQuestion); !ok || sent.Question != "Pourquoi ?" {
		t.Fatalf("click on continuation sent %#v", action)
	}
}

func TestDecisionAskKeepsOneDraftThroughRetries(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	d.HandleKey(altKey('2'))
	d.HandleKey(ctrlKey('r'))
	typeDecisionText(d, "why?")
	control := SurfaceControlDecision{DecisionID: "dec_1", Kind: decisionControlAsk}
	drawn(d, 120, 70)
	if !d.surfaceForm.IsEnabled(control) {
		t.Fatal("Ask disabled")
	}
	first := d.activateSurfaceControl(control).(DashboardActionAskDecisionQuestion)
	typeDecisionText(d, " more")
	d.pasteNotificationReply(" pasted")
	d.DecisionResponseFinished("dec_1", first.CommandID, fmt.Errorf("lost response"))
	if d.NotificationHasRecoverableReply() {
		t.Fatal("pending edits created a second draft")
	}
	d.HandleKey(key(tea.KeyLeft))
	retry := tabDecisionAction(d, 1).(DashboardActionAskDecisionQuestion)
	if first.RequestID == "" || retry.RequestID != first.RequestID || retry.Question != "why?" {
		t.Fatalf("retry: %+v", retry)
	}
	d.DecisionResponseFinished("dec_1", retry.CommandID, fmt.Errorf("lost response"))
	d.HandleKey(key(tea.KeyEnd))
	d.pasteNotificationReply(" more")
	next := tabDecisionAction(d, 1).(DashboardActionAskDecisionQuestion)
	if next.RequestID == retry.RequestID || next.Question != "why? more" {
		t.Fatalf("new question: %+v", next)
	}
	d.DecisionResponseFinished("dec_1", next.CommandID, nil)
	if d.NotificationHasRecoverableReply() {
		t.Fatal("the original question can be restored as a duplicate")
	}
	if d.decisionBlocked(&card) || d.decisionReplyMut("dec_1", "d1").editor.SingleLinePromptText() != "" {
		t.Fatal("ask left flight or draft")
	}
	confirm := tabDecisionAction(d, 1).(DashboardActionRespondDecision)
	if confirm.OptionID != "redis" {
		t.Fatalf("option lost: %+v", confirm)
	}
}

func TestDecisionContextShortcutDoesNotCrossBatchedReplacement(t *testing.T) {
	d := decisionFixtureDashboard()
	first := decisionFixtureCard("first", "d1")
	second := decisionFixtureCard("second", "d2")
	setDecisionCardsForTest(d, []core.DecisionCard{first})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	if !d.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID(first.DecisionID))) {
		t.Fatal("missing first decision")
	}
	drawn(d, 120, 50)
	d.HandleKey(altKey('q'))
	if got := d.notifications.decisions.qaArmed; got != first.DecisionID {
		t.Fatalf("armed %q", got)
	}
	// Keep the shortcut when the same decision is republished.
	first.Summary += " updated"
	setDecisionCardsForTest(d, []core.DecisionCard{first})
	if got := d.notifications.decisions.qaArmed; got != first.DecisionID {
		t.Fatalf("republish disarmed %q", got)
	}
	// The card bodies arrive before the daemon's projection of the same
	// publication, so the old deck is still shown while they are set.
	d.SetDecisionCards([]core.DecisionCard{second})
	if got := d.notifications.decisions.qaArmed; got != "" {
		t.Fatalf("removed decision left %q armed", got)
	}
	projectTestPriority(d)
	if !d.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID(second.DecisionID))) {
		t.Fatal("missing replacement")
	}
	drawn(d, 120, 50)
	d.HandleKey(altKey('1'))
	if _, _, chosen := d.selectedDecisionOption(d.decisionCard(second.DecisionID)); !chosen {
		t.Fatal("digit was consumed as the removed card's context shortcut")
	}
	if len(d.notifications.decisions.expanded[second.DecisionID]) != 0 {
		t.Fatal("replacement context expanded")
	}
}

func TestDecisionCtrlCOnlyClearsTheFocusedReply(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	card := decisionFixtureCard("clear", session.ID)
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.focus = FocusSessionDecisions
	combinedDraw(80, 30, func(frame *chat.Frame) {
		d.beginSurfaceFrame()
		d.drawSessionDecisions(frame, uv.Rect(0, 0, 80, 30))
		d.endSurfaceFrame()
	})
	editor := d.decisionReplyMut(card.DecisionID, session.ID).editor
	editor.SetSingleLinePromptText("keep")
	check := func(focus Focus, want string) {
		t.Helper()
		requireDashboardAction(t, d.HandleKey(ctrlKey('c')), DashboardActionNone{})
		if got := editor.SingleLinePromptText(); got != want || d.Focus() != focus {
			t.Fatalf("Ctrl+C left %q in focus %v, want %q in %v", got, d.Focus(), want, focus)
		}
	}
	check(FocusSessionDecisions, "keep")
	d.HandleKey(key(tea.KeyEnter))
	d.HandleKey(key(tea.KeyTab))
	check(FocusDecisionButton, "keep")
	d.HandleKey(key(3)) // terminals that report the raw control character
	d.HandleKey(key(tea.KeyTab))
	check(FocusDecisionButton, "keep")
	d.HandleKey(key(tea.KeyEscape))
	check(FocusDecisionReply, "")

	typeDecisionText(d, "shared")
	projectTestPriority(d)
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.HandleKey(key(tea.KeyTab))
	check(FocusPriorityButton, "shared")
	d.HandleKey(key(tea.KeyEscape))
	check(FocusNotifications, "")
}

func TestPriorityAskRevealsEditorWhenOnlyOneRowFits(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("first", "d1")
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(80, 5)
	typeDecisionText(d, "why?")
	d.HandleKey(key(tea.KeyTab))
	if lines := terminal.drawPriority(d, nil); !anyLineContains(lines, "Ask") || anyLineContains(lines, "Quick reply") {
		t.Fatalf("expected only the button row: %v", lines)
	}
	ask, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionAskDecisionQuestion)
	if !ok || ask.Question != "why?" {
		t.Fatalf("question %#v", ask)
	}
	terminal.drawPriority(d, nil)
	d.DecisionResponseFinished(card.DecisionID, ask.CommandID, nil)
	if lines := terminal.drawPriority(d, nil); d.Focus() != FocusNotifications || !anyLineContains(lines, "Quick reply:") {
		t.Fatalf("Ask left the focused editor out of view: %v", lines)
	}
}

func TestPriorityDecisionButtonFocusDoesNotFollowReplacement(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("first", "d1")
	second := decisionFixtureCard("second", "d1")
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	typeDecisionText(d, "question")
	d.HandleKey(altKey('1'))
	for _, press := range []tea.KeyPressMsg{key(tea.KeyEnter), key(tea.KeyKpEnter), ctrlKey(tea.KeyEnter)} {
		requireDashboardAction(t, d.HandleKey(press), DashboardActionNone{}, "Enter in Quick Reply")
	}
	d.HandleKey(key(tea.KeyTab))
	d.HandleKey(key(tea.KeyTab))
	lines := newRatatuiTestTerminal(23, 9).drawPriority(d, nil)
	if d.Focus() != FocusPriorityButton || !anyLineContains(lines, "Steer") {
		t.Fatalf("Tab did not reveal Steer in short Priority pane: %v", lines)
	}
	d.wheelPriority(-1)
	d.wheelPriority(-1)
	lines = newRatatuiTestTerminal(23, 9).drawPriority(d, nil)
	if d.Focus() != FocusNotifications || anyLineContains(lines, "Steer") {
		t.Fatalf("wheel could not leave the focused button: %v", lines)
	}
	d.HandleKey(key(tea.KeyTab))
	d.HandleKey(key(tea.KeyTab))
	setDecisionCardsForTest(d, []core.DecisionCard{second})
	d.decisionReplyMut(second.DecisionID, second.SessionID).editor.SetSingleLinePromptText("another draft")
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "replacement must not inherit Steer")
	if d.Focus() != FocusNotifications || d.decisionBlocked(&second) {
		t.Fatal("replacement inherited the previous card's button")
	}
}

func TestSessionDecisionPinnedDraftWithWrappedButtons(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	card := decisionFixtureCard("review", session.ID)
	card.Kind = core.DecisionCardKindReviewCheckin
	d.SetDecisionCards([]core.DecisionCard{card})
	draw := func(width, height int) []string {
		buffer, _ := combinedDraw(width, height, func(frame *chat.Frame) {
			d.beginSurfaceFrame()
			d.drawSessionDecisions(frame, uv.Rect(0, 0, width, height))
			d.endSurfaceFrame()
		})
		return bufferLines(buffer)
	}
	d.focus = FocusSessionDecisions
	draw(16, 30)
	d.HandleKey(altKey('2'))
	typeDecisionText(d, "note")
	lines := draw(16, 30)
	if !anyLineContains(lines, "note") || !anyLineContains(lines, "Ask") || !anyLineContains(lines, "Steer") {
		t.Fatalf("expected wrapped actions below the pinned draft: %v", lines)
	}

	// At minimum height the card has one scrolling row. The last line
	// of Confirm must still be clickable without covering the editor.
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "Enter with highlighted option")
	at := point(draw(16, 6), "note")
	for _, label := range []string{"Ask", "Steer"} {
		d.HandleKey(key(tea.KeyTab))
		lines = draw(16, 6)
		if !anyLineContains(lines, label) || point(lines, "note") != at {
			t.Fatalf("Tab should reveal %s with the pinned draft: %v", label, lines)
		}
	}
	for range 2 {
		d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	}
	if d.Focus() != FocusDecisionReply {
		t.Fatal("Shift+Tab did not return to the editor")
	}
	d.HandleKey(key(tea.KeyEscape))
	d.HandleKey(key(tea.KeyHome))
	componentEventsClick(d, point(draw(16, 6), "note"))
	d.HandleKey(key(tea.KeyPgDown))
	if point(draw(16, 6), "note") != at || d.inlineDecisions.top != 1 {
		t.Fatal("Page Down should advance the body by one row and keep the draft fixed")
	}
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyPgDown, IsRepeat: true})
	if d.inlineDecisions.top != 2 {
		t.Fatal("holding Page Down stopped scrolling while editing")
	}
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyPgUp, IsRepeat: true})
	if d.inlineDecisions.top != 1 {
		t.Fatal("repeated Page Up did not scroll while editing")
	}
	d.HandleKey(key(tea.KeyEscape))
	d.HandleKey(key(tea.KeyEnd))
	lines = draw(16, 6)
	componentEventsClick(d, point(lines, "note"))
	lines = draw(16, 6)
	answer, ok := componentEventsClick(d, point(lines, "option")).(DashboardActionRespondDecision)
	if !ok || answer.OptionID != "redis" || answer.Note != "note" {
		t.Fatalf("clipped confirmation with visible draft sent %#v, rows %v", answer, lines)
	}

	// On an ordinary card the primary actions fit together. Confirm and
	// Dismiss wrap, but selecting an option must not displace Ask or Steer.
	ordinary := decisionFixtureCard("ordinary", session.ID)
	d.SetDecisionCards([]core.DecisionCard{card, ordinary})
	d.HandleKey(key(tea.KeyEscape))
	d.HandleKey(key(tea.KeyRight))
	draw(26, 10)
	typeDecisionText(d, "why")
	d.HandleKey(altKey('1'))
	lines = draw(26, 10)
	if !anyLineContains(lines, "Ask   Steer") || !anyLineContains(lines, "why") {
		t.Fatalf("overflow displaced reply actions: %v", lines)
	}
	if _, ok := tabDecisionAction(d, 1).(DashboardActionAskDecisionQuestion); !ok {
		t.Fatal("could not ask on the second card")
	}
	d.HandleKey(key(tea.KeyLeft))
	draw(26, 10)
	if d.inlineDecisions.active != ordinary.DecisionID || d.Focus() != FocusDecisionReply {
		t.Fatal("cursor key switched cards while Ask was pending")
	}
}

func TestGoldenSessionDecisionPane(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	d.nowFunc = func() time.Time { return decisionFixtureNow }
	d.focus = FocusPrompt
	card := decisionFixtureCard("cache", session.ID)
	other := decisionFixtureCard("other", "another-session")
	other.Headline = "Another session's card"
	setDecisionCardsForTest(d, []core.DecisionCard{other, card})
	active, _ := formChatRequests(session.ID)
	chats := map[string]*chat.ActiveChat{session.ID: active}
	draw := func() []string {
		buffer, _ := combinedDraw(120, 40, func(frame *chat.Frame) {
			renderCombinedForTest(frame, d, chats, nil, false)
		})
		lines := bufferLines(buffer)
		pinSpinnerGlyphs(lines)
		return lines
	}
	lines := draw()
	var output strings.Builder
	appendCombinedGolden(&output, "session with a long decision", 120, 40, lines)
	at := point(lines, card.Headline)
	wheel := mouseAt(tea.MouseWheelMsg{Button: tea.MouseWheelDown}, at)
	if !d.ComponentHandlesMouse(wheel) {
		t.Fatal("wheel would reach transcript")
	}
	for range 10 {
		d.HandleMouse(wheel)
	}
	draw()
	d.HandleMouse(mouseAt(tea.MouseWheelMsg{Button: tea.MouseWheelUp}, at))
	lines = draw()
	d.decisionReplyMut(card.DecisionID, session.ID).editor.SetSingleLinePromptText("unsent inbox draft")
	componentEventsClick(d, point(lines, "Use Redis"))
	if d.Focus() != FocusSessionDecisions {
		t.Fatalf("option click left Enter bound to %v", d.Focus())
	}
	d.HandleKey(key(tea.KeyEnd))
	lines = draw()
	appendCombinedGolden(&output, "choice selected in the scrolled pane", 120, 40, lines)
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "enter the field with a choice")
	if d.Focus() != FocusDecisionReply || !anyLineContains(draw(), "Quick reply: unsent inbox draft") {
		t.Fatal("Enter did not focus the saved draft")
	}
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "Enter in Quick Reply")
	response, ok := tabDecisionAction(d, 3).(DashboardActionRespondDecision)
	if !ok || response.DecisionID != card.DecisionID || response.OptionID != "redis" || response.Note != "unsent inbox draft" {
		t.Fatalf("inline response %#v, focus %v", response, d.Focus())
	}
	setDecisionCardsForTest(d, []core.DecisionCard{other})
	draw()
	if d.ComponentHandlesMouse(wheel) {
		t.Fatal("removed pane still owns its rows")
	}
	chats[session.ID] = combinedFormChat(session.ID, question(session.ID))
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	appendCombinedGolden(&output, "decision above an agent question", 120, 40, draw())
	d.CycleFocus(false)
	d.HandleKey(key(tea.KeyEnd))
	draw()
	d.HandleKey(altKey('q'))
	d.HandleKey(key('1'))
	d.HandleKey(altKey('1'))
	lines = draw()
	appendCombinedGolden(&output, "keyboard choice and context above the question", 120, 40, lines)
	replacement := decisionFixtureCard("replacement", session.ID)
	replacement.Headline = "Second decision for this session"
	setDecisionCardsForTest(d, []core.DecisionCard{card, replacement})
	draw()
	d.HandleKey(key(tea.KeyRight))
	if _, sent := d.HandleKey(key(tea.KeyEnter)).(DashboardActionRespondDecision); sent {
		t.Fatal("confirmed while changing cards")
	}
	d.HandleKey(key(tea.KeyTab))
	if !d.PromptHasFocus() {
		t.Fatalf("Tab during card change left focus on %v", d.Focus())
	}
	d.CycleFocus(true)
	lines = draw()
	appendCombinedGolden(&output, "next session decision starts at its own top", 120, 40, lines)
	d.HandleKey(altKey('2'))
	componentEventsClick(d, point(lines, "‹ 2/2 ›"))
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if !d.TranscriptHasFocus() {
		t.Fatalf("Shift-Tab during card change left focus on %v", d.Focus())
	}
	d.CycleFocus(false)
	draw()
	d.HandleKey(key(tea.KeyEnd))
	draw()
	d.HandleKey(altKey('q'))
	d.HandleKey(key('1'))
	setDecisionCardsForTest(d, []core.DecisionCard{replacement, card})
	draw()
	if d.inlineDecisions.active != card.DecisionID || d.notifications.decisions.selected[card.DecisionID] != "postgres" {
		t.Fatal("collapsing context and reordering the feed changed the keyboard target")
	}
	setDecisionCardsForTest(d, []core.DecisionCard{replacement})
	if _, sent := d.HandleKey(key(tea.KeyEnter)).(DashboardActionRespondDecision); sent {
		t.Fatal("confirmation crossed a replacement before the next frame")
	}
	setDecisionCardsForTest(d, []core.DecisionCard{card, replacement})
	draw()
	paste := d.PasteTarget()
	setDecisionCardsForTest(d, []core.DecisionCard{replacement})
	draw()
	if d.ApplyClipboardText(&paste, "other card") {
		t.Fatal("clipboard read followed a replacement in the same session")
	}
	d.HandleKey(ctrlKey('r'))
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyKp2, Mod: tea.ModNumLock})
	typeDecisionText(d, " weeks?")
	lines = draw()
	ask, ok := componentEventsClick(d, point(lines, "Ask")).(DashboardActionAskDecisionQuestion)
	if !ok || ask.Question != "2 weeks?" || ask.DecisionID != replacement.DecisionID {
		t.Fatalf("inline question %#v", ask)
	}
	d.HandlePaste("blocked")
	d.DecisionResponseFinished(ask.DecisionID, ask.CommandID, fmt.Errorf("lost response"))
	if text, ok := d.Notice(); !ok || !strings.Contains(text, "lost response") {
		t.Fatalf("missing failure notice outside the scrolling card: %q", text)
	}
	d.notices.ClearAny()
	retry, ok := tabDecisionAction(d, 1).(DashboardActionAskDecisionQuestion)
	if !ok || retry.RequestID != ask.RequestID || retry.Question != ask.Question {
		t.Fatalf("inline retry %#v", retry)
	}
	d.DecisionResponseFinished(retry.DecisionID, retry.CommandID, nil)
	d.HandlePaste("use SL")
	d.HandleKey(key(tea.KeyLeft))
	d.HandleKey(key('Q'))
	lines = draw()
	steer, ok := componentEventsClick(d, point(lines, "Steer")).(DashboardActionRespondDecision)
	if !ok || steer.DecisionID != replacement.DecisionID || steer.Kind != core.DecisionResponseKindNote || steer.Note != "use SQL" || steer.OptionID != "" {
		t.Fatalf("inline steer %#v", steer)
	}
	d.DecisionResponseFinished(steer.DecisionID, steer.CommandID, fmt.Errorf("not delivered"))
	d.notices.ClearAny()
	d.HandleKey(key(tea.KeyEscape))
	lines = draw()
	answer, ok := componentEventsClick(d, point(lines, "Confirm option 2")).(DashboardActionRespondDecision)
	if !ok || answer.DecisionID != replacement.DecisionID || answer.OptionID != "redis" || answer.Note != "use SQL" {
		t.Fatalf("clicked confirmation %#v", answer)
	}
	checkin := decisionFixtureCard("review", session.ID)
	checkin.Kind = core.DecisionCardKindReviewCheckin
	checkin.ReviewRound = 3
	setDecisionCardsForTest(d, []core.DecisionCard{checkin})
	draw()
	draft := d.decisionReplyMut(checkin.DecisionID, session.ID).editor
	draft.SetSingleLinePromptText("Why")
	for _, shortcut := range []tea.KeyPressMsg{ctrlKey('u'), ctrlKey('w'), key(21), altKey('b'), altKey('d')} {
		d.HandleKey(shortcut)
		if d.Focus() == FocusDecisionReply || draft.SingleLinePromptText() != "Why" {
			t.Fatalf("%v edited an unfocused decision draft", shortcut)
		}
	}
	d.HandleKey(key(tea.KeyEnd))
	if lines := draw(); !anyLineContains(lines, "Enter edit reply") || !anyLineContains(lines, "Quick reply: Why") {
		t.Fatalf("visible inbox draft in navigation mode: %v", lines)
	}
	if sent := d.HandleKey(key(tea.KeyEnter)); d.Focus() != FocusDecisionReply || d.decisionBlocked(&checkin) {
		t.Fatalf("Enter should focus the visible inbox draft: %#v", sent)
	}
	d.HandleKey(key(tea.KeyEscape))
	d.HandleKey(key(tea.KeyHome))
	lines = draw()
	if !anyLineContains(lines, "Quick reply: Why") || !anyLineContains(lines, checkin.Headline) {
		t.Fatalf("saved draft missing at top of decision: %v", lines)
	}
	componentEventsClick(d, point(lines, "Quick reply:"))
	d.HandleKey(ctrlKey('u'))
	typeDecisionText(d, "Why?")
	lines = draw()
	appendCombinedGolden(&output, "review question in the conversation", 120, 40, lines)
	draftAt := point(lines, "Quick reply: Why?")
	d.HandleKey(key(tea.KeyDown))
	if point(draw(), "Quick reply: Why?") != draftAt || d.inlineDecisions.top != 1 {
		t.Fatal("Down should scroll only the card body while editing")
	}
	d.HandleKey(key(tea.KeyUp))
	if point(draw(), "Quick reply: Why?") != draftAt || d.inlineDecisions.top != 0 {
		t.Fatal("Up should scroll only the card body while editing")
	}
	questionAction, ok := tabDecisionAction(d, 1).(DashboardActionAskDecisionQuestion)
	if !ok || questionAction.Question != "Why?" || questionAction.DecisionID != checkin.DecisionID {
		t.Fatalf("check-in question %#v", questionAction)
	}
	d.DecisionResponseFinished(checkin.DecisionID, questionAction.CommandID, nil)
	typeDecisionText(d, "Proceed")
	draw()
	d.HandleKey(key(tea.KeyEscape))
	draw()
	if sent := d.HandleKey(key(tea.KeyEnter)); d.Focus() != FocusDecisionReply || d.decisionBlocked(&checkin) {
		t.Fatalf("Enter after Escape should only focus the editor: %#v", sent)
	}
	draw()
	// The input loop may deliver the entire round trip without drawing.
	for range 3 {
		d.HandleKey(key(tea.KeyTab))
	}
	if !d.PromptHasFocus() {
		t.Fatalf("Tab from Quick Reply landed on %v", d.Focus())
	}
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if d.Focus() != FocusSessionDecisions {
		t.Fatalf("Shift+Tab from Prompt landed on %v", d.Focus())
	}
	if sent := d.HandleKey(key(tea.KeyEnter)); d.Focus() != FocusDecisionReply || d.decisionBlocked(&checkin) {
		t.Fatalf("Enter after returning to the card sent the saved draft: %#v", sent)
	}
	requireDashboardAction(t, d.HandleKey(key(tea.KeyEnter)), DashboardActionNone{}, "Enter in the check-in field")
	instruction, ok := tabDecisionAction(d, 2).(DashboardActionRespondDecision)
	if !ok || instruction.Kind != core.DecisionResponseKindNote || instruction.Note != "Proceed" || instruction.DecisionID != checkin.DecisionID {
		t.Fatalf("check-in instruction %#v", instruction)
	}
	setDecisionCardsForTest(d, nil)
	draw()
	if !d.TranscriptHasFocus() {
		t.Fatalf("keyboard left on vanished pane: %v", d.Focus())
	}
	core.AssertPlatformGolden(t, "testdata", "session-decision-pane", output.String())
}

func TestSessionDecisionTextSelectionAndClick(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	card := decisionFixtureCard("cache", session.ID)
	d.SetDecisionCards([]core.DecisionCard{card})
	active, _ := formChatRequests(session.ID)
	chats := map[string]*chat.ActiveChat{session.ID: active}
	terminal := newRatatuiTestTerminal(120, 40)
	terminal.drawCombined(d, chats)
	d.inlineDecisions.top = 15
	lines := terminal.drawCombined(d, chats)
	start := point(lines, "Use Redis")
	end := uv.Pos(start.X+len("Use Redis")-1, start.Y)
	selection := chat.NewSelectionState()
	press := mouseAt(leftButtonDown, start)
	if d.RouteQuestionPress(&selection, false, press) == nil {
		t.Fatalf("decision text press was not forwarded: surface=%#v rows=%v", d.FrameSurfaces().SurfaceAt(start.X, start.Y), d.notifications.textRows)
	}
	d.HandleMouse(press)
	selection.OnMouseDrag(end.X, end.Y, d.FrameSurfaces())
	d.SettleQuestionPress(&selection, chats)
	changed := card
	changed.Options = append([]core.DecisionOption(nil), card.Options...)
	changed.Options[1].Label = "Use something else"
	d.SetDecisionCards([]core.DecisionCard{changed})
	terminal.drawCombined(d, chats)
	selection.ReconcileSurfaces(d.FrameSurfaces())
	copied, ok := selection.OnMouseUp(end.X, end.Y, d.FrameSurfaces()).(chat.SelectionActionCopyRequested)
	if !ok {
		t.Fatal("drag did not copy")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatalf("unexpected surface %T", copied.Surface)
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "Use Redis" {
		t.Fatalf("copied %q", text)
	}
	d.SetDecisionCards([]core.DecisionCard{card})
	terminal.drawCombined(d, chats)
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		event := mouseAt(kind, start)
		if d.RouteQuestionPress(&selection, false, event) == nil {
			t.Fatal("option click was not forwarded")
		}
		d.HandleMouse(event)
	}
	option, _, ok := d.selectedDecisionOption(&card)
	if !ok || option.ID != "redis" {
		t.Fatalf("option click did not select Redis: %#v", option)
	}
}

func TestDecisionMarkdownAndRecommendationSpacing(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("format", "d1")
	card.Summary = "Keep **both**."
	card.Recommendation = "Choose `one`."
	card.Options[0].Label = "Use *Postgres*"
	body := func() []decisionRow {
		entry := d.decisionEntry(&card)
		inputs := newStreamContext(d, 80, false).decisionInputs(&entry)
		return slices.Concat(new(decisionBody).sections(&inputs)...)
	}
	rows := body()
	if rows[1].text != "Keep both." || rows[2].line.String() != "" || rows[3].text != "Recommendation: Choose one." {
		t.Fatalf("background and recommendation = %q / %q / %q", rows[1].text, rows[2].line.String(), rows[3].text)
	}
	if !slices.ContainsFunc(rows[1].line.Spans, func(s chat.Span) bool {
		return s.Content == "both" && s.Style.AddModifier&chat.ModifierBold != 0
	}) {
		t.Fatalf("missing emphasis in %#v", rows[1].line.Spans)
	}
	if !slices.ContainsFunc(rows, func(row decisionRow) bool {
		return row.control != nil && row.control.Kind == decisionControlOption && strings.Contains(row.text, "Use Postgres")
	}) {
		t.Fatal("formatted option lost its control or label")
	}
	card.Summary = ""
	if got := body()[1].text; got != "Recommendation: Choose one." {
		t.Fatalf("recommendation without background = %q", got)
	}
}

func TestActivityMarkdownSelectionAndChainedMarker(t *testing.T) {
	const source = "# **Result**\n\nUse `one` long sentence."
	for _, prefix := range []string{"! ", ""} {
		wrapped := wrapNotificationText(prefix, source, 12)
		if wrapped.logical[0] != prefix+"# Result" || wrapped.logical[len(wrapped.logical)-1] != "Use one long sentence." {
			t.Fatalf("logical text for %q = %q", prefix, wrapped.logical)
		}
		selection := chat.JoinSelectableTexts(12, wrapped.parts...)
		if got := selection.SelectionText(&chat.SelectionRange{End: chat.ContentPos{Row: wrapped.rows - 1, Col: 11}}); got != strings.Join(wrapped.logical, "\n") {
			t.Fatalf("copied %q from %q", got, wrapped.logical)
		}
		if wrapped.rows <= len(wrapped.logical) {
			t.Fatal("expected soft wrapping")
		}
	}
	// A card draws the agent's raw message, so escape sequences, controls
	// and bidirectional marks are removed here, from the card and from the
	// text a reader copies.
	agent := wrapNotificationText("", "abc\u202etxt.exe \x1b[31mred\x1b[0m\u0085 bell\x07", 40)
	copied := chat.JoinSelectableTexts(40, agent.parts...)
	if got := copied.SelectionText(&chat.SelectionRange{End: chat.ContentPos{Row: agent.rows - 1, Col: 39}}); len(agent.logical) != 1 || agent.logical[0] != "abctxt.exe red bell" || got != agent.logical[0] {
		t.Fatalf("card text %q, copied %q", agent.logical, got)
	}
}

// An agent writes every text on a Decision Card, so an escape sequence, a
// control or a bidirectional mark in any of them must not reach a drawn cell
// or the text a reader copies, wherever the card is drawn: the Priority band,
// the Notifications deck and the session's own decision pane. The daemon's
// card stays as received, option IDs included.
func TestDecisionCardDrawsWithoutTerminalControls(t *testing.T) {
	const payload = "\x1b]0;OSCTITLE/x\x07\x1b]8;;https://evil.example/\x1b\\\x1b[31mCSIRED\x1bP1$qmDCSDATA\x1b\\\x1b_APCDATA\x1b\\\u202e"
	leaks := []string{"\x1b", "\u202e", "OSCTITLE", "evil.example", "[31m", "$qm", "DCSDATA", "APCDATA"}
	card := decisionFixtureCard("dec_esc", "d1")
	card.Kind = core.DecisionCardKindReviewCheckin
	card.ReviewRound = 3
	card.ReviewRoot = "/repo/review  copy"
	card.Headline = "Head" + payload + "line"
	card.Summary = "Code span `code" + payload + "span` and an autolink <https://example.com/x\u202ey>."
	card.Recommendation = "Pick [label" + payload + "](https://example.com/z)."
	card.UserQuestions = []core.DecisionUserQuestion{{Question: "Asked" + payload}}
	card.Options = []core.DecisionOption{
		{ID: "opt\u202e1", Label: "Label" + payload, Consequence: "Consequence `" + payload + "`", Recommended: true},
		{ID: "opt2", Label: "Second"},
	}
	card.Evidence = []core.DecisionEvidenceBlock{
		core.DecisionEvidenceTable{
			Title:   "Table" + payload,
			Headers: []string{"Head" + payload, "B"},
			Rows:    [][]string{{"cell" + payload, "x"}},
			Note:    "Note" + payload,
		},
		core.DecisionEvidenceMarkdown{Title: "Md" + payload, Text: "```\nfenced" + payload + "\n```\n"},
		core.DecisionEvidenceImage{Title: "Img" + payload, Path: "a.png", Label: "Label" + payload},
		core.DecisionEvidenceImagePair{Title: "Pair" + payload, Left: core.DecisionImageRef{Path: "l.png", Label: "Left" + payload}, Right: core.DecisionImageRef{Path: "r.png", Label: "Right" + payload}},
	}
	card.Artifacts = []core.DecisionArtifact{{ArtifactID: "dec_esc-a1", Status: core.DecisionArtifactStatusFailed, Error: "Err" + payload}}
	card.ContextQA = []core.DecisionQA{{ID: "qa\u202e", Question: "Q" + payload, Answer: "A `" + payload + "`", Citation: "C" + payload}}
	raw := core.DecisionCard{}
	data, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}

	d := decisionFixtureDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	if !reflect.DeepEqual(card, raw) {
		t.Fatalf("publishing changed the daemon's card:\n%#v\n%#v", card, raw)
	}
	published := d.decisionCard("dec_esc")
	if published == nil || published.Options[0].ID != "opt\u202e1" || published.ContextQA[0].ID != "qa\u202e" || published.ReviewRoot != card.ReviewRoot {
		t.Fatalf("published card changed an ID: %#v", published)
	}
	revision := d.decisionCards.Revision()
	d.SetDecisionCards([]core.DecisionCard{raw})
	if d.decisionCards.Revision() != revision {
		t.Fatal("the same cards published again changed the revision")
	}

	var failures []string
	headers := 0
	check := func(where, text string) {
		// The review root is a path: its name keeps its own spaces.
		if strings.Contains(text, "Review check-in (round 3)") {
			headers++
			if !strings.Contains(text, "  review  copy · ") {
				failures = append(failures, fmt.Sprintf("%s: header %q does not name \"review  copy\"", where, text))
			}
		}
		for _, leak := range leaks {
			if strings.Contains(text, leak) {
				failures = append(failures, fmt.Sprintf("%s: %q holds %q", where, text, leak))
			}
		}
	}
	entry := d.decisionEntry(published)
	d.notifications.decisions.expanded["dec_esc"] = map[string]bool{decisionQAKey(published.ContextQA, 0): true}
	inputs := newStreamContext(d, 100, false).decisionInputs(&entry)
	for index, row := range slices.Concat(new(decisionBody).sections(&inputs)...) {
		check(fmt.Sprintf("body row %d line", index), row.line.String())
		if row.selectable != nil {
			check(fmt.Sprintf("body row %d logical", index), row.text)
			everything := &chat.SelectionRange{End: chat.ContentPos{Row: len(row.selectable.Rows()) - 1, Col: 100}}
			check(fmt.Sprintf("body row %d copied", index), row.selectable.SelectionText(everything))
		}
	}

	serveAttention(d, []string{"d1"}, core.SessionAttentionNeedsInput)
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(160, 120)
	for index, line := range terminal.drawCombined(d, nil) {
		check(fmt.Sprintf("Notifications cell row %d", index), line)
	}
	check("Priority band preview", func() string { title, _, _ := d.newestDecisionPreview(); return title.String() }())

	session := runningSession()
	session.ID = "d1"
	inline := dashboardWithSession(session)
	inline.SetDecisionCards([]core.DecisionCard{card})
	active, _ := formChatRequests(session.ID)
	for index, line := range newRatatuiTestTerminal(160, 120).drawCombined(inline, map[string]*chat.ActiveChat{session.ID: active}) {
		check(fmt.Sprintf("session pane cell row %d", index), line)
	}
	if headers < 2 {
		t.Fatalf("the check-in header was drawn %d times, want it in both panes", headers)
	}
	if len(failures) > 0 {
		t.Fatalf("%d leaks:\n%s", len(failures), strings.Join(failures, "\n"))
	}

	// A root's name is escaped, not stripped, so a name made of controls
	// is still its own name and never its parent's.
	for root, want := range map[string]string{
		"/repo/subdir/\u202e": `  "\u202e" · `,
		"/repo/root\x1b[31m":  `  "root\x1b[31m" · `,
		"/repo/review  copy/": "  review  copy · ",
	} {
		checkin := card
		checkin.ReviewRoot = root
		setDecisionCardsForTest(d, []core.DecisionCard{checkin})
		header := ""
		for _, line := range terminal.drawCombined(d, nil) {
			if strings.Contains(line, "Review check-in (round 3)") {
				header = line
			}
		}
		if !strings.Contains(header, want) || strings.ContainsAny(header, "\x1b\u202e") {
			t.Errorf("root %q: header %q, want %q", root, header, want)
		}
		if got := d.decisionCard("dec_esc").ReviewRoot; got != root {
			t.Errorf("published root %q, want %q", got, root)
		}
	}
}

// A status can change the style or even the presence of unchanged source
// lines. The rows and soft-wrap copy joins must match one Markdown document.
func TestPriorityStatusKeepsMarkdownBoundaries(t *testing.T) {
	d := decisionFixtureDashboard()
	d.SetPriorityTab(PriorityTabNotifications)
	c := newStreamContext(d, 17, false)
	for _, message := range []string{
		"```go\nopen fence", "# Heading", "> quote", "- list", "word\n\n", "===\nbody",
		"plain text that wraps", "[link][a]\n\n[a]: https://example.org", "<!-- hidden",
	} {
		entry := NotificationEntry{item: core.PriorityItem{ID: "form", SessionID: "d1", Kind: core.PriorityKindForm,
			Form: &core.PriorityFormRef{Holder: "d1", RequestID: "pending", Message: message}}}
		var previous *cardLayout
		for _, active := range []bool{true, false, true} {
			status, after := c.formStatusText("d1", active, false)
			source := status + "\n" + message
			if after {
				source = message + "\n" + status
			}
			want := wrapNotificationText("", source, c.width)
			previous = layoutCard(previous, c.notificationInputs(&entry, active, false))
			if got := previous.content.message; !reflect.DeepEqual(got.parts, want.parts) {
				t.Fatalf("active=%v, source %q: styled rows or copy joins differ from a single document", active, source)
			}
		}
	}
}

type previewFixture struct{}

func (previewFixture) DecisionArtifact(context.Context, string, string, string) ([]byte, string, error) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 2))
	for x := range 8 {
		img.SetRGBA(x, 0, color.RGBA{255, 0, 0, 255})
		img.SetRGBA(x, 1, color.RGBA{0, 0, 255, 255})
	}
	var out bytes.Buffer
	err := png.Encode(&out, img)
	return out.Bytes(), "image/png", err
}

func TestDecisionImageRequestLifetime(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	card.Evidence = []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{ArtifactID: "a", Path: "test.png"}}
	card.Artifacts = []core.DecisionArtifact{{ArtifactID: "a", Status: core.DecisionArtifactStatusReady}}
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	render := func() string {
		var out strings.Builder
		renderAppendDashboardGolden(&out, "decision", 120, 60, d)
		return out.String()
	}
	request := func() DecisionImageRequest {
		setDecisionCardsForTest(d, []core.DecisionCard{card})
		if !strings.Contains(render(), "Loading image…") {
			t.Fatal("render must return before fetch")
		}
		requests := d.TakeDecisionImageRequests()
		if len(requests) != 1 {
			t.Fatalf("got %d requests", len(requests))
		}
		return requests[0]
	}
	old := request()
	setDecisionCardsForTest(d, nil)
	if old.Context.Err() == nil {
		t.Fatal("stale request still active")
	}
	fresh := request()
	d.ApplyDecisionImage(old, nil, fmt.Errorf("stale"))
	if !strings.Contains(render(), "Loading image…") {
		t.Fatal("stale completion replaced new request")
	}
	d.ApplyDecisionImage(fresh, nil, fmt.Errorf("unavailable"))
	if !strings.Contains(render(), "Image preview failed: unavailable") || len(d.TakeDecisionImageRequests()) > 0 {
		t.Fatal("missing error or repeated failed request")
	}

	// Artifact IDs are unique only within a card.
	other := decisionFixtureCard("dec_2", "d2")
	other.Evidence, other.Artifacts = card.Evidence, card.Artifacts
	images := &d.notifications.decisions.images
	setDecisionCardsForTest(d, []core.DecisionCard{card, other})
	first, second := images.prepare(&card, true, 80, 120), images.prepare(&other, true, 80, 120)
	if len(first) != 1 || len(second) != 1 || first[0] == second[0] {
		t.Fatal("cards share one image entry")
	}
	if requests := d.TakeDecisionImageRequests(); len(requests) != 1 || requests[0].DecisionID != "dec_2" {
		t.Fatalf("want one request for the second card, got %+v", requests)
	}
	d.ApplyDecisionImage(fresh, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil)
	if got := images.prepare(&other, true, 80, 120); got[0].pixels != nil || got[0].err != nil {
		t.Fatal("one card's result reached the other card")
	}
	third := decisionFixtureCard("dec_3", "d3")
	third.Evidence, third.Artifacts = card.Evidence, card.Artifacts
	setDecisionCardsForTest(d, []core.DecisionCard{card, other, third})
	images.prepare(&third, true, 80, 120)
	setDecisionCardsForTest(d, []core.DecisionCard{card, other})
	if len(d.TakeDecisionImageRequests()) != 0 {
		t.Fatal("a closed card's queued request survived")
	}

	// A failed preview is fetched once more when its card becomes active
	// again, never while it stays active.
	retry := decisionFixtureCard("dec_4", "d4")
	retry.Evidence, retry.Artifacts = card.Evidence, card.Artifacts
	setDecisionCardsForTest(d, []core.DecisionCard{card, other, retry})
	frame := func(active bool) []DecisionImageRequest {
		images.prepare(&retry, active, 80, 120)
		return d.TakeDecisionImageRequests()
	}
	failed := frame(true)
	if len(failed) != 1 {
		t.Fatalf("got %d requests", len(failed))
	}
	d.ApplyDecisionImage(failed[0], nil, fmt.Errorf("daemon restarting"))
	for i, step := range []struct {
		active bool
		want   int
	}{{true, 0}, {true, 0}, {false, 0}, {true, 1}, {true, 0}} {
		if got := len(frame(step.active)); got != step.want {
			t.Fatalf("frame %d: got %d requests, want %d", i, got, step.want)
		}
	}

	// z on a failed preview fetches it again instead of zooming. Once the
	// image has loaded, z zooms.
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	render()
	d.TakeDecisionImageRequests()
	shown := images.entries[decisionImageKey{"dec_1", "a"}]
	d.ApplyDecisionImage(shown.request, nil, fmt.Errorf("connection lost"))
	render()
	if len(d.TakeDecisionImageRequests()) != 0 {
		t.Fatal("retried while the card stayed active")
	}
	// The keys act from the card's action buttons.
	d.focus, d.notifications.decisions.button = FocusPriorityButton, SurfaceControlDecision{DecisionID: card.DecisionID}
	d.HandleKey(key('z'))
	if images.zoom != "" {
		t.Fatal("z zoomed a failed preview")
	}
	render()
	again := d.TakeDecisionImageRequests()
	if len(again) != 1 || again[0].DecisionID != "dec_1" {
		t.Fatalf("want one new request for the failed preview, got %+v", again)
	}
	d.ApplyDecisionImage(again[0], image.NewRGBA(image.Rect(0, 0, 2, 2)), nil)
	d.HandleKey(key('z'))
	if images.zoom != "dec_1" {
		t.Fatal("z did not zoom a loaded preview")
	}
	render()
	if len(d.TakeDecisionImageRequests()) != 0 {
		t.Fatal("zoom fetched the image again")
	}

	// A preview keeps only the pixels the pane can draw, and is fetched once
	// more, larger, when its pane can draw more of the image.
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 400, 100))); err != nil {
		t.Fatal(err)
	}
	api := decisionImageBytes(encoded.Bytes())
	wide := decisionFixtureCard("dec_5", "d5")
	wide.Evidence = card.Evidence
	wide.Artifacts = []core.DecisionArtifact{{ArtifactID: "a", Status: core.DecisionArtifactStatusReady, Width: 400, Height: 100}}
	setDecisionCardsForTest(d, []core.DecisionCard{card, wide})
	loaded := func() image.Rectangle { return images.entries[decisionImageKey{"dec_5", "a"}].pixels.Bounds() }
	for i, step := range []struct {
		active           bool
		width, height    int
		requests         int
		loadedW, loadedH int
	}{
		{true, 80, 120, 1, 80, 20},
		// The same pane, also after leaving and coming back: width limits
		// the image, so the unused height is not a reason to fetch.
		{true, 80, 120, 0, 80, 20},
		{false, 80, 120, 0, 80, 20},
		{true, 80, 120, 0, 80, 20},
		// Shrinking keeps what was fetched.
		{true, 40, 60, 0, 80, 20},
		// Growing while the card stays active fetches once at the new size.
		{true, 160, 120, 1, 160, 40},
		{true, 160, 120, 0, 160, 40},
		// Growing along the axis that does not limit the image.
		{true, 160, 240, 0, 160, 40},
		{false, 160, 240, 0, 160, 40},
		{true, 160, 240, 0, 160, 40},
		// Up to the image's own size, and no further.
		{true, 800, 800, 1, 400, 100},
		{true, 1600, 1600, 0, 400, 100},
		{false, 1600, 1600, 0, 400, 100},
		{true, 1600, 1600, 0, 400, 100},
	} {
		images.prepare(&wide, step.active, step.width, step.height)
		requests := d.TakeDecisionImageRequests()
		for _, req := range requests {
			pixels, err := req.Load(api)
			d.ApplyDecisionImage(req, pixels, err)
		}
		if len(requests) != step.requests || loaded().Size() != image.Pt(step.loadedW, step.loadedH) {
			t.Fatalf("step %d: %d requests, %v kept; want %d requests, %dx%d", i, len(requests), loaded().Size(), step.requests, step.loadedW, step.loadedH)
		}
	}
	small, err := DecisionImageRequest{Context: context.Background(), Width: 80, Height: 120}.Load(api)
	if err != nil {
		t.Fatal(err)
	}
	if rgba, ok := small.(*image.RGBA); !ok || len(rgba.Pix) != 80*20*4 {
		t.Fatalf("kept %T, not an 80x20 raster", small)
	}

	// A load waiting for the decode permit ends with its request, without
	// decoding.
	decode := async.NewSemaphore(1)
	held, err := decode.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (DecisionImageRequest{Context: waiting, Width: 80, Height: 120, decode: decode}).Load(decisionImageBytes("not an image")); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the request's cancellation", err)
	}
	held.Release()
}

// z from a focused action scrolls to the zoomed image and keeps it in view
// on later frames, instead of revealing the action below it.
func TestZoomFromAnActionShowsTheImage(t *testing.T) {
	d := decisionFixtureDashboard()
	card := decisionFixtureCard("dec_1", "d1")
	card.Summary = strings.Repeat("A line of context.\n\n", 20)
	card.Evidence = []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{ArtifactID: "a", Path: "chart.png"}}
	card.Artifacts = []core.DecisionArtifact{{ArtifactID: "a", Status: core.DecisionArtifactStatusReady, Width: 40, Height: 20}}
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabNotifications)
	d.focus = FocusNotifications
	render := func() string {
		var out strings.Builder
		renderAppendDashboardGolden(&out, "zoom", 120, 30, d)
		return out.String()
	}
	render()
	pixels := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for _, req := range d.TakeDecisionImageRequests() {
		d.ApplyDecisionImage(req, pixels, nil)
	}
	typeDecisionText(d, "x")
	d.HandleKey(key(tea.KeyTab))
	if d.focus != FocusPriorityButton {
		t.Fatalf("Tab focused %v, not an action", d.focus)
	}
	if out := render(); !strings.Contains(out, "Go to Session") {
		t.Fatalf("the focused action is not in view:\n%s", out)
	}
	d.HandleKey(key('z'))
	zoomed := render()
	if strings.Contains(zoomed, "Go to Session") || strings.Count(zoomed, "▀▀▀▀") < 10 {
		t.Fatalf("z left the zoomed image out of view:\n%s", zoomed)
	}
	if again := render(); again != zoomed {
		t.Fatalf("a later frame moved the view off the image:\n%s", again)
	}
	d.HandleKey(key('z'))
	if out := render(); !strings.Contains(out, "Go to Session") {
		t.Fatalf("unzooming did not return to the focused action:\n%s", out)
	}

	// Enter or Esc while zoomed acts on nothing out of view: it ends the zoom
	// and shows the focused action, and the next Enter activates it.
	for _, exit := range []rune{tea.KeyEnter, tea.KeyEscape} {
		d.HandleKey(key('z'))
		render()
		if action := d.HandleKey(key(exit)); action != (DashboardActionNone{}) {
			t.Fatalf("%v while zoomed acted: %#v", exit, action)
		}
		if out := render(); d.notifications.decisions.images.zoom != "" || d.focus != FocusPriorityButton || !strings.Contains(out, "Go to Session") {
			t.Fatalf("%v did not end the zoom on the focused action:\n%s", exit, out)
		}
	}
	if action := d.HandleKey(key(tea.KeyEnter)); action == (DashboardActionNone{}) {
		t.Fatal("Enter on the shown action did nothing")
	}
}

// decisionImageBytes answers every artifact request with the same image.
type decisionImageBytes []byte

func (b decisionImageBytes) DecisionArtifact(context.Context, string, string, string) ([]byte, string, error) {
	return b, "image/png", nil
}
