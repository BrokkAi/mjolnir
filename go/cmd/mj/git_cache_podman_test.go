//go:build linux

// Port of mj-cli/tests/git_cache_podman.rs.

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// commandOutput runs command and returns its trimmed standard output, failing
// the test with everything it printed when it does not succeed.
func commandOutput(command *exec.Cmd) (string, error) {
	result, err := core.RunWithInput(command, nil)
	if err != nil {
		return "", err
	}
	if !result.Status.Success() {
		return "", fmt.Errorf("%v failed: %s%s", command.Args, result.Stderr, result.Stdout)
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}

func fixtureGit(directory string, args ...string) (string, error) {
	command := newCommand("git", append([]string{"-c", "user.name=Cache Test", "-c", "user.email=cache@example.invalid"}, args...)...)
	// A repository-local override inherited from a Git hook or worktree
	// session would point these commands at the caller's repository.
	for _, name := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_SUPER_PREFIX",
	} {
		unsetEnv(command, name)
	}
	setEnv(command, "GIT_CONFIG_GLOBAL", "/dev/null")
	setEnv(command, "GIT_CONFIG_NOSYSTEM", "1")
	command.Dir = directory
	return commandOutput(command)
}

// Hard-won: 8d8e2db1: a Podman cutoff checkout fetched a host-only source from inside the container.
// Hard-won: a90bd7e75: an ordinary host-only checkout borrowed objects from the snapshot mount.
// Hard-won: a90bd7e75: an exact host-only checkout needed to fetch an unadvertised commit inside the container.
func TestPodmanBundleUsesAHostOnlyGitSourceWithoutLaterHistory(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("requires Podman, a locally available session-base image, and a matching portable MJ_WORKER_BINARY (Rust: #[ignore]); set " + targets.IncludeIgnoredEnv + "=1")
	}
	root := newTempRoot(t, "mj-gitcache-")
	// The served repository has a directory of its own, registered before the
	// listener, so the listener is stopped before the repository goes and
	// neither waits for the daemon storage in root, which is torn down first.
	repoRoot := t.TempDir()
	repository := filepath.Join(repoRoot, "project")
	profile := filepath.Join(root, "profile")
	mustMkdirAll(t, repository, profile)
	// Start the real adapter without using a real account or API.
	mustWrite(t, filepath.Join(profile, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`), 0o666)
	git := func(args ...string) string {
		t.Helper()
		out, err := fixtureGit(repository, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	git("init", "--quiet", "--initial-branch=main")
	commit := func(message string) string {
		git("commit", "--quiet", "--allow-empty", "-m", message)
		return git("rev-parse", "HEAD")
	}
	commit("common ancestor")
	git("switch", "--quiet", "-c", "base")
	base := commit("base on another branch")
	git("switch", "--quiet", "main")
	at := commit("start here")
	later := commit("later")
	git("tag", "later")

	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := reserved.Addr().(*net.TCPAddr).Port
	_ = reserved.Close()
	source := fmt.Sprintf("git://127.0.0.1:%d/project", port)
	git("remote", "add", "origin", source)
	listenerCommand := newCommand("git", "daemon", "--listen=127.0.0.1", "--export-all",
		fmt.Sprintf("--port=%d", port), "--base-path="+repoRoot, repository)
	listener := startGroup(t, listenerCommand)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if listener.tryWait() != nil {
			t.Fatal("the fixture Git listener exited")
		}
		_, err := fixtureGit(repository, "ls-remote", source, "HEAD")
		if err == nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	runCheckoutTest(t, root, profile, repository, source, at, base, later)
}

func runCheckoutTest(t *testing.T, root, profile, repository, source, at, base, later string) {
	t.Helper()
	sessionID, err := core.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	instance := "gitcache-local-test-" + sessionID[:8]
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0o777); err != nil {
		t.Fatal(err)
	}
	// The storage stops the daemon the fixture's `mj` starts, verifies it has
	// exited, and only then removes root; it keeps root and fails the test when
	// it cannot. The containers go first, in the test body below.
	storage := newDaemonStorage(t, root, config, filepath.Join(root, "data"))
	quote := func(value string) string {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	mustWrite(t, filepath.Join(config, "config.toml"), []byte(fmt.Sprintf(`version = %d
[phone]
enabled = true
bind = "127.0.0.1:0"
tailscale_detect = false
[profiles.fixture]
kind = "codex"
home = %s
environment = { OPENAI_BASE_URL = "http://127.0.0.1:9/v1" }
[bundles.fixture]
primary_repo = "project"
[[bundles.fixture.repositories]]
id = "project"
local = %s
destination = "project"
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
pull_policy = "never"
[machines.local]
kind = "local"
build_cache = { enabled = false }
[github.watch]
enabled = false
`, core.ConfigVersion, quote(profile), quote(repository))), 0o666)
	workerPath, ok := os.LookupEnv("MJ_WORKER_BINARY")
	if !ok {
		t.Fatal("set MJ_WORKER_BINARY to the portable worker")
	}
	worker, err := filepath.EvalSymlinks(workerPath)
	if err != nil {
		t.Fatal(err)
	}
	if worker, err = filepath.Abs(worker); err != nil {
		t.Fatal(err)
	}
	hostHome, ok := os.LookupEnv("HOME")
	if !ok {
		t.Fatal("HOME is unset")
	}
	// Keep Podman's installed image store while isolating the Git cache,
	// Mjolnir instance, and agent profiles in the fixture directory.
	engineData, ok := os.LookupEnv("XDG_DATA_HOME")
	if !ok {
		engineData = filepath.Join(hostHome, ".local/share")
	}
	// Every Podman this test runs, directly or through `mj`, gets an
	// environment built here and nothing ambient: a CONTAINER_HOST or
	// CONTAINERS_* of the caller must not point one at a different engine.
	curatedEnvironment := func(extra ...string) []string {
		var environment []string
		for _, name := range []string{"USER", "PATH", "XDG_RUNTIME_DIR"} {
			if value, ok := os.LookupEnv(name); ok {
				environment = append(environment, name+"="+value)
			}
		}
		return append(environment, extra...)
	}
	// Discovery sees the engine as the caller's own account does.
	discovery := exec.Command("podman", "info", "--format", "{{.Store.ConfigFile}}")
	discovery.Env = curatedEnvironment("HOME="+hostHome, "XDG_DATA_HOME="+engineData)
	engineStorage, err := commandOutput(discovery)
	if err != nil {
		t.Fatal(err)
	}
	engineEnvironment := curatedEnvironment(
		"HOME="+root,
		"XDG_CONFIG_HOME="+filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME="+engineData)
	if engineStorage != "" {
		engineEnvironment = append(engineEnvironment, "CONTAINERS_STORAGE_CONF="+engineStorage)
	}
	// podmanCmd is a Podman against the same engine and storage as the
	// sessions `mj` provisions.
	podmanCmd := func(args ...string) *exec.Cmd {
		command := exec.Command("podman", args...)
		command.Env = slices.Clone(engineEnvironment)
		return command
	}
	// The containers go once the daemon is confirmed dead, so none can be
	// provisioned after the sweep, and before root is removed under them. A
	// container that cannot be listed or removed keeps the root.
	storage.onceStopped(func() error {
		owned, err := commandOutput(podmanCmd("ps", "--all", "--quiet", "--filter", "label=dev.mj.instance="+instance))
		if err != nil {
			return err
		}
		if owned == "" {
			return nil
		}
		_, err = commandOutput(podmanCmd(append([]string{"rm", "--force"}, strings.Split(owned, "\n")...)...))
		return err
	})
	cli := func(args ...string) (string, error) {
		command := exec.Command(mjExecutable(t).executable)
		command.Env = append(slices.Clone(engineEnvironment),
			"MJ_CONFIG_DIR="+config,
			"MJ_DATA_DIR="+filepath.Join(root, "data"),
			"MJ_DAEMON_OWNER_PID="+strconv.Itoa(os.Getpid()),
			"MJ_WORKER_BINARY="+worker)
		command.Args = append(command.Args, "--instance", instance)
		command.Args = append(command.Args, args...)
		command.Dir = root
		return commandOutput(command)
	}

	result := func() error {
		if _, err := cli("workspaces", "create", "Cache regression"); err != nil {
			return err
		}
		start := func(selection ...string) (string, error) {
			args := []string{"--workspace", "Cache regression", "new", "--profile", "fixture", "--target", "podman",
				"--bundle", "fixture", "--no-github-credentials", "--json"}
			args = append(args, selection...)
			out, err := cli(args...)
			if err != nil {
				return "", err
			}
			var response struct {
				SessionID *string `json:"session_id"`
			}
			if err := json.Unmarshal([]byte(out), &response); err != nil {
				return "", err
			}
			if response.SessionID == nil {
				return "", fmt.Errorf("missing session ID")
			}
			if _, err := cli("wait", "--session", *response.SessionID, "--timeout", "60"); err != nil {
				return "", err
			}
			return *response.SessionID, nil
		}
		session, err := start("--at", at, "--base", base, "--no-later-history")
		if err != nil {
			return err
		}
		container, err := core.ResourceName(session)
		if err != nil {
			return err
		}
		workspace, err := core.NewContainerWorkspace(session)
		if err != nil {
			return err
		}
		checkout := filepath.Join(workspace, "project")
		inspected, err := commandOutput(podmanCmd("inspect", "--format", "{{json .Mounts}}", container))
		if err != nil {
			return err
		}
		var mounts []struct {
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
		}
		if err := json.Unmarshal([]byte(inspected), &mounts); err != nil {
			return err
		}
		if !slices.ContainsFunc(mounts, func(mount struct {
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
		}) bool {
			return mount.Destination == "/run/hel/git-cache" && !mount.RW
		}) {
			return fmt.Errorf("the session should mount its Git snapshot read-only")
		}
		if _, err := commandOutput(podmanCmd("exec", "--workdir", checkout, container, "sh", "-ceu", `
test "$(git rev-parse HEAD)" = "$1"
test "$(git rev-parse refs/mj/base)" = "$2"
test "$(git for-each-ref --format='%(refname)')" = refs/mj/base
test -z "$(git remote)"
case "$(cat .git/objects/info/alternates)" in /run/hel/git-cache/*.git/objects) ;; *) exit 1;; esac
if git cat-file -e "$3^{commit}" 2>/dev/null; then exit 1; fi
set -- /run/hel/git-cache/*
test "$#" = 1
case "$1" in *.git) test -d "$1";; *) exit 1;; esac
`, "verify-cutoff", at, base, later)); err != nil {
			return err
		}
		probe, err := core.RunWithInput(podmanCmd("exec", container, "git", "ls-remote", "--", source), nil)
		if err != nil {
			return err
		}
		if probe.Status.ExitCode() != 128 {
			return fmt.Errorf("the host's Git listener must be unreachable inside the container")
		}
		if _, err := cli("destroy", "--session", session); err != nil {
			return err
		}

		// Warm the cache with an advertised default branch, then launch at a
		// commit the server serves by SHA but no advertised ref reaches.
		if _, err := fixtureGit(repository, "switch", "--quiet", "--detach", at); err != nil {
			return err
		}
		if _, err := fixtureGit(repository, "commit", "--quiet", "--allow-empty", "-m", "SHA-only commit"); err != nil {
			return err
		}
		hidden, err := fixtureGit(repository, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if _, err := fixtureGit(repository, "switch", "--quiet", "base"); err != nil {
			return err
		}
		if _, err := fixtureGit(repository, "config", "uploadpack.allowAnySHA1InWant", "true"); err != nil {
			return err
		}
		advertised, err := fixtureGit(repository, "ls-remote", source)
		if err != nil {
			return err
		}
		if strings.Contains(advertised, hidden) {
			return fmt.Errorf("the exact commit must be absent from advertised refs")
		}
		session, err = start("--at", hidden)
		if err != nil {
			return err
		}
		container, err = core.ResourceName(session)
		if err != nil {
			return err
		}
		workspace, err = core.NewContainerWorkspace(session)
		if err != nil {
			return err
		}
		checkout = filepath.Join(workspace, "project")
		if _, err := commandOutput(podmanCmd("exec", "--workdir", checkout, container, "sh", "-ceu", `
test "$(git rev-parse HEAD)" = "$1"
test -z "$(git branch --show-current)"
test "$(git symbolic-ref refs/remotes/origin/HEAD)" = refs/remotes/origin/base
test "$(git remote get-url origin)" = "$2"
test "$(git config --get-all remote.origin.fetch)" = '+refs/heads/*:refs/remotes/origin/*'
test ! -e .git/objects/info/alternates
`, "verify-clone", hidden, source)); err != nil {
			return err
		}
		_, err = cli("destroy", "--session", session)
		return err
	}()
	_, stopped := cli("daemon", "stop")
	for _, failure := range []error{result, stopped} {
		if failure != nil {
			t.Error(failure)
		}
	}
	// Closing the storage stops anything of the daemon that is left, then
	// sweeps the containers, then removes root, in that order, here and on
	// every early exit.
	storage.close()
}
