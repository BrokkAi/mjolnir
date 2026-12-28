//go:build unix

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Git that Mjolnir runs on this machine and that may reach a remote gets the
// unattended guard (#3139): SSH cannot ask a question. Mjolnir's batch-mode
// SSH command applies unless Git finds a core.sshCommand where the command
// itself reads its configuration: the checkout for the exact-checkout fetch,
// the user's configuration for the ls-remote check, which runs outside any
// checkout. A clone gets no SSH command at all, since Git reads its
// configuration in the repository the clone creates, where an includeIf.gitdir
// rule can name one that no earlier read could see. Unix only: a controlling terminal is what the guard takes away,
// and the exact-checkout fixture records a local bare session in its POSIX
// form (#1291).
func TestLocalNetworkGitUnattended(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, key := range []string{"GIT_SSH_COMMAND", "SSH_ASKPASS_REQUIRE"} {
		t.Setenv(key, "")
		requireNoError(t, os.Unsetenv(key))
	}
	for _, tc := range []struct{ site, verb string }{
		{"checkpoint", "ls-remote"},
		{"snapshot", "ls-remote"},
		{"legacy", "clone"},
		{"exact", "fetch"},
	} {
		clone := tc.verb == "clone"
		for _, mode := range []string{"default", "configured"} {
			t.Run(tc.site+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				origin := filepath.Join(root, "origin")
				checkout := core.ManagedWorktree{
					Kind:             core.ManagedCheckoutKindClone,
					Target:           core.ManagedWorktreeTargetLocal{},
					SourceRepository: filepath.Join(root, "missing"),
					WorktreeRoot:     filepath.Join(root, "clone"),
				}
				if mode == "configured" && tc.site != "exact" {
					t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
					if clone {
						// Only the repository the clone creates below root
						// matches the rule.
						scoped := filepath.Join(root, "scoped-gitconfig")
						store.TestGit(root, []string{"config", "--file", scoped, "core.sshCommand", "custom-ssh"})
						store.TestGit(root, []string{"config", "--global", "includeIf.gitdir:" + root + "/.path", scoped})
					} else {
						store.TestGit(root, []string{"config", "--global", "core.sshCommand", "custom-ssh"})
					}
				}
				// Stop at the transport boundary. Run setup and config reads through real Git.
				var network *core.CommandSpec
				executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					// `ls-remote --get-url` only expands the URL.
					if slices.Contains(cmd.Args, tc.verb) && !slices.Contains(cmd.Args, "--get-url") {
						network = cmd
						return core.CommandOutput{}, errors.New("intercepted network Git")
					}
					return (core.ProcessExecutor{}).Execute(cmd)
				}}
				var err error
				switch tc.site {
				case "checkpoint":
					err = validateSnapshotOriginOf(snapshotOriginConfigured{value: origin}, nil, &checkout, checkout.Target, executor)
				case "snapshot":
					_, err = createManagedCloneWithSnapshot(executor, &checkout, cloneSeedModeRemoteSnapshot{objectFormat: "sha1", originURL: &origin}, nil)
				case "legacy":
					manifest := core.ArchiveManifest{Repositories: []core.RepositoryManifest{{Metadata: core.RepositoryMetadata{Origin: origin}}}}
					_, err = restoreLegacyWorktreeAsManagedClone(executor, &checkout, "", &manifest, nil)
				case "exact":
					fixture := newExactFixture(t)
					fixture.selection.Commit = strings.Repeat("1", 40)
					if mode == "configured" {
						store.TestGit(fixture.directory, []string{"config", "core.sshCommand", "custom-ssh"})
					}
					err = fixture.prepare(executor)
				}
				if network == nil {
					t.Fatalf("did not reach git %s: %v", tc.verb, err)
				}
				env := network.Env
				for key, want := range map[string]string{"SSH_ASKPASS_REQUIRE": "force", "SSH_ASKPASS": "false", "GIT_TERMINAL_PROMPT": "0", "GIT_NO_LAZY_FETCH": "1"} {
					if env[key] != want {
						t.Errorf("%s = %q, want %q", key, env[key], want)
					}
				}
				ssh, set := env["GIT_SSH_COMMAND"]
				if (clone || mode == "configured") && set {
					t.Errorf("GIT_SSH_COMMAND=%q overrides core.sshCommand", ssh)
				}
				if !clone && mode == "default" && ssh != core.NonInteractiveGitSSHCommand {
					t.Errorf("GIT_SSH_COMMAND = %q, want %q", ssh, core.NonInteractiveGitSSHCommand)
				}
			})
		}
	}
}
