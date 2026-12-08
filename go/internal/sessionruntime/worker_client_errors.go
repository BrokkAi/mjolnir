// Port of mj-session-runtime/src/worker_client/errors.rs.

package sessionruntime

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RelayEventPage is one bounded page in a catch-up whose upper frontier was
// fixed before any page was applied. The relay may return newer events on
// later `Attach` calls; those are deliberately left for the next catch-up.
type RelayEventPage struct {
	Events         []core.RelayEvent
	ThroughOrdinal uint64
	ThroughDigest  string
}

// RelayCatchUp is the first page of a catch-up and the fixed frontier it
// runs to.
type RelayCatchUp struct {
	State     core.SharedSnapshot[core.RelayOperationalState]
	Frontier  core.RelayCursor
	FirstPage RelayEventPage
}

// RelayRejected is the relay's own protocol error returned for a request.
type RelayRejected struct {
	Err core.RelayProtocolError
}

func (e *RelayRejected) Error() string {
	return fmt.Sprintf("relay rejected request (%s): %s", relayErrorCodeDebug(e.Err.Code), e.Err.Message)
}

// relayErrorCodeDebug is `{:?}` of a RelayErrorCode: the variant's name.
func relayErrorCodeDebug(code core.RelayErrorCode) string {
	switch code {
	case core.RelayErrorCodeIncompatibleProtocol:
		return "IncompatibleProtocol"
	case core.RelayErrorCodeInvalidRequest:
		return "InvalidRequest"
	case core.RelayErrorCodeInvalidState:
		return "InvalidState"
	case core.RelayErrorCodeDesynchronized:
		return "Desynchronized"
	case core.RelayErrorCodeInternal:
		return "Internal"
	}
	return string(code)
}

func (e *RelayRejected) IsDesynchronized() bool {
	return e.Err.Code == core.RelayErrorCodeDesynchronized
}

// IsRetryable is whether the relay itself said the same request could
// succeed later. Validation rejections say no; transient internal failures
// say yes.
func (e *RelayRejected) IsRetryable() bool {
	return e.Err.Retryable
}

// LiveBaselineUnsupported is a capability refusal, contextualized differently
// for tracked and orphan workers.
type LiveBaselineUnsupported struct{}

func (LiveBaselineUnsupported) Error() string {
	return "this worker cannot provide a live recovery baseline; restart that worker on the current binary, then adopt"
}

// RelayTransportDead is a relay transport that can no longer carry requests:
// the proxy exited, one of its pipes failed, or the handshake never
// completed.
//
// Every site that can prove this attaches the marker, and recovery decisions
// such as worker auto-restart look for it (errors.As). Nothing reads the
// message text, so rewording a diagnostic can never silently disable
// recovery.
type RelayTransportDead struct {
	Message         string
	HandshakeFailed bool
}

func (e *RelayTransportDead) Error() string {
	return e.Message
}

func NewRelayTransportDead(message string) *RelayTransportDead {
	return &RelayTransportDead{Message: message}
}

// RelayTransportDeadFromIO marks an I/O failure on the relay's pipes. The
// marker reports exactly what the I/O error reported, so it adds a type
// without adding text.
func RelayTransportDeadFromIO(err error, kind ExchangeKind) *RelayTransportDead {
	return RelayTransportDeadDuringExchange(err.Error(), kind)
}

func RelayTransportDeadDuringExchange(message string, kind ExchangeKind) *RelayTransportDead {
	return &RelayTransportDead{Message: message, HandshakeFailed: kind == ExchangeKindHandshake}
}

// RelayTransportDeadMarks is whether this error, or any cause behind it, is a
// dead relay transport.
func RelayTransportDeadMarks(err error) bool {
	var dead *RelayTransportDead
	return errors.As(err, &dead)
}

// RelayTransportDeadMarksFailedHandshake is whether the worker was reachable
// enough to run its liveness probe but the proxy then disconnected or failed
// I/O during a fresh handshake. Timeouts are deliberately not marked: a live
// proxy can be waiting on a loaded container runtime or filesystem, which
// restarting only worsens.
func RelayTransportDeadMarksFailedHandshake(err error) bool {
	var dead *RelayTransportDead
	return errors.As(err, &dead) && dead.HandshakeFailed
}

// ExchangeKind is whether an exchange is the handshake that proves the
// transport carries traffic at all.
//
// A disconnected handshake proves the new transport never became usable. A
// timeout does not: the proxy launcher or worker can still be alive and slow,
// so timeout classification is handled separately in RelayClient.exchange.
type ExchangeKind int

const (
	ExchangeKindHandshake ExchangeKind = iota
	ExchangeKindCall
)

// ConnectFailure is why one relay proxy launch failed, and whether it may be
// tried again.
type ConnectFailure struct {
	Err error
	// Retry is why the launch may be tried again, when it may; nil otherwise.
	Retry ConnectRetry
}

func PlainConnectFailure(err error) ConnectFailure {
	return ConnectFailure{Err: err}
}

// Error is the wrapped error's text, so a ConnectFailure is an error.
func (f ConnectFailure) Error() string { return f.Err.Error() }

// Unwrap is the wrapped error.
func (f ConnectFailure) Unwrap() error { return f.Err }

// ConnectRetry is a failed relay proxy launch that said nothing about the
// worker's health, so the connect tries again. Either way the worker was never
// reached. A sealed interface over ConnectRetryRefused and
// ConnectRetrySocketMissing.
//
//sumtype:decl
type ConnectRetry interface{ isConnectRetry() }

// ConnectRetryRefused: the SSH server turned the proxy away, and this is what
// `ssh` printed. WalksOn is whether the refusal is a step of the command's
// walk to another master (see `SshSessionLease.NoteRefusal`).
type ConnectRetryRefused struct {
	Refusal core.SshRefusal
	Stderr  string
	WalksOn bool
}

// ConnectRetrySocketMissing: the worker has not bound its control socket yet.
// The daemon connects moments after starting a worker, which binds it within
// about a second (R9-2).
type ConnectRetrySocketMissing struct{}

func (ConnectRetryRefused) isConnectRetry()       {}
func (ConnectRetrySocketMissing) isConnectRetry() {}
