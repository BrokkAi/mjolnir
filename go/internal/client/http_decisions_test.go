package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// oversizedDecisionCards is more open cards than fit in one frame, each as
// large as a card may be, newest first.
func oversizedDecisionCards(t *testing.T) []core.DecisionCard {
	t.Helper()
	var cards []core.DecisionCard
	total := 0
	for i := range 160 {
		card := core.DecisionCard{
			DecisionID:  fmt.Sprintf("dec_%03d", i),
			SessionID:   "lead",
			Status:      core.DecisionCardStatusOpen,
			CreatedAtMs: int64(i),
			Headline:    "Choose",
			Options:     []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence:    []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", 60*1024)}},
		}
		if err := core.ValidateDecisionCardSize(card); err != nil {
			t.Fatal(err)
		}
		encoded, err := core.SerdeJSON(card)
		if err != nil {
			t.Fatal(err)
		}
		total += len(encoded)
		cards = append(cards, card)
	}
	if total <= core.MaxFrameBytes {
		t.Fatalf("the cards are %d bytes, which fit in one frame", total)
	}
	core.SortDecisionCards(cards)
	return cards
}

func streamTestClient(t *testing.T, lines func(w http.ResponseWriter, r *http.Request)) *HttpDaemonClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/decision-cards/stream" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		lines(w, r)
	}))
	t.Cleanup(server.Close)
	api, err := NewHttpDaemonClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// A collection larger than one frame arrives a card at a time, and the stream
// is only complete once its done line has arrived.
func TestStreamDecisionCardsDeliversMoreCardsThanOneFrameHolds(t *testing.T) {
	cards := oversizedDecisionCards(t)
	api := streamTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, card := range cards {
			line, err := core.SerdeJSON(DecisionCardStreamEvent{Card: &card})
			if err != nil {
				panic(err)
			}
			_, _ = w.Write(append(line, '\n'))
		}
		_, _ = w.Write([]byte(`{"done":true}` + "\n"))
	})
	var received []core.DecisionCard
	reset, err := api.StreamDecisionCards(context.Background(), nil, wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 1}, func(change wiretypes.KeyChange[core.DecisionCard]) error {
		received = append(received, *change.Value)
		return nil
	})
	if err != nil || reset || len(received) != len(cards) {
		t.Fatalf("reset %v, %d of %d cards: %v", reset, len(received), len(cards), err)
	}
	if received[0].DecisionID != cards[0].DecisionID || len(received[0].Evidence) != 1 {
		t.Fatalf("first card %#v", received[0].DecisionID)
	}
}

func TestStreamDecisionCardsReportsAnEvictedCursorAndALostTransport(t *testing.T) {
	evicted := streamTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"reset_required":true}` + "\n")) })
	reset, err := evicted.StreamDecisionCards(context.Background(), nil, wiretypes.RuntimeCursor{}, func(wiretypes.KeyChange[core.DecisionCard]) error { return errors.New("no card expected") })
	if err != nil || !reset {
		t.Fatalf("evicted cursor: reset %v, %v", reset, err)
	}
	card := core.DecisionCard{DecisionID: "dec_a", SessionID: "lead", Headline: "Choose"}
	line, err := core.SerdeJSON(DecisionCardStreamEvent{Card: &card})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"before done":        string(line) + "\n",
		"inside a line":      string(line) + "\n" + strings.Repeat("x", 10),
		"before any content": "",
	} {
		truncated := streamTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) })
		_, err := truncated.StreamDecisionCards(context.Background(), nil, wiretypes.RuntimeCursor{}, func(wiretypes.KeyChange[core.DecisionCard]) error { return nil })
		if !errors.As(err, &DaemonTransportLost{}) {
			t.Fatalf("%s: %v, want a lost transport", name, err)
		}
	}
}

// With a from cursor the stream is the changes between two cursors: cards
// that appeared or changed, and cards that closed. Anything else on a line is
// refused.
func TestStreamDecisionCardsFromACursorDeliversChangesAndRefusesMalformedLines(t *testing.T) {
	card := core.DecisionCard{DecisionID: "dec_new", SessionID: "lead", Headline: "Choose"}
	line, err := core.SerdeJSON(DecisionCardStreamEvent{Card: &card})
	if err != nil {
		t.Fatal(err)
	}
	from := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 1}
	var requested struct {
		From   *wiretypes.RuntimeCursor `json:"from"`
		Cursor wiretypes.RuntimeCursor  `json:"cursor"`
	}
	serve := func(body string) *HttpDaemonClient {
		return streamTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&requested)
			_, _ = fmt.Fprint(w, body)
		})
	}
	api := serve(string(line) + "\n" + `{"removed":"dec_old"}` + "\n" + `{"done":true}` + "\n")
	var changes []wiretypes.KeyChange[core.DecisionCard]
	reset, err := api.StreamDecisionCards(context.Background(), &from, wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 4}, func(change wiretypes.KeyChange[core.DecisionCard]) error {
		changes = append(changes, change)
		return nil
	})
	if err != nil || reset || len(changes) != 2 || changes[0].ID != "dec_new" || changes[0].Value == nil || changes[1].ID != "dec_old" || changes[1].Value != nil {
		t.Fatalf("changes %#v, reset %v: %v", changes, reset, err)
	}
	if requested.From == nil || !requested.From.Equal(from) || requested.Cursor.Sequence != 4 {
		t.Fatalf("the request named from %v and cursor %v", requested.From, requested.Cursor)
	}

	reset, err = serve(`{"reset_required":true}`+"\n").StreamDecisionCards(context.Background(), &from, wiretypes.RuntimeCursor{}, func(wiretypes.KeyChange[core.DecisionCard]) error { return nil })
	if err != nil || !reset {
		t.Fatalf("an evicted from cursor: reset %v, %v", reset, err)
	}
	both := strings.TrimSuffix(string(line), "}") + `,"removed":"dec_new"}`
	for name, body := range map[string]string{"a card and a removal": both + "\n", "an empty line": "{}\n"} {
		_, err := serve(body+`{"done":true}`+"\n").StreamDecisionCards(context.Background(), &from, wiretypes.RuntimeCursor{}, func(wiretypes.KeyChange[core.DecisionCard]) error { return nil })
		if err == nil || errors.As(err, &DaemonTransportLost{}) {
			t.Fatalf("%s: %v, want a refusal", name, err)
		}
	}
}
