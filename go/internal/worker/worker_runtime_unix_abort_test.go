// Go-only tests of the connection abort in
// mj-worker/src/worker_runtime/unix.rs (no Rust counterpart). Rust aborts a
// connection by dropping its task at an await, so nothing after that await
// runs; Go cancels the connection's context and each operation must check it
// before it writes relay state. Each test aborts the connection while it is
// inside one operation and checks that the relay is left as it was.

//go:build unix

package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// abortTestWaitTimeout bounds every wait for an observable state.
const abortTestWaitTimeout = 10 * time.Second

// awaitAbortCondition waits until ready reports true.
func awaitAbortCondition(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(abortTestWaitTimeout)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitGoroutineParkedIn waits until a goroutine is parked in a select with
// function (a "package.name(" fragment) on its stack: the observable state
// that a connection has reached the wait inside that function.
func awaitGoroutineParkedIn(t *testing.T, what string, function string) {
	t.Helper()
	buffer := make([]byte, 1<<20)
	awaitAbortCondition(t, what, func() bool {
		n := runtime.Stack(buffer, true)
		for n == len(buffer) {
			buffer = make([]byte, 2*len(buffer))
			n = runtime.Stack(buffer, true)
		}
		for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
			header, _, _ := strings.Cut(stack, "\n")
			if strings.Contains(header, "[select") && strings.Contains(stack, function) {
				return true
			}
		}
		return false
	})
}

// joinAbortedAcceptLoop waits for the aborted accept loop to return, which
// it does once every connection it served has stopped.
func joinAbortedAcceptLoop(t *testing.T, server preparationControlServer) {
	t.Helper()
	if err := testSupportWaitFor("the aborted accept loop", func() error {
		_, err := server.accept.Join(context.Background())
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// makeAbortTestFifo puts a FIFO at path. Opening it for reading blocks until
// a writer opens it, which holds a reader at a point the test can observe.
func makeAbortTestFifo(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// awaitFifoReader waits until something opens the FIFO at path for reading,
// and returns the write end it opened to observe that. The reader then waits
// in read until the write end is closed. A non-blocking open for writing
// fails with ENXIO while no reader has the FIFO open.
func awaitFifoReader(t *testing.T, what string, path string) *os.File {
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
	return writer
}

// relayReleaseCount is how many times the relay was released for a possible
// change, which is what wakes a controller's WaitForChange.
func relayReleaseCount(relay *RelayCell) uint64 {
	return relay.Releases().BorrowAndUpdate()
}

func observedOrdinal(relay *RelayCell) uint64 {
	observer := relay.Observe()
	defer observer.Unlock()
	return observer.LatestOrdinal()
}

func assertNoDispatchWake(t *testing.T, wake *dispatchWakeChannel) {
	t.Helper()
	select {
	case <-wake.receive():
		t.Fatal("the aborted connection woke dispatch")
	default:
	}
}

// A credential install aborted while it waits for the harness's write lock
// neither wakes dispatch nor releases the relay for a change: Rust drops it
// at that await, before the wake.
func TestAnAbortedCredentialInstallLeavesTheRelayAlone(t *testing.T) {
	temp := t.TempDir()
	relay := preparationTestRelay(t, temp)
	home := filepath.Join(temp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(home, "auth.json")
	if err := os.WriteFile(marker, requestsCodexLogin(t, "2026-09-25T20:00:00Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := core.CredentialWriteGuardAcquire(context.Background(), core.HarnessKindCodex, marker)
	if err != nil {
		t.Fatal(err)
	}
	heldReleased := false
	defer func() {
		if !heldReleased {
			held.Release()
		}
	}()
	wake := newDispatchWakeChannel()
	connection := defaultConnectionRuntime()
	connection.preparation = core.NewWatch(preparationSnapshot{})
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: CredentialEndpoint{
		Harness: core.HarnessKindCodex,
		Home:    home,
		Marker:  marker,
	}})
	server := startControlServer(t, temp, relay, wake, connection, credentials)
	server.request(t, "hello", preparationHello())
	observer := relay.Observe()
	identity := observer.loginIdentity
	observer.Unlock()

	incoming := requestsCodexLogin(t, "2026-09-25T21:00:00Z")
	runtimeUnixSend(t, server.conn, "install", core.RelayRequestInstallCredentials{
		Data: base64.StdEncoding.EncodeToString(incoming),
	})
	// The install holds the installation lock while it waits for the write
	// lock the test holds.
	awaitAbortCondition(t, "the install to take the installation lock", func() bool {
		if identity.state.installation.TryLock() {
			identity.state.installation.Unlock()
			return false
		}
		return true
	})
	releases, ordinal := relayReleaseCount(relay), observedOrdinal(relay)

	server.abort()
	held.Release()
	heldReleased = true
	joinAbortedAcceptLoop(t, server)

	if after := relayReleaseCount(relay); after != releases {
		t.Fatalf("the aborted install released the relay: release %d became %d", releases, after)
	}
	if after := observedOrdinal(relay); after != ordinal {
		t.Fatalf("the aborted install wrote to the relay: ordinal %d became %d", ordinal, after)
	}
	assertNoDispatchWake(t, wake)
}

// A background-task stop aborted while it waits for the ACP runtime, either
// for room to send the stop or for the stop's resolution, keeps the Claude
// stop the relay expects an acknowledgement for: Rust drops the request at
// that await and never calls ClaudeStopNotSent.
func TestAnAbortedBackgroundTaskStopKeepsItsPendingClaudeStop(t *testing.T) {
	for _, mode := range []string{"send", "resolution"} {
		t.Run(mode, func(t *testing.T) {
			temp := t.TempDir()
			relay := NewRelayCell(claudeRelayWithStoppableTask(t, temp))
			commands := newCommandChannel(1)
			if mode == "send" {
				// A command the runtime has not taken fills the channel.
				if err := commands.trySend(CommandRequestStopBackgroundTask{Resolved: make(chan error, 1)}); err != nil {
					t.Fatal(err)
				}
			}
			connection := defaultConnectionRuntime()
			connection.commands = commands
			connection.preparation = core.NewWatch(preparationSnapshot{})
			server := startControlServer(t, temp, relay, newDispatchWakeChannel(), connection,
				newSharedCredentials(credentialEndpointResult{err: errors.New("fixture has no credentials")}))
			server.request(t, "hello", preparationHello())

			runtimeUnixSend(t, server.conn, "stop", core.RelayRequestStopBackgroundTask{BackgroundTaskID: "air:4:root:sleeper"})
			if mode == "send" {
				awaitGoroutineParkedIn(t, "the stop to wait for room in the command channel", "worker.backgroundTaskStopResponse(")
			} else {
				command := testSupportWaitFor("the stop to reach the ACP runtime", func() CommandRequest {
					return <-commands.receiver()
				})
				if _, ok := command.(CommandRequestStopBackgroundTask); !ok {
					t.Fatalf("the runtime received %#v", command)
				}
				// The stop is never resolved.
				awaitGoroutineParkedIn(t, "the stop to wait for its resolution", "worker.awaitCommandResolution(")
			}
			observer := relay.Observe()
			pending := map[string]map[string]struct{}{}
			for session, stops := range observer.claudePendingStops {
				pending[session] = maps.Clone(stops)
			}
			observer.Unlock()
			if len(pending["root"]) != 1 {
				t.Fatalf("the stop did not expect an acknowledgement: %#v", pending)
			}
			ordinal := observedOrdinal(relay)

			server.abort()
			joinAbortedAcceptLoop(t, server)

			observer = relay.Observe()
			after := observer.claudePendingStops
			if !reflect.DeepEqual(after, pending) {
				observer.Unlock()
				t.Fatalf("the aborted stop forgot its Claude stop: %#v became %#v", pending, after)
			}
			observer.Unlock()
			if after := observedOrdinal(relay); after != ordinal {
				t.Fatalf("the aborted stop wrote to the relay: ordinal %d became %d", ordinal, after)
			}
		})
	}
}

// An Antigravity Stop aborted while it samples the summary row applies no
// baseline and does not release the relay: Rust drops it at the sample's
// await.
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
	connection.preparation = core.NewWatch(preparationSnapshot{})
	server := startControlServer(t, temp, relay, wake, connection,
		newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, home)))
	server.request(t, "hello", preparationHello())

	runtimeUnixSend(t, server.conn, "stop", core.RelayRequestAntigravityStop{
		ConversationID:    new(antigravityDispatchNative),
		FullyIdle:         new(false),
		TerminationReason: new("NO_TOOL_CALL"),
	})
	writer := awaitFifoReader(t, "the Stop to read the summary database", summary)
	writerClosed := false
	defer func() {
		if !writerClosed {
			_ = writer.Close()
		}
	}()
	releases, ordinal := relayReleaseCount(relay), observedOrdinal(relay)

	server.abort()
	joinAbortedAcceptLoop(t, server)
	// The abandoned read ends once the database it reads has ended.
	writerClosed = true
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	if after := relayReleaseCount(relay); after != releases {
		t.Fatalf("the aborted Stop released the relay: release %d became %d", releases, after)
	}
	if after := observedOrdinal(relay); after != ordinal {
		t.Fatalf("the aborted Stop wrote to the relay: ordinal %d became %d", ordinal, after)
	}
	assertNoDispatchWake(t, wake)
}

// An in-place harness restart aborted after the ACP runtime restarted the
// harness neither publishes the launch when aborted at the login read nor is
// recorded complete when aborted while publishing: Rust drops the request at
// each of those awaits, and its restart guard cancels the restart.
func TestAnAbortedInPlaceRestartIsNotPublishedOrRecordedComplete(t *testing.T) {
	_ = harnessinstall.InitializeFromParent()
	for _, mode := range []string{"login-read", "publishing"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			relay := preparationTestRelay(t, root)
			launchPath := filepath.Join(root, "launch.json")
			if err := os.WriteFile(launchPath, []byte("original-launch-json"), 0o600); err != nil {
				t.Fatal(err)
			}
			guard := relay.Lock()
			storeID := *guard.OperationalState().StoreID
			hold := guard.Handle(core.RelayRequestEnvelope{
				RequestID:       "hold",
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-op", ExpectedStoreID: storeID},
			})
			held := *guard.snapshot.InPlaceMoveHold
			guard.Unlock()
			if _, ok := hold.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("hold = %#v", hold.Body)
			}
			launch := launchConfig(root)
			launch.Cwd = root
			endpoint, endpointErr := credentialEndpoint(&launch)
			if endpointErr != nil {
				t.Fatal(endpointErr)
			}
			if err := os.WriteFile(endpoint.Marker, requestsCodexLogin(t, "2026-09-25T20:00:00Z"), 0o600); err != nil {
				t.Fatal(err)
			}
			commands := newCommandChannel(1)
			connection := defaultConnectionRuntime()
			connection.commands = commands
			connection.preparation = core.NewWatch(preparationSnapshot{})
			server := startControlServer(t, root, relay, newDispatchWakeChannel(), connection,
				newSharedCredentials(credentialEndpointResult{endpoint: endpoint}))
			server.request(t, "hello", preparationHello())
			observer := relay.Observe()
			identity := observer.loginIdentity
			observer.Unlock()

			runtimeUnixSend(t, server.conn, "restart", core.RelayRequestRestartHarnessInPlace{
				OperationID: "move-op", ExpectedStoreID: storeID, LaunchConfig: launch,
			})
			command := testSupportWaitFor("the restart to reach the ACP runtime", func() CommandRequest {
				return <-commands.receiver()
			})
			reload, ok := command.(CommandRequestReloadLaunchConfig)
			if !ok || reload.OnRestart == nil {
				t.Fatalf("the runtime received %#v", command)
			}
			gate := relay.preparationWriter
			gateHeld := false
			defer func() {
				if gateHeld {
					gate.mu.Unlock()
				}
			}()
			if mode == "login-read" {
				makeAbortTestFifo(t, endpoint.Marker)
			} else {
				// The restart names its publishing step under the gate, so
				// it waits there once its login read is done.
				gate.mu.Lock()
				gateHeld = true
			}
			if err := applyHarnessReloadTransition(relay, &taskMonitors{}, reload.OnRestart); err != nil {
				t.Fatal(err)
			}
			identity.observeFile(nil)
			reload.Resolved <- nil
			if reload.Leases != nil {
				reload.Leases.Release()
			}
			var writer *os.File
			if mode == "login-read" {
				writer = awaitFifoReader(t, "the restart to read the staged login", endpoint.Marker)
				defer func() {
					if writer != nil {
						_ = writer.Close()
					}
				}()
			} else {
				awaitAbortCondition(t, "the restart to read the staged login", func() bool {
					return identity.fileFingerprint() != nil
				})
			}
			ordinal := observedOrdinal(relay)

			server.abort()
			if mode == "login-read" {
				// The abandoned read ends once the login it reads has ended.
				err := writer.Close()
				writer = nil
				if err != nil {
					t.Fatal(err)
				}
			} else {
				gateHeld = false
				gate.mu.Unlock()
			}
			joinAbortedAcceptLoop(t, server)

			guard = relay.Lock()
			restarting := guard.inPlaceHarnessRestartInFlight
			after := guard.snapshot.InPlaceMoveHold
			guard.Unlock()
			if after == nil || !reflect.DeepEqual(*after, held) {
				t.Fatalf("the aborted restart changed the move hold: %#v became %#v", held, after)
			}
			if restarting != nil {
				t.Fatalf("the aborted restart is still in flight: %s", *restarting)
			}
			if after := observedOrdinal(relay); after != ordinal {
				t.Fatalf("the aborted restart wrote to the relay: ordinal %d became %d", ordinal, after)
			}
			if mode == "login-read" {
				if body, err := os.ReadFile(launchPath); err != nil || string(body) != "original-launch-json" {
					t.Fatalf("the aborted restart published its launch: %q, %v", body, err)
				}
				if _, err := os.Lstat(filepath.Join(root, currentGitSetup)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the aborted restart published its Git setup: %v", err)
				}
			}
		})
	}
}
