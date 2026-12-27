//go:build unix

package mjimport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The live source probe reaches the source the way plain Git in the checkout
// does (#3131): through the checkout's own core.sshCommand, given relative to
// its worktree root, its ssh.variant and its url.*.insteadOf, asking the
// remote by name. The fetch writes nothing into the checkout. Unix only: the SSH command is a shell script.
func TestLiveImportBaseUsesTheCheckoutsTransportConfiguration(t *testing.T) {
	for _, mode := range []string{"local", "gitdir", "onbranch"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			global := filepath.Join(t.TempDir(), "gitconfig")
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			// TestMain allows only file; the checkout reaches its source over SSH.
			t.Setenv("GIT_ALLOW_PROTOCOL", "file:ssh:https")
			t.Setenv("GIT_SSH_COMMAND", "")
			if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
				t.Fatal(err)
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			remote := filepath.Join(root, "remote.git")
			app := filepath.Join(root, "app")
			importTestGit(t, root, "init", "-q", "--bare", remote)
			importTestGit(t, root, "init", "-q", app)
			importTestGit(t, app, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "one")
			importTestGit(t, app, "push", "-q", remote, "HEAD:refs/heads/main")
			head := strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", "HEAD"))
			// A commit the checkout lacks makes the probe fetch.
			other := filepath.Join(root, "other")
			importTestGit(t, root, "clone", "-q", remote, other)
			importTestGit(t, other, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "two")
			importTestGit(t, other, "push", "-q", "origin", "HEAD:refs/heads/topic")
			if err := os.WriteFile(filepath.Join(app, ".git", "fake-ssh"), []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			// The accepted URL is what `remote get-url` prints, rewritten by a rule
			// that matches its own result, so Git would rewrite it again.
			importTestGit(t, app, "remote", "add", "origin", "fakehost:remote.git")
			config := func(args ...string) { importTestGit(t, app, append([]string{"config"}, args...)...) }
			file := filepath.Join(app, ".git", "config")
			if mode != "local" {
				file = filepath.Join(root, "transport.inc")
				condition := "gitdir:" + root + "/"
				if mode == "onbranch" {
					importTestGit(t, app, "branch", "-m", "feature/x")
					condition = "onbranch:feature/**"
				}
				config("--file", global, "includeIf."+condition+".path", file)
			}
			config("--file", file, "core.sshCommand", ".git/fake-ssh")
			config("--file", file, "ssh.variant", "simple")
			config("--file", file, "url.fakehost:"+root+"/.insteadOf", "fakehost:")
			url := strings.TrimSpace(importTestGitOutput(t, app, "remote", "get-url", "origin"))
			before := checkoutDigest(t, app)

			base, err := liveImportBase(app, url, "", core.ProcessExecutor{})
			if err != nil || base != head {
				t.Fatalf("liveImportBase = %q, %v; want %s", base, err, head)
			}
			if after := checkoutDigest(t, app); after != before {
				t.Fatalf("the probe changed the checkout:\n%s\nwant\n%s", after, before)
			}
		})
	}
}

// checkoutDigest lists every file under dir with its content.
func checkoutDigest(t *testing.T, dir string) string {
	t.Helper()
	var digest strings.Builder
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		digest.WriteString(path + "\x00" + string(content) + "\x00")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return digest.String()
}
