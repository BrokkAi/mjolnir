// Port of the child status tests of mj-daemon/src/server_runtime/api/tests.rs.

package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// settledChildProgress is `ChildProgress::settled`: a child whose last turn
// answered everything asked and ended normally, with this report.
func settledChildProgress(report core.ReportState) childProgress {
	one := uint64(1)
	return childProgress{
		reportView:           childReportSelectionUnloaded{},
		LastCompletedOrdinal: &one,
		Report:               report,
		state:                childStateNoFailure{},
	}
}

// childProgressFromCommitted is the test-only `child_progress`: one child's
// progress from the writer's coherent committed records.
func childProgressFromCommitted(committed *store.CommittedState, childID string, liveness *core.Liveness) childProgress {
	subagent, _ := committed.State.Subagents.Get(childID)
	recorded := core.SubagentReport{}
	if report := committed.SubagentReports.GetShared(childID); report != nil {
		recorded = *report
	}
	var active *core.MaterializedTurn
	var last *core.MaterializedTurnOutcome
	var failedMessage *string
	if turn := committed.Turns.GetShared(childID); turn != nil {
		active, last = turn.State.ActiveTurn, turn.State.LastTurnOutcome
		failedMessage = turn.FailedMessage
	}
	var wakeError *string
	if session := committed.State.Sessions.GetShared(childID); session != nil {
		if message, found := childWakeError(session); found {
			wakeError = &message
		}
	}
	return assembleChildProgress(childProgressFacts{
		handbackTool:   subagent.HandbackTool,
		report:         &recorded,
		active:         active,
		last:           last,
		wakeError:      wakeError,
		failureMessage: failedMessage,
	}, liveness)
}

func finishedTurnOutcome(commandID string) core.MaterializedTurnOutcome {
	accepted, start := uint64(3), uint64(3)
	return core.MaterializedTurnOutcome{
		CommandID:         commandID,
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &start,
		CompletedOrdinal:  9,
		CompletedAtMs:     1,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
}

func idleChildSummary(agentMessage *string, followsUser bool, ordinal uint64) core.MaterializedSessionSummary {
	return core.MaterializedSessionSummary{
		SessionID:                         "child",
		AppliedEventOrdinal:               ordinal,
		Execution:                         core.MaterializedExecutionStateIdle{},
		LastAgentMessage:                  agentMessage,
		LastAgentMessageFollowsLastUser:   followsUser,
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
}

func textPtr(text string) *string { return &text }

type childStatusResult struct {
	state    string
	output   *string
	finished bool
}

func statusOf(record *core.SessionRecord, summary *core.MaterializedSessionSummary, start sessionruntime.StartStatus, finishedTurnMessage *string, closing bool, progress *childProgress) childStatusResult {
	state, output, finished := subagentStatus(record, summary, start, finishedTurnMessage, closing, progress)
	return childStatusResult{state, output, finished}
}

func equalOutput(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func TestAChildWhoseCloseIsRunningIsNotFinishedUntilTheCloseIs(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := idleChildSummary(textPtr("the child's report"), true, 4)
	settled := settledChildProgress(core.ReportStateFallback{})

	got := statusOf(&record, &summary, nil, nil, false, &settled)
	if got.state != "completed" || !equalOutput(got.output, textPtr("the child's report")) || !got.finished {
		t.Fatalf("an idle child nobody is closing is finished: %+v", got)
	}

	got = statusOf(&record, &summary, nil, nil, true, &settled)
	if got.state != "stopping" {
		t.Fatalf("state = %q, want stopping", got.state)
	}
	if got.output != nil {
		t.Fatalf("output = %q, want none", *got.output)
	}
	if got.finished {
		t.Fatal("a wait must keep following a child whose close is still running")
	}

	// A child whose start failed is terminal, but it is not gone either while
	// its close runs; its cause was already reported to the parent before it
	// asked for the close.
	failed := sessionruntime.StartStatusFailed{Message: "model is unavailable"}
	if statusOf(&record, &summary, failed, nil, true, &settled).finished {
		t.Fatal("a failed child is still being torn down while its close runs")
	}

	// The close finished: the record settled, and the flag the daemon clears
	// just after it is no longer allowed to hold the wait open.
	record.State = core.SessionStateStopped
	got = statusOf(&record, &summary, nil, nil, true, &settled)
	if got.state != "stopped" || got.output != nil || !got.finished {
		t.Fatalf("a record that already settled to stopped ends the wait: %+v", got)
	}
}

// When a child's startup failed, the record holds the reason and the
// follow-up holds only the symptom: that the session would not take a first
// prompt. The parent model must read the reason, which is what #1065 could
// not do.
// Hard-won: d8501891: wait and list_agents replaced the recorded startup cause with a misleading symptom.
func TestAFailedChildReportsTheStartupCauseRatherThanTheSymptom(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateError
	record.LastError = textPtr("sub-agent startup failed: the worker process is gone; it reached the startup step " +
		"\"review-baseline\"")
	status := sessionruntime.StartStatusFailed{Message: "session child is Error and will not take a first prompt"}
	settled := settledChildProgress(core.ReportStateFallback{})

	got := statusOf(&record, nil, status, nil, false, &settled)

	if got.state != "error" {
		t.Fatalf("state = %q, want error", got.state)
	}
	if !got.finished {
		t.Fatal("a failed child is terminal")
	}
	if !equalOutput(got.output, record.LastError) {
		t.Fatalf("output = %v, want the recorded cause %q", got.output, *record.LastError)
	}
}

// Closing a child whose launch failed clears the launch failure from its
// record. Its failed first prompt then stood in for it: `list_agents` kept
// showing `error` after `close` returned, and the parent was told about a
// second failure. A closed child is stopped.
// Hard-won: #1321: a closed child whose first prompt had failed stayed `error` and notified its parent again.
func TestAClosedChildWhoseFirstPromptFailedIsStopped(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateStopped
	record.LastError = nil
	status := sessionruntime.StartStatusFailed{Message: "session child is StartupCleanup before its hand-off"}
	settled := settledChildProgress(core.ReportStateFallback{})

	got := statusOf(&record, nil, status, nil, false, &settled)
	if got.state != "stopped" || got.output != nil || !got.finished {
		t.Fatalf("a closed child is stopped: %+v", got)
	}

	// A failed resume also leaves the record stopped, but keeps its reason;
	// that child still reports the failure.
	record.LastError = textPtr("resume failed: the target is gone")
	got = statusOf(&record, nil, status, nil, false, &settled)
	if got.state != "error" {
		t.Fatalf("state = %q, want error", got.state)
	}
	if !got.finished {
		t.Fatal("a failed resume is terminal")
	}
}

func TestAChildsReportDecidesWhetherAnIdleChildIsFinished(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := idleChildSummary(textPtr("Done."), true, 4)
	status := func(report core.ReportState) childStatusResult {
		progress := settledChildProgress(report)
		return statusOf(&record, &summary, nil, textPtr("Done."), false, &progress)
	}

	got := status(core.ReportStatePending{Remind: true})
	if got.state != "running" || got.finished {
		t.Fatalf("a child that owes its report is still running: %+v", got)
	}
	if source, found := reportSource(got.state, core.ReportStatePending{Remind: true}); found {
		t.Fatalf("a running child has no report source, got %q", source)
	}

	delivered := core.ReportStateDelivered{Message: "the full report"}
	got = status(delivered)
	if got.state != "completed" || !equalOutput(got.output, textPtr("the full report")) || !got.finished {
		t.Fatalf("a delivered report finishes the child: %+v", got)
	}
	if source, found := reportSource(got.state, delivered); !found || source != "handback" {
		t.Fatalf("report source = %q, %v, want handback", source, found)
	}

	got = status(core.ReportStateFallback{})
	if !equalOutput(got.output, textPtr("Done.")) {
		t.Fatalf("output = %v, want Done.", got.output)
	}
	if source, found := reportSource(got.state, core.ReportStateFallback{}); !found || source != "last_message" {
		t.Fatalf("report source = %q, %v, want last_message", source, found)
	}
}

func TestAChildIsDoneOnlyWhenItsNewestPromptIsAnsweredAndSaysHowItFailed(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := idleChildSummary(nil, false, 4)
	type failure struct{ state, reason string }
	progress := func(awaited, answered *uint64, failed *failure) childProgress {
		var lastCompleted *uint64
		var answer *core.MaterializedTurnOutcome
		if answered != nil {
			ordinal := *answered + 1
			lastCompleted = &ordinal
			turn := finishedTurnOutcome("task")
			accepted := *answered
			turn.AcceptedOrdinal = &accepted
			answer = &turn
		}
		var state childState = childStateNoFailure{}
		if failed != nil {
			state = childStateFailed{state: failed.state, reason: failed.reason, providerFailure: false}
		}
		return childProgress{
			reportView:           childReportSelectionUnloaded{},
			LastCompletedOrdinal: lastCompleted,
			Report:               core.ReportStateFallback{},
			AwaitedOrdinal:       awaited,
			Answer:               answer,
			state:                state,
		}
	}
	status := func(start sessionruntime.StartStatus, progress childProgress) childStatusResult {
		return statusOf(&record, &summary, start, nil, false, &progress)
	}
	ordinal := func(value uint64) *uint64 { return &value }

	// The first prompt was accepted as turn 20; no turn has finished yet.
	got := status(sessionruntime.StartStatusSubmitted{TurnID: 20}, progress(nil, nil, nil))
	if got.state != "running" || got.output != nil || got.finished {
		t.Fatalf("an accepted first prompt keeps the child running: %+v", got)
	}
	// The same, known from the store after the start follow-up is forgotten.
	got = status(nil, progress(ordinal(20), nil, nil))
	if got.state != "running" || got.output != nil || got.finished {
		t.Fatalf("an awaited prompt keeps the child running: %+v", got)
	}
	// A follow-up prompt the finished turn is older than.
	if status(nil, progress(ordinal(45), ordinal(20), nil)).finished {
		t.Fatal("a follow-up prompt the finished turn is older than is unanswered")
	}
	// Answered, and the turn hit a usage limit.
	got = status(nil, progress(ordinal(20), ordinal(20), &failure{"failed", "You've hit your usage limit."}))
	if got.state != "failed" || !equalOutput(got.output, textPtr("You've hit your usage limit.")) || !got.finished {
		t.Fatalf("an answered failed turn reports its failure: %+v", got)
	}
	if source, found := reportSource("failed", core.ReportStateFallback{}); found {
		t.Fatalf("a failed child has no report source, got %q", source)
	}
}

// #1160: a Codex child whose profile could not sign in died on its first
// request, and `wait` handed its parent the error text as the child's report.
// The parent concluded the profile was dead. The answer now says the turn
// failed, which profile's login was refused, and what fixes it.
// Hard-won: 1b077959: refused child credentials were reported as task output without naming the broken profile.
func TestAChildWhoseLoginWasRefusedFailsNamingItsProfileAndTheFix(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateRunning
	summary := idleChildSummary(textPtr("Your access token could not be refreshed. Please log out and sign in again."), true, 4)
	lastCompleted, awaited, accepted := uint64(21), uint64(20), uint64(20)
	turn := finishedTurnOutcome("task")
	turn.AcceptedOrdinal = &accepted
	progress := childProgress{
		reportView:           childReportSelectionUnloaded{},
		LastCompletedOrdinal: &lastCompleted,
		Report:               core.ReportStateFallback{},
		AwaitedOrdinal:       &awaited,
		Answer:               &turn,
		state:                childStateRefused{profileID: "codex4"},
	}
	expected := "profile codex4: the provider refused this login (not a task error); it stays unavailable until repaired with `mj login --profile codex4`, then spawn again"

	got := statusOf(&record, &summary, nil, nil, false, &progress)
	if got.state != "failed" || !equalOutput(got.output, &expected) || !got.finished {
		t.Fatalf("a refused login fails the child naming the fix: %+v", got)
	}
	entry := apiValueObject(waitAgentEntry("child", got.state, got.output, got.finished, &progress, false))
	assertMember(t, entry, "state", "failed")
	assertMember(t, entry, "output", expected)
	assertMember(t, entry, "report_source", nil)
	assertMember(t, entry, "failure", jsonvalue.Object{
		{Key: "kind", Value: "login_invalid"},
		{Key: "profile_id", Value: "codex4"},
	})

	// A report the child did hand back is still its report.
	delivered := progress
	delivered.Report = core.ReportStateDelivered{Message: "done"}
	got = statusOf(&record, &summary, nil, nil, false, &delivered)
	if got.state != "completed" || !equalOutput(got.output, textPtr("done")) || !got.finished {
		t.Fatalf("a handed back report is still the report: %+v", got)
	}
}

func assertMember(t *testing.T, entry *jsonvalue.Object, key string, want any) {
	t.Helper()
	got, found := entry.Get(key)
	if !found {
		t.Fatalf("entry has no %q: %v", key, *entry)
	}
	if !jsonvalue.Equal(got, want) {
		t.Fatalf("entry[%q] = %v, want %v", key, got, want)
	}
}

// A last message that stands in for a missing handback has no bound, so the
// wait cuts it and tells the parent how to get the rest; every entry names
// the child's report directory.
// Hard-won: cc7e6a2a: large handbacks were inlined into wait and caused repeated context-heavy polling.
func TestAWaitEntryBoundsItsOutputAndNamesTheReportDirectory(t *testing.T) {
	progress := settledChildProgress(core.ReportStateFallback{})
	progress.ReportDir = textPtr("/workspace/p/.mj-agents/c1")
	long := strings.Repeat("y", core.MaxHandbackChars+10)
	entry := apiValueObject(waitAgentEntry("c1", "completed", &long, true, &progress, false))
	assertMember(t, entry, "truncated", true)
	assertMember(t, entry, "report_dir", "/workspace/p/.mj-agents/c1")
	assertMember(t, entry, "report_source", "last_message")
	output, _ := entry.Get("output")
	text, ok := output.(string)
	if !ok {
		t.Fatalf("output is not a string: %v", output)
	}
	if !strings.Contains(text, "10 more characters") || !strings.Contains(text, "send_message") {
		t.Fatalf("a cut output says how much was cut and how to read the rest: %q", text)
	}

	done := "done"
	delivered := settledChildProgress(core.ReportStateDelivered{Message: "done"})
	short := apiValueObject(waitAgentEntry("c1", "completed", &done, true, &delivered, false))
	assertMember(t, short, "output", "done")
	if _, found := short.Get("truncated"); found {
		t.Fatalf("a short output is not marked truncated: %v", *short)
	}
	assertMember(t, short, "report_source", "handback")
}

func TestStartupCleanupIsUnfinishedEvenAfterStartupDeliveryFailed(t *testing.T) {
	record := store.CheckpointTestSession("child")
	record.State = core.SessionStateStartupCleanup
	record.LastError = textPtr("launch cancelled; cleanup failed: host unreachable")
	status := sessionruntime.StartStatusFailed{Message: "startup refused"}
	settled := settledChildProgress(core.ReportStateFallback{})

	got := statusOf(&record, nil, status, nil, false, &settled)

	if got.state != "stopping" {
		t.Fatalf("state = %q, want stopping", got.state)
	}
	if !equalOutput(got.output, record.LastError) {
		t.Fatalf("output = %v, want the recorded error", got.output)
	}
	if got.finished {
		t.Fatal("a child in startup cleanup is not finished")
	}
}

func TestChildProgressUsesThePublishedTurnAndReportTogether(t *testing.T) {
	committed := store.CommittedState{}
	startPosition, accepted := uint64(8), uint64(7)
	turn := core.MaterializedTurnOutcome{
		CommandID:         "task",
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &startPosition,
		CompletedOrdinal:  12,
		CompletedAtMs:     10,
		Outcome:           core.TurnOutcomeKindInterrupted{Reason: nil, Message: "worker stopped"},
	}
	committed.Turns.InsertShared("child", store.CommittedTurn{
		State:         store.MaterializedTurnState{Execution: core.MaterializedExecutionStateIdle{}, ActiveTurn: nil, LastTurnOutcome: &turn},
		FailedMessage: textPtr("owned failure details"),
	})
	awaited := uint64(15)
	committed.SubagentReports.InsertShared("child", core.SubagentReport{AwaitedOrdinal: &awaited, ReportDir: textPtr("/reports/child")})
	known := core.Liveness{Known: true}
	progress := childProgressFromCommitted(&committed, "child", &known)
	if progress.FinishedSpan == nil || progress.FinishedSpan.V0 != 8 || progress.FinishedSpan.V1 != 12 {
		t.Fatalf("finished span = %v, want (8, 12)", progress.FinishedSpan)
	}
	if progress.Answer == nil || !progress.Answer.Answers(7) {
		t.Fatal("the answer owns the prompt accepted as 7")
	}
	if !progress.awaitingPrompt(nil) {
		t.Fatal("an older completed turn cannot answer the new prompt")
	}
	if !equalOutput(progress.failureMessage, textPtr("owned failure details")) {
		t.Fatalf("failure message = %v", progress.failureMessage)
	}
	if !equalOutput(progress.ReportDir, textPtr("/reports/child")) {
		t.Fatalf("report dir = %v", progress.ReportDir)
	}
	harness := *committed.Turns.GetShared("child")
	outcome := *harness.State.LastTurnOutcome
	outcome.CommandID = "harness-turn-20"
	outcome.AcceptedOrdinal = nil
	twenty := uint64(20)
	outcome.TurnStartPosition = &twenty
	harness.State.LastTurnOutcome = &outcome
	committed.Turns.InsertShared("child", harness)
	harnessProgress := childProgressFromCommitted(&committed, "child", &known)
	if !harnessProgress.awaitingPrompt(nil) {
		t.Fatal("a harness turn does not answer the new prompt")
	}
	fourteen := uint64(14)
	answered := outcome
	answered.AnsweredThrough = &fourteen
	harness.State.LastTurnOutcome = &answered
	committed.Turns.InsertShared("child", harness)
	answeredProgress := childProgressFromCommitted(&committed, "child", &known)
	if !answeredProgress.awaitingPrompt(nil) {
		t.Fatal("a harness turn answering through 14 does not answer prompt 15")
	}
	if other := childProgressFromCommitted(&committed, "other", &known).failureMessage; other != nil {
		t.Fatalf("another child's failure message = %q, want none", *other)
	}
}
