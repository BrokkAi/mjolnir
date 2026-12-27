// Port of the `cfg(unix)` tests of mj-worker/src/checkpoint/codex_goal.rs.

//go:build unix || windows

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestNativeGoalRestoreDoesNotFollowADatabaseSymlink(t *testing.T) {
	source := t.TempDir()
	target := t.TempDir()
	codexGoalTestFixture(t, source, "selected", "original")
	artifact, artifactBytes := codexGoalTestCollect(t, source, "selected")
	refusable, err := core.InstallFileLink(filepath.Join(source, codexGoalDatabase), filepath.Join(target, codexGoalDatabase))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := codexGoalCollect(target, "selected"); refusable && err == nil {
		t.Fatal("collect followed a database symlink")
	}
	if err := codexGoalRestore(target, "selected", artifact.RelativePath, artifactBytes); refusable && err == nil {
		t.Fatal("restore followed a database symlink")
	}
}

func TestWorkerCheckpointEntrypointsRestoreNativeGoalAccounting(t *testing.T) {
	temp := t.TempDir()
	spec, archivePath := checkpointTestsFixture(t, temp)
	expected := codexGoalTestFixture(t, spec.HarnessHome, spec.Session.NativeSessionID, "keep working")
	if _, err := checkpoint.ExportCheckpointWithNativeState(&spec, checkpoint.SystemGit{}, checkpointNativeState{}); err != nil {
		t.Fatal(err)
	}
	targetHome := filepath.Join(temp, "restored-home")
	restoreSpec := checkpoint.CheckpointRestoreSpec{
		ArchivePath:   archivePath,
		WorkspaceRoot: spec.WorkspaceRoot,
		RelayRoot:     filepath.Join(temp, "restored-relay"),
		HarnessHome:   targetHome,
		RestoreNative: true,
		QueuePolicy:   checkpoint.QueueRestorePolicyRestore,
	}
	restorePath := filepath.Join(temp, "restore.json")
	encoded, err := json.Marshal(restoreSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(restorePath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RestoreFromSpecFile(restorePath); err != nil {
		t.Fatal(err)
	}
	database := codexGoalTestOpen(t, filepath.Join(targetHome, codexGoalDatabase))
	codexGoalTestExpect(t, database, spec.Session.NativeSessionID, &expected)
}
