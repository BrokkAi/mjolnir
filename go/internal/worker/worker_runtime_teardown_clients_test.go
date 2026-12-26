//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
		err       error
	}
	probed := make(chan probe, 1)
	runDaemonTeardownTestHook = func(cell *RelayCell) {
		stream, err := core.ConnectLocalStream(filepath.Join(root, "control.sock"))
		if err != nil {
			// The accept task is gone: its clients were joined first.
			probed <- probe{}
			return
		}
		// Hold the writer so that closing the cell cannot finish, then ask the
		// still-connected client's handler for a relay read once the cell no
		// longer accepts work. The writer is let go before the reply is read,
		// so a handler that never answers cannot hold up the worker's exit,
		// and every way out of the probe reports to the test.
		release := make(chan struct{})
		var releaseOnce sync.Once
		letGo := func() { releaseOnce.Do(func() { close(release) }) }
		cell.WriteDetached(func(*DurableRelay) { <-release })
		go func() {
			result := probe{connected: true}
			defer func() { probed <- result }()
			defer stream.Close()
			defer letGo()
			deadline := time.Now().Add(ioTimeout)
			poll := time.NewTicker(time.Millisecond)
			defer poll.Stop()
			for {
				cell.writer.queue.mu.Lock()
				closed := cell.writer.queue.senderClosed
				cell.writer.queue.mu.Unlock()
				if closed {
					break
				}
				if time.Now().After(deadline) {
					result.err = errors.New("the relay cell was never closed")
					return
				}
				<-poll.C
			}
			frame, err := json.Marshal(core.RelayRequestEnvelope{
				RequestID:       "status-after-close",
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestStatus{},
			})
			if err != nil {
				result.err = err
				return
			}
			if err := stream.SetDeadline(deadline); err != nil {
				result.err = err
				return
			}
			if _, err := stream.Write(append(frame, '\n')); err != nil {
				result.err = err
				return
			}
			letGo()
			result.response, result.err = bufio.NewReader(stream).ReadString('\n')
		}()
	}
	t.Cleanup(func() { runDaemonTeardownTestHook = nil })

	err := RunDaemon(context.Background(), root, config)
	if err == nil {
		t.Fatal("a failed preparation must end the worker with an error")
	}
	got := <-probed
	if got.connected {
		t.Errorf("a client was still connected when the relay was closed; its request got %q, %v", got.response, got.err)
	}
	for _, line := range logs.lines() {
		if strings.Contains(line, "relay writer closed") {
			t.Errorf("a client handler reached the relay writer after it was closed: %s", line)
		}
	}
}
