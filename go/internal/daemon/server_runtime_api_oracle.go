// Port of mj-daemon/src/server_runtime/api/oracle.rs.

// `ask_oracle`: a primary's one read-only advisor. The first question starts
// the oracle the way `spawn` starts a child, and later questions reach it the
// way a parent's `send_message` reaches a child.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const acceptedNextAction = "The oracle's answer arrives later as a Mjolnir message. Do independent work meanwhile; if none remains, end your turn with a brief waiting status."

func (a *ApiBackend) askOracle(ctx context.Context, primaryID string, request *core.SubagentToolRequest, prepared *store.PreparedDelegation, message string) (any, error) {
	panic("unported: mj-daemon/src/server_runtime/api/oracle.rs ApiBackend::ask_oracle")
}

// The primary's newest oracle that can still be asked a question.
func (a *ApiBackend) liveOracle(ctx context.Context, primaryID string) (string, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/api/oracle.rs ApiBackend::live_oracle")
}

func (a *ApiBackend) askLiveOracle(ctx context.Context, oracleID string, question string, request *core.SubagentToolRequest) (any, error) {
	panic("unported: mj-daemon/src/server_runtime/api/oracle.rs ApiBackend::ask_live_oracle")
}
