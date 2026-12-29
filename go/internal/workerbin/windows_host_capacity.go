//go:build windows

package workerbin

import "github.com/BrokkAi/mjolnir/go/internal/targets"

// runWindowsHostCapacity prints one reading of this host in the lines
// targets.ParseHostCapacity reads.
func runWindowsHostCapacity() error {
	usage, err := targets.SampleWindowsHostCapacity()
	if err != nil {
		return err
	}
	return writeStdout([]byte(targets.FormatWindowsHostCapacity(usage)))
}
