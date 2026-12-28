package worker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// Inherited GIT_CONFIG_PARAMETERS keep the meaning Git gives them when the
// session's Git setup moves them into its configuration file, and a value Git
// refuses leaves nothing behind. Real Git reads both forms and the outputs
// are compared.
func TestInheritedGitConfigParametersKeepTheirMeaningInTheSessionFile(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	empty := filepath.Join(directory, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(directory, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	list := func(environment map[string]string) (string, bool) {
		t.Helper()
		command := exec.Command(git, "config", "--list")
		command.Dir = outside
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
				command.Env = append(command.Env, entry)
			}
		}
		command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+directory)
		for name, value := range environment {
			command.Env = append(command.Env, name+"="+value)
		}
		output, err := core.RunWithInput(command, nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(output.Stdout), output.Status.Success()
	}
	session := func(environment map[string]string) (string, map[string]string) {
		t.Helper()
		taken := map[string]string{}
		for name, value := range environment {
			taken[name] = value
		}
		rendered, err := renderGitConfig(takeEnvironmentGitConfig(taken))
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(directory, "gitconfig")
		if err := os.WriteFile(file, []byte(rendered), 0o600); err != nil {
			t.Fatal(err)
		}
		listed, ok := list(map[string]string{"GIT_CONFIG_GLOBAL": file})
		if !ok {
			t.Fatalf("Git refused the session file for %q:\n%s", environment, rendered)
		}
		return listed, taken
	}

	for _, parameters := range []string{
		// The form Git wrote before 2.31.
		`'user.name=Alice' 'core.autocrlf=false'`,
		// Escapes outside the quotes; the three valueless forms beside an
		// empty value, which a boolean reads as false and a helper as a reset.
		`'user.name'='Al'\''ice' 'x.y'='a'\!'b' 'core.bare' 'x.z'= 'x.w=' 'x.v'=''`,
		// `=` and spaces in a subsection.
		`'url.https://a=b c.insteadOf'='v=w'`,
		// Git's separators, a multi-line value, a mixed-case subsection, and
		// characters the file must escape.
		"'a.b'='multi\nline'\t'Sec.Sub.Key'='v'\r'c.d'='\\x\"y' ",
		`'credential.helper'='' 'credential.helper'='!f() { echo password=x; }; f'`,
	} {
		environment := map[string]string{
			"GIT_CONFIG_GLOBAL":     empty,
			"GIT_CONFIG_PARAMETERS": parameters,
			"GIT_CONFIG_COUNT":      "1",
			"GIT_CONFIG_KEY_0":      "user.name",
			"GIT_CONFIG_VALUE_0":    "Counted",
		}
		want, ok := list(environment)
		if !ok {
			t.Fatalf("Git refused %q", parameters)
		}
		got, left := session(environment)
		if got != want {
			t.Errorf("parameters %q\nsession file lists:\n%s\nGit lists:\n%s", parameters, got, want)
		}
		if _, found := core.LookupEnvironment(left, "GIT_CONFIG_PARAMETERS"); found {
			t.Errorf("parameters %q stayed in the environment", parameters)
		}
	}

	for _, parameters := range []string{
		`'a.b`, `a.b=c`, ` 'a.b=c'`, `'a.b'x`, `'a.b'='c'x`, `'a.b'=c`, `'=c'`,
		`'a.b=c''d.e=f'`, "'a.b=c'\v'd.e=f'", `'a.b'= 'c.d`,
	} {
		environment := map[string]string{"GIT_CONFIG_GLOBAL": empty, "GIT_CONFIG_PARAMETERS": parameters}
		if listed, ok := list(environment); ok {
			t.Fatalf("Git accepted %q:\n%s", parameters, listed)
		}
		got, left := session(environment)
		if got != "" || len(left) != 1 {
			t.Errorf("parameters %q left %q in the file and %v in the environment", parameters, got, left)
		}
	}

	// Git trimmed the key of the old form until about 2.51, and refuses it since.
	got, _ := session(map[string]string{"GIT_CONFIG_PARAMETERS": `' a.b =c'`})
	if got != "a.b=c\n" {
		t.Errorf("session file lists %q", got)
	}

	// A file cannot hold a carriage return in a value, which Git takes from
	// the environment: only that setting is lost.
	got, _ = session(map[string]string{"GIT_CONFIG_PARAMETERS": "'a.b'='x\ry' 'c.d'='e'"})
	if got != "c.d=e\n" {
		t.Errorf("session file lists %q", got)
	}
	if runtime.GOOS == "windows" {
		environment := map[string]string{"Git_Config_Parameters": "'user.name'='Example'"}
		entries := takeEnvironmentGitConfig(environment)
		if len(entries) != 1 || entries[0].key != "user.name" || entries[0].value != "Example" || len(environment) != 0 {
			t.Fatalf("entries %+v, environment %v", entries, environment)
		}
	}
}

// A session with GitHub credentials keeps the account's Git configuration
// variables out of its harness: the supervisor merges the account's login
// environment again when it starts the harness, and Git would apply them
// after the session's configuration files. The harness gets the session's
// own GIT_CONFIG_PARAMETERS instead.
func TestHarnessLaunchWithGithubCredentialsLeavesOutTheAccountsGitConfigVariables(t *testing.T) {
	parameters := "GIT_CONFIG_PARAMETERS"
	if runtime.GOOS == "windows" {
		parameters = "Git_Config_Parameters"
	}
	previous := loginEnvironmentResolve
	loginEnvironmentResolve = func(ctx context.Context) (harnessinstall.LoginEnvironmentEnvironment, error) {
		environment, err := previous(ctx)
		if err != nil {
			return nil, err
		}
		environment[parameters] = "'credential.helper'='' 'credential.helper'='host-helper'"
		environment["GIT_CONFIG_COUNT"] = "1"
		environment["GIT_CONFIG_KEY_0"] = "credential.helper"
		environment["GIT_CONFIG_VALUE_0"] = "host-helper"
		return environment, nil
	}
	t.Cleanup(func() { loginEnvironmentResolve = previous })
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, configured := range []bool{true, false} {
		root := t.TempDir()
		home := t.TempDir()
		environment := map[string]string{"HOME": home, "PATH": os.Getenv("PATH")}
		want := ""
		if configured {
			if err := ConfigureGithubCLI(root, environment, &home, nil, false); err != nil {
				t.Fatal(err)
			}
			want = sessionGitConfigParameters(root)
		}
		// Without Git setup, as when only the harness is installed, the
		// launch has no GIT_CONFIG_PARAMETERS of its own and the account's
		// stays out.
		config := &core.WorkerLaunchConfig{Environment: environment, BridgeCommand: git, Cwd: root}
		launch, err := PrepareHarnessLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals, AcpSupervisorSpecFrom(config))
		if err != nil {
			t.Fatal(err)
		}
		launch.Release()
		if _, found := core.LookupEnvironment(launch.environment, "GIT_CONFIG_COUNT"); found {
			t.Errorf("configured %v: the harness environment kept GIT_CONFIG_COUNT", configured)
		}
		if got, _ := core.LookupEnvironment(launch.environment, "GIT_CONFIG_PARAMETERS"); got != want {
			t.Errorf("configured %v: the harness environment has GIT_CONFIG_PARAMETERS %q, want %q", configured, got, want)
		}
	}
}

func TestCredentialFreeGitIdentityScope(t *testing.T) {
	root, repo := t.TempDir(), t.TempDir()
	testSupportGit(repo, "init", "-q")
	testSupportGit(repo, "config", "user.email", "repo@example.org")
	testSupportGit(repo, "config", "user.name", "Repository")
	included := filepath.Join(root, "included")
	runtimeRelayWriteFile(t, included, []byte("[user]\nemail = included@example.org\n[credential]\nhelper = unsafe\n"))
	global := filepath.Join(root, "global")
	runtimeRelayWriteFile(t, global, []byte("[user]\nname = Global\n"))
	hook := filepath.Join(root, "login")
	runtimeRelayWriteFile(t, hook, []byte("export GIT_CONFIG_PARAMETERS=\"'credential.helper=unsafe'\"\n"))
	env := map[string]string{
		"HOME": root, "PATH": os.Getenv("PATH"), "BASH_ENV": hook,
		"GIT_CONFIG_GLOBAL": global, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "user.email", "GIT_CONFIG_VALUE_0": "count@example.org",
		"GIT_CONFIG_PARAMETERS": "'include.path=included'",
	}
	runtimeRelayMust(t, ConfigureGithubCLI(root, env, &root, nil, true))
	spec := AcpSupervisorSpecFrom(&core.WorkerLaunchConfig{Environment: env, NoGithubCredentials: true})
	launch := supervisorEnvironment(&spec, nil)
	check := func(command *exec.Cmd, want string) {
		t.Helper()
		command.Dir = repo
		command.Env = runtimeRelayEnvironList(launch)
		out := runtimeRelayRun(t, command, nil)
		if !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != want {
			t.Errorf("%v: got %q, want %q, stderr %q", command.Args, out.Stdout, want, out.Stderr)
		}
	}
	git := launcherPath(filepath.Join(root, "bin"), launcherGit)
	check(exec.Command(git, "config", "--show-scope", "--get-all", "user.email"), "local\trepo@example.org\ncommand\tcount@example.org\ncommand\tincluded@example.org")
	check(exec.Command(git, "config", "user.name"), "Repository")
	check(exec.Command(git, "-c", "user.email=explicit@example.org", "config", "user.email"), "explicit@example.org")
	if runtime.GOOS != "windows" {
		check(exec.Command("bash", "-c", "git config user.email && ! git config credential.helper"), "included@example.org")
	}
}

func TestSessionGitProbeUsesSessionPath(t *testing.T) {
	root := t.TempDir()
	git, err := exec.LookPath("git")
	runtimeRelayMust(t, err)
	runtimeRelayWriteFile(t, filepath.Join(root, ".gitconfig"), []byte("[user]\nname = Session Author\n"))
	override := filepath.Join(root, "missing")
	env := map[string]string{
		"HOME": root, "PATH": os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG": override,
	}
	t.Setenv("PATH", t.TempDir())
	runtimeRelayMust(t, ConfigureGithubCLI(root, env, &root, nil, true))
	if env["GIT_CONFIG"] != override {
		t.Fatal("setup removed the session's git config override")
	}
	delete(env, "GIT_CONFIG")
	command := childCommand(git, []string{"config", "--get", "user.name"}, env)
	command.Dir = root
	out := runtimeRelayRun(t, command, nil)
	if !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != "Session Author" {
		t.Fatalf("expected the global identity, got %q, stderr %q", out.Stdout, out.Stderr)
	}
}

func TestSessionGitProbeInvalidGlobalConfig(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "broken.gitconfig")
	runtimeRelayWriteFile(t, config, []byte("[unterminated\n"))
	for _, credentialFree := range []bool{false, true} {
		env := map[string]string{
			"HOME": root, "PATH": os.Getenv("PATH"), "LC_ALL": "C",
			"GIT_CONFIG_GLOBAL": config, "GIT_CONFIG_NOSYSTEM": "1",
		}
		err := ConfigureGithubCLI(t.TempDir(), env, &root, nil, credentialFree)
		if credentialFree {
			if err == nil || !strings.Contains(err.Error(), "broken.gitconfig") || !strings.Contains(err.Error(), "line 1") {
				t.Errorf("expected Git to identify the invalid file and line, got %v", err)
			}
		} else if err != nil {
			t.Errorf("authenticated setup with an invalid global config: %v", err)
		}
	}
}

func TestSessionGitProbeWithoutGit(t *testing.T) {
	for _, credentialFree := range []bool{false, true} {
		root := t.TempDir()
		env := map[string]string{
			"HOME": root, "PATH": t.TempDir(),
			"GIT_CONFIG_PARAMETERS": "'user.name=Author'",
		}
		err := ConfigureGithubCLI(root, env, &root, nil, credentialFree)
		if credentialFree {
			if !errors.Is(err, exec.ErrNotFound) {
				t.Fatalf("credential-free setup without git: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

// A shell can find Git before the launcher, and Git puts its own programs
// first on PATH for hooks. Both must inherit the session's GitHub settings.
func TestCredentialFreeGitWithoutLauncher(t *testing.T) {
	root, repo := t.TempDir(), t.TempDir()
	git, err := exec.LookPath("git")
	runtimeRelayMust(t, err)
	shell, err := core.POSIXShell()
	runtimeRelayMust(t, err)
	env := map[string]string{"HOME": root, "PATH": os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM": "1"}
	runtimeRelayMust(t, ConfigureGithubCLI(root, env, &root, nil, true))
	env["PATH"] = filepath.Dir(git) + string(os.PathListSeparator) + env["PATH"]

	testSupportGit(repo, "init", "-q")
	testSupportGit(repo, "config", "core.sshCommand", "repo-ssh")
	testSupportGit(repo, "config", "credential.helper", "!echo generic >>calls")
	testSupportGit(repo, "config", "credential.https://github.com/org/repo.helper", "!echo path >>calls")
	for _, host := range []string{"github.com", "gist.github.com"} {
		testSupportGit(repo, "config", "credential.https://"+host+".helper", "!echo "+host+" >>calls")
	}
	hooks := filepath.Join(repo, ".git", "hooks")
	runtimeRelayMkdirAll(t, hooks)
	runtimeRelayMust(t, writeExecutable(filepath.Join(hooks, "pre-commit"),
		"#!/bin/sh\nexec git \"$@\" <request >result\n"))

	for _, path := range []struct {
		name    string
		program string
		args    []string
	}{
		{"absolute", git, nil},
		{"shell", shell, []string{"-c", `exec git "$@"`, "sh"}},
		{"hook", git, []string{"hook", "run", "pre-commit", "--"}},
	} {
		t.Run(path.name, func(t *testing.T) {
			run := func(input string, args ...string) string {
				t.Helper()
				cmd := exec.Command(path.program, append(path.args, args...)...)
				cmd.Dir, cmd.Env = repo, runtimeRelayEnvironList(env)
				if path.name == "hook" {
					runtimeRelayWriteFile(t, filepath.Join(repo, "request"), []byte(input))
				}
				out := runtimeRelayRun(t, cmd, []byte(input))
				if !out.Status.Success() {
					t.Fatalf("%v: %s", cmd.Args, out.Stderr)
				}
				if path.name == "hook" {
					data, err := os.ReadFile(filepath.Join(repo, "result"))
					runtimeRelayMust(t, err)
					return strings.TrimSpace(string(data))
				}
				return strings.TrimSpace(string(out.Stdout))
			}
			if got, want := run("", "config", "core.sshCommand"), sshCommandFor(filepath.Join(root, "bin")); got != want {
				t.Errorf("core.sshCommand = %q, want %q", got, want)
			}
			// Reject calls every configured helper without prompting for a login.
			calls := filepath.Join(repo, "calls")
			for _, host := range []string{"github.com", "gist.github.com", "other.example"} {
				runtimeRelayWriteFile(t, calls, nil)
				run("protocol=https\nhost="+host+"\npath=org/repo\n\n", "credential", "reject")
				data, err := os.ReadFile(calls)
				runtimeRelayMust(t, err)
				want := ""
				if host == "other.example" {
					want = "generic erase"
				}
				if got := strings.TrimSpace(string(data)); got != want {
					t.Errorf("%s helper calls = %q, want %q", host, got, want)
				}
			}
		})
	}
}
