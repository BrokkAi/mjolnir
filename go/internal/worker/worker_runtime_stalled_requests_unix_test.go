//go:build unix

package worker

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// #2431: the request returned but runtime shutdown still joined the read.
func TestStalledProjectMemoryReadDoesNotHoldWorkerExit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	gate := &projectMemoryPermit{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, finish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runSerializedProjectMemoryIO(ctx, gate, false, func() (struct{}, error) {
			close(started)
			<-finish
			return struct{}{}, nil
		})
	}()
	<-started
	cancel()
	returnsWhileStalled(t, "project memory request and shutdown", release, func() {
		<-done
		joinBlockingWork()
	})
	release()
	wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := gate.acquire(wait, nil); err != nil {
		t.Fatalf("read did not release the project memory permit: %v", err)
	}
	gate.release()
}

// #2431: a disconnected scan joined a stalled launch file read.
func TestStalledKeepS3ScanDoesNotHoldWorkerExit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	root := t.TempDir()
	relay := runtimeRelayCell(t, root, "fixture")
	_, awaitReader := testStalledRead(t, filepath.Join(root, runtimeReloadLayout().settings))
	frames := make(chan connectionFrame)
	done := make(chan *connectionFrame, 1)
	go func() {
		_, interrupted := keepS3Response(t.Context(), relay, core.RelayRequestEnvelope{
			RequestID: "scan", ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestKeepS3Scan{},
		}, frames)
		done <- interrupted
	}()
	writer := awaitReader()
	release := sync.OnceFunc(func() { _ = writer.Close() })
	defer release()
	close(frames)
	var interrupted *connectionFrame
	returnsWhileStalled(t, "keep scan and shutdown", release, func() {
		interrupted = <-done
		joinBlockingWork()
	})
	if interrupted == nil {
		t.Fatal("scan lost the connection close")
	}
}
