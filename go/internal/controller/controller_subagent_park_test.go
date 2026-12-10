// Port of the tests of mj-controller/src/controller/subagent_park.rs.
//
// This file holds the helpers every test of the module shares. The park
// tests (racing stop, failed start, native login) are in
// controller_subagent_park_stop_test.go, and the wake tests (unpark, parked
// Move boot, readiness) in controller_subagent_park_wake_test.go.

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const subagentParkMarker = "MJ_TEST_SUBAGENT_PARK_CHILD"

// subagentParkInChild runs the calling test alone, with a store of its own
// (Rust: `isolated`), and reports whether this process is that run.
func subagentParkInChild(t *testing.T) bool {
	t.Helper()
	if _, ok := os.LookupEnv(subagentParkMarker); ok {
		return true
	}
	directory := t.TempDir()
	worker := filepath.Join(directory, "worker-source")
	requireNoError(t, os.WriteFile(worker, []byte(core.WorkerBuildStamp()), 0o644))
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::subagent_park::tests", t.Name())).
		Env(subagentParkMarker, "1").
		Env("MJ_WORKER_BINARY", worker).
		Env("MJ_INSTANCE", "durable-unpark-test").
		IsolatedStore(directory))
	return false
}

// A parent, and the stand-in relay's session registered as its child on a
// bare target under `root`, with a report it handed back.
func registerParkChild(t *testing.T, root string) {
	t.Helper()
	skipWithoutLocalBareFixture(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	parent := store.CheckpointTestSession("parent-1")
	requireNoError(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(core.LatchRelaySession)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, core.LatchRelaySession)}
	record := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   core.LatchRelaySession,
		ParentSessionID:  "parent-1",
		TaskName:         "map the parser",
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "map the parser",
		RequestKey:       "request-1",
		CreatedAt:        "2026-09-25T00:00:00Z",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
	}
	requireNoError(t, store.SaveSubagentSession(&child, &record))
	recorded, err := store.RecordSubagentHandback(core.LatchRelaySession, &core.SubagentHandback{
		CommandID:    "task-1",
		Message:      "The parser has three entry points.",
		RecordedAtMs: 1,
	})
	requireNoError(t, err)
	if !recorded {
		t.Fatal("the handback was not recorded")
	}
}

func loadedParkController(t *testing.T) Controller {
	t.Helper()
	state, err := store.LoadState()
	requireNoError(t, err)
	return Controller{Config: core.DefaultConfig(), State: state}
}
