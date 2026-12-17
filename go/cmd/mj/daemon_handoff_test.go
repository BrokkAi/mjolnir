// Port of mj-cli/tests/daemon_startup.rs, in this file the tests of the
// migration of an old store at startup, of the refusals that must not start a
// daemon, of the handoff waits, of review start and of the store fence.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestOrdinaryStartupMigratesAnOldStoreWithoutADaemon(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	path := oldStore(t, storage)
	output := runCaptured(t, ordinaryStartupCommand(t, storage))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	assertUpgraded(t, path)
}

func TestDaemonCleansLegacyActivityHistoryWithoutRemovingSessionTranscripts(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	path := lastSQLiteStore(t, storage)
	connection := openSQLite(t, path)
	executeBatch(t, connection, `PRAGMA foreign_keys=ON;
         INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
         INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
             VALUES ('kept','Kept transcript','codex','codex','podman','stopped','now');
         INSERT INTO environments(environment_id,owner_session_id,phase,placement_json)
             VALUES ('kept','kept','active','{"target_template_id":"podman","project_directory":null,"container_workspace":null,"bundle_id":"project"}');
         INSERT INTO environment_bindings(session_id,environment_id) VALUES ('kept','kept');
         INSERT INTO materialized_sessions(session_id) VALUES ('kept');
         INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json)
             VALUES ('kept','user:1',1,1,1,'{"kind":"user","content":[]}');`)
	transaction, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for range 2_003 {
		if _, err := transaction.Exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('kept',1,?1)",
			`{"type":"activity_changed","data":{"activity":{"state":"running","details":null,"is_idle":false,"waiting_for_input":false,"capacity_retry":false}}}`); err != nil {
			t.Fatal(err)
		}
	}
	durable := `{"type":"session_fault","data":{"reason":"startup_failed","message":"keep this","command_id":null}}`
	if _, err := transaction.Exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('kept',1,?1)", durable); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}

	output := runCaptured(t, ordinaryStartupCommand(t, storage))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	connection = openStore(t, filepath.Dir(path))
	deadline := time.Now().Add(20 * time.Second)
	for {
		activity := queryInt64(t, connection,
			"SELECT count(*) FROM api_events WHERE body::jsonb->>'type'='activity_changed'")
		if activity == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("daemon left %d historical activity events", activity)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if kept := queryString(t, connection, "SELECT body FROM api_events WHERE seq=2004"); kept != durable {
		t.Fatalf("the durable event is now %q", kept)
	}
	transcript := queryString(t, connection,
		"SELECT body_json FROM materialized_transcript_items WHERE session_id='kept' AND stable_id='user:1'")
	if transcript != `{"kind":"user","content":[]}` {
		t.Fatalf("the transcript item is now %q", transcript)
	}
	if frontier := queryInt64(t, connection, "SELECT value FROM mj_sequences WHERE name='api_events'"); frontier != 2_004 {
		t.Fatalf("the event frontier is %d, want 2004", frontier)
	}
}

// Hard-won: 2a577807ef: An auto-upgraded daemon exited on a newer store while the CLI waited on absent metadata and blamed `daemon.json`; this checks the daemon’s actual startup error reaches the client.
func TestClientReportsTheDaemonStartupFailureInsteadOfAMissingEndpoint(t *testing.T) {
	t.Parallel()
	root := newTempRoot(t, "mj-startup-failure-")
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	for _, directory := range []string{data, config} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(config, "config.toml"), []byte(`version = 1

[phone]
enabled = false

[profiles.codex]
kind = "codex"
home = "/profiles/codex"
environment = { PATH = "/mjolnir-daemon-startup-test-no-executables" }

[targets.podman]
kind = "local-podman"
image = "ubuntu:24.04"
`), 0o666); err != nil {
		t.Fatal(err)
	}
	storage := newDaemonStorage(t, root, config, data)

	// A store whose compatibility floor lies beyond anything this build knows.
	connection := openSQLite(t, filepath.Join(data, "mj.sqlite3"))
	executeBatch(t, connection, `CREATE TABLE schema_migrations (
                 version INTEGER PRIMARY KEY CHECK(version > 0),
                 applied_at TEXT NOT NULL
             ) STRICT;
             CREATE TABLE schema_compatibility (
                 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                 minimum_compatible_version INTEGER NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at) VALUES (900, 'test');
             INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, 900);
             PRAGMA user_version = 900;`)
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}

	command := ownTestDaemons(mjCommand(t, "interrupt-turn", "--session", "any"))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)
	output := runCaptured(t, command)
	stderr := string(output.Stderr)

	if output.Status.Success() {
		t.Fatalf("the command succeeded:\n%s", stderr)
	}
	if !strings.Contains(stderr, "exited before it was ready") {
		t.Fatalf("the client did not notice the daemon exiting:\n%s", stderr)
	}
	if !strings.Contains(stderr, "Mjolnir database schema 900") {
		t.Fatalf("the client did not relay the daemon's own explanation:\n%s", stderr)
	}
	if !strings.Contains(stderr, "isolated data directory") {
		t.Fatalf("the client did not relay how to run this build anyway:\n%s", stderr)
	}
	if strings.Contains(stderr, "daemon.json") {
		t.Fatalf("the client blamed the endpoint the daemon never published:\n%s", stderr)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("the failed daemon published its endpoint")
	}
	entries, err := os.ReadDir(filepath.Join(data, "daemon-launches"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".waiter.lock") {
			t.Fatalf("daemon-launches keeps %s", entry.Name())
		}
	}
	if !strings.Contains(stderr, filepath.Join(data, "logs")) || !strings.Contains(stderr, "mj-daemon-") {
		t.Fatalf("the client did not name the actual daemon log:\n%s", stderr)
	}
	storage.close()
}

// Launch finding R2-14: `mj new` without `--workspace` started the daemon
// (1.6 s) only to refuse, while `mj acp` refused without starting one. With
// no daemon running it now refuses at once, still says the instance has no
// workspace yet, and leaves no daemon behind.
// Hard-won: af2007c7b0: Launch finding R2-14 found `mj new` start a daemon only to reject a missing workspace; this checks refusal happens before daemon startup.
func TestNewWithoutAWorkspaceRefusesWithoutStartingADaemon(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	project := filepath.Join(storage.path(), "project")
	if err := os.MkdirAll(project, 0o777); err != nil {
		t.Fatal(err)
	}
	command := ownTestDaemons(mjCommand(t, "new", "--profile", "fake", "--project-directory", project))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage.path(), "config"))
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	output := runCaptured(t, command)
	if output.Status.Success() {
		t.Fatal("mj new without a workspace succeeded")
	}
	stderr := string(output.Stderr)
	for _, expected := range []string{"--workspace NAME", "--target ID", "this instance has none yet", "mj workspaces create NAME"} {
		if !strings.Contains(stderr, expected) {
			t.Fatalf("stderr lacks %q: %s", expected, stderr)
		}
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("refusing must not start the daemon")
	}
}

// Launch finding R5-9: `mj new --workspace nosuch` started a stopped daemon
// (3.4 s) only to refuse the name. Like a missing `--workspace` (R2-14), the
// refusal now comes from the store, and no daemon is left behind.
// Hard-won: 28f472889b: Launch finding R5-9 found `mj new` start a daemon before refusing an unknown workspace; this checks early refusal and no daemon metadata.
func TestNewWithAnUnknownWorkspaceRefusesWithoutStartingADaemon(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	project := filepath.Join(storage.path(), "project")
	if err := os.MkdirAll(project, 0o777); err != nil {
		t.Fatal(err)
	}
	command := ownTestDaemons(mjCommand(t, "new", "--workspace", "nosuch", "--profile", "fake", "--project-directory", project))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage.path(), "config"))
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	output := runCaptured(t, command)
	if output.Status.Success() {
		t.Fatal("mj new with an unknown workspace succeeded")
	}
	stderr := string(output.Stderr)
	if !strings.Contains(stderr, `unknown workspace "nosuch"`) {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "this instance has none yet") {
		t.Fatal(stderr)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("refusing must not start the daemon")
	}
	storage.close()
}

// Launch finding R5-9: with a daemon running, `mj acp --workspace nosuch`
// served, found its input closed, and exited 0 without a word. It now checks
// the name against the running daemon first and exits 1 with the refusal.
// Hard-won: 28f472889b: Launch finding R5-9 found ACP accept/serve an unknown workspace until session creation; this checks the running-daemon path refuses at startup.
func TestAcpWithAnUnknownWorkspaceRefusesAtStartWhenADaemonIsRunning(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "alpha"); err != nil {
		t.Fatal(err)
	}
	daemonCommand := ownTestDaemons(mjCommand(t, "daemon-run"))
	setEnv(daemonCommand, "MJ_DATA_DIR", data)
	setEnv(daemonCommand, "MJ_CONFIG_DIR", config)
	setEnv(daemonCommand, "MJOLNIR_NO_UPDATE_CHECK", "1")
	daemon := spawn(t, daemonCommand)
	// Ready once a management round trip succeeds, not merely once the
	// endpoint file exists.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited before it was ready")
		}
		status := ownTestDaemons(mjCommand(t, "daemon", "status"))
		setEnv(status, "MJ_DATA_DIR", data)
		setEnv(status, "MJ_CONFIG_DIR", config)
		setEnv(status, "MJOLNIR_NO_UPDATE_CHECK", "1")
		ready := runCaptured(t, status)
		if ready.Status.Success() && strings.Contains(string(ready.Stdout), " started ") {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon never answered")
		}
		time.Sleep(100 * time.Millisecond)
	}

	acp := ownTestDaemons(mjCommand(t, "acp", "--workspace", "nosuch"))
	setEnv(acp, "MJ_DATA_DIR", data)
	setEnv(acp, "MJ_CONFIG_DIR", config)
	setEnv(acp, "MJOLNIR_NO_UPDATE_CHECK", "1")
	output := runCaptured(t, acp)
	stderr := string(output.Stderr)
	// Stop and reap the daemon this test started before the storage is
	// removed; an unreaped child would look to the storage's cleanup like a
	// daemon that outlived its stop.
	stop := ownTestDaemons(mjCommand(t, "daemon", "stop"))
	setEnv(stop, "MJ_DATA_DIR", data)
	setEnv(stop, "MJ_CONFIG_DIR", config)
	setEnv(stop, "MJOLNIR_NO_UPDATE_CHECK", "1")
	_, _ = core.RunWithInput(stop, nil)
	daemon.kill()
	storage.close()
	if output.Status.Success() {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, `unknown workspace "nosuch"`) {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "alpha") {
		t.Fatal(stderr)
	}
}

// A daemon handoff waits only for daemon-owned work. Live, a SessionWiki sync
// held admission while it walked every native session store, and an ordinary
// startup of a newer build waited minutes for it. A sync is safe to stop and
// every daemon runs one at startup, so the handoff must go ahead while one is
// parked mid-pass, and the old daemon must exit without finishing it.
// Hard-won: c87e5e887f: A live handoff took over 23 seconds because SessionWiki sync held admission; this checks the deferrable sync no longer delays handoff.
// Hard-won: 3b15d8840: store release can precede the old process's final shutdown.
func TestAHandoffDoesNotWaitForASessionwikiSyncInFlight(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	// The web viewer's runtime is what starts the startup sync.
	if err := os.WriteFile(filepath.Join(storage.path(), "config/config.toml"),
		[]byte("version = 1\n[phone]\nenabled = true\nbind = \"127.0.0.1:0\"\ntailscale_detect = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(storage.path(), "hooks")
	// The sync walks the native stores under HOME; keep it off the real ones.
	home := filepath.Join(storage.path(), "home")
	for _, directory := range []string{hooks, home} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	// The same build an hour older on disk: same release and commit, so only
	// the executable time orders the two, and this test's client is newer.
	// Go's os/exec runs a Windows program only under an executable
	// extension, where Rust's Command ran the bare name.
	oldBinary := filepath.Join(storage.path(), "mj-old")
	if runtime.GOOS == "windows" {
		oldBinary += ".exe"
	}
	body, err := os.ReadFile(mjExecutable(t).executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBinary, body, 0o777); err != nil {
		t.Fatal(err)
	}
	hourAgo := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldBinary, hourAgo, hourAgo); err != nil {
		t.Fatal(err)
	}
	oldClient := ownTestDaemons(newCommand(oldBinary, "--instance", "upgrade-test", "daemon", "endpoint", "--json"))
	setEnv(oldClient, "MJ_DATA_DIR", filepath.Join(storage.path(), "data"))
	setEnv(oldClient, "MJ_CONFIG_DIR", filepath.Join(storage.path(), "config"))
	setEnv(oldClient, "MJOLNIR_NO_UPDATE_CHECK", "1")
	setEnv(oldClient, "HOME", home)
	setEnv(oldClient, "MJ_CHAOS_ISOLATED", "1")
	setEnv(oldClient, "MJ_TEST_HOOK", "sessionwiki_sync_pass")
	setEnv(oldClient, "MJ_TEST_HOOK_DIR", hooks)
	status, log := runClientWithDeadline(t, oldClient, filepath.Join(storage.path(), "old.log"))
	if !status.Success() {
		t.Fatal(log)
	}
	deadline := time.Now().Add(60 * time.Second)
	waitUntil(t, deadline, 20*time.Millisecond, func() bool { return exists(filepath.Join(hooks, "sessionwiki_sync_pass.reached")) },
		"the old daemon did not start its SessionWiki sync")
	metadataPath := filepath.Join(storage.path(), "data/daemon.json")
	old := readDaemonMetadata(t, metadataPath)

	started := time.Now()
	newClient := setEnv(ordinaryStartupCommand(t, storage), "HOME", home)
	status, log = runClientWithDeadline(t, newClient, filepath.Join(storage.path(), "new.log"))
	// Store release admits the new daemon before the old runtime finishes
	// shutting down. Keep the sync parked until that process has exited.
	oldExited := false
	for {
		if !processExists(old.Pid) {
			oldExited = true
			break
		}
		if time.Since(started) >= 30*time.Second {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	took := time.Since(started)
	// Release the parked pass whatever happened, so nothing waits on it.
	if err := os.WriteFile(filepath.Join(hooks, "sessionwiki_sync_pass.continue"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if !status.Success() {
		t.Fatal(log)
	}
	if !strings.Contains(log, "replacing the daemon") {
		t.Fatalf("the newer client replaced the daemon: %s", log)
	}
	if took >= 30*time.Second {
		t.Fatalf("the handoff waited %v for a SessionWiki sync: %s", took, log)
	}
	replacement := readDaemonMetadata(t, metadataPath)
	if replacement.Pid == old.Pid {
		t.Fatal("the daemon was not replaced")
	}
	if !oldExited {
		t.Fatal("the old daemon exited without finishing its sync")
	}
}

// While a handoff waits, the client replacing the daemon and a client queued
// behind it both say what the old daemon is still finishing, with its age,
// instead of a line that names nothing.
// Hard-won: c87e5e887f: The same handoff stall hid its blocker from clients; this checks each waiting client reports the outstanding SessionWiki sync.
func TestEveryClientWaitingOnAHandoffNamesWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	currentStore(t, storage)
	busy := filepath.Join(storage.path(), "work-in-flight")
	if err := os.WriteFile(busy, []byte("accepted work"), 0o666); err != nil {
		t.Fatal(err)
	}
	old := startOldDaemon(t, storage, "2.21.0", client.ProtocolVersion,
		[2]string{"MJ_TEST_UPGRADE_BUSY_FILE", busy},
		[2]string{"MJ_TEST_UPGRADE_BLOCKERS", "session lifecycle (1m 05s)"})
	deadline := time.Now().Add(30 * time.Second)
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(filepath.Join(storage.path(), "data/daemon.json")) },
		"fixture did not become ready")
	named := "session lifecycle (1m 05s)"
	replacingLog := filepath.Join(storage.path(), "replacing.log")
	queuedLog := filepath.Join(storage.path(), "queued.log")
	type result struct {
		status *os.ProcessState
		output string
		err    error
	}
	run := func(command *exec.Cmd, log string) chan result {
		finished := make(chan result, 1)
		go func() {
			status, output, err := runClientWithDeadlineErr(command, log)
			finished <- result{status, output, err}
		}()
		return finished
	}
	replacing := run(ordinaryStartupCommand(t, storage), replacingLog)
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(busy + ".observed") }, "client did not ask for safe handoff")
	queued := run(ordinaryStartupCommand(t, storage), queuedLog)
	// Both print their first notice after the startup notice delay.
	waitUntil(t, time.Now().Add(60*time.Second), 50*time.Millisecond, func() bool {
		for _, log := range []string{replacingLog, queuedLog} {
			text, err := os.ReadFile(log)
			if err != nil || !strings.Contains(string(text), named) {
				return false
			}
		}
		return true
	}, "a waiting client did not name the blocker: replacing=%s queued=%s", readOrError(replacingLog), readOrError(queuedLog))
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	for _, finished := range []chan result{replacing, queued} {
		outcome := <-finished
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		if !outcome.status.Success() {
			t.Fatal(outcome.output)
		}
	}
	replacingText, err := os.ReadFile(replacingLog)
	if err != nil {
		t.Fatal(err)
	}
	queuedText, err := os.ReadFile(queuedLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(replacingText), fmt.Sprintf("Mjolnir upgrade is waiting for: %s", named)) {
		t.Fatal(string(replacingText))
	}
	if !strings.Contains(string(queuedText), fmt.Sprintf("waiting for another client to finish the daemon handoff; the running daemon is finishing: %s", named)) {
		t.Fatal(string(queuedText))
	}
	if !old.wait().Success() {
		t.Fatal("the old daemon did not exit cleanly")
	}
}

// readOrError is the text of the file at path, or the error that kept it from
// being read (Rust formats the Result).
func readOrError(path string) string {
	text, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	return string(text)
}

// `mj review start` reports what the daemon decided. The daemon used to
// answer 202 as soon as it admitted the action, so the command printed
// "review started" and exited 0, and the review host's refusal reached only
// the daemon log. Here the refusal comes from the review host through the
// daemon's real action loop: a stopped session has no live session for a
// review to attach to.
// Hard-won: DSH campaign 2026-10-23 (D-9): review start answered accepted before the daemon refused it
func TestReviewStartFailsWithTheReasonTheDaemonRefusedIt(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	if err := os.WriteFile(filepath.Join(storage.path(), "config/config.toml"),
		[]byte("version = 1\n[phone]\nenabled = true\nbind = \"127.0.0.1:0\"\ntailscale_detect = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(storage.path(), "data/mj.sqlite3")
	if err := os.MkdirAll(filepath.Dir(database), 0o777); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspaceAt(database, "Review")
	if err != nil {
		t.Fatal(err)
	}
	var session core.SessionRecord
	record, err := json.Marshal(map[string]any{
		"id": "stopped-session", "workspace_id": workspace.ID,
		"title": "Stopped session", "harness_kind": "codex",
		"last_profile": "codex", "bundle_id": "review", "target_template_id": "localhost",
		"state": "stopped", "created_at": "2026-10-23T00:00:00Z", "updated_at": "2026-10-23T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(record, &session); err != nil {
		t.Fatal(err)
	}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	if err := store.SaveStateTo(database, &state); err != nil {
		t.Fatal(err)
	}

	command := upgradeCommand(t, storage, "review", "start", "--session", "stopped-session")
	agentIsolationUnder(t, storage.path()).apply(command)
	status, log := runClientWithDeadline(t, command, filepath.Join(storage.path(), "review.log"))
	if status.Success() {
		t.Fatal(log)
	}
	if !strings.Contains(log, "409 Conflict: session stopped-session is not managed; resume the session before requesting review") {
		t.Fatal(log)
	}
	if strings.Contains(log, "review started") {
		t.Fatal(log)
	}
}

func TestForceStopClearsOnlyTheUnreachableLegacyContainerRecord(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	address := unusedLoopbackAddress(t)
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             0,
		Address:         address,
		Token:           "legacy-container-fixture",
		StartedAt:       "2026-11-23T00:00:00Z",
		BuildVersion:    core.PackageVersion,
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	path := filepath.Join(data, "daemon.json")
	body, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o666); err != nil {
		t.Fatal(err)
	}
	apiPath := client.APIEndpointPathIn(data)
	if err := client.WriteAPIEndpointTo(apiPath, &client.APIEndpointMetadata{
		Address:         metadata.Address,
		Token:           "stale-http",
		Pid:             0,
		InstanceID:      "stopped",
		ProtocolVersion: client.ProtocolVersion,
	}); err != nil {
		t.Fatal(err)
	}
	output := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if output.Status.Success() {
		t.Fatal("a plain stop cleared an unreachable record")
	}
	if !strings.Contains(string(output.Stderr), "mj daemon stop --force") {
		t.Fatalf("%s", output.Stderr)
	}
	if !exists(path) {
		t.Fatal("a plain stop removed the daemon record")
	}
	if !exists(apiPath) {
		t.Fatal("a plain stop removed the API endpoint")
	}

	output = runCaptured(t, upgradeCommand(t, storage, "daemon", "stop", "--force"))
	stderr := string(output.Stderr)
	if !output.Status.Success() {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "Cleared the stale container daemon record") {
		t.Fatal(stderr)
	}
	if exists(path) {
		t.Fatal("a forced stop kept the daemon record")
	}
	if exists(apiPath) {
		t.Fatal("a forced stop kept the API endpoint")
	}
	if exists(filepath.Join(data, "daemon-container.json")) {
		t.Fatal("a forced stop left a container record")
	}
}

// An `mj` for the store at data/config with no `--instance`, so the store
// seeds its own random ownership identity the way a default install does.
func fenceCommand(t testing.TB, storage *daemonStorage, data, config string, args ...string) *exec.Cmd {
	t.Helper()
	command := ownTestDaemons(mjCommand(t, args...))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	setEnv(command, "XDG_RUNTIME_DIR", storage.path())
	// `AgentIsolation` points the XDG directories at the shared fixture root;
	// this test's stores are the explicit directories above.
	agentIsolationUnder(t, storage.path()).apply(command)
	if storage.privateServer {
		unsetEnv(command, "MJ_DATABASE_URL")
	}
	return command
}

func runFenceCommand(t testing.TB, storage *daemonStorage, data, config string, args ...string) (bool, string) {
	t.Helper()
	name := strings.NewReplacer("/", "_", ":", "_").Replace(strings.Join(args, "-"))
	log := filepath.Join(storage.path(), fmt.Sprintf("fence-%s-%s.log", name, filepath.Base(data)))
	status, output := runClientWithDeadline(t, fenceCommand(t, storage, data, config, args...), log)
	return status.Success(), output
}

func copyDirectory(t testing.TB, from, to string) {
	t.Helper()
	if err := os.MkdirAll(to, 0o777); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		target := filepath.Join(to, entry.Name())
		switch {
		case entry.IsDir():
			copyDirectory(t, filepath.Join(from, entry.Name()), target)
		case entry.Type().IsRegular():
			body, err := os.ReadFile(filepath.Join(from, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, body, 0o666); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func storedDaemonPID(t testing.TB, data string) uint32 {
	t.Helper()
	return readDaemonMetadata(t, filepath.Join(data, "daemon.json")).Pid
}

// `mj daemon fence` stops a running daemon and leaves the store refusing
// every daemon, whether started by a client or by `daemon-run`; the refusal
// travels with a copy of the data directory, worded for a copy; `unfence`
// restores startup; and the copy keeps the ownership identity.
func TestDaemonFenceStopsTheDaemonRefusesClientsAndFollowsACopy(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	// The copy of a data directory has the records only when they are in it.
	storage.privateServer = true
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")

	ok, output := runFenceCommand(t, storage, data, config, "daemon", "endpoint", "--json")
	if !ok {
		t.Fatal(output)
	}
	pid := storedDaemonPID(t, data)
	if !processExists(pid) {
		t.Fatal("the daemon is not running")
	}
	started, known := client.ProcessStartTime(pid)
	if !known {
		t.Fatal("the daemon's start time is unknown")
	}
	identity, err := os.ReadFile(filepath.Join(data, "instance-identity"))
	if err != nil {
		t.Fatal(err)
	}
	if len(identity) != 16 {
		t.Fatalf("a new store gets a random identity, got %d bytes", len(identity))
	}

	ok, output = runFenceCommand(t, storage, data, config, "daemon", "fence", "--to", "ssh://b", "--note", "test")
	if !ok {
		t.Fatal(output)
	}
	if !strings.Contains(output, "Fenced the store") {
		t.Fatal(output)
	}
	// The fence starts the database server, and Windows soon gives a number
	// to another process.
	if now, known := client.ProcessStartTime(pid); known && now == started && processExists(pid) {
		t.Fatal("fence left the daemon running")
	}

	// A client is refused before it spawns a daemon.
	ok, output = runFenceCommand(t, storage, data, config, "daemon", "endpoint", "--json")
	if ok {
		t.Fatal(output)
	}
	for _, expected := range []string{"was moved to ssh://b", "Note: test", "Do not run `mj daemon unfence`"} {
		if !strings.Contains(output, expected) {
			t.Fatalf("the refusal lacks %q: %s", expected, output)
		}
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a daemon was started")
	}

	ok, output = runFenceCommand(t, storage, data, config, "daemon", "status")
	if !ok {
		t.Fatal(output)
	}
	if !strings.Contains(output, "daemon is stopped") {
		t.Fatal(output)
	}
	if !strings.Contains(output, "The store is fenced") {
		t.Fatal(output)
	}

	// A copy refuses too, in the words for a copy, and keeps the identity.
	copyData := filepath.Join(storage.path(), "copy-data")
	copyConfig := filepath.Join(storage.path(), "copy-config")
	copyDirectory(t, data, copyData)
	copyDirectory(t, config, copyConfig)
	ok, output = runFenceCommand(t, storage, copyData, copyConfig, "daemon", "endpoint", "--json")
	if ok {
		t.Fatal(output)
	}
	if !strings.Contains(output, "is a copy fenced on") {
		t.Fatal(output)
	}
	if !strings.Contains(output, "mj daemon unfence") {
		t.Fatal(output)
	}
	if exists(filepath.Join(copyData, "daemon.json")) {
		t.Fatal("a daemon was started on the copy")
	}

	ok, output = runFenceCommand(t, storage, copyData, copyConfig, "daemon", "unfence")
	if !ok {
		t.Fatal(output)
	}
	ok, output = runFenceCommand(t, storage, copyData, copyConfig, "daemon", "endpoint", "--json")
	if !ok {
		t.Fatal(output)
	}
	copied, err := os.ReadFile(filepath.Join(copyData, "instance-identity"))
	if err != nil {
		t.Fatal(err)
	}
	if string(copied) != string(identity) {
		t.Fatal("the copy runs under the original's ownership identity")
	}
	ok, output = runFenceCommand(t, storage, copyData, copyConfig, "daemon", "stop")
	if !ok {
		t.Fatal(output)
	}

	// The original is still fenced until it is unfenced there.
	ok, output = runFenceCommand(t, storage, data, config, "daemon", "unfence")
	if !ok {
		t.Fatal(output)
	}
	if !strings.Contains(output, "Removed the fence") {
		t.Fatal(output)
	}
	ok, output = runFenceCommand(t, storage, data, config, "daemon", "endpoint", "--json")
	if !ok {
		t.Fatal(output)
	}
	ok, output = runFenceCommand(t, storage, data, config, "daemon", "stop")
	if !ok {
		t.Fatal(output)
	}
}

// A client that waits on `daemon-start.lock` while a fence is being written
// reads the fence after it gets the lock and refuses, instead of spawning a
// daemon on the store the fence just closed.
func TestAClientWaitingOnTheStartLockSeesTheFenceInsteadOfSpawning(t *testing.T) {
	t.Parallel()
	// The Rust original was `#[cfg(unix)]`: it writes the fence row's data
	// directory as the path's bytes, which is the stored form on Unix only
	// (Windows stores UTF-16).
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")

	// Create the store and its fence table, then leave it unfenced.
	for _, args := range [][]string{{"daemon", "fence", "--to", "ssh://b"}, {"daemon", "unfence"}} {
		ok, output := runFenceCommand(t, storage, data, config, args...)
		if !ok {
			t.Fatal(output)
		}
	}

	lock, err := core.AcquireFileLockBlocking(filepath.Join(data, "daemon-start.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Drop)

	log := filepath.Join(storage.path(), "waiting-client.log")
	output, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	waitingCommand := fenceCommand(t, storage, data, config, "daemon", "endpoint", "--json")
	waitingCommand.Stdout = output
	waitingCommand.Stderr = output
	waiting := spawn(t, waitingCommand)
	time.Sleep(2 * time.Second)
	if waiting.tryWait() != nil {
		text, _ := os.ReadFile(log)
		t.Fatalf("the client did not wait for the start lock: %s", text)
	}

	// The fence lands while the client is waiting.
	// Written as the store writes it: a path is a blob in the platform's
	// own encoding (UTF-16 on Windows), which raw UTF-8 bytes are not.
	connection := openStore(t, data)
	if err := store.SetStoreFence(connection, &store.StoreFenceRecord{
		Destination:   "ssh://b",
		FencedAt:      "2026-11-25T00:00:00Z",
		FencedHost:    core.LocalHostName(),
		FencedDataDir: data,
	}); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}

	status := waiting.wait()
	text, _ := os.ReadFile(log)
	if status.Success() {
		t.Fatal(string(text))
	}
	if !strings.Contains(string(text), "was moved to ssh://b") {
		t.Fatal(string(text))
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("a daemon was started")
	}
}
