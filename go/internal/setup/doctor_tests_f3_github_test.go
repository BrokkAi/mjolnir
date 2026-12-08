// Port of mj-setup/src/doctor/github.rs: the tests module (`mod tests`).

package setup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const githubTestToken = "SECRET-TOKEN"

func f3Exit(status int, stdout string, stderr string) fakeResponse {
	return respond(core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: []byte(stderr)})
}

func f3Greeting() fakeResponse {
	// GitHub exits 1 even when it accepts the key.
	return f3Exit(1, "", "Hi octocat! You've successfully authenticated, but GitHub does not provide shell access.\n")
}

func f3Denied() fakeResponse {
	return f3Exit(255, "", "git@github.com: Permission denied (publickey).\n")
}

func f3Credential() fakeResponse {
	return f3Exit(0, fmt.Sprintf("protocol=https\nhost=github.com\nusername=octocat\npassword=%s\n", githubTestToken), "")
}

func f3Rewritten() fakeResponse {
	return f3Exit(0, "https://github.com/octocat/hello-world.git\n", "")
}

func f3Unrewritten() fakeResponse {
	return f3Exit(0, "git@github.com:octocat/hello-world.git\n", "")
}

func f3RunGithubAccess(responses ...fakeResponse) (DoctorCheck, *fakeExecutor) {
	script := newFakeExecutor(responses...)
	check := githubAccessCheck("github.test", "GitHub", bareHostLocal{}, script)
	return check, script
}

// Each outcome tells the user which of SSH and HTTPS works and what to
// run next, and the credential probe's token reaches no check or
// recorded command line.
func TestGithubAccessOutcomesNameTheWorkingRouteAndNeverCarryTheToken(t *testing.T) {
	noPassword := func() fakeResponse {
		return f3Exit(128, "", "fatal: could not read Username for 'https://github.com'\n")
	}
	cases := []struct {
		responses []fakeResponse
		status    CheckStatus
		expected  string
	}{
		// Neither spelling rewritten and SSH works; HTTPS is not asked.
		{
			[]fakeResponse{f3Unrewritten(), f3Unrewritten(), f3Greeting()},
			CheckStatusReady,
			"GitHub over SSH",
		},
		// Both spellings rewritten and HTTPS answers; SSH is not asked.
		{
			[]fakeResponse{f3Rewritten(), f3Rewritten(), f3Credential()},
			CheckStatusReady,
			"GitHub over HTTPS",
		},
		// One spelling each way, and both routes work.
		{
			[]fakeResponse{f3Rewritten(), f3Unrewritten(), f3Greeting(), f3Credential()},
			CheckStatusReady,
			"over SSH for ssh://git@github.com/octocat/hello-world.git",
		},
		// HTTPS answers, SSH fails, and one spelling is not rewritten.
		{
			[]fakeResponse{f3Rewritten(), f3Unrewritten(), f3Denied(), f3Credential()},
			CheckStatusWarning,
			"url.https://github.com/.insteadOf ssh://git@github.com/",
		},
		// Unknown GitHub host key and no credentials.
		{
			[]fakeResponse{
				f3Unrewritten(),
				f3Unrewritten(),
				f3Exit(255, "", "No ED25519 host key is known for github.com\nHost key verification failed.\n"),
				noPassword(),
			},
			CheckStatusWarning,
			"host key is unknown or has changed",
		},
		// A key GitHub does not know and a credential helper that answers
		// without a password.
		{
			[]fakeResponse{
				f3Unrewritten(),
				f3Unrewritten(),
				f3Denied(),
				f3Exit(0, "username=octocat\npassword=\n", ""),
			},
			CheckStatusWarning,
			"GitHub accepted no SSH key",
		},
		// Hard-won: f37af2cdd: the SSH remedy left a rewrite sending GitHub over HTTPS without credentials.
		{
			[]fakeResponse{f3Rewritten(), f3Unrewritten(), f3Denied(), noPassword()},
			CheckStatusWarning,
			"remove the HTTPS rewrite with `git config --global --unset-all url.https://github.com/.insteadOf`",
		},
		// Hard-won: e32a6aeef: a working SSH key reported ready although insteadOf sent GitHub over HTTPS without credentials.
		{
			[]fakeResponse{f3Rewritten(), f3Rewritten(), noPassword()},
			CheckStatusWarning,
			"rewrites git@github.com:octocat/hello-world.git and ssh://git@github.com/octocat/hello-world.git to HTTPS",
		},
	}
	for _, c := range cases {
		check, script := f3RunGithubAccess(c.responses...)
		if check.Status != c.status {
			t.Fatalf("%+v", check)
		}
		remediation := ""
		if check.Remediation != nil {
			remediation = *check.Remediation
		}
		text := check.Detail + " " + remediation
		if !strings.Contains(text, c.expected) {
			t.Fatalf("%s: %+v", c.expected, check)
		}
		serialized, err := json.Marshal(check)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(serialized), githubTestToken) {
			t.Fatalf("token in %s", serialized)
		}
		for _, command := range script.seen() {
			if strings.Contains(fmt.Sprintf("%+v", command), githubTestToken) {
				t.Fatalf("token in %+v", command)
			}
			if len(command.Args) > 0 && command.Args[0] == "credential" {
				if !command.SensitiveOutput {
					t.Fatal("the credential output is a token")
				}
			}
		}
	}

	check, _ := f3RunGithubAccess(f3Unrewritten(), f3Unrewritten(), f3Denied(), f3Exit(255, "", "could not run"))
	if check.Remediation == nil {
		t.Fatalf("%+v", check)
	}
	fix := *check.Remediation
	for _, needed := range []string{
		"gh auth login",
		"gh auth setup-git",
		"git config --global --add url.https://github.com/.insteadOf git@github.com:",
		"git config --global --add url.https://github.com/.insteadOf ssh://git@github.com/",
		"GitHub SSH key",
	} {
		if !strings.Contains(fix, needed) {
			t.Fatalf("%s: %s", needed, fix)
		}
	}
}

// f3IsolatedGit runs commands against a throwaway home so the host's own Git
// configuration and credentials cannot decide the result.
type f3IsolatedGit struct {
	executorFunc
	home string
}

func f3NewIsolatedGit(t *testing.T, config string) *f3IsolatedGit {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	isolated := &f3IsolatedGit{home: home}
	isolated.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		copied := *command
		copied.Env = map[string]string{}
		for key, value := range command.Env {
			copied.Env[key] = value
		}
		copied.Env["HOME"] = home
		copied.Env["XDG_CONFIG_HOME"] = filepath.Join(home, ".config")
		copied.Env["GIT_CONFIG_NOSYSTEM"] = "1"
		// A session's generated Git config is selected this way.
		copied.Env["GIT_CONFIG_GLOBAL"] = filepath.Join(home, ".gitconfig")
		copied.EnvRemove = append(slices.Clone(command.EnvRemove), "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS")
		// A hung probe is a failure of the check's no-prompt promise.
		return core.NewBoundedProcessExecutor(30 * time.Second).Execute(&copied)
	}
	return isolated
}

const (
	f3Helper      = "[credential]\n\thelper = \"!f() { echo username=octocat; echo password=SECRET-TOKEN; }; f\"\n"
	f3EmptyHelper = "[credential]\n\thelper = \"!f() { echo username=octocat; echo password=; }; f\"\n"
	f3Rewrites    = "[url \"https://github.com/\"]\n\tinsteadOf = git@github.com:\n\tinsteadOf = ssh://git@github.com/\n"
	// Hard-won: 46cceae5a: a rewrite carrying a username was taken for SSH.
	f3RewritesWithUser = "[url \"https://alice@github.com/\"]\n\tinsteadOf = git@github.com:\n\tinsteadOf = ssh://git@github.com/\n"
	f3ScpRewriteOnly   = "[url \"https://github.com/\"]\n\tinsteadOf = git@github.com:\n"
)

// Pins what the check assumes of Git: a helper's password is seen,
// no helper or an empty password is not (and never prompts), and
// `ls-remote --get-url` applies each `insteadOf` rule.
func TestGitCredentialFillAndURLRewritingBehaveAsTheCheckAssumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rust compiles this module under cfg(unix) only")
	}
	seen := func(config string) bool {
		_, ok := probeHTTPSCredentials(bareHostLocal{}, f3NewIsolatedGit(t, config)).(httpsCredentialsSupplied)
		return ok
	}
	if !seen(f3Helper) {
		t.Fatal("a helper's password was not seen")
	}
	if seen("") {
		t.Fatal("a password was seen without a helper")
	}
	if seen(f3EmptyHelper) {
		t.Fatal("an empty password was seen")
	}

	rewrites := func(config string, remote string) bool {
		return rewritesToHTTPS(bareHostLocal{}, remote, f3NewIsolatedGit(t, config))
	}
	sshRemotes := sshRemotes()
	for _, remote := range sshRemotes {
		if !rewrites(f3Rewrites, remote) {
			t.Fatal(remote)
		}
		if !rewrites(f3RewritesWithUser, remote) {
			t.Fatal(remote)
		}
		if rewrites("", remote) {
			t.Fatal(remote)
		}
	}
	if !rewrites(f3ScpRewriteOnly, sshRemotes[0]) {
		t.Fatal(sshRemotes[0])
	}
	if rewrites(f3ScpRewriteOnly, sshRemotes[1]) {
		t.Fatal(sshRemotes[1])
	}
}
