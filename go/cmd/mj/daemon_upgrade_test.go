// Port of mj-cli/tests/daemon_startup.rs, in this file the tests of the
// loopback API and daemon identity, of upgrades from an old store and an old
// daemon, and of the refusals that must not start a daemon.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestTheLoopbackAPIIsReadyWithPhoneAccessDisabled(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	daemonPath := filepath.Join(data, "daemon.json")
	apiPath := client.APIEndpointPathIn(data)
	run := func(args ...string) string {
		output := runCaptured(t, upgradeCommand(t, storage, args...))
		if !output.Status.Success() {
			t.Fatalf("%s", output.Stderr)
		}
		return string(output.Stdout)
	}

	apiInfo := run("api-info", "--json")
	metadata := readDaemonMetadata(t, daemonPath)
	endpoint, err := client.ReadAPIEndpointFrom(apiPath)
	if err != nil || endpoint == nil {
		t.Fatalf("the daemon published no API endpoint: %v", err)
	}
	baseURL := fmt.Sprintf("http://%s/api/v1", endpoint.Address)
	var info map[string]any
	if err := json.Unmarshal([]byte(apiInfo), &info); err != nil {
		t.Fatal(err)
	}
	if info["base_url"] != baseURL {
		t.Fatalf("api-info names %v, want %s", info["base_url"], baseURL)
	}
	if !endpoint.Address.Addr().IsLoopback() {
		t.Fatalf("the API listens on %s", endpoint.Address)
	}
	if endpoint.Pid != metadata.Pid {
		t.Fatalf("endpoint pid %d, daemon pid %d", endpoint.Pid, metadata.Pid)
	}
	if endpoint.ProtocolVersion != metadata.ProtocolVersion {
		t.Fatalf("endpoint protocol %d, daemon protocol %d", endpoint.ProtocolVersion, metadata.ProtocolVersion)
	}
	if endpoint.Token == metadata.Token {
		t.Fatal("TCP and HTTP secrets must differ")
	}
	// The Rust original checked the mode under `#[cfg(unix)]` only: a
	// Windows file has no owner-only permission bits to read back.
	if runtime.GOOS != "windows" {
		info2, err := os.Stat(apiPath)
		if err != nil {
			t.Fatal(err)
		}
		if info2.Mode().Perm() != 0o600 {
			t.Fatalf("the API endpoint file has mode %o", info2.Mode().Perm())
		}
	}

	persistedBytes, err := os.ReadFile(filepath.Join(data, "api-token"))
	if err != nil {
		t.Fatal(err)
	}
	persistedToken := string(persistedBytes)
	if strings.TrimSpace(run("api-token")) != strings.TrimSpace(persistedToken) {
		t.Fatal("mj api-token does not print the persisted token")
	}
	if endpoint.Token == strings.TrimSpace(persistedToken) {
		t.Fatal("the endpoint token is the persisted token")
	}

	func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		daemon, err := client.DaemonClientConnect(ctx, metadata)
		if err != nil {
			t.Fatal(err)
		}
		defer daemon.Close()
		identity, err := daemon.Identity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if identity.InstanceID != endpoint.InstanceID {
			t.Fatalf("daemon instance %q, endpoint instance %q", identity.InstanceID, endpoint.InstanceID)
		}
		terminal, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
		if err != nil {
			t.Fatal(err)
		}
		access, err := terminal.WebAccess(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := access.(client.WebViewerAccessUnavailable); !ok {
			t.Fatalf("web access is %T, want unavailable", access)
		}
		status, err := daemon.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := status.PhoneStatus.(client.WebViewerStatusDisabled); !ok {
			t.Fatalf("phone status is %T, want disabled", status.PhoneStatus)
		}

		httpClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
		for _, test := range []struct {
			route  string
			token  string
			status int
		}{
			{"options", endpoint.Token, http.StatusOK},
			{"options", persistedToken, http.StatusOK},
			{"settings", endpoint.Token, http.StatusUnauthorized},
		} {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/"+test.route, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(test.token))
			response, err := httpClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode != test.status {
				t.Fatalf("%s answered %d, want %d", test.route, response.StatusCode, test.status)
			}
		}
	}()
	run("daemon", "stop")
	if exists(daemonPath) {
		t.Fatal("the stopped daemon left its metadata")
	}
	if endpoint, err := client.ReadAPIEndpointFrom(apiPath); err != nil || endpoint != nil {
		t.Fatalf("the stopped daemon left its API endpoint: %v %v", endpoint, err)
	}
}

func TestDaemonAPITokenOverrideHonorsNonemptyValues(t *testing.T) {
	t.Parallel()
	for _, token := range []string{"selected-http-token", ""} {
		func() {
			storage := upgradeStorage(t)
			defer storage.close()
			output := runCaptured(t, setEnv(upgradeCommand(t, storage, "api-info", "--json"), "MJ_DAEMON_API_TOKEN", token))
			if !output.Status.Success() {
				t.Fatalf("%s", output.Stderr)
			}
			path := client.APIEndpointPathIn(filepath.Join(storage.path(), "data"))
			endpoint, err := client.ReadAPIEndpointFrom(path)
			if err != nil || endpoint == nil {
				t.Fatalf("the daemon published no API endpoint: %v", err)
			}
			if token == "" {
				if len(endpoint.Token) != 64 {
					t.Fatalf("token %q is not 64 characters", endpoint.Token)
				}
				for _, character := range []byte(endpoint.Token) {
					if !('0' <= character && character <= '9' || 'a' <= character && character <= 'f' || 'A' <= character && character <= 'F') {
						t.Fatalf("token %q is not hexadecimal", endpoint.Token)
					}
				}
			} else if endpoint.Token != token {
				t.Fatalf("token %q, want %q", endpoint.Token, token)
			}
			stopped := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
			if !stopped.Status.Success() {
				t.Fatalf("%s", stopped.Stderr)
			}
		}()
	}
}

// A replacement daemon is a new start, and a client proves that from the
// daemon alone: no PID, no `/proc`, and the same answer on every platform.
// The daemon's control connection, its API endpoint and its runtime feed
// give the same identity.
func TestADaemonReportsAFreshIdentityForEachStart(t *testing.T) {
	t.Parallel()
	identity := func(storage *daemonStorage) client.DaemonIdentity {
		data := filepath.Join(storage.path(), "data")
		metadata := readDaemonMetadata(t, filepath.Join(data, "daemon.json"))
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		daemon, err := client.DaemonClientConnect(ctx, metadata)
		if err != nil {
			t.Fatal(err)
		}
		defer daemon.Close()
		identity, err := daemon.Identity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if identity.BuildVersion != metadata.BuildVersion {
			t.Fatalf("identity build %q, metadata build %q", identity.BuildVersion, metadata.BuildVersion)
		}
		if identity.Placement.Kind != client.DaemonPlacementKindHost {
			t.Fatalf("placement %+v, want host", identity.Placement)
		}
		if identity.InstanceID == "" {
			t.Fatal("the daemon reported no instance id")
		}
		// Stored settings come from the daemon, not the file.
		endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(data))
		if err != nil || endpoint == nil {
			t.Fatalf("the daemon published no API endpoint: %v", err)
		}
		if endpoint.InstanceID != identity.InstanceID {
			t.Fatalf("endpoint instance %q, daemon instance %q", endpoint.InstanceID, identity.InstanceID)
		}
		http, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
		if err != nil {
			t.Fatal(err)
		}
		config, err := http.Config(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if config.Phone.Enabled {
			t.Fatal("the daemon reports phone access enabled")
		}
		// The runtime feed publishes under the same identity, so a client
		// can tell whether a quota snapshot came from the daemon it reached.
		frame, err := http.RuntimeChanges(ctx, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Cursor.Incarnation != identity.InstanceID {
			t.Fatalf("runtime feed incarnation %q, daemon instance %q", frame.Cursor.Incarnation, identity.InstanceID)
		}
		return identity
	}

	storage := upgradeStorage(t)
	output := runCaptured(t, ordinaryStartupCommand(t, storage))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	before := identity(storage)

	output = runCaptured(t, upgradeCommand(t, storage, "daemon", "restart"))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	after := identity(storage)
	if before.InstanceID == after.InstanceID {
		t.Fatal("a restarted daemon must report a new start identity")
	}
}

// Hard-won: 92b39c9da: suspending the launcher's session deleted the daemon's working directory.
func TestDaemonWorkingDirectorySurvivesRemovalOfTheLaunchingCheckout(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("Rust compiles this test for Linux only")
	}
	storage := upgradeStorage(t)
	home := filepath.Join(storage.path(), "home")
	checkout := filepath.Join(storage.path(), "checkout")
	for _, directory := range []string{home, checkout} {
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\nname = Test User\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	command := setEnv(ordinaryStartupCommand(t, storage), "HOME", home)
	command.Dir = checkout
	output := runCaptured(t, command)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	metadata := readDaemonMetadata(t, filepath.Join(storage.path(), "data/daemon.json"))
	daemonCwd := fmt.Sprintf("/proc/%d/cwd", metadata.Pid)
	if err := os.Remove(checkout); err != nil {
		t.Fatal(err)
	}
	git := setEnv(newCommand("git", "config", "--global", "--includes", "--null", "--list"), "HOME", home)
	git.Dir = daemonCwd
	output = runCaptured(t, git)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	target, err := os.Readlink(daemonCwd)
	if err != nil {
		t.Fatal(err)
	}
	if target != home {
		t.Fatalf("the daemon's working directory is %s, want %s", target, home)
	}
}

// oldStore is the fixture's store in the shape release 2.15.0 had it.
func oldStore(t testing.TB, storage *daemonStorage) string {
	t.Helper()
	path := currentStore(t, storage)
	connection := openSQLite(t, path)
	// 2.15.0's actual shape, not only a changed PRAGMA: migration 44 must
	// create the missing cache and advance the compatibility floor.
	// Hard-won: 803c9fe1: rewound upgrade fixtures retained the later mailbox failure column.
	// Hard-won: #1302: the old-store fixture must also remove the notification epoch.
	// Hard-won: 5f5e74082: kept current GitHub watch tables, so migration 85 found no v84 columns to drop.
	// Hard-won: a58ad7eb8: kept migration 116's prompt_history triggers, which name sessions, so migration 68's table rebuild failed.
	// Restore the singleton preference table used before schema 101.
	// Restore the review table before migrations 104 and 106 add these columns.
	// Restore prompt_history before migration 116 adds its triggers, search table and command column.
	// Hard-won: #1187: revision-121 cleanup triggers referenced tables removed by this legacy fixture.
	// Hard-won: 128c9a3de: revision-126 fixtures omitted historical harness constraints.
	// Hard-won: 98c2e5999: kept revision 193's pin_id, which its migration adds, so every upgrade from this store failed.
	// Hard-won: 19a2cadff: kept revision 194's session_notices.words the same way.
	executeBatch(t, connection, `ALTER TABLE session_targets DROP COLUMN data_root;
         ALTER TABLE session_mirrors DROP COLUMN manifest_sha256;
         DROP TRIGGER tool_detail_insert;
         DROP TRIGGER tool_detail_update;
         DROP TABLE tool_detail_pending;
         DROP TABLE tool_detail_backfill;
         DROP INDEX materialized_transcript_update_ordinal;
         DROP INDEX materialized_transcript_unsettled;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_offset;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_len;
         ALTER TABLE materialized_transcript_items DROP COLUMN item_kind;
         ALTER TABLE materialized_transcript_items DROP COLUMN settled;
         ALTER TABLE materialized_transcript_items DROP COLUMN update_ordinal;
         DROP INDEX IF EXISTS session_moves_source_environment;
         DROP INDEX IF EXISTS retained_move_sources_environment;
         ALTER TABLE session_moves DROP COLUMN source_environment_id;
         ALTER TABLE retained_move_sources DROP COLUMN environment_id;
         DROP TRIGGER IF EXISTS environment_report_registered;
         DROP TRIGGER IF EXISTS environment_report_updated;
         DROP TRIGGER IF EXISTS reclaimed_environment_owner_deleted;
         DROP TRIGGER IF EXISTS reclaimed_environment_binding_deleted;
         DROP TABLE IF EXISTS environment_reports;
         DROP TABLE IF EXISTS environment_bindings;
         DROP TABLE IF EXISTS environment_workers;
         DROP TABLE IF EXISTS environments;
         DROP TRIGGER IF EXISTS session_rows_deleted;
         DROP TRIGGER IF EXISTS session_rows_destroyed;
         DROP TRIGGER IF EXISTS mailbox_outbox_live_target;
         DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
         DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
         DROP TRIGGER IF EXISTS github_watch_items_live_creator;
         DROP TRIGGER IF EXISTS github_watch_classifications_live_session;
         DROP TRIGGER IF EXISTS github_watch_classification_failures_live_session;
         DROP TRIGGER prompt_history_top_level_only;
         DROP TRIGGER prompt_history_child_registered;
         DROP TRIGGER prompt_history_session_destroyed;
         DROP TRIGGER prompt_history_text_insert;
         DROP TRIGGER prompt_history_text_delete;
         DROP TRIGGER prompt_history_text_update;
         DROP TABLE prompt_history_text;
         DROP INDEX prompt_history_command;
         ALTER TABLE sessions DROP COLUMN no_github_credentials;
         ALTER TABLE prompt_history DROP COLUMN command_id;
         ALTER TABLE turn_review_state ADD COLUMN active TEXT;
         ALTER TABLE turn_review_state DROP COLUMN open_reviews;
         ALTER TABLE turn_review_state DROP COLUMN push_findings;
         ALTER TABLE turn_review_state DROP COLUMN pending_followup;
         ALTER TABLE turn_review_state DROP COLUMN forward_attempts;
         ALTER TABLE turn_review_state DROP COLUMN declined_findings;
         ALTER TABLE subagent_sessions DROP COLUMN notification_epoch;
         ALTER TABLE mailbox_outbox DROP COLUMN failure;
         DROP TABLE quota_reset_cache;
         DROP TRIGGER subagent_accounting_kind_insert;
         DROP TRIGGER subagent_accounting_kind_update;
         DROP TABLE subagent_accounting;
         DROP TABLE session_turn_selections;
         DROP TABLE IF EXISTS decision_card_appends;
         DROP TABLE IF EXISTS decision_card_sequence;
         DROP TABLE IF EXISTS decision_cards;
         DROP TABLE IF EXISTS github_query_subscriptions;
         DROP TABLE IF EXISTS github_query_requests;
         DROP TABLE IF EXISTS github_query_cancellations;
         DROP TABLE IF EXISTS github_watch_subscriptions;
         DROP TABLE IF EXISTS github_watch_self_actions;
         DROP TABLE IF EXISTS github_watch_tool_cursors;
         DROP TABLE IF EXISTS github_watch_classification_failures;
         DROP TABLE github_seen_items;
         DROP TABLE github_watch_items;
         DROP TABLE IF EXISTS github_watch_classifications;
         DROP TABLE github_watch_cursors;
         ALTER TABLE subagent_preference RENAME TO subagent_preference_profiled;
         CREATE TABLE subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
         INSERT INTO subagent_preference(singleton, policy)
             SELECT 1, policy FROM subagent_preference_profiled WHERE profile_id='';
         DROP TABLE subagent_preference_profiled;
         PRAGMA writable_schema=ON;
         UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '')
             WHERE type='table' AND name='sessions';
         UPDATE sqlite_schema SET sql=replace(sql, 'harness_kind TEXT NOT NULL',
             'harness_kind TEXT NOT NULL CHECK(harness_kind IN (''codex'',''claude'',''kimi'',''grok'',''deepseek'',''muse'',''zcode''))')
             WHERE type='table' AND name IN ('sessions','hidden_native_sessions');
         PRAGMA writable_schema=RESET;
         ALTER TABLE sessions ADD COLUMN container_cpus TEXT;
         ALTER TABLE sessions ADD COLUMN container_memory TEXT;
         ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json;
         ALTER TABLE materialized_sessions DROP COLUMN last_agent_text_at_ms;
         ALTER TABLE mailbox_delivery_state DROP COLUMN pin_id;
         ALTER TABLE session_notices DROP COLUMN words;
         ALTER TABLE sessions DROP COLUMN close_kind;
         DELETE FROM schema_migrations WHERE version > 43;
         UPDATE schema_compatibility SET minimum_compatible_version = 43;
         PRAGMA user_version = 43;`)
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// describedBuild is the version and short revision a startup notice names,
// without the commit and build times. Take it from the production formatter so
// a version of a different length, or a different revision abbreviation, still
// matches.
func describedBuild(t *testing.T, published string) string {
	t.Helper()
	identity, err := client.BuildIdentityParse(published)
	if err != nil {
		t.Fatalf("this test's build identities parse: %v", err)
	}
	first, _, _ := strings.Cut(identity.Describe(), ", ")
	return first
}

// sameReleaseBuild is the `build_version` a daemon of this release publishes
// when it was built from revision, committed commitOffset seconds after this
// build's commit. A nil commitOffset publishes no commit time.
func sameReleaseBuild(t testing.TB, revision byte, commitOffset *int64) string {
	t.Helper()
	published := core.PackageVersion + "+" + strings.Repeat(string(revision), 40)
	if commitOffset != nil {
		commit, err := strconv.ParseInt(mjExecutable(t).commitTime, 10, 64)
		if err != nil {
			t.Fatalf("this test build knows its commit time: %v", err)
		}
		published += fmt.Sprintf(".c%d", commit+*commitOffset)
	}
	return published
}

func currentStore(t testing.TB, storage *daemonStorage) string {
	t.Helper()
	path := filepath.Join(storage.path(), "data/mj.sqlite3")
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	state := core.NewStateState()
	if err := store.SaveStateTo(path, &state); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWorkspaceAt(path, "Keep my workspace"); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertUpgraded(t testing.TB, path string) {
	t.Helper()
	connection := openSQLite(t, path)
	defer connection.Close()
	if revision := queryInt64(t, connection, "PRAGMA user_version"); revision < 44 {
		t.Fatalf("the store is at revision %d, want at least 44", revision)
	}
	if count := queryInt64(t, connection, "SELECT count(*) FROM quota_reset_cache"); count != 0 {
		t.Fatalf("quota_reset_cache holds %d rows", count)
	}
	if count := queryInt64(t, connection, "SELECT count(*) FROM workspaces WHERE name = 'Keep my workspace'"); count != 1 {
		t.Fatalf("%d workspaces named 'Keep my workspace'", count)
	}
}

// startOldDaemon starts the fixture below as a real process that holds the
// store's writer lock and speaks only the frozen management protocol.
func startOldDaemon(t *testing.T, storage *daemonStorage, version string, protocol uint32, environment ...[2]string) *child {
	t.Helper()
	command := rerunTest(t, "TestOldDaemonFixture")
	setEnv(command, "MJ_TEST_OLD_DAEMON_VERSION", version)
	setEnv(command, "MJ_TEST_OLD_PROTOCOL", strconv.FormatUint(uint64(protocol), 10))
	for _, entry := range environment {
		setEnv(command, entry[0], entry[1])
	}
	setEnv(command, "MJ_INSTANCE", "upgrade-test")
	setEnv(command, "MJ_DATA_DIR", filepath.Join(storage.path(), "data"))
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage.path(), "config"))
	return spawn(t, command)
}

// A real process holding the old writer lock, speaking only the frozen
// management protocol. It deliberately cannot migrate its store. Running the
// new CLI must retire it before opening a current reader.
func TestOldDaemonFixture(t *testing.T) {
	version, ok := os.LookupEnv("MJ_TEST_OLD_DAEMON_VERSION")
	if !ok {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Drop()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	protocolText := os.Getenv("MJ_TEST_OLD_PROTOCOL")
	parsed, err := strconv.ParseUint(protocolText, 10, 32)
	if err != nil {
		t.Fatalf("MJ_TEST_OLD_PROTOCOL %q: %v", protocolText, err)
	}
	protocolVersion := uint32(parsed)
	// Every daemon of the current protocol answers `Identity`, and clients
	// treat a failed one as a failure. A daemon of an older protocol is never
	// asked.
	var identity *client.DaemonIdentity
	if protocolVersion == client.ProtocolVersion {
		identity = &client.DaemonIdentity{
			InstanceID:   fmt.Sprintf("upgrade-fixture-%d", os.Getpid()),
			BuildVersion: version,
			Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
		}
	}
	address := listener.Addr().(*net.TCPAddr).AddrPort()
	metadata := client.DaemonMetadata{
		ProtocolVersion: protocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.AddrPortFrom(address.Addr().Unmap(), address.Port()),
		Token:           "isolated-upgrade-fixture",
		StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
		BuildVersion:    version,
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	body, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	// Tests wait for this file to exist and then parse it, so it must appear whole.
	if err := core.AtomicWrite(client.MetadataPath(), body); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var stopOnce sync.Once
	var connections sync.WaitGroup
	var openMu sync.Mutex
	open := map[net.Conn]struct{}{}
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			openMu.Lock()
			open[stream] = struct{}{}
			openMu.Unlock()
			connections.Add(1)
			go func() {
				defer connections.Done()
				defer stream.Close()
				serveOldDaemon(stream, identity, version, func() { stopOnce.Do(func() { close(stop) }) })
			}()
		}
	}()
	<-stop
	_ = listener.Close()
	openMu.Lock()
	for stream := range open {
		_ = stream.Close()
	}
	openMu.Unlock()
	connections.Wait()
	if err := os.Remove(client.MetadataPath()); err != nil {
		t.Fatal(err)
	}
}

// serveOldDaemon answers one connection of the old-daemon fixture.
func serveOldDaemon(stream net.Conn, identity *client.DaemonIdentity, version string, stopServing func()) {
	for {
		request, err := client.ReadFrame[client.RequestEnvelope](stream)
		if err != nil {
			return
		}
		busyFile, hasBusyFile := os.LookupEnv("MJ_TEST_UPGRADE_BUSY_FILE")
		busy := hasBusyFile && exists(busyFile)
		_, preparing := request.Action.(client.DaemonActionPrepareUpgrade)
		if preparing && busy {
			if err := os.WriteFile(busyFile+".observed", []byte("waiting"), 0o666); err != nil {
				panic(err)
			}
		}
		// A daemon that predates `UpgradeBlockers` cannot decode the frame:
		// it fails the request and drops the connection. The client must
		// fall back to the notice that names no work. A current daemon names
		// its blockers.
		blockers, hasBlockers := os.LookupEnv("MJ_TEST_UPGRADE_BLOCKERS")
		_, asking := request.Action.(client.DaemonActionUpgradeBlockers)
		if asking && !hasBlockers {
			return
		}
		_, stopRequested := request.Action.(client.DaemonActionStop)
		stopping := stopRequested || (preparing && !busy)
		var reply client.DaemonReply
		switch request.Action.(type) {
		case client.DaemonActionPing:
			reply = client.DaemonReplyPong{}
		case client.DaemonActionUpgradeBlockers:
			named := []string{}
			if hasBlockers {
				named = strings.Split(blockers, "|")
			}
			reply = client.DaemonReplyUpgradeBlockers{Blockers: named}
		case client.DaemonActionStop:
			if busy {
				panic("automatic upgrade cancelled accepted work")
			}
			reply = client.DaemonReplyDone{}
		case client.DaemonActionPrepareUpgrade:
			if busy {
				reply = client.DaemonReplyUpgradePending{}
			} else {
				reply = client.DaemonReplyDone{}
			}
		case client.DaemonActionIdentity:
			// A daemon from before `Identity` cannot decode the frame: it
			// drops the connection.
			if identity == nil {
				return
			}
			reply = client.DaemonReplyIdentity{Identity: *identity}
		// A daemon from before `Configuration` cannot decode the frame: it
		// drops the connection. Clients must treat that as an unknown
		// answer, not as a reason to keep asking.
		case client.DaemonActionLaunchIdentity, client.DaemonActionProveIdentity, client.DaemonActionStatus:
			panic(fmt.Sprintf("new client reused the old daemon: %#v", request.Action))
		}
		if err := client.WriteFrame(stream, client.ResponseEnvelope{
			ProtocolVersion: request.ProtocolVersion,
			RequestID:       request.RequestID,
			Result:          client.DaemonOk(reply),
		}); err != nil {
			panic(err)
		}
		if stopping {
			stopServing()
			return
		}
	}
}

// Hard-won: #1457: a `daemon.json` left by a daemon that died with its host made the client wait forever for a handoff nothing could accept.
func TestARecordWhoseDaemonDiedDoesNotBlockTheUpgrade(t *testing.T) {
	t.Parallel()
	current := client.ProtocolVersion
	// An older release, an older protocol, and a protocol this client cannot
	// speak: none of them has a process behind it.
	for _, test := range []struct {
		version  string
		protocol uint32
	}{
		{"2.21.0", current},
		{"2.21.0", current - 1},
		{"999.0.0", current + 1},
	} {
		func() {
			storage := upgradeStorage(t)
			defer storage.close()
			path := currentStore(t, storage)
			// An address that refused connections a moment ago, and the id of a
			// process that has exited.
			address := unusedLoopbackAddress(t)
			gone := spawn(t, mjCommand(t, "--version"))
			gone.wait()
			stale := client.DaemonMetadata{
				ProtocolVersion: test.protocol,
				Pid:             gone.id(),
				Address:         address,
				Token:           "died-with-the-host",
				StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
				BuildVersion:    test.version,
				Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
			}
			metadataPath := filepath.Join(storage.path(), "data/daemon.json")
			body, err := json.Marshal(stale)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(metadataPath, body, 0o666); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(storage.path(), "client.log")
			status, output := runClientWithDeadline(t, ordinaryStartupCommand(t, storage), log)
			if !status.Success() {
				t.Fatalf("%s/%d: %s", test.version, test.protocol, output)
			}
			started := readDaemonMetadata(t, metadataPath)
			if started.Token == stale.Token {
				t.Fatalf("%s/%d: the stale record was kept", test.version, test.protocol)
			}
			if !strings.HasPrefix(started.BuildVersion, mjExecutable(t).buildID()) {
				t.Fatal(started.BuildVersion)
			}
			if !exists(path) {
				t.Fatal("the store is gone")
			}
		}()
	}
}

// Hard-won: #1457: a daemon that died while the client waited for it to accept the handoff left the client waiting for ever.
func TestADaemonThatDiesDuringTheHandoffWaitIsReplaced(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	currentStore(t, storage)
	busy := filepath.Join(storage.path(), "work-in-flight")
	if err := os.WriteFile(busy, []byte("accepted work"), 0o666); err != nil {
		t.Fatal(err)
	}
	old := startOldDaemon(t, storage, "2.21.0", client.ProtocolVersion, [2]string{"MJ_TEST_UPGRADE_BUSY_FILE", busy})
	deadline := time.Now().Add(30 * time.Second)
	metadataPath := filepath.Join(storage.path(), "data/daemon.json")
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(metadataPath) }, "fixture did not become ready")
	stale := readDaemonMetadata(t, metadataPath)
	log := filepath.Join(storage.path(), "client.log")
	type result struct {
		status *os.ProcessState
		output string
		err    error
	}
	finished := make(chan result, 1)
	command := ordinaryStartupCommand(t, storage)
	go func() {
		status, output, err := runClientWithDeadlineErr(command, log)
		finished <- result{status, output, err}
	}()
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(busy + ".observed") }, "client did not ask for safe handoff")
	// Killed, not stopped: the record stays and the store guard is released by
	// the operating system.
	old.kill()
	client := <-finished
	if client.err != nil {
		t.Fatal(client.err)
	}
	if !client.status.Success() {
		t.Fatal(client.output)
	}
	started := readDaemonMetadata(t, metadataPath)
	if started.Token == stale.Token {
		t.Fatal("the dead daemon's record was kept")
	}
}

// Hard-won: #1457: a container daemon's store guard is in its volume, so a free host guard and an unanswered ping made a live, busy container daemon look gone.
func TestAContainerDaemonThatDoesNotAnswerIsNotReplaced(t *testing.T) {
	// The Rust original was `#[cfg(unix)]`: the container runtime it asks
	// is a shell script on PATH.
	storage := upgradeStorage(t)
	currentStore(t, storage)
	// A busy container daemon: its endpoint takes connections and answers none.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	bound := listener.Addr().(*net.TCPAddr).AddrPort()
	address := netip.AddrPortFrom(bound.Addr().Unmap(), bound.Port())
	var accepted atomic.Int64
	var connectionsMu sync.Mutex
	var connections []net.Conn
	t.Cleanup(func() {
		connectionsMu.Lock()
		defer connectionsMu.Unlock()
		for _, connection := range connections {
			_ = connection.Close()
		}
	})
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			connectionsMu.Lock()
			connections = append(connections, stream)
			connectionsMu.Unlock()
			accepted.Add(1)
		}
	}()
	// A container daemon's record: PID 0, an older build, and no host store
	// guard, which lives in the container's volume.
	stale := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             0,
		Address:         address,
		Token:           "busy-in-its-container",
		StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
		BuildVersion:    "2.21.0",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	metadataPath := filepath.Join(storage.path(), "data/daemon.json")
	body, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metadataPath, body, 0o666); err != nil {
		t.Fatal(err)
	}
	protocol := stale.ProtocolVersion
	record := client.ContainerDaemonRecord{
		Schema:          client.ContainerOwnerSchema,
		ProtocolVersion: &protocol,
		Runtime:         core.DaemonRuntimePodman,
		ContainerID:     "busy-container-id",
		ContainerName:   "busy-container",
		Address:         stale.Address,
		Token:           stale.Token,
		StartedAt:       stale.StartedAt,
	}
	recordBody, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage.path(), "data/daemon-container.json"), recordBody, 0o666); err != nil {
		t.Fatal(err)
	}

	tools := filepath.Join(storage.path(), "bin")
	if err := os.Mkdir(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(tools, "podman", `
case "$*" in
  'ps --all --no-trunc --filter id=busy-container-id --format {{.State}}'*) printf 'running\tbusy-container\n' ;;
  'top busy-container-id pid state args') printf 'PID STATE COMMAND\n1 S sleep infinity\n2 S /opt/mjolnir/mj daemon-run\n' ;;
  *) exit 64 ;;
esac
`)
	log := filepath.Join(storage.path(), "client.log")
	logFile, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	command := ordinaryStartupCommand(t, storage)
	setEnv(command, "PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	command.Stdout = logFile
	command.Stderr = logFile
	starter := spawn(t, command)
	// The client asks again each round. One that took two unanswered pings as
	// absence launched a replacement after its third connection, so the
	// record is checked through several asks beyond that.
	deadline := time.Now().Add(60 * time.Second)
	for {
		kept := readDaemonMetadata(t, metadataPath)
		if kept.Token != stale.Token {
			t.Fatal("the record was replaced")
		}
		if accepted.Load() >= 6 {
			break
		}
		if starter.tryWait() != nil {
			output, _ := os.ReadFile(log)
			t.Fatalf("the client gave up: %s", output)
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the client did not keep asking the daemon")
		}
		time.Sleep(50 * time.Millisecond)
	}
	starter.kill()
}

func TestAutomaticUpgradeWaitsForWorkThenMigratesWithoutAnotherInvocation(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	path := oldStore(t, storage)
	busy := filepath.Join(storage.path(), "work-in-flight")
	if err := os.WriteFile(busy, []byte("accepted work"), 0o666); err != nil {
		t.Fatal(err)
	}
	// The database fixture below still has the 2.15.0 schema.
	old := startOldDaemon(t, storage, "2.21.0", client.ProtocolVersion, [2]string{"MJ_TEST_UPGRADE_BUSY_FILE", busy})
	deadline := time.Now().Add(30 * time.Second)
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(filepath.Join(storage.path(), "data/daemon.json")) },
		"the old daemon fixture did not publish its metadata")
	type result struct {
		output core.ProcessOutput
		err    error
	}
	finished := make(chan result, 1)
	command := ordinaryStartupCommand(t, storage)
	go func() {
		output, err := core.RunWithInput(command, nil)
		finished <- result{output, err}
	}()
	waitUntil(t, deadline, 10*time.Millisecond, func() bool { return exists(busy + ".observed") }, "client did not ask for safe handoff")
	if old.tryWait() != nil {
		t.Fatal("the old daemon was stopped while it had accepted work")
	}
	db := openSQLite(t, path)
	if revision := queryInt64(t, db, "PRAGMA user_version"); revision != 43 {
		t.Fatalf("revision %d: migration must wait for the old writer's work", revision)
	}
	_ = db.Close()
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	upgrade := <-finished
	if upgrade.err != nil {
		t.Fatal(upgrade.err)
	}
	if !upgrade.output.Status.Success() {
		t.Fatalf("%s", upgrade.output.Stderr)
	}
	if !old.wait().Success() {
		t.Fatal("the old daemon did not exit cleanly")
	}
	assertUpgraded(t, path)
}

func TestConcurrentClientsReplaceObsoleteDaemonsOnceAndReuseTheWinner(t *testing.T) {
	t.Parallel()
	// Same protocol, changed protocol, and a development build whose version
	// did not change: all must converge without a restart command or stdin.
	oneDayEarlier := int64(-86_400)
	olderBuild := sameReleaseBuild(t, 'a', &oneDayEarlier)
	for _, test := range []struct {
		version        string
		protocol       uint32
		needsMigration bool
	}{
		{"2.21.0", client.ProtocolVersion, true},
		{"2.21.0", client.ProtocolVersion - 1, true},
		{core.PackageVersion, client.ProtocolVersion, true},
		// Identical release, wire protocol and schema, from a build that
		// published no revision: every such daemon predates build ordering,
		// so it is the older build.
		{core.PackageVersion, client.ProtocolVersion, false},
		// Identical release, wire protocol and schema, built from a commit a
		// day older than this client's.
		{olderBuild, client.ProtocolVersion, false},
		{"2.21.0", client.ProtocolVersion, false},
	} {
		func() {
			storage := upgradeStorage(t)
			defer storage.close()
			var path string
			if test.needsMigration {
				path = oldStore(t, storage)
			} else {
				path = currentStore(t, storage)
			}
			old := startOldDaemon(t, storage, test.version, test.protocol)
			metadataPath := filepath.Join(storage.path(), "data/daemon.json")
			deadline := time.Now().Add(15 * time.Second)
			waitUntil(t, deadline, 20*time.Millisecond, func() bool {
				if old.tryWait() != nil {
					t.Fatal("fixture exited")
				}
				return exists(metadataPath)
			}, "fixture did not become ready")
			type result struct {
				status *os.ProcessState
				log    string
				err    error
			}
			results := make([]chan result, 3)
			for index := range results {
				results[index] = make(chan result, 1)
				command := ordinaryStartupCommand(t, storage)
				log := filepath.Join(storage.path(), fmt.Sprintf("client-%d.log", index))
				go func() {
					status, output, err := runClientWithDeadlineErr(command, log)
					results[index] <- result{status, output, err}
				}()
			}
			for _, finished := range results {
				outcome := <-finished
				if outcome.err != nil {
					t.Fatal(outcome.err)
				}
				if !outcome.status.Success() {
					t.Fatalf("%s/%d: %s", test.version, test.protocol, outcome.log)
				}
			}
			if !old.wait().Success() {
				t.Fatal("the old daemon did not exit cleanly")
			}
			assertUpgraded(t, path)
			metadata := readDaemonMetadata(t, metadataPath)
			if metadata.Pid == old.id() {
				t.Fatal("the old daemon's record was kept")
			}
			if !strings.HasPrefix(metadata.BuildVersion, mjExecutable(t).buildID()) {
				t.Fatal(metadata.BuildVersion)
			}
			output := runCaptured(t, ordinaryStartupCommand(t, storage))
			if !output.Status.Success() {
				t.Fatalf("%s", output.Stderr)
			}
			reused := readDaemonMetadata(t, metadataPath)
			if reused.Pid != metadata.Pid {
				t.Fatal("a ready daemon must be reused")
			}
		}()
	}
}

func TestADifferentSameVersionBuildCannotReplaceAnIncompatibleStoreOwner(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Rust compiles this test for Linux and macOS only")
	}
	storage := upgradeStorage(t)
	path := currentStore(t, storage)
	db := openSQLite(t, path)
	executeBatch(t, db, `UPDATE schema_compatibility SET minimum_compatible_version = 900;
         INSERT INTO schema_migrations VALUES (900, 'test');
         PRAGMA user_version = 900;`)
	_ = db.Close()
	old := startOldDaemon(t, storage, core.PackageVersion, client.ProtocolVersion)
	metadataPath := filepath.Join(storage.path(), "data/daemon.json")
	deadline := time.Now().Add(15 * time.Second)
	waitUntil(t, deadline, 20*time.Millisecond, func() bool {
		if old.tryWait() != nil {
			t.Fatal("fixture exited")
		}
		return exists(metadataPath)
	}, "fixture did not become ready")
	status, log := runClientWithDeadline(t, ordinaryStartupCommand(t, storage), filepath.Join(storage.path(), "refusal.log"))
	if status.Success() {
		t.Fatal(log)
	}
	if !strings.Contains(log, "schema 900") {
		t.Fatal(log)
	}
	if old.tryWait() != nil {
		t.Fatal("owner was stopped")
	}
	retained := readDaemonMetadata(t, metadataPath)
	if retained.Pid != old.id() {
		t.Fatalf("the record names %d, want the fixture %d", retained.Pid, old.id())
	}
	// Release the fixture owner before DaemonStorage tries a real stop command.
	old.kill()
}

// An older build of the same release never replaces a newer daemon, nor one
// whose order it cannot establish (campaign finding U-1: alternating builds
// each replaced the other). Concurrent older clients all use the daemon and
// say why, and an explicit restart from the older build refuses the
// downgrade.
// Hard-won: d7250ce227: Finding U-1 found alternating same-release clients replacing each other indefinitely; this checks an older or unordered build leaves the newer daemon running.
func TestOlderSameReleaseClientsKeepANewerOrUnorderedDaemon(t *testing.T) {
	t.Parallel()
	oneDayLater := int64(86_400)
	for _, test := range []struct {
		daemonBuild string
		expected    string
	}{
		{sameReleaseBuild(t, 'b', &oneDayLater), "The daemon's build is newer, so it keeps running and this client uses it."},
		// A different revision without a published commit time.
		{sameReleaseBuild(t, 'b', nil), "Mjolnir cannot tell which build is newer, so the daemon keeps running"},
	} {
		func() {
			storage := upgradeStorage(t)
			defer storage.close()
			currentStore(t, storage)
			output := runCaptured(t, ordinaryStartupCommand(t, storage))
			if !output.Status.Success() {
				t.Fatalf("%s", output.Stderr)
			}
			metadataPath := filepath.Join(storage.path(), "data/daemon.json")
			metadata := readDaemonMetadata(t, metadataPath)
			// The running daemon now presents itself as the other build.
			metadata.BuildVersion = test.daemonBuild
			body, err := json.Marshal(metadata)
			if err != nil {
				t.Fatal(err)
			}
			if err := core.AtomicWrite(metadataPath, body); err != nil {
				t.Fatal(err)
			}

			type result struct {
				status *os.ProcessState
				log    string
				err    error
			}
			results := make([]chan result, 3)
			for index := range results {
				results[index] = make(chan result, 1)
				command := ordinaryStartupCommand(t, storage)
				log := filepath.Join(storage.path(), fmt.Sprintf("older-client-%d.log", index))
				go func() {
					status, output, err := runClientWithDeadlineErr(command, log)
					results[index] <- result{status, output, err}
				}()
			}
			for _, finished := range results {
				outcome := <-finished
				if outcome.err != nil {
					t.Fatal(outcome.err)
				}
				if !outcome.status.Success() {
					t.Fatalf("%s: %s", test.daemonBuild, outcome.log)
				}
				if !strings.Contains(outcome.log, test.expected) {
					t.Fatalf("%s: %s", test.daemonBuild, outcome.log)
				}
				// Both builds are named.
				if !strings.Contains(outcome.log, describedBuild(t, test.daemonBuild)) {
					t.Fatal(outcome.log)
				}
				if !strings.Contains(outcome.log, describedBuild(t, mjExecutable(t).buildID())) {
					t.Fatal(outcome.log)
				}
			}
			kept := readDaemonMetadata(t, metadataPath)
			if kept.Pid != metadata.Pid {
				t.Fatalf("%s was replaced", test.daemonBuild)
			}
			if kept.BuildVersion != test.daemonBuild {
				t.Fatalf("the record names %s, want %s", kept.BuildVersion, test.daemonBuild)
			}

			status, log := runClientWithDeadline(t, upgradeCommand(t, storage, "daemon", "restart"),
				filepath.Join(storage.path(), "restart.log"))
			restarted := readDaemonMetadata(t, metadataPath)
			if strings.HasPrefix(test.expected, "The daemon's build is newer") {
				if status.Success() {
					t.Fatal(log)
				}
				if !strings.Contains(log, "so it was not restarted") {
					t.Fatal(log)
				}
				if restarted.Pid != metadata.Pid {
					t.Fatal("restart downgraded the daemon")
				}
			} else {
				// An explicit restart is how a person settles an unknown order.
				if !status.Success() {
					t.Fatal(log)
				}
				if restarted.Pid == metadata.Pid {
					t.Fatal("restart kept the daemon of an unknown order")
				}
			}
		}()
	}
}

func TestANewerCompatibleDaemonAndStoreAreReusedWithoutDowngrading(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	path := currentStore(t, storage)
	output := runCaptured(t, ordinaryStartupCommand(t, storage))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	metadataPath := filepath.Join(storage.path(), "data/daemon.json")
	metadata := readDaemonMetadata(t, metadataPath)
	metadata.BuildVersion = "999.0.0"
	body, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(metadataPath, body); err != nil {
		t.Fatal(err)
	}
	connection := openSQLite(t, path)
	executeBatch(t, connection, "PRAGMA busy_timeout = 5000")
	revision := queryInt64(t, connection, "PRAGMA user_version")
	executeBatch(t, connection, fmt.Sprintf(`BEGIN IMMEDIATE;
        CREATE TABLE future_feature(value TEXT);
        INSERT INTO future_feature VALUES ('preserved');
        INSERT INTO schema_migrations VALUES (%d, 'test');
        PRAGMA user_version = %d;
        COMMIT;`, revision+1, revision+1))
	output = runCaptured(t, ordinaryStartupCommand(t, storage))
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	reused := readDaemonMetadata(t, metadataPath)
	if reused.Pid != metadata.Pid {
		t.Fatal("the newer daemon was replaced")
	}
	if value := queryString(t, connection, "SELECT value FROM future_feature"); value != "preserved" {
		t.Fatalf("future_feature holds %q", value)
	}
	if now := queryInt64(t, connection, "PRAGMA user_version"); now != revision+1 {
		t.Fatalf("revision %d, want %d", now, revision+1)
	}
}
