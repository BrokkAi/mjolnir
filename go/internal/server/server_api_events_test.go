// Port of the event stream tests of mj-server/src/server/api/tests.rs
// (events.rs): the replay and live follow with versions and ids, the unknown
// session, a reader that stops reading, the cursor rules, and the handoff.

package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// frameLines is the lines of one SSE frame.
func frameLines(text string) []string { return strings.Split(text, "\n") }

// hasLinePrefix is `text.lines().any(|line| line.starts_with(prefix))`.
func hasLinePrefix(text, prefix string) bool {
	for _, line := range frameLines(text) {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func requireContains(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Fatalf("%q does not contain %q", text, want)
	}
}

func TestEventStreamReplaysThenFollowsLiveEventsWithVersionAndIds(t *testing.T) {
	backend := &FakeBackend{events: []core.ApiEvent{errorEvent(1), errorEvent(2)}}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		// A session outside the requested workspace must never appear in the
		// activity feed, even when it changes while this stream is connected.
		other := *firstSession(snapshot)
		other.ID = "other-session"
		other.WorkspaceID = "other-workspace"
		snapshot.Sessions.Rows.Insert("other-session", other)
	})
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Last-Event-ID": "1"}
	stream := openStream(t, app, "/api/v1/events?session_id=session-1&workspace_id=default", headers)
	if stream.status != http.StatusOK {
		t.Fatalf("status = %d", stream.status)
	}
	if got := stream.header.Get(APIVersionHeader); got != APIVersion {
		t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
	}
	if got := stream.header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
	text := stream.next(t)
	requireContains(t, text, "id: 2")
	requireContains(t, text, "event: session_fault")
	text = stream.next(t)
	requireContains(t, text, "event: activity_changed")
	if hasLinePrefix(text, "id:") {
		t.Fatalf("a transient frame carries an id: %s", text)
	}
	requireContains(t, text, `"seq":2`)
	requireContains(t, text, `"session_id":"session-1"`)
	if strings.Contains(text, "other-session") {
		t.Fatalf("the feed names a session outside the workspace: %s", text)
	}
	backend.mu.Lock()
	backend.events = append(backend.events, errorEvent(3))
	backend.mu.Unlock()
	requireContains(t, stream.next(t), "id: 3")
	var details core.ApiActivityDetails
	if err := json.Unmarshal([]byte(`{"kind": "step", "last_activity_at_ms": 123}`), &details); err != nil {
		t.Fatal(err)
	}
	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").ActivityDetails = &details
		snapshot.Sessions.Rows.GetMut("other-session").IsIdle = true
	})
	text = stream.next(t)
	requireContains(t, text, "event: activity_changed")
	requireContains(t, text, `"last_activity_at_ms":123`)
	requireContains(t, text, `"seq":3`)
	if hasLinePrefix(text, "id:") {
		t.Fatalf("a transient frame carries an id: %s", text)
	}
	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
		moved := *snapshot.Sessions.Rows.GetMut("session-1").ActivityDetails
		last := int64(124)
		moved.LastActivityAtMs = &last
		snapshot.Sessions.Rows.GetMut("session-1").ActivityDetails = &moved
	})
	text = stream.next(t)
	requireContains(t, text, `"last_activity_at_ms":124`)
	requireContains(t, text, `"seq":3`)
	// Hard-won: 4b10e3633: old v1 stream clients reject a permission's call ID.
	permission := permissionRequest(t)
	backend.mu.Lock()
	backend.events = append(backend.events, core.ApiEvent{
		Seq:          4,
		SessionID:    "session-1",
		RecordedAtMs: 10,
		Event:        core.ApiEventDataInputRequired{Request: &permission},
	})
	backend.mu.Unlock()
	text = stream.next(t)
	requireContains(t, text, "event: input_required")
	requireContains(t, text, `"tool_permission":{"skip":true}`)
	queries := backend.eventQueries.All()
	if queries[0].Filter.WorkspaceID == nil || *queries[0].Filter.WorkspaceID != "default" {
		t.Fatalf("workspace filter = %v", queries[0].Filter.WorkspaceID)
	}
	if queries[0].AfterSeq == nil || *queries[0].AfterSeq != 1 {
		t.Fatalf("after_seq = %v", queries[0].AfterSeq)
	}
}

func TestEventStreamRejectsAnUnknownSessionInsteadOfWaitingForever(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, nil)
	response := getWith(app, "/api/v1/events?session_id=session-that-never-existed", apiBearer)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
	if got := backend.eventQueries.All(); len(got) != 0 {
		t.Fatalf("the backend was asked for events: %v", got)
	}
}

func TestEventStreamSlowReadersDoNotBlockRequestsOrShutdown(t *testing.T) {
	defer skipIfUnported(t)
	backend := &FakeBackend{}
	for seq := uint64(1); seq <= 200; seq++ {
		event := errorEvent(seq)
		event.Event = core.ApiEventDataSessionFault{
			Reason:  core.OutcomeReasonStartupFailed,
			Message: strings.Repeat("x", 8192),
		}
		backend.events = append(backend.events, event)
	}
	app, _ := apiApp(t, backend, nil)
	// Fill the bounded delivery channel while leaving the stream unread.
	stream := openStream(t, app, "/api/v1/events?after_seq=0", apiBearer)
	response := getWith(app, "/api/v1/sessions", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	backend.cancelShutdown()
	body := stream.rest(t)
	if len(body) >= 200*8192 {
		t.Fatalf("shutdown must not drain the entire unread history: %d bytes", len(body))
	}
}

func TestEventStreamWithoutCursorStartsAtTheCurrentFrontier(t *testing.T) {
	backend := &FakeBackend{events: []core.ApiEvent{errorEvent(1)}}
	app, _ := apiApp(t, backend, nil)
	stream := openStream(t, app, "/api/v1/events", apiBearer)
	backend.mu.Lock()
	backend.events = append(backend.events, errorEvent(2))
	backend.mu.Unlock()
	activity := stream.next(t)
	requireContains(t, activity, "event: activity_changed")
	requireContains(t, activity, `"seq":1`)
	if hasLinePrefix(activity, "id:") {
		t.Fatalf("a transient frame carries an id: %s", activity)
	}
	requireContains(t, stream.next(t), "id: 2")
}

func TestEventStreamRejectsBadCursorsAndRequiresAuthentication(t *testing.T) {
	backend := &FakeBackend{events: []core.ApiEvent{errorEvent(1)}}
	app, _ := apiApp(t, backend, nil)
	for _, attempt := range []struct{ uri, header string }{
		{"/api/v1/events?after_seq=0", "1"},
		{"/api/v1/events", "invalid"},
		{"/api/v1/events?after_seq=2", "2"},
		{"/api/v1/events", "18446744073709551615"},
	} {
		response := getWith(app, attempt.uri, map[string]string{
			"Authorization": apiBearer["Authorization"],
			"Last-Event-ID": attempt.header,
		})
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s, %s: status = %d, want 400", attempt.uri, attempt.header, response.Code)
		}
	}
	if response := getWith(app, "/api/v1/events", nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
}

// The handoff names the cursor to resume from, so a client resumes on the next
// daemon without losing an event.
// Hard-won: c87e5e88: event clients could not resume after a daemon handoff.
func TestAnEventStreamEndedByAHandoffNamesTheCursorToResumeFrom(t *testing.T) {
	backend := &FakeBackend{events: []core.ApiEvent{errorEvent(4)}}
	app, _ := apiApp(t, backend, nil)
	stream := openStream(t, app, "/api/v1/events?after_seq=2", apiBearer)
	if stream.status != http.StatusOK {
		t.Fatalf("status = %d", stream.status)
	}
	requireContains(t, stream.next(t), "id: 4")
	if !backend.gate().TryClose() {
		t.Fatal("the gate would not close")
	}
	backend.cancelShutdown()
	rest := stream.rest(t)
	requireContains(t, rest, "event: "+DaemonHandoffCode)
	requireContains(t, rest, "id: 4")
}
