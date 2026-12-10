// Port of the store-backed tests that rust 2097d8203 added to
// mj-daemon/src/daemon/tests.rs: close intents that reach the durable record
// and the session gate, and the gates that fence a repair, a resume and a
// Windows session.

package daemon

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// hookPair installs a test hook that announces itself on reached and waits for
// resume, as Rust's `(Arc<Notify>, Arc<Notify>)` hooks do. The returned
// function removes the hook.
func hookPair(slot *atomic.Pointer[func(context.Context)]) (reached chan struct{}, resume chan struct{}, remove func()) {
	reached = make(chan struct{}, 1)
	resume = make(chan struct{}, 1)
	pause := func(ctx context.Context) {
		select {
		case reached <- struct{}{}:
		default:
		}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	slot.Store(&pause)
	return reached, resume, func() { slot.Store(nil) }
}

func waitHook(t *testing.T, reached <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestErrorSuspendNeverPersistsCloseIntent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx := t.Context()
	const id = "failed-error-suspend"
	record := runtimeTestSession(id, "default", core.SessionStateError)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, err := state.persistSuspensionIntent(ctx, id, nil, nil, false, nil, core.CloseKindSuspend, nil); err != nil {
		t.Fatal(err)
	}
	hasCloseKind := func(session string) bool {
		stored, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		return stored.CloseKinds.ContainsKey(session)
	}
	if state.CloseIsRequested(id) {
		t.Fatal("an Error session's suspend registered a close")
	}
	if hasCloseKind(id) {
		t.Fatal("an Error session's suspend persisted a close kind")
	}
	if _, err := store.SaveFailedClose(&record, false); err != nil {
		t.Fatal(err)
	}
	if err := state.ReloadController(ctx); err != nil {
		t.Fatal(err)
	}
	if hasCloseKind(id) {
		t.Fatal("a failed close persisted a close kind")
	}
	if _, held := state.sessionGate().CloseKind(id); held {
		t.Fatal("the gate holds a close")
	}
	if state.CloseIsRequested(id) {
		t.Fatal("a failed close registered a close")
	}

	// A failure reported after a stop must retain its settled close kind.
	stopped := runtimeTestSession("already-stopped", "default", core.SessionStateStopped)
	if err := store.SaveSession(&stopped); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSuspendedSession(&stopped); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveFailedClose(&stopped, false); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if kind, found := loaded.CloseKinds.Get("already-stopped"); !found || kind != core.CloseKindSuspend {
		t.Fatalf("close kind = %v (found %v), want Suspend", kind, found)
	}
}

// Repairing a session that borrows its parent's checkout fences the checkout's
// owner and its siblings, the same set the registration gate is keyed by.
func TestResolveSuspendBlockersOnABorrowerFencesItsSiblings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx := t.Context()
	const parent, repaired, sibling = "repair-owner", "repair-borrower", "repair-sibling"
	owner := runtimeTestSession(parent, "default", core.SessionStateParked)
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		id     string
		status core.SessionState
	}{{repaired, core.SessionStateParked}, {sibling, core.SessionStateProvisioning}} {
		session := runtimeTestSession(entry.id, "default", entry.status)
		relation := runtimeTestSubagent(entry.id, parent)
		if err := store.RegisterSubagentWithStartup(&session, &relation, nil, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	_, err := state.ResolveSuspendBlockers(ctx, repaired)
	if err == nil {
		t.Fatal("a provisioning sibling must refuse remediation")
	}
	want := "Cannot fix suspend blockers while sub-agent " + sibling + " (" + sibling + ") is Provisioning."
	if !strings.Contains(errorChainText(err), want) {
		t.Fatalf("%v, want it to contain %q", errorChainText(err), want)
	}
}

// Resuming a stopped borrower attaches it to its owner's checkout, so it takes
// the registration gate's read side: refused while a repair holds the gate, and
// not refused otherwise (here it goes on and stops at the test store's missing
// target).
func TestResumingAStoppedBorrowerWaitsOutARepairOfItsWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx := t.Context()
	const parent, child = "resume-owner", "resume-borrower"
	owner := runtimeTestSession(parent, "default", core.SessionStateRunning)
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession(child, "default", core.SessionStateStopped)
	session.Target = nil
	relation := runtimeTestSubagent(child, parent)
	if err := store.RegisterSubagentWithStartup(&session, &relation, nil, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	request := func() client.ResumeSessionRequest {
		return client.ResumeSessionRequest{
			SessionID:        child,
			WorkspaceID:      session.WorkspaceID,
			ProfileID:        session.LastProfile,
			TargetTemplateID: session.TargetTemplateID,
		}
	}
	gate := state.borrowerRegistrationGate(child)
	if gate == nil {
		t.Fatal("a borrower has a registration gate")
	}
	gate.Lock()
	err := state.ResumeSession(ctx, request())
	if err == nil || !strings.Contains(errorChainText(err), "suspend blockers are being repaired") {
		t.Fatalf("resume during a repair = %v", err)
	}
	gate.Unlock()
	err = state.ResumeSession(ctx, request())
	if err != nil && strings.Contains(errorChainText(err), "suspend blockers are being repaired") {
		t.Fatalf("resume after the repair = %v", err)
	}
}

// A plain Suspend and a Resume of a Windows session say what they are before
// any admission or host probe, whose answers would read as transient.
func TestSuspendAndResumeOfAWindowsSessionAreRefusedBeforeAnyProbe(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx := t.Context()
	workspace, err := store.CreateWorkspace("Windows gates")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("windows-gates", workspace.ID, core.SessionStateRunning)
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:      "win.test",
			ExtraArgs: []string{},
			Os:        core.SshHostOsWindows,
		},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	})
	session.TargetRuntime = &settings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	suspend := state.SuspendSession(ctx, session.ID)
	if suspend == nil || !strings.HasSuffix(suspend.Error(), "suspend is not yet supported on Windows targets") {
		t.Fatalf("suspend = %v", suspend)
	}
	resume := state.ResumeSession(ctx, client.ResumeSessionRequest{
		SessionID:        session.ID,
		WorkspaceID:      workspace.ID,
		ProfileID:        session.LastProfile,
		TargetTemplateID: session.TargetTemplateID,
	})
	if resume == nil || !strings.HasSuffix(resume.Error(), "resume is not yet supported on Windows targets") {
		t.Fatalf("resume = %v", resume)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if current := stored.Sessions.GetShared(session.ID); current == nil || current.State != core.SessionStateRunning {
		t.Fatalf("the refused calls moved the session: %+v", current)
	}
}

func TestParkedBorrowerCloseCommitsBeforeAcceptanceAndRespectsCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parked close")
	parkedMust(t, err)
	root := t.TempDir()
	const parentID = "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	parkedMust(t, store.SaveSession(&parent))
	const cancelledID = "22222222222222222222222222222222"
	const acceptedID = "33333333333333333333333333333333"
	parkedChild(t, root, cancelledID, parentID, workspace.ID)
	parkedChild(t, root, acceptedID, parentID, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)

	reached, resume, remove := hookPair(&suspendBeforeEnqueueTestHook)
	control := NewLifecycleControl()
	started, err := state.startSuspendSessionControlled(t.Context(), cancelledID, core.SuspendConsent{}, control)
	parkedMust(t, err)
	waitHook(t, reached, "the suspend to reach its enqueue")
	if !control.RequestCancel("test cancellation") {
		t.Fatal("a suspend that has not committed can be cancelled")
	}
	resume <- struct{}{}
	_, waitErr := waitStartedLifecycleResult(t, started)
	if waitErr == nil || !strings.Contains(errorChainText(waitErr), "operation cancelled before the session began to stop") {
		t.Fatalf("cancelled close = %v", waitErr)
	}
	if accepted := started.acceptance.Borrow(); accepted != nil && accepted.Err == nil {
		t.Fatal("a cancelled close was accepted")
	}
	snapshot, err := store.ActorSubmissionCheck(cancelledID, nil)
	parkedMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.CloseKind != nil {
		t.Fatalf("the cancelled close left %v / %v", snapshot.State, snapshot.CloseKind)
	}
	remove()

	reached, resume, remove = hookPair(&suspendAfterAcceptanceTestHook)
	control = NewLifecycleControl()
	started, err = state.startSuspendSessionControlled(t.Context(), acceptedID, core.SuspendConsent{}, control)
	parkedMust(t, err)
	waitHook(t, reached, "the suspend to be accepted")
	if accepted := started.acceptance.Borrow(); accepted == nil || accepted.Err != nil {
		t.Fatal("the close is accepted")
	}
	if !control.isCommitted() {
		t.Fatal("an accepted close is committed")
	}
	if control.RequestCancel("late cancellation") {
		t.Fatal("a committed close cannot be cancelled")
	}
	snapshot, err = store.ActorSubmissionCheck(acceptedID, nil)
	parkedMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateDestroying {
		t.Fatalf("state = %v, want Destroying", snapshot.State)
	}
	if snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose {
		t.Fatalf("close kind = %v, want Close", snapshot.CloseKind)
	}
	if snapshot.ResumeWithParent {
		t.Fatal("a permanent close does not resume with its parent")
	}
	resume <- struct{}{}
	_, _ = waitStartedLifecycleResult(t, started)
	remove()
}

func TestParkedChildCloseRequestArbitratesCancellationBeforeDestroying(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Child close arbitration")
	parkedMust(t, err)
	root := t.TempDir()
	const parentID = "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	parkedMust(t, store.SaveSession(&parent))
	const cancelledID = "22222222222222222222222222222222"
	const committedID = "33333333333333333333333333333333"
	parkedChild(t, root, cancelledID, parentID, workspace.ID)
	parkedChild(t, root, committedID, parentID, workspace.ID)
	state := testRuntimeStateLoadingTheStore(t)

	closeAsync := func(child string, request string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- state.CloseSubagentRequest(t.Context(), child, parentID, request) }()
		return done
	}
	controlOf := func(child string) LifecycleControl {
		return withOwner(state, func(owner *runtimeStateOwner) LifecycleControl { return owner.lifecycle[child].control })
	}
	reached, resume, remove := hookPair(&childCloseBeforeCommitTestHook)
	task := closeAsync(cancelledID, "cancelled")
	waitHook(t, reached, "the close to reach its commit")
	control := controlOf(cancelledID)
	if !control.RequestCancel("test cancellation") {
		t.Fatal("a close that has not committed can be cancelled")
	}
	resume <- struct{}{}
	closeErr := <-task
	if closeErr == nil || !strings.Contains(errorChainText(closeErr), "operation cancelled before the session began to stop") {
		t.Fatalf("cancelled close = %v", closeErr)
	}
	snapshot, err := store.ActorSubmissionCheck(cancelledID, nil)
	parkedMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.CloseKind != nil {
		t.Fatalf("the cancelled close left %v / %v", snapshot.State, snapshot.CloseKind)
	}
	remove()

	reached, resume, remove = hookPair(&childCloseAfterCommitTestHook)
	task = closeAsync(committedID, "committed")
	waitHook(t, reached, "the close to commit")
	control = controlOf(committedID)
	if !control.isCommitted() {
		t.Fatal("the close committed")
	}
	if control.RequestCancel("late cancellation") {
		t.Fatal("a committed close cannot be cancelled")
	}
	snapshot, err = store.ActorSubmissionCheck(committedID, nil)
	parkedMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateDestroying {
		t.Fatalf("state = %v, want Destroying", snapshot.State)
	}
	if snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose {
		t.Fatalf("close kind = %v, want Close", snapshot.CloseKind)
	}
	resume <- struct{}{}
	if err := <-task; err != nil {
		t.Fatalf("committed close = %v", err)
	}
	remove()
}

func TestPermanentCloseReplayJoinsRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Recovery close")
	parkedMust(t, err)
	root := t.TempDir()
	const parentID = "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	parkedMust(t, store.SaveSession(&parent))
	for _, entry := range []struct {
		id      string
		initial core.SessionState
	}{
		{"22222222222222222222222222222222", core.SessionStateDestroying},
		{"33333333333333333333333333333333", core.SessionStateClosing},
	} {
		child := parkedChild(t, root, entry.id, parentID, workspace.ID)
		child.State = entry.initial
		if entry.initial == core.SessionStateDestroying {
			parkedMust(t, store.SaveLifecycleSessionWithCloseKind(&child, core.CloseKindClose))
		} else {
			parkedMust(t, store.SaveLifecycleSession(&child))
		}
		snapshot, err := store.ActorSubmissionCheck(entry.id, nil)
		parkedMust(t, err)
		wantClose := entry.initial == core.SessionStateDestroying
		if gotClose := snapshot.CloseKind != nil && *snapshot.CloseKind == core.CloseKindClose; gotClose != wantClose {
			t.Fatalf("%s: close kind = %v", entry.id, snapshot.CloseKind)
		}
		if !wantClose && snapshot.CloseKind != nil {
			t.Fatalf("%s: close kind = %v, want none", entry.id, snapshot.CloseKind)
		}
		if snapshot.ResumeWithParent {
			t.Fatalf("%s resumes with its parent", entry.id)
		}
		state := testRuntimeStateLoadingTheStore(t)
		reached, resume, remove := hookPair(&suspendBeforeEnqueueTestHook)
		recovery, err := state.startSuspendSessionOrigin(t.Context(), entry.id, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationRecovery)
		parkedMust(t, err)
		waitHook(t, reached, "the recovery to reach its enqueue")
		permanent := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[entry.id].permanentClose })
		if !permanent {
			t.Fatalf("%s: the recovery is not a permanent close", entry.id)
		}
		replay, err := state.admitPermanentCloseLifecycle(t.Context(), entry.id, lifecycleKindSuspend,
			lifecycleStartRequest("replay", nil, nil).automatic(), nil, true,
			lifecycleNeverRunsWork(t, "replay must join recovery"))
		parkedMust(t, err)
		if recovery.receipt.OperationID != replay.receipt.OperationID {
			t.Fatalf("%s: the replay started operation %s, not %s", entry.id, replay.receipt.OperationID, recovery.receipt.OperationID)
		}
		resume <- struct{}{}
		_, _ = waitStartedLifecycleResult(t, recovery)
		_, _ = waitStartedLifecycleResult(t, replay)
		remove()
	}
}

// waitStartedLifecycleResult is `RuntimeState::wait_lifecycle_result(started
// .result)`, bounded by the test.
func waitStartedLifecycleResult(t *testing.T, started startedLifecycle) (daemonLifecycleResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	return waitLifecycleOutcome(ctx, started.result)
}

func TestAttentionPruningRetriesWhenCloseHoldReleases(t *testing.T) {
	isolateTestStore(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	record := runtimeTestSession("session-1", "workspace", core.SessionStateError)
	record.ViewedThroughEventOrdinal = 5
	view := readyStartupView()
	operational := *view.Snapshot.Operational.Get()
	operational.LatestOrdinal = 10
	operational.NotificationStack = core.NotificationStack{
		Revision: 1,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    1,
			CompletedOrdinal: 5,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		}},
	}
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.Insert(record.ID, record)
			return nil
		})
		owner.publishView("session-1", view)
		return struct{}{}
	})
	cancelled, cancel := context.WithCancel(t.Context())
	defer cancel()
	task := make(chan error, 1)
	go func() { task <- pruneReadNotifications(t.Context(), state, cancelled) }()
	idle := func(what string) {
		t.Helper()
		ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer stop()
		if request, ok := manager.requests.Recv(ctx); ok {
			t.Fatalf("%s: unexpected request %T", what, request)
		}
	}
	setState := func(value core.SessionState) {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.GetMut("session-1").State = value
				return nil
			})
			return struct{}{}
		})
		state.publishRevision()
	}
	for _, value := range []core.SessionState{core.SessionStateError, core.SessionStateStartupCleanup} {
		setState(value)
		idle(string(value) + " must not submit notifications")
	}
	setState(core.SessionStateRunning)
	first := manager.nextSubmit()
	if first.commandID != "notifications-read-5" {
		t.Fatalf("first prune = %q", first.commandID)
	}
	first.reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 11})
	hold := state.sessionGate().AcquireCloseKind("session-1", core.CloseKindRestart)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.GetMut("session-1").ViewedThroughEventOrdinal = 6
			return nil
		})
		return struct{}{}
	})
	state.publishRevision()
	idle("no prune is submitted during the hold")
	hold.Release()
	state.publishRevision()
	next := manager.nextSubmit()
	if next.commandID != "notifications-read-6" {
		t.Fatalf("next prune = %q", next.commandID)
	}
	next.reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 12})
	cancel()
	if err := <-task; err != nil {
		t.Fatal(err)
	}
}

func TestAttentionPersistentDurableFenceDoesNotSpin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !inIsolatedLiveParentTest(t, "attention_persistent_durable_fence_does_not_spin") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)
	state := parent.state
	closing, err := store.LoadSessionRecord(core.LatchRelaySession)
	parkedMust(t, err)
	closing.State = core.SessionStateClosing
	parkedMust(t, store.SaveSuspensionIntent(closing, nil, nil))
	if stored, found, err := store.LoadSessionState(core.LatchRelaySession); err != nil || !found || stored != core.SessionStateClosing {
		t.Fatalf("stored state = %v (found %v, err %v)", stored, found, err)
	}
	view := readyStartupView()
	operational := *view.Snapshot.Operational.Get()
	operational.LatestOrdinal = 10
	operational.NotificationStack = core.NotificationStack{
		Revision: 1,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    1,
			CompletedOrdinal: 5,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		}},
	}
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			session := sessions.GetMut(core.LatchRelaySession)
			session.State = core.SessionStateRunning
			session.ViewedThroughEventOrdinal = 5
			return nil
		})
		owner.publishView(core.LatchRelaySession, view)
		if !owner.allowsLiveSubmission(core.LatchRelaySession) {
			t.Fatal("the session takes a live submission")
		}
		return struct{}{}
	})
	pruneSubmitCount.Store(0)
	cancelled, cancel := context.WithCancel(t.Context())
	defer cancel()
	task := make(chan error, 1)
	go func() { task <- pruneReadNotifications(t.Context(), state, cancelled) }()
	waitForPrunes := func(count int64, what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for pruneSubmitCount.Load() < count {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitForPrunes(2, "one fenced submission and its one immediate retry")
	time.Sleep(150 * time.Millisecond)
	if got := pruneSubmitCount.Load(); got != 2 {
		t.Fatalf("submissions = %d, want 2", got)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.GetMut(core.LatchRelaySession).ViewedThroughEventOrdinal = 6
			return nil
		})
		return struct{}{}
	})
	state.publishRevision()
	waitForPrunes(4, "a changed record grants a fresh bounded retry")
	time.Sleep(150 * time.Millisecond)
	if got := pruneSubmitCount.Load(); got != 4 {
		t.Fatalf("submissions = %d, want 4", got)
	}
	cancel()
	if err := <-task; err != nil {
		t.Fatal(err)
	}
	if err := parent.channels.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
