//go:build !windows

package daemon

import (
	"errors"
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

// A lifecycle operation or a daemon handoff can take the session while the
// upgrade uploads the helper that its park check needs. The attempt then ends:
// it neither parks the session nor goes on to replace its worker.
func TestCancelledHelperUploadEndsTheWorkerUpgrade(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "session-1"
	record, _ := saveIdleWindowsClaude(t, id)
	dir := t.TempDir()
	uploading, release := filepath.Join(dir, "uploading"), filepath.Join(dir, "release")
	exited, pid := filepath.Join(dir, "exited"), filepath.Join(dir, "pid")
	releaseFakeSSH(t, release, uploading, exited, pid)
	installWindowsOrderingSSH(t, dir, `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *tar.exe*) printf '%s' "$$" > '`+pid+`'; : > '`+uploading+`'; cat >/dev/null; `+core.TestShellGate(t, core.PosixQuote(release))+`
 : > '`+exited+`'; exit 1;;
 *) exit 1;;
esac
`)
	state := testRuntimeStateLoadingTheStore(t)
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	attempt, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		t.Fatal(refusal)
	}
	observation := WorkerUpgradeObservation{runtime: state, Session: record, Config: core.NewSharedSnapshot(config), WorkerBuild: buildOf("old"), Quiet: true}
	finished := make(chan upgradeAttemptFinished, 1)
	go func() {
		finished <- runWorkerUpgradeAttempt(attemptWorkerUpgrade(state.sessionManager), observation, attempt)
	}()
	deadline := time.After(30 * time.Second)
	for {
		if _, err := os.Stat(uploading); err == nil {
			break
		}
		select {
		case done := <-finished:
			t.Fatalf("the attempt ended before it uploaded the helper: %+v", done.result)
		case <-deadline:
			t.Fatal("the helper upload did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	state.sessionGate().CancelBusy(id)
	select {
	case done := <-finished:
		defer done.admission.Release()
		err := done.result.Outcome.Err
		if !done.result.Cancelled || !errors.Is(err, core.ErrOperationCancelled) || !strings.Contains(err.Error(), "whether to park") {
			t.Fatalf("cancelled attempt = %+v", done.result)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancellation did not stop the helper upload")
	}
	if restart, err := store.LoadWorkerRestart(id); err != nil || restart != nil {
		t.Fatalf("the cancelled attempt began a worker start: %+v, %v", restart, err)
	}
}
