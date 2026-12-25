//go:build unix

package sessionruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// `cp` translates the full disk too (#2599).
func TestStagedCheckpointOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	host := targets.NewFullDiskHost(t)
	archive := filepath.Join(host.Home, "archive.hel.zip")
	if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Without hard links the archive is copied.
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ln", "exit 1\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshHostBare, SSH: host.SSH, DataRoot: host.Home + "/data", Workspace: host.Home}
	plan, err := TransferPlan(locator, targets.FullDiskSession, archive, filepath.Join(t.TempDir(), "local.hel.zip"), ".local/share/hel/transfers/staged.hel.zip")
	if err != nil {
		t.Fatal(err)
	}
	_, err = targets.ExecuteChecked(core.ProcessExecutor{}, plan.Commands[0])
	host.CheckRecorded(t, err, host.Home)
}
