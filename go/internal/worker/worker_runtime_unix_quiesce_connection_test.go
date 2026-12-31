// Port of the quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests that serve one relay connection: a request_quiesce
// races project memory writes, pipelined input, and a closed admission.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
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

func openIdleSuspendTestRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	if err := RelayWriteValue(relay, func(guard *DurableRelay) error {
		if _, err := guard.RecordObservation(core.RelayObservationSessionOpened{
			NativeSessionID: "native",
			Resumed:         true,
		}); err != nil {
			return err
		}
		_, err := guard.RecordObservation(core.RelayObservationSessionConfigured{
			ConfigOptions: []acpschema.SessionConfigOption{},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return relay
}

func makeReadySuspendBarrier(t *testing.T, relay *RelayCell, commandID string) core.RelayCursor {
	t.Helper()
	type readyResult struct {
		cut core.RelayCursor
		err error
	}
	res := RelayWriteValue(relay, func(guard *DurableRelay) readyResult {
		claims, err := guard.ClaimPendingCommands(true)
		if err != nil {
			return readyResult{err: err}
		}
		found := false
		for _, claim := range claims {
			if claim.CommandID == commandID {
				found = true
				break
			}
		}
		if !found {
			return readyResult{err: fmt.Errorf("barrier %s was not claimed: %#v", commandID, claims)}
		}
		if _, err := guard.RecordCheckpointReady(commandID); err != nil {
			return readyResult{err: err}
		}
		ready := guard.OperationalState().CheckpointReady
		if ready == nil {
			return readyResult{err: errors.New("checkpoint ready cursor missing")}
		}
		return readyResult{cut: *ready}
	})
	if res.err != nil {
		t.Fatal(res.err)
	}
	return res.cut
}

func expectSuspendReservationAccepted(t *testing.T, body core.RelayResponseBody) {
	t.Helper()
	okBody, isOk := body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("ReserveSuspendIdle body = %#v", body)
	}
	payload, isSuspend := okBody.Payload.(core.RelayResponsePayloadSuspendReservation)
	if !isSuspend || payload.Ordinal == nil || payload.Refused != nil {
		t.Fatalf("ReserveSuspendIdle payload = %#v, want accepted", okBody.Payload)
	}
}

func expectTransferResult(t *testing.T, body core.RelayResponseBody) core.ProjectMemoryTransferResult {
	t.Helper()
	okBody, isOk := body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("project-memory transfer body = %#v", body)
	}
	payload, isTransfer := okBody.Payload.(core.RelayResponsePayloadProjectMemoryTransfer)
	if !isTransfer {
		t.Fatalf("project-memory transfer payload = %#v", okBody.Payload)
	}
	return payload.Result
}

func TestTurnMemorySerializesAgainstSuspendReservation(t *testing.T) {
	setupMemory := func(t *testing.T, root string) (string, projectMemoryEndpoint) {
		t.Helper()
		memoryRoot := filepath.Join(root, "memory")
		baselineRoot := filepath.Join(root, "baseline")
		if err := os.MkdirAll(memoryRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(memoryRoot, "MEMORY.md"), []byte("initial"), 0o600); err != nil {
			t.Fatal(err)
		}
		return memoryRoot, newProjectMemoryEndpoint(&core.ProjectMemoryLaunchConfig{
			ProjectKey:      "test",
			Root:            memoryRoot,
			BaselineRoot:    baselineRoot,
			RepositoryRoots: map[string]string{},
		})
	}

	t.Run("pre_reservation_abandoned_manifest_drains_at_quiesce_without_spoiling", func(t *testing.T) {
		root := t.TempDir()
		relay := openIdleSuspendTestRelay(t, root)
		_, endpoint := setupMemory(t, root)

		release := make(chan error, 2)
		var releasedOnce bool
		t.Cleanup(func() {
			if !releasedOnce {
				select {
				case release <- nil:
				default:
				}
			}
		})
		block := &projectMemoryIoBlock{started: make(chan struct{}, 1), release: release}
		blockedRuntime := defaultConnectionRuntime()
		blockedRuntime.projectMemory = endpoint
		blockedRuntime.projectMemory.ioBlock = block
		bulkConn := quiesceServe(t, relay, blockedRuntime)

		empty := core.ProjectMemorySnapshot{}
		manifestReq := core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionBeginTurnManifest{
				HeadVersion: empty.Version(),
			},
		}
		if _, err := bulkConn.client.Write(quiesceFrame("manifest-1", manifestReq)); err != nil {
			t.Fatal(err)
		}
		runtimeRelayNotified(t, block.started, "the turn-memory manifest write to start")
		// Abort the turn-memory client while its worker-side I/O is still blocked.
		bulkConn.abort()

		// ReserveSuspendIdle must succeed immediately without waiting for I/O.
		suspendConn := quiesceServe(t, relay, defaultConnectionRuntime())
		reserveResp, err := suspendConn.exchange("reserve-1", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, reserveResp.Body)
		cut := makeReadySuspendBarrier(t, relay, "suspend-1")

		// ConfirmIdle succeeds before the abandoned manifest finishes.
		confirmBefore, err := suspendConn.exchange("confirm-before", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, confirmBefore.Body)

		// Quiesce must drain the in-flight mutation and record no REQUEST yet.
		quiesceReq := quiesceTestRequest(root, "suspend-1", cut)
		quiesceReq.IdleSuspend = true
		_, receiver := newRuntimeEventChannel(1)
		attempt := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
			return tryAcceptQuiesce(guard, receiver.gate, relay.mutationGate, quiesceReq)
		})
		if !attempt.drainMore {
			t.Fatalf("quiesce while turn-memory mutation is in flight = %#v, want drainMore", attempt)
		}
		quiesceNeverSuspendRequest(t, root)

		// Disconnect a real quiesce connection while draining; releasing I/O
		// afterward must not publish a delayed REQUEST.
		prepRuntime := defaultConnectionRuntime()
		prepRuntime.preparation = async.NewWatchCell(preparationSnapshot{
			state: core.HarnessPreparationPreparing{Step: "test"},
		})
		abortedQuiesce := quiesceServe(t, relay, prepRuntime)
		if _, err := abortedQuiesce.client.Write(quiesceFrame("quiesce-abort", quiesceReq)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		abortedQuiesce.client.Close()
		if err := quiesceJoined(t, 5*time.Second, abortedQuiesce.task, "aborted quiesce connection"); err != nil {
			t.Fatal(err)
		}

		// Finish the abandoned turn-memory mutation and synchronize with the
		// relay writer so its detached release has run.
		releasedOnce = true
		release <- nil
		if err := quiesceJoined(t, 5*time.Second, bulkConn.task, "aborted manifest connection"); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		relay.Write(func(*DurableRelay) {})
		quiesceNeverSuspendRequest(t, root)

		// ConfirmIdle still succeeds after the pre-reservation turn-memory write finishes.
		confirmAfter, err := suspendConn.exchange("confirm-after", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, confirmAfter.Body)

		// Now that the mutation finished, the gate is drained, IdleSuspend
		// quiesce precheck passes on the unspoiled cut, and checked quiesce
		// accepts and closes the gate.
		type quiesceAfter struct {
			precheck *core.RelayResponseBody
			inFlight int
			answer   core.RelayResponseBody
			accepted *core.SuspendRequest
			quiesced bool
		}
		after := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAfter {
			precheck := quiescePrecheck(guard, quiesceReq, nil)
			relay.mutationGate.mu.Lock()
			inFlight := relay.mutationGate.inFlight
			relay.mutationGate.mu.Unlock()
			if precheck != nil || inFlight != 0 {
				return quiesceAfter{precheck: precheck, inFlight: inFlight}
			}
			answer, accepted := acceptCheckedQuiesce(guard, quiesceReq, func(closed bool) {
				relay.mutationGate.mu.Lock()
				relay.mutationGate.quiesced = closed
				relay.mutationGate.mu.Unlock()
			}, func(_ string, req core.RelayRequestRequestQuiesce, fence func(bool)) (*core.SuspendRequest, error) {
				fence(true)
				return &core.SuspendRequest{
					Operation:     req.Operation,
					Checkout:      req.Checkout,
					ChildSessions: req.ChildSessions,
				}, nil
			})
			return quiesceAfter{answer: answer, accepted: accepted, quiesced: guard.isQuiesced()}
		})
		if after.precheck != nil || after.inFlight != 0 || after.accepted == nil || !after.quiesced {
			t.Fatalf("quiesce after drain = %#v, want drained and accepted", after)
		}
		if okBody, isOk := after.answer.(core.RelayResponseBodyOk); !isOk {
			t.Fatalf("quiesce answer = %#v", after.answer)
		} else if _, isAccepted := okBody.Payload.(core.RelayResponsePayloadQuiesceAccepted); !isAccepted {
			t.Fatalf("quiesce payload = %#v", okBody.Payload)
		}
	})

	t.Run("post_reservation_turn_memory_declined_busy_without_io_or_spoil", func(t *testing.T) {
		root := t.TempDir()
		relay := openIdleSuspendTestRelay(t, root)
		memoryRoot, endpoint := setupMemory(t, root)

		// Stage both a DeliverDelta upload (from a real BeginTurnManifest) and
		// a legacy Deliver upload before reserving suspend.
		baseRuntime := defaultConnectionRuntime()
		baseRuntime.projectMemory = endpoint
		deltaConn := quiesceServe(t, relay, baseRuntime)
		deliverConn := quiesceServe(t, relay, baseRuntime)

		empty := core.ProjectMemorySnapshot{}
		startResp, err := deltaConn.exchange("manifest-pre", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: empty.Version()},
		})
		if err != nil {
			t.Fatal(err)
		}
		started, ok := expectTransferResult(t, startResp.Body).(core.ProjectMemoryTransferResultSnapshotStarted)
		if !ok {
			t.Fatalf("manifest start = %#v", startResp.Body)
		}
		var manifestBytes []byte
		for offset := uint64(0); ; {
			pageResp, err := deltaConn.exchange(fmt.Sprintf("page-%d", offset), core.RelayRequestProjectMemoryTransfer{
				Action: core.ProjectMemoryTransferActionReadSnapshotPage{TransferID: started.TransferID, Offset: offset},
			})
			if err != nil {
				t.Fatal(err)
			}
			page, ok := expectTransferResult(t, pageResp.Body).(core.ProjectMemoryTransferResultSnapshotPage)
			if !ok {
				t.Fatalf("manifest page = %#v", pageResp.Body)
			}
			chunk, err := base64.StdEncoding.DecodeString(page.Chunk)
			if err != nil {
				t.Fatal(err)
			}
			manifestBytes = append(manifestBytes, chunk...)
			if page.Complete {
				break
			}
			offset = page.NextOffset
		}
		var manifest core.ProjectMemoryTurnManifest
		if err := core.DecodeGzipJSON(manifestBytes, &manifest); err != nil {
			t.Fatal(err)
		}

		updated := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "from-turn-sync"}}
		deltaPayload, err := core.EncodeGzipJSON(core.ProjectMemoryDeliverDelta{
			Manifest: updated.Manifest(),
			Blobs:    updated.ContentBlobs(),
		})
		if err != nil {
			t.Fatal(err)
		}
		stageUpload := func(conn *quiesceConnection, prefix string, kind core.ProjectMemoryUploadKind, raw []byte) uint64 {
			t.Helper()
			beginResp, err := conn.exchange(prefix+"-begin", core.RelayRequestProjectMemoryTransfer{
				Action: core.ProjectMemoryTransferActionBeginUpload{Kind: kind, TotalBytes: uint64(len(raw))},
			})
			if err != nil {
				t.Fatal(err)
			}
			up, ok := expectTransferResult(t, beginResp.Body).(core.ProjectMemoryTransferResultUploadStarted)
			if !ok {
				t.Fatalf("begin upload = %#v", beginResp.Body)
			}
			appendResp, err := conn.exchange(prefix+"-append", core.RelayRequestProjectMemoryTransfer{
				Action: core.ProjectMemoryTransferActionAppendUpload{
					TransferID: up.TransferID,
					Offset:     0,
					Chunk:      base64.StdEncoding.EncodeToString(raw),
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := expectTransferResult(t, appendResp.Body).(core.ProjectMemoryTransferResultUploadProgress); !ok {
				t.Fatalf("append upload = %#v", appendResp.Body)
			}
			return up.TransferID
		}
		deltaUploadID := stageUpload(deltaConn, "delta", core.ProjectMemoryUploadKindDeliverDelta{
			ID:      manifest.ID,
			Version: updated.Version(),
		}, deltaPayload)

		wireTree, err := core.ProjectMemoryWireTreeEncode(updated, core.RelayProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		wireBytes, err := core.SerdeJSON(wireTree)
		if err != nil {
			t.Fatal(err)
		}
		deliverUploadID := stageUpload(deliverConn, "deliver", core.ProjectMemoryUploadKindDeliver{
			ID:      manifest.ID,
			Version: updated.Version(),
		}, wireBytes)

		// Now reserve suspend (still queued, before Ready).
		suspendConn := quiesceServe(t, relay, defaultConnectionRuntime())
		reserveResp, err := suspendConn.exchange("reserve-1", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, reserveResp.Body)

		// Clear any prior ioRequested signal before testing late requests.
		select {
		case <-endpoint.ioRequested:
		default:
		}
		lateConn := quiesceServe(t, relay, baseRuntime)

		// Even while queued before Ready, late BeginTurnManifest is declined as Busy without I/O.
		queuedResp, err := lateConn.exchange("late-queued", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: empty.Version()},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := expectTransferResult(t, queuedResp.Body).(core.ProjectMemoryTransferResultBusy); !ok {
			t.Fatalf("late BeginTurnManifest while queued = %#v, want Busy", queuedResp.Body)
		}

		// Mark Ready and verify BeginTurnManifest, BeginTurnSnapshot, Deliver, and DeliverDelta.
		_ = makeReadySuspendBarrier(t, relay, "suspend-1")

		for name, action := range map[string]core.ProjectMemoryTransferAction{
			"manifest": core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: empty.Version()},
			"snapshot": core.ProjectMemoryTransferActionBeginTurnSnapshot{HeadVersion: empty.Version()},
		} {
			resp, err := lateConn.exchange("late-"+name, core.RelayRequestProjectMemoryTransfer{Action: action})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := expectTransferResult(t, resp.Body).(core.ProjectMemoryTransferResultBusy); !ok {
				t.Fatalf("late %s = %#v, want Busy", name, resp.Body)
			}
		}

		// Late Deliver CommitUpload returns Delivered{Busy} and consumes the upload.
		deliverResp, err := deliverConn.exchange("commit-deliver", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionCommitUpload{TransferID: deliverUploadID},
		})
		if err != nil {
			t.Fatal(err)
		}
		delivered, ok := expectTransferResult(t, deliverResp.Body).(core.ProjectMemoryTransferResultDelivered)
		if !ok || delivered.Outcome != core.ProjectMemoryDeliveryOutcomeBusy {
			t.Fatalf("late Deliver CommitUpload = %#v, want Delivered{Busy}", deliverResp.Body)
		}

		// Late DeliverDelta CommitUpload returns Delivered{Busy} and spends frozenTurn.
		deltaResp, err := deltaConn.exchange("commit-delta", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionCommitUpload{TransferID: deltaUploadID},
		})
		if err != nil {
			t.Fatal(err)
		}
		deltaDelivered, ok := expectTransferResult(t, deltaResp.Body).(core.ProjectMemoryTransferResultDelivered)
		if !ok || deltaDelivered.Outcome != core.ProjectMemoryDeliveryOutcomeBusy {
			t.Fatalf("late DeliverDelta CommitUpload = %#v, want Delivered{Busy}", deltaResp.Body)
		}

		// No disk I/O occurred for any of the declined requests, MEMORY.md is
		// untouched, and ConfirmIdle still succeeds cleanly.
		select {
		case <-endpoint.ioRequested:
			t.Fatal("declined turn-memory request entered project-memory I/O")
		default:
		}
		if saved, err := os.ReadFile(filepath.Join(memoryRoot, "MEMORY.md")); err != nil || string(saved) != "initial" {
			t.Fatalf("MEMORY.md = %q, %v; want untouched initial", saved, err)
		}
		confirm, err := suspendConn.exchange("confirm-1", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, confirm.Body)

		// Verify the declined Deliver and DeliverDelta commits consumed their
		// active upload and spent frozenTurn snapshot.
		blobsAfter, err := deltaConn.exchange("blobs-after-busy", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionReadTurnBlobs{ID: manifest.ID, Digests: []string{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, isErr := blobsAfter.Body.(core.RelayResponseBodyError); !isErr {
			t.Fatalf("ReadTurnBlobs after Busy DeliverDelta = %#v, want error", blobsAfter.Body)
		}
		deliverAgain, err := deliverConn.exchange("commit-deliver-again", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionCommitUpload{TransferID: deliverUploadID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, isErr := deliverAgain.Body.(core.RelayResponseBodyError); !isErr {
			t.Fatalf("second Deliver CommitUpload after Busy = %#v, want error", deliverAgain.Body)
		}
	})

	t.Run("late_install_still_spoils_suspend_reservation", func(t *testing.T) {
		root := t.TempDir()
		relay := openIdleSuspendTestRelay(t, root)
		memoryRoot, endpoint := setupMemory(t, root)

		suspendConn := quiesceServe(t, relay, defaultConnectionRuntime())
		reserveResp, err := suspendConn.exchange("reserve-1", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, reserveResp.Body)
		_ = makeReadySuspendBarrier(t, relay, "suspend-1")

		installRuntime := defaultConnectionRuntime()
		installRuntime.projectMemory = endpoint
		installConn := quiesceServe(t, relay, installRuntime)
		wire, err := core.ProjectMemoryWireTreeEncode(
			core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "installed"}}, core.RelayProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		installResp, err := installConn.exchange("install-1", core.RelayRequestInstallProjectMemorySnapshot{Snapshot: wire})
		if err != nil {
			t.Fatal(err)
		}
		if okBody, isOk := installResp.Body.(core.RelayResponseBodyOk); !isOk {
			t.Fatalf("install body = %#v", installResp.Body)
		} else if _, installed := okBody.Payload.(core.RelayResponsePayloadProjectMemorySnapshotInstalled); !installed {
			t.Fatalf("install payload = %#v", okBody.Payload)
		}
		if saved, err := os.ReadFile(filepath.Join(memoryRoot, "MEMORY.md")); err != nil || string(saved) != "installed" {
			t.Fatalf("MEMORY.md = %q, %v", saved, err)
		}
		relay.Write(func(*DurableRelay) {})

		confirm, err := suspendConn.exchange("confirm-after-install", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		okBody, isOk := confirm.Body.(core.RelayResponseBodyOk)
		if !isOk {
			t.Fatalf("confirm body = %#v", confirm.Body)
		}
		payload, isSuspend := okBody.Payload.(core.RelayResponsePayloadSuspendReservation)
		if !isSuspend || payload.Refused == nil || payload.Ordinal != nil {
			t.Fatalf("confirm after late InstallProjectMemorySnapshot = %#v, want refused", okBody.Payload)
		}
	})

	t.Run("cancelled_suspend_replaced_by_ordinary_barrier_is_still_spoiled", func(t *testing.T) {
		root := t.TempDir()
		relay := openIdleSuspendTestRelay(t, root)
		_, endpoint := setupMemory(t, root)

		release := make(chan error, 2)
		var releasedOnce bool
		t.Cleanup(func() {
			if !releasedOnce {
				select {
				case release <- nil:
				default:
				}
			}
		})
		block := &projectMemoryIoBlock{started: make(chan struct{}, 1), release: release}
		blockedRuntime := defaultConnectionRuntime()
		blockedRuntime.projectMemory = endpoint
		blockedRuntime.projectMemory.ioBlock = block
		bulkConn := quiesceServe(t, relay, blockedRuntime)

		empty := core.ProjectMemorySnapshot{}
		if _, err := bulkConn.client.Write(quiesceFrame("manifest-1", core.RelayRequestProjectMemoryTransfer{
			Action: core.ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: empty.Version()},
		})); err != nil {
			t.Fatal(err)
		}
		runtimeRelayNotified(t, block.started, "the turn-memory manifest write to start")
		bulkConn.abort()

		// Reserve suspend, mark Ready, then cancel it by disconnecting its owner.
		suspendConn := quiesceServe(t, relay, defaultConnectionRuntime())
		reserveResp, err := suspendConn.exchange("reserve-1", core.RelayRequestReserveSuspendIdle{CommandID: "suspend-1"})
		if err != nil {
			t.Fatal(err)
		}
		expectSuspendReservationAccepted(t, reserveResp.Body)
		_ = makeReadySuspendBarrier(t, relay, "suspend-1")
		suspendConn.client.Close()
		if err := quiesceJoined(t, 5*time.Second, suspendConn.task, "cancelled suspend connection"); err != nil {
			t.Fatal(err)
		}

		// Replace with an ordinary checkpoint barrier while the pre-reservation
		// turn-memory mutation is still in flight.
		ordinaryCut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor {
			return readyCheckpoint(guard, "ordinary-2")
		})

		releasedOnce = true
		release <- nil
		if err := quiesceJoined(t, 5*time.Second, bulkConn.task, "aborted manifest connection"); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		relay.Write(func(*DurableRelay) {})

		// The ordinary barrier must still be spoiled by the finishing mutation.
		quiesceConn := quiesceServe(t, relay, defaultConnectionRuntime())
		response, err := quiesceConn.exchange("quiesce-ordinary", quiesceTestRequest(root, "ordinary-2", ordinaryCut))
		if err != nil {
			t.Fatal(err)
		}
		if !quiesceInvalidState(response.Body) {
			t.Fatalf("ordinary barrier after cancelled suspend was not spoiled: %#v", response.Body)
		}
		quiesceNeverSuspendRequest(t, root)
	})
}
