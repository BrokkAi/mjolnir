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
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// deferredCleanupTestTimeout bounds every wait of this test, so a cleanup
// that never settles fails the test instead of hanging it.
const deferredCleanupTestTimeout = 60 * time.Second

// Hard-won: #1628: daemon handoff waited for deferred storage removal before cancelling it.
func TestDeferredCleanupYieldsHandoffReapsRemovalAndRetriesOnStartup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
		if active.Kind != client.RuntimeLifecycleKindCleanup {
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
	for _, pid := range pids {
		if client.ProcessIsAlive(pid) {
			t.Fatalf("process %d of the removal command survived the shutdown", pid)
		}
	}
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
