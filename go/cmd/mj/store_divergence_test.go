// Port of mj-cli/tests/store_divergence.rs.
//
// The incident from issue #24, end to end: another process migrates the
// daemon's store while the daemon is live.
//
// Compatible migrations keep it usable; incompatible migrations must stop
// writes and shut it down instead of warning indefinitely.

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Daemon startup pins and probes worker binaries before it publishes its
// endpoint. That is seconds on a fast host and longer on a shared runner, so
// this bound only ends a wedged fixture; it is not a startup-time assertion.
const (
	metadataWait = 30 * time.Second
	exitWait     = 10 * time.Second
)

func configuredStorage(t *testing.T) (root, configDirectory, dataDirectory string) {
	t.Helper()
	root = newTempRoot(t, "mj-store-divergence-")
	configDirectory = filepath.Join(root, "config/mjolnir")
	dataDirectory = filepath.Join(root, "data/mjolnir")
	if err := os.MkdirAll(configDirectory, 0o777); err != nil {
		t.Fatalf("create Mjolnir config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDirectory, "config.toml"), []byte(`version = 1

[phone]
enabled = false

[profiles.codex]
kind = "codex"
home = "/profiles/codex"
# Keep this test independent from any Codex installation on the host.
environment = { PATH = "/mjolnir-store-divergence-test-no-executables" }

[targets.podman]
kind = "local-podman"
image = "ubuntu:24.04"
`), 0o666); err != nil {
		t.Fatalf("write Mjolnir test config: %v", err)
	}
	return root, configDirectory, dataDirectory
}

// captureDaemonStderr keeps stderr readable while the daemon is still running.
func captureDaemonStderr(t *testing.T, command *exec.Cmd, root string) string {
	t.Helper()
	path := filepath.Join(root, "daemon-stderr.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	command.Stderr = file
	setEnv(command, "RUST_LOG", "info")
	return path
}

func waitForDivergenceDaemon(t *testing.T, daemon *child, dataDirectory, stderrPath string) {
	t.Helper()
	metadata := filepath.Join(dataDirectory, "daemon.json")
	deadline := time.Now().Add(metadataWait)
	for time.Now().Before(deadline) && !exists(metadata) {
		if daemon.tryWait() != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if exists(metadata) {
		return
	}
	status := daemon.tryWait()
	var diagnostics strings.Builder
	fmt.Fprintf(&diagnostics, "daemon pid=%d alive=%t exit=%v\n", daemon.id(), status == nil, status)
	paths, err := filepath.Glob(filepath.Join(dataDirectory, "logs", "mj-daemon-*.log"))
	if err != nil {
		fmt.Fprintf(&diagnostics, "find daemon logs: %v\n", err)
	}
	paths = append(paths, filepath.Join(dataDirectory, "daemon.log"), stderrPath)
	for _, path := range paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(&diagnostics, "%s: %v\n", path, err)
		} else {
			fmt.Fprintf(&diagnostics, "%s:\n%s\n", path, contents)
		}
	}
	t.Fatalf("the daemon never published its endpoint:\n%s", diagnostics.String())
}

func TestDaemonSurvivesCompatibleMigrationThenExitsOnAnIncompatibleOne(t *testing.T) {
	t.Parallel()
	root, configDirectory, dataDirectory := configuredStorage(t)

	// No MJ_DAEMON_EXIT_WHEN_IDLE: an idle exit would end this process for a
	// reason that has nothing to do with the store.
	command := ownTestDaemons(mjCommand(t, "daemon-run"))
	setEnv(command, "MJ_CONFIG_DIR", configDirectory)
	setEnv(command, "MJ_DATA_DIR", dataDirectory)
	unsetEnv(command, "MJ_DAEMON_EXIT_WHEN_IDLE")
	stderrPath := captureDaemonStderr(t, command, root)
	daemon := spawn(t, command)

	// Metadata is only discovery. Readiness requires a complete management
	// round trip, which also proves the event loop is accepting requests after
	// all fallible store and runtime initialization has completed.
	metadata := filepath.Join(dataDirectory, "daemon.json")
	waitForDivergenceDaemon(t, daemon, dataDirectory, stderrPath)
	probe := ownTestDaemons(mjCommand(t, "daemon", "status"))
	setEnv(probe, "MJ_CONFIG_DIR", configDirectory)
	setEnv(probe, "MJ_DATA_DIR", dataDirectory)
	readiness := spawn(t, probe)
	deadline := time.Now().Add(metadataWait)
	var readinessStatus *os.ProcessState
	for readinessStatus == nil {
		if readinessStatus = readiness.tryWait(); readinessStatus != nil {
			break
		}
		if daemon.tryWait() != nil {
			t.Fatal("the daemon exited before answering its readiness probe")
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the daemon published metadata but did not answer within %v", metadataWait)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !readinessStatus.Success() {
		t.Fatalf("the daemon rejected its readiness probe: %v", readinessStatus)
	}

	// What another Mjolnir build's migration ladder does to a store this daemon
	// has open.
	store := filepath.Join(dataDirectory, "mj.sqlite3")
	connection := openSQLite(t, store)
	version := queryInt64(t, connection, "PRAGMA user_version")
	executeBatch(t, connection, "PRAGMA busy_timeout = 5000")
	executeBatch(t, connection, fmt.Sprintf(`BEGIN IMMEDIATE;
         CREATE TABLE future_feature(value TEXT NOT NULL);
         INSERT INTO future_feature VALUES ('preserve me');
         INSERT INTO schema_migrations(version, applied_at) VALUES (%d, 'test');
         PRAGMA user_version = %d;
         COMMIT;`, version+1, version+1))

	// Exercise both the queued production writer and strict reader, without
	// starting a replacement daemon if this process incorrectly shuts down.
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), metadataWait)
		defer cancel()
		endpointPath := client.APIEndpointPathIn(dataDirectory)
		var endpoint *client.APIEndpointMetadata
		for endpoint == nil {
			var err error
			endpoint, err = client.ReadAPIEndpointFrom(endpointPath)
			if err != nil {
				t.Fatal(err)
			}
			if endpoint != nil {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("daemon stopped serving after compatible migration")
			case <-time.After(50 * time.Millisecond):
			}
		}
		daemonClient, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
		if err != nil {
			t.Fatal(err)
		}
		workspace, err := daemonClient.CreateWorkspace(ctx, "compatible migration")
		if err != nil {
			t.Fatalf("daemon stopped serving after compatible migration: %v", err)
		}
		workspaces, err := daemonClient.ListWorkspaces(ctx)
		if err != nil {
			t.Fatalf("daemon stopped serving after compatible migration: %v", err)
		}
		found := false
		for _, row := range workspaces {
			if row.ID == workspace.ID && row.Name == "compatible migration" {
				found = true
			}
		}
		if !found {
			t.Fatalf("the created workspace is not listed: %+v", workspaces)
		}
	}()
	if daemon.tryWait() != nil {
		t.Fatal("the daemon left after a compatible migration")
	}
	if value := queryString(t, connection, "SELECT value FROM future_feature"); value != "preserve me" {
		t.Fatalf("future_feature holds %q", value)
	}

	executeBatch(t, connection, fmt.Sprintf(`BEGIN IMMEDIATE;
         UPDATE schema_compatibility SET minimum_compatible_version = %d;
         INSERT INTO schema_migrations(version, applied_at) VALUES (%d, 'test');
         PRAGMA user_version = %d;
         COMMIT;`, version+2, version+2, version+2))
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(exitWait)
	var status *os.ProcessState
	for status = daemon.tryWait(); status == nil; status = daemon.tryWait() {
		if !time.Now().Before(deadline) {
			t.Fatalf("the daemon is still running %v after its store moved underneath it", exitWait)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if !status.Success() && status.ExitCode() != 1 {
		t.Fatalf("the daemon left abnormally: %v", status)
	}
	if exists(metadata) {
		t.Fatal("the daemon left its metadata behind, so clients keep dialing a dead address")
	}
}

func TestPostPublicationErrorRunsTheDaemonEpilogue(t *testing.T) {
	t.Parallel()
	root, configDirectory, dataDirectory := configuredStorage(t)
	invalidHookDirectory := filepath.Join(root, "hook-path-is-a-file")
	if err := os.WriteFile(invalidHookDirectory, []byte("not a directory"), 0o666); err != nil {
		t.Fatalf("create invalid test hook directory: %v", err)
	}
	metadata := filepath.Join(dataDirectory, "daemon.json")
	command := ownTestDaemons(mjCommand(t, "daemon-run"))
	setEnv(command, "MJ_CONFIG_DIR", configDirectory)
	setEnv(command, "MJ_DATA_DIR", dataDirectory)
	setEnv(command, "MJ_TEST_HOOK", "daemon_metadata_before_listening")
	setEnv(command, "MJ_TEST_HOOK_DIR", invalidHookDirectory)
	setEnv(command, "MJ_CHAOS_ISOLATED", "1")
	daemon := spawn(t, command)

	// The daemon must complete cold startup up to metadata publication before
	// the hook fails and runs the shutdown epilogue, so this wait spans both
	// phases instead of charging startup against exitWait alone.
	deadline := time.Now().Add(metadataWait + exitWait)
	var status *os.ProcessState
	for status = daemon.tryWait(); status == nil; status = daemon.tryWait() {
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon did not leave after its publication hook failed")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if status.Success() {
		t.Fatal("the failing hook reported success")
	}
	if exists(metadata) {
		t.Fatal("the failing post-publication path left daemon metadata behind")
	}
}

// Discovery can already be gone while the previous writer is still exiting.
// Concurrent clients must wait for ownership, then join one replacement.
func TestConcurrentStartsWaitForControllerOwnershipBeforeLaunching(t *testing.T) {
	t.Parallel()
	root, configDirectory, dataDirectory := configuredStorage(t)
	newDaemonStorage(t, root, configDirectory, dataDirectory)
	if err := os.MkdirAll(dataDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	owner, err := core.AcquireFileLockBlocking(filepath.Join(dataDirectory, "controller.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Drop()

	clients := make([]*child, 2)
	for index := range clients {
		command := ownTestDaemons(mjCommand(t, "daemon", "restart"))
		setEnv(command, "MJ_CONFIG_DIR", configDirectory)
		setEnv(command, "MJ_DATA_DIR", dataDirectory)
		unsetEnv(command, "MJ_DEV_RESTART_STALE_DAEMON")
		clients[index] = spawn(t, command)
	}
	// Let both clients reach startup while metadata is absent. No child may
	// be launched until it can own the controller store.
	deadline := time.Now().Add(metadataWait)
	for !exists(filepath.Join(dataDirectory, "daemon-start.lock")) {
		if !time.Now().Before(deadline) {
			t.Fatal("clients never entered startup")
		}
		for _, starter := range clients {
			if starter.tryWait() != nil {
				t.Fatal("a startup client exited before the daemon started")
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if exists(filepath.Join(dataDirectory, "daemon.log")) {
		t.Fatal("launched a child before controller ownership was available")
	}
	if exists(filepath.Join(dataDirectory, "daemon.json")) {
		t.Fatal("launched a daemon before controller ownership was available")
	}
	if err := owner.Release(); err != nil {
		t.Fatal(err)
	}

	for _, starter := range clients {
		deadline := time.Now().Add(metadataWait)
		for {
			if status := starter.tryWait(); status != nil {
				if !status.Success() {
					t.Fatalf("startup client failed: %v", status)
				}
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatal("startup client did not finish")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !exists(filepath.Join(dataDirectory, "daemon.json")) {
		t.Fatal("no daemon was started")
	}
	log, err := os.ReadFile(filepath.Join(dataDirectory, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "another Mjolnir controller is already using") {
		t.Fatalf("%s", log)
	}
}

// Fixture teardown cannot run when a test process dies without unwinding, so
// a daemon started for a test must leave when the process it belongs to does.
// Hard-won: fb3c355f7d: The commit body reports test-process death left daemons and store locks behind; this checks owner death takes normal shutdown and removes daemon metadata.
func TestDaemonExitsWhenItsOwnerProcessExits(t *testing.T) {
	t.Parallel()
	root, configDirectory, dataDirectory := configuredStorage(t)

	owner := spawn(t, newCommand("sleep", "300"))

	command := mjCommand(t, "daemon-run")
	setEnv(command, "MJ_CONFIG_DIR", configDirectory)
	setEnv(command, "MJ_DATA_DIR", dataDirectory)
	setEnv(command, "MJ_DAEMON_OWNER_PID", fmt.Sprint(owner.id()))
	unsetEnv(command, "MJ_DAEMON_EXIT_WHEN_IDLE")
	stderrPath := captureDaemonStderr(t, command, root)
	daemon := spawn(t, command)

	metadata := filepath.Join(dataDirectory, "daemon.json")
	waitForDivergenceDaemon(t, daemon, dataDirectory, stderrPath)

	owner.kill()

	deadline := time.Now().Add(exitWait)
	var status *os.ProcessState
	for status = daemon.tryWait(); status == nil; status = daemon.tryWait() {
		if !time.Now().Before(deadline) {
			t.Fatal("the daemon outlived the process that owned it")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !status.Success() {
		t.Fatalf("owner-triggered shutdown failed: %v", status)
	}
	if exists(metadata) {
		t.Fatal("owner-triggered shutdown left daemon metadata behind")
	}
}
