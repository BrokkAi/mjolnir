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
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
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

// goroutineStacks returns the stack of every goroutine as text, one string
// each, reusing buffer between calls.
func goroutineStacks(buffer *[]byte) []string {
	n := runtime.Stack(*buffer, true)
	for n == len(*buffer) {
		*buffer = make([]byte, 2*len(*buffer))
		n = runtime.Stack(*buffer, true)
	}
	return strings.Split(string((*buffer)[:n]), "\n\n")
}

// awaitGoroutineParkedIn waits until a goroutine is parked in a select with
// function (a "package.name(" fragment) and every fragment of within on its
// stack: the observable state that a connection has reached the wait inside
// that function.
func awaitGoroutineParkedIn(t *testing.T, what string, function string, within ...string) {
	t.Helper()
	buffer := make([]byte, 1<<20)
	awaitAbortCondition(t, what, func() bool {
		for _, stack := range goroutineStacks(&buffer) {
			header, _, _ := strings.Cut(stack, "\n")
			if !strings.Contains(header, "[select") || !strings.Contains(stack, function) {
				continue
			}
			if !slices.ContainsFunc(within, func(fragment string) bool { return !strings.Contains(stack, fragment) }) {
				return true
			}
		}
		return false
	})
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

// relayReleaseCount is how many times the relay was released for a possible
// change, which is what wakes a controller's WaitForChange.
func relayReleaseCount(relay *RelayCell) uint64 {
	return relay.Releases().BorrowAndUpdate()
}

func observedOrdinal(relay *RelayCell) uint64 {
	return RelayReadValue(relay, func(observer *DurableRelay) uint64 {

		return observer.LatestOrdinal()
	})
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
	var identity *ClaudeLoginIdentity
	relay.Read(func(observer *DurableRelay) {
		identity = observer.loginIdentity
	})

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
// for room to reserve a command slot or for the stop's resolution, keeps the
// Claude stop the relay expects an acknowledgement for once the slot is
// reserved: Rust drops the request at that await and never calls
// ClaudeStopNotSent.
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
			var pending map[string]map[string]struct{}
			relay.Read(func(observer *DurableRelay) {
				pending = map[string]map[string]struct{}{}
				for session, stops := range observer.claudePendingStops {
					pending[session] = maps.Clone(stops)
				}
			})
			// The command slot is reserved before the stop is admitted on the
			// relay writer, so a stop still waiting for room has registered
			// nothing; one the runtime holds expects its acknowledgement.
			expected := 1
			if mode == "send" {
				expected = 0
			}
			if len(pending["root"]) != expected {
				t.Fatalf("the stop expects %d acknowledgements: %#v", expected, pending)
			}
			ordinal := observedOrdinal(relay)

			server.abort()
			joinAbortedAcceptLoop(t, server)

			relay.Read(func(observer *DurableRelay) {
				after := observer.claudePendingStops
				if !reflect.DeepEqual(after, pending) {

					t.Fatalf("the aborted stop forgot its Claude stop: %#v became %#v", pending, after)
				}
			})
			if after := observedOrdinal(relay); after != ordinal {
				t.Fatalf("the aborted stop wrote to the relay: ordinal %d became %d", ordinal, after)
			}
		})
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
	connection.preparation = core.NewWatch(preparationSnapshot{})
	server := startControlServer(t, temp, relay, wake, connection,
		newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, home)))
	server.request(t, "hello", preparationHello())

	runtimeUnixSend(t, server.conn, "stop", core.RelayRequestAntigravityStop{
		ConversationID:    new(antigravityDispatchNative),
		FullyIdle:         new(false),
		TerminationReason: new("NO_TOOL_CALL"),
	})
	awaitGoroutineParkedIn(t, "the Stop to wait for the summary sample", "worker.handleAntigravityStop(", "(*JoinHandle[...]).Join(")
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

// An in-place harness restart aborted while it waits for the ACP runtime to
// resolve the reload is not recorded complete, and its reservation is
// cancelled: Rust drops the request at that await, and its restart guard
// cancels the restart. Since Rust a96f4a824 the coordinator publishes the
// launch when it applies the reload, so the request has no later await.
func TestAnAbortedInPlaceRestartIsNotRecordedComplete(t *testing.T) {
	_ = harnessinstall.InitializeFromParent()
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	var storeID string
	var hold core.RelayResponseEnvelope
	var held core.InPlaceMoveHold
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
		hold = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-op", ExpectedStoreID: storeID},
		})
		held = *guard.snapshot.InPlaceMoveHold
	})
	if _, ok := hold.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("hold = %#v", hold.Body)
	}
	launch := launchConfig(root)
	launch.Cwd = root
	endpoint, endpointErr := credentialEndpoint(&launch)
	if endpointErr != nil {
		t.Fatal(endpointErr)
	}
	commands := newCommandChannel(1)
	connection := defaultConnectionRuntime()
	connection.commands = commands
	connection.preparation = core.NewWatch(preparationSnapshot{})
	server := startControlServer(t, root, relay, newDispatchWakeChannel(), connection,
		newSharedCredentials(credentialEndpointResult{endpoint: endpoint}))
	server.request(t, "hello", preparationHello())

	// A staged candidate: the connection serves only the current protocol.
	candidate := filepath.Join(root, core.ReloadCandidatesDir, "candidate")
	if err := os.MkdirAll(filepath.Join(candidate, "profile"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := launch.Write(filepath.Join(candidate, "launch.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "ownership.json"), []byte("destination ownership"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(core.ReloadCandidateManifest{
		OperationID: "move-op", ExpectedStoreID: storeID, CandidateID: "candidate", Harness: launch.Harness,
		TargetProfileHome: launch.HarnessHome, ClearPaths: []string{}, ProtectedPaths: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, core.ReloadCandidateManifestFile), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	candidateID := "candidate"
	runtimeUnixSend(t, server.conn, "restart", core.RelayRequestRestartHarnessInPlace{
		OperationID: "move-op", ExpectedStoreID: storeID, LaunchConfig: launch, CandidateID: &candidateID,
	})
	command := testSupportWaitFor("the restart to reach the ACP runtime", func() CommandRequest {
		return <-commands.receiver()
	})
	reload, ok := command.(CommandRequestReloadLaunchConfig)
	if !ok || reload.OnRestart == nil {
		t.Fatalf("the runtime received %#v", command)
	}
	defer func() {
		if reload.Leases != nil {
			reload.Leases.Release()
		}
	}()
	ordinal := observedOrdinal(relay)

	server.abort()
	joinAbortedAcceptLoop(t, server)

	var restarting *string
	var after *core.InPlaceMoveHold
	relay.Write(func(guard *DurableRelay) {
		restarting = guard.inPlaceHarnessRestartInFlight
		after = guard.snapshot.InPlaceMoveHold
	})
	if after == nil || !reflect.DeepEqual(*after, held) {
		t.Fatalf("the aborted restart changed the move hold: %#v became %#v", held, after)
	}
	if restarting != nil {
		t.Fatalf("the aborted restart is still in flight: %s", *restarting)
	}
	if after := observedOrdinal(relay); after != ordinal {
		t.Fatalf("the aborted restart wrote to the relay: ordinal %d became %d", ordinal, after)
	}
}
