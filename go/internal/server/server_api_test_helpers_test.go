// Port of the small fixtures of mj-server/src/server/api/tests.rs that many
// of its tests share (error_event, input_request, permission_request,
// waiting_for_its_worker, lifecycle_owns_session) and the checks of the
// streaming and JSON responses the Go tests make.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// errorEvent is `error_event`: a session fault recorded for session-1.
func errorEvent(seq uint64) core.ApiEvent {
	return core.ApiEvent{
		Seq:          seq,
		SessionID:    "session-1",
		RecordedAtMs: 10,
		Event: core.ApiEventDataSessionFault{
			Reason:  core.OutcomeReasonStartupFailed,
			Message: "test failure",
		},
	}
}

// inputRequest is `input_request`: a form asking for a name.
func inputRequest(t testing.TB) core.ElicitationRequest {
	t.Helper()
	request, err := core.ElicitationRequestFromACPParams("question-1", json.RawMessage(`{
		"sessionId": "session-1", "mode": "form", "message": "Choose a name", "requestedSchema": {
			"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// permissionRequest is `permission_request`: inputRequest as a tool
// permission form that carries its call ID.
func permissionRequest(t testing.TB) core.ElicitationRequest {
	t.Helper()
	request := inputRequest(t)
	callID := "call-1"
	request.ToolPermission = &core.ToolPermissionForm{Skip: true, ToolCallID: &callID}
	return request
}

// waitingForItsWorker is `waiting_for_its_worker`: a session that has been
// provisioned and whose worker has not attached yet, which is what every
// session is for the seconds after it is created.
func waitingForItsWorker(snapshot *ViewerSnapshot) {
	session := firstSession(snapshot)
	session.State = "disconnected"
	session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
	session.HasError = false
	session.Capabilities.Prompt = false
}

// lifecycleOwnsSession is `lifecycle_owns_session`: an adjustment of the
// snapshot that makes a lifecycle operation of this kind hold the session in
// this state.
func lifecycleOwnsSession(kind ViewerOperationKind, state core.SessionState) func(*ViewerSnapshot) {
	return func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.State = state.AsStr()
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryOf(state)
		session.HasError = false
		session.Transitioning = kind.TransitionKind() != nil
		session.Capabilities.Prompt = false
		session.Operation = &ViewerOperation{
			ID:          "lifecycle-1",
			SessionID:   session.ID,
			Kind:        kind,
			Cancellable: true,
		}
	}
}

// startBody is `start_body`: a start request body naming the sample profile,
// target and bundle, with extra members (starting with a comma) after them.
func startBody(extra string) string {
	return `{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"` + extra + `}`
}

// candidateOffering is `model_candidate`: a Codex profile offering model with
// the effort `high`, and remainingPercent of its weekly allowance left.
func candidateOffering(profileID string, remainingPercent uint8, model string) accounts.SubagentCandidate {
	return candidateOfferingWithEfforts(profileID, remainingPercent, model, []string{"high"})
}

// candidateOfferingForHarness is `model_candidate_for_harness`.
func candidateOfferingForHarness(profileID string, remainingPercent uint8, model string, harness core.HarnessKind) accounts.SubagentCandidate {
	candidate := candidateOffering(profileID, remainingPercent, model)
	candidate.Harness = harness
	return candidate
}

// candidateOfferingWithEfforts is `model_candidate_with_efforts`.
func candidateOfferingWithEfforts(profileID string, remainingPercent uint8, model string, efforts []string) accounts.SubagentCandidate {
	choices := make([]core.SessionConfigChoice, len(efforts))
	for i, effort := range efforts {
		choices[i] = core.SessionConfigChoice{Value: effort, Name: effort}
	}
	return accounts.SubagentCandidate{
		ProfileID:         profileID,
		Harness:           core.HarnessKindCodex,
		MayConsumeCredits: false,
		Choices: core.ProfileConfig{
			Model:      &model,
			Models:     []core.SessionConfigChoice{{Value: model, Name: model}},
			Efforts:    choices,
			ObservedAt: 1,
		},
		Quota: accounts.CandidateQuota{
			Kind:                    accounts.CandidateQuotaSubscription,
			RefreshedAtEpochSeconds: 0,
			Windows:                 []wiretypes.QuotaWindow{{Label: "Week", RemainingPercent: &remainingPercent}},
		},
	}
}

// saveGlobalDefault is `save_global_default`: a fast-start default saved the
// way `mj go --global-default` does.
func saveGlobalDefault(t testing.TB, path, profileID, targetID string) {
	t.Helper()
	err := core.GoPreferencesSaveRecipe(path, "/private/project", core.GoRecipe{
		ProfileID: profileID,
		TargetID:  targetID,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
}

// decodeJSON reads text as a JSON value (`serde_json::Value`).
func decodeJSON(t testing.TB, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%q is not JSON: %v", text, err)
	}
	return value
}

// requireJSONEqual fails unless the two JSON texts are the same value.
func requireJSONEqual(t testing.TB, got, want string) {
	t.Helper()
	if !reflect.DeepEqual(decodeJSON(t, got), decodeJSON(t, want)) {
		t.Fatalf("JSON differs:\n got %s\nwant %s", got, want)
	}
}

// streamedResponse is a response whose body is read as it is written, which a
// recorded response cannot give for a stream that never ends: each Write the
// handler makes is one frame (`body.frame()`). The handler stops when the
// client goes away (close) or the stream ends on its own.
type streamedResponse struct {
	status  int
	header  http.Header
	frames  chan []byte
	started chan struct{}
	done    chan struct{}
	cancel  context.CancelFunc
	// aborted is set when the handler aborted the response
	// (http.ErrAbortHandler): the connection is cut, which a client sees as
	// an error in the body (Rust: the body stream yields an error).
	aborted atomic.Bool
}

type streamWriter struct {
	response *streamedResponse
	ctx      context.Context
	once     sync.Once
}

func (w *streamWriter) Header() http.Header { return w.response.header }

func (w *streamWriter) WriteHeader(status int) {
	w.once.Do(func() {
		w.response.status = status
		close(w.response.started)
	})
}

// Write hands the frame to the reader and waits until it has been taken, so an
// unread stream holds its handler where a slow client would.
func (w *streamWriter) Write(frame []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	select {
	case w.response.frames <- append([]byte(nil), frame...):
		return len(frame), nil
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	}
}

func (w *streamWriter) Flush() {}

// openStream makes a GET request and answers once the response has started.
func openStream(t testing.TB, handler http.Handler, target string, headers map[string]string) *streamedResponse {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	response := &streamedResponse{
		header:  http.Header{},
		frames:  make(chan []byte),
		started: make(chan struct{}),
		done:    make(chan struct{}),
		cancel:  cancel,
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		httpRequest.Header.Set(name, value)
	}
	writer := &streamWriter{response: response, ctx: ctx}
	go func() {
		defer close(response.done)
		defer close(response.frames)
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered != http.ErrAbortHandler {
					panic(recovered)
				}
				response.aborted.Store(true)
			}
		}()
		handler.ServeHTTP(writer, httpRequest)
		writer.WriteHeader(http.StatusOK)
	}()
	select {
	case <-response.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the response did not start")
	}
	t.Cleanup(response.close)
	return response
}

// close is the client going away.
func (r *streamedResponse) close() {
	r.cancel()
	<-r.done
}

// next is the next frame, failing the test when none comes within two
// seconds (`timeout(Duration::from_secs(2), body.frame())`).
func (r *streamedResponse) next(t testing.TB) string {
	t.Helper()
	select {
	case frame, ok := <-r.frames:
		if !ok {
			t.Fatal("the stream ended")
		}
		return string(frame)
	case <-time.After(2 * time.Second):
		t.Fatal("no frame within two seconds")
	}
	return ""
}

// rest collects every remaining frame until the stream ends, failing the test
// when it does not end within two seconds (`timeout(.., body.collect())`).
func (r *streamedResponse) rest(t testing.TB) string {
	t.Helper()
	var collected []byte
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-r.frames:
			if !ok {
				return string(collected)
			}
			collected = append(collected, frame...)
		case <-deadline:
			t.Fatal("the stream did not end within two seconds")
		}
	}
}
