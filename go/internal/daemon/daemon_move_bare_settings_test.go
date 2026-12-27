package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// A Move from a container to a new environment on a bare target drops the saved
// container settings when the destination takes over: a Move that ends before
// that leaves them saved and says nothing, and the line survives a daemon that
// ends at any point after acceptance.
//
// Hard-won: #2491: a daemon that ended between acceptance and capture lost the line, and a failed Move lost the settings.
func TestMoveToANewBareEnvironmentDropsContainerSettingsWhenTheDestinationTakesOver(t *testing.T) { //nolint:tparallel // the defers run only in the serial child; the parent runs parallel subtests
	skipLocalBareOnWindows(t)
	const marker = "MJ_BARE_SETTINGS_FLOW"
	flows := []string{"destination ready", "target removed", "target now a container", "cancelled", "failed"}
	flow, isChild := os.LookupEnv(marker)
	if !isChild {
		for _, flow := range flows {
			t.Run(flow, func(t *testing.T) {
				t.Parallel()
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, "TestMoveToANewBareEnvironmentDropsContainerSettingsWhenTheDestinationTakesOver")).
					Env(marker, flow).
					IsolatedStore(t.TempDir()).
					Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()))
			})
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	container := installStandInContainer(t)
	fixture := controller.TestFixturesInPlaceFixtureInContainer(core.HarnessKindCodex, core.HarnessKindCodex, container)
	defer fixture.Drop()
	ctl := &fixture.Controller
	ctl.Config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	origin := filepath.Join(fixture.Directory, "origin.git")
	store.TestGit(fixture.Directory, []string{"clone", "-q", "--bare", fixture.Checkout, origin})
	store.TestGit(fixture.Checkout, []string{"remote", "set-url", "origin", origin})
	ctl.Config.Bundles["project"] = store.LocalBundle(fixture.Checkout)
	moveSessionMust(t, ctl.Config.Save())
	workspace, err := core.NewContainerWorkspace(core.LatchRelaySession)
	moveSessionMust(t, err)
	// Move refuses a source whose checkout is gone.
	moveSessionMust(t, os.MkdirAll(filepath.Join(container, filepath.FromSlash(workspace), ctl.Config.Bundles["project"].Primary().Destination), 0o777))
	record := *ctl.State.Sessions.Index(core.LatchRelaySession)
	record.ContainerWorkspace, record.ProjectDirectory = &workspace, nil
	record.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	record.AdditionalMounts = []core.AdditionalMount{{Source: "/saved/library", Destination: "/library", Access: core.MountAccessRo}}
	moveSessionMust(t, store.SaveSession(&record))
	ctl.State.Sessions.Insert(record.ID, record)

	// The stand-in container has no worker to inventory the checkout with, so
	// the source's harness is not ready, which skips that check.
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	moveSessionMust(t, os.WriteFile(filepath.Join(relayRoot, "test-native-not-ready"), []byte("not ready"), 0o666))
	channels := controller.StartSourceRelayManager(ctx, relayRoot)
	catalog := profilecatalog.NewProfileCatalog(ctx)
	executor := moveSessionRecordingExecutor()
	bare := "local-bare"
	preparation, err := ctl.PrepareMoveSessionControlled(ctx, catalog, core.MoveSelection{SessionID: record.ID, TargetTemplateID: &bare, ClearResourceAllocation: true, SkipKeepPaths: []string{}}, executor, nil, nil)
	moveSessionMust(t, err)
	wire, err := json.Marshal(preparation)
	moveSessionMust(t, err)
	const droppedNotice = "This session's saved size and attached directories /saved/library don't apply on a bare target and were dropped."
	var consent core.MovePreparation
	moveSessionMust(t, json.Unmarshal(wire, &consent))
	const previewNotice = "This Move drops this session's saved size and attached directories /saved/library, which don't apply on a bare target."
	if consent.DroppedSettings != previewNotice {
		t.Fatalf("Move preparation dropped settings = %q", consent.DroppedSettings)
	}
	admission := store.SessionAdmission(record.ID)
	outcome, err := ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, core.MoveSessionRequest{Preparation: consent, AcknowledgeInterruption: true}, nil, executor, &channels.Control, func() {
		switch flow {
		case "destination ready", "target removed", "target now a container":
			executor.Shutdown.Store(true)
			executor.Cancelled.Store(true)
		case "cancelled":
			executor.Cancelled.Store(true)
		case "failed":
			purpose := ""
			executor.FailPurpose = &purpose
		}
	}, controller.LifecycleWorker{}, nil)
	moveSessionMust(t, err)
	want := "interrupted"
	if flow == "cancelled" || flow == "failed" {
		want = flow
	}
	if outcome.Outcome != want {
		t.Fatalf("outcome = %+v, want %s", outcome, want)
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))

	expect := func(size core.SessionResourceAllocation, mounts []core.AdditionalMount, notices ...store.SessionNotice) {
		t.Helper()
		stored := moveSessionLoadSession(t)
		queued, err := store.LoadSessionNotices(record.ID)
		moveSessionMust(t, err)
		for index := range queued {
			queued[index].Words = nil
		}
		if stored.ResourceAllocation != size || len(stored.AdditionalMounts) != len(mounts) || len(queued)+len(notices) != 0 && !reflect.DeepEqual(queued, notices) {
			t.Fatalf("stored %+v, %+v and %+v, want %+v, %+v and %+v", stored.ResourceAllocation, stored.AdditionalMounts, queued, size, mounts, notices)
		}
	}
	if want != "interrupted" {
		expect(record.ResourceAllocation, record.AdditionalMounts)
		return
	}
	operation := moveSessionLoadMove(t)
	if operation.RecoverySession != nil || operation.Phase != core.MovePhaseCapturing {
		t.Fatalf("the daemon did not end before the capture: %+v", operation)
	}

	// The next daemon captures the session it loads and starts the destination,
	// and ends before the destination takes over.
	source := moveSessionLoadSession(t)
	operation.RecoverySession = &source
	operation.Phase = core.MovePhaseDestinationStarting
	moveSessionMust(t, store.SaveMoveOperation(&operation))
	environment, err := store.SessionEnvironment(record.ID)
	moveSessionMust(t, err)
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	moveSessionMust(t, err)
	moveSessionMust(t, store.FinishEnvironmentRetirement(environment.ID))
	destination := source
	destination.TargetTemplateID = bare
	destination.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), record.ID)}
	destination.TargetRuntime = nil
	destination.State = core.SessionStateProvisioning
	moveSessionMust(t, store.SaveSession(&destination))
	destination.State = core.SessionStateRunning
	moveSessionMust(t, store.SaveLifecycleSession(&destination))

	// Recovery adopts the destination that runs, whatever its target is now.
	switch flow {
	case "target removed":
		delete(ctl.Config.Targets, bare)
	case "target now a container":
		ctl.Config.Targets[bare] = ctl.Config.Targets[record.TargetTemplateID]
	}
	moveSessionMust(t, ctl.Config.Save())
	next, err := controller.ControllerLoad()
	moveSessionMust(t, err)
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	moveSessionMust(t, err)
	line := store.SessionNotice{
		CommandID: operation.OperationID + "-settings-notice", SessionID: record.ID,
		Text: droppedNotice,
	}
	// Queue admission fails without a worker, so every recovery stops after
	// the destination has taken over. The line is queued once.
	for range 2 {
		_, err = next.RecoverMoveManagedControlled(ctx, &admission, moveSessionLoadMove(t), core.ProcessExecutor{}, &manager.Control, controller.LifecycleWorker{})
		moveSessionMust(t, err)
		if !moveSessionLoadMove(t).QueueAdmissionStarted {
			t.Fatalf("the destination did not take over: %+v", moveSessionLoadMove(t))
		}
		expect(nil, nil, line)
		if taken := next.State.Sessions.Index(record.ID); taken.ResourceAllocation != nil || len(taken.AdditionalMounts) != 0 {
			t.Fatalf("the running daemon still holds %+v and %+v", taken.ResourceAllocation, taken.AdditionalMounts)
		}
	}
	moveSessionMust(t, manager.Shutdown.Shutdown(ctx))
}
