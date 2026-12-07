// Port of the wait tests of mj-server/src/server/api/tests.rs, part 1 (the
// finish_wait, wait_for_*, handoff and wait-policy tests up to
// a_launch_failure_for_another_session_is_not_this_session_s) and of the
// fixtures they share (completed, idle, live_observation, worker_state,
// assessment_of, summarizing_backend, projection_with).
//
// A Rust `#[tokio::test(start_paused = true)]` test runs here in a
// testing/synctest bubble (see server_api_prompts_test.go); the others run on
// the real clock, as in Rust.

package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// waitPath is the wait route of session-1.
const waitPath = "/api/v1/sessions/session-1/wait"

// waitBodyMember is serde_json's `value[key]`: the member of an object, and
// `Null` (nil) for anything else.
func waitBodyMember(value any, key string) any {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return object[key]
}

// resolveWaitOf is `resolve_wait(&observation, &request)` for a test that
// never reads the observation again.
func resolveWaitOf(observation sessionruntime.WaitObservation, request sessionruntime.WaitRequest) *sessionruntime.WaitDecision {
	return sessionruntime.ResolveWait(&observation, &request)
}

// completed is `completed`: the outcome of a prompt accepted at
// acceptedOrdinal that ended with stopReason.
func completed(acceptedOrdinal uint64, stopReason string) core.MaterializedTurnOutcome {
	return core.MaterializedTurnOutcome{
		WorkFacts:         nil,
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		CommandID:         fmt.Sprintf("prompt-%d", acceptedOrdinal),
		AcceptedOrdinal:   ptr(acceptedOrdinal),
		TurnStartPosition: ptr(acceptedOrdinal + 1),
		CompletedOrdinal:  acceptedOrdinal + 2,
		CompletedAtMs:     500,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: stopReason},
	}
}

// idle is `idle`: a live, idle session whose latest turn ended as outcome
// says.
func idle(outcome *core.MaterializedTurnOutcome) sessionruntime.WaitObservation {
	observation := sessionruntime.DefaultWaitObservation()
	observation.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategoryLive)
	observation.Execution = core.MaterializedExecutionStateIdle{}
	if outcome != nil {
		copied := *outcome
		observation.LastTurnOutcome = &copied
	}
	return observation
}

// liveObservation is `live_observation`: what a wait decides from while the
// daemon holds a live, connected view of the worker: the projection and the
// operational state the worker published, read through the same
// buildObservation the wait loop uses.
func liveObservation(t testing.TB, materialized core.MaterializedSession, operational core.RelayOperationalState) sessionruntime.WaitObservation {
	t.Helper()
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Capabilities.Prompt = true
	live := client.ManagedSessionView{
		Connected:            true,
		ConnectionGeneration: 1,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
	}
	return buildObservation(&snapshot, &session, &live, nil, nil)
}

// workerState is `worker_state`: the operational state a worker publishes,
// reporting activity.
func workerState(t testing.TB, activity core.ActivityState) core.RelayOperationalState {
	t.Helper()
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	operational := relay.OperationalState()
	operational.Activity = activity
	return operational
}

// assessmentOf is `assessment_of`: the worker's assessment record for turn.
func assessmentOf(turn *core.MaterializedTurnOutcome, status core.Status, action *core.AssessmentAction) core.TurnAssessment {
	assessment := core.TurnAssessmentPending(
		turn.CommandID,
		turn.CompletedOrdinal,
		turn.CompletedAtMs,
		core.CompletionEvidenceBounded("end_turn", nil),
	)
	assessment.Status = status
	assessment.Action = action
	return assessment
}

// summarizingBackend is `summarizing_backend`: a backend that can read back a
// finished turn's summary.
func summarizingBackend() SubagentBackend {
	return &FakeBackend{summary: &core.TurnSummary{
		TurnNumber:      1,
		TurnStartedAtMs: 100,
		LastChangedAtMs: 900,
		FinalMessage:    ptr("Done."),
		ToolCalls:       0,
	}}
}

// projectionWith is `projection_with`: an empty projection whose latest turn
// ended as outcome says.
func projectionWith(outcome core.MaterializedTurnOutcome) core.MaterializedSession {
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.LastTurnOutcome = &outcome
	return materialized
}

// Hard-won: b9a90454: prompt --wait reported running from a stale session view.
func TestAFinishedWaitDoesNotReportTheSessionStillRunning(t *testing.T) {
	// F-12: `prompt --wait --json` answered with `chat_phase: running` because
	// the published view had not caught up with the live actor yet.
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.ChatPhase = ViewerChatPhaseRunning
	observation := sessionruntime.DefaultWaitObservation()
	observation.Execution = core.MaterializedExecutionStateIdle{}
	var backend SubagentBackend = &FakeBackend{}

	response, err := finishWait(
		context.Background(),
		backend,
		"session-1",
		&session,
		observation,
		sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Session.ChatPhase != ViewerChatPhaseIdle {
		t.Fatalf("chat phase = %q, want idle", response.Session.ChatPhase)
	}
}

func TestWaitUsesFreshWorkerIdleStateAndRetainsOtherSubtreeWork(t *testing.T) {
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
	session.IsIdle = false
	session.Verdict.Idle = false
	session.Verdict.Working = true
	var backend SubagentBackend = &FakeBackend{}

	for _, c := range []struct {
		workingDescendants int
		reviewWorking      bool
		reviewStatus       *string
		subtreeIdle        bool
	}{
		{0, false, nil, true},
		{1, false, nil, false},
		{0, true, ptr("Reviewing"), false},
		{0, false, ptr("Waiting for input"), true},
	} {
		session.Verdict.WorkingDescendants = c.workingDescendants
		session.Verdict.ReviewWorking = c.reviewWorking
		session.TurnReview = nil
		if c.reviewStatus != nil {
			session.TurnReview = &ViewerTurnReview{
				ChildSessionID: nil,
				Status:         *c.reviewStatus,
				Roles:          []ViewerReviewRole{},
				Verdict:        nil,
			}
		}
		observation := sessionruntime.DefaultWaitObservation()
		observation.Activity = core.ActivityState{Kind: core.ActivityStateIdle}
		observation.Execution = core.MaterializedExecutionStateIdle{}
		response, err := finishWait(
			context.Background(),
			backend,
			"session-1",
			&session,
			observation,
			sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}

		if !response.Session.IsIdle {
			t.Fatalf("the session is not idle: %+v", c)
		}
		if response.Session.SubtreeIdle != c.subtreeIdle {
			t.Fatalf("subtree_idle = %v, want %v: %+v", response.Session.SubtreeIdle, c.subtreeIdle, c)
		}
		if response.Session.WorkingSubagents != c.workingDescendants {
			t.Fatalf("working_subagents = %d, want %d: %+v", response.Session.WorkingSubagents, c.workingDescendants, c)
		}
	}
}

func TestSessionWaitSettlesWhileASubagentIsWorking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
			session.Capabilities.Prompt = true
			session.IsIdle = false
			session.Verdict.Working = true
			session.Verdict.WorkingDescendants = 1
		})

		response := postJSON(app, waitPath, apiBearer, `{"timeout_secs":1}`)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		body := jsonBody(t, response)
		if body["outcome"] != "finished" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		session := waitBodyMember(body, "session")
		if waitBodyMember(session, "is_idle") != true {
			t.Fatalf("is_idle = %v", waitBodyMember(session, "is_idle"))
		}
		if waitBodyMember(session, "subtree_idle") != false {
			t.Fatalf("subtree_idle = %v", waitBodyMember(session, "subtree_idle"))
		}
		if waitBodyMember(session, "working_subagents") != float64(1) {
			t.Fatalf("working_subagents = %v", waitBodyMember(session, "working_subagents"))
		}
	})
}

func TestWaitReportsBackgroundKnowledgeWithoutClaimingCheckpointReadiness(t *testing.T) {
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	materialized := core.MaterializedSessionEmpty("session-1")
	live := client.ManagedSessionView{
		Connected:            true,
		ConnectionGeneration: 1,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(relay.OperationalState()),
		},
	}
	snapshot := sampleSnapshot()
	// The runtime snapshot publishes this for an attached, idle session.
	session := *firstSession(&snapshot)
	session.Capabilities.Prompt = true
	var backend SubagentBackend = &FakeBackend{}
	for _, known := range []*bool{nil, ptr(false), ptr(true)} {
		live.Snapshot.Operational.Mut().BackgroundWorkKnown = known
		observation := buildObservation(&snapshot, &session, &live, nil, nil)
		decision := sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{})
		if decision == nil {
			t.Fatal("the idle session's wait did not end")
		}
		response, err := finishWait(context.Background(), backend, session.ID, &session, observation, *decision, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := response.Session.BackgroundWork.Known; !reflect.DeepEqual(got, known) {
			t.Fatalf("background_work.known = %v, want %v", got, known)
		}
	}
	operational := live.Snapshot.Operational.Mut()
	operational.BackgroundCommands = append(operational.BackgroundCommands, core.BackgroundCommand{
		ID:          "task-1",
		StartedAtMs: 1,
		Command:     "background agent",
		CanStop:     false,
	})
	observation := buildObservation(&snapshot, &session, &live, nil, nil)
	if got := observation.BackgroundWork.Tasks[0].ID; got != "task-1" {
		t.Fatalf("first task = %q, want task-1", got)
	}
	live.Connected = false
	if work := buildObservation(&snapshot, &session, &live, nil, nil).BackgroundWork; work != nil {
		t.Fatalf("a disconnected view reports background work: %+v", work)
	}
}

func TestClosingSupersedesAFailedInitialConfiguration(t *testing.T) {
	observation := sessionruntime.DefaultWaitObservation()
	observation.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspending)
	observation.StartStatus = sessionruntime.StartStatusFailed{Message: "bad model"}
	decision := resolveWaitOf(observation, sessionruntime.WaitRequest{})
	if decision == nil {
		t.Fatal("a closing session's wait did not end")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeStopped {
		t.Fatalf("outcome = %q, want stopped", decision.Outcome)
	}
}

// A wait for turn N ends when turn N or a later one has ended, and answers
// about the latest one, since only its outcome is kept. The answer says which
// turn it describes and which one was asked about (RVA-2).
func TestWaitForAnEarlierTurnNamesTheLaterTurnItAnswersAbout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &FakeBackend{
			turnStates: []*TurnState{{
				LastCommandResult: nil,
				QueuedCommandIDs:  nil,
				Execution:         core.MaterializedExecutionStateIdle{},
				ActiveTurn:        nil,
				LastTurnOutcome: &core.MaterializedTurnOutcome{
					WorkFacts:         nil,
					AnsweredThrough:   nil,
					Diagnostic:        nil,
					Usage:             nil,
					CommandID:         "prompt-2",
					AcceptedOrdinal:   ptr(uint64(8)),
					TurnStartPosition: ptr(uint64(9)),
					CompletedOrdinal:  12,
					CompletedAtMs:     900,
					Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
				},
			}},
			summary: &core.TurnSummary{
				TurnNumber:      2,
				TurnStartedAtMs: 100,
				LastChangedAtMs: 900,
				FinalMessage:    ptr("the later reply"),
				ToolCalls:       0,
			},
		}
		app, _ := apiApp(t, backend, nil)

		response := postJSON(app, waitPath, apiBearer, `{"turn_id":5}`)
		body := jsonBody(t, response)
		if body["outcome"] != "finished" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if body["turn_id"] != float64(8) {
			t.Fatalf("turn_id = %v", body["turn_id"])
		}
		if body["requested_turn_id"] != float64(5) {
			t.Fatalf("requested_turn_id = %v", body["requested_turn_id"])
		}
		if body["final_message"] != "the later reply" {
			t.Fatalf("final_message = %v", body["final_message"])
		}
	})
}

func TestWaitPreservesQuotaDiagnosticWithoutSchedulingRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		diagnostic := core.TurnDiagnosticFromProvider(mustParse(t, `{
			"code":"provider.auth_error", "message":"Five-hour usage limit exceeded; resets at 23:00 UTC.",
			"details":{"statusCode":403,"resetAt":"23:00 UTC"}
		}`))
		if diagnostic == nil {
			t.Fatal("the provider error carries a message")
		}
		turn := completed(5, "QuotaLimit")
		turn.Diagnostic = diagnostic
		turn.AnsweredThrough = ptr(uint64(9))
		backend := &FakeBackend{
			turnStates: []*TurnState{{
				LastCommandResult: nil,
				QueuedCommandIDs:  nil,
				Execution:         core.MaterializedExecutionStateIdle{},
				ActiveTurn:        nil,
				LastTurnOutcome:   &turn,
			}},
			summary: &core.TurnSummary{
				TurnNumber:      1,
				TurnStartedAtMs: 100,
				LastChangedAtMs: 500,
				FinalMessage:    nil,
				ToolCalls:       0,
			},
		}
		app, _ := apiApp(t, backend, nil)
		response := postJSON(app, waitPath, apiBearer, `{"turn_id":5}`)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		body := jsonBody(t, response)
		if body["outcome"] != "quota_limit" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if body["message"] != diagnostic.Message {
			t.Fatalf("message = %v, want %q", body["message"], diagnostic.Message)
		}
		if got := waitBodyMember(body["diagnostic"], "http_status"); got != float64(403) {
			t.Fatalf("diagnostic.http_status = %v", got)
		}
		if got := waitBodyMember(body["diagnostic"], "reset_at"); got != "23:00 UTC" {
			t.Fatalf("diagnostic.reset_at = %v", got)
		}
		session := waitBodyMember(body, "session")
		if got := waitBodyMember(session, "last_turn_diagnostic"); !reflect.DeepEqual(got, body["diagnostic"]) {
			t.Fatalf("session.last_turn_diagnostic = %v, want %v", got, body["diagnostic"])
		}
		if body["capacity_retry"] != nil {
			t.Fatalf("capacity_retry = %v, want null", body["capacity_retry"])
		}
		outcome, ok := waitBodyMember(session, "last_turn_outcome").(map[string]any)
		if !ok {
			t.Fatalf("session.last_turn_outcome = %v", waitBodyMember(session, "last_turn_outcome"))
		}
		if _, present := outcome["answered_through"]; present {
			t.Fatalf("last_turn_outcome has answered_through: %v", outcome)
		}
		if _, present := outcome["diagnostic"]; present {
			t.Fatalf("last_turn_outcome has diagnostic: %v", outcome)
		}
	})
}

func TestWaitReportsATimeoutRatherThanGuessingAtARunningTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &FakeBackend{
			turnStates: []*TurnState{{
				LastCommandResult: nil,
				QueuedCommandIDs:  nil,
				Execution:         core.MaterializedExecutionStateRunning{StartedAtMs: 10},
				ActiveTurn: &core.MaterializedTurn{
					CommandID:         "prompt-1",
					AcceptedOrdinal:   ptr(uint64(5)),
					TurnStartPosition: 6,
					StartedAtMs:       10,
					SteeredInto:       nil,
				},
				LastTurnOutcome: nil,
			}},
		}
		app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
			firstSession(snapshot).PendingElicitations = []core.ElicitationRequest{inputRequest(t)}
		})

		response := postJSON(app, waitPath, apiBearer, `{"turn_id":5,"timeout_secs":2}`)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		body := jsonBody(t, response)
		if body["outcome"] != "timeout" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if body["turn_id"] != float64(5) {
			t.Fatalf("turn_id = %v", body["turn_id"])
		}
		// Hard-won: DSH campaign E-2: timeout dropped the permission request, leaving the prompt caller with no way to know input was pending.
		elicitations, _ := body["pending_elicitations"].([]any)
		if len(elicitations) == 0 || waitBodyMember(elicitations[0], "id") != "question-1" {
			t.Fatalf("pending_elicitations = %v", body["pending_elicitations"])
		}
	})
}

// A wait in progress when the daemon shuts down answers at once. An upgrade
// handoff marks the answer so the client asks the next daemon; an explicit
// stop does not, so a stopped daemon is not started again by its waiters.
// Hard-won: c87e5e88: wait clients lost handoff behavior during live daemon replacement.
func TestAWaitEndedByAnUpgradeHandoffTellsItsClientToAskTheNextDaemon(t *testing.T) {
	for _, handoff := range []bool{true, false} {
		backend := &FakeBackend{
			turnStates: []*TurnState{{
				LastCommandResult: nil,
				QueuedCommandIDs:  nil,
				Execution:         core.MaterializedExecutionStateRunning{StartedAtMs: 10},
				ActiveTurn: &core.MaterializedTurn{
					CommandID:         "prompt-1",
					AcceptedOrdinal:   ptr(uint64(5)),
					TurnStartPosition: 6,
					StartedAtMs:       10,
					SteeredInto:       nil,
				},
				LastTurnOutcome: nil,
			}},
		}
		app, _ := apiApp(t, backend, nil)
		waiting := startViewerRequest(app, http.MethodPost, waitPath, promptHeaders(), `{"turn_id":5,"timeout_secs":3600}`)
		time.Sleep(100 * time.Millisecond)
		if !noValue(waiting) {
			t.Fatal("the turn is still running")
		}
		if handoff {
			if !backend.gate().TryClose() {
				t.Fatal("a waiting request does not hold the handoff")
			}
		}
		backend.cancelShutdown()
		var response *httptest.ResponseRecorder
		select {
		case response = <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown ends the wait at once")
		}
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
		}
		marked := response.Header().Values(UpgradeHeader)
		body := jsonBody(t, response)
		if handoff {
			if len(marked) != 1 || marked[0] != "pending" {
				t.Fatalf("%s = %v, want pending", UpgradeHeader, marked)
			}
			if body["code"] != DaemonHandoffCode {
				t.Fatalf("code = %v, want %s", body["code"], DaemonHandoffCode)
			}
		} else {
			if len(marked) != 0 {
				t.Fatalf("an explicit stop is not a handoff: %v", marked)
			}
			if _, present := body["code"]; present {
				t.Fatalf("an explicit stop carries a code: %v", body)
			}
		}
	}
}

// A handoff tears the daemon down in no fixed order. When the session feed
// closes before the shutdown signal reaches a wait, the wait still sends its
// client to the next daemon; in a lab one of eight waiters failed this way.
// Hard-won: 4ce83357: a handoff waiter failed when its feed closed before shutdown signal.
func TestAWaitWhoseFeedClosesDuringAHandoffStillSendsItsClientOn(t *testing.T) {
	backend := &FakeBackend{
		turnStates: []*TurnState{{
			LastCommandResult: nil,
			QueuedCommandIDs:  nil,
			Execution:         core.MaterializedExecutionStateRunning{StartedAtMs: 10},
			ActiveTurn: &core.MaterializedTurn{
				CommandID:         "prompt-1",
				AcceptedOrdinal:   ptr(uint64(5)),
				TurnStartPosition: 6,
				StartedAtMs:       10,
				SteeredInto:       nil,
			},
			LastTurnOutcome: nil,
		}},
	}
	app, server := apiApp(t, backend, nil)
	waiting := startViewerRequest(app, http.MethodPost, waitPath, promptHeaders(), `{"turn_id":5,"timeout_secs":3600}`)
	time.Sleep(100 * time.Millisecond)
	if !noValue(waiting) {
		t.Fatal("the turn is still running")
	}
	if !backend.gate().TryClose() {
		t.Fatal("the gate would not close")
	}
	// The feed closes first; the shutdown signal has not arrived.
	server.snapshotTx.Close()
	var response *httptest.ResponseRecorder
	select {
	case response = <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("a closed feed ends the wait")
	}
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get(UpgradeHeader); got != "pending" {
		t.Fatalf("%s = %q, want pending", UpgradeHeader, got)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v, want %s", got, DaemonHandoffCode)
	}
}

// Hard-won: a1d7b484: a harness that answered nothing was reported as a finished turn.
func TestStopReasonsMapToOutcomesAndUnknownOnesStayVisible(t *testing.T) {
	for _, c := range []struct {
		stopReason string
		outcome    sessionruntime.WaitOutcome
		message    *string
		note       string
	}{
		{"end_turn", sessionruntime.WaitOutcomeFinished, nil, ""},
		{"EndTurn", sessionruntime.WaitOutcomeFinished, nil, ""},
		{"cancelled", sessionruntime.WaitOutcomeCancelled, nil, ""},
		{"ModelCapacity", sessionruntime.WaitOutcomeError, ptr("ModelCapacity"), ""},
		{"refusal", sessionruntime.WaitOutcomeError, ptr("refusal"), "an unrecognized ending must not be reported as success"},
		{core.AwaitingInputStopReason, sessionruntime.WaitOutcomeInputRequired, nil, ""},
		{core.InferredFinishedStopReason, sessionruntime.WaitOutcomeFinished, nil, ""},
		// A prompt the harness ended without answering is an error a script can
		// recognize by name, not a finished turn (#970).
		{"prompt_unanswered", sessionruntime.WaitOutcomeError, ptr("prompt_unanswered"), ""},
	} {
		outcome, message := sessionruntime.MapStopReason(c.stopReason)
		if outcome != c.outcome || !reflect.DeepEqual(message, c.message) {
			t.Fatalf("map_stop_reason(%q) = (%q, %v), want (%q, %v) %s",
				c.stopReason, outcome, message, c.outcome, c.message, c.note)
		}
	}
}

// A turn the worker failed because the harness produced nothing must reach
// `mj wait` as an error carrying both the name and the explanation, the same
// way a stalled turn does.
// Hard-won: a1d7b484: a harness that answered nothing was reported as a finished turn.
func TestAnUnansweredTurnReachesWaitAsANamedError(t *testing.T) {
	outcome := completed(7, "prompt_unanswered")
	outcome.Diagnostic = &core.TurnDiagnostic{
		Message: "ACP prompt returned no session updates: Claude Code ended the turn without " +
			"producing any message, thought or tool call",
		Code:              ptr("prompt_unanswered"),
		HTTPStatus:        nil,
		ResetAt:           nil,
		RetryAfterSeconds: nil,
		LoginFingerprint:  nil,
	}
	decision := sessionruntime.WaitDecisionFromOutcome(&outcome)
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %q, want error", decision.Outcome)
	}
	if decision.StopReason == nil || *decision.StopReason != "prompt_unanswered" {
		t.Fatalf("stop reason = %v, want prompt_unanswered", decision.StopReason)
	}
	if decision.Message == nil || !strings.Contains(*decision.Message, "without producing any message") {
		t.Fatalf("message = %v", decision.Message)
	}
}

// A wait must never conclude that a turn finished from a state that only
// says nobody can see the session. `mj wait` and the sub-agent wait share
// this one decision. A session the daemon has no live view of reports what
// its durable record last knew as `Unknown`, which is never idle.
// Hard-won: a11622fe: an unaccounted session could still own work that a false finish would endanger.
func TestAWaitNeverConcludesFinishedWhileTheSessionIsUnaccountedFor(t *testing.T) {
	request := sessionruntime.WaitRequest{}

	// The #1025 window: the durable record says a turn is running and the
	// daemon has no live view. The wait keeps waiting.
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Capabilities.Prompt = true
	disconnected := core.WhileDisconnected(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, ptr(int64(1)))
	session.ActivityState = &disconnected
	lastOutcome := completed(5, "end_turn")
	durable := TurnState{
		LastCommandResult: nil,
		QueuedCommandIDs:  nil,
		Execution:         core.MaterializedExecutionStateRunning{StartedAtMs: 1},
		ActiveTurn: &core.MaterializedTurn{
			CommandID:         "api-1",
			AcceptedOrdinal:   ptr(uint64(7)),
			TurnStartPosition: 8,
			StartedAtMs:       1,
			SteeredInto:       nil,
		},
		LastTurnOutcome: &lastOutcome,
	}
	running := buildObservation(&snapshot, &session, nil, &durable, nil)
	if decision := sessionruntime.ResolveWait(&running, &request); decision != nil {
		t.Fatalf("the durable record says a turn is running: %+v", decision)
	}

	// Queued work behind a finished turn is not an ending for "newest turn".
	queuedOutcome := completed(7, "end_turn")
	queued := sessionruntime.DefaultWaitObservation()
	queued.Execution = core.MaterializedExecutionStateIdle{}
	queued.ActiveTurn = nil
	queued.Queued = []string{"prompt-9"}
	queued.LastTurnOutcome = &queuedOutcome
	if decision := sessionruntime.ResolveWait(&queued, &request); decision != nil {
		t.Fatalf("queued work is not an ending: %+v", decision)
	}

	// And the states a session can report while unaccounted for are never
	// idle and always hold work, so nothing downstream can read completion
	// into them either.
	for _, state := range []core.ActivityState{
		{
			Kind: core.ActivityStateUnknown,
			LastKnown: &core.ActivityState{
				Kind:             core.ActivityStateTurn,
				StartedAtMs:      ptr(int64(1)),
				LastActivityAtMs: nil,
			},
			SinceMs: ptr(int64(2)),
		},
		{
			Kind:      core.ActivityStateUnknown,
			LastKnown: &core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: nil},
			SinceMs:   nil,
		},
		{Kind: core.ActivityStateUnrecognized},
	} {
		if state.IsIdle() {
			t.Fatalf("%+v is idle", state)
		}
		if !state.HasWorkInFlight() {
			t.Fatalf("%+v holds no work", state)
		}
	}
}

// `mj wait` with no turn must not say "finished" while the session is still
// provisioning, or is live but not yet able to take a prompt (a resume that
// has not reattached): the next prompt would be refused.
// Hard-won: 942fa9c5: wait said finished while provisioning or reattachment still blocked prompts.
func TestAWaitWithoutATurnWaitsUntilTheSessionCanTakeAPrompt(t *testing.T) {
	request := sessionruntime.WaitRequest{
		ReturnOnInput: false,
		TurnID:        nil,
		TimeoutSecs:   nil,
	}
	starting := idle(nil)
	starting.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategoryStarting)
	starting.CannotTakePrompt = true
	if decision := resolveWaitOf(starting, request); decision != nil {
		t.Fatalf("a starting session is not done: %+v", decision)
	}

	attached := completed(3, "end_turn")
	reattaching := idle(&attached)
	reattaching.CannotTakePrompt = true
	if decision := resolveWaitOf(reattaching, request); decision != nil {
		t.Fatalf("a session that cannot take a prompt is not done: %+v", decision)
	}

	ready := idle(nil)
	decision := resolveWaitOf(ready, request)
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("decision = %+v, want finished", decision)
	}
}

// Launch finding R3-1: `mj wait` with no turn, run right after
// `mj new ... "<prompt>"`, answered "finished" with `chat_phase idle` while
// the first prompt was still waiting to be submitted. The session was
// attached and idle, but the prompt `mj new` handed over had not become a
// turn yet. That prompt is work in flight, like a running turn.
// Hard-won: 0c9916a1: wait answered finished before the create-time prompt was submitted.
func TestAWaitRightAfterCreatingWithAPromptWaitsForThatPrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleSession := func() *TurnState {
			return &TurnState{
				LastCommandResult: nil,
				QueuedCommandIDs:  nil,
				Execution:         core.MaterializedExecutionStateIdle{},
				ActiveTurn:        nil,
				LastTurnOutcome:   nil,
			}
		}
		canTakePrompt := func(snapshot *ViewerSnapshot) {
			firstSession(snapshot).Capabilities.Prompt = true
		}
		wait := func(app http.Handler) map[string]any {
			response := postJSON(app, waitPath, apiBearer, `{"timeout_secs":2}`)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			return jsonBody(t, response)
		}

		queuedFirstPrompt := &FakeBackend{
			turnStates:  []*TurnState{idleSession()},
			startStatus: sessionruntime.StartStatusPending{},
		}
		app, _ := apiApp(t, queuedFirstPrompt, canTakePrompt)
		body := wait(app)
		if body["outcome"] != "timeout" {
			t.Fatalf("the first prompt has not been answered yet: %v", body)
		}

		// With nothing handed over at creation, an idle session that can take a
		// prompt has nothing to wait for.
		nothingQueued := &FakeBackend{turnStates: []*TurnState{idleSession()}}
		app, _ = apiApp(t, nothingQueued, canTakePrompt)
		if got := wait(app)["outcome"]; got != "finished" {
			t.Fatalf("outcome = %v, want finished", got)
		}
	})
}

func TestAnEarlierPromptSOutcomeNeverAnswersALaterPromptSWait(t *testing.T) {
	request := sessionruntime.WaitRequest{
		ReturnOnInput: false,
		TurnID:        ptr(uint64(12)),
		TimeoutSecs:   nil,
	}
	// Prompt A was accepted at 10 and finished while B, accepted at 12, is
	// still queued. Idle plus "newest turn" would answer with A's ending.
	earlier := completed(10, "end_turn")
	if decision := resolveWaitOf(idle(&earlier), request); decision != nil {
		t.Fatalf("A's ending answered B's wait: %+v", decision)
	}
	later := completed(12, "end_turn")
	decision := resolveWaitOf(idle(&later), request)
	if decision == nil {
		t.Fatal("B's own outcome ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %q, want finished", decision.Outcome)
	}
	if !reflect.DeepEqual(decision.TurnID, ptr(uint64(12))) {
		t.Fatalf("turn id = %v, want 12", decision.TurnID)
	}
}

func TestALegacyCapacityOutcomeOnlyEndsTheWaitOnceNoRetryIsArmed(t *testing.T) {
	request := sessionruntime.WaitRequest{
		ReturnOnInput: false,
		TurnID:        ptr(uint64(10)),
		TimeoutSecs:   nil,
	}
	capacity := completed(10, "ModelCapacity")
	pending := idle(&capacity)
	// Older workers named the retry after the completion ordinal too, with
	// the `capacity-retry-` prefix.
	pending.CapacityRetry = &core.CapacityRetry{
		Attempt:   1,
		RetryAtMs: 60_000,
		CommandID: "capacity-retry-12",
		Submitted: false,
	}
	if decision := resolveWaitOf(pending, request); decision != nil {
		t.Fatalf("the worker will retry, so the caller must not prompt over it: %+v", decision)
	}

	settled := idle(&capacity)
	decision := resolveWaitOf(settled, request)
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("decision = %+v, want error", decision)
	}
}

func TestServerRetryAssessmentAndGenericRetryKeepTheWaitOpen(t *testing.T) {
	request := sessionruntime.WaitRequest{TurnID: ptr(uint64(10))}
	for _, stopReason := range []string{"end_turn", "error"} {
		turn := completed(10, stopReason)
		pending := idle(&turn)
		pendingAssessment := assessmentOf(&turn, core.StatusPending, nil)
		pending.TurnAssessment = &pendingAssessment
		if decision := resolveWaitOf(pending, request); decision != nil {
			t.Fatalf("%s: a pending assessment ended the wait: %+v", stopReason, decision)
		}
		scheduledAssessment := assessmentOf(&turn, core.StatusScheduled, ptr(core.AssessmentActionRetryProvider))
		pending.TurnAssessment = &scheduledAssessment
		pending.CapacityRetry = &core.CapacityRetry{
			Attempt:   1,
			RetryAtMs: 60_000,
			CommandID: fmt.Sprintf("server-retry-%d", turn.CompletedOrdinal),
			Submitted: false,
		}
		if decision := resolveWaitOf(pending, request); decision != nil {
			t.Fatalf("%s: an armed retry ended the wait: %+v", stopReason, decision)
		}
		pending.CapacityRetry = nil
		if decision := resolveWaitOf(pending, request); decision == nil {
			t.Fatalf("%s: the wait stayed open with no retry armed", stopReason)
		}
	}
}

// Session 979dc: prompt turn 20 ended while a build ran in the background,
// and Jev said Wait. The build finished, Claude Code ran a turn of its own and
// ended it, and Jev said Uncertain about that one. The worker kept the Wait it
// had recorded against turn 20, as a worker older than this fix still does.
// The session is idle, so a session wait answers, and a wait on turn 20
// answers with how turn 20 ended.
// Hard-won: #1304: a stored expect-continuation verdict held every wait on an idle session open.
func TestAStoredExpectContinuationVerdictHoldsNoWaitOnAnIdleSession(t *testing.T) {
	turn := core.MaterializedTurnOutcome{
		WorkFacts:         nil,
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		CommandID:         "api-b098",
		AcceptedOrdinal:   ptr(uint64(20)),
		TurnStartPosition: ptr(uint64(21)),
		CompletedOrdinal:  6449,
		CompletedAtMs:     500,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	operational := workerState(t, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: ptr(int64(900))})
	operational.TurnCompletion = &core.TurnCompletion{
		CommandID:        "api-b098",
		CompletedOrdinal: 6449,
		Decision:         core.DecisionExpectContinuation,
	}
	harnessOutcome := turn
	harnessOutcome.CommandID = "harness-turn-6451"
	harnessOutcome.CompletedOrdinal = 6460
	harnessTurn := assessmentOf(&harnessOutcome, core.StatusAssessed, ptr(core.AssessmentActionUncertain))
	harnessTurn.Reason = "assessment_uncertain"
	operational.Assessment = &harnessTurn
	observation := liveObservation(t, projectionWith(turn), operational)

	decision := resolveWaitOf(observation, sessionruntime.WaitRequest{})
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("the session is idle: %+v", decision)
	}
	decision = resolveWaitOf(observation, sessionruntime.WaitRequest{TurnID: ptr(uint64(20))})
	if decision == nil {
		t.Fatal("turn 20 ended")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %q, want finished", decision.Outcome)
	}
	if !reflect.DeepEqual(decision.TurnID, ptr(uint64(20))) {
		t.Fatalf("turn id = %v, want 20", decision.TurnID)
	}
}

// Session b0522: after prompt turn 7 ended, the harness ran a turn of its own
// for hours. That turn is the session's work, not turn 7's: a wait on turn 7
// answers at turn 7's end and reports the running turn as what comes next,
// and a session wait follows the session until that turn settles.
// Hard-won: #1304: a turn the harness started itself held a wait on the prompted turn open.
func TestATurnTheHarnessStartsItselfHoldsOnlyTheSessionWait(t *testing.T) {
	materialized := projectionWith(completed(7, "end_turn"))
	// The projection marks a turn the harness opened as Running, with no
	// turn record of its own.
	materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1_000}
	harnessTurn := core.ActivityState{
		Kind:             core.ActivityStateTurn,
		StartedAtMs:      ptr(int64(1_000)),
		LastActivityAtMs: ptr(int64(2_000)),
	}
	observation := liveObservation(t, materialized, workerState(t, harnessTurn))
	on7 := sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}
	decision := resolveWaitOf(observation, on7)
	if decision == nil {
		t.Fatal("turn 7 ended")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %q, want finished", decision.Outcome)
	}
	if !reflect.DeepEqual(decision.TurnID, ptr(uint64(7))) {
		t.Fatalf("turn id = %v, want 7", decision.TurnID)
	}
	if got := resolveWaitOf(observation, sessionruntime.WaitRequest{}); got != nil {
		t.Fatalf("the session is still working: %+v", got)
	}
	snapshot := sampleSnapshot()
	backend := summarizingBackend()
	response, err := finishWait(
		context.Background(),
		backend,
		"session-1",
		firstSession(&snapshot),
		observation,
		*decision,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(response.Next, &harnessTurn) {
		t.Fatalf("next = %+v, want %+v (what the session does next)", response.Next, harnessTurn)
	}

	materialized.Execution = core.MaterializedExecutionStateIdle{}
	settled := liveObservation(t, materialized, workerState(t, core.ActivityState{
		Kind:    core.ActivityStateIdle,
		SinceMs: ptr(int64(3_000)),
	}))
	decision = resolveWaitOf(settled, sessionruntime.WaitRequest{})
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("decision = %+v, want finished", decision)
	}
}
