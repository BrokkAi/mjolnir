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
