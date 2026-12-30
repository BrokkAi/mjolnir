// Port of the quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests that serve one relay connection: a request_quiesce
// races project memory writes, pipelined input, and a closed admission.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// quiesceConnection is one served connection of a relay: the client end, the
// serving task, and what aborts it (Rust: the task's JoinHandle).
type quiesceConnection struct {
	client *testStreamConn
	reader *bufio.Reader
	task   *core.JoinHandle[error]
	abort  context.CancelFunc
}

// quiesceServe serves a new connection of relay with runtime and the shared
// "no login" credentials.
func quiesceServe(t *testing.T, relay *RelayCell, runtime connectionRuntime) *quiesceConnection {
	t.Helper()
	client, server := runtimeUnixStreamPair(t)
	return quiesceServeOn(t, relay, runtime, client, server)
}

// quiesceServeOn serves server, whose peer is client.
func quiesceServeOn(t *testing.T, relay *RelayCell, runtime connectionRuntime, client, server *testStreamConn) *quiesceConnection {
	t.Helper()
	ctx, abort := context.WithCancel(context.Background())
	task := core.Spawn(func() error {
		return serveClientWithSharedCredentials(ctx, server, relay, newDispatchWakeChannel(),
			newSharedCredentials(credentialEndpointResult{err: errors.New("no login")}), runtime, make(chan error, 1))
	})
	t.Cleanup(func() {
		abort()
		_, _ = task.Join(context.Background())
	})
	return &quiesceConnection{client: client, reader: bufio.NewReader(client), task: task, abort: abort}
}

// quiesceFrame is one request line.
func quiesceFrame(requestID string, request core.RelayRequest) []byte {
	encoded, err := json.Marshal(core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	})
	if err != nil {
		panic(err)
	}
	return append(encoded, '\n')
}

// quiesceRoundTrip writes one request frame and reads its response line; it
// is safe to call from a goroutine other than the test's.
func quiesceRoundTrip(conn net.Conn, reader *bufio.Reader, frame []byte) (core.RelayResponseEnvelope, error) {
	var response core.RelayResponseEnvelope
	if _, err := conn.Write(frame); err != nil {
		return response, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(ioTimeout)); err != nil {
		return response, err
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return response, fmt.Errorf("read a response: %w", err)
	}
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		return response, fmt.Errorf("decode %s: %w", line, err)
	}
	return response, nil
}

// exchange sends one request and reads its response.
func (c *quiesceConnection) exchange(requestID string, request core.RelayRequest) (core.RelayResponseEnvelope, error) {
	return quiesceRoundTrip(c.client, c.reader, quiesceFrame(requestID, request))
}

// quiesceExchanged is a response read by a goroutine.
type quiesceExchanged struct {
	response core.RelayResponseEnvelope
	err      error
}

// exchangeLater runs exchange on its own goroutine.
func (c *quiesceConnection) exchangeLater(requestID string, request core.RelayRequest) <-chan quiesceExchanged {
	result := make(chan quiesceExchanged, 1)
	go func() {
		response, err := c.exchange(requestID, request)
		result <- quiesceExchanged{response, err}
	}()
	return result
}

// quiesceWithin receives from result, failing the test after limit.
func quiesceWithin[T any](t *testing.T, limit time.Duration, result <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(limit):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// quiesceJoined waits for the serving task to end and returns its result.
func quiesceJoined(t *testing.T, limit time.Duration, task *core.JoinHandle[error], what string) error {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(limit):
		t.Fatalf("timed out waiting for %s", what)
	}
	result, err := task.Join(context.Background())
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return result
}

func quiesceNeverSuspendRequest(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a suspend request was recorded")
	}
}

func TestQuiescenceProjectMemorySpoilsCutBeforeAndDuringWrite(t *testing.T) {
	for _, readyFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("ready_first=%v", readyFirst), func(t *testing.T) {
			root := t.TempDir()
			relay := preparationTestRelay(t, root)
			t.Cleanup(relay.Close)
			memoryRoot := filepath.Join(root, "memory")
			baselineRoot := filepath.Join(root, "baseline")
			if err := os.MkdirAll(memoryRoot, 0o777); err != nil {
				t.Fatal(err)
			}
			endpoint := newProjectMemoryEndpoint(&core.ProjectMemoryLaunchConfig{
				ProjectKey:      "test",
				Root:            memoryRoot,
				BaselineRoot:    baselineRoot,
				RepositoryRoots: map[string]string{},
			})
			release := make(chan error, 2)
			block := &projectMemoryIoBlock{started: make(chan struct{}, 1), release: release}
			if !readyFirst {
				endpoint.ioBlock = block
			}
			var prior *core.RelayCursor
			if readyFirst {
				cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
				prior = &cut
			}
			runtime := defaultConnectionRuntime()
			runtime.projectMemory = endpoint
			connection := quiesceServe(t, relay, runtime)
			wire, err := core.ProjectMemoryWireTreeEncode(
				core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "saved"}}, core.RelayProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			write := connection.exchangeLater("memory", core.RelayRequestInstallProjectMemorySnapshot{Snapshot: wire})
			var cut core.RelayCursor
			if prior != nil {
				cut = *prior
			} else {
				runtimeRelayNotified(t, block.started, "the project memory write to start")
				cut = RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
				_, receiver := newRuntimeEventChannel(1)
				attempt := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
					return tryAcceptQuiesce(guard, receiver.gate, relay.mutationGate, quiesceTestRequest(root, "barrier-1", cut))
				})
				if !attempt.drainMore {
					t.Fatalf("a write in flight must be waited for: %#v", attempt)
				}
				select {
				case <-write:
					t.Fatal("the write finished while it was blocked")
				case <-time.After(50 * time.Millisecond):
				}
				release <- nil
			}
			answer := quiesceWithin(t, 5*time.Second, write, "the project memory write")
			if answer.err != nil {
				t.Fatal(answer.err)
			}
			if ok, isOk := answer.response.Body.(core.RelayResponseBodyOk); !isOk {
				t.Fatalf("%#v", answer.response.Body)
			} else if _, installed := ok.Payload.(core.RelayResponsePayloadProjectMemorySnapshotInstalled); !installed {
				t.Fatalf("%#v", ok.Payload)
			}
			if saved, err := os.ReadFile(filepath.Join(memoryRoot, "MEMORY.md")); err != nil || string(saved) != "saved" {
				t.Fatalf("MEMORY.md = %q, %v", saved, err)
			}
			response, err := connection.exchange("quiesce", quiesceTestRequest(root, "barrier-1", cut))
			if err != nil {
				t.Fatal(err)
			}
			if !quiesceInvalidState(response.Body) {
				t.Fatalf("a cut spoiled by the write was accepted: %#v", response.Body)
			}
			quiesceNeverSuspendRequest(t, root)
			if err := connection.client.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if err := quiesceJoined(t, 5*time.Second, connection.task, "the connection"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQuiescencePipelinedInputCancelsDrainingInBothPaths(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%v", running), func(t *testing.T) {
			root := t.TempDir()
			relay := preparationTestRelay(t, root)
			t.Cleanup(relay.Close)
			cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
			mutation := relay.mutationGate.tryEnter()
			if mutation == nil {
				t.Fatal("the mutation gate refused an admission")
			}
			quiesce := newQuiesceQueue()
			commands := newCommandChannel(1)
			var coordinator *core.JoinHandle[coordinatorResult]
			stopCoordinator := func() {}
			snapshot := preparationSnapshot{}
			if running {
				events, received := newRuntimeEventChannel(4)
				wakes := newDispatchWakeChannel()
				shells := NewUserShellRegistry(root, map[string]string{}, events)
				ctx, cancel := context.WithCancel(context.Background())
				stopCoordinator = cancel
				coordinator = core.Spawn(func() coordinatorResult {
					accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
						&taskMonitors{}, nil, nil, nil, nil, nil, quiesce, newCancellationToken())
					return coordinatorResult{accepted: accepted, err: err}
				})
				snapshot = preparationSnapshot{
					state: core.HarnessPreparationStarted{},
					services: &preparedConnectionServices{
						commands: commands,
						reviewer: &reviewCapture{
							SessionID:             "test",
							Cwd:                   root,
							AdditionalDirectories: []string{},
							PrimaryRelay:          relay,
						},
						quiesce: quiesce,
					},
				}
			}
			defer stopCoordinator()
			runtime := defaultConnectionRuntime()
			runtime.preparation = async.NewWatchCell(snapshot)
			connection := quiesceServe(t, relay, runtime)
			frames := append(quiesceFrame("quiesce", quiesceTestRequest(root, "barrier-1", cut)), "{}\n"...)
			if _, err := connection.client.Write(frames); err != nil {
				t.Fatal(err)
			}
			connection.client.Close()
			err := quiesceJoined(t, 2*time.Second, connection.task, "the connection")
			if err == nil || !strings.Contains(err.Error(), "before the request_quiesce response") {
				t.Fatalf("the connection ended with %v", err)
			}
			mutation.release()
			if coordinator != nil {
				// The closed reply receiver must not permit a delayed stop.
				time.Sleep(100 * time.Millisecond)
				stopCoordinator()
				if _, err := coordinator.Join(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			quiesceNeverSuspendRequest(t, root)
			if relay.quiesceShutdown.acceptedRequest() != nil {
				t.Fatal("a quiescence of a closed connection was accepted")
			}
		})
	}
}

func TestQuiescenceClosedAdmissionRejectsSocketWithoutStopRequest(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
		t.Fatalf("a closed shutdown reported %#v", accepted)
	}
	connection := quiesceServe(t, relay, defaultConnectionRuntime())
	answer, err := connection.exchange("quiesce", quiesceTestRequest(root, "barrier-1", cut))
	if err != nil {
		t.Fatal(err)
	}
	failure, isError := answer.Body.(core.RelayResponseBodyError)
	if !isError || failure.Error.Code != core.RelayErrorCodeInvalidState || failure.Error.Message != "worker is shutting down" {
		t.Fatalf("%#v", answer.Body)
	}
	quiesceNeverSuspendRequest(t, root)
	if err := connection.client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := quiesceJoined(t, 5*time.Second, connection.task, "the connection"); err != nil {
		t.Fatal(err)
	}
}
