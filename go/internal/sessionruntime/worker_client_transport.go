// Port of mj-session-runtime/src/worker_client/transport.rs.

package sessionruntime

import (
	"bufio"
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// logRelayClientFailure keeps per-request diagnostics at debug. The session
// actor owns reachability transitions; logging here would warn again for
// every connection and retry.
func logRelayClientFailure(relay *RelayClient, operation string, requestID string, err error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs log_relay_client_failure")
}

// Close is Rust's Drop: it detaches or stops the proxy and reaps it.
func (c *RelayClient) Close() {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs RelayClient::drop")
}

// reapDroppedRelayProxy lets EOF traverse a proxy launcher, then stops and
// reaps it without relying on a context that may already be gone.
func reapDroppedRelayProxy(child *targets.ProxyChild, sessionID string) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs reap_dropped_relay_proxy")
}

func reapKilledRelayProxy(child *targets.ProxyChild, sessionID string) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs reap_killed_relay_proxy")
}

func credentialSnapshot(payload core.RelayResponsePayload) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs credential_snapshot")
}

func skillsSyncState(payload core.RelayResponsePayload) (core.SkillsSyncState, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs skills_sync_state")
}

func githubTokenSnapshot(payload core.RelayResponsePayload) (core.GithubTokenSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs github_token_snapshot")
}

// ReadBoundedFrame reads one newline-terminated frame; ok is false at EOF.
func ReadBoundedFrame(ctx context.Context, reader *bufio.Reader, kind ExchangeKind) (line string, ok bool, err error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs read_bounded_frame")
}

func ReadBoundedFrameWithLimit(ctx context.Context, reader *bufio.Reader, maximumBytes int, kind ExchangeKind) (line string, ok bool, err error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs read_bounded_frame_with_limit")
}

func ClipCatchUpPage(page RelayEventPage, previous *core.RelayCursor, frontier *core.RelayCursor) (RelayEventPage, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs clip_catch_up_page")
}

func DecodeRelayResponse(line string, requestID string, protocol uint32) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs decode_relay_response")
}

func DecodeRelayHelloResponse(line string, requestID string) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/transport.rs decode_relay_hello_response")
}
