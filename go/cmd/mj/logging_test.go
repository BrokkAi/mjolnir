// Port of mj-cli/tests/logging.rs.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// daemonPidOf is the pid in the daemon.json a fixture daemon published.
func daemonPidOf(t testing.TB, data string) uint32 {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(data, "daemon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Pid *uint64 `json:"pid"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Pid == nil {
		t.Fatalf("daemon.json has no pid: %s", body)
	}
	return uint32(*metadata.Pid)
}

func assertDaemonGone(t testing.TB, pid uint32) {
	t.Helper()
	if client.ProcessIsAlive(pid) {
		t.Fatalf("fixture daemon %d survived its storage", pid)
	}
}

func TestTopLevelFailureIsWrittenToAPrivatePerRunLog(t *testing.T) {
	root := newTempRoot(t, "mj-logging-")
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	storage := newDaemonStorage(t, root, config, data)
	command := ownTestDaemons(mjCommand(t, "upgrade-container", "--session", "definitely-missing"))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)

	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}

	daemonPid := daemonPidOf(t, data)
	if output.Status.Success() {
		t.Fatalf("upgrade-container of a missing session succeeded: %s", output.Stdout)
	}
	if !strings.Contains(string(output.Stderr), "unknown session") {
		t.Fatal(string(output.Stderr))
	}
	entries, err := os.ReadDir(filepath.Join(data, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	logs := []string{}
	for _, entry := range entries {
		logs = append(logs, filepath.Join(data, "logs", entry.Name()))
	}
	read := func(path string) string {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	// Check the process we started rather than pinning the number of logs.
	daemonStart := fmt.Sprintf("process_id=%d command=\"daemon-run\"", daemonPid)
	if !slices.ContainsFunc(logs, func(path string) bool { return strings.Contains(read(path), daemonStart) }) {
		t.Fatalf("no log records %s", daemonStart)
	}
	for _, path := range logs {
		name := filepath.Base(path)
		// The daemon's crash file lives beside its log.
		known := strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".crash") || strings.HasSuffix(name, ".crash.handled")
		if !strings.HasPrefix(name, "mj-") || !known {
			t.Fatalf("unexpected log name %s", name)
		}
	}
	var contents string
	found := false
	for _, path := range logs {
		if text := read(path); strings.Contains(text, "command=\"upgrade-container\"") {
			contents, found = text, true
			break
		}
	}
	if !found {
		t.Fatal("one log belongs to the upgrade-container client")
	}
	for _, expected := range []string{"Mjolnir started", "command=\"upgrade-container\"", "Mjolnir exited with an error", "unknown session"} {
		if !strings.Contains(contents, expected) {
			t.Fatalf("the client log lacks %q:\n%s", expected, contents)
		}
	}

	if runtime.GOOS != "windows" {
		modes := []os.FileMode{}
		for _, path := range logs {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			modes = append(modes, info.Mode().Perm())
		}
		for _, mode := range modes {
			if mode != 0o600 {
				t.Fatalf("log modes = %o, want all 600", modes)
			}
		}
	}
	// Dropping the fixture stops the daemon, then removes the storage.
	storage.close()
	if exists(root) {
		t.Fatal("fixture storage was not removed")
	}
	assertDaemonGone(t, daemonPid)
}

func TestAPanickingClientFixtureStopsItsDaemonBeforeRemovingStorage(t *testing.T) {
	root := newTempRoot(t, "mj-logging-")
	data := filepath.Join(root, "data")
	config := filepath.Join(root, "config")
	storage := newDaemonStorage(t, root, config, data)
	command := ownTestDaemons(mjCommand(t, "upgrade-container", "--session", "definitely-missing"))
	setEnv(command, "MJ_DATA_DIR", data)
	setEnv(command, "MJ_CONFIG_DIR", config)
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status.Success() {
		t.Fatalf("upgrade-container of a missing session succeeded: %s", output.Stdout)
	}
	daemonPid := daemonPidOf(t, data)
	// The fixture is dropped while the panic unwinds, as a Rust value is.
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		defer storage.close()
		panic("exercise fixture unwinding")
	}()
	if panicked == nil {
		t.Fatal("the fixture scope did not panic")
	}
	if exists(root) {
		t.Fatal("fixture storage was not removed")
	}
	assertDaemonGone(t, daemonPid)
}
