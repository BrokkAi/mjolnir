// Port of the tests of mj-worker/src/worker_runtime/unix/dispatch.rs: its
// startup_tests module and mj-worker/src/worker_runtime/unix/dispatch/verdict_tests.rs.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// manualCoordinatorClock is the startup deadline's clock under test: time
// moves only when the test advances it, as with tokio's paused clock.
type manualCoordinatorClock struct {
	mu      sync.Mutex
	current time.Time
	waiters []*manualClockWaiter
}

type manualClockWaiter struct {
	deadline time.Time
	fired    chan time.Time
}

func newManualCoordinatorClock() *manualCoordinatorClock {
	return &manualCoordinatorClock{current: time.Unix(1_000_000, 0)}
}

func (c *manualCoordinatorClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *manualCoordinatorClock) at(deadline time.Time) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fired := make(chan time.Time, 1)
	if !deadline.After(c.current) {
		fired <- c.current
		return fired, func() {}
	}
	waiter := &manualClockWaiter{deadline: deadline, fired: fired}
	c.waiters = append(c.waiters, waiter)
	return fired, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for index, registered := range c.waiters {
			if registered == waiter {
				c.waiters = append(c.waiters[:index], c.waiters[index+1:]...)
				return
			}
		}
	}
}

// advance moves the clock and fires every deadline it reaches.
func (c *manualCoordinatorClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(duration)
	remaining := c.waiters[:0]
	for _, waiter := range c.waiters {
		if waiter.deadline.After(c.current) {
			remaining = append(remaining, waiter)
			continue
		}
		waiter.fired <- c.current
	}
	c.waiters = remaining
}

// waitForDeadline waits until the coordinator waits for deadline: it has
// processed what it was given and armed the timer, as a single-threaded
// tokio test sees before it resumes.
func (c *manualCoordinatorClock) waitForDeadline(t *testing.T, deadline time.Time, coordinator *core.JoinHandle[error]) {
	t.Helper()
	limit := time.Now().Add(ioTimeout)
	for time.Now().Before(limit) {
		c.mu.Lock()
		armed := false
		for _, waiter := range c.waiters {
			armed = armed || waiter.deadline.Equal(deadline)
		}
		c.mu.Unlock()
		if armed {
			return
		}
		select {
		case <-coordinator.Done():
			t.Fatalf("the coordinator stopped before arming %v", deadline)
		case <-time.After(time.Millisecond):
		}
	}
	t.Fatalf("the coordinator never armed %v", deadline)
}

func startupSubmit(t *testing.T, relay *RelayCell, commandID string, command core.RelayCommand) {
	t.Helper()
	var response core.RelayResponseEnvelope
	relay.Write(func(guard *DurableRelay) {
		response = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       commandID,
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestSubmit{CommandID: commandID, Command: command},
		})
	})
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("submit %s: %#v", commandID, response.Body)
	}
	if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !accepted {
		t.Fatalf("submit %s: %#v", commandID, ok.Payload)
	}
}

func startupReady(events *runtimeEventQueue) {
	sendTestEvent(events, core.RuntimeEventSessionStarted{NativeSessionID: "native"})
	sendTestEvent(events, core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
}

// startupConsumed waits until the coordinator has taken every queued event
// or stopped.
func startupConsumed(t *testing.T, events *async.MpscReceiver[core.RuntimeEvent], coordinator *core.JoinHandle[error]) {
	t.Helper()
	limit := time.Now().Add(ioTimeout)
	for events.Len() > 0 {
		select {
		case <-coordinator.Done():
			return
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(limit) {
			t.Fatal("the coordinator never consumed its events")
		}
	}
}

// startupApplied waits for a journaled marker proving the coordinator finished
// every earlier event.
func startupApplied(t *testing.T, events *runtimeEventQueue, relay *RelayCell, coordinator *core.JoinHandle[error]) {
	t.Helper()
	var frontier uint64
	relay.Read(func(guard *DurableRelay) {
		frontier = guard.LatestOrdinal()
	})
	sendTestEvent(events, core.RuntimeEventNotice{Message: "test barrier"})
	limit := time.Now().Add(ioTimeout)
	for {
		var seen bool
		var readErr error
		relay.Read(func(guard *DurableRelay) {
			after, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
			if err != nil {
				readErr = err
				return
			}
			for _, event := range after {
				if event.Ordinal > frontier {
					if notice, ok := event.Observation.(core.RelayObservationNotice); ok && notice.Message == "test barrier" {
						seen = true
						return
					}
				}
			}
		})
		if readErr != nil {
			t.Fatalf("events after genesis: %v", readErr)
		}
		if seen {
			return
		}
		select {
		case <-coordinator.Done():
			t.Fatal("coordinator exited before applying events")
		case <-time.After(time.Millisecond):
		}
		if time.Now().After(limit) {
			t.Fatal("coordinator never applied its events")
		}
	}
}

func startupTextPrompt(text string) []acpschema.ContentBlock {
	return []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}
}

// Hard-won: 4cb21a5d8 review: the actor's startup deadline could fail a harness that became ready during its write
// Hard-won: b2b727583: startup events and paused deadlines raced the relay writer.
func TestHarnessStartupReadyAndExpiryHaveOneOutcome(t *testing.T) {
	type arrival string
	const (
		readyThenClear      arrival = "ReadyThenClear"
		readyThenRestart    arrival = "ReadyThenRestart"
		expiryFirst         arrival = "ExpiryFirst"
		readyQueuedAtExpiry arrival = "ReadyQueuedAtExpiry"
		batchedRestart      arrival = "BatchedRestart"
		checkpointExpiry    arrival = "CheckpointExpiry"
		checkpointReady     arrival = "CheckpointReady"
		closeAtReleasedCut  arrival = "CloseAtReleasedCut"
		advancesThenStalls  arrival = "AdvancesThenStalls"
	)
	allowance := core.NativeSessionStartupTimeout
	for _, arrival := range []arrival{
		readyThenClear, readyThenRestart, expiryFirst, readyQueuedAtExpiry,
		batchedRestart, checkpointExpiry, checkpointReady, closeAtReleasedCut,
		advancesThenStalls,
	} {
		t.Run(string(arrival), func(t *testing.T) {
			temp := t.TempDir()
			durable, err := openRelay(t, temp, "startup-race", "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			relay := NewRelayCell(durable)
			relay.Write(func(guard *DurableRelay) {
				setVerdictHarness(t, guard, core.HarnessKindCodex)
			})
			var checkpoint *core.RelayCursor
			if arrival == checkpointExpiry || arrival == checkpointReady || arrival == closeAtReleasedCut {
				startupSubmit(t, relay, "startup-cut", core.RelayCommandBeginCheckpoint{})
				relay.Write(func(guard *DurableRelay) {
					if err := guard.DispatchPreparationLifecycle(); err != nil {
						t.Fatal(err)
					}
					checkpoint = guard.OperationalState().CheckpointReady
				})
				if checkpoint == nil {
					t.Fatal("the startup cut is not ready")
				}
			}
			if arrival == closeAtReleasedCut {
				// A Close sealed at the cut, whose barrier the controller then
				// released. The coordinator claims the Close only once the
				// session is configured, so it stays pending.
				// Hard-won: #1617: a pending Close kept the open deadline from ever firing.
				startupSubmit(t, relay, "close-at-cut", core.RelayCommandClose{
					BarrierCommandID: "startup-cut",
					Expected:         *checkpoint,
				})
				startupSubmit(t, relay, "release-close-cut", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "startup-cut"})
				var pending bool
				var held bool
				relay.Write(func(guard *DurableRelay) {
					pending, held = guard.ClosePending(), guard.WorkerWritesHeld()
				})
				if !pending || held {
					t.Fatalf("close pending %v, writes held %v", pending, held)
				}
			}
			var sealedFrontier uint64
			relay.Write(func(guard *DurableRelay) {
				sealedFrontier = guard.LatestOrdinal()
			})
			clock := newManualCoordinatorClock()
			startup := newHarnessStartupOn(clock)
			eventsQueue := newRuntimeEventQueue(16)
			events := eventsQueue.rx
			wakes := newDispatchWakeChannel()
			commands := newCommandChannel(1)
			shellEventsQueue := newRuntimeEventQueue(1)
			shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(shellEventsQueue))
			if arrival == checkpointReady {
				// Readiness arrived before expiry while the cut held writes;
				// the owner cannot process that queued prefix until release.
				startupReady(eventsQueue)
			}
			switch arrival {
			case readyThenClear, readyThenRestart, batchedRestart:
				clock.advance(allowance - time.Second)
			case readyQueuedAtExpiry:
				clock.advance(allowance)
			case advancesThenStalls:
				clock.advance(allowance / 2)
			default:
				clock.advance(allowance + time.Second)
			}
			if arrival == readyQueuedAtExpiry {
				startupSubmit(t, relay, "initial-prompt", core.RelayCommandPrompt{Prompt: startupTextPrompt("queued before startup")})
			}
			switch arrival {
			case readyThenClear, readyThenRestart, readyQueuedAtExpiry, batchedRestart:
				// Already received readiness wins an uncommitted expiry,
				// including a tie, to avoid failing a usable harness.
				startupReady(eventsQueue)
			default:
			}
			if arrival == batchedRestart {
				sendTestEvent(eventsQueue, core.RuntimeEventHarnessRestarting{Message: "restart"})
			}
			if arrival == checkpointReady {
				startupSubmit(t, relay, "release-startup-cut", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "startup-cut"})
			}
			coordinatorCtx, abort := context.WithCancel(context.Background())
			defer abort()
			coordinator := core.Spawn(func() error {
				return runRelayCoordinator(coordinatorCtx, relay, runtimeEventReceiverFrom(eventsQueue), wakes, commands, shells, &taskMonitors{}, nil, nil, &startup, nil, nil)
			})
			nativeReady := func() bool {
				return RelayWriteValue(relay, func(guard *DurableRelay) bool {

					state := guard.OperationalState()
					return state.NativeSessionIsReady()
				})
			}
			notFinished := func(description string) {
				t.Helper()
				time.Sleep(10 * time.Millisecond)
				select {
				case <-coordinator.Done():
					result, _ := coordinator.Join(context.Background())
					t.Fatalf("%s: the coordinator stopped: %v", description, result)
				default:
				}
			}
			switch arrival {
			case advancesThenStalls:
				initialized := core.RuntimeEventConnected{
					ProtocolVersion: new(acpschema.ProtocolVersion(1)),
					Capabilities:    &acpschema.AgentCapabilities{},
				}
				opened := core.RuntimeEventSessionStarted{NativeSessionID: "native"}
				beforeDeadline := allowance - time.Second
				// Each forward milestone re-arms the deadline from its
				// arrival; wait for the coordinator to arm it, as the
				// single-threaded Rust test sees before it advances.
				sendTestEvent(eventsQueue, initialized)
				startupApplied(t, eventsQueue, relay, coordinator)
				clock.waitForDeadline(t, clock.now().Add(allowance), coordinator)
				clock.advance(beforeDeadline)
				notFinished("after initialization")
				sendTestEvent(eventsQueue, opened)
				startupApplied(t, eventsQueue, relay, coordinator)
				clock.waitForDeadline(t, clock.now().Add(allowance), coordinator)
				clock.advance(beforeDeadline)
				notFinished("after the session opened")
				// Neither a stale phase nor a duplicate opening extends the
				// stall window.
				sendTestEvent(eventsQueue, initialized)
				sendTestEvent(eventsQueue, opened)
				startupApplied(t, eventsQueue, relay, coordinator)
				clock.advance(time.Second)
			case checkpointExpiry:
				sendTestEvent(eventsQueue, core.RuntimeEventConnected{})
				startupConsumed(t, events, coordinator)
				relay.Write(func(guard *DurableRelay) {
					// Hard-won: 8d32fbf09 review: expiry wrote faults through a held checkpoint cut.
					if !guard.WorkerWritesHeld() {
						t.Error("the startup cut no longer holds worker writes")
					}
					if latest := guard.LatestOrdinal(); latest != checkpoint.Ordinal {
						t.Errorf("latest ordinal %d moved past the cut %d", latest, checkpoint.Ordinal)
					}
				})
				select {
				case <-coordinator.Done():
					t.Fatal("the coordinator stopped while the cut held its writes")
				default:
				}
				startupSubmit(t, relay, "release-startup-cut", core.RelayCommandCompleteCheckpoint{BarrierCommandID: "startup-cut"})
				startupSubmit(t, relay, "handoff-checkpoint", core.RelayCommandBeginCheckpoint{})
				if err := wakes.trySend(); err != nil {
					t.Fatal(err)
				}
			case batchedRestart:
				startupApplied(t, eventsQueue, relay, coordinator)
				clock.waitForDeadline(t, clock.now().Add(allowance), coordinator)
				clock.advance(allowance - time.Second)
				time.Sleep(10 * time.Millisecond)
				select {
				case <-coordinator.Done():
					t.Fatal("batched replacement gets a fresh deadline")
				default:
				}
				clock.advance(time.Second)
			case expiryFirst, closeAtReleasedCut:
				// A pending Close does not hold the deadline: it would wait
				// forever for a session that never opens.
			default:
				limit := time.Now().Add(ioTimeout)
				for !nativeReady() {
					select {
					case <-coordinator.Done():
						t.Fatalf("queued readiness was lost: %s", arrival)
					case <-time.After(time.Millisecond):
					}
					if time.Now().After(limit) {
						t.Fatal("readiness never arrived")
					}
				}
				if arrival == readyQueuedAtExpiry {
					select {
					case <-commands.rx.Ready():
						command, _, _ := commands.rx.TryRecv()
						prompt, ok := command.(CommandRequestPrompt)
						if !ok || prompt.RequestID != "initial-prompt" {
							t.Fatalf("dispatched %#v", command)
						}
					case <-time.After(ioTimeout):
						t.Fatal("the queued prompt was not dispatched")
					}
				}
				clock.advance(allowance * 2)
				time.Sleep(10 * time.Millisecond)
				// Hard-won: a09de965f review: an overdue timer discarded readiness queued behind a cut.
				select {
				case <-coordinator.Done():
					result, _ := coordinator.Join(context.Background())
					t.Fatalf("%s: the coordinator stopped: %v", arrival, result)
				default:
				}
				if arrival == readyQueuedAtExpiry || arrival == checkpointReady {
					abort()
					result, _ := coordinator.Join(context.Background())
					if !errors.Is(result, context.Canceled) {
						t.Fatalf("an aborted coordinator ended with %v", result)
					}
					return
				}
				if arrival == readyThenClear {
					startupSubmit(t, relay, "clear-startup", core.RelayCommandClearContext{})
					if err := wakes.trySend(); err != nil {
						t.Fatal(err)
					}
					select {
					case <-commands.rx.Ready():
						command, _, _ := commands.rx.TryRecv()
						clear, ok := command.(CommandRequestClearContext)
						if !ok || clear.RequestID != "clear-startup" {
							t.Fatalf("dispatched %#v", command)
						}
					case <-time.After(ioTimeout):
						t.Fatal("the clear was not dispatched")
					}
				}
				if arrival == readyThenClear {
					sendTestEvent(eventsQueue, core.RuntimeEventContextClearing{RequestID: "clear-startup"})
				} else {
					sendTestEvent(eventsQueue, core.RuntimeEventHarnessRestarting{Message: "restart"})
				}
				startupApplied(t, eventsQueue, relay, coordinator)
				clock.waitForDeadline(t, clock.now().Add(allowance), coordinator)
				clock.advance(allowance)
			}
			// Expiry ends the worker with the typed failure its exit record
			// carries; no relay stays served without a harness.
			result := testSupportWaitFor("the startup expiry", func() error {
				err, _ := coordinator.Join(context.Background())
				return err
			})
			var failure core.WorkerHarnessStartupFailure
			if !errors.As(result, &failure) {
				t.Fatalf("untyped startup expiry for %s: %v", arrival, result)
			}
			if !strings.Contains(failure.Message, "300s") {
				t.Errorf("%s: %#v", arrival, failure)
			}
			if nativeReady() {
				t.Error("the expired harness is still ready")
			}
			// Rust asserts the event channel refuses a send: the coordinator
			// is gone, which its Join above already proved.
			if arrival == closeAtReleasedCut {
				relay.Write(func(guard *DurableRelay) {
					// Nothing is journaled behind the seal; the next worker
					// finishes the Close.
					if latest := guard.LatestOrdinal(); latest != sealedFrontier {
						t.Errorf("latest ordinal %d moved past the seal %d", latest, sealedFrontier)
					}
					if !guard.ClosePending() {
						t.Error("the Close is no longer pending")
					}
				})
			}
			if arrival == readyThenClear {
				relay.Close()
				replay, err := openRelay(t, temp, "startup-race", "1.0.0")
				if err != nil {
					t.Fatal(err)
				}
				replayed, err := replay.EventsAfter(0, core.RelayEventGenesisDigest)
				if err != nil {
					t.Fatal(err)
				}
				interrupted := 0
				for _, event := range replayed {
					if observation, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok &&
						observation.CommandID == "clear-startup" && strings.Contains(observation.Message, "no session startup progress") {
						interrupted++
					}
				}
				// Hard-won: da28ee0bd review: startup expiry stranded a dispatched clear InFlight.
				if interrupted != 1 {
					t.Errorf("the clear was interrupted %d times", interrupted)
				}
			}
		})
	}
}

const verdictTestsSessionID = "018f9dd2-a3b4-7c8d-9000-123456789abc"

// whileClassifying is what happens while the classifier is asked.
type whileClassifying int

const (
	whileClassifyingChild whileClassifying = iota
	whileClassifyingWait
	whileClassifyingStop
	whileClassifyingFollowUp
	whileClassifyingKeepCurrent
	// whileClassifyingCheckpoint: a checkpoint barrier becomes ready while
	// the classifier is asked.
	whileClassifyingCheckpoint
)

func completedTurnVerdict(t *testing.T, action whileClassifying) {
	completedTurnWithBackground(t, action, "background_work", 0)
}

func completedTurnWithBackground(t *testing.T, action whileClassifying, choice string, tasks int) {
	completedTurnResponse(t, action, choice, tasks, 0.95, 0.95, 200)
}

// verdictTestsCaptureLog sends every log record of the test to path, as the
// Rust test scopes a subscriber to the coordinator.
func verdictTestsCaptureLog(t *testing.T, path string) {
	t.Helper()
	log, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	restoreLog := testSupportUseSlog(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() {
		restoreLog()
		_ = log.Close()
	})
}

func completedTurnResponse(t *testing.T, action whileClassifying, choice string, tasks int, confidence float32, workProbability float64, status int) {
	t.Helper()
	requested := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	dropRelease := func() { releaseOnce.Do(func() { close(release) }) }
	released := false
	server := make(chan error, 1)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if action == whileClassifyingChild {
			t.Error("a child requested classification")
			return
		}
		if r.URL.Path == "/v2/message-relevance" {
			if request["message"] != "Waiting for my agent to finish." {
				t.Errorf("message = %v", request)
			}
			if action == whileClassifyingFollowUp {
				<-release
			}
			isAns := action == whileClassifyingFollowUp
			answer := messageScores(isAns, 1)
			var pin, skip, direct, routine, explicit, work float64
			if isAns {
				pin, skip, direct, routine, explicit, work = 1, 0, 1, 0, 1, 0
			} else {
				pin, skip, direct, routine, explicit, work = 0, 1, 0, 1, 0, 1
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
				"answer": answer.Answer,
				"answer_operator_view": map[string]any{"probabilities": map[string]float64{
					"pin_as_answer": pin, "skip_not_answer": skip,
				}},
				"answer_role": map[string]any{"probabilities": map[string]float64{
					"direct_answer":                      direct,
					"implicit_review_or_check_result":    0,
					"partial_finding_or_correction":      0,
					"unsolicited_info_on_work_order":     0,
					"already_answered_recap_or_followup": 0,
					"plan_promise_or_unconfirmed_guess":  0,
					"sidestep_or_question_back_only":     0,
					"routine_action_or_progress":         routine,
				}},
				"user_intent_in_context": map[string]any{"probabilities": map[string]float64{
					"explicit_question":             explicit,
					"implicit_info_review_or_check": 0,
					"task_plus_info_or_audit":       0,
					"pure_work_or_approval":         work,
				}},
				"importance": answer.Importance,
			}}); err != nil {
				t.Error(err)
			}
			return
		}
		server <- func() error {
			if request["phase"] != "replied" {
				return fmt.Errorf("phase %v", request["phase"])
			}
			if request["assistant_text_tail"] != "Waiting for my agent to finish." {
				return fmt.Errorf("assistant_text_tail %v", request["assistant_text_tail"])
			}
			if request["background_commands"] != float64(tasks) {
				return fmt.Errorf("background_commands %v", request["background_commands"])
			}
			requested <- struct{}{}
			<-release
			if !released {
				return nil
			}
			work := choice
			if choice == "user" || choice == "background_work" {
				work = "waiting"
			}
			input := "none"
			if choice == "user" {
				input = "required"
			}
			var questions map[string]struct {
				Criteria map[string]any `json:"criteria"`
			}
			if err := json.Unmarshal([]byte(core.Questions), &questions); err != nil {
				return err
			}
			answers := map[string]any{}
			for axis, question := range questions {
				var winner string
				switch axis {
				case "work":
					winner = work
				case "input":
					winner = input
				case "failure", "attention":
					winner = "none"
				case "background":
					winner = "unclear"
				case "permission_veto":
					winner = "unknown"
				case "turn_state":
					winner = "wait"
					if work == "finished" {
						winner = "finished"
					}
				default:
					return fmt.Errorf("unexpected axis %s", axis)
				}
				probability := 1.0
				if axis == "work" || axis == "turn_state" {
					probability = workProbability
				}
				scores := map[string]float64{}
				for name := range question.Criteria {
					if name == winner {
						scores[name] = probability
					} else {
						scores[name] = (1.0 - probability) / float64(len(question.Criteria)-1)
					}
				}
				answers[axis] = map[string]any{"probabilities": scores}
			}
			// The proxy's own error bodies: only `invalid_evidence` says the
			// request itself is bad; a provider failure keeps the provider's
			// status.
			var replyBody any
			switch status {
			case 200:
				replyBody = map[string]any{"answers": answers}
			case 400:
				replyBody = map[string]any{"error": "invalid_evidence"}
			default:
				replyBody = map[string]any{"error": "fastino_request_failed"}
			}
			encoded, err := json.Marshal(replyBody)
			if err != nil {
				return err
			}
			_ = confidence
			w.WriteHeader(status)
			_, err = w.Write(encoded)
			return err
		}()
	}))
	endpoint := host.URL
	defer host.Close()
	defer dropRelease()

	temp := t.TempDir()
	durable, err := openRelay(t, temp, verdictTestsSessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := durable.setManagedSubagent(action == whileClassifyingChild); err != nil {
		t.Fatal(err)
	}
	setVerdictHarness(t, durable, core.HarnessKindClaude)
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	fixtures := make([]AirTaskFixture, 0, tasks)
	for id := range tasks {
		fixtures = append(fixtures, AirTaskFixture{TaskID: strconv.Itoa(id), Description: "Old provisioning wait"})
	}
	if err := durable.setAirTasks(fixtures); err != nil {
		t.Fatal(err)
	}
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	submitResponse := durable.Handle(core.RelayRequestEnvelope{
		RequestID:       "submit-prompt-1",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "prompt-1",
			Command:   core.RelayCommandPrompt{Prompt: startupTextPrompt("Do the work")},
		},
	})
	if _, ok := submitResponse.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("submit: %#v", submitResponse.Body)
	}
	relay := NewRelayCell(durable)
	eventsQueue := newRuntimeEventQueue(16)
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(4)
	userShells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(eventsQueue))
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	scopedLogCaptureSeesEveryCallsite()
	logPath := filepath.Join(temp, "worker.log")
	verdictTestsCaptureLog(t, logPath)
	coordinatorCtx, abort := context.WithCancel(context.Background())
	defer abort()
	coordinator := core.Spawn(func() error {
		return runRelayCoordinatorWithVerdict(coordinatorCtx, relay, runtimeEventReceiverFrom(eventsQueue), wakes, commands, userShells, nil, client, nil)
	})
	joinCoordinator := func(description string) {
		t.Helper()
		result := testSupportWaitFor(description, func() error {
			err, joinErr := coordinator.Join(context.Background())
			return errors.Join(err, joinErr)
		})
		if result != nil {
			t.Fatalf("%s: %v", description, result)
		}
	}
	state := func() core.RelayOperationalState {
		return RelayWriteValue(relay, func(guard *DurableRelay) core.RelayOperationalState {

			return guard.OperationalState()
		})
	}
	waitUntilState := func(description string, condition func(core.RelayOperationalState) bool) {
		t.Helper()
		testSupportWaitFor(description, func() struct{} {
			for !condition(state()) {
				time.Sleep(5 * time.Millisecond)
			}
			return struct{}{}
		})
	}
	requestedBy := func(wait time.Duration) bool {
		select {
		case <-requested:
			return true
		case <-time.After(wait):
			return false
		}
	}
	sendTestEvent(eventsQueue, core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		if _, ok := command.(CommandRequestPrompt); !ok {
			t.Fatalf("dispatched %#v", command)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the prompt was not dispatched")
	}
	if action == whileClassifyingChild {
		if requestedBy(1100 * time.Millisecond) {
			t.Fatal("a child's turn was classified")
		}
		if state().ActivePrompt == nil {
			t.Fatal("the child's prompt is no longer active")
		}
	}
	sendTestEvent(eventsQueue, core.RuntimeEventSessionUpdate{Update: json.RawMessage(`{"sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"Waiting for my agent to finish."}}`)})
	sendTestEvent(eventsQueue, core.RuntimeEventPromptFinished{RequestID: "prompt-1", StopReason: "end_turn"})
	if action == whileClassifyingChild {
		waitUntilState("child completion", func(state core.RelayOperationalState) bool { return state.ActivePrompt == nil })
		if requestedBy(1100 * time.Millisecond) {
			t.Fatal("a child's turn was classified")
		}
		current := state()
		if current.RetryAssessmentPending {
			t.Error("a child's assessment is pending a retry")
		}
		if current.Assessment == nil || current.Assessment.Current() {
			t.Errorf("assessment %#v", current.Assessment)
		}
		if current.IsQuiet() != (tasks == 0) {
			t.Errorf("quiet %v with %d tasks", current.IsQuiet(), tasks)
		}
		var handback *VerdictClient
		relay.Write(func(guard *DurableRelay) {
			handback = guard.verdictClient
		})
		if handback == nil {
			t.Error("the handback check has no classifier")
		}
		sendTestEvent(eventsQueue, core.RuntimeEventStopped{})
		joinCoordinator("child coordinator shutdown")
		return
	}
	testSupportWaitFor("the local classifier request", func() struct{} {
		<-requested
		return struct{}{}
	})
	// Completion is published even while the classifier HTTP response is
	// blocked.
	if state().ActivePrompt != nil {
		t.Error("completion waited for the classifier")
	}
	if activity := state(); activity.ActivityState().Kind == core.ActivityStateExpecting {
		t.Error("the turn is still expected to continue")
	}
	readLog := func() string {
		log, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(log)
	}
	if action == whileClassifyingStop {
		sendTestEvent(eventsQueue, core.RuntimeEventStopped{})
		joinCoordinator("classifier coordinator shutdown")
		dropRelease()
		if err := <-server; err != nil {
			t.Fatal(err)
		}
		log := readLog()
		if !strings.Contains(log, "GLiDE classification requested") {
			t.Error(log)
		}
		if !strings.Contains(log, "cancelled") {
			t.Error(log)
		}
		return
	}
	barrier := func(id string, command core.RelayCommand) {
		t.Helper()
		var response core.RelayResponseEnvelope
		relay.Write(func(guard *DurableRelay) {
			response = guard.Handle(core.RelayRequestEnvelope{
				RequestID:       "request-" + id,
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestSubmit{CommandID: id, Command: command},
			})
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%#v", response)
		}
	}
	if action == whileClassifyingFollowUp {
		barrier("prompt-next", prompt("What about the next job?"))
		if err := wakes.trySend(); err != nil {
			t.Fatal(err)
		}
		waitUntilState("next turn runs without waiting for the answer", func(s core.RelayOperationalState) bool {
			return s.ActivePrompt != nil && s.ActivePrompt.CommandID == "prompt-next"
		})
	}
	var cut *core.RelayCursor
	if action == whileClassifyingCheckpoint {
		barrier("checkpoint-barrier", core.RelayCommandBeginCheckpoint{})
		if err := wakes.trySend(); err != nil {
			t.Fatal(err)
		}
		waitUntilState("the checkpoint cut", func(state core.RelayOperationalState) bool { return state.CheckpointReady != nil })
		cut = state().CheckpointReady
	}
	released = true
	dropRelease()
	if err := testSupportWaitFor("the local classifier response", func() error { return <-server }); err != nil {
		t.Fatal(err)
	}
	switch {
	case cut != nil:
		// The answer is back, but the barrier holds its cut: the answer
		// waits.
		time.Sleep(200 * time.Millisecond)
		current := state()
		if current.LatestOrdinal != cut.Ordinal {
			t.Errorf("latest ordinal %d moved past the cut %d", current.LatestOrdinal, cut.Ordinal)
		}
		if current.Assessment == nil || current.Assessment.Status != core.StatusPending {
			t.Errorf("assessment %#v", current.Assessment)
		}
		barrier("checkpoint-release", core.RelayCommandReleaseCheckpoint{BarrierCommandID: "checkpoint-barrier"})
		if err := wakes.trySend(); err != nil {
			t.Fatal(err)
		}
		waitUntilState("the held classifier answer after checkpoint release", func(state core.RelayOperationalState) bool {
			return state.Assessment != nil && state.Assessment.Status != core.StatusPending
		})
		if state().LatestOrdinal <= cut.Ordinal {
			t.Error("the held answer was never journaled")
		}
	case action == whileClassifyingFollowUp:
		waitUntilState("earlier answer arrives during the next prompt", func(s core.RelayOperationalState) bool {
			return len(s.NotificationStack.Entries) == 1
		})
		s := state()
		e := s.NotificationStack.Entries[0]
		if e.Relevance == nil || !e.Relevance.Answer || s.OpenRequest != nil || s.ActivePrompt == nil || s.ActivePrompt.CommandID != "prompt-next" {
			t.Fatalf("late answer applied as a control decision: %+v", e)
		}
	case action == whileClassifyingWait:
		waitUntilState("the classifier's activity decision", func(state core.RelayOperationalState) bool {
			if choice == "background_work" {
				return state.ExpectedContinuation != nil
			}
			return state.InferredIdleSinceMs != nil
		})
		current := state()
		if len(current.BackgroundCommands) != tasks {
			t.Errorf("%d background commands, want %d", len(current.BackgroundCommands), tasks)
		}
		activity := current.ActivityState()
		if choice == "background_work" {
			if activity.IsWorking() != (tasks > 0) {
				t.Errorf("working %v with %d tasks", activity.IsWorking(), tasks)
			}
		} else if !activity.IsIdle() {
			t.Errorf("activity %#v", activity)
		}
		if tasks > 0 && current.IsQuiet() {
			t.Error("a session with background tasks is quiet")
		}
		// Autonomous output starts a real harness turn and clears the guess.
		sendTestEvent(eventsQueue, core.RuntimeEventSessionUpdate{Update: json.RawMessage(`{"sessionUpdate":"agent_message_chunk", "content":{"type":"text", "text":"The agent finished."}}`)})
		waitUntilState("the new autonomous harness turn", func(state core.RelayOperationalState) bool { return state.HarnessTurn != nil })
	case action == whileClassifyingKeepCurrent:
		expected := core.StatusAssessed
		if status != 200 && status != 400 {
			expected = core.StatusFailed
		}
		waitUntilState("the classifier assessment result", func(state core.RelayOperationalState) bool {
			return state.Assessment != nil && state.Assessment.Status == expected
		})
		current := state()
		if status == 400 {
			// A refusal a retry cannot fix finishes the assessment.
			a := current.Assessment
			if a.Reason != "classifier_rejected" {
				t.Errorf("reason %q", a.Reason)
			}
			if a.Action != nil || a.Attention != nil {
				t.Errorf("assessment %#v", a)
			}
		}
		if kind := current.ActivityState().Kind; kind != core.ActivityStateBackground {
			t.Errorf("activity %v", kind)
		}
		if current.InferredIdleSinceMs != nil {
			t.Error("an uncertain verdict inferred idleness")
		}
	}
	if activity := state(); activity.ActivityState().Kind == core.ActivityStateExpecting {
		t.Error("the turn is still expected to continue")
	}
	sendTestEvent(eventsQueue, core.RuntimeEventStopped{})
	joinCoordinator("classifier coordinator shutdown")
	log := readLog()
	for _, expected := range []string{"GLiDE classification requested", "summary_bytes=", verdictTestsSessionID} {
		if !strings.Contains(log, expected) {
			t.Errorf("log lacks %q: %s", expected, log)
		}
	}
	if strings.Contains(log, "Waiting for my agent to finish.") {
		t.Errorf("payloads must not be logged: %s", log)
	}
	if strings.Contains(log, "fake-key") {
		t.Error(log)
	}
	if action == whileClassifyingWait {
		for _, expected := range []string{"GLiDE classification received", "probabilities=", "applied"} {
			if !strings.Contains(log, expected) {
				t.Errorf("log lacks %q: %s", expected, log)
			}
		}
	}
}

func TestRepliedVerdictPublishesWithoutDelayingCompletionAndClearsOnOutput(t *testing.T) {
	t.Run("wait", func(t *testing.T) { completedTurnVerdict(t, whileClassifyingWait) })
	t.Run("child", func(t *testing.T) { completedTurnVerdict(t, whileClassifyingChild) })
	t.Run("child-finished", func(t *testing.T) {
		completedTurnWithBackground(t, whileClassifyingChild, "finished", 1)
	})
}

// I2-3: the classifier's answer landed after a close's checkpoint cut and
// made the worker refuse the Close. The answer now waits for the barrier.
// Hard-won: 634af0a: a classifier journal write moved the checkpoint cut and made suspend fail.
func TestAClassifierAnswerWaitsForAReadyCheckpointBarrier(t *testing.T) {
	completedTurnWithBackground(t, whileClassifyingCheckpoint, "finished", 0)
}

func TestRepliedVerdictDeliversAfterFollowUpWithoutBlockingIt(t *testing.T) {
	completedTurnWithBackground(t, whileClassifyingFollowUp, "finished", 0)
}

func TestShutdownCancelsPendingRepliedVerdict(t *testing.T) {
	completedTurnVerdict(t, whileClassifyingStop)
}

func TestProbabilityQualifiedCompletionAndInputReachActivityAtLowConfidence(t *testing.T) {
	for _, choice := range []string{"finished", "user"} {
		t.Run(choice, func(t *testing.T) {
			completedTurnResponse(t, whileClassifyingWait, choice, 4, 0.2, 0.95, 200)
		})
	}
}

func TestUncertainVerdictsAreCachedAndTransportFailuresBackOff(t *testing.T) {
	t.Run("uncertain", func(t *testing.T) {
		completedTurnResponse(t, whileClassifyingKeepCurrent, "finished", 4, 0.5, 0.5, 200)
	})
	t.Run("unclear", func(t *testing.T) {
		completedTurnResponse(t, whileClassifyingKeepCurrent, "unclear", 4, 0.95, 0.95, 200)
	})
	t.Run("unavailable", func(t *testing.T) {
		completedTurnResponse(t, whileClassifyingKeepCurrent, "finished", 4, 0.95, 0.95, 503)
	})
	t.Run("provider rejection retries", func(t *testing.T) {
		// A provider's 4xx can clear once its key is fixed, so it retries too.
		completedTurnResponse(t, whileClassifyingKeepCurrent, "finished", 4, 0.95, 0.95, 401)
	})
	t.Run("final refusal", func(t *testing.T) {
		// Hard-won: #1845: a 400 invalid_evidence was retried every five minutes, forever.
		completedTurnResponse(t, whileClassifyingKeepCurrent, "finished", 4, 0.95, 0.95, 400)
	})
}

// askOnceWithoutAClassifier sends one classification to a closed port,
// logging through whatever logger is current.
func askOnceWithoutAClassifier(t *testing.T) {
	t.Helper()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	evidence := core.TurnEvidence{
		Harness:       core.HarnessKindCodex,
		Phase:         core.TurnPhaseReplied,
		ToolsInFlight: []core.ToolEvidence{},
	}
	attempt, _, _ := client.askGlideLogged(context.Background(), "s", 1, &evidence, &core.ActivityFacts{}, 0)
	if attempt != nil {
		attempt.Close()
	}
}

// The CI flake in order: this test's logger is the only one registered,
// then a goroutine with no logger reaches the Jev log call first.
// Hard-won: ccd520d: parallel callsite initialization made CI log captures miss Jev events.
func TestScopedLogCaptureKeepsACallsiteFirstReachedWithoutASubscriber(t *testing.T) {
	scopedLogCaptureSeesEveryCallsite()
	temp := t.TempDir()
	logPath := filepath.Join(temp, "worker.log")
	restoreLog := testSupportUseSlog(slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() {
		defer close(done)
		askOnceWithoutAClassifier(t)
	}()
	<-done
	restoreLog()
	verdictTestsCaptureLog(t, logPath)
	askOnceWithoutAClassifier(t)
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "GLiDE classification requested") {
		t.Error(string(log))
	}
}

// verdictTestsReadGlideRequest reads one GLiDE HTTP request and returns its
// JSON body.
func verdictTestsReadGlideRequest(stream net.Conn) (map[string]any, error) {
	reader := bufio.NewReader(stream)
	length := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if line == "\r\n" {
			break
		}
		if value, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			if length, err = strconv.Atoi(strings.TrimSpace(value)); err != nil {
				return nil, err
			}
		}
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	var request map[string]any
	return request, json.Unmarshal(body, &request)
}

type quotaCase int

const (
	quotaCaseUntimedRecovery quotaCase = iota
	quotaCaseFailedBackoff
	quotaCaseProseOnly
	quotaCasePausedGoal
)

func completedQuotaTurn(t *testing.T, quota quotaCase) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := "http://" + listener.Addr().String()
	var requests atomic.Int64
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			if _, err := verdictTestsReadGlideRequest(stream); err == nil {
				requests.Add(1)
				_, _ = stream.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			}
			stream.Close()
		}
	}()
	providerError := jsonvalue.Object{{Key: "message", Value: "Plan usage exhausted"}, {Key: "code", Value: "usageLimitExceeded"}}
	if quota == quotaCaseProseOnly {
		providerError = jsonvalue.Object{{Key: "message", Value: "RPM quota exceeded"}}
	}
	diagnostic := core.TurnDiagnosticFromProvider(providerError)
	temp := t.TempDir()
	durable, err := openRelay(t, temp, verdictTestsSessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	submit := func(relay *DurableRelay, id string, command core.RelayCommand) {
		t.Helper()
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "submit-" + id,
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestSubmit{CommandID: id, Command: command},
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%#v", response)
		}
	}
	submit(durable, "prompt-1", core.RelayCommandPrompt{Prompt: core.PromptBlocks()})
	var failed *core.TurnAssessment
	if quota == quotaCaseFailedBackoff {
		// Write and reopen the durable state left by a worker that asked
		// GLiDE. Install the harness on the reopened relay so only it
		// settles locally.
		if _, err := durable.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
			t.Fatal(err)
		}
		claimed, err := durable.ClaimPendingCommands(true)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claimed %d: %v", len(claimed), err)
		}
		if _, err := durable.RecordCommandCompleted("prompt-1", core.RelayCommandOutcomePrompt{
			StopReason: core.QuotaStopReason,
			Diagnostic: diagnostic,
		}); err != nil {
			t.Fatal(err)
		}
		pending := durable.OperationalState().Assessment
		if err := durable.failTurnAssessment(pending.Revision, "classifier_failed"); err != nil {
			t.Fatal(err)
		}
		durable.Shutdown()
		durable, err = openRelay(t, temp, verdictTestsSessionID, "test")
		if err != nil {
			t.Fatal(err)
		}
		failed = durable.OperationalState().Assessment
		if failed.Status != core.StatusFailed {
			t.Fatalf("status = %v", failed.Status)
		}
		if failed.RetryAtMs == nil || *failed.RetryAtMs <= core.EpochMillis() {
			t.Fatalf("retry at %v", failed.RetryAtMs)
		}
	}
	setVerdictHarness(t, durable, core.HarnessKindCodex)
	if quota == quotaCaseUntimedRecovery {
		durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
		if err := durable.setAirTasks([]AirTaskFixture{{TaskID: "background-task", Description: "Waiting for a build"}}); err != nil {
			t.Fatal(err)
		}
	}
	relay := NewRelayCell(durable)
	eventsQueue := newRuntimeEventQueue(4)
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(4)
	userShells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(eventsQueue))
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	coordinatorCtx, abort := context.WithCancel(context.Background())
	defer abort()
	coordinator := core.Spawn(func() error {
		return runRelayCoordinatorWithVerdict(coordinatorCtx, relay, runtimeEventReceiverFrom(eventsQueue), wakes, commands, userShells, nil, client, nil)
	})
	if failed == nil {
		sendTestEvent(eventsQueue, core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
		select {
		case <-commands.rx.Ready():
			command, _, _ := commands.rx.TryRecv()
			if _, ok := command.(CommandRequestPrompt); !ok {
				t.Fatalf("dispatched %#v", command)
			}
		case <-time.After(ioTimeout):
			t.Fatal("the prompt was not dispatched")
		}
		if quota == quotaCasePausedGoal {
			sendTestEvent(eventsQueue, core.RuntimeEventSessionUpdate{Update: json.RawMessage(`{"sessionUpdate":"session_info_update","_meta":{"goal":{"objective":"Build it","createdAt":1,"status":"paused"}}}`)})
		}
		// The harness can use QuotaLimit even for a prose-only diagnosis.
		sendTestEvent(eventsQueue, core.RuntimeEventPromptFinished{RequestID: "prompt-1", StopReason: core.QuotaStopReason, Diagnostic: diagnostic})
	}
	expectedStatus := core.StatusDeferred
	switch quota {
	case quotaCaseProseOnly:
		expectedStatus = core.StatusFailed
	case quotaCasePausedGoal:
		expectedStatus = core.StatusSuperseded
	default:
	}
	settled := testSupportWaitFor("the completed quota turn assessment", func() core.TurnAssessment {
		for {
			var assessment *core.TurnAssessment
			relay.Write(func(guard *DurableRelay) {
				assessment = guard.OperationalState().Assessment
			})
			if assessment != nil && assessment.Status == expectedStatus &&
				(quota != quotaCaseProseOnly || requests.Load() == 1) {
				return *assessment
			}
			time.Sleep(time.Millisecond)
		}
	})
	if quota == quotaCaseProseOnly {
		if settled.Action != nil {
			t.Fatalf("action = %v", *settled.Action)
		}
	} else {
		if settled.Action == nil || *settled.Action != core.AssessmentActionRecoverQuota {
			t.Fatalf("action = %v", settled.Action)
		}
		if settled.Verdict != nil || settled.Glide != nil || settled.RetryAtMs != nil {
			t.Fatalf("settled = %#v", settled)
		}
		reason := "quota_resolution_required"
		if quota == quotaCasePausedGoal {
			reason = "automatic_action_suppressed"
		}
		if settled.Reason != reason {
			t.Fatalf("reason = %q, want %q", settled.Reason, reason)
		}
	}
	if failed != nil {
		if settled.TurnID != failed.TurnID || settled.CompletedOrdinal != failed.CompletedOrdinal ||
			settled.Revision != failed.Revision || !reflect.DeepEqual(settled.Completion, failed.Completion) ||
			settled.Failures != failed.Failures {
			t.Fatalf("settled %#v does not continue %#v", settled, failed)
		}
	}
	if quota == quotaCaseUntimedRecovery {
		relay.Write(func(guard *DurableRelay) {
			state := guard.OperationalState()
			if len(state.BackgroundCommands) != 1 {
				t.Fatalf("background commands = %#v", state.BackgroundCommands)
			}
			submit(guard, "record-quota-recovery", core.RelayCommandSetQuotaRecovery{
				Expected: core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
				Recovery: &core.QuotaRecovery{
					UserCommandID:      "prompt-1",
					CompletedCommandID: "prompt-1",
					ProfileID:          "isolated-quota-test",
					Notice:             "Quota deadline unavailable",
				},
			})
		})
		// Each wake waits for the previous one to be taken, so the third
		// proves the coordinator returned to its assessment loop after
		// processing the first.
		for range 3 {
			testSupportWaitFor("the coordinator to process recovery", func() struct{} {
				wakes.wakes <- struct{}{}
				return struct{}{}
			})
		}
		var recovered *core.TurnAssessment
		relay.Write(func(guard *DurableRelay) {
			recovered = guard.OperationalState().Assessment
		})
		if recovered.Status != core.StatusAssessed || recovered.Action == nil ||
			*recovered.Action != core.AssessmentActionRecoverQuota ||
			recovered.Reason != "quota_deadline_unavailable" ||
			recovered.Revision != settled.Revision || recovered.Glide != nil {
			t.Fatalf("recovered = %#v", recovered)
		}
	}
	sendTestEvent(eventsQueue, core.RuntimeEventStopped{})
	if err := testSupportWaitFor("quota coordinator shutdown", func() error {
		err, joinErr := coordinator.Join(context.Background())
		return errors.Join(err, joinErr)
	}); err != nil {
		t.Fatal(err)
	}
	want := int64(0)
	if quota == quotaCaseProseOnly {
		want = 1
	}
	if got := requests.Load(); got != want {
		t.Fatalf("GLiDE requests = %d, want %d", got, want)
	}
}

// Hard-won: 2026-11-22 live GLiDE 502 outage blocked top-level typed QuotaLimit automove
func TestTypedQuotaSettlesLocallyAndUntimedRecoveryDoesNotReaskGlide(t *testing.T) {
	completedQuotaTurn(t, quotaCaseUntimedRecovery)
}

func TestTypedQuotaSettlesDuringAPersistedGlideBackoff(t *testing.T) {
	completedQuotaTurn(t, quotaCaseFailedBackoff)
}

func TestProseOnlyQuotaStillAsksGlide(t *testing.T) {
	completedQuotaTurn(t, quotaCaseProseOnly)
}

func TestTypedQuotaRespectsAPausedGoalWithoutAskingGlide(t *testing.T) {
	completedQuotaTurn(t, quotaCasePausedGoal)
}

func liveSyncRefGit(t *testing.T, path string, args ...string) {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(path, &checkpoint.GitCommand{Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("git %v: %s", args, fromUTF8Lossy(output.Stderr))
	}
}

func TestLiveSyncReportsRefChangesAfterToolCompletions(t *testing.T) {
	temp := t.TempDir()
	repo := filepath.Join(temp, "repo")
	if err := os.Mkdir(repo, 0o777); err != nil {
		t.Fatal(err)
	}
	liveSyncRefGit(t, repo, "init", "-q")
	liveSyncRefGit(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"commit", "--allow-empty", "-qm", "initial")
	durable, err := openRelay(t, filepath.Join(temp, "relay"), "018f9dd2-a3b4-7c8d-9000-123456789abc", "1")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	changes := relay.gitRefChanges
	changed := changes.Changed()
	monitor := startRefMonitor(repo, relay)
	defer monitor.close()
	completed := core.RuntimeEventSessionUpdate{
		Update: json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"one","status":"completed"}`),
	}
	if !toolCallFinished(completed) {
		t.Fatal("a completed tool call update was not recognized")
	}
	monitor.toolFinished()
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("the first tool completion was not reported")
	}
	changed = changes.Changed()
	liveSyncRefGit(t, repo, "branch", "new-ref")
	monitor.toolFinished()
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("the new ref was not reported")
	}
}

// A Git that the kernel holds in a file system that does not answer ends only
// when the file system does. The probe here ignores its cancellation the same
// way.
func TestClosingTheRefMonitorLeavesAProbeThatCannotEnd(t *testing.T) {
	durable, err := openRelay(t, filepath.Join(t.TempDir(), "relay"), "018f9dd2-a3b4-7c8d-9000-123456789abc", "1")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	probing, answer := make(chan struct{}), make(chan struct{})
	monitor := startRefMonitorWith(relay, func(context.Context) ([]gitRefProbe, error) {
		close(probing)
		<-answer
		return []gitRefProbe{{stdout: []byte("late")}}, nil
	}, 10*time.Millisecond)
	<-probing
	monitor.toolFinished()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		monitor.close()
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Error("close waits for a probe that cannot end")
	}
	close(answer)
	select {
	case <-monitor.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the monitor's loop did not end after its probe did")
	}
	if changes := relay.gitRefChanges.Borrow(); changes != 0 {
		t.Fatalf("a closed monitor reported %d ref changes", changes)
	}
}

// rawLaunchRelay is a relay with write as the pending launch-record callback.
func rawLaunchRelay(t *testing.T, write func(context.Context) error) *RelayCell {
	t.Helper()
	durable, err := openRelay(t, t.TempDir(), "raw-launch", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := newTestRelayCell(t, durable)
	relay.Write(func(guard *DurableRelay) {
		setVerdictHarness(t, guard, core.HarnessKindCodex)
		guard.rawLaunch = &pendingRawLaunch{write: write}
	})
	return relay
}

// prepareRawLaunch reads the checkout's launch record, as preparation does
// before the agent exists, and returns its write.
func prepareRawLaunch(t *testing.T, launch core.WorkerLaunchConfig) func(context.Context) error {
	t.Helper()
	prepared, err := checkpoint.PrepareLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
	if err != nil || prepared == nil {
		t.Fatalf("prepare launch record: %v, %v", prepared, err)
	}
	return prepared.WriteIfAbsent
}

// rawLaunchVisible is whether the relay shows the session as ready.
func rawLaunchVisible(relay *RelayCell) bool {
	return RelayReadValue(relay, func(guard *DurableRelay) bool {
		state := guard.OperationalState()
		return state.NativeSessionIsReady() || guard.isAcpReady()
	})
}

var (
	rawLaunchOpened     core.RuntimeEvent = core.RuntimeEventSessionStarted{NativeSessionID: "native"}
	rawLaunchConfigured core.RuntimeEvent = core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
)

// rawLaunchRun is the real coordinator serving a relay whose launch record is
// pending, inside a synctest bubble. The test is the harness: it sends the
// runtime events and takes the commands the coordinator hands to it.
type rawLaunchRun struct {
	t           *testing.T
	relay       *RelayCell
	events      *RuntimeEventSender
	commands    *commandChannel
	wakes       *dispatchWakeChannel
	quiesce     *quiesceQueue
	coordinator *core.JoinHandle[error]
	abort       context.CancelFunc
	barriers    int
}

func startRawLaunchCoordinator(t *testing.T, relay *RelayCell, startup *harnessStartup) *rawLaunchRun {
	t.Helper()
	sender, received := newRuntimeEventChannel(8)
	run := &rawLaunchRun{
		t: t, relay: relay, events: sender, commands: newCommandChannel(4),
		wakes: newDispatchWakeChannel(), quiesce: newQuiesceQueue(),
	}
	shells := NewUserShellRegistry(t.TempDir(), map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	ctx, abort := context.WithCancel(context.Background())
	run.abort = abort
	run.coordinator = core.Spawn(func() error {
		_, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, run.wakes, run.commands, shells,
			&taskMonitors{}, nil, nil, startup, nil, nil, run.quiesce, newCancellationToken())
		return err
	})
	t.Cleanup(func() { _ = run.end() })
	return run
}

// end stops the coordinator as a worker shutdown does and returns how it ended.
func (r *rawLaunchRun) end() error {
	r.abort()
	ended, err := r.coordinator.Join(context.Background())
	if err != nil {
		return err
	}
	return ended
}

func (r *rawLaunchRun) stopped() bool {
	select {
	case <-r.coordinator.Done():
		return true
	default:
		return false
	}
}

// settle sends events, then a notice behind them, and waits until every
// goroutine is blocked. The coordinator has then done all it can, and that it
// journaled the notice shows it was not held up by the write.
func (r *rawLaunchRun) settle(events ...core.RuntimeEvent) {
	r.t.Helper()
	r.barriers++
	barrier := fmt.Sprintf("barrier %d", r.barriers)
	for _, event := range append(events, core.RuntimeEventNotice{Message: barrier}) {
		if err := r.events.Send(context.Background(), event); err != nil {
			r.t.Fatal(err)
		}
	}
	synctest.Wait()
	var journaled bool
	r.relay.Read(func(guard *DurableRelay) {
		after, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			r.t.Error(err)
		}
		for _, event := range after {
			notice, ok := event.Observation.(core.RelayObservationNotice)
			journaled = journaled || (ok && notice.Message == barrier)
		}
	})
	if !journaled && !r.stopped() {
		r.t.Fatal("the coordinator did not apply its events")
	}
}

// prompt takes the prompt the coordinator handed to the harness, or "".
func (r *rawLaunchRun) prompt() string {
	r.t.Helper()
	command, ok, _ := r.commands.rx.TryRecv()
	if !ok {
		return ""
	}
	prompt, isPrompt := command.(CommandRequestPrompt)
	if !isPrompt {
		r.t.Fatalf("dispatched %#v", command)
	}
	return prompt.RequestID
}

// Repeated configuration starts only one write. The coordinator can still
// record events while readiness and the first prompt wait for that write.
func TestRawLaunchBaseIsWrittenBeforeReadinessAndDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		launch := rawReviewLaunch(t, t.TempDir())
		write := prepareRawLaunch(t, launch)
		var calls atomic.Int32
		release := make(chan struct{})
		relay := rawLaunchRelay(t, func(ctx context.Context) error {
			calls.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			return write(ctx)
		})
		startupSubmit(t, relay, "initial-prompt", core.RelayCommandPrompt{Prompt: startupTextPrompt("first")})
		clock := newManualCoordinatorClock()
		startup := newHarnessStartupOn(clock)
		run := startRawLaunchCoordinator(t, relay, &startup)
		run.settle(rawLaunchOpened, rawLaunchConfigured, rawLaunchConfigured)
		clock.advance(core.NativeSessionStartupTimeout - time.Second)
		run.settle(rawLaunchConfigured)
		if id := run.prompt(); id != "" || rawLaunchVisible(relay) || run.stopped() || calls.Load() != 1 {
			t.Fatalf("while writing: dispatched %q, visible %v, stopped %v, %d writes", id, rawLaunchVisible(relay), run.stopped(), calls.Load())
		}
		close(release)
		synctest.Wait()
		record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
		if id := run.prompt(); id != "initial-prompt" || !rawLaunchVisible(relay) || run.stopped() || record == nil || err != nil {
			t.Fatalf("after the write: dispatched %q, visible %v, stopped %v, record %v, %v", id, rawLaunchVisible(relay), run.stopped(), record, err)
		}
	})
}

func TestRawLaunchBaseSurvivesBridgeRestart(t *testing.T) {
	for _, order := range []string{"write first", "configure first"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				launch := rawReviewLaunch(t, t.TempDir())
				write := prepareRawLaunch(t, launch)
				release := make(chan struct{})
				var calls atomic.Int32
				var cancelled atomic.Bool
				relay := rawLaunchRelay(t, func(ctx context.Context) error {
					calls.Add(1)
					select {
					case <-release:
						return write(ctx)
					case <-ctx.Done():
						cancelled.Store(true)
						return ctx.Err()
					}
				})
				startup := newHarnessStartupOn(newManualCoordinatorClock())
				run := startRawLaunchCoordinator(t, relay, &startup)
				check := func(ready bool) {
					t.Helper()
					if cancelled.Load() || calls.Load() != 1 || rawLaunchVisible(relay) != ready || run.stopped() {
						t.Fatalf("cancelled %v, %d writes, visible %v, stopped %v", cancelled.Load(), calls.Load(), rawLaunchVisible(relay), run.stopped())
					}
				}
				run.settle(rawLaunchOpened, rawLaunchConfigured)
				check(false)
				run.settle(core.RuntimeEventHarnessRestarting{Message: "restart"})
				check(false)
				run.settle(rawLaunchOpened)
				check(false)

				finish := func() {
					close(release)
					synctest.Wait()
					record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
					if err != nil || record == nil {
						t.Fatalf("launch record %v, %v", record, err)
					}
				}
				if order == "write first" {
					finish()
					check(false)
					run.settle(rawLaunchConfigured)
				} else {
					run.settle(rawLaunchConfigured)
					check(false)
					run.settle(rawLaunchConfigured)
					check(false)
					finish()
				}
				check(true)
				run.settle(rawLaunchConfigured)
				check(true)
			})
		})
	}
}

// A start that fails or stops before configuring leaves no record, so the
// retry records the checkout as it is then, after a commit in between. Every
// configuration of a batch, and a later one, runs the write once.
func TestRawLaunchBaseOfARetryFollowsTheCheckoutAndIsWrittenOnce(t *testing.T) {
	for name, failure := range map[string]core.RuntimeEvent{
		"fault":   core.RuntimeEventSessionFault{Message: "the bridge failed"},
		"stopped": core.RuntimeEventStopped{},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				launch := rawReviewLaunch(t, t.TempDir())
				var calls atomic.Int32
				counted := func() func(context.Context) error {
					write := prepareRawLaunch(t, launch)
					return func(ctx context.Context) error { calls.Add(1); return write(ctx) }
				}
				startup := newHarnessStartupOn(systemCoordinatorClock{})
				first := startRawLaunchCoordinator(t, rawLaunchRelay(t, counted()), &startup)
				first.settle(rawLaunchOpened, failure)
				if _, fault := failure.(core.RuntimeEventSessionFault); !first.stopped() || fault != (first.end() != nil) {
					t.Fatalf("the start did not end as %s: stopped %v", name, first.stopped())
				}
				requireNoRawLaunch(t, launch)

				testSupportGit(launch.Cwd, "commit", "--allow-empty", "-qm", "before the retry")
				head := testSupportGit(launch.Cwd, "rev-parse", "HEAD")
				retried := rawLaunchRelay(t, counted())
				second := startRawLaunchCoordinator(t, retried, nil)
				second.settle(rawLaunchOpened, rawLaunchConfigured, rawLaunchConfigured)
				second.settle(rawLaunchConfigured)
				record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
				if err != nil || record == nil || record.Base != head || calls.Load() != 1 || !rawLaunchVisible(retried) {
					t.Fatalf("record %+v (%v) for head %s, %d writes", record, err, head, calls.Load())
				}
			})
		})
	}
}

// The first configuration starts the publication deadline. Only a result
// received before expiry can release readiness and the queued checkpoint.
func TestRawLaunchBaseStallFailsStartupUnlessTheWriteEndsInTime(t *testing.T) {
	const allowance = core.NativeSessionStartupTimeout
	for name, outcome := range map[string]string{
		"stalled write":          "stalled",
		"write succeeds in time": "succeeds",
		"write fails in time":    "fails",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				launch := rawReviewLaunch(t, t.TempDir())
				write := prepareRawLaunch(t, launch)
				release := make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				t.Cleanup(finish)
				var cancelled atomic.Bool
				relay := rawLaunchRelay(t, func(ctx context.Context) error {
					select {
					case <-release:
						if outcome == "fails" {
							return &os.PathError{Op: "write", Path: launch.Cwd, Err: errors.New("read-only file system")}
						}
						return write(ctx)
					case <-ctx.Done():
						// A write that outlives its cancellation reports late.
						cancelled.Store(true)
						<-release
						return nil
					}
				})
				clock := newManualCoordinatorClock()
				startup := newHarnessStartupOn(clock)
				run := startRawLaunchCoordinator(t, relay, &startup)
				checkpointed := func() bool {
					return RelayReadValue(relay, func(guard *DurableRelay) bool {
						return guard.OperationalState().CheckpointReady != nil
					})
				}

				// Start the write with one second left on the opening deadline.
				// A duplicate configuration must not extend the new deadline.
				run.settle(rawLaunchOpened)
				clock.advance(allowance - time.Second)
				run.settle(rawLaunchConfigured)
				clock.advance(allowance - time.Second)
				run.settle(rawLaunchConfigured)
				relay.Write(func(guard *DurableRelay) { submitRelay(guard, "launch-cut", core.RelayCommandBeginCheckpoint{}) })
				if err := run.wakes.trySend(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if rawLaunchVisible(relay) || checkpointed() || run.stopped() || cancelled.Load() {
					t.Fatalf("while writing: visible %v, checkpointed %v, stopped %v, write cancelled %v",
						rawLaunchVisible(relay), checkpointed(), run.stopped(), cancelled.Load())
				}

				if outcome == "stalled" {
					clock.advance(time.Second)
					synctest.Wait()
					var failure core.WorkerHarnessStartupFailure
					want := fmt.Sprintf("writing the session launch baseline made no progress for %ds", int(allowance/time.Second))
					if !run.stopped() || !cancelled.Load() {
						t.Fatalf("at the end of the allowance: stopped %v, write cancelled %v", run.stopped(), cancelled.Load())
					}
					if err := run.end(); !errors.As(err, &failure) || failure.Message != want {
						t.Fatalf("the worker ended with %v, want a startup failure %q", err, want)
					}
					for _, late := range []bool{false, true} {
						if late {
							finish()
							synctest.Wait()
						}
						if rawLaunchVisible(relay) || checkpointed() {
							t.Fatalf("late write %v: visible %v, checkpointed %v", late, rawLaunchVisible(relay), checkpointed())
						}
					}
					return
				}

				finish()
				synctest.Wait()
				clock.advance(2 * allowance)
				synctest.Wait()
				if !rawLaunchVisible(relay) || !checkpointed() || run.stopped() || cancelled.Load() || !startup.deadline.IsZero() {
					t.Fatalf("after the write: visible %v, checkpointed %v, stopped %v, write cancelled %v, deadline %v",
						rawLaunchVisible(relay), checkpointed(), run.stopped(), cancelled.Load(), startup.deadline)
				}
				record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
				if (record != nil) == (outcome == "fails") || err != nil {
					t.Fatalf("write %s: launch record %v, read error %v", outcome, record, err)
				}
			})
		})
	}
}

// The worker's own cancellation ends the wait at once, even when the write
// cannot end, and leaves the session unready.
func TestRawLaunchBaseWorkerCancellationEndsTheWait(t *testing.T) {
	for name, ignoresCancel := range map[string]bool{"write honors cancellation": false, "write ignores cancellation": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// A write that ignores cancellation ends with the bubble.
				unblock := make(chan struct{})
				t.Cleanup(func() { close(unblock) })
				relay := rawLaunchRelay(t, func(ctx context.Context) error {
					if ignoresCancel {
						<-unblock
					}
					<-ctx.Done()
					return ctx.Err()
				})
				run := startRawLaunchCoordinator(t, relay, nil)
				run.settle(rawLaunchOpened, rawLaunchConfigured)
				if err := run.end(); !errors.Is(err, context.Canceled) || rawLaunchVisible(relay) {
					t.Fatalf("after the worker was cancelled: %v, visible %v", err, rawLaunchVisible(relay))
				}
			})
		})
	}
}

func TestRawLaunchBasePrecedesQueuedGoalAndCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		launch := rawReviewLaunch(t, t.TempDir())
		write := prepareRawLaunch(t, launch)
		release := make(chan struct{})
		relay := rawLaunchRelay(t, func(ctx context.Context) error {
			select {
			case <-release:
				return write(ctx)
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		run := startRawLaunchCoordinator(t, relay, nil)
		run.settle(rawLaunchOpened, rawLaunchConfigured)
		relay.Write(func(guard *DurableRelay) {
			submitRelay(guard, "launch-goal", core.RelayCommandGoalControl{Action: core.GoalControlActionResume})
			submitRelay(guard, "launch-cut", core.RelayCommandBeginCheckpoint{})
		})
		if err := run.wakes.trySend(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		checkWaiting := func() {
			t.Helper()
			if cmd, ok, _ := run.commands.rx.TryRecv(); ok || run.stopped() {
				t.Fatalf("unexpected dispatch %#v, stopped %v", cmd, run.stopped())
			}
			relay.Read(func(guard *DurableRelay) {
				state := guard.OperationalState()
				if state.CheckpointBarrier != nil || state.CheckpointReady != nil || guard.snapshot.Dispatches["launch-cut"].State != core.RelayDispatchStateQueued {
					t.Error("checkpoint advanced before goal completion")
				}
			})
		}
		checkWaiting()
		requireNoRawLaunch(t, launch)
		close(release)
		synctest.Wait()
		cmd, _, _ := run.commands.rx.TryRecv()
		rtEqual(t, cmd, CommandRequestGoalControl{RequestID: "launch-goal", Action: core.GoalControlActionResume})
		checkWaiting()
		record, err := checkpoint.ReadLaunchRecord(checkpoint.SystemGit{}, launch.Cwd, launch.SessionID)
		if err != nil || record == nil {
			t.Fatalf("launch record %v, %v", record, err)
		}
		run.settle(core.RuntimeEventGoalControlApplied{RequestID: "launch-goal"})
		relay.Read(func(guard *DurableRelay) {
			state := guard.OperationalState()
			if state.CheckpointBarrier == nil || *state.CheckpointBarrier != "launch-cut" || state.CheckpointReady == nil {
				t.Error("checkpoint not ready after goal completion")
			}
		})
	})
}

// An accepted Close cancels the write at once, and the session stays unready.
// A refused park is answered immediately and leaves the write running.
func TestRawLaunchBaseStallDoesNotDelayCloseOrQuiescence(t *testing.T) {
	for _, name := range []string{"close", "park"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cancelled, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				t.Cleanup(finish)
				relay := rawLaunchRelay(t, func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						close(cancelled)
					case <-release:
						return nil
					}
					// A write that ignores its cancellation.
					<-release
					return ctx.Err()
				})
				run := startRawLaunchCoordinator(t, relay, nil)
				run.settle(rawLaunchOpened, rawLaunchConfigured)
				const barrier = "stalled-barrier"
				// Supply a ready cut directly to exercise stop handling independently
				// of when the coordinator can issue a new checkpoint.
				var cut core.RelayCursor
				relay.Write(func(guard *DurableRelay) {
					submitRelay(guard, barrier, core.RelayCommandBeginCheckpoint{})
					rtMust(guard.ClaimPendingCommands(true))
					rtMust(guard.RecordCheckpointReady(barrier))
					cut = *guard.OperationalState().CheckpointReady
				})
				reply := newQuiesceReply()
				if name == "close" {
					relay.Write(func(guard *DurableRelay) {
						submitRelay(guard, "close-command", core.RelayCommandClose{BarrierCommandID: barrier, Expected: cut})
					})
					if err := run.wakes.trySend(); err != nil {
						t.Fatal(err)
					}
				} else if err := run.quiesce.send(&quiesceRequest{
					request: core.RelayRequestRequestQuiesce{Park: true, Operation: barrier, BarrierCommandID: barrier, Expected: cut},
					reply:   reply,
				}); err != nil {
					t.Fatal(err)
				}
				// No time passes: the request does not wait for the allowance.
				synctest.Wait()
				var stopped bool
				select {
				case <-cancelled:
					stopped = true
				default:
				}
				if stopped != (name == "close") || rawLaunchVisible(relay) || run.stopped() {
					t.Fatalf("write cancelled %v, visible %v, coordinator stopped %v", stopped, rawLaunchVisible(relay), run.stopped())
				}
				if name == "park" {
					select {
					case answer := <-reply.receive():
						releaseQuiesceReply(answer.guard)
						ok, isOk := answer.body.(core.RelayResponseBodyOk)
						idle, isIdle := ok.Payload.(core.RelayResponsePayloadIdleReservation)
						if !isOk || !isIdle || idle.Refused == nil {
							t.Fatalf("answered %#v", answer.body)
						}
					default:
						t.Fatal("the park was not answered")
					}
				}
				// The write's end completes the publication; a sealed session stays unready.
				finish()
				synctest.Wait()
				if rawLaunchVisible(relay) != (name == "park") || run.stopped() {
					t.Fatalf("after the write: visible %v, coordinator stopped %v", rawLaunchVisible(relay), run.stopped())
				}
			})
		})
	}
}
