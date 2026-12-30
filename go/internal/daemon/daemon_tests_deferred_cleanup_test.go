// Port of the deferred cleanup test of mj-daemon/src/daemon/tests.rs
// (3480-3559). Its helpers (`DEFERRED_CLEANUP_TEST_SESSION`,
// `deferred_cleanup_test`, `start_deferred_cleanup_test`,
// `wait_for_cleanup_removal`) were ported with the other deferred cleanup
// tests, in daemon_resume_test.go.

package daemon

import (
	"context"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// deferredCleanupTestTimeout bounds every wait of this test, so a cleanup
// that never settles fails the test instead of hanging it.
const deferredCleanupTestTimeout = 60 * time.Second

// Hard-won: #1628: daemon handoff waited for deferred storage removal before cancelling it.
func TestDeferredCleanupYieldsHandoffReapsRemovalAndRetriesOnStartup(t *testing.T) {
	skipLocalBareOnWindows(t)
	root, phase, isChild := resumeDeferredCleanupTest(t, "handoff", "recovery")
	if !isChild {
		return
	}
	installIsolatedWriter(t)
	id := resumeDeferredCleanupSession
	ctx, cancel := context.WithTimeout(t.Context(), deferredCleanupTestTimeout)
	defer cancel()
	if phase == "recovery" {
		state, _, upgrades := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
		followActiveTestStore(t, state)
		state.resumeRetainedCleanups(ctx)
		cleaned := false
		for deadline := time.Now().Add(deferredCleanupTestTimeout); !cleaned; time.Sleep(5 * time.Millisecond) {
			record := resumeDurableRecord(t, id)
			if record == nil {
				t.Fatalf("session %s has no durable record", id)
			}
			cleaned = record.Target == nil
			if !cleaned && time.Now().After(deadline) {
				t.Fatal("startup must finish cleaning the retained locator")
			}
		}
		resumeMust(t, upgrades.Shutdown(ctx))
		resumeMust(t, state.cancelAndWaitLifecycles(ctx))
		if _, err := os.Stat(filepath.Join(root, "volume")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the retained workspace volume survived the recovery: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "replacement-volume")); err != nil {
			t.Fatalf("the replacement volume is gone: %v", err)
		}
		removals, err := os.ReadFile(filepath.Join(root, "removals"))
		resumeMust(t, err)
		if lines := strings.Count(string(removals), "\n"); lines != 2 {
			t.Fatalf("removals = %q, want two lines", removals)
		}
		return
	}

	state, upgrades := resumeStartDeferredCleanupTest(t, root)
	result, err := state.startDeferredCleanup(ctx, id)
	resumeMust(t, err)
	pids := resumeWaitForCleanupRemoval(t, root, result.Clone())
	removingStorage := false
	for _, active := range state.ActiveLifecycles() {
		if active.Kind != wiretypes.RuntimeLifecycleKindCleanup {
			continue
		}
		for _, stage := range active.ActiveStages {
			if stage.First.Kind == core.ProvisionStageRemovingStorage {
				removingStorage = true
			}
		}
	}
	if !removingStorage {
		t.Fatalf("no cleanup lifecycle reports the RemovingStorage stage: %+v", state.ActiveLifecycles())
	}
	metadata := testMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	shutdown := newCancellationToken(context.Background())
	reply, err := handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
	resumeMust(t, err)
	if _, done := reply.(client.DaemonReplyDone); !done {
		t.Fatalf("prepare upgrade reply = %#v, want Done", reply)
	}
	if shutdown.Err() == nil {
		t.Fatal("the handoff did not stop the daemon")
	}
	resumeMust(t, upgrades.Shutdown(ctx))
	cancelled, stopCancelling := context.WithTimeout(ctx, 3*time.Second)
	defer stopCancelling()
	if err := state.cancelAndWaitLifecycles(cancelled); err != nil {
		t.Fatalf("shutdown must interrupt the command without a cleanup drain: %v", err)
	}
	if _, err := waitLifecycleOutcome(ctx, result); err != nil {
		t.Fatalf("the interrupted cleanup reported a failure: %v", err)
	}
	resumeWaitForCleanupProcessesGone(t, pids)
	// The recorded parent is the local removal command owned by the
	// cancellable executor; signal zero is an existence probe.
	if len(pids) == 0 {
		t.Fatal("the removal command recorded no process ids")
	}
	if err := existenceProbe(pids[0]); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("probing the removal command's parent = %v, want ESRCH", err)
	}
	stopped := resumeDurableRecord(t, id)
	if stopped == nil {
		t.Fatalf("session %s has no durable record", id)
	}
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("session state = %v, want Stopped", stopped.State)
	}
	if stopped.Target == nil {
		t.Fatal("the interrupted cleanup dropped the retained target")
	}
	if stopped.LastError != nil {
		t.Fatalf("the interrupted cleanup recorded a failure: %v", *stopped.LastError)
	}
	if _, err := os.Stat(filepath.Join(root, "volume")); err != nil {
		t.Fatalf("the retained workspace volume is gone: %v", err)
	}
}

// Keep the repository in the parent test's directory across both daemon processes.
type cleanupRepository string

func (r cleanupRepository) TempDir() string { return string(r) }

func TestRetiredCloneRemovalSurvivesHandoff(t *testing.T) {
	skipLocalBareOnWindows(t)
	root, phase, child := resumeDeferredCleanupTest(t, "handoff", "recovery")
	if !child {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), deferredCleanupTestTimeout)
	defer cancel()
	id := resumeDeferredCleanupSession
	repo := filepath.Join(root, "repository")
	clone := filepath.Join(repo, ".mj", "clones", id)
	sentinel := filepath.Join(clone, "replacement")
	if phase == "recovery" {
		state := testRuntimeStateLoadingTheStore(t)
		paths, err := store.ListPendingTreeRemovals()
		resumeMust(t, err)
		if len(paths) != 1 {
			t.Fatalf("pending removals = %v", paths)
		}
		resumeMust(t, state.runTreeRemovals(ctx, paths, func(ctx context.Context, path string) error {
			defer cancel()
			return removeRetiredTree(ctx, path)
		}))
		if _, err := os.Lstat(paths[0]); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("retired tree survived: %v", err)
		}
		paths, err = store.ListPendingTreeRemovals()
		resumeMust(t, err)
		if len(paths) != 0 {
			t.Fatalf("pending removals = %v", paths)
		}
		_, err = os.Stat(sentinel)
		resumeMust(t, err)
		// A Resume can be creating a clone when the last tree goes.
		resumeMust(t, os.RemoveAll(clone))
		last := filepath.Join(filepath.Dir(clone), ".removing-last")
		resumeMust(t, os.Mkdir(last, 0700))
		resumeMust(t, store.RecordTreeRemoval(last))
		resumeMust(t, removeRetiredTree(t.Context(), last))
		resumeMust(t, os.Mkdir(clone, 0700))
		return
	}
	resumeMust(t, os.Mkdir(repo, 0700))
	session := controller.ManagedCloneSession(controller.CommittedRepository(cleanupRepository(repo)), id)
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, id)}
	archive := controller.WriteCheckpointGateArchive(root, id, 7)
	session.Checkpoint = &archive
	loaded := controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	loaded.Config.Targets[session.TargetTemplateID] = core.TargetTemplateLocalBare{}
	loaded.State.Sessions.Insert(id, session)
	resumeMust(t, loaded.Config.Save())
	controller.PersistControllerFixture(&loaded)
	resumeMust(t, store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
		_, err := loaded.DestroyAfterVerifiedCheckpointWith(ctx, id, &archive, core.ProcessExecutor{}, store.SaveLifecycleSession)
		return err
	}))
	state := testRuntimeStateLoadingTheStore(t)
	shutdown := newCancellationToken(context.Background())
	started := make(chan string, 1)
	// A real filesystem walk cannot observe shutdown until it returns.
	blocked := resultTask(func() error {
		return state.runTreeRemovals(shutdown, nil, func(_ context.Context, path string) error {
			started <- path
			<-ctx.Done()
			return ctx.Err()
		})
	})
	select {
	case path := <-started:
		if !strings.HasPrefix(path, filepath.Join(filepath.Dir(clone), ".removing-"+id+"-")) {
			t.Fatalf("unexpected removal path %s", path)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// A stalled tree must not hold up the next one.
	resumeMust(t, controller.RetiredTrees.Send("next"))
	select {
	case path := <-started:
		if path != "next" {
			t.Fatalf("unexpected removal path %s", path)
		}
	case <-ctx.Done():
		t.Fatal("the blocked removal held up the next one")
	}
	stopped := resumeDurableRecord(t, id)
	if stopped == nil || stopped.State != core.SessionStateStopped || stopped.Target != nil {
		t.Fatalf("expected a stopped session without a target: %+v", stopped)
	}
	projection, _, err := state.RuntimeProjection()
	resumeMust(t, err)
	if !verdictOf(t, &projection, id).Resume.Offered() {
		t.Fatal("Resume unavailable during deletion")
	}
	resumeMust(t, os.Mkdir(clone, 0700))
	resumeMust(t, os.WriteFile(sentinel, nil, 0600))
	metadata := testMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	_, err = handleAction(ctx, client.DaemonActionPrepareUpgrade{}, &metadata, state, shutdown)
	resumeMust(t, err)
	if shutdown.Err() == nil {
		t.Fatal("handoff blocked by deletion")
	}
	cancel()
	result, err := blocked.Join(t.Context())
	resumeMust(t, err)
	resumeMust(t, result.Err)
}

func TestInterruptedCloneRenameLeavesOriginalAlone(t *testing.T) {
	root, phase, child := resumeDeferredCleanupTest(t, "record", "recovery")
	if !child {
		return
	}
	installIsolatedWriter(t)
	clone := filepath.Join(root, "clone")
	if phase == "record" {
		resumeMust(t, os.Mkdir(clone, 0700))
		path := filepath.Join(root, ".removing-clone-unused")
		resumeMust(t, store.RecordTreeRemoval(path))
		return
	}
	paths, err := store.ListPendingTreeRemovals()
	resumeMust(t, err)
	if len(paths) != 1 {
		t.Fatalf("pending removals = %v", paths)
	}
	resumeMust(t, removeRetiredTree(t.Context(), paths[0]))
	paths, err = store.ListPendingTreeRemovals()
	resumeMust(t, err)
	if len(paths) != 0 {
		t.Fatalf("pending removals = %v", paths)
	}
	_, err = os.Stat(clone)
	resumeMust(t, err)
}

func checkCleanupNotices(t *testing.T, state *RuntimeState, id string, want int) {
	t.Helper()
	// The waiter removes the lifecycle after publishing any passing notice.
	pollDaemonTest(t, 30*time.Second, "cleanup waiter completion", func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[id] == nil })
	})
	notices, err := store.LoadSessionNotices(id)
	resumeMust(t, err)
	if len(notices) != want || (want == 1 && !strings.Contains(notices[0].Text, "cleanup failed")) {
		t.Errorf("conversation notices = %+v, want %d cleanup failures", notices, want)
	}
	if got := noticeTexts(state); len(got) != 0 {
		t.Errorf("unexpected passing notices: %v", got)
	}
}

func TestDeferredCleanupFailureReportedOnce(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("deferred-cleanup", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	state := testRuntimeStateLoadingTheStore(t)
	resumeMust(t, loaded.Config.Save())
	// Fail the cleanup's controller load while allowing the final reload.
	state.controllerLoader = func() (controller.Controller, error) { return loaded, nil }
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0600))
	result, err := state.startDeferredCleanup(t.Context(), session.ID)
	resumeMust(t, err)
	if _, err := waitLifecycleOutcome(t.Context(), result); err == nil {
		t.Fatal("cleanup succeeded with invalid config")
	}
	checkCleanupNotices(t, state, session.ID, 1)
}

func TestDeferredCleanupHandoffReloadFailureIsSilent(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("cleanup-handoff", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	state := testRuntimeStateLoadingTheStore(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("reload failed during handoff")
	}
	// Hold cleanup at its live sync checkpoint until shutdown interrupts it.
	guard, turn, ok := state.sessionManager.SessionGate.ProjectMemorySyncSlot(session.ID).StartTurn()
	if !ok {
		t.Fatal("live sync slot busy")
	}
	result, err := state.startDeferredCleanup(t.Context(), session.ID)
	resumeMust(t, err)
	select {
	case <-turn.Done():
	case <-time.After(30 * time.Second):
		guard.Release()
		t.Fatal("cleanup never reached its checkpoint")
	}
	interrupted := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[session.ID].interruptForShutdown() })
	guard.Release()
	if !interrupted {
		t.Fatal("cleanup did not yield to shutdown")
	}
	waitLifecycleDone(t, t.Context(), result)
	checkCleanupNotices(t, state, session.ID, 0)
}

// A destroy takes over a deferred cleanup whose removal command hangs: it
// stops the command, the stopped record stays as it was, and the destroy's
// own teardown removes the session.
func TestForceDestructionInterruptsHungDeferredCleanup(t *testing.T) {
	skipLocalBareOnWindows(t)
	root, _, child := resumeDeferredCleanupTest(t, "destroy")
	if !child {
		return
	}
	installIsolatedWriter(t)
	logs := captureLifecycleLogs(t)
	state, upgrades := resumeStartDeferredCleanupTest(t, root)
	defer func() { resumeMust(t, upgrades.Shutdown(t.Context())) }()
	id := resumeDeferredCleanupSession
	result, err := state.startDeferredCleanup(t.Context(), id)
	resumeMust(t, err)
	defer result.Close()
	checkDestroyHungCleanup(t, state, id, core.SessionStateStopped, logs, resumeWaitForCleanupRemoval(t, root, result.Clone()))
}

// A destroy takes over a failed start whose cleanup hangs, whether the
// cleanup is its own lifecycle or the rollback of a create that failed or
// was cancelled.
func TestForceDestructionInterruptsHungStartupCleanup(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("Hung cleanup")
	resumeMust(t, err)
	for i, name := range []string{"startup", "failed create", "cancelled create"} {
		t.Run(name, func(t *testing.T) {
			logs := captureLifecycleLogs(t)
			id := strings.Repeat(strconv.Itoa(i+1), 32)
			root := t.TempDir()
			workerRoot := filepath.Join(root, id)
			resumeMust(t, os.Mkdir(workerRoot, 0700))
			marker := filepath.Join(root, "stopping")
			core.InstallScriptOnlyFake(workerRoot, "hel", `#!/bin/sh
marker=`+core.PosixQuote(marker)+`
if [ "$2" = stop ] && [ ! -f "$marker" ]; then
 echo $$ > "$marker"
 exec sleep 600
fi
exit 0
`)
			record := runtimeTestSession(id, workspace.ID, core.SessionStateProvisioning)
			if name == "startup" {
				record.State = core.SessionStateStartupCleanup
			}
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
			if name == "startup" {
				resumeMust(t, store.SaveSession(&record))
			} else {
				resumeMust(t, store.SaveNewSession(&record, nil, nil, false))
				has, err := store.HasSessionCreateIntent(id)
				resumeMust(t, err)
				if !has {
					t.Fatal("missing initial create intent")
				}
			}
			state := testRuntimeStateLoadingTheStore(t)
			ctx := t.Context()
			if name == "startup" {
				resumeMust(t, state.startStartupCleanup(ctx, id, &cleanupRetry{}))
			} else {
				// The missing profile fails the create before commit.
				result, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindCreate, func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
					if name == "cancelled create" && !control.RequestCancel("person cancelled the create") {
						return nil, errors.New("the cancel was refused")
					}
					return state.runAdmittedCreate(ctx, id, control.Cancelled, control, createInputs{}, false, time.Now())
				})
				resumeMust(t, err)
				defer result.Close()
			}
			var pid uint64
			pollDaemonTest(t, parkTestTimeout, "the cleanup to stop the worker", func() bool {
				data, _ := os.ReadFile(marker)
				pid, _ = strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
				return pid != 0
			})
			checkDestroyHungCleanup(t, state, id, core.SessionStateStartupCleanup, logs, []uint32{uint32(pid)})
		})
	}
}

func checkDestroyHungCleanup(t *testing.T, state *RuntimeState, id string, want core.SessionState, logs *lifecycleLogBuffer, pids []uint32) {
	t.Helper()
	state.forceDestroyPreemptTimeout = 200 * time.Millisecond
	checkRecord := func() *core.SessionRecord {
		t.Helper()
		record := resumeDurableRecord(t, id)
		has, err := store.HasSessionCreateIntent(id)
		resumeMust(t, err)
		if record == nil || record.State != want || record.Target == nil || has {
			t.Fatalf("want %v with retained target and no create intent, got %+v, intent %v", want, record, has)
		}
		return record
	}
	before := checkRecord()
	control := withOwner(state, func(owner *runtimeStateOwner) LifecycleControl { return owner.lifecycle[id].control })
	// Pause between preemption and teardown to inspect what destroy inherits.
	resumeMust(t, state.preemptActiveLifecycle(t.Context(), id))
	resumeWaitForCleanupProcessesGone(t, pids)
	if !control.commandsInterrupted() || control.StoppedForShutdown() {
		t.Fatal("expected command interruption by destroy alone")
	}
	after := checkRecord()
	if !reflect.DeepEqual(before.LastError, after.LastError) {
		t.Fatal("interrupted cleanup changed the diagnostic")
	}
	resumeMust(t, state.ForceDestroySession(t.Context(), id, controller.BranchDispositionKeep))
	if resumeDurableRecord(t, id) != nil {
		t.Fatal("destroy left the session behind")
	}
	intents, err := store.LoadSessionCreateIntents()
	resumeMust(t, err)
	if len(intents) != 0 || len(state.ActiveLifecycles()) != 0 {
		t.Fatalf("remaining intents %v, active lifecycles %v", intents, state.ActiveLifecycles())
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, id) && (strings.Contains(line, "yielded to the replacement daemon") || strings.Contains(line, "level=ERROR")) {
			t.Error(line)
		}
	}
}
