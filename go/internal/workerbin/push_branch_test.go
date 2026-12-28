package workerbin

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// A branch push runs Git with the session's Git setup, not with the
// credentials of the account or of the process that starts it: the
// session's own token when it has GitHub credentials, and none at all when it
// has not, on Windows as on Unix (#2639). The pre-push hook asks Git for
// github.com credentials the way the push itself would. When the daemon
// names the credential, Git uses that one and never the session's stored
// token, which a failed removal or replacement leaves behind (#3156): the
// token on standard input, the target's own `gh` login (none when the target
// has no `gh`), or none. A credential-free session ignores it. The push's
// hooks keep the session's other launchers: its `slopcop` reads the staged
// login.
func TestBranchPushUsesTheSessionGitSetup(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const hostHelper = "!f() { echo username=host-user; echo password=host-secret; }; f"
	for _, test := range []struct {
		name           string
		credentialFree bool
		credential     string
		input          string
		// password is the password Git finds for github.com, empty for none.
		password string
		// noGh leaves the target without a `gh` of its own.
		noGh bool
		fail bool
	}{
		{name: "failing hook", credential: "token", input: "resolved-token", fail: true},
		{name: "with GitHub credentials", password: "session-token"},
		{name: "with the resolved token", credential: "token", input: "resolved-token", password: "resolved-token"},
		{name: "with a resolved token at the size limit", credential: "token", input: strings.Repeat("t", core.MaxGithubTokenBytes), password: strings.Repeat("t", core.MaxGithubTokenBytes)},
		{name: "with the target's login", credential: "target-login", password: "unset"},
		{name: "with the target's login and no gh", credential: "target-login", noGh: true},
		{name: "with no resolved credential", credential: "none"},
		{name: "without GitHub credentials", credentialFree: true},
		{name: "without GitHub credentials given a token", credentialFree: true, credential: "token", input: "resolved-token"},
	} {
		credentialFree := test.credentialFree
		t.Run(test.name, func(t *testing.T) {
			directory := core.ShortTempDir(t)
			root := filepath.Join(directory, "worker root")
			home := filepath.Join(directory, "home")
			fakes := filepath.Join(directory, "fakes")
			repository := filepath.Join(directory, "repository")
			remote := filepath.Join(directory, "remote.git")
			for _, path := range []string{root, home, fakes, repository} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			runGit := func(directory string, args ...string) string {
				t.Helper()
				command := exec.Command(git, args...)
				command.Dir = directory
				command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"))
				output, err := core.RunWithInput(command, nil)
				if err != nil || !output.Status.Success() {
					t.Fatalf("git %q: %v %s", args, err, output.Stderr)
				}
				return strings.TrimSpace(string(output.Stdout))
			}
			if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n\tname = Session User\n\temail = session@example.invalid\n[commit]\n\tgpgsign = false\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(repository, "init", "-q")
			runGit(directory, "init", "-q", "--bare", remote)
			runGit(repository, "commit", "-q", "--allow-empty", "-m", "initial")
			runGit(repository, "remote", "add", "origin", remote)
			runGit(repository, "config", "user.email", "local@example.invalid")
			hook := `#!/bin/sh
printf 'protocol=https\nhost=github.com\n\n' | git credential fill > .git/filled 2>&1
git config user.email > .git/email
printf '%s' "${GH_CONFIG_DIR-}" > .git/gh-config-environment
slopcop > .git/slopcop 2>&1
gh auth status > .git/gh &
echo $! > .git/gh-pid
wait $!
exit 0
`
			if test.fail {
				hook = "#!/bin/sh\nprintf 'GH_TOKEN=%s\\n' \"$GH_TOKEN\" >&2\nexit 1\n"
			} else if credentialFree || test.credential == "none" {
				// The session's gh runs no gh. One run without it gets the
				// session's configuration directory, which keeps no setting.
				hook = strings.Replace(hook, "gh auth status > .git/gh &", "gh auth status > .git/gh 2> .git/gh-refusal &", 1)
				hook = strings.Replace(hook, "exit 0\n", "echo $? > .git/gh-status\n", 1)
				if credentialFree {
					hook += core.PosixQuote(filepath.ToSlash(filepath.Join(fakes, "gh"))) + " config set editor vi > .git/direct-config\necho $? > .git/direct\n"
				}
				hook += "exit 0\n"
			}
			if err := os.WriteFile(filepath.Join(repository, ".git", "hooks", "pre-push"), []byte(hook), 0o700); err != nil {
				t.Fatal(err)
			}
			core.InstallFakeCommand(fakes, "slopcop", `#!/bin/sh
printf 'token=%s\n' "${SLOPCOP_TOKEN-unset}"
`)
			systemPath := os.Getenv("PATH")
			if test.noGh {
				systemPath = pathWithoutGh(t, directory, systemPath)
			} else {
				core.InstallFakeCommand(fakes, "gh", `#!/bin/sh
if [ "${2-}" != git-credential ]; then
    login=none
    if [ -n "${GH_CONFIG_DIR-}" ] && [ -f "$GH_CONFIG_DIR/hosts.yml" ]; then login=stored; fi
    if [ "${1-} ${2-}" = "config set" ]; then
        if printf '%s: %s\n' "$3" "$4" 2>/dev/null > "$GH_CONFIG_DIR/config.yml"; then wrote=yes; else wrote=no; fi
        printf '%s|%s\n' "$GH_CONFIG_DIR" "$wrote"
        exit 3
    fi
    printf '%s|%s|%s|%s|%s|%s\n' "$*" "${GH_TOKEN-unset}" "${GITHUB_TOKEN-unset}" "${GH_CONFIG_DIR-}" "$login" "$$"
    exit 0
fi
[ "${1-}" = auth ] && [ "${2-}" = git-credential ] || exit 1
cat >/dev/null
if [ "${3-}" = get ]; then
    printf 'username=x-access-token\npassword=%s\n' "${GH_TOKEN-unset}"
fi
`)
			}

			path := fakes + string(os.PathListSeparator) + systemPath
			// The session inherited a setting that outranks the repository's.
			inherited := map[string]string{"HOME": home, "PATH": path, "GIT_CONFIG_PARAMETERS": "'user.email'='inherited@example.invalid'"}
			if err := worker.ConfigureGitSetupGeneration(root, inherited, &home, nil, credentialFree); err != nil {
				t.Fatal(err)
			}
			setupName, err := os.ReadFile(filepath.Join(root, "current-git-setup"))
			if err != nil {
				t.Fatal(err)
			}
			login := filepath.Join(directory, "slopcop-login")
			if err := os.WriteFile(login, []byte("slopcop-staged-token\nslopcop-service\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := worker.ConfigureSlopcopCLI(filepath.Join(root, string(setupName)), login, false, nil); err != nil {
				t.Fatal(err)
			}
			// A credential-free session ignores a token that appears later.
			if _, err := core.WriteGithubToken(filepath.Join(root, "github-token"), []byte("session-token")); err != nil {
				t.Fatal(err)
			}
			// Git applies GIT_CONFIG_PARAMETERS after the session's
			// configuration file, so its reset would drop the session's helper.
			// Windows spells a variable in any case.
			parameters := "GIT_CONFIG_PARAMETERS"
			if runtime.GOOS == "windows" {
				parameters = "Git_Config_Parameters"
			}
			hostCredentials := map[string]string{
				"GH_TOKEN":           "host-secret",
				"GITHUB_TOKEN":       "host-secret",
				"GIT_CONFIG_COUNT":   "1",
				"GIT_CONFIG_KEY_0":   "credential.helper",
				"GIT_CONFIG_VALUE_0": hostHelper,
				parameters:           "'credential.helper'='' 'credential.helper'='" + hostHelper + "'",
			}
			target := map[string]string{"HOME": home, "PATH": path}
			for name, value := range hostCredentials {
				target[name] = value
			}
			var config core.WorkerLaunchConfig
			settings, err := json.Marshal(map[string]any{
				"session_id": "push-branch", "harness": "codex",
				"bridge_command": "unused-harness", "bridge_args": []string{}, "environment": map[string]any{},
				"target_environment": target, "cwd": repository,
				"execution_policy": "configured_approvals", "no_github_credentials": credentialFree,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(settings, &config); err != nil {
				t.Fatal(err)
			}
			if err := config.Write(filepath.Join(root, core.FencedWorkerSettingsFile)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "windows" {
				// A Windows session's launchers run the worker in its root.
				if err := os.Link(self, filepath.Join(root, "hel.exe")); err != nil {
					t.Fatal(err)
				}
			}

			arguments := []string{"worker", "push-branch", "--root", root, "--repository", repository, "--branch", "review/topic", "--session-git-environment"}
			if test.credential != "" {
				arguments = append(arguments, "--github-credential", test.credential)
			}
			command := exec.Command(self, arguments...)
			command.Env = os.Environ()
			for name, value := range hostCredentials {
				command.Env = append(command.Env, name+"="+value)
			}
			command.Env = append(command.Env, "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"))
			output, err := core.RunWithInput(command, []byte(test.input))
			if test.fail {
				if err != nil || output.Status.Success() || strings.Contains(string(output.Stderr), test.input) || !strings.Contains(string(output.Stderr), "[redacted]") {
					t.Fatalf("failed push did not redact token (%v): %s", err, output.Stderr)
				}
				return
			}
			if err != nil || !output.Status.Success() {
				t.Fatalf("push: %v\nstdout: %s\nstderr: %s", err, output.Stdout, output.Stderr)
			}
			var pushed checkpoint.PushedBranch
			if err := json.Unmarshal(output.Stdout, &pushed); err != nil || pushed.Branch != "review/topic" {
				t.Fatalf("pushed %+v (%v): %s", pushed, err, output.Stdout)
			}
			if got, want := runGit(remote, "rev-parse", "refs/heads/review/topic"), runGit(repository, "rev-parse", "HEAD"); got != want {
				t.Fatalf("the remote branch is %s, want HEAD %s", got, want)
			}
			filled, err := os.ReadFile(filepath.Join(repository, ".git", "filled"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(filled), "host-secret") {
				t.Fatalf("Git used the host's credentials:\n%s", filled)
			}
			if test.password == "" {
				if strings.Contains(string(filled), "password=") {
					t.Fatalf("Git found credentials where it should find none:\n%s", filled)
				}
			} else if !strings.Contains(string(filled), "password="+test.password+"\n") {
				t.Fatalf("Git did not use the password %q:\n%s", test.password, filled)
			}
			if hooked, err := os.ReadFile(filepath.Join(repository, ".git", "slopcop")); err != nil || !strings.Contains(string(hooked), "token=slopcop-staged-token\n") {
				t.Fatalf("the hook's slopcop printed %q (%v), want the staged login", hooked, err)
			}
			if !test.noGh {
				got, err := os.ReadFile(filepath.Join(repository, ".git", "gh"))
				fields := strings.Split(strings.TrimSpace(string(got)), "|")
				if len(fields) == 6 {
					// The script launchers replace themselves with gh, so a
					// signal sent to the PID the caller started reaches gh.
					if runtime.GOOS != "windows" {
						if started, err := os.ReadFile(filepath.Join(repository, ".git", "gh-pid")); err != nil || strings.TrimSpace(string(started)) != fields[5] {
							t.Errorf("the hook started gh as PID %q (%v), but gh ran as PID %s", started, err, fields[5])
						}
					}
					fields = fields[:5]
				}
				if credentialFree || test.credential == "none" {
					// GH_CONFIG_DIR of gh run without the launcher (#3216).
					if credentialFree {
						direct, err := os.ReadFile(filepath.Join(repository, ".git", "direct-config"))
						directConfig, wrote, _ := strings.Cut(strings.TrimSpace(string(direct)), "|")
						directConfig = filepath.Clean(directConfig)
						if status, err := os.ReadFile(filepath.Join(repository, ".git", "direct")); err != nil || string(status) != "3\n" {
							t.Errorf("the hook's gh run without the launcher exited %q (%v), want gh's status 3", status, err)
						}
						if runtime.GOOS == "windows" {
							// The programs' setup has a directory for it.
							if want := filepath.Join(root, string(setupName), "gh-without-credentials"); err != nil || directConfig != want {
								t.Errorf("gh run without the launcher had configuration %q (%v), want %s", direct, err, want)
							}
						} else {
							// A script launcher's setup names a directory in the
							// kernel's descriptor directory, which holds no file and
							// takes none, even from root.
							want := "/dev/fd/mj-gh-without-credentials"
							if runtime.GOOS == "linux" {
								want = "/proc/self/fd/mj-gh-without-credentials"
							}
							if err != nil || directConfig != want || wrote != "no" {
								t.Errorf("gh run without the launcher had configuration %q (%v), want %s, unwritable", direct, err, want)
							}
							for _, name := range []string{"hosts.yml", "config.yml"} {
								if _, err := os.ReadFile(filepath.Join(want, name)); !errors.Is(err, fs.ErrNotExist) {
									t.Errorf("reading %s in %s: %v, want it not to exist", name, want, err)
								}
							}
							if err := os.MkdirAll(want, 0o755); err == nil {
								t.Errorf("created %s", want)
							}
							if ambient, err := os.ReadFile(filepath.Join(repository, ".git", "gh-config-environment")); err != nil || string(ambient) != want {
								t.Errorf("the session's GH_CONFIG_DIR is %q (%v), want %s", ambient, err, want)
							}
						}
					}
					refusal, refusalErr := os.ReadFile(filepath.Join(repository, ".git", "gh-refusal"))
					status, statusErr := os.ReadFile(filepath.Join(repository, ".git", "gh-status"))
					if err != nil || len(got) != 0 || refusalErr != nil || !strings.Contains(string(refusal), "this session has no GitHub credentials") || statusErr != nil || string(status) != "1\n" {
						t.Errorf("the hook's gh printed %q (%v), said %q (%v) and exited %q (%v), want a refusal with status 1", got, err, refusal, refusalErr, status, statusErr)
					}
				} else if want := "auth status|" + test.password + "|unset||none"; err != nil || strings.Join(fields, "|") != want {
					t.Errorf("hook gh got %q (%v), want %.100q", got, err, want)
				}
			}
			if credentialFree {
				return
			}
			if email, err := os.ReadFile(filepath.Join(repository, ".git", "email")); err != nil || string(email) != "inherited@example.invalid\n" {
				t.Fatalf("the push saw user.email %q (%v), want the inherited one", email, err)
			}
		})
	}
}

// pathWithoutGh is path with no `gh` on it: a directory holding one is
// replaced by links to everything else in it (on Windows, where `gh` has a
// directory of its own, it is left out).
func pathWithoutGh(t *testing.T, directory, path string) string {
	t.Helper()
	var entries []string
	for index, entry := range filepath.SplitList(path) {
		if _, err := exec.LookPath(filepath.Join(entry, "gh")); err != nil {
			entries = append(entries, entry)
			continue
		}
		if runtime.GOOS == "windows" {
			continue
		}
		links := filepath.Join(directory, "without-gh", strconv.Itoa(index))
		if err := os.MkdirAll(links, 0o700); err != nil {
			t.Fatal(err)
		}
		names, err := os.ReadDir(entry)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if name.Name() != "gh" {
				if err := os.Symlink(filepath.Join(entry, name.Name()), filepath.Join(links, name.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}
		entries = append(entries, links)
	}
	return strings.Join(entries, string(os.PathListSeparator))
}
