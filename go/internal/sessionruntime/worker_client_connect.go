// Port of mj-session-runtime/src/worker_client/connect.rs.

package sessionruntime

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func ConnectRelayClient(ctx context.Context, spec *core.CommandSpec, expectedSessionID string) (*RelayClient, error) {
	return ConnectRelayClientWithTimeouts(ctx, spec, expectedSessionID, relayRPCTimeout, relayHandshakeTimeout)
}

// ConnectRelayClientWithTimeouts starts a relay proxy and completes its
// handshake, retrying while the remote `sshd` is turning fresh connections
// away before authentication, and while the worker has not bound its control
// socket yet.
//
// The whole daemon reconnects at once after a restart, which is exactly when a
// host at its `MaxStartups` ceiling drops the surplus. Those rejections say
// nothing about the worker, so escalating one to worker recovery would
// destroy a healthy session. A worker that was started moments ago has
// usually not bound its socket yet; that is routine too, as long as the
// socket appears within workerSocketRetryDelays.
func ConnectRelayClientWithTimeouts(ctx context.Context, spec *core.CommandSpec, expectedSessionID string, requestTimeout time.Duration, handshakeTimeout time.Duration) (*RelayClient, error) {
	purpose := fmt.Sprintf("%s for session %s", spec.Purpose, expectedSessionID)
	refusals := core.SshRefusalRetryForCommand(spec)
	socketWaits := 0
	for {
		client, failure := connectAttempt(ctx, spec, expectedSessionID, requestTimeout, handshakeTimeout, refusals.Walk())
		if failure == nil {
			return client, nil
		}
		if failure.Retry == nil {
			return nil, failure.Err
		}
		var delay time.Duration
		switch retry := failure.Retry.(type) {
		// The shared routine every refused ssh command uses decides the wait
		// and the logging: a MaxSessions refusal is routine while sessions
		// start and goes to debug, one before authentication stays a warning
		// (R7-1). A refusal that lasts its time bound fails the connect with
		// the error naming its causes; the caller that no longer wants the
		// worker ends the retries sooner by cancelling ctx.
		case ConnectRetryRefused:
			destination := ""
			if spec.SSHDestination != nil {
				destination = *spec.SSHDestination
			}
			next, persisted := refusals.Next(retry.Refusal, retry.WalksOn, destination, purpose, retry.Stderr)
			if persisted != nil {
				return nil, fmt.Errorf("%s: %w", persisted.Error(), failure.Err)
			}
			delay = next
		case ConnectRetrySocketMissing:
			if socketWaits >= len(workerSocketRetryDelays) {
				slog.Debug("the worker's control socket is still missing; giving up on this connection",
					"session_id", expectedSessionID,
					"purpose", purpose,
					"operation", "hello",
					"attempts", socketWaits+1,
					"error", failure.Err.Error())
				return nil, failure.Err
			}
			delay = workerSocketRetryDelays[socketWaits]
			socketWaits++
			// The session ran, so its shard accepted it: only a refusal
			// advances the walk. The retry starts on the same shard instead
			// of visiting, and maybe opening, another.
			refusals.Walk().RetryLastShard()
			slog.Debug("the worker has not bound its control socket yet; retrying",
				"session_id", expectedSessionID,
				"purpose", purpose,
				"attempt", socketWaits,
				"delay_ms", delay.Milliseconds())
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// connectAttempt is one proxy launch and handshake.
//
// When the proxy runs over a shared SSH connection, a session is leased first
// (opening a master if needed) and kept for the life of the proxy.
func connectAttempt(ctx context.Context, spec *core.CommandSpec, expectedSessionID string, requestTimeout time.Duration, handshakeTimeout time.Duration, walk *core.SshWalk) (*RelayClient, *ConnectFailure) {
	defer enterActorControlWait(ctx)()
	if spec.SSHDestination == nil {
		return spawnAndHandshake(ctx, spec, expectedSessionID, requestTimeout, handshakeTimeout, nil)
	}
	requestedBulk, hasBulk := spec.SSHBulkVariant()
	requested := spec.Clone()
	// Bound each master check or open, leaving the wait for another
	// opener's locks under caller cancellation alone.
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	master := core.NewCleanupTimeout(executor, core.SSHMasterOpenTimeout)
	// The walk moves into the blocking task, as Rust's `mem::take` moves it,
	// so an abandoned task never shares it with the caller's next attempt.
	walked := *walk
	*walk = core.SshWalk{}
	type preparation struct {
		command core.CommandSpec
		lease   *core.SshSessionLease
		err     error
		walked  core.SshWalk
	}
	handle := core.SpawnBlockingIn(ctx, func() preparation {
		session, err := requested.OpenSSHSession(master, &walked)
		if err != nil {
			return preparation{err: err, walked: walked}
		}
		command, lease := session.IntoParts()
		return preparation{command: command, lease: lease, walked: walked}
	})
	prepared, err := handle.Join(ctx)
	if err != nil {
		failure := PlainConnectFailure(fmt.Errorf("SSH session preparation for the relay proxy failed: %w", err))
		return nil, &failure
	}
	*walk = prepared.walked
	if prepared.err != nil {
		failure := PlainConnectFailure(fmt.Errorf("open the SSH session for the relay proxy: %w", prepared.err))
		return nil, &failure
	}
	client, failure := spawnAndHandshake(ctx, &prepared.command, expectedSessionID, requestTimeout, handshakeTimeout, prepared.lease)
	if failure != nil {
		return nil, failure
	}
	if hasBulk {
		client.bulkSpec = &requestedBulk
	}
	return client, nil
}

// relayMarkedError is an error that carries a RelayTransportDead marker as
// its own text, with the failure it explains behind it: anyhow's
// `error.context(RelayTransportDead::new(..))`.
type relayMarkedError struct {
	dead  *RelayTransportDead
	cause error
}

func (e *relayMarkedError) Error() string { return e.dead.Message + ": " + e.cause.Error() }

func (e *relayMarkedError) Unwrap() []error { return []error{e.dead, e.cause} }

func spawnAndHandshake(ctx context.Context, spec *core.CommandSpec, expectedSessionID string, requestTimeout time.Duration, handshakeTimeout time.Duration, sshSession *core.SshSessionLease) (*RelayClient, *ConnectFailure) {
	return handshakeWithLaunch(ctx, spec, expectedSessionID, requestTimeout, handshakeTimeout, sshSession, targets.SpawnSessionProxy)
}

type relayProxyLaunch func(context.Context, *core.CommandSpec, *core.SshSessionLease) (*targets.ProxyStdio, error)

// Start can block past cancellation. Only an unbuffered handoff transfers
// ownership of the proxy and its work count to the handshake.
func (launch relayProxyLaunch) start(ctx context.Context, spec *core.CommandSpec, sessionID string, lease *core.SshSessionLease) (*targets.ProxyStdio, func(), error) {
	type result struct {
		stdio *targets.ProxyStdio
		err   error
	}
	started := make(chan result)
	proxyEnded := relayProxyWork.begin()
	go func() {
		stdio, err := launch(ctx, spec, lease)
		select {
		case started <- result{stdio, err}:
		case <-ctx.Done():
			if stdio != nil {
				_ = stdio.Stderr.Close()
				client := RelayClient{child: stdio.Child, input: stdio.Stdin, outputCloser: stdio.Stdout, sshSession: lease, sessionID: sessionID}
				client.Close()
			}
			proxyEnded()
		}
	}()
	select {
	case launched := <-started:
		if launched.err != nil {
			proxyEnded()
			return nil, nil, launched.err
		}
		return launched.stdio, proxyEnded, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func handshakeWithLaunch(parent context.Context, requested *core.CommandSpec, expectedSessionID string, requestTimeout, handshakeTimeout time.Duration, sshSession *core.SshSessionLease, launch relayProxyLaunch) (*RelayClient, *ConnectFailure) {
	ctx, cancel := context.WithTimeout(parent, handshakeTimeout)
	defer cancel()
	interrupted := func() (*RelayClient, *ConnectFailure) {
		err := parent.Err()
		if err == nil {
			err = fmt.Errorf("relay hello timed out after %s seconds", relaySeconds(handshakeTimeout))
		}
		failure := PlainConnectFailure(err)
		return nil, &failure
	}
	if ctx.Err() != nil {
		return interrupted()
	}

	spec := requested.Clone()
	stdio, proxyEnded, err := launch.start(ctx, &spec, expectedSessionID, sshSession)
	if err != nil {
		if ctx.Err() != nil {
			return interrupted()
		}
		slog.Debug("could not start relay proxy",
			"session_id", expectedSessionID,
			"operation", "connect",
			"purpose", spec.Purpose,
			"error", err.Error())
		// A local launch whose program is absent can never reach a worker: a
		// local bare session's proxy is the worker binary in its root, so no
		// worker can answer. That is the same transport death as a proxy that
		// exits during hello.
		if core.IsProgramNotFound(err) {
			err = &relayMarkedError{
				dead:  NewRelayTransportDead(fmt.Sprintf("relay proxy program %s is missing", spec.Program)),
				cause: err,
			}
		}
		failure := PlainConnectFailure(err)
		return nil, &failure
	}
	stderrTail := &proxyStderrTail{}
	// The drain keeps logging for the life of the connection, which outlives
	// this connect's context.
	drainCtx := context.WithoutCancel(ctx)
	draining := core.Spawn(func() struct{} {
		defer proxyEnded()
		drainProxyStderr(drainCtx, stdio.Stderr, spec.Purpose, expectedSessionID, stderrTail)
		return struct{}{}
	})
	var nonceBytes [8]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		err = fmt.Errorf("generate relay request nonce: %w", err)
		slog.Warn("could not initialize relay request nonce",
			"session_id", expectedSessionID,
			"operation", "connect",
			"error", err.Error())
		stdio.Child.Close()
		_ = stdio.Stdin.Close()
		_ = stdio.Stdout.Close()
		failure := PlainConnectFailure(err)
		return nil, &failure
	}
	client := &RelayClient{
		bulkSpec:             nil,
		child:                stdio.Child,
		input:                stdio.Stdin,
		output:               bufio.NewReaderSize(stdio.Stdout, 65536),
		outputCloser:         stdio.Stdout,
		requestTimeout:       requestTimeout,
		adoptionWaitProgress: nil,
		abandoned:            nil,
		nextRequest:          1,
		connectionNonce:      binary.LittleEndian.Uint64(nonceBytes[:]),
		protocolVersion:      core.RelayProtocolVersion,
		// Keep the expected identity from process creation onward so a
		// handshake failure and the dropped proxy that follows it remain
		// attributable even when Hello never returns a session ID.
		sessionID:            expectedSessionID,
		relayVersion:         "",
		workerBuild:          nil,
		latestOrdinal:        0,
		latestDigest:         core.RelayEventGenesisDigest,
		subagentAcknowledged: nil,
		subagentQueue:        map[string]core.SubagentQueueChange{},
		subagentPeerAccepted: map[string]struct{}{},
		subagentPublication:  nil,
		knownState:           nil,
		handshakeComplete:    false,
		sshSession:           sshSession,
	}
	if err := client.completeHandshake(ctx, expectedSessionID); err == nil && ctx.Err() == nil {
		client.handshakeComplete = true
		// The drain task keeps logging for the life of the connection.
		return client, nil
	} else {
		if ctx.Err() != nil {
			// Neither caller cancellation nor a missed deadline proves that
			// the worker died. Stop the proxy without waiting for detach grace.
			client.Close()
			return interrupted()
		}
		// Read the proxy's exit status before killing it: a connection the
		// server dropped has already exited 255, and that status is what
		// separates a refused connection from a broken worker.
		var status *int
		if client.child != nil {
			waitCtx, cancel := context.WithTimeout(ctx, relayProxyDetachGrace)
			exit, waitErr := client.child.Wait(waitCtx)
			cancel()
			if waitErr == nil {
				if code, ok := exit.Code(); ok {
					status = &code
				}
			} else {
				// Still running, or unwaitable. Stop the proxy so it closes
				// stderr; otherwise a proxy that is merely slow would hold the
				// drain task open past its grace period and the tail would be
				// lost. The child stays in place so closing `client` reaps it
				// as usual.
				_ = client.child.StartKill()
			}
		}
		tail := proxyStderrTailLines(ctx, draining, stderrTail)
		if ctx.Err() != nil {
			client.Close()
			return interrupted()
		}
		stderr := strings.Join(tail, "\n")
		// Only an SSH launch can be turned away by the transport, and a
		// session whose command printed the start marker has started: its
		// exit 255 is a failure of the worker, not a refusal.
		var refusal core.SshRefusal
		refused := false
		if spec.SSHDestination != nil && status != nil {
			if client.sshSession != nil {
				refusal, refused = client.sshSession.Gate().Refusal(*status, stderr)
			} else {
				refusal, refused = core.SSHRefusal(*status, stderr)
			}
		}
		// The lease tells the ledger what the refusal means: a dead master is
		// rechecked, and a full one sends the next attempt down the walk to
		// another master.
		walksOn := false
		if refused && client.sshSession != nil {
			walksOn = client.sshSession.NoteRefusal(refusal)
		}
		err = attachProxyStderr(err, tail)
		var retry ConnectRetry
		switch {
		case refused:
			retry = ConnectRetryRefused{Refusal: refusal, Stderr: stderr, WalksOn: walksOn}
		case status != nil && workerSocketMissing(stderr):
			retry = ConnectRetrySocketMissing{}
		}
		if retry != nil {
			// A launch that will be retried is logged by the retry. Its proxy
			// has exited and was reaped above, so closing `client` must not
			// report that exit as a second warning.
			client.child.Close()
			client.child = nil
		} else {
			// Anything else is a failure of this proxy or its worker.
			logRelayClientFailure(client, "hello", "relay-hello", err)
		}
		client.Close()
		return nil, &ConnectFailure{Err: err, Retry: retry}
	}
}

// proxyStderrTailLines collects the proxy's trailing stderr.
//
// The caller has already waited for the proxy or killed it, so the drain
// normally reaches EOF at once. The grace period covers the case it cannot: a
// grandchild that inherited stderr keeps the pipe open for as long as it
// lives. Either way the lines already read are returned, since the drain
// publishes them as it goes.
func proxyStderrTailLines(ctx context.Context, draining *core.JoinHandle[struct{}], tail *proxyStderrTail) []string {
	if draining != nil {
		waitCtx, cancel := context.WithTimeout(ctx, relayProxyDetachGrace)
		_, err := draining.Join(waitCtx)
		cancel()
		if err != nil {
			slog.Debug("relay proxy stderr is still open; reporting the lines read so far")
		}
	}
	tail.mu.Lock()
	defer tail.mu.Unlock()
	return append([]string{}, tail.lines...)
}

// attachProxyStderr attaches the proxy's own stderr tail to a failed connect.
// The proxy explains failures the controller cannot see any other way, such as
// a worker socket path longer than `sun_path`.
func attachProxyStderr(err error, lines []string) error {
	if len(lines) == 0 {
		return err
	}
	slog.Debug("failed relay proxy stderr", "stderr", strings.Join(lines, "\n"))
	var headline, cause *string
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Error: "); ok {
			headline = &rest
			break
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		number, rest, ok := strings.Cut(strings.TrimSpace(lines[i]), ": ")
		if ok && number != "" && relayAllASCIIDigits(number) {
			cause = &rest
			break
		}
	}
	var summary string
	switch {
	case headline != nil && cause != nil:
		summary = *headline + ": " + *cause
	case headline != nil:
		summary = *headline
	case cause != nil:
		summary = *cause
	default:
		summary = strings.TrimSpace(lines[0])
	}
	return fmt.Errorf("relay proxy: %s: %w", summary, err)
}

func relayAllASCIIDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// completeHandshake exchanges `Hello` and records what the relay negotiated.
func (c *RelayClient) completeHandshake(ctx context.Context, expectedSessionID string) error {
	response, err := c.callHello(ctx, core.RelayRequestHello{
		ControllerVersion: core.PackageVersion,
		Supported:         core.RelayVersionRangeCurrent,
	})
	if err != nil {
		return err
	}
	hello, ok := response.(core.RelayResponsePayloadHello)
	if !ok {
		return errors.New("relay returned an unexpected hello response")
	}
	if hello.SessionID != expectedSessionID {
		return fmt.Errorf("relay belongs to session %s, not %s", hello.SessionID, expectedSessionID)
	}
	if !core.RelayVersionRangeCurrent.Contains(hello.Negotiated) {
		return fmt.Errorf("relay negotiated unsupported protocol %d; this controller supports %d-%d",
			hello.Negotiated, core.RelayMinProtocolVersion, core.RelayProtocolVersion)
	}
	c.protocolVersion = hello.Negotiated
	c.sessionID = hello.SessionID
	c.relayVersion = hello.RelayVersion
	c.workerBuild = hello.WorkerBuild
	return nil
}

// workerSocketMissing is whether a relay proxy that exited during hello found
// no control socket to connect to. The worker's proxy reports a failed
// connect as "connect worker socket <path>" (`mj-worker`'s `proxy`), and a
// socket file that does not exist yet as ENOENT, or remains after a stopped
// worker as ECONNREFUSED.
func workerSocketMissing(stderr string) bool {
	return strings.Contains(stderr, "connect worker socket") &&
		(strings.Contains(stderr, "No such file or directory") || strings.Contains(stderr, "Connection refused"))
}
