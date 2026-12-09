package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func streamTestClient(t *testing.T, lines func(w http.ResponseWriter)) *HttpDaemonClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/decision-cards/stream" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		lines(w)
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
	projection := oversizedDecisionCards(t)
	cards := core.SortedDecisionCards(projection.DecisionCards)
	api := streamTestClient(t, func(w http.ResponseWriter) {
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
	reset, err := api.StreamDecisionCards(context.Background(), RuntimeCursor{Incarnation: "runtime", Sequence: 1}, func(card core.DecisionCard) error {
		received = append(received, card)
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
	evicted := streamTestClient(t, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"reset_required":true}` + "\n")) })
	reset, err := evicted.StreamDecisionCards(context.Background(), RuntimeCursor{}, func(core.DecisionCard) error { return errors.New("no card expected") })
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
		truncated := streamTestClient(t, func(w http.ResponseWriter) { _, _ = fmt.Fprint(w, body) })
		_, err := truncated.StreamDecisionCards(context.Background(), RuntimeCursor{}, func(core.DecisionCard) error { return nil })
		if !errors.As(err, &DaemonTransportLost{}) {
			t.Fatalf("%s: %v, want a lost transport", name, err)
		}
	}
}
