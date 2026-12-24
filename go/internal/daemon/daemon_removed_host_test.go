package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The host name cannot resolve, so every command for it fails without a server.
const goneHostConfig = "[machines.gone]\nkind = \"ssh\"\nhost = \"gone.invalid\"\n"

func writeGoneHostConfig(t *testing.T, machines string) {
	t.Helper()
	resumeMust(t, os.MkdirAll(filepath.Dir(core.ConfigPath()), 0o755))
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"+machines), 0o600))
}

func goneHostSession(t *testing.T, id string, state core.SessionState) core.SessionRecord {
	t.Helper()
	machine, err := core.NewMachineID("gone")
	resumeMust(t, err)
	session := runtimeTestSession(id, core.DefaultWorkspaceID, state)
	session.TargetTemplateID = "gone"
	session.MachineID = &machine
	session.Target = core.TargetLocatorSshPodman{Host: "gone.invalid", ContainerID: "container-" + id, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	return session
}

// Hard-won: #2418: every hourly pass tried again to stop workers of closed children on hosts that were gone.
func TestArchiveSettlesClosedBorrowersOfAnUnreachableHost(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	writeGoneHostConfig(t, goneHostConfig)
	parent := goneHostSession(t, "11111111111111111111111111111111", core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	const closedID, leftoverID = "22222222222222222222222222222222", "33333333333333333333333333333333"
	for _, id := range []string{closedID, leftoverID} {
		child := parent
		child.ID = id
		target := parent.Target.(core.TargetLocatorSshPodman)
		target.BorrowedFrom = &parent.ID
		child.Target = target
		child.UpdatedAt = "2000-01-01T00:00:00Z"
		resumeRegisterSubagent(t, &child, runtimeTestSubagent(id, parent.ID), false)
		child.State = core.SessionStateStopped
		// A close that stopped the worker gave up the target. One whose
		// cleanup failed kept it.
		if id == closedID {
			child.Target = nil
		}
		resumeMust(t, store.SaveLifecycleSessionWithCloseKind(&child, core.CloseKindClose))
	}
	state := testRuntimeStateLoadingTheStore(t)

	archived, err := state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	if archived != 1 || resumeDurableRecord(t, closedID) != nil {
		t.Fatalf("archived %d sessions, want the closed borrower", archived)
	}
	leftover := resumeDurableRecord(t, leftoverID)
	if leftover == nil || leftover.State != core.SessionStateStopped || leftover.Target == nil || leftover.FailureKind() != core.SessionFailureDeferredCleanup {
		t.Fatalf("a worker that could not be stopped = %+v, want its cleanup deferred", leftover)
	}
	archived, err = state.archiveAgedSessions(t.Context(), 1)
	resumeMust(t, err)
	if again := resumeDurableRecord(t, leftoverID); archived != 0 || again == nil || again.UpdatedAt != leftover.UpdatedAt {
		t.Fatalf("the next pass tried the same host again: archived %d, record %+v", archived, again)
	}
}
