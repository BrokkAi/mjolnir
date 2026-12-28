// Port of the tests in mj-chat/src/chat/earlier.rs.

package chat

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestHistoryNavigationRetainsTheDraftAndDismissesWithoutSending(t *testing.T) {
	worker := core.WorkerSnapshotSummary("s", core.WorkerPhaseIdle, 0)
	chat := NewChatState(&worker, nil)
	chat.input = "unsent draft"
	chat.openEarlierMessages()
	if !chat.earlier.Requested {
		t.Fatal("opening the reader requests a page")
	}
	chat.earlier.Loading = true
	chat.earlier.Requested = false
	if action := chat.earlierKey(tea.KeyEnter); !reflect.DeepEqual(action, ChatActionNone{}) {
		t.Fatalf("Enter = %#v", action)
	}
	if chat.earlier.Requested {
		t.Fatal("Enter does not request a page while one loads")
	}
	chat.earlierKey(tea.KeyEscape)
	if chat.earlier != nil {
		t.Fatal("Esc closes the reader")
	}
	if chat.input != "unsent draft" {
		t.Fatalf("input = %q", chat.input)
	}
}

// storedHistorySession is a session whose earlier messages are page.
type storedHistorySession struct {
	*delayedNativeSession
	page core.TranscriptHistoryPage
}

func (s *storedHistorySession) CloneBox() client.SessionHandleBackend { return s }

func (s *storedHistorySession) TranscriptHistory(context.Context, *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	return s.page, nil
}

// The reader of earlier messages drew each row's stored role, which is an
// English identifier. Every kind of row is headed as in the live conversation,
// in the interface's language, and so is what Mjolnir wrote under it: the answer
// to a Decision Card and the state of a plan's step. What a person or an agent
// wrote is not changed.
func TestEarlierMessagesAreHeadedInTheInterfacesLanguage(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	text := func(kind, value string) json.RawMessage {
		encoded, err := json.Marshal(map[string]string{"type": "text", "text": value})
		if err != nil {
			t.Fatal(err)
		}
		if kind == "chunk" {
			return json.RawMessage(`{"content":` + string(encoded) + `}`)
		}
		return encoded
	}
	call := core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"tool-1","title":"tool body","status":"completed"}`))
	card := core.DecisionCard{DecisionID: "dec_ship", Headline: "Ship it?", Options: []core.DecisionOption{{ID: "ship", Label: "Ship now"}}}
	decision := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "decision body", 900)
	peer := core.MailboxEvent{Key: "peer-1", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"}, Text: "peer body",
	}}
	user := core.TranscriptBodyUser{Content: []json.RawMessage{text("block", "user body")}}
	rows := []struct {
		id   string
		body core.TranscriptBody
		// want is the heading in English, French, Spanish and Portuguese.
		want [4]string
	}{
		{"user:1", user, [4]string{"You", "Vous", "Tú", "Você"}},
		{"user:quota-retry-1", user, [4]string{"Automatic · quota recovery", "Automatique · récupération de quota", "Automático · recuperación de cuota", "Automático · recuperação de cota"}},
		{"user:note-1", core.TranscriptBodyUser{Content: []json.RawMessage{text("block", "[HARNESS NOTE: note body]")}}, [4]string{"Mjolnir", "Mjolnir", "Mjolnir", "Mjolnir"}},
		{core.MessageItemID(decision.Key), core.TranscriptBodyMessage{Event: &decision}, [4]string{"You · Decision", "Vous · Décision", "Tú · Decisión", "Você · Decisão"}},
		{core.MessageItemID(peer.Key), core.TranscriptBodyMessage{Event: &peer}, [4]string{"Message from Peer", "Message de Peer", "Mensaje de Peer", "Mensagem de Peer"}},
		{"agent:1", core.TranscriptBodyAgent{Chunks: []json.RawMessage{text("chunk", "agent body")}}, [4]string{"Agent", "Agent", "Agente", "Agente"}},
		{"thought:1", core.TranscriptBodyThought{Chunks: []json.RawMessage{text("chunk", "thought body")}}, [4]string{"Thinking", "Réflexion", "Razonamiento", "Raciocínio"}},
		{"tool-1", core.TranscriptBodyTool{Call: call}, [4]string{"Tool", "Outil", "Herramienta", "Ferramenta"}},
		{"terminal:1", core.TranscriptBodyTerminalOutput{Record: core.TerminalOutputRecord{TerminalID: "1", Output: core.PackedTextPlain("terminal body")}}, [4]string{"Mjolnir", "Mjolnir", "Mjolnir", "Mjolnir"}},
		{"plan:1", core.TranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[{"content":"plan body","priority":"medium","status":"pending"}]}`)}, [4]string{"Plan", "Plan", "Plan", "Plano"}},
		{"plan-proposal:1", core.TranscriptBodyPlanProposal{Plan: "proposal body"}, [4]string{"Proposed plan", "Plan proposé", "Plan propuesto", "Plano proposto"}},
		{"system:1", core.TranscriptBodySystem{Text: "system body"}, [4]string{"Mjolnir", "Mjolnir", "Mjolnir", "Mjolnir"}},
	}
	page := core.TranscriptHistoryPage{Frontier: uint64(len(rows))}
	for i, row := range rows {
		page.Items = append(page.Items, &core.TranscriptItem{StableID: row.id, Position: uint64(i + 1), Body: row.body})
	}

	fixture := client.NewReplacementSessionTestFixture("earlier", 1)
	fixture.ReplacementView.SendReplace(managedView(core.MaterializedSessionEmpty("earlier")))
	delegate, err := fixture.Control.Session(context.Background(), "earlier")
	if err != nil {
		t.Fatal(err)
	}
	session := client.NewSessionHandle(&storedHistorySession{
		delayedNativeSession: &delayedNativeSession{delegate: delegate, replies: async.NewUnbounded[delayedSubmit]()},
		page:                 page,
	})
	chat := activeOpenChat(t, session, nil, fixture.Control, SessionHeaderIdentity{}, "")
	var bodies [4]string
	for language, code := range []string{"en", "fr", "es", "pt-BR"} {
		l10n.Configure(code)
		chat.openEarlierMessages()
		chat.dispatchEarlierHistory()
		activeDrainUntil(t, chat, 2*time.Second, func() bool { return chat.earlier.Loaded || chat.earlier.Error != nil }, "the page arrived")
		if chat.earlier.Error != nil {
			t.Fatal(*chat.earlier.Error)
		}
		var headings, body []string
		for _, line := range chat.earlier.Lines {
			if line.Style == Title(true) {
				headings = append(headings, lineText([]Line{line})...)
			} else {
				body = append(body, lineText([]Line{line})...)
			}
		}
		var want []string
		for _, row := range rows {
			want = append(want, row.want[language])
		}
		if !slices.Equal(headings, want) {
			t.Errorf("%s: the headings are %q, want %q", code, headings, want)
		}
		bodies[language] = strings.Join(body, "\n")
		// The words of Mjolnir's own in English and in this language.
		receipt := [4]string{
			"Decision: Ship it?\nSelected: Ship now (ship)", "Décision : Ship it?\nOption choisie : Ship now (ship)",
			"Decisión: Ship it?\nOpción elegida: Ship now (ship)", "Decisão: Ship it?\nOpção escolhida: Ship now (ship)",
		}
		step := [4]string{"[pending]", "[en attente]", "[pendiente]", "[pendente]"}
		status := [4]string{"exit status unavailable", "état de sortie indisponible", "estado de salida no disponible", "status de saída indisponível"}
		if !strings.Contains(bodies[0], receipt[0]+"\n\ndecision body\n") || !strings.Contains(bodies[0], step[0]+" plan body\n") {
			t.Fatalf("the English text is %q", bodies[0])
		}
		if want := strings.NewReplacer(receipt[0], receipt[language], step[0], step[language], status[0], status[language]).Replace(bodies[0]); bodies[language] != want {
			t.Errorf("%s: the text under the headings is %q, want %q", code, bodies[language], want)
		}
		// The live conversation gives the answer the same label and text.
		answer := core.ChatEntryDecisionResponse(2, &decision)
		if label := entryVisual(&answer).label; label != rows[3].want[language] {
			t.Errorf("%s: the live label is %q, want %q", code, label, rows[3].want[language])
		}
		if got, want := entryBodySource(&answer, client.TranscriptRenderModeRich), receipt[language]+"\n\ndecision body"; got != want {
			t.Errorf("%s: the live answer is %q, want %q", code, got, want)
		}
		chat.earlierKey(tea.KeyEscape)
		chat.dispatchEarlierHistory()
	}
}
