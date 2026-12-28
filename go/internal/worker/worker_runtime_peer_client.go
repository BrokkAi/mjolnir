// Port of mj-worker/src/worker_runtime/peer_client.rs.

// Colocated worker-to-worker SubmitPeerMailbox client.
//
// A parent and its own borrowed children run under the same OS user, inside
// the same host or container, with sibling worker roots under the worker
// root's parent. That makes the sibling's control.sock reachable without the
// daemon, which is what lets a send_message arrive immediately while the
// daemon is down. This module owns the strict identity checks that make that
// safe and the protocol framing; the caller owns the durable queue
// bookkeeping.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const peerControlSocket = "control.sock"
const peerOwnershipFile = "ownership.json"

// peerSubmitReadTimeout is how long a sender waits for the target relay's
// answer after writing the SubmitPeerMailbox frame.
//
// This is an operational bound, not a correctness bound: the target syncs
// its relay journal to disk under the relay mutex before it can reply, and
// that fsync can be slow under disk or host load. Expiry therefore routes
// strictly to peerSubmitLostAck, which resubmits the exact same idempotent
// command_id before ever withdrawing, so a wrong guess costs only latency,
// never correctness or a duplicate delivery.
const peerSubmitReadTimeout = 15 * time.Second

// peerSubmitOutcome is the outcome of one SubmitPeerMailbox attempt.
//
//sumtype:decl
type peerSubmitOutcome interface{ isPeerSubmitOutcome() }

// peerSubmitAccepted: the target relay accepted the event (possibly
// returning the ordinal of an earlier identical submission).
type peerSubmitAccepted struct {
	// ordinal is the target relay's acceptance ordinal for the event.
	ordinal         uint64
	mailboxDelivery *core.MailboxDeliveryMode
}

// peerSubmitExplicitFallback: nothing was accepted by the target. Either the
// attempt never reached the target's relay (connect failure, incompatible
// protocol, or a frame write failure), or the target explicitly refused it.
//
// targetRefused is true only for an explicit RelayProtocolError answer to
// the SubmitPeerMailbox frame. That distinction matters after a lost ACK: an
// explicit refusal proves the target never accepted the event (its
// already-accepted bypass runs first), so it is safe to withdraw; an
// unreachable target may have accepted the first attempt and must be
// treated as an unknown outcome.
type peerSubmitExplicitFallback struct {
	targetRefused bool
}

// peerSubmitLostAck: the SubmitPeerMailbox frame was written, but no valid
// reply arrived (read timeout, EOF, connection reset, or an unreadable
// reply). The target may have accepted the event; only an idempotent
// resubmit can decide.
type peerSubmitLostAck struct{}

func (peerSubmitAccepted) isPeerSubmitOutcome()         {}
func (peerSubmitExplicitFallback) isPeerSubmitOutcome() {}
func (peerSubmitLostAck) isPeerSubmitOutcome()          {}

// localPeer is a worker's own immutable peer identity and instance scope.
type localPeer struct {
	root       string
	peer       core.WorkerPeerInfo
	instanceID string
}

// peerTarget is a sibling worker that this worker may reach directly.
type peerTarget struct {
	root string
	peer core.WorkerPeerInfo
	// ownChild is true for this worker's own borrowed child; false for this
	// worker's parent.
	ownChild bool
}

// preparedPeerSend is the durable event and deterministic identity of one
// accelerated send.
type preparedPeerSend struct {
	target   peerTarget
	eventKey string
	event    core.MailboxEvent
}

// info is this worker's immutable launch identity.
func (l *localPeer) info() *core.WorkerPeerInfo {
	return &l.peer
}

// resolveParent resolves the parent worker this session may message
// directly.
func (l *localPeer) resolveParent() (peerTarget, bool) {
	if l.peer.ParentSessionID == nil {
		return peerTarget{}, false
	}
	return l.resolveTarget(*l.peer.ParentSessionID)
}

// resolveTarget resolves targetID to a colocated sibling this worker is
// allowed to reach directly.
//
// Only an exact 32-character hexadecimal ID is considered; a short prefix
// falls through to the daemon so it can apply its global ambiguity check.
// The sibling must belong to the same Mjolnir instance, and the relationship
// must be either this worker's own borrowed child or this worker's parent.
// Reviewers, oracles, and unrelated sessions fall through to the daemon.
func (l *localPeer) resolveTarget(targetID string) (peerTarget, bool) {
	targetID, ok := canonicalColocatedID(targetID)
	if !ok || targetID == l.peer.SessionID {
		return peerTarget{}, false
	}
	// The exact-32-hex guard above is also the path-safety guard: such an ID
	// cannot contain a separator or "..", so the sibling root cannot escape
	// the worker root's parent.
	siblingRoot := filepath.Join(filepath.Dir(l.root), targetID)
	var peer core.WorkerPeerInfo
	if !readOptionalJSON(filepath.Join(siblingRoot, core.WorkerPeerFile), &peer) || peer.SessionID != targetID {
		return peerTarget{}, false
	}
	var ownership core.WorkerOwnership
	if !readOptionalJSON(filepath.Join(siblingRoot, peerOwnershipFile), &ownership) || ownership.SessionID != targetID {
		return peerTarget{}, false
	}
	if ownership.InstanceID == nil || *ownership.InstanceID != l.instanceID {
		return peerTarget{}, false
	}
	ownChild := peer.ParentSessionID != nil && *peer.ParentSessionID == l.peer.SessionID &&
		peer.SubagentKind != nil && *peer.SubagentKind == core.SubagentKindWorker &&
		!peer.Oracle
	// A reviewer or oracle session reports to its parent through the
	// daemon's review/oracle path, never through a parent mailbox.
	ownParent := l.peer.ParentSessionID != nil && *l.peer.ParentSessionID == peer.SessionID &&
		l.peer.SubagentKind != nil && *l.peer.SubagentKind == core.SubagentKindWorker &&
		!l.peer.Oracle
	if !ownChild && !ownParent {
		return peerTarget{}, false
	}
	return peerTarget{root: siblingRoot, peer: peer, ownChild: ownChild}, true
}

// prepareSendMessage builds the mailbox event a send_message to targetID
// carries.
//
// The event bodies match what the daemon's own handler writes, so the
// daemon's later catch-up deduplicates the same command_id on the target and
// no second turn starts.
func (l *localPeer) prepareSendMessage(targetID, requestID, text string, createdAtMs int64) (preparedPeerSend, bool) {
	target, ok := l.resolveTarget(targetID)
	if !ok {
		return preparedPeerSend{}, false
	}
	created := uint64(max(createdAtMs, 0))
	var eventKey, source string
	var body core.MailboxEventBody
	if target.ownChild {
		eventKey = core.ParentMessageEventKey(requestID)
		source = "parent"
		body = core.MailboxEventBodyParentMessage{Text: text}
	} else {
		title := l.peer.SessionID
		if l.peer.TaskName != nil {
			title = *l.peer.TaskName
		}
		eventKey = core.SessionMessageEventKey(requestID)
		source = "session_message"
		body = core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: l.peer.SessionID, Title: title},
			Text: text,
		}
	}
	return preparedPeerSend{
		target:   target,
		eventKey: eventKey,
		event: core.MailboxEvent{
			Key:         eventKey,
			Source:      source,
			Wake:        true,
			CreatedAtMs: created,
			Body:        body,
		},
	}, true
}

// loadLocalPeer loads {worker_root}/peer.json and
// {worker_root}/ownership.json.
//
// Missing files, an unreadable file, or an older ownership.json without an
// instance_id disable the local accelerator cleanly: every send then takes
// the daemon path, exactly as before this feature existed.
func loadLocalPeer(root string) *localPeer {
	var peer core.WorkerPeerInfo
	if !readOptionalJSON(filepath.Join(root, core.WorkerPeerFile), &peer) {
		return nil
	}
	var ownership core.WorkerOwnership
	if !readOptionalJSON(filepath.Join(root, peerOwnershipFile), &ownership) {
		return nil
	}
	if ownership.InstanceID == nil {
		return nil
	}
	if ownership.SessionID != peer.SessionID {
		slog.Warn("ignoring mismatched worker peer identity; colocated P2P is disabled",
			"path", root, "peer_session_id", peer.SessionID, "ownership_session_id", ownership.SessionID)
		return nil
	}
	return &localPeer{root: root, peer: peer, instanceID: *ownership.InstanceID}
}

// submitPeerMailboxWithCommit submits event to target, committing its
// durable route first.
//
// beforeSubmit runs only after the target proved a compatible protocol and
// before the first byte of the SubmitPeerMailbox frame is written. A caller
// persists the mailbox-route commitment and delivery uncertainty there, so a
// sender crash after the write cannot make the daemon choose a legacy prompt
// route for the same request. A failure in the callback means nothing was
// written and the caller must fall back.
func submitPeerMailboxWithCommit(ctx context.Context, target *peerTarget, event *core.MailboxEvent, afterEventKeys []string, beforeSubmit func() error) (peerSubmitOutcome, error) {
	socket := filepath.Join(target.root, peerControlSocket)
	stream, err := connectPeer(ctx, socket)
	if err != nil {
		slog.Debug("colocated peer is not reachable", "error", err.Error(), "socket", socket)
		return peerSubmitExplicitFallback{}, nil
	}
	defer stream.Close()
	// Rust drops the attempt at its await when its task is aborted.
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	commandID := core.MailboxCommandID(event.Key)
	reader := bufio.NewReader(stream)
	hello := core.RelayRequestEnvelope{
		RequestID:       commandID + "-hello",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestHello{
			ControllerVersion: core.PackageVersion,
			Supported:         core.RelayVersionRange{Min: core.RelayColocatedP2PProtocol, Max: core.RelayProtocolVersion},
		},
	}
	// A stalled target must never hold the caller past the frame deadline.
	// Nothing of the submit frame has been written yet, so a failed hello is
	// a clean fallback.
	if writePeerFrame(stream, &hello) != nil {
		return peerSubmitExplicitFallback{}, nil
	}
	// A hello is a cheap in-memory answer, so the ordinary frame deadline
	// covers it. Anything slower is treated as unreachable and safely falls
	// back to the daemon route.
	helloReply, err := readPeerReply(stream, reader, hello.RequestID, socketIODeadline)
	if err != nil {
		return peerSubmitExplicitFallback{}, nil
	}
	ok, isOk := helloReply.Body.(core.RelayResponseBodyOk)
	helloPayload, isHello := ok.Payload.(core.RelayResponsePayloadHello)
	if !isOk || !isHello {
		// An incompatible or failed hello happened before the submit frame:
		// nothing was accepted, so the daemon route is safe.
		return peerSubmitExplicitFallback{}, nil
	}
	negotiated := helloPayload.Negotiated
	if !core.PeerProtocolSupportsMailbox(negotiated, event.Body.MinimumRelayProtocol()) {
		return peerSubmitExplicitFallback{}, nil
	}
	// The target proved the compatible protocol. Persist the mailbox route
	// and its delivery uncertainty before the frame can reach it.
	if err := beforeSubmit(); err != nil {
		return nil, err
	}
	submit := core.RelayRequestEnvelope{
		RequestID:       commandID + "-submit",
		ProtocolVersion: negotiated,
		Request: core.RelayRequestSubmitPeerMailbox{
			CommandID:      commandID,
			Event:          *event,
			AfterEventKeys: append([]string{}, afterEventKeys...),
		},
	}
	// A timeout or reset can still leave the newline-terminated frame with
	// the target's line reader (the bytes may have been accepted before the
	// write returned), so this is a lost ACK: only an idempotent resubmit of
	// the same command ID can decide whether the target accepted it.
	if writePeerFrame(stream, &submit) != nil {
		return peerSubmitLostAck{}, nil
	}
	reply, err := readPeerReply(stream, reader, submit.RequestID, peerSubmitReadTimeout)
	if err != nil {
		return peerSubmitLostAck{}, nil
	}
	switch body := reply.Body.(type) {
	case core.RelayResponseBodyOk:
		if accepted, ok := body.Payload.(core.RelayResponsePayloadPeerMailboxAccepted); ok {
			return peerSubmitAccepted{ordinal: accepted.Ordinal, mailboxDelivery: accepted.MailboxDelivery}, nil
		}
		// Anything else is a protocol anomaly after the frame was written:
		// the target's decision is unknown, so it must be resubmitted rather
		// than assumed refused.
		return peerSubmitLostAck{}, nil
	case core.RelayResponseBodyError:
		return peerSubmitExplicitFallback{targetRefused: true}, nil
	}
	return peerSubmitLostAck{}, nil
}

// submitPeerMailboxTo submits event without an extra durable commitment
// step.
func submitPeerMailboxTo(ctx context.Context, target *peerTarget, event *core.MailboxEvent, afterEventKeys []string) peerSubmitOutcome {
	outcome, err := submitPeerMailboxWithCommit(ctx, target, event, afterEventKeys, func() error { return nil })
	if err != nil {
		panic(fmt.Sprintf("a peer submit without a commit step cannot fail: %v", err))
	}
	return outcome
}

// submitPeerMailboxToParent submits an already-built event to this worker's
// parent, when that parent is a colocated sibling. Milestone 4's local
// SubagentFinished delivery uses this same framing.
func submitPeerMailboxToParent(ctx context.Context, local *localPeer, event *core.MailboxEvent, afterEventKeys []string) peerSubmitOutcome {
	target, ok := local.resolveParent()
	if !ok {
		return peerSubmitExplicitFallback{}
	}
	return submitPeerMailboxTo(ctx, &target, event, afterEventKeys)
}

// connectPeer connects to socket within socketIODeadline (Rust's timeout
// around connect_peer_socket).
func connectPeer(ctx context.Context, socket string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, socketIODeadline)
	defer cancel()
	return connectPeerSocket(ctx, socket)
}

// connectPeerSocket connects to a peer's control socket. A path within
// sun_path is dialled directly. A longer one is dialled through an
// owner-only directory under /tmp holding a symlink to the socket's parent,
// so the dial never changes the process's working directory, which an
// in-place reload reads concurrently. The alias setup runs off the caller's
// goroutine, so ctx's deadline covers it as Rust's timeout covers its
// spawn_blocking setup; a setup that outlives ctx removes its own directory.
func connectPeerSocket(ctx context.Context, socket string) (net.Conn, error) {
	if runtime.GOOS == "windows" {
		return connectPeerLocalStream(ctx, socket)
	}
	if len(socket) <= core.UnixSocketPathLimit() {
		return dialPeerSocket(ctx, socket)
	}
	setup := make(chan peerSocketAlias, 1)
	go func() { setup <- makePeerSocketAlias(socket, "mj-p-") }()
	var alias peerSocketAlias
	select {
	case alias = <-setup:
	case <-ctx.Done():
		go func() {
			if abandoned := <-setup; abandoned.tempDir != "" {
				if err := os.RemoveAll(abandoned.tempDir); err != nil {
					slog.Warn("could not remove an abandoned peer socket alias directory", "path", abandoned.tempDir, "error", err.Error())
				}
			}
		}()
		return nil, ctx.Err()
	}
	if alias.tempDir != "" {
		defer core.RemoveAllLeftover(alias.tempDir, core.LeftoverScratch)
	}
	if alias.err != nil {
		return nil, alias.err
	}
	return dialPeerSocket(ctx, alias.socket)
}

// peerSocketAlias is a short path to a peer socket through a symlinked
// directory of tempDir, which the owner removes; err is the setup's failure,
// and tempDir is still set when it failed after creating the directory.
type peerSocketAlias struct {
	tempDir string
	socket  string
	err     error
}

// makePeerSocketAlias is the blocking setup of connectPeerSocket's long-path
// route (Rust's spawn_blocking closure).
func makePeerSocketAlias(socket, prefix string) peerSocketAlias {
	parent, name := filepath.Dir(socket), filepath.Base(socket)
	if parent == socket || name == "" || name == "." || name == string(filepath.Separator) {
		return peerSocketAlias{err: errors.New("peer socket path has no parent directory")}
	}
	canonical, err := core.Canonicalize(parent)
	if err != nil {
		return peerSocketAlias{err: fmt.Errorf("canonicalize peer socket parent %s: %w", parent, err)}
	}
	tempDir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		return peerSocketAlias{err: fmt.Errorf("create short peer socket directory: %w", err)}
	}
	aliasDir := filepath.Join(tempDir, "d")
	if err := os.Symlink(canonical, aliasDir); err != nil {
		return peerSocketAlias{tempDir: tempDir, err: fmt.Errorf("symlink short peer socket directory %s to %s: %w", aliasDir, canonical, err)}
	}
	return peerSocketAlias{tempDir: tempDir, socket: filepath.Join(aliasDir, name)}
}

func dialPeerSocket(ctx context.Context, socket string) (net.Conn, error) {
	var dialer net.Dialer
	stream, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// connectPeerLocalStream connects to a peer's control socket through its
// local socket descriptor, which is how Windows workers publish it (Rust:
// the `cfg(windows)` connect_peer_socket). The connect cannot be cancelled,
// so one that outlives ctx closes its stream.
func connectPeerLocalStream(ctx context.Context, socket string) (net.Conn, error) {
	type result struct {
		stream net.Conn
		err    error
	}
	connected := make(chan result, 1)
	go func() {
		stream, err := core.ConnectLocalStream(socket)
		connected <- result{stream, err}
	}()
	select {
	case outcome := <-connected:
		return outcome.stream, outcome.err
	case <-ctx.Done():
		go func() {
			if outcome := <-connected; outcome.stream != nil {
				_ = outcome.stream.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func canonicalColocatedID(targetID string) (string, bool) {
	if len(targetID) != 32 {
		return "", false
	}
	for i := 0; i < len(targetID); i++ {
		c := targetID[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return "", false
		}
	}
	return core.ASCIILowercase(targetID), true
}

// readOptionalJSON decodes the file at path into value; false when it is
// missing, unreadable or does not parse.
func readOptionalJSON(path string, value any) bool {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		slog.Warn("could not read colocated peer identity", "path", path, "error", err.Error())
		return false
	}
	if err := json.Unmarshal(body, value); err != nil {
		slog.Warn("could not parse colocated peer identity", "path", path, "error", err.Error())
		return false
	}
	return true
}

// writePeerFrame writes one frame within socketIODeadline.
func writePeerFrame(stream net.Conn, envelope *core.RelayRequestEnvelope) error {
	body, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if err := stream.SetWriteDeadline(time.Now().Add(socketIODeadline)); err != nil {
		return err
	}
	_, err = stream.Write(append(body, '\n'))
	return err
}

// readPeerReply reads the reply to requestID within timeout.
func readPeerReply(stream net.Conn, reader *bufio.Reader, requestID string, timeout time.Duration) (core.RelayResponseEnvelope, error) {
	if err := stream.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return core.RelayResponseEnvelope{}, err
	}
	line, ok, err := readBoundedLine(reader, core.MaxFrameBytes)
	if err != nil {
		return core.RelayResponseEnvelope{}, err
	}
	if !ok {
		return core.RelayResponseEnvelope{}, errors.New("colocated peer closed the connection before replying")
	}
	var envelope core.RelayResponseEnvelope
	if err := json.Unmarshal([]byte(line), &envelope); err != nil {
		return core.RelayResponseEnvelope{}, fmt.Errorf("parse colocated peer relay reply: %w", err)
	}
	if envelope.RequestID != requestID {
		return core.RelayResponseEnvelope{}, errors.New("colocated peer relay reply identity mismatch")
	}
	return envelope, nil
}
