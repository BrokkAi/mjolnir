// Port of the `#[cfg(test)]` items of mj-session-runtime/src/worker_client/test_fixtures.rs,
// and the helpers the worker client's tests share.

package sessionruntime

import (
	"bufio"
	"context"
	"errors"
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
	return &RelayClient{
		input:                controller,
		output:               bufio.NewReader(controller),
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

// projectOverPipe joins the peer before returning its observations. A nil
// payload closes the pipe without a reply, as on a lost acknowledgement.
func projectOverPipe(s *StandaloneSession, catchUp RelayCatchUp, serve func(core.RelayRequest) (core.RelayResponsePayload, error)) (projectionErr, peerErr error) {
	controller, worker := net.Pipe()
	s.Client = duplexRelayClient(controller, s.Materialized.SessionID)
	run := func() error {
		defer worker.Close()
		reader := bufio.NewReader(worker)
		for {
			envelope, err := readRequestFrame(reader)
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			if err != nil {
				return err
			}
			payload, err := serve(envelope.Request)
			if err != nil || payload == nil {
				return err
			}
			if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
				RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion,
				Body: core.RelayResponseBodyOk{Payload: payload},
			}); err != nil {
				return err
			}
		}
	}
	peer := make(chan error, 1)
	go func() { peer <- run() }()
	projectionErr = s.applyCatchUp(context.Background(), catchUp)
	s.Client.Close()
	return projectionErr, <-peer
}

// requireEqual fails the test unless want and got are equal as Rust's derived
// PartialEq compares them.
func requireEqual(t *testing.T, want any, got any, description string) {
	t.Helper()
	if !core.ValueEqual(want, got) {
		t.Fatalf("%s: want %#v, got %#v", description, want, got)
	}
}
