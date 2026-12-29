// Port of mj-session-runtime/src/worker_client.rs.

// Package-level doc is in lib.go. Controller-side client for a session
// relay's JSON-lines proxy.

package sessionruntime

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The Rust module re-exports `mj_client::session::RelayAttachment`; Go
// imports client.RelayAttachment directly.

// SubagentQueueSnapshot is a worker's sub-agent queue as of one read: the
// requests, the completions and the requests a colocated target worker
// already accepted.
type SubagentQueueSnapshot struct {
	Requests     core.SharedSnapshot[[]core.SubagentToolRequest]
	Completions  core.SharedSnapshot[[]core.SubagentCompletion]
	PeerAccepted core.SharedSnapshot[map[string]struct{}]
}

const relayRPCTimeout = 15 * time.Second
const relaySlowOperationWarning = 5 * time.Second

// relayHandshakeTimeout: starting a target-side proxy may page the full worker
// executable in and traverse a container runtime before the relay sees
// `hello`. This 60-second budget applies to both initial connects and
// reconnect handshakes.
const relayHandshakeTimeout = 60 * time.Second

// relayObservationTimeout: loaded hosts can stall observation and queue RPCs
// past the control deadline (#1438, #1363). Match the handshake budget while
// staying inside the worker's 110s and MCP's 120s sub-agent reply windows.
const relayObservationTimeout = relayHandshakeTimeout

// relayHistoryTimeout: an attachment can decompress a transport-sized page
// from cold journal segments. It remains bounded by the relay frame budget,
// but cold or loaded storage needs a filesystem deadline rather than an
// in-memory RPC deadline.
const relayHistoryTimeout = 900 * time.Second

// relayAcknowledgeTimeout: advancing an acknowledgement can durably prune a
// large relay journal. The worker performs that maintenance before replying,
// so it needs a deadline sized for filesystem work rather than ordinary relay
// bookkeeping.
const relayAcknowledgeTimeout = 300 * time.Second

// reviewCaptureTimeout: capturing a review delta runs Git over every workspace
// repository, which is filesystem work on a possibly large tree rather than
// relay bookkeeping.
const reviewCaptureTimeout = 300 * time.Second

const relayProxyDetachGrace = 500 * time.Millisecond
const relayProxyReapPoll = 10 * time.Millisecond

// relayProxyStderrTail is how many trailing stderr lines a failed connect
// reports back to its caller.
const relayProxyStderrTail = 10

// workerSocketRetryDelays are the waits between connection attempts while the
// worker has not bound its control socket yet, 1.55 s in all. The daemon
// connects about 34 ms after starting a worker, and the worker binds its
// socket within about a second: on launch-r9 the next attempt, half a second
// later, got in every time (R9-2).
var workerSocketRetryDelays = [5]time.Duration{
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	800 * time.Millisecond,
}

// proxyStderrTail is the proxy's last relayProxyStderrTail non-empty stderr
// lines, shared with whoever has to report them.
//
// The drain publishes each line here as it reads it, rather than returning
// the whole tail when it finishes. A failed connect has to bound how long it
// waits for the drain, because a proxy that leaves a grandchild holding
// stderr never reaches EOF. Reading the tail from here means that bound costs
// only the lines not yet read, instead of discarding every line already
// collected.
type proxyStderrTail struct {
	mu    sync.Mutex
	lines []string
}

// drainProxyStderr forwards a relay proxy's stderr to the log, one line at a
// time, until the child closes it, keeping the tail in tail. Reporting rather
// than dropping keeps connect failures diagnosable now that the controller no
// longer shares its terminal, and lets a failed connect put the proxy's own
// complaint in the error the caller sees rather than only in the log.
//
// Raw stderr stays at debug. Connect errors carry a one-line cause to the
// lifecycle or actor owner that reports the failure.
func drainProxyStderr(ctx context.Context, errors targets.ProxyReader, purpose string, sessionID string, tail *proxyStderrTail) {
	reader := bufio.NewReader(errors)
	for {
		// tokio's `lines()`: a final line without its newline is still a line.
		text, err := reader.ReadString('\n')
		if len(text) > 0 {
			line := strings.TrimSuffix(text, "\n")
			line = strings.TrimSuffix(line, "\r")
			if !utf8.ValidString(line) {
				slog.WarnContext(ctx, "read relay proxy stderr", "session_id", sessionID, "purpose", purpose, "error", "stream did not contain valid UTF-8")
				return
			}
			if strings.TrimSpace(line) != "" {
				slog.DebugContext(ctx, "relay proxy stderr", "session_id", sessionID, "purpose", purpose, "line", line)
				tail.mu.Lock()
				if len(tail.lines) == relayProxyStderrTail {
					tail.lines = tail.lines[1:]
				}
				tail.lines = append(tail.lines, line)
				tail.mu.Unlock()
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			slog.WarnContext(ctx, "read relay proxy stderr", "session_id", sessionID, "purpose", purpose, "error", err)
			return
		}
	}
}

// AdoptionWait distinguishes a worker waiting for idle from a daemon
// admission wait. Only the former can offer worker destroy advice.
type AdoptionWait struct {
	Blockers   []l10n.Message
	WorkerIdle bool
}

// RelayClient is the controller-side connection to the durable ACP relay
// protocol.
//
// This type does not construct transcript state or request unbounded
// history. Callers persist bounded attachment pages, then acknowledge only a
// frontier that is already durable locally.
//
// One goroutine owns a RelayClient at a time (Rust's `&mut self`): a session
// actor, the lease holder it was handed to, or the task that opened it. Its
// calls are strictly sequential, so it holds no lock.
type RelayClient struct {
	dialObservation func(context.Context) (*RelayClient, error)
	bulkSpec        *core.CommandSpec
	child           *targets.ProxyChild
	input           targets.ProxyWriter
	output          *bufio.Reader
	// outputCloser closes the reader output wraps: dropping the proxy's
	// stdout, which Rust does by dropping the client. Go adds it because a
	// bufio.Reader cannot close what it reads.
	outputCloser io.Closer
	// inflight counts the goroutines that read or write the proxy's pipes
	// for an exchange. A call that gives up (timeout, cancellation) leaves
	// its exchange running, as Rust leaves the abandoned reply in flight;
	// Close closes the pipes, which ends them, and waits for them.
	inflight             sync.WaitGroup
	requestTimeout       time.Duration
	adoptionWaitProgress *async.WatchSender[AdoptionWait]
	// abandoned is why this connection can no longer be used, once a call
	// gave up on a reply that is still in flight. See RelayClient.exchange.
	abandoned       *string
	nextRequest     uint64
	connectionNonce uint64
	protocolVersion uint32
	sessionID       string
	relayVersion    string
	// workerBuild is the content address of the executable the worker is
	// running, as reported in hello. nil from a worker built before the field
	// existed.
	workerBuild          *string
	latestOrdinal        uint64
	latestDigest         string
	subagentAcknowledged *uint64
	subagentQueue        map[string]core.SubagentQueueChange
	// subagentPeerAccepted are the requests a colocated target worker already
	// accepted, from the latest queue page. Published with the queue so the
	// daemon keeps their mailbox route before the target's relay protocol is
	// available.
	subagentPeerAccepted map[string]struct{}
	// subagentPublication is invalidated under this connection's exclusive
	// ownership before applying queue changes; partial-page failures cannot
	// leave a valid stale view.
	subagentPublication *SubagentQueueSnapshot
	// knownState is the operational state the worker last sent on this
	// connection and its digest. A protocol-57 worker skips resending a state
	// that matches it.
	knownState *knownRelayState
	// handshakeComplete is whether the relay handshake has finished. An
	// unestablished proxy dropped on connect cancellation has no protocol
	// stream to drain, so Close stops its process group immediately instead of
	// waiting for detach grace.
	handshakeComplete bool
	// sshSession is the shared-connection session the proxy runs on, held for
	// as long as the proxy runs.
	sshSession *core.SshSessionLease
}

// knownRelayState is an operational state and the digest it was sent with.
type knownRelayState struct {
	Digest string
	State  core.SharedSnapshot[core.RelayOperationalState]
	// Received is State before its times were placed on this host's clock, and
	// Clock is what placed them there.
	Received core.RelayOperationalState
	Clock    core.WorkerClock
	// ArrivedAtMs is client.RelayAttachment.StateArrivedAtMs of State.
	ArrivedAtMs *int64
}
