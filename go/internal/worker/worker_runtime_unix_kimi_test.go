// Port of the tests in mj-worker/src/worker_runtime/unix/kimi.rs.

//go:build unix || windows

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const kimiMonitorTestSession = "018f9dd2-a3b4-7c8d-9000-123456789abc"

type kimiMonitorFixture struct {
	temp string
	home string
	wire string
}

func kimiMonitorTestFixture(t *testing.T, wire string) kimiMonitorFixture {
	t.Helper()
	temp := t.TempDir()
	home := filepath.Join(temp, "kimi")
	return kimiMonitorFixture{temp: temp, home: home, wire: kimiMonitorAddSession(t, home, kimiMonitorTestSession, wire)}
}

// kimiMonitorAddSession lays out one indexed native session and returns the
// path of its journal.
func kimiMonitorAddSession(t *testing.T, home, id, wire string) string {
	t.Helper()
	session := filepath.Join(home, "sessions/workspace", id)
	wirePath := filepath.Join(session, "agents/main/wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wirePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session, "state.json"), []byte(fmt.Sprintf(`{"id":%q}`, id)), 0o644); err != nil {
		t.Fatal(err)
	}
	index, err := os.OpenFile(filepath.Join(home, "session_index.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	if _, err := fmt.Fprintf(index, "{\"sessionId\":%q,\"sessionDir\":%q}\n", id, session); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wirePath, []byte(wire), 0o644); err != nil {
		t.Fatal(err)
	}
	return wirePath
}

func kimiMonitorAppend(t *testing.T, wire string, records ...string) {
	t.Helper()
	file, err := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0)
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

func kimiMonitorPromptTurn(id uint64, time int64) string {
	return fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_%d","turnId":%d,"trigger":"normal","time":%d}`, id, id, time)
}

func kimiMonitorNotificationTurn(id uint64, time int64) string {
	return kimiMonitorNotificationTurnFor("bash-1", id, time)
}

func kimiMonitorNotificationTurnFor(taskID string, id uint64, time int64) string {
	return fmt.Sprintf(`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":%q,"status":"completed","notificationId":"task:%s:completed"},"promptId":"task:%s:completed","turnId":%d,"trigger":"notify","time":%d}`, taskID, taskID, taskID, id, time)
}

func kimiMonitorTurnEnded(id uint64, time int64) string {
	return fmt.Sprintf(`{"type":"turn.ended","agentId":"main","turnId":%d,"reason":"completed","time":%d}`, id, time)
}

func kimiMonitorTurnFailed(id uint64, time int64, message string) string {
	return fmt.Sprintf(`{"type":"turn.ended","agentId":"main","turnId":%d,"reason":"failed","error":{"message":%q},"time":%d}`, id, message, time)
}

func kimiMonitorTurnUsage(time int64, input, output uint64) string {
	return fmt.Sprintf(`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":%d,"output":%d,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":%d}`, input, output, time)
}

func kimiMonitorTaskStarted(taskID string, time int64) string {
	return fmt.Sprintf(`{"type":"task.started","agentId":"main","info":{"taskId":%q,"description":"background work","status":"running","detached":true,"startedAt":%d,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":%d}`, taskID, time, time)
}

func kimiMonitorTaskTerminated(taskID string, time int64) string {
	return fmt.Sprintf(`{"type":"task.terminated","agentId":"main","info":{"taskId":%q,"description":"background work","status":"completed","detached":true,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":%d}`, taskID, time)
}

func kimiMonitorPromptCommand(text string) core.RelayCommand {
	return core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpFeaturesText(text)}}
}

func kimiMonitorEventCount(t *testing.T, relay *RelayCell, predicate func(core.RelayObservation) bool) int {
	t.Helper()
	return RelayWriteValue(relay, func(guard *DurableRelay) int {

		events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if predicate(event.Observation) {
				count++
			}
		}
		return count
	})
}

func kimiMonitorIsStarted(observation core.RelayObservation) bool {
	_, ok := observation.(core.RelayObservationHarnessTurnStarted)
	return ok
}

func kimiMonitorHarnessTurnOpen(relay *RelayCell) bool {
	return RelayWriteValue(relay, func(guard *DurableRelay) bool {

		return guard.OperationalState().HarnessTurn != nil
	})
}

// kimiMonitorFinishStartup finishes the startup handshake so later scans
// are live: SessionStarted is prepared and recorded, then SessionConfigured
// is prepared.
func kimiMonitorFinishStartup(t *testing.T, ctx context.Context, monitor *KimiTaskMonitor, relay *RelayCell) {
	t.Helper()
	var started core.RuntimeEvent = core.RuntimeEventSessionStarted{NativeSessionID: kimiMonitorTestSession}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &started); err != nil {
		t.Fatal(err)
	}
	if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, started); err != nil {
		t.Fatal(err)
	}
	var configured core.RuntimeEvent = core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &configured); err != nil {
		t.Fatal(err)
	}
}

func TestAStartupNotificationTurnIsHeldUntilTheSessionOpens(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, kimiMonitorNotificationTurn(1, 1_000)+"\n")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	if _, err := durable.RecordObservation(rtAgentInitialized(nil)); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()

	// The monitor attaches while the relay is still setting the session up.
	var started core.RuntimeEvent = core.RuntimeEventSessionStarted{NativeSessionID: kimiMonitorTestSession}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &started); err != nil {
		t.Fatal(err)
	}
	if monitor.startupScan == nil || len(monitor.startupScan.turns) != 1 {
		t.Fatalf("the startup scan captured the notification opener: %v", monitor.startupScan)
	}
	if got := kimiMonitorEventCount(t, relay, kimiMonitorIsStarted); got != 0 {
		t.Fatalf("a batch fed during session setup must not be drained by a refused admission: %d", got)
	}
	if kimiMonitorHarnessTurnOpen(relay) {
		t.Fatal("no turn is open during setup")
	}

	// The coordinator records the event (SessionOpened), then prepares
	// readiness; the held opener must be open before queued work can run.
	if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, started); err != nil {
		t.Fatal(err)
	}
	var configured core.RuntimeEvent = core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &configured); err != nil {
		t.Fatal(err)
	}
	if monitor.startupScan != nil {
		t.Fatal("the readiness event flushed the startup batch")
	}
	if got := kimiMonitorEventCount(t, relay, kimiMonitorIsStarted); got != 1 {
		t.Fatalf("starts %d", got)
	}
	if !kimiMonitorHarnessTurnOpen(relay) {
		t.Fatal("the startup notification turn is open")
	}
	// A prompt submitted after the flush cannot become the active prompt:
	// the startup notification turn already owns the boundary.
	var claimed []core.ClaimedRelayCommand
	relay.Write(func(guard *DurableRelay) {
		submitRelay(guard, "startup-prompt", kimiMonitorPromptCommand("startup"))
		claimed, err = guard.ClaimPendingCommands(true)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 0 {
		t.Fatal("the startup notification turn holds the queued prompt")
	}

	kimiMonitorAppend(t, fixture.wire, kimiMonitorTurnEnded(1, 1_010))
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	relay.Write(func(guard *DurableRelay) {
		claimed, err = guard.ClaimPendingCommands(true)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].CommandID != "startup-prompt" {
		t.Fatalf("claimed %#v", claimed)
	}
}

// /clear replaces the native session, so the old journal says nothing about
// the work that follows.
func TestAClearedContextFollowsTheNewSessionsJournal(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable := rtMust(openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0"))
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	setVerdictHarness(t, durable, core.HarnessKindKimi)
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	kimiMonitorFinishStartup(t, ctx, monitor, relay)
	inFlight := map[string]core.RelayCommand{}
	relay.Write(func(guard *DurableRelay) {
		submitRelay(guard, "clear-request", core.RelayCommandClearContext{})
		for _, claimed := range rtMust(guard.ClaimPendingCommands(true)) {
			inFlight[claimed.CommandID] = claimed.Command
		}
	})
	const replacement = "018f9dd2-a3b4-7c8d-9000-0000000000ff"
	wire := kimiMonitorAddSession(t, fixture.home, replacement, "")

	for _, event := range []core.RuntimeEvent{
		core.RuntimeEventContextClearing{RequestID: "clear-request"},
		core.RuntimeEventContextCleared{RequestID: "clear-request", NativeSessionID: replacement},
		core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}},
	} {
		rtNoErr(prepareKimiRuntimeEvent(ctx, monitor, relay, &event))
		rtMust(recordRuntimeEvent(relay, inFlight, event))
	}
	kimiMonitorAppend(t, wire, kimiMonitorTaskStarted("bash-new", core.EpochMillis()))
	rtNoErr(monitor.refresh(ctx, relay, true))

	relay.Read(func(guard *DurableRelay) {
		rtEqual(t, rtBackgroundCommandIDs(guard), []string{"kimi:bash-new"})
	})
}

func TestATaskThatStartsAndEndsBeforeSessionOpenArmsTheWindowAfterFlush(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	if _, err := durable.RecordObservation(rtAgentInitialized(nil)); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	var started core.RuntimeEvent = core.RuntimeEventSessionStarted{NativeSessionID: kimiMonitorTestSession}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &started); err != nil {
		t.Fatal(err)
	}

	// The task starts and terminates between two polls, so the task-level
	// snapshot never contains it; only the follower's fresh termination id
	// reports it. It is held until the session-opened event flushes.
	kimiMonitorAppend(t, fixture.wire,
		kimiMonitorTaskStarted("bash-between-scans", 1_000),
		kimiMonitorTaskTerminated("bash-between-scans", 1_010))
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	imminent := func() bool {
		return RelayWriteValue(relay, func(guard *DurableRelay) bool {

			facts := guard.ActivityFacts()
			return core.TurnImminent(&facts, core.EpochMillis())
		})
	}
	if imminent() {
		t.Fatal("a termination observed during setup must not be fed before SessionOpened")
	}

	if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, started); err != nil {
		t.Fatal(err)
	}
	var configured core.RuntimeEvent = core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &configured); err != nil {
		t.Fatal(err)
	}
	var commands int
	relay.Write(func(guard *DurableRelay) {
		commands = len(guard.OperationalState().BackgroundCommands)
	})
	if commands != 0 {
		t.Fatal("no task-level snapshot ever contained the task")
	}
	if !imminent() {
		t.Fatal("the flushed termination arms the notification-turn window")
	}
}

func TestAStartupTerminationAnsweredByItsNotificationTurnArmsNoWindow(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	if _, err := durable.RecordObservation(rtAgentInitialized(nil)); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	var started core.RuntimeEvent = core.RuntimeEventSessionStarted{NativeSessionID: kimiMonitorTestSession}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &started); err != nil {
		t.Fatal(err)
	}
	settledAt := func() *int64 {
		return RelayWriteValue(relay, func(guard *DurableRelay) *int64 {

			return guard.ActivityFacts().TaskSettledAtMs
		})
	}

	// This startup scan contains the task termination and the notification
	// turn that answers it. The flush must reconcile both with the actual
	// task level; otherwise the next normal refresh clears the answered id
	// and arms a stale 60 s window.
	kimiMonitorAppend(t, fixture.wire,
		kimiMonitorTaskStarted("bash-answered", 1_000),
		kimiMonitorTaskTerminated("bash-answered", 1_010),
		kimiMonitorNotificationTurnFor("bash-answered", 1, 1_011),
		kimiMonitorTurnEnded(1, 1_012))
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	if settledAt() != nil {
		t.Fatal("the held scan must not arm a window before the flush")
	}

	if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, started); err != nil {
		t.Fatal(err)
	}
	var configured core.RuntimeEvent = core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &configured); err != nil {
		t.Fatal(err)
	}
	if kimiMonitorHarnessTurnOpen(relay) {
		t.Fatal("the startup notification turn opened and settled in the flush")
	}
	if settledAt() != nil {
		t.Fatal("the notification turn answered its termination in the same flush")
	}

	// The next normal scan clears the per-scan answered ids; it must not
	// resurrect the already answered termination as a new window.
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	var facts core.ActivityFacts
	relay.Write(func(guard *DurableRelay) {
		facts = guard.ActivityFacts()
	})
	if facts.TaskSettledAtMs != nil {
		t.Fatal("an answered termination must not re-arm after the next refresh")
	}
	if core.TurnImminent(&facts, core.EpochMillis()) {
		t.Fatal("no turn is imminent")
	}
}

func TestANotificationAndDeferredTurnDonateNoQuotaToThePrompt(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	if _, err := durable.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	submitRelay(durable, "quota-prompt", kimiMonitorPromptCommand("work"))
	claimed, err := durable.ClaimPendingCommands(true)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %d, %v", len(claimed), err)
	}
	started := durable.OperationalState().ActivePrompt.StartedAtMs
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	if err := monitor.attach(ctx, kimiMonitorTestSession, nil, relay); err != nil {
		t.Fatal(err)
	}
	kimiMonitorFinishStartup(t, ctx, monitor, relay)

	// The first scan that sees native turns carries Kimi's ended
	// notification turn and a deferred normal/user opener, both with a quota
	// failure. Neither is the prompt's own turn: the relay holds them as
	// successors, so no diagnostic may reach the prompt.
	kimiMonitorAppend(t, fixture.wire,
		kimiMonitorNotificationTurn(1, started+1),
		kimiMonitorTurnFailed(1, started+2, "Five-hour usage limit exceeded"),
		kimiMonitorPromptTurn(2, started+3),
		kimiMonitorTurnFailed(2, started+4, "Five-hour usage limit exceeded"))
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	if monitor.promptDiagnostic() != nil {
		t.Fatal("a held successor must not donate a diagnostic to the prompt")
	}

	var event core.RuntimeEvent = core.RuntimeEventPromptFinished{RequestID: "quota-prompt", StopReason: "end_turn"}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &event); err != nil {
		t.Fatal(err)
	}
	finished, ok := event.(core.RuntimeEventPromptFinished)
	if !ok {
		t.Fatal("prepare must keep the prompt event")
	}
	if finished.StopReason != "end_turn" {
		t.Fatalf("stop reason %q", finished.StopReason)
	}
	if finished.Usage != nil {
		t.Fatalf("usage %#v", finished.Usage)
	}
	if finished.Diagnostic != nil {
		t.Fatal("a held successor's quota failure must not become the prompt's")
	}
}

func TestATransientJournalAccessFailureKeepsTheCursorAcrossACompleteTurn(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	kimiMonitorFinishStartup(t, ctx, monitor, relay)

	// A transient resolve failure must not drop the follower and its cursor.
	// A notification turn that opens and ends entirely while access is
	// broken is still live journal history for this worker.
	indexPath := filepath.Join(fixture.home, "session_index.jsonl")
	index, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(indexPath); err != nil {
		t.Fatal(err)
	}
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	if monitor.follower == nil {
		t.Fatal("the last good cursor survives a transient journal access failure")
	}
	kimiMonitorAppend(t, fixture.wire, kimiMonitorNotificationTurn(1, 1_000), kimiMonitorTurnEnded(1, 1_010))
	if err := os.WriteFile(indexPath, index, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}

	if got := kimiMonitorEventCount(t, relay, kimiMonitorIsStarted); got != 1 {
		t.Fatalf("the turn from the access gap opens a harness turn: %d", got)
	}
	settled := kimiMonitorEventCount(t, relay, func(observation core.RelayObservation) bool {
		event, ok := observation.(core.RelayObservationHarnessTurnSettled)
		return ok && event.Autonomous != nil && event.Origin != nil && *event.Origin == "kimi" &&
			!event.PromptInFlight && event.Autonomous.StopReason == "end_turn"
	})
	if settled == 0 {
		t.Fatal("the turn settles as a kimi harness turn")
	}
}

// Kimi answers a prompt before it has written the end of the turn, so a slow
// disk can hold back the record of a task that is still running.
func TestBackgroundWorkIsUnknownUntilTheJournalReachesTheEndOfTheTurn(t *testing.T) {
	for _, opened := range []bool{false, true} {
		fixture := kimiMonitorTestFixture(t, "")
		durable := rtMust(openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0"))
		durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
		durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
		relay := NewRelayCell(durable)
		monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
		ctx := t.Context()
		rtNoErr(monitor.attach(ctx, kimiMonitorTestSession, nil, relay))
		kimiMonitorFinishStartup(t, ctx, monitor, relay)
		relay.Write(func(state *DurableRelay) {
			rtMust(state.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}))
			submitRelay(state, "lagging-prompt", kimiMonitorPromptCommand("start a build"))
			rtMust(state.ClaimPendingCommands(true))
			rtMust(state.RecordSessionUpdate(acpschema.SessionUpdate{
				Kind:     acpschema.SessionUpdateKindToolCall,
				ToolCall: &acpschema.ToolCall{ToolCallID: "7:tool_bash", Title: "Launching background Bash"},
			}))
		})
		now := core.EpochMillis()
		if opened {
			kimiMonitorAppend(t, fixture.wire, kimiMonitorPromptTurn(7, now))
		}
		finished := core.RuntimeEvent(core.RuntimeEventPromptFinished{RequestID: "lagging-prompt", StopReason: "end_turn"})
		rtNoErr(prepareKimiRuntimeEvent(ctx, monitor, relay, &finished))
		relay.Write(func(state *DurableRelay) {
			rtMust(state.RecordCommandCompleted("lagging-prompt", rtPromptOutcome("end_turn")))
		})
		quiet := func() bool {
			rtNoErr(monitor.refresh(ctx, relay, true))
			state := RelayReadValue(relay, func(state *DurableRelay) core.RelayOperationalState { return state.OperationalState() })
			return state.IsQuiet()
		}
		if quiet() {
			t.Fatalf("opened=%t: idle before the end of the turn was read", opened)
		}

		if !opened {
			kimiMonitorAppend(t, fixture.wire, kimiMonitorPromptTurn(7, now))
		}
		kimiMonitorAppend(t, fixture.wire, kimiMonitorTaskStarted("bash-build", now+1), kimiMonitorTurnEnded(7, now+2))
		if quiet() {
			t.Fatalf("opened=%t: idle with a detached task running", opened)
		}
		commands := RelayReadValue(relay, func(state *DurableRelay) []core.BackgroundCommand {
			return state.OperationalState().BackgroundCommands
		})
		if len(commands) != 1 {
			t.Fatalf("opened=%t: background commands = %#v", opened, commands)
		}
		relay.Close()
	}
}

func TestPromptUsageAndFailureStayWithThePromptOwnedTurn(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyKimiTasks)
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyKimiNative)
	if _, err := durable.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	submitRelay(durable, "boundary-prompt", kimiMonitorPromptCommand("work"))
	claimed, err := durable.ClaimPendingCommands(true)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %d, %v", len(claimed), err)
	}
	started := durable.OperationalState().ActivePrompt.StartedAtMs
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	ctx := context.Background()
	if err := monitor.attach(ctx, kimiMonitorTestSession, nil, relay); err != nil {
		t.Fatal(err)
	}
	// Finish the startup handshake so later scans are live.
	kimiMonitorFinishStartup(t, ctx, monitor, relay)

	// An earlier poll already identifies the prompt's own turn as open, so
	// the boundary scan below only carries its final records; the stale open
	// view is not enough to recover either usage or the failure.
	kimiMonitorAppend(t, fixture.wire, kimiMonitorPromptTurn(1, started+1))
	if err := monitor.refresh(ctx, relay, true); err != nil {
		t.Fatal(err)
	}
	if tracked := monitor.promptTurn(); tracked == nil || tracked.ID == nil || *tracked.ID != *KimiNativeTurnNumber(1) {
		t.Fatalf("the prompt's own turn is tracked while it is open: %#v", tracked)
	}
	if monitor.promptDiagnostic() != nil {
		t.Fatal("no failure yet")
	}
	if monitor.promptTracking == nil || monitor.promptTracking.usage != nil {
		t.Fatalf("tracking %#v", monitor.promptTracking)
	}

	// The boundary scan ends the tracked prompt turn and opens (and ends)
	// Kimi's notification successor in the same append. Its different usage
	// and failure must not become the prompt's, and the prompt's own final
	// usage/failure must come from the retained replacement record.
	kimiMonitorAppend(t, fixture.wire,
		kimiMonitorTurnUsage(started+2, 10, 2),
		kimiMonitorTurnFailed(1, started+3, "prompt provider failure"),
		kimiMonitorNotificationTurn(2, started+4),
		kimiMonitorTurnUsage(started+5, 700, 70),
		kimiMonitorTurnFailed(2, started+6, "successor provider failure"))
	var event core.RuntimeEvent = core.RuntimeEventPromptFinished{RequestID: "boundary-prompt", StopReason: "end_turn"}
	if err := prepareKimiRuntimeEvent(ctx, monitor, relay, &event); err != nil {
		t.Fatal(err)
	}
	finished, ok := event.(core.RuntimeEventPromptFinished)
	if !ok {
		t.Fatal("prepare must keep the prompt event")
	}
	if finished.StopReason != "error" {
		t.Fatalf("stop reason %q", finished.StopReason)
	}
	if finished.Usage == nil || finished.Usage.OutputTokens != 2 {
		t.Fatalf("usage %#v", finished.Usage)
	}
	if finished.Diagnostic == nil || finished.Diagnostic.Message != "prompt provider failure" {
		t.Fatalf("diagnostic %#v", finished.Diagnostic)
	}

	if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, event); err != nil {
		t.Fatal(err)
	}
	if got := kimiMonitorEventCount(t, relay, func(observation core.RelayObservation) bool {
		completed, ok := observation.(core.RelayObservationCommandCompleted)
		if !ok {
			return false
		}
		outcome, ok := completed.Outcome.(core.RelayCommandOutcomePrompt)
		return ok && outcome.Usage != nil && outcome.Diagnostic != nil &&
			outcome.Usage.OutputTokens == 2 && outcome.Diagnostic.Message == "prompt provider failure"
	}); got == 0 {
		t.Fatal("the completion carries the prompt's own usage and failure")
	}
}
