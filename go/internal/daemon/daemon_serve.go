// Port of mj-daemon/src/daemon/serve.rs.

package daemon

import (
	"context"
	"net"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func refreshRuntimeWorkspaces(ctx context.Context, state *RuntimeState) error {
	panic("unported: mj-daemon/src/daemon/serve.rs refresh_runtime_workspaces")
}

func spawnPhoneServer(config core.PhoneConfig, cancellation context.Context, state *RuntimeState, options server.ServerOptions) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/serve.rs spawn_phone_server")
}

func serveClient(ctx context.Context, stream net.Conn, metadata client.DaemonMetadata, state *RuntimeState, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/serve.rs serve_client")
}

// Encoding failure is a reply, not an unexplained connection close.
func writeResponse(ctx context.Context, stream net.Conn, response client.ResponseEnvelope) error {
	panic("unported: mj-daemon/src/daemon/serve.rs write_response")
}

// Nested in `write_response` in Rust.
type writeResponseReplyKind struct {
	reply string
}

// Nested in `write_response` in Rust.
type writeResponseResponseKind struct {
	result sessionruntime.Result[writeResponseReplyKind]
}

func blocking[T any](ctx context.Context, work func() (T, error)) (T, error) {
	panic("unported: mj-daemon/src/daemon/serve.rs blocking")
}

func reachTestHook(ctx context.Context, name string) error {
	panic("unported: mj-daemon/src/daemon/serve.rs reach_test_hook")
}
