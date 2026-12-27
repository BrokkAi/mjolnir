// Port of the helpers of `mod staged_in_place_tests` in
// mj-controller/src/controller/move_session/tests.rs (`executor`, `isolated`,
// `live_files`, `assert_candidates_empty`, `install_seeded_relay_script` and
// `install_latch_relay_proxy`), shared by the tests of that module.

package controller

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Rust: `staged_in_place_tests::executor`. Named `stagedMoveExecutor` because
// `stagedExecutor` already names a type of controller_provisioning.go.
func stagedMoveExecutor() *RecordingProcessExecutor {
	return NewRecordingProcessExecutor(WorkerCheckpoint{
		Restore: worker.RestoreFromSpecFile,
		Export: func(input io.Reader) ([]byte, error) {
			exported, err := worker.ExportFromSpecReader(input)
			if err != nil {
				return nil, err
			}
			return core.SerdeJSON(exported)
		},
	})
}

// Rust: `staged_in_place_tests::isolated`. Runs the calling test alone in a
// child with its own store and reports whether the caller is that child (the
// caller returns when it is not).
func stagedIsolated(t *testing.T) bool {
	t.Helper()
	if _, isChild := os.LookupEnv("MJ_TEST_STAGED_MOVE_CHILD"); isChild {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("MJ_TEST_FENCE_READ_WORKER", executable)
		return true
	}
	child := targets.NewIsolatedTest(targets.TestName("controller::move_session::tests::staged_in_place_tests", t.Name())).
		Env("MJ_TEST_STAGED_MOVE_CHILD", "1").
		Env("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS", "1").
		Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)).
		Env("MJ_WORKER_BINARY", FakeWorkerDispatcher()).
		Env(core.LatchRecordSubagentAdmission, "1").
		IsolatedStore(t.TempDir())
	switch t.Name() {
	case "TestLostHoldReplyKeepsTheFenceAndTheSameOperationFinishes", "TestInternalHoldErrorAfterCommitKeepsTheFenceUntilRetry", "TestInPlaceMoveLostReplyRetrySkipsStagingAndRestart", "TestInPlaceMoveFailedCommittedReloadAndDeadRecoverySettleDestinationError", "TestInPlaceMoveStagedSuccessPromotesDestinationAndRemovesCandidate", "TestInPlaceMoveUsesLiveNativeSessionID", "TestSubagentMoveLiveSameHarnessKeepsCurrentModel", "TestSubagentMoveLiveCrossHarnessDiscardsSpawnModel", "TestInPlaceMoveDatabaseFailureAfterCommitKeepsFenceUntilRecovery", "TestInPlaceMoveInterruptDuringReloadReturnsPromptlyAndRecoverySettles", "TestInPlaceMoveCancelledAfterStartedSettlesDestinationAndInstallsRecentHandoff":
		child.Env("MJ_TEST_FENCED_RELAY", "1")
	}
	// A worker restart runs `worker prepare-harness` on the staged binary.
	// The bare dispatcher has no behavior file beside it, so these cases
	// install a complete fake worker and name it for the child.
	switch t.Name() {
	case "TestRepairFindsCommittedLegacyMoveDuringCutover",
		"TestRecoveryOfCrossHarnessParent",
		"TestRecoveryOfCrossHarnessMissingJournal",
		"TestRecoveryOfFailedCrossHarnessMirror", "TestRecoveryOfFailedCrossHarnessWake",
		"TestRecoveryOfFailedCrossHarnessWithoutCopy",
		"TestRecoveryOfFailedCrossHarnessWithUnverifiableCopy",
		"TestRecoveryWithoutNativeSessionAndUnverifiableCopy",
		"TestRepairAppliesACommittedDestinationBeforeRestaging",
		"TestRepairAppliesACommittedDestinationWithARecreatedStore",
		"TestRepairOfACommittedMoveIgnoresAHeldSourceAccount",
		"TestRepairOfACommittedMoveRefusesAHeldDestinationAccount",
		"TestRecoveryOfParentDataMissingCommittedMoveIgnoresAHeldSourceAccount",
		"TestRecoveryOfParentDataMissingCommittedMoveRefusesAHeldDestinationAccount",
		"TestRecoveryOfCheckoutMissingCommittedMoveIgnoresAHeldSourceAccount",
		"TestRecoveryOfCheckoutMissingCommittedMoveRefusesAHeldDestinationAccount",
		"TestCrossHarnessCommitSurvivesWorkerReplacementAndADaemonRestart":
		workerDirectory := t.TempDir()
		core.InstallFakeWorker(workerDirectory, "mj-worker", "#!/bin/sh\nexit 0\n")
		child.Env("MJ_WORKER_BINARY", filepath.Join(workerDirectory, "mj-worker"))
	}
	runIsolatedChild(t, child)
	return false
}

// Rust: `staged_in_place_tests::live_files`.
func stagedLiveFiles(t *testing.T, root string) [][]byte {
	t.Helper()
	files := [][]byte{}
	settings := "launch.json"
	if os.Getenv("MJ_TEST_FENCED_RELAY") == "1" {
		settings = core.FencedWorkerSettingsFile
	}
	for _, name := range []string{
		settings,
		"ownership.json",
		"profile/settings.json",
		"profile/source-only.txt",
	} {
		contents, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, contents)
	}
	return files
}

// Rust: `staged_in_place_tests::assert_candidates_empty`.
func stagedAssertCandidatesEmpty(t *testing.T, root string) {
	t.Helper()
	candidates := core.ReloadCandidatesDir
	if os.Getenv("MJ_TEST_FENCED_RELAY") == "1" {
		candidates = core.FencedReloadCandidatesDir
	}
	path := filepath.Join(root, candidates)
	if _, err := os.Stat(path); err == nil {
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("reload candidates left in %s: %d", path, len(entries))
		}
	}
}

// Point the fixture's `hel` proxy at a specific relay root. Unlike the
// fixture script it does not serve the worker root, so a restarted worker
// reconnects to the relay the test seeded (or to a fresh one).
//
// Rust: `staged_in_place_tests::install_seeded_relay_script`. The relay is
// this test binary run again as `LatchRelayChildTest`; Rust runs
// `--exact <child test> --nocapture`.
func stagedInstallSeededRelayScript(t *testing.T, workerRoot string, relayRoot string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`case "${2:-}" in
build-id)
    if [ -f %[1]s/worker-build ]; then cat %[1]s/worker-build; else printf '%%s\n' '%[2]s'; fi
    ;;
proxy)
    unset LATCH_CHECKPOINT_ONLY
    %[3]s=%[4]s
    export %[3]s
    %[5]s -test.run %[6]s
    ;;
*) exit 0 ;;
esac
exit 0
`,
		ShellLiteral(workerRoot),
		core.WorkerBuildID(),
		core.LatchRelayRoot,
		ShellLiteral(relayRoot),
		ShellLiteral(binary),
		ShellLiteral("^"+LatchRelayChildTest+"$"),
	)
	path := filepath.Join(workerRoot, "hel.script")
	if err := os.WriteFile(path, []byte(script), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// Rust: `staged_in_place_tests::install_latch_relay_proxy`.
func stagedInstallLatchRelayProxy(t *testing.T, workerRoot string, relayRoot string) {
	t.Helper()
	proxy := filepath.Join(workerRoot, "hel")
	if err := os.Remove(proxy); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(
		filepath.Dir(proxy),
		filepath.Base(proxy),
		fmt.Sprintf("#!/bin/sh\nif [ \"$2\" = liveness ]; then if [ \"$3\" != --help ]; then printf 'alive\\n'; fi; exit 0; fi\n%s\n",
			LatchRelayProxyCommand(relayRoot)),
	)
}
