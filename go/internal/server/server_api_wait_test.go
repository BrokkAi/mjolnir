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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
	session.Verdict.OwnIdle = false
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

func TestWaitPreservesIdleForBlockersOverRawGlideIdle(t *testing.T) {
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	materialized := core.MaterializedSessionEmpty("session-1")
	op := relay.OperationalState()
	op.ACPReady = ptr(true)
	idleSince := int64(5_000)
	op.InferredIdleSinceMs = &idleSince
	bgNeeded := false
	op.BackgroundNeeded = &bgNeeded
	op.BackgroundCommands = []core.BackgroundCommand{{ID: "monitor:1", StartedAtMs: 1_000, Command: "watch"}}
	live := client.ManagedSessionView{
		Connected:            true,
		ConnectionGeneration: 1,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(op),
		},
	}
	snapshot := sampleSnapshot()
	session := *firstSession(&snapshot)
	session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
	session.HarnessKind = string(core.HarnessKindClaude)
	session.Verdict.OwnIdle = false
	session.Verdict.SubtreeIdle = false
	session.Verdict.Working = true
	session.Verdict.WorkingDescendants = 0
	session.Verdict.ReviewWorking = false

	// Raw GLiDE ActivityState reports Idle, yet IdleFor sees the live monitor:
	// an untargeted wait must stay pending, and wait responses must keep both
	// is_idle and subtree_idle false rather than treating the disagreement as a
	// stale viewer projection.
	session.Capabilities.Prompt = true
	observation := buildObservation(&snapshot, &session, &live, nil, nil)
	if !observation.Activity.IsIdle() {
		t.Fatalf("precondition: raw activity = %+v, want Idle", observation.Activity)
	}
	if decision := sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}); decision != nil {
		t.Fatalf("untargeted wait settled while live monitor blocked IdleFor: %+v", decision)
	}
	response, err := finishWait(
		context.Background(),
		&FakeBackend{},
		session.ID,
		&session,
		observation,
		sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if response.Session.IsIdle || response.Session.SubtreeIdle {
		t.Fatalf("monitor blocked wait reported is_idle=%v subtree_idle=%v, want false/false", response.Session.IsIdle, response.Session.SubtreeIdle)
	}

	// Same check for an active agent terminal hidden by GLiDE inferred idle
	// when GLiDE has not explicitly declared background work unneeded.
	live.Snapshot.Operational.Mut().BackgroundNeeded = nil
	live.Snapshot.Operational.Mut().BackgroundCommands = nil
	live.Snapshot.Operational.Mut().ActiveAgentTerminals = []core.ActiveAgentTerminal{{TerminalID: "term-1", StartedAtMs: 1_000}}
	termObs := buildObservation(&snapshot, &session, &live, nil, nil)
	if decision := sessionruntime.ResolveWait(&termObs, &sessionruntime.WaitRequest{}); decision != nil {
		t.Fatalf("untargeted wait settled while agent terminal blocked IdleFor: %+v", decision)
	}
	termResp, err := finishWait(
		context.Background(),
		&FakeBackend{},
		session.ID,
		&session,
		termObs,
		sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if termResp.Session.IsIdle || termResp.Session.SubtreeIdle {
		t.Fatalf("agent terminal blocked wait reported is_idle=%v subtree_idle=%v, want false/false", termResp.Session.IsIdle, termResp.Session.SubtreeIdle)
	}

	// Once the blocker clears and DashboardIdle truly becomes Idle while the
	// viewer snapshot still lags (Verdict.OwnIdle == false), staleOwnWork kicks in.
	live.Snapshot.Operational.Mut().ActiveAgentTerminals = nil
	idleObs := buildObservation(&snapshot, &session, &live, nil, nil)
	if decision := sessionruntime.ResolveWait(&idleObs, &sessionruntime.WaitRequest{}); decision == nil {
		t.Fatal("untargeted wait did not settle after IdleFor blocker cleared")
	}
	idleResp, err := finishWait(
		context.Background(),
		&FakeBackend{},
		session.ID,
		&session,
		idleObs,
		sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !idleResp.Session.IsIdle || !idleResp.Session.SubtreeIdle {
		t.Fatalf("genuinely idle live worker with lagging verdict reported is_idle=%v subtree_idle=%v, want true/true", idleResp.Session.IsIdle, idleResp.Session.SubtreeIdle)
	}

	// Refreshing a lagging own verdict must preserve daemon-owned descendant
	// idle blockers (such as a disconnected child or a child with a user shell)
	// even when WorkingDescendants is 0.
	session.Verdict.DescendantsIdleBlocked = true
	blockedResp, err := finishWait(
		context.Background(),
		&FakeBackend{},
		session.ID,
		&session,
		idleObs,
		sessionruntime.SimpleWaitDecision(sessionruntime.WaitOutcomeFinished, nil),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !blockedResp.Session.IsIdle || blockedResp.Session.SubtreeIdle {
		t.Fatalf("lagging own verdict with blocked descendant reported is_idle=%v subtree_idle=%v, want true/false", blockedResp.Session.IsIdle, blockedResp.Session.SubtreeIdle)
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
			app, _ := apiApp(t, backend, nil)
			waiting := startViewerRequest(app, http.MethodPost, waitPath, promptHeaders(), `{"turn_id":5,"timeout_secs":3600}`)
			// Settle until the wait is parked in its loop, past upgradeAdmission (#3034).
			synctest.Wait()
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
		})
	}
}

// A handoff tears the daemon down in no fixed order. When the session feed
// closes before the shutdown signal reaches a wait, the wait still sends its
// client to the next daemon; in a lab one of eight waiters failed this way.
// Hard-won: 4ce83357: a handoff waiter failed when its feed closed before shutdown signal.
func TestAWaitWhoseFeedClosesDuringAHandoffStillSendsItsClientOn(t *testing.T) {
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
		app, server := apiApp(t, backend, nil)
		waiting := startViewerRequest(app, http.MethodPost, waitPath, promptHeaders(), `{"turn_id":5,"timeout_secs":3600}`)
		// Settle until the wait is parked in its loop. A sleep on the real
		// clock let the gate close before the request reached
		// upgradeAdmission (the first request parses the language catalogs
		// on the way, ~900ms under -race), so the admission layer refused it
		// in plain text instead of the wait answering (#3034).
		synctest.Wait()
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
	})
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
// Why a turn ended is worded for each caller of the wait and of the session
// query. The message and the diagnostic stay one text, because `mj wait`
// prints the second only when it says something new.
func TestWhyATurnEndedIsWordedForTheCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalled := l10n.Msg("mj stopped waiting for the harness")
		restarted := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
		diagnosed := completed(5, "TurnStalled")
		diagnosed.Diagnostic, diagnosed.Words = &core.TurnDiagnostic{Message: stalled.English()}, &stalled
		provider := completed(5, "Error")
		provider.Diagnostic = &core.TurnDiagnostic{Message: "Internal error"}
		interrupted := completed(5, "")
		interrupted.Outcome, interrupted.Words = core.TurnOutcomeKindInterrupted{Message: restarted.English()}, &restarted
		for _, test := range []struct {
			turn core.MaterializedTurnOutcome
			want l10n.Message
		}{{diagnosed, stalled}, {provider, l10n.Msg("%s", "Internal error")}, {interrupted, restarted}} {
			backend := &FakeBackend{
				turnStates: []*TurnState{{Execution: core.MaterializedExecutionStateIdle{}, LastTurnOutcome: &test.turn}},
				summary:    &core.TurnSummary{TurnNumber: 1},
			}
			app, _ := apiApp(t, backend, nil)
			for _, language := range []l10n.Language{l10n.English, "fr"} {
				headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": string(language)}
				want := test.want.In(l10n.For(language))
				response := postJSON(app, waitPath, headers, `{"turn_id":5}`)
				if response.Code != http.StatusOK {
					t.Fatalf("status = %d: %s", response.Code, response.Body.String())
				}
				wait := jsonBody(t, response)
				if wait["message"] != want {
					t.Errorf("%s: the wait says %v, want %q", language, wait["message"], want)
				}
				// The reason is in the diagnostic, or in the outcome of a turn
				// that has none.
				var wantDiagnostic, wantOutcome any
				if test.turn.Diagnostic != nil {
					wantDiagnostic = want
				} else {
					wantOutcome = want
				}
				session := jsonBody(t, getWith(app, "/api/v1/sessions/session-1", headers))
				for where, diagnostic := range map[string]any{
					"wait":            wait["diagnostic"],
					"wait's session":  waitBodyMember(wait["session"], "last_turn_diagnostic"),
					"session's query": session["last_turn_diagnostic"],
				} {
					var got any
					if fields, ok := diagnostic.(map[string]any); ok {
						got = fields["message"]
					}
					if got != wantDiagnostic {
						t.Errorf("%s: the %s has the diagnostic %v, want %v", language, where, got, wantDiagnostic)
					}
				}
				for where, answered := range map[string]any{"wait's session": wait["session"], "session's query": session} {
					outcome := waitBodyMember(waitBodyMember(answered, "last_turn_outcome"), "outcome")
					if got := waitBodyMember(outcome, "message"); got != wantOutcome {
						t.Errorf("%s: the %s has the outcome %v, want the message %v", language, where, outcome, wantOutcome)
					}
				}
			}
		}
	})
}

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

// The provider refused turn 10 and Jev judged the failure transient, so the
// worker sends the request again. Turn 10 has not ended while that retry is
// armed, queued or running; the retry's own ending answers for it. A retry
// the worker armed for some other turn does not hold turn 10.
// Hard-won: #1304: a wait on a turn answered while the worker's retry of that turn was still running.
// Hard-won: 70b45ac58: waits treated a worker's restart continuation as a final interrupted turn.
// Hard-won: 7c195cfd8: steering hid the continuation from the wait policy.
func TestAWaitOnATurnFollowsTheWorkersRetryOfIt(t *testing.T) {
	for _, restarting := range []bool{false, true} {
		refused := completed(10, "end_turn")
		if restarting {
			refused.Outcome = core.TurnOutcomeKindInterrupted{
				Reason:  ptr(core.OutcomeReasonWorkerRestarted),
				Message: "worker restarted",
			}
		}
		var retryID string
		var retryAccepted uint64
		if restarting {
			retryID = core.RestartContinuationID(refused.CommandID)
			retryAccepted = 10
		} else {
			retryID = fmt.Sprintf("server-retry-%d", refused.CompletedOrdinal)
			retryAccepted = 15
		}
		on10 := sessionruntime.WaitRequest{TurnID: ptr(uint64(10))}
		armedFor := func(commandID string) sessionruntime.WaitObservation {
			operational := workerState(t, core.ActivityState{Kind: core.ActivityStateRetry})
			operational.CapacityRetry = &core.CapacityRetry{
				Attempt:   1,
				RetryAtMs: 60_000,
				CommandID: commandID,
				Submitted: false,
			}
			return liveObservation(t, projectionWith(refused), operational)
		}
		if !restarting {
			if decision := resolveWaitOf(armedFor(retryID), on10); decision != nil {
				t.Fatalf("restarting=%v: the retry is armed: %+v", restarting, decision)
			}
		}

		retryTurn := core.MaterializedTurn{
			CommandID:         retryID,
			AcceptedOrdinal:   ptr(retryAccepted),
			TurnStartPosition: 16,
			StartedAtMs:       2_000,
			SteeredInto:       nil,
		}
		queued := projectionWith(refused)
		queued.QueuedPrompts = []core.MaterializedQueuedPrompt{{
			CommandID:       retryID,
			Kind:            core.QueuedCommandKindPrompt{},
			Content:         []any{},
			QueuedAtMs:      2_000,
			AcceptedOrdinal: ptr(retryAccepted),
		}}
		decision := resolveWaitOf(
			liveObservation(t, queued, workerState(t, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: nil})),
			on10,
		)
		if decision != nil {
			t.Fatalf("restarting=%v: the retry is queued: %+v", restarting, decision)
		}
		running := projectionWith(refused)
		running.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 2_000}
		running.ActiveTurn = &retryTurn
		turn := core.ActivityState{
			Kind:             core.ActivityStateTurn,
			StartedAtMs:      ptr(int64(2_000)),
			LastActivityAtMs: ptr(int64(2_500)),
		}
		if decision := resolveWaitOf(liveObservation(t, running, workerState(t, turn)), on10); decision != nil {
			t.Fatalf("restarting=%v: the retry is running: %+v", restarting, decision)
		}

		if restarting {
			running.ActiveTurn.CommandID = "other-running-turn"
			running.ActiveTurn.SteeredInto = ptr(core.RestartContinuationID(retryID))
			if decision := resolveWaitOf(liveObservation(t, running, workerState(t, turn)), on10); decision != nil {
				t.Fatalf("the continuation steered into another turn still carries the request: %+v", decision)
			}
		}

		retried := refused
		retried.CommandID = retryID
		retried.AcceptedOrdinal = ptr(retryAccepted)
		retried.TurnStartPosition = ptr(uint64(16))
		retried.CompletedOrdinal = 20
		retried.Outcome = core.TurnOutcomeKindCompleted{StopReason: "end_turn"}
		if restarting {
			viewer := sampleSnapshot()
			session := firstSession(&viewer)
			durable := TurnState{
				LastCommandResult: nil,
				Execution:         core.MaterializedExecutionStateIdle{},
				ActiveTurn:        nil,
				LastTurnOutcome:   &refused,
				QueuedCommandIDs:  []string{retried.CommandID},
			}
			observe := func(turn *TurnState) sessionruntime.WaitObservation {
				return buildObservation(&viewer, session, nil, turn, nil)
			}
			if decision := resolveWaitOf(observe(&durable), on10); decision != nil {
				t.Fatalf("a committed queued continuation holds the original turn without a worker snapshot: %+v", decision)
			}
			durable.QueuedCommandIDs = nil
			decision := resolveWaitOf(observe(&durable), on10)
			if decision == nil {
				t.Fatal("an interruption without a continuation ends the wait")
			}
			if decision.Outcome != sessionruntime.WaitOutcomeError {
				t.Fatalf("outcome = %q, want error", decision.Outcome)
			}
			if !reflect.DeepEqual(decision.TurnID, ptr(uint64(10))) {
				t.Fatalf("turn id = %v, want 10", decision.TurnID)
			}

			for _, c := range []struct {
				outcome  core.TurnOutcomeKind
				expected sessionruntime.WaitOutcome
			}{
				{retried.Outcome, sessionruntime.WaitOutcomeFinished},
				{
					core.TurnOutcomeKindInterrupted{
						Reason:  ptr(core.OutcomeReasonRequestedCancellation),
						Message: "cancelled",
					},
					sessionruntime.WaitOutcomeCancelled,
				},
			} {
				continuation := retried
				continuation.Outcome = c.outcome
				durable.LastTurnOutcome = &continuation
				decision := resolveWaitOf(observe(&durable), on10)
				if decision == nil {
					t.Fatal("the committed continuation outcome ends the wait")
				}
				if decision.Outcome != c.expected {
					t.Fatalf("outcome = %q, want %q", decision.Outcome, c.expected)
				}
				if !reflect.DeepEqual(decision.TurnID, ptr(uint64(10))) {
					t.Fatalf("turn id = %v, want 10", decision.TurnID)
				}
			}
		}
		settled := liveObservation(
			t,
			projectionWith(retried),
			workerState(t, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: nil}),
		)
		if restarting {
			if decision := resolveWaitOf(settled, sessionruntime.WaitRequest{TurnID: ptr(uint64(11))}); decision != nil {
				t.Fatalf("recovery of A must not answer a later queued B: %+v", decision)
			}
		}
		decision = resolveWaitOf(settled, on10)
		if decision == nil {
			t.Fatal("the retry ended")
		}
		if decision.Outcome != sessionruntime.WaitOutcomeFinished {
			t.Fatalf("outcome = %q, want finished", decision.Outcome)
		}
		if !reflect.DeepEqual(decision.TurnID, ptr(retryAccepted)) {
			t.Fatalf("turn id = %v, want %d", decision.TurnID, retryAccepted)
		}

		expected := sessionruntime.WaitOutcomeFinished
		if restarting {
			expected = sessionruntime.WaitOutcomeError
		}
		decision = resolveWaitOf(armedFor("server-retry-30"), on10)
		if decision == nil || decision.Outcome != expected {
			t.Fatalf("restarting=%v: a retry of another turn does not resend turn 10: %+v, want %q", restarting, decision, expected)
		}
	}
}

// The turn's own assessment record is the owner of Jev's verdict on it. A
// verdict that the reply asks the user something ends the wait as
// `input_required`; while Jev is still reading the reply, the turn has not
// ended; a verdict about some other turn says nothing about this one.
func TestAWaitReadsJevSVerdictFromTheTurnSOwnAssessment(t *testing.T) {
	turn := completed(7, "end_turn")
	observe := func(assessment core.TurnAssessment) sessionruntime.WaitObservation {
		operational := workerState(t, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: nil})
		operational.RetryAssessmentPending = assessment.Status == core.StatusPending || assessment.Status == core.StatusFailed
		operational.Assessment = &assessment
		return liveObservation(t, projectionWith(turn), operational)
	}
	for _, request := range []sessionruntime.WaitRequest{
		{},
		{TurnID: ptr(uint64(7))},
	} {
		decision := resolveWaitOf(
			observe(assessmentOf(&turn, core.StatusAssessed, ptr(core.AssessmentActionAwaitInput))),
			request,
		)
		if decision == nil {
			t.Fatal("Jev answered")
		}
		if decision.Outcome != sessionruntime.WaitOutcomeInputRequired {
			t.Fatalf("outcome = %q, want input_required", decision.Outcome)
		}
		if decision.StopReason == nil || *decision.StopReason != core.AwaitingInputStopReason {
			t.Fatalf("stop reason = %v, want %s", decision.StopReason, core.AwaitingInputStopReason)
		}
		if decision.Turn == nil {
			t.Fatal("the reply is still the turn's")
		}

		if got := resolveWaitOf(observe(assessmentOf(&turn, core.StatusPending, nil)), request); got != nil {
			t.Fatalf("Jev is still reading the reply: %+v", got)
		}
		// A failed check retries minutes later, without limit; the turn ends
		// with what the harness said rather than waiting on it.
		failed := resolveWaitOf(observe(assessmentOf(&turn, core.StatusFailed, nil)), request)
		if failed == nil {
			t.Fatal("a failed check holds no wait")
		}
		if failed.Outcome != sessionruntime.WaitOutcomeFinished {
			t.Fatalf("outcome = %q, want finished", failed.Outcome)
		}

		// A question the turn's open Decision Card carries is superseded, but
		// the turn still waits for the user (#1915). Other superseded
		// questions do not.
		for reason, want := range map[string]sessionruntime.WaitOutcome{
			core.ReasonDecisionCardOpen:   sessionruntime.WaitOutcomeInputRequired,
			"question_dismissed":          sessionruntime.WaitOutcomeFinished,
			"automatic_action_suppressed": sessionruntime.WaitOutcomeFinished,
		} {
			superseded := assessmentOf(&turn, core.StatusSuperseded, ptr(core.AssessmentActionAwaitInput))
			superseded.Reason = reason
			decision := resolveWaitOf(observe(superseded), request)
			if decision == nil || decision.Outcome != want {
				t.Fatalf("superseded by %s: %+v, want %q", reason, decision, want)
			}
		}
	}

	otherTurn := turn
	otherTurn.CommandID = "harness-turn-30"
	otherTurn.CompletedOrdinal = 31
	for _, status := range []core.Status{core.StatusPending, core.StatusAssessed} {
		decision := resolveWaitOf(
			observe(assessmentOf(&otherTurn, status, ptr(core.AssessmentActionAwaitInput))),
			sessionruntime.WaitRequest{TurnID: ptr(uint64(7))},
		)
		if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
			t.Fatalf("a verdict about another turn says nothing about turn 7: %+v", decision)
		}
	}
	carried := assessmentOf(&otherTurn, core.StatusSuperseded, ptr(core.AssessmentActionAwaitInput))
	carried.Reason = core.ReasonDecisionCardOpen
	if decision := resolveWaitOf(observe(carried), sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}); decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("another turn's open card says nothing about turn 7: %+v", decision)
	}
}

// The projection can keep saying Running after a turn ended, with nothing the
// worker can see behind it: no prompt, no turn of the harness's own, no step.
// The worker's activity owns "is the session settled", and it says idle.
func TestASessionWaitFollowsTheWorkersActivityOverAStaleRunningFlag(t *testing.T) {
	materialized := projectionWith(completed(7, "end_turn"))
	materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	observation := liveObservation(
		t,
		materialized,
		workerState(t, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: nil}),
	)
	if observation.Execution != (core.MaterializedExecutionStateRunning{StartedAtMs: 1}) {
		t.Fatalf("execution = %+v", observation.Execution)
	}
	decision := resolveWaitOf(observation, sessionruntime.WaitRequest{})
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("decision = %+v, want finished", decision)
	}
}

func TestRejectionsStoppedSessionsAndAnEmptySessionEachEndTheWait(t *testing.T) {
	anything := sessionruntime.WaitRequest{}

	rejected := idle(nil)
	rejected.LastTurnOutcome = &core.MaterializedTurnOutcome{
		WorkFacts:         nil,
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		CommandID:         "prompt-1",
		AcceptedOrdinal:   ptr(uint64(4)),
		TurnStartPosition: nil,
		CompletedOrdinal:  5,
		CompletedAtMs:     10,
		Outcome: core.TurnOutcomeKindRejected{
			Reason:  nil,
			Message: "transport failed",
		},
	}
	decision := resolveWaitOf(rejected, anything)
	if decision == nil {
		t.Fatal("a rejection ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %q, want error", decision.Outcome)
	}
	if decision.Message == nil || *decision.Message != "transport failed" {
		t.Fatalf("message = %v", decision.Message)
	}

	tenth := completed(10, "end_turn")
	stopped := idle(&tenth)
	stopped.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspended)
	decision = resolveWaitOf(stopped, anything)
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeStopped {
		t.Fatalf("a stopped session cannot finish a turn, whatever its last one did: %+v", decision)
	}

	decision = resolveWaitOf(idle(nil), anything)
	if decision == nil {
		t.Fatal("an empty idle session ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %q, want finished", decision.Outcome)
	}
	if decision.TurnID != nil {
		t.Fatalf("an idle session with nothing queued has no turn to name: %v", *decision.TurnID)
	}

	running := idle(nil)
	running.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	running.Activity = core.ActivityState{
		Kind:             core.ActivityStateTurn,
		StartedAtMs:      ptr(int64(1)),
		LastActivityAtMs: nil,
	}
	if decision := resolveWaitOf(running, anything); decision != nil {
		t.Fatalf("a running turn: %+v", decision)
	}

	queued := idle(&tenth)
	queued.Queued = []string{"prompt-11"}
	if decision := resolveWaitOf(queued, anything); decision != nil {
		t.Fatalf("a queued prompt means the session is not done: %+v", decision)
	}
}

// Hard-won: ce490a90: stale session errors failed healthy waits while launch notices were misattributed.
func TestALaunchFailureFailsTheWaitButAnUnrelatedSessionErrorDoesNot(t *testing.T) {
	launchFailed := idle(nil)
	launchFailed.LaunchFailed = true
	launchFailed.LaunchError = ptr("worker bootstrap failed: Connection closed by 10.0.0.1 port 22")
	decision := resolveWaitOf(launchFailed, sessionruntime.WaitRequest{})
	if decision == nil {
		t.Fatal("a launch failure ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("nothing will finish a turn on a session that never launched: %q", decision.Outcome)
	}
	if want := "worker bootstrap failed: Connection closed by 10.0.0.1 port 22"; decision.Message == nil || *decision.Message != want {
		t.Fatalf("the wait reports why the launch failed, not a bare sentence: %v", decision.Message)
	}

	// A launch failure with no recorded reason still fails, with the
	// fixed sentence as a fallback.
	launchFailedBare := idle(nil)
	launchFailedBare.LaunchFailed = true
	decision = resolveWaitOf(launchFailedBare, sessionruntime.WaitRequest{})
	if decision == nil || decision.Message == nil || *decision.Message != "the session failed to launch" {
		t.Fatalf("decision = %+v", decision)
	}

	failedStart := idle(nil)
	failedStart.StartStatus = sessionruntime.StartStatusFailed{Message: "the profile has no home"}
	decision = resolveWaitOf(failedStart, sessionruntime.WaitRequest{})
	if decision == nil {
		t.Fatal("a failed start ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %q, want error", decision.Outcome)
	}
	if decision.Message == nil || *decision.Message != "the profile has no home" {
		t.Fatalf("message = %v", decision.Message)
	}

	durableFailure := idle(nil)
	durableFailure.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategoryFailed)
	decision = resolveWaitOf(durableFailure, sessionruntime.WaitRequest{})
	if decision == nil {
		t.Fatal("a failed lifecycle ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %q, want error", decision.Outcome)
	}
	if decision.Message == nil || *decision.Message != "the session is in a failed state" {
		t.Fatalf("message = %v", decision.Message)
	}

	// The session carries an error from some earlier action. The turn the
	// caller named is running fine, so the wait keeps waiting.
	tenth := completed(10, "end_turn")
	running := idle(&tenth)
	running.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	running.ActiveTurn = &core.MaterializedTurn{
		CommandID:         "prompt-12",
		AcceptedOrdinal:   ptr(uint64(12)),
		TurnStartPosition: 13,
		StartedAtMs:       1,
		SteeredInto:       nil,
	}
	if decision := resolveWaitOf(running, sessionruntime.WaitRequest{
		ReturnOnInput: false,
		TurnID:        ptr(uint64(12)),
		TimeoutSecs:   nil,
	}); decision != nil {
		t.Fatalf("a stale session error must not report a running turn as failed: %+v", decision)
	}
}

// Hard-won: f461e518: an accepted close could fail later without informing its caller.
func TestAWaitFollowsACloseAndReportsOneThatDidNotFinish(t *testing.T) {
	request := sessionruntime.WaitRequest{}
	tenth := completed(10, "end_turn")

	// The close owns the session. Without this the wait would answer
	// "stopped" while the close was still running, and never see how it ended.
	runningClose := idle(&tenth)
	runningClose.Closing = true
	runningClose.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspending)
	if decision := resolveWaitOf(runningClose, request); decision != nil {
		t.Fatalf("the close is still running: %+v", decision)
	}

	// It ended and the session is alive again, so it failed. The reason the
	// close recorded is what the wait has to report: the request that asked
	// for the close was answered when it was admitted.
	failedClose := idle(&tenth)
	failedClose.CloseFailure = ptr("the suspension did not finish: the checkpoint could not be written")
	failedClose.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategoryLive)
	decision := resolveWaitOf(failedClose, request)
	if decision == nil {
		t.Fatal("a failed close ends the wait")
	}
	if decision.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %q, want error", decision.Outcome)
	}
	if want := "the suspension did not finish: the checkpoint could not be written"; decision.Message == nil || *decision.Message != want {
		t.Fatalf("reporting the finished turn instead would call a failed close a success: %v", decision.Message)
	}

	// A close that reached its destination still ends the wait as stopped.
	finishedClose := idle(&tenth)
	finishedClose.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspended)
	decision = resolveWaitOf(finishedClose, request)
	if decision == nil || decision.Outcome != sessionruntime.WaitOutcomeStopped {
		t.Fatalf("decision = %+v, want stopped", decision)
	}

	// A close that left the session dead reports its recorded reason rather
	// than only that the session failed.
	dead := idle(nil)
	dead.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategoryFailed)
	dead.LaunchError = ptr("close failed and left the session without a live worker")
	decision = resolveWaitOf(dead, request)
	if want := "close failed and left the session without a live worker"; decision == nil || decision.Message == nil || *decision.Message != want {
		t.Fatalf("decision = %+v", decision)
	}
}

// Hard-won: ce490a90: launch notices were matched by notice ID instead of session ID.
func TestALaunchFailureForAnotherSessionIsNotThisSessionS(t *testing.T) {
	snapshot := sampleSnapshot()
	firstSession(&snapshot).Lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
	sessionID := firstSession(&snapshot).ID
	snapshot.LaunchFailures = []ViewerLaunchFailure{{
		ID:          fmt.Sprintf("%d-4", os.Getpid()),
		WorkspaceID: firstSession(&snapshot).WorkspaceID,
		SessionID:   ptr("some-other-session"),
		Error:       ptr("worker bootstrap failed"),
	}}

	observation := buildObservation(&snapshot, firstSession(&snapshot), nil, nil, nil)
	if observation.LaunchFailed {
		t.Fatal("another session's failed launch says nothing about this one")
	}

	snapshot.LaunchFailures[0].SessionID = &sessionID
	observation = buildObservation(&snapshot, firstSession(&snapshot), nil, nil, nil)
	if !observation.LaunchFailed {
		t.Fatal("this session's own failed launch is not reported")
	}
}

// A question Mjolnir asks itself is worded for the client that reads it, on
// every surface that carries it, and its words are not in the answer.
func TestAPendingQuestionIsWordedForTheCaller(t *testing.T) {
	message := l10n.Msg("Review failed: %s", "the reviewer stopped")
	question := inputRequest(t)
	field, chosen, other := l10n.Msg("Goal"), l10n.Msg("Resume goal"), l10n.Msg("Keep paused")
	preselected := "resume"
	question.Fields = []core.ElicitationField{{ID: "action", Title: field.English(), Kind: core.ElicitationFieldKindSingleSelect{
		// The harness renamed the second option, so its words no longer say it.
		Options: []core.ElicitationOption{{Value: "resume", Title: chosen.English()}, {Value: "pause", Title: "Not now"}}, Default: &preselected,
	}}, {ID: "model", Title: "Model", Kind: core.ElicitationFieldKindText{}}}
	question.Message, question.Words = message.English(), &core.ElicitationWords{Message: &message, Fields: map[string]core.ElicitationFieldWords{
		"action": {Title: &field, Options: map[string]*l10n.Message{"resume": &chosen, "pause": &other}},
	}}
	asked := mustMarshal(t, question)
	var asking ViewerSession
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).PendingElicitations = []core.ElicitationRequest{question}
		asking = *firstSession(snapshot)
	})
	const session = "/api/v1/sessions/session-1"
	for _, language := range []l10n.Language{"es", "fr", "pt-BR", l10n.English} {
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": string(language)}
		want := message.In(l10n.For(language))
		if in := field.In(l10n.For(language)); (in == "Goal") != (language == l10n.English) {
			t.Fatalf("%s: the field reads %q", language, in)
		}
		// The labels are worded; the values an answer carries are not.
		wantField := question.Fields[0]
		wantField.Title = field.In(l10n.For(language))
		wantField.Kind = core.ElicitationFieldKindSingleSelect{
			Options: []core.ElicitationOption{{Value: "resume", Title: chosen.In(l10n.For(language))}, {Value: "pause", Title: "Not now"}}, Default: &preselected,
		}
		wantFields := mustMarshal(t, []core.ElicitationField{wantField, question.Fields[1]})
		decoded := func(text string) (value any) {
			t.Helper()
			if err := json.Unmarshal([]byte(text), &value); err != nil {
				t.Fatalf("%q is not JSON: %v", text, err)
			}
			return value
		}
		get := func(path string) any { return decoded(getWith(app, path, headers).Body.String()) }
		wait := jsonBody(t, postJSON(app, session+"/wait", headers, `{"return_on_input":true}`))
		row, err := WireRowOf(&asking, l10n.For(language))
		if err != nil {
			t.Fatal(err)
		}
		pending, _ := row.Row.Get("pending_elicitations")
		for where, requests := range map[string]any{
			"session query":   waitBodyMember(get(session), "pending_elicitations"),
			"question list":   get(session + "/elicitations"),
			"wait":            wait["pending_elicitations"],
			"wait's session":  waitBodyMember(wait["session"], "pending_elicitations"),
			"web session row": decoded(mustMarshal(t, pending)),
		} {
			listed, _ := requests.([]any)
			if len(listed) != 1 || waitBodyMember(listed[0], "message") != want {
				t.Errorf("%s: the %s has the questions %v, want %q", language, where, requests, want)
				continue
			}
			var fields []core.ElicitationField
			if err := json.Unmarshal([]byte(mustMarshal(t, waitBodyMember(listed[0], "fields"))), &fields); err != nil || string(mustMarshal(t, fields)) != string(wantFields) {
				t.Errorf("%s: the %s has the fields %+v (%v), want %s", language, where, fields, err, wantFields)
			}
			if _, has := listed[0].(map[string]any)["words"]; has {
				t.Errorf("%s: the %s carries the question's words: %v", language, where, listed[0])
			}
		}
	}
	// Every reader shares the session's question, so wording it for one must not
	// change it.
	if now := mustMarshal(t, asking.PendingElicitations[0]); string(now) != string(asked) {
		t.Errorf("wording the question for a reader changed it to %s, want %s", now, asked)
	}
}
