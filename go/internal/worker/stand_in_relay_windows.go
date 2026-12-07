// Port of mj-worker/src/stand_in_relay.rs: the leased relay's journal owner
// lock on Windows (Rust's File::lock, LockFileEx over the whole file), and
// the latch relay served in this process, as Rust does where there are no
// Unix sockets to share a daemon through.

//go:build windows

package worker

import (
	"bufio"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInLockExclusive waits for the exclusive lock on file.
func standInLockExclusive(file *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, ^uint32(0), ^uint32(0), overlapped)
}

// runLatchRelayDaemonIfAsked: Windows has no detached daemon.
func runLatchRelayDaemonIfAsked(root string) bool {
	return false
}

// serveLatchRelayConnection serves the control connection from one relay
// owned by this process.
func serveLatchRelayConnection(root string, reader *bufio.Reader, writer io.Writer) {
	recordedStart := false
	config := standInPeerConfigFromEnv()
	readyAt := time.Now().Add(time.Duration(config.StartupDelayMs) * time.Millisecond)
	state := newLatchRelayState(root)
	defer state.drop()
	for {
		request, err := core.ReadRelayFrame(reader)
		standInMust(err, "read a relay request")
		if request == nil {
			return
		}
		maxProtocol := config.MaxProtocol
		if handlePreRelayRequest(root, request, maxProtocol, writer) {
			continue
		}
		if !recordedStart {
			recordedStart = true
			recordLatchRelayStart()
		}
		switch state.handleRelayRequest(request, &config, readyAt, writer) {
		case latchFrameContinue:
		case latchFrameBreak:
			return
		case latchFrameExitAfterFlush:
			state.drop()
			os.Exit(0)
		case latchFrameStallAndExit:
			state.drop()
			time.Sleep(3 * time.Second)
			os.Exit(0)
		}
	}
}
