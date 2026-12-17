package main

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	moved, err := core.RunWithInput(mj("database", "move", server.String(), "--schema", schema, "--password-stdin"), []byte(password+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !moved.Status.Success() {
		t.Fatalf("%s%s", moved.Stdout, moved.Stderr)
	}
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
