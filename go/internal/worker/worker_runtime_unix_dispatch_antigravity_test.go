// Port of mj-worker/src/worker_runtime/unix/dispatch/antigravity_tests.rs.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	antigravityDispatchNative  = "conversation"
	antigravityDispatchIdle    = "CASCADE_RUN_STATUS_IDLE"
	antigravityDispatchRunning = "CASCADE_RUN_STATUS_RUNNING"
)

// antigravityDispatchWaitTimeout bounds every wait for an observable
// state, as the Rust tests' five-second timeouts do.
const antigravityDispatchWaitTimeout = 5 * time.Second

// setBusyTimeout shortens how long the monitor's follower waits for a
// locked database (Rust: a cfg(test) method).
func (m *AntigravityTaskMonitor) setBusyTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	m.follower.setBusyTimeout(t, timeout)
}

// refreshForIdleReservation asks for a scan as an idle reservation does and
// finishes it here, reporting whether a scan the relay accepted answered it
// (Rust: a cfg(test) method).
func (m *AntigravityTaskMonitor) refreshForIdleReservation(relay *RelayCell) (bool, error) {
	reply := make(chan *uint64, 1)
	if err := m.requestIdleReservationRefresh(relay, reply); err != nil {
		return false, err
	}
	for m.inFlight != nil {
		if err := m.finishInFlightScan(relay); err != nil {
			return false, err
		}
	}
	return <-reply != nil, nil
}

// inFlightScanFinished is whether the scan in flight has finished reading
// but has not been applied yet (Rust: a cfg(test) method).
func (m *AntigravityTaskMonitor) inFlightScanFinished() bool {
	if m.inFlight == nil {
		return false
	}
	select {
	case <-m.inFlight.task.Done():
		return true
	default:
		return false
	}
}

// antigravityDispatchDatabases are the native databases Antigravity keeps
// in its home: the conversation summaries and the conversation's steps.
type antigravityDispatchDatabases struct {
	summary *sql.DB
	steps   *sql.DB
}

func createAntigravityDispatchDatabases(t *testing.T, home string) *antigravityDispatchDatabases {
	t.Helper()
	dir := filepath.Join(home, "antigravity-cli")
	if err := os.MkdirAll(filepath.Join(dir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	summary := antigravityOpenWriter(t, filepath.Join(dir, "conversation_summaries.db"))
	antigravityExec(t, summary, "PRAGMA journal_mode=WAL")
	antigravityExec(t, summary, `CREATE TABLE conversation_summaries (
                conversation_id TEXT PRIMARY KEY, status TEXT, not_fully_idle INTEGER,
                killed INTEGER, step_count INTEGER, last_modified_time, raw_summary BLOB
            );`)
	antigravityExec(t, summary, "INSERT INTO conversation_summaries VALUES (?1,?2,0,0,0,0,NULL)",
		antigravityDispatchNative, antigravityDispatchIdle)
	steps := antigravityOpenWriter(t, filepath.Join(dir, "conversations", antigravityDispatchNative+".db"))
	antigravityExec(t, steps, "CREATE TABLE steps (idx INTEGER PRIMARY KEY,status INTEGER,task_details BLOB);")
	return &antigravityDispatchDatabases{summary: summary, steps: steps}
}

func (d *antigravityDispatchDatabases) setSummary(t *testing.T, status string, notFullyIdle bool) {
	t.Helper()
	idle := 0
	if notFullyIdle {
		idle = 1
	}
	antigravityExec(t, d.summary,
		"UPDATE conversation_summaries SET status=?1,not_fully_idle=?2 WHERE conversation_id=?3",
		status, idle, antigravityDispatchNative)
}

func (d *antigravityDispatchDatabases) setStepCount(t *testing.T, stepCount int64) {
	t.Helper()
	antigravityExec(t, d.summary,
		"UPDATE conversation_summaries SET step_count=?1 WHERE conversation_id=?2",
		stepCount, antigravityDispatchNative)
}

func (d *antigravityDispatchDatabases) task(t *testing.T, index int64) {
	t.Helper()
	// Native TaskDetails protobuf fields 1 (id) and 7 (title).
	details := []byte("\x0a\x04task\x3a\x10Build validation")
	antigravityExec(t, d.steps, "INSERT INTO steps VALUES (?1,2,?2)", index, details)
}

func (d *antigravityDispatchDatabases) clearTasks(t *testing.T) {
	t.Helper()
	antigravityExec(t, d.steps, "DELETE FROM steps")
}

// close is Rust's drop of the two connections.
func (d *antigravityDispatchDatabases) close() {
	d.summary.Close()
	d.steps.Close()
}

// antigravityDispatchTempDir is the test's temporary directory; the relay
// lives in its relay subdirectory.
func antigravityDispatchTempDir(t *testing.T) string {
	temp := t.TempDir()
	t.Cleanup(func() {
		// The read is ordered after every queued decision-log write, so none
		// lands after the directory is removed; its answer is unused.
		_, _ = core.JevRead(filepath.Join(temp, "relay", "jev-decisions"), session, nil)
	})
	return temp
}

func antigravityDispatchRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay, err := openRelay(t, root, session, "test")
	if err != nil {
		t.Fatal(err)
	}
	setVerdictHarness(t, relay, core.HarnessKindAntigravity)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
	relay.SetBackgroundWorkPolicy(BackgroundWorkPolicyAntigravityTasks)
	return NewRelayCell(relay)
}

func antigravityDispatchConfiguredEvent() core.RuntimeEvent {
	return core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
}

func antigravityDispatchOpenedEvent() core.RuntimeEvent {
	return core.RuntimeEventSessionStarted{
		NativeSessionID: antigravityDispatchNative,
		Resumed:         true,
	}
}

// antigravityDispatchAttachMonitor records the session opening and
// configuration and attaches a monitor of home to it, as the coordinator
// does. The caller closes the monitor.
func antigravityDispatchAttachMonitor(t *testing.T, home string, relay *RelayCell) *AntigravityTaskMonitor {
	t.Helper()
	inFlight := map[string]core.RelayCommand{}
	configuration := sessionConfigurationOpening
	if _, err := recordRuntimeEventWithStartup(relay, inFlight, antigravityDispatchOpenedEvent(), &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	monitor := newAntigravityTaskMonitor(kimiHome{path: home})
	event := antigravityDispatchConfiguredEvent()
	if err := prepareAntigravityRuntimeEvent(context.Background(), monitor, relay, event); err != nil {
		t.Fatal(err)
	}
	if _, err := recordRuntimeEventWithStartup(relay, inFlight, event, &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	return monitor
}

func antigravityDispatchRefresh(t *testing.T, monitor *AntigravityTaskMonitor, relay *RelayCell) {
	t.Helper()
	if err := monitor.refresh(context.Background(), relay, true); err != nil {
		t.Fatal(err)
	}
}

func antigravityDispatchRequest(t *testing.T, relay *DurableRelay, request core.RelayRequest) core.RelayResponsePayload {
	t.Helper()
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "test-request",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	})
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("unexpected relay response: %#v", response.Body)
	}
	return ok.Payload
}

func antigravityDispatchStop(t *testing.T, relay *DurableRelay, id *string, fullyIdle *bool, reason string) {
	t.Helper()
	payload := antigravityDispatchRequest(t, relay, core.RelayRequestAntigravityStop{
		ConversationID:    id,
		FullyIdle:         fullyIdle,
		TerminationReason: &reason,
	})
	if _, ok := payload.(core.RelayResponsePayloadAntigravityStopObserved); !ok {
		t.Fatalf("Stop answered %#v", payload)
	}
}

func antigravityDispatchCredentialEndpoint(harness core.HarnessKind, home string) credentialEndpointResult {
	return credentialEndpointResult{endpoint: CredentialEndpoint{
		NoGithubCredentials: true,
		Harness:             harness,
		Home:                home,
		Marker:              core.HarnessAuthenticationMarker(harness, home),
	}}
}

// antigravityDispatchConnection is one served relay connection and the
// client end of it.
type antigravityDispatchConnection struct {
	task   *core.JoinHandle[error]
	client *net.UnixConn
	lines  *bufio.Reader
	cancel context.CancelFunc
}

func antigravityDispatchServe(t *testing.T, relay *RelayCell, wakes *dispatchWakeChannel, credentials *sharedCredentials, runtime connectionRuntime) *antigravityDispatchConnection {
	t.Helper()
	server, client := runtimeUnixStreamPair(t)
	fatal, _ := fatalReports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	task := core.Spawn(func() error {
		return serveClientWithSharedCredentials(ctx, server, relay, wakes, credentials, runtime, fatal)
	})
	return &antigravityDispatchConnection{task: task, client: client, lines: bufio.NewReader(client), cancel: cancel}
}

// stopConnection serves one connection with no runtime services.
func antigravityDispatchStopConnection(t *testing.T, relay *RelayCell, credentials *sharedCredentials) *antigravityDispatchConnection {
	t.Helper()
	return antigravityDispatchServe(t, relay, newDispatchWakeChannel(), credentials, defaultConnectionRuntime())
}

func (c *antigravityDispatchConnection) exchange(t *testing.T, envelope core.RelayRequestEnvelope) core.RelayResponseEnvelope {
	t.Helper()
	return runtimeRelayExchange(t, c.lines, c.client, envelope)
}

// finish closes the client and requires the connection to end cleanly
// (Rust: drop(client); task.await.unwrap().unwrap()).
func (c *antigravityDispatchConnection) finish(t *testing.T) {
	t.Helper()
	c.client.Close()
	result, err := c.task.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatal(result)
	}
}

func antigravityDispatchSendStop(t *testing.T, connection *antigravityDispatchConnection, reason string) {
	t.Helper()
	fullyIdle := false
	response := connection.exchange(t, core.RelayRequestEnvelope{
		RequestID:       "stop-hook",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestAntigravityStop{
			ConversationID:    new(antigravityDispatchNative),
			FullyIdle:         &fullyIdle,
			TerminationReason: &reason,
		},
	})
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("Stop answered %#v", response.Body)
	}
	if _, observed := ok.Payload.(core.RelayResponsePayloadAntigravityStopObserved); !observed {
		t.Fatalf("Stop answered %#v", ok.Payload)
	}
}

func antigravityDispatchStopOverSocket(t *testing.T, home string, relay *RelayCell, reason string) {
	t.Helper()
	credentials := newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, home))
	connection := antigravityDispatchStopConnection(t, relay, credentials)
	antigravityDispatchSendStop(t, connection, reason)
	connection.finish(t)
}

func antigravityDispatchPreInvocation(t *testing.T, relay *DurableRelay, id *string) {
	t.Helper()
	antigravityDispatchPreInvocationWithSteps(t, relay, id, nil)
}

func antigravityDispatchPreInvocationWithSteps(t *testing.T, relay *DurableRelay, id *string, initialNumSteps *int64) {
	t.Helper()
	payload := antigravityDispatchRequest(t, relay, core.RelayRequestDrainMailbox{
		HookEvent:       "PostToolBatch",
		ConversationID:  id,
		InitialNumSteps: initialNumSteps,
	})
	if _, ok := payload.(core.RelayResponsePayloadMailboxDrained); !ok {
		t.Fatalf("pre-invocation hook answered %#v", payload)
	}
}

func antigravityDispatchReserveIdle(t *testing.T, relay *DurableRelay) bool {
	t.Helper()
	payload := antigravityDispatchRequest(t, relay, core.RelayRequestReserveIdle{CommandID: "replace-worker"})
	reservation, ok := payload.(core.RelayResponsePayloadIdleReservation)
	if !ok {
		t.Fatalf("expected idle reservation answer, got %#v", payload)
	}
	return reservation.Ordinal != nil
}

func antigravityDispatchOperationalState(relay *RelayCell) core.RelayOperationalState {
	return RelayWriteValue(relay, func(guard *DurableRelay) core.RelayOperationalState {

		return guard.OperationalState()
	})
}

// antigravityDispatchWaitState waits until ready holds for the relay's
// operational state. Rust polls every 5 ms; every change to the relay
// releases its lock, so waiting for the next release sees each change
// without polling. The relay is read through Observe, which does not count
// as a change.
func antigravityDispatchWaitState(t *testing.T, relay *RelayCell, ready func(*core.RelayOperationalState) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), antigravityDispatchWaitTimeout)
	defer cancel()
	releases := relay.Releases()
	for {
		var state core.RelayOperationalState
		relay.Read(func(guard *DurableRelay) {
			state = guard.OperationalState()
		})
		if ready(&state) {
			return
		}
		if err := releases.Changed(ctx); err != nil {
			t.Fatalf("timed out at %+v", state)
		}
	}
}

func antigravityDispatchHasWarning(t *testing.T, relay *DurableRelay, matches func(string) bool) bool {
	t.Helper()
	events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if warning, ok := event.Observation.(core.RelayObservationWarning); ok && matches(warning.Message) {
			return true
		}
	}
	return false
}

func antigravityDispatchAnyWarning(string) bool { return true }

func antigravityDispatchTrackingUnavailable(message string) bool {
	return strings.Contains(message, "Antigravity background task tracking is unavailable")
}

// antigravityDispatchCoordinator is a running relay coordinator; cancel is
// Rust's abort.
type antigravityDispatchCoordinator struct {
	task   *core.JoinHandle[error]
	cancel context.CancelFunc
}

func antigravityDispatchSpawnCoordinator(t *testing.T, cwd string, relay *RelayCell, events *runtimeEventReceiver, wakes *dispatchWakeChannel, commands *commandChannel, monitors *taskMonitors, antigravityRefresh *antigravityRefreshChannel) *antigravityDispatchCoordinator {
	t.Helper()
	shellEvents := newRuntimeEventQueue(1)
	shells := NewUserShellRegistry(cwd, map[string]string{}, RuntimeEventSenderFrom(shellEvents))
	ctx, cancel := context.WithCancel(context.Background())
	task := core.Spawn(func() error {
		return runRelayCoordinator(ctx, relay, events, wakes, commands, shells, monitors, nil, nil, nil, antigravityRefresh, nil)
	})
	coordinator := &antigravityDispatchCoordinator{task: task, cancel: cancel}
	t.Cleanup(func() {
		cancel()
		_, _ = task.Join(context.Background())
	})
	return coordinator
}

// join requires the coordinator to stop without an error.
func (c *antigravityDispatchCoordinator) join(t *testing.T) {
	t.Helper()
	result, err := c.task.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatal(result)
	}
}

// abort cancels the coordinator and requires it to stop as cancelled
// (Rust: abort, then is_cancelled).
func (c *antigravityDispatchCoordinator) abort(t *testing.T) {
	t.Helper()
	c.cancel()
	result, err := c.task.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(result, context.Canceled) {
		t.Fatalf("the aborted coordinator returned %v", result)
	}
}

// antigravityDispatchReceive waits for one answer on reply.
func antigravityDispatchReceive(t *testing.T, reply <-chan *uint64) *uint64 {
	t.Helper()
	select {
	case epoch := <-reply:
		return epoch
	case <-time.After(antigravityDispatchWaitTimeout):
		t.Fatal("timed out waiting for a scan answer")
		return nil
	}
}

func antigravityDispatchRequireEmpty(t *testing.T, reply <-chan *uint64) {
	t.Helper()
	select {
	case epoch := <-reply:
		t.Fatalf("answered %v before the scan finished", epoch)
	default:
	}
}

func antigravityDispatchEpochsEqual(left, right *uint64) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func antigravityDispatchIdleReservation(t *testing.T, response core.RelayResponseEnvelope) core.RelayResponsePayloadIdleReservation {
	t.Helper()
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("reservation answered %#v", response.Body)
	}
	reservation, isReservation := ok.Payload.(core.RelayResponsePayloadIdleReservation)
	if !isReservation {
		t.Fatalf("reservation answered %#v", ok.Payload)
	}
	return reservation
}

func antigravityDispatchReserveEnvelope(id string) core.RelayRequestEnvelope {
	return core.RelayRequestEnvelope{
		RequestID:       id,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestReserveIdle{CommandID: id},
	}
}

func TestAntigravityCoordinatorOrdersStopAfterBufferedOutputAndPreservesBackgroundWork(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	wakes := newDispatchWakeChannel()
	eventQueue := newRuntimeEventQueue(8)
	events := TestRuntimeEventSender{sender: eventQueue}
	commands := newCommandChannel(8)
	if err := events.send(antigravityDispatchOpenedEvent()); err != nil {
		t.Fatal(err)
	}
	if err := events.send(antigravityDispatchConfiguredEvent()); err != nil {
		t.Fatal(err)
	}
	coordinator := antigravityDispatchSpawnCoordinator(t, temp, relay, runtimeEventReceiverFrom(eventQueue), wakes, commands,
		&taskMonitors{antigravity: newAntigravityTaskMonitor(kimiHome{path: temp})}, nil)
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool { return state.NativeSessionIsReady() })
	{
		var payload core.RelayResponsePayload
		relay.Write(func(guard *DurableRelay) {
			payload = antigravityDispatchRequest(t, guard, core.RelayRequestSubmit{
				CommandID: "test-prompt",
				Command:   prompt("Run validation"),
			})
		})
		if _, ok := payload.(core.RelayResponsePayloadAccepted); !ok {
			t.Fatalf("prompt answered %#v", payload)
		}
	}
	if err := wakes.trySend(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		if prompt, ok := command.(CommandRequestPrompt); !ok || prompt.RequestID != "test-prompt" {
			t.Fatalf("dispatched %#v", command)
		}
	case <-time.After(antigravityDispatchWaitTimeout):
		t.Fatal("timed out waiting for the prompt")
	}

	// Rust runs each stretch between awaits on one thread, before the
	// coordinator can run again. The Go coordinator runs alongside the
	// test, so each such stretch holds the relay lock until it ends: the
	// coordinator sees the database and event changes made in it together
	// with the relay changes, as the Rust coordinator does.
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(false), "END_TURN")
			if id := guard.OperationalState().BackgroundCommands[0].ID; id != "antigravity:pending" {
				t.Fatalf("background command %q", id)
			}
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle while a Stop is pending")
			}
			databases.task(t, 1)
			if err := events.send(core.RuntimeEventPromptFinished{RequestID: "test-prompt", StopReason: "end_turn"}); err != nil {
				t.Fatal(err)
			}
		})
	}
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool { return state.ActivePrompt == nil })
	{
		relay.Write(func(guard *DurableRelay) {
			snapshot := guard.OperationalState()
			if kind := snapshot.ActivityState().Kind; kind != core.ActivityStateBackground {
				t.Fatalf("activity %v", kind)
			}
			if command := snapshot.BackgroundCommands[0].Command; command != "Build validation" {
				t.Fatalf("background command %q", command)
			}
			started := guard.ActivityFacts().AntigravityTaskStartedAtMs
			if started == nil || *started != snapshot.BackgroundCommands[0].StartedAtMs {
				t.Fatalf("task started at %v, want %d", started, snapshot.BackgroundCommands[0].StartedAtMs)
			}
			if facts, projected := guard.ActivityFacts(), snapshot.Facts(); !reflect.DeepEqual(facts, projected) {
				t.Fatalf("activity facts %+v, projected %+v", facts, projected)
			}
			if snapshot.SafeToReplace(core.HarnessKindAntigravity) {
				t.Fatal("safe to replace with a running task")
			}
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle with a running task")
			}

			antigravityDispatchPreInvocation(t, guard, new("subagent"))
			antigravityDispatchStop(t, guard, new("subagent"), new(true), "END_TURN")
			antigravityDispatchStop(t, guard, nil, new(true), "END_TURN")
			if turn := guard.OperationalState().HarnessTurn; turn != nil {
				t.Fatalf("harness turn %+v", turn)
			}
			databases.clearTasks(t)
			databases.setSummary(t, antigravityDispatchIdle, true)
		})
	}
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool {
		for _, task := range state.BackgroundCommands {
			if task.ID != "antigravity:pending" {
				return false
			}
		}
		return true
	})
	{
		relay.Write(func(guard *DurableRelay) {
			if id := guard.OperationalState().BackgroundCommands[0].ID; id != "antigravity:pending" {
				t.Fatalf("background command %q", id)
			}
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
			snapshot := guard.OperationalState()
			if snapshot.Execution != core.RelayExecutionStateRunning {
				t.Fatalf("execution %v", snapshot.Execution)
			}
			if len(snapshot.ToolsInFlight) != 0 {
				t.Fatalf("tools in flight %+v", snapshot.ToolsInFlight)
			}
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle during a turn")
			}

			antigravityDispatchStop(t, guard, new("subagent"), new(true), "END_TURN")
			if guard.HasPendingAntigravityTurnSettle() {
				t.Fatal("a sub-agent's Stop settles the turn")
			}
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(false), "END_TURN")
			if !guard.HasPendingAntigravityTurnSettle() {
				t.Fatal("the conversation's Stop does not settle the turn")
			}
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle with a pending settlement")
			}
			if err := wakes.trySend(); err != nil {
				t.Fatal(err)
			}
		})
	}
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool { return state.HarnessTurn == nil })
	{
		relay.Write(func(guard *DurableRelay) {
			if id := guard.OperationalState().BackgroundCommands[0].ID; id != "antigravity:pending" {
				t.Fatalf("background command %q", id)
			}
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle with pending background work")
			}

			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
			if err := events.send(core.RuntimeEventSessionUpdate{Update: json.RawMessage(
				`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Validation finished."}}`,
			)}); err != nil {
				t.Fatal(err)
			}
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
			if antigravityDispatchReserveIdle(t, guard) {
				t.Fatal("reserved idle before the Stop settled")
			}
			if err := wakes.trySend(); err != nil {
				t.Fatal(err)
			}
		})
	}
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool { return state.HarnessTurn == nil })
	{
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
			if err != nil {

				t.Fatal(err)
			}
			var chunk, settled *core.RelayEvent
			for index := range events {
				if update, ok := events[index].Observation.(core.RelayObservationSessionUpdate); ok &&
					update.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk {
					chunk = &events[index]
					break
				}
			}
			for index := len(events) - 1; index >= 0; index-- {
				if turn, ok := events[index].Observation.(core.RelayObservationHarnessTurnSettled); ok &&
					turn.Origin != nil && *turn.Origin == "antigravity" {
					settled = &events[index]
					break
				}
			}
			if chunk == nil || settled == nil {

				t.Fatalf("chunk %v, settled %v", chunk, settled)
			}
			if chunk.Ordinal >= settled.Ordinal {

				t.Fatalf("chunk at %d, settled at %d", chunk.Ordinal, settled.Ordinal)
			}
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if !reserved {
			t.Fatal("idle reservation refused after the turn settled")
		}
	}
	events.close()
	coordinator.join(t)
}

func TestAntigravitySqliteRecoveryFencesStaleStepsAndStopGenerations(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	databases.setSummary(t, antigravityDispatchRunning, true)
	databases.task(t, 1)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		relay.Write(func(guard *DurableRelay) {
			state := guard.OperationalState()
			if !state.SafeToReplace(core.HarnessKindAntigravity) {

				t.Fatal("not safe to replace before any hook")
			}
			antigravityDispatchPreInvocation(t, guard, nil)
			antigravityDispatchPreInvocation(t, guard, new(""))
			if turn := guard.OperationalState().HarnessTurn; turn != nil {

				t.Fatalf("harness turn %+v", turn)
			}
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
		})
	}
	antigravityDispatchRefresh(t, monitor, relay)
	if commands := antigravityDispatchOperationalState(relay).BackgroundCommands; len(commands) != 0 {
		t.Fatalf("background commands %+v", commands)
	}

	databases.setSummary(t, antigravityDispatchIdle, false)
	antigravityDispatchRefresh(t, monitor, relay)
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(false), "END_TURN")
		})
	}
	antigravityDispatchRefresh(t, monitor, relay)
	{
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if reserved {
			t.Fatal("reserved idle with the Stop's row unchanged")
		}
	}

	antigravityExec(t, databases.summary,
		"INSERT INTO conversation_summaries VALUES ('subagent',?1,0,0,0,1,NULL)", antigravityDispatchIdle)
	antigravityDispatchRefresh(t, monitor, relay)
	{
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if reserved {
			t.Fatal("another conversation's row cleared the Stop")
		}
	}

	// A genuine WAL commit supersedes the pending Stop, even when the row
	// still looks idle. A failed scan must leave that commit for the retry.
	antigravityExec(t, databases.summary,
		"UPDATE conversation_summaries SET last_modified_time=1 WHERE conversation_id=?1", antigravityDispatchNative)
	antigravityExec(t, databases.steps, "INSERT INTO steps VALUES (2,2,X'00')")
	antigravityDispatchRefresh(t, monitor, relay)
	if known := antigravityDispatchOperationalState(relay).BackgroundWorkKnown; known == nil || *known {
		t.Fatalf("background work known %v", known)
	}
	antigravityExec(t, databases.steps, "DELETE FROM steps WHERE idx=2")
	antigravityDispatchRefresh(t, monitor, relay)
	if state := antigravityDispatchOperationalState(relay); !state.SafeToReplace(core.HarnessKindAntigravity) {
		t.Fatalf("not safe to replace: %+v", state.BackgroundCommands)
	}

	databases.clearTasks(t)
	antigravityDispatchRefresh(t, monitor, relay)
	databases.task(t, 1)
	antigravityDispatchRefresh(t, monitor, relay)
	if command := antigravityDispatchOperationalState(relay).BackgroundCommands[0].Command; command != "Build validation" {
		t.Fatalf("background command %q", command)
	}
}

func TestAntigravityStaleScanCannotClearAConcurrentStop(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	follower := NewAntigravityStateFollower(temp, antigravityDispatchNative)
	defer follower.Close()
	// Establish the committed baseline cursor before the concurrent race.
	baseline, cursor := antigravityRefreshPending(t, follower)
	{
		var applied bool
		var err error
		relay.Write(func(guard *DurableRelay) {
			epoch := guard.AntigravityHookEpoch()
			applied, err = guard.AntigravitySnapshotChanged(baseline, epoch)
		})
		if err != nil {
			t.Fatal(err)
		}
		if !applied {
			t.Fatal("the baseline scan was rejected")
		}
	}
	follower.CommitRefresh(cursor)

	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
		})
	}
	var scanEpoch uint64
	relay.Write(func(guard *DurableRelay) {
		scanEpoch = guard.AntigravityHookEpoch()
	})
	// Simulate a summary commit read by an in-flight scan while a Stop hook
	// arrives concurrently: the stale scan must be rejected without consuming
	// the follower's cursor, so the retry still observes that same commit.
	antigravityExec(t, databases.summary,
		"UPDATE conversation_summaries SET status=?1,not_fully_idle=0,step_count=4 WHERE conversation_id=?2",
		antigravityDispatchIdle, antigravityDispatchNative)
	staleSnapshot, _ := antigravityRefreshPending(t, follower)
	if !staleSnapshot.SummaryCommitChanged {
		t.Fatal("the scan did not see the summary commit")
	}
	antigravityDispatchStopOverSocket(t, temp, relay, "NO_TOOL_CALL")
	{
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			settled, err := guard.SettlePendingAntigravityHarnessTurn()
			if err != nil || !settled {

				t.Fatalf("settled %v, %v", settled, err)
			}
			applied, err := guard.AntigravitySnapshotChanged(staleSnapshot, scanEpoch)
			if err != nil {

				t.Fatal(err)
			}
			if applied {

				t.Fatal("a scan from before the Stop was applied")
			}
			if len(guard.OperationalState().BackgroundCommands) == 0 {

				t.Fatal("the stale scan cleared the Stop's pending work")
			}
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if reserved {
			t.Fatal("reserved idle after a stale scan")
		}
	}
	// The follower sees the previously unseen commit again. It was already
	// on disk when Stop ran and cannot clear it.
	var epoch uint64
	relay.Write(func(guard *DurableRelay) {
		epoch = guard.AntigravityHookEpoch()
	})
	fresh, freshCursor := antigravityRefreshPending(t, follower)
	if !fresh.SummaryCommitChanged {
		t.Fatal("the retry did not see the summary commit")
	}
	relay.Write(func(guard *DurableRelay) {
		applied, err := guard.AntigravitySnapshotChanged(fresh, epoch)
		if err != nil {
			t.Fatal(err)
		}
		if !applied {
			t.Fatal("the fresh scan was rejected")
		}
		follower.CommitRefresh(freshCursor)
		if len(guard.OperationalState().BackgroundCommands) == 0 {
			t.Fatal("a commit already on disk at Stop cleared its pending work")
		}
		if antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("reserved idle with the Stop's pending work")
		}

		databases.setStepCount(t, 6)
		applied, err = guard.AntigravitySnapshotChanged(antigravityRefresh(t, follower), epoch)
		if err != nil {
			t.Fatal(err)
		}
		if !applied {
			t.Fatal("the scan after Stop was rejected")
		}
		if commands := guard.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("background commands %+v", commands)
		}
		if !antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("idle reservation refused after a new commit")
		}
	})
}

func TestAntigravityPreviousTurnIdleFlushCannotClearStop(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchPreInvocationWithSteps(t, guard, new(antigravityDispatchNative), new(int64(5)))
		})
	}

	antigravityDispatchStopOverSocket(t, temp, relay, "NO_TOOL_CALL")
	{
		var settled bool
		var err error
		relay.Write(func(guard *DurableRelay) {
			settled, err = guard.SettlePendingAntigravityHarnessTurn()
		})
		if err != nil || !settled {
			t.Fatalf("settled %v, %v", settled, err)
		}
	}
	databases.setStepCount(t, 4)
	antigravityDispatchRefresh(t, monitor, relay)
	{
		var empty bool
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			empty = len(guard.OperationalState().BackgroundCommands) == 0
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if empty {
			t.Fatal("the previous turn's flush cleared the Stop")
		}
		if reserved {
			t.Fatal("reserved idle after the previous turn's flush")
		}
	}

	databases.setStepCount(t, 6)
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {

		if commands := guard.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("background commands %+v", commands)
		}
		if !antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("idle reservation refused after this turn's commit")
		}
	})
}

func TestAntigravityHooklessRunningSummaryRefusesIdleReservation(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		var err error
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchRequest(t, guard, core.RelayRequestSubmit{
				CommandID: "first-prompt",
				Command:   prompt("Hello"),
			})
			var commands []core.ClaimedRelayCommand
			commands, err = guard.ClaimPendingCommands(true)
			if err != nil {

				t.Fatal(err)
			}
			if commands[0].CommandID != "first-prompt" {

				t.Fatalf("claimed %q", commands[0].CommandID)
			}
			_, err = guard.RecordCommandCompleted("first-prompt", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	antigravityDispatchRefresh(t, monitor, relay)
	if state := antigravityDispatchOperationalState(relay); !state.SafeToReplace(core.HarnessKindAntigravity) {
		t.Fatalf("not safe to replace: %+v", state.BackgroundCommands)
	}

	for _, status := range []string{
		antigravityDispatchRunning,
		"CASCADE_RUN_STATUS_CANCELING",
		"CASCADE_RUN_STATUS_BUSY",
	} {
		databases.setSummary(t, status, false)
		antigravityDispatchRefresh(t, monitor, relay)
		var snapshot core.RelayOperationalState
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			snapshot = guard.OperationalState()
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if len(snapshot.BackgroundCommands) == 0 || snapshot.BackgroundCommands[0].Command != "Antigravity turn running" {
			t.Fatalf("%s: background commands %+v", status, snapshot.BackgroundCommands)
		}
		if reserved {
			t.Fatalf("%s: reserved idle", status)
		}
	}

	databases.setSummary(t, antigravityDispatchIdle, false)
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {

		if commands := guard.OperationalState().BackgroundCommands; len(commands) != 0 {
			t.Fatalf("background commands %+v", commands)
		}
		if !antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("idle reservation refused once idle")
		}
	})
}

func TestAntigravityMissingNativeDatabasesFailClosedAfterActivation(t *testing.T) {
	skipOnWindows(t, windowsLacksNativeAntigravity)
	temp := antigravityDispatchTempDir(t)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()

	// Before any prompt or hook in this ACP epoch, absent DB files are expected
	// for a brand-new conversation and must not wedge idle replacement.
	{
		state := antigravityDispatchOperationalState(relay)
		if known := state.BackgroundWorkKnown; known == nil || !*known {
			t.Fatalf("background work known %v", known)
		}
		if !state.SafeToReplace(core.HarnessKindAntigravity) {
			t.Fatal("not safe to replace a brand-new conversation")
		}
	}

	databases := createAntigravityDispatchDatabases(t, temp)
	steps := filepath.Join(temp, "antigravity-cli/conversations/conversation.db")
	summary := filepath.Join(temp, "antigravity-cli/conversation_summaries.db")
	requireUnknown := func(context string) {
		t.Helper()
		var known *bool
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			known = guard.OperationalState().BackgroundWorkKnown
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if known == nil || *known {
			t.Fatalf("%s: background work known %v", context, known)
		}
		if reserved {
			t.Fatalf("%s: reserved idle", context)
		}
	}
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "NO_TOOL_CALL")
		})
		requireUnknown("after Stop")
	}

	if err := os.Remove(steps); err != nil {
		t.Fatal(err)
	}
	antigravityDispatchRefresh(t, monitor, relay)
	requireUnknown("without the steps database")

	if err := os.Remove(summary); err != nil {
		t.Fatal(err)
	}
	antigravityDispatchRefresh(t, monitor, relay)
	requireUnknown("without either database")

	databases.close()
	createAntigravityDispatchDatabases(t, temp)
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {

		if known := guard.OperationalState().BackgroundWorkKnown; known == nil || !*known {
			t.Fatalf("background work known %v", known)
		}
		if !antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("idle reservation refused once the databases are back")
		}
	})
}

func TestAntigravityMissingStopRecoversAndCancelAcceptsAnAutonomousTurn(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		var snapshot core.RelayOperationalState
		var reserved bool
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
			snapshot = guard.OperationalState()
			reserved = antigravityDispatchReserveIdle(t, guard)
		})
		if snapshot.Execution != core.RelayExecutionStateRunning {
			t.Fatalf("execution %v", snapshot.Execution)
		}
		if len(snapshot.ToolsInFlight) != 0 {
			t.Fatalf("tools in flight %+v", snapshot.ToolsInFlight)
		}
		if len(snapshot.BackgroundCommands) != 0 {
			t.Fatalf("background commands %+v", snapshot.BackgroundCommands)
		}
		if reserved {
			t.Fatal("reserved idle during a turn")
		}
	}
	databases.setSummary(t, antigravityDispatchRunning, false)
	antigravityDispatchRefresh(t, monitor, relay)
	databases.setSummary(t, antigravityDispatchIdle, false)
	antigravityDispatchRefresh(t, monitor, relay)

	relay.Write(func(guard *DurableRelay) {

		if !guard.HasPendingAntigravityTurnSettle() {
			t.Fatal("the idle summary did not settle the turn")
		}
		if antigravityDispatchReserveIdle(t, guard) {
			t.Fatal("reserved idle with a pending settlement")
		}
		settled, err := guard.SettlePendingAntigravityHarnessTurn()
		if err != nil || !settled {
			t.Fatalf("settled %v, %v", settled, err)
		}
		antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
		controls := guard.OperationalState().TurnControls
		if controls == nil || controls.Interrupt == nil {
			t.Fatalf("turn controls %+v", controls)
		}
		command := controls.Interrupt
		cancel, ok := command.(core.RelayCommandCancelTurnTarget)
		if !ok {
			t.Fatalf("interrupt %#v", command)
		}
		if _, autonomous := cancel.Target.(core.TurnInterruptTargetAutonomous); !autonomous {
			t.Fatalf("interrupt target %#v", cancel.Target)
		}
		if payload := antigravityDispatchRequest(t, guard, core.RelayRequestSubmit{
			CommandID: "test-cancel",
			Command:   command,
		}); !isRelayAccepted(payload) {
			t.Fatalf("cancel answered %#v", payload)
		}
		claimed, err := guard.ClaimPendingCommands(true)
		if err != nil {
			t.Fatal(err)
		}
		if claimed[0].CommandID != "test-cancel" {
			t.Fatalf("claimed %q", claimed[0].CommandID)
		}
		if _, err := guard.RecordCommandCompleted("test-cancel", core.RelayCommandOutcomeCancelled{}); err != nil {
			t.Fatal(err)
		}
		ordinal, ok := guard.UnansweredHarnessTurnStop()
		if !ok {
			t.Fatal("no unanswered harness turn stop")
		}
		ended, err := guard.EndUnansweredHarnessTurnStop(ordinal)
		if err != nil || !ended {
			t.Fatalf("ended %v, %v", ended, err)
		}
		if turn := guard.OperationalState().HarnessTurn; turn != nil {
			t.Fatalf("harness turn %+v", turn)
		}
	})
}

func isRelayAccepted(payload core.RelayResponsePayload) bool {
	_, ok := payload.(core.RelayResponsePayloadAccepted)
	return ok
}

func TestAntigravityBrokenDatabaseRefusesIdleReservationUntilRecovery(t *testing.T) {
	skipOnWindows(t, windowsLacksNativeAntigravity)
	temp := antigravityDispatchTempDir(t)
	root := filepath.Join(temp, "antigravity-cli")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(root, "conversation_summaries.db")
	if err := os.WriteFile(summary, []byte("invalid SQLite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		var snapshot core.RelayOperationalState
		var reserved bool
		var warned bool
		relay.Write(func(guard *DurableRelay) {
			snapshot = guard.OperationalState()
			reserved = antigravityDispatchReserveIdle(t, guard)
			warned = antigravityDispatchHasWarning(t, guard, antigravityDispatchTrackingUnavailable)
		})
		if known := snapshot.BackgroundWorkKnown; known == nil || *known {
			t.Fatalf("background work known %v", known)
		}
		if snapshot.SafeToReplace(core.HarnessKindAntigravity) {
			t.Fatal("safe to replace with a broken database")
		}
		if reserved {
			t.Fatal("reserved idle with a broken database")
		}
		if !warned {
			t.Fatal("no warning that task tracking is unavailable")
		}
	}
	if err := os.Remove(summary); err != nil {
		t.Fatal(err)
	}
	createAntigravityDispatchDatabases(t, temp)
	antigravityDispatchRefresh(t, monitor, relay)
	var reserved bool
	relay.Write(func(guard *DurableRelay) {
		reserved = antigravityDispatchReserveIdle(t, guard)
	})
	if !reserved {
		t.Fatal("idle reservation refused after recovery")
	}
}

// antigravityReloadFixture is a running coordinator for a harness that is
// switched in place.
type antigravityReloadFixture struct {
	relay       *RelayCell
	credentials *sharedCredentials
	events      TestRuntimeEventSender
	wake        *dispatchWakeChannel
	coordinator *antigravityDispatchCoordinator
}

func startAntigravityReloadFixture(t *testing.T, root string, harness core.HarnessKind, home string) *antigravityReloadFixture {
	t.Helper()
	endpoint := antigravityDispatchCredentialEndpoint(harness, home)
	state, err := openRelay(t, filepath.Join(root, "relay"), session, "test")
	if err != nil {
		t.Fatal(err)
	}
	setVerdictHarness(t, state, harness)
	state.SetHarnessTurnPolicy(harnessTurnPolicyFor(harness))
	state.SetBackgroundWorkPolicy(backgroundWorkPolicyFor(harness))
	relay := NewRelayCell(state)
	credentials := newSharedCredentials(endpoint)
	eventQueue := newRuntimeEventQueue(8)
	wake := newDispatchWakeChannel()
	commands := newCommandChannel(1)
	coordinator := antigravityDispatchSpawnCoordinator(t, root, relay, runtimeEventReceiverFrom(eventQueue), wake, commands,
		newTaskMonitors(harness, endpoint), nil)
	fixture := &antigravityReloadFixture{
		relay:       relay,
		credentials: credentials,
		events:      TestRuntimeEventSender{sender: eventQueue},
		wake:        wake,
		coordinator: coordinator,
	}
	fixture.open(t)
	return fixture
}

func (f *antigravityReloadFixture) open(t *testing.T) {
	t.Helper()
	if err := f.events.send(antigravityDispatchOpenedEvent()); err != nil {
		t.Fatal(err)
	}
	if err := f.events.send(antigravityDispatchConfiguredEvent()); err != nil {
		t.Fatal(err)
	}
	antigravityDispatchWaitState(t, f.relay, func(state *core.RelayOperationalState) bool { return state.NativeSessionIsReady() })
}

func (f *antigravityReloadFixture) reload(t *testing.T, harness core.HarnessKind, home string) {
	t.Helper()
	endpoint := antigravityDispatchCredentialEndpoint(harness, home)
	reload, applied := newHarnessReload(&HarnessReloadTransition{
		commit:                       nil,
		harness:                      harness,
		claudeLoginPath:              nil,
		mailboxDeliveryMode:          nil,
		boundaryMailboxHookAvailable: false,
		credentials:                  endpoint,
		sharedCredentials:            f.credentials,
	})
	if err := f.events.send(core.RuntimeEventHarnessRestarting{Message: "switch harness", Reload: reload}); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-applied:
		if outcome.failure != nil {
			t.Fatal(outcome.failure.Message)
		}
	case <-time.After(antigravityDispatchWaitTimeout):
		t.Fatal("timed out waiting for the reload")
	}
	if snapshot := f.credentials.snapshot(); !reflect.DeepEqual(snapshot, endpoint) {
		t.Fatalf("credentials %+v, want %+v", snapshot, endpoint)
	}
	if state := antigravityDispatchOperationalState(f.relay); state.NativeSessionIsReady() {
		t.Fatal("the native session is still ready after the reload")
	}
}

func (f *antigravityReloadFixture) finish(t *testing.T) {
	t.Helper()
	f.events.close()
	f.coordinator.join(t)
}

// Hard-won: a5eed662d: switching in place left the task monitor bound to the startup harness.
// Hard-won: 2cb09a6ef: the fixture switched to idle before the monitor saw running.
func TestAntigravityInPlaceAttachesSqliteMonitorAndDropsItOnSwitchAway(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	claudeHome := filepath.Join(temp, "claude")
	fixture := startAntigravityReloadFixture(t, temp, core.HarnessKindClaude, claudeHome)

	fixture.reload(t, core.HarnessKindAntigravity, temp)
	fixture.open(t)
	{
		var known *bool
		var turn *core.HarnessTurn
		fixture.relay.Write(func(guard *DurableRelay) {
			known = guard.OperationalState().BackgroundWorkKnown
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
			turn = guard.OperationalState().HarnessTurn
		})
		if known == nil || !*known {
			t.Fatalf("background work known %v", known)
		}
		if turn == nil {
			t.Fatal("the hook did not start a harness turn")
		}
	}
	databases.setSummary(t, antigravityDispatchRunning, false)
	// The monitor must see the running summary before idle replaces it.
	sawRunning := func() bool {
		var saw bool
		fixture.relay.Read(func(guard *DurableRelay) { saw = guard.antigravityWork.harnessTurnSawRunning })
		return saw
	}
	for deadline := time.Now().Add(5 * time.Second); !sawRunning(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("monitor did not observe the running summary")
		}
	}
	databases.setSummary(t, antigravityDispatchIdle, false)
	antigravityDispatchWaitState(t, fixture.relay, func(state *core.RelayOperationalState) bool { return state.HarnessTurn == nil })

	fixture.reload(t, core.HarnessKindClaude, claudeHome)
	// A leftover monitor would try to open this table on SessionConfigured.
	antigravityExec(t, databases.summary, "DROP TABLE conversation_summaries")
	fixture.open(t)
	{
		var known *bool
		var warned bool
		fixture.relay.Write(func(guard *DurableRelay) {
			known = guard.OperationalState().BackgroundWorkKnown
			warned = antigravityDispatchHasWarning(t, guard, antigravityDispatchTrackingUnavailable)
		})
		if known != nil {
			t.Fatalf("background work known %v after switching away", *known)
		}
		if warned {
			t.Fatal("a leftover monitor warned that task tracking is unavailable")
		}
	}
	fixture.finish(t)
}

func TestKimiInPlaceReloadDoesNotReattachOldMonitorToSameConversationID(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	home := filepath.Join(temp, "kimi")
	sessionDir := filepath.Join(home, "sessions/workspace", antigravityDispatchNative)
	wire := filepath.Join(sessionDir, "agents/main/wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wire), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "state.json"), []byte(`{"id":"conversation"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	indexed, err := json.Marshal(struct {
		SessionID  string `json:"sessionId"`
		SessionDir string `json:"sessionDir"`
	}{antigravityDispatchNative, sessionDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), fmt.Appendf(nil, "%s\n", indexed), 0o644); err != nil {
		t.Fatal(err)
	}
	running := `{"type":"task.started","agentId":"main","info":{"taskId":"detached-agent",` +
		`"description":"Background task from the previous bridge","status":"running","detached":true,` +
		`"startedAt":1234,"kind":"agent","agentId":"detached-agent"}}`
	if err := os.WriteFile(wire, []byte(running+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture := startAntigravityReloadFixture(t, temp, core.HarnessKindKimi, home)
	if count := antigravityDispatchOperationalState(fixture.relay).NativeAgentCount; count != 1 {
		t.Fatalf("native agents %d", count)
	}

	fixture.reload(t, core.HarnessKindClaude, filepath.Join(temp, "claude"))
	fixture.open(t)
	if count := antigravityDispatchOperationalState(fixture.relay).NativeAgentCount; count != 0 {
		t.Fatalf("native agents %d after switching away", count)
	}
	fixture.finish(t)
}

func TestAntigravityInPlaceReloadKeepsReplacementStopSettlement(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	createAntigravityDispatchDatabases(t, temp)
	fixture := startAntigravityReloadFixture(t, temp, core.HarnessKindAntigravity, temp)
	fixture.reload(t, core.HarnessKindAntigravity, temp)

	// The replacement's hooks can run before ACP reports SessionStarted.
	{
		var pending bool
		fixture.relay.Write(func(guard *DurableRelay) {
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
			turn := guard.OperationalState().HarnessTurn
			if turn == nil {

				t.Fatal("the replacement's hook did not start a harness turn")
			}
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "NO_TOOL_CALL")
			pending = guard.HasPendingAntigravityTurnSettle()
		})
		if !pending {
			t.Fatal("the replacement's Stop did not settle the turn")
		}
	}
	if err := fixture.wake.trySend(); err != nil {
		t.Fatal(err)
	}
	antigravityDispatchWaitState(t, fixture.relay, func(state *core.RelayOperationalState) bool { return state.HarnessTurn == nil })
	fixture.open(t)
	fixture.finish(t)
}

// Hard-won: a5eed662d: existing control connections kept the startup Stop-hook home after a switch.
func TestAntigravityStopSamplesLiveHomeOnExistingConnection(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	claude := antigravityDispatchCredentialEndpoint(core.HarnessKindClaude, filepath.Join(temp, "claude"))
	credentials := newSharedCredentials(claude)
	connection := antigravityDispatchStopConnection(t, relay, credentials)
	settle := func() {
		t.Helper()
		var settled bool
		var err error
		relay.Write(func(guard *DurableRelay) {
			settled, err = guard.SettlePendingAntigravityHarnessTurn()
		})
		if err != nil || !settled {
			t.Fatalf("settled %v, %v", settled, err)
		}
	}
	preInvocation := func() {
		t.Helper()
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
		})
	}

	credentials.set(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, temp))
	databases.setStepCount(t, 1)
	preInvocation()
	antigravityDispatchSendStop(t, connection, "NO_TOOL_CALL")
	settle()
	antigravityDispatchRefresh(t, monitor, relay)
	// This row was first seen by Stop, so the same row cannot clear its pending work.
	if len(antigravityDispatchOperationalState(relay).BackgroundCommands) == 0 {
		t.Fatal("the row Stop sampled cleared its pending work")
	}
	databases.setStepCount(t, 2)
	antigravityDispatchRefresh(t, monitor, relay)
	if commands := antigravityDispatchOperationalState(relay).BackgroundCommands; len(commands) != 0 {
		t.Fatalf("background commands %+v", commands)
	}

	// Keep the relay policy accepting Stop here to isolate the home lookup.
	credentials.set(claude)
	databases.setStepCount(t, 3)
	preInvocation()
	antigravityDispatchSendStop(t, connection, "NO_TOOL_CALL")
	settle()
	antigravityDispatchRefresh(t, monitor, relay)
	// Stop cannot sample the latest row, so the monitor's next scan clears pending work.
	if commands := antigravityDispatchOperationalState(relay).BackgroundCommands; len(commands) != 0 {
		t.Fatalf("background commands %+v", commands)
	}

	connection.finish(t)
}

func TestAntigravityInPlaceReloadDrainsOldStopBeforeRetiringItsWork(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	oldHome := filepath.Join(temp, "old")
	newHome := filepath.Join(temp, "new")
	createAntigravityDispatchDatabases(t, oldHome)
	createAntigravityDispatchDatabases(t, newHome)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	antigravityDispatchAttachMonitor(t, oldHome, relay).close()
	credentials := newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, oldHome))
	newEndpoint := antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, newHome)

	// Rust fills a one-thread blocking pool so the real Stop pauses at its
	// SQLite read while it holds the credential read guard, then polls the
	// Stop and the reload once each on a current-thread runtime. Go has no
	// bounded pool to fill, so the test holds the relay writer instead (a
	// detached write that waits): the Stop takes the read guard and then waits
	// for the relay before its read. Each step is then observed rather than polled: the Stop holds
	// the read guard once a write lock cannot be taken, and the reload waits
	// for it once a further read lock cannot be taken. The test also holds a
	// read guard of its own until it has checked what the Stop applied, as
	// Rust's reload stays unpolled until it is awaited.
	writerHeld := make(chan struct{})
	releaseWriter := make(chan struct{})
	var releaseWriterOnce sync.Once
	releaseRelay := func() { releaseWriterOnce.Do(func() { close(releaseWriter) }) }
	// A failure that ends the test with the writer held must release it, or
	// the coordinator's cleanup would wait on it forever.
	t.Cleanup(releaseRelay)
	relay.WriteDetached(func(*DurableRelay) {
		close(writerHeld)
		<-releaseWriter
	})
	<-writerHeld
	type stopResult struct {
		response core.RelayResponseEnvelope
		err      error
	}
	stopDone := make(chan stopResult, 1)
	go func() {
		response, err := handleAntigravityStop(context.Background(), relay, core.RelayRequestEnvelope{
			RequestID:       "old-stop",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestAntigravityStop{
				ConversationID:    new(antigravityDispatchNative),
				FullyIdle:         new(false),
				TerminationReason: new("NO_TOOL_CALL"),
			},
		}, credentials)
		stopDone <- stopResult{response: response, err: err}
	}()
	antigravityDispatchAwait(t, "the Stop to take the credential read guard", func() bool {
		if credentials.mu.TryLock() {
			credentials.mu.Unlock()
			return false
		}
		return true
	})
	credentials.mu.RLock()
	testReadHeld := true
	defer func() {
		if testReadHeld {
			credentials.mu.RUnlock()
		}
	}()
	monitors := &taskMonitors{}
	reloadDone := make(chan error, 1)
	go func() {
		_, err := applyHarnessReloadTransition(context.Background(), relay, monitors, &HarnessReloadTransition{
			commit:                       nil,
			harness:                      core.HarnessKindAntigravity,
			claudeLoginPath:              nil,
			boundaryMailboxHookAvailable: false,
			mailboxDeliveryMode:          nil,
			credentials:                  newEndpoint,
			sharedCredentials:            credentials,
		})
		reloadDone <- err
	}()
	antigravityDispatchAwait(t, "the reload to wait for the credential write lock", func() bool {
		if credentials.mu.TryRLock() {
			credentials.mu.RUnlock()
			return false
		}
		return true
	})
	select {
	case result := <-stopDone:
		t.Fatalf("the Stop finished while the relay was held: %+v", result)
	default:
	}
	select {
	case err := <-reloadDone:
		t.Fatalf("reload overtook the old Stop: %v", err)
	default:
	}

	releaseRelay()
	var stopped stopResult
	select {
	case stopped = <-stopDone:
	case <-time.After(antigravityDispatchWaitTimeout):
		t.Fatal("timed out waiting for the Stop")
	}
	if stopped.err != nil {
		t.Fatal(stopped.err)
	}
	ok, isOk := stopped.response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("Stop answered %#v", stopped.response.Body)
	}
	if _, observed := ok.Payload.(core.RelayResponsePayloadAntigravityStopObserved); !observed {
		t.Fatalf("Stop answered %#v", ok.Payload)
	}
	if commands := antigravityDispatchOperationalState(relay).BackgroundCommands; len(commands) == 0 || commands[0].ID != "antigravity:pending" {
		t.Fatalf("background commands %+v", commands)
	}

	credentials.mu.RUnlock()
	testReadHeld = false
	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(antigravityDispatchWaitTimeout):
		t.Fatal("timed out waiting for the reload")
	}
	if snapshot := credentials.snapshot(); !reflect.DeepEqual(snapshot, newEndpoint) {
		t.Fatalf("credentials %+v, want %+v", snapshot, newEndpoint)
	}
	state := antigravityDispatchOperationalState(relay)
	if len(state.BackgroundCommands) != 0 {
		t.Fatalf("background commands %+v", state.BackgroundCommands)
	}
	if known := state.BackgroundWorkKnown; known == nil || *known {
		t.Fatalf("background work known %v", known)
	}
	monitors.close()
}

// antigravityDispatchAwait waits until ready holds. ready observes another
// goroutine's progress through a lock state that has no notification, so it
// is looked at again after yielding.
func antigravityDispatchAwait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(antigravityDispatchWaitTimeout)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestAntigravityBusyGraceFailsClosedWithoutWarningUntilSustained(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	monitor.setBusyTimeout(t, 10*time.Millisecond)
	monitor.busyWarnAfter = 60 * time.Millisecond
	antigravityExec(t, databases.steps, "BEGIN EXCLUSIVE")
	refresh := func() bool {
		t.Helper()
		accepted, err := monitor.refreshForIdleReservation(relay)
		if err != nil {
			t.Fatal(err)
		}
		return accepted
	}
	requireState := func(warned bool) {
		t.Helper()
		var known *bool
		var warning bool
		relay.Write(func(guard *DurableRelay) {
			known = guard.OperationalState().BackgroundWorkKnown
			warning = antigravityDispatchHasWarning(t, guard, antigravityDispatchAnyWarning)
		})
		if known == nil || *known {
			t.Fatalf("background work known %v", known)
		}
		if warning != warned {
			t.Fatalf("warned %v, want %v", warning, warned)
		}
	}
	if refresh() {
		t.Fatal("a locked database answered the reservation")
	}
	requireState(false)
	// The Rust test sleeps in real time too; the monitor measures the busy
	// grace on the wall clock.
	time.Sleep(70 * time.Millisecond)
	if refresh() {
		t.Fatal("a locked database answered the reservation")
	}
	requireState(true)
	antigravityExec(t, databases.steps, "ROLLBACK")
	if !refresh() {
		t.Fatal("the reservation's scan failed once unlocked")
	}
	if known := antigravityDispatchOperationalState(relay).BackgroundWorkKnown; known == nil || !*known {
		t.Fatalf("background work known %v", known)
	}
}

func TestAntigravityReserveIdleSocketRefreshesHooklessTasksAndFailsClosedOnLock(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
		})
	}
	antigravityDispatchRefresh(t, monitor, relay)
	monitor.setBusyTimeout(t, 10*time.Millisecond)
	refresh := newAntigravityRefreshChannel()
	wakes := newDispatchWakeChannel()
	eventQueue := newRuntimeEventQueue(8)
	commands := newCommandChannel(8)
	coordinator := antigravityDispatchSpawnCoordinator(t, temp, relay, runtimeEventReceiverFrom(eventQueue), wakes, commands,
		&taskMonitors{antigravity: monitor}, refresh)
	runtime := defaultConnectionRuntime()
	runtime.antigravityRefresh = refresh
	connection := antigravityDispatchServe(t, relay, wakes,
		newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, temp)), runtime)
	for _, attempt := range []struct {
		id     string
		locked bool
	}{{"locked", true}, {"hookless", false}} {
		if attempt.locked {
			antigravityExec(t, databases.steps, "BEGIN EXCLUSIVE")
		} else {
			databases.task(t, 1)
		}
		response := connection.exchange(t, antigravityDispatchReserveEnvelope(attempt.id))
		if reservation := antigravityDispatchIdleReservation(t, response); reservation.Ordinal != nil {
			t.Fatalf("%s: reserved idle at %d", attempt.id, *reservation.Ordinal)
		}
		if attempt.locked {
			var warned bool
			relay.Write(func(guard *DurableRelay) {
				warned = antigravityDispatchHasWarning(t, guard, antigravityDispatchAnyWarning)
			})
			if warned {
				t.Fatal("a briefly locked database warned")
			}
			antigravityExec(t, databases.steps, "ROLLBACK")
			antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool {
				return state.BackgroundWorkKnown != nil && *state.BackgroundWorkKnown
			})
		}
	}
	if len(antigravityDispatchOperationalState(relay).BackgroundCommands) == 0 {
		t.Fatal("the reservation's scan did not find the hookless task")
	}
	databases.clearTasks(t)
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool { return len(state.BackgroundCommands) == 0 })
	var accepted *uint64
	for range 2 {
		response := connection.exchange(t, antigravityDispatchReserveEnvelope("accepted"))
		reservation := antigravityDispatchIdleReservation(t, response)
		if reservation.Ordinal == nil {
			t.Fatalf("reservation rejected: %+v", response)
		}
		if accepted != nil && *accepted != *reservation.Ordinal {
			t.Fatalf("the retry reserved %d, first %d", *reservation.Ordinal, *accepted)
		}
		accepted = reservation.Ordinal
	}
	connection.finish(t)
	coordinator.abort(t)
}

func TestAntigravityHooksWakeSettledIdlePolling(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	var epoch uint64
	var fast bool
	relay.Write(func(guard *DurableRelay) {
		epoch = guard.AntigravityHookEpoch()
		fast = guard.antigravityNeedsFastPoll(&epoch)
	})
	if fast {
		t.Fatal("a settled idle conversation polls fast")
	}
	relay.Write(func(guard *DurableRelay) {
		antigravityDispatchPreInvocation(t, guard, new(antigravityDispatchNative))
	})
	relay.Write(func(guard *DurableRelay) {
		fast = guard.antigravityNeedsFastPoll(&epoch)
	})
	if !fast {
		t.Fatal("a pre-invocation hook did not wake polling")
	}
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {
		epoch = guard.AntigravityHookEpoch()
	})
	relay.Write(func(guard *DurableRelay) {
		antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
	})
	relay.Write(func(guard *DurableRelay) {
		fast = guard.antigravityNeedsFastPoll(&epoch)
	})
	if !fast {
		t.Fatal("a Stop hook did not wake polling")
	}
}

func TestAntigravityReserveIdleRejectsIneligibleAndStaleEpochDecisions(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	{
		relay.Write(func(guard *DurableRelay) {
			antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
		})
	}
	antigravityDispatchRefresh(t, monitor, relay)
	envelope := antigravityDispatchReserveEnvelope("test-reserve")
	relay.Write(func(guard *DurableRelay) {
		if check, _ := guard.reserveIdleAntigravityCheck("test-reserve", false, nil); check != reserveIdleRefreshFirst {

			t.Fatalf("check %v", check)
		}
		scannedEpoch := guard.AntigravityHookEpoch()
		antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
		rejected := guard.reserveIdleAfterAntigravityRefresh(envelope, &scannedEpoch, nil)
		if reservation := antigravityDispatchIdleReservation(t, rejected); reservation.Ordinal != nil {

			t.Fatalf("a scan from before the Stop reserved idle at %d", *reservation.Ordinal)
		}
		if err := guard.AntigravityTasksUnavailable(); err != nil {

			t.Fatal(err)
		}
		if check, _ := guard.reserveIdleAntigravityCheck("test-reserve", false, nil); check != reserveIdleRejectNow {

			t.Fatalf("check %v", check)
		}
		rejected = guard.reserveIdleAfterAntigravityRefresh(envelope, nil, nil)
		if reservation := antigravityDispatchIdleReservation(t, rejected); reservation.Ordinal != nil {

			t.Fatalf("an unknown task state reserved idle at %d", *reservation.Ordinal)
		}
	})
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {

		epoch := guard.AntigravityHookEpoch()
		accepted := guard.reserveIdleAfterAntigravityRefresh(envelope, &epoch, nil)
		if reservation := antigravityDispatchIdleReservation(t, accepted); reservation.Ordinal == nil {
			t.Fatal("a current scan's reservation was refused")
		}
		duplicate := guard.reserveIdleAfterAntigravityRefresh(envelope, nil, nil)
		if left, right := antigravityDispatchJSONValue(t, accepted), antigravityDispatchJSONValue(t, duplicate); !reflect.DeepEqual(left, right) {
			t.Fatalf("the retry answered %v, first %v", right, left)
		}
	})
}

// antigravityDispatchJSONValue is value encoded and decoded again (Rust:
// serde_json::to_value).
func antigravityDispatchJSONValue(t *testing.T, value any) any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestAntigravityReserveSuspendPreservesTransientBusyDecision(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	relay.Write(func(guard *DurableRelay) {
		if err := guard.AntigravityTasksUnavailable(); err != nil {
			t.Fatal(err)
		}
		if check, _ := guard.reserveIdleAntigravityCheck("suspend-command", true, nil); check != reserveIdleRefreshFirst {
			t.Fatalf("check %v", check)
		}

		// Unknown provider inventory must not hide work that a scan cannot
		// clear; report that work without starting a scan.
		barrier := "other-checkpoint"
		guard.snapshot.CheckpointBarrier = &barrier
		check, reason := guard.reserveIdleAntigravityCheck("suspend-command", true, nil)
		if _, held := reason.(core.SuspendBusyReasonActiveCheckpointBarrier); check != reserveIdleRefuseSuspend || !held {
			t.Fatalf("unknown inventory with checkpoint: check %v, reason %#v", check, reason)
		}
		guard.snapshot.CheckpointBarrier = nil

		shells := guard.snapshot.ActiveUserShells
		guard.snapshot.ActiveUserShells = map[string]core.ActiveUserShell{
			"shell": {CommandID: "shell", Command: "work", CreatedAtMs: 1},
		}
		check, reason = guard.reserveIdleAntigravityCheck("suspend-command", true, nil)
		if _, open := reason.(core.SuspendBusyReasonBackgroundTask); check != reserveIdleRefuseSuspend || !open {
			t.Fatalf("unknown inventory with user shell: check %v, reason %#v", check, reason)
		}
		guard.snapshot.ActiveUserShells = shells
	})
	antigravityDispatchRefresh(t, monitor, relay)
	relay.Write(func(guard *DurableRelay) {
		if check, _ := guard.reserveIdleAntigravityCheck("suspend-command", true, nil); check != reserveIdleRefreshFirst {
			t.Fatalf("check %v", check)
		}
		guard.noteTaskSettled()
		check, reason := guard.reserveIdleAntigravityCheck("suspend-command", true, nil)
		if _, running := reason.(core.SuspendBusyReasonRunningOrStartingTurn); check != reserveIdleRefuseSuspend || !running {
			t.Fatalf("check %v, reason %#v", check, reason)
		}
	})
}

func TestAntigravityReserveSuspendSkipsRefreshWithoutLiveHarness(t *testing.T) {
	var failed core.HarnessPreparation = core.HarnessPreparationFailed{
		Step: "start-bridge", Error: "bridge failed to open", AtMs: 1,
	}
	for _, checkpointOnly := range []bool{true, false} {
		temp := antigravityDispatchTempDir(t)
		root := filepath.Join(temp, "relay")
		var inner *DurableRelay
		var err error
		if checkpointOnly {
			opened, openErr := openRelay(t, root, session, "test")
			if openErr != nil {
				t.Fatal(openErr)
			}
			if err := opened.flushForCleanShutdown(); err != nil {
				t.Fatal(err)
			}
			opened.Shutdown()
			inner, err = openRelayForCheckpoint(t, root, session, "test")
		} else {
			inner, err = openRelay(t, root, session, "test")
		}
		if err != nil {
			t.Fatal(err)
		}
		setVerdictHarness(t, inner, core.HarnessKindAntigravity)
		inner.SetHarnessTurnPolicy(HarnessTurnPolicyAntigravity)
		inner.SetBackgroundWorkPolicy(BackgroundWorkPolicyAntigravityTasks)
		relay := NewRelayCell(inner)
		var preparation core.HarnessPreparation
		if !checkpointOnly {
			preparation = failed
		}
		relay.Write(func(guard *DurableRelay) {
			guard.setAcpReady(false)
			if err := guard.AntigravityTasksUnavailable(); err != nil {
				t.Fatal(err)
			}
			for _, suspend := range []bool{true, false} {
				if check, _ := guard.reserveIdleAntigravityCheck("suspend-command", suspend, preparation); check != reserveIdleProceedDirectly {
					t.Fatalf("checkpoint_only=%v suspend=%v: check %v", checkpointOnly, suspend, check)
				}
			}
			response := guard.handleWithPreparation(core.RelayRequestEnvelope{
				RequestID:       "reserve",
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestReserveSuspendIdle{CommandID: "suspend-command"},
			}, nil, preparation)
			ok, isOk := response.Body.(core.RelayResponseBodyOk)
			var reservation core.RelayResponsePayloadSuspendReservation
			if isOk {
				reservation, isOk = ok.Payload.(core.RelayResponsePayloadSuspendReservation)
			}
			if !isOk || reservation.Ordinal == nil || reservation.Refused != nil {
				t.Fatalf("checkpoint_only=%v: %#v", checkpointOnly, response)
			}
		})
		relay.Close()
	}
}

func TestAntigravityBlockedScanKeepsCoordinatorEventsResponsiveAndCoalescesWaiters(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	antigravityExec(t, databases.steps, "BEGIN EXCLUSIVE")
	result1 := make(chan *uint64, 1)
	result2 := make(chan *uint64, 1)
	if err := monitor.requestIdleReservationRefresh(relay, result1); err != nil {
		t.Fatal(err)
	}
	if err := monitor.requestIdleReservationRefresh(relay, result2); err != nil {
		t.Fatal(err)
	}
	wake := newDispatchWakeChannel()
	eventQueue := newRuntimeEventQueue(8)
	commands := newCommandChannel(8)
	coordinator := antigravityDispatchSpawnCoordinator(t, temp, relay, runtimeEventReceiverFrom(eventQueue), wake, commands,
		&taskMonitors{antigravity: monitor}, nil)
	sendTestEvent(eventQueue, core.RuntimeEventSessionUpdate{Update: json.RawMessage(
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Scan is blocked"}}`,
	)})
	if err := wake.trySend(); err != nil {
		t.Fatal(err)
	}
	antigravityDispatchWaitState(t, relay, func(state *core.RelayOperationalState) bool {
		if state.AssessmentContext == nil {
			return false
		}
		for _, message := range state.AssessmentContext.Messages {
			if message.Text == "Scan is blocked" {
				return true
			}
		}
		return false
	})
	// The Rust test sleeps in real time too.
	time.Sleep(350 * time.Millisecond)
	// The event was consumed while SQLite still held both scan replies.
	antigravityDispatchRequireEmpty(t, result1)
	antigravityDispatchRequireEmpty(t, result2)
	antigravityExec(t, databases.steps, "ROLLBACK")
	first := antigravityDispatchReceive(t, result1)
	second := antigravityDispatchReceive(t, result2)
	if first == nil {
		t.Fatal("the first reservation's scan failed")
	}
	if !antigravityDispatchEpochsEqual(first, second) {
		t.Fatalf("first %v, second %v", *first, second)
	}
	coordinator.abort(t)
}

func TestAntigravityReserveIdleArrivalsRequireAScanStartedAfterTheRequest(t *testing.T) {
	for _, explicitRefresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_refresh=%v", explicitRefresh), func(t *testing.T) {
			temp := antigravityDispatchTempDir(t)
			databases := createAntigravityDispatchDatabases(t, temp)
			relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
			monitor := antigravityDispatchAttachMonitor(t, temp, relay)
			defer monitor.close()
			{
				relay.Write(func(guard *DurableRelay) {
					antigravityDispatchStop(t, guard, new(antigravityDispatchNative), new(true), "END_TURN")
				})
			}
			antigravityDispatchRefresh(t, monitor, relay)
			result1 := make(chan *uint64, 1)
			if err := monitor.requestIdleReservationRefresh(relay, result1); err != nil {
				t.Fatal(err)
			}
			// Leave the completed read in-flight, reproducing a late arrival after
			// steps was read but before the coordinator consumed its completion.
			// Rust yields until the read finishes; Go waits for it to finish.
			deadline := time.After(antigravityDispatchWaitTimeout)
			for !monitor.inFlightScanFinished() {
				select {
				case <-monitor.scanDone():
				case <-deadline:
					t.Fatal("timed out waiting for the scan to finish reading")
				}
			}
			databases.task(t, 1)
			result2 := make(chan *uint64, 1)
			result3 := make(chan *uint64, 1)
			if err := monitor.requestIdleReservationRefresh(relay, result2); err != nil {
				t.Fatal(err)
			}
			if err := monitor.requestIdleReservationRefresh(relay, result3); err != nil {
				t.Fatal(err)
			}
			if explicitRefresh {
				antigravityDispatchRefresh(t, monitor, relay)
			} else {
				if err := monitor.finishInFlightScan(relay); err != nil {
					t.Fatal(err)
				}
				antigravityDispatchRequireEmpty(t, result2)
				antigravityDispatchRequireEmpty(t, result3)
				if err := monitor.finishInFlightScan(relay); err != nil {
					t.Fatal(err)
				}
			}
			if antigravityDispatchReceive(t, result1) == nil {
				t.Fatal("the first reservation's scan failed")
			}
			second := antigravityDispatchReceive(t, result2)
			if second == nil {
				t.Fatal("the late arrivals' scan failed")
			}
			if third := antigravityDispatchReceive(t, result3); !antigravityDispatchEpochsEqual(second, third) {
				t.Fatalf("second %d, third %v", *second, third)
			}
			if monitor.inFlight != nil {
				t.Fatal("a scan is still in flight")
			}
			relay.Write(func(guard *DurableRelay) {

				if commands := guard.OperationalState().BackgroundCommands; len(commands) != 1 {
					t.Fatalf("background commands %+v", commands)
				}
				response := guard.reserveIdleAfterAntigravityRefresh(antigravityDispatchReserveEnvelope("fresh-scan"), second, nil)
				if reservation := antigravityDispatchIdleReservation(t, response); reservation.Ordinal != nil {
					t.Fatalf("reserved idle with a task the fresh scan found, at %d", *reservation.Ordinal)
				}
			})
		})
	}
}

func TestAntigravityReserveIdleRejectsInvalidEnvelopesBeforeScanning(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	refresh := newAntigravityRefreshChannel()
	runtime := defaultConnectionRuntime()
	runtime.antigravityRefresh = refresh
	connection := antigravityDispatchServe(t, relay, newDispatchWakeChannel(),
		newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, temp)), runtime)
	for _, unavailable := range []bool{false, true} {
		if unavailable {
			var err error
			relay.Write(func(guard *DurableRelay) {
				err = guard.AntigravityTasksUnavailable()
			})
			if err != nil {
				t.Fatal(err)
			}
		} else {
			antigravityDispatchRefresh(t, monitor, relay)
		}
		for _, invalid := range []struct {
			id      string
			version uint32
		}{{"", core.RelayProtocolVersion}, {"invalid-version", 0}} {
			envelope := core.RelayRequestEnvelope{
				RequestID:       invalid.id,
				ProtocolVersion: invalid.version,
				Request:         core.RelayRequestReserveIdle{CommandID: "invalid-envelope"},
			}
			var direct core.RelayResponseEnvelope
			relay.Write(func(guard *DurableRelay) {
				direct = guard.reserveIdleAfterAntigravityRefresh(envelope, nil, nil)
			})
			if _, isError := direct.Body.(core.RelayResponseBodyError); !isError {
				t.Fatalf("unavailable %v, %q: direct answer %#v", unavailable, invalid.id, direct.Body)
			}
			response := connection.exchange(t, envelope)
			if _, isError := response.Body.(core.RelayResponseBodyError); !isError {
				t.Fatalf("unavailable %v, %q: socket answer %#v", unavailable, invalid.id, response.Body)
			}
			select {
			case <-refresh.requests:
				t.Fatalf("unavailable %v, %q: an invalid envelope asked for a scan", unavailable, invalid.id)
			default:
			}
		}
	}
	connection.finish(t)
}

// Go-only, no Rust counterpart: Rust drops the monitor an in-place reload
// replaces without waiting, and the blocking scan it abandoned drops its
// follower when it ends. Go has no drop, so the reload must hand that scan
// to the coordinator's monitors without waiting for it, and they must join
// it and close its follower's connections later.
func TestInPlaceReloadReleasesTheReplacedAntigravityMonitorWithoutWaitingAndJoinsItsScanLater(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitors := &taskMonitors{antigravity: antigravityDispatchAttachMonitor(t, temp, relay)}
	defer monitors.close()
	// The scan waits on the locked steps database until after the reload.
	antigravityExec(t, databases.steps, "BEGIN EXCLUSIVE")
	locked := true
	defer func() {
		if locked {
			antigravityExec(t, databases.steps, "COMMIT")
		}
	}()
	reply := make(chan *uint64, 1)
	if err := monitors.antigravity.requestIdleReservationRefresh(relay, reply); err != nil {
		t.Fatal(err)
	}
	scan := monitors.antigravity.inFlight.task
	restarting := core.RuntimeEvent(core.RuntimeEventHarnessRestarting{Message: "switch harness"})
	if err := monitors.prepareEvent(context.Background(), relay, &restarting); err != nil {
		t.Fatal(err)
	}
	if epoch := antigravityDispatchReceive(t, reply); epoch != nil {
		t.Fatalf("the detached scan answered %d", *epoch)
	}
	if _, err := applyHarnessReloadTransition(context.Background(), relay, monitors, &HarnessReloadTransition{
		commit:            nil,
		harness:           core.HarnessKindClaude,
		credentials:       antigravityDispatchCredentialEndpoint(core.HarnessKindClaude, filepath.Join(temp, "claude")),
		sharedCredentials: newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, temp)),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-scan.Done():
		t.Fatal("the scan finished while the database was still locked")
	default:
	}
	if monitors.antigravity != nil || len(monitors.abandonedScans) != 1 || monitors.abandonedScans[0] != scan {
		t.Fatalf("the reload did not hand over the running scan: %+v", monitors.abandonedScans)
	}
	antigravityExec(t, databases.steps, "COMMIT")
	locked = false
	result, err := scan.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.follower == nil {
		t.Fatal("the scan opened no follower")
	}
	monitors.reapAbandonedScans()
	if len(monitors.abandonedScans) != 0 {
		t.Fatal("a poll tick kept a finished scan")
	}
	if result.follower.tasks != nil || result.follower.summary != nil {
		t.Fatal("the replaced monitor's scan left its SQLite connections open")
	}
}

// The Antigravity settlement runs beside the ordinary event recorder, so the
// dispatcher itself must take the reportability decision: a stale finish
// left in the relay would later be delivered for an unrelated event.
func TestASettledAntigravityTurnTakesItsReportableFinish(t *testing.T) {
	temp := antigravityDispatchTempDir(t)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	defer monitor.close()
	native := antigravityDispatchNative
	fullyIdle := true
	func() {
		relay.Write(func(state *DurableRelay) {

			antigravityDispatchPreInvocation(t, state, &native)
			chunk := acpschema.ContentChunk{Content: acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "Validation finished."}}}
			if _, err := state.RecordSessionUpdate(acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &chunk}); err != nil {
				t.Fatal(err)
			}
			antigravityDispatchStop(t, state, &native, &fullyIdle, "END_TURN")
			if !state.HasPendingAntigravityTurnSettle() {
				t.Fatal("the stop leaves a pending settle")
			}
		})
	}()
	queued := newRuntimeEventQueue(1)
	shellEvents := newRuntimeEventQueue(1)
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(shellEvents))
	defer shells.Close()
	// No monitor: the refresh is not what this test exercises, and it would
	// reconcile the pending stop away before the settlement decision.
	monitors := &taskMonitors{}
	configuration := sessionConfigurationReady
	if _, err := settleAntigravityTurn(context.Background(), relay, map[string]core.RelayCommand{}, runtimeEventReceiverFrom(queued),
		&configuration, shells, monitors, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var stale *ReportableLocalFinish
	relay.Write(func(guard *DurableRelay) {
		stale = guard.takeReportableLocalFinish()
	})
	if stale != nil {
		t.Fatal("the settlement must consume the finish, not leave it stale")
	}
	if state := antigravityDispatchOperationalState(relay); state.HarnessTurn != nil {
		t.Fatalf("harness turn = %+v", state.HarnessTurn)
	}
}
