package daemon

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// startupUnreadable makes every read of table fail until the returned function
// is called, at the latest when the test ends.
func startupUnreadable(t *testing.T, table string) (repair func()) {
	t.Helper()
	startupRetryExec(t, "ALTER TABLE "+table+" RENAME TO unreadable_"+table)
	repair = sync.OnceFunc(func() { startupRetryExec(t, "ALTER TABLE unreadable_"+table+" RENAME TO "+table) })
	t.Cleanup(repair)
	return repair
}

func startupStorePhase(t *testing.T, commandID string) string {
	t.Helper()
	step, err := store.LoadStartupDelivery(commandID)
	if err != nil || step == nil {
		t.Fatalf("step %s = %+v, %v", commandID, step, err)
	}
	return step.Phase
}

// startupStoreChoice is a setting that a harness offers.
func startupStoreChoice(key string, values ...string) acpschema.SessionConfigOption {
	category := acpschema.SessionConfigOptionCategory(key)
	var choices []acpschema.SessionConfigSelectOption
	for _, value := range values {
		choices = append(choices, acpschema.SessionConfigSelectOption{Value: acpschema.SessionConfigValueId(value), Name: value})
	}
	return acpschema.SessionConfigOption{
		Kind: acpschema.SessionConfigOptionKindSelect, ID: acpschema.SessionConfigId(key), Name: key, Category: &category,
		Select: &acpschema.SessionConfigSelect{CurrentValue: acpschema.SessionConfigValueId(values[0]), Options: choices},
	}
}

func startupStoreQueue(t *testing.T, state *RuntimeState, sessionID, commandID string, step store.StartupStep) {
	t.Helper()
	if err := state.queueStartupStepsWithIDs(t.Context(), sessionID, []struct {
		V0 string
		V1 store.StartupStep
	}{{commandID, step}}, &commandID); err != nil {
		t.Fatal(err)
	}
}

// A real session actor reads the store before each sync and before it submits.
// While those reads fail, no step is refused or uses up its attempts,
// and the worker gets the step once the store can be read again.
func TestAnUnreadableStoreDoesNotRefuseStartupSteps(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	directory := liveTestDirectory(t)
	const id = core.LatchRelaySession
	relayRoot := filepath.Join(directory, "relay", id)
	liveMust(t, os.MkdirAll(relayRoot, 0o777))
	seedLiveSession(t, directory, relayRoot)
	seed, err := worker.DurableRelayOpen(relayRoot, id, "1.0.0")
	liveMust(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{
		startupStoreChoice("model", "model-a", "model-b"), startupStoreChoice("fast-mode", "off", "on"),
	}})
	liveMust(t, err)
	seed.Shutdown()
	record := store.CheckpointTestSession(id)
	target := core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
	record.Target = target
	liveMust(t, store.SaveSession(&record))
	channels, state := serveLiveSession(t, relayRoot, false)
	state.startupRetryBackoff = time.Millisecond
	// Only a session whose worker can be restarted has a restart to read.
	served := controller.LatchRelayTarget(relayRoot, nil, controller.ReleaseSupportSupported, false)
	served.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{SourceTarget: target}
	liveMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{served}))
	handle, err := channels.Control.WaitForSession(t.Context(), id, 10*time.Second)
	liveMust(t, err)

	// tryUnreadable has a daemon deliver a saved step until done, first while
	// the actor syncs but cannot read what a submission needs, so the session is
	// ready, and then also while it cannot sync, so the session is not. done
	// gets how often the delivery failed. Without a ready session the step waits
	// in the queue, so its delivery stops failing.
	tryUnreadable := func(t *testing.T, commandID string, step store.StartupStep, done func(failures int) bool) (repair func()) {
		t.Helper()
		encoded, err := core.SerdeJSON(step)
		liveMust(t, err)
		_, err = store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: commandID, StepJSON: string(encoded), GroupID: &commandID}})
		liveMust(t, err)
		failures := func() int {
			text := logs.String()
			prefix := "session_id=" + id + " command_id=" + commandID
			return strings.Count(text, prefix+" error=") + strings.Count(text, prefix+" attempt=")
		}
		startupTestCancelAndJoin(t, state)
		liveMust(t, handle.SyncNow(t.Context()))
		repairSubmit := startupUnreadable(t, "subagent_sessions")
		liveMust(t, state.restoreStartupDeliveries(t.Context()))
		startupTestWaitUntil(t, time.Minute, commandID+" to be tried", func() bool { return done(failures()) })
		repairSync := startupUnreadable(t, "worker_restart_intents")
		if err := handle.SyncNow(t.Context()); err == nil || !strings.Contains(errorChainText(err), "worker_restart_intents") {
			t.Fatalf("sync = %v, want the failed store read", err)
		}
		if startupStorePhase(t, commandID) != "done" {
			// The attempt that was under way can still fail.
			before := failures()
			time.Sleep(4 * waitForReadySessionPoll)
			if after := failures(); after > before+1 {
				t.Fatalf("the delivery failed %d times without a ready session", after-before)
			}
		}
		return func() { repairSync(); repairSubmit() }
	}
	workerHas := func(commandID string) bool {
		t.Helper()
		snapshot, err := worker.ReadRelaySnapshot(relayRoot)
		liveMust(t, err)
		encoded, err := core.SerdeJSON(snapshot)
		liveMust(t, err)
		return strings.Contains(string(encoded), `"`+commandID+`"`)
	}

	t.Run("optional setting", func(t *testing.T) {
		repair := tryUnreadable(t, "optional-setting", store.StartupStepConfigure{Key: "fast-mode", Value: "on", Optional: true}, func(int) bool {
			return startupStorePhase(t, "optional-setting") == "done"
		})
		defer repair()
		// A daemon that stopped during the submission leaves the setting to the
		// next one, which first asks for the worker's answer to it.
		if text := logs.String(); strings.Contains(text, "was rejected") ||
			!strings.Contains(text, "optional startup configuration was not delivered") && !strings.Contains(text, "optional startup configuration could not be reconciled") {
			t.Fatal("the log does not say that the setting was not delivered")
		}
	})
	for _, step := range []struct {
		name, commandID string
		step            store.StartupStep
		failures        int
	}{
		{"prompt", "grouped-prompt", store.StartupStepApiPrompt{Text: "grouped prompt"}, int(startupStepAttempts) + 1},
		{"required setting", "required-setting", store.StartupStepConfigure{Key: "model", Value: "model-b"}, 1},
	} {
		t.Run(step.name, func(t *testing.T) {
			repair := tryUnreadable(t, step.commandID, step.step, func(failures int) bool {
				return failures >= step.failures || startupStorePhase(t, step.commandID) == "failed"
			})
			if phase := startupStorePhase(t, step.commandID); phase != "delivering" {
				t.Fatalf("phase = %q, want the step still in delivery", phase)
			}
			if workerHas(step.commandID) {
				t.Fatal("the worker was reached")
			}
			repair()
			// The actor can wait up to 30 seconds before it connects again.
			startupTestWaitUntil(t, 2*time.Minute, "the worker to have the step", func() bool { return workerHas(step.commandID) })
			// The stand-in never answers a setting, so only a prompt ends.
			if _, prompt := step.step.(store.StartupStepApiPrompt); prompt {
				startupTestWaitUntil(t, 10*time.Second, "the prompt to finish", func() bool { return startupStorePhase(t, step.commandID) == "done" })
			} else if phase := startupStorePhase(t, step.commandID); phase == "failed" {
				t.Fatal("the delivered step was reported as failed")
			}
		})
	}
	startupTestCancelAndJoin(t, state)
	for _, message := range []string{"relay command submission failed", "explicit relay synchronization failed"} {
		if startupLogLines(logs, "WARN", message) != 0 || startupLogLines(logs, "DEBUG", message) == 0 {
			t.Errorf("the actor did not leave the report %q to the queue", message)
		}
	}
}

// A wake that could not read the store leaves the prompt in the queue and says
// nothing in the conversation. A wake that fails gives the prompt back.
func TestAnUnreadableStoreKeepsAPromptForAParkedSession(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	// Every attempt prepares a whole worker launch, which takes seconds on a busy
	// machine under the race detector. The bound only ends a test that hangs.
	const wakeBound = time.Minute
	logs := startupRetryLogs(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "session-1", core.SessionStateParked)
	// A wake writes to its worker root before it takes the session.
	project := t.TempDir()
	record.ProjectDirectory = &project
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), record.ID)}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state, manager, _ := storeRuntimeWithManager(t, "session-1")
	state.startupRetryBackoff = time.Millisecond
	deliver := func(t *testing.T, commandID string) {
		t.Helper()
		for {
			submit := startupTestRecvSubmit(t, manager, wakeBound, commandID)
			startupTestAccept(submit.Reply, 7)
			if submit.CommandID == commandID {
				return
			}
			if _, isNotice := submit.Command.(core.RelayCommandRecordNotice); !isNotice {
				t.Fatalf("submitted %q, want %q", submit.CommandID, commandID)
			}
		}
	}
	conversationNotices := func(t *testing.T) int {
		t.Helper()
		notices, err := store.LoadSessionNotices(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(notices)
	}

	// The wake reads the first table before it starts anything, the second while
	// it prepares the worker, and the third while it takes the session.
	for _, table := range []string{"worker_restart_intents", "session_memory_keys", "session_restart_intents"} {
		t.Run("unreadable "+table, func(t *testing.T) {
			if err := store.SaveLifecycleSession(&record); err != nil {
				t.Fatal(err)
			}
			if err := state.ReloadController(t.Context()); err != nil {
				t.Fatal(err)
			}
			repair := startupUnreadable(t, table)
			request := queuedPromptAction("kept-" + table)
			if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request); err != nil {
				t.Fatal(err)
			}
			startupTestWaitUntil(t, wakeBound, "the wake to be tried past the step's attempts", func() bool {
				return startupLogLines(logs, "DEBUG", "command_id="+request.CommandID+" ") > int(startupStepAttempts)
			})
			if phase := startupStorePhase(t, request.CommandID); phase != "pending" {
				t.Errorf("phase = %q, want pending", phase)
			}
			if draft := sessionDraftInput(t, state); draft != "" {
				t.Errorf("the prompt was returned to the draft: %q", draft)
			}
			if count := conversationNotices(t); count != 0 {
				t.Errorf("the conversation has %d notices about the failed reads", count)
			}
			if startupLogLines(logs, "ERROR", "lifecycle operation failed") != 0 || startupLogLines(logs, "WARN", "session wake") != 0 {
				t.Error("a wake that the queue tries again was reported by the wake as well")
			}
			// Another daemon finds the session started, so the prompt can go on.
			startupTestCancelAndJoin(t, state)
			startupTestWaitUntil(t, wakeBound, "the last wake to end", func() bool {
				return withOwner(state, func(owner *runtimeStateOwner) bool {
					active := owner.lifecycle[record.ID]
					return active == nil || !active.isRunning()
				})
			})
			running := record
			running.State = core.SessionStateRunning
			if err := store.SaveLifecycleSession(&running); err != nil {
				t.Fatal(err)
			}
			repair()
			startupTestPublish(t, manager, record.ID, readyStartupView())
			if err := state.ReloadController(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := state.restoreStartupDeliveries(t.Context()); err != nil {
				t.Fatal(err)
			}
			deliver(t, request.CommandID)
			startupTestWaitUntil(t, wakeBound, "the queue to finish", func() bool { return len(startupTestDeliveries(t)) == 0 })
		})
	}
	t.Run("failed wake", func(t *testing.T) {
		if err := store.SaveLifecycleSession(&record); err != nil {
			t.Fatal(err)
		}
		if err := state.ReloadController(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The start fails: the configuration has no profile for the session.
		if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			delete(config.Profiles, "codex")
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
		request := queuedPromptAction("returned")
		if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request); err != nil {
			t.Fatal(err)
		}
		startupTestWaitUntil(t, wakeBound, "the prompt to be returned", func() bool {
			_, refused := startupTestOutcomes(t, record.ID, request.CommandID)[request.CommandID].(wiretypes.StartupPromptOutcomeRefused)
			return refused
		})
		if count := conversationNotices(t); count == 0 {
			t.Error("the conversation does not say that the session could not be started")
		}
	})
}

// Daemon shutdown interrupts the wake that a startup queue waits on. A queue
// started outside any request, as a child's first delivery, an API follow-up
// or a peer message is, must not take that interruption for a failed start: a
// person's prompt stays queued for the next daemon rather than going back to
// the draft, an API follow-up is neither failed nor reported as paused, and
// nothing is logged above INFO.
func TestShutdownKeepsStartupWorkWhoseWakeItInterrupts(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	const prompted, followedUp = "session-1", "session-2"
	for _, id := range []string{prompted, followedUp} {
		// The held session gate keeps each wake from preparing its worker, so
		// nothing ever reaches this host.
		record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateParked)
		record.Target = core.TargetLocatorSshBare{Host: "unreached.example", Workspace: "/work/" + id}
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	state, _, _ := storeRuntimeWithManager(t, prompted, followedUp)
	// Another operation holds each session, so the queue's wake waits before
	// it prepares the worker until shutdown interrupts it.
	for _, id := range []string{prompted, followedUp} {
		hold, refusal := state.sessionGate().TryEnterForeground(id, "test hold", core.LifecycleOriginPerson)
		if refusal != nil {
			t.Fatalf("hold %s: %v", id, refusal)
		}
		defer hold.Release()
	}
	request := queuedPromptAction("kept across shutdown")
	if err := state.TerminalQueueStartupPrompt(t.Context(), prompted, request); err != nil {
		t.Fatal(err)
	}
	const group = "followup-group"
	if err := state.queueStartupStepsWithIDs(t.Context(), followedUp, []struct {
		V0 string
		V1 store.StartupStep
	}{{group, store.StartupStepApiPrompt{Text: "follow up"}}}, new(group)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{prompted, followedUp} {
		startupTestWaitUntil(t, time.Minute, "the wake of "+id, func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				active := owner.lifecycle[id]
				return active != nil && active.kind == lifecycleKindUnpark && active.isRunning()
			})
		})
	}
	// The order of the daemon's shutdown epilogue.
	state.stopStartupQueues()
	if err := state.cancelAndWaitLifecycles(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Let each queue act on its interrupted wake before the join: it either
	// ends or reports a failure it will try again.
	for _, id := range []string{prompted, followedUp} {
		startupTestWaitUntil(t, time.Minute, "the queue of "+id+" to act on the interrupted wake", func() bool {
			queues := state.startupPrompts.Lock()
			_, running := queues.running[id]
			state.startupPrompts.Unlock()
			return !running || startupLogLines(logs, "WARN", "session_id="+id+" ") > 0
		})
	}
	startupTestCancelAndJoin(t, state)
	// A prompt that arrives after the stop is saved for the next daemon, and
	// no queue starts for it.
	late := queuedPromptAction("after the stop")
	if err := state.TerminalQueueStartupPrompt(t.Context(), prompted, late); err != nil {
		t.Fatal(err)
	}
	queues := state.startupPrompts.Lock()
	if len(queues.running) != 0 {
		t.Errorf("queues started after the stop: %v", slices.Collect(maps.Keys(queues.running)))
	}
	state.startupPrompts.Unlock()
	for _, commandID := range []string{request.CommandID, group, late.CommandID} {
		if phase := startupStorePhase(t, commandID); phase != "pending" {
			t.Errorf("phase of %s = %q, want pending", commandID, phase)
		}
	}
	if outcome := startupTestOutcomes(t, prompted, request.CommandID)[request.CommandID]; outcome != nil {
		t.Errorf("outcome = %#v, want none", outcome)
	}
	if saved, err := store.LoadSessionRecord(prompted); err != nil || saved == nil || saved.DraftInput != "" {
		t.Errorf("the prompt was returned to the draft: %v", err)
	}
	for _, id := range []string{prompted, followedUp} {
		if notices, err := store.LoadSessionNotices(id); err != nil || len(notices) != 0 {
			t.Errorf("conversation notices of %s = %v, %v; want none", id, notices, err)
		}
	}
	notices := state.notices.Lock()
	for _, notice := range *notices {
		t.Errorf("notice for %s: %s", notice.notice.SessionID, notice.notice.Text)
	}
	state.notices.Unlock()
	if lines := startupLogLines(logs, "WARN", "") + startupLogLines(logs, "ERROR", ""); lines != 0 {
		t.Errorf("%d WARN or ERROR lines", lines)
	}
}

// A handoff that drains the upgrade gate refuses the wake a startup queue
// waits on while this daemon still serves. That is no failed delivery: the
// prompt stays queued without a notice, a warning or a used attempt, and this
// daemon delivers it once the drain lapses because the handoff gave up.
func TestAWaitingHandoffDoesNotUseUpAStartupStep(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	const id = "session-1"
	// The held session gate keeps the wake from preparing its worker, so
	// nothing ever reaches this host.
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateParked)
	record.Target = core.TargetLocatorSshBare{Host: "unreached.example", Workspace: "/work/" + id}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state, manager, _ := storeRuntimeWithManager(t, id)
	state.startupRetryBackoff = time.Millisecond
	hold, refusal := state.sessionGate().TryEnterForeground(id, "test hold", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("hold: %v", refusal)
	}
	release := sync.OnceFunc(hold.Release)
	defer release()
	request := queuedPromptAction("kept through a handoff")
	if err := state.TerminalQueueStartupPrompt(t.Context(), id, request); err != nil {
		t.Fatal(err)
	}
	waking := func(want bool) func() bool {
		return func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				active := owner.lifecycle[id]
				return (active != nil && active.kind == lifecycleKindUnpark && active.isRunning()) == want
			})
		}
	}
	waits := func() int {
		return startupLogLines(logs, "DEBUG", "startup delivery waits for a daemon upgrade handoff")
	}
	gate := core.UpgradeGate()
	t.Cleanup(gate.ExpireDrainForTest)
	// More handoffs come and give up than the step has attempts.
	for handoff := range startupStepAttempts + 1 {
		if handoff > 0 {
			// The refused wake ends first, so the wake the queue starts next is new.
			startupTestWaitUntil(t, time.Minute, "the refused wake to end", waking(false))
			gate.ExpireDrainForTest()
		}
		// A step given up starts no more wakes.
		startupTestWaitUntil(t, time.Minute, "a wake", func() bool {
			return waking(true)() || startupTestOutcomes(t, id, request.CommandID)[request.CommandID] != nil
		})
		if startupTestOutcomes(t, id, request.CommandID)[request.CommandID] != nil {
			break
		}
		before := waits()
		gate.BeginDraining()
		startupTestWaitUntil(t, time.Minute, "the queue to act on the refused wake", func() bool {
			return waits() > before || startupLogLines(logs, "WARN", "session_id="+id+" ") > 0
		})
		if startupLogLines(logs, "WARN", "") > 0 {
			break
		}
	}
	if lines := startupLogLines(logs, "WARN", "") + startupLogLines(logs, "ERROR", ""); lines != 0 {
		t.Errorf("%d WARN or ERROR lines", lines)
	}
	notices := state.notices.Lock()
	for _, notice := range *notices {
		t.Errorf("notice for %s: %s", notice.notice.SessionID, notice.notice.Text)
	}
	state.notices.Unlock()
	if phase := startupStorePhase(t, request.CommandID); phase != "pending" {
		t.Errorf("phase = %q, want pending", phase)
	}
	if outcome := startupTestOutcomes(t, id, request.CommandID)[request.CommandID]; outcome != nil {
		t.Errorf("outcome = %#v, want none", outcome)
	}
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Errorf("the prompt was returned to the draft: %q", draft)
	}

	// The session starts by other means while the last handoff gives up: the
	// same queue delivers the prompt.
	startupTestWaitUntil(t, time.Minute, "the refused wake to end", waking(false))
	running := record
	running.State = core.SessionStateRunning
	if err := store.SaveLifecycleSession(&running); err != nil {
		t.Fatal(err)
	}
	if err := state.ReloadController(t.Context()); err != nil {
		t.Fatal(err)
	}
	startupTestPublish(t, manager, id, readyStartupView())
	release()
	gate.ExpireDrainForTest()
	if submit := startupTestRecvSubmit(t, manager, time.Minute, request.CommandID); submit.CommandID != request.CommandID {
		t.Fatalf("submitted %q, want %q", submit.CommandID, request.CommandID)
	} else {
		startupTestAccept(submit.Reply, 7)
	}
	startupTestWaitUntil(t, time.Minute, "the queue to finish", func() bool { return len(startupTestDeliveries(t)) == 0 })
}

// A daemon that stops while it submits an optional setting has no answer, so
// the next daemon still delivers the setting.
func TestAStoppingDaemonDoesNotFinishAnOptionalSetting(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	view := readyStartupView()
	operational := *view.Snapshot.Operational.Get()
	operational.ConfigOptions = []acpschema.SessionConfigOption{startupStoreChoice("fast-mode", "off", "on")}
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	startupTestPublish(t, manager, "session-1", view)
	const commandID = "optional-setting"
	startupStoreQueue(t, state, "session-1", commandID, store.StartupStepConfigure{Key: "fast-mode", Value: "on", Optional: true})
	if submit := startupTestRecvSubmit(t, manager, 10*time.Second, commandID); submit.CommandID != commandID {
		t.Fatalf("submitted %q, want %q", submit.CommandID, commandID)
	}
	startupTestCancelAndJoin(t, state)
	if phase := startupStorePhase(t, commandID); phase != "delivering" {
		t.Fatalf("phase = %q, want delivering", phase)
	}
}

// startupStoreOutageViews are the views of a session whose actor cannot use the
// store: one that never attached, and one that keeps its last snapshot.
func startupStoreOutageViews() (detached, attached client.ManagedSessionView) {
	detached = client.ManagedSessionView{Error: &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}}
	attached = readyStartupView()
	attached.Connected, attached.ConnectionGeneration, attached.Error = false, 0, detached.Error
	return detached, attached
}

// A session whose actor cannot use the store never becomes ready. A setting
// waits with the delivery gate held, so the outage ends that wait. Nothing may
// be decided on the snapshot that an attached actor keeps.
func TestAStoreOutageEndsTheWaitToConfigureASession(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	detached, attached := startupStoreOutageViews()

	configuration := func(t *testing.T, outage client.ManagedSessionView, optional bool) {
		t.Helper()
		startupTestPublish(t, manager, "session-1", client.ManagedSessionView{})
		handle, err := manager.control.Session(t.Context(), "session-1")
		liveMust(t, err)
		sessionClient := handle.Client()
		ended := make(chan error, 1)
		go func() {
			_, _, err := configureStartup(t.Context(), &sessionClient, "setting", "model", "model-a", optional, false)
			ended <- err
		}()
		// The wait begins before the outage or during it.
		startupTestPublish(t, manager, "session-1", outage)
		select {
		case err := <-ended:
			if !store.IsLocalFailure(err) {
				t.Fatalf("configuration = %v, want a failure of the daemon's own store", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the configuration still waits for the session")
		}
	}
	t.Run("configuration while detached", func(t *testing.T) { configuration(t, detached, false) })
	// The kept snapshot does not offer the setting.
	t.Run("required configuration", func(t *testing.T) { configuration(t, attached, false) })
	t.Run("optional configuration", func(t *testing.T) { configuration(t, attached, true) })
	// The worker took the setting, and the outage hides its answer.
	t.Run("submitted configuration", func(t *testing.T) {
		live := readyStartupView()
		operational := *live.Snapshot.Operational.Get()
		operational.ConfigOptions = []acpschema.SessionConfigOption{startupStoreChoice("model", "model-b", "model-a")}
		live.Snapshot.Operational = core.NewSharedSnapshot(operational)
		startupTestPublish(t, manager, "session-1", live)
		handle, err := manager.control.Session(t.Context(), "session-1")
		liveMust(t, err)
		sessionClient := handle.Client()
		ended := make(chan error, 1)
		go func() {
			_, _, err := configureStartup(t.Context(), &sessionClient, "submitted", "model", "model-a", false, false)
			ended <- err
		}()
		startupTestAccept(startupTestRecvSubmit(t, manager, 30*time.Second, "the setting").Reply, 7)
		startupTestPublish(t, manager, "session-1", attached)
		select {
		case err := <-ended:
			if !store.IsLocalFailure(err) {
				t.Fatalf("configuration = %v, want a failure of the daemon's own store", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the configuration still waits for the worker's answer")
		}
	})
	// The queue words the outage once, around the store's own failure.
	t.Run("queued configuration", func(t *testing.T) {
		state.startupRetryBackoff = time.Millisecond
		live := readyStartupView()
		operational := *live.Snapshot.Operational.Get()
		operational.ConfigOptions = []acpschema.SessionConfigOption{startupStoreChoice("model", "model-b", "model-a")}
		live.Snapshot.Operational = core.NewSharedSnapshot(operational)
		startupTestPublish(t, manager, "session-1", live)
		startupStoreQueue(t, state, "session-1", "queued", store.StartupStepConfigure{Key: "model", Value: "model-a"})
		startupTestAccept(startupTestRecvSubmit(t, manager, 30*time.Second, "the queued setting").Reply, 8)
		startupTestPublish(t, manager, "session-1", attached)
		const tail = "failed: disk I/O error. Startup work remains saved for this session and continues when the database works again."
		reported := func(text string) bool { return strings.Contains(text, "continues when the database works again") }
		startupTestWaitUntil(t, 30*time.Second, "the queue to report the outage", func() bool {
			return slices.ContainsFunc(noticeTexts(state), reported)
		})
		for _, text := range noticeTexts(state) {
			if reported(text) && (!strings.HasPrefix(text, "Mjolnir cannot use its database: startup configuration model=model-a ") || !strings.HasSuffix(text, tail) || strings.Count(text, "Mjolnir cannot use its database") != 1) {
				t.Fatalf("notice = %q", text)
			}
		}
		startupTestCancelAndJoin(t, state)
	})
}

// A saved step waits out a store outage in the queue. The session's actor
// reports the outage, so the queue says nothing about it.
func TestAStartupStepWaitsOutAStoreOutage(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	const commandID = "kept-prompt"
	_, outage := startupStoreOutageViews()
	startupTestPublish(t, manager, "session-1", outage)
	startupStoreQueue(t, state, "session-1", commandID, store.StartupStepApiPrompt{Text: "kept prompt"})
	if !manager.noRequestWithin(4 * waitForReadySessionPoll) {
		t.Fatal("the step reached a session that is not ready")
	}
	if phase := startupStorePhase(t, commandID); phase != "pending" {
		t.Fatalf("phase = %q, want pending", phase)
	}
	if text := logs.String(); strings.Contains(text, "command_id="+commandID+" ") {
		t.Fatalf("the queue reported the step:\n%s", text)
	}
	startupTestPublish(t, manager, "session-1", readyStartupView())
	submit := startupTestRecvSubmit(t, manager, 30*time.Second, commandID)
	if submit.CommandID != commandID {
		t.Fatalf("submitted %q, want %q", submit.CommandID, commandID)
	}
	startupTestAccept(submit.Reply, 7)
	startupTestWaitUntil(t, 30*time.Second, "the prompt to finish", func() bool { return startupStorePhase(t, commandID) == "done" })
}

// A store outage uses none of the time that a session has to become ready: it
// has all of it after the outage, and no more than that.
func TestAStoreOutageRestartsTheReadinessDeadline(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		installIsolatedWriter(t)
		session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateProvisioning)
		liveMust(t, store.SaveSession(&session))
		state, _, _ := bubbleStoreRuntime(t)
		manager := newTestRemoteManager(t, session.ID)
		state.sessionManager = manager.control
		_, outage := startupStoreOutageViews()
		startupTestPublish(t, manager, session.ID, outage)
		ended := make(chan error, 1)
		go func() {
			_, _, err := state.waitForReadySession(t.Context(), session.ID, "step", nil)
			ended <- err
		}()
		waits := func(during string, d time.Duration) {
			t.Helper()
			select {
			case err := <-ended:
				t.Fatalf("the wait ended during %s: %v", during, err)
			case <-time.After(d):
			}
		}
		waits("the outage", 45*time.Minute)
		// The store can be read again, but the worker is not reached.
		startupTestPublish(t, manager, session.ID, client.ManagedSessionView{})
		waits("the reconnect", 29*time.Minute)
		time.Sleep(2 * time.Minute)
		select {
		case err := <-ended:
			if err == nil || !strings.Contains(err.Error(), "was not ready for its hand-off") {
				t.Fatalf("the wait ended with %v", err)
			}
		default:
			t.Fatal("the wait has no end without an outage")
		}
	})
}

// A worker that failed to start is the wake's failure even when the store
// cannot save it. The wake is reported once and the queued prompt goes back to
// the person; the session stays Running with its boot for the actor, and no
// store error is saved as the session's error.
func TestAKnownWakeFailureIsReportedWhenTheStoreCannotSaveIt(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	// Every attempt prepares a whole worker launch, which takes seconds on a busy
	// machine under the race detector. The bound only ends a test that hangs.
	const wakeBound = time.Minute
	logs := startupRetryLogs(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "session-1", core.SessionStateParked)
	// A wake writes to its worker root before it takes the session.
	project := t.TempDir()
	record.ProjectDirectory = &project
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), record.ID)}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state, _, _ := storeRuntimeWithManager(t, record.ID)
	// Only settlement deletes the boot intent. SQLite reports an execution
	// error here, leaving both the saved start and its intent intact.
	startupRetryExec(t, `CREATE TRIGGER fail_settlement BEFORE DELETE ON worker_restart_intents
BEGIN SELECT abs(-9223372036854775808); END`)
	request := queuedPromptAction("returned after acceptance")
	if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request); err != nil {
		t.Fatal(err)
	}
	startupTestWaitUntil(t, wakeBound, "the prompt to be returned", func() bool {
		_, refused := startupTestOutcomes(t, record.ID, request.CommandID)[request.CommandID].(wiretypes.StartupPromptOutcomeRefused)
		return refused || startupLogLines(logs, "WARN", "startup delivery cannot use the store") != 0
	})
	startupTestCancelAndJoin(t, state)
	if _, refused := startupTestOutcomes(t, record.ID, request.CommandID)[request.CommandID].(wiretypes.StartupPromptOutcomeRefused); !refused {
		t.Error("the prompt stayed queued for a wake whose worker failed")
	}
	intent, err := store.LoadWorkerRestart(record.ID)
	if err != nil || intent == nil {
		t.Fatalf("expected the saved boot intent, got %+v, %v", intent, err)
	}
	saved, err := store.ReadDurableSessionRecord(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.LastError != nil {
		t.Errorf("last_error = %q", *saved.LastError)
	}
	if count := startupLogLines(logs, "ERROR", "lifecycle operation failed"); count != 1 {
		t.Errorf("the wake's failure was logged %d times, want once", count)
	}
	notices, err := store.LoadSessionNotices(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	// One notice says that the wake failed, the other that the prompt was
	// given back.
	wake, returned := 0, 0
	for _, notice := range notices {
		switch {
		case strings.Contains(notice.Text, "Reference lifecycle-"):
			wake++
		case strings.Contains(notice.Text, "queued prompt was refused"):
			returned++
		default:
			t.Errorf("unexpected notice %q", notice.Text)
		}
	}
	if wake != 1 || returned != 1 {
		t.Errorf("got %d notices of the failed wake and %d of the returned prompt, want 1 each", wake, returned)
	}
}
