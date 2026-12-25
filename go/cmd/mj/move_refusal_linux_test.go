package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// standInPodman answers what preparing a Move to a container asks its engine.
// It cannot create one, so a Move that got past its refusal would fail.
const standInPodman = `#!/bin/sh
host='{"arch":"amd64","os":"linux","cpus":16,"memTotal":68719476736,"cgroupVersion":"v2","cgroupControllers":["cpu","memory","pids"],"serviceIsRemote":false,"security":{"rootless":true},"idMappings":{"uidmap":[{"container_id":0,"host_id":1000,"size":1},{"container_id":1,"host_id":100000,"size":65536}]}}'
case "$*" in
--version) echo "podman version 5.0.0" ;;
"info --format {{json .Host}}") echo "$host" ;;
"info --format json") echo "{\"host\":$host}" ;;
*) echo "stand-in podman: $*" >&2; exit 125 ;;
esac
`

// A Move that the source checkout blocks is a refusal the person can act on:
// a conflict that speaks of the Move and lists the blockers, also in the one
// outcome --json prints. A real daemon and worker answer the real client.
func TestAMoveBlockedByItsCheckoutIsRefusedInItsOwnWordsAndAsJSON(t *testing.T) {
	root := newTempRoot(t, "mj-move-refusal-")
	data, config := filepath.Join(root, "data"), filepath.Join(root, "config")
	project, tools := filepath.Join(root, "project"), filepath.Join(root, "tools")
	harnessHome, cacheHome := filepath.Join(root, "kimi-home"), filepath.Join(root, "cache")
	mustMkdirAll(t, data, config, project, tools, harnessHome)
	newDaemonStorage(t, root, config, data)
	worker := workerExecutable(t)
	mustWrite(t, filepath.Join(tools, "podman"), []byte(standInPodman), 0o755)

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

	git := func(directory string, args ...string) {
		t.Helper()
		args = append([]string{"-C", directory, "-c", "user.name=Mjolnir Test", "-c", "user.email=test@example.invalid"}, args...)
		if output, err := newCommand("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	mustWrite(t, filepath.Join(project, "notes.txt"), []byte("base\n"), 0o666)
	git(project, "init", "-q", "--initial-branch=main")
	git(project, "add", "notes.txt")
	git(project, "commit", "-q", "-m", "start")
	// A container takes only a repository it could fetch over a network.
	git(project, "remote", "add", "origin", serveRepositories(t, root)+"/project")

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

[targets.podman]
kind = "podman"
image = "localhost/never-pulled:latest"
pull_policy = "never"
`), 0o666)
	if _, err := store.CreateWorkspaceAt(filepath.Join(data, "mj.sqlite3"), "Local"); err != nil {
		t.Fatal(err)
	}

	mj := func(args ...string) core.ProcessOutput {
		t.Helper()
		command := mjCommand(t, append([]string{"--instance", "move-refusal"}, args...)...)
		ownTestDaemons(command)
		agentIsolationUnder(t, root).apply(command)
		setEnv(command, "PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		setEnv(command, "XDG_CACHE_HOME", cacheHome)
		setEnv(command, "SESSIONWIKI_DATA", filepath.Join(root, "sessionwiki"))
		setEnv(command, "MJ_DATA_DIR", data)
		setEnv(command, "MJ_CONFIG_DIR", config)
		setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
		setEnv(command, "MJ_WORKER_BINARY", worker)
		return runCaptured(t, command)
	}
	created := mj("new", "--workspace", "Local", "--profile", "stand-in", "--target", "localhost",
		"--project-directory", project, "--subagents", "none", "--title", "Blocked Move", "--json")
	var session struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal(created.Stdout, &session); err != nil || session.ID == "" {
		t.Fatalf("mj new named no session: %v, %s\n%s\n%s", err, created.Status, created.Stdout, created.Stderr)
	}
	// A worker outlives its daemon, so the session has to end before the
	// storage's own cleanup stops the daemon, however the test ends.
	t.Cleanup(func() {
		workerRoot := core.DataLayoutAt(data).WorkerRoot(session.ID)
		if t.Failed() {
			logWorkerRoot(t, workerRoot)
			logLaunchDiagnostics(t, filepath.Join(data, "diagnostics"))
		}
		// A launch that failed early recorded no worker.
		var pid uint32
		if exists(filepath.Join(workerRoot, core.WorkerStartupFile)) {
			pid = workerPID(t, workerRoot)
		}
		if destroyed := mj("destroy", "--session", session.ID); !destroyed.Status.Success() {
			t.Errorf("mj destroy: %s\n%s", destroyed.Status, destroyed.Stderr)
		}
		// The destroy above is only accepted; the daemon finishes it later.
		waitUntil(t, time.Now().Add(localSessionWait), 50*time.Millisecond, func() bool {
			listing := mj("sessions", "--all", "--json")
			return listing.Status.Success() && !strings.Contains(string(listing.Stdout), session.ID) &&
				!exists(workerRoot) && (pid == 0 || !processExists(pid))
		}, "the destroy left the session, its worker root %s or its worker %d", workerRoot, pid)
	})
	if !created.Status.Success() {
		t.Fatalf("mj new: %s\n%s", created.Status, created.Stderr)
	}
	for deadline := time.Now().Add(localSessionWait); ; time.Sleep(100 * time.Millisecond) {
		listing := mj("sessions", "--session", session.ID, "--json")
		var view struct {
			State  string `json:"state"`
			IsIdle bool   `json:"is_idle"`
		}
		if err := json.Unmarshal(listing.Stdout, &view); err == nil && view.State == "running" && view.IsIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session is not ready: %s\n%s", listing.Stdout, listing.Stderr)
		}
	}
	// Git status hides this edit, so no checkpoint could carry it.
	clone := filepath.Join(project, ".mj", "clones", session.ID)
	git(clone, "update-index", "--skip-worktree", "notes.txt")
	mustWrite(t, filepath.Join(clone, "notes.txt"), []byte("hidden edit\n"), 0o666)

	const refusal = "HTTP 409 Conflict: cannot move until these blockers are resolved:\n\n1. Hidden tracked edits (1 item)\n  - notes.txt\n  Fix: "
	move := []string{"move", "--session", session.ID, "--target", "podman", "--yes"}
	plain := mj(move...)
	if plain.Status.Success() || len(plain.Stdout) != 0 || !strings.Contains(string(plain.Stderr), refusal) {
		t.Errorf("mj move: %s\nstdout: %s\nstderr: %s", plain.Status, plain.Stdout, plain.Stderr)
	}
	scripted := mj(append(move, "--json")...)
	var outcome core.MoveOutcome
	if err := json.Unmarshal(scripted.Stdout, &outcome); err != nil {
		t.Fatalf("mj move --json printed no single outcome: %v\nstdout: %s\nstderr: %s", err, scripted.Stdout, scripted.Stderr)
	}
	if scripted.Status.Success() || outcome.Outcome != "failed" || outcome.SessionID != session.ID || outcome.TargetTemplateID != "podman" ||
		outcome.Error == nil || !strings.HasPrefix(*outcome.Error, refusal) {
		t.Errorf("mj move --json: %s\nstdout: %s\nstderr: %s", scripted.Status, scripted.Stdout, scripted.Stderr)
	}
}

// serveRepositories serves the repositories under directory until the test
// ends, and returns the URL they are under. The test keeps the listener and
// hands each connection to a git daemon, so no other process can take the port.
func serveRepositories(t *testing.T, directory string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			connection, err := listener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				t.Errorf("accept a Git connection: %v", err)
				return
			}
			serving.Go(func() {
				if err := serveGitConnection(ctx, directory, connection.(*net.TCPConn)); err != nil && ctx.Err() == nil {
					t.Errorf("serve a Git connection: %v", err)
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		cancel()
		serving.Wait()
	})
	return "git://" + listener.Addr().String()
}

// serveGitConnection answers one connection with a git daemon of its own,
// until the client leaves or ctx ends. Only that daemon keeps the socket.
func serveGitConnection(ctx context.Context, directory string, connection *net.TCPConn) error {
	socket, err := connection.File()
	_ = connection.Close()
	if err != nil {
		return err
	}
	ambient := newCommand("git", "daemon", "--inetd", "--export-all", "--base-path="+directory)
	command := exec.CommandContext(ctx, ambient.Path, ambient.Args[1:]...)
	command.Env = ambient.Env
	command.Stdin, command.Stdout = socket, socket
	// git runs the daemon as a child of its own, so both are stopped as a group.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error { return syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }
	err = command.Start()
	_ = socket.Close()
	if err != nil {
		return err
	}
	return command.Wait()
}
