// Port of mj-cli/tests/acp.rs: `mj acp` is an ACP agent.
//
// This drives the real binary over pipes using the same SDK's client role, so
// it exercises the transport, the role wiring, and the handshake rather than a
// function that stands in for them. Cargo builds the `mj` executable for
// integration tests and names it in CARGO_BIN_EXE_mj; here TestMain builds it
// once, beside a development-build marker so it refuses the default instance
// as every test build does.

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/BrokkAi/acp-go"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// mjExecutable is the built binary (Rust's env!("CARGO_BIN_EXE_mj")).
var mjExecutable string

func TestMain(m *testing.M) {
	core.EnableTestFixtures()
	directory, err := buildMjExecutable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}

// buildMjExecutable builds ./cmd/mj into a fresh directory under go/bin, with
// the revision go/scripts/build.sh gives it (a test build has no VCS stamp of
// its own), and returns the directory.
func buildMjExecutable() (string, error) {
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", err
	}
	command := exec.Command("git", "rev-parse", "HEAD")
	command.Dir = module
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	revision := strings.TrimSpace(string(output))
	bin := filepath.Join(module, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return "", err
	}
	directory, err := os.MkdirTemp(bin, "mj-test-")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(directory, ".mj-development-build"), 0o777); err != nil {
		return "", err
	}
	executable := filepath.Join(directory, "mj")
	build := exec.Command("go", "build", "-buildvcs=false",
		"-ldflags", fmt.Sprintf("-X 'github.com/BrokkAi/mjolnir/go/internal/buildid.buildRevision=%s'", revision),
		"-o", executable, "./cmd/mj")
	build.Dir = module
	if output, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build mj: %w\n%s", err, output)
	}
	mjExecutable = executable
	return directory, nil
}

// storeWithEditorWorkspace is a store that holds one workspace named
// "editor", written without a daemon. `mj acp` checks its `--workspace`
// against the store when no daemon runs (launch finding R6-2), so the adapter
// serves only for a name it holds.
func storeWithEditorWorkspace(t *testing.T, data string) {
	t.Helper()
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "editor"); err != nil {
		t.Fatal(err)
	}
}

// isolatedEnvironment is the environment of an `mj` run that owns its own
// store and configuration. The variables a Mjolnir session exports point at
// the live default instance and are removed.
func isolatedEnvironment(data, config string, extra ...string) []string {
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_INSTANCE", "MJ_NO_SPLASH":
			continue
		}
		environment = append(environment, entry)
	}
	return append(environment, append([]string{"MJ_DATA_DIR=" + data, "MJ_CONFIG_DIR=" + config}, extra...)...)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The adapter answers a handshake, and reaching it never starts a daemon: a
// consumer must be able to launch the agent before any daemon runs.
func TestTheAcpCommandAnswersInitializeWithoutStartingADaemon(t *testing.T) {
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	config := filepath.Join(storage, "config")
	storeWithEditorWorkspace(t, data)
	command := exec.Command(mjExecutable, "acp", "--workspace", "editor")
	command.Env = isolatedEnvironment(data, config)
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
	if err := core.SpawnChild(command); err != nil {
		t.Fatalf("start the adapter: %v", err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})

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
	storage := t.TempDir()
	data := filepath.Join(storage, "data")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "alpha"); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(mjExecutable, "acp", "--workspace", "nosuch")
	command.Env = isolatedEnvironment(data, filepath.Join(storage, "config"),
		fmt.Sprintf("MJ_DAEMON_OWNER_PID=%d", os.Getpid()), "MJOLNIR_NO_UPDATE_CHECK=1")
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
