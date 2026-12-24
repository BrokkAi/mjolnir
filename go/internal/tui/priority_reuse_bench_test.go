package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// priorityBenchDashboard shows tab with n cards of four paragraphs from 100
// sessions. Notifications mixes messages, Decision Cards and questions.
func priorityBenchDashboard(n int, tab PriorityTab) *DashboardState {
	d := priorityDashboard()
	for s := range 100 {
		session := runningSession()
		session.ID = fmt.Sprintf("b%d", s)
		session.Title = "Bench " + session.ID
		session.ACPSessionTitle = nil
		d.state.Mut().Sessions.Insert(session.ID, session)
	}
	para := strings.Repeat("The quick **brown** fox jumps over the `lazy` dog and then keeps on going for a while. ", 6)
	d.notifications.messages = map[notificationMessageKey]notificationMessage{}
	var items []core.PriorityItem
	var cards []core.DecisionCard
	for i := range n {
		sid := fmt.Sprintf("b%d", i%100)
		text := fmt.Sprintf("Card %d\n\n%s\n\n%s\n\n%s\n\n%s", i, para, para, para, para)
		item := core.PriorityItem{ID: fmt.Sprintf("item-%d", i), SessionID: sid, Kind: core.PriorityKindFollowUp,
			Reasons: []core.PriorityReason{core.PriorityReasonAnswer}, CreatedAtMs: 1_700_000_000_000 + int64(i),
			Message: &core.PriorityMessageRef{MessageID: fmt.Sprintf("m%d", i), Revision: 1},
			Actions: core.PriorityActions{QuickReply: true, Dismiss: true, OpenSession: true, IgnoreFollowUps: true, Skip: true}}
		if tab == PriorityTabNotifications {
			switch i % 3 {
			case 1:
				card := decisionFixtureCard(fmt.Sprintf("dec%d", i), sid)
				card.Summary = text
				cards = append(cards, card)
				item.ID, item.Kind, item.DecisionID, item.Message = core.PriorityDecisionItemID(card.DecisionID), core.PriorityKindDecision, card.DecisionID, nil
			case 2:
				req := question(sid)
				req.ID = fmt.Sprintf("req%d", i)
				req.Message = text
				details := *d.sessionDetails.Mut()
				if details[sid] == nil {
					details[sid] = &SessionDetail{}
				}
				detail := details[sid]
				detail.pendingElicitations = append(detail.pendingElicitations, req)
				item.Kind, item.Message = core.PriorityKindElicitation, nil
				item.Form = &core.PriorityFormRef{Holder: sid, RequestID: req.ID, Message: req.Message}
			}
		}
		d.notifications.messages[notificationMessageKey{sessionID: sid, item: fmt.Sprintf("m%d", i), ordinal: 1}] = notificationMessage{text: &text}
		items = append(items, item)
	}
	d.SetDecisionCards(cards)
	if tab == PriorityTabNotifications {
		setTestPriority(d, items, nil)
	} else {
		setTestPriority(d, nil, items)
	}
	d.SetPriorityTab(tab)
	d.ShowPriority()
	d.focus = FocusNotifications
	return d
}

// BenchmarkPriorityFrame draws whole frames: an unchanged one, one after the
// selection moved, and one at a new width, which lays every card out again.
func BenchmarkPriorityFrame(b *testing.B) {
	for tab, name := range []string{"activity", "notifications"} {
		for _, n := range []int{20, 100, 500} {
			d := priorityBenchDashboard(n, PriorityTab(tab))
			run := func(what string, draw func(i int)) {
				b.Run(fmt.Sprintf("%s/%d/%s", name, n, what), func(b *testing.B) {
					draw(0)
					draw(1)
					b.ReportAllocs()
					for i := 0; b.Loop(); i++ {
						draw(i)
					}
				})
			}
			terminal := newRatatuiTestTerminal(240, 70)
			run("steady", func(int) { terminal.drawPriority(d, nil) })
			run("select", func(i int) {
				deck := d.priorityDeck()
				d.focusPriorityCard(deck[len(deck)-1-i%2].key())
				d.notifications.priority.current().reveal = true
				terminal.drawPriority(d, nil)
			})
			run("resize", func(i int) { newRatatuiTestTerminal(240-i%2, 70).drawPriority(d, nil) })
		}
	}
}

// BenchmarkPriorityLoadedTranscripts draws unchanged frames whose 500 cards
// name the last message of 100 loaded transcripts of 3,400 entries each.
func BenchmarkPriorityLoadedTranscripts(b *testing.B) {
	d := priorityBenchDashboard(500, PriorityTabActivity)
	const entries = 3400
	for s := range 100 {
		items := make([]*core.TranscriptItem, entries)
		for i := range items {
			items[i] = agentMessage(uint64(i+1), fmt.Sprintf("message %d", i+1))
		}
		session := materializedSessionFor(fmt.Sprintf("b%d", s), items)
		d.ApplyMaterializedSession(&session)
	}
	items := slices.Clone(d.activity.activity.Items)
	for i := range items {
		items[i].Message = &core.PriorityMessageRef{MessageID: fmt.Sprintf("item-%d", entries), Revision: 1}
	}
	setTestPriority(d, nil, items)
	if text := d.selectedNotificationText(&d.priorityDeck()[0]); text != fmt.Sprintf("message %d", entries) {
		b.Fatalf("the card shows %q, not its loaded message", text)
	}
	terminal := newRatatuiTestTerminal(240, 70)
	terminal.drawPriority(d, nil)
	b.ReportAllocs()
	for b.Loop() {
		terminal.drawPriority(d, nil)
	}
}

// BenchmarkPriorityDeck builds the stream of 500 cards from 100 sessions, as
// input handling does outside a frame. In "decisions" every card is a Decision
// Card.
func BenchmarkPriorityDeck(b *testing.B) {
	for tab, name := range []string{"activity", "notifications"} {
		d := priorityBenchDashboard(500, PriorityTab(tab))
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				d.buildPriorityEntries(PriorityTab(tab))
			}
		})
	}
	d := priorityBenchDashboard(0, PriorityTabNotifications)
	cards := make([]core.DecisionCard, 500)
	items := make([]core.PriorityItem, len(cards))
	for i := range cards {
		cards[i] = decisionFixtureCard(fmt.Sprintf("dec%d", i), fmt.Sprintf("b%d", i%100))
		items[i] = d.decisionEntry(&cards[i]).item
	}
	d.SetDecisionCards(cards)
	setTestPriority(d, items, nil)
	b.Run("decisions", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			d.buildPriorityEntries(PriorityTabNotifications)
		}
	})
}

// BenchmarkPriorityUnchangedDecision is what one unchanged Decision Card costs
// a frame before it is drawn: gathering its inputs and comparing them.
func BenchmarkPriorityUnchangedDecision(b *testing.B) {
	d := priorityBenchDashboard(3, PriorityTabNotifications)
	entry := d.decisionEntry(&d.decisionCards.Get().list[0])
	c := newStreamContext(d, 200, true)
	layout := layoutCard(nil, c.decisionInputs(&entry))
	b.ReportAllocs()
	for b.Loop() {
		if layoutCard(layout, c.decisionInputs(&entry)) != layout {
			b.Fatal("an unchanged card was laid out again")
		}
	}
}
