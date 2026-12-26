// Fixtures of the `#[cfg(all(test, unix))]` test modules of
// mj-daemon/src/daemon/session_move.rs that tests outside those modules use
// too. They are plain Go, so they live outside the Unix-only file: the tests
// of mj-daemon/src/daemon/tests.rs that call them are ported in files every
// platform compiles and skip at run time where Rust has `#[cfg(unix)]`.

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// admissionSkipIfUnported skips the test when err says a stub of a unit that
// has not landed yet ran inside a task: such a panic reaches the caller as an
// error, not as a panic skipWhenUnported could catch.
func admissionSkipIfUnported(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if _, stub, found := strings.Cut(errorChainText(err), "unported: "); found {
		t.Skipf("needs %s (not yet ported)", stub)
	}
}

// admissionUnwrap is `Result::unwrap`.
func admissionUnwrap(t *testing.T, err error) {
	t.Helper()
	admissionSkipIfUnported(t, err)
	if err != nil {
		t.Fatalf("unwrap: %s", errorChainText(err))
	}
}

// movesMust is `.unwrap()` on a Result.
func movesMust(t *testing.T, err error) {
	t.Helper()
	admissionUnwrap(t, err)
}

// movesRawExec is `rusqlite::Connection::open(database_path())` and one
// `execute`. The daemon's own writer can be committing a background record
// (the review host's startup sweep, for example) when the test opens this
// second connection, so it waits for the write lock like every store
// connection instead of turning that overlap into SQLITE_BUSY.
func movesRawExec(t *testing.T, statement string, args ...any) {
	t.Helper()
	connection, err := store.OpenConnection(store.DatabasePath())
	movesMust(t, err)
	defer connection.Close()
	if _, err := connection.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		movesMust(t, err)
	}
	_, err = connection.Exec(statement, args...)
	movesMust(t, err)
}

// movesLoadSession is `load_session_record(id).unwrap().unwrap()`.
func movesLoadSession(t *testing.T, id string) core.SessionRecord {
	t.Helper()
	record, err := store.LoadSessionRecord(id)
	movesMust(t, err)
	if record == nil {
		t.Fatalf("session %s has no record", id)
	}
	return *record
}

// movesLoadMove is `load_move_operation(id).unwrap().unwrap()`.
func movesLoadMove(t *testing.T, id string) core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(id)
	movesMust(t, err)
	if operation == nil {
		t.Fatalf("session %s has no Move", id)
	}
	return *operation
}

// seedLiveSession is `seed_live_session`: it seeds the stand-in relay of a
// live session that has opened its native session, and gives the controller
// the Codex profile the session uses.
func seedLiveSession(t *testing.T, directory string, relayRoot string) {
	t.Helper()
	seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	movesMust(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "native-session",
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
		Resumed:                       true,
	})
	movesMust(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	movesMust(t, err)
	// Rust's `drop(seed)`.
	seed.Shutdown()
	profileHome := filepath.Join(directory, "profile")
	movesMust(t, os.MkdirAll(profileHome, 0o777))
	movesMust(t, os.WriteFile(filepath.Join(profileHome, "auth.json"), []byte("{}"), 0o600))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
		return struct{}{}, nil
	})
	movesMust(t, err)
}

// cancelledMoveWorkerCleanup is `CancelledMoveWorkerCleanup`: it stops the
// test's worker when the test ends.
func cancelledMoveWorkerCleanup(t *testing.T, root string, sessionID string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(root, "hel")); err != nil {
			return
		}
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
		plan, err := targets.StopWorkerPlan(&backend, sessionID, "stop cancelled Move test worker")
		if err == nil {
			_, err = plan.Execute(core.ProcessExecutor{}, workerstaging.ControlWorker{})
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "test worker cleanup failed: %s\n", errorChainText(err))
		}
	})
}
