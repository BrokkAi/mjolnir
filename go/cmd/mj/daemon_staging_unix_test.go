//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The daemon is killed while a profile probe that never finishes uses a staged
// copy of the login. The next daemon removes that copy, but neither a
// directory that a running process still names nor what it stages itself.
// Hard-won: #2247: a daemon crash left the staged logins of its probes on disk.
func TestTheNextDaemonRemovesTheLoginsACrashedDaemonStaged(t *testing.T) {
	storage := upgradeStorage(t)
	root := storage.path()
	t.Setenv("MJ_WORKER_BINARY", workerExecutable(t))

	const kind = core.HarnessKindKimi
	const login = "staged-login-of-the-crashed-daemon"
	environment := map[string]string{"XDG_CACHE_HOME": filepath.Join(root, "cache")}
	cache, err := core.ManagedHarnessCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cache, kind)
	entrypoint := filepath.Join(install, core.Pin(kind).Entrypoint)
	home := filepath.Join(root, "kimi-home")
	marker := core.HarnessAuthenticationMarker(kind, home)
	mustMkdirAll(t, filepath.Dir(entrypoint), filepath.Dir(marker))
	started := filepath.Join(root, "harness.pid")
	mustWrite(t, entrypoint, fmt.Appendf(nil, "#!/bin/sh\necho $$ > '%[1]s.new'\nmv '%[1]s.new' '%[1]s'\nexec sleep 300\n", started), 0o755)
	receipt, err := json.Marshal(core.ManagedHarnessManifestForHarness(kind))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(install, core.ManifestFile), receipt, 0o644)
	mustWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o644)
	mustWrite(t, marker, fmt.Appendf(nil, `{"access_token":%q,"refresh_token":%q,"expires_at":4102444800}`, login, login), 0o600)
	mustWrite(t, filepath.Join(root, "config", "config.toml"), fmt.Appendf(nil, `version = 1

[phone]
enabled = false

[profiles.hanging]
kind = "kimi"
home = %q
environment = { XDG_CACHE_HOME = %q }
`, home, environment["XDG_CACHE_HOME"]), 0o666)

	staging := core.DataLayoutAt(filepath.Join(root, "data")).StagingDir()
	// probed waits until a daemon's probe runs its harness and returns the
	// staged directories that hold the login.
	probed := func() []string {
		t.Helper()
		waitForManualDaemonReady(t, func() bool { return exists(started) }, "no probe started its harness")
		if err := os.Remove(started); err != nil {
			t.Fatal(err)
		}
		return stagedWith(t, staging, login)
	}

	first := startHostDaemon(t, storage)
	crashed := probed()
	if len(crashed) == 0 {
		t.Fatal("the running probe has no staged login")
	}
	// It sorts first, so the sweep has passed it once the others are gone.
	held := filepath.Join(staging, "0-held")
	mustMkdirAll(t, held)
	mustWrite(t, filepath.Join(held, "login"), []byte(login), 0o600)
	// The holder names it through a link, as a process of a daemon that was
	// started with another spelling of the data directory does.
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "data"), link); err != nil {
		t.Fatal(err)
	}
	holder := spawn(t, exec.Command("tail", "-f", filepath.Join(link, "staging", "0-held", "login")))

	sendSignal(t, int(first.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(first.Pid) }, "the killed daemon did not exit")
	for _, path := range crashed {
		if !exists(path) {
			t.Fatalf("%s was removed without a daemon", path)
		}
	}

	startHostDaemon(t, storage)
	waitForManualDaemonReady(t, func() bool {
		for _, path := range crashed {
			if exists(path) {
				return false
			}
		}
		return true
	}, "the next daemon left the crashed daemon's staged login on disk")
	if !exists(filepath.Join(held, "login")) {
		t.Fatal("the daemon removed a directory that a running process names")
	}
	own := probed()

	holder.kill()
	waitForManualDaemonReady(t, func() bool { return !exists(held) }, "the daemon left a directory nobody uses any more")
	for _, path := range own {
		if path != held && !exists(path) {
			t.Fatalf("the daemon removed %s, which its own probe uses", path)
		}
	}
}

// stagedWith is the directories in staging that hold text.
func stagedWith(t *testing.T, staging, text string) []string {
	t.Helper()
	entries, err := os.ReadDir(staging)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		directory := filepath.Join(staging, entry.Name())
		holds := false
		err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
			// A running probe can remove its own files during the walk.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			contents, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			holds = holds || bytes.Contains(contents, []byte(text))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if holds {
			found = append(found, directory)
		}
	}
	return found
}
