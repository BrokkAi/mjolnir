// Port of the prompt and interrupt tests of mj-server/src/server/api/tests.rs.
//
// A Rust `#[tokio::test(start_paused = true)]` test runs here in a
// testing/synctest bubble: the clock is fake and advances only while every
// goroutine of the bubble is blocked, which is what tokio's paused clock does.
// The server, its backend and every channel the test uses are made inside the
// bubble.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// promptHeaders are the headers of a JSON request with the API token.
func promptHeaders() map[string]string {
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range apiBearer {
		headers[name] = value
	}
	return headers
}

// promptBlock is the one text block a plain prompt submits.
func promptBlock(text string) []acpschema.ContentBlock {
	return []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}
}

// promptResponseWithin is Rust's `timeout(d, response).await`: the response of
// a request started with startViewerRequest, failing the test with what when it
// does not come in time.
func promptResponseWithin(t *testing.T, done <-chan *httptest.ResponseRecorder, timeout time.Duration, what string) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case response := <-done:
		return response
	case <-time.After(timeout):
		t.Fatal(what)
	}
	panic("unreachable")
}

// withARunningSubagent is `with_a_running_subagent`: a snapshot whose session-1
// has one running sub-agent, child-1, and nothing to publish.
func withARunningSubagent(snapshot *ViewerSnapshot) {
	first := firstSession(snapshot)
	child := *first
	child.ID = "child-1"
	child.State = "running"
	child.SubagentSessionIDs = nil
	first.SubagentSessionIDs = []string{"child-1"}
	first.PublicationState = nil
	snapshot.Sessions.Push(child)
}

func TestAPromptWaitingOnATransitionKeepsTheExistingReadinessDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &FakeBackend{}
		app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
			lifecycleOwnsSession(ViewerOperationKindMove, core.SessionStateRunning)(snapshot)
			// A transition can be published before the operation is registered.
			firstSession(snapshot).Operation = nil
		})
		response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
			promptHeaders(), `{"text":"keep this input"}`)
		select {
		case <-response:
			t.Fatal("the prompt answered before the readiness deadline")
		case <-time.After(59 * time.Second):
		}
		var answered bool
		select {
		case recorded := <-response:
			answered = true
			if recorded.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409: %s", recorded.Code, recorded.Body.String())
			}
			if !strings.Contains(recorded.Body.String(), "60 seconds") {
				t.Fatalf("body = %s", recorded.Body.String())
			}
		case <-time.After(2 * time.Second):
		}
		if !answered {
			t.Fatal("the existing readiness deadline still bounds the request")
		}
		if got := backend.prompts.Len(); got != 0 {
			t.Fatalf("%d prompts submitted", got)
		}
	})
}

// Hard-won: #1468: HTTP prompts were refused while lifecycle work owned the session.
func TestPromptsAndUserMessagesWaitForLifecycleWorkToFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cases := []struct {
			kind  ViewerOperationKind
			state core.SessionState
		}{
			{ViewerOperationKindMove, core.SessionStateRunning},
			{ViewerOperationKindResume, core.SessionStateStopped},
			{ViewerOperationKindCreate, core.SessionStateProvisioning},
			{ViewerOperationKindCheckpoint, core.SessionStateCheckpointing},
		}
		for _, testCase := range cases {
			kind, state := testCase.kind, testCase.state
			for _, endpoint := range []string{"prompt", "message"} {
				view := liveView(t, "flash", []string{"high"})
				backend := &FakeBackend{liveView: &view}
				app, server := apiApp(t, backend, lifecycleOwnsSession(kind, state))
				identity := "command_id"
				if endpoint != "prompt" {
					identity = "request_id"
				}
				response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/"+endpoint,
					promptHeaders(), `{"text":"keep this input","`+identity+`":"lifecycle-prompt"}`)
				stillWaiting := func() {
					t.Helper()
					select {
					case <-response:
						t.Fatalf("%s must wait for %v even when its record says %v", endpoint, kind, state)
					case <-time.After(time.Second):
					}
				}
				stillWaiting()
				if got := backend.submissions.Len(); got != 0 {
					t.Fatalf("%d submissions", got)
				}

				// Restoring a session can leave it temporarily stopped or failed.
				// The operation still owns the result until it finishes.
				server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
					session := firstSession(snapshot)
					session.State = "error"
					session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
					session.HasError = true
				})
				stillWaiting()

				// The operation can finish before the worker's first report.
				server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
					session := firstSession(snapshot)
					session.Operation = nil
					session.Transitioning = false
					session.State = "running"
					session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
					session.HasError = false
				})
				stillWaiting()
				server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
					firstSession(snapshot).Capabilities.Prompt = true
				})
				answered := <-response
				if answered.Code != http.StatusAccepted {
					t.Fatalf("status = %d, want 202: %s", answered.Code, answered.Body.String())
				}
				if got := jsonBody(t, answered)["turn_id"]; got != float64(1) {
					t.Fatalf("turn_id = %v, want 1", got)
				}
				want := []fakeSubmission{{
					CommandID: "lifecycle-prompt",
					Command:   core.RelayCommandPrompt{Prompt: promptBlock("keep this input")},
				}}
				if got := backend.submissions.All(); !reflect.DeepEqual(got, want) {
					t.Fatalf("submissions = %+v, want %+v", got, want)
				}
			}
		}
	})
}

// Hard-won: 403d7eaa31: a prompt sent right after Resume finished, before the
// daemon's relay first read the worker, was refused as "cannot take a prompt
// right now".
func TestAPromptWaitsForTheRelayToReadAResumedWorker(t *testing.T) {
	relay := func(state RelayState) func(*ViewerSnapshot) {
		return func(snapshot *ViewerSnapshot) { firstSession(snapshot).RelayState = &state }
	}
	cases := []struct {
		name string
		// arrival is the relay state the prompt arrives at; then are the
		// states published while it waits.
		arrival RelayState
		then    []RelayState
		// answer is when the prompt is answered: 0 is at once.
		answer time.Duration
		status int
		body   []string
	}{
		// The relay retries a worker it could not reach yet, so the prompt
		// waits through the failure and reaches the worker once it reports.
		{"recovers", RelayStateConnecting, []RelayState{RelayStateUnreachable, RelayStateConnected}, 0, http.StatusAccepted, nil},
		{"stays unreachable", RelayStateUnreachable, nil, promptReadinessWait, http.StatusConflict,
			[]string{"did not report within 60 seconds", "relay state unreachable", "mj sessions --session session-1"}},
		// No retry repairs a missing target, so the prompt is refused when
		// the relay reports it.
		{"target goes missing", RelayStateConnecting, []RelayState{RelayStateTargetMissing}, 0, http.StatusConflict,
			[]string{"relay state target_missing", "mj sessions --session session-1"}},
		{"target is missing", RelayStateTargetMissing, nil, 0, http.StatusConflict,
			[]string{"relay state target_missing", "mj sessions --session session-1"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				view := liveView(t, "flash", []string{"high"})
				backend := &FakeBackend{liveView: &view}
				app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
					session := firstSession(snapshot)
					session.State = core.SessionStateRunning.AsStr()
					session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
					session.Operation = nil
					session.Transitioning = false
					session.HasError = false
					session.Capabilities.Prompt = false
					relay(testCase.arrival)(snapshot)
				})
				started := time.Now()
				response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
					promptHeaders(), `{"text":"keep this input","command_id":"resumed-prompt"}`)
				for _, state := range testCase.then {
					synctest.Wait()
					select {
					case answered := <-response:
						t.Fatalf("the prompt answered while the relay was retrying: %d %s", answered.Code, answered.Body.String())
					default:
					}
					server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
						relay(state)(snapshot)
						firstSession(snapshot).Capabilities.Prompt = state == RelayStateConnected
					})
				}
				answered := <-response
				if waited := time.Since(started); waited != testCase.answer {
					t.Fatalf("answered after %v, want %v", waited, testCase.answer)
				}
				if answered.Code != testCase.status {
					t.Fatalf("status = %d, want %d: %s", answered.Code, testCase.status, answered.Body.String())
				}
				for _, want := range testCase.body {
					if !strings.Contains(answered.Body.String(), want) {
						t.Fatalf("%q is missing from %s", want, answered.Body.String())
					}
				}
				want := []fakeSubmission{}
				if testCase.status == http.StatusAccepted {
					want = append(want, fakeSubmission{
						CommandID: "resumed-prompt",
						Command:   core.RelayCommandPrompt{Prompt: promptBlock("keep this input")},
					})
				}
				if got := backend.submissions.All(); len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
					t.Fatalf("submissions = %+v, want %+v", got, want)
				}
			})
		})
	}
}

func TestPublicPromptReturnsTheWorkerQueueRefusalAsConflict(t *testing.T) {
	message := "The session queue is full. Wait for queued prompts to run or remove queued input, then try again."
	refusal := core.RefusalPrecondition(message)
	backend := &FakeBackend{promptRefusal: &refusal}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.Prompt = true
	})
	response := postJSON(app, "/api/v1/sessions/session-1/prompt", apiBearer, `{"text":"do the work"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["error"]; got != message {
		t.Fatalf("error = %v, want %q", got, message)
	}
}

func TestAPromptWaitingForLifecycleWorkReportsItsTerminalResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped, failed := core.SessionStateStopped, core.SessionStateError
		cases := []struct {
			kind           ViewerOperationKind
			finalState     *core.SessionState
			expectedStatus int
		}{
			{ViewerOperationKindSuspend, &stopped, http.StatusConflict},
			{ViewerOperationKindResume, &failed, http.StatusConflict},
			{ViewerOperationKindDestroy, nil, http.StatusNotFound},
		}
		for _, testCase := range cases {
			backend := &FakeBackend{}
			app, server := apiApp(t, backend, lifecycleOwnsSession(testCase.kind, core.SessionStateRunning))
			response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
				promptHeaders(), `{"text":"keep this input"}`)
			select {
			case <-response:
				t.Fatalf("the prompt answered while %v owned the session", testCase.kind)
			case <-time.After(time.Second):
			}
			server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
				if testCase.finalState != nil {
					state := *testCase.finalState
					session := firstSession(snapshot)
					session.Operation = nil
					session.Transitioning = false
					session.State = state.AsStr()
					session.Lifecycle = sessionruntime.ViewerLifecycleCategoryOf(state)
					session.HasError = state == core.SessionStateError
				} else {
					snapshot.Sessions = ViewerSessions{}
				}
			})
			if answered := <-response; answered.Code != testCase.expectedStatus {
				t.Fatalf("%v: status = %d, want %d: %s", testCase.kind, answered.Code, testCase.expectedStatus, answered.Body.String())
			}
			if got := backend.prompts.Len(); got != 0 {
				t.Fatalf("%d prompts submitted", got)
			}
		}
	})
}

// Hard-won: a583fa10: new sessions returned prompt conflicts until their worker attached.
func TestAPromptToASessionStillStartingIsTakenOnceItsWorkerAttaches(t *testing.T) {
	// F-4: a new session refused prompts with 409 for the twenty seconds its
	// worker took to attach, so every caller needed its own retry loop.
	synctest.Test(t, func(t *testing.T) {
		backend := &FakeBackend{promptOrdinal: 3}
		app, server := apiApp(t, backend, waitingForItsWorker)
		pendingPrompt := spawnRequest(func() *httptest.ResponseRecorder {
			return postJSON(app, "/api/v1/sessions/session-1/prompt", apiBearer, `{"text":"first words"}`)
		})
		// The prompt is held, waiting for the session to change.
		synctest.Wait()
		// The handshake marks the record running a moment before the worker's
		// first report makes the session promptable.
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).State = "running" })
		synctest.Wait()
		if pendingPrompt.Finished() || backend.prompts.Len() != 0 {
			t.Fatal("nothing is submitted or refused before the worker attaches")
		}

		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).Capabilities.Prompt = true })
		response := pendingPrompt.Await(t)

		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
		}
		if got := jsonBody(t, response)["turn_id"]; got != float64(3) {
			t.Fatalf("turn_id = %v, want 3", got)
		}
	})
}

func TestPublicInterruptSubmitsOnlyWhenTheSessionOffersIt(t *testing.T) {
	// The daemon can publish an interrupt for queued recovery with no active prompt.
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.InterruptTurn = true
	})
	interrupt := func() *httptest.ResponseRecorder {
		return request(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
	}
	response := spawnRequest(interrupt)
	action := receiveAction(t, server.actions)
	if want := (ControllerActionInterruptTurn{SessionID: "session-1"}); !reflect.DeepEqual(action.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v, want %#v", action.Action, want)
	}
	action.Reply.Send(AcceptedOutcome())
	if got := response.Await(t).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}

	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.InterruptTurn = false
	})
	if got := interrupt().Code; got != http.StatusConflict {
		t.Fatalf("status = %d, want 409", got)
	}
	if !noAction(server.actions) {
		t.Fatal("a refused interrupt reached the controller")
	}
}

// Hard-won: 5dafd135: a withdrawn startup prompt was still submitted after the worker attached.
// Hard-won: 09f2862aa: an interrupt during a ready session's history write could not withdraw its prompt
func TestAnInterruptDuringTheHistoryWriteWithdrawsAReadySessionsPrompt(t *testing.T) {
	gate := newRecordGate()
	backend := &FakeBackend{promptOrdinal: 3, recordGate: gate}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.Prompt = true
		firstSession(snapshot).Capabilities.InterruptTurn = false
	})
	prompt := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
		promptHeaders(), `{"text":"stop me"}`)
	select {
	case <-gate.Started:
	case <-time.After(5 * time.Second):
		t.Fatal("the history write began")
	}

	interrupted := promptResponseWithin(t,
		startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, ""),
		5*time.Second, "the interrupt found the prompt to withdraw")
	if interrupted.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", interrupted.Code, interrupted.Body.String())
	}
	notifyOne(gate.Release)

	response := promptResponseWithin(t, prompt, 5*time.Second, "the withdrawn prompt answers")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	if got := backend.prompts.Len(); got != 0 {
		t.Fatalf("a withdrawn prompt is never submitted, but %d were", got)
	}
}

func TestAnInterruptOnEitherListenerWithdrawsTheOtherListenersPrompt(t *testing.T) {
	gate := newRecordGate()
	backend := &FakeBackend{recordGate: gate}
	server := apiOptionsWithClientState(t, backend, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.Prompt = true
		firstSession(snapshot).Capabilities.InterruptTurn = false
	}, absentPreferencesPath(t), nil)
	loopback := serve(server.options)
	phone := serve(server.options)
	for _, pair := range [][2]http.Handler{{loopback, phone}, {phone, loopback}} {
		sender, interrupter := pair[0], pair[1]
		prompt := startViewerRequest(sender, http.MethodPost, "/api/v1/sessions/session-1/prompt",
			promptHeaders(), `{"text":"stop me"}`)
		select {
		case <-gate.Started:
		case result := <-prompt:
			t.Fatalf("prompt finished before it was held: %d %s", result.Code, result.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("the history write did not begin")
		}
		interrupt := request(interrupter, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
		if interrupt.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", interrupt.Code, interrupt.Body.String())
		}
		notifyOne(gate.Release)
		if got := promptResponseWithin(t, prompt, 5*time.Second, "the withdrawn prompt answers").Code; got != http.StatusConflict {
			t.Fatalf("status = %d, want 409", got)
		}
	}
	if got := backend.prompts.Len(); got != 0 {
		t.Fatalf("%d prompts submitted", got)
	}
}

func TestAnInterruptWithdrawsAPromptHeldUntilItsSessionIsReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, lifecycleBusy := range []bool{false, true} {
			// R2-1: an ACP cancel sent while the prompt was held reached
			// interrupt-turn, which refused it because there was no turn yet. The
			// held prompt then became a turn that ran to completion.
			backend := &FakeBackend{promptOrdinal: 3}
			app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
				if lifecycleBusy {
					lifecycleOwnsSession(ViewerOperationKindMove, core.SessionStateRunning)(snapshot)
				} else {
					waitingForItsWorker(snapshot)
				}
			})
			held := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt",
				promptHeaders(), `{"text":"first words"}`)
			time.Sleep(50 * time.Millisecond)

			interrupted := request(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
			if interrupted.Code != http.StatusAccepted {
				t.Fatalf("interrupting a session withdraws the prompt it cannot take yet: status = %d: %s",
					interrupted.Code, interrupted.Body.String())
			}
			response := promptResponseWithin(t, held, 5*time.Second, "the held prompt answers once it is withdrawn")
			if response.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
			}
			body := mustMarshal(t, mustParse(t, response.Body.String()))
			if !strings.Contains(body, "interrupted") {
				t.Fatalf("the refusal says why: %s", body)
			}

			// The session coming up later must not revive the withdrawn prompt.
			server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).Capabilities.Prompt = true })
			time.Sleep(50 * time.Millisecond)
			if got := backend.prompts.Len(); got != 0 {
				t.Fatalf("%d prompts submitted", got)
			}
		}
	})
}

// Launch finding R5-8: a prompt to a session in the `error` state was
// refused with "this session cannot take a prompt right now", which reads
// as "try again". It now says the session failed, why, and the two ways
// out.
// Hard-won: 109d508d: failed sessions told prompt callers to try again without a remedy.
func TestAPromptToAFailedSessionSaysItFailedAndHowToGoOn(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.State = "error"
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
		session.HasError = true
		launchError := "worker bootstrap failed: operation cancelled"
		session.LaunchError = &launchError
		// A checkpoint from an earlier suspension is what makes resume a
		// way out (launch finding R6-1).
		session.HasCheckpoint = true
		session.ResumeSource = true
		session.Capabilities.Prompt = false
		session.Capabilities.Resume = true
		session.Capabilities.Destroy = true
	})
	response := postJSON(app, "/api/v1/sessions/session-1/prompt", apiBearer, `{"text":"are you there"}`)

	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	body := mustMarshal(t, mustParse(t, response.Body.String()))
	if strings.Contains(body, "right now") {
		t.Fatalf("%s", body)
	}
	for _, want := range []string{
		"this session failed",
		"worker bootstrap failed: operation cancelled",
		"mj resume --session session-1",
		"mj destroy --session session-1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q is missing from %s", want, body)
		}
	}
	if got := backend.prompts.Len(); got != 0 {
		t.Fatalf("%d prompts submitted", got)
	}
}

// Launch finding R6-1: a launch that failed before it saved a checkpoint was
// refused with advice to `mj resume` it, and that resume then failed in the
// background with "session has no checkpoint". The refusal names only what
// can work: destroying the session.
// Hard-won: 78245c3a: resume advice accepted a session with no checkpoint and then failed silently.
func TestAPromptToASessionThatFailedBeforeItsFirstCheckpointOffersOnlyDestroy(t *testing.T) {
	backend := &FakeBackend{}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		// The fixture record has no checkpoint, like a launch that failed
		// before its first one. The capabilities are what the phone
		// projection publishes for a failed session with no operation.
		session := firstSession(snapshot)
		session.State = "error"
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
		session.HasError = true
		launchError := "worker bootstrap failed: operation cancelled"
		session.LaunchError = &launchError
		session.Capabilities.Prompt = false
		session.Capabilities.Resume = true
		session.Capabilities.Destroy = true
	})
	response := postJSON(app, "/api/v1/sessions/session-1/prompt", apiBearer, `{"text":"are you there"}`)

	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	body := mustMarshal(t, mustParse(t, response.Body.String()))
	if strings.Contains(body, "mj resume") {
		t.Fatalf("%s", body)
	}
	for _, want := range []string{
		"before it saved a checkpoint",
		"mj destroy --session session-1",
		"worker bootstrap failed: operation cancelled",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q is missing from %s", want, body)
		}
	}
	if got := backend.prompts.Len(); got != 0 {
		t.Fatalf("%d prompts submitted", got)
	}
}

func TestRecoveryPromptIdentityIsForwardedToTheWorker(t *testing.T) {
	view := liveView(t, "flash", []string{"high"})
	backend := &FakeBackend{liveView: &view}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.Prompt = true
	})
	attempts := [][2]string{
		{"/clear", "clear-1"},
		{"/clear", "clear-1"},
		{"restart attempt", "restart-1"},
	}
	for _, attempt := range attempts {
		text, commandID := attempt[0], attempt[1]
		body, err := core.SerdeJSON(map[string]string{"text": text, "command_id": commandID})
		if err != nil {
			t.Fatal(err)
		}
		response := postJSON(app, "/api/v1/sessions/session-1/prompt", apiBearer, string(body))
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
		}
		if got := jsonBody(t, response)["turn_id"]; got != float64(1) {
			t.Fatalf("turn_id = %v, want 1", got)
		}
	}
	submissions := backend.submissions.All()
	var identities []string
	for _, submission := range submissions {
		identities = append(identities, submission.CommandID)
	}
	if want := []string{"clear-1", "clear-1", "restart-1"}; !reflect.DeepEqual(identities, want) {
		t.Fatalf("command ids = %v, want %v", identities, want)
	}
	for i, text := range []string{"/clear", "/clear", "restart attempt"} {
		command, ok := submissions[i].Command.(core.RelayCommandPrompt)
		if !ok || !reflect.DeepEqual(command.Prompt, promptBlock(text)) {
			t.Fatalf("submission %d = %#v, want a prompt of %q", i, submissions[i].Command, text)
		}
	}
}

func TestRecoveryQueueCancellationUsesTheAuthenticatedLiveWorker(t *testing.T) {
	view := liveView(t, "flash", []string{"high"})
	backend := &FakeBackend{liveView: &view}
	app, _ := apiApp(t, backend, nil)
	response := postJSON(app, "/api/v1/sessions/session-1/queued-prompts/clear", apiBearer,
		`{"command_id":"clear-old-queue"}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["turn_id"]; got != float64(1) {
		t.Fatalf("turn_id = %v, want 1", got)
	}
	submissions := backend.submissions.All()
	if len(submissions) == 0 {
		t.Fatal("nothing reached the live worker")
	}
	if submissions[0].CommandID != "clear-old-queue" {
		t.Fatalf("command id = %q", submissions[0].CommandID)
	}
	if _, ok := submissions[0].Command.(core.RelayCommandClearQueuedPrompts); !ok {
		t.Fatalf("command = %#v, want ClearQueuedPrompts", submissions[0].Command)
	}
}

func TestOldPromptRequestsRemainWireCompatibleAndRecoveryIdsRoundtrip(t *testing.T) {
	var old PromptRequest
	if err := core.SerdeDecodeStruct([]byte(`{"text":"hello"}`), &old, true); err != nil {
		t.Fatal(err)
	}
	if old.CommandID != nil {
		t.Fatalf("command_id = %q, want none", *old.CommandID)
	}
	encoded, err := core.SerdeJSON(old)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(encoded); got != `{"text":"hello"}` {
		t.Fatalf("encoded = %s", got)
	}
	var next PromptRequest
	if err := core.SerdeDecodeStruct([]byte(`{"text":"/clear","command_id":"restart-1"}`), &next, true); err != nil {
		t.Fatal(err)
	}
	if next.CommandID == nil || *next.CommandID != "restart-1" {
		t.Fatalf("command_id = %v, want restart-1", next.CommandID)
	}
}

// Hard-won: 8ba3d377e: the Web control lost the type and identity of a queued setting.
func TestPublishedApplyQueuedCrossesTheApiWithoutRetargetingOrChildActions(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		withARunningSubagent(snapshot)
		// A stale dashboard says idle; the worker must decide the exact command.
		if session, _ := snapshot.Sessions.Get("session-1"); session.Capabilities.InterruptTurn {
			panic("the fixture session offers an interrupt")
		}
	})
	command := core.RelayCommandApplyQueuedFor{ActivePromptID: "parent-turn", QueuedCommandID: "change-model"}
	body, err := core.SerdeJSON(command)
	if err != nil {
		t.Fatal(err)
	}
	response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/turn-control",
		promptHeaders(), string(body))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	published, ok := server.actions.Recv(ctx)
	if !ok {
		if ctx.Err() != nil {
			t.Fatal("published control reaches the controller")
		}
		answered := awaitResponse(t, response)
		t.Fatalf("control returned %d: %s", answered.Code, answered.Body.String())
	}
	want := ControllerActionTurnControl{SessionID: "session-1", Command: command}
	if !reflect.DeepEqual(published.Action, ControllerAction(want)) {
		t.Fatalf("action = %#v, want %#v", published.Action, want)
	}
	published.Reply.Send(AcceptedOutcome())
	if got := awaitResponse(t, response).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", got)
	}
	if !noAction(server.actions) {
		t.Fatal("a second action reached the controller")
	}
}

// A prompt to a parked session starts it, waits for its worker, and keeps it
// from being parked again until the prompt is submitted. An interrupt while the
// session starts withdraws the prompt, and a failed start submits nothing.
func TestAPromptToAParkedSessionIsSubmittedOnceItRuns(t *testing.T) {
	for _, outcome := range []string{"runs", "moves first", "interrupted", "fails"} {
		t.Run(outcome, func(t *testing.T) {
			woke, start, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
			view := liveView(t, "flash", []string{"high"})
			backend := &FakeBackend{liveView: &view, wakeInput: func(ctx context.Context, _ string) (func(), error) {
				close(woke)
				select {
				case <-start:
				case <-ctx.Done():
					close(released)
					return nil, ctx.Err()
				}
				if outcome == "fails" {
					close(released)
					return nil, core.RefusalPrecondition("its machine is off")
				}
				return func() { close(released) }, nil
			}}
			app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
				session := firstSession(snapshot)
				session.State = core.SessionStateParked.AsStr()
				session.Capabilities.Prompt = true
				if outcome == "moves first" {
					session.Operation = &ViewerOperation{ID: "move-1", SessionID: session.ID, Kind: ViewerOperationKindMove}
				}
			})
			wait := func(signal <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-signal:
				case <-time.After(5 * time.Second):
					t.Fatal(what)
				}
			}
			response := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/prompt", promptHeaders(), `{"text":"wake me","command_id":"wake-id"}`)
			if outcome == "moves first" {
				select {
				case <-woke:
					t.Fatal("the session was started while it was being moved")
				case <-time.After(50 * time.Millisecond):
				}
				server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).Operation = nil })
			}
			wait(woke, "the session was not started")
			want, submissions := http.StatusAccepted, 1
			switch outcome {
			case "runs", "moves first":
				close(start)
				select {
				case <-released:
					t.Fatal("the session could be parked again before the prompt was submitted")
				case <-time.After(50 * time.Millisecond):
				}
				if got := len(backend.submissions.All()); got != 0 {
					t.Fatalf("%d prompts were submitted to a parked session", got)
				}
				server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).State = core.SessionStateRunning.AsStr() })
			case "interrupted":
				interrupt := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
				if got := promptResponseWithin(t, interrupt, 5*time.Second, "the interrupt did not answer"); got.Code >= 300 {
					t.Fatalf("interrupt: %d %s", got.Code, got.Body.String())
				}
				want, submissions = http.StatusConflict, 0
			case "fails":
				close(start)
				want, submissions = http.StatusConflict, 0
			}
			result := promptResponseWithin(t, response, 5*time.Second, "the prompt did not answer")
			if result.Code != want {
				t.Fatalf("status %d: %s", result.Code, result.Body.String())
			}
			wait(released, "the hold on the session was not released")
			if got := backend.submissions.All(); len(got) != submissions {
				t.Fatalf("submissions = %#v", got)
			}
		})
	}
}
