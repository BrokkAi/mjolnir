package main

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/pglocal"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// `mj database move` takes the sessions of a running daemon from the private
// server to another one and back. The daemon runs again each time, the
// password goes into secrets.toml alone, and what was left behind does not
// come back to life.
func TestDatabaseMoveSwitchesARunningDaemonThereAndBack(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	storage.privateServer = true
	data := filepath.Join(storage.path(), "data")
	config := filepath.Join(storage.path(), "config")
	mj := func(args ...string) *exec.Cmd {
		return unsetEnv(upgradeCommand(t, storage, args...), "MJ_DATABASE_URL")
	}
	run := func(args ...string) string {
		t.Helper()
		output := runCaptured(t, mj(args...))
		if !output.Status.Success() {
			t.Fatalf("mj %s: %s%s", strings.Join(args, " "), output.Stdout, output.Stderr)
		}
		return string(output.Stdout)
	}
	status := func() (state struct {
		Private bool
		Schema  string
		Daemon  string
		Fenced  bool
		Bytes   int64
	}) {
		t.Helper()
		if err := json.Unmarshal([]byte(run("database", "status", "--json")), &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	run("workspaces", "create", "Travelling")
	if found := run("database", "psql", "-XAtc", "SELECT name FROM workspaces"); !slices.Contains(strings.Fields(found), "Travelling") {
		t.Fatalf("psql found %q", found)
	}
	if refused := runCaptured(t, mj("database", "psql", "-XAtc", "DELETE FROM workspaces")); refused.Status.Success() ||
		!strings.Contains(string(refused.Stderr), "read-only") {
		t.Fatalf("psql changed the store: %s%s", refused.Stdout, refused.Stderr)
	}
	if state := status(); !state.Private || state.Daemon == "" || state.Bytes == 0 {
		t.Fatalf("the first database: %+v", state)
	}
	first := storedDaemonPID(t, data)

	// The destination without its password, which comes from standard input.
	server, err := url.Parse(os.Getenv("MJ_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := server.User.Password()
	server.User = url.User(server.User.Username())
	schema := store.TestSchema(data)
	moveThere := func(schema string) {
		t.Helper()
		moved, err := core.RunWithInput(mj("database", "move", server.String(), "--schema", schema, "--password-stdin"), []byte(password+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if !moved.Status.Success() {
			t.Fatalf("%s%s", moved.Stdout, moved.Stderr)
		}
	}
	moveThere(schema)
	if state := status(); state.Private || state.Schema != schema || state.Daemon == "" {
		t.Fatalf("the second database: %+v", state)
	}
	if storedDaemonPID(t, data) == first || processExists(first) {
		t.Fatal("the daemon was not replaced")
	}
	if listed := run("workspaces", "list"); !strings.Contains(listed, "Travelling") {
		t.Fatalf("workspaces after the move: %s", listed)
	}
	written, err := os.ReadFile(filepath.Join(config, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), server.Host) || strings.Contains(string(written), ":"+password+"@") {
		t.Fatalf("config.toml:\n%s", written)
	}
	run("workspaces", "create", "Added there")

	// Until the configuration names the next database it needs the password of
	// this one, so the next one's does not take its place.
	secrets := filepath.Join(config, "secrets.toml")
	before, err := core.LoadSecrets(secrets)
	if err != nil {
		t.Fatal(err)
	}
	moveThere(schema + "_next")
	after, err := core.LoadSecrets(secrets)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range before {
		if after[name] != value || len(after) != len(before)+1 {
			t.Fatalf("the move to another database changed the password %s or added none", name)
		}
	}

	run("database", "move", "private")
	if state := status(); !state.Private || state.Fenced {
		t.Fatalf("the database after moving back: %+v", state)
	}
	if listed := run("workspaces", "list"); !strings.Contains(listed, "Added there") {
		t.Fatalf("workspaces after moving back: %s", listed)
	}
	// A configuration that still names the other database finds it closed.
	stale := setEnv(setEnv(mj("database", "status", "--json"), "MJ_DATABASE_URL", os.Getenv("MJ_TEST_DATABASE_URL")), "MJ_DATABASE_SCHEMA", schema)
	if output := runCaptured(t, stale); !strings.Contains(string(output.Stdout), `"fenced":true`) {
		t.Fatalf("the database left behind: %s%s", output.Stdout, output.Stderr)
	}
}

// A private server of an earlier major version is replaced by one of the
// pinned version when the daemon starts, and the store goes with it. A release
// that failed to do that keeps the old server.
func TestADaemonBringsThePrivateServerToThePinnedMajorVersion(t *testing.T) {
	t.Parallel()
	manifest, err := os.ReadFile("../../internal/harnessinstall/assets/postgres/runtime.json")
	if err != nil {
		t.Fatal(err)
	}
	var pinned struct {
		Releases []struct{ Version string }
	}
	if err := json.Unmarshal(manifest, &pinned); err != nil {
		t.Fatal(err)
	}
	newest, _, _ := strings.Cut(pinned.Releases[0].Version, ".")
	installed := harnessinstall.SystemPostgresPrograms(t.Context(), map[string]string{"PATH": os.Getenv("PATH")}, 0)
	if installed == nil || strconv.Itoa(installed.Major) >= newest {
		t.Skip("no earlier PostgreSQL is installed")
	}
	old := strconv.Itoa(installed.Major)

	storage := upgradeStorage(t)
	storage.privateServer = true
	data := filepath.Join(storage.path(), "data")
	servers := core.DataLayoutAt(data).Postgres()
	run := func(args ...string) string {
		t.Helper()
		output := runCaptured(t, unsetEnv(upgradeCommand(t, storage, args...), "MJ_DATABASE_URL"))
		if !output.Status.Success() {
			t.Fatalf("mj %s: %s%s", strings.Join(args, " "), output.Stdout, output.Stderr)
		}
		return string(output.Stdout)
	}
	earlier, err := pglocal.OpenMajor(t.Context(), data, installed.Major, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := earlier.Close(); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(servers, newest+".failed")
	if err := os.WriteFile(failed, []byte(core.PackageVersion), 0o600); err != nil {
		t.Fatal(err)
	}
	run("workspaces", "create", "Kept")
	if _, err := os.Stat(filepath.Join(servers, newest)); err == nil {
		t.Fatal("the upgrade that failed was tried again")
	}
	run("daemon", "stop")
	if err := os.Remove(failed); err != nil {
		t.Fatal(err)
	}

	if listed := run("workspaces", "list"); !strings.Contains(listed, "Kept") {
		t.Fatalf("workspaces after the upgrade: %s", listed)
	}
	if status := run("database", "status", "--json"); !strings.Contains(status, `"server_version":"`+newest+".") || !strings.Contains(status, `"fenced":false`) {
		t.Fatalf("the database after the upgrade: %s", status)
	}
	// The daemon's next start finds nothing to do, and the old database
	// stays for a week.
	run("daemon", "stop")
	week := time.Now().Add(-8 * 24 * time.Hour)
	mark := filepath.Join(servers, old, "replaced")
	if err := os.Chtimes(mark, week, week); err != nil {
		t.Fatal(err)
	}
	run("workspaces", "create", "Added after")
	if _, err := os.Stat(filepath.Join(servers, old)); err == nil {
		t.Fatal("the replaced database is still there")
	}
	if listed := run("workspaces", "list"); !strings.Contains(listed, "Kept") {
		t.Fatalf("workspaces after the next start: %s", listed)
	}
}
