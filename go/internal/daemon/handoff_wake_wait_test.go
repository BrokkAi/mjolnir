//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A web action waiting for a wake holds handoff admission, and the wake waits
// for the drain to end before it launches; the wait must give way so the
// handoff can close, and the client must hear the handoff refusal (#2560).
func TestAWebPromptWaitingForAWakeLetsAHandoffClose(t *testing.T) {
	commandID := "web-prompt"
	requireWakeWaitLetsHandoffClose(t, server.ControllerActionPrompt{SessionID: core.LatchRelaySession, Text: "hi", CommandID: &commandID})
}

// Input without a command id is answered the same way, so it is never
// acknowledged and then dropped.
func TestAWebPromptWithoutACommandIDWaitingForAWakeHearsTheHandoffRefusal(t *testing.T) {
	requireWakeWaitLetsHandoffClose(t, server.ControllerActionPrompt{SessionID: core.LatchRelaySession, Text: "hi"})
}

func TestAWebShellCommandWaitingForAWakeLetsAHandoffClose(t *testing.T) {
	commandID := "web-shell"
	requireWakeWaitLetsHandoffClose(t, server.ControllerActionRunShell{SessionID: core.LatchRelaySession, Command: "true", CommandID: &commandID})
}

func TestAWebShellCommandWithoutACommandIDWaitingForAWakeHearsTheHandoffRefusal(t *testing.T) {
	requireWakeWaitLetsHandoffClose(t, server.ControllerActionRunShell{SessionID: core.LatchRelaySession, Command: "true"})
}

// A Restart of a parked session is its wake; the web action must not hold
// admission while it waits for it (#2560).
func TestAWebRestartOfAParkedSessionLetsAHandoffClose(t *testing.T) {
	requireWakeWaitLetsHandoffClose(t, server.ControllerActionRestart{SessionID: core.LatchRelaySession})
}

func requireWakeWaitLetsHandoffClose(t *testing.T, action server.ControllerAction) {
	const mode = "parked-launching"
	if !startupPromptTestStore(t) {
		return
	}
	const id = core.LatchRelaySession
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	dir := fakeUpgradeEngine(t, id, mode)
	path := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, value string) { t.Helper(); must(os.WriteFile(path(name), []byte(value), 0700)) }
	write("source", "worker"+string(core.WorkerBuildStamp()))
	must(os.Symlink(path("source"), path("hel")))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: path("source")}},
	}})
	t.Setenv("MJ_TEST_RELAY", fmt.Sprintf(`%s | {
	IFS= read -r hello
	printf '%%s\n' "$hello" | sed 's/"relay_version":/"worker_build":"%s","relay_version":/'
	cat
}`, controller.LatchRelayProxyCommand(filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")), core.WorkerBuildID()))
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	write("release", "") // Uploads are not what this test orders.
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, core.SessionStateParked, false, func(session *core.SessionRecord, config *core.Config) {
		seedCodexLogin(t, config.Profiles["codex"].Home)
		locator, template := upgradeTestTarget(t, id)
		session.Target = locator
		session.NoProjectMemory = true
		config.Targets["podman"] = template
		session.TargetTemplateID = "podman"
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
	})
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	must(ctl.Config.Save())
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	state := moveTestRuntime(t, ctl, channels.Control)
	defer func() {
		// Nothing the fake engine holds may outlive the test.
		for _, latch := range []string{"unstall", "resume", "continue"} {
			write(latch, "")
		}
		startupTestWaitUntil(t, daemonTestWait, "end", func() bool { return !fencedLifecycleRunning(state, id) })
		if t.Failed() {
			log, _ := os.ReadFile(path("log"))
			t.Logf("%s", log)
		}
	}()
	done := async.NewUnbounded[phoneActionDone]()
	work, err := phoneActionAdmission(action)
	must(err)
	session := id
	// The dispatcher's reply rule: the action's task answers a lifecycle once
	// it is accepted; the control loop answers the rest, now or when the
	// action ends.
	actionID := nextPhoneActionID()
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	var admissionReply *async.OneshotSender[server.ActionOutcome]
	var replies pendingActionReplies
	answersItself := phoneActionAnswersItself(action)
	if answersItself {
		admissionReply = reply
	} else {
		replies.accept(actionID, action, reply, work)
	}
	spawnPhoneAction(ctx, phoneActionSpawn{action: action, actionID: actionID, control: phoneActionControlForAction(action), sessionID: &session, upgradeWork: work, admissionReply: admissionReply, sessions: channels.Control, daemonRuntime: state, done: done})
	for !exists("waking") {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-done.Ready():
			d, _, _ := done.TryRecv()
			t.Fatalf("early action completion: %+v", d.failure)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, pending, err := answer.TryRecv(); !pending || err != nil {
		t.Fatalf("the client was answered before the wake: pending = %v, err = %v", pending, err)
	}
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	closed := g.TryClose()
	if !closed {
		write("resume", "")
		must(g.WaitForResumableWaiterForTest(ctx))
		write("continue", "")
		t.Logf("resumable waiter reached, blockers %+v", g.Blockers())
	} else {
		t.Log("the first handoff attempt closed the gate")
		write("resume", "")
		write("continue", "")
	}
	// As the control loop does, answer the client once the action ends; the
	// reply it owes holds the handoff until it is sent.
	var d phoneActionDone
	finished := false
	finish := func() {
		if finished {
			return
		}
		got, received, _ := done.TryRecv()
		if !received {
			return
		}
		d, finished = got, true
		if !answersItself {
			replies.resolve(actionID, d.failure.outcome(actionReference(actionID)))
		}
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for i := 1; i <= 60 && !closed; i++ {
		<-tick.C
		finish()
		closed = g.TryClose()
		if !closed && i%20 == 0 {
			t.Logf("retry %d blockers %+v", i, g.Blockers())
		}
	}
	if !closed {
		buf := make([]byte, 4<<20)
		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "EnterAfterDraining") || strings.Contains(stack, "runPhoneAction(") {
				t.Log(stack)
			}
		}
		t.Fatalf("handoff blocked after 15s of retries, blockers %+v", g.Blockers())
	}
	if !finished {
		if !answersItself {
			t.Fatal("the gate closed before the control loop answered the client")
		}
		got, ok := done.Recv(ctx)
		if !ok {
			t.Fatal("phone action never finished")
		}
		d = got
	}
	t.Logf("gate closed; action failure=%+v", d.failure)
	if d.failure == nil || d.failure.refusal == nil {
		t.Fatalf("action ended without a refusal: %+v", d.failure)
	}
	if code, _ := d.failure.refusal.Code(); code != core.HandoffRefusalCode {
		t.Fatalf("action refusal is not the handoff refusal: %+v", d.failure.refusal)
	}
	// The detail the dispatcher logs and records names the refusal once (#3023).
	if n := strings.Count(d.failure.detail, d.failure.refusal.Error()); n != 1 {
		t.Fatalf("action failure detail names its refusal %d times, want once: %q", n, d.failure.detail)
	}
	requireHandoffRefusalReply(t, ctx, answer)
	// The wake was refused at launch, so no worker ever took the input.
	startupTestWaitUntil(t, daemonTestWait, "wake end", func() bool { return !fencedLifecycleRunning(state, id) })
	record, err := store.ReadDurableSessionRecord(id)
	must(err)
	if record.State != core.SessionStateParked {
		t.Fatalf("session state = %v after the refused wake, want parked", record.State)
	}
}

// requireHandoffRefusalReply checks that the client was told its request was
// refused for the handoff, so it can send it to the next daemon, and not that
// it was accepted.
func requireHandoffRefusalReply(t *testing.T, ctx context.Context, answer *async.OneshotReceiver[server.ActionOutcome]) {
	t.Helper()
	outcome, err := answer.Recv(ctx)
	parkedMust(t, err)
	refused, ok := outcome.(server.ActionOutcomeRefused)
	if !ok {
		t.Fatalf("reply = %+v, want the handoff refusal", outcome)
	}
	if code, _ := refused.Refusal.Code(); code != core.HandoffRefusalCode {
		t.Fatalf("reply refusal = %+v, want the handoff refusal", refused.Refusal)
	}
}

func runningPhoneSession(t *testing.T, ctx context.Context) *RuntimeState {
	t.Helper()
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	ctl, channels, handle := controller.CloseCutController(t, ctx, core.SessionStateRunning)
	parkedMust(t, os.MkdirAll(filepath.Join(os.Getenv("MJ_DATA_DIR"), "workers", core.LatchRelaySession), 0700))
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	parkedMust(t, ctl.Config.Save())
	// No daemon loop consumes session updates and releases their admission.
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	return moveTestRuntime(t, ctl, channels.Control)
}

func runningPhoneAction(t *testing.T, state *RuntimeState, action server.ControllerAction) phoneActionSpawn {
	t.Helper()
	work, err := phoneActionAdmission(action)
	parkedMust(t, err)
	id := core.LatchRelaySession
	return phoneActionSpawn{
		action: action, actionID: nextPhoneActionID(), control: phoneActionControlForAction(action),
		sessionID: &id, upgradeWork: work, sessions: state.sessionManager, daemonRuntime: state,
		done: async.NewUnbounded[phoneActionDone](),
	}
}

// An accepted Suspend that yields admission for resumable work must not be
// kept from the handoff by the web action that asked for it.
func TestAnAcceptedWebSuspendLetsAHandoffClose(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	reached, resume, remove := hookPair(&suspendAfterAcceptanceTestHook)
	defer remove()
	defer close(resume)
	spawn := runningPhoneAction(t, state, server.ControllerActionSuspend{SessionID: core.LatchRelaySession})
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	spawn.admissionReply = reply
	spawnPhoneAction(ctx, spawn)
	outcome, err := answer.Recv(ctx)
	parkedMust(t, err)
	if !reflect.DeepEqual(outcome, server.AcceptedOutcome()) {
		t.Fatalf("Suspend reply = %+v", outcome)
	}
	waitHook(t, reached, "Suspend acceptance")
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	if g.TryClose() {
		t.Fatal("gate closed before Suspend yielded")
	}
	resume <- struct{}{}
	wait, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	if err := g.WaitForResumableWaiterForTest(wait); err != nil {
		d, ok, _ := spawn.done.TryRecv()
		t.Fatalf("no waiter: %v, done=%v failure=%+v blockers=%v", err, ok, d.failure, g.Blockers())
	}
	for range 12 {
		time.Sleep(250 * time.Millisecond)
		if g.TryClose() {
			if _, ok := spawn.done.Recv(ctx); !ok {
				t.Fatal("Suspend never finished")
			}
			return
		}
	}
	t.Fatalf("handoff blocked: %+v", g.Blockers())
}

// Input that needs no wake is still taken while a handoff drains.
func TestAWebPromptToARunningSessionIsAcceptedDuringADrain(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	hold, err := core.UpgradeActivity("test hold")
	parkedMust(t, err)
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	defer hold.Release()
	if g.TryClose() {
		t.Fatal("gate ignored test hold")
	}
	commandID := "running-prompt"
	spawn := runningPhoneAction(t, state, server.ControllerActionPrompt{SessionID: core.LatchRelaySession, CommandID: &commandID, Text: "hi"})
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	var replies pendingActionReplies
	replies.accept(spawn.actionID, spawn.action, reply, spawn.upgradeWork)
	spawnPhoneAction(ctx, spawn)
	d, ok := spawn.done.Recv(ctx)
	if !ok || d.failure != nil {
		t.Fatalf("prompt completion = %v, failure = %+v", ok, d.failure)
	}
	replies.resolve(d.actionID, server.ActionOutcomeAccepted{ID: d.sessionID})
	outcome, err := answer.Recv(ctx)
	parkedMust(t, err)
	if id := outcome.SessionID(); id == nil || *id != core.LatchRelaySession {
		t.Fatalf("prompt reply = %+v", outcome)
	}
}

// A Restart that a draining handoff refuses before its lifecycle is registered
// is answered with the handoff refusal, never acknowledged first and then
// dropped.
func TestAWebRestartRefusedByADrainIsNotAcknowledged(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	hold, err := core.UpgradeActivity("test hold")
	parkedMust(t, err)
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	defer hold.Release()
	if g.TryClose() {
		t.Fatal("gate ignored test hold")
	}
	action := server.ControllerActionRestart{SessionID: core.LatchRelaySession}
	if !phoneActionAnswersItself(action) {
		t.Fatal("the control loop would acknowledge Restart before it is registered")
	}
	spawn := runningPhoneAction(t, state, action)
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	spawn.admissionReply = reply
	spawnPhoneAction(ctx, spawn)
	requireHandoffRefusalReply(t, ctx, answer)
	if _, ok := spawn.done.Recv(ctx); !ok {
		t.Fatal("Restart never finished")
	}
}

// A web action releases its own admission once it has queued its outcome, but
// the control loop answers the client later. The reply it still owes keeps the
// handoff waiting until it is sent, or until the loop exits and drops it.
func TestAHandoffWaitsUntilAWebActionsReplyIsSent(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	commandID := "reply-hold"
	action := server.ControllerActionPrompt{SessionID: core.LatchRelaySession, CommandID: &commandID, Text: "hi"}
	var replies pendingActionReplies
	defer replies.releaseAll()

	work, err := phoneActionAdmission(action)
	parkedMust(t, err)
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	replies.accept(1, action, reply, work)
	// What spawnPhoneAction does after it queues the action's outcome.
	work.Release()
	if g.TryClose() {
		t.Fatal("the gate closed while the client still waited for its reply")
	}
	if _, pending, err := answer.TryRecv(); !pending || err != nil {
		t.Fatalf("reply sent before the loop answered: pending = %v, err = %v", pending, err)
	}
	id := core.LatchRelaySession
	replies.resolve(1, server.ActionOutcomeAccepted{ID: &id})
	outcome, err := answer.Recv(ctx)
	parkedMust(t, err)
	if got := outcome.SessionID(); got == nil || *got != id {
		t.Fatalf("prompt reply = %+v", outcome)
	}
	if blockers := g.Blockers(); len(blockers) != 0 {
		t.Fatalf("the reply's hold outlived the reply: %+v", blockers)
	}

	// A loop that exits with a reply still owed drops it and its hold.
	work, err = phoneActionAdmission(action)
	parkedMust(t, err)
	reply, answer = async.NewOneshot[server.ActionOutcome]()
	replies.accept(2, action, reply, work)
	work.Release()
	if g.TryClose() {
		t.Fatal("the gate closed while the client still waited for its reply")
	}
	replies.releaseAll()
	if _, err := answer.Recv(ctx); err == nil {
		t.Fatal("a dropped reply was answered")
	}
	if !g.TryClose() {
		t.Fatalf("the handoff could not close after the loop exited: %+v", g.Blockers())
	}
}

func TestSuspendAcceptanceBeforeTargetHandoff(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Suspend acceptance")
	parkedMust(t, err)
	const id = "11111111111111111111111111111111"
	session := controller.ManagedCloneSession(controller.CommittedRepository(t), id)
	session.WorkspaceID = workspace.ID
	session.State = core.SessionStateParked
	session.TargetTemplateID = "local"
	root := filepath.Join(t.TempDir(), id)
	parkedMust(t, os.Mkdir(root, 0700))
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	parkedMust(t, store.SaveSession(&session))
	state := testRuntimeStateLoadingTheStore(t)
	reached, resume, remove := hookPair(&suspendAfterClosingTestHook)
	defer remove()
	defer close(resume)
	started, err := state.startSuspendSession(ctx, id, core.SuspendConsent{})
	parkedMust(t, err)
	waitHook(t, reached, "Closing")
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	if g.TryClose() {
		t.Fatal("gate closed before Suspend yielded")
	}
	resume <- struct{}{}
	parkedMust(t, g.WaitForResumableWaiterForTest(ctx))
	if !g.TryClose() {
		t.Fatalf("handoff blocked: %+v", g.Blockers())
	}
	_, err = waitStartedLifecycleResult(t, started)
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("completion = %v", err)
	}
	saved, err := store.LoadSessionRecord(id)
	parkedMust(t, err)
	if saved.State != core.SessionStateClosing {
		t.Fatalf("state = %v", saved.State)
	}
	if accepted := started.acceptance.Borrow(); accepted == nil || accepted.Err != nil {
		t.Fatalf("Suspend acceptance = %+v", accepted)
	}
}
