//go:build !linux

// Port of mj-daemon/src/web_viewer.rs, the `#[cfg(not(target_os = "linux"))]`
// items: where /proc is not available the owners of a listener come from
// `lsof`, and nothing can be stopped safely.

package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func listenerPids(address netip.AddrPort, cancelled *atomic.Bool) ([]uint32, error) {
	executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second)
	command := core.NewCommandSpec("lsof", []string{
		"-nP",
		"-a",
		fmt.Sprintf("-iTCP:%d", address.Port()),
		"-sTCP:LISTEN",
		"-Fp",
	})
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("Could not inspect this port; lsof must be installed: %w", err)
	}
	if !(output.Status == 0 || (output.Status == 1 && len(output.Stderr) == 0)) {
		return nil, fmt.Errorf("Could not inspect this port: %s", string(bytes.ToValidUTF8(output.Stderr, []byte("�"))))
	}
	var pids []uint32
	for line := range bytes.Lines(output.Stdout) {
		text := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		pid, found := strings.CutPrefix(text, "p")
		if !found {
			continue
		}
		value, err := strconv.ParseUint(pid, 10, 32)
		if err != nil {
			return nil, errors.New("invalid listener PID")
		}
		pids = append(pids, uint32(value))
	}
	return pids, nil
}

// openProcessHandle has no counterpart off Linux: there is no stable handle,
// and stopping is refused before a signal would be sent.
func openProcessHandle(uint32) (*os.File, error) { return nil, nil }

// signalProcess is Rust's `bail!` of the non-Linux `stop_listener`.
func signalProcess(*os.File) error {
	return errors.New("Safe process termination is unavailable on this platform. Use another port or stop the identified server in its application.")
}
