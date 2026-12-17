//go:build unix

// Port of mj-cli/tests/instance.rs.
//
// `mj --instance` keeps configuration, database, daemon, and logs in an
// isolated `instances/<name>` subtree. These tests run the built binary with
// its home directories pointed at a temporary root, so they never touch real
// state. `daemon status` is used because it only reads daemon metadata and
// never starts a daemon.

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func isolatedCommand(t testing.TB, root string, args ...string) *exec.Cmd {
	t.Helper()
	command := mjCommand(t, args...)
	// If a daemon were ever started by accident, tie its lifetime to this test process.
	ownTestDaemons(command)
	// Pin both the XDG locations and HOME so the test is hermetic on either platform.
	setEnv(command, "HOME", root)
	setEnv(command, "XDG_CONFIG_HOME", filepath.Join(root, "config"))
	setEnv(command, "XDG_DATA_HOME", filepath.Join(root, "data"))
	unsetEnv(command, "MJ_CONFIG_DIR")
	unsetEnv(command, "MJ_DATA_DIR")
	unsetEnv(command, "MJ_INSTANCE")
	// A usual data directory keeps its store in the instance's own schema,
	// which every run on the tests' server would share.
	setEnv(command, "MJ_DATABASE_SCHEMA", store.TestSchema(root))
	return command
}

// withinOrSame is whether path is dir or inside it, by whole path components:
// `instances/dev-other` is not inside `instances/dev`.
func withinOrSame(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}

// underInstance is whether a discovered path is the instance tree itself, one
// of its ancestors (created as parents by MkdirAll), or something inside it.
// Anything else under `mjolnir/` is state that leaked out of the instance.
func underInstance(path, instance string) bool {
	_, rest, found := strings.Cut(path, "mjolnir/")
	if !found {
		return true
	}
	expected := "instances/" + instance
	return withinOrSame(rest, expected) || withinOrSame(expected, rest)
}

// allPaths is every path under root, relative to it and with `/` separators,
// so an ancestor of root that happens to be named `mjolnir` is not mistaken for
// product state.
func allPaths(root string) []string {
	found := []string{}
	stack := []string{root}
	for len(stack) > 0 {
		directory := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(directory)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			path := filepath.Join(directory, entry.Name())
			relative, err := filepath.Rel(root, path)
			if err != nil {
				continue
			}
			found = append(found, filepath.ToSlash(relative))
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				stack = append(stack, path)
			}
		}
	}
	return found
}

func requireStoppedDaemonLookup(t *testing.T, stdout, instance string) {
	t.Helper()
	for _, needle := range []string{"instances", instance, "daemon.json"} {
		if !strings.Contains(stdout, needle) {
			t.Fatalf("daemon lookup does not mention the instance path; stdout: %s", stdout)
		}
	}
}

func requireInstanceState(t *testing.T, root, instance string) {
	t.Helper()
	paths := allPaths(root)
	if !slices.ContainsFunc(paths, func(path string) bool {
		_, rest, found := strings.Cut(path, "mjolnir/")
		return found && withinOrSame(rest, "instances/"+instance+"/logs")
	}) {
		t.Fatalf("no instance log directory was created; found: %v", paths)
	}
	for _, path := range paths {
		if !underInstance(path, instance) {
			t.Fatalf("state escaped the instance directory: %s", path)
		}
	}
}

func TestInstanceFlagIsolatesStateUnderInstancesSubdirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	output, err := core.RunWithInput(isolatedCommand(t, root, "-i", "dev", "daemon", "status"), nil)
	if err != nil {
		t.Fatal(err)
	}

	// No daemon runs for this instance: that is the ordinary stopped state,
	// and the lookup itself must point there.
	if !output.Status.Success() {
		t.Fatalf("daemon status failed: %s: %s", output.Status, output.Stderr)
	}
	stdout := string(output.Stdout)
	if !strings.HasPrefix(stdout, "Mjolnir daemon is stopped") {
		t.Fatal(stdout)
	}
	requireStoppedDaemonLookup(t, stdout, "dev")

	// Even the run's own log file lands inside the instance; the default
	// locations stay untouched.
	requireInstanceState(t, root, "dev")
}

// Hard-won: #1669: SSH status printed a closed-port failure twice.
func TestSshStatusReportsClosedPortOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	// Name the directories directly: the config directory is not derived from XDG_CONFIG_HOME on every platform.
	config := filepath.Join(root, "ssh-config")
	if err := os.MkdirAll(config, 0o777); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("version = 25\n[daemon]\nruntime = \"ssh\"\nhost = \"127.0.0.1\"\nssh_args = [\"-F\", \"/dev/null\", \"-p\", \"%d\"]\n", port)
	if err := os.WriteFile(filepath.Join(config, "config.toml"), []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	command := isolatedCommand(t, root, "daemon", "status")
	setEnv(command, "MJ_CONFIG_DIR", config)
	setEnv(command, "MJ_DATA_DIR", filepath.Join(root, "ssh-data"))
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status.Success() {
		t.Fatalf("daemon status succeeded against a closed port: %s", output.Stdout)
	}
	stderr := string(output.Stderr)
	if count := strings.Count(stderr, "Connection refused"); count != 1 {
		t.Fatalf("Connection refused appeared %d times, want 1: %s", count, stderr)
	}
}

func TestInstanceEnvironmentVariableIsolatesWithoutTheFlag(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	command := isolatedCommand(t, root, "daemon", "status")
	setEnv(command, "MJ_INSTANCE", "envdev")
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}

	if !output.Status.Success() {
		t.Fatalf("daemon status failed: %s: %s", output.Status, output.Stderr)
	}
	requireStoppedDaemonLookup(t, string(output.Stdout), "envdev")
	requireInstanceState(t, root, "envdev")
}

func TestInvalidInstanceNameFailsBeforeTouchingAnyState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	output, err := core.RunWithInput(isolatedCommand(t, root, "-i", "../evil", "daemon", "status"), nil)
	if err != nil {
		t.Fatal(err)
	}

	if output.Status.Success() {
		t.Fatalf("an invalid instance name succeeded: %s", output.Stdout)
	}
	stderr := string(output.Stderr)
	if !strings.Contains(stderr, "invalid instance id") {
		t.Fatalf("expected an instance validation error; stderr: %s", stderr)
	}
	// Validation runs before logging starts, so nothing may be created.
	if paths := allPaths(root); len(paths) != 0 {
		t.Fatalf("validation created state: %v", paths)
	}
}
