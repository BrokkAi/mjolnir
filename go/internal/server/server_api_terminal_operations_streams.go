// Port of mj-server/src/server/api/terminal_operations/streams.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TerminalBytes is one chunk of a terminal stream (axum's `Bytes`).
type TerminalBytes = []byte

// TerminalChunk is one item of a TerminalStream: the bytes, or the read error
// that ends the stream (Rust's `io::Result<Bytes>`).
type TerminalChunk struct {
	Bytes TerminalBytes
	Err   error
}

// TerminalStream is Rust's `BoxStream<'static, io::Result<Bytes>>`: Next waits
// for the next chunk and reports false when the stream has ended or ctx did.
// Close is Rust dropping the stream: it cancels the work behind it.
type TerminalStream interface {
	Next(ctx context.Context) (TerminalChunk, bool)
	Close()
}

// streamsRoutes is the streams route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/runtime/changes => POST runtime_changes
//	/recovery/adopt => POST adopt_recovery
//	/login-terminal => POST open_login_terminal
//	/login-terminal/{terminal_id}/input => POST send_login_input
func streamsRoutes() *Router {
	return NewRouter().
		Route(http.MethodPost, "/runtime/changes", runtimeChanges).
		Route(http.MethodPost, "/recovery/adopt", adoptRecovery).
		Route(http.MethodPost, "/login-terminal", openLoginTerminal).
		Route(http.MethodPost, "/login-terminal/{terminal_id}/input", sendLoginInput)
}

// TerminalStreams are the operations that stream: runtime changes, recovery
// adoption and the login terminal.
type TerminalStreams interface {
	TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (client.RuntimeFrame, error)
	TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, shutdown context.Context, upgradeGate *core.Gate) TerminalStream
	// TerminalOpenLogin answers the terminal id and its output stream.
	TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error)
	TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error
}

// runtimeChanges: Json<client.RuntimeChangesRequest>.
func runtimeChanges(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/streams.rs runtime_changes")
}

// adoptRecovery: Json<client.RecoveryAdoptionRequest>; the response streams
// NDJSON.
func adoptRecovery(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/streams.rs adopt_recovery")
}

// openLoginTerminal: Json<client.LoginTerminalRequest>; the response carries
// the terminal id in the `LOGIN_TERMINAL_ID_HEADER` header and streams NDJSON.
func openLoginTerminal(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/streams.rs open_login_terminal")
}

// sendLoginInput: Path<String>, Json<client.TerminalInput>.
func sendLoginInput(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/streams.rs send_login_input")
}

// ndjsonResponse is a streaming response over a terminal stream.
func ndjsonResponse(stream TerminalStream) *Response {
	panic("unported: mj-server/src/server/api/terminal_operations/streams.rs ndjson")
}
