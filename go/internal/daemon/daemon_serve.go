// Port of mj-daemon/src/daemon/serve.rs.

package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// cancellationKey is the context key under which a daemon cancellation token
// carries its own cancel function. Rust's CancellationToken is both the
// signal and the means to raise it, so `handle_action` cancels the very token
// the serving loop selects on; a bare context.Context cannot be cancelled by
// the code that only holds it.
type cancellationKey struct{}

// newCancellationToken is `CancellationToken::new()` (or `child_token()` when
// parent is another token): a context cancelled when cancelToken is called on
// it or when parent ends. Cancelling a child never cancels the parent.
func newCancellationToken(parent context.Context) context.Context {
	token, cancel := context.WithCancel(parent)
	return context.WithValue(token, cancellationKey{}, cancel)
}

// cancelToken is `token.cancel()`. It panics when token was not made by
// newCancellationToken: a token nothing can cancel would leave the daemon
// running after a Stop it had acknowledged.
func cancelToken(token context.Context) {
	cancel, ok := token.Value(cancellationKey{}).(context.CancelFunc)
	if !ok {
		panic("daemon cancellation token was not made by newCancellationToken")
	}
	cancel()
}

func refreshRuntimeWorkspaces(ctx context.Context, state *RuntimeState) error {
	return state.refreshWorkspaces(ctx)
}

func spawnPhoneServer(config core.PhoneConfig, cancellation context.Context, state *RuntimeState, options server.ServerOptions) *core.JoinHandle[struct{}] {
	state.setPhoneStatus(client.WebViewerStatusStarting{})
	// The API runtime owns shared resources used by both listeners. A
	// shutdown of the phone listener must not cancel that runtime.
	options.Shutdown, options.ShutdownCancel = context.WithCancel(options.Shutdown)
	return core.Spawn(func() struct{} {
		// Dropping the push future is cancelling its context: it runs only as
		// long as the server does.
		pushCtx, stopPush := context.WithCancel(context.Background())
		defer stopPush()
		push := core.Spawn(func() error { return pushDeliveryRun(pushCtx, state) })
		serving := core.Spawn(func() error {
			args := ServerArgsFromPhoneConfig(&config)
			return servePhone(context.Background(), args, options, state)
		})
		joinServer := func() error {
			result, err := serving.Join(context.Background())
			if err != nil {
				return fmt.Errorf("phone server task failed: %w", err)
			}
			return result
		}
		var result error
		select {
		case <-serving.Done():
			result = joinServer()
			stopPush()
			joinPush(push)
		case <-push.Done():
			joinPush(push)
			// The HTTP server still drains accepted control work on shutdown.
			result = joinServer()
		}
		switch {
		case result == nil && cancellation.Err() != nil:
		case result == nil:
			state.setPhoneStatus(client.WebViewerStatusStopped{})
			state.WebViewer.Publish(client.WebViewerAccessUnavailable{
				Message: "The web viewer stopped unexpectedly. Restart the daemon to restore web access.",
			})
		default:
			slog.Warn("phone server stopped", "error", result.Error())
			state.PublishWebAccess(client.WebViewerAccessUnavailable{
				Message: fmt.Sprintf("Could not start the web viewer: %s", result.Error()),
			})
		}
		return struct{}{}
	})
}

// joinPush waits for the Web Push service and reports why it stopped, as the
// `if let Err(error) = result` arm does.
func joinPush(push *core.JoinHandle[error]) {
	result, err := push.Join(context.Background())
	if err != nil {
		result = fmt.Errorf("Web Push task failed: %w", err)
	}
	if result != nil {
		if errors.Is(result, context.Canceled) || core.IsRuntimeShuttingDown(result) {
			slog.Debug("Web Push service stopped", "error", result.Error())
		} else {
			slog.Error("Web Push service stopped", "error", result.Error())
		}
	}
}

// closedPeer is whether the read failed because the client went away:
// `UnexpectedEof`, `ConnectionReset` or `BrokenPipe`.
func closedPeer(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// replyFirst is the daemon cancellation a request's handler sees on a client
// connection: raising it cancels the daemon, but never before that request's
// reply has been written.
//
// Rust's Stop and PrepareUpgrade handlers cancel the daemon before the reply
// is written. That is safe there: the epilogue then aborts this client task,
// and a tokio abort takes effect only at the next await that has to wait,
// which writing a small reply never does. Go's abort closes the stream at
// once (the AfterFunc in serveClient), so a fast epilogue could close it
// before the reply went out and the client saw the connection drop instead
// of the acknowledgement (#1904). Holding the handler's cancellation until
// the reply is written makes that order impossible.
type replyFirst struct {
	cancellation context.Context
	mu           sync.Mutex
	replied      bool
	requested    bool
}

// token is the cancellation to hand the handler: it reports the daemon's own
// cancellation, and cancelling it asks r.
func (r *replyFirst) token() context.Context {
	return context.WithValue(r.cancellation, cancellationKey{}, context.CancelFunc(r.request))
}

func (r *replyFirst) request() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.replied {
		cancelToken(r.cancellation)
		return
	}
	r.requested = true
}

// written records that the reply was written, or could not be, and raises
// a cancellation the handler asked for meanwhile.
func (r *replyFirst) written() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replied = true
	if r.requested {
		cancelToken(r.cancellation)
	}
}

// peersAreForwarded reports whether a container engine forwards this daemon's
// clients to it, so that their address is the engine's and not loopback:
// Docker uses the bridge gateway, slirp4netns the container's own address. It
// is so only when Mjolnir's launcher runs the daemon in Docker or Podman. The
// launcher publishes the port on the host's loopback address alone and chooses
// a random token, which keeps other containers on the same network out. A
// container without an engine, such as a Kubernetes pod, has neither.
func peersAreForwarded(placement client.DaemonPlacement) bool {
	if _, inContainer := placement.Container(); !inContainer || placement.Runtime == nil {
		return false
	}
	_, engine := placement.Runtime.Engine()
	return engine
}

// acceptClients hands each connection the daemon accepts to serve, until
// stopped is closed and the listener's deadline passes, or accepting fails. It
// closes a connection from a non-loopback peer unless an engine forwards
// this daemon's clients.
//
// Running out of file descriptors passes when some are closed, so accepting
// then resumes after a delay, on the schedule net/http's Server uses. Ending
// instead would end the daemon.
func acceptClients(listener net.Listener, placement client.DaemonPlacement, stopped <-chan struct{}, serve func(net.Conn)) error {
	forwarded := peersAreForwarded(placement)
	exhausted := uint32(0)
	for {
		connection, err := listener.Accept()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
			if exhausted == 0 {
				slog.Warn("no file descriptor is free to accept daemon clients; retrying until one is", "error", err)
			}
			exhausted++
			select {
			case <-stopped:
				return nil
			case <-time.After(core.BackoffDelay(5*time.Millisecond, time.Second, exhausted)):
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("accept Mjolnir daemon client: %w", err)
		}
		exhausted = 0
		select {
		case <-stopped:
			connection.Close()
			return nil
		default:
		}
		peer, _ := connection.RemoteAddr().(*net.TCPAddr)
		if peer == nil || (!peer.IP.IsLoopback() && !forwarded) {
			slog.Warn("rejected non-loopback daemon client", "peer", connection.RemoteAddr())
			connection.Close()
			continue
		}
		serve(connection)
	}
}

// serveClient answers one client's requests until it disconnects, and closes
// stream when it returns, as Rust's by-value stream is dropped. Ending ctx
// closes the stream too, which stops a read the way dropping the task does.
//
// Until a request carries the token, the peer can be anything that reaches the
// port, such as another container on the daemon's network. It then has
// core.AuthHandshakeTimeout in total to send one, so that silent peers cannot
// use up the daemon's file descriptors (#2606). A client behind an SSH tunnel
// asks for an identity proof first; the proof does not extend the time, or a
// peer without the token could stay by asking for more of them. A client that
// has sent the token can stay idle between requests for as long as it likes.
func serveClient(ctx context.Context, stream net.Conn, metadata client.DaemonMetadata, state *RuntimeState, cancellation context.Context) error {
	defer stream.Close()
	defer context.AfterFunc(ctx, func() { _ = stream.Close() })()
	if err := stream.SetDeadline(time.Now().Add(core.AuthHandshakeTimeout)); err != nil {
		return err
	}
	// A request whose reply is not written yet; whatever way serveClient
	// leaves, a stop its handler asked for still takes effect.
	var held *replyFirst
	requestLimit := client.MaxRequestFrameBytes(metadata.Token)
	defer func() {
		if held != nil {
			held.written()
		}
	}()
	for {
		request, err := client.ReadFrameLimited[client.RequestEnvelope](stream, requestLimit)
		if err != nil {
			if closedPeer(err) {
				return nil
			}
			return err
		}
		requestID := request.RequestID
		authenticated := subtle.ConstantTimeCompare([]byte(request.Token), []byte(metadata.Token)) == 1
		if authenticated {
			if err := stream.SetDeadline(time.Time{}); err != nil {
				return err
			}
		}
		// The frozen management subset is served for every protocol version so
		// any Mjolnir build can inspect, stop, or replace this daemon; everything
		// else requires an exact protocol match.
		isManagement := false
		switch request.Action.(type) {
		case client.DaemonActionPing, client.DaemonActionStatus, client.DaemonActionStop,
			client.DaemonActionPrepareUpgrade, client.DaemonActionUpgradeBlockers, client.DaemonActionLaunchIdentity:
			isManagement = true
		default:
		}
		var result client.DaemonResult[client.DaemonReply]
		var failureCode *string
		if prove, ok := request.Action.(client.DaemonActionProveIdentity); ok {
			result = client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentityProof{
				Mac: client.IdentityProof(metadata.Token, prove.Nonce).Sum(nil),
			})
		} else if !authenticated {
			result = client.DaemonErr[client.DaemonReply]("daemon authentication failed")
		} else if request.ProtocolVersion != client.ProtocolVersion && !isManagement {
			result = client.DaemonErr[client.DaemonReply](fmt.Sprintf(
				"incompatible daemon protocol %d; expected %d", request.ProtocolVersion, client.ProtocolVersion))
		} else if cancellation.Err() != nil && !isManagement {
			// A daemon in its epilogue still holds a snapshot in memory and
			// would happily serve it, from a store it has stopped reading and
			// may no longer be able to. The retry reaches a fresh daemon,
			// which either migrates the store or reports the mismatch with the
			// numbers it read itself. Ping, Status, and Stop stay answered:
			// they touch no store, and a client asking a stopping daemon to
			// stop should not be refused.
			result = client.DaemonErr[client.DaemonReply]("daemon is shutting down; retry to reach a fresh daemon")
		} else {
			held = &replyFirst{cancellation: cancellation}
			reply, err := handleAction(ctx, request.Action, &metadata, state, held.token())
			if err != nil {
				result = client.DaemonErr[client.DaemonReply](err.Error())
				// The reply stays in the caller's dialect: a client before
				// FailureCodeProtocol rejects the field.
				if request.ProtocolVersion >= client.FailureCodeProtocol {
					failureCode = client.FailureCodeOf(err)
				}
			} else {
				result = client.DaemonOk(reply)
			}
		}
		// Echo the caller's protocol version: replies must stay readable in the
		// client's own dialect, and the shapes it can receive here are frozen.
		err = writeResponse(ctx, stream, client.ResponseEnvelope{
			ProtocolVersion: request.ProtocolVersion,
			RequestID:       requestID,
			Result:          result,
			FailureCode:     failureCode,
		})
		if held != nil {
			held.written()
			held = nil
		}
		if err != nil {
			return err
		}
	}
}

// Encoding failure is a reply, not an unexplained connection close.
func writeResponse(ctx context.Context, stream net.Conn, response client.ResponseEnvelope) error {
	body, err := marshalFrameBody(response)
	if err != nil {
		return err
	}
	if len(body) <= client.MaxFrameBytes {
		return client.WriteEncodedFrame(stream, body)
	}
	// Inspect only the reply tag; the potentially huge value is skipped.
	var kind writeResponseResponseKind
	if err := json.Unmarshal(body, &kind); err != nil {
		return err
	}
	operation := "error"
	if kind.result.Err == nil {
		operation = kind.result.Value.reply
	}
	message := fmt.Sprintf("Daemon %s response for request %d is too large: %d bytes exceeds the %d-byte limit",
		operation, response.RequestID, len(body), client.MaxFrameBytes)
	slog.Warn("daemon response exceeded frame limit", "request_id", response.RequestID, "operation", operation,
		"encoded_bytes", len(body), "limit", client.MaxFrameBytes)
	response.Result = client.DaemonErr[client.DaemonReply](message)
	return client.WriteFrame(stream, response)
}

// marshalFrameBody is serde_json::to_vec: core.SerdeJSON, so the frame body
// also gets serde's nil-collection normalization and minimal string escaping
// (no HTML escapes from a MarshalJSON method, no \u2028/\u2029).
func marshalFrameBody(value any) ([]byte, error) {
	return core.SerdeJSON(value)
}

// Nested in `write_response` in Rust.
type writeResponseReplyKind struct {
	reply string
}

// Nested in `write_response` in Rust.
type writeResponseResponseKind struct {
	result async.Result[writeResponseReplyKind]
}

// UnmarshalJSON reads `{"result": {"Ok": {"reply": ..}} | {"Err": ..}}`,
// ignoring the reply's value and an error's payload, as serde's derive does
// with `IgnoredAny`.
func (v *writeResponseResponseKind) UnmarshalJSON(data []byte) error {
	var wire struct {
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	switch {
	case len(wire.Result) != 1:
		return errors.New("expected an externally tagged result with one variant")
	case wire.Result["Err"] != nil:
		*v = writeResponseResponseKind{result: async.Result[writeResponseReplyKind]{Err: errors.New("error")}}
		return nil
	case wire.Result["Ok"] != nil:
		var reply struct {
			Reply *string `json:"reply"`
		}
		if err := json.Unmarshal(wire.Result["Ok"], &reply); err != nil {
			return err
		}
		if reply.Reply == nil {
			return errors.New("missing field `reply`")
		}
		*v = writeResponseResponseKind{result: async.Result[writeResponseReplyKind]{Value: writeResponseReplyKind{reply: *reply.Reply}}}
		return nil
	}
	return errors.New("unknown variant of result, expected `Ok` or `Err`")
}

// blocking runs work off the caller's goroutine under an upgrade admission
// for a "database operation", so a handoff waits for it. The work runs under
// the worker lifecycle owner its caller holds: callers pass work that closes
// over their ctx, which already carries that owner, so Rust's
// `owner.scope_blocking(work)` has nothing left to do here. When ctx ends the
// call returns and the work finishes on its own, holding its admission until
// then, as the work of a dropped future does.
func blocking[T any](ctx context.Context, work func() (T, error)) (T, error) {
	activity, err := core.UpgradeActivity("database operation")
	if err != nil {
		var zero T
		return zero, err
	}
	return runBlocking(ctx, activity, work)
}

// blockingDestroy is blocking for a step of the destroy of sessionID: it
// holds a "session destroy" admission instead, which a handoff and a
// graceful stop wait for only up to core.DestroyWaitBound. A destroy's
// target teardown can take minutes, so under "database operation" it would
// hold the handoff for all of it (#3374).
func blockingDestroy[T any](ctx context.Context, sessionID string, work func() (T, error)) (T, error) {
	activity, err := core.UpgradeDestroyActivity(sessionID)
	if err != nil {
		var zero T
		return zero, err
	}
	return runBlocking(ctx, activity, work)
}

// runBlocking runs work off the caller's goroutine and gives activity up
// when the work ends, even after ctx has ended the call.
func runBlocking[T any](ctx context.Context, activity *core.UpgradeWork, work func() (T, error)) (T, error) {
	var zero T
	type finished struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() finished {
		defer activity.Release()
		value, err := work()
		return finished{value, err}
	}).Join(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return zero, err
		}
		return zero, fmt.Errorf("daemon background database task panicked: %w", err)
	}
	return joined.value, joined.err
}

func reachTestHook(ctx context.Context, name string) error {
	if !core.TestHooksEnabled() {
		return nil
	}
	reached, err := core.SpawnBlocking(func() error { return core.ReachTestHook(name) }).Join(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return err
		}
		return fmt.Errorf("test hook task panicked: %w", err)
	}
	return reached
}
