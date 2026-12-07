// Port of mj-session-runtime/src/worker_client/exchange.rs.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// slowOperationWarningAfter: finished-warning samples in relay-slow-triage.md
// (2026-12-04): memory p95 38s, hello 24s, acknowledge 18s. These samples
// exclude calls faster than the old threshold.
func slowOperationWarningAfter(request core.RelayRequest) time.Duration {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs slow_operation_warning_after")
}

func transferAction(request core.RelayRequest) (string, bool) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs transfer_action")
}

// CallMany pipelines independent observations over the existing ordered wire
// format. A framed rejection belongs to its slot; transport or framing
// failure invalidates the entire connection, including all outstanding
// replies.
func (c *RelayClient) CallMany(ctx context.Context, requests []core.RelayRequest) ([]Result[core.RelayResponsePayload], error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call_many")
}

func (c *RelayClient) Call(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call")
}

// CallUntil runs call unless interrupted closes first, for a request the
// caller must be able to leave while the worker is still answering it.
//
// Leaving an exchange abandons the connection, as a timeout does: the worker
// may still send the reply, and it would be read as the next call's response.
// Later calls on this client fail with that cause, so the caller reconnects
// deliberately. The request itself is not cancelled; whatever the worker
// already did stays durable on its side. completed is false when interrupted.
func CallUntil[T any](ctx context.Context, c *RelayClient, interrupted <-chan struct{}, call func(ctx context.Context, c *RelayClient) (T, error)) (value T, completed bool, err error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call_until")
}

func (c *RelayClient) CallWithTimeout(ctx context.Context, request core.RelayRequest, timeout time.Duration) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call_with_timeout")
}

// callWithDeadline is Call with an optional deadline; nil means the client's
// request timeout.
func (c *RelayClient) callWithDeadline(ctx context.Context, request core.RelayRequest, timeout *time.Duration) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call_with_deadline")
}

func (c *RelayClient) callHello(ctx context.Context, request core.RelayRequest, timeout time.Duration) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::call_hello")
}

// exchange writes one request frame and reads the reply that belongs to it.
//
// The connection is strictly sequential, so giving up on a reply does not
// cancel it: the relay may still answer, and that answer would be read as the
// next call's response. Timeouts therefore abandon the connection rather than
// the single call. Every later call fails immediately with the true cause, so
// callers reconnect deliberately instead of chasing a mismatched response ID.
// This matters most where a short bookkeeping deadline and a long compaction
// deadline share one connection. A nil timeout is the client's own.
func (c *RelayClient) exchange(ctx context.Context, envelope *core.RelayRequestEnvelope, operation string, timeout *time.Duration, kind ExchangeKind) (string, error) {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::exchange")
}

func (c *RelayClient) requestIDFor(sequence uint64) string {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::request_id_for")
}

func (c *RelayClient) requestID() string {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs RelayClient::request_id")
}

func isPipelineableRead(request core.RelayRequest) bool {
	panic("unported: mj-session-runtime/src/worker_client/exchange.rs is_pipelineable_read")
}
