// Port of the transcript, suspend, destroy, review, history and tool-detail
// tests of mj-server/src/server/api/tests.rs (turns.rs).

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
		DiscardUntracked:    core.UntrackedConsent{Kind: core.ConsentAny},
		AbortOperations:     core.OperationConsent{Kind: core.ConsentNone},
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
		DiscardUntracked:    core.UntrackedConsent{Kind: core.ConsentNone},
		AbortOperations:     core.OperationConsent{Kind: core.ConsentNone},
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

func TestDestroyAcceptsARetiredHarnessSessionButRefusesAnUnknownID(t *testing.T) {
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
