//go:build unix

package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// `mktemp` for the spool answers in the host's language.
func TestSameHostFetchOnAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	host := targets.NewFullDiskHost(t)
	script := sameHostFetchScript([]string{"true"}, []string{"true"})
	_, err := targets.ExecuteChecked(core.ProcessExecutor{},
		core.LocatorCommand(core.SshTrafficClassBulk, host.Bare(), []string{"sh", "-c", script, "mj-same-host-fetch"}))
	host.CheckRecorded(t, err, targets.WholeHost)
}
