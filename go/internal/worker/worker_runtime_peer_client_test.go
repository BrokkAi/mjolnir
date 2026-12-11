// Port of the tests and test_support of
// mj-worker/src/worker_runtime/peer_client.rs.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	peerTestInstance  = "instance-a"
	peerTestParentID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	peerTestChildID   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	peerTestOracleID  = "cccccccccccccccccccccccccccccccc"
	peerTestReviewer  = "dddddddddddddddddddddddddddddddd"
	peerTestUnrelated = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

// peerAttempt is one observed SubmitPeerMailbox frame.
type peerAttempt struct {
	commandID      string
	eventKey       string
	event          core.MailboxEvent
	afterEventKeys []string
}

// peerStep is what the test target does with one submit frame.
//
//sumtype:decl
type peerStep interface{ isPeerStep() }

// peerStepRelay runs the real relay admission and replies.
type peerStepRelay struct{}

// peerStepDropConnection closes the connection without running the relay.
type peerStepDropConnection struct{}

// peerStepAcceptThenDrop runs the real relay admission, then closes without
// replying.
type peerStepAcceptThenDrop struct{}

// peerStepRefuse explicitly refuses a submit after the route was committed.
type peerStepRefuse struct{}

// peerStepDelay waits for the test, then runs the real relay admission and
// replies.
type peerStepDelay struct{ release <-chan struct{} }

// peerStepIncompatibleProtocol refuses the hello negotiation as an older
// protocol would.
type peerStepIncompatibleProtocol struct{}

func (peerStepRelay) isPeerStep()                {}
func (peerStepDropConnection) isPeerStep()       {}
func (peerStepAcceptThenDrop) isPeerStep()       {}
func (peerStepRefuse) isPeerStep()               {}
func (peerStepDelay) isPeerStep()                {}
func (peerStepIncompatibleProtocol) isPeerStep() {}

// testPeer is a sibling worker's control.sock backed by a real DurableRelay.
type testPeer struct {
	// relayMu guards relay (Rust's Arc<Mutex<DurableRelay>>).
	relayMu  sync.Mutex
	relay    *DurableRelay
	stepsMu  sync.Mutex
	steps    []peerStep
	attempts chan peerAttempt
	cancel   context.CancelFunc
	served   sync.WaitGroup
}

// withRelay runs use on the target's relay under its lock.
func (p *testPeer) withRelay(use func(relay *DurableRelay)) {
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	use(p.relay)
}

func (p *testPeer) undelivered() []string {
	var keys []string
	p.withRelay(func(relay *DurableRelay) { keys = relay.OperationalState().UndeliveredMailboxEventKeys })
	return keys
}

// spawnTestPeer serves every connection, one at a time, until shut down.
func spawnTestPeer(t *testing.T, root, sessionID string, steps ...peerStep) *testPeer {
	return startTestPeer(t, root, sessionID, steps, false, false)
}

// spawnStalledTestPeer answers Hello, then stops reading so a large submit
// frame fills the socket buffer. Exercises the bounded frame write.
func spawnStalledTestPeer(t *testing.T, root, sessionID string) *testPeer {
	return startTestPeer(t, root, sessionID, nil, false, true)
}

// spawnTestPeerOnce accepts exactly one connection, then drops the listener
// before the connection handler runs. A later resubmit cannot connect, which
// is how a target that died after a post-write failure looks.
func spawnTestPeerOnce(t *testing.T, root, sessionID string, steps ...peerStep) *testPeer {
	return startTestPeer(t, root, sessionID, steps, true, false)
}

func startTestPeer(t *testing.T, root, sessionID string, steps []peerStep, once, stallAfterHello bool) *testPeer {
	t.Helper()
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	relay, err := openRelay(t, root, sessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	listener := testListenLocal(t, filepath.Join(root, peerControlSocket))
	ctx, cancel := context.WithCancel(context.Background())
	peer := &testPeer{relay: relay, steps: steps, attempts: make(chan peerAttempt, 64), cancel: cancel}
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	peer.served.Go(func() {
		defer stop()
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			if once {
				// Drop the socket before the connection handler runs, so a
				// later resubmit cannot connect.
				listener.Close()
			}
			closeStream := context.AfterFunc(ctx, func() { stream.Close() })
			peer.serveConnection(ctx, stream, stallAfterHello)
			closeStream()
			stream.Close()
			if once {
				return
			}
		}
	})
	t.Cleanup(peer.shutdown)
	return peer
}

func (p *testPeer) nextAttempt(t *testing.T) peerAttempt {
	t.Helper()
	select {
	case attempt := <-p.attempts:
		return attempt
	case <-time.After(5 * time.Second):
		t.Fatal("the peer should receive a submit frame")
		return peerAttempt{}
	}
}

func (p *testPeer) noAttempt(t *testing.T) {
	t.Helper()
	select {
	case attempt := <-p.attempts:
		t.Fatalf("the accelerator must not submit to this target: %+v", attempt)
	case <-time.After(100 * time.Millisecond):
	}
}

// shutdown is Rust's task abort: the listener and the served connection
// close, and the serving goroutine is joined.
func (p *testPeer) shutdown() {
	p.cancel()
	p.served.Wait()
}

func (p *testPeer) frontStep() peerStep {
	p.stepsMu.Lock()
	defer p.stepsMu.Unlock()
	if len(p.steps) == 0 {
		return nil
	}
	return p.steps[0]
}

func (p *testPeer) popStep() peerStep {
	p.stepsMu.Lock()
	defer p.stepsMu.Unlock()
	if len(p.steps) == 0 {
		return peerStepRelay{}
	}
	step := p.steps[0]
	p.steps = p.steps[1:]
	return step
}

func (p *testPeer) handle(envelope core.RelayRequestEnvelope) core.RelayResponseBody {
	p.relayMu.Lock()
	defer p.relayMu.Unlock()
	return p.relay.Handle(envelope).Body
}

func (p *testPeer) serveConnection(ctx context.Context, stream net.Conn, stallAfterHello bool) {
	if tcp, ok := stream.(*net.TCPConn); ok && stallAfterHello {
		// A Windows worker's socket is loopback TCP, whose receive window
		// grows to megabytes; a small one fills as a Unix socket's buffer
		// does, so a stalled peer still holds a large frame's writer.
		if err := tcp.SetReadBuffer(4096); err != nil {
			panic(fmt.Sprintf("shrink the stalled peer's receive buffer: %v", err))
		}
	}
	reader := bufio.NewReader(stream)
	for {
		line, ok, err := readBoundedLine(reader, core.MaxFrameBytes)
		if err != nil || !ok {
			return
		}
		var envelope core.RelayRequestEnvelope
		if json.Unmarshal([]byte(line), &envelope) != nil {
			return
		}
		var body core.RelayResponseBody
		_, hello := envelope.Request.(core.RelayRequestHello)
		switch request := envelope.Request.(type) {
		case core.RelayRequestHello:
			if _, incompatible := p.frontStep().(peerStepIncompatibleProtocol); incompatible {
				p.popStep()
				body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
					Code:      core.RelayErrorCodeIncompatibleProtocol,
					Message:   "test target speaks an older protocol",
					Retryable: false,
				}}
			} else {
				body = p.handle(envelope)
			}
		case core.RelayRequestSubmitPeerMailbox:
			p.attempts <- peerAttempt{
				commandID:      request.CommandID,
				eventKey:       request.Event.Key,
				event:          request.Event,
				afterEventKeys: append([]string{}, request.AfterEventKeys...),
			}
			switch step := p.popStep().(type) {
			case peerStepRelay:
				body = p.handle(envelope)
			case peerStepDropConnection, peerStepIncompatibleProtocol:
				return
			case peerStepAcceptThenDrop:
				p.handle(envelope)
				return
			case peerStepRefuse:
				body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
					Code:      core.RelayErrorCodeInvalidState,
					Message:   "test refusal",
					Retryable: false,
				}}
			case peerStepDelay:
				select {
				case <-step.release:
				case <-ctx.Done():
					return
				}
				body = p.handle(envelope)
			}
		default:
			return
		}
		reply, err := json.Marshal(core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            body,
		})
		if err != nil {
			return
		}
		if _, err := stream.Write(append(reply, '\n')); err != nil {
			return
		}
		if hello && stallAfterHello {
			// Keep both halves open but never read again, so a later submit
			// frame can only fill the socket buffer.
			<-ctx.Done()
			return
		}
	}
}

func writeWorkerIdentity(t *testing.T, root, sessionID string, parentSessionID *string, kind *core.SubagentKind, oracle bool, instanceID string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	var taskName *string
	if parentSessionID != nil {
		name := "task-" + sessionID
		taskName = &name
	}
	peer := core.WorkerPeerInfo{
		SessionID:       sessionID,
		ParentSessionID: parentSessionID,
		SubagentKind:    kind,
		Orchestrator:    false,
		Oracle:          oracle,
		TaskName:        taskName,
	}
	body, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerPeerFile), body, 0o666); err != nil {
		t.Fatal(err)
	}
	ownership := core.WorkerOwnership{
		Version:          core.WorkerOwnershipVersion,
		WorkspaceID:      core.DefaultWorkspaceID,
		SessionID:        sessionID,
		ProfileID:        "test",
		BundleID:         "bundle",
		TargetTemplateID: "local",
		InstanceID:       &instanceID,
	}
	body, err = json.Marshal(ownership)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, peerOwnershipFile), body, 0o666); err != nil {
		t.Fatal(err)
	}
}

// workerPair is a parent worker root and its borrowed child's sibling root.
type workerPair struct {
	temporary  string
	parentRoot string
	childRoot  string
}

func newWorkerPair(t *testing.T, instanceID string) workerPair {
	t.Helper()
	// Short (testShortTempRoot), so parallel macOS tests stay below sun_path's 104 bytes.
	temporary, err := os.MkdirTemp(testShortTempRoot(), "")
	if err != nil {
		t.Fatalf("short peer socket directory: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(temporary) })
	pair := workerPair{
		temporary:  temporary,
		parentRoot: filepath.Join(temporary, peerTestParentID),
		childRoot:  filepath.Join(temporary, peerTestChildID),
	}
	writeWorkerIdentity(t, pair.parentRoot, peerTestParentID, nil, nil, false, instanceID)
	parent := peerTestParentID
	worker := core.SubagentKindWorker
	writeWorkerIdentity(t, pair.childRoot, peerTestChildID, &parent, &worker, false, instanceID)
	return pair
}

// delayedPeerStep is a step that blocks the target until the returned
// release fires.
func delayedPeerStep() (peerStep, func()) {
	release := make(chan struct{}, 1)
	return peerStepDelay{release: release}, func() { release <- struct{}{} }
}

func testLocalPeer(t *testing.T, root string) *localPeer {
	t.Helper()
	local := loadLocalPeer(root)
	if local == nil {
		t.Fatal("the worker root stages its peer identity")
	}
	return local
}

func peerParentMessage(eventKey string) core.MailboxEvent {
	return core.MailboxEvent{
		Key:         eventKey,
		Source:      "parent",
		Wake:        true,
		CreatedAtMs: 7,
		Body:        core.MailboxEventBodyParentMessage{Text: "carry on"},
	}
}

func TestExactHexIDsResolveWhilePrefixesAndSelfFallThrough(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := testLocalPeer(t, pair.parentRoot)

	target, ok := peer.resolveTarget(peerTestChildID)
	if !ok {
		t.Fatal("own borrowed child")
	}
	if !target.ownChild || target.root != pair.childRoot {
		t.Fatalf("%+v", target)
	}

	// The daemon's IDs are lowercase, but a caller may send uppercase hex.
	uppercase, ok := peer.resolveTarget(strings.ToUpper(peerTestChildID))
	if !ok {
		t.Fatal("normalized exact id")
	}
	if uppercase.root != pair.childRoot {
		t.Fatal(uppercase.root)
	}

	for _, prefix := range []string{"", "b", peerTestChildID[:16]} {
		if _, ok := peer.resolveTarget(prefix); ok {
			t.Fatalf("a short prefix must use the daemon's global ambiguity check: %q", prefix)
		}
	}
	if _, ok := peer.resolveTarget(peerTestChildID + "/.."); ok {
		t.Fatal("path text is never a session id")
	}
	if _, ok := peer.resolveTarget(peerTestParentID); ok {
		t.Fatal("no self-send")
	}
}

func TestOwnParentResolvesOnlyFromItsChild(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	parent := testLocalPeer(t, pair.childRoot)
	target, ok := parent.resolveParent()
	if !ok {
		t.Fatal("colocated parent")
	}
	if target.ownChild || target.peer.SessionID != peerTestParentID || target.root != pair.parentRoot {
		t.Fatalf("%+v", target)
	}

	// The parent does not resolve its parent: it has none.
	if _, ok := testLocalPeer(t, pair.parentRoot).resolveParent(); ok {
		t.Fatal("the parent has no parent")
	}
}

func TestCrossInstanceOwnershipNeverResolves(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	parent := peerTestParentID
	worker := core.SubagentKindWorker
	writeWorkerIdentity(t, pair.childRoot, peerTestChildID, &parent, &worker, false, "another-instance")
	if _, ok := testLocalPeer(t, pair.parentRoot).resolveTarget(peerTestChildID); ok {
		t.Fatal("another instance's child must not resolve")
	}
}

// A reviewer or oracle child reports through the daemon's review/oracle
// path; it must never message its parent over the parent's mailbox.
func TestReviewerAndOracleChildrenNeverResolveADirectParent(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	parent := peerTestParentID
	for _, sibling := range []struct {
		id     string
		kind   core.SubagentKind
		oracle bool
	}{
		{peerTestReviewer, core.SubagentKindReviewer, false},
		{peerTestOracleID, core.SubagentKindOracle, true},
	} {
		kind := sibling.kind
		root := filepath.Join(pair.temporary, sibling.id)
		writeWorkerIdentity(t, root, sibling.id, &parent, &kind, sibling.oracle, peerTestInstance)
		child := testLocalPeer(t, root)
		if _, ok := child.resolveParent(); ok {
			t.Fatalf("%s must use the daemon for parent messages", kind)
		}
		if _, ok := child.resolveTarget(peerTestParentID); ok {
			t.Fatalf("%s must not bypass daemon routing", kind)
		}
	}
}

func TestReviewerOracleAndUnrelatedSiblingsFallThrough(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := testLocalPeer(t, pair.parentRoot)
	parent := peerTestParentID
	for _, sibling := range []struct {
		id     string
		kind   core.SubagentKind
		oracle bool
	}{
		{peerTestReviewer, core.SubagentKindReviewer, false},
		{peerTestOracleID, core.SubagentKindOracle, true},
	} {
		kind := sibling.kind
		root := filepath.Join(pair.temporary, sibling.id)
		writeWorkerIdentity(t, root, sibling.id, &parent, &kind, sibling.oracle, peerTestInstance)
		if _, ok := peer.resolveTarget(sibling.id); ok {
			t.Fatalf("%s must not receive direct peer mail", kind)
		}
	}
	unrelated := filepath.Join(pair.temporary, peerTestUnrelated)
	worker := core.SubagentKindWorker
	writeWorkerIdentity(t, unrelated, peerTestUnrelated, nil, &worker, false, peerTestInstance)
	if _, ok := peer.resolveTarget(peerTestUnrelated); ok {
		t.Fatal("an unrelated sibling must not resolve")
	}
}

func TestMissingOrOlderIdentityDisablesTheAcceleratorCleanly(t *testing.T) {
	temporary := t.TempDir()
	if loadLocalPeer(temporary) != nil {
		t.Fatal("a root without identity files")
	}

	// A root written before peer.json existed stays on the daemon path.
	old := filepath.Join(temporary, "old-root")
	if err := os.MkdirAll(old, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, peerOwnershipFile), []byte(`{"version":3,"workspace_id":"w","session_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profile_id":"p","bundle_id":"b","target_template_id":"t"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	if loadLocalPeer(old) != nil {
		t.Fatal("a root without peer.json")
	}

	// A malformed peer identity is ignored, not fatal to the worker.
	broken := filepath.Join(temporary, "broken-root")
	if err := os.MkdirAll(broken, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, core.WorkerPeerFile), []byte("{"), 0o666); err != nil {
		t.Fatal(err)
	}
	if loadLocalPeer(broken) != nil {
		t.Fatal("a malformed peer.json")
	}
}

func TestConnectPeerSocketHandlesLongPathsWithoutChangingCurrentDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Unix socket path's sun_path limit: a Windows worker's socket is a loopback port named by a descriptor file, whose path has no such limit")
	}
	peerRoot, err := os.MkdirTemp(testShortTempRoot(), "")
	if err != nil {
		t.Fatalf("short peer socket test root: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(peerRoot) })
	longRoot := peerRoot
	for len(filepath.Join(longRoot, peerControlSocket)) <= 150 {
		longRoot = filepath.Join(longRoot, "deep-peer-socket-component")
		if err := os.Mkdir(longRoot, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	socket := filepath.Join(longRoot, peerControlSocket)
	if len(socket) <= 150 {
		t.Fatalf("socket path %d bytes", len(socket))
	}

	shortRoot, err := os.MkdirTemp(testShortTempRoot(), "")
	if err != nil {
		t.Fatalf("short socket alias directory: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(shortRoot) })
	aliasedRoot := filepath.Join(shortRoot, "peer")
	if err := os.Symlink(longRoot, aliasedRoot); err != nil {
		t.Fatal(err)
	}
	listenerPath := filepath.Join(aliasedRoot, peerControlSocket)
	if len(listenerPath) > core.UnixSocketPathLimit() {
		t.Fatalf("listener path %d bytes", len(listenerPath))
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: listenerPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	originalDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	stream, err := connectPeerSocket(context.Background(), socket)
	if err != nil {
		t.Fatal(err)
	}
	if current, err := os.Getwd(); err != nil || current != originalDirectory {
		t.Fatalf("current directory %q, %v; was %q", current, err, originalDirectory)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()
	accepted.Close()
}

func TestSubmitPeerMailboxDeliversOnceAcrossIdempotentResubmits(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID)
	send, ok := testLocalPeer(t, pair.parentRoot).prepareSendMessage(peerTestChildID, "request-1", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	if send.eventKey != "subagent-message-request-1" {
		t.Fatal(send.eventKey)
	}

	first := submitPeerMailboxTo(context.Background(), &send.target, &send.event, nil)
	if _, accepted := first.(peerSubmitAccepted); !accepted {
		t.Fatalf("%#v", first)
	}
	attempt := peer.nextAttempt(t)
	if attempt.commandID != core.MailboxCommandID(send.eventKey) || attempt.eventKey != send.eventKey {
		t.Fatalf("%+v", attempt)
	}
	if !reflect.DeepEqual(attempt.event.Body, core.MailboxEventBody(core.MailboxEventBodyParentMessage{Text: "keep going"})) {
		t.Fatalf("%#v", attempt.event.Body)
	}

	// A lost-ACK resubmit of the same event returns Accepted from the
	// target's Layer-1 ledger and must not add a second wake.
	second := submitPeerMailboxTo(context.Background(), &send.target, &send.event, nil)
	if _, accepted := second.(peerSubmitAccepted); !accepted {
		t.Fatalf("%#v", second)
	}
	if retried := peer.nextAttempt(t); retried.commandID != attempt.commandID {
		t.Fatal(retried.commandID)
	}
	if keys := peer.undelivered(); !reflect.DeepEqual(keys, []string{send.eventKey}) {
		t.Fatalf("%v", keys)
	}
}

// A peer that answers Hello and then stops reading must not hold the sender
// past the frame deadline: a large submit frame fills the socket buffer, the
// bounded write expires, and the ambiguous frame is reported as a lost ACK
// so the idempotent resubmit decides.
func TestStalledPeerBoundsTheSubmitWriteAndReportsALostAck(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	spawnStalledTestPeer(t, pair.childRoot, peerTestChildID)
	text := strings.Repeat("x", 2*1024*1024)
	if runtime.GOOS == "windows" {
		// Loopback TCP buffers more than a Unix socket: the largest frame
		// the protocol carries.
		text = strings.Repeat("x", core.MaxFrameBytes-64*1024)
	}
	send, ok := testLocalPeer(t, pair.parentRoot).prepareSendMessage(peerTestChildID, "request-big", text, 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	started := time.Now()
	outcome := submitPeerMailboxTo(context.Background(), &send.target, &send.event, nil)
	elapsed := time.Since(started)
	if outcome != (peerSubmitLostAck{}) {
		t.Fatalf("%#v", outcome)
	}
	if elapsed < socketIODeadline {
		t.Fatalf("the bounded write must wait for its deadline: %v", elapsed)
	}
	if elapsed >= socketIODeadline*4 {
		t.Fatalf("the write must not hang past its deadline: %v", elapsed)
	}
}

func TestOlderProtocolSiblingFallsBackBeforeTheSubmitFrame(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.childRoot, peerTestChildID, peerStepIncompatibleProtocol{})
	send, ok := testLocalPeer(t, pair.parentRoot).prepareSendMessage(peerTestChildID, "request-1", "keep going", 7)
	if !ok {
		t.Fatal("the child resolves")
	}
	outcome := submitPeerMailboxTo(context.Background(), &send.target, &send.event, nil)
	if outcome != (peerSubmitExplicitFallback{targetRefused: false}) {
		t.Fatalf("%#v", outcome)
	}
	peer.noAttempt(t)
}

func TestSubmitPeerMailboxToParentUsesTheChildsParentIdentity(t *testing.T) {
	pair := newWorkerPair(t, peerTestInstance)
	peer := spawnTestPeer(t, pair.parentRoot, peerTestParentID)
	event := peerParentMessage(core.SessionMessageEventKey("request-2"))
	child := testLocalPeer(t, pair.childRoot)
	outcome := submitPeerMailboxToParent(context.Background(), child, &event, nil)
	if _, accepted := outcome.(peerSubmitAccepted); !accepted {
		t.Fatalf("%#v", outcome)
	}
	if attempt := peer.nextAttempt(t); attempt.eventKey != event.Key {
		t.Fatal(attempt.eventKey)
	}
}
