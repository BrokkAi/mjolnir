//go:build unix

package mjimport

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const checkoutSSHURL = "ssh://git@checkout-ssh.invalid/app.git"

func isolateCheckoutSSH(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{"GIT_SSH_COMMAND", "SSH_ASKPASS_REQUIRE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// Listing and fetching an unseen remote tip from scratch both need the checkout's key.
func TestLiveImportBaseUsesCheckoutSSH(t *testing.T) {
	isolateCheckoutSSH(t)
	root := t.TempDir()
	app := filepath.Join(root, "app")
	importTestInitializeRepository(t, app, "app")
	tip := strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", "HEAD"))
	bare := filepath.Join(root, "app.git")
	importTestGit(t, root, "clone", "--bare", app, bare)
	checkout := filepath.Join(root, "checkout")
	importTestGit(t, root, "clone", bare, checkout)
	importTestGit(t, app, "commit", "--allow-empty", "-qm", "remote only")
	importTestGit(t, app, "push", bare, "HEAD:refs/heads/extra")
	log := filepath.Join(root, "log")
	ssh := filepath.Join(root, "ssh")
	script := fmt.Sprintf(`#!/bin/sh
echo "$SSH_ASKPASS_REQUIRE/$SSH_ASKPASS $*" >> '%s'
exec git-upload-pack '%s'
`, log, bare)
	if err := os.WriteFile(ssh, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	importTestGit(t, checkout, "config", "core.sshCommand", ssh+" -i checkout-key")
	// TestMain restricts Git to file transport. Allow SSH through the fixture.
	t.Setenv("GIT_ALLOW_PROTOCOL", "ssh")
	base, err := liveImportBase(checkout, checkoutSSHURL, "", core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, base, tip)
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "force/false -i checkout-key") != 2 {
		t.Fatalf("expected checkout key for list and fetch, got %s", data)
	}
}
