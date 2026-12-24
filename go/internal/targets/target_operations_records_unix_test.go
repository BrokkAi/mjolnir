//go:build unix

package targets

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A full disk must be recognised on a host that does not use English (#2578).
func TestSuspendRecordOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	for _, inContainer := range []bool{false, true} {
		t.Run(map[bool]string{false: "host", true: "container"}[inContainer], func(t *testing.T) {
			host := NewFullDiskHost(t)
			locator, full := host.Bare(), host.Home
			if inContainer {
				locator, full = host.Container(), WholeHost
			}
			err := OperationsFor(locator, nil).WriteSuspendRecord(core.ProcessExecutor{}, FullDiskSession, host.Home+"/worker", "record.json", true)
			host.CheckRecorded(t, err, full)
		})
	}
}
