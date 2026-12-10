// Port of the `#[cfg(test)]` items of mj-session-runtime/src/worker_client/test_fixtures.rs,
// and the helpers the worker client's tests share.

package sessionruntime

import (
	"bufio"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// duplexRelayClient is a RelayClient over an in-memory connection, for a peer
// that plays the worker in the test (Rust's `duplex_relay_client`).
func duplexRelayClient(controller net.Conn, sessionID string) *RelayClient {
	return duplexRelayClientAt(controller, sessionID, core.RelayProtocolVersion)
}

// duplexRelayClientAt is a duplex client that negotiated protocolVersion
// (Rust's `duplex_relay_client_at`).
func duplexRelayClientAt(controller net.Conn, sessionID string, protocolVersion uint32) *RelayClient {
	output, activity := relayOutputReader(controller)
	return &RelayClient{
		input:                controller,
		output:               output,
		readActivity:         activity,
		outputCloser:         controller,
		requestTimeout:       relayRPCTimeout,
		nextRequest:          1,
		connectionNonce:      1,
		protocolVersion:      protocolVersion,
		sessionID:            sessionID,
		relayVersion:         "duplex-test-peer",
		latestDigest:         core.RelayEventGenesisDigest,
		subagentQueue:        map[string]core.SubagentQueueChange{},
		subagentPeerAccepted: map[string]struct{}{},
		handshakeComplete:    true,
	}
}

// connectWithTimeout is Rust's `RelayClient::connect_with_timeout`: one
// duration for the request and the handshake.
func connectWithTimeout(ctx context.Context, spec *core.CommandSpec, sessionID string, timeout time.Duration) (*RelayClient, error) {
	return ConnectRelayClientWithTimeouts(ctx, spec, sessionID, timeout, timeout)
}

// readRequestFrame reads one request frame a peer was sent.
func readRequestFrame(reader *bufio.Reader) (core.RelayRequestEnvelope, error) {
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return core.RelayRequestEnvelope{}, err
	}
	var envelope core.RelayRequestEnvelope
	if err := envelope.UnmarshalJSON(line); err != nil {
		return core.RelayRequestEnvelope{}, err
	}
	return envelope, nil
}

// writeResponseFrame writes one response frame, newline included.
func writeResponseFrame(writer io.Writer, response core.RelayResponseEnvelope) error {
	frame, err := core.SerdeJSON(response)
	if err != nil {
		return err
	}
	_, err = writer.Write(append(frame, '\n'))
	return err
}

// requireEqual fails the test unless want and got are equal as Rust's derived
// PartialEq compares them.
func requireEqual(t *testing.T, want any, got any, description string) {
	t.Helper()
	if !core.ValueEqual(want, got) {
		t.Fatalf("%s: want %#v, got %#v", description, want, got)
	}
}
