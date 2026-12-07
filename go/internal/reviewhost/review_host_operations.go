// Port of mj-review-host/src/review_host/operations.rs.

// Push-review operations that change refs: an override, a baseline move and a
// review-off acceptance.
//
// Each runs as a task, because it waits on the worker. The task does the
// worker's part and nothing else. Every decision about review state belongs to
// the host's task, so the operation asks for it: which verdict an override
// answers, which roots it holds while it changes refs, and what the stored row
// becomes. The host answers one request at a time, in the order of its other
// events, and releases the operation's roots when it ends on any path.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// OperationLink is how an operation's task reaches the host.
type OperationLink struct {
	ID     uint64
	Events *core.Unbounded[HostEvent]
}

func hostStopped() StartRefusal {
	return StartRefusal("the review host stopped")
}

// Ask sends the host a request and waits for its answer. The error is a
// StartRefusal.
func (l OperationLink) Ask(ctx context.Context, request OperationRequest) (OperationAnswer, error) {
	panic("unported: mj-review-host/src/review_host/operations.rs OperationLink::ask")
}

// AskSaved asks for a change and waits until the host's save of it is
// durable. The error is a StartRefusal.
func (l OperationLink) AskSaved(ctx context.Context, request OperationRequest) error {
	panic("unported: mj-review-host/src/review_host/operations.rs OperationLink::ask_saved")
}

// SessionProtocol is the relay protocol of the session's worker, as its
// latest view reports it. The error is a StartRefusal.
func SessionProtocol(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string) (uint32, error) {
	panic("unported: mj-review-host/src/review_host/operations.rs session_protocol")
}

// ResolveRoots is the repository roots paths select, or the working
// directory's when it names none, from a worker that can resolve them without
// a capture. The error is a StartRefusal.
func ResolveRoots(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, paths []string) ([]string, error) {
	panic("unported: mj-review-host/src/review_host/operations.rs resolve_roots")
}

// PushOperationRefusal is why a push-review state change cannot start now,
// with how to proceed; nil when it can. Whether a review owns the roots it
// would change is decided later, with the roots known.
func (s *HostState) PushOperationRefusal(sessionID string) *string {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::push_operation_refusal")
}

// SpawnOperation runs one push-review operation in a task. The task holds the
// session's background work off its worker until it ends. run is Rust's
// closure that builds the operation's future; it runs inside the task, under
// the context the operation's abort cancels. Its error is a StartRefusal.
func (s *HostState) SpawnOperation(sessionID string, reply PushReply, name string, run func(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, owner string) (any, error)) {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::spawn_operation")
}

// OperationRequest decides what an operation's task asked for.
func (s *HostState) OperationRequest(operation uint64, request OperationRequest, reply *sessionruntime.OneshotSender[Result[OperationAnswer]]) {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::operation_request")
}

func (s *HostState) decide(operation uint64, sessionID string, name string, request OperationRequest) (OperationAnswer, error) {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::decide")
}

func (s *HostState) saved(operation string, sessionID string) (OperationAnswer, error) {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::saved")
}

// OperationFinished: an operation ended on some path. It releases its roots,
// and counts a base move if it held any, because a failed override or
// baseline move can already have written a ref.
func (s *HostState) OperationFinished(operation uint64) {
	panic("unported: mj-review-host/src/review_host/operations.rs HostState::operation_finished")
}
