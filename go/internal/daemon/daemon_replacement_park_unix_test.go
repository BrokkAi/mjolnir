//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestClaudeRecoveryChecksTheLaunchDirectory(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindClaude)
	const id = "session-1"
	record := saveTopLevel(t, id, core.SessionStateRunning)
	record.HarnessKind = core.HarnessKindClaude
	cwd := filepath.Join(t.TempDir(), "Claude's workspace")
	record.ProjectDirectory = &cwd
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if _, _, err := core.ConfigUpdate(func(c *core.Config) (struct{}, error) {
		minutes := uint32(50)
		c.Advanced.IdleParkAfterMinutes = &minutes
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	projection := core.MaterializedSessionEmpty(id)
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = strings.Repeat("1", 64)
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "first", CompletedOrdinal: 7, CompletedAtMs: 1, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	decideWorkComplete(t, id, store.WorkCompleteStateOpen, 7, 2*time.Hour)
	offer := func() bool {
		return state.offerDeadWorkerPark(t.Context(), id, record.Target, core.ProcessExecutor{}) != nil
	}
	if offer() {
		t.Fatal("inaccessible workspace counted as empty")
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if !offer() {
		t.Fatal("accessible workspace without a schedule was not offered for parking")
	}
	if err := os.WriteFile(filepath.Join(cwd, ".claude", "scheduled_tasks.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if offer() {
		t.Fatal("an empty schedule file must still cause a start")
	}
}
