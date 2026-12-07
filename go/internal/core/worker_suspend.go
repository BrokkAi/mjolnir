// Port of mj-core/src/worker_suspend.rs.

// Target-owned process quiescence requests and receipts for an accepted
// suspend.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
)

const (
	WorkerSuspendAccepted   = "suspend-operation.json"
	WorkerSuspendCapability = "suspend-worker.json"
	WorkerSuspendRequest    = "suspend-request.json"
	WorkerSuspendReceipt    = "suspend-receipt.json"
	WorkerSuspendProgress   = "suspend-progress.json"
	WorkerSuspendRestart    = "suspend-restart.json"
)

// SuspendCapture is the checkout and process scope of an accepted
// checkpoint-only suspend.
type SuspendCapture struct {
	Operation     string   `json:"operation"`
	Checkout      string   `json:"checkout"`
	ChildSessions []string `json:"child_sessions"`
}

// MarshalJSON writes a nil ChildSessions as an empty list, as serde writes a
// Vec, and escapes strings as serde does (SerdeJSON), because launch.json
// carries the capture to Rust readers.
func (c SuspendCapture) MarshalJSON() ([]byte, error) {
	type plain SuspendCapture
	if c.ChildSessions == nil {
		c.ChildSessions = []string{}
	}
	return SerdeJSON(plain(c))
}

// UnmarshalJSON requires every field, as serde does, and refuses null for
// any of them.
func (c *SuspendCapture) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	if members == nil {
		return errors.New("invalid type: null, expected struct SuspendCapture")
	}
	for _, name := range []string{"operation", "checkout", "child_sessions"} {
		raw, ok := members[name]
		if !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
		if string(bytes.TrimSpace(raw)) == "null" {
			return fmt.Errorf("invalid type: null for field `%s`", name)
		}
	}
	var wire struct {
		Operation     string    `json:"operation"`
		Checkout      string    `json:"checkout"`
		ChildSessions []*string `json:"child_sessions"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	children := make([]string, 0, len(wire.ChildSessions))
	for _, child := range wire.ChildSessions {
		if child == nil {
			return errors.New("invalid type: null, expected a string")
		}
		children = append(children, *child)
	}
	*c = SuspendCapture{Operation: wire.Operation, Checkout: wire.Checkout, ChildSessions: children}
	return nil
}

// MatchesScope reports whether this capture is for checkout and the same set
// of child sessions.
func (c SuspendCapture) MatchesScope(checkout string, childSessions []string) bool {
	if !PathEqual(c.Checkout, checkout) {
		return false
	}
	left, right := map[string]struct{}{}, map[string]struct{}{}
	for _, child := range c.ChildSessions {
		left[child] = struct{}{}
	}
	for _, child := range childSessions {
		right[child] = struct{}{}
	}
	return maps.Equal(left, right)
}

// AcceptedSuspend is the durable acceptance of a suspend (Rust's untagged
// enum): a scoped one is a SuspendCapture, a legacy one is only the
// operation's name. Exactly one of Scoped and Legacy is meaningful: Scoped
// when it is not nil.
type AcceptedSuspend struct {
	Scoped *SuspendCapture
	Legacy string
}

// MarshalJSON writes a scoped acceptance as its capture and a legacy one as
// a string.
func (a AcceptedSuspend) MarshalJSON() ([]byte, error) {
	if a.Scoped != nil {
		return a.Scoped.MarshalJSON()
	}
	return SerdeJSON(a.Legacy)
}

// UnmarshalJSON reads whichever variant the value is, as serde's untagged
// enum tries them in order.
func (a *AcceptedSuspend) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return errors.New("data did not match any variant of untagged enum AcceptedSuspend")
	}
	var scoped SuspendCapture
	if err := json.Unmarshal(data, &scoped); err == nil {
		*a = AcceptedSuspend{Scoped: &scoped}
		return nil
	}
	var legacy string
	if err := json.Unmarshal(data, &legacy); err == nil {
		*a = AcceptedSuspend{Legacy: legacy}
		return nil
	}
	return errors.New("data did not match any variant of untagged enum AcceptedSuspend")
}

// Operation is the accepted operation's name.
func (a AcceptedSuspend) Operation() string {
	if a.Scoped != nil {
		return a.Scoped.Operation
	}
	return a.Legacy
}

// Scope is the capture scope of a scoped acceptance; nil for a legacy one.
func (a AcceptedSuspend) Scope() *SuspendCapture { return a.Scoped }

// ValidateCaptureAcceptance validates checkpoint-only capture before
// accessing its checkout or stopping writers.
func ValidateCaptureAcceptance(root string, capture *SuspendCapture) error {
	return ValidateAcceptedScope(root, capture.Operation, capture.Checkout, capture.ChildSessions, false)
}

// ValidateAcceptedScope validates the durable acceptance before stopping
// writers or acknowledging its receipt.
//
// It always requires `suspend-operation.json` to exist and match operation.
// Scoped acceptances must also match checkout and childSessions; when
// requireScoped is true, legacy string-only acceptances are also rejected.
func ValidateAcceptedScope(root, operation, checkout string, childSessions []string, requireScoped bool) error {
	accepted, ok, err := WorkerSuspendRead[AcceptedSuspend](root, WorkerSuspendAccepted)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("managed clone suspend has no accepted operation")
	}
	if accepted.Operation() != operation {
		return errors.New("suspend operation does not match acceptance")
	}
	if scope := accepted.Scope(); scope != nil {
		if !scope.MatchesScope(checkout, childSessions) {
			return errors.New("suspend scope does not match acceptance")
		}
	} else if requireScoped {
		return errors.New("scoped suspend acceptance is required for quiescence")
	}
	return nil
}

// WorkerIdentity names one worker process: its pid and its start time, so a
// reused pid is never taken for the worker.
type WorkerIdentity struct {
	Pid   uint32 `json:"pid"`
	Start uint64 `json:"start"`
}

// IsAlive reports whether the process is still this worker and has not
// exited. Linux and macOS only.
func (w WorkerIdentity) IsAlive() (bool, error) { return workerIdentityIsAlive(w) }

type SuspendRequest struct {
	Operation     string         `json:"operation"`
	Worker        WorkerIdentity `json:"worker"`
	Checkout      string         `json:"checkout"`
	ChildSessions []string       `json:"child_sessions"`
}

// MatchesCapture reports whether this request is for the operation and scope
// of capture.
func (r SuspendRequest) MatchesCapture(capture *SuspendCapture) bool {
	return r.Operation == capture.Operation && capture.MatchesScope(r.Checkout, r.ChildSessions)
}

// MarshalJSON writes a nil ChildSessions as an empty list, as serde writes a
// Vec, and escapes strings as serde does (SerdeJSON).
func (r SuspendRequest) MarshalJSON() ([]byte, error) {
	type plain SuspendRequest
	if r.ChildSessions == nil {
		r.ChildSessions = []string{}
	}
	return SerdeJSON(plain(r))
}

// UnmarshalJSON requires the fields serde requires; child_sessions defaults
// to empty.
func (r *SuspendRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		Operation     *string         `json:"operation"`
		Worker        *WorkerIdentity `json:"worker"`
		Checkout      *string         `json:"checkout"`
		ChildSessions []string        `json:"child_sessions"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	switch {
	case wire.Operation == nil:
		return errors.New("missing field `operation`")
	case wire.Worker == nil:
		return errors.New("missing field `worker`")
	case wire.Checkout == nil:
		return errors.New("missing field `checkout`")
	}
	*r = SuspendRequest{Operation: *wire.Operation, Worker: *wire.Worker, Checkout: *wire.Checkout, ChildSessions: wire.ChildSessions}
	if r.ChildSessions == nil {
		r.ChildSessions = []string{}
	}
	return nil
}

type SuspendReceipt struct {
	Operation string  `json:"operation"`
	Error     *string `json:"error"`
}

type SuspendProgress struct {
	Operation     string   `json:"operation"`
	RemainingPids []uint32 `json:"remaining_pids"`
}

// MarshalJSON writes a nil RemainingPids as an empty list, as serde writes a
// Vec, and escapes strings as serde does (SerdeJSON).
func (p SuspendProgress) MarshalJSON() ([]byte, error) {
	type plain SuspendProgress
	if p.RemainingPids == nil {
		p.RemainingPids = []uint32{}
	}
	return SerdeJSON(plain(p))
}

// WorkerSuspendRead reads root/name; false when it does not exist.
func WorkerSuspendRead[T any](root, name string) (T, bool, error) {
	var value T
	path := filepath.Join(root, name)
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return value, false, nil
	}
	if err != nil {
		return value, false, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(body, &value); err != nil {
		return value, false, fmt.Errorf("decode %s: %w", path, err)
	}
	return value, true, nil
}

// WorkerSuspendWrite atomically replaces root/name with value, written as
// serde_json::to_vec writes it (SerdeJSON): json.Marshal would escape <, >,
// &, U+2028 and U+2029, even in the output of a type's own MarshalJSON.
func WorkerSuspendWrite(root, name string, value any) error {
	body, err := SerdeJSON(value)
	if err != nil {
		return err
	}
	return AtomicWriteExisting(filepath.Join(root, name), body)
}
