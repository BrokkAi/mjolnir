package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestBrowserPublicationFailureIsReportedOncePerPublication(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	revisionsTx, revisionsRx := async.NewWatch(uint64(1))
	defer revisionsTx.Close()
	conversationsTx, conversationRx := async.NewWatch(core.NewSnapshotMap[string, client.WebBrowserTranscript]())
	defer conversationsTx.Close()
	source := BrowserSource{
		Revisions: revisionsRx,
		Views: func(*wiretypes.RuntimeCursor) (BrowserViews, error) {
			return BrowserViews{}, errors.New("broken snapshot")
		},
	}
	state := &serverState{conversationRx: conversationRx, shutdown: context.Background()}
	send := func(SSEEvent) bool { return true }
	publish := func() {
		publishBrowserChanges(t.Context(), state, source, nil, false, send)
	}
	publish()
	publish()
	if got := strings.Count(logs.String(), "level=ERROR msg=\"could not encode browser publication\""); got != 1 {
		t.Fatalf("ERROR logged %d times for one publication, want 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "level=DEBUG msg=\"could not encode browser publication\"") {
		t.Fatalf("repeated failure was not logged at DEBUG:\n%s", logs.String())
	}

	revisionsTx.SendReplace(2)
	publish()
	if got := strings.Count(logs.String(), "level=ERROR msg=\"could not encode browser publication\""); got != 2 {
		t.Fatalf("ERROR logged %d times after publication changed, want 2:\n%s", got, logs.String())
	}
}
