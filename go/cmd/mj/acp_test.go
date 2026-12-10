// Port of mj-cli/tests/acp.rs: `mj acp` is an ACP agent.
//
// This drives the real binary over pipes using the same SDK's client role, so
// it exercises the transport, the role wiring, and the handshake rather than a
// function that stands in for them. The binary and the isolated environment
// are the shared fixtures of main_test.go and common_test.go.

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/BrokkAi/acp-go"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// storeWithEditorWorkspace is a store that holds one workspace named
// "editor", written without a daemon. `mj acp` checks its `--workspace`
// against the store when no daemon runs (launch finding R6-2), so the adapter
// serves only for a name it holds.
func storeWithEditorWorkspace(t *testing.T, data string) {
	t.Helper()
	storeWithWorkspace(t, data, "editor")
}

func storeWithWorkspace(t *testing.T, data, name string) {
	t.Helper()
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), name); err != nil {
		t.Fatal(err)
	}
}

// The adapter answers a handshake, and reaching it never starts a daemon: a
// consumer must be able to launch the agent before any daemon runs.
func TestTheAcpCommandAnswersInitializeWithoutStartingADaemon(t *testing.T) {
	t.Parallel()
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	config := filepath.Join(storage, "config")
	storeWithEditorWorkspace(t, data)
	command := mjCommand(t, "acp", "--workspace", "editor")
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)
	toAdapter, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	fromAdapter, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	spawn(t, command)

	connection := acp.Connect(fromAdapter, toAdapter, nil, nil)
	defer connection.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := connection.Initialize(ctx, acp.Capabilities{})
	if err != nil {
		t.Fatalf("the adapter answers initialize: %v\nstderr:\n%s", err, stderr.String())
	}

	if response.ProtocolVersion != acp.Version {
		t.Fatalf("the adapter speaks the version it implements: got %v, want %v", response.ProtocolVersion, acp.Version)
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("answering a handshake must not start the daemon")
	}
}

// Launch finding R6-2: with no daemon running, `mj acp --workspace nosuch`
// exited 0 without a word once its input closed (cli/023), and through a
// client it started a daemon (3.5 s) only to refuse at `session/new`
// (cli/024). Like `mj new`, it now checks the name against the store at start,
// refuses with the list, exits 1, and starts no daemon.
//
// Hard-won: 71b59cc8e4: Launch finding R6-2 found ACP either silently succeeding with closed stdin or starting a daemon before refusing; this checks early store validation, useful output, and no daemon.
func TestAnUnknownWorkspaceIsRefusedAtStartFromTheStoreWithoutADaemon(t *testing.T) {
	t.Parallel()
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	storeWithWorkspace(t, data, "alpha")
	command := ownTestDaemons(mjCommand(t, "acp", "--workspace", "nosuch"))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(storage, "config"))
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatalf("run the adapter: %v", err)
	}
	stderr := string(output.Stderr)
	if output.Status.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1\n%s", output.Status, stderr)
	}
	if len(output.Stdout) != 0 {
		t.Fatalf("nothing is served: %q", output.Stdout)
	}
	for _, want := range []string{`unknown workspace "nosuch"`, "alpha", "mj workspaces create NAME"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr does not contain %q:\n%s", want, stderr)
		}
	}
	if exists(filepath.Join(data, "daemon.json")) {
		t.Fatal("refusing must not start the daemon")
	}
}
