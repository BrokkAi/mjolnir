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
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// OperationLink is how an operation's task reaches the host.
type OperationLink struct {
	ID     uint64
	Events *async.Unbounded[HostEvent]
}

func hostStopped() core.Refusal {
	return StartRefusal("the review host stopped")
}

// Ask sends the host a request and waits for its answer. The error is a
// core.Refusal.
func (l OperationLink) Ask(ctx context.Context, request OperationRequest) (OperationAnswer, error) {
	reply, answer := async.NewOneshot[async.Result[OperationAnswer]]()
	if err := sendHostEvent(l.Events, HostEventOperationRequest{Operation: l.ID, Request: request, Reply: reply}); err != nil {
		return nil, hostStopped()
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The operation was aborted; Rust drops the future that waited.
			return nil, ctx.Err()
		}
		return nil, hostStopped()
	}
	return result.Value, result.Err
}

// AskSaved asks for a change and waits until the host's save of it is
// durable. The error is a core.Refusal.
func (l OperationLink) AskSaved(ctx context.Context, request OperationRequest) error {
	answer, err := l.Ask(ctx, request)
	if err != nil {
		return err
	}
	saved, isSaved := answer.(OperationAnswerSaved)
	if !isSaved {
		return nil
	}
	result, err := saved.Saved.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return StartRefusal("review persistence stopped before the change was recorded")
	}
	if result != nil {
		return StartRefusal(result.Error())
	}
	return nil
}

// SessionProtocol is the relay protocol of the session's worker, as its
// latest view reports it. The error is a core.Refusal.
func SessionProtocol(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string) (uint32, error) {
	handle, err := control.Session(ctx, sessionID)
	if err != nil {
		return 0, StartRefusal(fmt.Sprintf("%s; resume the session before requesting review", err))
	}
	snapshot := handle.CurrentView().Snapshot
	if snapshot == nil {
		return 0, nil
	}
	if protocol := snapshot.Operational.Get().RelayProtocolVersion; protocol != nil {
		return *protocol, nil
	}
	return 0, nil
}

// ResolveRoots is the repository roots paths select, or the working
// directory's when it names none, from a worker that can resolve them without
// a capture. The error is a core.Refusal.
func ResolveRoots(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, paths []string) ([]string, error) {
	outcome, err := PushAction(ctx, control, sessionID, client.ReviewerActionResolveRepositories{Paths: paths})
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	repositories, ok := outcome.(client.ReviewerOutcomeRepositories)
	if !ok {
		return nil, StartRefusal("the worker did not resolve the repositories")
	}
	return repositories.Roots, nil
}

// reviewToolsUsable reports whether the session's agent can use
// `override_review` and `set_baseline`, and get a review from
// `request_review`: review before push is on now, and the running harness was
// given the tools when it launched. The two differ when the setting changed
// after the launch, and for a child in its parent's workspace. A worker that
// does not report its tools counts as having them.
func (s *HostState) reviewToolsUsable(sessionID string) bool {
	if !s.Config(sessionID).IsPush() {
		return false
	}
	watch := s.Sessions[sessionID]
	return watch == nil || watch.ReviewTools == nil || *watch.ReviewTools
}

// PushOperationRefusal is why a push-review state change cannot start now,
// with how to proceed; nil when it can. Whether a review owns the roots it
// would change is decided later, with the roots known.
func (s *HostState) PushOperationRefusal(sessionID string) *string {
	var refusal string
	switch {
	case !s.reviewToolsUsable(sessionID):
		refusal = "review before push is off for this session, or was off when it started; this tool only works for push review"
	case sessionruntime.MoveOwnsSession(sessionID):
		refusal = "session is moving; try again after the move finishes"
	default:
		return nil
	}
	return &refusal
}

// SpawnOperation runs one push-review operation in a task. The task holds the
// session's background work off its worker until it ends. run is Rust's
// closure that builds the operation's future; it runs inside the task, under
// the context the operation's abort cancels. Its error is a core.Refusal.
func (s *HostState) SpawnOperation(sessionID string, reply *async.OneshotSender[async.Result[any]], name string, run func(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, owner string) (any, error)) {
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	link := OperationLink{ID: s.NextEpoch, Events: s.Events}
	id := link.ID
	events := s.Events
	owner := sessionID
	control := s.Control
	environment := s.Environment
	completed, result := async.NewOneshot[async.Result[any]]()
	ctx, abort := context.WithCancel(s.taskContext())
	task := core.Spawn(func() struct{} {
		held := func() (value any, err error) {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("push review operation task panicked", "session_id", owner, "operation", name, "panic", p.Error(), "stack", p.Stack)
					value, err = nil, StartRefusal(fmt.Sprintf("push review %s task panicked", name))
				}
			}()
			// Each of these operations sends reviewer work to the worker. A
			// recovery copy already running is waited for, and the next one
			// stays out until the operation ends.
			deadline := time.Now().Add(BackgroundWorkWait)
			background, err := HoldBackgroundWork(ctx, environment, owner, deadline)
			if err != nil {
				return nil, err
			}
			if background != nil {
				defer background.Release()
			}
			return run(ctx, control, link, owner)
		}
		value, err := held()
		if ctx.Err() != nil {
			// An aborted task sends nothing, as an aborted Rust future does.
			return struct{}{}
		}
		completed.Send(async.Result[any]{Value: value, Err: err})
		_ = events.Send(HostEventOperationFinished{Operation: id})
		return struct{}{}
	})
	s.Operations[id] = &Operation{
		SessionID: sessionID,
		Name:      name,
		Task:      task,
		Abort:     abort,
		Result:    result,
		Reply:     reply,
	}
	s.Publish(sessionID)
}

// OperationRequest decides what an operation's task asked for.
func (s *HostState) OperationRequest(operation uint64, request OperationRequest, reply *async.OneshotSender[async.Result[OperationAnswer]]) {
	held, found := s.Operations[operation]
	if !found {
		reply.Send(async.Result[OperationAnswer]{Err: StartRefusal("the operation already ended")})
		return
	}
	answer, err := s.decide(operation, held.SessionID, held.Name, request)
	reply.Send(async.Result[OperationAnswer]{Value: answer, Err: err})
}

func (s *HostState) decide(operation uint64, sessionID string, name string, request OperationRequest) (OperationAnswer, error) {
	switch request := request.(type) {
	case OperationRequestReserveOverride:
		record, err := s.SelectFindings(sessionID, request.Protocol, request.Roots)
		if err != nil {
			return nil, err
		}
		roots := sortedRoots(record.Trees)
		if refusal := s.CheckinRefusal(sessionID, roots); refusal != nil {
			return nil, refusal
		}
		reviewID := record.ReviewID
		if err := s.Reserve(operation, sessionID, name, request.Protocol, roots, &reviewID); err != nil {
			return nil, err
		}
		return OperationAnswerReserved{Findings: &record}, nil
	case OperationRequestReserveBase:
		var roots []string
		if request.Root != nil {
			roots = []string{*request.Root}
		}
		// The move resets the round count, so it would end a pause nobody
		// answered. A worker that cannot name the repository may be moving
		// any of them, so every paused one holds it back.
		paused := roots
		if owner, held := s.ReviewState[sessionID]; held && request.Root == nil {
			paused = sortedRoots(owner.Part.ReviewChains)
		}
		if refusal := s.CheckinRefusal(sessionID, paused); refusal != nil {
			return nil, refusal
		}
		if err := s.Reserve(operation, sessionID, name, request.Protocol, roots, nil); err != nil {
			return nil, err
		}
		return OperationAnswerReserved{}, nil
	case OperationRequestReserveCaptured:
		if err := s.Reserve(operation, sessionID, name, request.Protocol, request.Roots, nil); err != nil {
			return nil, err
		}
		return OperationAnswerReserved{}, nil
	case OperationRequestDeclineFindings:
		var selected *core.PushFindingsRecord
		if owner, held := s.ReviewState[sessionID]; held {
			for _, reservation := range owner.Reservations {
				if reservation.Operation != operation || reservation.Findings == nil {
					continue
				}
				for _, record := range owner.Part.PushFindings {
					if record.ReviewID == *reservation.Findings {
						cloned := clonePushFindingsRecord(record)
						selected = &cloned
						break
					}
				}
				break
			}
		}
		if selected == nil {
			return nil, StartRefusal("the findings verdict is gone; call request_review again")
		}
		if owner, held := s.ReviewState[sessionID]; held {
			owner.Part.DeclineFindings(request.Overrides, sortedRoots(selected.Trees))
			owner.Part.RecordChainHeads(request.HeadCommits, nil)
		}
		return s.saved("push review override state", sessionID, nil)
	case OperationRequestFinishOverride:
		var update *core.ReviewRunOverrideUpdate
		if owner, held := s.ReviewState[sessionID]; held {
			for index := range owner.Reservations {
				reservation := &owner.Reservations[index]
				if reservation.Operation != operation {
					continue
				}
				if reservation.Findings != nil {
					id := *reservation.Findings
					position := slices.IndexFunc(owner.Part.PushFindings, func(record core.PushFindingsRecord) bool {
						return record.ReviewID == id
					})
					if position >= 0 {
						retired := owner.Part.PushFindings[position]
						owner.Part.PushFindings = slices.Delete(owner.Part.PushFindings, position, position+1)
						reservation.Retired = &retired
						update = &core.ReviewRunOverrideUpdate{ReviewID: retired.ReviewID, Roots: sortedRoots(retired.Trees), OverrideCount: request.OverrideCount}
					}
				}
				break
			}
		}
		return s.saved("push review override state", sessionID, update)
	case OperationRequestFinishBase:
		if !request.Changed {
			return OperationAnswerDone{}, nil
		}
		// Only this repository starts a new range; other declined ranges
		// remain.
		if owner, held := s.ReviewState[sessionID]; held {
			owner.Part.ResetReviewRounds(request.Root)
		}
		return s.saved("push review baseline state", sessionID, nil)
	}
	panic(fmt.Sprintf("unknown operation request %T", request))
}

func (s *HostState) saved(operation string, sessionID string, update *core.ReviewRunOverrideUpdate) (OperationAnswer, error) {
	saved, err := s.PersistAcknowledged(operation, sessionID, update)
	if err != nil {
		return nil, StartRefusal(fmt.Sprintf("review persistence stopped before the change was recorded: %s", err))
	}
	return OperationAnswerSaved{Saved: saved}, nil
}

// OperationFinished: an operation ended on some path. It releases its roots,
// and counts a base move if it held any, because a failed override or
// baseline move can already have written a ref.
func (s *HostState) OperationFinished(operation uint64) {
	finished, found := s.Operations[operation]
	if !found {
		return
	}
	delete(s.Operations, operation)
	// The task sent its result and is done; this only frees its context.
	finished.Abort()
	response, pending, err := finished.Result.TryRecv()
	if pending || err != nil {
		response = async.Result[any]{Err: StartRefusal("push review operation task stopped")}
	}
	if held := s.Release(operation, finished.SessionID); held != nil {
		if owner, loaded := s.ReviewState[finished.SessionID]; loaded && response.Err != nil && held.Retired != nil {
			// The verdict's retirement did not become durable, so it is not
			// done: a retry must still find the verdict.
			owner.Part.PushFindings = append(owner.Part.PushFindings, *held.Retired)
		}
		s.MovedBase(finished.SessionID)
	}
	finished.Reply.Send(response)
	s.Publish(finished.SessionID)
}
