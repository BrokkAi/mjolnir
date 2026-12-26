//go:build unix

package targets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Git that clones or fetches a checkout on this machine, for a bundle session
// on the controller or a recovered local bare checkout, has no one to answer
// it (#3167). SSH must get the guard in its environment, through the GitHub
// token wrapper's shell too, and no SSH command of Mjolnir's: Git reads the
// clone's configuration in the repository it creates, and the cutoff fetch's
// in the repository `git init` has just created (#3139). Real Git reaches an
// `ssh` on PATH that records what it was given. Unix only: the fake is a shell
// script.
func TestLocalCheckoutGitReachesSSHUnattended(t *testing.T) {
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "ssh-environment")
	script := "#!/bin/sh\n{\n" +
		"printf 'SSH_ASKPASS_REQUIRE=%s\\n' \"${SSH_ASKPASS_REQUIRE-unset}\"\n" +
		"printf 'SSH_ASKPASS=%s\\n' \"${SSH_ASKPASS-unset}\"\n" +
		"printf 'GIT_TERMINAL_PROMPT=%s\\n' \"${GIT_TERMINAL_PROMPT-unset}\"\n" +
		"printf 'GIT_SSH_COMMAND=%s\\n' \"${GIT_SSH_COMMAND-unset}\"\n" +
		"} > '" + record + "'\nexit 255\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The GitHub URL reaches the same fake through a common rewrite.
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[url \"ssh://mj-test.invalid/\"]\n\tinsteadOf = https://github.com/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, key := range []string{"GIT_SSH_COMMAND", "GIT_SSH", "SSH_ASKPASS_REQUIRE", "SSH_ASKPASS", "GIT_TERMINAL_PROMPT"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	for _, repository := range []struct {
		name, url string
		token     bool
		cutoff    bool
	}{
		{"clone", "ssh://mj-test.invalid/app.git", false, false},
		{"cutoff fetch", "ssh://mj-test.invalid/app.git", false, true},
		{"clone with a token", "https://github.com/example/app.git", true, false},
		{"cutoff fetch with a token", "https://github.com/example/app.git", true, true},
	} {
		for _, plan := range []string{"bundle", "recovery"} {
			t.Run(plan+"/"+repository.name, func(t *testing.T) {
				if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				bundle := core.ProjectBundleSpec{Primary: "app", Repositories: []core.RepositorySpec{
					{URL: stringPointer(repository.url), PushURLs: []string{}, Destination: "app"},
				}}
				purpose := "clone app"
				if repository.cutoff {
					bundle.Repositories[0].HistoryCutoff = &core.HistoryCutoff{Head: commit}
					purpose = "fetch app history up to " + commit
				}
				var token core.GithubTokenSource
				if repository.token {
					token = core.FixedGithubToken(stringPointer("token"))
				}
				root := filepath.Join(t.TempDir(), FullDiskSession)
				var built core.CommandPlan
				var err error
				switch plan {
				case "bundle":
					built, err = ProvisionLocalBundlePlan(&bundle, root, token)
				case "recovery":
					locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
					built, err = RecoverCheckoutPlan(&locator, FullDiskSession, &bundle, filepath.Join(root, "recovered"), token, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				reached := false
				for index := range built.Commands {
					command := built.Commands[index]
					if command.Purpose != purpose {
						if _, err := ExecuteChecked(core.ProcessExecutor{}, command); err != nil {
							t.Fatalf("%s: %v", command.Purpose, err)
						}
						continue
					}
					if wrapped := command.Program == "sh"; wrapped != repository.token {
						t.Fatalf("%s runs %s", purpose, command.Program)
					}
					if _, err := ExecuteChecked(core.ProcessExecutor{}, command); err == nil {
						t.Fatalf("%s succeeded through a failing ssh", purpose)
					}
					reached = true
					break
				}
				if !reached {
					t.Fatalf("no command %q", purpose)
				}
				recorded, err := os.ReadFile(record)
				if err != nil {
					t.Fatalf("Git did not reach ssh: %v", err)
				}
				environment := map[string]string{}
				for _, line := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
					key, value, _ := strings.Cut(line, "=")
					environment[key] = value
				}
				for key, want := range map[string]string{
					"SSH_ASKPASS_REQUIRE": "force",
					"SSH_ASKPASS":         "false",
					"GIT_TERMINAL_PROMPT": "0",
					"GIT_SSH_COMMAND":     "unset",
				} {
					if environment[key] != want {
						t.Errorf("ssh got %s=%s, want %s", key, environment[key], want)
					}
				}
			})
		}
	}
}
