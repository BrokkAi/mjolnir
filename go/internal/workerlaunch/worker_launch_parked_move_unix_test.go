//go:build unix

package workerlaunch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Refreshing a retained worker's profile must leave its last launch intact
// until publication can check the Move receipts. A legacy root has no other
// copy of the handoff.
func TestProfileRestagingKeepsAStartedParkedMoveInTheSettings(t *testing.T) {
	const marker = "MJ_TEST_PARKED_MOVE_RESTAGING"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()

	t.Run("legacy", func(t *testing.T) { restageParkedMove(t, strings.Repeat("7", 32), false) })
	t.Run("fenced", func(t *testing.T) { restageParkedMove(t, strings.Repeat("8", 32), true) })
}

func restageParkedMove(t *testing.T, id string, fenced bool) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	workerLaunchMkdirAll(t, source)
	workerLaunchWriteFile(t, filepath.Join(source, "config.toml"), "model = \"new\"\n")
	workerLaunchWriteFile(t, filepath.Join(source, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
	config := core.DefaultConfig().WithLocalTargets()
	codex := core.NewHarnessProfile(core.HarnessKindCodex, source)
	config.Profiles["codex"] = codex
	root := filepath.Join(dir, id)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	session := store.CheckpointTestSession(id)
	session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
	session.NativeSessionID = nil
	session.NoProjectMemory = true
	session.ProjectDirectory = &dir
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "localhost"
	workerLaunchMust(t, store.SaveSession(&session))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())

	stage := func(kind workerstaging.WorkerFilePreparationKind) StagedWorkerProfile {
		t.Helper()
		var staged StagedWorkerProfile
		var err error
		store.WorkerTestScope(context.Background(), id, func(ctx context.Context) struct{} {
			_, staged, err = StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, core.ProcessExecutor{},
				workerstaging.WorkerFilePreparation{Kind: kind}, workerstaging.LaunchHistoryStored{}, nil)
			return struct{}{}
		})
		workerLaunchMust(t, err)
		return staged
	}
	publish := func(settings []byte, operationID string) {
		t.Helper()
		record := workerLaunchValue[worker.LaunchRecord](t)(worker.ReadLaunchRecord(root))
		digest := sha256.Sum256(settings)
		result, err := worker.PublishSettingsLaunch(root, record.Revision, record.State, operationID, core.WorkerBuildID(), settings, hex.EncodeToString(digest[:]))
		workerLaunchMust(t, err)
		if result != worker.LaunchPublished {
			t.Fatalf("publish %s: %s", operationID, result)
		}
	}
	parkedMove := func(path string) *core.ParkedMoveLaunch {
		t.Helper()
		var launch core.WorkerLaunchConfig
		workerLaunchMust(t, json.Unmarshal(workerLaunchReadFile(t, path), &launch))
		return launch.ParkedMove
	}

	// The destination's first launch carries the Move; its worker accepts the
	// launch and writes the started receipt, then dies.
	installed := stage(workerstaging.WorkerFilePreparationInstall)
	var first core.WorkerLaunchConfig
	workerLaunchMust(t, json.Unmarshal(installed.Settings, &first))
	move := core.ParkedMoveLaunch{OperationID: "restaged-move", PromptContext: new("handoff")}
	first.ParkedMove = &move
	body, err := json.Marshal(first)
	workerLaunchMust(t, err)
	settings := filepath.Join(root, core.CurrentWorkerSettingsName(fenced))
	if fenced {
		publish(body, "worker-owner-destination")
		record := workerLaunchValue[worker.LaunchRecord](t)(worker.ReadLaunchRecord(root))
		owner := workerLaunchValue[*worker.WorkerRootOwner](t)(worker.WorkerRootOwnerAcquire(root))
		result, err := owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
		owner.Release()
		workerLaunchMust(t, err)
		if result != worker.LaunchDidAccept {
			t.Fatalf("accept destination launch: %s", result)
		}
	} else {
		workerLaunchWriteFile(t, settings, string(body))
	}
	relay := workerLaunchValue[*worker.DurableRelay](t)(worker.DurableRelayOpenForHarnessWithParkedMove(root, id, core.PackageVersion, core.HarnessKindCodex, nil, &move))
	err = relay.BeginPendingParkedMove()
	relay.Shutdown()
	workerLaunchMust(t, err)

	if parkedMove(settings) == nil {
		t.Fatal("the destination's settings lost the Move before restaging")
	}

	restaged := stage(workerstaging.WorkerFilePreparationRefreshProfile)
	if got := parkedMove(settings); got == nil || got.OperationID != move.OperationID {
		t.Errorf("profile refresh overwrote the pending Move: %+v", got)
	}
	publish(restaged.Settings, "worker-owner-restart")
	record := workerLaunchValue[worker.LaunchRecord](t)(worker.ReadLaunchRecord(root))
	for _, path := range []string{filepath.Join(root, core.FencedWorkerSettingsFile), record.BootInputs} {
		if got := parkedMove(path); got == nil || got.OperationID != move.OperationID || got.PromptContext == nil || *got.PromptContext != "handoff" {
			t.Errorf("after publication, %s carries %+v, want %+v", filepath.Base(path), got, move)
		}
	}
}
