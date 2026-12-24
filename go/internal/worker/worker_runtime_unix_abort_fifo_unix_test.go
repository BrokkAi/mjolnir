// The connection abort test of worker_runtime_unix_abort_test.go that holds
// SQLite inside its open of the Antigravity summary database.
//
// Unix only: the database is a FIFO, which only Unix has in its file system;
// SQLite's open of a Windows file never waits for another process, so
// nothing there can hold it at that point.

//go:build unix

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// makeAbortTestFifo puts a FIFO at path. SQLite's open of a FIFO for reading
// blocks until a writer opens it, which holds a reader at a point the test
// controls: nothing the reader does after the open can happen until the test
// lets it.
func makeAbortTestFifo(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// awaitNoGoroutineIn waits until no goroutine has function (a
// "package.name(" fragment) on its stack: the work abandoned inside it has
// ended.
func awaitNoGoroutineIn(t *testing.T, what string, function string) {
	t.Helper()
	buffer := make([]byte, 1<<20)
	awaitAbortCondition(t, what, func() bool {
		for _, stack := range goroutineStacks(&buffer) {
			if strings.Contains(stack, function) {
				return false
			}
		}
		return true
	})
}

// releaseFifoReader lets the reader blocked in its open of the FIFO at path
// go on: it waits until something is opening the FIFO for reading, opens the
// write end to let that open return, and closes it again. SQLite then fails
// at once, because a FIFO cannot be read at an offset, so the reader's work
// ends. A non-blocking open for writing fails with ENXIO while no reader has
// the FIFO open, an open still blocked included.
func releaseFifoReader(t *testing.T, what string, path string) {
	t.Helper()
	var writer *os.File
	awaitAbortCondition(t, what, func() bool {
		fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if errors.Is(err, syscall.ENXIO) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		writer = os.NewFile(uintptr(fd), path)
		return true
	})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

// An Antigravity Stop aborted while it samples the summary row applies no
// baseline and does not release the relay: Rust drops it at the sample's
// await. The summary database is a FIFO, so the sample cannot finish before
// the test opens its write end, which it does only after the abort: nothing
// but the abort can end the Stop's wait. (Opening the write end first, to see
// that the sample had started, let the sample fail at once, and the Stop then
// raced the abort to the relay.)
func TestAnAbortedAntigravityStopSampleLeavesTheRelayAlone(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	inFlight := map[string]core.RelayCommand{}
	configuration := sessionConfigurationOpening
	if _, err := recordRuntimeEventWithStartup(relay, inFlight, antigravityDispatchOpenedEvent(), &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	summary := antigravitySummaryDBPath(home)
	makeAbortTestFifo(t, summary)
	wake := newDispatchWakeChannel()
	connection := defaultConnectionRuntime()
	connection.preparation = async.NewWatchCell(preparationSnapshot{})
	server := startControlServer(t, temp, relay, wake, connection,
		newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, home)))
	server.request(t, "hello", preparationHello())

	runtimeUnixSend(t, server.conn, "stop", core.RelayRequestAntigravityStop{
		ConversationID:    new(antigravityDispatchNative),
		FullyIdle:         new(false),
		TerminationReason: new("NO_TOOL_CALL"),
	})
	awaitGoroutineParkedIn(t, "the Stop to wait for the summary sample", "worker.handleAntigravityStop(", "worker.fileReadOffRuntime[")
	releases, ordinal := relayReleaseCount(relay), observedOrdinal(relay)

	server.abort()
	joinAbortedAcceptLoop(t, server)
	// The abandoned sample ends once its open of the database is let go.
	releaseFifoReader(t, "the abandoned sample to open the summary database", summary)
	awaitNoGoroutineIn(t, "the abandoned sample to end", "worker.ReadSummaryRowDigest(")

	if after := relayReleaseCount(relay); after != releases {
		t.Fatalf("the aborted Stop released the relay: release %d became %d", releases, after)
	}
	if after := observedOrdinal(relay); after != ordinal {
		t.Fatalf("the aborted Stop wrote to the relay: ordinal %d became %d", ordinal, after)
	}
	assertNoDispatchWake(t, wake)
}
