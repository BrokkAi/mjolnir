//go:build unix

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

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
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Message() != want || !strings.Contains(result.Message, want) || strings.Contains(result.Message, "--without-checkpoint") {
		t.Fatalf("close failure = %q", errorChainText(err))
	}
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
