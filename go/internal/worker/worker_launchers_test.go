package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TestMain lets the test binary stand in for the worker executable: a launcher
// is a hard link of it, and starts as the launcher its name says.
const fakeHarnessPidFile = "MJ_TEST_FAKE_HARNESS_PID_FILE"

func TestMain(m *testing.M) {
	// A fake managed node answers the install's health probes: node's own
	// version, and on Windows npm's and npx's scripts run by node. Anything
	// else fails rather than starting the whole suite again.
	if os.Getenv("MJ_TEST_FAKE_NODE") == "1" && strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") == "node" {
		switch {
		case len(os.Args) == 2 && os.Args[1] == "--version":
			fmt.Println("v" + core.NodeVersion)
			os.Exit(0)
		case len(os.Args) == 3 && os.Args[2] == "--version" &&
			(strings.HasSuffix(os.Args[1], "npm-cli.js") || strings.HasSuffix(os.Args[1], "npx-cli.js")):
			fmt.Println("10.0.0")
			os.Exit(0)
		}
		os.Exit(2)
	}
	if name, ok := LauncherName(os.Args[0]); ok {
		os.Exit(RunLauncher(name, os.Args[1:]))
	}
	// A preparation test's fake harness: it records the operating system's id
	// for itself, which a shell's $$ is not under Git on Windows, and stays
	// until it is killed.
	if path := os.Getenv(fakeHarnessPidFile); path != "" {
		if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
			os.Exit(1)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	// A worker that runs its own program again, as `worker stop`, must not run
	// these tests again instead.
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		os.Exit(3)
	}
	os.Exit(m.Run())
}

// launcherFixture is a session setup directory with its launchers, and a PATH
// that finds the real Git and OpenSSH after them.
type launcherFixture struct {
	t      *testing.T
	setup  string
	bin    string
	fakes  string
	system string // the PATH entries after the launcher directory
}

func newLauncherFixture(t *testing.T) *launcherFixture {
	t.Helper()
	f := &launcherFixture{t: t, setup: t.TempDir()}
	f.bin = filepath.Join(f.setup, "bin")
	f.fakes = filepath.Join(f.setup, "fakes")
	for _, directory := range []string{f.bin, f.fakes} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var system []string
	for _, program := range []string{"git", "ssh"} {
		if path, err := exec.LookPath(program); err == nil {
			system = append(system, filepath.Dir(path))
		} else if program == "git" {
			t.Skip("git is not installed")
		}
	}
	f.system = strings.Join(system, string(os.PathListSeparator))
	return f
}

// credentialFree writes the credential-free setup the worker writes: the
// launchers, and the generated Git configuration that blanks GitHub's
// settings and names the ssh launcher.
func (f *launcherFixture) credentialFree() {
	f.t.Helper()
	if err := installLaunchers(f.bin, launcherGh, launcherGit, launcherGitSSH); err != nil {
		f.t.Fatal(err)
	}
	if err := writeLauncherSettings(f.setup, ghLauncherSettingsFile, ghLauncherSettings{CredentialFree: true}); err != nil {
		f.t.Fatal(err)
	}
	entries := []gitConfigEntry{{key: "user.name", value: "Isolated Author"}}
	for _, host := range githubCredentialHosts {
		entries = append(entries,
			gitConfigEntry{key: "credential.https://" + host + ".helper"},
			gitConfigEntry{key: "http.https://" + host + ".extraheader"})
	}
	entries = append(entries, gitConfigEntry{key: "core.sshCommand", value: sshCommandFor(f.bin)})
	rendered, err := renderGitConfig(entries)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.setup, "gitconfig"), []byte(rendered), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// environment is a session's environment: the credential-free one the worker
// builds, with the launcher directory first on PATH.
func (f *launcherFixture) environment(path ...string) []string {
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "GIT_") || strings.HasPrefix(upper, "GH_") || strings.HasPrefix(upper, "GITHUB_") ||
			strings.HasPrefix(upper, "SSH_") || strings.HasPrefix(upper, "SLOPCOP_") ||
			upper == "PATH" || upper == "HOME" || upper == "USERPROFILE" || upper == "HOMEDRIVE" || upper == "HOMEPATH" ||
			upper == "XDG_CONFIG_HOME" || upper == "DISPLAY" || upper == "WAYLAND_DISPLAY" || upper == gitProbeEnv {
			continue
		}
		environment = append(environment, entry)
	}
	if len(path) == 0 {
		path = []string{f.bin, f.fakes, f.system}
	}
	return append(environment,
		"PATH="+strings.Join(path, string(os.PathListSeparator)),
		"HOME="+f.setup,
		"USERPROFILE="+f.setup,
		"GIT_CONFIG_GLOBAL="+filepath.Join(f.setup, "gitconfig"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GH_TOKEN=stale-token",
		"GITHUB_TOKEN=stale-token",
	)
}

// run starts the program as the session's agent would: by the name PATH
// resolves it under, from the launcher directory.
func (f *launcherFixture) run(environment []string, directory, program string, input string, args ...string) (stdout, stderr string, status int) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, launcherPath(f.bin, program), args...)
	command.Dir = directory
	command.Env = environment
	if input == "" {
		command.Stdin = nil
	} else {
		command.Stdin = strings.NewReader(input)
	}
	command.WaitDelay = 2 * time.Second
	var out, errors bytes.Buffer
	command.Stdout, command.Stderr = &out, &errors
	err := command.Run()
	if ctx.Err() == context.DeadlineExceeded {
		f.t.Fatalf("run %s timed out: stdout %q, stderr %q", program, out.String(), errors.String())
	}
	status = 0
	if exit, ok := err.(*exec.ExitError); ok {
		status = exit.ExitCode()
	} else if err != nil {
		f.t.Fatalf("run %s: %v", program, err)
	}
	return out.String(), errors.String(), status
}

func TestAuthenticatedGitLauncherResetsOnlyGithubHeaders(t *testing.T) {
	f := newLauncherFixture(t)
	if err := installLaunchers(f.bin, launcherGit); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(f.setup, "github-token")
	if err := writeLauncherSettings(f.setup, ghLauncherSettingsFile, ghLauncherSettings{TokenFile: token}); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(f.setup, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	testSupportGit(project, "init", "-q")
	const header = "http.https://github.com/org/repo.extraheader"
	const helper = "credential.https://github.com/org/repo.helper"
	const other = "http.https://example.org.extraheader"
	testSupportGit(project, "config", header, "Authorization: stale")
	testSupportGit(project, "config", helper, "repo-helper")
	testSupportGit(project, "config", other, "X-Test: retained")
	env := append(f.environment(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=Session Author")
	check := func(want string, args ...string) {
		t.Helper()
		out, stderr, status := f.run(env, f.setup, launcherGit, "", append([]string{"-C", project}, args...)...)
		if status != 0 || strings.TrimSpace(out) != want {
			t.Fatalf("git %v = %q, want %q (status %d, %s)", args, out, want, status, stderr)
		}
	}
	check("Authorization: stale", "config", "--get", header)
	runtimeRelayWriteFile(t, token, []byte("token\n"))
	check("", "config", "--get", header)
	check("Authorization: explicit", "-c", header+"=Authorization: explicit", "config", "--get", header)
	check("repo-helper", "config", "--get", helper)
	check("X-Test: retained", "config", "--get", other)
	check("Session Author", "config", "--get", "user.name")
}

// Hard-won: a4c6fe269: URL-specific repository auth outranked a host-level
// reset; the Windows launcher is the same rules in Go (#1994: a Windows worker
// had scripts that neither PowerShell nor cmd.exe ran).
func TestCredentialFreeGitLauncherStopsRepositoryCredentialHelpers(t *testing.T) {
	f := newLauncherFixture(t)
	f.credentialFree()
	project := filepath.Join(f.setup, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	helper := func(user, secret string) string {
		return "!f() { echo username=" + user + "; echo password=" + secret + "; }; f"
	}
	testSupportGit(project, "init", "-q")
	for key, value := range map[string]string{
		"credential.helper":                             helper("repo-user", "unscoped-secret"),
		"credential.https://github.com.helper":          helper("repo-user", "repo-secret"),
		"credential.https://github.com/org/repo.helper": helper("repo-user", "scoped-secret"),
		"http.https://github.com/org/repo.extraheader":  "Authorization: scoped-secret",
	} {
		testSupportGit(project, "config", key, value)
	}
	input := "protocol=https\nhost=github.com\npath=org/repo\n\n"

	// The control: Git without the launcher reaches the repository's helper.
	plain := exec.Command("git", "-C", project, "credential", "fill")
	plain.Env = f.environment(f.system)
	plain.Stdin = strings.NewReader(input)
	if output, err := plain.Output(); err != nil || !strings.Contains(string(output), "password=") {
		t.Fatalf("plain git recovered no credential, so this test proves nothing: %q %v", output, err)
	}

	environment := f.environment()
	stdout, stderr, status := f.run(environment, project, launcherGit, input, "credential", "fill")
	if status == 0 || strings.Contains(stdout, "secret") {
		t.Fatalf("the launcher's git recovered a repository credential: status %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	// The global options choose the repository the settings are read from.
	stdout, _, status = f.run(environment, f.setup, launcherGit, input, "-C", project, "credential", "fill")
	if status == 0 || strings.Contains(stdout, "secret") {
		t.Fatalf("git -C recovered a repository credential: status %d, stdout %q", status, stdout)
	}
	stdout, _, status = f.run(environment, f.setup, launcherGit, input, "--git-dir", filepath.Join(project, ".git"), "credential", "fill")
	if status == 0 || strings.Contains(stdout, "secret") {
		t.Fatalf("git --git-dir recovered a repository credential: status %d, stdout %q", status, stdout)
	}
	header, stderr, status := f.run(environment, project, launcherGit, "", "config", "--get-urlmatch", "http.extraheader", "https://github.com/org/repo")
	if status != 0 || strings.TrimSpace(header) != "" {
		t.Fatalf("extraheader = %q (status %d, %s)", header, status, stderr)
	}
	// What is not a credential is untouched.
	author, _, status := f.run(environment, project, launcherGit, "", "config", "user.name")
	if status != 0 || strings.TrimSpace(author) != "Isolated Author" {
		t.Fatalf("user.name = %q (status %d)", author, status)
	}
	if status := func() int { _, _, s := f.run(environment, project, launcherGit, "", "status", "--short"); return s }(); status != 0 {
		t.Fatalf("git status failed: %d", status)
	}
}

// Hard-won: ac7ada0c: a fake git that ran the credential-free wrapper again
// forked without end and exhausted host memory.
func TestGitLauncherStopsWhenTheGitOnPathRunsItAgain(t *testing.T) {
	f := newLauncherFixture(t)
	f.credentialFree()
	// Only the launcher itself, and a second link of it, are on PATH.
	other := filepath.Join(f.setup, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installLaunchers(other, launcherGit); err != nil {
		t.Fatal(err)
	}
	_, stderr, status := f.run(f.environment(f.bin, other), f.setup, launcherGit, "", "--version")
	if status != 127 || !strings.Contains(stderr, "not installed") {
		t.Fatalf("with no real git on PATH: status %d, stderr %q", status, stderr)
	}
	// A Git that is a different program but runs the launcher again meets the probe marker.
	probing := append(f.environment(), gitProbeEnv+"=1")
	_, stderr, status = f.run(probing, f.setup, launcherGit, "", "--version")
	if status != 2 || !strings.Contains(stderr, "runs the session git wrapper again") {
		t.Fatalf("under the probe marker: status %d, stderr %q", status, stderr)
	}
}

func TestGhInvokesGitThroughSessionLauncher(t *testing.T) {
	check := func(t *testing.T, program bool) {
		f := newLauncherFixture(t)
		project := t.TempDir()
		fakes := t.TempDir()
		testSupportGit(project, "init", "-q")
		const header = "http.https://github.com/org/repo.extraheader"
		testSupportGit(project, "config", header, "Authorization: stale")

		args := []string{"git", "config", "--get", header}
		if runtime.GOOS == "windows" {
			// InstallFakeCommand starts Git for Windows' bin/sh.exe, which
			// prepends its own Git to PATH. cmd uses gh's inherited PATH.
			cmd, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
			runtimeRelayMust(t, err)
			runtimeRelayMust(t, os.WriteFile(launcherPath(fakes, launcherGh), cmd, 0o755))
			args = append([]string{"/d", "/c"}, args...)
		} else {
			core.InstallFakeCommand(fakes, "gh", `#!/bin/sh
exec "$@"
`)
		}

		path := fakes + string(os.PathListSeparator) + os.Getenv("PATH")
		token := filepath.Join(f.setup, "github-token")
		runtimeRelayWriteFile(t, token, []byte("token\n"))
		if program {
			runtimeRelayMust(t, installLaunchers(f.bin, launcherGh, launcherGit))
			runtimeRelayMust(t, writeLauncherSettings(f.setup, ghLauncherSettingsFile, ghLauncherSettings{TokenFile: token}))
		} else {
			env := map[string]string{"PATH": path, "HOME": f.setup}
			runtimeRelayMust(t, ConfigureGithubCLI(f.setup, env, &f.setup, nil, false))
		}
		out, stderr, status := f.run(f.environment(f.bin, path), project, launcherGh, "", args...)
		if status != 0 || (out != "\n" && out != "\r\n") {
			t.Fatalf("git invoked by gh returned header %q (status %d, %s)", out, status, stderr)
		}
	}
	t.Run("program", func(t *testing.T) { check(t, true) })
	if !sessionLaunchersArePrograms {
		t.Run("shell", func(t *testing.T) { check(t, false) })
	}
}

func TestGhLauncherReadsEachLiveTokenAndClearsStaleEnvironment(t *testing.T) {
	f := newLauncherFixture(t)
	if err := installLaunchers(f.bin, launcherGh); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(f.fakes, "gh", "#!/bin/sh\nprintf '%s|%s|%s\\n' \"${GH_TOKEN-unset}\" \"${GITHUB_TOKEN-unset}\" \"${GH_CONFIG_DIR-unset}\"\n")
	token := filepath.Join(f.setup, "github-token")
	if err := writeLauncherSettings(f.setup, ghLauncherSettingsFile, ghLauncherSettings{TokenFile: token}); err != nil {
		t.Fatal(err)
	}
	invoke := func(mode string) string {
		t.Helper()
		stdout, stderr, status := f.run(append(f.environment(), core.BranchPushGithubCredentialEnv+"="+mode), f.setup, launcherGh, "", "auth", "status")
		if status != 0 {
			return fmt.Sprintf("exit %d: %s", status, strings.TrimSpace(stderr+stdout))
		}
		return strings.TrimSpace(stdout)
	}
	for _, step := range []struct{ token, want string }{
		{"first-token", "first-token|unset|unset"},
		{"rotated-token", "rotated-token|unset|unset"},
		{"", "unset|unset|unset"},
	} {
		if step.token == "" {
			if err := os.Remove(token); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(token, []byte(step.token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := invoke(""); got != step.want {
			t.Fatalf("with token %q: got %q, want %q", step.token, got, step.want)
		}
	}
	if err := os.WriteFile(token, []byte("old-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A push with no credential runs no gh, as a credential-free session's
	// launcher does (TestCredentialFreeGhRunsNoGh).
	refused := "exit 1: " + ghWithoutCredentialsRefusal
	for mode, want := range map[string]string{"token": "stale-token|unset|unset", "target-login": "unset|unset|unset", "none": refused, "unknown": "old-token|unset|unset"} {
		if got := invoke(mode); got != want {
			t.Errorf("%s: got %q, want %q", mode, got, want)
		}
	}
	if err := writeLauncherSettings(f.setup, ghLauncherSettingsFile, ghLauncherSettings{CredentialFree: true}); err != nil {
		t.Fatal(err)
	}
	if got := invoke("token"); got != refused {
		t.Fatalf("credential-free given a push token: got %q, want %q", got, refused)
	}
}

func TestSlopcopLauncherExportsEachLiveLoginAndTheConfigHome(t *testing.T) {
	f := newLauncherFixture(t)
	if err := installLaunchers(f.bin, launcherSlopcop); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(f.fakes, "slopcop", "#!/bin/sh\nprintf '%s|%s|%s\\n' \"${SLOPCOP_TOKEN-unset}\" \"${SLOPCOP_SERVICE-unset}\" \"${XDG_CONFIG_HOME-unset}\"\n")
	login := filepath.Join(f.setup, "login")
	person := filepath.Join(f.setup, "person")
	settings := slopcopLauncherSettings{Login: login, RestoreConfigHome: true, PersonConfigHome: &person}
	if err := writeLauncherSettings(f.setup, slopcopLauncherSettingsFile, settings); err != nil {
		t.Fatal(err)
	}
	environment := append(f.environment(), "XDG_CONFIG_HOME=/harness/home", "SLOPCOP_TOKEN=stale")
	invoke := func() string {
		stdout, stderr, status := f.run(environment, f.setup, launcherSlopcop, "")
		if status != 0 {
			t.Fatalf("slopcop failed (%d): %s", status, stderr)
		}
		return strings.TrimSpace(stdout)
	}
	for _, step := range []struct{ login, want string }{
		{"token-one\nservice-one\n", "token-one|service-one|" + person},
		{"token-two\n", "token-two|unset|" + person},
	} {
		if err := os.WriteFile(login, []byte(step.login), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := invoke(); got != step.want {
			t.Fatalf("with login %q: got %q, want %q", step.login, got, step.want)
		}
	}
	// No login file: the session's own environment applies, and a person with
	// no configuration home of their own gives slopcop none.
	if err := os.Remove(login); err != nil {
		t.Fatal(err)
	}
	if err := writeLauncherSettings(f.setup, slopcopLauncherSettingsFile, slopcopLauncherSettings{Login: login, RestoreConfigHome: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := invoke(), "stale|unset|unset"; got != want {
		t.Fatalf("without a login: got %q, want %q", got, want)
	}
}

func TestGitSSHLauncherDisablesKeysOnlyForGitHub(t *testing.T) {
	f := newLauncherFixture(t)
	f.credentialFree()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not installed")
	}
	config := filepath.Join(f.setup, "ssh_config")
	text := "Host github-work\n    HostName github.com\n    PubkeyAuthentication yes\n    BatchMode yes\n    ControlMaster auto\n    ControlPath /existing-authenticated-socket\nHost internal-work\n    HostName internal.example.invalid\n    PubkeyAuthentication yes\n    BatchMode yes\n"
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []struct {
		name   string
		pubkey string
	}{{"github-work", "false"}, {"internal-work", "true"}} {
		stdout, stderr, status := f.run(f.environment(), f.setup, launcherGitSSH, "", "-G", "-F", config, alias.name)
		if status != 0 {
			t.Fatalf("git-ssh -G failed (%d): %s", status, stderr)
		}
		var setting string
		for _, line := range strings.Split(stdout, "\n") {
			if strings.HasPrefix(line, "pubkeyauthentication ") {
				setting = strings.TrimSpace(line)
			}
		}
		if setting == "" || (setting != "pubkeyauthentication "+alias.pubkey && setting != "pubkeyauthentication "+map[string]string{"true": "yes", "false": "no"}[alias.pubkey]) {
			t.Fatalf("%s: %q", alias.name, setting)
		}
		if alias.name == "github-work" && strings.Contains(stdout, "/existing-authenticated-socket") {
			t.Fatal("github-work kept the authenticated control socket")
		}
	}
}

// Hard-won: #1994: the real gh prints the host's login from the operating
// system's keyring even with an empty configuration directory, so a
// credential-free session's gh must not run gh at all: no test of the
// arguments finds every command that reaches the keyring (#3235).
func TestCredentialFreeGhRunsNoGh(t *testing.T) {
	directory := t.TempDir()
	worker := filepath.Join(directory, "worker")
	fakes := filepath.Join(directory, "fakes")
	for _, path := range []string{worker, fakes} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(directory, "ran")
	core.InstallFakeCommand(fakes, "gh", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+core.PosixQuote(filepath.ToSlash(ran))+"\n")
	environment := map[string]string{"PATH": fakes + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": directory}
	if err := ConfigureGithubCLI(worker, environment, &directory, nil, true); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"auth", "token"},
		{"auth", "git-credential", "get"},
		// gh stores a login in the keyring before it writes its configuration.
		{"auth", "login", "--with-token"},
		{"auth", "login", "--web"},
		{"auth", "refresh", "-h", "github.com"},
		// gh finds its command after skipping flags and their values.
		{"auth", "-h", "github.com", "token"},
		{"-h", "github.com", "auth", "token"},
		{"auth", "status"},
		{"release", "download", "-R", "cli/cli"},
		{"--version"},
	} {
		for _, extra := range [][]string{nil, {"GH_HOST=github.com"}} {
			command := exec.Command(launcherPath(filepath.Join(worker, "bin"), launcherGh), args...)
			command.Env = append(runtimeRelayEnvironList(environment), extra...)
			output := runtimeRelayRun(t, command, nil)
			if status, stderr := output.Status.ExitCode(), string(output.Stderr); status != 1 || stderr != ghWithoutCredentialsRefusal+"\n" {
				t.Errorf("%v gh %q: status %d, stderr %q", extra, args, status, stderr)
			}
		}
	}
	if got, err := os.ReadFile(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the real gh ran %q (%v)", got, err)
	}
}

// Hard-won: 50963cae: Git runs the session's gh as its credential helper, from
// its own shell; the helper path must work on every platform (a Windows path
// with backslashes broke in that shell).
func TestGitCredentialHelperRunsTheGhLauncherWithTheLiveToken(t *testing.T) {
	directory := t.TempDir()
	worker := filepath.Join(directory, "worker")
	fakes := filepath.Join(directory, "fakes")
	for _, path := range []string{worker, fakes} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core.InstallFakeCommand(fakes, "gh", `#!/bin/sh
if [ "${1-}" = auth ] && [ "${2-}" = git-credential ]; then
    cat >/dev/null
    if [ "${3-}" = get ]; then
        printf 'username=x-access-token\npassword=%s\n' "${GH_TOKEN-unset}"
    fi
fi
`)
	environment := map[string]string{"PATH": fakes + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": directory}
	if err := ConfigureGithubCLI(worker, environment, &directory, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := core.WriteGithubToken(filepath.Join(worker, "github-token"), []byte("synchronized-test-token")); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("git", "credential", "fill")
	command.Env = runtimeRelayEnvironList(environment)
	command.Dir = directory
	output := runtimeRelayRun(t, command, []byte("protocol=https\nhost=github.com\n\n"))
	filled := string(output.Stdout)
	if !output.Status.Success() || !strings.Contains(filled, "username=x-access-token\n") || !strings.Contains(filled, "password=synchronized-test-token\n") {
		t.Fatalf("status %v, stdout %q, stderr %q", output.Status, filled, output.Stderr)
	}
}
