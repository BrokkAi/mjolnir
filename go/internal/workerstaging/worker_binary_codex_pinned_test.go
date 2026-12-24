package workerstaging

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Codex refuses a session whose config has a filesystem path its operating
// system cannot express, so the config a session on another machine is given
// must still start it.
func TestAStagedCodexConfigWithoutPathGrantsLoadsInPinnedCodex(t *testing.T) {
	exe := os.Getenv("MJ_TEST_CODEX_EXE")
	if exe == "" {
		t.Skip("set MJ_TEST_CODEX_EXE to the pinned managed codex executable")
	}
	version, err := core.RunBounded(context.Background(), exec.Command(exe, "--version"), 4096, 10*time.Second)
	if err != nil || version.Status == nil || !version.Status.Success() || !strings.Contains(string(version.Stdout), core.CodexCLIVersion) {
		t.Fatalf("not pinned Codex: %s, %v", version.Stdout, err)
	}
	home := t.TempDir()
	config := `default_permissions = "personal"
model_provider = "test"
[model_providers.test]
name = "test"
base_url = "http://127.0.0.1:1/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[permissions.personal]
extends = ":workspace"
[permissions.personal.filesystem]
"/home/user/cache" = "write"
"/srv/mixed" = { "public" = "read", "secret" = "deny" }
"C:\\cache" = "write"
"~/.aws" = "deny"
[permissions.personal.workspace_roots]
"/home/user/other" = true
[permissions.other.filesystem]
"/srv/other" = "read"
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test"})
	if runtime.GOOS == "windows" {
		ssh = core.SshTargetFromSshConnection(&core.SshConnection{Host: "host.test", Os: core.SshHostOsWindows})
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
	if removed, err := OmitProfilePathGrants(core.HarnessKindCodex, home, &backend); err != nil || len(removed) != 5 {
		t.Fatalf("omitted: %v %v", removed, err)
	}
	command := exec.Command(exe, "exec", "--skip-git-repo-check", "--output-schema", filepath.Join(home, "missing-schema.json"), "Reply OK")
	command.Dir = home
	command.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "USERPROFILE=" + home, "HOME=" + home, "CODEX_HOME=" + home, "TEMP=" + home, "TMP=" + home, "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1"}
	output, err := core.RunBounded(context.Background(), command, 1<<20, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stderr := string(output.Stderr)
	if strings.Contains(stderr, "filesystem path") || !strings.Contains(stderr, "Failed to read output schema file") {
		t.Fatalf("staged config did not reach Codex session startup: %s", stderr)
	}
}
