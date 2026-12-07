// Port of the `#[cfg(test)]` `duplex_relay_client` of
// mj-session-runtime/src/worker_client/test_fixtures.rs.

package sessionruntime

import (
	"bufio"
	"net"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// duplexRelayClient is a handshaken relay client whose worker is the other
// end of conn, which a test plays by hand.
func duplexRelayClient(conn net.Conn, sessionID string) *RelayClient {
	return &RelayClient{
		bulkSpec:             nil,
		child:                nil,
		input:                conn,
		output:               bufio.NewReader(conn),
		outputCloser:         conn,
		requestTimeout:       relayRPCTimeout,
		abandoned:            nil,
		nextRequest:          1,
		connectionNonce:      1,
		protocolVersion:      core.RelayProtocolVersion,
		sessionID:            sessionID,
		relayVersion:         "duplex-test-peer",
		workerBuild:          nil,
		latestOrdinal:        0,
		latestDigest:         core.RelayEventGenesisDigest,
		subagentAcknowledged: nil,
		subagentQueue:        map[string]core.SubagentQueueChange{},
		subagentPeerAccepted: map[string]struct{}{},
		subagentPublication:  nil,
		knownState:           nil,
		handshakeComplete:    true,
		sshSession:           nil,
		adoptionWaitProgress: nil,
	}
}
