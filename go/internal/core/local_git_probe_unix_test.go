//go:build unix

package core

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// When identity asks the remote for its default branch, it reaches the
// remote as a fetch in the checkout does: with an authorization header that
// only the checkout's configuration holds, as actions/checkout stores its
// token, and with the checkout's URL rewrite applied once. The repository is
// served only at the rewritten URL, and rewriting that URL again misses it.
func TestProjectIdentityAsksTheRemoteAsAFetchInTheCheckoutDoes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mirror"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, root, "init", "-q", "--bare", "-b", "main", filepath.Join("mirror", "app.git"))
	seed := initializedTestRepository(t)
	runTestGit(t, seed, "-c", "user.name=Project Test", "-c", "user.email=project@example.test", "commit", "-q", "--allow-empty", "-m", "base")
	runTestGit(t, seed, "push", "-q", filepath.Join(root, "mirror", "app.git"), "main", "main:refs/heads/release")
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
	const canonical = "git@github.com:acme/canonical.git"
	forked := [][]string{
		{"remote", "add", "upstream", canonical},
		{"config", "branch.main.remote", "upstream"},
	}
	for _, test := range []struct {
		name   string
		remote string
		setup  [][]string
		want   string
	}{
		{
			name:   "no cached HEAD",
			remote: "origin",
			setup:  append([][]string{{"remote", "set-head", "origin", "--delete"}}, forked...),
			want:   canonical,
		},
		{
			name:   "a refspec changed after the clone",
			remote: "origin",
			setup: append([][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/release:refs/remotes/origin/main"},
				{"remote", "add", "publish", "https://github.com/me/publish.git"},
				{"config", "branch.release.remote", "publish"},
			}, forked...),
			want: canonical,
		},
		{
			// Another branch names a remote that is not there, so the
			// default branch decides.
			name:   "a sole remote not named origin",
			remote: "source",
			setup: [][]string{
				{"remote", "set-head", "source", "--delete"},
				{"config", "branch.release.remote", "gone"},
				{"config", "branch.main.remote", "source"},
			},
			want: served,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkout")
			runTestGit(t, root, "-c", "http.extraHeader="+header, "clone", "-q", "-o", test.remote, served, path)
			runTestGit(t, path, "config", "http.extraHeader", header)
			runTestGit(t, path, "remote", "set-url", test.remote, server.URL+"/app.git")
			runTestGit(t, path, "config", "url."+server.URL+"/mirror/.insteadOf", server.URL+"/")
			for _, args := range test.setup {
				runTestGit(t, path, args...)
			}
			identity, err := IdentityFetchURL(path, ProcessExecutor{})
			if err != nil || identity == nil || *identity != test.want {
				t.Fatalf("identity = %v, %v, want %s", identity, err, test.want)
			}
		})
	}
}

// Asking a remote for its default branch from a process that has a terminal,
// as `mj import` does in a person's shell, cannot leave SSH waiting for an
// answer there, whether the SSH command is the checkout's core.sshCommand or
// an operator's GIT_SSH_COMMAND. Each stands for an OpenSSH that asks about
// an unknown host key on the terminal whatever its environment says, as
// OpenSSH before 8.4 does. In a process group of its own under the terminal,
// its read would stop it until someone answered; with no controlling
// terminal it cannot open one and fails at once.
func TestDefaultBranchProbeCannotWaitOnTheCallersTerminal(t *testing.T) {
	const helper = "MJ_TEST_DEFAULT_BRANCH_ON_TERMINAL"
	if checkout := os.Getenv(helper); checkout != "" {
		source := ResolvedGitSource{Network: NetworkGitSource{FetchURL: "ssh://git@terminal.invalid/app.git"}, Checkout: checkout, Remote: "origin"}
		_, err := source.DefaultBranch(ProcessExecutor{})
		fmt.Printf("probe finished: %v\n", err)
		return
	}
	root := t.TempDir()
	ssh := filepath.Join(root, "ssh")
	script := "#!/bin/sh\n" +
		"if (: </dev/tty) 2>/dev/null; then\n" +
		"  printf 'Are you sure you want to continue connecting (yes/no)? ' >/dev/tty\n" +
		"  read answer </dev/tty\n" +
		"fi\n" +
		"echo 'Host key verification failed.' >&2\n" +
		"exit 255\n"
	if err := os.WriteFile(ssh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		configure func(checkout string) []string
	}{
		{"the checkout's core.sshCommand", func(checkout string) []string {
			runTestGit(t, checkout, "config", "core.sshCommand", ssh)
			return nil
		}},
		{"an operator's GIT_SSH_COMMAND", func(string) []string { return []string{"GIT_SSH_COMMAND=" + ssh} }},
		{"an operator's GIT_SSH", func(string) []string { return []string{"GIT_SSH=" + ssh} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkout := initializedTestRepository(t)
			runTestGit(t, checkout, "remote", "add", "origin", "ssh://git@terminal.invalid/app.git")
			command := exec.Command(os.Args[0], "-test.run=^TestDefaultBranchProbeCannotWaitOnTheCallersTerminal$", "-test.count=1")
			command.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
				return strings.HasPrefix(entry, "GIT_SSH_COMMAND=") || strings.HasPrefix(entry, "SSH_ASKPASS")
			})
			command.Env = append(append(command.Env, helper+"="+checkout), test.configure(checkout)...)
			terminal, err := StartOnPTY(command, 80, 24)
			if err != nil {
				t.Fatal(err)
			}
			output := make(chan []byte, 1)
			go func() {
				data, _ := io.ReadAll(terminal)
				output <- data
			}()
			select {
			case data := <-output:
				if err := command.Wait(); err != nil {
					t.Fatalf("helper failed: %v\n%s", err, data)
				}
				if !bytes.Contains(data, []byte("probe finished:")) || !bytes.Contains(data, []byte("Host key verification failed.")) {
					t.Fatalf("the probe did not run the SSH command or did not fail on its own:\n%s", data)
				}
			// The probe fails in milliseconds when nothing can wait; 30
			// seconds leave room for a loaded machine.
			case <-time.After(30 * time.Second):
				_ = command.Process.Kill()
				_ = terminal.Close()
				_ = command.Wait()
				t.Fatal("the probe is waiting for an answer on the terminal")
			}
		})
	}
}

// Record the transport Git actually runs after clone initializes the mirror.
// Keep the executables outside staging so staging can be mounted noexec.
func TestUnattendedGitCloneSSHTransport(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, key := range []string{"GIT_SSH", "GIT_SSH_COMMAND", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_NOSYSTEM"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("SOURCE_REPO", filepath.Join(root, "source"))
	runTestGit(t, root, "init", "--bare", "source")
	for _, name := range []string{"ssh", "operator-ssh"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(`#!/bin/sh
echo "${0##*/} $*" > "$SSH_LOG"
exec git-upload-pack "$SOURCE_REPO"
`), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	system := filepath.Join(root, "system")
	relative := filepath.Join(root, "relative")
	runTestGit(t, root, "config", "--file", system, "core.sshCommand", "ssh -i configured")
	runTestGit(t, root, "config", "--file", relative, "include.path", "system")
	for _, tc := range []struct {
		name, key, value, want string
	}{
		{"default", "", "", NonInteractiveGitSSHCommand},
		{"missing", "GIT_CONFIG_SYSTEM", filepath.Join(root, "missing"), NonInteractiveGitSSHCommand},
		{"system", "GIT_CONFIG_SYSTEM", system, "ssh -i configured"},
		{"relative include", "GIT_CONFIG_SYSTEM", "relative", "ssh -i configured"},
		{"disabled", "GIT_CONFIG_NOSYSTEM", "1", NonInteractiveGitSSHCommand},
		{"global", "GIT_CONFIG_GLOBAL", system, "ssh -i configured"},
		{"ignored", "GIT_CONFIG", system, NonInteractiveGitSSHCommand},
		{"executable", "GIT_SSH", "operator-ssh", "operator-ssh"},
		{"command", "GIT_SSH_COMMAND", "ssh -i env", "ssh -i env"},
		{"command line", "-c", "core.sshCommand=ssh -i cli", "ssh -i cli"},
		{"count", "GIT_CONFIG_COUNT", "1", "ssh -i count"},
		{"parameters", "GIT_CONFIG_PARAMETERS", "'core.sshCommand=ssh -i params'", "ssh -i params"},
		{"destination", "includeIf", "gitdir:", "ssh -i configured"},
		{"remote", "includeIf", "hasconfig:remote.*.url:ssh://example.test/**", "ssh -i configured"},
		{"main", "includeIf", "onbranch:main", ""},
		{"trunk", "includeIf", "onbranch:trunk", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := t.TempDir()
			dest := filepath.Join(stage, "mirror.git")
			args := []string{"clone", "--mirror", "--", "ssh://example.test/project.git"}
			switch tc.key {
			case "-c":
				args = append([]string{"-c", tc.value}, args...)
			case "includeIf":
				global := filepath.Join(stage, "global")
				t.Setenv("GIT_CONFIG_GLOBAL", global)
				runTestGit(t, root, "config", "--global", "init.defaultBranch", "trunk")
				condition := tc.value
				if condition == "gitdir:" {
					physicalStage, err := Canonicalize(stage)
					if err != nil {
						t.Fatal(err)
					}
					condition += filepath.ToSlash(filepath.Join(physicalStage, filepath.Base(dest)))
				}
				runTestGit(t, root, "config", "--global", "includeIf."+condition+".path", system)
			case "":
			default:
				t.Setenv(tc.key, tc.value)
				if tc.key == "GIT_CONFIG_NOSYSTEM" {
					t.Setenv("GIT_CONFIG_SYSTEM", system)
				}
				if tc.key == "GIT_CONFIG_COUNT" {
					t.Setenv("GIT_CONFIG_KEY_0", "core.sshCommand")
					t.Setenv("GIT_CONFIG_VALUE_0", "ssh -i count")
				}
			}
			clone := func(plain bool) string {
				t.Helper()
				path := dest
				if plain {
					path = filepath.Join(stage, "plain.git")
				}
				command := NewCommandSpec("git", append(args, path))
				if !plain {
					if err := UnattendedGitClone(&command, ProcessExecutor{}, stage); err != nil {
						t.Fatal(err)
					}
				}
				log := path + ".log"
				t.Setenv("SSH_LOG", log)
				out, err := (ProcessExecutor{}).Execute(&command)
				if err != nil || out.Status != 0 {
					t.Fatalf("clone: %v (%d): %s", err, out.Status, out.Stderr)
				}
				data, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			want := tc.want
			if want == "" {
				// Git versions may consult HEAD at different points during clone.
				want = NonInteractiveGitSSHCommand
				if strings.HasPrefix(clone(true), "ssh -i configured ") {
					want = "ssh -i configured"
				}
			}
			if got := clone(false); !strings.HasPrefix(got, want+" ") {
				t.Fatalf("SSH invocation %q, want prefix %q", got, want)
			}
		})
	}
	t.Run("malformed system", func(t *testing.T) {
		path := filepath.Join(root, "malformed")
		if err := os.WriteFile(path, []byte("[broken\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_SYSTEM", path)
		stage := t.TempDir()
		command := NewCommandSpec("git", []string{"clone", "--mirror", "--", "ssh://example.test/project.git", filepath.Join(stage, "mirror.git")})
		if err := UnattendedGitClone(&command, ProcessExecutor{}, stage); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("want Git error naming malformed system file, got %v", err)
		}
	})
}
