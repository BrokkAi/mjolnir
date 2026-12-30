// Port of the viewer tests of mj-server/src/server/tests.rs that read the
// store: the notification message of a card's entries and the workspace a
// resume names. Each runs in a data directory of its own.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type failedWorkspaceLookup struct {
	SubagentBackend
	err error
}

func (b failedWorkspaceLookup) Workspace(context.Context, string) (*core.WorkspaceRecord, error) {
	return nil, b.err
}

func TestViewerWorkspaceLookupKeepsPrivateCauseInErrorLog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	for _, cause := range []error{context.Canceled, apiErrorFromFailure(ApiFailureHandoff()), apiErrorBadRequestf("unknown workspace")} {
		state := serverState{subagent: failedWorkspaceLookup{err: cause}}
		if err := requireListedWorkspace(t.Context(), &state, "missing"); err == nil || logs.Len() != 0 {
			t.Fatalf("expected %v to fail without an error log, got %v and %q", cause, err, logs.String())
		}
	}
	const path = "/private/store"
	state := serverState{subagent: failedWorkspaceLookup{err: fmt.Errorf("read %s", path)}}
	err := requireListedWorkspace(t.Context(), &state, "missing")
	if err == nil || strings.Contains(err.Error(), path) || strings.Count(logs.String(), path) != 1 {
		t.Fatalf("workspace lookup returned %v and logged %q", err, logs.String())
	}
}

func TestResumeValidatesTheWorkspaceAgainstTheStoreNotThePublishedList(t *testing.T) {
	if !inIsolatedStore(t, "TestResumeValidatesTheWorkspaceAgainstTheStoreNotThePublishedList") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	workspaces, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) != 0 {
		t.Fatalf("an empty `default` is not listed, so the daemon starts with no workspace: %v", workspaces)
	}
	// The snapshot the server holds was built from that empty list.
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		if len(snapshot.Workspaces) != 0 {
			t.Fatalf("workspaces = %v, want none", snapshot.Workspaces)
		}
	}, &viewerTestBackend{settingsReview: true})
	cookie := loginCookie(t, app.handler)
	session := store.CheckpointTestSession("session-1")
	session.State = core.SessionStateStopped
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	resume := func(workspaceID string) string {
		return serdeString(t, ControllerActionResume{
			SessionID:   "session-1",
			WorkspaceID: workspaceID,
			ProfileID:   "codex-1",
			TargetID:    "podman",
			Queue:       core.ResumeQueueDispositionStart,
		})
	}
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, resume("default"))
	// A refusal never reaches the controller, so bound the wait for the action.
	reached := make(chan ControllerRequest, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()
		if action, ok := app.actions.Recv(ctx); ok {
			reached <- action
		}
	}()
	var action ControllerRequest
	select {
	case action = <-reached:
	case response := <-done:
		t.Fatalf("the resume was refused: %d", response.Code)
	case <-time.After(within):
		t.Fatal("the resume never reached the controller")
	}
	if _, ok := action.Action.(ControllerActionResume); !ok {
		t.Fatalf("action = %#v, want Resume", action.Action)
	}
	action.Reply.Send(ActionOutcomeAccepted{})
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}

	response := postAction(app.handler, cookie, resume("nosuch"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if !noAction(app.actions) {
		t.Fatal("a refused resume reached the controller")
	}
}

func TestNotificationMessageReadsOnlyCurrentOrRetainedEntries(t *testing.T) {
	if !inIsolatedStore(t, "TestNotificationMessageReadsOnlyCurrentOrRetainedEntries") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	_, state := sampleConfigState()
	if err := store.SaveSession(state.Sessions.GetShared("session-1")); err != nil {
		t.Fatal(err)
	}
	history := core.MaterializedSessionEmpty("session-1")
	history.AppliedEventOrdinal = 4
	history.AppliedEventDigest = fmt.Sprintf("%064x", 4)
	agentItem := func(ordinal uint64, message string) *core.TranscriptItem {
		chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": message}})
		if err != nil {
			t.Fatal(err)
		}
		return &core.TranscriptItem{
			StableID:                  fmt.Sprintf("agent:%d", ordinal),
			Position:                  ordinal,
			LatestContentEventOrdinal: &ordinal,
			CreatedAtMs:               int64(ordinal),
			LastChangedAtMs:           int64(ordinal),
			Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}},
		}
	}
	// The store keeps the agent's exact text; the browser draws this response
	// as it is, so the endpoint removes what would act on the display.
	const raw = "abc\u202etxt.exe \x1b[31mred\x1b[0m\u0085 bell\x07"
	history.Transcript = append(history.Transcript, agentItem(1, raw), agentItem(4, "bounded"))
	if err := store.SaveMaterializedSession(&history); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadMaterializedSession("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := core.MaterializedChunksText(stored.Transcript[0].Body.(core.TranscriptBodyAgent).Chunks); got != raw {
		t.Fatalf("stored message = %q, want %q", got, raw)
	}
	outcome := func(name string, start, completed uint64) *core.MaterializedTurnOutcome {
		return &core.MaterializedTurnOutcome{
			CommandID:         name,
			AcceptedOrdinal:   &start,
			TurnStartPosition: &start,
			CompletedOrdinal:  completed,
			CompletedAtMs:     int64(completed),
			Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
		}
	}
	generation, err := store.ReadProjectionGeneration("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProjectionEvent("session-1", generation, 5, "", fmt.Sprintf("%064x", 5),
		&core.MaterializedSessionMutation{LastTurnOutcome: outcome("with-text", 3, 5)}); err != nil {
		t.Fatal(err)
	}
	history.AppliedEventOrdinal = 9
	history.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	history.LastTurnOutcome = outcome("without-text", 8, 9)
	// A message that draws nothing (it only resets the colour) is not the
	// turn's reply, so "through=5" still reads "bounded".
	history.Transcript = append(history.Transcript, agentItem(5, "\x1b[0m\u202c "), agentItem(7, "unlisted"))
	if err := store.SaveMaterializedSession(&history); err != nil {
		t.Fatal(err)
	}
	app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").NotificationCard = &wiretypes.NotificationCard{
			Badge: core.NotificationKindImportant,
			Entries: []core.NotificationStackEntry{
				{CompletedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:1"}},
				{CompletedOrdinal: 5, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
				{CompletedOrdinal: 9, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
				{CompletedOrdinal: 11, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageLocating{}},
			},
		}
	}, nil)
	cookie := loginCookie(t, app.handler)
	text := func(value string) *string { return &value }
	for _, test := range []struct {
		query    string
		found    bool
		expected *string
	}{
		{"message_id=agent%3A1", true, text("abctxt.exe red bell")},
		{"through=5", true, text("bounded")},
		{"through=9", true, nil},
		{"through=11", true, nil},
		{"message_id=agent%3A7", false, nil},
		{"through=2", true, text("abctxt.exe red bell")},
		{"through=8", false, nil},
	} {
		response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?"+test.query, cookieHeader(cookie), "")
		if !test.found {
			if response.Code != http.StatusNotFound {
				t.Fatalf("%s: status = %d, want 404", test.query, response.Code)
			}
			continue
		}
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", test.query, response.Code, response.Body)
		}
		var want any
		if test.expected != nil {
			want = *test.expected
		}
		expected := map[string]any{"session_id": "session-1", "text": want}
		if got := jsonValue(t, response.Body.String()); !reflect.DeepEqual(got, expected) {
			t.Fatalf("%s: body = %v, want %v", test.query, got, expected)
		}
	}

	priorityApp := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").NotificationCard = nil
		snapshot.PriorityNotifications = &core.PriorityNotifications{Items: []core.PriorityItem{
			{SessionID: "session-1", Message: &core.PriorityMessageRef{MessageID: "agent:1"}},
			{SessionID: "session-1", Message: &core.PriorityMessageRef{ThroughOrdinal: 5}},
			{SessionID: "session-1", Form: &core.PriorityFormRef{Holder: "session-1", RequestID: "r", RaisedAtMs: 12, Message: "prompt"}},
		}}
		snapshot.PriorityActivity = &core.PriorityActivity{Items: []core.PriorityItem{
			{SessionID: "session-1", Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{Holder: "session-1", RequestID: "activity-only", RaisedAtMs: 13, Message: "stale"}},
		}}
	}, nil)
	priorityCookie := loginCookie(t, priorityApp.handler)
	for _, query := range []string{"message_id=agent%3A1", "through=5", "holder=session-1&request_id=r&raised_at_ms=12"} {
		response := request(priorityApp.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?"+query, cookieHeader(priorityCookie), "")
		if response.Code != http.StatusOK {
			t.Fatalf("priority %s: %d %s", query, response.Code, response.Body)
		}
	}
	staleForm := request(priorityApp.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?holder=session-1&request_id=activity-only&raised_at_ms=13", cookieHeader(priorityCookie), "")
	if staleForm.Code != http.StatusNotFound {
		t.Fatalf("priority activity-only form status = %d, want 404", staleForm.Code)
	}

	locatingApp := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").NotificationCard = &wiretypes.NotificationCard{
			Badge: core.NotificationKindNeedsInput,
			Entries: []core.NotificationStackEntry{
				{CompletedOrdinal: 5, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageLocating{}},
			},
		}
		snapshot.PriorityActivity = &core.PriorityActivity{Items: []core.PriorityItem{
			{SessionID: "session-1", Message: &core.PriorityMessageRef{ThroughOrdinal: 5}},
		}}
	}, nil)
	locatingCookie := loginCookie(t, locatingApp.handler)
	locatingResp := request(locatingApp.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?through=5", cookieHeader(locatingCookie), "")
	if locatingResp.Code != http.StatusOK {
		t.Fatalf("locating activity through=5: %d %s", locatingResp.Code, locatingResp.Body)
	}
	if got, want := jsonValue(t, locatingResp.Body.String()), map[string]any{"session_id": "session-1", "text": "bounded"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locating activity through=5 body = %v, want %v", got, want)
	}

	for _, invalid := range []string{
		"",
		"holder=session-1&requests=elicitation-1",
		"holder=session-1&question=agent:1",
		"holder=session-1&through=9",
		"holder=session-1&request_id=elicitation-1",
		"message_id=agent:1&through=5",
	} {
		response := request(app.handler, http.MethodGet, "/api/v1/sessions/session-1/notification-message?"+invalid, cookieHeader(cookie), "")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("explicit current item selectors are required: %q: status = %d, want 400", invalid, response.Code)
		}
	}

	response := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	snapshot := jsonBody(t, response)
	if _, ok := snapshot["activity_feed"]; ok {
		t.Fatal("obsolete activity feed on wire")
	}
}

func TestMigratedTerminalRoutesRejectBrowserAndExternalBearerBeforeJson(t *testing.T) {
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	for _, credential := range []map[string]string{cookieHeader(cookie), bearerHeader("test-api-token")} {
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/setup/configuration"},
			{http.MethodGet, "/api/v1/terminal/api-credential"},
			{http.MethodGet, "/api/v1/terminal/web-viewer/access"},
			{http.MethodPost, "/api/v1/setup/save"},
			{http.MethodPost, "/api/v1/setup/profiles/rename"},
			{http.MethodPost, "/api/v1/setup/targets/rename"},
			{http.MethodPost, "/api/v1/recovery/destroy"},
			{http.MethodPost, "/api/v1/machines/build-cache/install"},
		} {
			headers := map[string]string{"Content-Type": "application/json"}
			for name, value := range credential {
				headers[name] = value
			}
			response := request(app.handler, route.method, route.path, headers, "{")
			if response.Code != http.StatusForbidden {
				t.Fatalf("%s %s: status = %d, want 403", route.method, route.path, response.Code)
			}
		}
	}
}
