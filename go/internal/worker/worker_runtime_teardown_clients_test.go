//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// captureLog collects the messages and attributes of every record the process
// logs while it is installed.
type captureLog struct {
	mu      sync.Mutex
	records []string
}

func (c *captureLog) Enabled(context.Context, slog.Level) bool { return true }
func (c *captureLog) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *captureLog) WithGroup(string) slog.Handler            { return c }
func (c *captureLog) Handle(_ context.Context, record slog.Record) error {
	line := record.Message
	record.Attrs(func(attr slog.Attr) bool {
		line += " " + attr.Key + "=" + attr.Value.String()
		return true
	})
	c.mu.Lock()
	c.records = append(c.records, line)
	c.mu.Unlock()
	return nil
}

func (c *captureLog) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.records...)
}

// A worker whose harness preparation fails ends its clients before it closes
// the relay: a client still connected when the cell closes would reach its
// writer afterwards (#2750).
func TestAWorkerThatFailsPreparationJoinsItsClientsBeforeItClosesTheRelay(t *testing.T) {
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	runtimeRelayMkdirAll(t, root)
	config := launchConfig("profile-home")
	prepareRuntimeStoreFixture(t, root, &config)
	// Resolving a bridge that does not exist fails harness preparation, which
	// returns from runDaemonBody before any client is joined.
	config.BridgeCommand = filepath.Join(temp, "missing-bridge")
	config.Cwd = temp

	logs := &captureLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })

	type probe struct {
		connected bool
		response  string
		readErr   error
	}
	probed := make(chan probe, 1)
	release := make(chan struct{})
	runDaemonTeardownTestHook = func(cell *RelayCell) {
		stream, err := core.ConnectLocalStream(filepath.Join(root, "control.sock"))
		if err != nil {
			// The accept task is gone: its clients were joined first.
			probed <- probe{}
			return
		}
		// Hold the writer so that closing the cell cannot finish, then ask the
		// still-connected client's handler for a relay read once the cell no
		// longer accepts work.
		cell.WriteDetached(func(*DurableRelay) { <-release })
		go func() {
			defer stream.Close()
			defer close(release)
			for {
				cell.writer.queue.mu.Lock()
				closed := cell.writer.queue.senderClosed
				cell.writer.queue.mu.Unlock()
				if closed {
					break
				}
				runtime.Gosched()
			}
			runtimeRelaySend(t, stream, core.RelayRequestEnvelope{
				RequestID:       "status-after-close",
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestStatus{},
			})
			line, err := bufio.NewReader(stream).ReadString('\n')
			probed <- probe{connected: true, response: line, readErr: err}
		}()
	}
	t.Cleanup(func() { runDaemonTeardownTestHook = nil })

	err := RunDaemon(context.Background(), root, config)
	if err == nil {
		t.Fatal("a failed preparation must end the worker with an error")
	}
	got := <-probed
	if got.connected {
		t.Errorf("a client was still connected when the relay was closed; its request got %q, %v", got.response, got.readErr)
	}
	for _, line := range logs.lines() {
		if strings.Contains(line, "relay writer closed") {
			t.Errorf("a client handler reached the relay writer after it was closed: %s", line)
		}
	}
}
