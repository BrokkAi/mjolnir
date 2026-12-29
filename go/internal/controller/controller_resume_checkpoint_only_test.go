//go:build !windows

package controller

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Interrupted cancellation can leave an open checkpoint relay on a retained
// target. A held account prevents harness replacement, so Resume cannot
// publish Running even though the relay answers every sync.
func TestResumeCheckpointOnlyWorkerRequiresHarnessReplacement(t *testing.T) {
	checkResumeCheckpointOnly(t, true)
}

func TestResumeCheckpointOnlyWorkerStartsHarness(t *testing.T) {
	checkResumeCheckpointOnly(t, false)
}

func checkResumeCheckpointOnly(t *testing.T, held bool) {
	t.Helper()
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	t.Setenv(core.LatchCheckpointOnly, "1")
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	tbSeedSessionError(t, &fixture, ctlStr("interrupted cancellation"))

	const id = core.LatchRelaySession
	ctx := t.Context()
	admission := store.SessionAdmission(id)
	defer admission.Release()
	owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
	requireNoError(t, err)
	defer owner.Release()
	recorder := newRestartCheckpointExecutor()
	recorder.executeWithStdin = core.ProcessExecutor{}.ExecuteWithStdin
	executor := &idleRecoveryExecutor{fenceFixtureExecutor: newFenceFixtureExecutor(t, recorder)}
	executor.publishFiles = true
	var holds AccountHolds
	if held {
		holds = AccountHolds(func(profile string) (l10n.Message, bool) {
			return l10n.Msg("run `mj quota --profile %s`", profile), true
		})
	} else {
		requireNoError(t, os.Symlink(relayRoot, filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")))
		installLatchRestartWorker(t)
	}
	c := &fixture.Controller
	_, repairErr := c.repairExistingEnvironment(owner.Scope(ctx), id, retainedWorkerLive{}, resumeRepair{}, executor, LifecycleWorker{}, holds)
	saved, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	if !held {
		commands := recorder.purposes()
		stop := slices.Index(commands, "stop Mjolnir worker daemon")
		start := slices.Index(commands, "start detached Mjolnir worker")
		if repairErr != nil || saved.State != core.SessionStateRunning || stop < 0 || start <= stop || !slices.Equal(executor.modes, []core.WorkerRunMode{core.WorkerRunModeHarness}) {
			t.Fatalf("Resume: err=%v state=%v modes=%v commands=%v", repairErr, saved.State, executor.modes, commands)
		}
		return
	}
	if !isAccountHold(repairErr) || saved.State != core.SessionStateError || saved.Target == nil {
		t.Fatalf("Resume with checkpoint-only worker and held account: err=%v state=%v retained=%t", repairErr, saved.State, saved.Target != nil)
	}
}
