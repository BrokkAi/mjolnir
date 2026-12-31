//go:build !windows

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// liveRepairExecutor records, per pass, the commands the lifecycle runs under
// its worker permit and the notices it shows. Commands that run between
// passes (the preparation) are recorded apart.
type liveRepairExecutor struct {
	*idleRecoveryExecutor
	mutex    sync.Mutex
	admitted bool
	passes   [][]string
	notices  [][]string
	between  []string
	// afterLaunch runs once a launch is published, as the restarted worker
	// would no longer report the failure.
	afterLaunch func()
	// failStop makes the stop under the worker permit exit non-zero.
	failStop        bool
	loseAddResponse bool
	// stops are the stop commands run under the permit, as one line each.
	stops []string
	// The directory tests model a retained boot until stopped and fail the
	// replacement start after its launch settings have been published.
	beforeRestore func()
	// allowStart lets the replacement start succeed under beforeRestore.
	allowStart bool
	// workerDead makes every liveness probe report no live boot, as after a
	// stop that kept the target.
	workerDead bool
	// failures maps a command purpose to the error returned instead of
	// running the command.
	failures map[string]error
	// interrupted is what ShutdownInterrupted reports.
	interrupted atomic.Bool
}

func (e *liveRepairExecutor) beginPass() {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.admitted = true
	e.passes = append(e.passes, nil)
	e.notices = append(e.notices, nil)
}

func (e *liveRepairExecutor) endPass() {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	e.admitted = false
}

func (e *liveRepairExecutor) record(purpose string) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if e.admitted {
		e.passes[len(e.passes)-1] = append(e.passes[len(e.passes)-1], purpose)
	} else {
		e.between = append(e.between, purpose)
	}
}

func (e *liveRepairExecutor) ShutdownInterrupted() bool { return e.interrupted.Load() }

func (e *liveRepairExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	out, err := e.idleRecoveryExecutor.ExecuteWithoutDeadline(command)
	if e.loseAddResponse && command.Program == "git" && slices.Contains(command.Args, "--intent-to-add") && err == nil && out.Status == 0 {
		return core.CommandOutput{}, errors.New("lost add response")
	}
	return out, err
}

func (e *liveRepairExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.record(command.Purpose)
	if err := e.failures[command.Purpose]; err != nil {
		return core.CommandOutput{}, err
	}
	if e.workerDead && command.Purpose == "probe Mjolnir worker daemon liveness" {
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	}
	if e.beforeRestore != nil {
		switch command.Purpose {
		case "start detached Mjolnir worker":
			if !e.allowStart {
				return core.CommandOutput{}, errors.New("injected replacement start failure")
			}
		case relayRestorePurpose:
			e.beforeRestore()
		case "probe Mjolnir worker daemon liveness":
			e.mutex.Lock()
			stopped := len(e.stops) > 0 && !e.failStop
			e.mutex.Unlock()
			if stopped {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
		case "probe worker state":
			return core.CommandOutput{Stdout: []byte(`{"startup":{"launch_id":"old-boot","step":"ready","steps":[]},"exit":null,"pids":[1]}`)}, nil
		}
	}
	if command.Purpose == stopPurpose {
		e.mutex.Lock()
		e.stops = append(e.stops, command.Program+" "+strings.Join(command.Args, " "))
		fail := e.failStop
		e.mutex.Unlock()
		if fail {
			return core.CommandOutput{Status: 1, Stderr: []byte("stop refused")}, nil
		}
	}
	return e.idleRecoveryExecutor.Execute(command)
}

func (e *liveRepairExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	e.record(command.Purpose)
	output, err := e.idleRecoveryExecutor.ExecuteWithStdin(command, input)
	if err == nil && slices.Contains(command.Args, "publish-launch") && e.afterLaunch != nil {
		e.afterLaunch()
	}
	return output, err
}

func (e *liveRepairExecutor) NotifyNotice(notice l10n.Message) {
	e.mutex.Lock()
	if e.admitted {
		e.notices[len(e.notices)-1] = append(e.notices[len(e.notices)-1], notice.English())
		e.passes[len(e.passes)-1] = append(e.passes[len(e.passes)-1], noticeMarker+notice.English())
	}
	e.mutex.Unlock()
	e.idleRecoveryExecutor.NotifyNotice(notice)
}

const stopPurpose = "stop Mjolnir worker daemon"

// A notice shown during a pass is listed among its purposes, in order.
const noticeMarker = "notice: "

// The purposes that put a worker binary or a managed harness on the target.
// Under the worker permit they hold up every other operation on the session
// for as long as the upload takes.
var workerUploadPurposes = []string{
	"stage replacement Mjolnir worker",
	"replace installed Mjolnir worker",
	"link shared Mjolnir worker into session",
	"prepare exact managed harness",
	"prepare exact managed harness before worker startup",
}

func uploadsIn(purposes []string) []string {
	var found []string
	for _, purpose := range purposes {
		if slices.Contains(workerUploadPurposes, purpose) {
			found = append(found, purpose)
		}
	}
	return found
}

type liveWorkerKind int

const (
	liveHealthy liveWorkerKind = iota
	liveCheckpointOnly
	liveHarnessFailed
)

// liveRepairFixture is a session in Error whose retained worker is alive.
type liveRepairFixture struct {
	c           *Controller
	fixture     InPlaceFixture
	inner       *idleRecoveryExecutor
	executor    *liveRepairExecutor
	before      *core.SessionRecord
	options     store.SessionResumeOptions
	relayRoot   string
	preparation string
	holds       AccountHolds
	// pin is the private executable of the replacement the restart prepared.
	pin string
	// beforeReplay runs after the preparation, before the replayed pass.
	beforeReplay func()
	passContext  context.Context
}

func newLiveRepairFixture(t *testing.T, kind liveWorkerKind) *liveRepairFixture {
	t.Helper()
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	t.Cleanup(fixture.Drop)
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	tbSeedSessionError(t, &fixture, ctlStr("worker is unusable"))
	requireNoError(t, os.Symlink(relayRoot, filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")))
	// The restarted worker serves the latch relay.
	installLatchRestartWorker(t)
	f := &liveRepairFixture{fixture: fixture, relayRoot: relayRoot, preparation: filepath.Join(relayRoot, "preparation.json")}
	recorder := newRestartCheckpointExecutor()
	recorder.executeWithStdin = core.ProcessExecutor{}.ExecuteWithStdin
	f.inner = &idleRecoveryExecutor{fenceFixtureExecutor: newFenceFixtureExecutor(t, recorder)}
	f.inner.publishFiles = true
	f.executor = &liveRepairExecutor{idleRecoveryExecutor: f.inner}
	switch kind {
	case liveHealthy:
	case liveCheckpointOnly:
		// The fixture's executor drops this variable once a launch publishes
		// the harness.
		t.Setenv(core.LatchCheckpointOnly, "1")
	case liveHarnessFailed:
		failed, err := core.SerdeJSON(core.HarnessPreparationFailed{Step: "prepare", Error: "broken harness", AtMs: 1})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(f.preparation, failed, 0o666))
		f.executor.afterLaunch = func() { requireNoError(t, os.Remove(f.preparation)) }
	}
	f.c = &f.fixture.Controller
	f.before = tbLoadSession(t)
	f.options = store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: "resume-operation", Origin: store.SessionResumeOriginOrdinary}}
	return f
}

// pass is one run of Resume under the worker permit, as the lifecycle makes
// it.
func (f *liveRepairFixture) pass(t *testing.T, prep LifecycleWorker) error {
	f.executor.beginPass()
	defer f.executor.endPass()
	ctx := t.Context()
	if f.passContext != nil {
		ctx = f.passContext
	}
	return store.WorkerTestScopeAsync(ctx, core.LatchRelaySession, func(ctx context.Context) error {
		_, err := f.c.ResumeSessionWithConfirmedLoss(ctx, core.LatchRelaySession, f.before.LastProfile, f.before.TargetTemplateID, f.options, nil, nil, f.executor, func() {}, nil, prep, f.holds)
		return err
	})
}

// run drives Resume the way the daemon's lifecycle does: a first pass, the
// preparation it asks for outside the permit, and a replay of the same
// durable intent. It returns the number of passes.
func (f *liveRepairFixture) run(t *testing.T) (int, error) {
	t.Helper()
	// The daemon passes both requests: one for a worker that is not running,
	// and one for the replacement of a live worker.
	resumeRequest := errors.New("prepare the resume worker")
	replacementRequest := errors.New("prepare the replacement worker")
	err := f.pass(t, LifecycleWorker{Request: resumeRequest, CheckoutRequest: replacementRequest})
	if !errors.Is(err, replacementRequest) {
		return 1, err
	}
	// The yield is not a failure: nothing is recorded and nothing has run
	// against the live worker.
	if now := tbLoadSession(t); now.State != f.before.State || !optionalStringsEqual(now.LastError, f.before.LastError) {
		t.Errorf("the yield changed the session: %v %q, was %v %q", now.State, optionalString(now.LastError), f.before.State, optionalString(f.before.LastError))
	}
	if intent, err := store.LoadWorkerRestart(core.LatchRelaySession); err != nil || intent != nil {
		t.Errorf("the yield recorded a worker restart: %+v, %v", intent, err)
	}
	f.executor.mutex.Lock()
	yielded, notices := slices.Clone(f.executor.passes[0]), slices.Clone(f.executor.notices[0])
	f.executor.mutex.Unlock()
	for _, purpose := range yielded {
		if strings.HasPrefix(purpose, "stop ") || strings.HasPrefix(purpose, "start ") || strings.Contains(purpose, "install") {
			t.Errorf("the yielded pass ran %q against the live worker", purpose)
		}
	}
	for _, notice := range notices {
		if strings.Contains(notice, "Restarting") {
			t.Errorf("the yielded pass announced a restart: %q", notice)
		}
	}
	p := f.c.PrepareRestartWorker(t.Context(), core.LatchRelaySession, f.executor)
	defer p.Close()
	requireNoError(t, p.Err)
	pin, err := p.Candidate.Executable()
	requireNoError(t, err)
	f.pin = pin
	if f.beforeReplay != nil {
		f.beforeReplay()
	}
	return 2, f.pass(t, LifecycleWorker{Prepared: p, CheckoutRequest: replacementRequest})
}

// A live worker that can only serve checkpoints must be restarted with its
// harness. The worker and harness it restarts on are prepared between the
// passes, not while the lifecycle holds the worker permit.
func TestResumeOfALiveCheckpointOnlyWorkerPreparesItsReplacementBeforeTheWorkerPermit(t *testing.T) {
	checkResumeOfABrokenLiveWorker(t, liveCheckpointOnly)
}

// The same holds when the live worker reports that its harness preparation
// failed.
func TestResumeOfALiveWorkerWhoseHarnessFailedPreparesItsReplacementBeforeTheWorkerPermit(t *testing.T) {
	checkResumeOfABrokenLiveWorker(t, liveHarnessFailed)
}

func checkResumeOfABrokenLiveWorker(t *testing.T, kind liveWorkerKind) {
	t.Helper()
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, kind)
	passes, err := f.run(t)
	requireNoError(t, err)
	if passes != 2 || !slices.Contains(f.executor.between, "prepare exact managed harness") {
		t.Errorf("the replacement must be prepared between two passes: passes=%d prepared=%q", passes, f.executor.between)
	}
	for number, purposes := range f.executor.passes {
		if uploads := uploadsIn(purposes); len(uploads) != 0 {
			t.Errorf("pass %d ran uploads while the lifecycle held the worker permit: %q", number+1, uploads)
		}
	}
	last := f.executor.passes[len(f.executor.passes)-1]
	stop := slices.Index(last, stopPurpose)
	start := slices.Index(last, "start detached Mjolnir worker")
	if stop < 0 || start <= stop || !slices.Equal(f.inner.modes, []core.WorkerRunMode{core.WorkerRunModeHarness}) {
		t.Errorf("the worker must stop and start once with its harness: stop=%d start=%d modes=%v", stop, start, f.inner.modes)
	}
	if after := tbLoadSession(t); after.State != core.SessionStateRunning {
		t.Errorf("the session is %v after Resume", after.State)
	}
}

// A healthy live worker reconnects without any preparation: no pass ends
// asking for one and nothing is uploaded or restarted.
func TestResumeOfAHealthyLiveWorkerReconnectsWithoutPreparation(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveHealthy)
	passes, err := f.run(t)
	requireNoError(t, err)
	purposes := f.executor.passes[0]
	if passes != 1 || len(f.executor.between) != 0 || len(uploadsIn(purposes)) != 0 ||
		slices.Contains(purposes, stopPurpose) || slices.Contains(purposes, "start detached Mjolnir worker") {
		t.Errorf("a healthy live worker must reconnect in one pass without preparing or restarting: passes=%d between=%q pass=%q", passes, f.executor.between, purposes)
	}
	if after := tbLoadSession(t); after.State != core.SessionStateRunning {
		t.Errorf("the session is %v after Resume", after.State)
	}
}

// Resume discards the prompts queued when it starts. A prompt queued while
// the replacement is prepared, between the yielded pass and its replay, is
// not Resume's to discard: the replay submits the clear under the same
// command ID, so the relay journal drops it.
func TestResumeOfALiveWorkerKeepsAPromptQueuedWhileItsReplacementIsPrepared(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveHarnessFailed)
	f.options.DiscardQueue = true
	ctx := t.Context()
	connection, queue := f.connectLiveWorker(t)
	defer connection.Close()
	queue("queued-before")
	resumeRequest := errors.New("prepare the resume worker")
	replacementRequest := errors.New("prepare the replacement worker")
	err := f.pass(t, LifecycleWorker{Request: resumeRequest, CheckoutRequest: replacementRequest})
	if !errors.Is(err, replacementRequest) {
		t.Fatalf("the first pass ended with %v, not a request for the replacement", err)
	}
	if ids := queuedPromptIDs(t, connection); len(ids) != 0 {
		t.Fatalf("the yielded pass left %v queued", ids)
	}
	queue("queued-while-preparing")
	p := f.c.PrepareRestartWorker(ctx, core.LatchRelaySession, f.executor)
	defer p.Close()
	requireNoError(t, p.Err)
	requireNoError(t, f.pass(t, LifecycleWorker{Prepared: p, CheckoutRequest: replacementRequest}))
	restarted, _ := f.connectLiveWorker(t)
	defer restarted.Close()
	if ids := queuedPromptIDs(t, restarted); !slices.Equal(ids, []string{"queued-while-preparing"}) {
		t.Fatalf("the queue after the replay is %v", ids)
	}
}

// connectLiveWorker connects to the session's worker and returns the
// connection with a function that queues a prompt on it.
func (f *liveRepairFixture) connectLiveWorker(t *testing.T) (*sessionruntime.StandaloneSession, func(commandID string)) {
	t.Helper()
	ctx := t.Context()
	backend, root, err := f.c.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	plan, err := targets.ReconnectPlan(&backend, core.LatchRelaySession)
	requireNoError(t, err)
	connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &plan.Commands[0], core.LatchRelaySession, stagedMoveExecutor(), &backend, root, 10*time.Second)
	requireNoError(t, err)
	return connection, func(commandID string) {
		_, err := connection.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
			{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: commandID}},
		}})
		requireNoError(t, err)
	}
}

// A live worker whose native profile directory is gone is stopped before the
// parent's data is recovered, so it too is replaced only after its
// replacement was prepared: the yielded pass leaves the worker running, and
// the replayed pass stops it and installs the prepared worker without
// uploading. The fixture's worker still reports itself alive, so the pass
// ends at the liveness refusal, before the recovery's own Install staging.
func TestResumeOfALiveWorkerWithoutItsNativeDirectoryPreparesItsReplacementFirst(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveCheckpointOnly)
	ctx := t.Context()
	session := f.c.State.Sessions.GetMut(core.LatchRelaySession)
	native := "native-session"
	session.NativeSessionID = &native
	requireNoError(t, store.SaveSession(session))
	backend, _, err := f.c.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	profile, err := f.c.Config.NamedProfile(session.LastProfile)
	requireNoError(t, err)
	home := targets.TargetProfileHome(&backend, core.LatchRelaySession, &profile)
	requireNoError(t, os.RemoveAll(home))
	passes, err := f.run(t)
	// The fixture's worker reports itself alive after the stop, so recovery
	// ends at its first check, which is after the stop and the install.
	if err == nil || !strings.Contains(err.Error(), "Cannot recover parent files while its worker may be live") || passes != 2 {
		t.Fatalf("passes=%d, err=%v", passes, err)
	}
	for number, purposes := range f.executor.passes {
		if uploads := uploadsIn(purposes); len(uploads) != 0 {
			t.Errorf("pass %d ran uploads while the lifecycle held the worker permit: %q", number+1, uploads)
		}
	}
	if !slices.Contains(f.executor.passes[1], stopPurpose) {
		t.Errorf("the replayed pass never stopped the worker: %q", f.executor.passes[1])
	}
	requireStoppedWithThePin(t, f)
}

func TestReplayedDirectoryRebindStopsTheLiveOldBootAndRecoversInTheReplacement(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "success")
}

func TestReplayedDirectoryRebindStopsACheckpointOnlyBoot(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveCheckpointOnly, "success")
}

func TestReplayedDirectoryRebindStopsABootWhoseHarnessFailed(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHarnessFailed, "success")
}

// The replacement directory is deleted too after the first rebind published
// and its start failed: a fresh Resume in a third directory still discards
// the conversation the first one named, though the record no longer holds it.
func TestReplayedDirectoryRebindOfAReplacementDeletedAfterAFailedStart(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "again")
}

func TestReplayedDirectoryRebindRetryAfterRepeatedFailuresBeforePublication(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "againRetry")
}

func TestReplayedDirectoryRebindPlainResumeInTheRecreatedDirectory(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "againPlain")
}

// A worker that rotated its native identity while detached can already
// be gone by the time Resume prepares the handoff.
func TestReplayedDirectoryRebindOfADeadWorkerWithARotatedNativeSession(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveHealthy)
	session := f.c.State.Sessions.GetMut(core.LatchRelaySession)
	seedRebindJournal(t, f, session)
	_, replacement, environment := f.replaceDirectory(t, session)
	f.executor.workerDead = true
	f.executor.beforeRestore = func() {}
	f.executor.allowStart = true
	requireNoError(t, f.pass(t, LifecycleWorker{}))
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(f.inner.settings, &launch))
	requireDirectoryLaunch(t, &launch, replacement, f.options.Durable.OperationID)
	requireRebindDirectory(t, replacement, environment)
	if after := tbLoadSession(t); after.State != core.SessionStateRunning {
		t.Errorf("the session is %v after the rebind", after.State)
	}
}

func TestReplayedDirectoryRebindStopFails(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "stop")
}
func TestReplayedDirectoryRebindIdleWaitCancelled(t *testing.T) {
	checkReplayedDirectoryRebind(t, liveHealthy, "cancel")
}

func requireDirectoryLaunch(t *testing.T, launch *core.WorkerLaunchConfig, directory, operation string) *core.ResumeDirectoryLaunch {
	t.Helper()
	handoff := launch.ResumeDirectory
	if launch.Cwd != directory || launch.ParkedMove != nil || handoff == nil || handoff.OperationID != operation || !handoff.DiscardNative {
		t.Fatalf("cwd=%q parked Move=%+v directory=%+v", launch.Cwd, launch.ParkedMove, handoff)
	}
	return handoff
}

// Seed a conversation opened while detached. The session record still
// names rebindNativeID on both the live and dead worker paths.
func seedRebindJournal(t *testing.T, f *liveRepairFixture, session *core.SessionRecord) {
	const journalNative = "rotated-native-session"
	t.Helper()
	const id = core.LatchRelaySession
	session.Checkpoint = nil
	relay, err := worker.DurableRelayOpen(f.relayRoot, id, "1.0.0")
	requireNoError(t, err)
	_, err = relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: journalNative, Resumed: true})
	requireNoError(t, err)
	_, err = relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	requireNoError(t, err)
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID: "prior-prompt", ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{CommandID: "prior-prompt", Command: core.RelayCommandPrompt{Prompt: textPrompt("prior transcript marker")}},
	})
	claimed, err := relay.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 1 {
		t.Fatalf("prompt not claimed: %+v", response.Body)
	}
	_, err = relay.RecordCommandCompleted("prior-prompt", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	requireNoError(t, err)
	saveParkedRelayHistory(t, relay)
	relay.Shutdown()
	history, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	body, err := json.Marshal(history.Transcript)
	requireNoError(t, err)
	if !strings.Contains(string(body), "prior transcript marker") {
		t.Fatalf("missing prior marker in history %s", body)
	}
}

func checkReplayedDirectoryRebind(t *testing.T, kind liveWorkerKind, end string) {
	t.Helper()
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, kind)
	const id = core.LatchRelaySession
	session := f.c.State.Sessions.GetMut(id)
	seedRebindJournal(t, f, session)
	original, replacement, environment := f.replaceDirectory(t, session)
	restored := false
	f.executor.beforeRestore = func() {
		requireRebindDirectory(t, original, environment)
		requireStoppedWithThePin(t, f)
		var spec checkpoint.CheckpointRestoreSpec
		requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(f.fixture.WorkerRoot, "resume-parent-recovery.json")), &spec))
		var seed core.RestoredRelaySeed
		requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(f.fixture.WorkerRoot, "resume-parent-current-seed.json")), &seed))
		if spec.WorkspaceRoot != replacement || spec.RestoreNative || spec.DirectoryHandoff == nil || !spec.DirectoryHandoff.DiscardNative {
			t.Errorf("unexpected recovery handoff %+v", spec.DirectoryHandoff)
		}
		restored = true
	}
	f.executor.failStop = end == "stop"
	waited := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f.beforeReplay = func() {
		requireRebindDirectory(t, original, environment)
		if end == "cancel" {
			f.passContext = ctx
			gate := core.UpgradeGate()
			gate.BeginDraining()
			go func() {
				waited <- gate.WaitForResumableWaiterForTest(ctx)
				cancel()
			}()
		}
	}
	passes, err := f.run(t)
	if end == "cancel" {
		cancel()
		core.UpgradeGate().ExpireDrainForTest()
		if passes == 2 {
			requireNoError(t, <-waited)
		}
		f.passContext = nil
	}
	if passes != 2 {
		t.Fatalf("passes=%d err=%v", passes, err)
	}
	if end == "stop" || end == "cancel" {
		if restored {
			t.Fatal("unexpected relay restore")
		}
		if end == "stop" {
			requireStoppedWithThePin(t, f)
			if err == nil || !strings.Contains(err.Error(), "stop refused") {
				t.Fatal(err)
			}
		} else if !errors.Is(err, context.Canceled) || len(f.executor.stops) != 0 {
			t.Fatalf("cancel: %v stops=%v", err, f.executor.stops)
		}
		requireRebindDirectory(t, original, environment)
		requireNoError(t, store.DeleteSessionResumeIntent(id, f.options.Durable.OperationID))
		f.options.ProjectDirectory = nil
		f.options.Durable.OperationID = "retry"
		f.options.Durable.RequestJSON = json.RawMessage(`{}`)
		f.beforeReplay = nil
		_, err = f.run(t)
		if err == nil || !strings.Contains(err.Error(), "--project-directory") {
			t.Fatalf("fresh Resume: %v", err)
		}
		requireRebindDirectory(t, original, environment)
		return
	}
	if !restored {
		t.Errorf("missing relay restore before launch")
	}
	if err == nil || !strings.Contains(err.Error(), "injected replacement start failure") {
		t.Errorf("resume: %v commands=%v", err, f.executor.passes)
	}
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(f.inner.settings, &launch))
	if launch.NativeSessionID != nil {
		t.Fatalf("reused native id %q", *launch.NativeSessionID)
	}
	directory := requireDirectoryLaunch(t, &launch, replacement, f.options.Durable.OperationID)
	for _, want := range []string{original, replacement, "prior transcript marker"} {
		if !strings.Contains(directory.PromptContext, want) {
			t.Errorf("missing %q from launch handoff %q", want, directory.PromptContext)
		}
	}
	row, err := store.LoadSessionResumeIntent(id)
	requireNoError(t, err)
	if row == nil || row.Phase != store.SessionResumePhaseCheckoutPublished || row.CheckoutSwapBootID != nil ||
		string(row.RequestJSON) != string(f.options.Durable.RequestJSON) {
		t.Errorf("the replay changed the stored row: %+v", row)
	}
	requireRebindDirectory(t, replacement, environment)
	if entries, err := os.ReadDir(replacement); err != nil || len(entries) != 0 {
		t.Errorf("the replacement directory was changed: %v, %v", entries, err)
	}
	if end == "success" {
		return
	}
	checkRepeatedDirectoryRebind(t, f, end, replacement, environment, directory)
}

// The first replacement was published but failed to start. Its receipt keeps
// the operation and the transcript handoff for a plain retry.
func checkRepeatedDirectoryRebind(t *testing.T, f *liveRepairFixture, end, replacement string, environment *store.EnvironmentRecord, firstLaunch *core.ResumeDirectoryLaunch) {
	t.Helper()
	const id = core.LatchRelaySession
	readReceipt := func() checkpoint.CheckpointRestoreSpec {
		var spec checkpoint.CheckpointRestoreSpec
		requireNoError(t, json.Unmarshal(tbReadFile(t, filepath.Join(f.fixture.WorkerRoot, "resume-parent-recovery.json")), &spec))
		return spec
	}
	if first := readReceipt(); first.WorkspaceRoot != replacement || !reflect.DeepEqual(first.DirectoryHandoff, firstLaunch) {
		t.Fatalf("the first rebind's receipt is %q with %+v, its launch was %+v", first.WorkspaceRoot, first.DirectoryHandoff, firstLaunch)
	}
	requireNoError(t, os.Remove(replacement))
	rebind := func(operation, directory string) error {
		requireNoError(t, store.DeleteSessionResumeIntent(id, f.options.Durable.OperationID))
		f.options.ProjectDirectory = &directory
		f.options.Durable.OperationID = operation
		var err error
		f.options.Durable.RequestJSON, err = json.Marshal(map[string]string{"project_directory": directory})
		requireNoError(t, err)
		f.before = tbLoadSession(t)
		return f.pass(t, LifecycleWorker{})
	}
	f.executor.beforeRestore = func() {}
	if end == "again" {
		// No failed candidate: rebind straight into C, whose start fails.
		third := t.TempDir()
		err := rebind("resume-again", third)
		if err == nil || !strings.Contains(err.Error(), "injected replacement start failure") {
			t.Fatalf("the second rebind ended with %v", err)
		}
		var retry core.WorkerLaunchConfig
		requireNoError(t, json.Unmarshal(f.inner.settings, &retry))
		requireDirectoryLaunch(t, &retry, third, "resume-again")
		requireRebindDirectory(t, third, environment)
		return
	}

	failed := errors.New("injected restore failure after the receipt upload")
	for _, attempt := range []struct{ operation, directory string }{{"resume-c1", t.TempDir()}, {"resume-c2", t.TempDir()}} {
		f.executor.failures = map[string]error{relayRestorePurpose: failed}
		err := rebind(attempt.operation, attempt.directory)
		f.executor.failures = nil
		if !errors.Is(err, failed) {
			t.Fatalf("%s ended with %v", attempt.operation, err)
		}
		requireRebindDirectory(t, replacement, environment)
		if tbLoadSession(t).NativeSessionID != nil {
			t.Fatal("an unpublished replacement changed the native ID")
		}
		receipt := readReceipt()
		if receipt.WorkspaceRoot != attempt.directory || receipt.DirectoryHandoff == nil || receipt.DirectoryHandoff.OperationID != attempt.operation ||
			!receipt.DirectoryHandoff.DiscardNative {
			t.Fatalf("%s uploaded %q with %+v", attempt.operation, receipt.WorkspaceRoot, receipt.DirectoryHandoff)
		}
		if receipt.Previous == nil || receipt.Previous.WorkspaceRoot != replacement || !reflect.DeepEqual(receipt.Previous.DirectoryHandoff, firstLaunch) {
			t.Fatalf("%s names previous %+v, want %q with %+v", attempt.operation, receipt.Previous, replacement, firstLaunch)
		}
	}
	f.executor.allowStart = true
	wantDirectory := *f.options.ProjectDirectory
	if end == "againRetry" {
		requireNoError(t, rebind("resume-c3", wantDirectory))
	} else {
		wantDirectory = replacement
		requireNoError(t, os.Mkdir(replacement, 0o777))
		requireNoError(t, store.DeleteSessionResumeIntent(id, f.options.Durable.OperationID))
		f.options.ProjectDirectory = nil
		f.options.Durable.OperationID = "resume-plain"
		f.options.Durable.RequestJSON = json.RawMessage(`{}`)
		f.before = tbLoadSession(t)
		requireNoError(t, f.pass(t, LifecycleWorker{}))
	}
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(f.inner.settings, &launch))
	requireRebindDirectory(t, wantDirectory, environment)
	if after := tbLoadSession(t); after.State != core.SessionStateRunning || launch.Cwd != wantDirectory || launch.ParkedMove != nil || launch.ResumeDirectory == nil {
		t.Fatalf("started in %q with parked Move %+v and directory %+v, session %v", launch.Cwd, launch.ParkedMove, launch.ResumeDirectory, after.State)
	}
	if end == "againPlain" {
		if !reflect.DeepEqual(launch.ResumeDirectory, firstLaunch) {
			t.Errorf("the plain Resume launched %+v, want %+v", launch.ResumeDirectory, firstLaunch)
		}
	} else if launch.ResumeDirectory.OperationID != "resume-c3" || !launch.ResumeDirectory.DiscardNative {
		t.Errorf("the retry launched %+v, want any native conversation discarded", launch.ResumeDirectory)
	}
}

// A held account refuses a live worker's restart before anything is prepared
// for it: the pass neither yields nor touches the worker.
func TestResumeOfABrokenLiveWorkerOnAHeldAccountPreparesNothing(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveCheckpointOnly)
	f.holds = AccountHolds(func(profile string) (l10n.Message, bool) {
		return l10n.Msg("run `mj quota --profile %s`", profile), true
	})
	err := f.pass(t, LifecycleWorker{Request: errors.New("prepare the resume worker"), CheckoutRequest: errors.New("prepare the replacement worker")})
	if !isAccountHold(err) || len(f.executor.between) != 0 {
		t.Fatalf("held account: err=%v prepared=%q", err, f.executor.between)
	}
	for _, purpose := range f.executor.passes[0] {
		if strings.HasPrefix(purpose, "stop ") || strings.HasPrefix(purpose, "start ") {
			t.Errorf("the refused repair ran %q against the live worker", purpose)
		}
	}
	if after := tbLoadSession(t); after.State != core.SessionStateError || after.Target == nil {
		t.Errorf("the refused repair left the session %v, target kept %v", after.State, after.Target != nil)
	}
}

// The live worker is stopped with the replacement's private executable. The
// installed hel is still the old one, and stopping with it could stage a
// control worker under the permit.
func requireStoppedWithThePin(t *testing.T, f *liveRepairFixture) {
	t.Helper()
	if f.pin == "" || len(f.executor.stops) != 1 || !strings.HasPrefix(f.executor.stops[0], f.pin+" worker stop ") {
		t.Errorf("the stop must run the private pin %q once: %q", f.pin, f.executor.stops)
	}
}

// Everything that changes the worker's launchers, profile or settings.
var liveFileChangePurposes = []string{
	"install the prepared Mjolnir worker",
	"replace profile configuration while retaining native state",
	"create local bare worker directory",
	"install local worker ownership marker",
	"install local worker peer metadata",
	"publish project memory seed",
	"publish the prepared session mbx",
	"remove marked mbx shims after cache verification failed",
	"replace installed Mjolnir worker",
	"publish shared Mjolnir worker",
}

// A live worker's files change only after it stopped: the pass stops it with
// the private pin, then installs the pin, publishes the prepared mbx and
// restages the profile, and then starts the worker.
func TestResumeOfALiveWorkerStopsItBeforeAnyOfItsFilesChange(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveCheckpointOnly)
	_, err := f.run(t)
	requireNoError(t, err)
	last := f.executor.passes[len(f.executor.passes)-1]
	stop := slices.Index(last, stopPurpose)
	install := slices.Index(last, "install the prepared Mjolnir worker")
	refresh := slices.Index(last, "replace profile configuration while retaining native state")
	start := slices.Index(last, "start detached Mjolnir worker")
	if stop < 0 || install <= stop || refresh <= install || start <= refresh {
		t.Errorf("want stop < install < profile refresh < start: %d %d %d %d in %q", stop, install, refresh, start, last)
	}
	for number, purpose := range last {
		if number < stop && slices.Contains(liveFileChangePurposes, purpose) {
			t.Errorf("%q changed the live worker before it stopped", purpose)
		}
	}
	requireStoppedWithThePin(t, f)
}

// A stop that fails leaves the live worker as it was: hel, the profile, the
// settings and mbx are untouched, and the worker still serves.
func TestResumeOfALiveWorkerWhoseStopFailsChangesNoneOfItsFiles(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveCheckpointOnly)
	f.executor.failStop = true
	ctx := t.Context()
	session := f.c.State.Sessions.Index(core.LatchRelaySession)
	backend, root, err := f.c.workerPlacement(ctx, core.LatchRelaySession)
	requireNoError(t, err)
	profile, err := f.c.Config.NamedProfile(session.LastProfile)
	requireNoError(t, err)
	var before string
	f.beforeReplay = func() {
		before = liveWorkerFiles(t, root, targets.TargetProfileHome(&backend, core.LatchRelaySession, &profile))
	}
	passes, err := f.run(t)
	if err == nil || !strings.Contains(err.Error(), "stop refused") || passes != 2 {
		t.Fatalf("passes=%d, err=%v", passes, err)
	}
	last := f.executor.passes[len(f.executor.passes)-1]
	for _, purpose := range last {
		if slices.Contains(liveFileChangePurposes, purpose) || purpose == "start detached Mjolnir worker" {
			t.Errorf("%q ran although the stop failed: %q", purpose, last)
		}
	}
	if after := liveWorkerFiles(t, root, targets.TargetProfileHome(&backend, core.LatchRelaySession, &profile)); after != before {
		t.Errorf("the live worker's files changed although the stop failed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if len(f.inner.modes) != 0 {
		t.Errorf("a launch was published although the stop failed: %v", f.inner.modes)
	}
	plan, err := targets.ReconnectPlan(&backend, core.LatchRelaySession)
	requireNoError(t, err)
	old, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &plan.Commands[0], core.LatchRelaySession, stagedMoveExecutor(), &backend, root, 10*time.Second)
	requireNoError(t, err)
	defer old.Close()
	if !old.OperationalState().CheckpointOnly {
		t.Error("the worker that still serves is not the old, checkpoint-only one")
	}
}

// Path, size and content of every file the repair could replace.
func liveWorkerFiles(t *testing.T, root, profileHome string) string {
	t.Helper()
	var lines []string
	for _, base := range []string{filepath.Join(root, "hel"), profileHome, filepath.Join(root, "bin"), filepath.Join(root, "mbx"), filepath.Join(root, "launch.json")} {
		err := filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.IsDir() {
				lines = append(lines, path+"/")
				return nil
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				lines = append(lines, path+" -> "+target)
				return err
			}
			body, err := os.ReadFile(path)
			lines = append(lines, fmt.Sprintf("%s %v %x", path, info.Mode(), sha256.Sum256(body)))
			return err
		})
		requireNoError(t, err)
	}
	return strings.Join(lines, "\n")
}

// The session's mbx is prepared between the passes and published once, after
// the stop. Refreshing the profile does not stage it a second time under the
// permit. The fixture's bare target cannot take the build cache, so the one
// publication reports that it is unavailable, and each one shows a notice.
func TestResumeOfALiveWorkerPublishesThePreparedMbxOnceAfterTheStop(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveCheckpointOnly)
	session := f.c.State.Sessions.GetMut(core.LatchRelaySession)
	session.BuildCache = &core.SessionBuildCache{Host: "local", Directory: "/srv/mbx-cache"}
	requireNoError(t, store.SaveSession(session))
	_, err := f.run(t)
	requireNoError(t, err)
	if !slices.Contains(f.executor.between, "remove stale private mbx staging") {
		t.Errorf("the mbx was not prepared between the passes: %q", f.executor.between)
	}
	last := f.executor.passes[len(f.executor.passes)-1]
	stop := slices.Index(last, stopPurpose)
	var published []int
	for number, purpose := range last {
		if purpose == "remove stale private mbx staging" || purpose == "verify the staged mbx inside the session container" {
			t.Errorf("%q staged the mbx under the permit", purpose)
		}
		if strings.HasPrefix(purpose, noticeMarker+"The Rust build cache is unavailable") {
			published = append(published, number)
		}
	}
	if len(published) != 1 || published[0] < stop {
		t.Errorf("the prepared mbx must be published once, after the stop at %d: %v in %q", stop, published, last)
	}
}

func TestReplayedDirectoryRebindRejectsStalePublication(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveHealthy)
	const id = core.LatchRelaySession
	env, err := store.SessionEnvironment(id)
	requireNoError(t, err)
	rebound := *f.before
	original := *rebound.ProjectDirectory
	replacement := t.TempDir()
	rebound.ProjectDirectory = &replacement
	request, err := json.Marshal(map[string]string{"project_directory": replacement})
	requireNoError(t, err)
	intent := store.SessionResumeIntent{SessionID: id, OperationID: "current", Phase: store.SessionResumePhaseRepairing, BindingEnvironmentID: env.ID, Origin: store.SessionResumeOriginOrdinary, RequestJSON: request}
	requireNoError(t, store.AcceptSessionResumeIntent(intent, nil))
	if err := store.PublishSessionResumeRebind(&rebound, "stale", original); !errors.Is(err, store.ErrSessionResumeIntentStale) {
		t.Fatalf("stale publication: %v", err)
	}
	after, err := store.SessionEnvironment(id)
	requireNoError(t, err)
	if after.ID != env.ID || optionalString(after.Placement.ProjectDirectory) != original || optionalString(tbLoadSession(t).ProjectDirectory) != original {
		t.Fatal("stale operation changed the binding")
	}
}

const (
	rebindNativeID      = "native-session"
	relayRestorePurpose = "rebuild missing parent relay from durable state"
)

// replaceDirectory deletes the attached directory of a session that names a
// native conversation, and makes the next Resume ask for another one.
func (f *liveRepairFixture) replaceDirectory(t *testing.T, session *core.SessionRecord) (original, replacement string, environment *store.EnvironmentRecord) {
	t.Helper()
	native := rebindNativeID
	session.NativeSessionID = &native
	requireNoError(t, store.SaveSession(session))
	if session.ProjectDirectory == nil {
		t.Fatal("the fixture's session is not attached to a directory")
	}
	original, replacement = *session.ProjectDirectory, t.TempDir()
	requireNoError(t, os.RemoveAll(original))
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	f.options.ProjectDirectory = &replacement
	f.options.Durable.RequestJSON, err = json.Marshal(map[string]string{"project_directory": replacement})
	requireNoError(t, err)
	f.before = tbLoadSession(t)
	return original, replacement, environment
}

func requireRebindDirectory(t *testing.T, path string, environment *store.EnvironmentRecord) {
	t.Helper()
	current, err := store.SessionEnvironment(core.LatchRelaySession)
	requireNoError(t, err)
	if current == nil || current.ID != environment.ID || optionalString(current.Placement.ProjectDirectory) != path {
		t.Errorf("expected the same environment with directory %q, got %+v", path, current)
	}
	if after := tbLoadSession(t); optionalString(after.ProjectDirectory) != path {
		t.Errorf("expected session directory %q, got %q", path, optionalString(after.ProjectDirectory))
	}
}

// A directory change cannot bypass a failed verification when a retained
// session still names a native conversation. The refusal comes before the
// queue is cleared or the worker stopped, whether the copy was already broken
// or breaks while the replacement is prepared.
func TestReplayedDirectoryRebindWithAnUnverifiableCopyRefuses(t *testing.T) {
	for _, tc := range []string{"live", "dead", "breaks before replay"} {
		t.Run(tc, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			f := newLiveRepairFixture(t, liveHarnessFailed)
			f.options.DiscardQueue = true
			wantPasses := 1
			if tc == "breaks before replay" {
				wantPasses = 2
				f.beforeReplay = func() { breakRecoveryCopy(t, &f.fixture) }
			} else {
				breakRecoveryCopy(t, &f.fixture)
			}
			original, _, environment := f.replaceDirectory(t, f.c.State.Sessions.GetMut(core.LatchRelaySession))
			f.executor.beforeRestore = func() { t.Error("restored the relay") }
			var err error
			if tc == "dead" {
				f.executor.workerDead = true
				err = f.pass(t, LifecycleWorker{})
			} else {
				connection, queue := f.connectLiveWorker(t)
				// The relay promotes the first prompt to the active turn.
				queue("active-prompt")
				queue("queued-before")
				before := queuedPromptIDs(t, connection)
				connection.Close()
				if !slices.Equal(before, []string{"queued-before"}) {
					t.Fatalf("the prompt is not queued before Resume: %v", before)
				}
				var passes int
				passes, err = f.run(t)
				if passes != wantPasses {
					t.Errorf("Resume took %d passes, want %d", passes, wantPasses)
				}
				after, _ := f.connectLiveWorker(t)
				defer after.Close()
				if ids := queuedPromptIDs(t, after); !slices.Equal(ids, before) {
					t.Errorf("the refused Resume left the queue %v", ids)
				}
			}
			want := restoreFailures{{copy: "archive", err: errors.New("does not verify")}}.refusal()
			if refusal, ok := core.RefusalOf(err); !ok || !refusal.Equal(want) {
				t.Errorf("Resume ended with %v, want the refusal %q", err, want.Message())
			}
			requireRebindDirectory(t, original, environment)
			if got := optionalString(tbLoadSession(t).NativeSessionID); got != rebindNativeID {
				t.Errorf("the refused Resume changed the native conversation to %q", got)
			}
			if len(f.inner.modes) != 0 || len(f.executor.stops) != 0 {
				t.Errorf("the refused Resume stopped %q or launched %v", f.executor.stops, f.inner.modes)
			}
		})
	}
}

// keepStopped makes the session a stopped one whose target kept a checkout no
// verified copy covers: Resume reopens it, clearing its last error.
func (f *liveRepairFixture) keepStopped(t *testing.T, environment *store.EnvironmentRecord) {
	t.Helper()
	session := f.c.State.Sessions.GetMut(core.LatchRelaySession)
	session.State = core.SessionStateStopped
	session.Checkpoint = nil
	session.SetLastFailure(core.SessionFailureDeferredCleanupKeptCheckout, "deferred target cleanup failed: kept")
	requireNoError(t, store.SaveSession(session))
	consent, err := json.Marshal(map[string]any{"consent": core.SuspendConsent{Interrupt: true}})
	requireNoError(t, err)
	execDatabase(t, fmt.Sprintf("UPDATE sessions SET close_kind='suspend', closing_consent='%s' WHERE session_id='%s'", consent, session.ID))
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	f.before = tbLoadSession(t)
}

// A failure of the staging or of the relay rebuild after Resume reopened a
// kept target is a failed session that keeps its environment: Error, with
// the failure as its reason, and the directory it had.
func TestReplayedDirectoryRebindOfAKeptTargetRecordsItsFailure(t *testing.T) {
	for _, purpose := range []string{"install local worker launch configuration", relayRestorePurpose} {
		t.Run(purpose, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			f := newLiveRepairFixture(t, liveHealthy)
			original, _, environment := f.replaceDirectory(t, f.c.State.Sessions.GetMut(core.LatchRelaySession))
			f.keepStopped(t, environment)
			f.executor.workerDead = true
			f.executor.failures = map[string]error{purpose: errors.New("injected failure")}
			err := f.pass(t, LifecycleWorker{})
			if err == nil || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("Resume ended with %v", err)
			}
			after := tbLoadSession(t)
			if after.State != core.SessionStateError || after.LastError == nil || !strings.Contains(*after.LastError, "injected failure") {
				t.Errorf("the session is %v with last error %q", after.State, optionalString(after.LastError))
			}
			requireRebindDirectory(t, original, environment)
		})
	}
}

// An interruption leaves the accepted repair retryable without changing
// the session's failure. Replaying it can still rebuild the relay.
func TestReplayedDirectoryRebindInterruptedIsRetryableWithoutAFailure(t *testing.T) {
	prepare := errors.New("prepare the resume worker")
	handoff := core.UpgradeHandoffWaitingRefusal()
	for _, tc := range []struct {
		name     string
		kept     bool
		prep     LifecycleWorker
		failure  error
		shutdown bool
	}{
		{name: "preparation request", prep: LifecycleWorker{Request: prepare}, failure: prepare},
		{name: "handoff", failure: handoff},
		{name: "shutdown", failure: errors.New("cancelled"), shutdown: true},
		{name: "cancellation", failure: core.OperationCancelled("operation cancelled")},
		{name: "handoff of a kept target", kept: true, failure: handoff},
		{name: "shutdown of a kept target", kept: true, failure: errors.New("cancelled"), shutdown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			f := newLiveRepairFixture(t, liveHealthy)
			original, _, environment := f.replaceDirectory(t, f.c.State.Sessions.GetMut(core.LatchRelaySession))
			if tc.kept {
				f.keepStopped(t, environment)
			}
			f.executor.workerDead = true
			if tc.prep.Request == nil {
				f.executor.failures = map[string]error{relayRestorePurpose: tc.failure}
				f.executor.interrupted.Store(tc.shutdown)
			}
			recorded := tbLoadSession(t)
			if tc.kept {
				recorded.State, recorded.LastError = core.SessionStateError, nil
			}
			err := f.pass(t, tc.prep)
			if want, ok := core.RefusalOf(tc.failure); ok {
				if got, ok := core.RefusalOf(err); !ok || !got.Equal(want) {
					t.Fatalf("Resume ended with %v, want %v", err, want)
				}
			} else if !errors.Is(err, tc.failure) {
				t.Fatalf("Resume ended with %v, want %v", err, tc.failure)
			}
			if after := tbLoadSession(t); after.State != recorded.State || !optionalStringsEqual(after.LastError, recorded.LastError) || after.LastFailure != nil {
				t.Errorf("the interruption recorded %v %q %+v, was %v %q", after.State, optionalString(after.LastError), after.LastFailure, recorded.State, optionalString(recorded.LastError))
			}
			requireRebindDirectory(t, original, environment)
			// The retry restores the relay and ends at the injected start failure.
			f.executor.failures = nil
			f.executor.interrupted.Store(false)
			f.executor.beforeRestore = func() {}
			if err := f.pass(t, LifecycleWorker{}); err == nil || !strings.Contains(err.Error(), "injected replacement start failure") {
				t.Errorf("the retry ended with %v", err)
			}
		})
	}
}

func TestReplayedDirectoryRebindRestoresEdits(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	f := newLiveRepairFixture(t, liveHealthy)
	const id = core.LatchRelaySession
	session := f.c.State.Sessions.GetMut(id)
	seedRebindJournal(t, f, session)
	original, dir, env := f.replaceDirectory(t, session)
	repo := savedEditsFixture(t, dir, false)
	publishSavedEdits(t, id, repo)
	f.options.RestoreUncommittedEdits = true
	mapJSON, marshalErr := json.Marshal(map[string]any{"project_directory": dir, "restore_uncommitted_edits": true})
	requireNoError(t, marshalErr)
	f.options.Durable.RequestJSON = mapJSON
	tracked := filepath.Join(dir, "both.txt")
	exportWriteFile(t, tracked, []byte("my edits\n"))
	before := (&replacementResume{replacement: dir}).replacementFiles(t)
	if passes, err := f.run(t); passes != 1 || err == nil || !strings.Contains(alternateErrorText(err), "conflict") || len(f.executor.stops) != 0 {
		t.Fatalf("passes %d stops %v: %v", passes, f.executor.stops, err)
	}
	requireRebindDirectory(t, original, env)
	if before != (&replacementResume{replacement: dir}).replacementFiles(t) {
		t.Fatal("refusal changed the checkout")
	}
	row, err := store.LoadSessionResumeIntent(id)
	requireNoError(t, err)
	if row != nil {
		t.Fatal("refusal recorded an intent")
	}
	repairGit(t, dir, "restore", "both.txt")
	f.executor.beforeRestore = func() { requireRebindDirectory(t, original, env); requireStoppedWithThePin(t, f) }
	f.executor.loseAddResponse = true
	if _, err := f.run(t); err == nil || !strings.Contains(alternateErrorText(err), "lost add response") {
		t.Fatalf("expected failure after apply, got %v", err)
	}
	requireRebindDirectory(t, original, env)
	requireSavedEdits(t, dir)
	f.executor.loseAddResponse = false
	f.executor.workerDead = true
	f.before = tbLoadSession(t)
	f.executor.beforeRestore = func() {}
	err = f.pass(t, LifecycleWorker{})
	if err == nil || !strings.Contains(err.Error(), "injected replacement start failure") {
		t.Fatalf("retry: %v", err)
	}
	requireRebindDirectory(t, dir, env)
	requireSavedEdits(t, dir)
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(f.inner.settings, &launch))
	notice := requireDirectoryLaunch(t, &launch, dir, f.options.Durable.OperationID)
	if !strings.Contains(notice.PromptContext, "Saved tracked edits are in the working tree. Staging was not preserved") || !strings.Contains(notice.PromptContext, "intent-to-add") {
		t.Fatalf("notice: %s", notice.PromptContext)
	}
}
