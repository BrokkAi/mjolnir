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
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	mjsetup "github.com/BrokkAi/mjolnir/go/internal/setup"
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

	layout := core.DataLayoutAt(filepath.Join(root, "data"))
	staging := layout.StagingDir()
	legacyStaging := layout.LegacyStagingDir()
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
	// Held sorts before sentinel within the legacy root, so the sweep has
	// passed it once the sentinel is gone, whatever root it visits first.
	held := filepath.Join(legacyStaging, "1000000000")
	sentinel := filepath.Join(legacyStaging, "2000000000")
	// An unknown owner must not interrupt retries for the held entry.
	unknown := filepath.Join(staging, fmt.Sprintf("p%d-0-456", os.Getpid()))
	if err := os.MkdirAll(legacyStaging, 0o700); err != nil {
		t.Fatal(err)
	}
	mustMkdirAll(t, sentinel, held, unknown)
	mustWrite(t, filepath.Join(held, "login"), []byte(login), 0o600)
	// The holder names it through a link, as a process of a daemon that was
	// started with another spelling of the data directory does.
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "data"), link); err != nil {
		t.Fatal(err)
	}
	holder := spawn(t, exec.Command("tail", "-f", filepath.Join(link, filepath.Base(legacyStaging), "1000000000", "login")))

	sendSignal(t, int(first.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(first.Pid) }, "the killed daemon did not exit")
	for _, path := range crashed {
		if !exists(path) {
			t.Fatalf("%s was removed without a daemon", path)
		}
	}

	startHostDaemon(t, storage)
	waitForManualDaemonReady(t, func() bool {
		if exists(sentinel) {
			return false
		}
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
	if !exists(unknown) {
		t.Fatal("swept staging with unknown start time")
	}
	for _, path := range own {
		if !exists(path) {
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

func TestDaemonKeepsSecretStagingOfAnotherLiveProcess(t *testing.T) {
	storage := upgradeStorage(t)
	t.Setenv("MJ_DATA_DIR", filepath.Join(storage.path(), "data"))
	t.Setenv("MJ_WORKER_BINARY", workerExecutable(t))

	// The test process owns the directory without naming it in its arguments.
	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer privateStage.Drop()
	live := privateStage.Path
	login := filepath.Join(live, "login")
	mustWrite(t, login, []byte("live"), 0o600)
	// A second operation by the same live process fails to clean up.
	// The directory remover refuses a regular file even when running as root.
	failed, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer failed.Drop()
	if err := os.Remove(failed.Path); err != nil {
		t.Fatal(err)
	}
	const payload = "S2-SENSITIVE-PAYLOAD-MARKER"
	mustWrite(t, failed.Path, []byte(payload), 0o600)
	failedRoot := filepath.Dir(failed.Path)
	dashboard := func(want bool) {
		t.Helper()
		data := filepath.Join(storage.path(), "data")
		endpoint, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(data))
		if err != nil || endpoint == nil {
			t.Fatalf("the daemon published no API endpoint: %v", err)
		}
		api, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
		if err != nil {
			t.Fatal(err)
		}
		waitForManualDaemonReady(t, func() bool {
			startup, err := api.DashboardStartup(t.Context(), "staging-warning", "")
			if err != nil {
				t.Fatal(err)
			}
			warning := startup.Runtime.Projection.Metadata.StagingWarning
			if strings.Contains(warning, payload) || strings.Contains(warning, filepath.Dir(live)) {
				t.Fatalf("staging warning disclosed live or private content: %q", warning)
			}
			if !want {
				return warning == ""
			}
			return strings.Contains(warning, failedRoot) && strings.Contains(warning, "doctor")
		}, fmt.Sprintf("dashboard warning for %s did not reach expected state (present=%t)", failedRoot, want))
	}
	checkWarnings := func(want bool) {
		t.Helper()
		command := upgradeCommand(t, storage, "doctor", "--json")
		agentIsolationUnder(t, storage.path()).apply(command)
		output, err := core.RunWithInput(command, nil)
		if err != nil {
			t.Fatal(err)
		}
		var checks []mjsetup.DoctorCheck
		if err := json.Unmarshal(output.Stdout, &checks); err != nil {
			t.Fatalf("doctor: %v: %s", err, output.Stderr)
		}
		found := false
		for _, check := range checks {
			if check.Detail == filepath.Dir(live) {
				t.Fatal("doctor reported an active login")
			}
			if check.Detail == failedRoot && check.Status == mjsetup.CheckStatusWarning {
				found = true
			}
		}
		if found != want {
			t.Fatalf("doctor warning for %s = %t, want %t", failedRoot, found, want)
		}
		dashboard(want)
	}
	// The PID has been reused. Only the recorded start time differs.
	leftover := filepath.Join(filepath.Dir(failedRoot), fmt.Sprintf("p%d-%d-123", os.Getpid(), uint64(1)<<63))
	mustMkdirAll(t, leftover)
	first := startHostDaemon(t, storage)
	waitForManualDaemonReady(t, func() bool { return !exists(leftover) }, "daemon did not sweep staging")
	// Releasing the lease changes neither the staging root nor the store.
	checkWarnings(false)
	if err := failed.Release(); err == nil {
		t.Fatal("cleanup unexpectedly succeeded")
	}
	checkWarnings(true)
	sendSignal(t, int(first.Pid), syscall.SIGKILL)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(first.Pid) }, "the killed daemon did not exit")
	startHostDaemon(t, storage)
	checkWarnings(true)
	if !exists(login) {
		t.Fatalf("daemon swept %s while its owner was alive", login)
	}
	if err := os.RemoveAll(failedRoot); err != nil {
		t.Fatal(err)
	}
	checkWarnings(false)
}
