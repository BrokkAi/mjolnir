package tui

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func projectionDashboard(item core.PriorityItem, tab PriorityTab) *DashboardState {
	d := dashboardWithSession(runningSession())
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 1, Items: []core.PriorityItem{item}, Count: 1}, &core.PriorityActivity{Incarnation: "one", Revision: 1, HighWaterSeq: 10, Items: []core.PriorityItem{item}})
	d.ShowPriority()
	d.SetPriorityTab(tab)
	return d
}

func TestProjectionCapabilitiesAndStaleGestures(t *testing.T) {
	session := runningSession()
	item := core.PriorityItem{ID: "item", SessionID: session.ID, Kind: core.PriorityKindFollowUp, EpisodeID: "one"}
	tests := []struct {
		name   string
		enable func(*core.PriorityActions)
		check  func(*DashboardState, *NotificationEntry) bool
	}{
		{"quick reply", func(a *core.PriorityActions) { a.QuickReply = true }, (*DashboardState).priorityCanQuickReply},
		{"suspend", func(a *core.PriorityActions) { a.Suspend = true }, (*DashboardState).priorityCanSuspend},
		{"dismiss", func(a *core.PriorityActions) { a.Dismiss = true }, (*DashboardState).priorityCanDismiss},
		{"ignore", func(a *core.PriorityActions) { a.IgnoreFollowUps = true }, (*DashboardState).priorityCanIgnoreFollowUps},
		{"skip", func(a *core.PriorityActions) { a.Skip = true }, (*DashboardState).priorityCanSkip},
		{"open", func(a *core.PriorityActions) { a.OpenSession = true }, (*DashboardState).priorityCanOpenSession},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := projectionDashboard(item, PriorityTabNotifications)
			entry := d.activeNotification()
			if tt.check(d, entry) {
				t.Fatal("capability enabled without projection")
			}
			changed := item
			tt.enable(&changed.Actions)
			d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2, Items: []core.PriorityItem{changed}}, nil)
			if !tt.check(d, d.activeNotification()) {
				t.Fatal("projected capability disabled")
			}
		})
	}
}

// A card's project name is kept between builds of the deck, so everything the
// name comes from must replace it.
func TestProjectionProjectNamesFollowStateAndConfig(t *testing.T) {
	d := priorityDashboard()
	setTestPriority(d, nil, []core.PriorityItem{
		{ID: "one", SessionID: "d1", Kind: core.PriorityKindFollowUp, Headline: "One"},
		{ID: "two", SessionID: "d1", Kind: core.PriorityKindFollowUp, Headline: "Two"},
		{ID: "three", SessionID: "d2", Kind: core.PriorityKindFollowUp, Headline: "Three"},
	})
	check := func(step string, d1, d2 string) {
		t.Helper()
		derived := d.projectNamesField.derivations
		for range 2 {
			deck := d.buildPriorityEntries(PriorityTabActivity)
			if got := []string{deck[0].project, deck[1].project, deck[2].project}; !slices.Equal(got, []string{d1, d1, d2}) {
				t.Fatalf("%s: projects %q, want %q and %q", step, got, d1, d2)
			}
		}
		if added := d.projectNamesField.derivations - derived; added > 2 {
			t.Fatalf("%s: two builds derived %d names for two sessions", step, added)
		}
	}
	setRemote := func(remote string) {
		config := *d.config.Get()
		bundle := config.Bundles["hel"]
		bundle.Repositories = []core.ProjectRepository{{ID: "hel", Github: &remote}}
		config.Bundles = map[string]core.ProjectBundle{"hel": bundle}
		d.SetConfig(config)
	}
	setRemote("https://github.com/acme/first.git")
	check("start", "first", "first")
	setRemote("https://github.com/acme/second.git")
	check("changed remote", "second", "second")

	state := *d.state.Get()
	directory := "/srv/checkout"
	state.Sessions.GetMut("d1").ProjectDirectory = &directory
	d.SetState(state)
	check("changed session", "checkout", "second")

	state = *d.state.Get()
	state.EnvironmentOwners.Insert("d2", "d1")
	d.SetState(state)
	check("d2 works in d1's environment", "checkout", "checkout")

	state = *d.state.Get()
	state.Sessions.Remove("d1")
	d.SetState(state)
	check("removed session", "", "second")
	if _, kept := d.projectNamesField.bySession["d1"]; kept {
		t.Fatal("the removed session's name was kept")
	}
}

func TestProjectionDecisionBodyAndActivityLink(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityDecisionItemID("d"), DecisionID: "d", SessionID: s.ID, Kind: core.PriorityKindDecision, Headline: "Projected headline", Actions: core.PriorityActions{OpenSession: true, Skip: true, OpenInNotifications: true}}
	d := projectionDashboard(item, PriorityTabNotifications)
	e := d.activeNotification()
	if got := d.selectedNotificationText(e); got != "Loading decision…" {
		t.Fatalf("loading text = %q", got)
	}
	if e.isInteractiveDecision(PriorityTabNotifications, false) || !d.priorityCanSkip(e) || !d.priorityCanOpenSession(e) {
		t.Fatal("loading card capabilities")
	}
	card := decisionAt("d", s.ID, 1)
	card.Summary = "held summary"
	d.SetDecisionCards([]core.DecisionCard{card})
	e = d.activeNotification()
	if e.key() != priorityCardKey(item.ID) || !e.isInteractiveDecision(PriorityTabNotifications, false) {
		t.Fatal("body did not attach to same card")
	}
	d.SetPriorityTab(PriorityTabActivity)
	e = d.activeNotification()
	if got := d.selectedNotificationText(e); !strings.Contains(got, item.Headline) || !strings.Contains(got, card.Summary) {
		t.Fatalf("activity text = %q", got)
	}
	if e.isInteractiveDecision(PriorityTabActivity, false) || !d.priorityCanOpenInNotifications(e) {
		t.Fatal("activity decision capabilities")
	}
	g := d.gestureForNotification(e, CommandIdNotificationOpenInNotifications)
	if _, ok := d.activateCardGesture(g).(DashboardActionNone); !ok || d.PriorityTab() != PriorityTabNotifications || d.activeNotification().key() != priorityCardKey(item.ID) {
		t.Fatal("activity link did not select notification")
	}
	d.SetPriorityTab(PriorityTabActivity)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2}, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{item}})
	if d.priorityCanOpenInNotifications(d.activeNotification()) {
		t.Fatal("link still enabled after target disappeared")
	}
}

func TestProjectionActivityReadReset(t *testing.T) {
	for _, reset := range []string{"incarnation", "sequence"} {
		t.Run(reset, func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			items := []core.PriorityItem{{ID: "coalesced", Kind: core.PriorityKindFollowUp, Seq: 3, UnreadSeq: 9}, {ID: "last", Kind: core.PriorityKindFollowUp, Seq: 5, UnreadSeq: 5}, {ID: "launch", Kind: core.PriorityKindLaunch, UnreadSeq: 10}}
			act := &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, UnreadCount: 2, Items: items}
			d.SetPriority(nil, act)
			d.markActivityViewed(d.priorityEntries(PriorityTabActivity))
			if got := d.TakeDrawnActivity(); got != 9 {
				t.Fatalf("drawn = %d, want 9", got)
			}
			d.SetActivityReadPending(9)
			if got := d.PriorityWaiting(); got != 0 {
				t.Fatalf("optimistic waiting = %d", got)
			}
			d.SetActivityReadPending(0)
			if got := d.PriorityWaiting(); got != 2 {
				t.Fatalf("restored waiting = %d", got)
			}
			d.markActivityViewed(d.priorityEntries(PriorityTabActivity))
			d.SetActivityReadPending(9)
			next := *act
			if reset == "incarnation" {
				next.Incarnation = "two"
			} else {
				next.HighWaterSeq = 4
			}
			if !d.SetPriority(nil, &next) || d.activity.drawn != 0 || d.activity.optimistic != 0 {
				t.Fatal("activity reset did not clear local state")
			}
		})
	}
}

func TestProjectionFlightsIgnoreOldCompletionAndWaitForRevisions(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindFollowUp, Actions: core.PriorityActions{Dismiss: true}}
	d := projectionDashboard(item, PriorityTabNotifications)
	raw, ok := d.startPriorityAction(item, core.PriorityActionDismiss, nil)
	if !ok {
		t.Fatal("start A")
	}
	a := raw.(DashboardActionPriorityAction)
	if d.priorityCanDismiss(d.activeNotification()) {
		t.Fatal("dismiss enabled during flight")
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "two", Revision: 1, Items: []core.PriorityItem{item}}, &core.PriorityActivity{Incarnation: "two", Revision: 1, HighWaterSeq: 10})
	raw, ok = d.startPriorityAction(item, core.PriorityActionDismiss, nil)
	if !ok {
		t.Fatal("start B")
	}
	b := raw.(DashboardActionPriorityAction)
	if d.ApplyPriorityActionResult(a.Incarnation, a.FlightID, a.Request, core.PriorityActionResult{}, errors.New("late")) || d.ApplyPriorityActionResult(a.Incarnation, a.FlightID, a.Request, core.PriorityActionResult{}, nil) {
		t.Fatal("old completion accepted")
	}
	if !d.priorityActionPending(item.ID, core.PriorityActionDismiss) || len(d.notifications.priorityActionErrors) != 0 {
		t.Fatal("old completion changed new flight")
	}
	result := core.PriorityActionResult{Incarnation: "two", NotificationsRevision: 3, ActivityRevision: 4}
	if !d.ApplyPriorityActionResult(b.Incarnation, b.FlightID, b.Request, result, nil) || !d.priorityActionPending(item.ID, core.PriorityActionDismiss) {
		t.Fatal("flight did not wait for projections")
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "two", Revision: 3, Items: []core.PriorityItem{item}}, &core.PriorityActivity{Incarnation: "two", Revision: 4, HighWaterSeq: 10})
	if d.priorityActionPending(item.ID, core.PriorityActionDismiss) {
		t.Fatal("confirmed flight still pending")
	}
	raw, ok = d.startPriorityAction(item, core.PriorityActionDismiss, nil)
	if !ok {
		t.Fatal("start C")
	}
	c := raw.(DashboardActionPriorityAction)
	if !d.ApplyPriorityActionResult(c.Incarnation, c.FlightID, c.Request, result, nil) || d.priorityActionPending(item.ID, core.PriorityActionDismiss) {
		t.Fatal("already confirmed flight remained pending")
	}
}

func TestProjectionDraftKeysAndFormText(t *testing.T) {
	s := runningSession()
	native := core.PriorityItem{ID: "native-a", SessionID: s.ID, Kind: core.PriorityKindNative, Form: &core.PriorityFormRef{Message: "first prompt"}}
	d := projectionDashboard(native, PriorityTabActivity)
	a := d.activeNotification()
	keyA, target := d.quickReplyKey(a)
	d.quickReplyMut(keyA, target).editor.SetSingleLinePromptText("draft A")
	native.ID = "native-b"
	d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{native}})
	b := d.activeNotification()
	keyB, targetB := d.quickReplyKey(b)
	if keyA == keyB || target != targetB || d.quickReplyMut(keyB, targetB).editor.SingleLinePromptText() != "" {
		t.Fatal("native occurrences shared a draft")
	}
	for _, historical := range []bool{false, true} {
		native.Kind = core.PriorityKindForm
		native.Historical = historical
		d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{native}})
		if got := d.selectedNotificationText(d.activeNotification()); got != "first prompt" {
			t.Fatalf("form text = %q", got)
		}
	}
}

func TestProjectionSkipFIFOAndLeadingPreview(t *testing.T) {
	s := runningSession()
	items := []core.PriorityItem{{ID: "a", SessionID: s.ID, Kind: core.PriorityKindUpdate, Headline: "first", CreatedAtMs: 7, Actions: core.PriorityActions{Skip: true}}, {ID: "b", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{Skip: true}}, {ID: "c", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{Skip: true}}}
	d := projectionDashboard(items[0], PriorityTabNotifications)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Items: items}, nil)
	if title, ms, ok := d.newestDecisionPreview(); !ok || title.String() != "first" || ms != 7 {
		t.Fatalf("preview = %q, %d, %v", title, ms, ok)
	}
	for _, id := range []string{"a", "b", "a"} {
		if !d.focusPriorityCard(priorityCardKey(id)) {
			t.Fatalf("focus %s", id)
		}
		e := d.activeNotification()
		d.activateNotification(e, d.gestureForNotification(e, CommandIdNotificationSkip))
	}
	if !reflect.DeepEqual(d.notifications.skipped, []string{"b", "a"}) {
		t.Fatalf("skip order = %v", d.notifications.skipped)
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Items: items[1:]}, nil)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Items: items}, nil)
	deck := d.priorityDeck()
	if deck[len(deck)-1].item.ID != "c" || deck[0].item.ID != "a" {
		t.Fatalf("deferred order = %v", deck)
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "two", Items: items}, nil)
	if len(d.notifications.skipped) != 0 {
		t.Fatal("skip state survived incarnation")
	}
}

func TestProjectionDefaultReplyAndWorkAcknowledgement(t *testing.T) {
	s := runningSession()
	for _, allow := range []bool{false, true} {
		t.Run(map[bool]string{false: "forbidden", true: "allowed"}[allow], func(t *testing.T) {
			item := core.PriorityItem{ID: core.PriorityTurnItemID(s.ID, "episode"), SessionID: s.ID, EpisodeID: "episode", Kind: core.PriorityKindFollowUp, Reasons: []core.PriorityReason{core.PriorityReasonAnswer, core.PriorityReasonWorkComplete}, Actions: core.PriorityActions{QuickReply: allow, OpenSession: true, AckWorkOnOpen: allow, Dismiss: true}}
			d := projectionDashboard(item, PriorityTabNotifications)
			e := d.activeNotification()
			if marker := e.marker(); !strings.Contains(marker, "Answer") || !strings.Contains(marker, "Work complete") {
				t.Fatalf("marker = %q", marker)
			}
			g := d.gestureForNotification(e, CommandIdNotificationSend)
			g.text = "reply"
			action := d.activateNotification(e, g)
			if allow {
				if _, ok := action.(DashboardActionNotificationReply); !ok {
					t.Fatalf("send = %T", action)
				}
			} else if _, ok := action.(DashboardActionNone); !ok {
				t.Fatalf("forbidden send = %T", action)
			}
			e = d.activeNotification()
			g = d.gestureForNotification(e, CommandIdNotificationOpen)
			action = d.activateNotification(e, g)
			ack, ok := action.(DashboardActionPriorityAction)
			if ok != allow {
				t.Fatalf("acknowledgement = %T", action)
			}
			if ok && (ack.Request.Action != core.PriorityActionAcknowledgeWork || ack.Request.EpisodeID != "episode" || ack.OpenSession == nil) {
				t.Fatalf("acknowledgement = %#v", ack)
			}
		})
	}
}

func TestProjectionStickyActivityEditor(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityTurnItemID(s.ID, "episode"), SessionID: s.ID, Kind: core.PriorityKindFollowUp, EpisodeID: "episode", Actions: core.PriorityActions{QuickReply: true, Suspend: true, OpenSession: true}}
	d := projectionDashboard(item, PriorityTabActivity)
	d.focus = FocusNotifications
	d.syncStickyActivityReply(d.activeNotification())
	item.Historical = true
	item.Actions = core.PriorityActions{OpenSession: true}
	d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{item}})
	e := d.activeNotification()
	if !d.priorityCanQuickReply(e) || d.priorityCanSuspend(e) || e.followUpDismissItemID(s.ID) != nil {
		t.Fatal("sticky editor did not survive transition correctly")
	}
	d.ShowSession()
	if d.priorityCanQuickReply(e) {
		t.Fatal("editor survived blur")
	}
	d.ShowPriority()
	d.focus = FocusNotifications
	d.syncStickyActivityReply(d.activeNotification())
	if d.priorityCanQuickReply(d.activeNotification()) {
		t.Fatal("historical editor mounted without live focus")
	}
}

func TestProjectionHistoricalFailuresDoNotBorrowLiveError(t *testing.T) {
	s := runningSession()
	message := "current error"
	s.LastError = &message
	for _, attention := range []core.SessionAttention{core.SessionAttentionFailed, core.SessionAttentionUnreachable} {
		t.Run(string(attention), func(t *testing.T) {
			item := core.PriorityItem{ID: "failure", SessionID: s.ID, Kind: core.PriorityKindFailure, FailureAttention: attention, Historical: true, Actions: core.PriorityActions{OpenSession: true}}
			d := dashboardWithSession(s)
			d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 1, Items: []core.PriorityItem{item}})
			d.ShowPriority()
			d.SetPriorityTab(PriorityTabActivity)
			e := d.activeNotification()
			want := "Session failed"
			if attention == core.SessionAttentionUnreachable {
				want = "Unreachable"
			}
			if got := d.selectedNotificationText(e); got != want {
				t.Fatalf("failure = %q, want %q", got, want)
			}
			if d.priorityCanDismiss(e) {
				t.Fatal("historical failure dismissible")
			}
		})
	}
}

func TestProjectionNativeReplyCompletionAndPasteIdentity(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: "native-a", SessionID: s.ID, TargetSessionID: s.ID, Kind: core.PriorityKindNative, Form: &core.PriorityFormRef{Native: true, Message: "prompt"}, Actions: core.PriorityActions{QuickReply: true}}
	d := projectionDashboard(item, PriorityTabNotifications)
	d.focus = FocusNotifications
	oldPaste := d.PasteTarget()
	e := d.activeNotification()
	g := d.gestureForNotification(e, CommandIdNotificationSend)
	g.text = "first"
	sent, ok := d.activateNotification(e, g).(DashboardActionNotificationReply)
	if !ok || sent.Prompt.DismissPriorityItem != nil {
		t.Fatal("native send did not preserve independent prompt")
	}
	item.ID = "native-b"
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2, Items: []core.PriorityItem{item}}, nil)
	if d.ApplyClipboardText(&oldPaste, "stale") {
		t.Fatal("paste followed native replacement")
	}
	if !d.NotificationReplyUnconfirmed(s.ID, sent.Prompt.CommandID, "waiting") {
		t.Fatal("unconfirmed native reply not found by target and command")
	}
	// Replacing native-a with native-b (or a follow-up for the same session)
	// must report recoverableInCard == false because native-a's draft key is no
	// longer owned by any live card.
	if settled, recoverable := d.NotificationReplyFinished(s.ID, sent.Prompt.CommandID, errors.New("refused")); !settled || recoverable {
		t.Fatalf("replaced native reply finished = (%v, %v), want (true, false)", settled, recoverable)
	}
	if settled, _ := d.NotificationReplyFinished(s.ID, sent.Prompt.CommandID, nil); settled {
		t.Fatal("native reply completed twice")
	}
	// While the original native item is still present, its failed reply IS
	// recoverable in its own card.
	e = d.activeNotification()
	g = d.gestureForNotification(e, CommandIdNotificationSend)
	g.text = "second"
	sentB, ok := d.activateNotification(e, g).(DashboardActionNotificationReply)
	if !ok {
		t.Fatal("second native send failed")
	}
	if settled, recoverable := d.NotificationReplyFinished(s.ID, sentB.Prompt.CommandID, errors.New("refused")); !settled || !recoverable {
		t.Fatalf("live native reply finished = (%v, %v), want (true, true)", settled, recoverable)
	}
}

func TestProjectionDecisionDraftSurvivesPriorityRefresh(t *testing.T) {
	s := runningSession()
	card := decisionAt("d", s.ID, 1)
	item := core.PriorityItem{ID: core.PriorityDecisionItemID("d"), DecisionID: "d", SessionID: s.ID, Kind: core.PriorityKindDecision}
	d := projectionDashboard(item, PriorityTabNotifications)
	d.SetDecisionCards([]core.DecisionCard{card})
	d.decisionReplyMut("d", s.ID).editor.SetSingleLinePromptText("keep this")
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2}, nil)
	if got := d.decisionReplyMut("d", s.ID).editor.SingleLinePromptText(); got != "keep this" {
		t.Fatalf("decision draft = %q", got)
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 3, Items: []core.PriorityItem{item}}, nil)
	if got := d.activeNotification(); got == nil || got.decision == nil {
		t.Fatal("held decision body lost on priority refresh")
	}
}

func TestProjectionLoadingDecisionSurface(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityDecisionItemID("d"), DecisionID: "d", SessionID: s.ID, Kind: core.PriorityKindDecision, Actions: core.PriorityActions{OpenSession: true, Skip: true, Dismiss: true}}
	d := projectionDashboard(item, PriorityTabNotifications)
	d.focus = FocusNotifications
	lines := strings.Join(drawn(d, 120, 40), "\n")
	if !strings.Contains(lines, "Loading decision…") {
		t.Fatalf("loading placeholder absent:\n%s", lines)
	}
	for _, kind := range []decisionControlKind{decisionControlConfirm, decisionControlAsk, decisionControlSteer, decisionControlDismiss} {
		if _, ok := d.surfaceForm.ControlArea(SurfaceControlDecision{DecisionID: "d", Kind: kind}); ok {
			t.Fatalf("loading decision exposes control %v", kind)
		}
	}
	for _, command := range []CommandId{CommandIdNotificationOpen, CommandIdNotificationSkip} {
		if _, ok := d.surfaceForm.ControlArea(SurfaceControlNotification{Command: command, ItemID: item.ID}); !ok {
			t.Errorf("loading decision missing control %v", command)
		}
	}
	if _, ok := spec(CommandIdNotificationDefault).available(d).(AvailabilityHidden); !ok {
		t.Fatal("loading decision must hide CommandIdNotificationDefault")
	}
	if action := d.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) || !d.ViewingPriority() {
		t.Fatalf("Enter on loading decision = %#v, viewingPriority=%v", action, d.ViewingPriority())
	}
	// A loading decision must never fall through to the session's follow-up editor.
	d.quickReplyMut(s.ID, s.ID).editor.SetSingleLinePromptText("follow-up draft")
	if reply, ok := d.existingReply(d.activeNotification()); ok && reply != nil && reply.editor.SingleLinePromptText() == "follow-up draft" {
		t.Fatal("loading decision resolved to session follow-up editor")
	}
}

func TestProjectionQuickReplyEditorLifecycle(t *testing.T) {
	s := runningSession()
	native := core.PriorityItem{
		ID:              "native:s1:req-1",
		SessionID:       s.ID,
		TargetSessionID: s.ID,
		Kind:            core.PriorityKindNative,
		Form:            &core.PriorityFormRef{Holder: s.ID, RequestID: "req-1", Native: true, Message: "Continue?"},
		Actions:         core.PriorityActions{QuickReply: true, OpenSession: true, Skip: true},
	}
	d := projectionDashboard(native, PriorityTabNotifications)
	d.focus = FocusNotifications

	// 1. Rendering an active untouched native card creates an editor; removing
	// the item retires that empty editor immediately.
	drawn(d, 120, 40)
	if _, ok := d.notifications.replies[native.ID]; !ok {
		t.Fatal("expected active native card draw to allocate editor")
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2}, nil)
	if _, ok := d.notifications.replies[native.ID]; ok {
		t.Fatal("empty editor was not retired when native prompt vanished")
	}

	// 2. A typed unsent draft survives temporary omission (e.g. checkpoint) and
	// restores when the same native item returns.
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 3, Count: 1, Items: []core.PriorityItem{native}}, nil)
	d.HandleKey(key('u'))
	d.HandleKey(key('s'))
	d.HandleKey(key('e'))
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 4}, nil)
	if reply := d.notifications.replies[native.ID]; reply == nil || reply.editor.SingleLinePromptText() != "use" {
		t.Fatalf("typed native draft lost on transient omission: %#v", reply)
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 5, Count: 1, Items: []core.PriorityItem{native}}, nil)
	if got := d.quickReplyMut(native.ID, s.ID).editor.SingleLinePromptText(); got != "use" {
		t.Fatalf("restored native draft = %q, want %q", got, "use")
	}

	// 3. A pending submission stays until settled, then retires once empty and
	// unowned; failing a native reply does not reveal an unrelated follow-up card.
	sent, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionNotificationReply)
	if !ok {
		t.Fatalf("expected native send action, got %#v", sent)
	}
	followUp := core.PriorityItem{
		ID:        "reply:" + s.ID + ":m1",
		SessionID: s.ID,
		Kind:      core.PriorityKindFollowUp,
		Actions:   core.PriorityActions{QuickReply: true, OpenSession: true},
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 6, Count: 1, Items: []core.PriorityItem{followUp}}, nil)
	if _, ok := d.notifications.replies[native.ID]; !ok {
		t.Fatal("pending native editor was retired before settlement")
	}
	d.notifications.priority.current().reveal = false
	if !d.NotificationReplyUnconfirmed(s.ID, sent.Prompt.CommandID, "timeout") {
		t.Fatal("unconfirmed native reply not found")
	}
	if d.notifications.priority.current().reveal {
		t.Fatal("native reply error revealed unrelated follow-up card for same session")
	}
	if settled, recoverable := d.NotificationReplyFinished(s.ID, sent.Prompt.CommandID, nil); !settled || recoverable {
		t.Fatalf("settled native reply = (%v, %v), want (true, false)", settled, recoverable)
	}
	if _, ok := d.notifications.replies[native.ID]; ok {
		t.Fatal("settled empty native editor was not retired")
	}
}

func TestProjectionAllSkippedCyclesOldest(t *testing.T) {
	s := runningSession()
	items := []core.PriorityItem{{ID: "a", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{Skip: true}}, {ID: "b", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{Skip: true}}}
	d := projectionDashboard(items[0], PriorityTabNotifications)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Items: items}, nil)
	for _, want := range []string{"a", "b", "a", "b"} {
		e := d.activeNotification()
		if e == nil || e.item.ID != want {
			t.Fatalf("active = %#v, want %s", e, want)
		}
		d.activateNotification(e, d.gestureForNotification(e, CommandIdNotificationSkip))
	}
}

func TestProjectionFollowUpDraftAcrossTabs(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityTurnItemID(s.ID, "ep"), SessionID: s.ID, EpisodeID: "ep", Kind: core.PriorityKindFollowUp, Actions: core.PriorityActions{QuickReply: true}}
	d := projectionDashboard(item, PriorityTabActivity)
	k, target := d.quickReplyKey(d.activeNotification())
	d.quickReplyMut(k, target).editor.SetSingleLinePromptText("shared")
	d.SetPriorityTab(PriorityTabNotifications)
	k2, target2 := d.quickReplyKey(d.activeNotification())
	if k != k2 || target != target2 || d.quickReplyMut(k2, target2).editor.SingleLinePromptText() != "shared" {
		t.Fatal("follow-up draft changed across tabs")
	}
	e := d.activeNotification()
	g := d.gestureForNotification(e, CommandIdNotificationSend)
	g.text = "shared"
	reply, ok := d.activateNotification(e, g).(DashboardActionNotificationReply)
	if !ok || reply.Prompt.DismissPriorityItem == nil || *reply.Prompt.DismissPriorityItem != item.ID {
		t.Fatalf("follow-up reply = %#v", reply)
	}
}

func TestProjectionCapabilitySurfaceAndDispatch(t *testing.T) {
	s := runningSession()
	cases := []struct {
		name    string
		command CommandId
		enable  func(*core.PriorityActions)
	}{
		{"open", CommandIdNotificationOpen, func(a *core.PriorityActions) { a.OpenSession = true }},
		{"suspend", CommandIdNotificationSuspend, func(a *core.PriorityActions) { a.Suspend = true }},
		{"dismiss", CommandIdNotificationClear, func(a *core.PriorityActions) { a.Dismiss = true }},
		{"ignore", CommandIdNotificationIgnoreSession, func(a *core.PriorityActions) { a.IgnoreFollowUps = true }},
		{"skip", CommandIdNotificationSkip, func(a *core.PriorityActions) { a.Skip = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindFollowUp, EpisodeID: "episode"}
			d := projectionDashboard(item, PriorityTabNotifications)
			d.focus = FocusNotifications
			control := SurfaceControlNotification{Command: tc.command, ItemID: item.ID}
			drawn(d, 120, 40)
			if _, ok := d.surfaceForm.ControlArea(control); ok {
				t.Fatal("forbidden button rendered")
			}
			if _, ok := spec(tc.command).available(d).(AvailabilityHidden); !ok {
				t.Fatal("forbidden command visible")
			}
			if _, ok := d.DispatchCommand(tc.command).(DashboardActionNone); !ok {
				t.Fatal("forbidden command dispatched")
			}
			tc.enable(&item.Actions)
			d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2, Items: []core.PriorityItem{item}}, nil)
			drawn(d, 120, 40)
			if _, ok := d.surfaceForm.ControlArea(control); !ok {
				t.Fatal("allowed button missing")
			}
			if _, ok := spec(tc.command).available(d).(AvailabilityReady); !ok {
				t.Fatal("allowed command unavailable")
			}
		})
	}
}

func TestProjectionMouseReleaseRevalidatesLiveCard(t *testing.T) {
	s := runningSession()
	for _, command := range []CommandId{
		CommandIdNotificationClear,
		CommandIdNotificationSuspend,
		CommandIdNotificationIgnoreSession,
		CommandIdNotificationOpen,
		CommandIdNotificationSend,
	} {
		for _, historical := range []bool{false, true} {
			t.Run(strconv.Itoa(int(command))+"/"+strconv.FormatBool(historical), func(t *testing.T) {
				item := core.PriorityItem{
					ID:        "reply:" + s.ID + ":m1",
					SessionID: s.ID,
					Kind:      core.PriorityKindFollowUp,
					Reasons:   []core.PriorityReason{core.PriorityReasonAnswer},
					Actions: core.PriorityActions{
						QuickReply:      true,
						OpenSession:     true,
						Dismiss:         true,
						Suspend:         true,
						IgnoreFollowUps: true,
					},
				}
				if command != CommandIdNotificationOpen {
					item.EpisodeID = "episode"
				}
				d := projectionDashboard(item, PriorityTabNotifications)
				d.focus = FocusNotifications
				if command == CommandIdNotificationSend {
					d.quickReplyMut(s.ID, s.ID).editor.SetSingleLinePromptText("reply text")
				}
				drawn(d, 120, 40)
				area, ok := d.surfaceForm.ControlArea(SurfaceControlNotification{Command: command, ItemID: item.ID})
				if !ok {
					t.Fatal("button missing")
				}
				at := uv.Pos(area.Min.X, area.Min.Y)
				d.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
				if d.notifications.gesture == nil {
					t.Fatal("button press did not arm gesture")
				}
				if historical {
					item.Historical = true
					item.Actions = core.PriorityActions{OpenSession: true}
				} else {
					item.EpisodeID = "replacement"
					item.Actions.AckWorkOnOpen = true
				}
				d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2, Items: []core.PriorityItem{item}}, nil)
				if action := d.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at)); !reflect.DeepEqual(action, DashboardActionNone{}) {
					t.Fatalf("stale release = %#v", action)
				}
				if command == CommandIdNotificationSend {
					if got := d.quickReplyMut(s.ID, s.ID).editor.SingleLinePromptText(); got != "reply text" {
						t.Fatalf("aborted send lost draft: %q", got)
					}
				}
			})
		}
	}
}

func TestProjectionKeyboardReplyAndOpen(t *testing.T) {
	s := runningSession()
	t.Run("reply", func(t *testing.T) {
		item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{QuickReply: true}}
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		d.HandleKey(key('h'))
		d.HandleKey(key('i'))
		if _, ok := spec(CommandIdNotificationDefault).available(d).(AvailabilityReady); !ok {
			t.Fatal("nonempty reply not ready")
		}
		if action := d.HandleKey(key(tea.KeyEnter)); action == nil {
			t.Fatal("enter returned nil")
		} else if reply, ok := action.(DashboardActionNotificationReply); !ok || reply.SessionID != s.ID {
			t.Fatalf("enter = %#v", action)
		}
	})
	t.Run("forbidden", func(t *testing.T) {
		item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindUpdate}
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		if _, ok := spec(CommandIdNotificationDefault).available(d).(AvailabilityHidden); !ok {
			t.Fatal("blank forbidden enter visible")
		}
		if action := d.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
			t.Fatalf("forbidden enter = %#v", action)
		}
	})
	t.Run("blank opens", func(t *testing.T) {
		item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{OpenSession: true}}
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		d.HandleKey(key(tea.KeyEnter))
		if d.ViewingPriority() {
			t.Fatal("blank enter did not open session")
		}
	})
	t.Run("skip shortcut", func(t *testing.T) {
		item := core.PriorityItem{ID: "item", SessionID: s.ID, Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{Skip: true}}
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		if _, ok := d.HandleKey(altKey('s')).(DashboardActionNotificationSkip); !ok {
			t.Fatal("Alt+s did not skip")
		}
	})
}

func TestProjectionAwayUsesWaitingSessionOrder(t *testing.T) {
	first := runningSession()
	first.ID = "s1"
	first.Title = "First waiting session"
	first.ACPSessionTitle = nil
	second := runningSession()
	second.ID = "s2"
	second.Title = "Second waiting session"
	second.ACPSessionTitle = nil
	d := dashboardWithSession(first)
	d.state.Mut().Sessions.Insert(second.ID, second)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", WaitingSessionIDs: []string{"s2", "s1"}, Items: []core.PriorityItem{{ID: "a", SessionID: "s1"}, {ID: "b", SessionID: "s2"}}}, nil)
	d.SetOperatorPresence(core.OperatorPresence{Away: true, Revision: 1})
	text := strings.Join(drawn(d, 120, 48), "\n")
	waiting := strings.Index(text, "Waiting for you:")
	if waiting < 0 {
		t.Fatalf("waiting list absent:\n%s", text)
	}
	text = text[waiting:]
	a, b := strings.Index(text, second.ListedTitle()), strings.Index(text, first.ListedTitle())
	if a < 0 || b < 0 || a >= b {
		t.Fatalf("waiting order missing or incorrect:\n%s", text)
	}
}

func TestProjectionLiveFailureUsesCurrentDiagnostics(t *testing.T) {
	s := runningSession()
	message := "distinct current failure"
	s.LastError = &message
	cases := []struct {
		attention core.SessionAttention
		want      string
		level     AttentionLevel
	}{
		{core.SessionAttentionFailed, message, AttentionLevelFailed},
		{core.SessionAttentionUnreachable, "The session's worker cannot be reached.", AttentionLevelUnreachable},
	}
	for _, tc := range cases {
		t.Run(string(tc.attention), func(t *testing.T) {
			item := core.PriorityItem{ID: "failure", SessionID: s.ID, Kind: core.PriorityKindFailure, FailureAttention: tc.attention, Actions: core.PriorityActions{OpenSession: true}}
			d := dashboardWithSession(s)
			d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 1, Items: []core.PriorityItem{item}})
			d.ShowPriority()
			d.SetPriorityTab(PriorityTabActivity)
			e := d.activeNotification()
			if got := d.selectedNotificationText(e); got != tc.want {
				t.Fatalf("failure text = %q, want %q", got, tc.want)
			}
			if e.failureAttentionLevel() != tc.level || e.marker() != attentionGlyph(tc.level) {
				t.Fatalf("failure marker = %q", e.marker())
			}
			if d.priorityCanDismiss(e) {
				t.Fatal("failure dismissible")
			}
			lines := strings.Join(drawn(d, 120, 40), "\n")
			if !strings.Contains(lines, tc.want) {
				t.Fatalf("failure text not drawn:\n%s", lines)
			}
			if _, ok := d.surfaceForm.ControlArea(SurfaceControlNotification{Command: CommandIdNotificationClear, ItemID: item.ID}); ok {
				t.Fatal("failure dismiss button rendered")
			}
		})
	}
	if AttentionLevelFailed == AttentionLevelUnreachable {
		t.Fatal("failure levels must distinguish unreachable")
	}
}

func TestProjectionCombinedAnswerWorkActions(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityTurnItemID(s.ID, "ep"), SessionID: s.ID, EpisodeID: "ep", Kind: core.PriorityKindFollowUp, Reasons: []core.PriorityReason{core.PriorityReasonAnswer, core.PriorityReasonWorkComplete}, Actions: core.PriorityActions{QuickReply: true, Dismiss: true, OpenSession: true, AckWorkOnOpen: true}}
	t.Run("dismiss", func(t *testing.T) {
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		action, ok := d.DispatchCommand(CommandIdNotificationClear).(DashboardActionPriorityAction)
		if !ok || action.Request.Action != core.PriorityActionDismiss || action.Request.ItemID != item.ID {
			t.Fatalf("dismiss = %#v", action)
		}
		if action.OpenSession != nil || len(d.notifications.priorityActionFlights) != 1 {
			t.Fatal("dismiss started more than one operation")
		}
	})
	t.Run("reply", func(t *testing.T) {
		d := projectionDashboard(item, PriorityTabNotifications)
		d.focus = FocusNotifications
		e := d.activeNotification()
		g := d.gestureForNotification(e, CommandIdNotificationSend)
		g.text = "follow up"
		action, ok := d.activateNotification(e, g).(DashboardActionNotificationReply)
		if !ok || action.Prompt.DismissPriorityItem == nil || *action.Prompt.DismissPriorityItem != item.ID {
			t.Fatalf("reply = %#v", action)
		}
	})
	for _, tc := range []struct {
		name string
		tab  PriorityTab
		ack  bool
	}{{"notifications", PriorityTabNotifications, true}, {"activity", PriorityTabActivity, false}} {
		t.Run(tc.name, func(t *testing.T) {
			projected := item
			projected.Actions.AckWorkOnOpen = tc.ack
			d := projectionDashboard(projected, tc.tab)
			d.focus = FocusNotifications
			action := d.DispatchCommand(CommandIdNotificationOpen)
			ack, ok := action.(DashboardActionPriorityAction)
			if ok != tc.ack {
				t.Fatalf("open = %#v", action)
			}
			if ok && (ack.Request.Action != core.PriorityActionAcknowledgeWork || ack.Request.EpisodeID != "ep" || ack.OpenSession == nil) {
				t.Fatalf("ack = %#v", ack)
			}
			if !tc.ack && len(d.notifications.priorityActionFlights) != 0 {
				t.Fatal("activity opened with an acknowledgement")
			}
		})
	}
}

func TestProjectionStickyEditorSendAndBlur(t *testing.T) {
	s := runningSession()
	makeSticky := func() (*DashboardState, core.PriorityItem) {
		item := core.PriorityItem{ID: core.PriorityTurnItemID(s.ID, "ep"), SessionID: s.ID, EpisodeID: "ep", Kind: core.PriorityKindFollowUp, Actions: core.PriorityActions{QuickReply: true, Suspend: true, OpenSession: true}}
		d := projectionDashboard(item, PriorityTabActivity)
		d.focus = FocusNotifications
		d.HandleKey(key('a'))
		item.Historical = true
		item.Actions = core.PriorityActions{OpenSession: true}
		d.SetPriority(nil, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{item}})
		return d, item
	}
	t.Run("send", func(t *testing.T) {
		d, _ := makeSticky()
		d.HandleKey(key('b'))
		e := d.activeNotification()
		if !d.priorityCanQuickReply(e) || d.priorityCanSuspend(e) {
			t.Fatal("historical editor transition")
		}
		reply, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionNotificationReply)
		if !ok || reply.Prompt.DismissPriorityItem != nil || reply.Prompt.Payload.Text != "ab" {
			t.Fatalf("sticky send = %#v", reply)
		}
		if d.priorityCanQuickReply(d.activeNotification()) {
			t.Fatal("editor stayed mounted after send")
		}
	})
	for _, tc := range []struct {
		name string
		blur func(*DashboardState)
	}{
		{"cycle", func(d *DashboardState) { d.CycleFocus(false) }},
		{"sessions", func(d *DashboardState) { d.FocusSessions() }},
		{"session", func(d *DashboardState) { d.ShowSession() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := makeSticky()
			tc.blur(d)
			if d.priorityCanQuickReply(d.activeNotification()) || d.notifications.stickyActivityReplyKey != "" {
				t.Fatal("editor survived blur")
			}
		})
	}
}

func TestProjectionOpenInNotificationsControl(t *testing.T) {
	s := runningSession()
	item := core.PriorityItem{ID: core.PriorityDecisionItemID("d"), DecisionID: "d", SessionID: s.ID, Kind: core.PriorityKindDecision, Actions: core.PriorityActions{OpenInNotifications: true, OpenSession: true}}
	d := projectionDashboard(item, PriorityTabActivity)
	d.focus = FocusNotifications
	d.focusPriorityCard(priorityCardKey(item.ID))
	drawn(d, 120, 40)
	control := SurfaceControlNotification{Command: CommandIdNotificationOpenInNotifications, ItemID: item.ID}
	if _, ok := d.surfaceForm.ControlArea(control); !ok {
		t.Fatal("open in notifications button missing")
	}
	if _, ok := spec(CommandIdNotificationOpenInNotifications).available(d).(AvailabilityReady); !ok {
		t.Fatal("open in notifications command unavailable")
	}
	if action := d.DispatchCommand(CommandIdNotificationOpenInNotifications); !reflect.DeepEqual(action, DashboardActionNone{}) || d.PriorityTab() != PriorityTabNotifications || d.activeNotification().key() != priorityCardKey(item.ID) {
		t.Fatalf("open in notifications = %#v", action)
	}
	d.SetPriorityTab(PriorityTabActivity)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "one", Revision: 2}, &core.PriorityActivity{Incarnation: "one", HighWaterSeq: 10, Items: []core.PriorityItem{item}})
	if _, ok := spec(CommandIdNotificationOpenInNotifications).available(d).(AvailabilityHidden); !ok {
		t.Fatal("missing target command enabled")
	}
	if action := d.DispatchCommand(CommandIdNotificationOpenInNotifications); !reflect.DeepEqual(action, DashboardActionNone{}) || d.PriorityTab() != PriorityTabActivity {
		t.Fatal("missing target activated")
	}
}
