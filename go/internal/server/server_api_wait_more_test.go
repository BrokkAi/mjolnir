// Port of the second half of the wait tests of mj-server/src/server/api/
// tests.rs (from `input_aware_wait_is_opt_in_...` on): the wait policy, the
// wait loop's wake-ups, the clear-context answers and the disconnected relay
// cases.
//
// A Rust `#[tokio::test(start_paused = true)]` test runs here in a
// testing/synctest bubble (see server_api_prompts_test.go); the others run on
// the real clock, as in Rust. The tests that read skippedWaitPasses or the
// scan counter are not parallel and reset them first.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func uintText(value uint64) string { return strconv.FormatUint(value, 10) }

// waitMoreMember is `value[key]` on a decoded JSON value: Null (nil) for a
// missing member or a value that is no object, as serde_json's Index is.
func waitMoreMember(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// decisionOutcome is `resolve_wait(..).map(|decision| decision.outcome)`.
func decisionOutcome(decision *sessionruntime.WaitDecision) *sessionruntime.WaitOutcome {
	if decision == nil {
		return nil
	}
	return &decision.Outcome
}

func requireDecision(t *testing.T, observation *sessionruntime.WaitObservation, request *sessionruntime.WaitRequest, what string) *sessionruntime.WaitDecision {
	t.Helper()
	decision := sessionruntime.ResolveWait(observation, request)
	if decision == nil {
		t.Fatalf("%s: the wait did not end", what)
	}
	return decision
}

func TestInputAwareWaitIsOptInAndRespectsCompletedTurnsAndStopping(t *testing.T) {
	observation := sessionruntime.DefaultWaitObservation()
	observation.PendingElicitations = []core.ElicitationRequest{inputRequest(t)}
	observation.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	observation.Activity = core.ActivityState{Kind: core.ActivityStateTurn, StartedAtMs: ptr(int64(1))}
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a wait that did not opt in ended on a pending question")
	}
	request := sessionruntime.WaitRequest{ReturnOnInput: true}
	if got := requireDecision(t, &observation, &request, "return_on_input").Outcome; got != sessionruntime.WaitOutcomeInputRequired {
		t.Fatalf("outcome = %s, want input_required", got)
	}
	observation.LastTurnOutcome = ptr(completed(5, "end_turn"))
	request.TurnID = ptr(uint64(5))
	if got := requireDecision(t, &observation, &request, "turn 5 ended").Outcome; got != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %s, want finished", got)
	}
	observation.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspending)
	if got := requireDecision(t, &observation, &request, "suspending").Outcome; got != sessionruntime.WaitOutcomeStopped {
		t.Fatalf("outcome = %s, want stopped", got)
	}
}

func TestInputAwareWaitReturnsTheFormWithoutNeedingATurnSummary(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).PendingElicitations = []core.ElicitationRequest{permissionRequest(t)}
	})
	// Hard-won: 45ec5bc42: old v1 clients reject a permission's call ID.
	for _, route := range []struct{ path, field string }{
		{"/api/v1/sessions/session-1", "pending_elicitations"},
		{"/api/v1/sessions/session-1/elicitations", ""},
	} {
		response := getWith(app, route.path, apiBearer)
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", route.path, response.Code, response.Body.String())
		}
		body := mustParse(t, response.Body.String())
		requests := body
		if route.field != "" {
			requests = valueMember(body, route.field)
		}
		first := requests.([]any)[0]
		requireJSONEqual(t, mustMarshal(t, valueMember(first, "tool_permission")), `{"skip": true}`)
	}
	response := postJSON(app, "/api/v1/sessions/session-1/wait", promptHeaders(), `{"return_on_input":true}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if body["outcome"] != "input_required" {
		t.Fatalf("outcome = %v", body["outcome"])
	}
	if got := waitMoreMember(body, "pending_elicitations"); got == nil || waitMoreMember(got.([]any)[0], "id") != "question-1" {
		t.Fatalf("pending_elicitations = %v", got)
	}
	if got := waitMoreMember(body["pending_elicitations"].([]any)[0], "tool_permission"); !reflect.DeepEqual(got, map[string]any{"skip": true}) {
		t.Fatalf("tool_permission = %v", got)
	}
}

func TestAWaitFollowsARunningResumeAndReportsWhyAFailedOneStopped(t *testing.T) {
	// While the resume runs, the durable record still says stopped. Answering
	// `stopped` there would tell a caller its session will never come up.
	observation := sessionruntime.DefaultWaitObservation()
	observation.Lifecycle = ptr(sessionruntime.ViewerLifecycleCategorySuspended)
	observation.Resuming = true
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a running resume ended the wait")
	}

	// The resume failed and rolled the record back, leaving its reason there.
	observation.Resuming = false
	observation.LaunchError = ptr("resume failed: checkpoint archive is missing")
	decision := requireDecision(t, &observation, &sessionruntime.WaitRequest{}, "the failed resume")
	if decision.Outcome != sessionruntime.WaitOutcomeStopped {
		t.Fatalf("outcome = %s, want stopped", decision.Outcome)
	}
	if decision.Message == nil || *decision.Message != "resume failed: checkpoint archive is missing" {
		t.Fatalf("message = %v", decision.Message)
	}
}

// A quota check starts a new command. A session wait
// follows it; a wait on the turn before it answers, and names it as `next`.
func TestOnlyTheSessionWaitFollowsTheQuotaCheck(t *testing.T) {
	observation := sessionruntime.DefaultWaitObservation()
	observation.Activity = core.ActivityState{Kind: core.ActivityStateCheckingQuota}
	observation.Execution = core.MaterializedExecutionStateIdle{}
	observation.LastTurnOutcome = ptr(completed(7, "end_turn"))
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a session wait ended during the quota check")
	}
	request := sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}
	decision := requireDecision(t, &observation, &request, "turn 7 ended")
	if decision.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %s, want finished", decision.Outcome)
	}
	snapshot := sampleSnapshot()
	backend := summarizingBackend()
	quotaStop := completed(7, "quota_limit")
	queued := observation
	queued.Queued = []string{"quota-retry-" + uintText(quotaStop.CompletedOrdinal)}
	queued.LastTurnOutcome = &quotaStop
	if got := requireDecision(t, &queued, &request, "primary turn ended").Outcome; got != sessionruntime.WaitOutcomeQuotaLimit {
		t.Fatalf("outcome = %s, want quota_limit", got)
	}
	subagent := queued
	subagent.Subagent = true
	if sessionruntime.ResolveWait(&subagent, &request) != nil {
		t.Fatal("a sub-agent's quota stop with a queued retry ended the wait")
	}

	response, err := finishWait(context.Background(), backend, "session-1", firstSession(&snapshot), observation, *decision, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(response.Next, &core.ActivityState{Kind: core.ActivityStateCheckingQuota}) {
		t.Fatalf("next = %+v", response.Next)
	}
}

func TestSessionWaitUsesTheWorkersPublishedJevActivity(t *testing.T) {
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.LastTurnOutcome = ptr(completed(7, "end_turn"))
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
	session := *firstSession(&snapshot)
	session.Capabilities.Prompt = true
	session.ActivityState = &core.ActivityState{Kind: core.ActivityStateIdle}
	explicit := sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}
	for _, activity := range []core.ActivityState{
		{Kind: core.ActivityStateExpecting, SinceMs: ptr(int64(10))},
		{Kind: core.ActivityStateBackground, StartedAtMs: ptr(int64(10))},
		{Kind: core.ActivityStateCheckingQuota},
		{Kind: core.ActivityStateGoal},
		{Kind: core.ActivityStateUnrecognized},
	} {
		live.Snapshot.Operational.Mut().Activity = activity
		observation := buildObservation(&snapshot, &session, &live, nil, nil)
		if !reflect.DeepEqual(observation.Activity, activity) {
			t.Fatalf("activity = %+v, want %+v", observation.Activity, activity)
		}
		if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
			t.Fatalf("%s: a session wait ended", activity.Kind)
		}
		if sessionruntime.ResolveWait(&observation, &explicit) == nil {
			t.Fatalf("%s: turn 7 ended, whatever the session does next", activity.Kind)
		}
		observation.StartStatus = sessionruntime.StartStatusSubmitted{TurnID: 7}
		if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
			t.Fatalf("%s: an implicit initial turn target must still follow session activity", activity.Kind)
		}
	}
	// Jev can judge a reply finished even with an abandoned background task.
	// Follow the worker's published activity rather than recounting the
	// processes, and rather than the viewer's older copy of it.
	operational := live.Snapshot.Operational.Mut()
	operational.BackgroundCommands = append(operational.BackgroundCommands, core.BackgroundCommand{
		ID:          "leftover",
		StartedAtMs: 1,
		Command:     "sleep infinity",
		CanStop:     false,
	})
	operational.Activity = core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: ptr(int64(20))}
	session.ActivityState = &core.ActivityState{Kind: core.ActivityStateExpecting, SinceMs: ptr(int64(10))}
	observation := buildObservation(&snapshot, &session, &live, nil, nil)
	if got := requireDecision(t, &observation, &sessionruntime.WaitRequest{}, "idle with a leftover task").Outcome; got != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %s, want finished", got)
	}
	// The daemon's continuation check is published over the worker's state,
	// as the dashboard shows it; the actor's own view never carries it.
	session.ActivityState = &core.ActivityState{Kind: core.ActivityStateCheckingQuota}
	checking := buildObservation(&snapshot, &session, &live, nil, nil)
	if !reflect.DeepEqual(checking.Activity, core.ActivityState{Kind: core.ActivityStateCheckingQuota}) {
		t.Fatalf("activity = %+v", checking.Activity)
	}
	if sessionruntime.ResolveWait(&checking, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a session wait ended during the continuation check")
	}
	if sessionruntime.ResolveWait(&checking, &explicit) == nil {
		t.Fatal("turn 7 ended during the continuation check")
	}

	live.Connected = false
	session.ActivityState = &core.ActivityState{Kind: core.ActivityStateIdle}
	disconnected := buildObservation(&snapshot, &session, &live, nil, nil)
	if disconnected.Activity.Kind != core.ActivityStateUnknown {
		t.Fatalf("activity = %+v, want unknown", disconnected.Activity)
	}
	if sessionruntime.ResolveWait(&disconnected, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a session wait ended on a disconnected actor")
	}
	if sessionruntime.ResolveWait(&disconnected, &explicit) == nil {
		t.Fatal("recorded turn outcomes survive a disconnect")
	}
	session.ActivityState = nil
	unknown := buildObservation(&snapshot, &session, nil, nil, nil)
	if sessionruntime.ResolveWait(&unknown, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a session wait ended with no view of the session")
	}
}

// A turn the quota stopped ended as `quota_limit`, with the recovery's
// notice, whether or not a resume is scheduled: the resume is a new command.
// Jev's quota verdict says the same before the recovery is recorded.
func TestAQuotaStopEndsTheTurnAsQuotaLimitWhetherOrNotAResumeIsScheduled(t *testing.T) {
	turn := completed(10, "end_turn")
	stopped := idle(ptr(turn))
	stopped.QuotaRecovery = &core.QuotaRecovery{
		UserCommandID:      "user-request",
		CompletedCommandID: turn.CommandID,
		ProfileID:          "test-profile",
		ResetAtMs:          ptr(int64(1000)),
		RetryAtMs:          ptr(int64(61000)),
		Notice:             "Resumes after the reset",
		Submitted:          false,
	}
	onTheTurn := sessionruntime.WaitRequest{TurnID: ptr(uint64(10))}
	for _, retryAtMs := range []*int64{ptr(int64(61000)), nil} {
		stopped.QuotaRecovery.RetryAtMs = retryAtMs
		for _, request := range []*sessionruntime.WaitRequest{{}, &onTheTurn} {
			decision := requireDecision(t, &stopped, request, "the quota stop")
			if decision.Outcome != sessionruntime.WaitOutcomeQuotaLimit {
				t.Fatalf("outcome = %s, want quota_limit", decision.Outcome)
			}
			if decision.Message == nil || *decision.Message != "Resumes after the reset" {
				t.Fatalf("message = %v", decision.Message)
			}
		}
	}

	judged := idle(ptr(turn))
	assessment := assessmentOf(&turn, core.StatusDeferred, ptr(core.AssessmentActionRecoverQuota))
	judged.TurnAssessment = &assessment
	if got := requireDecision(t, &judged, &onTheTurn, "Jev's quota verdict").Outcome; got != sessionruntime.WaitOutcomeQuotaLimit {
		t.Fatalf("outcome = %s, want quota_limit", got)
	}
}

func finishedChildTurn(commandID string) core.MaterializedTurnOutcome {
	return core.MaterializedTurnOutcome{
		CommandID:         commandID,
		AcceptedOrdinal:   ptr(uint64(5)),
		TurnStartPosition: ptr(uint64(5)),
		CompletedOrdinal:  9,
		CompletedAtMs:     1,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
}

// A child's turn that ended without its report is not an ending, for a wait
// on that turn or on the newest one: Mjolnir reminds the child, and the wait
// answers after the reminder turn.
func TestASessionWaitFollowsAChildThroughItsHandbackReminder(t *testing.T) {
	observation := sessionruntime.DefaultWaitObservation()
	observation.Execution = core.MaterializedExecutionStateIdle{}
	observation.LastTurnOutcome = ptr(finishedChildTurn("task"))
	observation.ApplySubagentReport(true, &core.SubagentReport{}, 0)
	if observation.ReportPendingFor == nil || *observation.ReportPendingFor != "task" {
		t.Fatalf("report_pending_for = %v", observation.ReportPendingFor)
	}
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) != nil {
		t.Fatal("a session wait ended while the child owes its report")
	}
	onTheTurn := sessionruntime.WaitRequest{TurnID: ptr(uint64(5))}
	if sessionruntime.ResolveWait(&observation, &onTheTurn) != nil {
		t.Fatal("a wait on the turn ended while the child owes its report")
	}

	// The child handed back its report: the turn ends the wait.
	delivered := sessionruntime.DefaultWaitObservation()
	delivered.Execution = core.MaterializedExecutionStateIdle{}
	delivered.LastTurnOutcome = ptr(finishedChildTurn("task"))
	delivered.ApplySubagentReport(true, &core.SubagentReport{
		Handback: &core.SubagentHandback{CommandID: "task", Message: "the full report", RecordedAtMs: 1},
	}, 0)
	if delivered.ReportPendingFor != nil {
		t.Fatalf("report_pending_for = %v, want none", *delivered.ReportPendingFor)
	}
	got := decisionOutcome(sessionruntime.ResolveWait(&delivered, &onTheTurn))
	if got == nil || *got != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %v, want finished", got)
	}

	// A child without the tool ends its turn as any session does.
	plain := sessionruntime.DefaultWaitObservation()
	plain.Execution = core.MaterializedExecutionStateIdle{}
	plain.LastTurnOutcome = ptr(finishedChildTurn("task"))
	plain.ApplySubagentReport(false, &core.SubagentReport{}, 0)
	if sessionruntime.ResolveWait(&plain, &sessionruntime.WaitRequest{}) == nil {
		t.Fatal("a child without the handback tool did not end its wait")
	}
}

// `mj wait` on a child answers with what the child handed back, not the
// turn's last message, and says so.
func TestASessionWaitOnAChildAnswersWithItsHandback(t *testing.T) {
	snapshot := sampleSnapshot()
	session := firstSession(&snapshot)
	backend := SubagentBackend(&FakeBackend{
		summary: &core.TurnSummary{
			TurnNumber:      2,
			TurnStartedAtMs: 100,
			LastChangedAtMs: 900,
			FinalMessage:    ptr("Report delivered."),
			ToolCalls:       0,
		},
	})
	observation := func(report core.SubagentReport) sessionruntime.WaitObservation {
		observation := sessionruntime.DefaultWaitObservation()
		observation.Execution = core.MaterializedExecutionStateIdle{}
		observation.LastTurnOutcome = ptr(finishedChildTurn("task"))
		observation.ApplySubagentReport(true, &report, 0)
		return observation
	}
	answer := func(observation sessionruntime.WaitObservation) WaitResponse {
		decision := requireDecision(t, &observation, &sessionruntime.WaitRequest{}, "the child's turn")
		response, err := finishWait(context.Background(), backend, "session-1", session, observation, *decision, nil)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	text := func(value *string) string {
		if value == nil {
			return "<none>"
		}
		return *value
	}

	response := answer(observation(core.SubagentReport{
		Handback: &core.SubagentHandback{CommandID: "task", Message: "the full report", RecordedAtMs: 1},
	}))
	if text(response.FinalMessage) != "the full report" {
		t.Fatalf("final_message = %s", text(response.FinalMessage))
	}
	if text(response.ReportSource) != "handback" {
		t.Fatalf("report_source = %s", text(response.ReportSource))
	}

	// The reminder could not be sent: the last message stands, and says so.
	response = answer(observation(core.SubagentReport{ReminderFailedFor: ptr("task")}))
	if text(response.FinalMessage) != "Report delivered." {
		t.Fatalf("final_message = %s", text(response.FinalMessage))
	}
	if text(response.ReportSource) != "last_message" {
		t.Fatalf("report_source = %s", text(response.ReportSource))
	}
}

// actorWithoutProjection is a live actor that has not delivered its first
// projection, so a wait reads the session's turn state from the store on every
// decision.
func actorWithoutProjection() client.ManagedSessionView {
	return client.ManagedSessionView{Connected: true, ConnectionGeneration: 1}
}

// addSecondSession copies the fixture session as a second one, which the
// tests' revisions change while the first is waited on.
func addSecondSession(snapshot *ViewerSnapshot) {
	other := *firstSession(snapshot)
	other.ID = "session-2"
	snapshot.Sessions.Push(other)
}

// spawnWait starts a wait on session-1 on its own goroutine.
func spawnWait(app http.Handler, body string) <-chan *httptest.ResponseRecorder {
	return startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/wait", promptHeaders(), body)
}

// stillWaiting is `tokio::time::timeout(d, &mut waiting).await.is_err()`: true
// when the request had not answered after d.
func stillWaiting(waiting <-chan *httptest.ResponseRecorder, d time.Duration) bool {
	select {
	case <-waiting:
		return false
	case <-time.After(d):
		return true
	}
}

// answeredWithin is `tokio::time::timeout(d, waiting).await`: the response, or
// false when none came in time.
func answeredWithin(waiting <-chan *httptest.ResponseRecorder, d time.Duration) (*httptest.ResponseRecorder, bool) {
	select {
	case response := <-waiting:
		return response, true
	case <-time.After(d):
		return nil, false
	}
}

// The controller republishes its snapshot for every revision of any session.
// A waiter on an idle session must not decide again, or read the store, for
// a revision that leaves its own session unchanged: twenty idle `mj wait`
// callers beside three streaming sessions kept the daemon above two cores.
// It must still answer as soon as its own session asks for input.
// Hard-won: f5c83878: waiters opened the database repeatedly on unrelated session changes.
// Hard-won: 8c88175f7: wait wakeups linearly searched the entire session history.
func TestAWaiterReadsNothingForOtherSessionsRevisionsAndAnswersItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		view := actorWithoutProjection()
		backend := &FakeBackend{
			liveView: &view,
			turnStates: []*TurnState{{
				Execution: core.MaterializedExecutionStateRunning{StartedAtMs: 10},
				ActiveTurn: &core.MaterializedTurn{
					CommandID:         "prompt-1",
					AcceptedOrdinal:   ptr(uint64(5)),
					TurnStartPosition: 6,
					StartedAtMs:       10,
				},
			}},
		}
		app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
			addSecondSession(snapshot)
			history, _ := snapshot.Sessions.Get("session-1")
			for index := 0; index < 6_000; index++ {
				row := *history
				row.ID = "history-" + paddedIndex(index)
				snapshot.Sessions.Push(row)
			}
		})
		reads := func() int64 { return backend.turnStateReads.Load() }
		atomic.StoreInt64(&skippedWaitPasses, 0)
		waiter := spawnWait(app, `{"return_on_input":true,"timeout_secs":600}`)
		time.Sleep(10 * time.Millisecond)
		if got := reads(); got != 1 {
			t.Fatalf("reads = %d, want 1: the first pass decides", got)
		}
		takeViewerSessionScanVisits()

		for revision := 0; revision < 50; revision++ {
			server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
				snapshot.Revision++
				other := snapshot.Sessions.Rows.GetMut("session-2")
				other.Title = "streaming " + uintText(uint64(revision))
				other.LatestEventOrdinal = uint64(revision)
			})
			time.Sleep(10 * time.Millisecond)
		}
		if got := reads(); got != 1 {
			t.Fatalf("reads = %d, want 1: other sessions' revisions read nothing", got)
		}
		if got := backend.startupReads.Load(); got != 1 {
			t.Fatalf("startup reads = %d, want 1", got)
		}
		if got := backend.reportReads.Load(); got != 1 {
			t.Fatalf("report reads = %d, want 1", got)
		}
		if got := atomic.LoadInt64(&skippedWaitPasses); got != 50 {
			t.Fatalf("skipped passes = %d, want 50: every publication woke the waiter, and none needed a decision", got)
		}
		if got := takeViewerSessionScanVisits(); got != 0 {
			t.Fatalf("scan visits = %d, want 0: unrelated revisions must not walk historical viewer rows", got)
		}
		select {
		case <-waiter:
			t.Fatal("the waiter answered before its own session changed")
		default:
		}

		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
			snapshot.Revision++
			snapshot.Sessions.Rows.GetMut("session-1").PendingElicitations = []core.ElicitationRequest{inputRequest(t)}
		})
		response, ok := answeredWithin(waiter, time.Second)
		if !ok {
			t.Fatal("the waiter answers its own session's change at once")
		}
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		if body := jsonBody(t, response); body["outcome"] != "input_required" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if got := reads(); got != 2 {
			t.Fatalf("reads = %d, want 2", got)
		}
	})
}

// paddedIndex is `{index:06}`.
func paddedIndex(index int) string {
	text := uintText(uint64(index))
	for len(text) < 6 {
		text = "0" + text
	}
	return text
}

// Hard-won: 396e2d49: a committed turn change was filtered before its viewer row changed.
func TestAWaiterAnswersADurableTurnChangeBeforeTheViewerRowChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		view := actorWithoutProjection()
		backend := &FakeBackend{
			liveView: &view,
			turnStates: []*TurnState{{
				Execution: core.MaterializedExecutionStateRunning{StartedAtMs: 10},
				ActiveTurn: &core.MaterializedTurn{
					CommandID:         "task",
					AcceptedOrdinal:   ptr(uint64(5)),
					TurnStartPosition: 6,
					StartedAtMs:       10,
				},
			}},
			summary: &core.TurnSummary{
				TurnNumber:      1,
				TurnStartedAtMs: 10,
				LastChangedAtMs: 900,
				FinalMessage:    ptr("Completed."),
				ToolCalls:       0,
			},
		}
		app, server := apiApp(t, backend, nil)
		waiter := spawnWait(app, `{"turn_id":5,"timeout_secs":600}`)
		time.Sleep(10 * time.Millisecond)
		select {
		case <-waiter:
			t.Fatal("the waiter answered while the turn ran")
		default:
		}
		backend.mu.Lock()
		backend.turnStates = []*TurnState{{
			Execution:       core.MaterializedExecutionStateIdle{},
			LastTurnOutcome: ptr(finishedChildTurn("task")),
		}}
		backend.mu.Unlock()
		backend.waitRevision.Add(1)
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { snapshot.Revision++ })
		response, ok := answeredWithin(waiter, time.Second)
		if !ok {
			t.Fatal("the committed turn ends the wait without a changed viewer row")
		}
		if body := jsonBody(t, response); body["outcome"] != "finished" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if got := backend.turnStateReads.Load(); got != 2 {
			t.Fatalf("turn state reads = %d, want 2", got)
		}
	})
}

// A child's report lands in the durable records, which republish the
// snapshot without changing the child's row. The waiter must decide again
// then, and answer with the report.
func TestAWaiterAnswersWhenItsChildSReportLands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		view := actorWithoutProjection()
		backend := &FakeBackend{
			liveView: &view,
			turnStates: []*TurnState{{
				Execution:       core.MaterializedExecutionStateIdle{},
				LastTurnOutcome: ptr(finishedChildTurn("task")),
			}},
			summary: &core.TurnSummary{
				TurnNumber:      1,
				TurnStartedAtMs: 100,
				LastChangedAtMs: 900,
				FinalMessage:    ptr("Report delivered."),
				ToolCalls:       0,
			},
			childReport: &SubagentReportRecord{HasHandback: true},
		}
		app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
			addSecondSession(snapshot)
			firstSession(snapshot).ActivityState = &core.ActivityState{Kind: core.ActivityStateIdle}
		})
		waiter := spawnWait(app, `{"turn_id":5,"timeout_secs":600}`)
		time.Sleep(10 * time.Millisecond)
		select {
		case <-waiter:
			t.Fatal("the child still owes its report")
		default:
		}

		backend.mu.Lock()
		backend.childReport = &SubagentReportRecord{
			HasHandback: true,
			Report: core.SubagentReport{
				Handback: &core.SubagentHandback{CommandID: "task", Message: "the full report", RecordedAtMs: 1},
			},
		}
		backend.mu.Unlock()
		backend.waitRevision.Add(1)
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { snapshot.Revision++ })
		response, ok := answeredWithin(waiter, time.Second)
		if !ok {
			t.Fatal("the landed report ends the wait")
		}
		body := jsonBody(t, response)
		if body["outcome"] != "finished" {
			t.Fatalf("outcome = %v", body["outcome"])
		}
		if body["final_message"] != "the full report" {
			t.Fatalf("final_message = %v", body["final_message"])
		}
		if body["report_source"] != "handback" {
			t.Fatalf("report_source = %v", body["report_source"])
		}
	})
}

// Hard-won: #1450: a harness completion without an accepted ordinal reopened the first prompt wait.
func TestHarnessCompletionAnswersStartedPromptsButNotQueuedPrompts(t *testing.T) {
	outcome := completed(20, "end_turn")
	outcome.CommandID = core.HarnessTurnID(15)
	outcome.AcceptedOrdinal = nil
	outcome.TurnStartPosition = ptr(uint64(15))
	outcome.AnsweredThrough = ptr(uint64(15))
	observation := idle(&outcome)
	observation.Activity = core.ActivityState{Kind: core.ActivityStateIdle}
	observation.StartStatus = sessionruntime.StartStatusSubmitted{TurnID: 7}
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{}) == nil {
		t.Fatal("a session wait did not end on the harness's completion")
	}
	request := sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}
	if sessionruntime.ResolveWait(&observation, &request) == nil {
		t.Fatal("a wait on the started prompt did not end on the harness's completion")
	}
	observation.LastTurnOutcome.AnsweredThrough = ptr(uint64(6))
	// Stored answers do not change when the queue changes.
	snapshot := sampleSnapshot()
	durable := TurnState{
		Execution:       core.MaterializedExecutionStateIdle{},
		LastTurnOutcome: ptr(*observation.LastTurnOutcome),
	}
	durableObservation := buildObservation(&snapshot, firstSession(&snapshot), nil, &durable, nil)
	if sessionruntime.ResolveWait(&durableObservation, &request) != nil {
		t.Fatal("a wait on prompt 7 ended on a harness turn that answered through 6")
	}
	observation.Queued = append(observation.Queued, "queued-prompt")
	if sessionruntime.ResolveWait(&observation, &request) != nil {
		t.Fatal("a wait on prompt 7 ended while it is queued")
	}
	// Hard-won: #1450 review: a queued prompt that started read as answered by the older harness turn.
	observation.Queued = nil
	observation.ActiveTurn = &core.MaterializedTurn{
		CommandID:         "queued-prompt",
		AcceptedOrdinal:   ptr(uint64(7)),
		TurnStartPosition: 21,
		StartedAtMs:       0,
	}
	if sessionruntime.ResolveWait(&observation, &request) != nil {
		t.Fatal("a wait on prompt 7 ended while it runs")
	}
}

// Hard-won: #1450 review: a wait for a running prompt ended on a queued prompt's rejection
func TestQueuedRejectionDoesNotFinishTheRunningPromptWait(t *testing.T) {
	outcome := completed(7, "error")
	outcome.AnsweredThrough = ptr(uint64(4))
	outcome.Outcome = core.TurnOutcomeKindRejected{Message: "transport failed"}
	observation := idle(&outcome)
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{TurnID: ptr(uint64(5))}) != nil {
		t.Fatal("a wait on turn 5 ended on a rejection of turn 7")
	}
	if sessionruntime.ResolveWait(&observation, &sessionruntime.WaitRequest{TurnID: ptr(uint64(7))}) == nil {
		t.Fatal("a wait on turn 7 did not end on its rejection")
	}
}

func clearedContext(acceptedOrdinal uint64, outcome core.CommandResultKind, message *string) core.CommandResult {
	return core.CommandResult{
		Owner:           core.CommandOwnerWorker,
		CommandID:       "api-clear",
		CommandKind:     "clear_context",
		Outcome:         outcome,
		Message:         message,
		AcceptedOrdinal: ptr(acceptedOrdinal),
	}
}

// A `/clear` completes without leaving a turn outcome, so a wait on the
// ordinal the relay accepted it at has only the command's own result to answer
// from. `mj prompt /clear` waits on exactly that ordinal.
// Hard-won: #1768: `mj prompt /clear` hung until its timeout because the clear left no turn outcome.
func TestAWaitOnAClearedContextAnswersFromItsCommandResult(t *testing.T) {
	request := sessionruntime.WaitRequest{TurnID: ptr(uint64(5))}
	observing := func(result core.CommandResult) sessionruntime.WaitObservation {
		observation := idle(nil)
		observation.LastCommandResult = &result
		return observation
	}

	succeeded := observing(clearedContext(5, core.CommandResultKindSucceeded, nil))
	finished := requireDecision(t, &succeeded, &request, "the clear's own result ends the wait")
	if finished.Outcome != sessionruntime.WaitOutcomeFinished {
		t.Fatalf("outcome = %s, want finished", finished.Outcome)
	}
	if finished.TurnID == nil || *finished.TurnID != 5 {
		t.Fatalf("turn_id = %v, want 5", finished.TurnID)
	}

	rejected := observing(clearedContext(5, core.CommandResultKindRejected, ptr("the session is busy")))
	refused := requireDecision(t, &rejected, &request, "a refused clear ends the wait")
	if refused.Outcome != sessionruntime.WaitOutcomeError {
		t.Fatalf("outcome = %s, want error", refused.Outcome)
	}
	if refused.Message == nil || *refused.Message != "the session is busy" {
		t.Fatalf("message = %v", refused.Message)
	}

	// An interrupted clear says why in pieces, for the wait to word.
	reason := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
	interruptedClear := clearedContext(5, core.CommandResultKindFailed, ptr(reason.English()))
	interruptedClear.Words = &reason
	interrupted := observing(interruptedClear)
	if stopped := requireDecision(t, &interrupted, &request, "an interrupted clear ends the wait"); stopped.MessageWords != &reason || *stopped.Message != reason.English() {
		t.Fatalf("message = %v in the words %v", stopped.Message, stopped.MessageWords)
	}

	// A clear still running has no result, and nothing else answers for it.
	running := idle(nil)
	if sessionruntime.ResolveWait(&running, &request) != nil {
		t.Fatal("a clear that has no result ended the wait")
	}

	// The clear's own result wins over a later prompt's outcome, which would
	// otherwise be read as the clear's ending.
	laterPrompt := observing(clearedContext(5, core.CommandResultKindSucceeded, nil))
	laterPrompt.LastTurnOutcome = ptr(completed(6, "end_turn"))
	if got := requireDecision(t, &laterPrompt, &request, "the clear and a later prompt").TurnID; got == nil || *got != 5 {
		t.Fatalf("turn_id = %v, want 5", got)
	}

	// A result for a different acceptance never answers this wait.
	other := observing(clearedContext(6, core.CommandResultKindSucceeded, nil))
	if sessionruntime.ResolveWait(&other, &request) != nil {
		t.Fatal("a result for another acceptance answered this wait")
	}
}

// The route has to read the durable result by the ordinal the caller was
// handed, and stop reading it while that ordinal still names work in flight.
// Hard-won: #1768: `mj prompt /clear` hung until its timeout because the clear left no turn outcome.
func TestAWaitOnAClearedContextReadsItsResultByAcceptanceOrdinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleSession := func(result core.CommandResult) *TurnState {
			return &TurnState{
				LastCommandResult: &result,
				Execution:         core.MaterializedExecutionStateIdle{},
			}
		}
		canTakePrompt := func(snapshot *ViewerSnapshot) {
			firstSession(snapshot).Capabilities.Prompt = true
		}
		wait := func(app http.Handler) map[string]any {
			response := postJSON(app, "/api/v1/sessions/session-1/wait", promptHeaders(), `{"turn_id":5,"timeout_secs":2}`)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			return jsonBody(t, response)
		}

		succeeded := &FakeBackend{
			turnStates: []*TurnState{idleSession(clearedContext(5, core.CommandResultKindSucceeded, nil))},
		}
		app, _ := apiApp(t, succeeded, canTakePrompt)
		body := wait(app)
		if body["outcome"] != "finished" {
			t.Fatalf("outcome = %v: %v", body["outcome"], body)
		}
		if body["turn_id"] != float64(5) {
			t.Fatalf("turn_id = %v: %v", body["turn_id"], body)
		}
		refused := &FakeBackend{
			turnStates: []*TurnState{idleSession(clearedContext(5, core.CommandResultKindRejected, ptr("the session is busy")))},
		}
		app, _ = apiApp(t, refused, canTakePrompt)
		body = wait(app)
		if body["outcome"] != "error" {
			t.Fatalf("outcome = %v: %v", body["outcome"], body)
		}
		if body["message"] != "the session is busy" {
			t.Fatalf("message = %v: %v", body["message"], body)
		}

		// The ordinal names a turn that is still running, so no result can exist
		// and the wait keeps waiting without reading the event log.
		running := &FakeBackend{
			turnStates: []*TurnState{{
				Execution: core.MaterializedExecutionStateRunning{StartedAtMs: 1},
				ActiveTurn: &core.MaterializedTurn{
					CommandID:         "api-clear",
					AcceptedOrdinal:   ptr(uint64(5)),
					TurnStartPosition: 6,
					StartedAtMs:       1,
				},
			}},
		}
		app, _ = apiApp(t, running, canTakePrompt)
		if got := wait(app)["outcome"]; got != "timeout" {
			t.Fatalf("outcome = %v, want timeout", got)
		}
	})
}

// openedRelay is `DurableRelay::open(root, "session-1", version)` over a
// temporary directory, shut down when the test ends.
func openedRelay(t *testing.T, version string) *worker.DurableRelay {
	t.Helper()
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Shutdown)
	return relay
}

// workerView is the view of a live (or lost) actor around one worker
// publication.
func workerView(materialized core.MaterializedSession, operational core.RelayOperationalState, connected bool, generation uint64, viewError *wiretypes.ViewError) client.ManagedSessionView {
	return client.ManagedSessionView{
		Connected:            connected,
		ConnectionGeneration: generation,
		Error:                viewError,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
	}
}

func TestWaitForClearWaitsForLiveSnapshotToReachCompletionFrontier(t *testing.T) {
	relay := openedRelay(t, "1.0.0")
	preClear := core.MaterializedSessionEmpty("session-1")
	preClear.AppliedEventOrdinal = 5
	preClear.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	preClear.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:         "prior-prompt",
		AcceptedOrdinal:   ptr(uint64(1)),
		TurnStartPosition: ptr(uint64(2)),
		CompletedOrdinal:  3,
		CompletedAtMs:     3,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	makeView := func(materialized core.MaterializedSession, execution core.RelayExecutionState) client.ManagedSessionView {
		operational := relay.OperationalState()
		operational.Execution = execution
		operational.ACPReady = ptr(true)
		operational.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		return workerView(materialized, operational, true, 1, nil)
	}
	liveTx, liveRx := async.NewWatch(makeView(preClear, core.RelayExecutionStateRunning))
	cleared := core.CommandResultWorker("api-clear", core.RelayCommandKindClearContext, core.CommandResultKindSucceeded, nil, nil)
	cleared.AcceptedOrdinal = ptr(uint64(5))
	backend := &FakeBackend{liveViewRx: liveRx}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
		session.Capabilities.Prompt = true
		session.IsIdle = false
		session.ChatPhase = ViewerChatPhaseRunning
	})

	waiting := spawnWait(app, `{"turn_id":5,"timeout_secs":5}`)
	if !stillWaiting(waiting, 150*time.Millisecond) {
		t.Fatal("wait must not answer from the sidecar before the live snapshot reaches completed_ordinal")
	}

	postClear := core.MaterializedSessionEmpty("session-1")
	postClear.AppliedEventOrdinal = 6
	postClear.Execution = core.MaterializedExecutionStateIdle{}
	postClear.LastCommandResult = &cleared
	if err := liveTx.Send(makeView(postClear, core.RelayExecutionStateIdle)); err != nil {
		t.Fatal(err)
	}

	response, ok := answeredWithin(waiting, 5*time.Second)
	if !ok {
		t.Fatal("wait did not resolve after live snapshot reached completed_ordinal")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if body["outcome"] != "finished" {
		t.Fatalf("outcome = %v: %v", body["outcome"], body)
	}
	if body["turn_id"] != float64(5) {
		t.Fatalf("turn_id = %v: %v", body["turn_id"], body)
	}
	if body["next"] != nil {
		t.Fatalf("stale running next state must not leak into the response: %v", body)
	}
	if waitMoreMember(body, "session", "is_idle") != true {
		t.Fatalf("is_idle = %v: %v", waitMoreMember(body, "session", "is_idle"), body)
	}
	if waitMoreMember(body, "session", "chat_phase") != "idle" {
		t.Fatalf("chat_phase = %v: %v", waitMoreMember(body, "session", "chat_phase"), body)
	}
	if waitMoreMember(body, "session", "last_turn_outcome") != nil {
		t.Fatalf("stale pre-clear last_turn_outcome must not leak into the response: %v", body)
	}
}

func TestWaitForClearDuringReconnectWaitsForDurableFrontier(t *testing.T) {
	priorPrompt := core.MaterializedTurnOutcome{
		CommandID:         "prior-prompt",
		AcceptedOrdinal:   ptr(uint64(1)),
		TurnStartPosition: ptr(uint64(2)),
		CompletedOrdinal:  3,
		CompletedAtMs:     3,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	view := actorWithoutProjection()
	backend := &FakeBackend{
		liveView: &view,
		turnStates: []*TurnState{{
			Execution:       core.MaterializedExecutionStateRunning{StartedAtMs: 1},
			LastTurnOutcome: &priorPrompt,
		}},
	}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Capabilities.Prompt = true
		session.ChatPhase = ViewerChatPhaseRunning
		session.ActivityState = &core.ActivityState{Kind: core.ActivityStateTurn, StartedAtMs: ptr(int64(1))}
	})
	waiting := spawnWait(app, `{"turn_id":5,"timeout_secs":5}`)
	if !stillWaiting(waiting, 150*time.Millisecond) {
		t.Fatal("the wait answered before the durable frontier reached the clear")
	}
	cleared := clearedContext(5, core.CommandResultKindSucceeded, nil)
	backend.mu.Lock()
	backend.turnStates = []*TurnState{{
		Execution:         core.MaterializedExecutionStateIdle{},
		LastCommandResult: &cleared,
	}}
	backend.mu.Unlock()
	backend.waitRevision.Add(1)
	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { snapshot.Revision++ })
	response, ok := answeredWithin(waiting, 5*time.Second)
	if !ok {
		t.Fatal("the wait did not resolve once the durable frontier reached the clear")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if body["outcome"] != "finished" {
		t.Fatalf("outcome = %v: %v", body["outcome"], body)
	}
	if body["turn_id"] != float64(5) {
		t.Fatalf("turn_id = %v: %v", body["turn_id"], body)
	}
	if waitMoreMember(body, "session", "last_turn_outcome") != nil {
		t.Fatalf("last_turn_outcome = %v: %v", waitMoreMember(body, "session", "last_turn_outcome"), body)
	}
	if waitMoreMember(body, "session", "chat_phase") != "idle" {
		t.Fatalf("chat_phase = %v: %v", waitMoreMember(body, "session", "chat_phase"), body)
	}
	if waitMoreMember(body, "session", "activity_state", "state") != "unknown" {
		t.Fatalf("activity_state = %v: %v", waitMoreMember(body, "session", "activity_state"), body)
	}
	if waitMoreMember(body, "next", "state") == "turn" {
		t.Fatalf("next = %v: %v", body["next"], body)
	}
}

func TestWaitPreservesMatchingJevAssessmentWhenRelayDisconnects(t *testing.T) {
	relay := openedRelay(t, "1.0.0")
	turn := core.MaterializedTurnOutcome{
		CommandID:         "prompt-5",
		AcceptedOrdinal:   ptr(uint64(5)),
		TurnStartPosition: ptr(uint64(5)),
		CompletedOrdinal:  6,
		CompletedAtMs:     6,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	makeDisconnectedView := func(assessment core.TurnAssessment) client.ManagedSessionView {
		materialized := core.MaterializedSessionEmpty("session-1")
		materialized.AppliedEventOrdinal = 6
		materialized.Execution = core.MaterializedExecutionStateIdle{}
		materialized.LastTurnOutcome = ptr(turn)
		operational := relay.OperationalState()
		operational.Execution = core.RelayExecutionStateIdle
		operational.Assessment = &assessment
		return workerView(materialized, operational, false, 1, &wiretypes.ViewError{
			Kind:    wiretypes.ViewErrorKindUnreachable,
			Message: "disconnected while Jev assessed",
		})
	}

	liveTx, liveRx := async.NewWatch(makeDisconnectedView(assessmentOf(&turn, core.StatusPending, nil)))
	backend := &FakeBackend{
		liveViewRx: liveRx,
		turnStates: []*TurnState{{
			Execution:       core.MaterializedExecutionStateIdle{},
			LastTurnOutcome: ptr(turn),
		}},
		summary: &core.TurnSummary{
			TurnNumber:      1,
			TurnStartedAtMs: 1,
			LastChangedAtMs: 6,
			FinalMessage:    ptr("Which option should I use?"),
			ToolCalls:       0,
		},
	}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
		session.Capabilities.Prompt = true
	})

	// While disconnected with a pending assessment matching the durable
	// completion, a targeted wait must stay open rather than returning finished.
	waiting := spawnWait(app, `{"turn_id":5,"timeout_secs":5}`)
	if !stillWaiting(waiting, 150*time.Millisecond) {
		t.Fatal("pending Jev assessment on disconnected snapshot must hold targeted wait")
	}

	// Once the disconnected snapshot carries an AwaitInput verdict for that
	// same completion, the wait answers input_required rather than finished.
	if err := liveTx.Send(makeDisconnectedView(assessmentOf(&turn, core.StatusAssessed, ptr(core.AssessmentActionAwaitInput)))); err != nil {
		t.Fatal(err)
	}

	response, ok := answeredWithin(waiting, 5*time.Second)
	if !ok {
		t.Fatal("wait should resolve once assessment verdict lands")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if body["outcome"] != "input_required" {
		t.Fatalf("outcome = %v: %v", body["outcome"], body)
	}
	if body["turn_id"] != float64(5) {
		t.Fatalf("turn_id = %v: %v", body["turn_id"], body)
	}
}

func TestWaitForPromptStaysOpenWhenRelayDisconnectsWithStaleRunningSnapshot(t *testing.T) {
	relay := openedRelay(t, "1.0.0")
	running := core.MaterializedSessionEmpty("session-1")
	running.AppliedEventOrdinal = 5
	running.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
	running.ActiveTurn = &core.MaterializedTurn{
		CommandID:         "prompt-5",
		AcceptedOrdinal:   ptr(uint64(5)),
		TurnStartPosition: 5,
		StartedAtMs:       1,
	}
	runningOperational := relay.OperationalState()
	runningOperational.Execution = core.RelayExecutionStateRunning
	completedTurn := core.MaterializedTurnOutcome{
		CommandID:         "prompt-5",
		AcceptedOrdinal:   ptr(uint64(5)),
		TurnStartPosition: ptr(uint64(5)),
		CompletedOrdinal:  6,
		CompletedAtMs:     6,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	liveTx, liveRx := async.NewWatch(workerView(running, runningOperational, false, 1, &wiretypes.ViewError{
		Kind:    wiretypes.ViewErrorKindUnreachable,
		Message: "disconnected before publishing completion",
	}))
	// The committed store already has the prompt completion, but the worker
	// has not published its Jev/retry resolution for it yet.
	backend := &FakeBackend{
		liveViewRx: liveRx,
		turnStates: []*TurnState{{
			Execution:       core.MaterializedExecutionStateIdle{},
			LastTurnOutcome: ptr(completedTurn),
		}},
		summary: &core.TurnSummary{
			TurnNumber:      1,
			TurnStartedAtMs: 1,
			LastChangedAtMs: 6,
			FinalMessage:    ptr("Which option should I use?"),
			ToolCalls:       0,
		},
	}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
		session.Capabilities.Prompt = true
	})

	waiting := spawnWait(app, `{"turn_id":5,"timeout_secs":5}`)
	if !stillWaiting(waiting, 150*time.Millisecond) {
		t.Fatal("targeted prompt wait must stay open while disconnected actor retains running snapshot")
	}

	// Upon reconnect, the worker publishes the completion with Jev's AwaitInput
	// verdict, which the wait must answer instead of raw finished.
	completedMaterialized := core.MaterializedSessionEmpty("session-1")
	completedMaterialized.AppliedEventOrdinal = 6
	completedMaterialized.Execution = core.MaterializedExecutionStateIdle{}
	completedMaterialized.LastTurnOutcome = ptr(completedTurn)
	completedOperational := relay.OperationalState()
	completedOperational.Execution = core.RelayExecutionStateIdle
	assessment := assessmentOf(&completedTurn, core.StatusAssessed, ptr(core.AssessmentActionAwaitInput))
	completedOperational.Assessment = &assessment
	if err := liveTx.Send(workerView(completedMaterialized, completedOperational, true, 2, nil)); err != nil {
		t.Fatal(err)
	}

	response, ok := answeredWithin(waiting, 5*time.Second)
	if !ok {
		t.Fatal("prompt wait should resolve after reconnect publishes worker verdict")
	}
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if body["outcome"] != "input_required" {
		t.Fatalf("outcome = %v: %v", body["outcome"], body)
	}
	if body["turn_id"] != float64(5) {
		t.Fatalf("turn_id = %v: %v", body["turn_id"], body)
	}
}
