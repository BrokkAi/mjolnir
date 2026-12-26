package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// standInSession is an idle session on this machine: a real client, daemon and
// worker in an instance of their own, with the stand-in harness.
type standInSession struct {
	t                         *testing.T
	ID                        string
	data, project, workerRoot string
	// pid is the worker that answered first.
	pid uint32
	mj  func(args ...string) core.ProcessOutput
}

func (s *standInSession) git(directory string, args ...string) {
	s.t.Helper()
	if _, err := fixtureGit(directory, args...); err != nil {
		s.t.Fatal(err)
	}
}

// view is what `mj sessions` says of the session.
func (s *standInSession) view() (state string, idle bool, listing core.ProcessOutput) {
	s.t.Helper()
	listing = s.mj("sessions", "--session", s.ID, "--json")
	var view struct {
		State  string `json:"state"`
		IsIdle bool   `json:"is_idle"`
	}
	if err := json.Unmarshal(listing.Stdout, &view); err != nil {
		return "", false, listing
	}
	return view.State, view.IsIdle, listing
}

// startStandInSession creates the session, waits until it is idle, and ends it
// with the test. settings is appended to config.toml. environment, when given,
// prepares what the commands of the test see besides.
func startStandInSession(t *testing.T, instance, settings string, environment func(root, project string) [][2]string) *standInSession {
	t.Helper()
	root := newTempRoot(t, "mj-"+instance+"-")
	data, config := filepath.Join(root, "data"), filepath.Join(root, "config")
	session := &standInSession{t: t, data: data, project: filepath.Join(root, "project")}
	harnessHome, cacheHome := filepath.Join(root, "kimi-home"), filepath.Join(root, "cache")
	mustMkdirAll(t, data, config, session.project, harnessHome)
	newDaemonStorage(t, root, config, data)
	worker := workerExecutable(t)
	var extra [][2]string
	if environment != nil {
		extra = environment(root, session.project)
	}

	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cacheHome, "HOME": root})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cache, core.HarnessKindKimi)
	mustMkdirAll(t, filepath.Join(install, "bin"))
	installStandInHarness(t, filepath.Join(install, "bin"))
	receipt, err := json.Marshal(core.ManagedHarnessManifestForHarness(core.HarnessKindKimi))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(install, core.ManifestFile), receipt, 0o644)
	mustWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o644)

	mustWrite(t, filepath.Join(session.project, "notes.txt"), []byte("base\n"), 0o666)
	session.git(session.project, "init", "-q", "--initial-branch=main")
	session.git(session.project, "add", "notes.txt")
	session.git(session.project, "commit", "-q", "-m", "start")
	// A container takes only a repository it could fetch over a network. The
	// commands below reach this one without a server.
	session.git(session.project, "remote", "add", "origin", "git@fixture.example.test:user/project.git")

	quoted := func(text string) string {
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	mustWrite(t, filepath.Join(config, "config.toml"), []byte(`version = 1

[phone]
enabled = false

[profiles.stand-in]
kind = "kimi"
home = `+quoted(harnessHome)+`
environment = { XDG_CACHE_HOME = `+quoted(cacheHome)+` }

[targets.localhost]
kind = "bare"
`+settings), 0o666)
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "Local"); err != nil {
		t.Fatal(err)
	}

	session.mj = func(args ...string) core.ProcessOutput {
		t.Helper()
		command := mjCommand(t, append([]string{"--instance", instance}, args...)...)
		ownTestDaemons(command)
		agentIsolationUnder(t, root).apply(command)
		setEnv(command, "XDG_CACHE_HOME", cacheHome)
		setEnv(command, "SESSIONWIKI_DATA", filepath.Join(root, "sessionwiki"))
		setEnv(command, "MJ_DATA_DIR", data)
		setEnv(command, "MJ_CONFIG_DIR", config)
		setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
		setEnv(command, "MJ_WORKER_BINARY", worker)
		setEnv(command, "GIT_SSH_VARIANT", "ssh")
		setEnv(command, "GIT_SSH_COMMAND", `sh -c 'exec git upload-pack "$TEST_MOVE_ORIGIN"' fixture`)
		setEnv(command, "TEST_MOVE_ORIGIN", session.project)
		for _, entry := range extra {
			setEnv(command, entry[0], entry[1])
		}
		return runCaptured(t, command)
	}
	created := session.mj("new", "--workspace", "Local", "--profile", "stand-in", "--target", "localhost",
		"--project-directory", session.project, "--subagents", "none", "--title", "Stand-in", "--json")
	var named struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(created.Stdout, &named); err != nil || named.ID == "" {
		t.Fatalf("mj new named no session: %v, %s\n%s\n%s", err, created.Status, created.Stdout, created.Stderr)
	}
	session.ID = named.ID
	// A worker outlives its daemon, so the session has to end before the
	// storage's own cleanup stops the daemon, however the test ends.
	session.workerRoot = core.DataLayoutAt(data).WorkerRoot(session.ID)
	t.Cleanup(func() {
		if t.Failed() {
			logWorkerRoot(t, session.workerRoot)
			logLaunchDiagnostics(t, filepath.Join(data, "diagnostics"))
		}
		if destroyed := session.mj("destroy", "--session", session.ID); !destroyed.Status.Success() {
			t.Errorf("mj destroy: %s\n%s", destroyed.Status, destroyed.Stderr)
		}
		// The destroy above is only accepted; the daemon finishes it later.
		waitUntil(t, time.Now().Add(localSessionWait), 50*time.Millisecond, func() bool {
			listing := session.mj("sessions", "--all", "--json")
			return listing.Status.Success() && !strings.Contains(string(listing.Stdout), session.ID) &&
				!exists(session.workerRoot) && (session.pid == 0 || !client.ProcessIsAlive(session.pid))
		}, "the destroy left the session, its worker root %s or its worker %d", session.workerRoot, session.pid)
	})
	if !created.Status.Success() {
		t.Fatalf("mj new: %s\n%s", created.Status, created.Stderr)
	}
	for deadline := time.Now().Add(localSessionWait); ; time.Sleep(100 * time.Millisecond) {
		state, idle, listing := session.view()
		if state == "running" && idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session is not ready: %s\n%s", listing.Stdout, listing.Stderr)
		}
	}
	session.pid = workerPID(t, session.workerRoot)
	return session
}
