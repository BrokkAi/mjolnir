//go:build unix

package worker

import (
	"context"
	"fmt"
	"os"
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

// Neither a stalled worker log read nor a stalled removal holds the worker's
// exit, and the abandoned request removes nothing once it resumes.
func TestStalledWorkerLogIODoesNotHoldWorkerExit(t *testing.T) {
	id := fmt.Sprintf("%032x", 1)
	for _, tc := range []struct {
		name    string
		data    string
		request core.RelayRequestWorkerLogReports
	}{
		{"page read", "bad", core.RelayRequestWorkerLogReports{Acknowledge: []string{}}},
		{"acknowledgement", "{}", core.RelayRequestWorkerLogReports{Acknowledge: []string{id}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !inOwnProcess(t) {
				return
			}
			root := t.TempDir()
			dir := filepath.Join(root, "worker-errors")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(dir, id+".json")
			if err := os.WriteFile(report, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			stalled, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			hook := sync.OnceFunc(func() { close(stalled); <-finish })
			workerLogIOHook.Store(&hook)
			defer workerLogIOHook.Store(nil)
			frames := make(chan connectionFrame)
			done := make(chan *connectionFrame, 1)
			go func() {
				_, interrupted := workerLogResponse(t.Context(), root, core.RelayRequestEnvelope{
					RequestID: "logs", ProtocolVersion: core.RelayProtocolVersion, Request: tc.request,
				}, tc.request, frames)
				done <- interrupted
			}()
			select {
			case <-stalled:
			case <-time.After(5 * time.Second):
				t.Fatal("the request did not reach the report")
			}
			close(frames)
			var interrupted *connectionFrame
			returnsWhileStalled(t, "worker log request and shutdown", release, func() {
				interrupted = <-done
				joinBlockingWork()
			})
			if interrupted == nil {
				t.Fatal("request lost the connection close")
			}
			release()
			awaitNoGoroutineIn(t, "the abandoned request to end", "worker.workerLogReports(")
			if _, err := os.Stat(report); err != nil {
				t.Fatalf("an abandoned request removed a report: %v", err)
			}
		})
	}
}
