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
