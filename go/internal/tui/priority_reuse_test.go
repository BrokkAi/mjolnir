package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// priorityReuseRig is a dashboard with every kind of Priority card and the
// screen it is drawn on.
type priorityReuseRig struct {
	d            *DashboardState
	chats        map[string]*chat.ActiveChat
	w, h         int
	theme        core.UiTheme
	ascii        bool
	clock        time.Time
	dec, act     []core.PriorityItem
	cards        []core.DecisionCard
	closed       *chat.ActiveChat
	language     l10n.Language
	conversation bool
	// did is what the last step's click or drag did.
	did string
}

func newPriorityReuseRig() *priorityReuseRig {
	d, chats := expandedDecisionFixture()
	r := &priorityReuseRig{d: d, chats: chats, w: 120, h: 40, theme: core.UiThemeMidnight, clock: decisionFixtureNow}
	d.nowFunc = func() time.Time { return r.clock }
	created := decisionFixtureNow.Add(-90 * time.Second).UnixMilli()
	all := core.PriorityActions{QuickReply: true, Suspend: true, Dismiss: true, IgnoreFollowUps: true, Skip: true, OpenSession: true, OpenInNotifications: true}
	r.act = slices.Clone(d.activity.activity.Items)
	r.dec = slices.Clone(d.activity.decisions.Items)
	long := "# **Result**\n\n" + strings.Repeat("Some *words* and `code` 界 ", 40) + "\n\n- one\n- two\n\n```go\nx := 1\n```\n" + strings.Repeat("tail ", 60)
	for i := range 8 {
		text := fmt.Sprintf("Message %d\n%s", i, long)
		sid := []string{"i1", "i1", "d1", "d2"}[i%4]
		d.notifications.messages[notificationMessageKey{sessionID: sid, item: fmt.Sprintf("m%d", i), ordinal: 1}] = notificationMessage{text: &text}
		item := core.PriorityItem{ID: fmt.Sprintf("p%d", i), SessionID: sid, Kind: core.PriorityKindFollowUp, Reasons: []core.PriorityReason{core.PriorityReasonAnswer}, CreatedAtMs: created - int64(i), Message: &core.PriorityMessageRef{MessageID: fmt.Sprintf("m%d", i), Revision: 1}, Actions: all}
		r.act = append(r.act, item)
		r.dec = append(r.dec, item)
	}
	r.act = append(r.act, core.PriorityItem{ID: "fail", SessionID: "d1", Kind: core.PriorityKindFailure, Headline: "It broke", CreatedAtMs: created, Actions: all},
		core.PriorityItem{ID: "launch", SessionID: "gone", Kind: core.PriorityKindLaunch, Launch: &core.PriorityLaunchRef{Error: "no host"}, CreatedAtMs: created})
	a, b := decisionFixtureCard("da", "d1"), decisionFixtureCard("db", "d2")
	b.Kind, b.ReviewRoot, b.ReviewRound = core.DecisionCardKindReviewCheckin, "/x/repo", 3
	r.cards = []core.DecisionCard{a, b}
	for _, id := range []string{"da", "db", "loading"} {
		r.dec = append(r.dec, core.PriorityItem{ID: core.PriorityDecisionItemID(id), SessionID: map[string]string{"da": "d1", "db": "d2", "loading": "i1"}[id], Kind: core.PriorityKindDecision, DecisionID: id, CreatedAtMs: created, Actions: all})
	}
	r.publish()
	return r
}

func (r *priorityReuseRig) publish() {
	r.d.SetDecisionCards(slices.Clone(r.cards))
	setTestPriority(r.d, slices.Clone(r.dec), slices.Clone(r.act))
}

// frame draws a frame and writes down all of it: cells, styles, what a click
// reaches, and what a selection copies.
func (r *priorityReuseRig) frame() string {
	d := r.d
	buffer := uv.NewBuffer(r.w, r.h)
	symbols := core.SymbolSetUnicode
	if r.ascii {
		symbols = core.SymbolSetAscii
	}
	l10n.Configure(string(r.language))
	chat.WithTheme(r.theme, func() {
		chat.WithSymbols(symbols, func() {
			if !r.conversation {
				terminal := newRatatuiTestTerminal(r.w, r.h)
				terminal.drawPriority(d, r.chats)
				buffer = terminal.buffer
				return
			}
			d.beginSurfaceFrame()
			d.frameSurfaces.Clear()
			d.drawSessionDecisions(chat.NewFrame(buffer), uv.Rect(0, 0, r.w, r.h))
			d.endSurfaceFrame()
		})
	})
	var out strings.Builder
	var style chat.Style
	var target SurfaceControl
	for y := range r.h {
		for x := range r.w {
			cell := buffer.CellAt(x, y)
			out.WriteString(cell.Content)
			if now := chat.CellStyle(cell); now != style {
				style = now
				fmt.Fprintf(&out, "{%v}", style)
			}
			if x%4 != 0 {
				// A control's whole area is written down, so a sample finds it.
				continue
			}
			if now, _ := d.surfaceForm.ControlAt(x, y); now != target {
				target = now
				area, _ := d.surfaceForm.ControlArea(now)
				fmt.Fprintf(&out, "<%#v %v>", now, area)
			}
		}
		out.WriteByte('\n')
	}
	for _, e := range d.notifications.visiblePriorityEvents {
		fmt.Fprintf(&out, "event %v %v %v %v %v\n", e.area, e.key, e.sessionID, e.preview, e.reply)
	}
	state := d.notifications.priority.current()
	fmt.Fprintf(&out, "gestures %d form %v scroll %d pinned %v collapsed %v anchor %v focus %v text %d form text %d did %q\n",
		len(d.notifications.controls), d.notifications.formArea, state.scroll, state.bottomPinned, state.collapsed, state.anchor,
		d.focus, d.notifications.textGeneration, d.notifications.formTextGeneration, r.did)
	if rows := d.notifications.textRows; rows != nil {
		last := len(rows.Rows()) - 1
		fmt.Fprintf(&out, "%d rows\n%s\n", last+1, rows.SelectionText(&chat.SelectionRange{End: chat.ContentPos{Row: last, Col: 999}}))
	}
	r.did = ""
	return out.String()
}

// click presses the last visible card, or its header, where the last frame
// drew it, and reports which card is active then.
func (r *priorityReuseRig) click() {
	area := uv.Rectangle{}
	want := ""
	for _, event := range r.d.notifications.visiblePriorityEvents {
		if header, ok := r.d.surfaceForm.ControlArea(priorityCardControl(event.key)); ok {
			area, want = header, string(event.key)
		}
	}
	at := uv.Pos(area.Min.X+1, area.Min.Y)
	r.d.HandleMouse(mouseAt(leftButtonDown, at))
	r.d.HandleMouse(mouseAt(leftButtonUp, at))
	got := ""
	if active := r.d.notifications.priority.current().active; active != nil {
		got = string(*active)
	}
	r.did = "clicked " + want + " active " + got
	if got != want {
		panic(r.did)
	}
}

// drag selects from the top of the stream to its bottom right.
func (r *priorityReuseRig) drag() {
	selection := chat.NewSelectionState()
	selection.OnMouseDown(4, 4, r.d.FrameSurfaces())
	selection.OnMouseDrag(r.w-8, r.h-3, r.d.FrameSurfaces())
	action, ok := selection.OnMouseUp(r.w-8, r.h-3, r.d.FrameSurfaces()).(chat.SelectionActionCopyRequested)
	if !ok {
		panic("nothing selected")
	}
	surface, ok := action.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		panic("not the stream's text")
	}
	r.did, _ = r.d.NotificationSelectionText(uint64(surface), &action.Range)
}

// checkKeptLayouts fails when a layout is kept for a card that was resolved,
// whether or not its tab or pane is on screen.
func (r *priorityReuseRig) checkKeptLayouts(t *testing.T, step string) {
	t.Helper()
	activity, decisions := r.d.activity.activity, r.d.activity.decisions
	items := map[PriorityTab][]core.PriorityItem{}
	if activity != nil {
		items[PriorityTabActivity] = activity.Items
	}
	if decisions != nil {
		items[PriorityTabNotifications] = decisions.Items
	}
	for _, tab := range []PriorityTab{PriorityTabActivity, PriorityTabNotifications} {
		for key := range r.d.notifications.priority.tabs[tab].layouts {
			if !slices.ContainsFunc(items[tab], func(item core.PriorityItem) bool { return priorityCardKey(item.ID) == key }) {
				t.Fatalf("%s: tab %v keeps the layout of resolved card %s", step, tab, key)
			}
		}
	}
	if layout := r.d.inlineDecisions.layout; layout != nil && r.d.decisionCard(layout.inputs.decision.DecisionID) == nil {
		t.Fatalf("%s: the conversation keeps the layout of a resolved card", step)
	}
}

// checkOwnData fails when a kept layout points into the published list of
// Decision Cards, which would keep every card in it.
func (r *priorityReuseRig) checkOwnData(t *testing.T, step string) {
	t.Helper()
	layouts := []*cardLayout{r.d.inlineDecisions.layout}
	for tab := range r.d.notifications.priority.tabs {
		layouts = slices.AppendSeq(layouts, maps.Values(r.d.notifications.priority.tabs[tab].layouts))
	}
	for _, layout := range layouts {
		if layout == nil || layout.inputs.decision == nil {
			continue
		}
		published := r.d.decisionCard(layout.inputs.decision.DecisionID)
		if layout.inputs.decision == published || layout.content.from.decision == published {
			t.Fatalf("%s: the layout of %s points into the published cards", step, published.DecisionID)
		}
	}
}

// laid says how many cards a step may lay out: every card when negative.
type priorityReuseStep struct {
	name string
	laid int
	do   func(*priorityReuseRig)
}

func priorityReuseScript() []priorityReuseStep {
	step := func(name string, do func(*priorityReuseRig)) priorityReuseStep {
		laid := 2
		switch strings.TrimPrefix(name, "activity/") {
		case "activity", "restart", "conversation", "other tab", "cards return",
			"narrow", "tiny", "short", "wide", "language", "English", "light", "mono", "ascii", "back", "form narrow", "form back":
			laid = -1
		case "steady", "steady2", "tick", "minute", "hour", "reply more", "cursor", "blur", "focus", "rename", "drag after insert", "drag after remove", "tab back":
			laid = 0
		case "message", "card edit", "card loads", "option", "qa", "flight", "insert", "insert above", "inactive question":
			laid = 1
		}
		return priorityReuseStep{name, laid, do}
	}
	key := func(k tea.KeyPressMsg) func(*priorityReuseRig) {
		return func(r *priorityReuseRig) { r.d.handleNotificationKey(k) }
	}
	focus := func(id string) func(*priorityReuseRig) {
		return func(r *priorityReuseRig) {
			r.d.focusPriorityCard(priorityCardKey(id))
			r.d.focus = FocusNotifications
			r.d.notifications.priority.current().reveal = true
		}
	}
	da := string(core.PriorityDecisionItemID("da"))
	card := func(r *priorityReuseRig, id string) *core.DecisionCard { return r.d.decisionCard(id) }
	both := []priorityReuseStep{
		step("steady", func(*priorityReuseRig) {}), step("steady2", func(*priorityReuseRig) {}),
		step("up", func(r *priorityReuseRig) { r.d.movePriorityCard(-1) }), step("up2", func(r *priorityReuseRig) { r.d.movePriorityCard(-1) }),
		step("down", func(r *priorityReuseRig) { r.d.movePriorityCard(1) }),
		step("narrow", func(r *priorityReuseRig) { r.w = 61 }), step("tiny", func(r *priorityReuseRig) { r.w = 14 }), step("short", func(r *priorityReuseRig) { r.w, r.h = 100, 12 }), step("wide", func(r *priorityReuseRig) { r.w, r.h = 140, 60 }),
		step("tick", func(r *priorityReuseRig) { r.clock = r.clock.Add(time.Second) }), step("minute", func(r *priorityReuseRig) { r.clock = r.clock.Add(time.Minute) }), step("hour", func(r *priorityReuseRig) { r.clock = r.clock.Add(time.Hour) }),
		step("language", func(r *priorityReuseRig) { r.language = l10n.Pseudo }), step("English", func(r *priorityReuseRig) { r.language = "en" }),
		step("light", func(r *priorityReuseRig) { r.theme = core.UiThemeLight }), step("mono", func(r *priorityReuseRig) { r.theme = core.UiThemeMono }), step("ascii", func(r *priorityReuseRig) { r.ascii = true }), step("back", func(r *priorityReuseRig) { r.theme, r.ascii = core.UiThemeMidnight, false }),
		step("reply", func(r *priorityReuseRig) { focus("p3")(r); r.d.pasteNotificationReply("hello") }), step("reply more", key(tea.KeyPressMsg{Code: 'x', Text: "x"})), step("cursor", key(tea.KeyPressMsg{Code: tea.KeyLeft})),
		step("blur", func(r *priorityReuseRig) { r.d.FocusSessions() }), step("focus", func(r *priorityReuseRig) { r.d.focus = FocusNotifications }),
		step("scroll", func(r *priorityReuseRig) { r.d.scrollNotification(-7) }), step("scroll2", func(r *priorityReuseRig) { r.d.scrollNotification(-90) }), step("scroll3", func(r *priorityReuseRig) { r.d.scrollNotification(33) }),
		step("rename", func(r *priorityReuseRig) {
			s := *r.d.state.Get().Sessions.GetShared("d1")
			s.Title = "Renamed"
			r.d.state.Mut().Sessions.Insert("d1", s)
		}),
		step("error", func(r *priorityReuseRig) {
			r.d.notifications.priorityActionErrors = map[string]string{"p2": "nope", "p3": "nah"}
		}),
		step("message", func(r *priorityReuseRig) {
			t := "Replaced *text*"
			r.d.notifications.messages[notificationMessageKey{sessionID: "d1", item: "m2", ordinal: 1}] = notificationMessage{text: &t}
		}),
		step("remove", func(r *priorityReuseRig) {
			f := func(i core.PriorityItem) bool { return i.ID == "p4" }
			r.dec = slices.DeleteFunc(r.dec, f)
			r.act = slices.DeleteFunc(r.act, f)
			r.publish()
		}),
		step("insert", func(r *priorityReuseRig) {
			n := core.PriorityItem{ID: "new", SessionID: "d2", Kind: core.PriorityKindFailure, Headline: "New failure", CreatedAtMs: 1, Actions: core.PriorityActions{Dismiss: true}}
			r.dec = slices.Insert(r.dec, 2, n)
			r.act = slices.Insert(r.act, 2, n)
			r.publish()
		}),
		step("position", func(r *priorityReuseRig) { focus("p3")(r); r.d.pasteNotificationReply("kept") }),
		step("insert above", func(r *priorityReuseRig) {
			first := core.PriorityItem{ID: "above", SessionID: "q1", Kind: core.PriorityKindFailure, Headline: "Two\n\nlines", CreatedAtMs: 1, Actions: core.PriorityActions{Dismiss: true, OpenSession: true}}
			r.act = slices.Insert(r.act, 0, first)
			// Items are newest first here, so the last one is on top.
			r.dec = append(r.dec, first)
			r.publish()
		}),
		step("drag after insert", (*priorityReuseRig).drag), step("click after insert", (*priorityReuseRig).click), step("clicked", func(*priorityReuseRig) {}),
		step("remove above", func(r *priorityReuseRig) {
			f := func(i core.PriorityItem) bool { return i.ID == "above" }
			r.act, r.dec = slices.DeleteFunc(r.act, f), slices.DeleteFunc(r.dec, f)
			r.publish()
		}),
		step("drag after remove", (*priorityReuseRig).drag), step("click after remove", (*priorityReuseRig).click), step("clicked again", func(*priorityReuseRig) {}),
		step("other tab", func(r *priorityReuseRig) { r.d.togglePriorityTab() }),
		step("resolved while hidden", func(r *priorityReuseRig) {
			f := func(i core.PriorityItem) bool {
				return i.ID == "fail" || i.ID == core.PriorityDecisionItemID("loading")
			}
			r.act, r.dec = slices.DeleteFunc(r.act, f), slices.DeleteFunc(r.dec, f)
			r.publish()
		}),
		step("tab back", func(r *priorityReuseRig) { r.d.togglePriorityTab() }),
		step("actions", func(r *priorityReuseRig) {
			r.act[3].Actions = core.PriorityActions{Dismiss: true}
			r.dec[4].Actions = core.PriorityActions{OpenSession: true}
			r.publish()
		}),
		step("suspend", func(r *priorityReuseRig) {
			s := *r.d.state.Get().Sessions.GetShared("q2")
			s.State = core.SessionStateStopped
			r.d.state.Mut().Sessions.Insert("q2", s)
		}),
		step("skip", func(r *priorityReuseRig) { r.d.notifications.skipped = append(r.d.notifications.skipped, "p1") }),
		step("all cards resolved", func(r *priorityReuseRig) { r.act, r.dec, r.cards = nil, nil, nil; r.publish() }),
		step("cards return", func(r *priorityReuseRig) {
			all := newPriorityReuseRig()
			r.act, r.dec, r.cards = all.act, all.dec, all.cards
			r.publish()
		}),
		step("no feed", func(r *priorityReuseRig) { r.d.SetPriority(nil, nil) }),
	}
	var script []priorityReuseStep
	script = append(script, step("activity", func(r *priorityReuseRig) { r.d.SetPriorityTab(PriorityTabActivity) }))
	for _, s := range both {
		script = append(script, priorityReuseStep{"activity/" + s.name, s.laid, s.do})
	}
	script = append(script, step("restart", func(r *priorityReuseRig) { *r = *newPriorityReuseRig() }))
	script = append(script, both...)
	script = append(script,
		step("restart", func(r *priorityReuseRig) { *r = *newPriorityReuseRig() }),
		step("decision", focus(da)), step("option", func(r *priorityReuseRig) { r.d.toggleDecisionOption(card(r, "da"), 1) }), step("qa", func(r *priorityReuseRig) { r.d.toggleDecisionContext(card(r, "da"), 0) }), step("qa off", func(r *priorityReuseRig) { r.d.toggleDecisionContext(card(r, "da"), 0) }),
		step("alt-q", key(altKey('q'))), step("type", func(r *priorityReuseRig) { r.d.pasteNotificationReply("because") }),
		step("tab", key(tea.KeyPressMsg{Code: tea.KeyTab})), step("tab2", key(tea.KeyPressMsg{Code: tea.KeyTab})),
		step("enter", key(tea.KeyPressMsg{Code: tea.KeyEnter})),
		step("flight", func(r *priorityReuseRig) {
			r.d.notifications.decisions.inFlight["db"] = decisionInFlight{question: true}
		}), step("done", func(r *priorityReuseRig) { r.d.notifications.decisions.inFlight["db"] = decisionInFlight{done: true} }),
		step("card edit", func(r *priorityReuseRig) {
			r.cards = slices.Clone(r.cards)
			r.cards[0].Summary = "New **summary**"
			r.publish()
		}),
		step("card loads", func(r *priorityReuseRig) {
			r.cards = append(slices.Clone(r.cards), decisionFixtureCard("loading", "i1"))
			r.publish()
		}),
		step("review", focus(string(core.PriorityDecisionItemID("db")))),
	)
	edit := func(d *DashboardState, id string, change func(*core.ElicitationRequest)) {
		req := mutableSessionDetail(d, id).pendingElicitations[0]
		change(&req)
		mutableSessionDetail(d, id).pendingElicitations = []core.ElicitationRequest{req}
	}
	script = append(script,
		step("chatless question", func(r *priorityReuseRig) { r.closed = r.chats["q1"]; delete(r.chats, "q1") }),
		step("inactive question", func(r *priorityReuseRig) { edit(r.d, "q1", func(q *core.ElicitationRequest) { q.Message += " again" }) }),
		step("inactive question back", func(r *priorityReuseRig) {
			edit(r.d, "q1", func(q *core.ElicitationRequest) { q.Message = strings.TrimSuffix(q.Message, " again") })
		}),
		step("question chat back", func(r *priorityReuseRig) { r.chats["q1"] = r.closed }),
		step("question alone", func(r *priorityReuseRig) {
			r.d.focusPriorityCard(priorityKeyOfSession(r.d, PriorityTabNotifications, "q2"))
			r.d.focus = FocusNotifications
			r.d.notifications.priority.current().reveal = true
		}),
		step("question pick", func(r *priorityReuseRig) {
			if _, routed := r.d.HandleNotificationFormEvent(r.chats, altKey('2')); !routed {
				panic("pick not routed")
			}
		}),
		step("answered question left", focus(da)),
		step("its chat closes", func(r *priorityReuseRig) { r.closed = r.chats["q2"]; delete(r.chats, "q2") }),
		step("its chat returns", func(r *priorityReuseRig) { r.chats["q2"] = r.closed }),
	)
	for _, id := range []string{"q1", "q2"} {
		script = append(script,
			step("form "+id, func(r *priorityReuseRig) {
				r.d.focusPriorityCard(priorityKeyOfSession(r.d, PriorityTabNotifications, id))
				r.d.focus = FocusNotifications
				r.d.notifications.priority.current().reveal = true
			}),
			step("pick", func(r *priorityReuseRig) { r.d.HandleNotificationFormEvent(r.chats, altKey('2')) }),
			step("form type", func(r *priorityReuseRig) {
				r.d.HandleNotificationFormEvent(r.chats, tea.KeyPressMsg{Code: tea.KeyDown})
			}),
			step("form short", func(r *priorityReuseRig) { r.h = 11 }), step("form narrow", func(r *priorityReuseRig) { r.w = 40; r.h = 40 }), step("form back", func(r *priorityReuseRig) { r.w = 120 }),
			step("form scroll", func(r *priorityReuseRig) { r.d.scrollNotification(-3) }),
			step("form leave", func(r *priorityReuseRig) { r.d.movePriorityCard(-1) }), step("form return", func(r *priorityReuseRig) { r.d.movePriorityCard(1) }),
			step("form left again", func(r *priorityReuseRig) { r.d.movePriorityCard(-1) }), step("form returned again", func(r *priorityReuseRig) { r.d.movePriorityCard(1) }),
			step("form text", func(r *priorityReuseRig) {
				req := mutableSessionDetail(r.d, id).pendingElicitations[0]
				req.Message = "Other\n\nquestion " + id
				title := "A title"
				req.Title = &title
				mutableSessionDetail(r.d, id).pendingElicitations = []core.ElicitationRequest{req}
			}),
			step("form unload", func(r *priorityReuseRig) { delete(r.chats, id) }),
			step("form error", func(r *priorityReuseRig) { e := "no link"; r.d.SetNotificationFormError(id, &e) }),
		)
	}
	pane := func(do func(*DashboardState)) func(*priorityReuseRig) { return func(r *priorityReuseRig) { do(r.d) } }
	press := func(k tea.KeyPressMsg) func(*priorityReuseRig) {
		return pane(func(d *DashboardState) { d.HandleKey(k) })
	}
	script = append(script,
		step("conversation", func(r *priorityReuseRig) {
			language := r.language
			*r = *newPriorityReuseRig()
			r.language, r.conversation, r.w, r.h = language, true, 90, 50
			second := decisionFixtureCard("dc", "d1")
			second.Headline = "Another choice"
			r.cards = append(r.cards, second)
			r.publish()
			r.d.ShowSession()
			r.d.SelectActiveSession("d1")
			r.d.focus = FocusSessionDecisions
		}),
		step("pane steady", func(*priorityReuseRig) {}), step("pane option", press(altKey('2'))), step("pane type", func(r *priorityReuseRig) { typeDecisionText(r.d, "note") }),
		step("pane tab", press(tea.KeyPressMsg{Code: tea.KeyTab})), step("pane back", press(tea.KeyPressMsg{Code: tea.KeyEscape})),
		step("pane short", func(r *priorityReuseRig) { r.h = 14 }), step("pane down", press(tea.KeyPressMsg{Code: tea.KeyPgDown})), step("pane narrow", func(r *priorityReuseRig) { r.w = 18 }),
		step("pane tall", func(r *priorityReuseRig) { r.w, r.h = 90, 60 }), step("pane language", func(r *priorityReuseRig) { r.language = l10n.Pseudo }), step("pane theme", func(r *priorityReuseRig) { r.language, r.theme = "en", core.UiThemeLight }),
		step("pane tick", func(r *priorityReuseRig) { r.clock = r.clock.Add(time.Hour) }),
		step("pane edit", func(r *priorityReuseRig) {
			r.cards = slices.Clone(r.cards)
			r.cards[0].Headline = "Changed"
			r.publish()
		}),
		step("pane blur", pane(func(d *DashboardState) { d.FocusSessions() })),
		step("pane next", pane(func(d *DashboardState) { d.inlineDecisions.step = 1 })),
		step("pane sent", pane(func(d *DashboardState) { d.notifications.decisions.inFlight["dc"] = decisionInFlight{question: true} })),
		step("pane removed", func(r *priorityReuseRig) { r.cards = r.cards[:2]; r.publish() }),
	)
	return script
}

// priorityContentKept are the steps that change what is around a card's
// message, question or decision (which card is active, its status, whether it
// can be answered) and so must not lay that out again.
var priorityContentKept = []string{
	"activity/up", "activity/up2", "activity/down", "activity/reply", "activity/actions",
	"activity/click after insert", "activity/click after remove",
	"actions", "type", "done", "form error", "form leave", "form return", "form left again", "form returned again",
}

// A card laid out for an earlier frame must draw, hit-test and copy as one laid
// out for this frame does, whatever changed in between, and only the cards
// a step changed are laid out for it.
func TestPriorityCardReuseDrawsWhatAFreshLayoutDraws(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	reused, fresh := newPriorityReuseRig(), newPriorityReuseRig()
	for _, step := range priorityReuseScript() {
		step.do(reused)
		step.do(fresh)
		reused.checkKeptLayouts(t, step.name)
		for tab := range fresh.d.notifications.priority.tabs {
			fresh.d.notifications.priority.tabs[tab].layouts = nil
		}
		fresh.d.inlineDecisions.layout = nil
		before := maps.Clone(reused.d.notifications.priority.current().layouts)
		if got, want := reused.frame(), fresh.frame(); got != want {
			t.Fatalf("%s: reused layouts drew\n%s\nfresh ones\n%s", step.name, got, want)
		}
		reused.checkOwnData(t, step.name)
		if reused.conversation {
			continue
		}
		after := reused.d.notifications.priority.current().layouts
		if cards := len(reused.d.priorityDeck()); len(after) != cards {
			t.Fatalf("%s: %d layouts kept for %d cards", step.name, len(after), cards)
		}
		laid, contents := 0, 0
		for key, layout := range after {
			if before[key] != layout {
				laid++
			}
			if before[key] == nil || before[key].content != layout.content {
				contents++
			}
		}
		if strings.HasSuffix(step.name, "all cards resolved") && len(after) != 0 {
			t.Fatalf("%d layouts kept for a resolved deck", len(after))
		}
		if slices.Contains(priorityContentKept, step.name) && (laid == 0 || contents != 0) {
			t.Fatalf("%s laid out %d cards and the content of %d, want only what is around the content", step.name, laid, contents)
		}
		if step.laid >= 0 && laid > step.laid {
			t.Fatalf("%s laid out %d of %d cards, want at most %d", step.name, laid, len(after), step.laid)
		}
	}
}

func TestPriorityKeepsUnchangedText(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	reused, fresh := newPriorityReuseRig(), newPriorityReuseRig()
	draw := func(step string, change func(*DashboardState)) {
		t.Helper()
		change(reused.d)
		change(fresh.d)
		fresh.d.notifications.priority.current().layouts = nil
		if reused.frame() != fresh.frame() {
			t.Fatalf("%s: drawing, controls or copied text differ from fresh layout", step)
		}
	}
	var key priorityCardKey
	focus := func(id string) {
		key = priorityCardKey(id)
		draw("focus "+id, func(d *DashboardState) {
			d.focusPriorityCard(key)
			d.focus = FocusNotifications
			d.notifications.priority.current().reveal = true
		})
	}
	line := func(fragment string) *chat.Line {
		for _, row := range reused.d.notifications.priority.current().layouts[key].rows {
			if row.selectable != nil && strings.Contains(row.text, fragment) {
				return &row.selectable.Rows()[0]
			}
		}
		t.Fatalf("%s: missing selectable %q", key, fragment)
		return nil
	}
	check := func(step, changed string, change func(*DashboardState), kept ...string) {
		t.Helper()
		before := make(map[string]*chat.Line)
		for _, fragment := range kept {
			before[fragment] = line(fragment)
		}
		draw(step, change)
		line(changed)
		for _, fragment := range kept {
			if line(fragment) != before[fragment] {
				t.Errorf("%s: rebuilt %q", step, fragment)
			}
		}
	}

	for _, r := range []*priorityReuseRig{reused, fresh} {
		for i, item := range r.dec {
			if item.ID == "p2" {
				r.dec[i].Kind = core.PriorityKindForm
				r.dec[i].Form = &core.PriorityFormRef{Holder: "d1", RequestID: "pending", Message: strings.Repeat("Long question ", 100)}
			}
		}
		r.publish()
	}
	focus("p2")
	check("status", "no link", func(d *DashboardState) {
		msg := "no link"
		d.SetNotificationFormError("d1", &msg)
	}, "Long question")
	focus("p3")
	check("action error", "cannot dismiss", func(d *DashboardState) {
		d.notifications.priorityActionErrors = map[string]string{"p3": "cannot dismiss"}
	}, "Some words", "tail")
	check("reply error", "send failed", func(d *DashboardState) {
		msg := "send failed"
		d.quickReplyMut("d2", "d2").error = &msg
	}, "Some words", "tail")

	focus(string(core.PriorityDecisionItemID("da")))
	draw("pick", func(d *DashboardState) { d.toggleDecisionOption(d.decisionCard("da"), 0) })
	static := []string{"Both pass", "on-call runbook", "Faster, but", "Can we roll back?"}
	check("switch option", "Use Redis", func(d *DashboardState) {
		d.toggleDecisionOption(d.decisionCard("da"), 1)
	}, append(static, "Decide later")...)
	check("disclose", "smallest HA pair", func(d *DashboardState) {
		d.toggleDecisionContext(d.decisionCard("da"), 0)
	}, append(static, "Use Redis")...)
	check("blocked", "Use Redis", func(d *DashboardState) {
		d.notifications.decisions.inFlight["da"] = decisionInFlight{question: true}
	}, append(static, "smallest HA pair")...)
}

func TestPriorityRepeatedStyledLines(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	const copies = 2048
	lines := strings.Repeat("echo\n", copies)
	message := "Example\n\n```\n" + lines + "```\n\n" + lines
	reused, fresh := newPriorityReuseRig(), newPriorityReuseRig()
	for _, r := range []*priorityReuseRig{reused, fresh} {
		r.d.notifications.messages[notificationMessageKey{sessionID: "d2", item: "m3", ordinal: 1}] = notificationMessage{text: &message}
		r.d.focusPriorityCard("p3")
		r.frame()
		r.d.notifications.priorityActionErrors = map[string]string{"p3": "cannot dismiss"}
	}
	layouts := reused.d.notifications.priority.current()
	old := &layouts.layouts["p3"].content.message
	fresh.d.notifications.priority.current().layouts = nil
	if got := reused.frame(); got != fresh.frame() || !strings.Contains(got, "cannot dismiss") {
		t.Fatal("action error missing or frame and copied text differ from fresh layout")
	}
	index := old.lineIndex()
	now := &layouts.layouts["p3"].content.message
	if now == old {
		t.Fatal("action error did not trigger rewrap")
	}
	seen := make(map[uint64]int)
	for i, line := range now.lines {
		if now.logical[i] != "echo" {
			continue
		}
		h := line.Hash()
		candidates := index[h]
		if len(candidates) != 1 {
			t.Fatalf("line %d has %d candidates, want one per style", i, len(candidates))
		}
		j := candidates[0]
		if !line.Equal(old.lines[j]) || &now.parts[i].Rows()[0] != &old.parts[j].Rows()[0] {
			t.Fatalf("line %d did not reuse the matching styled row", i)
		}
		seen[h]++
	}
	if len(seen) != 2 || !slices.Equal(slices.Collect(maps.Values(seen)), []int{copies, copies}) {
		t.Fatalf("expected %d code and plain lines each, got %v", copies, seen)
	}
}
