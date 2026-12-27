// Port of mj-session-runtime/src/session_manager/tests.rs: the tests of the
// session actor, its channels and the request order (those that need no
// worker process; the ones that run a stand-in relay are in
// session_manager_relay_test.go).

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Hard-won: 8bf21ad0: A definite relay refusal must not return as an unconfirmed delivery or leak its error chain.
func TestAFinalRejectionTellsTheSubmitterOnlyTheRelaysReason(t *testing.T) {
	rejected := fmt.Errorf("relay 2.20.0 could not perform submit: %w", &RelayRejected{
		Err: core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, "/clear requires an idle session", false, nil),
	})
	failure := SubmitFailureOf(rejected)
	if failure.Failure.Unconfirmed {
		t.Fatal("a final rejection is not unconfirmed")
	}
	if failure.Code == nil || *failure.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %v, want InvalidState", failure.Code)
	}
	if failure.Failure.Message != "/clear requires an idle session" {
		t.Fatalf("message = %q", failure.Failure.Message)
	}

	lost := fmt.Errorf("relay 2.20.0 could not perform submit: %w", errors.New("connection reset"))
	failure = SubmitFailureOf(lost)
	if !failure.Failure.Unconfirmed {
		t.Fatal("a lost reply is unconfirmed")
	}
	if !strings.Contains(failure.Failure.Message, "connection reset") {
		t.Fatalf("message = %q", failure.Failure.Message)
	}
}

// Hard-won: #1186: A command that never connected to the parked worker must be retryable as definitely unsent.
func TestASubmitThatNeverReachedTheWorkerIsADefiniteFailure(t *testing.T) {
	neverSent := fmt.Errorf("%w: %w", NotSent{}, errors.New("connect worker socket: No such file or directory"))
	if SubmitFailureOf(neverSent).Failure.Unconfirmed {
		t.Fatal("a command that was never sent is a definite failure")
	}
	lostReply := errors.New("relay connection closed while awaiting a reply")
	if !SubmitFailureOf(lostReply).Failure.Unconfirmed {
		t.Fatal("a lost reply is unconfirmed")
	}
}

// `/effort` followed by a prompt has to reach the relay that way round, or
// the prompt runs under the old setting. A bridge that spawns every request
// concurrently loses that, so the order is pinned here: the first request is
// held up, and the second must not overtake it.
//
// Hard-won: 0db1a867: A prompt must not overtake its preceding /effort update on the same relay.
func TestOneSessionKeepsItsRequestsInTheOrderTheyWereMade(t *testing.T) {
	var mu sync.Mutex
	var observed []string
	release := make(chan struct{})
	order := NewSessionRequestOrder()

	for _, commandID := range []string{"first", "second", "third"} {
		request, _ := smOrderingRequest("session-a", commandID)
		order.Dispatch(request, func(_ context.Context, request RemoteSessionRequest) {
			commandID := request.(RemoteSessionRequestSubmit).CommandID
			// Only the first request waits. If the order were lost, the other
			// two would finish while it is held.
			if commandID == "first" {
				<-release
			}
			mu.Lock()
			observed = append(observed, commandID)
			mu.Unlock()
		})
	}

	// Nothing may run while the first request is held. Yield generously: the
	// point is that the later requests never get to run, not that they have
	// not been scheduled yet.
	for range 64 {
		runtime.Gosched()
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if len(observed) != 0 {
		t.Fatalf("a later request overtook the one being held: %v", observed)
	}
	mu.Unlock()

	close(release)
	smEventually(t, 5*time.Second, "every request ran", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(observed) == 3
	})
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"first", "second", "third"}; !equalStrings(observed, want) {
		t.Fatalf("observed = %v, want %v", observed, want)
	}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// Ordering is per session: one session waiting on a slow relay must not hold
// up another session's prompt.
func TestDifferentSessionsStillOverlap(t *testing.T) {
	var mu sync.Mutex
	var finished []string
	release := make(chan struct{})
	order := NewSessionRequestOrder()

	slow, _ := smOrderingRequest("session-a", "slow")
	order.Dispatch(slow, func(context.Context, RemoteSessionRequest) {
		<-release
		mu.Lock()
		finished = append(finished, "slow")
		mu.Unlock()
	})
	fast, _ := smOrderingRequest("session-b", "fast")
	order.Dispatch(fast, func(context.Context, RemoteSessionRequest) {
		mu.Lock()
		finished = append(finished, "fast")
		mu.Unlock()
	})

	smEventually(t, 5*time.Second, "the other session ran while the first was held", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(finished) > 0
	})
	mu.Lock()
	if !equalStrings(finished, []string{"fast"}) {
		t.Fatalf("finished = %v, want [fast]", finished)
	}
	mu.Unlock()

	close(release)
	smEventually(t, 5*time.Second, "the held request ran once released", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(finished) == 2
	})
}

func TestRequestQueueRefusesOverloadWithoutBlockingAnotherSession(t *testing.T) {
	order := NewSessionRequestOrder()
	release := make(chan struct{})
	first, _ := smOrderingRequest("slow", "first")
	order.Dispatch(first, func(context.Context, RemoteSessionRequest) { <-release })
	for range 31 {
		queued, _ := smOrderingRequest("slow", "queued")
		order.Dispatch(queued, func(context.Context, RemoteSessionRequest) {})
	}
	excess, refused := smOrderingRequest("slow", "excess")
	order.Dispatch(excess, func(context.Context, RemoteSessionRequest) { panic("refused request ran") })
	answer := smMustRecv(t, refused, time.Second, "the refusal")
	if answer.Failure == nil {
		t.Fatal("the excess request was accepted")
	}
	if answer.Failure.Unconfirmed {
		t.Fatal("a refusal is not unconfirmed")
	}
	if !strings.Contains(answer.Failure.Message, "queue is full") {
		t.Fatalf("message = %q", answer.Failure.Message)
	}
	done := make(chan struct{})
	independent, _ := smOrderingRequest("other", "independent")
	order.Dispatch(independent, func(context.Context, RemoteSessionRequest) { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the other session was blocked")
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := order.Drain(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDispatcherDrainsAfterDisconnectAndReleasesPanickedStreams(t *testing.T) {
	order := NewSessionRequestOrder()
	release := make(chan struct{})
	panics, _ := smOrderingRequest("one", "panics")
	order.Dispatch(panics, func(context.Context, RemoteSessionRequest) {
		<-release
		panic("request panic fixture")
	})
	done := make(chan struct{})
	following, _ := smOrderingRequest("one", "following")
	order.Dispatch(following, func(context.Context, RemoteSessionRequest) { close(done) })
	// Closing the bridge must not abandon already admitted mutations.
	order.Close()
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the request behind a panicked one never ran")
	}
}

// Hard-won: be7c009d: A failed worker must back off so reconnect logs cannot flood the live terminal.
func TestReconnectDelayBacksOffAndStopsAtTheCeiling(t *testing.T) {
	for _, test := range []struct {
		failures uint32
		want     time.Duration
	}{
		{1, reconnectInterval},
		{2, 2 * time.Second},
		{4, 8 * time.Second},
		{6, reconnectBackoffCeiling},
		{^uint32(0), reconnectBackoffCeiling},
	} {
		if got := ReconnectDelay(test.failures); got != test.want {
			t.Errorf("ReconnectDelay(%d) = %v, want %v", test.failures, got, test.want)
		}
	}
}

// Hard-won: #1037: A request-only sub-agent update must reach the drain before the worker socket ceiling.
func TestANewSubagentRequestPublishesWithoutATranscriptChange(t *testing.T) {
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updatesTx, updatesRx := CoalescedUpdateChannel()

	// Establish a baseline view and drain its first-publish notification.
	PublishView("session-1", smViewAtOrdinal(7), viewTx, updatesTx)
	if _, ok := updatesRx.TryRecv(); !ok {
		t.Fatal("the first view is news")
	}
	viewRx.BorrowAndUpdate()

	// A second view identical to the baseline except for a queued sub-agent
	// request: the exact shape that arrives from the subagents.json poll with
	// no coincident relay event (e.g. one that survives a daemon restart). It
	// must still reach the drain, or its `serve_one` waits to the ceiling.
	withRequest := smViewAtOrdinal(7)
	withRequest.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{smSubagentListRequest("req-1")})

	PublishView("session-1", withRequest, viewTx, updatesTx)

	if changed, err := viewRx.HasChanged(); err != nil || !changed {
		t.Fatalf("a newly queued sub-agent request is a real change: changed=%v err=%v", changed, err)
	}
	update, ok := updatesRx.TryRecv()
	if !ok {
		t.Fatal("the new sub-agent request must reach the drain")
	}
	if !core.ValueEqual(update.View, withRequest) {
		t.Fatalf("update view = %+v, want %+v", update.View, withRequest)
	}
}

func TestPublishingRelayStateThatMovedWithoutTheFrontierNotifiesWatchers(t *testing.T) {
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updatesTx, updatesRx := CoalescedUpdateChannel()
	PublishView("session-1", smViewAtOrdinal(7), viewTx, updatesTx)
	updatesRx.TryRecv()
	viewRx.BorrowAndUpdate()

	view := smViewAtOrdinal(7)
	view.Snapshot.Operational.Mut().Execution = core.RelayExecutionStateRunning
	PublishView("session-1", view, viewTx, updatesTx)

	if changed, err := viewRx.HasChanged(); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, ok := updatesRx.TryRecv(); !ok {
		t.Fatal("watchers were not notified")
	}
}

// A background task settling while nothing runs means the harness will open a
// turn of its own. A held child's wake waits for that turn, so the observation
// carries the end of the window in which it can still open; once the window
// has passed without one, nothing is imminent and the wake may go out.
// The worker decides whether a turn is imminent, so a clock far from this
// host's changes nothing the daemon concludes from it.
func TestAWorkersImminentTurnSurvivesClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{10 * time.Minute, -10 * time.Minute} {
		relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
		workerNow := time.Now().Add(skew).UnixMilli()
		for _, imminent := range []bool{true, false} {
			view := smViewAtOrdinal(7)
			state := *view.Snapshot.Operational.Get()
			state.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
			state.IdleSinceMs = &workerNow
			state.LastACPActivityAtMs = &workerNow
			state.TurnImminent = imminent
			attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest"}, smReply(core.RelayResponsePayloadAttached{State: state, ThroughDigest: "digest"}))
			if err != nil {
				t.Fatal(err)
			}
			view.Snapshot.Operational = attachment.State
			observation, ok := DelegationObservationFromView(&view)
			if !ok || observation.TurnImminent != imminent {
				t.Fatalf("skew %v, imminent %v: observation = %+v", skew, imminent, observation)
			}
			upgrade := core.NewIdleContext(core.HarnessKindClaude, core.WorkerReplacementAutomaticUpgrade)
			if idle := attachment.State.Get().IdleFor(&upgrade).IsIdle(); idle == imminent {
				t.Fatalf("skew %v, imminent %v: replaceable = %v", skew, imminent, idle)
			}
			want := core.DashboardIdleIdle
			if imminent {
				want = core.DashboardIdleBusy
			}
			if got := attachment.State.Get().DashboardIdle(core.HarnessKindClaude); got.State != want {
				t.Fatalf("skew %v, imminent %v: dashboard = %+v", skew, imminent, got)
			}
		}
	}
}

// The worker decides when a held child has waited long enough, so a clock far
// from this host's neither ends the hold early nor keeps it open.
func TestAWorkersHoldSurvivesClockSkew(t *testing.T) {
	relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
	for _, skew := range []time.Duration{40 * time.Minute, -40 * time.Minute} {
		workerNow := time.Now().Add(skew).UnixMilli()
		for _, waitedOut := range []bool{true, false} {
			view := smViewAtOrdinal(7)
			state := *view.Snapshot.Operational.Get()
			state.WorkLiveness = &core.WorkLiveness{CompletedOrdinal: 20, Alive: 1, CheckedAtMs: uint64(workerNow), WaitedOut: &waitedOut}
			attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest"}, smReply(core.RelayResponsePayloadAttached{State: state, ThroughDigest: "digest"}))
			if err != nil {
				t.Fatal(err)
			}
			view.Snapshot.Operational = attachment.State
			observation, ok := DelegationObservationFromView(&view)
			if !ok {
				t.Fatal("the view has no observation")
			}
			turn := core.MaterializedTurnOutcome{CommandID: core.HandbackReminderCommandID(10), CompletedOrdinal: 20, CompletedAtMs: workerNow,
				Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
			held, ok := core.ReportStateOf(true, &core.SubagentReport{}, &turn, &core.Liveness{Known: true, Liveness: observation.WorkLiveness}, nil, core.EpochMillis()).(core.ReportStateHeld)
			if !ok || (held.FollowUp != nil) != waitedOut {
				t.Fatalf("skew %v, waited out %v: held = %+v", skew, waitedOut, held)
			}
		}
	}
}

// A worker that sends its time with each attach answer has its harness clock
// read on this host's clock, so the time since the harness last sent anything
// is the same however far apart the two clocks are.
func TestActivityTimesSurviveClockSkew(t *testing.T) {
	const silentMs = 5 * 60 * 1000
	// withStarts is state with everything that can be running begun at at.
	withStarts := func(state core.RelayOperationalState, at int64) core.RelayOperationalState {
		state.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "prompt", StartedAtMs: at}
		state.HarnessTurn = &core.HarnessTurn{StartedAtMs: at}
		// Not a start: a deadline, moved by the same amount.
		state.CapacityRetry = &core.CapacityRetry{Attempt: 1, RetryAtMs: at}
		state.ActivityTurnStartedAtMs = &at
		state.CurrentStepStartedAtMs = &at
		state.ForegroundToolStartedAtMs = &at
		state.ToolsInFlight = []core.InFlightToolCall{{ToolCallID: "tool", StartedAtMs: at}}
		state.BackgroundCommands = []core.BackgroundCommand{{ID: "task", StartedAtMs: at}}
		state.ActiveAgentTerminals = []core.ActiveAgentTerminal{{TerminalID: "terminal", StartedAtMs: at}}
		state.ActiveUserShells = []core.ActiveUserShell{{CommandID: "shell", StartedAtMs: &at}, {CommandID: "queued"}}
		return state
	}
	starts := func(state core.RelayOperationalState) map[string]int64 {
		activity := state.ActivityState()
		times := map[string]int64{
			"prompt": state.ActivePrompt.StartedAtMs, "harness turn": state.HarnessTurn.StartedAtMs,
			"retry deadline": state.CapacityRetry.RetryAtMs,
			"retained turn":  *state.ActivityTurnStartedAtMs, "step": *state.CurrentStepStartedAtMs,
			"foreground tool": *state.ForegroundToolStartedAtMs, "tool": state.ToolsInFlight[0].StartedAtMs,
			"background": state.BackgroundCommands[0].StartedAtMs, "terminal": state.ActiveAgentTerminals[0].StartedAtMs,
			"shell": *state.ActiveUserShells[0].StartedAtMs, "activity": *activity.LastKnownState().StartedAtMs,
		}
		if state.ActiveUserShells[1].StartedAtMs != nil {
			t.Fatal("a shell that has not started was given a start")
		}
		return times
	}
	digest := "state"
	for _, skew := range []time.Duration{0, time.Hour, -time.Hour} {
		relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
		workerNow := time.Now().Add(skew).UnixMilli()
		last := workerNow - silentMs
		for _, activity := range []core.ActivityState{
			{Kind: core.ActivityStateTurn, StartedAtMs: &last, LastActivityAtMs: &last},
			{Kind: core.ActivityStateUnknown, LastKnown: &core.ActivityState{Kind: core.ActivityStateTurn, StartedAtMs: &last, LastActivityAtMs: &last}},
			// A worker that publishes no classification leaves it to the facts.
			{},
		} {
			answer := core.RelayResponsePayloadAttached{
				State: withStarts(core.RelayOperationalState{Execution: core.RelayExecutionStateRunning,
					LastACPActivityAtMs: &last, Activity: activity}, last),
				ThroughDigest: "digest", StateDigest: &digest, WorkerTimeMs: &workerNow,
			}
			reply := smReply(answer)
			attachment, err := relay.decodeAttachment(relay.attachRequest(0, "digest"), reply)
			if err != nil {
				t.Fatal(err)
			}
			if at := attachment.StateArrivedAtMs; at == nil || *at != reply.receivedMs {
				t.Fatalf("skew %v: the state arrived at %v, want %d", skew, at, reply.receivedMs)
			}
			for name, at := range starts(answer.State) {
				if at != workerNow-silentMs {
					t.Fatalf("reading the answer changed its %s", name)
				}
			}
			check := func(state core.RelayOperationalState) {
				t.Helper()
				for name, at := range starts(state) {
					if age := core.EpochMillis() - at; age < silentMs || age > silentMs+60_000 {
						t.Fatalf("skew %v: %s is %d ms old, want about %d", skew, name, age, silentMs)
					}
				}
				activity := state.ActivityState()
				silent, ok := activity.SilentForMs(core.EpochMillis())
				if !ok || silent < silentMs || silent > silentMs+60_000 {
					t.Fatalf("skew %v: silent for %d ms (%v), want about %d", skew, silent, ok, silentMs)
				}
			}
			check(*attachment.State.Get())
			held := attachment.State
			// An unchanged state is not sent again and keeps its times, however
			// much later the answer that says so.
			later := workerNow + time.Hour.Milliseconds()
			unchanged := smReply(core.RelayResponsePayloadAttachedWithKnownState{ThroughDigest: "digest", WorkerTimeMs: &later})
			unchanged.sentMs += time.Hour.Milliseconds()
			unchanged.receivedMs += time.Hour.Milliseconds()
			attachment, err = relay.decodeAttachment(relay.attachRequest(0, "digest"), unchanged)
			if err != nil {
				t.Fatal(err)
			}
			if !attachment.State.PtrEq(held) || *attachment.StateArrivedAtMs != reply.receivedMs {
				t.Fatal("an unchanged state was replaced or given a new arrival")
			}
		}
	}

	// An older worker sends no time, so its own times are used as they are.
	relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
	last := core.EpochMillis()
	attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest"}, smReply(core.RelayResponsePayloadAttached{
		State: withStarts(core.RelayOperationalState{LastACPActivityAtMs: &last}, last), ThroughDigest: "digest"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := *attachment.State.Get().LastACPActivityAtMs; got != last {
		t.Fatalf("an older worker's time moved by %d ms", got-last)
	}
	if at := attachment.StateArrivedAtMs; at != nil {
		t.Fatalf("an older worker's state arrived at %d on this host's clock", *at)
	}
	for name, at := range starts(*attachment.State.Get()) {
		if at != last {
			t.Fatalf("an older worker's %s moved by %d ms", name, at-last)
		}
	}
}

// How long a session has been idle is judged on this host's clock from the
// worker's published state, by the idle sweep and by a replacement.
func TestTheIdleLimitSurvivesClockSkew(t *testing.T) {
	const limit = 50 * time.Minute
	for _, worker := range []struct {
		skew       time.Duration
		sendsClock bool
	}{{0, true}, {time.Hour, true}, {-time.Hour, true}, {0, false}} {
		for _, idleFor := range []time.Duration{40 * time.Minute, time.Hour} {
			relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
			workerNow := time.Now().Add(worker.skew)
			since := workerNow.Add(-idleFor).UnixMilli()
			state := (&core.RelaySnapshot{Execution: core.RelayExecutionStateIdle, IdleSinceMs: &since}).OperationalState()
			state.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
			answer := core.RelayResponsePayloadAttached{State: state, ThroughDigest: "digest"}
			if worker.sendsClock {
				workerMs := workerNow.UnixMilli()
				answer.WorkerTimeMs = &workerMs
			}
			attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest"}, smReply(answer))
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if idleFor < limit {
				want = "the session has not been idle for the limit"
			}
			if got := attachment.State.Get().UnaskedParkBlocker(core.HarnessKindCodex, limit); got != want {
				t.Errorf("worker %+v, idle for %v: refused because %q, want %q", worker, idleFor, got, want)
			}
		}
	}
}

// Failures replayed after a reconnect mark a profile only when they are
// recent, and a later success clears the mark, whatever the worker's clock says.
func TestReplayedFailuresAreRecentByThisHostsClock(t *testing.T) {
	const child = "MJ_TEST_REPLAYED_FAILURE_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestReplayedFailuresAreRecentByThisHostsClock")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	session := &StandaloneSession{Materialized: core.MaterializedSessionEmpty(core.LeasedRelaySession),
		Operational: core.NewSharedSnapshot(core.RelayOperationalState{})}
	for _, c := range []struct {
		name       string
		skew       time.Duration
		sendsClock bool
	}{
		{"same clock", 0, true},
		{"worker ahead", 20 * time.Minute, true},
		{"worker behind", -20 * time.Minute, true},
		{"older worker", 0, false},
	} {
		marked := func() bool {
			health := accounts.ProfileHealthShared()
			health.Lock()
			defer health.Unlock()
			return health.Health.Unhealthy("skewed", "sol", time.Now()) != nil
		}
		// finish replays one turn that ended age ago on a new connection, and
		// reports whether the profile is marked afterwards. The request took
		// outbound to reach the worker and the answer took inbound to return.
		finish := func(age, outbound, inbound time.Duration, outcome core.RelayCommandOutcomePrompt) bool {
			t.Helper()
			cursor := core.RelayCursor{Ordinal: session.Materialized.AppliedEventOrdinal, Digest: session.Materialized.AppliedEventDigest}
			command := fmt.Sprintf("turn-%d", cursor.Ordinal+1)
			if _, err := connection.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile,model) VALUES (?1,?2,'skewed','sol')`,
				core.LeasedRelaySession, command); err != nil {
				t.Fatal(err)
			}
			relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
			session.Client = relay
			workerNow := time.Now().Add(c.skew)
			event := core.RelayEvent{Format: core.RelayEventFormatV2, Ordinal: cursor.Ordinal + 1, CommandID: &command,
				RecordedAtMs: workerNow.Add(-age).UnixMilli(),
				Observation:  core.RelayObservationCommandCompleted{CommandID: command, Outcome: outcome}}
			digest, err := core.RelayEventDigest(&event)
			if err != nil {
				t.Fatal(err)
			}
			event.Digest = digest
			answer := core.RelayResponsePayloadAttached{Events: []core.RelayEvent{event}, ThroughOrdinal: event.Ordinal, ThroughDigest: digest}
			if c.sendsClock {
				workerMs := workerNow.Add(-inbound).UnixMilli()
				answer.WorkerTimeMs = &workerMs
			}
			reply := smReply(answer)
			reply.sentMs -= (outbound + inbound).Milliseconds()
			attachment, err := relay.decodeAttachment(relay.attachRequest(cursor.Ordinal, cursor.Digest), reply)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := session.ApplyEventPage(t.Context(), RelayEventPage{Events: attachment.Events,
				ThroughOrdinal: attachment.ThroughOrdinal, ThroughDigest: attachment.ThroughDigest, Clock: attachment.Clock}); err != nil {
				t.Fatal(err)
			}
			return marked()
		}
		limited := "limit"
		failed := core.RelayCommandOutcomePrompt{StopReason: core.CapacityStopReason, Diagnostic: &core.TurnDiagnostic{Message: "429 Too Many Requests", Code: &limited}}
		if finish(25*time.Minute, 0, 0, failed) {
			t.Fatalf("%s: a failure from 25 minutes ago marked the profile", c.name)
		}
		if !finish(2*time.Second, 0, 0, failed) {
			t.Fatalf("%s: a failure from 2 seconds ago left no mark", c.name)
		}
		succeeded := core.RelayCommandOutcomePrompt{StopReason: "end_turn"}
		if finish(0, 0, 0, succeeded) {
			t.Fatalf("%s: a later success did not clear the mark", c.name)
		}

		// Another session's turn ended between this one's and now. A slow
		// exchange must not reverse which of the two came last.
		elsewhere := func(ago time.Duration, health func(time.Time) accounts.TurnHealth) {
			at := time.Now().Add(-ago)
			accounts.ObserveSharedProfileHealth("skewed", "sol", health(at), at)
		}
		elsewhere(20*time.Second, func(time.Time) accounts.TurnHealth {
			return accounts.TurnHealthFailed{Fault: accounts.ProfileFaultRateLimited, Diagnostic: *failed.Diagnostic}
		})
		if !finish(31*time.Second, 0, 30*time.Second, succeeded) {
			t.Fatalf("%s: a success in a slow answer cleared the mark of a later failure", c.name)
		}
		if finish(0, 0, 0, succeeded) {
			t.Fatalf("%s: a later success did not clear the other session's mark", c.name)
		}
		if !finish(10*time.Second, 30*time.Second, 0, failed) {
			t.Fatalf("%s: a failure answered after a slow request left no mark", c.name)
		}
		elsewhere(20*time.Second, func(at time.Time) accounts.TurnHealth { return accounts.TurnHealthSucceeded{CompletedAt: at} })
		if !marked() {
			t.Fatalf("%s: a success from before the failure cleared its mark", c.name)
		}
		if finish(0, 0, 0, succeeded) {
			t.Fatalf("%s: the last success did not clear the mark", c.name)
		}
	}
}

// A turn's end is stored as the worker recorded it. After a daemon restart the
// new connection replays nothing, and its first answer must still place that
// time on this host's clock.
func TestAStoredTurnIsPlacedByTheNewConnectionsClock(t *testing.T) {
	const child = "MJ_TEST_STORED_TURN_CLOCK_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAStoredTurnIsPlacedByTheNewConnectionsClock")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	for _, c := range []struct {
		name       string
		skew       time.Duration
		sendsClock bool
	}{
		{"same clock", 0, true},
		{"worker ahead", time.Hour, true},
		{"worker behind", -time.Hour, true},
		{"older worker", time.Hour, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// sync catches a new connection up with an answer made at.
			sync := func(at int64, finished bool) core.ManagedSessionSnapshot {
				t.Helper()
				materialized, window, generation, err := LoadProjection(t.Context(), core.LeasedRelaySession)
				if err != nil {
					t.Fatal(err)
				}
				acknowledged := time.Now()
				session := &StandaloneSession{Client: &RelayClient{protocolVersion: core.RelayProtocolVersion}, Materialized: materialized, Window: window,
					projectionGeneration: generation, Operational: core.NewSharedSnapshot(core.RelayOperationalState{}), lastAckSent: &acknowledged}
				after := core.RelayCursor{Ordinal: materialized.AppliedEventOrdinal, Digest: materialized.AppliedEventDigest}
				through := after
				workerMs := at + c.skew.Milliseconds()
				answer := core.RelayResponsePayloadAttached{}
				if finished {
					command := fmt.Sprintf("turn-%d", after.Ordinal+1)
					event := core.RelayEvent{Format: core.RelayEventFormatV2, Ordinal: after.Ordinal + 1, CommandID: &command, RecordedAtMs: workerMs,
						Observation: core.RelayObservationCommandCompleted{CommandID: command, Outcome: core.RelayCommandOutcomePrompt{StopReason: "quota_limit"}}}
					if event.Digest, err = core.RelayEventDigest(&event); err != nil {
						t.Fatal(err)
					}
					answer.Events = []core.RelayEvent{event}
					through = core.RelayCursor{Ordinal: event.Ordinal, Digest: event.Digest}
				}
				answer.ThroughOrdinal, answer.ThroughDigest = through.Ordinal, through.Digest
				answer.State = core.RelayOperationalState{LatestOrdinal: through.Ordinal, LatestDigest: through.Digest,
					AcknowledgedThrough: through.Ordinal, AcknowledgedDigest: through.Digest}
				if c.sendsClock {
					answer.WorkerTimeMs = &workerMs
				}
				reply := smReply(answer)
				reply.sentMs, reply.receivedMs = at, at
				attachment, err := session.Client.decodeAttachment(session.Client.attachRequest(after.Ordinal, after.Digest), reply)
				if err != nil {
					t.Fatal(err)
				}
				catchUp, err := catchUpFromAttachment(after.Ordinal, after.Digest, attachment)
				if err != nil {
					t.Fatal(err)
				}
				if err := session.applyCatchUp(t.Context(), catchUp); err != nil {
					t.Fatal(err)
				}
				return session.Snapshot()
			}
			restarted := core.EpochMillis()
			ended := restarted - (10 * time.Minute).Milliseconds()
			want := ended
			if !c.sendsClock {
				want += c.skew.Milliseconds()
			}
			sync(ended, true)
			snapshot := sync(restarted, false)
			turn := snapshot.Materialized.LastTurnOutcome
			if turn == nil || turn.CompletedAtMs != ended+c.skew.Milliseconds() {
				t.Fatalf("the stored turn is %+v, want the worker's own time", turn)
			}
			if at := snapshot.Clock.Earliest(turn.CompletedAtMs); at != want {
				t.Fatalf("the stored turn was placed %d ms from its end", at-want)
			}
		})
	}
}

// A worker sends its state again after an acknowledgement. However long that
// answer takes, the state keeps its times and its arrival, so no view is
// published; a changed state brings its own.
func TestAStateSentAgainAfterAnAcknowledgementIsUnchanged(t *testing.T) {
	const child = "MJ_TEST_STATE_SENT_AGAIN_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAStateSentAgainAfterAnAcknowledgementIsUnchanged")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	relay := &RelayClient{protocolVersion: core.RelayProtocolVersion}
	session := &StandaloneSession{Client: relay, Materialized: core.MaterializedSessionEmpty("child"), Operational: core.NewSharedSnapshot(core.RelayOperationalState{})}
	digest := session.Materialized.AppliedEventDigest
	began := core.EpochMillis() + time.Hour.Milliseconds()
	sync := func(stateDigest, acknowledged string, execution core.RelayExecutionState, delayMs int64) (client.ManagedSessionView, int64) {
		t.Helper()
		workerNow := began + 60_000
		reply := smReply(core.RelayResponsePayloadAttached{
			State: core.RelayOperationalState{Execution: execution, LatestDigest: digest, AcknowledgedDigest: acknowledged,
				ActivePrompt: &core.ActiveRelayPrompt{CommandID: "prompt", StartedAtMs: began}, LastACPActivityAtMs: &began},
			ThroughDigest: digest, StateDigest: &stateDigest, WorkerTimeMs: &workerNow,
		})
		reply.receivedMs += delayMs
		attachment, err := relay.decodeAttachment(relay.attachRequest(0, digest), reply)
		if err != nil {
			t.Fatal(err)
		}
		catchUp, err := catchUpFromAttachment(0, digest, attachment)
		if err != nil {
			t.Fatal(err)
		}
		if err := session.applyCatchUp(t.Context(), catchUp); err != nil {
			t.Fatal(err)
		}
		snapshot := session.Snapshot()
		return client.ManagedSessionView{Snapshot: &snapshot, Connected: true}, reply.receivedMs
	}
	first, arrivedAtMs := sync("first", "before", core.RelayExecutionStateRunning, 0)
	again, _ := sync("again", digest, core.RelayExecutionStateRunning, 500)
	if !again.Snapshot.Operational.PtrEq(first.Snapshot.Operational) || *again.Snapshot.OperationalArrivedAtMs != arrivedAtMs || !ViewIsUnchanged(&first, &again) {
		t.Fatal("a state sent again changed the view")
	}
	changed, arrivedAtMs := sync("changed", digest, core.RelayExecutionStateIdle, 900)
	if view := client.RuntimeSessionViewFromManaged("child", changed); view.OperationalArrivedAtMs == nil || *view.OperationalArrivedAtMs != arrivedAtMs {
		t.Fatalf("a changed state arrived at %v, want %d", view.OperationalArrivedAtMs, arrivedAtMs)
	}
}

// An older worker publishes no end of the wait. The hold must end for it while
// its state stays the same, 30 minutes after the turn ended even when some of
// the processes exited, and were counted again, since then.
func TestAnOlderWorkersHoldEndsWithoutANewState(t *testing.T) {
	const child = "MJ_TEST_OLDER_HOLD_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAnOlderWorkersHoldEndsWithoutANewState")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	now := core.EpochMillis()
	turn := core.MaterializedTurnOutcome{CommandID: core.HandbackReminderCommandID(10), CompletedOrdinal: 20, CompletedAtMs: now,
		Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	session := &StandaloneSession{Materialized: core.MaterializedSessionEmpty("child"), Operational: core.NewSharedSnapshot(core.RelayOperationalState{})}
	session.Materialized.LastTurnOutcome = &turn
	received := core.NewSharedSnapshot(core.RelayOperationalState{
		WorkLiveness: &core.WorkLiveness{CompletedOrdinal: 20, Alive: 1, CheckedAtMs: uint64(now)},
	})
	catchUp := RelayCatchUp{State: received, Frontier: core.RelayCursor{Digest: session.Materialized.AppliedEventDigest},
		FirstPage: RelayEventPage{ThroughDigest: session.Materialized.AppliedEventDigest}}
	sync := func() *core.RelayOperationalState {
		t.Helper()
		if err := session.applyCatchUp(t.Context(), catchUp); err != nil {
			t.Fatal(err)
		}
		return session.Operational.Get()
	}
	waiting := sync()
	if waiting.WorkLiveness.WaitedOut != nil || sync() != waiting {
		t.Fatal("a wait that is not over changed the state")
	}
	// The wait passes; the last recount is still recent.
	turn.CompletedAtMs = now - core.HoldGiveUpMs
	over := sync()
	if over.WorkLiveness.WaitedOut == nil || !*over.WorkLiveness.WaitedOut {
		t.Fatal("the wait did not end")
	}
	if waiting.WorkLiveness.WaitedOut != nil || received.Get().WorkLiveness.WaitedOut != nil {
		t.Fatal("the end of the wait changed a state already handed out")
	}
	if sync() != over {
		t.Fatal("a wait that is over replaced the state again")
	}
}

// An older worker publishes only when the task settled, and never withdraws
// it. The window must end for it while its state stays the same, and a settle
// long past must not look recent to a new connection.
func TestAnOlderWorkersSettleEndsWithoutANewState(t *testing.T) {
	const digest = "state"
	attached := func(relay *RelayClient, settled int64) *core.RelayOperationalState {
		t.Helper()
		stateDigest := digest
		attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest"}, smReply(core.RelayResponsePayloadAttached{
			State:         core.RelayOperationalState{TaskSettledAtMs: &settled},
			ThroughDigest: "digest",
			StateDigest:   &stateDigest,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return attachment.State.Get()
	}
	unchanged := func(relay *RelayClient) *core.RelayOperationalState {
		t.Helper()
		known := digest
		attachment, err := relay.decodeAttachment(core.RelayRequestAttach{AfterDigest: "digest", KnownStateDigest: &known},
			smReply(core.RelayResponsePayloadAttachedWithKnownState{ThroughDigest: "digest"}))
		if err != nil {
			t.Fatal(err)
		}
		return attachment.State.Get()
	}
	now := core.EpochMillis()
	relay := &RelayClient{protocolVersion: core.RelayStateDigestProtocol}
	if !attached(relay, now).TurnImminent {
		t.Fatal("a fresh settle is an imminent turn")
	}
	first := unchanged(relay)
	if !first.TurnImminent || unchanged(relay) != first {
		t.Fatal("an unchanged state inside the window was replaced")
	}
	// The window passes.
	*first.TaskSettledAtMs = now - core.ImminentTurnWindowMs - 1
	if unchanged(relay).TurnImminent {
		t.Fatal("the window did not end")
	}
	if !first.TurnImminent {
		t.Fatal("the end of the window changed a state already handed out")
	}
	if attached(&RelayClient{protocolVersion: core.RelayStateDigestProtocol}, now-core.ImminentTurnWindowMs-1).TurnImminent {
		t.Fatal("a stale settle looks recent to a new connection")
	}
}

func TestLosingTheRelayRepublishesTheSameSnapshotAsDisconnected(t *testing.T) {
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updatesTx, updatesRx := CoalescedUpdateChannel()
	PublishView("session-1", smViewAtOrdinal(7), viewTx, updatesTx)
	updatesRx.TryRecv()
	viewRx.BorrowAndUpdate()

	view := smViewAtOrdinal(7)
	view.Connected = false
	view.Error = viewUnreachable("relay is unreachable")
	PublishView("session-1", view, viewTx, updatesTx)

	if changed, err := viewRx.HasChanged(); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, ok := updatesRx.TryRecv(); !ok {
		t.Fatal("the disconnected view was not published")
	}
}

// Hard-won: post-create credential sync: recovery metadata changes must not retire a connected actor.
func TestRecoveryPlanChangesKeepOnlyTheSameActorIdentity(t *testing.T) {
	original := smTarget("relay")
	original.WorkerRecovery = smRecoveryPlan()
	changed := original
	plan := *original.WorkerRecovery
	plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"alive"}))
	changed.WorkerRecovery = &plan
	if got := ReconcileActionFor(&original, &changed); got != ReconcileActionKeep {
		t.Fatalf("ReconcileActionFor = %v, want Keep", got)
	}
	var variants []sessiontypes.RelaySessionTarget
	spec := original
	spec.Spec = core.NewCommandSpec("different-relay", []string{"argument"})
	variants = append(variants, spec)
	memory := original
	memory.ProjectMemory = &sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: "/different",
		Relay:         core.NewCommandSpec("memory-relay", []string{"argument"}),
	}
	variants = append(variants, memory)
	noRecovery := original
	noRecovery.WorkerRecovery = nil
	variants = append(variants, noRecovery)
	source := original
	sourcePlan := *original.WorkerRecovery
	sourcePlan.SourceTarget = core.TargetLocatorLocalBare{WorkerRoot: "/different"}
	source.WorkerRecovery = &sourcePlan
	variants = append(variants, source)
	for _, variant := range variants {
		if got := ReconcileActionFor(&original, &variant); got != ReconcileActionRetire {
			t.Errorf("ReconcileActionFor(original, variant) = %v, want Retire", got)
		}
		if got := ReconcileActionFor(&variant, &original); got != ReconcileActionRetire {
			t.Errorf("ReconcileActionFor(variant, original) = %v, want Retire", got)
		}
	}
}

func TestDashboardUpdatesKeepOnlyTheLatestViewPerSession(t *testing.T) {
	sender, receiver := CoalescedUpdateChannel()
	for revision := range 1000 {
		update := SessionManagerUpdate{
			SessionID: "session-1",
			View:      client.ManagedSessionView{Error: viewUnreachable("revision-" + strconv.Itoa(revision))},
		}
		if revision == 0 {
			relay := core.NewRelaySnapshot("session-1")
			observation := core.NewSharedSnapshot(relay.OperationalState())
			update.RawObservation = &observation
		}
		sender.Send(update)
	}
	sender.Send(SessionManagerUpdate{
		SessionID: "session-2",
		View:      client.ManagedSessionView{Error: viewUnreachable("other")},
	})

	sender.Mailbox.Mu.Lock()
	pending := len(sender.Mailbox.Pending)
	sender.Mailbox.Mu.Unlock()
	if pending != 2 {
		t.Fatalf("pending = %d, want 2", pending)
	}
	updates := map[string]string{}
	for range 2 {
		update, ok := receiver.TryRecv()
		if !ok {
			t.Fatal("missing update")
		}
		if got, want := update.RawObservation != nil, update.SessionID == "session-1"; got != want {
			t.Errorf("%s: raw observation present = %v, want %v: coalescing must retain a pending raw observation", update.SessionID, got, want)
		}
		updates[update.SessionID] = update.View.Error.Detail()
	}
	if updates["session-1"] != "revision-999" || updates["session-2"] != "other" {
		t.Fatalf("updates = %v", updates)
	}
	if _, ok := receiver.TryRecv(); ok {
		t.Fatal("an update was left over")
	}
}

// Hard-won: 130c551f: A hot low-ID session must not overtake sessions already waiting in the dashboard queue.
func TestDashboardUpdatesDeliverSessionsInFirstPendingOrderWithTheLatestView(t *testing.T) {
	sender, receiver := CoalescedUpdateChannel()
	for _, update := range []struct {
		sessionID string
		ordinal   uint64
	}{{"z-first", 1}, {"a-second", 2}, {"z-first", 3}, {"m-third", 4}} {
		sender.Send(SessionManagerUpdate{SessionID: update.sessionID, View: smViewAtOrdinal(update.ordinal)})
	}
	// All publications share one wake notification, and pending views must
	// still drain after the last sender closes.
	receiver.Wake.Close()
	ctx := context.Background()
	for _, want := range []struct {
		sessionID string
		ordinal   uint64
	}{{"z-first", 3}, {"a-second", 2}, {"m-third", 4}} {
		update, ok := receiver.Recv(ctx)
		if !ok {
			t.Fatal("the feed ended early")
		}
		if update.SessionID != want.sessionID {
			t.Fatalf("session = %s, want %s", update.SessionID, want.sessionID)
		}
		if !core.ValueEqual(update.View, smViewAtOrdinal(want.ordinal)) {
			t.Fatalf("%s: wrong view", want.sessionID)
		}
	}
	if _, ok := receiver.Recv(ctx); ok {
		t.Fatal("the feed has more updates")
	}
}

// Hard-won: 130c551f: A hot producer must not starve other sessions by republishing before their turn.
func TestDashboardUpdatesDeliverWaitingSessionsBeforeARepublishingHotSession(t *testing.T) {
	sender, receiver := CoalescedUpdateChannel()
	for _, sessionID := range []string{"a-hot", "z-waiting", "m-waiting"} {
		sender.Send(SessionManagerUpdate{SessionID: sessionID, View: smViewAtOrdinal(1)})
	}
	if update, _ := receiver.TryRecv(); update.SessionID != "a-hot" {
		t.Fatalf("first = %s, want a-hot", update.SessionID)
	}
	for _, expected := range []string{"z-waiting", "m-waiting"} {
		for ordinal := uint64(2); ordinal < 200; ordinal++ {
			sender.Send(SessionManagerUpdate{SessionID: "a-hot", View: smViewAtOrdinal(ordinal)})
		}
		if update, _ := receiver.TryRecv(); update.SessionID != expected {
			t.Fatalf("next = %s, want %s", update.SessionID, expected)
		}
	}
	receiver.Wake.Close()
	hot, ok := receiver.TryRecv()
	if !ok || hot.SessionID != "a-hot" {
		t.Fatalf("hot = %q (ok %v)", hot.SessionID, ok)
	}
	if !core.ValueEqual(hot.View, smViewAtOrdinal(199)) {
		t.Fatal("the hot session's latest view was not delivered")
	}
	// The wake the senders left is consumed first (Empty), then the closed
	// feed reports Disconnected.
	if _, ok, closed := receiver.TryRecvDetailed(); ok || closed {
		t.Fatalf("first drained read: ok=%v closed=%v, want empty and open", ok, closed)
	}
	if _, ok, closed := receiver.TryRecvDetailed(); ok || !closed {
		t.Fatalf("second drained read: ok=%v closed=%v, want closed", ok, closed)
	}
}

// Hard-won: 130c551f: Replacing a queued actor must not let its new snapshot jump ahead of waiting sessions.
func TestDashboardUpdatesPutAReplacementActorAfterSessionsAlreadyWaiting(t *testing.T) {
	sender, receiver := CoalescedUpdateChannel()
	old := sender.ForActor("a-replaced")
	old.Send(SessionManagerUpdate{SessionID: "a-replaced", View: smViewAtOrdinal(1)})
	for _, sessionID := range []string{"z-waiting", "m-waiting"} {
		sender.Send(SessionManagerUpdate{SessionID: sessionID, View: smViewAtOrdinal(2)})
	}
	current := sender.ForActor("a-replaced")
	current.Send(SessionManagerUpdate{SessionID: "a-replaced", View: smViewAtOrdinal(3)})
	old.Send(SessionManagerUpdate{SessionID: "a-replaced", View: smViewAtOrdinal(4)})
	old.Release()
	current.Release()
	receiver.Wake.Close()
	for _, want := range []struct {
		sessionID string
		ordinal   uint64
	}{{"z-waiting", 2}, {"m-waiting", 2}, {"a-replaced", 3}} {
		update, ok := receiver.TryRecv()
		if !ok {
			t.Fatalf("missing update for %s", want.sessionID)
		}
		if update.SessionID != want.sessionID {
			t.Fatalf("session = %s, want %s", update.SessionID, want.sessionID)
		}
		if !core.ValueEqual(update.View, smViewAtOrdinal(want.ordinal)) {
			t.Fatalf("%s: wrong view", want.sessionID)
		}
	}
	if _, ok := receiver.TryRecv(); ok {
		t.Fatal("an update was left over")
	}
}

func TestDelegationBypassesAnUnconsumedDashboardAndObservesRequestOnlyChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	feed, observations := DelegationChannel()
	updates, _ := CoalescedUpdateChannel()
	updates.Observer = feed.Register("parent")
	view := smViewAtOrdinal(1)
	watch := async.NewWatchCell(client.ManagedSessionView{})
	PublishView("parent", view, watch, updates)
	_, observation, ok := observations.Recv(ctx)
	if !ok || observation == nil {
		t.Fatalf("no observation: ok=%v observation=%v", ok, observation)
	}
	if len(*observation.Requests.Get()) != 0 {
		t.Fatalf("requests = %v, want none", *observation.Requests.Get())
	}
	// The published view keeps its own snapshot, as Rust's clone does.
	snapshot := *view.Snapshot
	snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{smSubagentListRequest("spawn")})
	view.Snapshot = &snapshot
	PublishView("parent", view, watch, updates)
	_, observation, ok = observations.Recv(ctx)
	if !ok || observation == nil {
		t.Fatalf("no observation: ok=%v observation=%v", ok, observation)
	}
	if got := (*observation.Requests.Get())[0].RequestID; got != "spawn" {
		t.Fatalf("request = %q, want spawn", got)
	}
}

func TestDelegationCoalescesFairlyAndIgnoresReplacedActorPublications(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	feed, observations := DelegationChannel()
	early := feed.Register("a")
	old := feed.Register("z")
	view := smViewAtOrdinal(1)
	early.Publish(&view)
	old.Publish(&view)
	if id, _, _ := observations.Recv(ctx); id != "a" {
		t.Fatalf("first = %s, want a", id)
	}
	for n := uint64(2); n < 200; n++ {
		view := smViewAtOrdinal(n)
		view.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{smSubagentListRequest(strconv.FormatUint(n, 10))})
		early.Publish(&view)
	}
	if id, _, _ := observations.Recv(ctx); id != "z" {
		t.Fatalf("second = %s, want z", id)
	}
	_, observation, _ := observations.Recv(ctx)
	if got := (*observation.Requests.Get())[0].RequestID; got != "199" {
		t.Fatalf("request = %q, want 199", got)
	}
	replacement := feed.Register("z")
	newView := smViewAtOrdinal(2)
	newView.Snapshot.SubagentRequests = core.NewSharedSnapshot([]core.SubagentToolRequest{smSubagentListRequest("new-actor")})
	replacement.Publish(&newView)
	stale := smViewAtOrdinal(3)
	old.Publish(&stale)
	old.Close()
	_, observation, _ = observations.Recv(ctx)
	if got := (*observation.Requests.Get())[0].RequestID; got != "new-actor" {
		t.Fatalf("request = %q, want new-actor", got)
	}
	replacement.Close()
	if _, observation, _ := observations.Recv(ctx); observation != nil {
		t.Fatal("a closed publisher's session did not end")
	}
}

func TestReplacedActorsCannotPublishOrLeaveAQueuedObservation(t *testing.T) {
	sender, receiver := CoalescedUpdateChannel()
	old := sender.ForActor("session-1")
	update := func(detail string) SessionManagerUpdate {
		return SessionManagerUpdate{SessionID: "session-1", View: client.ManagedSessionView{Error: viewUnreachable(detail)}}
	}
	old.Send(update("queued old view"))
	current := sender.ForActor("session-1")
	if _, ok := receiver.TryRecv(); ok {
		t.Fatal("a replaced actor's queued view survived")
	}
	old.Send(update("late old view"))
	if _, ok := receiver.TryRecv(); ok {
		t.Fatal("a replaced actor published")
	}
	old.Release()
	current.Send(update("current view"))
	if got, _ := receiver.TryRecv(); got.View.Error == nil || got.View.Error.Detail() != "current view" {
		t.Fatalf("view = %+v, want current view", got.View.Error)
	}
	// A final observation survives normal actor completion until consumed.
	current.Send(update("completed view"))
	current.Release()
	if got, _ := receiver.TryRecv(); got.View.Error == nil || got.View.Error.Detail() != "completed view" {
		t.Fatalf("view = %+v, want completed view", got.View.Error)
	}
}

func TestReplacingADelegationActorRevokesItsQueuedObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	feed, receiver := DelegationChannel()
	old := feed.Register("parent")
	first := smViewAtOrdinal(1)
	old.Publish(&first)
	current := feed.Register("parent")
	id, observation, _ := receiver.Recv(ctx)
	if id != "parent" || observation != nil {
		t.Fatalf("got %s %v, want parent revoked", id, observation)
	}
	second, third := smViewAtOrdinal(2), smViewAtOrdinal(3)
	old.Publish(&second)
	current.Publish(&third)
	if _, observation, _ := receiver.Recv(ctx); observation == nil {
		t.Fatal("the replacement's observation was lost")
	}
}

func TestRetiredCpuProducersCannotEraseOrOverwriteTheirReplacement(t *testing.T) {
	updates, _ := CoalescedUpdateChannel()
	old := updates.ForActor("session")
	old.PublishCPU("session", &wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewUnavailable, Reason: "old"})
	current := updates.ForActor("session")
	expected := wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewUnavailable, Reason: "current"}
	current.PublishCPU("session", &expected)
	old.PublishCPU("session", nil)
	old.Release()
	table := updates.CPU.Borrow()
	if got, ok := table.Get("session"); !ok || got != expected {
		t.Fatalf("cpu = %+v (present %v), want %+v", got, ok, expected)
	}
	current.Release()
	table = updates.CPU.Borrow()
	if !table.IsEmpty() {
		t.Fatalf("cpu table = %d entries, want none", table.Len())
	}
}

// A worker commits a mode restatement (core.ModeRestatements) with the event
// that needs it, but the daemon applies the journal in transport pages and in
// bounded projection transactions. A durable projection that holds the event
// without its restatement loses Plan, and a mirror restore from it runs
// queued prompts outside Plan (#3195). Neither cut may separate them.
func TestProjectionNeverHoldsAnEventWithoutItsModeRestatement(t *testing.T) {
	const child = "MJ_TEST_MODE_RESTATEMENT_CUT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestProjectionNeverHoldsAnEventWithoutItsModeRestatement")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	relay, err := worker.DurableRelayOpen(t.TempDir(), core.LeasedRelaySession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	record := func(observation core.RelayObservation) uint64 {
		t.Helper()
		ordinal, err := relay.RecordObservation(observation)
		if err != nil {
			t.Fatal(err)
		}
		return ordinal
	}
	// A catalogue that does not carry the mode selector, as Grok's does not
	// carry its set_mode Plan: the worker restates mode=plan after it.
	dropCatalogue := func() uint64 {
		t.Helper()
		ordinal, err := relay.RecordSessionUpdate(acpschema.SessionUpdate{
			Kind:               acpschema.SessionUpdateKindConfigOptionUpdate,
			ConfigOptionUpdate: &acpschema.ConfigOptionUpdate{ConfigOptions: []acpschema.SessionConfigOption{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ordinal
	}
	padTo := func(last uint64) {
		t.Helper()
		for ordinal := uint64(0); ordinal < last; {
			ordinal = record(core.RelayObservationWarning{Message: "filler"})
		}
	}
	record(core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"})
	// The first catalogue ends the first projection transaction of a page
	// read from the start; its restatement opens the second.
	padTo(projectionTransactionEventBudget - 1)
	firstCatalogue := dropCatalogue()
	padTo(firstCatalogue + 5)
	secondCatalogue := dropCatalogue()
	padTo(secondCatalogue + 5)
	thirdCatalogue := dropCatalogue()
	padTo(thirdCatalogue + 3)
	events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Ordinal != 1 {
		t.Fatalf("the journal starts at %d", events[0].Ordinal)
	}
	restated := core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"}
	for _, owner := range []uint64{firstCatalogue, secondCatalogue, thirdCatalogue} {
		if events[owner].Observation != restated {
			t.Fatalf("event %d is not the restatement of %d: %#v", owner+1, owner, events[owner].Observation)
		}
	}
	if firstCatalogue != projectionTransactionEventBudget {
		t.Fatalf("the first catalogue is at %d, not at the end of the first projection transaction", firstCatalogue)
	}
	cursor := func(event *core.RelayEvent) core.RelayCursor {
		return core.RelayCursor{Ordinal: event.Ordinal, Digest: event.Digest}
	}
	frontier := cursor(&events[len(events)-1])
	session := &StandaloneSession{Materialized: core.MaterializedSessionEmpty(core.LeasedRelaySession),
		Operational: core.NewSharedSnapshot(core.RelayOperationalState{})}
	// durablePlan is what a mirror restore reads: the stored projection.
	durablePlan := func(cut string) {
		t.Helper()
		stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
		if err != nil {
			t.Fatal(err)
		}
		if mode, ok := stored.Configuration.Values["mode"]; !ok || mode != "plan" {
			t.Errorf("%s: the projection stored through %d holds mode %v (%t), the worker holds plan",
				cut, stored.AppliedEventOrdinal, mode, ok)
		}
	}

	// A page that applies in two transactions and fails in the second, as when
	// the worker host is lost while the daemon writes it. Skipping the event
	// after the first restatement breaks the second transaction.
	interrupted := RelayEventPage{
		Events:         append(slices.Clone(events[:firstCatalogue+1]), events[firstCatalogue+2]),
		ThroughOrdinal: events[firstCatalogue+2].Ordinal,
		ThroughDigest:  events[firstCatalogue+2].Digest,
	}
	if _, err := session.ApplyEventPage(t.Context(), interrupted); err == nil {
		t.Fatal("a page that skips an event applied")
	}
	durablePlan("after a failed projection transaction")

	// Transport pages that end short of the frontier: at the second
	// catalogue, before the restatement the worker committed with it; at
	// that catalogue's restatement, which a page of nothing else keeps; and at
	// the third catalogue's restatement.
	for _, c := range []struct {
		cut, through uint64
	}{
		{secondCatalogue, secondCatalogue - 1},
		{secondCatalogue + 1, secondCatalogue + 1},
		{thirdCatalogue + 1, thirdCatalogue - 1},
	} {
		previous := core.RelayCursor{Ordinal: session.Materialized.AppliedEventOrdinal, Digest: session.Materialized.AppliedEventDigest}
		page, err := ClipCatchUpPage(RelayEventPage{Events: events[previous.Ordinal:c.cut],
			ThroughOrdinal: c.cut, ThroughDigest: events[c.cut-1].Digest}, &previous, &frontier)
		if err != nil {
			t.Fatal(err)
		}
		if page.ThroughOrdinal != c.through {
			t.Errorf("a page cut after %d is applied through %d, not %d", c.cut, page.ThroughOrdinal, c.through)
		}
		if _, err := session.ApplyEventPage(t.Context(), page); err != nil {
			t.Fatal(err)
		}
		durablePlan(fmt.Sprintf("after a transport page cut after %d", c.cut))
	}

	previous := core.RelayCursor{Ordinal: session.Materialized.AppliedEventOrdinal, Digest: session.Materialized.AppliedEventDigest}
	page, err := ClipCatchUpPage(RelayEventPage{Events: events[previous.Ordinal:],
		ThroughOrdinal: frontier.Ordinal, ThroughDigest: frontier.Digest}, &previous, &frontier)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.ApplyEventPage(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	durablePlan("at the frontier")

	// Mode values the worker stated one by one, each its own commit, end any
	// restatement group, so neither cut may move by more than
	// len(core.SessionModeKeys) events across such a run.
	record(core.RelayObservationWarning{Message: "before the run"})
	record(core.RelayObservationWarning{Message: "before the run"})
	run := 2 * projectionTransactionEventBudget
	for range run {
		record(restated)
	}
	record(core.RelayObservationWarning{Message: "after the run"})
	events, err = relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	frontier = cursor(&events[len(events)-1])
	runStart := session.Materialized.AppliedEventOrdinal
	previous = core.RelayCursor{Ordinal: runStart, Digest: session.Materialized.AppliedEventDigest}
	cut := runStart + 50
	page, err = ClipCatchUpPage(RelayEventPage{Events: events[runStart:cut],
		ThroughOrdinal: cut, ThroughDigest: events[cut-1].Digest}, &previous, &frontier)
	if err != nil {
		t.Fatal(err)
	}
	if held := cut - page.ThroughOrdinal; held > uint64(len(core.SessionModeKeys)) {
		t.Errorf("a page inside a run of stated modes held back %d events", held)
	}
	if _, err := session.ApplyEventPage(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	// A page inside the run that fails after its first transaction: that
	// transaction stays durable and ends within the bound.
	start := session.Materialized.AppliedEventOrdinal
	skip := start + uint64(projectionTransactionEventBudget) + 10
	broken := RelayEventPage{
		Events:         append(slices.Clone(events[start:skip]), events[skip+1]),
		ThroughOrdinal: events[skip+1].Ordinal,
		ThroughDigest:  events[skip+1].Digest,
	}
	if _, err := session.ApplyEventPage(t.Context(), broken); err == nil {
		t.Fatal("a page that skips an event applied")
	}
	stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil {
		t.Fatal(err)
	}
	if applied := stored.AppliedEventOrdinal - start; applied < uint64(projectionTransactionEventBudget) ||
		applied > uint64(projectionTransactionEventBudget+len(core.SessionModeKeys)) {
		t.Errorf("the first transaction inside a run of stated modes applied %d events", applied)
	}
	durablePlan("inside a run of stated modes")
}
