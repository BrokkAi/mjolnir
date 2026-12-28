// Port of mj-worker-bin/tests/worker_environment.rs: real worker entrypoints
// must clean inherited state before invoking Git.

//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// executed is a command's output, or why it could not run.
type executed struct {
	output core.CommandOutput
	err    error
}

// executeInBackground runs command under a bounded executor on its own
// goroutine, as the Rust tests run one on a thread.
func executeInBackground(command core.CommandSpec, timeout time.Duration) <-chan executed {
	done := make(chan executed, 1)
	go func() {
		output, err := core.NewBoundedProcessExecutor(timeout).Execute(&command)
		done <- executed{output, err}
	}()
	return done
}

// finished reports whether a background command has ended, keeping its
// result for a later receive.
func finished(done <-chan executed, result *executed, received *bool) bool {
	if *received {
		return true
	}
	select {
	case *result = <-done:
		*received = true
		return true
	default:
		return false
	}
}

type pushFixture struct {
	directory  string
	root       string
	repository string
	remote     string
	git        string
}

func newPushFixture(t *testing.T) *pushFixture {
	t.Helper()
	directory := t.TempDir()
	fixture := &pushFixture{
		directory:  directory,
		root:       filepath.Join(directory, "worker with spaces"),
		repository: filepath.Join(directory, "repository"),
		remote:     filepath.Join(directory, "remote.git"),
	}
	bin := filepath.Join(directory, "tools")
	home := filepath.Join(directory, "home")
	for _, path := range []string{fixture.root, fixture.repository, bin, home} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	lookup := core.NewCommandSpec("sh", []string{"-c", "command -v git"})
	output, err := core.ProcessExecutor{}.Execute(&lookup)
	if err != nil || output.Status != 0 {
		t.Fatalf("find git: %v %v", err, output)
	}
	fixture.git = strings.TrimSpace(string(output.Stdout))
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\nname = Session User\nemail = session@example.invalid\n[commit]\ngpgsign = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"HOME":                home,
		"PATH":                bin + ":/usr/bin:/bin",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GH_TOKEN":            "stale-target-token",
		"GITHUB_TOKEN":        "other-stale-target-token",
		"GIT_CONFIG_COUNT":    "2",
		"GIT_CONFIG_KEY_0":    "user.email",
		"GIT_CONFIG_VALUE_0":  "target@example.invalid",
		"GIT_CONFIG_KEY_1":    "credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_1":  "invalid-target-helper",
	}
	var config core.WorkerLaunchConfig
	decodeJSON(t, map[string]any{
		"session_id": stopTestSession, "harness": "codex",
		"bridge_command": "/unused-harness", "bridge_args": []string{}, "environment": map[string]any{},
		"target_environment": environment, "cwd": fixture.repository,
		"execution_policy": "configured_approvals",
	}, &config)
	if err := config.Write(filepath.Join(fixture.root, core.FencedWorkerSettingsFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := worker.ConfigureGithubCLI(fixture.root, environment, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := core.RemoveGithubToken(filepath.Join(fixture.root, "github-token")); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(bin, "gh", `#!/bin/sh
set -eu
[ "$1" = auth ] && [ "$2" = git-credential ]
cat >/dev/null
if [ "${3-}" = get ] && [ -n "${GH_TOKEN:-}" ]; then
    printf 'username=x-access-token\npassword=%s\n' "$GH_TOKEN"
fi
`)
	fixture.runGit(t, fixture.repository, "init", "-q")
	fixture.runGit(t, filepath.Dir(fixture.remote), "init", "--bare", "-q", fixture.remote)
	fixture.runGit(t, fixture.repository,
		"-c", "user.name=Test",
		"-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-qm", "initial")
	fixture.runGit(t, fixture.repository, "remote", "add", "origin", fixture.remote)
	quote := core.PosixQuote
	hook := filepath.Join(fixture.repository, ".git", "hooks", "pre-push")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
test "${GIT_CONFIG_GLOBAL:-}" = %[1]s || { echo 'missing session Git config' >&2; exit 1; }
test -z "${GH_TOKEN:-}${GITHUB_TOKEN:-}"
test -z "${GIT_CONFIG_COUNT:-}${GIT_CONFIG_KEY_0:-}${GIT_CONFIG_VALUE_0:-}"
test "$(%[2]s config --get user.name)" = 'Session User'
test "$(%[2]s config --get user.email)" = 'target@example.invalid'
credentials=$(printf 'protocol=https\nhost=github.com\n\n' | %[2]s credential fill)
expected=$(cat %[3]s)
test "$credentials" = "$(printf 'protocol=https\nhost=github.com\nusername=x-access-token\npassword=%%s' "$expected")"
`,
		quote(filepath.Join(fixture.root, "gitconfig")),
		quote(fixture.git),
		quote(filepath.Join(directory, "expected-token")))
	core.InstallFakeCommand(filepath.Dir(hook), "pre-push", script)
	return fixture
}

func decodeJSON(t *testing.T, value any, target any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func (f *pushFixture) runGit(t *testing.T, cwd string, args ...string) []byte {
	t.Helper()
	command := core.NewCommandSpec(f.git, args)
	command.Cwd = &cwd
	command.ClearEnv = true
	command.Env = map[string]string{
		"PATH":                "/usr/bin:/bin",
		"HOME":                f.directory,
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("git %v: %s", args, output.Stderr)
	}
	return output.Stdout
}

func (f *pushFixture) push(t *testing.T, branch string) core.CommandOutput {
	t.Helper()
	command := core.NewCommandSpec(workerExecutable, []string{
		"worker", "push-branch",
		"--root", f.root,
		"--repository", f.repository,
		"--branch", branch,
	})
	command.Env = map[string]string{
		"HOME":               "/wrong-launcher-home",
		"PATH":               "/wrong-launcher-path",
		"GIT_DIR":            "/wrong-launcher-repository",
		"GIT_WORK_TREE":      "/wrong-launcher-worktree",
		"GIT_CONFIG_GLOBAL":  "/wrong-launcher-config",
		"GH_TOKEN":           "stale-launcher-token",
		"GITHUB_TOKEN":       "other-stale-launcher-token",
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "credential.helper",
		"GIT_CONFIG_VALUE_0": "invalid-launcher-helper",
	}
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// gitConfigGet reads key through the generated global config with nothing
// else configured. Like the other local lookups here it has no deadline:
// how long a busy machine takes to start git is not what these tests are
// about, and the test binary's own timeout ends one that hangs.
func gitConfigGet(t *testing.T, directory, globalConfig, key string) string {
	t.Helper()
	command := core.NewCommandSpec("git", []string{"config", "--get", key})
	command.Cwd = &directory
	command.ClearEnv = true
	command.Env = map[string]string{
		"HOME":                "/root",
		"PATH":                "/usr/bin:/bin",
		"GIT_CONFIG_GLOBAL":   globalConfig,
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("git config --get %s: %s", key, output.Stderr)
	}
	return strings.TrimSpace(string(output.Stdout))
}

func TestSessionGitConfigUsesSavedHomeAfterHarnessHomeChanges(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "worker")
	home := filepath.Join(directory, "container-home")
	for _, path := range []string{root, home} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"),
		[]byte("[user]\n\tname = Session User\n\temail = session@example.invalid\n[pull]\n\trebase = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	environment := map[string]string{"HOME": "/root", "PATH": "/usr/bin:/bin"}
	if err := worker.ConfigureGithubCLI(root, environment, &home, nil, false); err != nil {
		t.Fatal(err)
	}

	globalConfig := environment["GIT_CONFIG_GLOBAL"]
	if globalConfig == "" {
		t.Fatal("no GIT_CONFIG_GLOBAL")
	}
	resumed := map[string]string{
		"HOME":              "/root",
		"PATH":              "/usr/bin:/bin",
		"GIT_CONFIG_GLOBAL": globalConfig,
	}
	if err := worker.ConfigureGithubCLI(root, resumed, &home, nil, false); err != nil {
		t.Fatal(err)
	}
	if resumed["GIT_CONFIG_GLOBAL"] != globalConfig {
		t.Fatalf("GIT_CONFIG_GLOBAL became %q", resumed["GIT_CONFIG_GLOBAL"])
	}

	generated, err := os.ReadFile(globalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(generated), filepath.Join(home, ".gitconfig")) ||
		strings.Contains(string(generated), "~/.gitconfig") ||
		strings.Contains(string(generated), "~/.config/git/config") {
		t.Fatalf("generated config:\n%s", generated)
	}

	for _, check := range [][2]string{
		{"user.name", "Session User"},
		{"user.email", "session@example.invalid"},
		{"pull.rebase", "false"},
	} {
		if value := gitConfigGet(t, directory, globalConfig, check[0]); value != check[1] {
			t.Fatalf("%s = %q", check[0], value)
		}
	}
}

func TestSessionGitConfigIncludesExplicitContainerConfigAfterHomeChanges(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "worker")
	home := filepath.Join(directory, "container-home")
	for _, path := range []string{root, home} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	inheritedConfig := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(inheritedConfig,
		[]byte("[user]\n\tname = Session User\n\temail = session@example.invalid\n[pull]\n\trebase = false\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	originalGlobal := filepath.Join(directory, "original-global.gitconfig")
	if err := os.WriteFile(originalGlobal, []byte("[pull]\n\trebase = true\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	environment := map[string]string{
		"HOME":              "/root",
		"PATH":              "/usr/bin:/bin",
		"GIT_CONFIG_GLOBAL": originalGlobal,
	}
	rootHome := "/root"
	if err := worker.ConfigureGithubCLI(root, environment, &rootHome, &inheritedConfig, false); err != nil {
		t.Fatal(err)
	}

	globalConfig := environment["GIT_CONFIG_GLOBAL"]
	resumed := map[string]string{
		"HOME":                          "/root",
		"PATH":                          "/usr/bin:/bin",
		"GIT_CONFIG_GLOBAL":             globalConfig,
		"MJ_ORIGINAL_GIT_CONFIG_GLOBAL": originalGlobal,
	}
	if err := worker.ConfigureGithubCLI(root, resumed, &rootHome, &inheritedConfig, false); err != nil {
		t.Fatal(err)
	}
	if resumed["GIT_CONFIG_GLOBAL"] != globalConfig {
		t.Fatalf("GIT_CONFIG_GLOBAL became %q", resumed["GIT_CONFIG_GLOBAL"])
	}

	generated, err := os.ReadFile(globalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(generated), inheritedConfig) {
		t.Fatalf("generated config:\n%s", generated)
	}

	for _, check := range [][2]string{
		{"user.name", "Session User"},
		{"user.email", "session@example.invalid"},
		{"pull.rebase", "false"},
	} {
		if value := gitConfigGet(t, directory, globalConfig, check[0]); value != check[1] {
			t.Fatalf("%s = %q", check[0], value)
		}
	}
}

func TestBranchExportUsesSessionAuthAfterCleanReexec(t *testing.T) {
	fixture := newPushFixture(t)
	for _, step := range [][2]string{
		{"first-session-token", "review/first"},
		{"rotated-session-token", "review/rotated"},
	} {
		token, branch := step[0], step[1]
		if _, err := core.WriteGithubToken(filepath.Join(fixture.root, "github-token"), []byte(token)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixture.directory, "expected-token"), []byte(token), 0o666); err != nil {
			t.Fatal(err)
		}
		type snapshot struct {
			path     string
			bytes    []byte
			modified time.Time
		}
		var setup []snapshot
		for _, name := range []string{"gitconfig", "gitconfig-inherited", filepath.Join("bin", "gh"), "github-token"} {
			path := filepath.Join(fixture.root, name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			setup = append(setup, snapshot{path, data, info.ModTime()})
		}
		output := fixture.push(t, branch)
		if output.Status != 0 {
			t.Fatalf("%s", output.Stderr)
		}
		var pushed checkpoint.PushedBranch
		if err := json.Unmarshal(output.Stdout, &pushed); err != nil {
			t.Fatalf("%v: %s", err, output.Stdout)
		}
		if pushed.Branch != branch {
			t.Fatalf("pushed %+v", pushed)
		}
		if !bytes.Equal(
			fixture.runGit(t, fixture.remote, "rev-parse", "refs/heads/"+branch),
			fixture.runGit(t, fixture.repository, "rev-parse", "HEAD"),
		) {
			t.Fatal("the remote branch is not HEAD")
		}
		if strings.Contains(string(output.Stdout), token) || strings.Contains(string(output.Stderr), token) {
			t.Fatal("the token leaked into the output")
		}
		for _, file := range setup {
			data, err := os.ReadFile(file.path)
			if err != nil || !bytes.Equal(data, file.bytes) {
				t.Fatalf("%s changed", file.path)
			}
			if info, err := os.Stat(file.path); err != nil || !info.ModTime().Equal(file.modified) {
				t.Fatalf("%s was rewritten", file.path)
			}
		}
	}
	if err := core.RemoveGithubToken(filepath.Join(fixture.root, "github-token")); err != nil {
		t.Fatal(err)
	}
	output := fixture.push(t, "review/removed")
	if output.Status == 0 {
		t.Fatal("a push without a token succeeded")
	}
	stderr := string(output.Stderr)
	if !strings.Contains(stderr, "could not read Username") {
		t.Fatal(stderr)
	}
	if strings.Contains(stderr, "stale-launcher-token") {
		t.Fatal(stderr)
	}
}

func TestBranchExportReportsMissingOrInvalidSessionSetup(t *testing.T) {
	fixture := newPushFixture(t)
	config := filepath.Join(fixture.root, "gitconfig")
	saved := filepath.Join(fixture.root, "saved-gitconfig")
	if err := os.Rename(config, saved); err != nil {
		t.Fatal(err)
	}
	output := fixture.push(t, "review/missing")
	stderr := string(output.Stderr)
	if output.Status == 0 || !strings.Contains(stderr, "gitconfig") || !strings.Contains(stderr, worker.SessionSetupGuidance) {
		t.Fatalf("status %d: %s", output.Status, stderr)
	}
	if _, err := os.Stat(config); err == nil {
		t.Fatal("export must not recreate the setup")
	}

	if err := os.Symlink(saved, config); err != nil {
		t.Fatal(err)
	}
	output = fixture.push(t, "review/symlink")
	stderr = string(output.Stderr)
	if output.Status == 0 || !strings.Contains(stderr, "not a regular file") || !strings.Contains(stderr, worker.SessionSetupGuidance) {
		t.Fatalf("status %d: %s", output.Status, stderr)
	}

	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, config); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0o000); err != nil {
		t.Fatal(err)
	}
	// Privileged runners can still read mode-000 files.
	unreadable := false
	if file, err := os.Open(config); err != nil {
		unreadable = true
	} else {
		file.Close()
	}
	output = fixture.push(t, "review/unreadable")
	if err := os.Chmod(config, 0o600); err != nil {
		t.Fatal(err)
	}
	if unreadable {
		stderr = string(output.Stderr)
		if output.Status == 0 || !strings.Contains(stderr, "read ") || !strings.Contains(stderr, "gitconfig") ||
			!strings.Contains(stderr, worker.SessionSetupGuidance) {
			t.Fatalf("status %d: %s", output.Status, stderr)
		}
	}
}

// A branch export of a folder in no Git repository is refused like the
// session's other exports, a .git file naming a repository that is gone
// still fails, and a bare repository, which has no work tree, still pushes.
func TestBranchExportOfAFolderOutsideGitIsRefusedButABrokenCheckoutFails(t *testing.T) {
	fixture := newPushFixture(t)
	bare := filepath.Join(fixture.directory, "bare.git")
	fixture.runGit(t, fixture.directory, "clone", "-q", "--bare", fixture.repository, bare)
	fixture.runGit(t, bare, "remote", "set-url", "origin", fixture.remote)
	fixture.repository = bare
	if output := fixture.push(t, "review/bare"); output.Status != 0 {
		t.Fatalf("bare repository: status %d: %s%s", output.Status, output.Stdout, output.Stderr)
	}
	fixture.runGit(t, fixture.remote, "rev-parse", "--verify", "refs/heads/review/bare")

	fixture.repository = t.TempDir()
	output := fixture.push(t, "review/plain")
	if output.Status != checkpoint.ExportRefusedExitCode || !strings.Contains(string(output.Stdout), "not in a Git repository") {
		t.Fatalf("status %d: %s%s", output.Status, output.Stdout, output.Stderr)
	}

	if err := os.WriteFile(filepath.Join(fixture.repository, ".git"), []byte("gitdir: "+filepath.Join(fixture.directory, "gone")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if output := fixture.push(t, "review/broken"); output.Status == 0 || output.Status == checkpoint.ExportRefusedExitCode {
		t.Fatalf("status %d, want a failure: %s", output.Status, output.Stdout)
	}
}

func TestBranchExportPreservesLocalAndExplicitSSHPushesWithoutAToken(t *testing.T) {
	fixture := newPushFixture(t)
	if err := os.Remove(filepath.Join(fixture.repository, ".git", "hooks", "pre-push")); err != nil {
		t.Fatal(err)
	}
	if output := fixture.push(t, "review/local"); output.Status != 0 {
		t.Fatalf("%s", output.Stderr)
	}

	// Exercise Git's SSH transport with a local receive-pack instead of a
	// server.
	ssh := filepath.Join(fixture.directory, "fixture ssh")
	quote := core.PosixQuote
	core.InstallFakeCommand(fixture.directory, "fixture ssh",
		fmt.Sprintf("#!/bin/sh\nexec %s receive-pack %s\n", quote(fixture.git), quote(fixture.remote)))
	configPath := filepath.Join(fixture.root, core.FencedWorkerSettingsFile)
	config, err := core.WorkerLaunchConfigRead(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config.TargetEnvironment["GIT_SSH_COMMAND"] = quote(ssh)
	config.TargetEnvironment["GIT_SSH_VARIANT"] = "ssh"
	if err := config.Write(configPath); err != nil {
		t.Fatal(err)
	}
	fixture.runGit(t, fixture.repository, "remote", "set-url", "origin", "ssh://fixture.invalid/session")
	if output := fixture.push(t, "review/ssh"); output.Status != 0 {
		t.Fatalf("%s", output.Stderr)
	}
	for _, branch := range []string{"review/local", "review/ssh"} {
		if !bytes.Equal(
			fixture.runGit(t, fixture.remote, "rev-parse", branch),
			fixture.runGit(t, fixture.repository, "rev-parse", "HEAD"),
		) {
			t.Fatalf("%s is not HEAD", branch)
		}
	}
	if _, err := os.Stat(filepath.Join(fixture.root, "github-token")); err == nil {
		t.Fatal("a token appeared")
	}
}

func TestWorkerGitUsesTheRequestedRepositoryDespiteAPollutedLauncher(t *testing.T) {
	root := t.TempDir()
	executor := core.NewBoundedProcessExecutor(15 * time.Second)
	git := func(args ...string) {
		command := core.NewCommandSpec("git", args)
		command.Cwd = &root
		command.ClearEnv = true
		command.Env = map[string]string{
			"PATH":                "/usr/bin:/bin",
			"HOME":                root,
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   "/dev/null",
		}
		output, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("git %v: %s", args, output.Stderr)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("before\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	git("add", "file")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "initial")
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("after\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	command := core.NewCommandSpec(workerExecutable, []string{"worker", "diff", "--repository", root, "--base", "HEAD", "--patch"})
	command.Env = map[string]string{
		"HOME":             filepath.Join(root, "wrong-home"),
		"SHELL":            "/bin/false",
		"PATH":             "/nonexistent-parent-path",
		"GIT_DIR":          "/nonexistent-parent-repository",
		"GIT_WORK_TREE":    "/nonexistent-parent-worktree",
		"CARGO_TARGET_DIR": "/parent/build",
		"RUSTFLAGS":        "parent flags",
	}
	output, err := executor.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%s", output.Stderr)
	}
	if !strings.Contains(string(output.Stdout), "-before\n+after") {
		t.Fatalf("expected repository diff: %s", output.Stdout)
	}
}

// stageWorkers links the built worker as root's `hel` and as this build's
// lifecycle control worker.
func stageWorkers(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workerExecutable, filepath.Join(root, "hel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workerExecutable, targets.ControlWorkerPath(root)); err != nil {
		t.Fatal(err)
	}
}

// runControlScript runs a lifecycle control script under executor.
func runControlScript(executor core.BoundedProcessExecutor, script targets.ControlScript) (core.CommandOutput, error) {
	command := core.NewCommandSpec("sh", []string{"-c", script.UnstagedScript()})
	return executor.Execute(&command)
}

func TestCheckpointWorkerRemainsVisibleAndStoppableAfterCleanReexec(t *testing.T) {
	root := t.TempDir()
	workerRoot := filepath.Join(root, "worker")
	relay, err := worker.DurableRelayOpen(workerRoot, stopTestSession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay.Shutdown() // drop(DurableRelay::open(..)): the checkpoint worker takes the root's lock.
	stageWorkers(t, workerRoot)
	config := filepath.Join(root, "launch.json")
	writeJSON(t, config, map[string]any{
		"run_mode": "checkpoint_only", "session_id": stopTestSession, "harness": "codex",
		"bridge_command": "/missing-harness", "bridge_args": []string{},
		"environment":        map[string]any{"CODEX_HOME": filepath.Join(root, "profile")},
		"target_environment": map[string]any{"MJ_INSTANCE": "qa-empty-recovery-1063"},
		"cwd":                root, "execution_policy": "configured_approvals",
	})
	command := core.NewCommandSpec(filepath.Join(workerRoot, "hel"), publishTestLaunch(t, workerRoot, config))
	command.Env = map[string]string{
		"SHELL":       "/missing-parent-shell",
		"MJ_INSTANCE": "wrong-launcher-instance",
	}
	running := executeInBackground(command, 15*time.Second)
	executor := core.NewBoundedProcessExecutor(8 * time.Second)
	observation := func() error {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(workerRoot, "control.sock")); err == nil {
				break
			}
			if !time.Now().Before(deadline) {
				return errors.New("checkpoint worker did not start")
			}
			time.Sleep(25 * time.Millisecond)
		}
		output, err := runControlScript(executor, targets.WorkerDaemonLivenessScript(workerRoot))
		if err != nil {
			return err
		}
		if output.Status != 0 || string(output.Stdout) != "alive\n" {
			return fmt.Errorf("re-executed worker lost its lifecycle identity: %d %q %s", output.Status, output.Stdout, output.Stderr)
		}
		if runtime.GOOS == "linux" {
			pid, err := os.ReadFile(filepath.Join(workerRoot, core.WorkerPIDFile))
			if err != nil {
				return err
			}
			environment, err := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/environ")
			if err != nil {
				return err
			}
			// Neither the fingerprint an older daemon saved in launch.json
			// nor the launcher's own selection may reach the worker: every
			// `mj` a harness runs would read it as a named instance.
			for _, entry := range bytes.Split(environment, []byte{0}) {
				if bytes.HasPrefix(entry, []byte("MJ_INSTANCE=")) {
					return errors.New("worker environment selects a Mjolnir instance")
				}
			}
		}
		return nil
	}()
	// Always stop/join before dropping the worker's files, even if
	// observation failed. The bounded owner also cleans up if the identity
	// check regresses.
	stopped, stopErr := runControlScript(executor, targets.StopWorkerDaemonScript(workerRoot))
	result := <-running
	if observation != nil {
		t.Fatal(observation)
	}
	if stopErr != nil || stopped.Status != 0 {
		t.Fatalf("stop: %v %v", stopErr, stopped)
	}
	if result.err != nil {
		t.Fatalf("lifecycle stop did not terminate the worker before its deadline: %v", result.err)
	}
}

// containerWorkerTokenAfterStart starts a container worker whose launcher
// environment carries the GitHub token the controller put in the
// container, as `podman exec` does, and returns the session's token once
// the worker has passed its GitHub setup.
func containerWorkerTokenAfterStart(t *testing.T, existing *string, noGithubCredentials bool) *string {
	t.Helper()
	root := t.TempDir()
	workerRoot := filepath.Join(root, "worker")
	if err := os.MkdirAll(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(workerRoot, "github-token")
	if existing != nil {
		if _, err := core.WriteGithubToken(tokenPath, []byte(*existing)); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(workerRoot, "launch.json")
	writeJSON(t, config, map[string]any{
		"session_id": stopTestSession, "harness": "codex",
		"seed_image_environment": true,
		"no_github_credentials":  noGithubCredentials,
		"bridge_command":         "/missing-harness", "bridge_args": []string{},
		"environment":        map[string]any{"CODEX_HOME": filepath.Join(root, "profile")},
		"target_environment": map[string]any{"MJ_INSTANCE": "github-credentials-1474", "GITHUB_TOKEN": "target-token"},
		"cwd":                root,
		"execution_policy":   "configured_approvals",
	})
	stageWorkers(t, workerRoot)
	command := core.NewCommandSpec(workerExecutable, publishTestLaunch(t, workerRoot, config))
	command.Env = map[string]string{"GH_TOKEN": "container-token"}
	running := executeInBackground(command, 15*time.Second)
	// The harness step comes after the GitHub setup.
	startup := filepath.Join(workerRoot, core.FencedWorkerStartupFile)
	reachedHarness := func() bool {
		steps, err := os.ReadFile(startup)
		return err == nil && strings.Contains(string(steps), "harness-resolve")
	}
	var result executed
	received := false
	deadline := time.Now().Add(10 * time.Second)
	for !finished(running, &result, &received) && time.Now().Before(deadline) && !reachedHarness() {
		time.Sleep(25 * time.Millisecond)
	}
	prepared := reachedHarness()
	_, _ = runControlScript(core.NewBoundedProcessExecutor(8*time.Second), targets.StopWorkerDaemonScript(workerRoot))
	if !received {
		result = <-running
	}
	if result.err == nil {
		for _, stream := range [][]byte{result.output.Stdout, result.output.Stderr} {
			if strings.Contains(string(stream), "container-token") {
				t.Fatal("the container token leaked into the worker's output")
			}
		}
	}
	if !prepared {
		t.Fatal("worker must reach its GitHub setup before checking credentials")
	}
	_, token, err := core.ReadGithubToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func tokenText(token *string) string {
	if token == nil {
		return "<none>"
	}
	return *token
}

// Hard-won: fedacb5: the first container turn ran without the synchronized GitHub token after re-exec.
func TestContainerWorkerHasTheContainerGithubTokenWhenItStarts(t *testing.T) {
	// The worker re-executes itself with a cleared environment before it
	// sets up the session, so the token has to be kept from the launcher.
	// Without it the first turn ran with no GitHub credentials until the
	// controller's periodic sync caught up (#1194).
	if token := containerWorkerTokenAfterStart(t, nil, false); tokenText(token) != "container-token" {
		t.Fatalf("token %s", tokenText(token))
	}
}

func TestContainerWorkerRestartKeepsANewerSyncedGithubToken(t *testing.T) {
	// The container's variable is fixed when the container is created. The
	// credential sync owns every later change, so a restart must not undo
	// it.
	synced := "synced-token"
	if token := containerWorkerTokenAfterStart(t, &synced, false); tokenText(token) != "synced-token" {
		t.Fatalf("token %s", tokenText(token))
	}
}

func TestCredentialFreeContainerWorkerNeverSeedsOrReusesAGithubToken(t *testing.T) {
	if token := containerWorkerTokenAfterStart(t, nil, true); token != nil {
		t.Fatalf("token %s", *token)
	}
	synced := "synced-token"
	if token := containerWorkerTokenAfterStart(t, &synced, true); token != nil {
		t.Fatalf("token %s", *token)
	}
}

// Hard-won: #1907: a container session's mise shims lost the tools pinned under the container's own HOME.
func TestHarnessReadsOneMiseConfigurationWhateverItsHomes(t *testing.T) {
	const pin = "[tools]\nnode = \"24\"\n"
	for _, test := range []struct {
		name string
		// files are created under the fixture directory, which holds the
		// login account's home `login`, the container's `container` and the
		// harness's staged config home `staged`.
		files      []string
		emptyLogin bool
		explicit   map[string]string
		profile    map[string]string
		bare       bool
		want       string
	}{
		{name: "container only", files: []string{"container/.config/mise/config.toml"}, want: "container/.config/mise"},
		{name: "empty login directory", files: []string{"container/.config/mise/config.toml"}, emptyLogin: true,
			want: "container/.config/mise"},
		// mise reads this layout, so the login account's pins must survive.
		{name: "login configuration in a folder",
			files: []string{"login/.config/mise/conf.d/node/mise.toml", "container/.config/mise/config.toml"},
			want:  "login/.config/mise"},
		{name: "no configuration yet", want: "login/.config/mise"},
		{name: "empty target value", explicit: map[string]string{"MISE_CONFIG_DIR": ""}, want: "login/.config/mise"},
		{name: "empty target uses container configuration", files: []string{"container/.config/mise/config.toml"},
			explicit: map[string]string{"MISE_CONFIG_DIR": ""}, want: "container/.config/mise"},
		{name: "profile clears target directory", explicit: map[string]string{"MISE_CONFIG_DIR": "/target"},
			profile: map[string]string{"MISE_CONFIG_DIR": ""}},
		{name: "both empty", explicit: map[string]string{"MISE_CONFIG_DIR": ""},
			profile: map[string]string{"MISE_CONFIG_DIR": ""}},
		{name: "profile directory with empty target", explicit: map[string]string{"MISE_CONFIG_DIR": ""},
			profile: map[string]string{"MISE_CONFIG_DIR": "/profile"}, want: "/profile"},
		{name: "empty profile value", profile: map[string]string{"MISE_CONFIG_DIR": ""}},
		{name: "login account wins", files: []string{"login/.config/mise/config.toml", "container/.config/mise/config.toml"},
			want: "login/.config/mise"},
		{name: "explicit directory", files: []string{"container/.config/mise/config.toml"},
			explicit: map[string]string{"MISE_CONFIG_DIR": "/explicit"}, want: "/explicit"},
		{name: "explicit file", files: []string{"container/.config/mise/config.toml"},
			explicit: map[string]string{"MISE_GLOBAL_CONFIG_FILE": "/explicit.toml"}},
		// mise expands a leading "~" and keeps the rest as it is spelled (#2263).
		{name: "login config home beside ~", files: []string{"shared/mise/config.toml", "container/.config/mise/config.toml"},
			explicit: map[string]string{"XDG_CONFIG_HOME": "~/../shared"}, want: "login/../shared/mise"},
		{name: "empty login config home under ~", files: []string{"container/.config/mise/config.toml"},
			explicit: map[string]string{"XDG_CONFIG_HOME": "~/cfg"}, want: "container/.config/mise"},
		{name: "launcher home of a bare target", files: []string{"container/.config/mise/config.toml"}, bare: true,
			want: "login/.config/mise"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, directory := range []string{"login", "container", "staged/opencode", "worker"} {
				if err := os.MkdirAll(filepath.Join(root, directory), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if test.emptyLogin {
				if err := os.MkdirAll(filepath.Join(root, "login/.config/mise"), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range test.files {
				path := filepath.Join(root, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(pin), 0o666); err != nil {
					t.Fatal(err)
				}
			}
			// The target settings stand in for the account's login shell.
			target := map[string]string{"MJ_INSTANCE": "mise-config-1907", "HOME": filepath.Join(root, "login")}
			for name, value := range test.explicit {
				target[name] = value
			}
			environment := map[string]string{"XDG_CONFIG_HOME": filepath.Join(root, "staged")}
			for name, value := range test.profile {
				environment[name] = value
			}
			workerRoot := filepath.Join(root, "worker")
			seen := filepath.Join(root, "seen")
			config := filepath.Join(root, "launch.json")
			writeJSON(t, config, map[string]any{
				"session_id": stopTestSession, "harness": "open-code",
				"seed_image_environment": !test.bare,
				"bridge_command":         "/bin/sh",
				"bridge_args":            []string{"-c", `printf '%s\n%s\n' "$XDG_CONFIG_HOME" "${MISE_CONFIG_DIR-unset}" >"$1"`, "sh", seen},
				// OpenCode is launched with XDG_CONFIG_HOME naming its staged
				// home's parent.
				"environment":        environment,
				"target_environment": target,
				"cwd":                root, "execution_policy": "configured_approvals",
				"harness_home": filepath.Join(root, "staged", "opencode"),
			})
			stageWorkers(t, workerRoot)
			command := core.NewCommandSpec(workerExecutable, publishTestLaunch(t, workerRoot, config))
			// A session's shell exports these, and the image's environment is
			// carried into the worker.
			command.Env = map[string]string{
				"HOME": filepath.Join(root, "container"), "XDG_CONFIG_HOME": "",
				"MISE_CONFIG_DIR": "", "MISE_GLOBAL_CONFIG_FILE": "",
			}
			// The bridge exits at once, so the worker reports it and exits.
			output, err := core.NewBoundedProcessExecutor(60 * time.Second).Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the harness never started: %v: %s", err, output.Stderr)
			}
			want := test.want
			if want != "" && !filepath.IsAbs(want) {
				want = root + "/" + want
			}
			if expected := filepath.Join(root, "staged") + "\n" + want + "\n"; string(got) != expected {
				t.Fatalf("harness environment %q, want %q", got, expected)
			}
		})
	}
}

// Hard-won: #2225: a staged XDG_DATA_HOME hid the account's mise tools from OpenCode and Muse sessions.
// Hard-won: #2254: a container session read the pins under the container's own HOME but not the tools installed there.
func TestHarnessKeepsTheAccountsMiseToolsUnlessTheCheckoutHasARecipe(t *testing.T) {
	const projectTools = "/var/lib/hel/mise"
	const sharedInstalls = "container/.local/share/mise/installs"
	empty, baked := "", "/opt/mise"
	for _, test := range []struct {
		name        string
		bare        bool
		recipe      bool
		clearConfig bool
		// image is the container image's MISE_DATA_DIR; nil leaves it unset.
		image    *string
		loginXDG string
		want     string
		// containerTools are mise's installed tools under the container's
		// own HOME, which it finds through sharedInstalls.
		containerTools bool
		// imageShared is the image's MISE_SHARED_INSTALL_DIRS.
		imageShared string
		wantShared  string
		// grok runs Grok, which has no staged XDG directories.
		grok bool
	}{
		{name: "bare target", bare: true, want: "login/.local/share/mise"},
		{name: "login data home", bare: true, loginXDG: "/data", want: "/data/mise"},
		// mise expands "~" itself, in either variable, so the path must
		// reach it uncleaned.
		{name: "login data home beside ~", bare: true, loginXDG: "~/../shared", want: "~/../shared/mise"},
		{name: "container without a recipe", want: "login/.local/share/mise"},
		{name: "container with a recipe", recipe: true, want: projectTools},
		{name: "profile clears configuration with a recipe", recipe: true, clearConfig: true, want: projectTools},
		{name: "empty value with a recipe", recipe: true, image: &empty, want: projectTools},
		{name: "image value", image: &baked, want: baked},
		{name: "image value with a recipe", recipe: true, image: &baked, want: baked},
		{name: "container tools", containerTools: true, want: "login/.local/share/mise", wantShared: sharedInstalls},
		{name: "container tools for Grok", containerTools: true, grok: true, wantShared: sharedInstalls},
		// mise would report the recipe's tools as present and never create
		// the shims this session has on PATH.
		{name: "container tools with a recipe", containerTools: true, recipe: true, want: projectTools},
		{name: "container tools with an image value", containerTools: true, image: &baked, want: baked},
		{name: "container tools with shared directories", containerTools: true, imageShared: "/shared",
			want: "login/.local/share/mise", wantShared: "/shared"},
		{name: "launcher home of a bare target", containerTools: true, bare: true, want: "login/.local/share/mise"},
		{name: "login data home in the container's", containerTools: true, loginXDG: "container/.local/share",
			want: "container/.local/share/mise"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			inRoot := func(path string) string {
				if strings.HasPrefix(path, "login/") || strings.HasPrefix(path, "container/") {
					return root + "/" + path
				}
				return path
			}
			home := filepath.Join(root, "staged", "opencode")
			checkout, bin := filepath.Join(root, "checkout"), filepath.Join(root, "bin")
			workerRoot := filepath.Join(root, "worker")
			for _, directory := range []string{filepath.Join(root, "login"), home, checkout, bin, workerRoot} {
				if err := os.MkdirAll(directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if test.containerTools {
				if err := os.MkdirAll(filepath.Join(inRoot(sharedInstalls), "jq", "1.7.1"), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			// This mise reports nothing missing, so no installation starts.
			if err := os.WriteFile(filepath.Join(bin, "mise"), []byte(`#!/bin/sh
printf '%s\n' "${MISE_CONFIG_DIR-unset}" >>"${1#--cd=}/mise-config-seen" || exit 1
echo '{}'
`), 0o777); err != nil {
				t.Fatal(err)
			}
			if test.recipe {
				if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nnode = \"24\"\n"), 0o666); err != nil {
					t.Fatal(err)
				}
			}
			// The target settings stand in for the account's login shell.
			target := map[string]string{
				"MJ_INSTANCE": "mise-data-2225", "HOME": filepath.Join(root, "login"), "PATH": bin + ":/usr/bin:/bin",
			}
			if test.loginXDG != "" {
				target["XDG_DATA_HOME"] = inRoot(test.loginXDG)
			}
			harness, stagedData := "open-code", filepath.Join(home, ".data")
			environment := map[string]any{"XDG_CONFIG_HOME": filepath.Join(root, "staged"), "XDG_DATA_HOME": stagedData}
			if test.recipe {
				target["MISE_CONFIG_DIR"] = ""
				if test.clearConfig {
					environment["MISE_CONFIG_DIR"] = ""
				}
			}
			if test.grok {
				harness, stagedData = "grok", ""
				environment = map[string]any{"GROK_HOME": home}
			}
			if !test.bare {
				roots, err := json.Marshal([]string{checkout})
				if err != nil {
					t.Fatal(err)
				}
				environment[core.SessionProjectToolsRoots] = string(roots)
			}
			seen := filepath.Join(root, "seen")
			config := filepath.Join(root, "launch.json")
			writeJSON(t, config, map[string]any{
				"session_id": stopTestSession, "harness": harness,
				"seed_image_environment": !test.bare,
				"bridge_command":         "/bin/sh",
				"bridge_args": []string{"-c",
					`printf '%s\n' "$XDG_DATA_HOME" "$MISE_DATA_DIR" "$MISE_SHARED_INSTALL_DIRS" "${MJ_CONTAINER_HOME-unset}" >"$1"`, "sh", seen},
				"environment":        environment,
				"target_environment": target,
				"cwd":                checkout, "execution_policy": "configured_approvals",
				"harness_home": home,
			})
			stageWorkers(t, workerRoot)
			// Unset what this test's own shell may export.
			arguments := []string{"-u", "MISE_CONFIG_DIR", "-u", "MISE_GLOBAL_CONFIG_FILE", "-u", "XDG_CONFIG_HOME",
				"-u", "XDG_DATA_HOME", "-u", "MISE_DATA_DIR", "MISE_SHARED_INSTALL_DIRS=" + test.imageShared,
				"HOME=" + filepath.Join(root, "container")}
			if test.image != nil {
				arguments = append(arguments, "MISE_DATA_DIR="+*test.image)
			}
			arguments = append(append(arguments, workerExecutable), publishTestLaunch(t, workerRoot, config)...)
			command := core.NewCommandSpec("/usr/bin/env", arguments)
			// The bridge exits at once, so the worker reports it and exits.
			output, err := core.NewBoundedProcessExecutor(60 * time.Second).Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the harness never started: %v: %s", err, output.Stderr)
			}
			if test.recipe {
				configs, err := os.ReadFile(filepath.Join(checkout, "mise-config-seen"))
				if err != nil {
					t.Fatal(err)
				}
				want := filepath.Join(root, "login", ".config", "mise")
				if test.clearConfig {
					want = ""
				}
				for _, value := range strings.Split(strings.TrimSuffix(string(configs), "\n"), "\n") {
					if value != want {
						t.Fatalf("project tools MISE_CONFIG_DIR %q, want %q", value, want)
					}
				}
			}
			// The container's HOME is the worker's own knowledge.
			expected := strings.Join([]string{stagedData, inRoot(test.want), inRoot(test.wantShared), "unset", ""}, "\n")
			if string(got) != expected {
				t.Fatalf("harness environment %q, want %q", got, expected)
			}
		})
	}
}

// #2321: the login shell's PATH replaced the image's, so tools an image put on PATH did not run.
func TestHarnessPathEndsWithTheEntriesOnlyTheImageDeclares(t *testing.T) {
	account, err := harnessinstall.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	login := account["PATH"]
	const explicit = "/usr/bin:/bin"
	for _, test := range []struct {
		name string
		bare bool
		// target and profile are explicit PATH settings.
		target, profile string
		recipe          bool
		// want is PATH after Mjolnir's own directories, without the image's.
		want      string
		wantImage bool
	}{
		{name: "container", want: login, wantImage: true},
		{name: "container with a recipe", recipe: true, want: login, wantImage: true},
		{name: "bare target", bare: true, want: login},
		{name: "target PATH", target: explicit, want: explicit},
		{name: "profile PATH", profile: explicit, want: explicit},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The worker names its own directories with symlinks resolved, and
			// macOS's temporary directory is below one.
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			checkout, workerRoot := filepath.Join(root, "checkout"), filepath.Join(root, "worker")
			imageShims, projectShims := filepath.Join(root, "image", "shims"), filepath.Join(root, "mise", "shims")
			for _, directory := range []string{filepath.Join(root, "login"), filepath.Join(root, "grok"), checkout, workerRoot, imageShims, projectShims} {
				if err := os.MkdirAll(directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			for path, script := range map[string]string{
				filepath.Join(imageShims, "mj-image-tool"): "#!/bin/sh\necho image\n",
				// This mise reports nothing missing, so no installation
				// starts. It stands where every recipe session looks first.
				filepath.Join(projectShims, "mise"): "#!/bin/sh\necho '{}'\n",
			} {
				if err := os.WriteFile(path, []byte(script), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if test.recipe {
				if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nnode = \"24\"\n"), 0o666); err != nil {
					t.Fatal(err)
				}
			}
			// A target setting, because the account's own MISE_DATA_DIR would
			// win over the image's.
			target := map[string]string{
				"MJ_INSTANCE": "image-path-2321", "HOME": filepath.Join(root, "login"), "MISE_DATA_DIR": filepath.Dir(projectShims),
			}
			if test.target != "" {
				target["PATH"] = test.target
			}
			environment := map[string]any{"GROK_HOME": filepath.Join(root, "grok")}
			if test.profile != "" {
				environment["PATH"] = test.profile
			}
			if !test.bare {
				roots, err := json.Marshal([]string{checkout})
				if err != nil {
					t.Fatal(err)
				}
				environment[core.SessionProjectToolsRoots] = string(roots)
			}
			seen := filepath.Join(root, "seen")
			config := filepath.Join(root, "launch.json")
			writeJSON(t, config, map[string]any{
				"session_id": stopTestSession, "harness": "grok",
				"seed_image_environment": !test.bare,
				"bridge_command":         "/bin/sh",
				"bridge_args":            []string{"-c", `{ printf '%s\n' "$PATH"; mj-image-tool; } >"$1" 2>/dev/null`, "sh", seen},
				"environment":            environment,
				"target_environment":     target,
				"cwd":                    checkout, "execution_policy": "configured_approvals",
				"harness_home": filepath.Join(root, "grok"),
			})
			stageWorkers(t, workerRoot)
			// The image repeats the login shell's entries and its own, and has
			// empty and relative ones.
			image := imageShims + ":" + login + "::.:" + imageShims + "/"
			command := core.NewCommandSpec("/usr/bin/env", append([]string{
				"HOME=" + filepath.Join(root, "container"), "PATH=" + image, workerExecutable,
			}, publishTestLaunch(t, workerRoot, config)...))
			// The bridge exits at once, so the worker reports it and exits.
			output, err := core.NewBoundedProcessExecutor(60 * time.Second).Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the harness never started: %v: %s", err, output.Stderr)
			}
			path, tool, _ := strings.Cut(string(got), "\n")
			want, wantTool := test.want, ""
			if test.wantImage {
				want, wantTool = want+":"+imageShims, "image\n"
			}
			own, ok := strings.CutSuffix(path, ":"+want)
			if !ok || tool != wantTool {
				t.Fatalf("PATH %q and tool output %q; want PATH to end with %q and output %q", path, tool, want, wantTool)
			}
			project := false
			for _, entry := range filepath.SplitList(own) {
				project = project || entry == projectShims
				if entry != projectShims && !core.IsWithin(entry, workerRoot) {
					t.Errorf("%q comes before the login shell's entries in %q", entry, path)
				}
			}
			if project != test.recipe {
				t.Errorf("the project's shims lead PATH: %t, want %t: %q", project, test.recipe, path)
			}
		})
	}
}
