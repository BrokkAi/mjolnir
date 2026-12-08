// Port of mj-worker/src/acp/tests.rs: its #[cfg(unix)] Kimi native-turn
// tests against a fake bridge and a real relay coordinator.

//go:build unix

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

	durable, err := DurableRelayOpen(filepath.Join(temp, "relay"), kimiFakeNativeSession, "1.0.0")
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
		_, _ = drive(ctx, acpTestsTransport(client), spec, commands.receiver(), eventsQueue, NewShared[*OpenedSession](nil), false)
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
