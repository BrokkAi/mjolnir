// Port of mj-daemon/src/daemon/terminal_streams.rs.

package daemon

import (
	"context"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Rust: `TerminalStreams::terminal_runtime_changes`.
func (r *RuntimeState) TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (client.RuntimeFrame, error) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::terminal_runtime_changes")
}

// Rust: `TerminalStreams::terminal_adopt_recovery`.
func (r *RuntimeState) TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, shutdown context.Context, upgradeGate *core.Gate) server.TerminalStream {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::terminal_adopt_recovery")
}

// Rust: `TerminalStreams::terminal_open_login`.
func (r *RuntimeState) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, server.TerminalStream, error) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::terminal_open_login")
}

// Rust: `TerminalStreams::terminal_send_login_input`.
func (r *RuntimeState) TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::terminal_send_login_input")
}

type loginInput struct {
	input        sessionruntime.MpscSender[client.TerminalInput]
	cancellation context.Context
}

type loginRegistration struct {
	state        *RuntimeState
	id           string
	cancellation context.Context
}

func (l *loginRegistration) remove() {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs LoginRegistration::remove")
}

func (r *RuntimeState) openLoginStream(command *core.CommandSpec, cols uint16, rows uint16, shutdown context.Context) (string, server.TerminalStream, error) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::open_login_stream")
}

func (r *RuntimeState) streamAdoption(ctx context.Context, request client.RecoveryAdoptionRequest, output sessionruntime.MpscSender[sessionruntime.Result[server.TerminalBytes]], cancellation *adoptionCancellation) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs RuntimeState::stream_adoption")
}

type loginStreamGuard struct {
	value *loginRegistration
}

// Rust: `Drop::drop`.
func (l *loginStreamGuard) Drop() {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs LoginStreamGuard::drop")
}

type adoptionCancellation struct {
	token     context.Context
	processes *atomic.Bool
}

func (a *adoptionCancellation) cancel() {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs AdoptionCancellation::cancel")
}

func (a *adoptionCancellation) cancelWhenStopping(ctx context.Context, upgradeGate *core.Gate) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs AdoptionCancellation::cancel_when_stopping")
}

type adoptionStreamGuard struct {
	value adoptionCancellation
}

// Rust: `Drop::drop`.
func (a *adoptionStreamGuard) Drop() {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs AdoptionStreamGuard::drop")
}

func sendAdoptionResult[T any](ctx context.Context, output sessionruntime.MpscSender[sessionruntime.Result[server.TerminalBytes]], cancellation context.Context, event client.AdoptionEvent, admission T, acknowledged *sessionruntime.OneshotSender[struct{}]) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs send_adoption_result")
}

type acknowledge struct {
	value *sessionruntime.OneshotSender[struct{}]
}

// Rust: `Drop::drop`.
func (a *acknowledge) Drop() {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs Acknowledge::drop")
}

func ndjsonLine(event any, acknowledged *sessionruntime.OneshotSender[struct{}]) (server.TerminalBytes, error) {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs ndjson_line")
}

// Nested in `ndjson_line` in Rust.
type ndjsonLineLine struct {
	bytes        []byte
	acknowledged acknowledge
}

// Rust: `impl AsRef<[u8]> for Line`, nested in `ndjson_line`.
func (l *ndjsonLineLine) AsRef() []byte {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs ndjson_line::Line::as_ref")
}

func spawnAdoptionOperation[T any](operation func(ctx context.Context) (T, error)) *core.JoinHandle[sessionruntime.Result[T]] {
	panic("unported: mj-daemon/src/daemon/terminal_streams.rs spawn_adoption_operation")
}
