// Port of the stand-in relay fixtures of mj-daemon/src/daemon/tests.rs that
// the live-parent, child-close and startup tests share (dmn-t):
// `serve_live_session`, `relay_sealed` and `in_isolated_live_parent_test`.
// `seed_live_session` is `seedLiveSession` in daemon_session_move_test.go.

package daemon

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// serveLiveSession is `serve_live_session`: it serves the live session from
// the stand-in relay and starts a daemon runtime over the store, which must
// already hold every record the test needs.
func serveLiveSession(t *testing.T, relayRoot string, running bool) (*sessionruntime.SessionManagerChannels, *RuntimeState) {
	t.Helper()
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatalf("spawn the session manager: %v", err)
	}
	t.Cleanup(channels.Shutdown.Close)
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{
		controller.LatchRelayTarget(relayRoot, nil, controller.ReleaseSupportSupported, running),
	}); err != nil {
		t.Fatalf("send the relay target: %v", err)
	}
	if _, err := channels.Control.WaitForSession(t.Context(), core.LatchRelaySession, 10*time.Second); err != nil {
		t.Fatalf("the stand-in relay session: %v", err)
	}
	recovery := channels.Control.SessionGate
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	// Nobody acts on the upgrade observations: the stand-in relay reports no
	// build, so its session would always get an upgrade, and a swap cannot
	// replace a stand-in.
	observations, _ := core.NewObservationChannel[WorkerUpgradeObservation]()
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, &WorkerUpgradeObserver{observations: observations}, controller.ControllerLoad)
	return channels, state
}

// relaySealed is `relay_sealed`: whether a close sealed the relay at
// relayRoot: its own snapshot is closing or closed. A refused or interrupted
// close returns it to idle. The journal cannot answer this, because
// acknowledged files are collected.
func relaySealed(t *testing.T, relayRoot string) bool {
	t.Helper()
	snapshot, err := worker.ReadRelaySnapshot(relayRoot)
	if err != nil {
		t.Fatalf("read the relay snapshot: %v", err)
	}
	execution := snapshot.Execution
	return execution == core.RelayExecutionStateClosing || execution == core.RelayExecutionStateClosed
}

func openTestStoreDB(mode string) (*sql.DB, error) {
	return sql.Open("sqlite", core.SQLiteFileURI(store.DatabasePath(), "mode="+mode+"&_pragma=busy_timeout(5000)"))
}

// seedLegacyDetachedDraft is `seed_legacy_detached_draft`: it inserts a row
// of the legacy `detached_drafts` table, straight into the store's database,
// as a daemon of an older release left it. sessionID and ownerPID are nil
// for SQL NULL.
func seedLegacyDetachedDraft(t *testing.T, workspaceID string, sessionID *string, source string, ownerPID *uint32, text string) {
	t.Helper()
	database, err := openTestStoreDB("rw")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			t.Errorf("close the store database: %v", err)
		}
	}()
	var session, owner any
	if sessionID != nil {
		session = *sessionID
	}
	if ownerPID != nil {
		owner = int64(*ownerPID)
	}
	if _, err := database.Exec(
		`INSERT INTO detached_drafts
            (draft_id, workspace_id, session_id, source, owner_pid, saved_at, text)
         VALUES (lower(hex(randomblob(16))), ?1, ?2, ?3, ?4, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), ?5)`,
		workspaceID, session, source, owner, text,
	); err != nil {
		t.Fatalf("seed a legacy detached draft: %v", err)
	}
}

// liveParentChild is `LIVE_PARENT_CHILD`: it marks the isolated child a
// `live_parent_with_a_working_sub_agent` test runs in.
const liveParentChild = "MJ_TEST_LIVE_PARENT_CHILD"

// workingChild is `WORKING_CHILD`: the sub-agent still at work in
// `live_parent_with_a_working_sub_agent`.
const workingChild = "33333333333333333333333333333333"

// inIsolatedLiveParentTest is `in_isolated_live_parent_test`: it runs the
// calling test alone in a child of this test binary, with its own store and
// SessionWiki index, and with the stand-in relay advancing its own Close, so
// a sealed parent needs no harness behind it. name is the Rust test's name.
// It reports whether this process is that child (the caller returns when it
// is not).
func inIsolatedLiveParentTest(t *testing.T, name string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(liveParentChild); isChild {
		return true
	}
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	child := targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(liveParentChild, "1").
		IsolatedStore(directory).
		Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
		Env("HOME", home).
		Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
		Env("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if name != "suspend_handoff" && name != "close_refuses_worker_prompt_without_holding_barrier" && name != "work_complete_pre128_handoff" && name != "idle_park_sweep" {
		child = child.Env(core.LatchCheckpointOnly, "1")
	}
	switch name {
	case "work_complete_pre128_handoff":
		child = child.Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayLastReplyIDProtocol-1), 10))
	case "legacy_archive_restore_preserves_a_clones_unpushed_work",
		"suspend_handoff",
		"legacy_archive_restore_preserves_a_published_clones_durable_review_refs",
		"a_failed_final_sync_reports_the_stopped_borrowed_sub_agent",
		"a_failed_suspend_tells_a_live_parent_at_once_which_sub_agents_were_stopped",
		"accepted_stop_observation_failure_stays_closing_until_recovery",
		"accepted_suspend_failure_is_published_without_an_observer",
		"discarding_changes_since_a_checkpoint_stops_the_sub_agents",
		"repeated_error_close_preserves_error_and_resume_repairs",
		"close_refuses_worker_prompt_without_holding_barrier",
		"idle_park_sweep":
		child = child.Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}
	runIsolatedChild(t, child)
	return false
}
