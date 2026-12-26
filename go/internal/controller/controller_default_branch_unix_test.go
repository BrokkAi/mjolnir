//go:build unix

package controller

import (
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A new session's preflight and a raw checkout's move preview ask a local
// checkout's remote for its default branch as a fetch in the checkout does:
// with an authorization header that only the checkout's configuration holds,
// and with the checkout's URL rewrite applied once. The repository is served
// only at the rewritten URL, and rewriting that URL again misses it.
func TestCheckoutDefaultBranchAsksTheRemoteAsAFetchInTheCheckoutDoes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mirror"), 0o755); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "mirror", "app.git")
	store.TestGit(root, []string{"init", "-q", "--bare", "-b", "release", bare})
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const header = "Authorization: Bearer checkout-token"
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer checkout-token" {
			http.Error(w, "missing authorization", http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	served := server.URL + "/mirror/app.git"

	checkout := CommittedRepository(t)
	store.TestGit(checkout, []string{"push", "-q", bare, "master", "master:refs/heads/release"})
	store.TestGit(checkout, []string{"remote", "add", "origin", server.URL + "/app.git"})
	store.TestGit(checkout, []string{"config", "http.extraHeader", header})
	store.TestGit(checkout, []string{"config", "url." + server.URL + "/mirror/.insteadOf", server.URL + "/"})
	store.TestGit(checkout, []string{"fetch", "-q", "origin"})
	store.TestGit(checkout, []string{"branch", "-q", "--set-upstream-to", "origin/master"})

	t.Run("new session preflight", func(t *testing.T) {
		controller := remoteController()
		controller.Config.Bundles["project"] = store.LocalBundle(checkout)
		result, err := controller.PreflightNewSession("project", "podman", nil, core.ProcessExecutor{})
		requireNoError(t, err)
		if len(result.RemoteRepositories) != 1 {
			t.Fatalf("remote repositories = %v", result.RemoteRepositories)
		}
		if repository := result.RemoteRepositories[0]; repository.FetchURL != served || repository.DefaultBranch != "release" {
			t.Fatalf("repository = %+v, want %s on release", repository, served)
		}
	})
	t.Run("raw conversion preview", func(t *testing.T) {
		session := RawSessionOn("local-bare", checkout)
		conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
		requireNoError(t, err)
		preview, err := rawConversionPreview(&session, &conversion, core.ProcessExecutor{})
		requireNoError(t, err)
		if preview.FetchURL != served || preview.DefaultBranch != "release" {
			t.Fatalf("preview = %s on %q, want %s on release", preview.FetchURL, preview.DefaultBranch, served)
		}
	})
}

// A checkout whose SSH remote needs its own core.sshCommand, such as a
// second account's identity file, is reached with that command as given, as
// a fetch in the checkout reaches it (#3103); so is one from the user's own
// configuration. No one is present to answer SSH, so whichever command runs
// gets an environment in which an SSH question fails instead of waiting. An
// operator's GIT_SSH_COMMAND still replaces the configured command, as it
// does for Git, and with nothing configured Mjolnir's batch-mode default
// still applies. The question is asked of the configuration the Git that
// reaches the remote reads, which GIT_CONFIG does not change.
func TestCheckoutDefaultBranchUsesTheConfiguredSSHCommandUnattended(t *testing.T) {
	// t.Setenv restores each variable afterwards; the test, its fixture
	// fetch included, runs with it unset.
	for _, name := range []string{"GIT_SSH_COMMAND", "SSH_ASKPASS_REQUIRE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	bare := filepath.Join(root, "app.git")
	store.TestGit(root, []string{"init", "-q", "--bare", "-b", "release", bare})
	// A fake OpenSSH: Git passes it OpenSSH options because it is named
	// ssh. It records its arguments and how it would be asked a question,
	// then serves the bare repository as the far side of a connection would.
	fakeSSH := func(name string) (string, string) {
		directory := filepath.Join(root, name)
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(directory, "log")
		script := fmt.Sprintf("#!/bin/sh\n"+
			"printf 'askpass=%%s/%%s %%s\\n' \"$SSH_ASKPASS_REQUIRE\" \"$SSH_ASKPASS\" \"$*\" > '%s'\n"+
			"exec git-upload-pack '%s'\n", log, bare)
		if err := os.WriteFile(filepath.Join(directory, "ssh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return directory, log
	}
	checkoutSSH, checkoutLog := fakeSSH("checkout")
	globalSSH, globalLog := fakeSSH("global")
	operatorSSH, operatorLog := fakeSSH("operator")
	defaultSSH, defaultLog := fakeSSH("default")

	checkout := CommittedRepository(t)
	store.TestGit(checkout, []string{"push", "-q", bare, "master", "master:refs/heads/release"})
	store.TestGit(checkout, []string{"remote", "add", "origin", "ssh://git@checkout-ssh.invalid/app.git"})
	store.TestGit(checkout, []string{"config", "core.sshCommand", filepath.Join(checkoutSSH, "ssh") + " -i checkout-key"})
	store.TestGit(checkout, []string{"fetch", "-q", "origin"})
	store.TestGit(checkout, []string{"branch", "-q", "--set-upstream-to", "origin/master"})
	for _, log := range []string{checkoutLog, globalLog, operatorLog, defaultLog} {
		_ = os.Remove(log)
	}

	// requireReachedWith checks that a preflight reached the remote with the
	// SSH command that writes log alone, and returns what it recorded.
	requireReachedWith := func(t *testing.T, log string) string {
		t.Helper()
		controller := remoteController()
		controller.Config.Bundles["project"] = store.LocalBundle(checkout)
		result, err := controller.PreflightNewSession("project", "podman", nil, core.ProcessExecutor{})
		requireNoError(t, err)
		if len(result.RemoteRepositories) != 1 || result.RemoteRepositories[0].DefaultBranch != "release" {
			t.Fatalf("remote repositories = %+v, want one on release", result.RemoteRepositories)
		}
		var recorded string
		for _, other := range []string{checkoutLog, globalLog, operatorLog, defaultLog} {
			data, err := os.ReadFile(other)
			switch {
			case other == log && err != nil:
				t.Fatalf("the expected SSH command did not run: %v", err)
			case other == log:
				recorded = strings.TrimSuffix(string(data), "\n")
			case err == nil:
				t.Fatalf("another SSH command ran: %s", data)
			}
			_ = os.Remove(other)
		}
		return recorded
	}
	const unattended = "askpass=force/false "

	t.Run("the checkout's command, as given", func(t *testing.T) {
		got := requireReachedWith(t, checkoutLog)
		if want := unattended + "-i checkout-key -o SendEnv=GIT_PROTOCOL git@checkout-ssh.invalid "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})
	t.Run("an operator's GIT_SSH_COMMAND replaces it", func(t *testing.T) {
		t.Setenv("GIT_SSH_COMMAND", filepath.Join(operatorSSH, "ssh")+" -i operator-key")
		got := requireReachedWith(t, operatorLog)
		if want := unattended + "-i operator-key -o SendEnv=GIT_PROTOCOL "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})
	t.Run("GIT_CONFIG naming another file does not hide it", func(t *testing.T) {
		// `git config` reads only the file GIT_CONFIG names; the Git that
		// reaches the remote does not read it at all.
		other := filepath.Join(root, "git-config-file")
		if err := os.WriteFile(other, []byte("[user]\n\tname = Someone Else\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG", other)
		got := requireReachedWith(t, checkoutLog)
		if want := unattended + "-i checkout-key "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})
	t.Run("an operator's SSH_ASKPASS_REQUIRE is kept", func(t *testing.T) {
		t.Setenv("SSH_ASKPASS_REQUIRE", "never")
		t.Setenv("SSH_ASKPASS", "operator-askpass")
		got := requireReachedWith(t, checkoutLog)
		if want := "askpass=never/operator-askpass -i checkout-key "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})

	store.TestGit(checkout, []string{"config", "--unset", "core.sshCommand"})
	t.Run("the user's global command", func(t *testing.T) {
		global := filepath.Join(root, "gitconfig")
		if err := os.WriteFile(global, []byte("[core]\n\tsshCommand = "+filepath.Join(globalSSH, "ssh")+" -i global-key\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		got := requireReachedWith(t, globalLog)
		if want := unattended + "-i global-key -o SendEnv=GIT_PROTOCOL "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})
	t.Run("Mjolnir's default when none is configured", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		// A core.sshCommand in this machine's system configuration would
		// apply too; Git before 2.32 reads only GIT_CONFIG_NOSYSTEM.
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		t.Setenv("PATH", defaultSSH+string(os.PathListSeparator)+os.Getenv("PATH"))
		got := requireReachedWith(t, defaultLog)
		if want := unattended + "-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15 -o SendEnv=GIT_PROTOCOL "; !strings.HasPrefix(got, want) {
			t.Fatalf("SSH ran as %q, want %q...", got, want)
		}
	})
}
