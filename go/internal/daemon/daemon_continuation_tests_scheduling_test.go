// Port of mj-daemon/src/daemon/continuation/tests.rs, lines 1 to 830 (dmn-t2):
// the quota recovery scheduling tests and the update feed's endings.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// continuationLiveSessions is `live_sessions`.
func continuationLiveSessions(ids ...string) liveSessions {
	live := core.NewSnapshotMap[string, core.SessionRecord]()
	for _, id := range ids {
		live.Insert(id, runtimeTestSession(id, "workspace", core.SessionStateRunning))
	}
	return live
}

// continuationReceive is `receive`: the next update, within three seconds.
func continuationReceive(t *testing.T, updates *sessionruntime.SessionManagerUpdates) sessionruntime.SessionManagerUpdate {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	update, ok := updates.Recv(ctx)
	if !ok {
		t.Fatal("no update arrived within 3 s")
	}
	return update
}

// continuationRecoveryFor is `recovery_for`.
func continuationRecoveryFor(v *client.ManagedSessionView, retryAtMs *int64) core.QuotaRecovery {
	c := v.Snapshot.Operational.Get().Continuation
	var resetAtMs *int64
	if retryAtMs != nil {
		reset := *retryAtMs - 60_000
		resetAtMs = &reset
	}
	recovery := core.QuotaRecovery{
		UserCommandID:      *c.UserCommandID,
		CompletedCommandID: *c.CompletedCommandID,
		ProfileID:          "test",
		ResetAtMs:          resetAtMs,
		RetryAtMs:          retryAtMs,
		Submitted:          false,
	}
	setNotice(&recovery, l10n.Msg("%s", "Quota limit; waiting for reset"))
	return recovery
}

// continuationRemote is `spawn_remote_session_manager()` with one session
// target, `one`, as these tests start it.
func continuationRemote(t *testing.T) *sessionruntime.RemoteSessionManagerChannels {
	t.Helper()
	return continuationRemoteFor(t, "one")
}

func continuationRemoteFor(t *testing.T, id string) *sessionruntime.RemoteSessionManagerChannels {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{
		SessionID: id,
		Spec:      core.NewCommandSpec("unused", nil),
	}})
	return remote
}

// continuationEnvironment is the `Environment` the tests of this file build:
// every field Rust gives the same value in each test, and the ones a test
// varies left to it.
func continuationEnvironment(remote *sessionruntime.RemoteSessionManagerChannels) environment {
	return environment{
		log:         nil,
		control:     remote.Control,
		sessionGate: core.NewRecoveryGate(),
		schedules:   async.NewMutex(map[string]schedule{}),
		claim:       func(string) claim { return claimAllowed },
		live:        func() liveSessions { return continuationLiveSessions("one") },
		review:      func(string, *client.ManagedSessionView) {},
		profile:     func(string) (string, bool) { return "test", true },
		quota: func(context.Context, string, client.ManagedSessionView, bool) (plan, error) {
			return nil, errors.New("unexpected refresh")
		},
		startQuotaMove: func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error) {
			return core.MoveOutcome{}, errors.New("unexpected Move start")
		},
		childSwitchRuntime: nil,
		moveRecovery:       nil,
	}
}

// continuationRequest is `timeout(d, remote.requests.recv())`: the next
// request, or false when none arrives in time.
func continuationRequest(t *testing.T, remote *sessionruntime.RemoteSessionManagerChannels, within time.Duration) (sessionruntime.RemoteSessionRequest, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	return remote.Requests.Recv(ctx)
}

// continuationSubmit is the `let RemoteSessionRequest::Submit { .. } = request`
// of these tests.
func continuationSubmit(t *testing.T, request sessionruntime.RemoteSessionRequest, what string) sessionruntime.RemoteSessionRequestSubmit {
	t.Helper()
	submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !ok {
		t.Fatalf("expected %s, got %T", what, request)
	}
	return submit
}

// continuationFinish is the end of each of these tests: cancel the service,
// join it, and shut the session manager down.
func continuationFinish(t *testing.T, remote *sessionruntime.RemoteSessionManagerChannels, cancel context.CancelFunc, task *core.JoinHandle[async.Result[feedEnd]]) {
	t.Helper()
	cancel()
	result, err := task.Join(t.Context())
	if err != nil {
		t.Fatalf("join the continuation service: %v", err)
	}
	if result.Err != nil {
		t.Fatalf("the continuation service failed: %v", result.Err)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatalf("shut the session manager down: %v", err)
	}
}

func TestAWorkerQuotaAssessmentSchedulesRecoveryWhateverTheSpentAllowance(t *testing.T) {
	remote := continuationRemote(t)
	environment := continuationEnvironment(remote)
	environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
		return planWait{value: continuationRecoveryFor(&view, nil)}, nil
	}
	cancellation, cancel := context.WithCancel(t.Context())
	defer cancel()
	updates, task := spawnIn(environment, *remote.Updates, cancellation)
	publish := func(view client.ManagedSessionView) {
		t.Helper()
		if err := remote.Publisher.Publish(t.Context(), "one", view); err != nil {
			t.Fatal(err)
		}
	}
	publish(continuationTestView("one", false))
	continuationReceive(t, &updates)
	blocked := continuationTestView("one", true)
	operational := blocked.Snapshot.Operational.Mut()
	operational.Continuation.Attempts = 3
	operational.Continuation.Suppressed = true
	turn := blocked.Snapshot.Materialized.LastTurnOutcome
	turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: "Error"}
	turn.Diagnostic = &core.TurnDiagnostic{Message: "Subscription allowance consumed"}
	continuationQuotaAssessed(&blocked)
	publish(blocked)
	continuationReceive(t, &updates)
	request, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no quota scheduling request within 3 s")
	}
	submit := continuationSubmit(t, request, "quota scheduling")
	setRecovery, isSet := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !isSet || setRecovery.Recovery == nil || setRecovery.Recovery.RetryAtMs != nil {
		t.Fatalf("command = %#v, want a SetQuotaRecovery without a retry time", submit.Command)
	}
	if !submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated scheduling probe"}}) {
		t.Fatal("the scheduling reply was dropped")
	}
	continuationFinish(t, remote, cancel, task)
}

func TestRecoveredDeadlinesWaitResumeOrClearWithoutReclassification(t *testing.T) {
	// The "timed-" cases hold a record with a deadline. A Move that owns the
	// session (`moving`) leaves it alone and nothing fires while it runs; any
	// other owner, or a changed profile, clears it whatever the time; and once
	// the Move has ended on the same profile it fires at its deadline.
	for _, name := range []string{
		"future",
		"unknown",
		"due",
		"disabled",
		"moving",
		"moved",
		"timed-moving",
		"timed-moving-future",
		"timed-other-lifecycle",
		"timed-moved",
		"timed-move-failed",
	} {
		remote := continuationRemote(t)
		enabled := !slicesContainsString([]string{"disabled", "moving", "timed-moving", "timed-moving-future", "timed-other-lifecycle", "timed-moved"}, name)
		moving := slicesContainsString([]string{"moving", "timed-moving", "timed-moving-future", "timed-moved"}, name)
		environment := continuationEnvironment(remote)
		environment.claim = func(string) claim {
			if moving {
				return claimMove
			} else if enabled {
				return claimAllowed
			}
			return claimBlocked
		}
		environment.review = func(string, *client.ManagedSessionView) {
			t.Error("quota-blocked turn must not be reviewed")
		}
		environment.profile = func(string) (string, bool) {
			if strings.HasSuffix(name, "moved") {
				return "destination", true
			}
			return "test", true
		}
		cancellation, cancel := context.WithCancel(t.Context())
		updates, task := spawnIn(environment, *remote.Updates, cancellation)
		recovered := continuationTestView("one", true)
		var deadline *int64
		switch name {
		case "unknown", "moving", "moved":
		case "future", "timed-moving-future", "timed-other-lifecycle":
			future := core.EpochMillis() + 60_000
			deadline = &future
		default:
			past := core.EpochMillis() - 1
			deadline = &past
		}
		recovery := continuationRecoveryFor(&recovered, deadline)
		recovered.Snapshot.Operational.Mut().Continuation.QuotaRecovery = &recovery
		if err := remote.Publisher.Publish(t.Context(), "one", recovered); err != nil {
			t.Fatal(err)
		}
		continuationReceive(t, &updates)
		if slicesContainsString([]string{"future", "unknown", "moving", "timed-moving", "timed-moving-future"}, name) {
			if request, ok := continuationRequest(t, remote, 250*time.Millisecond); ok {
				t.Fatalf("%s: a request was submitted: %#v", name, request)
			}
		} else {
			request, ok := continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatalf("%s: no recovery request within 3 s", name)
			}
			submit := continuationSubmit(t, request, "guarded recovery")
			if enabled && !strings.HasSuffix(name, "moved") {
				if submit.CommandID != "quota-retry-3" {
					t.Fatalf("%s: command id = %q, want quota-retry-3", name, submit.CommandID)
				}
				if _, resume := submit.Command.(core.RelayCommandResumeAfterQuota); !resume {
					t.Fatalf("%s: command = %#v, want ResumeAfterQuota", name, submit.Command)
				}
			} else {
				cleared, isSet := submit.Command.(core.RelayCommandSetQuotaRecovery)
				if !isSet || cleared.Recovery != nil {
					t.Fatalf("%s: command = %#v, want SetQuotaRecovery clearing the record", name, submit.Command)
				}
			}
			submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated resume probe"}})
		}
		continuationFinish(t, remote, cancel, task)
	}
}

func slicesContainsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

// F18: a due recovery that the loop declines to submit is never silent. With
// a harness turn still open the loop submits nothing, and the decision log
// names the fact that refused it, once however many minutes pass.
func TestADueRecoveryThatCannotBeSubmittedSaysWhichFactRefusedIt(t *testing.T) {
	remote := continuationRemote(t)
	logDirectory := t.TempDir()
	log, err := core.DecisionLogOpen(logDirectory)
	if err != nil {
		t.Fatal(err)
	}
	environment := continuationEnvironment(remote)
	environment.log = &log
	environment.review = func(string, *client.ManagedSessionView) {
		t.Error("quota-blocked turn must not be reviewed")
	}
	cancellation, cancel := context.WithCancel(t.Context())
	defer cancel()
	updates, task := spawnIn(environment, *remote.Updates, cancellation)
	stuck := continuationTestView("one", true)
	past := core.EpochMillis() - 1
	recovery := continuationRecoveryFor(&stuck, &past)
	operational := stuck.Snapshot.Operational.Mut()
	operational.Continuation.QuotaRecovery = &recovery
	operational.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
	if err := remote.Publisher.Publish(t.Context(), "one", stuck); err != nil {
		t.Fatal(err)
	}
	continuationReceive(t, &updates)
	// Several ticks pass; nothing is submitted.
	if request, ok := continuationRequest(t, remote, 1500*time.Millisecond); ok {
		t.Fatalf("a request was submitted: %#v", request)
	}
	page, err := core.JevRead(logDirectory, "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Decisions) != 1 {
		t.Fatalf("logged %d decisions, want one for one set of reasons: %+v", len(page.Decisions), page.Decisions)
	}
	decision := page.Decisions[0]
	if decision.Kind != "quota-recovery" {
		t.Fatalf("kind = %q, want quota-recovery", decision.Kind)
	}
	if decision.Status != "deferred" {
		t.Fatalf("status = %q, want deferred", decision.Status)
	}
	if !strings.Contains(decision.Action, "a turn the harness started is open") {
		t.Fatalf("%s", decision.Action)
	}
	continuationFinish(t, remote, cancel, task)
}

// continuationSelfStarted is `self_started`: `view(id, true)` after the
// harness started a turn on its own at ordinal 10 and ended it at 12 with
// `reply`.
func continuationSelfStarted(id string, reply string) client.ManagedSessionView {
	v := continuationTestView(id, true)
	snapshot := v.Snapshot
	snapshot.Materialized.Transcript = append(snapshot.Materialized.Transcript, &core.TranscriptItem{
		StableID:        core.HarnessTurnItemPrefix + "10",
		Position:        10,
		CreatedAtMs:     10,
		LastChangedAtMs: 10,
		Body:            core.TranscriptBodySystem{Text: core.HarnessTurnText},
	})
	eleven := uint64(11)
	chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": reply}})
	if err != nil {
		panic(err)
	}
	snapshot.Materialized.Transcript = append(snapshot.Materialized.Transcript, &core.TranscriptItem{
		StableID:                  "agent:self-started",
		Position:                  11,
		LatestContentEventOrdinal: &eleven,
		CreatedAtMs:               11,
		LastChangedAtMs:           11,
		Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: false},
	})
	snapshot.Window = core.ProjectionWindowOf(&snapshot.Materialized)
	turnID := core.HarnessTurnID(10)
	operational := snapshot.Operational.Mut()
	operational.Continuation.CompletedCommandID = &turnID
	operational.Continuation.HarnessTurn = &core.HarnessCompletion{
		ID:             turnID,
		StartPosition:  10,
		SettledOrdinal: 12,
		SettledAtMs:    12,
	}
	return v
}

func TestASelfStartedTurnThatHitsTheQuotaSchedulesRecoveryAgainstItself(t *testing.T) {
	// Workers before the assessment protocol have no worker assessment, and
	// the daemon no longer classifies their turns: they are not scheduled.
	for _, protocol := range []uint32{24, 22, core.Protocol} {
		remote := continuationRemote(t)
		logDirectory := t.TempDir()
		log, err := core.DecisionLogOpen(logDirectory)
		if err != nil {
			t.Fatal(err)
		}
		environment := continuationEnvironment(remote)
		environment.log = &log
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
			return planWait{value: continuationRecoveryFor(&view, nil)}, nil
		}
		cancellation, cancel := context.WithCancel(t.Context())
		updates, task := spawnIn(environment, *remote.Updates, cancellation)
		before := continuationTestView("one", true)
		after := continuationSelfStarted("one", "You've hit your session limit · resets 1:40pm")
		// Keep the preceding prompted completion cancelled in both views.
		for _, v := range []*client.ManagedSessionView{&before, &after} {
			snapshot := v.Snapshot
			snapshot.Materialized.LastTurnOutcome.Outcome = core.TurnOutcomeKindCompleted{StopReason: "cancelled"}
			version := protocol
			snapshot.Operational.Mut().RelayProtocolVersion = &version
		}
		if err := remote.Publisher.Publish(t.Context(), "one", before); err != nil {
			t.Fatal(err)
		}
		continuationReceive(t, &updates)
		if protocol >= core.Protocol {
			continuationQuotaAssessed(&after)
		}
		if err := remote.Publisher.Publish(t.Context(), "one", after); err != nil {
			t.Fatal(err)
		}
		continuationReceive(t, &updates)
		if protocol < core.Protocol {
			if request, ok := continuationRequest(t, remote, 250*time.Millisecond); ok {
				t.Fatalf("protocol %d: a request was submitted: %#v", protocol, request)
			}
		} else {
			request, ok := continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatalf("protocol %d: no quota scheduling request within 3 s", protocol)
			}
			submit := continuationSubmit(t, request, "quota scheduling")
			if submit.CommandID != "quota-schedule-12" {
				t.Fatalf("command id = %q, want quota-schedule-12", submit.CommandID)
			}
			setRecovery, isSet := submit.Command.(core.RelayCommandSetQuotaRecovery)
			if !isSet || setRecovery.Recovery == nil || setRecovery.Recovery.CompletedCommandID != core.HarnessTurnID(10) {
				t.Fatalf("command = %#v, want a SetQuotaRecovery for the harness turn", submit.Command)
			}
			submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated scheduling probe"}})
			page, err := core.JevRead(logDirectory, "one", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Decisions) != 0 {
				t.Fatalf("only the worker owns a new assessment's diagnostic: %+v", page.Decisions)
			}
		}
		continuationFinish(t, remote, cancel, task)
	}
}

func TestADueRecoveryResumesAUsageLimitedGoalAndLeavesASpentBudgetAlone(t *testing.T) {
	for _, reason := range []string{"usage", "budget"} {
		remote := continuationRemote(t)
		environment := continuationEnvironment(remote)
		cancellation, cancel := context.WithCancel(t.Context())
		updates, task := spawnIn(environment, *remote.Updates, cancellation)
		recovered := continuationTestView("one", true)
		past := core.EpochMillis() - 1
		recovery := continuationRecoveryFor(&recovered, &past)
		operational := recovered.Snapshot.Operational.Mut()
		operational.Continuation.QuotaRecovery = &recovery
		operational.Goal.Capability = &core.GoalCapability{
			Version:       1,
			ControlMethod: "_session/goal",
			Actions:       []string{"resume"},
		}
		created := int64(100_000)
		method := "_session/goal"
		operational.Goal.Snapshot = &core.GoalSnapshot{
			Objective:     "Finish the campaign",
			Status:        "limited",
			CreatedAt:     &created,
			ControlMethod: &method,
			Details:       map[string]any{"limitReason": reason},
		}
		if err := remote.Publisher.Publish(t.Context(), "one", recovered); err != nil {
			t.Fatal(err)
		}
		continuationReceive(t, &updates)
		if reason == "budget" {
			if request, ok := continuationRequest(t, remote, 250*time.Millisecond); ok {
				t.Fatalf("only the user may continue a goal whose budget is spent: %#v", request)
			}
		} else {
			request, ok := continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("no goal resume request within 3 s")
			}
			submit := continuationSubmit(t, request, "goal resume")
			if submit.CommandID != "quota-goal-resume-3" {
				t.Fatalf("command id = %q, want quota-goal-resume-3", submit.CommandID)
			}
			control, isControl := submit.Command.(core.RelayCommandGoalControl)
			if !isControl || control.Action != core.GoalControlActionResume {
				t.Fatalf("command = %#v, want a goal resume", submit.Command)
			}
			submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated resume probe"}})
		}
		continuationFinish(t, remote, cancel, task)
	}
}

func TestDistantQuotaResetRecordsTheWaitInsteadOfSchedulingOne(t *testing.T) {
	now := int64(1_700_000_000_000)
	horizon := autoresumeHorizonMs

	atHorizon := now + horizon
	reset, retry, notice := deadline(&atHorizon, now, false)
	if reset == nil || *reset != now+horizon {
		t.Fatalf("reset = %v, want %d", reset, now+horizon)
	}
	if retry == nil || *retry != now+horizon+60_000 {
		t.Fatalf("retry = %v, want %d", retry, now+horizon+60_000)
	}
	if !strings.Contains(notice.English(), "Automatically continuing at") {
		t.Fatalf("%s", notice.English())
	}

	pastHorizon := now + horizon + 1
	reset, retry, notice = deadline(&pastHorizon, now, false)
	if reset != nil || retry != nil {
		t.Fatalf("(reset, retry) = (%v, %v), want neither", reset, retry)
	}
	if !strings.Contains(notice.English(), "more than 16 hours away") {
		t.Fatalf("%s", notice.English())
	}
	if !strings.Contains(notice.English(), "2023-11-") {
		t.Fatalf("%s", notice.English())
	}

	reset, retry, notice = deadline(nil, now, false)
	if reset != nil || retry != nil {
		t.Fatalf("(reset, retry) = (%v, %v), want neither", reset, retry)
	}
	if !strings.Contains(notice.English(), "No reliable reset time") {
		t.Fatalf("%s", notice.English())
	}
}

func TestHandoffDefersAQuotaAssessmentWithoutConsumingItsTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		calls := make(chan struct{}, 16)
		environment := continuationEnvironment(remote)
		environment.quota = func(context.Context, string, client.ManagedSessionView, bool) (plan, error) {
			calls <- struct{}{}
			return nil, errors.New("end isolated quota probe")
		}
		gate := core.NewGate()
		blocker, err := gate.Enter("accepted operation")
		if err != nil {
			t.Fatal(err)
		}
		if gate.TryClose() {
			t.Fatal("a gate with accepted work closed")
		}
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		updates, task := spawnWithGate(environment, *remote.Updates, cancellation, gate)
		assessed := continuationTestView("one", true)
		continuationQuotaAssessed(&assessed)
		if err := remote.Publisher.Publish(t.Context(), "one", assessed); err != nil {
			t.Fatal(err)
		}
		continuationReceive(t, &updates)
		select {
		case <-calls:
			t.Fatal("a quota assessment was resolved while the handoff drained")
		default:
		}
		// When the upgrading client goes away, draining lapses. No new worker
		// publication is needed to recover the refused assessment.
		blocker.Release()
		for deadline := time.Now().Add(12 * time.Second); gate.IsDraining(); {
			if time.Now().After(deadline) {
				t.Fatal("the gate still drains twelve seconds after the last blocker left")
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(30 * time.Second)
		select {
		case <-calls:
		case <-time.After(3 * time.Second):
			t.Fatal("the deferred assessment was never resolved")
		}
		if gate.IsDraining() {
			t.Fatal("the gate drains again")
		}
		continuationFinish(t, remote, cancel, task)
	})
}

// continuationIdleFeed is `idle_feed`: the update service with no sessions,
// reading updates from input.
func continuationIdleFeed(control sessionruntime.SessionManagerControl, input sessionruntime.SessionManagerUpdates, cancellation context.Context) updateFeed {
	environment := environment{
		log:         nil,
		control:     control,
		sessionGate: core.NewRecoveryGate(),
		schedules:   async.NewMutex(map[string]schedule{}),
		claim:       func(string) claim { return claimBlocked },
		live:        func() liveSessions { return core.NewSnapshotMap[string, core.SessionRecord]() },
		review:      func(string, *client.ManagedSessionView) {},
		profile:     func(string) (string, bool) { return "", false },
		quota: func(context.Context, string, client.ManagedSessionView, bool) (plan, error) {
			return nil, errors.New("unexpected quota request")
		},
		startQuotaMove: func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error) {
			return core.MoveOutcome{}, errors.New("unexpected Move start")
		},
		childSwitchRuntime: nil,
		moveRecovery:       nil,
	}
	updates, service := spawnIn(environment, input, cancellation)
	return newUpdateFeed(updates, service)
}

// A shutdown stops the continuation service, which closes the serving
// loop's update channel while the shutdown token is also ready. The feed
// must report that as a shutdown, not as a stopped session manager. The
// second round also closes the session manager's channel at the same moment,
// so the service sees both endings in one poll.
func TestShutdownEndsTheUpdateFeedWithoutReportingASessionManagerStop(t *testing.T) {
	for _, managerClosesToo := range []bool{false, true} {
		remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, input := sessionruntime.CoalescedUpdateChannel()
		cancellation, cancel := context.WithCancel(t.Context())
		feed := continuationIdleFeed(remote.Control, *input, cancellation)
		// The service has not been polled yet, so whatever is set here is
		// ready together when it first runs.
		cancel()
		if managerClosesToo {
			input.Wake.Close()
		}
		ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
		_, delivered, err := feed.next(ctx)
		stop()
		if err != nil || delivered {
			t.Fatalf("a shutdown was reported as (delivered %v, %v) (manager closed too: %v)", delivered, err, managerClosesToo)
		}
		if err := feed.join(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !managerClosesToo {
			input.Wake.Close()
		}
		if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestASessionManagerThatStopsWithoutAShutdownRequestIsAnError(t *testing.T) {
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, input := sessionruntime.CoalescedUpdateChannel()
	cancellation, cancel := context.WithCancel(t.Context())
	defer cancel()
	feed := continuationIdleFeed(remote.Control, *input, cancellation)
	input.Wake.Close()
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	_, _, err = feed.next(ctx)
	stop()
	if err == nil {
		t.Fatal("an unrequested stop is a failure")
	}
	if got := err.Error(); got != "controller daemon session manager stopped" {
		t.Fatalf("error = %q, want the session manager stop", got)
	}
	// The daemon's epilogue cancels and joins the service afterwards. The
	// failure was already reported, so the join does not repeat it.
	cancel()
	if err := feed.join(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
