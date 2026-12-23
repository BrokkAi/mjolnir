// Port of mj-worker/src/acp/tests.rs: its #[cfg(unix)] Kimi native-turn
// tests against a fake bridge and a real relay coordinator.

//go:build unix || windows

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const kimiFakeNativeSession = "kimi-native"

// appendKimiWire appends each JSON record as its own line.
func appendKimiWire(t *testing.T, path string, records ...string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, record := range records {
		if _, err := file.WriteString(record + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func sendKimiAgentText(bridge *acpTestsBridgeIO, text string) bool {
	return bridge.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": kimiFakeNativeSession,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			},
		},
	})
}

func nextKimiPrompt(t *testing.T, observed <-chan int) int {
	t.Helper()
	return acpTestsReceive(t, observed, ioTimeout, "a Kimi bridge prompt")
}

func waitForKimiRelay(t *testing.T, relay *RelayCell, description string, ready func(*DurableRelay) bool) {
	t.Helper()
	deadline := time.Now().Add(ioTimeout)
	for {
		var readyNow bool
		relay.Write(func(guard *DurableRelay) {
			readyNow = ready(guard)
		})
		if readyNow {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func kimiRelayEvents(t *testing.T, state *DurableRelay) []core.RelayEvent {
	t.Helper()
	events, err := state.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatalf("read relay journal: %v", err)
	}
	return events
}

func kimiCountObservations[T core.RelayObservation](events []core.RelayEvent) int {
	count := 0
	for _, event := range events {
		if _, ok := event.Observation.(T); ok {
			count++
		}
	}
	return count
}

// kimiWireFixture lays out a Kimi home with one indexed session whose main
// wire stream is empty; it returns the home and the wire path.
func kimiWireFixture(t *testing.T, temp string) (string, string) {
	t.Helper()
	home := filepath.Join(temp, "kimi-home")
	sessionDir := filepath.Join(home, "sessions/workspace", kimiFakeNativeSession)
	wire := filepath.Join(sessionDir, "agents/main/wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wire), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "state.json"), []byte(fmt.Sprintf(`{"id":%q}`, kimiFakeNativeSession)), 0o644); err != nil {
		t.Fatal(err)
	}
	index := fmt.Sprintf("{\"sessionId\":%q,\"sessionDir\":%q}\n", kimiFakeNativeSession, sessionDir)
	if err := os.WriteFile(filepath.Join(home, "session_index.jsonl"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wire, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return home, wire
}

// #1705: while a mailbox wake's ACP prompt is in flight, Kimi journals and
// starts its own notification turn, then answers the wake with an empty
// `EndTurn`. The wake must not finish the child: the notification turn holds
// queued work until the deferred wake runs as a normal turn and ends.
func TestKimiFakeAcpHoldsQueuedWorkThroughANativeFollowUpTurn(t *testing.T) {
	temp := t.TempDir()
	home, wire := kimiWireFixture(t, temp)
	now := func() int64 { return core.EpochMillis() }

	client, server := acpTestsDuplex(64 * 1024)
	observed := make(chan int, 16)
	peer := make(chan int, 1)
	go func() {
		defer server.Close()
		bridge := acpTestsBridge(server)
		prompts := 0
		defer func() { peer <- prompts }()
		for {
			request, ok := bridge.next(t)
			if !ok {
				return
			}
			method, ok := request["method"].(string)
			if !ok {
				continue
			}
			id := request["id"]
			var result any
			switch method {
			case "initialize":
				result = map[string]any{"protocolVersion": 1}
			case "session/new":
				result = map[string]any{"sessionId": kimiFakeNativeSession}
			case "session/prompt":
				prompts++
				switch prompts {
				case 1:
					appendKimiWire(t, wire,
						fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_1","turnId":0,"trigger":"normal","time":%d}`, now()),
						fmt.Sprintf(`{"type":"task.started","agentId":"main","info":{"taskId":"bash-1","description":"background work","status":"running","detached":true,"startedAt":%d,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":%d}`, now(), now()),
						fmt.Sprintf(`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":%d}`, now()),
						fmt.Sprintf(`{"type":"prompt.completed","agentId":"main","promptId":"msg_1","reason":"completed","time":%d}`, now()))
					if !sendKimiAgentText(bridge, "child report") {
						return
					}
				case 2:
					// The notification turn is on disk *before* the empty
					// EndTurn of the wake that was in flight.
					appendKimiWire(t, wire,
						fmt.Sprintf(`{"type":"task.terminated","agentId":"main","info":{"taskId":"bash-1","status":"completed","detached":true,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":%d}`, now()),
						fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-1","status":"completed","notificationId":"task:bash-1:completed"},"promptId":"task:bash-1:completed","turnId":1,"trigger":"notify","time":%d}`, now()))
					// Kimi forwards no updates for its own turn.
				case 3:
					if !sendKimiAgentText(bridge, "next report") {
						return
					}
				}
				observed <- prompts
				result = map[string]any{"stopReason": "end_turn"}
			default:
				continue
			}
			if !bridge.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}) {
				return
			}
		}
	}()

	durable, err := openRelay(t, filepath.Join(temp, "relay"), kimiFakeNativeSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	submitRelay(durable, "kimi-initial", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText("initial")}})
	relay := NewRelayCell(durable)
	// The writer owns the journal, and the coordinator and the bridge drive
	// it. Cleanups run last-registered first, and the temporary directory's
	// was registered first: the coordinator and the drive are stopped and
	// joined, then the writer is, and only then are the files removed. A
	// goroutine left running would write into relay-journal while the
	// directory is being removed.
	t.Cleanup(relay.Close)

	commands := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	wakes := newDispatchWakeChannel()
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	spec := reloadFallbackSpec(core.HarnessKindKimi)
	spec.ResumeSession = nil
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})
	running.Add(2)
	go func() {
		defer running.Done()
		_, _ = drive(ctx, acpTestsTransport(client), spec, commands, eventsQueue, NewShared[*OpenedSession](nil), false)
	}()
	go func() {
		defer running.Done()
		_ = runRelayCoordinatorWithVerdict(ctx, relay, runtimeEventReceiverFrom(eventsQueue), wakes, commands, shells, newKimiTaskMonitor(kimiHome{path: home}), nil, nil)
	}()

	// The spawn turn finishes normally; no harness turn may be opened for it.
	if got := nextKimiPrompt(t, observed); got != 1 {
		t.Fatalf("prompt %d", got)
	}
	waitForKimiRelay(t, relay, "the initial prompt completes", func(state *DurableRelay) bool {
		return slices.ContainsFunc(kimiRelayEvents(t, state), func(event core.RelayEvent) bool {
			completed, ok := event.Observation.(core.RelayObservationCommandCompleted)
			return ok && completed.CommandID == "kimi-initial"
		})
	})

	// A mailbox wake starts a prompt; Kimi journals its own notification turn
	// while that prompt is in flight and answers the prompt empty.
	relay.Write(func(guard *DurableRelay) {
		if err := guard.DeliverAgentWake("parent", "note-1", "status please"); err != nil {

			t.Fatal(err)
		}
	})
	if got := nextKimiPrompt(t, observed); got != 2 {
		t.Fatalf("prompt %d", got)
	}
	waitForKimiRelay(t, relay, "the notification turn is held open", func(state *DurableRelay) bool {
		return kimiCountObservations[core.RelayObservationHarnessTurnStarted](kimiRelayEvents(t, state)) == 1
	})
	var operational core.RelayOperationalState
	relay.Write(func(guard *DurableRelay) {
		operational = guard.OperationalState()
	})
	if operational.ActivePrompt != nil || operational.HarnessTurn == nil || operational.Execution != core.RelayExecutionStateRunning {
		t.Fatalf("operational %#v", operational)
	}

	// A prompt queued during Kimi's own turn may not reach the bridge yet.
	relay.Write(func(guard *DurableRelay) {
		submitRelay(guard, "kimi-next", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText("next")}})
	})
	time.Sleep(800 * time.Millisecond)
	select {
	case prompt := <-observed:
		t.Fatalf("prompt %d reached the bridge while the notification turn was open", prompt)
	default:
	}

	// `turn.ended(1)` and the deferred wake's normal `turn.prompt(2)` are one
	// batch: settle the notification turn and open the deferred turn before
	// any queued prompt can be promoted.
	appendKimiWire(t, wire,
		fmt.Sprintf(`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":%d}`, now()),
		fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_deferred","turnId":2,"trigger":"normal","time":%d}`, now()))
	waitForKimiRelay(t, relay, "the deferred turn opens", func(state *DurableRelay) bool {
		return kimiCountObservations[core.RelayObservationHarnessTurnStarted](kimiRelayEvents(t, state)) == 2
	})
	time.Sleep(800 * time.Millisecond)
	select {
	case prompt := <-observed:
		t.Fatalf("prompt %d reached the bridge while the deferred turn was open", prompt)
	default:
	}

	appendKimiWire(t, wire,
		fmt.Sprintf(`{"type":"turn.ended","agentId":"main","turnId":2,"reason":"completed","time":%d}`, now()),
		fmt.Sprintf(`{"type":"prompt.completed","agentId":"main","promptId":"msg_deferred","reason":"completed","time":%d}`, now()))
	if got := nextKimiPrompt(t, observed); got != 3 {
		t.Fatalf("prompt %d", got)
	}

	var journal []core.RelayEvent
	relay.Write(func(guard *DurableRelay) {
		journal = kimiRelayEvents(t, guard)
	})
	wakeCompleted := uint64(0)
	foundWake := false
	var starts []uint64
	var settles []core.RelayEvent
	nextStarted := uint64(0)
	foundNext := false
	for _, event := range journal {
		switch observation := event.Observation.(type) {
		case core.RelayObservationCommandCompleted:
			if !foundWake && strings.HasPrefix(observation.CommandID, "mailbox-wake-") {
				wakeCompleted, foundWake = event.Ordinal, true
			}
		case core.RelayObservationHarnessTurnStarted:
			starts = append(starts, event.Ordinal)
		case core.RelayObservationHarnessTurnSettled:
			settles = append(settles, event)
		case core.RelayObservationCommandStarted:
			if !foundNext && observation.CommandID == "kimi-next" {
				nextStarted, foundNext = event.Ordinal, true
			}
		default:
		}
	}
	if !foundWake {
		t.Fatal("the wake prompt completed")
	}
	if !foundNext {
		t.Fatal("the queued prompt was promoted")
	}
	if len(starts) != 2 {
		t.Fatalf("one notification turn and one deferred turn: %v", starts)
	}
	if len(settles) != 2 {
		t.Fatalf("settles %#v", settles)
	}
	for index, event := range settles {
		settled := event.Observation.(core.RelayObservationHarnessTurnSettled)
		if settled.Autonomous == nil || settled.Origin == nil || *settled.Origin != "kimi" || settled.PromptInFlight ||
			settled.Autonomous.StopReason != "end_turn" || settled.Autonomous.StartOrdinal != starts[index] {
			t.Fatalf("settle %d: %#v", index, settled)
		}
	}
	if !(wakeCompleted < starts[0] && starts[0] < settles[0].Ordinal && settles[0].Ordinal < starts[1] &&
		starts[1] < settles[1].Ordinal && settles[1].Ordinal < nextStarted) {
		t.Fatalf("journal order: wake completed %d, starts %v, settles %d %d, next started %d",
			wakeCompleted, starts, settles[0].Ordinal, settles[1].Ordinal, nextStarted)
	}
}

// kimiProcessFixture runs real bridge processes under the ACP runtime, the
// relay coordinator and the Kimi monitor. Each process answers a prompt by
// journalling a finished turn, and records every request it gets.
type kimiProcessFixture struct {
	relay    *RelayCell
	wire     string
	requests string
	wakes    *dispatchWakeChannel
}

func startKimiProcessFixture(t *testing.T, journal ...string) *kimiProcessFixture {
	t.Helper()
	temp := t.TempDir()
	home, wire := kimiWireFixture(t, temp)
	appendKimiWire(t, wire, journal...)
	requestLog := filepath.Join(temp, "requests.jsonl")
	script := filepath.Join(temp, "bridge.py")
	if err := os.WriteFile(script, []byte(`
import json, os, sys, time
wire, log = sys.argv[1], sys.argv[2]
def journal(record):
    record.update(agentId='main', time=int(time.time() * 1000))
    with open(wire, 'a') as f: f.write(json.dumps(record) + '\n')
turn = 100
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    with open(log, 'a') as f: f.write(json.dumps({'pid': os.getpid(), 'method': method}) + '\n')
    if ident is None: continue
    result = {}
    if method == 'initialize':
        result = {'protocolVersion': 1, 'agentCapabilities': {'loadSession': True}}
    elif method == 'session/new':
        result = {'sessionId': 'kimi-native'}
    elif method == 'session/prompt':
        turn += 1
        journal({'type': 'turn.prompt', 'turnId': turn, 'trigger': 'normal', 'origin': {'kind': 'user'}})
        journal({'type': 'turn.ended', 'turnId': turn, 'reason': 'completed'})
        result = {'stopReason': 'end_turn'}
    print(json.dumps({'jsonrpc': '2.0', 'id': ident, 'result': result}), flush=True)
`), 0o644); err != nil {
		t.Fatal(err)
	}

	durable := rtMust(openRelay(t, filepath.Join(temp, "relay"), kimiFakeNativeSession, "1.0.0"))
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	relay := NewRelayCell(durable)
	t.Cleanup(relay.Close)

	spec := silentBridgeSpec(core.StallPolicy{})
	spec.Command = core.TestPython()
	spec.Args = []string{script, wire, requestLog}
	spec.Cwd = temp
	spec.Harness = core.HarnessKindKimi
	spec.Environment[core.HarnessKindKimi.HomeEnv()] = home
	resume := kimiFakeNativeSession
	spec.ResumeSession = &resume
	owner := weak.Make(relay)
	spec.TerminalOwner = &owner

	commands := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	wakes := newDispatchWakeChannel()
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})
	running.Go(func() {
		_ = RunWithShutdown(ctx, spec, commands.rx, RuntimeEventSenderFrom(eventsQueue))
	})
	running.Go(func() {
		_ = runRelayCoordinatorWithVerdict(ctx, relay, runtimeEventReceiverFrom(eventsQueue), wakes, commands, shells, newKimiTaskMonitor(kimiHome{path: home}), nil, nil)
	})
	return &kimiProcessFixture{relay: relay, wire: wire, requests: requestLog, wakes: wakes}
}

func (f *kimiProcessFixture) submit(t *testing.T, commandID string, command core.RelayCommand) {
	t.Helper()
	f.relay.Write(func(guard *DurableRelay) { submitRelay(guard, commandID, command) })
	rtNoErr(f.wakes.trySend())
}

func (f *kimiProcessFixture) waitCompleted(t *testing.T, commandID string) {
	t.Helper()
	waitForKimiRelay(t, f.relay, commandID+" completes", func(state *DurableRelay) bool {
		return slices.ContainsFunc(kimiRelayEvents(t, state), func(event core.RelayEvent) bool {
			completed, ok := event.Observation.(core.RelayObservationCommandCompleted)
			return ok && completed.CommandID == commandID
		})
	})
}

// settled is the journal and the state now, read as one.
func (f *kimiProcessFixture) settled(t *testing.T) (events []core.RelayEvent, state core.RelayOperationalState) {
	t.Helper()
	f.relay.Read(func(relay *DurableRelay) {
		events, state = kimiRelayEvents(t, relay), relay.OperationalState()
	})
	return events, state
}

// A host reboot in the middle of a turn leaves the turn and its detached
// tasks open in Kimi's journal. The next process neither resumes nor ends
// them. The rebooted host's clock is behind the one that stamped them.
//
// Hard-won: #2221: a turn left open by a dead Kimi process kept the session running with nothing to stop.
func TestKimiWorkLeftOpenByADeadProcessDoesNotHoldTheReloadedSession(t *testing.T) {
	beforeReboot := core.EpochMillis() + time.Hour.Milliseconds()
	fixture := startKimiProcessFixture(t,
		fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","turnId":3,"trigger":"normal","origin":{"kind":"user"},"time":%d}`, beforeReboot),
		kimiMonitorTaskStarted("bash-lost", beforeReboot+1),
		fmt.Sprintf(`{"type":"config.update","time":%d}`, core.EpochMillis()),
		fmt.Sprintf(`{"type":"plan_mode.cancel","time":%d}`, core.EpochMillis()))
	fixture.submit(t, "after-reboot", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText("continue")}})
	fixture.waitCompleted(t, "after-reboot")

	events, state := fixture.settled(t)
	if got := kimiCountObservations[core.RelayObservationHarnessTurnStarted](events); got != 0 {
		t.Fatalf("the dead turn was reported as running %d times", got)
	}
	if !state.IsQuiet() {
		t.Fatalf("the reloaded session is not idle: %#v", state)
	}
}

// Kimi ignores session/cancel for a turn it started itself, so stopping one
// replaces the process.
//
// Hard-won: #2221: a turn Kimi started on its own could not be interrupted, and that blocked restart too.
func TestInterruptingATurnKimiStartedRestartsItAndReleasesTheQueue(t *testing.T) {
	fixture := startKimiProcessFixture(t)
	fixture.submit(t, "first-prompt", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText("start")}})
	fixture.waitCompleted(t, "first-prompt")
	appendKimiWire(t, fixture.wire, kimiMonitorNotificationTurn(200, core.EpochMillis()))
	waitForKimiRelay(t, fixture.relay, "the notification turn opens", func(state *DurableRelay) bool {
		return state.OperationalState().HarnessTurn != nil
	})

	fixture.submit(t, "queued-prompt", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText("next")}})
	interrupt := RelayWriteValue(fixture.relay, func(state *DurableRelay) core.RelayCommand {
		return state.OperationalState().TurnControls.Interrupt
	})
	if interrupt == nil {
		t.Fatal("a running turn publishes how to stop it")
	}
	fixture.submit(t, "stop-turn", interrupt)
	fixture.waitCompleted(t, "stop-turn")
	fixture.waitCompleted(t, "queued-prompt")

	events, state := fixture.settled(t)
	var order []string
	for _, event := range events {
		switch observation := event.Observation.(type) {
		case core.RelayObservationHarnessTurnStarted:
			order = append(order, "turn opened")
		case core.RelayObservationSessionRestarted:
			order = append(order, "restarted")
		case core.RelayObservationCommandInterrupted:
			order = append(order, observation.CommandID+" interrupted")
		case core.RelayObservationCommandCompleted:
			order = append(order, observation.CommandID+" completed")
		default:
		}
	}
	rtEqual(t, order, []string{"first-prompt completed", "turn opened", "restarted", "stop-turn completed", "queued-prompt completed"})
	if !state.IsQuiet() {
		t.Fatalf("something of the stopped turn is left: %#v", state)
	}
	recorded := rtMust(os.ReadFile(fixture.requests))
	if got := strings.Count(string(recorded), `"session/load"`) + strings.Count(string(recorded), `"session/resume"`); got != 2 {
		t.Fatalf("the native session was opened %d times, want one reload:\n%s", got, recorded)
	}
	if strings.Contains(string(recorded), "session/cancel") {
		t.Fatalf("Kimi ignores session/cancel for its own turn:\n%s", recorded)
	}
}
