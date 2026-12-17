// Port of the tests in mj-cli/src/daemon.rs (a module Rust compiles on
// Linux and macOS only). The container_tests module is in
// daemon_container_lifecycle_test.go and the Linux-only tests in
// daemon_linux_test.go.
//
// Rust runs some of these on tokio's paused clock. The ones whose waits
// use in-memory connections or no I/O run in a testing/synctest bubble,
// whose clock moves only when every goroutine in it is blocked, as a paused
// tokio clock does. Tests that use loopback TCP cannot: a goroutine in a
// socket read keeps a bubble's clock still. They wait the same durations on
// the real clock instead; none is shortened.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func fakeDaemon(t *testing.T, pid uint32) (net.Listener, client.DaemonMetadata) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             pid,
		Address:         listenerAddress(listener),
		Token:           "lifecycle-test",
		StartedAt:       "test",
		BuildVersion:    client.ThisBuild().Published(),
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	return listener, metadata
}

type pipeDaemon struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
	dials    atomic.Int64
}

func fakePipeDaemon(pid uint32) (*pipeDaemon, client.DaemonMetadata) {
	return &pipeDaemon{incoming: make(chan net.Conn), closed: make(chan struct{})}, client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion, Pid: pid, Address: netip.MustParseAddrPort("127.0.0.1:1"),
		Token: "lifecycle-test", StartedAt: "test", BuildVersion: client.ThisBuild().Published(),
		Placement: client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}
func (l *pipeDaemon) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeDaemon) Close() error { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeDaemon) dial(ctx context.Context, metadata client.DaemonMetadata) (*client.DaemonClient, error) {
	l.dials.Add(1)
	c, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client.NewDaemonClient(metadata, c), nil
	case <-l.closed:
		c.Close()
		server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		c.Close()
		server.Close()
		return nil, ctx.Err()
	}
}

// readRequest reads one request frame, reporting a failure with t.Errorf
// (it runs on fake-daemon goroutines).
func readRequest(t *testing.T, stream net.Conn) (client.RequestEnvelope, bool) {
	request, err := client.ReadFrame[client.RequestEnvelope](stream)
	if err != nil {
		t.Errorf("read the request: %v", err)
		return client.RequestEnvelope{}, false
	}
	return request, true
}

func answer(t *testing.T, stream net.Conn, request client.RequestEnvelope, result client.DaemonResult[client.DaemonReply]) {
	if err := client.WriteFrame(stream, client.ResponseEnvelope{
		ProtocolVersion: request.ProtocolVersion,
		RequestID:       request.RequestID,
		Result:          result,
	}); err != nil {
		t.Errorf("write the answer: %v", err)
	}
}

// expectClosed is Rust's `assert_eq!(stream.read(&mut [0]).await?, 0)`: the
// peer closed the connection, within limit.
func expectClosed(t *testing.T, stream net.Conn, limit time.Duration) {
	check(t, stream.SetReadDeadline(time.Now().Add(limit)))
	read, err := stream.Read(make([]byte, 1))
	if read != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("the client left the connection open: %d, %v", read, err)
	}
}

func writeMetadata(t *testing.T, metadata *client.DaemonMetadata) {
	t.Helper()
	body, err := json.Marshal(metadata)
	check(t, err)
	check(t, os.WriteFile(client.MetadataPath(), body, 0o600))
}

// acquiring runs acquire in the background, as Rust's spawned task does.
type acquiring struct {
	cancel context.CancelFunc
	done   chan error
	guard  func()
}

func startAcquiring(acquire func(ctx context.Context) (func(), error)) *acquiring {
	ctx, cancel := context.WithCancel(context.Background())
	task := &acquiring{cancel: cancel, done: make(chan error, 1)}
	go func() {
		release, err := acquire(ctx)
		task.guard = release
		task.done <- err
	}()
	return task
}

// within is whether the acquisition finished within limit (Rust's
// `timeout(limit, &mut task)`), with its result.
func (a *acquiring) within(limit time.Duration) (bool, error) {
	select {
	case err := <-a.done:
		return true, err
	case <-time.After(limit):
		return false, nil
	}
}

func exclusive(path string) func(ctx context.Context) (func(), error) {
	return func(ctx context.Context) (func(), error) {
		guard, err := acquireStartGuard(ctx, path)
		if err != nil {
			return nil, err
		}
		return guard.release, nil
	}
}

func shared(path string) func(ctx context.Context) (func(), error) {
	return func(ctx context.Context) (func(), error) {
		guard, err := acquireSharedStartGuard(ctx, path)
		if err != nil {
			return nil, err
		}
		return guard.release, nil
	}
}

// Hard-won: ab8be9d0a: stop decided the daemon was absent while a launcher still held the startup lock.
func TestStoppingAnAbsentDaemonWaitsForALaunchInProgress(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_STOP_WAITS_FOR_DAEMON_LAUNCH") {
		return
	}
	startup, err := acquireStartGuard(context.Background(), core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	if pathExists(client.MetadataPath()) {
		t.Fatal("this isolated store starts without a daemon")
	}
	stopping := startAcquiring(func(ctx context.Context) (func(), error) {
		_, err := stopInstance(ctx, false)
		return func() {}, err
	})
	if finished, _ := stopping.within(150 * time.Millisecond); finished {
		t.Fatal("stop must wait until the launcher finishes before deciding whether the daemon is absent")
	}
	stopping.cancel()
	if err := <-stopping.done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled stop = %v", err)
	}
	startup.release()
	stopped, err := stopInstance(context.Background(), false)
	check(t, err)
	if stopped {
		t.Fatal("stopping an absent daemon reported a stopped one")
	}
}

// Hard-won: #1568: readiness dropped a slow Ping before it could return Pong.
func TestStartupAnnouncesWhileAPingIsStillPending(t *testing.T) {

	synctest.Test(t, func(t *testing.T) {
		listener, metadata := fakePipeDaemon(uint32(os.Getpid()))
		defer listener.Close()
		var announced atomic.Int64
		announced.Store(-1)
		wait := runBeside(t, func() {
			stream, err := listener.Accept()
			if err != nil {
				t.Errorf("accept: %v", err)
				return
			}
			defer stream.Close()
			ping, ok := readRequest(t, stream)
			if !ok {
				return
			}
			if _, isPing := ping.Action.(client.DaemonActionPing); !isPing {
				t.Errorf("expected Ping, got %#v", ping.Action)
			}
			time.Sleep(startNoticeDelay + time.Second)
			announcedAt := time.Duration(announced.Load())
			if announcedAt < 0 {
				t.Errorf("no startup notice while Ping is pending")
			} else if announcedAt < startNoticeDelay || announcedAt >= startNoticeDelay+client.RetryDelay {
				t.Errorf("announced at %s", announcedAt)
			}
			answer(t, stream, ping, client.DaemonOk[client.DaemonReply](client.DaemonReplyPong{}))
		})
		outcome := waitForReadyDaemon(context.Background(),
			func(context.Context) bool { return true },
			func(ctx context.Context) (struct{}, error) {
				daemon, err := listener.dial(ctx, metadata)
				if err != nil {
					return struct{}{}, err
				}
				defer daemon.Close()
				return struct{}{}, pingDaemon(ctx, daemon)
			},
			func(waited time.Duration) { announced.Store(int64(waited)) },
			func() string { return "" },
		)
		wait(time.Minute)
		if outcome.kind != startupOutcomeReady {
			t.Fatalf("outcome = %+v", outcome)
		}
	})
}

func TestTerminalNoticeRoutesFollowOwnershipAndSplashLifetime(t *testing.T) {
	noticeTestLock.Lock()
	defer noticeTestLock.Unlock()
	captureNoticeStderr()
	if got := startupNoticeInterval(); got != 30*time.Second {
		t.Fatalf("interval %v", got)
	}
	owner := claimTerminalNotices()
	defer owner.Close()
	emitTerminalNotice("before splash")
	if got := startupNoticeInterval(); got != 30*time.Second {
		t.Fatalf("interval %v", got)
	}
	route, receiver := openStartupNoticeRoute()
	defer route.Close()
	if got := startupNoticeInterval(); got != time.Second {
		t.Fatalf("interval %v", got)
	}
	if notice, ok, _ := receiver.TryRecv(); !ok || notice != "before splash" {
		t.Fatalf("splash notice %q (%t)", notice, ok)
	}
	route.Close()
	emitTerminalNotice("gap")
	notices := chat.NewNotices()
	routeNoticesToDashboard(notices)
	if got, ok := notices.Current(); !ok || got != "gap" {
		t.Fatalf("dashboard notice %q (%t)", got, ok)
	}
	if got := startupNoticeInterval(); got != 30*time.Second {
		t.Fatalf("interval %v", got)
	}
	emitTerminalNotice("dashboard")
	if got, ok := notices.Current(); !ok || got != "dashboard" {
		t.Fatalf("dashboard notice %q (%t)", got, ok)
	}
	owner.Close()
	emitTerminalNotice("after")
	if got := takeNoticeStderr(); !slices.Equal(got, []string{"after"}) {
		t.Fatalf("stderr %q", got)
	}
}

func TestClosedSplashReceiverNeverWritesWhileTerminalOwned(t *testing.T) {
	noticeTestLock.Lock()
	defer noticeTestLock.Unlock()
	captureNoticeStderr()
	owner := claimTerminalNotices()
	defer owner.Close()
	route, receiver := openStartupNoticeRoute()
	defer route.Close()
	receiver.Close()
	emitTerminalNotice("lost")
	if got := takeNoticeStderr(); len(got) != 0 {
		t.Fatalf("stderr %q", got)
	}
}

func TestOldSplashRouteDoesNotClearNewDashboardSink(t *testing.T) {
	noticeTestLock.Lock()
	defer noticeTestLock.Unlock()
	owner := claimTerminalNotices()
	defer owner.Close()
	route, _ := openStartupNoticeRoute()
	notices := chat.NewNotices()
	routeNoticesToDashboard(notices)
	route.Close()
	emitTerminalNotice("still routed")
	if got, ok := notices.Current(); !ok || got != "still routed" {
		t.Fatalf("dashboard notice %q (%t)", got, ok)
	}
}

// Hard-won: #1568: a slow blocker query held up startup lock retries.
func TestStartupLockRetriesAndAbortsItsPendingBlockerQuery(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_PENDING_STARTUP_BLOCKERS") {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		noticeTestLock.Lock()
		defer noticeTestLock.Unlock()
		ctx, cancelWait := context.WithCancel(context.Background())
		defer cancelWait()
		path := core.CurrentDataLayout().DaemonStartLock()
		held, err := acquireStartGuard(ctx, path)
		check(t, err)
		defer held.release()
		listener, metadata := fakePipeDaemon(uint32(os.Getpid()))
		defer listener.Close()
		writeMetadata(t, &metadata)
		route, notices := openStartupNoticeRoute()
		defer route.Close()
		type acquired struct {
			lock *core.FileLock
			err  error
		}
		waiting := make(chan acquired, 1)
		waiterDone := make(chan struct{})
		go func() {
			defer close(waiterDone)
			lock, err := acquireStartLock(ctx, path, false, listener.dial)
			waiting <- acquired{lock: lock, err: err}
		}()
		accepted := make(chan net.Conn, 1)
		acceptDone := make(chan struct{})
		defer func() {
			cancelWait()
			listener.Close()
			<-waiterDone
			select {
			case result := <-waiting:
				releaseStartLock(&result.lock)
			default:
			}
			<-acceptDone
			select {
			case stream := <-accepted:
				stream.Close()
			default:
			}
		}()
		go func() {
			defer close(acceptDone)
			stream, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Errorf("accept: %v", err)
				}
				return
			}
			accepted <- stream
		}()
		var stream net.Conn
		select {
		case stream = <-accepted:
		case <-time.After(startNoticeDelay + time.Second):
			t.Fatal("the blocker query did not start")
		}
		defer stream.Close()
		request, err := client.ReadFrame[client.RequestEnvelope](stream)
		check(t, err)
		if _, blockers := request.Action.(client.DaemonActionUpgradeBlockers); !blockers {
			t.Fatalf("expected UpgradeBlockers, got %#v", request.Action)
		}
		noticeCtx, cancel := context.WithTimeout(ctx, blockerPrewarmLead+time.Second)
		notice, ok := notices.Recv(noticeCtx)
		cancel()
		if !ok {
			t.Fatal("no notice while the startup lock was held")
		}
		if !strings.Contains(notice, "another client") {
			t.Fatalf("%s", notice)
		}
		check(t, stream.SetReadDeadline(time.Now().Add(time.Second)))
		held.release()

		// The peer never replies. Acquiring the lock must end the wait and
		// close the blocker connection before the old two-second RPC cap.
		select {
		case result := <-waiting:
			check(t, result.err)
			releaseStartLock(&result.lock)
		case <-time.After(time.Second):
			t.Fatal("the waiter did not take the released lock")
		}
		read, err := stream.Read(make([]byte, 1))
		if read != 0 || !errors.Is(err, io.EOF) {
			t.Errorf("the client left the connection open: %d, %v", read, err)
		}
	})
}

// Hard-won: #1568: a post-ack timeout sent the client back to PrepareUpgrade.
func TestHandoffReleaseTimeoutDoesNotAskForAdmissionAgain(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_HANDOFF_RELEASE_TIMEOUT") {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		held, err := controller.ControllerStoreGuardAcquire()
		check(t, err)
		defer held.Drop()
		listener, metadata := fakePipeDaemon(uint32(os.Getpid()))
		defer listener.Close()
		writeMetadata(t, &metadata)
		wait := runBeside(t, func() {
			stream, err := listener.Accept()
			if err != nil {
				t.Errorf("accept: %v", err)
				return
			}
			defer stream.Close()
			request, ok := readRequest(t, stream)
			if !ok {
				return
			}
			if _, prepare := request.Action.(client.DaemonActionPrepareUpgrade); !prepare {
				t.Errorf("expected PrepareUpgrade, got %#v", request.Action)
			}
			// A partially written replacement record does not authorize moving
			// on while the daemon still holds the store.
			if err := os.WriteFile(client.MetadataPath(), []byte("{"), 0o600); err != nil {
				t.Errorf("write the partial record: %v", err)
			}
			time.Sleep(6 * time.Second)
			answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyDone{}))
		})
		bounded, cancel := context.WithTimeout(context.Background(), client.StopTimeout+10*time.Second)
		err = handOffDaemon(bounded, &metadata, listener.dial)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "accepted the handoff") {
			t.Fatalf("unexpected error: %v", err)
		}
		wait(time.Second)
		select {
		case stream := <-listener.incoming:
			stream.Close()
			t.Fatal("a connection arrived")
		case <-time.After(100 * time.Millisecond):
		}
		if got := listener.dials.Load(); got != 1 {
			t.Fatalf("expected 1 daemon dial, got %d", got)
		}
	})
}

func TestHandoffWaitsForStoreReleaseWhenPeerDropsDuringShutdown(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_HANDOFF_PEER_DROP") {
		return
	}
	held, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	writeMetadata(t, &metadata)
	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		request, ok := readRequest(t, stream)
		if ok {
			if _, prepare := request.Action.(client.DaemonActionPrepareUpgrade); !prepare {
				t.Errorf("expected PrepareUpgrade, got %#v", request.Action)
			}
		}
		// Drop socket and listener first, then release the store guard
		// shortly afterward, matching real teardown ordering.
		stream.Close()
		listener.Close()
		time.Sleep(300 * time.Millisecond)
		held.Drop()
	})
	bounded, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = handOffDaemon(bounded, &metadata)
	cancel()
	check(t, err)
	wait(time.Second)
}

func testDaemonIdentity(buildVersion string) client.DaemonIdentity {
	return client.DaemonIdentity{
		InstanceID:   "test-instance",
		BuildVersion: buildVersion,
		Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}

// Hard-won: #1568: a draining daemon left the keep-alive displaying Attached.
func TestAttachmentReportsUpgradeRefusalWithinTheSameRefresh(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_ATTACHMENT_UPGRADE_REFUSAL") {
		return
	}
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	defer listener.Close()
	identity := testDaemonIdentity(metadata.BuildVersion)
	metadata.InstanceID = identity.InstanceID
	writeMetadata(t, &metadata)
	api, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	check(t, client.WriteAPIEndpoint(&client.APIEndpointMetadata{
		Address:         netip.MustParseAddrPort(api.Addr().String()),
		Token:           "attachment-test",
		Pid:             metadata.Pid,
		InstanceID:      metadata.InstanceID,
		ProtocolVersion: client.ProtocolVersion,
	}))
	refusing := make(chan struct{})
	routes := http.NewServeMux()
	routes.HandleFunc("POST /api/v1/terminal-clients/display-client/attach", func(response http.ResponseWriter, _ *http.Request) {
		<-refusing
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusServiceUnavailable)
		_, _ = response.Write([]byte(`{"code":"daemon_handoff","error":"handoff in progress"}`))
	})
	server := &http.Server{Handler: routes}
	go func() { _ = server.Serve(api) }()
	control := core.Spawn(func() error {
		// One identity check for the running build and one for the HTTP endpoint.
		for range 2 {
			stream, err := listener.Accept()
			if err != nil {
				return err
			}
			request, err := client.ReadFrame[client.RequestEnvelope](stream)
			if err != nil {
				stream.Close()
				return err
			}
			if _, isIdentity := request.Action.(client.DaemonActionIdentity); !isIdentity {
				stream.Close()
				return fmt.Errorf("expected Identity, got %#v", request.Action)
			}
			answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity}))
			stream.Close()
		}
		return nil
	})
	cancellation, cancel := context.WithCancel(context.Background())
	attachment := MaintainAttachment(cancellation, "display-client")
	// No refresh has attached yet, so no daemon is named as the one in use.
	if build := attachment.DaemonBuild.Borrow(); build != "" {
		t.Fatalf("daemon build = %q before any refresh attached", build)
	}
	changed := attachment.Presence.Changed()
	select {
	case <-changed:
		t.Fatalf("presence changed while Attach was pending: %#v", attachment.Presence.Borrow())
	case <-time.After(2100 * time.Millisecond):
	}
	if presence := attachment.Presence.Borrow(); presence != (DaemonPresenceAttached{}) {
		t.Fatalf("presence = %#v", presence)
	}
	close(refusing)
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("the keep-alive did not report the refusal within 2s")
	}
	if presence := attachment.Presence.Borrow(); presence != (DaemonPresenceMissing{Reason: "daemon upgrade handoff is in progress"}) {
		t.Fatalf("presence = %#v", presence)
	}
	// A daemon that refuses the attachment is not the daemon in use.
	if build := attachment.DaemonBuild.Borrow(); build != "" {
		t.Fatalf("daemon build = %q after the refusal", build)
	}
	controlErr, err := control.Join(context.Background())
	check(t, err)
	check(t, controlErr)
	server.Close()
	cancel()
	_, err = attachment.Task.Join(context.Background())
	check(t, err)
}

// Hard-won: #1568: a pid-zero record with an unavailable Identity was treated as a host daemon.
func TestPidZeroIsContainerPlacementWhenIdentityFails(t *testing.T) {
	listener, metadata := fakeDaemon(t, 0)
	defer listener.Close()
	metadata.ProtocolVersion--
	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer stream.Close()
		request, ok := readRequest(t, stream)
		if !ok {
			return
		}
		if _, identity := request.Action.(client.DaemonActionIdentity); !identity {
			t.Errorf("expected Identity, got %#v", request.Action)
		}
		answer(t, stream, request, client.DaemonErr[client.DaemonReply]("identity unavailable"))
	})
	identity := daemonIdentityOrLegacy(context.Background(), &metadata)
	wait(10 * time.Second)
	if _, inContainer := identity.Placement.Container(); !inContainer || identity.Placement.Runtime != nil {
		t.Fatalf("placement = %+v", identity.Placement)
	}
}

// Hard-won: #1568: startup ignored corruption even when the daemon owned the store.
func TestACorruptDaemonRecordIsAbsentOnlyWithAFreeHostStore(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CORRUPT_DAEMON_RECORD") {
		return
	}
	ctx := context.Background()
	check(t, os.WriteFile(client.MetadataPath(), []byte("{"), 0o600))
	held, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	if _, err := decideExistingDaemon(ctx); err == nil || !strings.Contains(err.Error(), "daemon.json") {
		t.Fatalf("startup accepted a corrupt daemon.json while the host store was held: %v", err)
	}
	held.Drop()
	existing, err := decideExistingDaemon(ctx)
	check(t, err)
	if _, absent := existing.(existingDaemonAbsent); !absent {
		t.Fatalf("existing = %#v", existing)
	}
}

// Hard-won: 5a400f817b: after a host restart a system process held the dead daemon's PID, and startup waited for it forever.
func TestARecordedPidTakenBySystemProcessIsNotTheDaemon(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_DAEMON_PID_TAKEN") {
		return
	}
	// A process that lives as long as the host and whose command line this
	// user cannot read: System, launchd and kthreadd.
	pid, known := map[string]uint32{"windows": 4, "darwin": 1, "linux": 2}[runtime.GOOS]
	if command, readable := core.ProcessCommandLine(pid); !known || !client.ProcessIsAlive(pid) || readable && len(command) > 0 {
		t.Skipf("PID %d is not an unreadable system process here: %q", pid, command)
	}
	listener, metadata := fakeDaemon(t, pid)
	check(t, listener.Close())

	// The process started before this record, so it may be the daemon exiting.
	metadata.StartedAt = time.Now().UTC().Format(time.RFC3339)
	writeMetadata(t, &metadata)
	existing, err := decideExistingDaemon(context.Background())
	check(t, err)
	if _, waits := existing.(existingDaemonUnanswered); !waits {
		t.Fatalf("a process older than the record: existing = %#v", existing)
	}

	metadata.StartedAt = "2001-01-01T00:00:00Z"
	writeMetadata(t, &metadata)
	existing, err = decideExistingDaemon(context.Background())
	check(t, err)
	if _, absent := existing.(existingDaemonAbsent); !absent {
		t.Fatalf("a process newer than the record: existing = %#v", existing)
	}
	// Stopping that daemon must succeed and leave the process alone.
	check(t, signalHostDaemon(&metadata))
}

// Hard-won: #1566: startup guessed a legacy identity after abandoning a supported daemon's request.
func TestStartupPropagatesIdentityFailureInsteadOfGuessingPlacement(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_STARTUP_IDENTITY_FAILURE") {
		return
	}
	for _, buildVersion := range []string{core.PackageVersion, "0.0.1"} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		metadata := client.DaemonMetadata{
			ProtocolVersion: client.ProtocolVersion,
			Pid:             uint32(os.Getpid()),
			Address:         listenerAddress(listener),
			Token:           "isolated-identity-failure",
			StartedAt:       "test",
			BuildVersion:    buildVersion,
			Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
		}
		writeMetadata(t, &metadata)
		wait := runBeside(t, func() {
			stream, err := listener.Accept()
			if err != nil {
				t.Errorf("accept: %v", err)
				return
			}
			defer stream.Close()
			ping, ok := readRequest(t, stream)
			if !ok {
				return
			}
			if _, isPing := ping.Action.(client.DaemonActionPing); !isPing {
				t.Errorf("expected Ping, got %#v", ping.Action)
			}
			answer(t, stream, ping, client.DaemonOk[client.DaemonReply](client.DaemonReplyPong{}))
			identity, ok := readRequest(t, stream)
			if !ok {
				return
			}
			if _, isIdentity := identity.Action.(client.DaemonActionIdentity); !isIdentity {
				t.Errorf("expected Identity, got %#v", identity.Action)
			}
			answer(t, stream, identity, client.DaemonErr[client.DaemonReply]("identity unavailable"))
			expectClosed(t, stream, 10*time.Second)
		})
		existing, err := decideExistingDaemon(context.Background())
		if err == nil {
			t.Fatalf("startup used a daemon without its identity: %#v", existing)
		}
		if !strings.Contains(err.Error(), "identity unavailable") {
			t.Fatalf("%v", err)
		}
		wait(10 * time.Second)
		listener.Close()
	}
}

// Hard-won: #1566: guessed RPC deadlines blocked startup and same-protocol upgrades under load.
func TestStartupWaitsForSlowIdentityBeforeReplacingAnOlderRelease(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_SLOW_STARTUP_IDENTITY") {
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	defer listener.Close()
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         listenerAddress(listener),
		Token:           "isolated-slow-identity",
		StartedAt:       "test",
		BuildVersion:    "0.0.1",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	writeMetadata(t, &metadata)
	received := make(chan chan struct{}, 1)
	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer stream.Close()
		for _, isIdentity := range []bool{false, true} {
			request, ok := readRequest(t, stream)
			if !ok {
				return
			}
			_, identityAction := request.Action.(client.DaemonActionIdentity)
			_, pingAction := request.Action.(client.DaemonActionPing)
			if isIdentity && !identityAction || !isIdentity && !pingAction {
				t.Errorf("unexpected action %#v", request.Action)
			}
			var reply client.DaemonReply = client.DaemonReplyPong{}
			if isIdentity {
				release := make(chan struct{})
				received <- release
				<-release
				reply = client.DaemonReplyIdentity{Identity: client.DaemonIdentity{
					InstanceID:   "isolated-slow-identity",
					BuildVersion: "0.0.1",
					// Avoid a host store check: this peer represents a
					// container daemon with its own volume and store.
					Placement: client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: "isolated-slow-identity"},
				}}
			}
			answer(t, stream, request, client.DaemonOk(reply))
		}
	})
	type decided struct {
		existing existingDaemon
		err      error
	}
	decision := make(chan decided, 1)
	go func() {
		existing, err := decideExistingDaemon(context.Background())
		decision <- decided{existing: existing, err: err}
	}()
	var release chan struct{}
	select {
	case result := <-decision:
		t.Fatalf("startup finished before Identity replied: %v", result.err)
	case release = <-received:
	}
	// Wait past the old deadline before releasing Identity's reply.
	time.Sleep(3 * time.Second)
	select {
	case result := <-decision:
		t.Fatalf("startup abandoned its pending Identity request: %#v, %v", result.existing, result.err)
	default:
	}
	close(release)
	result := <-decision
	check(t, result.err)
	if _, replace := result.existing.(existingDaemonReplace); !replace {
		t.Fatalf("existing = %#v", result.existing)
	}
	wait(10 * time.Second)
}

// Hard-won: 413864386: the startup splash displayed frozen blocker ages for thirty seconds.
func TestSplashRefreshesBlockersEachSecondForReplacingAndQueuedClients(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_LIVE_HANDOFF_NOTICES") {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		noticeTestLock.Lock()
		defer noticeTestLock.Unlock()
		// A live daemon owns the store; the handoff treats a free store as a
		// daemon that has gone.
		store, err := controller.ControllerStoreGuardAcquire()
		check(t, err)
		defer store.Drop()
		listener, metadata := fakePipeDaemon(uint32(os.Getpid()))
		metadata.Token = "isolated-notices"
		defer listener.Close()
		writeMetadata(t, &metadata)
		// Cancelling a waiter can close either its admission exchange or its
		// background blocker query while the fake daemon is replying.
		disconnected := func(err error) bool {
			return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
				errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
		}
		serving := make(chan struct{})
		go func() {
			defer close(serving)
			age := 0
			for {
				stream, err := listener.Accept()
				if err != nil {
					// The listener closed: the test is over.
					return
				}
				request, err := client.ReadFrame[client.RequestEnvelope](stream)
				if err != nil {
					stream.Close()
					if !disconnected(err) {
						t.Errorf("read fake daemon request: %v", err)
					}
					continue
				}
				var reply client.DaemonReply
				switch request.Action.(type) {
				case client.DaemonActionIdentity:
					reply = client.DaemonReplyIdentity{Identity: client.DaemonIdentity{
						InstanceID:   "isolated-notices",
						BuildVersion: core.PackageVersion,
						Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
					}}
				case client.DaemonActionPrepareUpgrade:
					reply = client.DaemonReplyUpgradePending{}
				case client.DaemonActionUpgradeBlockers:
					age++
					reply = client.DaemonReplyUpgradeBlockers{Blockers: []string{fmt.Sprintf("session lifecycle (%ds)", age)}}
				default:
					t.Errorf("unexpected management action %#v", request.Action)
					stream.Close()
					continue
				}
				if err := client.WriteFrame(stream, client.ResponseEnvelope{
					ProtocolVersion: request.ProtocolVersion,
					RequestID:       request.RequestID,
					Result:          client.DaemonOk(reply),
				}); err != nil && !disconnected(err) {
					t.Errorf("write fake daemon reply: %v", err)
				}
				stream.Close()
			}
		}()
		defer func() { listener.Close(); <-serving }()
		route, notices := openStartupNoticeRoute()
		defer route.Close()
		path := core.CurrentDataLayout().DaemonStartLock()
		held, err := acquireStartGuard(context.Background(), path)
		check(t, err)
		defer held.release()
		for _, queued := range []bool{false, true} {
			waitingCtx, abort := context.WithCancel(context.Background())
			waiting := make(chan error, 1)
			done := make(chan struct{})
			defer func() { abort(); <-done }()
			go func() {
				defer close(done)
				if queued {
					guard, err := acquireSharedStartGuard(waitingCtx, path, listener.dial)
					if err == nil {
						guard.release()
					}
					waiting <- err
					return
				}
				waiting <- handOffDaemon(waitingCtx, &metadata, listener.dial)
			}()
			receive := func(limit time.Duration, missing string) string {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				defer cancel()
				notice, ok := notices.Recv(ctx)
				if !ok {
					t.Fatal(missing)
				}
				return notice
			}
			first := receive(15*time.Second, "no first notice")
			second := receive(3*time.Second, "the splash age must refresh without waiting thirty seconds")
			if !strings.Contains(first, "session lifecycle (") {
				t.Fatalf("%s", first)
			}
			if !strings.Contains(second, "session lifecycle (") {
				t.Fatalf("%s", second)
			}
			if first == second {
				t.Fatalf("a fresh daemon age must reach the splash: %s", first)
			}
			if queued && !strings.Contains(first, "another client") {
				t.Fatalf("%s", first)
			}
			abort()
			if err := <-waiting; !errors.Is(err, context.Canceled) {
				t.Fatalf("the aborted waiter ended with %v", err)
			}
		}
		held.release()
	})
}

// viewerFixture is a daemon HTTP API that answers the web viewer access
// route with statuses in turn, and once they run out leaves the next request
// unanswered until the client gives up.
func viewerFixture(t *testing.T, statuses []client.WebViewerAccess) (*client.HttpDaemonClient, func()) {
	t.Helper()
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/api/v1/terminal/web-viewer/access" {
			http.NotFound(writer, request)
			return
		}
		mu.Lock()
		if len(statuses) == 0 {
			mu.Unlock()
			<-request.Context().Done()
			return
		}
		access := statuses[0]
		statuses = statuses[1:]
		mu.Unlock()
		body, err := core.SerdeJSON(access)
		if err != nil {
			t.Errorf("encode %s: %v", access, err)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(body)
	}))
	daemon, err := client.NewHttpDaemonClient(server.URL, "test")
	check(t, err)
	return daemon, server.Close
}

func TestApiWaitsForTheViewerWithoutARetryCommand(t *testing.T) {
	local := listenerAddressOf(t, "127.0.0.1:1234")
	daemon, wait := viewerFixture(t, []client.WebViewerAccess{
		client.WebViewerAccessStarting{},
		client.WebViewerAccessStarting{},
		client.WebViewerAccessReady{
			ViewerURL:    "http://127.0.0.1:1234",
			ViewerCode:   "test",
			LocalAddress: &local,
		},
	})
	access, err := WaitForWebAccess(context.Background(), daemon)
	check(t, err)
	ready, ok := access.(client.WebViewerAccessReady)
	if !ok || ready.ViewerURL != "http://127.0.0.1:1234" {
		t.Fatalf("access = %s", access)
	}
	wait()
}

func TestViewerStartupReportsFailureAndBoundsAStalledStart(t *testing.T) {
	daemon, wait := viewerFixture(t, []client.WebViewerAccess{
		client.WebViewerAccessStarting{},
		client.WebViewerAccessFailed{
			Address: listenerAddressOf(t, "127.0.0.1:1234"),
			Message: "port unavailable",
		},
	})
	if _, err := WaitForWebAccess(context.Background(), daemon); err == nil || !strings.Contains(err.Error(), "port unavailable") {
		t.Fatalf("unexpected error: %v", err)
	}
	wait()
	daemon, wait = viewerFixture(t, nil)
	start := time.Now()
	timeout := 100 * time.Millisecond
	if _, err := waitForWebAccessWithTimeout(context.Background(), daemon, timeout); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("unexpected error: %v", err)
	}
	if elapsed := time.Since(start); elapsed < timeout {
		t.Fatalf("gave up after %s", elapsed)
	}
	wait()
}

func listenerAddressOf(t *testing.T, text string) netip.AddrPort {
	t.Helper()
	address, err := netip.ParseAddrPort(text)
	check(t, err)
	return address
}

// Hard-won: 2.75.0: failed login discovery stopped a healthy daemon.
func TestFailedHostLoginPreparationNeverRequestsHandoff(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_HOST_LOGIN_PREFLIGHT_FAILURE") {
		return
	}
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	defer listener.Close()
	startup, err := acquireStartGuard(context.Background(), core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	defer startup.release()
	prepared := &preparedDaemonLaunch{}
	err = replaceDaemonWithResolver(context.Background(), heldStartLock(startup), &metadata,
		&client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}, prepared,
		func() (map[string]string, bool, error) {
			return nil, false, errors.New("simulated login discovery failure")
		})
	if err == nil || !strings.Contains(err.Error(), "simulated login discovery failure") {
		t.Fatalf("unexpected error: %v", err)
	}
	expectNoConnection(t, listener, 100*time.Millisecond)
}

// Hard-won: 2.75.0: discovery ran only after handoff and could fail there.
func TestHostLaunchReusesPreparedLoginEnvironment(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_HOST_LOGIN_PREFLIGHT_REUSE") {
		return
	}
	prepared := &preparedDaemonLaunch{}
	check(t, prepared.resolve(context.Background(), func() (map[string]string, bool, error) {
		return map[string]string{"MJ_TEST_PREPARED_LOGIN": "restored"}, true, nil
	}))
	check(t, prepared.resolve(context.Background(), func() (map[string]string, bool, error) {
		panic("login environment discovered twice")
	}))
	command, err := hostDaemonCommand(prepared.loginEnvironment.environment, prepared.loginEnvironment.found)
	check(t, err)
	if !slices.Contains(command.Env, "MJ_TEST_PREPARED_LOGIN=restored") {
		t.Fatalf("environment %q", command.Env)
	}
}

func TestSessionIndicatorsAcceptEachMarkerAndWorkerAncestor(t *testing.T) {
	markerSuffices := func() bool { panic("marker suffices") }
	if !sessionIndicators(true, false, markerSuffices) || !sessionIndicators(false, true, markerSuffices) {
		t.Fatal("each marker identifies a session")
	}
	if !sessionIndicators(false, false, func() bool { return true }) {
		t.Fatal("a worker ancestor identifies a session")
	}
	if sessionIndicators(false, false, func() bool { return false }) {
		t.Fatal("no marker and no worker is no session")
	}
}

// hostDaemonCommand is Rust's test-only host_daemon_command: the host
// daemon command with the scope this client would choose.
func hostDaemonCommand(loginEnvironment map[string]string, found bool) (*exec.Cmd, error) {
	return hostDaemonCommandWithScope(loginEnvironment, found, daemonScopeLauncher(loginEnvironment, found), systemdOomSupport{}, nil)
}

func TestHostDaemonCommandRemovesSessionEnvironmentEvenFromLogin(t *testing.T) {
	environment := map[string]string{}
	for _, name := range []string{
		"MJ_SESSION_ID",
		"MJ_SESSION_BASH_ENV",
		core.SessionNitroMbxEnv,
		core.SessionGitConfigIncludePath,
		core.SessionManagedSubagentEnv,
		core.SessionRawLaunchRecordEnv,
		core.SessionMessageMCPEnv,
		core.SessionProjectToolsRoots,
	} {
		environment[name] = "session"
	}
	command, err := hostDaemonCommand(environment, true)
	check(t, err)
	for _, entry := range command.Env {
		if strings.HasPrefix(entry, "MJ_SESSION_") {
			t.Fatalf("session variable %q survived", entry)
		}
	}
}

// Hard-won: #1524: a session-launched daemon inherited staged profile homes.
func TestHostDaemonEnvironmentRestoresLoginAndPreservesInstance(t *testing.T) {
	const child = "MJ_TEST_DAEMON_ENVIRONMENT_CHILD"
	if mode, ok := os.LookupEnv(child); ok {
		// A program that prints its environment, one NAME=value per line.
		command := exec.Command("/usr/bin/env")
		if runtime.GOOS == "windows" {
			command = exec.Command("cmd", "/c", "set")
		}
		environment, found, err := hostDaemonLoginEnvironment()
		check(t, err)
		check(t, configureHostDaemonEnvironment(command, environment, found))
		output, err := core.RunWithInput(command, nil)
		check(t, err)
		if !output.Status.Success() {
			t.Fatalf("env failed: %s", output.Stderr)
		}
		seen := map[string]string{}
		for _, line := range strings.Split(string(output.Stdout), "\n") {
			if name, value, found := strings.Cut(strings.TrimSuffix(line, "\r"), "="); found {
				seen[name] = value
			}
		}
		directory, err := os.Getwd()
		check(t, err)
		for _, name := range []string{"MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE"} {
			expected := os.Getenv(name)
			if name != "MJ_INSTANCE" {
				expected = filepath.Join(directory, expected)
			}
			if got, present := seen[name]; !present || got != expected {
				t.Fatalf("%s = %q (present %t), want %q", name, got, present, expected)
			}
		}
		// The session markers alone decide here. Both children name their
		// configuration and data directories, and such a client keeps its
		// caller's environment even beneath a worker (restoreDaemonLogin),
		// so running these tests from a session's shell must not change
		// what the ordinary child sees.
		if mode == "session" {
			for _, name := range []string{"MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_PROFILE_CUSTOM", "BASH_ENV"} {
				if _, present := seen[name]; present {
					t.Fatalf("leaked %s", name)
				}
			}
			if seen["CODEX_HOME"] == "/session/profile" || seen["HOME"] == "/session/home" || seen["TMPDIR"] == "/session/tmp" {
				t.Fatalf("the session's overlay reached the daemon: %v", seen)
			}
		} else if seen["CODEX_HOME"] != "/user/custom-codex" {
			t.Fatalf("CODEX_HOME = %q", seen["CODEX_HOME"])
		}
		if command.Dir != filepath.Join(directory, os.Getenv("MJ_DATA_DIR")) {
			t.Fatalf("current dir = %q", command.Dir)
		}
		return
	}
	directory := t.TempDir()
	check(t, os.Mkdir(filepath.Join(directory, "data"), 0o755))
	executable, err := os.Executable()
	check(t, err)
	for _, mode := range []string{"session", "ordinary"} {
		command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
		var environment []string
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			switch name {
			case "MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE", "CODEX_HOME":
				continue
			}
			environment = append(environment, entry)
		}
		environment = append(environment,
			child+"="+mode,
			"MJ_CONFIG_DIR=config",
			"MJ_DATA_DIR=data",
			"MJ_INSTANCE=1524-daemon-env",
			"CODEX_HOME=/user/custom-codex",
		)
		if mode == "session" {
			environment = append(environment,
				"MJ_SESSION_ID=old-worker-session",
				"MJ_SESSION_BASH_ENV=/session/bash-env",
				"MJ_PROFILE_CUSTOM=profile-value",
				"CODEX_HOME=/session/profile",
				"HOME=/session/home",
				"TMPDIR=/session/tmp",
				"BASH_ENV=/session/bash-env",
			)
		}
		command.Env = environment
		command.Dir = directory
		output, err := core.RunWithInput(command, nil)
		check(t, err)
		if !output.Status.Success() {
			t.Fatalf("%s\n%s", output.Stdout, output.Stderr)
		}
	}
}

func TestConfigureHostDaemonEnvironmentForwardsPprofAddr(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	dataDir := filepath.Join(t.TempDir(), "data")
	check(t, os.MkdirAll(dataDir, 0o755))
	t.Setenv("MJ_DATA_DIR", dataDir)
	login := map[string]string{"MJ_DAEMON_PPROF_ADDR": "127.0.0.1:6062"}

	t.Setenv("MJ_DAEMON_PPROF_ADDR", "127.0.0.1:6061")
	withAddr := exec.Command("mj")
	check(t, configureHostDaemonEnvironment(withAddr, login, true))
	if !slices.Contains(withAddr.Env, "MJ_DAEMON_PPROF_ADDR=127.0.0.1:6061") {
		t.Fatalf("expected caller MJ_DAEMON_PPROF_ADDR, got %v", withAddr.Env)
	}

	t.Setenv("MJ_DAEMON_PPROF_ADDR", "")
	cleared := exec.Command("mj")
	check(t, configureHostDaemonEnvironment(cleared, login, true))
	for _, entry := range cleared.Env {
		if strings.HasPrefix(entry, "MJ_DAEMON_PPROF_ADDR=") {
			t.Fatalf("expected MJ_DAEMON_PPROF_ADDR to be dropped, got %q", entry)
		}
	}
	if _, present := serviceEnvironment(login, true, "/run/user/1")["MJ_DAEMON_PPROF_ADDR"]; present {
		t.Fatal("serviceEnvironment(found=true) kept login MJ_DAEMON_PPROF_ADDR")
	}
	if _, present := serviceEnvironment(nil, false, "/run/user/1")["MJ_DAEMON_PPROF_ADDR"]; present {
		t.Fatal("serviceEnvironment(found=false) kept empty caller MJ_DAEMON_PPROF_ADDR")
	}
	t.Setenv("MJ_DAEMON_PPROF_ADDR", "127.0.0.1:6061")
	if got := serviceEnvironment(nil, false, "/run/user/1")["MJ_DAEMON_PPROF_ADDR"]; got != "127.0.0.1:6061" {
		t.Fatalf("serviceEnvironment(found=false) = %q, want 127.0.0.1:6061", got)
	}
}

// Hard-won: 2be31d67: restart stopped the old daemon before discovering the replacement config was invalid.
func TestAConfigurationTheNewDaemonCannotReadRefusesTheReplacement(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	check(t, os.WriteFile(path, []byte(fmt.Sprintf(
		"version = %d\n\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n"+
			"[profiles.codex.environment]\nFAKE_TOKEN = { from_secret = \"\" }\n",
		core.ConfigVersion)), 0o644))
	err := ensureConfigLoads(path, configChangeRestart)
	if err == nil {
		t.Fatal("a configuration the daemon cannot read was accepted")
	}
	if !strings.Contains(err.Error(), "from_secret names nothing") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "was not restarted") {
		t.Fatalf("%v", err)
	}
}

// Hard-won: 871a4d9b: an unusable profile credential prevented a replacement that should leave other profiles available.
func TestAProfileThatCannotStartDoesNotRefuseTheReplacement(t *testing.T) {
	// The reported failure: a Codex home that authenticates with an API key
	// that neither the profile nor the environment supplies, beside a secret
	// that is not defined. Either makes only that profile unusable; the new
	// daemon reads the configuration and keeps every other profile working.
	directory := t.TempDir()
	home := filepath.Join(directory, "codex")
	check(t, os.Mkdir(home, 0o755))
	check(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"model_provider = 'deepseek'\n[model_providers.deepseek]\nname = 'DeepSeek'\n"+
			"base_url = 'https://api.deepseek.com'\nwire_api = 'responses'\nenv_key = 'MJ_TEST_UNSET_PROVIDER_KEY'\n"), 0o644))
	path := filepath.Join(directory, "config.toml")
	check(t, os.WriteFile(path, []byte(fmt.Sprintf(
		"version = %d\n\n[profiles.codex]\nkind = \"codex\"\nhome = %s\n\n"+
			"[profiles.other]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n"+
			"[profiles.other.environment]\nFAKE_TOKEN = { from_secret = \"FAKE_TOKEN\" }\n",
		core.ConfigVersion, core.RustDebugString(home))), 0o644))
	check(t, ensureConfigLoads(path, configChangeReplace))
	config, err := core.ConfigLoadFrom(path)
	check(t, err)
	err = config.Profiles["codex"].EnsureReady("codex")
	if err == nil || !strings.Contains(err.Error(), `MJ_TEST_UNSET_PROVIDER_KEY = { from_secret = "MJ_TEST_UNSET_PROVIDER_KEY" }`) {
		t.Fatalf("%v", err)
	}
	err = config.Profiles["other"].EnsureReady("other")
	if err == nil || !strings.Contains(err.Error(), "FAKE_TOKEN = { from_secret") || !strings.Contains(err.Error(), "secrets.toml") {
		t.Fatalf("%v", err)
	}
}

func TestARestartOntoThisBuildSucceedsAndSaysSo(t *testing.T) {
	identity := testDaemonIdentity("2.0.0")
	verdict, err := restartVerdict(4242, &identity, pointer(true))
	check(t, err)
	if verdict.Pid != 4242 || verdict.RunsThisBuild == nil || !*verdict.RunsThisBuild {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestARestartThatCannotIdentifyTheDaemonSucceedsWithoutTheGuarantee(t *testing.T) {
	identity := testDaemonIdentity("2.0.0")
	verdict, err := restartVerdict(7, &identity, nil)
	check(t, err)
	if verdict != (RestartedDaemon{Pid: 7, RunsThisBuild: nil}) {
		t.Fatalf("verdict = %+v", verdict)
	}
}

// Hard-won: ef16209e: restart reported success after another client relaunched the old executable.
func TestARestartOntoAnotherBuildFailsAndNamesBothBuilds(t *testing.T) {
	identity := testDaemonIdentity("1.0.0+" + strings.Repeat("b", 40))
	_, err := restartVerdict(99, &identity, pointer(false))
	if err == nil {
		t.Fatal("a restart onto another build succeeded")
	}
	for _, wanted := range []string{"99", "1.0.0+bbbbbbbb", "not this build", "mj daemon restart"} {
		if !strings.Contains(err.Error(), wanted) {
			t.Fatalf("%q lacks %q", err, wanted)
		}
	}
}

// Hard-won: b7ced524: startup was reported failed after eight seconds while the live daemon was still initializing.
func TestSlowStartupIsAwaitedRatherThanReportedAsAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		var announced atomic.Bool
		started := time.Now()
		outcome := waitForReadyDaemon(context.Background(),
			func(context.Context) bool { return true },
			func(context.Context) (string, error) {
				attempts.Add(1)
				if time.Since(started) >= 75*time.Second {
					return "client", nil
				}
				return "", errors.New("connection refused")
			},
			func(time.Duration) { announced.Store(true) },
			func() string { return "" },
		)
		if outcome.kind != startupOutcomeReady || outcome.ready != "client" {
			t.Fatalf("outcome = %+v", outcome)
		}
		waited := time.Since(started)
		if waited <= startNoticeDelay || waited >= startTimeout {
			t.Fatalf("the test must cross the notice delay without reaching the bound, but waited %s", waited)
		}
		if !announced.Load() {
			t.Fatal("a long wait must say so")
		}
		if waited < 75*time.Second {
			t.Fatalf("a migration may exceed the old 60-second bound: waited %s", waited)
		}
	})
}

func TestFailedLaunchReportsItsDiagnosticLogAndOnlyItsStderr(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	stderr := filepath.Join(directory, "daemon.log")
	const old = "old launch must not appear\n"
	check(t, os.WriteFile(stderr, []byte(old+"this launch's stderr\n"), 0o644))
	check(t, os.WriteFile(filepath.Join(logs, "mj-daemon-20260930T000000.000Z-8.log"), []byte("another daemon's diagnostics"), 0o644))
	diagnostics := filepath.Join(logs, "mj-daemon-20260930T000000.000Z-7.log")
	check(t, os.WriteFile(diagnostics, []byte(strings.Repeat("startup line\n", 10_000)+"\nERROR invalid project path\n"), 0o644))
	launched := &launchedDaemon{pid: 7, logOffset: uint64(len(old))}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	if path != diagnostics {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "ERROR invalid project path") || !strings.Contains(output, "this launch's stderr") {
		t.Fatalf("output = %q", output)
	}
	if strings.Contains(output, "old launch") || strings.Contains(output, "another daemon") {
		t.Fatalf("output = %q", output)
	}
	if len(output) >= 1024 {
		t.Fatalf("output is %d bytes", len(output))
	}
	message := launched.failure("startup timed out", output, path).Error()
	if !strings.Contains(message, diagnostics) {
		t.Fatalf("%s", message)
	}
}

func TestALaunchThatIsStillStartingUsesItsLiveChildsLog(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	stderr := filepath.Join(directory, "daemon.log")
	check(t, os.WriteFile(stderr, nil, 0o644))
	child := exec.Command("sleep", "60")
	check(t, child.Start())
	diagnostics := filepath.Join(logs, fmt.Sprintf("mj-daemon-20260930T000000.000Z-%d.log", child.Process.Pid))
	check(t, os.WriteFile(diagnostics, []byte("recovering store"), 0o644))
	launched := &launchedDaemon{pid: uint32(os.Getpid())}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	check(t, child.Process.Kill())
	// Rust's wait().unwrap(): reaping must work; a killed child's status is
	// an ExitError here, not a failure to wait.
	if err := child.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("wait for the child: %v", err)
		}
	}
	if path != diagnostics {
		t.Fatalf("path = %q", path)
	}
	if output != "recovering store" {
		t.Fatalf("output = %q", output)
	}
}

func TestAFailureBeforeLoggingStartsReportsDetachedStderr(t *testing.T) {
	directory := t.TempDir()
	stderr := filepath.Join(directory, "daemon.log")
	check(t, os.WriteFile(stderr, []byte("failed before logger initialization\n"), 0o644))
	launched := &launchedDaemon{pid: 7}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	if path != stderr {
		t.Fatalf("path = %q", path)
	}
	if output != "failed before logger initialization" {
		t.Fatalf("output = %q", output)
	}
}

// A conversion of a large store takes longer than any bound that suits a
// daemon that hangs.
func TestADaemonThatReportsProgressIsAwaitedPastTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		ready := func() bool { return time.Since(started) > 3*startTimeout }
		outcome := waitForReadyDaemon(context.Background(),
			func(context.Context) bool { return true },
			func(context.Context) (struct{}, error) {
				if !ready() {
					return struct{}{}, errors.New("connection refused")
				}
				return struct{}{}, nil
			},
			func(time.Duration) { t.Error("the general notice replaced what the daemon said") },
			func() string { return time.Since(started).Truncate(time.Minute).String() },
		)
		if outcome.kind != startupOutcomeReady {
			t.Fatalf("outcome = %+v", outcome)
		}
	})
}

func TestADaemonThatExitsIsReportedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int64
		started := time.Now()
		outcome := waitForReadyDaemon(context.Background(),
			func(context.Context) bool { return attempts.Load() < 3 },
			func(context.Context) (struct{}, error) {
				attempts.Add(1)
				return struct{}{}, errors.New("connection refused")
			},
			func(time.Duration) { t.Error("an exit must not wait long enough to announce itself") },
			func() string { return "" },
		)
		if outcome.kind != startupOutcomeExited {
			t.Fatalf("an exited daemon must be reported as exited: %+v", outcome)
		}
		if elapsed := time.Since(started); elapsed >= startNoticeDelay {
			t.Fatalf("waited %s", elapsed)
		}
	})
}

// Hard-won: #1568: a pending probe prevented the startup deadline from firing.
func TestAnAliveDaemonThatNeverAnswersStopsAtTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var attempts atomic.Int64
		outcome := waitForReadyDaemon(context.Background(),
			func(context.Context) bool { return true },
			func(ctx context.Context) (struct{}, error) {
				if attempts.Add(1) == 1 {
					return struct{}{}, errors.New("connection refused")
				}
				<-ctx.Done()
				return struct{}{}, ctx.Err()
			},
			func(time.Duration) {},
			func() string { return "" },
		)
		if outcome.kind != startupOutcomeStillStarting || !outcome.probePending ||
			outcome.lastError == nil || outcome.lastError.Error() != "connection refused" {
			t.Fatalf("outcome = %+v", outcome)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed < startTimeout || elapsed >= startTimeout+client.RetryDelay {
			t.Fatalf("stopped after %s", elapsed)
		}
	})
}

func TestDevelopmentRefreshDetectsWorkersInstalledOrRebuiltAfterStartup(t *testing.T) {
	directory := t.TempDir()
	worker := filepath.Join(directory, "mj-worker")
	started := time.Unix(200, 0)
	resolve := func(arch string) (workerstaging.WorkerBinaryAvailability, error) {
		if arch != "aarch64" || !pathExists(worker) {
			return nil, fmt.Errorf("no worker for %s", arch)
		}
		return workerstaging.WorkerBinaryAvailabilityLocal{Path: worker, Source: "test"}, nil
	}
	changed, err := developmentWorkersChangedSince(started, resolve)
	check(t, err)
	if changed {
		t.Fatal("no worker reads as changed")
	}
	check(t, os.WriteFile(worker, []byte("worker"), 0o644))
	check(t, os.Chtimes(worker, time.Time{}, started.Add(-time.Second)))
	changed, err = developmentWorkersChangedSince(started, resolve)
	check(t, err)
	if changed {
		t.Fatal("a worker older than the daemon reads as changed")
	}
	check(t, os.Chtimes(worker, time.Time{}, started.Add(time.Second)))
	changed, err = developmentWorkersChangedSince(started, resolve)
	check(t, err)
	if !changed {
		t.Fatal("a worker rebuilt after the daemon started reads as unchanged")
	}
}

// WaitForWebAccess (Rust: #[cfg(test)]) waits for the viewer readiness
// publication over the terminal HTTP API. It answers only
// client.WebViewerAccessReady.
func WaitForWebAccess(ctx context.Context, daemon *client.HttpDaemonClient) (client.WebViewerAccess, error) {
	return waitForWebAccessWithTimeout(ctx, daemon, startTimeout)
}

// errWebViewerTimeout is the error of a web viewer that did not become
// ready in time (Rust's Elapsed under its context).
var errWebViewerTimeout = errors.New("timed out waiting for the web viewer to become ready: deadline has elapsed")

func waitForWebAccessWithTimeout(ctx context.Context, daemon *client.HttpDaemonClient, timeout time.Duration) (client.WebViewerAccess, error) {
	timed, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	elapsed := func(err error) error {
		if ctx.Err() == nil && errors.Is(timed.Err(), context.DeadlineExceeded) {
			return errWebViewerTimeout
		}
		return err
	}
	for {
		access, err := daemon.WebAccess(timed)
		if err != nil {
			return nil, elapsed(err)
		}
		switch access := access.(type) {
		case client.WebViewerAccessReady:
			return access, nil
		case client.WebViewerAccessStarting:
			if err := sleepContext(timed, client.RetryDelay); err != nil {
				return nil, elapsed(err)
			}
		case client.WebViewerAccessFailed:
			return nil, fmt.Errorf("the web viewer failed to start: %s", access.Message)
		case client.WebViewerAccessUnavailable:
			return nil, fmt.Errorf("the web viewer is unavailable: %s", access.Message)
		default:
			return nil, fmt.Errorf("unexpected web viewer access %s", access)
		}
	}
}

func TestFencedStoreProbeDoesNotWaitForTheFenceOwner(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_BUSY_STORE_FENCE") {
		return
	}
	fence, err := core.AcquireFileLockBlocking(core.CurrentDataLayout().DaemonStoreFenceLock())
	check(t, err)
	type probed struct {
		free bool
		err  error
	}
	result := make(chan probed, 1)
	go func() {
		free, err := fencedStoreIsFree()
		result <- probed{free, err}
	}()
	select {
	case probe := <-result:
		dropFileLock(fence)
		check(t, probe.err)
		if probe.free {
			t.Fatal("a store behind a held fence is not free")
		}
	case <-time.After(time.Second):
		dropFileLock(fence)
		t.Fatal("busy fence probe blocked")
	}
}

func TestStoppingAnAbsentDaemonDoesNotCreateStoreIdentity(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_STOP_ABSENT_IDENTITY") {
		return
	}
	layout := core.CurrentDataLayout()
	stopped, err := stopInstance(context.Background(), false)
	check(t, err)
	if stopped {
		t.Fatal("stopping an absent daemon reported a stopped one")
	}
	if pathExists(layout.InstanceIdentity()) {
		t.Fatal("the stop created the store identity")
	}
	if pathExists(layout.ControllerLock()) {
		t.Fatal("the stop created the controller lock")
	}
}

func TestFencedStoreProbeIgnoresCorruptIdentityAndObservesOwner(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_PROBE_CORRUPT_IDENTITY") {
		return
	}
	layout := core.CurrentDataLayout()
	identity := layout.InstanceIdentity()
	check(t, os.WriteFile(identity, []byte("invalid identity"), 0o644))
	lock, err := os.Create(layout.ControllerLock())
	check(t, err)
	check(t, lock.Close())
	free, err := fencedStoreIsFree()
	check(t, err)
	if !free {
		t.Fatal("a store nobody holds is free")
	}
	stopped, err := stopInstance(context.Background(), false)
	check(t, err)
	if stopped {
		t.Fatal("stopping an absent daemon reported a stopped one")
	}
	if content, err := os.ReadFile(identity); err != nil || string(content) != "invalid identity" {
		t.Fatalf("identity %q, %v", content, err)
	}

	check(t, os.Remove(identity))
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	check(t, os.WriteFile(identity, []byte("invalid identity"), 0o644))
	free, err = fencedStoreIsFree()
	check(t, err)
	if free {
		t.Fatal("a store its owner holds is not free")
	}
	guard.Drop()
	free, err = fencedStoreIsFree()
	check(t, err)
	if !free {
		t.Fatal("a released store is free")
	}
	if content, err := os.ReadFile(identity); err != nil || string(content) != "invalid identity" {
		t.Fatalf("identity %q, %v", content, err)
	}
}

func TestExitWaiterLockWaitObservesCallerCancellation(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CANCEL_EXIT_WAITER") {
		return
	}
	layout := core.CurrentDataLayout()
	check(t, os.MkdirAll(layout.DaemonLaunchesDir(), 0o755))
	id := strings.Repeat("b", 64)
	waiter, err := core.AcquireFileLockBlocking(layout.DaemonLaunchWaiterLock(id))
	check(t, err)
	defer dropFileLock(waiter)
	cancelled := &atomic.Bool{}
	result := make(chan error, 1)
	go func() { result <- waitForExitWaiter(context.Background(), id, cancelled) }()
	select {
	case err := <-result:
		t.Fatalf("the wait ended before the waiter did: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancelled.Store(true)
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("a cancelled wait reported the waiter finished")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not observe cancellation")
	}
}

func TestQueuedStartupLockWaitObservesCallerCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon-start.lock")
	held, err := acquireStartGuard(context.Background(), path)
	check(t, err)
	cancelled := &atomic.Bool{}
	waiting := make(chan error, 1)
	go func() {
		_, err := runCancellable(context.Background(), cancelled, func(ctx context.Context) (*daemonStartGuard, error) {
			return acquireStartGuard(ctx, path)
		})
		waiting <- err
	}()
	select {
	case err := <-waiting:
		t.Fatalf("the queued wait ended while the lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancelled.Store(true)
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "daemon restart cancelled") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startup lock wait did not observe cancellation")
	}
	held.release()
	again, err := acquireStartGuard(context.Background(), path)
	check(t, err)
	again.release()
}

func TestCancelledRestartDoesNotContactOrLockTheDaemon(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CANCELLED_DAEMON_RESTART") {
		return
	}
	check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"), 0o644))
	listener, metadata := fakeDaemon(t, math.MaxUint32)
	defer listener.Close()
	writeMetadata(t, &metadata)
	cancelled := &atomic.Bool{}
	cancelled.Store(true)
	_, err := restartDaemonCancellable(context.Background(), cancelled)
	if err == nil || !strings.Contains(err.Error(), "daemon restart cancelled") {
		t.Fatalf("error = %v", err)
	}
	if pathExists(core.CurrentDataLayout().DaemonStartLock()) {
		t.Fatal("a cancelled restart locked the daemon")
	}
	expectNoConnection(t, listener, 100*time.Millisecond)
}

func TestRestartCancelledDuringPreparationDoesNotStartAbsentDaemon(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CANCEL_RESTART_PREPARATION") {
		return
	}
	check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"), 0o644))
	cancelled := &atomic.Bool{}
	entered := make(chan struct{}, 1)
	restarted := make(chan error, 1)
	go func() {
		_, err := restartDaemonCancellableWith(context.Background(), cancelled, func() (map[string]string, bool, error) {
			entered <- struct{}{}
			deadline := time.Now().Add(5 * time.Second)
			for !cancelled.Load() {
				if !time.Now().Before(deadline) {
					return nil, false, errors.New("test did not cancel preparation")
				}
				time.Sleep(10 * time.Millisecond)
			}
			return nil, false, nil
		})
		restarted <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not enter preparation")
	}
	cancelled.Store(true)
	select {
	case err := <-restarted:
		if err == nil || !strings.Contains(err.Error(), "daemon restart cancelled") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not stop after cancellation")
	}
	layout := core.CurrentDataLayout()
	if pathExists(layout.DaemonJSON()) {
		t.Fatal("a cancelled restart published a daemon")
	}
	if pathExists(layout.DaemonLaunchesDir()) {
		t.Fatal("a cancelled restart reached the launch preflight")
	}
}

func TestRestartPreflightTimesOutWhenUnpublishedDaemonOwnsStore(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_RESTART_PREFLIGHT_TIMEOUT") {
		return
	}
	// The store-release deadline is 30 s; the bubble's clock moves past it
	// whenever the restart is waiting, as a paused tokio clock would.
	synctest.Test(t, func(t *testing.T) {
		check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"), 0o644))
		store, err := controller.ControllerStoreGuardAcquire()
		check(t, err)
		defer store.Drop()
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), client.StopTimeout+10*time.Second)
		defer cancel()
		_, err = restartDaemonCancellableWith(ctx, &atomic.Bool{}, func() (map[string]string, bool, error) {
			return nil, false, nil
		})
		if ctx.Err() != nil {
			t.Fatal("preflight did not stop at the store-release deadline")
		}
		if time.Since(started) < client.StopTimeout {
			t.Fatalf("stopped after %s", time.Since(started))
		}
		want := fmt.Sprintf("controller store is still owned by another process after %ds; daemon startup was not attempted",
			int64(client.StopTimeout/time.Second))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v", err)
		}
		if pathExists(core.CurrentDataLayout().DaemonJSON()) {
			t.Fatal("a refused preflight published a daemon")
		}
	})
}

func TestRestartCancelledWhileUnpublishedDaemonOwnsStoreDoesNotLaunch(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CANCEL_RESTART_PREFLIGHT") {
		return
	}
	check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"), 0o644))
	store, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer store.Drop()
	cancelled := &atomic.Bool{}
	restarted := make(chan error, 1)
	go func() {
		_, err := restartDaemonCancellableWith(context.Background(), cancelled, func() (map[string]string, bool, error) {
			return nil, false, nil
		})
		restarted <- err
	}()
	layout := core.CurrentDataLayout()
	deadline := time.Now().Add(5 * time.Second)
	for !pathExists(layout.DaemonLaunchesDir()) {
		if !time.Now().Before(deadline) {
			t.Fatal("restart did not enter store preflight")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-restarted:
		t.Fatalf("restart finished while the store was owned: %v", err)
	default:
	}
	cancelled.Store(true)
	select {
	case err := <-restarted:
		if err == nil || !strings.Contains(err.Error(), "daemon restart cancelled") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart did not cancel its preflight")
	}
	if pathExists(layout.DaemonJSON()) {
		t.Fatal("a cancelled restart published a daemon")
	}
	entries, err := os.ReadDir(layout.DaemonLaunchesDir())
	check(t, err)
	if len(entries) != 0 {
		t.Fatalf("the preflight left %d launch files", len(entries))
	}
}

func TestRestartCancelsWhenDaemonBecomesUnansweredDuringPreflight(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CANCEL_UNANSWERED_PREFLIGHT") {
		return
	}
	check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n"), 0o644))
	store, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer store.Drop()
	cancelled := &atomic.Bool{}
	restarted := make(chan error, 1)
	go func() {
		_, err := restartDaemonCancellableWith(context.Background(), cancelled, func() (map[string]string, bool, error) {
			return nil, false, nil
		})
		restarted <- err
	}()
	layout := core.CurrentDataLayout()
	deadline := time.Now().Add(5 * time.Second)
	for !pathExists(layout.DaemonLaunchesDir()) {
		if !time.Now().Before(deadline) {
			t.Fatal("restart did not enter store preflight")
		}
		time.Sleep(10 * time.Millisecond)
	}
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	defer listener.Close()
	writeMetadata(t, &metadata)
	// A second Ping proves the first unanswered observation completed and
	// preflight returned to the discovery loop.
	tcp := listener.(*net.TCPListener)
	for range 2 {
		check(t, tcp.SetDeadline(time.Now().Add(5*time.Second)))
		stream, err := tcp.Accept()
		if err != nil {
			t.Fatalf("restart did not probe the unpublished daemon: %v", err)
		}
		request, ok := readRequest(t, stream)
		if !ok {
			stream.Close()
			return
		}
		if _, ping := request.Action.(client.DaemonActionPing); !ping {
			t.Fatalf("expected Ping, got %#v", request.Action)
		}
		stream.Close()
	}
	select {
	case err := <-restarted:
		t.Fatalf("restart finished while the daemon did not answer: %v", err)
	default:
	}
	cancelled.Store(true)
	select {
	case err := <-restarted:
		if err == nil || !strings.Contains(err.Error(), "daemon restart cancelled") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart did not cancel its unanswered-daemon wait")
	}
	entries, err := os.ReadDir(layout.DaemonLaunchesDir())
	check(t, err)
	if len(entries) != 0 {
		t.Fatalf("the preflight left %d launch files", len(entries))
	}
}

func TestStopCancelsPendingLaunchIdentityWithoutSendingStop(t *testing.T) {
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	defer listener.Close()
	cancelled := &atomic.Bool{}
	type stopped struct {
		stopped bool
		err     error
	}
	result := make(chan stopped, 1)
	go func() {
		done, err := stopDaemon(context.Background(), startLockAlreadyHeld(), &metadata, stopFallbackRestart, cancelled)
		result <- stopped{done, err}
	}()
	tcp := listener.(*net.TCPListener)
	check(t, tcp.SetDeadline(time.Now().Add(time.Second)))
	stream, err := tcp.Accept()
	check(t, err)
	defer stream.Close()
	request, ok := readRequest(t, stream)
	if !ok {
		return
	}
	if _, identity := request.Action.(client.DaemonActionLaunchIdentity); !identity {
		t.Fatalf("expected LaunchIdentity, got %#v", request.Action)
	}
	cancelled.Store(true)
	select {
	case stop := <-result:
		if stop.err == nil || !strings.Contains(stop.err.Error(), "daemon restart cancelled") {
			t.Fatalf("error = %v", stop.err)
		}
	case <-time.After(time.Second):
		t.Fatal("stop did not cancel promptly")
	}
	expectNoConnection(t, listener, 500*time.Millisecond)
}

func TestStopPreservesFailureWhenDaemonStillRunning(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_STOP_PRESERVES_FAILURE") {
		return
	}
	layout := core.CurrentDataLayout()
	check(t, os.WriteFile(filepath.Join(layout.Root(), "daemon-run"), []byte("read line\n"), 0o644))
	// A lock that cannot be opened does not say who owns the store.
	check(t, os.Mkdir(layout.ControllerLock(), 0o755))
	child := exec.Command("sh", "daemon-run")
	child.Dir = layout.Root()
	stdin, err := child.StdinPipe()
	check(t, err)
	check(t, child.Start())
	defer func() {
		_ = child.Process.Kill()
		_ = stdin.Close()
		_ = child.Wait()
	}()
	pid := uint32(child.Process.Pid)
	listener, metadata := fakeDaemon(t, pid)
	defer listener.Close()
	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		request, ok := readRequest(t, stream)
		if !ok {
			stream.Close()
			return
		}
		if _, identity := request.Action.(client.DaemonActionLaunchIdentity); !identity {
			t.Errorf("expected LaunchIdentity, got %#v", request.Action)
		}
		answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyLaunchIdentity{}))
		stream.Close()
		stream, err = listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer stream.Close()
		request, ok = readRequest(t, stream)
		if !ok {
			return
		}
		if _, stop := request.Action.(client.DaemonActionStop); !stop {
			t.Errorf("expected Stop, got %#v", request.Action)
		}
		answer(t, stream, request, client.DaemonErr[client.DaemonReply]("test stop refusal"))
	})
	_, err = stopDaemon(context.Background(), startLockAlreadyHeld(), &metadata, stopFallbackRestart, nil)
	if err == nil {
		t.Fatal("a daemon that refused the stop and still runs stopped")
	}
	message := err.Error()
	if !strings.Contains(message, fmt.Sprintf("daemon process %d is still running", pid)) {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "test stop refusal") {
		t.Fatalf("%s", message)
	}
	wait(10 * time.Second)
}

func TestStopWaitsForIdentifiedWaiterWhenDaemonExitsBeforeStop(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_EXITED_DAEMON_WAITER") {
		return
	}
	id := strings.Repeat("a", 64)
	layout := core.CurrentDataLayout()
	check(t, os.MkdirAll(layout.DaemonLaunchesDir(), 0o755))
	waiter, err := core.AcquireFileLockBlocking(layout.DaemonLaunchWaiterLock(id))
	check(t, err)
	listener, metadata := fakeDaemon(t, math.MaxUint32)
	served := make(chan struct{})
	wait := runBeside(t, func() {
		defer close(served)
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer stream.Close()
		request, ok := readRequest(t, stream)
		if !ok {
			return
		}
		if _, identity := request.Action.(client.DaemonActionLaunchIdentity); !identity {
			t.Errorf("expected LaunchIdentity, got %#v", request.Action)
		}
		listener.Close()
		answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyLaunchIdentity{ID: &id}))
	})
	type stopped struct {
		stopped bool
		err     error
	}
	result := make(chan stopped, 1)
	go func() {
		done, err := stopDaemon(context.Background(), startLockAlreadyHeld(), &metadata, stopFallbackGraceful, nil)
		result <- stopped{done, err}
	}()
	select {
	case stop := <-result:
		t.Fatalf("stop returned before the launch reply: %+v", stop)
	case <-served:
	}
	wait(10 * time.Second)
	select {
	case stop := <-result:
		t.Fatalf("stop returned while the waiter was alive: %+v", stop)
	case <-time.After(200 * time.Millisecond):
	}
	dropFileLock(waiter)
	select {
	case stop := <-result:
		check(t, stop.err)
		if stop.stopped {
			t.Fatal("a daemon that had already exited was reported as stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not finish once the waiter ended")
	}
}

// Hard-won: an isolated reliability daemon discovered the user's real profiles.
func TestIsolatedDaemonEnvironmentDoesNotDiscoverAccountHomes(t *testing.T) {
	const child = "MJ_TEST_ISOLATED_DISCOVERY"
	if _, ok := os.LookupEnv(child); ok {
		_, found, err := hostDaemonLoginEnvironment()
		check(t, err)
		if found {
			t.Fatal("an isolated client restored the account's login environment")
		}
		// Rust also checks that mj_setup::setup::discover_profiles lists
		// only profiles under this HOME, which needs mj-setup (not yet
		// ported).
		return
	}
	if restoreDaemonLogin(false, true, func() bool { return true }) {
		t.Fatal("an isolated client without markers restored the login")
	}
	if !restoreDaemonLogin(true, true, func() bool { return true }) {
		t.Fatal("a session marker restores the login even when isolated")
	}
	if !restoreDaemonLogin(false, false, func() bool { return true }) {
		t.Fatal("a session client restores the login")
	}
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	check(t, os.MkdirAll(filepath.Join(home, ".claude"), 0o755))
	check(t, os.MkdirAll(filepath.Join(directory, "data"), 0o755))
	executable, err := os.Executable()
	check(t, err)
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
	command.Env = []string{
		"HOME=" + home,
		"PATH=" + directory,
		"MJ_CONFIG_DIR=" + filepath.Join(directory, "config"),
		"MJ_DATA_DIR=" + filepath.Join(directory, "data"),
		child + "=1",
	}
	output, err := core.RunWithInput(command, nil)
	check(t, err)
	if !output.Status.Success() {
		t.Fatalf("%s\n%s", output.Stdout, output.Stderr)
	}
}

func TestLaunchOutputExcludesReusedPidLogsButPreservesExitAndStderr(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	stderr := filepath.Join(directory, "daemon.log")
	check(t, os.WriteFile(stderr, []byte("detached stderr"), 0o644))
	id := strings.Repeat("c", 64)
	code := int32(3)
	record := core.DaemonExitRecord{
		Schema:    core.DaemonExitSchema,
		Pid:       42,
		LaunchID:  &id,
		ExitedAt:  "",
		ExitCode:  &code,
		WaiterPid: nil,
	}
	_, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(directory), &record)
	check(t, err)
	old := filepath.Join(logs, "mj-daemon-20260930T000000.122Z-42.log")
	same := filepath.Join(logs, "mj-daemon-20260930T000000.123Z-42.log")
	future := filepath.Join(logs, "mj-daemon-20260930T000005.000Z-42.log")
	for _, path := range []string{old, same, future} {
		check(t, os.WriteFile(path, []byte("unrelated old daemon"), 0o644))
	}
	prior := client.ExistingDaemonLogNames(directory)
	delete(prior, filepath.Base(old))
	startedAt, err := time.Parse(time.RFC3339Nano, "2026-09-30T00:00:00.123456Z")
	check(t, err)
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       nil,
		servicePIDUnknown: true,
		launchID:          &id,
		startedAt:         &startedAt,
		priorDaemonLogs:   prior,
	}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	if path != stderr {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "detached stderr") || !strings.Contains(output, "exited with status 3") {
		t.Fatalf("output = %q", output)
	}
	if strings.Contains(output, "unrelated old daemon") {
		t.Fatalf("output = %q", output)
	}
	current := filepath.Join(logs, "mj-daemon-20260930T000000.124Z-42.log")
	check(t, os.WriteFile(current, []byte("current daemon diagnostics"), 0o644))
	path, output = launched.outputSinceLaunch(context.Background(), stderr)
	if path != current {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "current daemon diagnostics") || !strings.Contains(output, "detached stderr") ||
		!strings.Contains(output, "exited with status 3") {
		t.Fatalf("output = %q", output)
	}
	if strings.Contains(output, "unrelated old daemon") {
		t.Fatalf("output = %q", output)
	}
}

func TestUnknownWaiterPidUsesOnlyMatchingLaunchSidecarLog(t *testing.T) {
	directory := t.TempDir()
	layout := core.DataLayoutAt(directory)
	check(t, os.Mkdir(layout.LogsDir(), 0o755))
	stderr := filepath.Join(directory, "daemon.log")
	check(t, os.WriteFile(stderr, []byte("detached stderr"), 0o644))
	named := filepath.Join(layout.LogsDir(), "mj-daemon-20260930T000000.000Z-42.log")
	check(t, os.WriteFile(named, []byte("matching daemon trace"), 0o644))
	check(t, os.WriteFile(filepath.Join(layout.LogsDir(), "mj-daemon-20260930T000001.000Z-43.log"), []byte("unrelated trace"), 0o644))
	id := strings.Repeat("a", 64)
	namedFile := filepath.Base(named)
	sidecar := core.DaemonLaunch{Pid: 42, LaunchID: id, LogFile: &namedFile}
	writeSidecar := func() {
		t.Helper()
		body, err := json.Marshal(sidecar)
		check(t, err)
		check(t, os.WriteFile(layout.DaemonLaunchSidecar(), body, 0o644))
	}
	writeSidecar()
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       nil,
		servicePIDUnknown: true,
		launchID:          &id,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
	}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	if path != named {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "matching daemon trace") || !strings.Contains(output, "detached stderr") {
		t.Fatalf("output = %q", output)
	}
	if strings.Contains(output, "unrelated trace") {
		t.Fatalf("output = %q", output)
	}

	// A failure after midnight belongs to the latest numeric segment.
	segmentOne := strings.TrimSuffix(named, ".log") + ".1.log"
	segmentTen := strings.TrimSuffix(named, ".log") + ".10.log"
	check(t, os.WriteFile(segmentOne, []byte("intermediate trace"), 0o600))
	check(t, os.WriteFile(segmentTen, []byte("late failure"), 0o600))
	path, output = launched.outputSinceLaunch(context.Background(), stderr)
	if path != segmentTen || !strings.Contains(output, "late failure") {
		t.Fatalf("rotated diagnostics = %q, %q", path, output)
	}
	check(t, os.Remove(segmentOne))
	check(t, os.Remove(segmentTen))

	diagnostics := func() (*string, *core.DaemonExitRecord) {
		t.Helper()
		log, exit, err := launchDiagnostics(directory, &id, 0, nil, map[string]struct{}{})
		check(t, err)
		return log, exit
	}
	other := strings.Repeat("b", 64)
	sidecar.LaunchID = other
	writeSidecar()
	if log, exit := diagnostics(); log != nil || exit != nil {
		t.Fatalf("a sidecar of another launch matched: %v, %v", log, exit)
	}

	sidecar.LaunchID = id
	missing := "mj-daemon-20260930T000002.000Z-42.log"
	sidecar.LogFile = &missing
	writeSidecar()
	if log, exit := diagnostics(); log != nil || exit != nil {
		t.Fatalf("a sidecar naming a missing log matched: %v, %v", log, exit)
	}

	sidecar.LogFile = nil
	writeSidecar()
	if log, exit := diagnostics(); log == nil || *log != named || exit != nil {
		t.Fatalf("a sidecar without a log name: %v, %v", log, exit)
	}
	code := int32(3)
	exit := core.DaemonExitRecord{
		Schema:   core.DaemonExitSchema,
		Pid:      42,
		LaunchID: &id,
		ExitedAt: "",
		ExitCode: &code,
	}
	_, err := core.WriteDaemonExitRecord(layout.DaemonExitsDir(), &exit)
	check(t, err)
	_, recorded := diagnostics()
	if recorded == nil || !reflect.DeepEqual(*recorded, exit) {
		t.Fatalf("recorded = %+v, want %+v", recorded, exit)
	}
}

func TestUnknownWaiterPidUsesItsLaunchExitRecordAndDaemonLog(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	stderr := filepath.Join(directory, "daemon.log")
	check(t, os.WriteFile(stderr, nil, 0o644))
	diagnostics := filepath.Join(logs, "mj-daemon-20260930T000000.000Z-42.log")
	check(t, os.WriteFile(diagnostics, []byte("daemon startup failed"), 0o644))
	id := strings.Repeat("a", 64)
	waiterPID, code := uint32(77), int32(3)
	record := core.DaemonExitRecord{
		Schema:    core.DaemonExitSchema,
		Pid:       42,
		WaiterPid: &waiterPID,
		LaunchID:  &id,
		ExitedAt:  "",
		ExitCode:  &code,
	}
	recordPath, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(directory), &record)
	check(t, err)
	launched := &launchedDaemon{
		pid:               0,
		logOffset:         0,
		container:         nil,
		serviceUnit:       nil,
		servicePIDUnknown: true,
		startedAt:         nil,
		priorDaemonLogs:   map[string]struct{}{},
		launchID:          &id,
	}
	path, output := launched.outputSinceLaunch(context.Background(), stderr)
	if path != diagnostics {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "daemon startup failed") || !strings.Contains(output, "exited with status 3") {
		t.Fatalf("output = %q", output)
	}

	// A scope launcher may have a different PID from the named daemon log.
	named := filepath.Join(logs, "mj-daemon-20260930T000000.000Z-99.log")
	check(t, os.WriteFile(named, []byte("named daemon log"), 0o644))
	namedFile := filepath.Base(named)
	record.LogFile = &namedFile
	body, err := json.Marshal(record)
	check(t, err)
	check(t, os.WriteFile(recordPath, body, 0o644))
	path, output = launched.outputSinceLaunch(context.Background(), stderr)
	if path != named {
		t.Fatalf("path = %q", path)
	}
	if !strings.Contains(output, "named daemon log") || !strings.Contains(output, "exited with status 3") {
		t.Fatalf("output = %q", output)
	}

	other := strings.Repeat("b", 64)
	record.LaunchID = &other
	body, err = json.Marshal(record)
	check(t, err)
	check(t, os.WriteFile(recordPath, body, 0o644))
	log, exit, err := launchDiagnostics(directory, &id, 0, nil, map[string]struct{}{})
	check(t, err)
	if log != nil || exit != nil {
		t.Fatalf("an exit record of another launch matched: %v, %v", log, exit)
	}
}

func TestLegacyExitDiagnosticsUseTheNamedLog(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	actual := filepath.Join(logs, "mj-daemon-20260930T000000.000Z-42.log")
	other := filepath.Join(logs, "mj-daemon-20260930T000001.000Z-42.log")
	check(t, os.WriteFile(actual, []byte("actual"), 0o644))
	check(t, os.WriteFile(other, []byte("other"), 0o644))
	waiterPID, code := uint32(math.MaxUint32), int32(3)
	actualFile := filepath.Base(actual)
	record := core.DaemonExitRecord{
		Schema:    core.DaemonExitSchema,
		Pid:       42,
		WaiterPid: &waiterPID,
		LogFile:   &actualFile,
		ExitedAt:  "",
		ExitCode:  &code,
	}
	_, err := core.WriteDaemonExitRecord(core.DaemonExitsDir(directory), &record)
	check(t, err)
	log, exit, err := launchDiagnostics(directory, nil, math.MaxUint32, nil, map[string]struct{}{})
	check(t, err)
	if log == nil || *log != actual || exit == nil || !reflect.DeepEqual(*exit, record) {
		t.Fatalf("diagnostics = %v, %+v", log, exit)
	}
}

func TestLaunchDiagnosticsDoesNotMatchOldRecordsOrLogsByReusedWaiterPid(t *testing.T) {
	directory := t.TempDir()
	logs := filepath.Join(directory, "logs")
	check(t, os.Mkdir(logs, 0o755))
	pid := uint32(math.MaxUint32)
	oldLog := filepath.Join(logs, fmt.Sprintf("mj-daemon-20260930T000000.000Z-%d.log", pid))
	check(t, os.WriteFile(oldLog, []byte("old daemon"), 0o644))
	exitDir := core.DaemonExitsDir(directory)
	code := int32(3)
	record := core.DaemonExitRecord{
		Schema:    core.DaemonExitSchema,
		Pid:       42,
		WaiterPid: &pid,
		ExitedAt:  "",
		ExitCode:  &code,
	}
	_, err := core.WriteDaemonExitRecord(exitDir, &record)
	check(t, err)
	launch := strings.Repeat("a", 64)
	record.LaunchID = &launch
	_, err = core.WriteDaemonExitRecord(exitDir, &record)
	check(t, err)
	unrelated := strings.Repeat("b", 64)
	log, exit, err := launchDiagnostics(directory, &unrelated, pid, nil, map[string]struct{}{})
	check(t, err)
	if log != nil || exit != nil {
		t.Fatalf("a launch matched an old record or log by a reused PID: %v, %v", log, exit)
	}
	log, exit, err = launchDiagnostics(directory, nil, pid, nil, map[string]struct{}{})
	check(t, err)
	if log == nil || *log != oldLog || exit != nil {
		t.Fatalf("a legacy launch: %v, %v", log, exit)
	}
}

// The daemon has to look for the sessions where the client does, also when a
// login script names another database and when the client names it by a path
// relative to its own directory.
func TestHostDaemonForwardsWhatTheClientDecides(t *testing.T) {
	t.Chdir(t.TempDir())
	// The temporary directory may be behind a symlink, as it is on macOS.
	directory, err := os.Getwd()
	check(t, err)
	t.Setenv("MJ_DATABASE_URL_FILE", "address")
	t.Setenv("MJ_DATABASE_URL", "")
	check(t, os.Unsetenv("MJ_DATABASE_URL"))
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("CI", "true")
	command := exec.Command("unused")
	if err := configureHostDaemonEnvironment(command, map[string]string{"DO_NOT_TRACK": "stale", "CI": "stale", "MJ_DATABASE_URL": "stale"}, true); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"DO_NOT_TRACK=1", "CI=true", "MJ_DATABASE_URL_FILE=" + filepath.Join(directory, "address")} {
		if !slices.Contains(command.Env, value) {
			t.Fatalf("missing %s: %v", value, command.Env)
		}
	}
	if slices.Contains(command.Env, "MJ_DATABASE_URL=stale") {
		t.Fatalf("the login environment chose the database: %v", command.Env)
	}
}
