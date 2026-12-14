package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsAttachedCheckoutPositionUsesDirectGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake SSH executable")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "commands")
	script := `case " $* " in *' -O check '*|*' ControlMaster=yes '*) exit 0 ;; esac
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_CHECKOUT_COMMANDS"
case "$last" in
 *'"git" "-C"'*'"rev-parse"'*) printf 'MJOLNIR-SSH-SESSION-STARTED\r\n0123456789abcdef\n';;
 *'"git" "-C"'*'"symbolic-ref"'*) printf 'MJOLNIR-SSH-SESSION-STARTED\r\nmain\n';;
 *) echo unexpected command >&2; exit 1;;
esac`
	core.InstallFakeCommand(dir, "ssh", script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_CHECKOUT_COMMANDS", log)
	config := windowsTargetConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.TargetTemplateID = "winbox"
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["winbox"])
	session.TargetRuntime = &settings
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\test`}
	path := `C:\checkout`
	result, err := rawCheckoutPositionWithCheckout(&session, core.CheckoutAttached{Path: path}, &config, path, false, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if result.headCommit != "0123456789abcdef" || result.branch == nil || *result.branch != "main" {
		t.Fatalf("position: %+v", result)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Split(strings.TrimSpace(string(b)), "\n")) != 2 {
		t.Fatalf("commands: %s", b)
	}
}
