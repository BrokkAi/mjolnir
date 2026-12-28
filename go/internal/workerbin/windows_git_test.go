package workerbin

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsGitRequestHelper(t *testing.T) {
	if request := os.Getenv("MJ_TEST_WINDOWS_GIT_REQUEST"); request != "" {
		os.Exit(runGit(request))
	}
}

func TestWindowsGitRequestRunsGitAndValidatesProjects(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "100%project")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		result, err := core.RunWithInput(exec.Command("git", args...), nil)
		if err != nil || !result.Status.Success() {
			t.Fatalf("git %v: %v %s", args, err, result.Stderr)
		}
	}
	git("-C", repo, "init", "-q")
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial", "-q")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(request core.WindowsGitRequest) core.ProcessOutput {
		t.Helper()
		encoded, err := core.EncodeWindowsGitRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(exe, "-test.run=^TestWindowsGitRequestHelper$")
		c.Env = append(os.Environ(), "MJ_TEST_WINDOWS_GIT_REQUEST="+encoded)
		result, err := core.RunWithInput(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	out := run(core.WindowsGitRequest{Args: []string{"-C", repo, "log", "-1", "--format=%H"}})
	if !out.Status.Success() || len(strings.TrimSpace(string(out.Stdout))) != 40 {
		t.Fatalf("status %v stdout %q stderr %q", out.Status, out.Stdout, out.Stderr)
	}
	out = run(core.WindowsGitRequest{Args: []string{"-C", repo, "rev-parse", "HEAD"}})
	if !out.Status.Success() || len(strings.TrimSpace(string(out.Stdout))) != 40 {
		t.Fatalf("head: %v %s", out.Status, out.Stderr)
	}
	out = run(core.WindowsGitRequest{Args: []string{"-C", repo, "symbolic-ref", "--quiet", "--short", "HEAD"}})
	if !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) == "" {
		t.Fatalf("branch: %v %s", out.Status, out.Stderr)
	}
	out = run(core.WindowsGitRequest{Args: []string{"config", "--get", "test.example"}, Env: map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "test.example", "GIT_CONFIG_VALUE_0": `value%"&`}})
	if !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != `value%"&` {
		t.Fatalf("status %v stdout %q stderr %q", out.Status, out.Stdout, out.Stderr)
	}
	t.Run("host SSH command read", func(t *testing.T) {
		legacy := base64.RawURLEncoding.EncodeToString([]byte(`{"args":["config","--get","test.example"]}`))
		read, err := core.DecodeWindowsGitRequest(legacy)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(repo, "test.config")
		git("config", "--file", file, "test.example", "configured")
		t.Setenv("GIT_CONFIG", file)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		if result := run(read); string(result.Stdout) != "configured\n" {
			t.Fatalf("legacy request: %+v", result)
		}
		read.EnvRemove = []string{"GIT_CONFIG"}
		if result := run(read); result.Status.ExitCode() != 1 {
			t.Fatalf("removed config: %+v", result)
		}
		read.SkipWhenEnvSet = "GIT_SSH_COMMAND"
		t.Setenv("GIT_SSH", "host")
		if result := run(read); !result.Status.Success() {
			t.Errorf("host executable: %+v", result)
		}
		t.Setenv("GIT_SSH_COMMAND", "host")
		if result := run(read); !result.Status.Success() {
			t.Fatalf("host override: %+v", result)
		}
		read.SkipWhenEnvSet = "MJ_TEST_SKIP_GIT"
		if result := run(read); result.Status.ExitCode() != 1 {
			t.Fatalf("unrelated SSH settings skipped the read: %+v", result)
		}
		t.Setenv(read.SkipWhenEnvSet, "1")
		if result := run(read); !result.Status.Success() {
			t.Fatalf("explicit skip variable: %+v", result)
		}
	})
	missing := filepath.Join(repo, "missing")
	out = run(core.WindowsGitRequest{ValidateProject: missing})
	if out.Status.ExitCode() != core.WindowsGitMissingDirectoryStatus || !strings.Contains(string(out.Stderr), core.WindowsGitMissingDirectorySentinel) {
		t.Fatalf("%s: %v %q", missing, out.Status, out.Stderr)
	}
	plain := t.TempDir()
	out = run(core.WindowsGitRequest{ValidateProject: plain})
	if out.Status.Success() || out.Status.ExitCode() == core.WindowsGitMissingDirectoryStatus || len(out.Stderr) == 0 || strings.Contains(string(out.Stderr), core.WindowsGitMissingDirectorySentinel) {
		t.Fatalf("%s: %v %q", plain, out.Status, out.Stderr)
	}
	probe := exec.Command("git", "-C", plain, "rev-parse", "--show-toplevel")
	probe.Env = append(os.Environ(), "LC_ALL=C")
	diagnostic, err := core.RunWithInput(probe, nil)
	if err != nil || !bytes.Equal(out.Stderr, diagnostic.Stderr) {
		t.Fatalf("Git diagnostic changed: got %q, want %q (%v)", out.Stderr, diagnostic.Stderr, err)
	}

	out = run(core.WindowsGitRequest{ValidateProject: repo})
	if !out.Status.Success() {
		t.Fatalf("%v %s", out.Status, out.Stderr)
	}
	// Git finds a repository with a HEAD, but no work tree, in a folder
	// whose .git is a bare repository, below it, and inside a Git directory.
	layout := filepath.Join(t.TempDir(), "layout")
	git("clone", "-q", "--bare", repo, filepath.Join(layout, ".git"))
	if err := os.Mkdir(filepath.Join(layout, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	ssh := core.SshTarget{Destination: "windows.test", Os: core.SshHostOsWindows}
	for _, path := range []string{layout, filepath.Join(layout, "sub"), filepath.Join(layout, ".git"), filepath.Join(repo, ".git")} {
		out = run(core.WindowsGitRequest{ValidateProject: path})
		refusal, ok := core.RefusalOf(core.ValidateBareProjectOutput(&ssh, path, core.CommandOutput{Status: out.Status.ExitCode(), Stderr: out.Stderr}))
		if !ok || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(refusal.Message(), "not a checkout") {
			t.Fatalf("%s: %v %q", path, out.Status, out.Stderr)
		}
	}

	spaced := filepath.Join(t.TempDir(), "space project")
	if err := os.Mkdir(spaced, 0700); err != nil {
		t.Fatal(err)
	}
	git("-C", spaced, "init", "-q")
	git("-C", spaced, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial", "-q")
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"symbolic-ref", "--quiet", "--short", "HEAD"}} {
		result := run(core.WindowsGitRequest{Args: append([]string{"-C", spaced}, args...)})
		if !result.Status.Success() || strings.TrimSpace(string(result.Stdout)) == "" {
			t.Fatalf("spaced path %v: %v %s", args, result.Status, result.Stderr)
		}
	}
}

func TestWindowsGitRunnerDispatchHelper(t *testing.T) {
	if request := os.Getenv("MJ_TEST_WINDOWS_GIT_DISPATCH"); request != "" {
		os.Args = []string{"hel", "worker", "--hel-run", "windows-git", "--request", request}
		os.Exit(Main())
	}
}

func TestWindowsGitRunnerPreservesGitStatusAndMarkers(t *testing.T) {
	encoded, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: []string{"config", "--get", "missing.fixture-key"}, Env: map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull}})
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWindowsGitRunnerDispatchHelper$")
	cmd.Env = append(os.Environ(), "MJ_TEST_WINDOWS_GIT_DISPATCH="+encoded)
	output, err := core.RunWithInput(cmd, nil)
	if err != nil || output.Status.ExitCode() != 1 || !strings.HasPrefix(string(output.Stderr), "hel-run-start\n") || !strings.HasSuffix(string(output.Stderr), "hel-run-exit: 1\n") {
		t.Fatalf("status %v, stderr %q, error %v", output.Status, output.Stderr, err)
	}
}
