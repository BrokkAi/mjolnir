// Port of mj-daemon/src/server_runtime/run.rs.

package daemon

import (
	"context"
	"net"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Logs how long each web viewer startup step took, and the total so far.
type startupSteps struct {
	started time.Time
	last    time.Time
}

// Rust: `StartupSteps::new`.
func newStartupSteps() startupSteps {
	panic("unported: mj-daemon/src/server_runtime/run.rs StartupSteps::new")
}

func (s *startupSteps) finished(step string) {
	panic("unported: mj-daemon/src/server_runtime/run.rs StartupSteps::finished")
}

func installCapturedRecords(controllerArg *controller.Controller, runtimeArg *client.RuntimeProjection) {
	panic("unported: mj-daemon/src/server_runtime/run.rs install_captured_records")
}

func startAPI(ctx context.Context, listener net.Listener, loopbackToken string, termination context.Context, workerCommandsTx sessionruntime.SessionManagerControl, daemonRuntime *RuntimeState, services services) (server.ServerOptions, *core.JoinHandle[sessionruntime.Result[struct{}]], error) {
	panic("unported: mj-daemon/src/server_runtime/run.rs start_api")
}

func servePhone(ctx context.Context, args ServerArgs, options server.ServerOptions, daemonRuntime *RuntimeState) error {
	panic("unported: mj-daemon/src/server_runtime/run.rs serve_phone")
}

// The viewer's HTTP server, running on a task of its own.
//
// The listener must not share a task with the control loop above: whatever
// the loop is doing during one of its turns, a server polled by the same
// `select!` cannot accept a connection until that turn ends. A cheap read
// such as `GET /api/v1/sessions` then waits for unrelated work — the stall
// reported in issue 1061, where a list request timed out at ten seconds
// while a session was provisioning and answered instantly on the next try.
// On its own task the listener is scheduled independently, so a slow turn in
// the control loop can only make an answer stale, never late.
type viewerServer struct {
	value *core.JoinHandle[sessionruntime.Result[struct{}]]
}

// Rust: `ViewerServer::spawn`.
func viewerServerSpawn(serverArg func(ctx context.Context) error) viewerServer {
	panic("unported: mj-daemon/src/server_runtime/run.rs ViewerServer::spawn")
}

// Resolves when the server stops on its own, with whatever it stopped
// for. A panicked server is a failure rather than a silent exit.
func (v *viewerServer) stopped(ctx context.Context) error {
	panic("unported: mj-daemon/src/server_runtime/run.rs ViewerServer::stopped")
}

// Rust: `Drop::drop`.
func (v *viewerServer) Drop() {
	panic("unported: mj-daemon/src/server_runtime/run.rs ViewerServer::drop")
}
