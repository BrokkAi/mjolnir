package targets

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestManagedWindowsTargetRejectsGenericSSHBeforeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake SSH executable")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "invoked")
	core.InstallFakeCommand(dir, "ssh", "touch \"$MJ_GUARD_MARKER\"\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_GUARD_MARKER", marker)
	target := core.ManagedWorktreeTargetSsh{Destination: "win.test", Os: core.SshHostOsWindows}
	encoded, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &target); err != nil {
		t.Fatal(err)
	}
	command := ManagedTargetCommand(core.SshTrafficClassControl, target, "printf", []string{"test"}).WithPurpose("test generic command")
	_, err = (core.ProcessExecutor{}).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "not supported on Windows targets") {
		t.Fatalf("guard: %v", err)
	}
	for _, program := range []string{"ssh", filepath.Join(dir, "ssh"), "scp"} {
		untagged := core.NewCommandSpec(program, []string{"win.test", "printf test"}).WithPurpose("untagged command")
		if _, err := (core.ProcessExecutor{}).Execute(&untagged); err == nil || !strings.Contains(err.Error(), "SSH target is required") {
			t.Fatalf("untagged %s guard: %v", program, err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("ssh was invoked: %v", err)
	}
}
