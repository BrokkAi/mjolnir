// Port of mj-session-runtime/src/worker_client/connect.rs.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func ConnectRelayClient(ctx context.Context, spec *core.CommandSpec, expectedSessionID string) (*RelayClient, error) {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::connect")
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
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::connect_with_timeouts")
}

// connectAttempt is one proxy launch and handshake.
//
// When the proxy runs over a shared SSH connection, a session is leased first
// (opening a master if needed) and kept for the life of the proxy.
func connectAttempt(ctx context.Context, spec *core.CommandSpec, expectedSessionID string, requestTimeout time.Duration, handshakeTimeout time.Duration, walk *core.SshWalk) (*RelayClient, *ConnectFailure) {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::connect_attempt")
}

func spawnAndHandshake(ctx context.Context, spec *core.CommandSpec, expectedSessionID string, requestTimeout time.Duration, handshakeTimeout time.Duration, sshSession *core.SshSessionLease) (*RelayClient, *ConnectFailure) {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::spawn_and_handshake")
}

// proxyStderrTailLines collects the proxy's trailing stderr.
//
// The caller has already waited for the proxy or killed it, so the drain
// normally reaches EOF at once. The grace period covers the case it cannot: a
// grandchild that inherited stderr keeps the pipe open for as long as it
// lives. Either way the lines already read are returned, since the drain
// publishes them as it goes.
func proxyStderrTailLines(ctx context.Context, draining *core.JoinHandle[struct{}], tail *proxyStderrTail) []string {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::proxy_stderr_tail")
}

// attachProxyStderr attaches the proxy's own stderr tail to a failed connect.
// The proxy explains failures the controller cannot see any other way, such
// as a worker socket path longer than `sun_path`.
func attachProxyStderr(err error, lines []string) error {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::attach_proxy_stderr")
}

// completeHandshake exchanges `Hello` and records what the relay negotiated.
func (c *RelayClient) completeHandshake(ctx context.Context, expectedSessionID string, handshakeTimeout time.Duration) error {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs RelayClient::complete_handshake")
}

// workerSocketMissing is whether a relay proxy that exited during hello found
// no control socket to connect to. The worker's proxy reports a failed
// connect as "connect worker socket <path>" (`mj-worker`'s `proxy`), and a
// socket file that does not exist yet as ENOENT, or remains after a stopped
// worker as ECONNREFUSED.
func workerSocketMissing(stderr string) bool {
	panic("unported: mj-session-runtime/src/worker_client/connect.rs worker_socket_missing")
}
