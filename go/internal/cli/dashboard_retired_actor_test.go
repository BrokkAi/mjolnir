package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// An open chat follows its session from one actor to the next. The dashboard
// learns that a session was stopped only after its actor is gone, so between
// the two the chat must not say that the connection was lost.
func TestAnOpenChatFollowsItsSessionToAnotherActor(t *testing.T) {
	channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer channels.Shutdown.Close()
	retarget := func(targets ...sessiontypes.RelaySessionTarget) {
		t.Helper()
		if err := channels.Targets.Send(targets); err != nil {
			t.Fatal(err)
		}
	}
	target := sessiontypes.RelaySessionTarget{SessionID: "session-1"}
	retarget(target)
	if err := channels.Publisher.Publish(t.Context(), "session-1", client.ManagedSessionView{}); err != nil {
		t.Fatal(err)
	}
	control := channels.Control.Client()
	session, err := control.WaitForSession(t.Context(), "session-1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	open := chat.ActiveChatOpen(session, "bundle-1", nil, control, chat.SessionHeaderIdentity{}, "", chat.NewNotices())
	defer open.Close()
	pumpUntil := func(what string, done func() bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for !done() {
			chat.ActiveChatPump(ctx, open)
			if notice, _ := open.Notice(); strings.Contains(notice, "connection lost") || strings.Contains(notice, "Could not reconnect") {
				t.Fatalf("%s: the chat shows %q", what, notice)
			}
			if ctx.Err() != nil {
				t.Fatalf("%s: did not happen", what)
			}
		}
	}
	instance := open.Instance()
	retarget()
	pumpUntil("the feed closes", func() bool { return !open.SessionFeedOpen() })
	retarget(target)
	if err := channels.Publisher.Publish(t.Context(), "session-1", client.ManagedSessionView{}); err != nil {
		t.Fatal(err)
	}
	pumpUntil("the chat follows the replacement", func() bool { return open.SessionFeedOpen() && !open.IsInstance(instance) })
}
