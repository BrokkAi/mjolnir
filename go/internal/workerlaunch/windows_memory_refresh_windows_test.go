//go:build windows

package workerlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsRefreshAndCandidateStageProjectMemory(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_MEMORY_REFRESH"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const id = "01666666666666666666666666666666"
	base := t.TempDir()
	root := filepath.Join(base, "workers", id)
	project := filepath.Join(base, "project")
	profileHome := filepath.Join(base, "profile")
	for _, dir := range []string{root, project, profileHome} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(profileHome, "config.toml"), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"test-key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	session := store.CheckpointTestSession(id)
	session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
	session.NativeSessionID = nil
	session.ProjectDirectory = &project
	session.TargetTemplateID = "localhost"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	var previousSequence string
	for _, preparation := range []workerstaging.WorkerFilePreparation{
		{Kind: workerstaging.WorkerFilePreparationRefreshProfile},
		{Kind: workerstaging.WorkerFilePreparationStageCandidate, OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate", WorkerProtocol: core.RelayProtocolVersion},
	} {
		var launch *core.WorkerLaunchConfig
		var staged StagedWorkerProfile
		store.WorkerTestScope(context.Background(), id, func(ctx context.Context) struct{} {
			launch, staged, err = StageWorkerFilesFor(ctx, &config, &state, id, backend, root, core.ProcessExecutor{}, preparation, workerstaging.LaunchHistoryStored{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return struct{}{}
		})
		if preparation.Kind == workerstaging.WorkerFilePreparationStageCandidate {
			settings, err := os.ReadFile(filepath.Join(root, core.ReloadCandidatesDir, preparation.CandidateID, "launch.json"))
			if err != nil || !bytes.Equal(staged.Settings, settings) {
				t.Fatalf("returned settings differ from staged settings: %v", err)
			}
		} else {
			if _, err := os.Stat(filepath.Join(root, "launch.json")); !os.IsNotExist(err) {
				t.Fatalf("refresh created live settings or failed to inspect them: %v", err)
			}
			if err := json.Unmarshal(staged.Settings, &launch); err != nil {
				t.Fatal(err)
			}
		}
		if launch.ProjectMemory == nil {
			t.Fatal("project memory absent")
		}
		seed := core.ProjectMemorySeedRootForTarget(launch.ProjectMemory.BaselineRoot, core.SshHostOsWindows)
		if info, err := os.Stat(seed); err != nil || !info.IsDir() {
			t.Fatalf("seed %s: %v", seed, err)
		}
		sequence, err := os.ReadFile(filepath.Join(filepath.Dir(seed), core.MemorySeedFenceFile))
		if err != nil {
			t.Fatal(err)
		}
		if string(sequence) <= previousSequence {
			t.Fatalf("seed sequence did not advance: %q", sequence)
		}
		previousSequence = string(sequence)
	}
	if _, err := os.Stat(filepath.Join(root, core.ReloadCandidatesDir, "candidate", "manifest.json")); err != nil {
		t.Fatal(err)
	}
}
