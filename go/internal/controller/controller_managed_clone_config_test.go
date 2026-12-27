package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Entries a managed clone copies from its checkout read back from real Git
// exactly as given, in order, after appendCloneGitConfig writes them on this
// machine and over SSH (#3332): subsections and values with the characters
// Git's syntax quotes or escapes, repeated keys, empty and valueless entries.
// Over SSH the text travels only on private standard input.
func TestManagedCloneConfigRoundTrip(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	const key = `url.https://u:SECRET@Mirror.invalid/a b"c\d/.insteadof`
	entries := []gitConfigEntry{
		{key: key, value: " first"},
		{key: key, value: "second "},
		{key: "credential.https://Example.invalid/path.helper", value: "SECRET \"\\;#\t\nnext"},
		{key: "remote.origin.pushurl", value: "one\rtwo"},
		{key: "remote.origin.pushurl", value: "three\r"},
		{key: "user.name", value: ""},
		{key: "user.email", value: "   "},
		{key: "user.signingkey", value: "back\bspace"},
		{key: "commit.gpgsign", valueless: true},
	}
	for _, name := range []string{"local", "ssh"} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			store.TestGit(repo, []string{"init"})
			list := func() string { return store.TestGit(repo, []string{"config", "--local", "--null", "--list"}) }
			want := list()
			for _, entry := range entries {
				want += entry.key
				if !entry.valueless {
					want += "\n" + entry.value
				}
				want += "\x00"
			}
			var executor core.CommandExecutor = core.ProcessExecutor{}
			var target core.ManagedWorktreeTarget = core.ManagedWorktreeTargetLocal{}
			path := repo
			if name == "ssh" {
				ssh := newLocalSSH(repo)
				path = ssh.hostPath(t, repo)
				target = core.ManagedWorktreeTargetSsh{Destination: "fixture"}
				executor = &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					input, ok := cmd.SensitiveStdin()
					if !ok || strings.Contains(strings.Join(cmd.Args, " "), "SECRET") {
						t.Fatal("expected private config on sensitive stdin only")
					}
					run := ssh.shellCommand(cmd).WithSensitiveStdin(input)
					return core.ProcessExecutor{}.Execute(&run)
				}}
			}
			requireNoError(t, appendCloneGitConfig(executor, target, path, entries))
			if got := list(); got != want {
				t.Fatalf("config = %q, want %q", got, want)
			}
		})
	}
}
