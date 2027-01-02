//go:build unix

package daemon

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Both actions permanently close this child, but only Suspend accepts --history-only.
func TestChildDryRunMissingCheckoutAdvice(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const child = "84296e42d46364080fb92a03e559d111"
	parent := runtimeTestSession("parent-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	record := runtimeTestSession(child, parent.WorkspaceID, core.SessionStateRunning)
	dir := t.TempDir()
	clone := filepath.Join(dir, ".mj", "clones", child)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, child)}
	record.ProjectDirectory = &clone
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: dir, SourceRepository: dir,
		WorktreeRoot: clone, Branch: "main", Target: core.ManagedWorktreeTargetLocal{},
	}
	relation := runtimeTestSubagent(child, parent.ID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, &record, relation, true)

	backend := closeDryRunBackend(delegationExports{testRuntimeStateLoadingTheStore(t)})
	response := closeDryRunResponse(t, backend, child, "close-missing")
	encoded, err := json.Marshal(response["preflight"])
	if err != nil {
		t.Fatal(err)
	}
	var closePreview core.SuspendPreflight
	if err := json.Unmarshal(encoded, &closePreview); err != nil {
		t.Fatal(err)
	}
	suspend, err := backend.SuspendPreflight(t.Context(), child, true, false, false, true)
	if err != nil || suspend.Failed {
		t.Fatalf("Suspend dry run failed: %v, %v", err, suspend.Err)
	}
	for _, preview := range []core.SuspendPreflight{closePreview, suspend.Value} {
		if len(preview.Blockers) != 1 || preview.Blockers[0].Kind != core.SuspendBlockerMissingManagedCheckout {
			t.Fatalf("missing checkout blockers = %+v", preview.Blockers)
		}
	}
	checkCloseAdvice(t, closePreview.Blockers[0].Remedy)
	if advice := suspend.Value.Blockers[0].Remedy; !strings.Contains(advice, "--history-only") {
		t.Fatalf("Suspend remedy = %q", advice)
	}
}

func checkCloseAdvice(t *testing.T, advice string) {
	t.Helper()
	if advice == "" || strings.Contains(strings.ToLower(advice), "suspend") ||
		strings.Contains(advice, "--history-only") || strings.Contains(advice, "--without-checkpoint") {
		t.Fatalf("unexpected Close advice = %q", advice)
	}
}

// A parent closing an environment-owning child is not offered the Suspend-only --without-checkpoint.
func TestOldCheckpointWorkerUpgradeRefusalDuringClose(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "old_checkpoint_worker_upgrade_refusal_during_close") {
		return
	}
	live, child := liveEnvironmentOwningChildOnAnOldWorker(t)
	backend := NewApiBackend(live.channels.Control.Client(), noSessionStates, delegationExports{live.state})
	request := core.SubagentToolRequest{
		RequestID: "close-old-worker",
		Action:    core.SubagentToolActionCloseAgent{ChildSessionID: child.ID},
	}
	result, err := backend.executeSubagentToolPreparedOutcome(liveTimeout(t, 60*time.Second), oldWorkerParentID, request, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	const want = "Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure."
	if !result.IsError {
		t.Fatalf("close succeeded: %s", result.Message)
	}
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Message() != want || !strings.Contains(result.Message, want) {
		t.Fatalf("close failure = %q", errorChainText(err))
	}
	checkCloseAdvice(t, result.Message)
	// The published failure gives the advice to retry once.
	if !strings.Contains(result.Message, want+" Follow this guidance, then retry the action. Reference ") {
		t.Fatalf("published close failure = %q", result.Message)
	}
	liveMust(t, live.channels.Shutdown.Shutdown(t.Context()))
}

// A person's Suspend of an environment-owning child closes it for good, as
// the parent's close does, but `mj suspend` accepts --without-checkpoint for
// it, so the refusal offers it. The old worker cannot refuse a busy
// session atomically, so this Suspend interrupts, as the close does.
func TestOldCheckpointWorkerUpgradeRefusalDuringChildSuspend(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "old_checkpoint_worker_upgrade_refusal_during_child_suspend") {
		return
	}
	live, child := liveEnvironmentOwningChildOnAnOldWorker(t)
	err := live.state.SuspendSessionWithConsent(liveTimeout(t, 60*time.Second), child.ID, core.SuspendConsent{Interrupt: true})
	const want = "Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure, or pass --without-checkpoint to skip the checkpoint."
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Message() != want {
		t.Fatalf("suspend refusal = %q\nwant %q\nfailure = %v", refusal.Message(), want, err)
	}
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	// The published failure gives the advice to retry once.
	if published := liveSession(t, &loaded.State, child.ID).LastError; published == nil || !strings.Contains(*published, want+" Follow this guidance, then retry the action. Reference ") {
		t.Fatalf("published suspend failure = %v", published)
	}
	liveMust(t, live.channels.Shutdown.Shutdown(t.Context()))
}

const oldWorkerParentID = "0123456789abcdef0123456789abcdef"

// liveEnvironmentOwningChildOnAnOldWorker makes the stand-in relay's session
// an orchestrator child that owns its environment, under a running parent.
// Its worker cannot be upgraded for live sync.
func liveEnvironmentOwningChildOnAnOldWorker(t *testing.T) (*liveParent, *core.SessionRecord) {
	t.Helper()
	installIsolatedWriter(t)
	live := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)
	child, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	liveMust(t, err)
	parent := runtimeTestSession(oldWorkerParentID, child.WorkspaceID, core.SessionStateRunning)
	liveMust(t, store.SaveSession(&parent))
	relation := runtimeTestSubagent(child.ID, oldWorkerParentID)
	relation.Orchestrator = true
	resumeRegisterSubagent(t, child, relation, true)
	return live, child
}
