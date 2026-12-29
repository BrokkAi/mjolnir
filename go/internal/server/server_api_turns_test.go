// Port of the transcript, suspend, destroy, review, history and tool-detail
// tests of mj-server/src/server/api/tests.rs (turns.rs).

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// turnsValueAt is `value[key]...` on a serde_json Value: each step is an
// object member (a string) or an array element (an int), and null when a step
// finds neither.
func turnsValueAt(value any, path ...any) any {
	for _, step := range path {
		switch typed := step.(type) {
		case string:
			value = valueMember(value, typed)
		case int:
			array, ok := value.([]any)
			if !ok || typed >= len(array) {
				return nil
			}
			value = array[typed]
		}
	}
	return value
}

// turnsRequireJSON fails unless the value at path in the response body is
// the JSON text want (serde_json prints the value, so numbers and strings
// compare as text).
func turnsRequireJSON(t *testing.T, body any, want string, path ...any) {
	t.Helper()
	if got := mustMarshal(t, turnsValueAt(body, path...)); got != want {
		t.Fatalf("%v = %s, want %s", path, got, want)
	}
}

// turnsAgentItem is a stored agent message whose chunks are text.
func turnsAgentItem(stableID string, position, latest uint64, texts ...string) *core.TranscriptItem {
	chunks := make([]json.RawMessage, len(texts))
	for i, text := range texts {
		encoded, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
		if err != nil {
			panic(err)
		}
		chunks[i] = encoded
	}
	return &core.TranscriptItem{
		StableID:                  stableID,
		Position:                  position,
		LatestContentEventOrdinal: &latest,
		CreatedAtMs:               10,
		LastChangedAtMs:           20,
		Body:                      core.TranscriptBodyAgent{Chunks: chunks, Streaming: false},
	}
}

// turnsEmptyPage is a transcript page with nothing in it.
func turnsEmptyPage() *core.TranscriptPage {
	return &core.TranscriptPage{Items: []*core.TranscriptItem{}, Execution: core.MaterializedExecutionStateIdle{}}
}

// turnsGet is an authenticated GET.
func turnsGet(app http.Handler, target string) *httptest.ResponseRecorder {
	return getWith(app, target, apiBearer)
}

// turnsFilters is what the transcript handler asked the backend for, as the
// `(Vec<TranscriptRole>, bool)` pairs the Rust fake records: an absent role
// list and an empty one are the same list.
func turnsFilters(backend *FakeBackend) [][2]any {
	var filters [][2]any
	for _, filter := range backend.transcriptFilters.All() {
		roles := append([]core.TranscriptRole{}, filter.Roles...)
		filters = append(filters, [2]any{roles, filter.FinishedOnly})
	}
	return filters
}

func TestTheTranscriptClampsItsLimitAndReadsItemsAsText(t *testing.T) {
	backend := &FakeBackend{transcript: &core.TranscriptPage{
		NextAfterSeq: 9,
		Items:        []*core.TranscriptItem{turnsAgentItem("item-1", 4, 9, "added ", "the line")},
		LatestSeq:    9,
		Execution:    core.MaterializedExecutionStateIdle{},
	}}
	app, _ := apiApp(t, backend, nil)

	response := turnsGet(app, "/api/v1/sessions/session-1/transcript?after_seq=3&limit=5000")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	body := mustParse(t, response.Body.String())
	// A paging caller needs both halves of the cursor contract: the session it
	// is reading, and the sequence to continue from.
	turnsRequireJSON(t, body, `"session-1"`, "session_id")
	turnsRequireJSON(t, body, `9`, "next_after_seq")
	turnsRequireJSON(t, body, `9`, "latest_seq")
	// an agent message pages by its latest content, not by where it started
	turnsRequireJSON(t, body, `9`, "items", 0, "seq")
	turnsRequireJSON(t, body, `"agent"`, "items", 0, "role")
	// a reading caller gets the message, not its chunks
	turnsRequireJSON(t, body, `"added the line"`, "items", 0, "text")
	turnsRequireJSON(t, body, `"agent"`, "items", 0, "body", "kind")
	// an oversized limit is clamped rather than refused
	if got := backend.transcriptLimits.All(); !slices.Equal(got, []int{MaxTranscriptLimit}) {
		t.Fatalf("transcript limits = %v, want [%d]", got, MaxTranscriptLimit)
	}
	// the default API request still includes every role
	want := [][2]any{{[]core.TranscriptRole{}, false}}
	if got := turnsFilters(backend); !reflect.DeepEqual(got, want) {
		t.Fatalf("transcript filters = %v, want %v", got, want)
	}
}

func TestTranscriptAcceptsOneOrRepeatedRoleQueryParameters(t *testing.T) {
	backend := &FakeBackend{transcript: turnsEmptyPage()}
	app, _ := apiApp(t, backend, nil)

	for _, path := range []string{
		"/api/v1/sessions/session-1/transcript?role=agent",
		"/api/v1/sessions/session-1/transcript?role=agent&role=user",
	} {
		response := turnsGet(app, path)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", path, response.Code, response.Body.String())
		}
	}
	// one role remains compatible and repeated role keys select both roles
	want := [][2]any{
		{[]core.TranscriptRole{core.TranscriptRoleAgent}, false},
		{[]core.TranscriptRole{core.TranscriptRoleAgent, core.TranscriptRoleUser}, false},
	}
	if got := turnsFilters(backend); !reflect.DeepEqual(got, want) {
		t.Fatalf("transcript filters = %v, want %v", got, want)
	}

	response := turnsGet(app, "/api/v1/sessions/session-1/transcript?role=unrecognized")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	if message := response.Body.String(); !strings.Contains(message, "unrecognized") {
		t.Fatalf("error = %s", message)
	}
}

func TestFinishedTranscriptModeImpliesAgentRoleAndRejectsOtherRoles(t *testing.T) {
	backend := &FakeBackend{transcript: turnsEmptyPage()}
	app, _ := apiApp(t, backend, nil)

	response := turnsGet(app, "/api/v1/sessions/session-1/transcript?finished_only=true")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	want := [][2]any{{[]core.TranscriptRole{core.TranscriptRoleAgent}, true}}
	if got := turnsFilters(backend); !reflect.DeepEqual(got, want) {
		t.Fatalf("transcript filters = %v, want %v", got, want)
	}

	response = turnsGet(app, "/api/v1/sessions/session-1/transcript?finished_only=true&role=thought")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", response.Code, response.Body.String())
	}
	if got := backend.transcriptFilters.Len(); got != 1 {
		t.Fatalf("%d transcript reads, want 1", got)
	}
}

func TestASessionWithNoProjectionRowHasNoTranscript(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := turnsGet(app, "/api/v1/sessions/session-1/transcript")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.Code, response.Body.String())
	}
}

func TestSuspendInterruptControlsStartCancellationAndIsForwarded(t *testing.T) {
	for _, testCase := range []struct {
		body      string
		interrupt bool
	}{
		{`{}`, false},
		{`{"interrupt":true}`, true},
		{`{"suspend_consent":{"interrupt":true}}`, true},
	} {
		backend := &FakeBackend{}
		app, server := apiApp(t, backend, nil)
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/suspend",
			promptHeaders(), testCase.body)
		request := receiveAction(t, server.actions)
		suspend, ok := request.Action.(ControllerActionSuspend)
		if !ok || suspend.Interrupt != testCase.interrupt {
			t.Fatalf("%s: action = %#v, want a suspend with interrupt %v", testCase.body, request.Action, testCase.interrupt)
		}
		want := 0
		if testCase.interrupt {
			want = 1
		}
		if got := backend.cancelledStarts.Len(); got != want {
			t.Fatalf("%s: %d cancelled starts, want %d", testCase.body, got, want)
		}
		request.Reply.Send(AcceptedOutcome())
		if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
			t.Fatalf("%s: status = %d, want 202", testCase.body, got)
		}
	}
}

func TestSuspendForwardsTypedConsentWithoutPublication409(t *testing.T) {
	unknown := core.PublicationStateUnknown
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).PublicationState = &unknown
	})

	response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/suspend",
		promptHeaders(), `{"discard_untracked":"Any"}`)
	request := receiveAction(t, server.actions)
	want := ControllerActionSuspend{
		Interrupt:           false,
		SessionID:           "session-1",
		DiscardUntracked:    true,
		AbortOperations:     false,
		WithoutCheckpoint:   false,
		ConfirmNoCheckpoint: false,
		HistoryOnly:         false,
	}
	if !reflect.DeepEqual(request.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v, want %#v", request.Action, want)
	}
	request.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}

	app, server = apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.PublicationState = &unknown
		session.isSubagentSession = true
	})
	response = startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/suspend",
		apiBearer, "")
	request = receiveAction(t, server.actions)
	want = ControllerActionSuspend{
		Interrupt:           false,
		SessionID:           "session-1",
		DiscardUntracked:    false,
		AbortOperations:     false,
		WithoutCheckpoint:   false,
		ConfirmNoCheckpoint: false,
		HistoryOnly:         false,
	}
	if !reflect.DeepEqual(request.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v, want %#v", request.Action, want)
	}
	request.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}
}

func TestAForcedCloseIgnoresActiveSubagents(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, withARunningSubagent)
	response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/destroy",
		promptHeaders(), `{}`)
	request := receiveAction(t, server.actions)
	want := ControllerActionDestroy{SessionID: "session-1"}
	if !reflect.DeepEqual(request.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v, want %#v", request.Action, want)
	}
	request.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}
}

func TestDestroyAcceptsARetiredHarnessSessionButRefusesAnUnknownId(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.RetiredSessionIDs = core.NewSharedSnapshot(map[string]struct{}{"retired-session": {}})
	})

	retired := ControllerActionDestroy{SessionID: "retired-session"}
	unknown := ControllerActionDestroy{SessionID: "unknown-session"}
	{
		snapshot := server.snapshotTx.Borrow()
		if _, found := snapshot.Sessions.Get("retired-session"); found {
			t.Fatal("the retired session has a projection row")
		}
		if err := validateAction(retired, &snapshot); err != nil {
			t.Fatalf("validating the retired destroy: %v", err)
		}
		if refusal := validationRefusal(t, validateAction(unknown, &snapshot)); refusal.status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", refusal.status)
		}
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if member := valueMember(mustParse(t, string(encoded)), "retired_session_ids"); member != nil {
			t.Fatalf("the snapshot publishes retired_session_ids: %v", member)
		}
	}

	response := request(app, http.MethodPost, "/api/v1/sessions/unknown-session/destroy", apiBearer, "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.Code, response.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("a refused destroy reached the controller")
	}

	pendingDestroy := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/retired-session/destroy",
		apiBearer, "")
	action := receiveAction(t, server.actions)
	if !reflect.DeepEqual(action.Action, ControllerAction(retired)) {
		t.Fatalf("action = %#v, want %#v", action.Action, retired)
	}
	action.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, pendingDestroy).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}
}

func TestAForcedCloseRejectsRemovedDeleteBranchField(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := postJSON(app, "/api/v1/sessions/session-1/destroy", apiBearer, `{"delete_branch":true}`)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", response.Code, response.Body.String())
	}
}

func TestAForceCloseIsNotWireRepresentable(t *testing.T) {
	// The browser viewer posts this enum to `/actions`, so a wire request
	// must not be able to ask for the destructive variant.
	if action, err := DecodeControllerAction([]byte(`{"action":"destroy","session_id":"s"}`)); err == nil {
		t.Fatalf("a wire request decoded to %#v", action)
	}
}

func TestCancelTurnIsRefusedWhenThereIsNoTurnToCancel(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := request(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
}

func TestSuspensionRejectsDestructionFlagsAndRemovedRoutes(t *testing.T) {
	for _, testCase := range []struct {
		route, body string
		expected    int
	}{
		{"suspend", `{"force":true}`, http.StatusUnprocessableEntity},
		{"suspend", `{"delete_branch":true}`, http.StatusUnprocessableEntity},
		{"destroy", `{"force":true}`, http.StatusUnprocessableEntity},
		{"close", "{}", http.StatusNotFound},
		{"cancel-turn", "{}", http.StatusNotFound},
	} {
		app, server := apiApp(t, &FakeBackend{}, nil)
		response := postJSON(app, "/api/v1/sessions/session-1/"+testCase.route, apiBearer, testCase.body)
		if response.Code != testCase.expected {
			t.Fatalf("%s: %s: status = %d, want %d: %s", testCase.route, testCase.body,
				response.Code, testCase.expected, response.Body.String())
		}
		if !noAction(server.actions) {
			t.Fatalf("%s: %s: the refused request reached the controller", testCase.route, testCase.body)
		}
	}
}

func TestEarlierHistoryAuthenticatesValidatesTheCursorAndRendersStoredMessages(t *testing.T) {
	cursor := core.TranscriptCursor{Position: 10, StableID: "agent:10"}
	backend := &FakeBackend{history: &core.TranscriptHistoryPage{
		Items: []*core.TranscriptItem{
			turnsAgentItem("agent:10", 10, 20, "stored answer"),
			{StableID: "tool:edit", Position: 11, Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(`{
					"toolCallId":"edit", "title":"Edit", "status":"completed",
					"content":[{"type":"diff","path":"project.txt","oldText":"old\n","newText":"new\nmore\n"}]
				}`)),
			}},
		},
		Before:   &cursor,
		Frontier: 20,
	}}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		// A stopped sub-agent has no live conversation, but its stored history
		// is what the viewer's `read_history` capability opens.
		session, _ := snapshot.Sessions.Get("session-1")
		stopped := *session
		stopped.ID = "stopped-child"
		parent := "session-1"
		stopped.SubagentParentID = &parent
		stopped.Lifecycle = sessionruntime.ViewerLifecycleCategorySuspended
		stopped.Capabilities.Open = false
		snapshot.Sessions.Push(stopped)
	})
	unauthenticated := request(app, http.MethodGet, "/api/v1/sessions/session-1/history", nil, "")
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", unauthenticated.Code)
	}
	for _, url := range []string{
		"/api/v1/sessions/session-1/history?before_position=10",
		"/api/v1/sessions/session-1/history?before_id=agent:10",
	} {
		response := turnsGet(app, url)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400: %s", url, response.Code, response.Body.String())
		}
	}
	response := turnsGet(app, "/api/v1/sessions/session-1/history?before_position=10&before_id=agent:10")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	body := mustParse(t, response.Body.String())
	turnsRequireJSON(t, body, `"stored answer"`, "items", 0, "text")
	turnsRequireJSON(t, body, `"agent"`, "items", 0, "role")
	turnsRequireJSON(t, body, `"tool:edit"`, "items", 1, "tool", "stable_id")
	turnsRequireJSON(t, body, `"done"`, "items", 1, "tool", "tool_status")
	turnsRequireJSON(t, body, `"✓"`, "items", 1, "tool", "glyph")
	turnsRequireJSON(t, body, `"done"`, "items", 1, "tool", "tone")
	turnsRequireJSON(t, body, `"project.txt"`, "items", 1, "tool", "diffstats", 0, "path")
	turnsRequireJSON(t, body, `2`, "items", 1, "tool", "diffstats", 0, "insertions")
	turnsRequireJSON(t, body, `1`, "items", 1, "tool", "diffstats", 0, "deletions")
	wantCursor, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	turnsRequireJSON(t, body, string(wantCursor), "before")
	turnsRequireJSON(t, body, `20`, "frontier")
	if got := backend.historyCursors.All(); !reflect.DeepEqual(got, []*core.TranscriptCursor{&cursor}) {
		t.Fatalf("history cursors = %v, want [%v]", got, &cursor)
	}
	stopped := turnsGet(app, "/api/v1/sessions/stopped-child/history")
	if stopped.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", stopped.Code, stopped.Body.String())
	}
	// a stopped child's stored history is served like a live session's
	turnsRequireJSON(t, mustParse(t, stopped.Body.String()), `"stored answer"`, "items", 0, "text")
	if missing := turnsGet(app, "/api/v1/sessions/missing/history"); missing.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", missing.Code)
	}
}

// A review that cannot start answers 409 with the reason written for the
// person, not a 500 behind a log reference.
// Hard-won: 6b96d591: a review that could not start was returned as a 500 behind a log reference.
func TestAReviewThatCannotStartIsAConflictWithItsReason(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	listener := httptest.NewServer(app)
	defer listener.Close()
	daemon, err := client.NewHttpDaemonClient(listener.URL, "test-api-token")
	if err != nil {
		t.Fatal(err)
	}
	response := spawnRequest(func() error {
		return daemon.StartTurnReview(context.Background(), "session-1")
	})
	action := receiveAction(t, server.actions)
	action.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition("prompts are queued; the review waits for them")})
	failure := response.Await(t)
	var apiFailure *client.HttpApiError
	if !errors.As(failure, &apiFailure) {
		t.Fatalf("error = %v, want an HttpApiError", failure)
	}
	if apiFailure.Status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", apiFailure.Status)
	}
	if apiFailure.Message != "prompts are queued; the review waits for them" {
		t.Fatalf("message = %q", apiFailure.Message)
	}
}

// A review the daemon refuses because an upgrade handoff is underway answers
// as every other handoff does, in the reader's language, so the client asks
// the next daemon instead of reporting a conflict.
func TestAReviewRefusedByAnUpgradeHandoffAnswersTheHandoff(t *testing.T) {
	handoff, ok := core.RefusalOf(core.UpgradeHandoffWaitingRefusal())
	if !ok {
		t.Fatal("the handoff refusal is not a refusal")
	}
	for _, test := range []struct{ language, message string }{
		{"en", "the Mjolnir daemon is being replaced by an upgrade; ask again"},
		{"fr", "le démon Mjolnir est remplacé par une mise à niveau ; refaites la demande"},
		{"es", "el daemon de Mjolnir se está reemplazando por una actualización; vuelve a pedirlo"},
	} {
		t.Run(test.language, func(t *testing.T) {
			app, server := apiApp(t, &FakeBackend{}, nil)
			done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/review",
				map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": test.language}, "")
			receiveAction(t, server.actions).Reply.Send(ActionOutcomeRefused{Refusal: handoff})
			response := awaitResponse(t, done)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
			}
			if got := response.Header().Get("Retry-After"); got != "1" {
				t.Fatalf("Retry-After = %q, want 1", got)
			}
			if got := response.Header().Get(UpgradeHeader); got != "pending" {
				t.Fatalf("%s = %q, want pending", UpgradeHeader, got)
			}
			want, err := json.Marshal(map[string]string{"error": test.message, "code": DaemonHandoffCode})
			if err != nil {
				t.Fatal(err)
			}
			requireJSONEqual(t, response.Body.String(), string(want))
		})
	}
	app, server := apiApp(t, &FakeBackend{}, nil)
	listener := httptest.NewServer(app)
	defer listener.Close()
	daemon, err := client.NewHttpDaemonClient(listener.URL, "test-api-token")
	if err != nil {
		t.Fatal(err)
	}
	response := spawnRequest(func() error {
		return daemon.StartTurnReview(context.Background(), "session-1")
	})
	receiveAction(t, server.actions).Reply.Send(ActionOutcomeRefused{Refusal: handoff})
	var failure *client.HttpApiError
	if err := response.Await(t); !errors.As(err, &failure) || !failure.IsHandoff() {
		t.Fatalf("error = %v, want a handoff the client asks the next daemon about", err)
	}
}

func TestReviewStatusReportsTheOpenReviewOrNone(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	get := func() *httptest.ResponseRecorder {
		return turnsGet(app, "/api/v1/sessions/session-1/review")
	}
	response := get()
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	body := mustParse(t, response.Body.String())
	turnsRequireJSON(t, body, `"session-1"`, "session_id")
	if review := turnsValueAt(body, "review"); review != nil {
		t.Fatalf("review = %v, want null: %s", review, response.Body.String())
	}
	turnsRequireJSON(t, body, `"off"`, "trigger")

	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
		found, _ := snapshot.Sessions.Get("session-1")
		session := *found
		session.ReviewTrigger = core.ReviewTriggerPush
		reviewerChild := "reviewer-child"
		session.TurnReview = &ViewerTurnReview{
			ChildSessionID: nil,
			Status:         "sending findings to the primary agent…",
			Roles: []ViewerReviewRole{{
				Label:          "reviewer",
				State:          "findings",
				ChildSessionID: &reviewerChild,
			}},
			Verdict: &ViewerReviewVerdict{
				Kind: "findings",
				Text: "[P1] src/lib.rs:1 -- unbounded retry loop",
			},
		}
		snapshot.Sessions.Push(session)
	})
	body = mustParse(t, get().Body.String())
	turnsRequireJSON(t, body, `"push"`, "trigger")
	if tier := turnsValueAt(body, "review", "tier"); tier != nil {
		t.Fatalf("review.tier = %v, want none", tier)
	}
	turnsRequireJSON(t, body, `"findings"`, "review", "roles", 0, "state")
	turnsRequireJSON(t, body, `"findings"`, "review", "verdict", "kind")

	response = turnsGet(app, "/api/v1/sessions/no-such-session/review")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
}

func TestFinishedReviewApiReturnsReviewerOutputAfterTheChildIsGone(t *testing.T) {
	if !inIsolatedStore(t, "TestFinishedReviewApiReturnsReviewerOutputAfterTheChildIsGone") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := store.CheckpointTestSession("session-1")
	child := store.CheckpointTestSession("review-child-1")
	must(store.SaveSession(&parent))
	must(store.SaveSession(&child))
	reason := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
	childState := store.MaterializedSession(child.ID)
	childState.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID: "review-prompt", CompletedOrdinal: 1, CompletedAtMs: 100,
		Outcome: core.TurnOutcomeKindInterrupted{Message: reason.English()}, Words: &reason,
	}
	database := store.DatabasePath()
	must(store.SaveMaterializedSessionTo(database, &childState))
	_, err := store.RecordSubagentHandback(child.ID, &core.SubagentHandback{
		CommandID:    "review-prompt",
		Message:      "The parser drops queued input.",
		RecordedAtMs: 100,
	})
	must(err)
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{
		Task:         "inspect the parser",
		UserMessages: []core.UserMessage{},
		Declined:     []core.ReviewOverride{},
		Brief:        nil,
	}, "api-review", 3)
	baseCommit, headCommit, baselineTree := "basecommit", "headcommit", "before"
	driver.DeltaCaptured([]core.RepoDelta{{
		Root:         "/workspace/app",
		BaseCommit:   &baseCommit,
		HeadCommit:   &headCommit,
		BaselineTree: &baselineTree,
		CurrentTree:  "after",
		Patch:        "+one",
	}})
	command := driver.Snapshot().Roles[0].CommandID
	driver.RoleTurnCompleted(command, child.ID, "The parser drops queued input.")
	endedInError, endedTurn := "review-child-2", "review-child-3"
	driver.RoleFailed("reviewer-2", &endedInError,
		l10n.Msg("the reviewer's session ended (%s): %s", core.SessionStateError.EndWords(), "the harness exited"))
	driver.RoleFailed("reviewer-3", &endedTurn,
		l10n.Msg("the reviewer's turn ended (%s) without a handback", core.TurnOutcomeWords(core.TurnOutcomeKindCompleted{StopReason: "end_turn"})))
	activeReview, model, effort := "api-review", "gpt-6-terra", "xhigh"
	state := core.TurnReviewState{
		OpenReviews: []core.OpenReview{{
			Active: &activeReview,
			ActiveGroup: &core.ActiveReviewGroup{
				Driver: driver.Snapshot(),
				Reviewers: []core.ResolvedReviewSettings{{
					Profile:        "codex",
					Main:           core.ReviewModelSettings{Model: &model, Effort: &effort, FastMode: false},
					Autoconfigured: false,
				}, {Profile: "claude"}, {Profile: "claude"}},
				Registrations: []core.ReviewerRegistration{{
					Role:           "reviewer-1",
					RequestKey:     "review-key",
					ChildSessionID: &child.ID,
				}},
				BriefWriter: nil,
			},
		}},
	}
	must(store.SaveReviewerOutcome(parent.ID, &state, []store.AcceptedReport{{
		ReviewID: "api-review",
		Role:     "reviewer-1",
		Text:     "The parser drops queued input.",
	}}))
	closed := state
	closed.OpenReviews = []core.OpenReview{}
	must(store.CloseTurnReviewState(parent.ID, "api-review", &closed, core.FinishedReviewResolutionCompleted))
	connection, err := store.OpenConnection(database)
	must(err)
	// The projection records each finished turn in its accounting with the body
	// the session's own row holds, and only the accounting outlives the child.
	recorded, err := connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, body)
		SELECT session_id, 'review-prompt', 1, last_turn_outcome_json FROM materialized_sessions WHERE session_id = ?1`, child.ID)
	must(err)
	if rows, err := recorded.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("recorded %d reviewer turns (%v), want 1", rows, err)
	}
	must(store.DeleteSession(child.ID))
	_, err = connection.Exec("DELETE FROM subagent_sessions")
	must(err)
	_, err = connection.Exec("DELETE FROM subagent_handbacks")
	must(err)
	must(connection.Close())

	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := turnsGet(app, "/api/v1/sessions/session-1/reviews")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	body := mustParse(t, response.Body.String())
	turnsRequireJSON(t, body, `"session-1"`, "session_id")
	turnsRequireJSON(t, body, `"api-review"`, "review", "review_id")
	turnsRequireJSON(t, body, `"completed"`, "review", "resolution")
	turnsRequireJSON(t, body, `"reviewer-1"`, "review", "roles", 0, "role")
	turnsRequireJSON(t, body, `"codex"`, "review", "roles", 0, "profile")
	turnsRequireJSON(t, body, `"gpt-6-terra"`, "review", "roles", 0, "model")
	turnsRequireJSON(t, body, `"xhigh"`, "review", "roles", 0, "effort")
	turnsRequireJSON(t, body, `"The parser drops queued input."`, "review", "roles", 0, "handback")
	turnsRequireJSON(t, body, `"findings"`, "review", "roles", 0, "verdict", "verdict")
	// The reviewer's turn says why it ended in the caller's language, and its
	// words are not in the answer: an older client refuses them inside a turn.
	failures := map[l10n.Language][]string{
		l10n.English: {
			"Reviewer 2 (session review-child-2): the reviewer's session ended (error): the harness exited",
			"Reviewer 3 (session review-child-3): the reviewer's turn ended (completed, end of turn) without a handback",
		},
		"fr": {
			"Relecteur 2 (session review-child-2) : la session du relecteur s'est terminée (erreur) : the harness exited",
			"Relecteur 3 (session review-child-3) : le tour du relecteur s'est terminé (terminé, fin du tour) sans compte rendu",
		},
		"es": {
			"Revisor 2 (sesión review-child-2): la sesión del revisor terminó (error): the harness exited",
			"Revisor 3 (sesión review-child-3): el turno del revisor terminó (completado, fin del turno) sin informe de devolución",
		},
	}
	for _, language := range []l10n.Language{l10n.English, "fr", "es"} {
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": string(language)}
		worded := mustParse(t, getWith(app, "/api/v1/sessions/session-1/reviews", headers).Body.String())
		said := mustMarshal(t, reason.In(l10n.For(language)))
		turnsRequireJSON(t, worded, `{"kind":"interrupted","message":`+string(said)+`}`, "review", "roles", 0, "turn", "outcome")
		var response FinishedReviewResponse
		if err := json.Unmarshal(getWith(app, "/api/v1/sessions/session-1/reviews", headers).Body.Bytes(), &response); err != nil {
			t.Fatalf("%s: a client cannot read the review: %v", language, err)
		}
		label := l10n.Msg("Reviewer %d", 1)
		turnsRequireJSON(t, worded, mustMarshal(t, label.In(l10n.For(language))), "review", "roles", 0, "label")
		// So does the verdict of a reviewer that failed, down to the state its
		// session or turn ended in.
		for index, failure := range failures[language] {
			turnsRequireJSON(t, worded, `{"verdict":"failed","reason":`+(mustMarshal(t, failure))+`}`, "review", "roles", index+1, "verdict")
		}
	}
	// A verdict stored without its words, or whose words no longer say its
	// reason, reads as it was stored.
	for _, stored := range []string{
		`{"verdict":"failed","reason":"stored reason"}`,
		`{"verdict":"failed","reason":"stored reason","words":{"format":"the reviewer returned an empty report"}}`,
	} {
		connection, err := store.OpenConnection(database)
		must(err)
		_, err = connection.Exec("UPDATE review_reports SET verdict = ?1 WHERE role = 'reviewer-2'", stored)
		must(err)
		must(connection.Close())
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
		body := mustParse(t, getWith(app, "/api/v1/sessions/session-1/reviews", headers).Body.String())
		turnsRequireJSON(t, body, `{"verdict":"failed","reason":"stored reason"}`, "review", "roles", 1, "verdict")
	}

	response = turnsGet(app, "/api/v1/sessions/session-1/reviews?review=missing")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.Code, response.Body.String())
	}
}

func TestSessionReviewApiRejectsTheLegacyOnMode(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response := startRequest(app, `{"profile_id":"codex-1","target_id":"raw","review":{"mode":"on"}}`)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", response.Code, response.Body.String())
	}
	message := response.Body.String()
	for _, value := range []string{"inherit", "off", "push"} {
		if !strings.Contains(message, value) {
			t.Fatalf("%q is missing from %s", value, message)
		}
	}
	if !noAction(server.actions) {
		t.Fatal("the refused request reached the controller")
	}
}

// Per-turn review was removed. A public request for it is refused with the
// way to proceed, while a stored action that still says `turn` reads as push.
func TestSessionReviewApiRefusesTurnAndSaysWhatToUse(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response := startRequest(app, startBody(`, "review":{"mode":"turn","reviewers":[]}`))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", response.Code, response.Body.String())
	}
	message := response.Body.String()
	if !strings.Contains(message, "Per-turn review was removed") {
		t.Fatalf("message = %s", message)
	}
	if !strings.Contains(message, "push") {
		t.Fatalf("message = %s", message)
	}
	if !noAction(server.actions) {
		t.Fatal("the refused request reached the controller")
	}

	stored, err := DecodeControllerAction([]byte(
		`{"action":"new","profile_id":"codex-1","bundle_id":"project","target_id":"raw","review":{"mode":"turn"}}`))
	if err != nil {
		t.Fatal(err)
	}
	created, ok := stored.(ControllerActionNew)
	if !ok {
		t.Fatalf("expected new-session action, got %#v", stored)
	}
	if want := core.SessionReview(core.SessionReviewPush{Reviewers: nil}); !reflect.DeepEqual(created.Review, want) {
		t.Fatalf("review = %#v, want %#v", created.Review, want)
	}
}

func TestSessionReviewApiRejectsStoredLegacyFields(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response := startRequest(app, startBody(`, "review":{"mode":"push","model":"gpt-6-astra","count":2}`))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", response.Code, response.Body.String())
	}
	if !noAction(server.actions) {
		t.Fatal("the refused request reached the controller")
	}
}

func TestSessionReviewApiForwardsAnExplicitlyEmptyReviewerList(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response, request := startSessionAwaitingAction(t, app, server,
		startBody(`, "review":{"mode":"push","reviewers":[]}`))
	action := requireNewAction(t, request)
	want := core.SessionReview(core.SessionReviewPush{Reviewers: &[]core.SubagentChoice{}})
	if !reflect.DeepEqual(action.Review, want) {
		t.Fatalf("review = %#v, want %#v", action.Review, want)
	}
	request.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition("test complete")})
	if got := response.Await(t).Code; got != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got)
	}
}

// Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
func TestSessionReviewApiAcceptsInheritAndForwardsItsSettings(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, nil)
	response, request := startSessionAwaitingAction(t, app, server,
		startBody(`, "review":{"mode":"inherit","reviewers":[{"model":"gpt-6-astra","effort":"high"}]}`))
	action := requireNewAction(t, request)
	high := "high"
	want := core.SessionReview(core.SessionReviewInherit{
		Reviewers: &[]core.SubagentChoice{{Model: "gpt-6-astra", Effort: &high}},
	})
	if !reflect.DeepEqual(action.Review, want) {
		t.Fatalf("review = %#v, want %#v", action.Review, want)
	}
	request.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition("test complete")})
	if got := response.Await(t).Code; got != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got)
	}
}

func TestToolCallDetailRoutesEnforceAuthAndScopeAndReportFullOrUnavailable(t *testing.T) {
	call := core.OpaqueToolCallFromValue(json.RawMessage(`{
		"toolCallId": "edit", "title": "Edit", "status": "failed",
		"rawInput": {"path": "project.txt"},
		"rawOutput": {"error": "write failed"},
		"content": [
			{"type": "content", "content": {"type": "text", "text": "tool output"}},
			{"type": "diff", "path": "project.txt", "oldText": "old\n", "newText": "new\n"}
		]
	}`))
	body := core.TranscriptBodyTool{
		Call:            call,
		TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "a", ExitCode: new(uint32)}},
		TerminalRefs:    []string{},
		Presentation:    nil,
	}
	full := core.ToolCallDetailResultFull{Body: body}
	unavailable := core.ToolCallDetailResultUnavailable{
		Summary: nil,
		Reason:  "full tool detail is not stored locally",
	}
	fallback := core.TranscriptBodyTool{
		Call:            core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"fail","title":"Bash","kind":"execute","rawInput":{"command":"false"},"status":"failed","_meta":{"hel.dev/fallback-terminal":true}}`)),
		TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "b", Output: core.PackedTextPlain("stdout"), ExitCode: new(uint32(1))}},
	}
	toolDetails := map[fakeToolDetailKey]core.ToolCallDetailResult{}
	for _, child := range []string{"", "child"} {
		for id, result := range map[string]core.ToolCallDetailResult{
			"tool:edit": full,
			"tool:fail": core.ToolCallDetailResultFull{Body: fallback},
			"tool:old":  unavailable,
		} {
			toolDetails[fakeToolDetailKey{Session: "session-1", Child: child, Native: child != "", StableID: id}] = result
		}
	}
	app, _ := apiApp(t, &FakeBackend{toolDetails: toolDetails}, nil)
	cookie := loginCookie(t, app)

	for _, testCase := range []struct {
		route     string
		useCookie bool
	}{
		{"/api/v1/sessions/session-1/items", false},
		{"/api/v1/sessions/session-1/native-agents/child/items", false},
		{"/api/v1/sessions/session-1/items", true},
	} {
		route := testCase.route
		edit := route + "/tool%3Aedit/detail"
		response := getWith(app, edit, nil)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401", route, response.Code)
		}
		authenticated := func(path string) *httptest.ResponseRecorder {
			if testCase.useCookie {
				return getWith(app, path, map[string]string{"Cookie": cookie})
			}
			return turnsGet(app, path)
		}
		response = authenticated(edit)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", route, response.Code, response.Body.String())
		}
		fullBody := mustParse(t, response.Body.String())
		turnsRequireJSON(t, fullBody, `"full"`, "status")
		turnsRequireJSON(t, fullBody, `"tool:edit"`, "stable_id")
		turnsRequireJSON(t, fullBody, `"project.txt"`, "entry", "tool_input", "path")
		turnsRequireJSON(t, fullBody, `"write failed"`, "entry", "tool_error")
		turnsRequireJSON(t, fullBody, `["tool output","exited 0"]`, "entry", "tool_content")
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}
		failed := mustParse(t, getWith(app, route+"/tool%3Afail/detail", headers).Body.String())
		turnsRequireJSON(t, failed, `"Bash\nstdout\ncode de sortie 1"`, "entry", "text")
		turnsRequireJSON(t, failed, `"false\nstdout\ncode de sortie 1"`, "entry", "tool_summary")
		french := getWith(app, edit, headers)
		turnsRequireJSON(t, mustParse(t, french.Body.String()), `["tool output","code de sortie 0"]`, "entry", "tool_content")
		if text, _ := turnsValueAt(fullBody, "diffs", 0, "text").(string); !strings.Contains(text, "+new") {
			t.Fatalf("%s: diffs[0].text = %q", route, text)
		}
		turnsRequireJSON(t, fullBody, `"edit"`, "call", "toolCallId")
		turnsRequireJSON(t, fullBody, `"tool"`, "body", "kind")

		response = authenticated(route + "/tool:old/detail")
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", route, response.Code, response.Body.String())
		}
		requireJSONEqual(t, response.Body.String(), `{
			"status": "unavailable", "stable_id": "tool:old", "summary": null,
			"unavailable_reason": "full tool detail is not stored locally"
		}`)
		response = authenticated(route + "/missing/detail")
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", route, response.Code)
		}
	}

	for _, path := range []string{
		"/api/v1/sessions/missing/items/tool:edit/detail",
		"/api/v1/sessions/session-1/native-agents/other-child/items/tool:edit/detail",
		"/api/v1/sessions/session-2/native-agents/child/items/tool:edit/detail",
	} {
		if response := turnsGet(app, path); response.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, response.Code)
		}
	}
}

func TestNativeAgentHistoryFullPagePreservesTheBrowserContractAndCursor(t *testing.T) {
	backend := &FakeBackend{}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("dashboard-test-token")
	app := serve(server.options)
	path := "/api/v1/sessions/session-1/native-agents/child/history?before_position=12&before_id=tool%3Aedit"
	browser := turnsGet(app, path)
	if browser.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", browser.Code, browser.Body.String())
	}
	requireJSONEqual(t, browser.Body.String(), `{"generation": 7, "items": [], "has_more": true}`)

	full := getWith(app, path+"&full=true", map[string]string{"Authorization": "Bearer dashboard-test-token"})
	if full.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", full.Code, full.Body.String())
	}
	var page core.NativeAgentHistoryPage
	if err := json.Unmarshal(full.Body.Bytes(), &page); err != nil {
		t.Fatalf("the full page is not a NativeAgentHistoryPage: %v: %s", err, full.Body.String())
	}
	if page.GenerationOrdinal != 7 {
		t.Fatalf("generation = %d, want 7", page.GenerationOrdinal)
	}
	if !page.HasMore {
		t.Fatal("has_more = false")
	}
	want := []*NativeAgentHistoryCursor{{Position: 12, ID: "tool:edit"}, {Position: 12, ID: "tool:edit"}}
	if got := backend.nativeHistoryCursors.All(); !reflect.DeepEqual(got, want) {
		t.Fatalf("native history cursors = %v, want %v", got, want)
	}
}

// The transcript API is data: agents read an agent's reply and thoughts
// there exactly as written, escape sequences, controls and bidirectional
// marks included. The history routes are drawn by the web viewer, which
// shows text as it is, so they serve what a terminal would draw.
func TestTheTranscriptKeepsAgentTextAsWrittenWhileHistoryRoutesServeItDrawn(t *testing.T) {
	// The escape sequence is split across the two chunks.
	first, second := "safe\x1b]52;c;Y2xpcGJvYXJk\x07\x1b[3", "1mred\x1b[0m\u202e\rend"
	written, drawn := first+second, "safered\nend"
	agent := turnsAgentItem("agent:4", 4, 4, first, second)
	thought := turnsAgentItem("thought:5", 5, 5, first, second)
	thought.Body = core.TranscriptBodyThought{Chunks: thought.Body.(core.TranscriptBodyAgent).Chunks}
	items := []*core.TranscriptItem{agent, thought}
	backend := &FakeBackend{
		transcript:    &core.TranscriptPage{NextAfterSeq: 5, Items: items, LatestSeq: 5, Execution: core.MaterializedExecutionStateIdle{}},
		history:       &core.TranscriptHistoryPage{Items: items, Frontier: 5},
		nativeHistory: items,
	}
	app, _ := apiApp(t, backend, nil)
	for _, route := range []struct{ path, want string }{
		{"/api/v1/sessions/session-1/transcript", written},
		{"/api/v1/sessions/session-1/history", drawn},
		{"/api/v1/sessions/session-1/native-agents/child/history", drawn},
	} {
		response := turnsGet(app, route.path)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200: %s", route.path, response.Code, response.Body.String())
		}
		body := mustParse(t, response.Body.String())
		for i, role := range []string{"agent", "thought"} {
			turnsRequireJSON(t, body, mustMarshal(t, role), "items", i, "role")
			if got := turnsValueAt(body, "items", i, "text"); got != route.want {
				t.Errorf("%s: %s text = %q, want %q", route.path, role, got, route.want)
			}
		}
	}
}

func TestSuspendResolveBlockersEndpointReturnsRefreshedPreflight(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := request(app, http.MethodPost, "/api/v1/sessions/session-1/suspend-resolve-blockers", apiBearer, "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var result core.ResolveSuspendBlockersResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("the answer is not a ResolveSuspendBlockersResponse: %v: %s", err, response.Body.String())
	}
	if !slices.Equal(result.ClearedHiddenPaths, []string{"linked/file"}) {
		t.Fatalf("cleared_hidden_paths = %v", result.ClearedHiddenPaths)
	}
	if result.Preflight.SessionID != "session-1" {
		t.Fatalf("preflight.session_id = %q", result.Preflight.SessionID)
	}
	if result.Preflight.HasBlockers() {
		t.Fatalf("the refreshed preflight has blockers: %+v", result.Preflight)
	}
}

// A browser reads why the controller refused a suspend preflight, a fix of
// suspend blockers, a container upgrade preview, the project catalog, a file
// upload, a file read, a session diff or a patch, branch or bundle export in
// its own language, and an operation the controller could not
// finish as just that, without the details of why: a host path, Git's output
// or an SSH diagnostic. That answer is not the handoff refusal, which a browser asks
// again after. A terminal, which authenticates over loopback, reads the
// failure itself.
func TestAControllerAnswerWordsItsRefusalAndHidesWhyItCouldNotComplete(t *testing.T) {
	const diagnostic = "inventory repository /home/private/project: git status failed: ssh: connect to host builder.invalid port 22: Connection refused"
	for _, endpoint := range []struct {
		method, path, body string
		// couldNot is the French answer to an operation that could not finish.
		couldNot string
		// readsSession: the route answers an unknown session before it asks.
		readsSession bool
	}{
		{http.MethodGet, "/api/v1/sessions/%s/suspend-preflight", "", "le contrôleur n'a pas pu vérifier cette session", true},
		{http.MethodPost, "/api/v1/sessions/%s/suspend-resolve-blockers", "", "le contrôleur n'a pas pu corriger les blocages de suspension de cette session", false},
		{http.MethodGet, "/api/v1/sessions/%s/container-upgrade", "", "le contrôleur n'a pas pu vérifier cette session", true},
		{http.MethodGet, "/api/v1/projects", "", "contrôleur indisponible", false},
		{http.MethodPost, "/api/v1/projects?retry=true", "", "contrôleur indisponible", false},
		{http.MethodPut, "/api/v1/sessions/%s/files?path=a.txt", "", "le contrôleur n'a pas pu écrire ce fichier", true},
		{http.MethodGet, "/api/v1/sessions/%s/files?path=a.txt", "", "le contrôleur n'a pas pu lire ce chemin", false},
		{http.MethodGet, "/api/v1/sessions/%s/diff", "", "le contrôleur n'a pas pu lire les modifications de cette session", false},
		{http.MethodPost, "/api/v1/sessions/%s/export", `{"kind":"patch"}`, "le contrôleur n'a pas pu exporter le patch de cette session", false},
		{http.MethodPost, "/api/v1/sessions/%s/export", `{"kind":"branch","branch":"work"}`, "le contrôleur n'a pas pu faire le push de cette branche", false},
		{http.MethodPost, "/api/v1/sessions/%s/export", `{"kind":"bundle"}`, "le contrôleur n'a pas pu créer de bundle git de cette session", false},
	} {
		for _, test := range []struct {
			name     string
			session  string
			loopback bool
			failure  *PreflightFailureController
			err      error
			status   int
			body     string
			upgrade  string
			answered bool
		}{
			{
				name:     "refused",
				session:  "session-1",
				err:      core.RefusalPreconditionf("Orchestrators with their own placement are not yet supported on Windows targets (#1791)").Wrap(errors.New(diagnostic)),
				status:   http.StatusConflict,
				body:     `{"error":"Les orchestrateurs ayant leur propre emplacement ne sont pas encore disponibles sur les cibles Windows (#1791)"}`,
				answered: true,
			},
			{
				name:     "could not complete",
				session:  "session-1",
				failure:  &PreflightFailureController{Message: diagnostic},
				status:   http.StatusServiceUnavailable,
				body:     `{"error":"` + endpoint.couldNot + `"}`,
				answered: true,
			},
			{
				name:     "handoff",
				session:  "session-1",
				err:      core.RefusalPreconditionf("daemon upgrade handoff is underway").WithCode(core.HandoffRefusalCode),
				status:   http.StatusServiceUnavailable,
				body:     `{"error":"le démon Mjolnir est remplacé par une mise à niveau ; refaites la demande","code":"daemon_handoff"}`,
				upgrade:  "pending",
				answered: true,
			},
			{
				name:     "terminal",
				session:  "session-1",
				loopback: true,
				err:      errors.New(diagnostic),
				status:   http.StatusInternalServerError,
				body:     `{"error":"` + diagnostic + `"}`,
				answered: true,
			},
			{
				name:    "unknown session",
				session: "missing",
				status:  http.StatusNotFound,
				body:    `{"error":"session inconnue"}`,
			},
		} {
			path := endpoint.path
			if strings.Contains(path, "%s") {
				path = fmt.Sprintf(path, test.session)
			} else if test.session != "session-1" {
				continue
			}
			if test.name == "unknown session" && !endpoint.readsSession {
				continue
			}
			t.Run(endpoint.method+" "+path+" "+endpoint.body+" "+test.name, func(t *testing.T) {
				answered := false
				server := apiOptionsWithClientState(t, &FakeBackend{controllerAnswer: func(direct bool) (*PreflightFailureController, error) {
					answered = true
					if direct != test.loopback {
						t.Errorf("direct = %v, want %v", direct, test.loopback)
					}
					return test.failure, test.err
				}}, func(snapshot *ViewerSnapshot) { firstSession(snapshot).IsIdle = true }, absentPreferencesPath(t), nil)
				server.options.SetLoopbackToken("terminal-token")
				authorization := apiBearer["Authorization"]
				if test.loopback {
					authorization = "Bearer terminal-token"
				}
				headers := map[string]string{"Authorization": authorization, "Accept-Language": "fr"}
				if endpoint.body != "" {
					headers["Content-Type"] = "application/json"
				}
				response := request(serve(server.options), endpoint.method, path, headers, endpoint.body)
				if response.Code != test.status {
					t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
				}
				requireJSONEqual(t, response.Body.String(), test.body)
				if got := response.Header().Get(UpgradeHeader); got != test.upgrade {
					t.Errorf("%s = %q, want %q", UpgradeHeader, got, test.upgrade)
				}
				if answered != test.answered {
					t.Errorf("the controller was asked: %v, want %v", answered, test.answered)
				}
			})
		}
	}
}

// A browser reads a failed project discovery as how many errors it reported,
// in its own language, beside the projects and locations that did load; the
// host profile directories and error chains of the daemon's list are for a
// terminal, which authenticates over loopback. Answering either, at once and
// again, leaves the catalog the controller holds as it was.
func TestAFailedProjectCatalogTellsABrowserOnlyHowManyErrorsDiscoveryReported(t *testing.T) {
	diagnostics := []string{
		"Claude profile /home/private/.claude: read recent projects: open /home/private/.claude/projects: permission denied",
		"/home/private/work/app: git rev-parse failed: ssh: connect to host builder.invalid port 22: Connection refused",
	}
	catalog := core.ProjectCatalogView{
		Projects: []core.SavedProject{{BundleID: "bundle-1", Name: "app"}},
		Locations: []core.ProjectLocation{{
			Host: "local", Directory: "/home/user/app", CheckoutRoot: "/home/user/app",
			RepositoryRoot: "/home/user/app", SeenAt: "2026-12-26T00:00:00Z",
		}},
		Status: core.ProjectCatalogStatus{State: core.ProjectCatalogStateFailed, Errors: slices.Clone(diagnostics)},
	}
	wantProjects, err := json.Marshal(catalog.Projects)
	if err != nil {
		t.Fatal(err)
	}
	wantLocations, err := json.Marshal(catalog.Locations)
	if err != nil {
		t.Fatal(err)
	}
	server := apiOptionsWithClientState(t, &FakeBackend{projectCatalog: &catalog}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	handler := serve(server.options)
	type answer struct {
		Projects  json.RawMessage `json:"projects"`
		Locations json.RawMessage `json:"locations"`
		Status    struct {
			State  string   `json:"state"`
			Errors []string `json:"errors"`
		} `json:"status"`
	}
	type call struct {
		name, method, path, authorization, language string
		errors                                      []string
	}
	var calls []call
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/projects"},
		{http.MethodPost, "/api/v1/projects?retry=true"},
	} {
		calls = append(calls,
			call{"terminal", endpoint.method, endpoint.path, "Bearer terminal-token", "fr", diagnostics},
			call{"browser en", endpoint.method, endpoint.path, apiBearer["Authorization"], "en",
				[]string{"Project discovery reported 2 errors. See daemon logs for details."}},
			call{"browser fr", endpoint.method, endpoint.path, apiBearer["Authorization"], "fr",
				[]string{"La découverte des projets a signalé 2 erreurs. Consultez les journaux du démon pour plus de détails."}},
		)
	}
	check := func(test call, response *httptest.ResponseRecorder) {
		t.Helper()
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s %s: status = %d, want 200: %s", test.method, test.path, test.name, response.Code, response.Body.String())
		}
		var got answer
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s %s %s: %v: %s", test.method, test.path, test.name, err, response.Body.String())
		}
		if got.Status.State != "failed" || !slices.Equal(got.Status.Errors, test.errors) {
			t.Errorf("%s %s %s: status = %+v, want failed with %q", test.method, test.path, test.name, got.Status, test.errors)
		}
		requireJSONEqual(t, string(got.Projects), string(wantProjects))
		requireJSONEqual(t, string(got.Locations), string(wantLocations))
	}
	send := func(test call) *httptest.ResponseRecorder {
		return request(handler, test.method, test.path,
			map[string]string{"Authorization": test.authorization, "Accept-Language": test.language}, "")
	}
	for _, test := range calls {
		check(test, send(test))
	}
	inFlight := make([]*pending[*httptest.ResponseRecorder], 0, 4*len(calls))
	for range 4 {
		for _, test := range calls {
			inFlight = append(inFlight, spawnRequest(func() *httptest.ResponseRecorder { return send(test) }))
		}
	}
	for index, response := range inFlight {
		check(calls[index%len(calls)], response.Await(t))
	}
	if !slices.Equal(catalog.Status.Errors, diagnostics) {
		t.Errorf("the controller's catalog errors = %q, want %q", catalog.Status.Errors, diagnostics)
	}
}

func TestSuspendHistoryOnlyAcceptsBothHttpShapesAndRefusesConflictingModes(t *testing.T) {
	for _, payload := range []string{
		`{"history_only":true}`,
		`{"suspend_consent":{"history_only":true}}`,
	} {
		app, server := apiApp(t, &FakeBackend{}, nil)
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/suspend",
			promptHeaders(), payload)
		forwarded := receiveAction(t, server.actions)
		suspend, ok := forwarded.Action.(ControllerActionSuspend)
		if !ok || !suspend.HistoryOnly || suspend.WithoutCheckpoint {
			t.Fatalf("%s: action = %#v, want a history-only suspend with a checkpoint", payload, forwarded.Action)
		}
		forwarded.Reply.Send(AcceptedOutcome())
		if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
			t.Fatalf("%s: status = %d, want 202", payload, got)
		}
	}
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := postJSON(app, "/api/v1/sessions/session-1/suspend", apiBearer,
		`{"without_checkpoint":true,"suspend_consent":{"history_only":true}}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
}

// A person's surfaces word what Mjolnir wrote itself for the request: earlier
// history and the review in progress. The transcript's text is what agents
// read, so it is English in every language, and what a harness or a person
// wrote is never changed.
func TestHistoryAndALiveReviewFollowTheRequestAndTheTranscriptTextStaysEnglish(t *testing.T) {
	line := l10n.Msg("Review failed: %s", "worker disconnected")
	reply := l10n.Msg("%s\n\n%s", l10n.Msg("Settings"), l10n.MsgC("question reply", "Skipped"))
	content, err := json.Marshal(map[string]string{"type": "text", "text": reply.English()})
	if err != nil {
		t.Fatal(err)
	}
	items := []*core.TranscriptItem{
		{StableID: "system:1", Position: 1, Body: core.TranscriptBodySystem{Text: line.English(), Words: &line}},
		{StableID: core.ElicitationReplyItemPrefix + "2", Position: 2, Body: core.TranscriptBodyUser{Content: []json.RawMessage{content}, Words: &reply}},
		{StableID: "system:3", Position: 3, Body: core.TranscriptBodySystem{Text: "Settings"}},
		turnsAgentItem("agent:4", 4, 4, "Skipped"),
	}
	english := []string{"Review failed: worker disconnected", "Settings\n\nSkipped", "Settings", "Skipped"}
	reason := core.ReviewFailureOf(l10n.Msg("%s: %s", l10n.Msg("Reviewer %d", 1), l10n.Msg("the reviewer returned an empty report")))
	words, status := reason.Message(), l10n.Msg("%s · %s", "codex-1", l10n.Msg("the review failed: %s", reason.Message()))
	live := ViewerTurnReviewFromRuntime(&wiretypes.RuntimeReviewView{
		SessionID: "session-1", Phase: core.TurnReviewPhaseVerdict{Verdict: reason},
		Status: status.English(), StatusWords: &status,
		Roles:   []core.RoleStatus{{Role: "reviewer-1", Label: "Reviewer 1", State: core.RoleStateFailed}},
		Verdict: &wiretypes.VerdictView{Kind: wiretypes.VerdictKindFailed, Text: reason.Reason, Words: &words},
	})
	backend := &FakeBackend{
		history:    &core.TranscriptHistoryPage{Items: items, Frontier: 4},
		transcript: &core.TranscriptPage{Items: items, LatestSeq: 4, Execution: core.MaterializedExecutionStateIdle{}},
	}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session, _ := snapshot.Sessions.Get("session-1")
		reviewed := *session
		reviewed.TurnReview = &live
		snapshot.Sessions.Push(reviewed)
	})
	for _, test := range []struct {
		language              string
		history               []string
		status, role, verdict string
	}{
		{"", english, "codex-1 · the review failed: Reviewer 1: the reviewer returned an empty report", "Reviewer 1", "Reviewer 1: the reviewer returned an empty report"},
		{"fr", []string{"Échec de la relecture : worker disconnected", "Paramètres\n\nIgnoré", "Settings", "Skipped"},
			"codex-1 · la relecture a échoué : Relecteur 1 : le relecteur a rendu un rapport vide", "Relecteur 1", "Relecteur 1 : le relecteur a rendu un rapport vide"},
		{"pt-BR", []string{"Falha na revisão: worker disconnected", "Configurações\n\nPulado", "Settings", "Skipped"},
			"codex-1 · a revisão falhou: Revisor 1: o revisor entregou um relatório vazio", "Revisor 1", "Revisor 1: o revisor entregou um relatório vazio"},
	} {
		get := func(path string) any {
			t.Helper()
			headers := map[string]string{"Authorization": apiBearer["Authorization"]}
			if test.language != "" {
				headers["Accept-Language"] = test.language
			}
			response := getWith(app, "/api/v1/sessions/session-1/"+path, headers)
			if response.Code != http.StatusOK {
				t.Fatalf("%s: status = %d: %s", path, response.Code, response.Body.String())
			}
			return mustParse(t, response.Body.String())
		}
		history, transcript, review := get("history"), get("transcript"), get("review")
		for i := range items {
			turnsRequireJSON(t, history, mustMarshal(t, test.history[i]), "items", i, "text")
			turnsRequireJSON(t, transcript, mustMarshal(t, english[i]), "items", i, "text")
		}
		turnsRequireJSON(t, review, mustMarshal(t, test.status), "review", "status")
		turnsRequireJSON(t, review, mustMarshal(t, test.role), "review", "roles", 0, "label")
		turnsRequireJSON(t, review, `"failed"`, "review", "roles", 0, "state")
		turnsRequireJSON(t, review, mustMarshal(t, test.verdict), "review", "verdict", "text")
	}
}

// The labels of the messages Mjolnir delivered and of the prompts it sent follow
// the request in earlier history, which a person reads. The transcript, which
// agents read, is the same answer in every language, and a role is an identifier
// on both.
func TestHistoryLabelsFollowTheRequestAndTheTranscriptStaysEnglish(t *testing.T) {
	card := core.DecisionCard{DecisionID: "dec_ship", Headline: "Ship it?", Options: []core.DecisionOption{{ID: "ship", Label: "Ship now"}}}
	decision := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "note text", 900)
	dismissed := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindDismiss, "", "", 901)
	noted := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindNote, "", "note text", 902)
	plan := core.TranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[{"content":"one","priority":"medium","status":"completed"},{"content":"two","priority":"medium","status":"in_progress"},{"content":"three","priority":"medium","status":"pending"}]}`)}
	peer := core.MailboxEvent{Key: "peer-1", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"}, Text: "peer text",
	}}
	prompt := core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"prompt text"}`)}}
	note := core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"[HARNESS NOTE: note text]"}`)}}
	items := []*core.TranscriptItem{
		{StableID: core.MessageItemID(decision.Key), Position: 1, Body: core.TranscriptBodyMessage{Event: &decision}},
		{StableID: core.MessageItemID(peer.Key), Position: 2, Body: core.TranscriptBodyMessage{Event: &peer}},
		{StableID: "user:" + core.GeneratedPromptQuotaRetry.CommandID(7), Position: 3, Body: prompt},
		{StableID: "user:" + core.GeneratedPromptServerRetry.CommandID(8), Position: 4, Body: prompt},
		{StableID: "user:web-prompt-1", Position: 5, Body: prompt},
		{StableID: "user:note-1", Position: 6, Body: note},
		{StableID: "message:dismissed", Position: 7, Body: core.TranscriptBodyMessage{Event: &dismissed}},
		{StableID: "message:noted", Position: 8, Body: core.TranscriptBodyMessage{Event: &noted}},
		{StableID: "plan:1", Position: 9, Body: plan},
		{StableID: "terminal:10", Position: 10, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "t", Signal: new("TERM")})},
	}
	app, _ := apiApp(t, &FakeBackend{
		history:    &core.TranscriptHistoryPage{Items: items, Frontier: 9},
		transcript: &core.TranscriptPage{Items: items, LatestSeq: 9, Execution: core.MaterializedExecutionStateIdle{}},
	}, nil)
	get := func(path, language string) string {
		t.Helper()
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": language}
		response := getWith(app, "/api/v1/sessions/session-1/"+path, headers)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", path, response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	english := get("transcript", "en")
	turnsRequireJSON(t, mustParse(t, english), `"killed by TERM"`, "items", 9, "text")
	turnsRequireJSON(t, mustParse(t, get("history", "fr")), `"arrêté par TERM"`, "items", 9, "text")
	for i, want := range []struct{ role, text string }{
		{"message", "Message from the user\n\nDecision "}, {"message", "Message from Peer\n\npeer text"},
		{"user", "prompt text"}, {"user", "prompt text"}, {"user", "prompt text"}, {"user", "[HARNESS NOTE: note text]"},
		{"message", "Message from the user\n\nDecision "}, {"message", "Message from the user\n\nDecision "},
		{"plan", "[completed] one\n[running] two\n[pending] three"},
	} {
		item := turnsValueAt(mustParse(t, english), "items", i)
		if text, _ := turnsValueAt(item, "text").(string); turnsValueAt(item, "role") != want.role || !strings.HasPrefix(text, want.text) {
			t.Errorf("transcript item %d is %v, want role %q and text %q", i, item, want.role, want.text)
		}
	}
	for language, want := range map[string][]string{
		"en":    {"You · Decision", "Message from Peer", "Automatic · quota recovery", "Automatic · server retry", "You", "Mjolnir"},
		"fr":    {"Vous · Décision", "Message de Peer", "Automatique · récupération de quota", "Automatique · nouvelle tentative du serveur", "Vous", "Mjolnir"},
		"es":    {"Tú · Decisión", "Mensaje de Peer", "Automático · recuperación de cuota", "Automático · reintento del servidor", "Tú", "Mjolnir"},
		"pt-BR": {"Você · Decisão", "Mensagem de Peer", "Automático · recuperação de cota", "Automático · nova tentativa do servidor", "Você", "Mjolnir"},
	} {
		if got := get("transcript", language); got != english {
			t.Errorf("%s: the transcript is %s, want the English answer %s", language, got, english)
		}
		history := mustParse(t, get("history", language))
		for i, role := range []string{"user", "message", "user", "user", "user", "user"} {
			turnsRequireJSON(t, history, mustMarshal(t, role), "items", i, "role")
			turnsRequireJSON(t, history, mustMarshal(t, want[i]), "items", i, "label")
		}
		// The answers to a Decision Card and the states of a plan's steps.
		for i, text := range map[string]map[int]string{
			"en": {
				0: "Decision: Ship it?\nSelected: Ship now (ship)\n\nnote text", 6: "Decision: Ship it?\nDismissed", 7: "Decision: Ship it?\nnote text",
				8: "[completed] one\n[running] two\n[pending] three",
			},
			"fr": {
				0: "Décision : Ship it?\nOption choisie : Ship now (ship)\n\nnote text", 6: "Décision : Ship it?\nCarte fermée", 7: "Décision : Ship it?\nnote text",
				8: "[terminée] one\n[en cours] two\n[en attente] three",
			},
			"es": {
				0: "Decisión: Ship it?\nOpción elegida: Ship now (ship)\n\nnote text", 6: "Decisión: Ship it?\nTarjeta descartada", 7: "Decisión: Ship it?\nnote text",
				8: "[completado] one\n[en curso] two\n[pendiente] three",
			},
			"pt-BR": {
				0: "Decisão: Ship it?\nOpção escolhida: Ship now (ship)\n\nnote text", 6: "Decisão: Ship it?\nCartão dispensado", 7: "Decisão: Ship it?\nnote text",
				8: "[concluída] one\n[em andamento] two\n[pendente] three",
			},
		}[language] {
			turnsRequireJSON(t, history, mustMarshal(t, text), "items", i, "text")
		}
	}
}
