// Port of mj-review-host/src/review_host/begin.rs.

package reviewhost

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// ConfirmReviewOpen answers a `RequestReview` caller once this session's
// worker journals that a review is open.
//
// Every publication goes through this host, so this is where an in-flight
// close is ordered before the new open: the caller waits for the close to
// finish and for `SetReviewOpen { open: true }` to commit.
func (s *HostState) ConfirmReviewOpen(sessionID string, reply *async.OneshotSender[struct{}]) {
	desired := s.DesiredReviewOpen(sessionID)
	sync, held := s.ReviewOpen[sessionID]
	if !held {
		// The host holds no view (and so no protocol) for this session yet;
		// there is no publication to serialize against.
		reply.Send(struct{}{})
		return
	}
	if !desired ||
		(sync.Protocol != nil && *sync.Protocol < core.RelayColocatedP2PProtocol) ||
		(sync.WorkerOpen != nil && *sync.WorkerOpen && sync.InFlight == nil) {
		// A temporarily disconnected worker reports no protocol at all; that
		// is not a reason to release the caller, so only a known older
		// protocol answers immediately.
		reply.Send(struct{}{})
		return
	}
	// A close (or another publication) is in flight, or the worker does not
	// hold an open review yet. Retry a previously failed publication now;
	// `handle` reconciles after this event and sends `true` as soon as nothing
	// is in flight.
	sync.FailedDesired = nil
	sync.ConfirmOpenWaiters = append(sync.ConfirmOpenWaiters, reply)
}

// DesiredReviewOpen is whether this session's worker should consider a review
// open.
//
// This is the host's own HasOpenWork view plus startup: until the
// interrupted-review sweep ends, a worker must not settle a handback locally,
// because a review may exist that has not been restored yet.
func (s *HostState) DesiredReviewOpen(sessionID string) bool {
	return !s.StartupReady || s.StartupFailure != nil || s.HasOpenWork(sessionID)
}

// SyncAllReviewOpen publishes the desired value for every session whose
// worker reports a different one. Cheap when nothing differs.
func (s *HostState) SyncAllReviewOpen() {
	for _, sessionID := range slices.Sorted(maps.Keys(s.ReviewOpen)) {
		s.SyncReviewOpen(sessionID)
	}
}

// SyncReviewOpen publishes `review_open` to one protocol-101 worker when the
// worker's last view disagrees with what the host wants.
//
// A submission that never arrives is retried by the next view that still
// disagrees; nothing here blocks the host's task, and a disconnected worker is
// never an error.
func (s *HostState) SyncReviewOpen(sessionID string) {
	desired := s.DesiredReviewOpen(sessionID)
	sync, held := s.ReviewOpen[sessionID]
	if !held {
		return
	}
	if !desired {
		// Closing or cancelling the review unblocks a caller that was waiting
		// on a worker which may be disconnected.
		ResolveConfirmOpenWaiters(sync)
	}
	if sync.Protocol == nil || *sync.Protocol < core.RelayColocatedP2PProtocol {
		return
	}
	if (sync.WorkerOpen != nil && *sync.WorkerOpen == desired) ||
		sync.InFlight != nil ||
		(sync.FailedDesired != nil && *sync.FailedDesired == desired) {
		return
	}
	sync.InFlight = &desired
	control := s.Control
	events := s.Events
	ctx := s.taskContext()
	spawnTask("publish review open", func() {
		result := publishReviewOpen(ctx, control, sessionID, desired)
		_ = events.Send(HostEventReviewOpenPublished{SessionID: sessionID, Desired: desired, Result: result})
	})
}

// publishReviewOpen submits and confirms one `SetReviewOpen` on the session's
// own relay connection.
func publishReviewOpen(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, open bool) error {
	handle, err := control.FindSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if handle == nil {
		return errors.New("the session has no live worker")
	}
	commandID, err := core.NewCommandID("review-open")
	if err != nil {
		return err
	}
	_, err = handle.Submit(ctx, commandID, core.RelayCommandSetReviewOpen{Open: open})
	return err
}

// Observe records one session's view for reviewer-child questions and
// recovery.
func (s *HostState) Observe(sessionID string, snapshot *core.MaterializedSession, protocol *uint32, reviewTools *bool) {
	if snapshot != nil && s.HasSlot(sessionID) {
		switch snapshot.Execution.(type) {
		case core.MaterializedExecutionStateClosing, core.MaterializedExecutionStateClosed:
			if err := s.Resolve(sessionID, core.ResolutionCancelled); err != nil {
				slog.Debug("review was already committing when the session closed", "session_id", sessionID, "error", err)
			}
		default:
		}
	}
	s.Sessions[sessionID] = &SessionWatch{Materialized: snapshot, Protocol: protocol, ReviewTools: reviewTools}
	parents := map[string]struct{}{}
	for key, slot := range s.Reviews {
		if registeredChild(&slot.Open, sessionID) {
			parents[key.SessionID] = struct{}{}
		}
	}
	for _, parent := range slices.Sorted(maps.Keys(parents)) {
		s.Publish(parent)
	}
}

func (s *HostState) BeginPush(sessionID string, scope ReviewScope, defaultBase bool, reply *async.OneshotSender[async.Result[any]]) {
	if sessionruntime.MoveOwnsSession(sessionID) {
		reply.Send(async.Result[any]{Err: StartRefusal("session is moving")})
		return
	}
	config := s.Config(sessionID)
	if _, person := scope.(ReviewScopeWorkspace); !person && !config.IsPush() {
		// Review before push is off for this session: an agent's request is
		// accepted without choosing reviewers, and the pushed trees are
		// recorded so a gate installed while review was on lets the push
		// through. A person who asks for a review gets one from the configured
		// reviewers, or is refused below when there are none (#2454).
		s.SpawnOperation(sessionID, reply, "review-off",
			func(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, owner string) (any, error) {
				return runReviewOff(ctx, control, link, owner, scope)
			})
		return
	}
	// Whether this review may open next to the session's others is decided
	// when it is ready to open, from the roots its capture returned.
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	request := s.NextEpoch
	cancel := async.NewCancellationToken()
	s.Preparations[request] = &Preparation{
		SessionID:      sessionID,
		Scope:          scope,
		DefaultBase:    defaultBase,
		Cancel:         cancel,
		BaseGeneration: s.BaseGeneration(sessionID),
		Reply:          reply,
	}
	s.Publish(sessionID)
	s.SpawnPreparation(request, sessionID, scope, defaultBase, cancel, config)
}

// SpawnPreparation prepares the review that request asked for: captures its
// change and chooses its reviewers, then tells the host, which decides whether
// it may open. The chain heads are read here, on the host's task, so a later
// retry captures the heads as they are when it starts.
func (s *HostState) SpawnPreparation(request uint64, sessionID string, scope ReviewScope, defaultBase bool, cancel *async.CancellationToken, config core.ReviewConfig) {
	control := s.Control
	environment := s.Environment
	events := s.Events
	hostCtx := s.taskContext()
	chainHeads := s.chainHeads(sessionID)
	spawnTask("review preparation", func() {
		// No deadline covers preparation as a whole: most of it is waiting on
		// the session actor, the worker or other work holding the session, and
		// each step that does work carries its own bound (#1503). A
		// cancellation stops whichever step is running.
		started := time.Now()
		stages := &PreparationStages{}
		ctx, stop := context.WithCancel(cancel.Context())
		defer stop()
		stopOnHostEnd := context.AfterFunc(hostCtx, stop)
		defer stopOnHostEnd()
		prepared, err := Prepare(ctx, control, environment, sessionID, config, stages, scope, defaultBase, chainHeads)
		result := async.Result[Prepared]{Value: prepared, Err: err}
		if err != nil && cancel.IsCancelled() {
			result = async.Result[Prepared]{Err: StartRefusal(stages.Cancelled())}
		}
		outcome := "prepared"
		if result.Err != nil {
			outcome = result.Err.Error()
		}
		slog.Info("review preparation finished", "session_id", sessionID, "elapsed_ms", time.Since(started).Milliseconds(), "outcome", outcome)
		if err := sendHostEvent(events, HostEventPrepared{Request: request, Prepared: result}); err != nil {
			slog.Info("the review host stopped before it received the prepared review", "session_id", sessionID)
		}
	})
}

// AcceptedReview is what the caller of an accepted review is told: the
// repositories it covers (a JSON object in jsonvalue's representation).
func AcceptedReview(captured []core.RepoDelta) any {
	repositories := make([]any, len(captured))
	for index, delta := range captured {
		repositories[index] = jsonvalue.Object{
			{Key: "repository", Value: delta.Root},
			{Key: "base_commit", Value: optionalString(delta.BaseCommit)},
			{Key: "base_kind", Value: optionalString(delta.BaseKind)},
			{Key: "head_commit", Value: optionalString(delta.HeadCommit)},
			{Key: "changed_file_count", Value: uint64(len(delta.Files))},
		}
	}
	return jsonvalue.Object{
		{Key: "accepted", Value: true},
		{Key: "repositories", Value: repositories},
	}
}

// optionalString is an Option<String> as a JSON value: null or the text.
func optionalString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// runReviewOff accepts an agent's review request while review is off for its
// session.
// It performs no review; it only records the current trees as allowed to
// push, after the host agrees that no open review owns them.
func runReviewOff(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, sessionID string, scope ReviewScope) (any, error) {
	protocol, err := SessionProtocol(ctx, control, sessionID)
	if err != nil {
		return nil, err
	}
	repositories, err := CaptureScope(scope, protocol)
	if err != nil {
		return nil, err
	}
	outcome, err := PushAction(ctx, control, sessionID, client.ReviewerActionCaptureDelta{Repositories: repositories, DefaultBase: false})
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	delta, ok := outcome.(client.ReviewerOutcomeDelta)
	if !ok {
		return nil, StartRefusal("the worker did not return a capture")
	}
	trees := map[string][2]string{}
	for _, repository := range delta.Repositories {
		if repository.HeadCommit != nil {
			trees[repository.Root] = [2]string{repository.CurrentTree, *repository.HeadCommit}
		}
	}
	if len(trees) > 0 {
		if _, err := link.Ask(ctx, OperationRequestReserveCaptured{Protocol: protocol, Roots: sortedRoots(trees)}); err != nil {
			return nil, err
		}
		// A worker that predates overridden records can only write the
		// reviewed ref; with review off that moves no base anyone reads.
		var action client.ReviewerAction = client.ReviewerActionRecordOverridden{Trees: trees, Stacked: nil}
		if protocol < core.RelayReviewBaseProtocol {
			action = client.ReviewerActionRecordReviewed{Trees: trees, Stacked: nil}
		}
		if _, err := PushAction(ctx, control, sessionID, action); err != nil {
			return nil, StartRefusal(err.Error())
		}
	}
	return jsonvalue.Object{
		{Key: "accepted", Value: true},
		{Key: "review", Value: "off"},
		{Key: "message", Value: "Review is off for this session: no reviewers ran. You may push."},
	}, nil
}

// ResolveConfirmOpenWaiters resolves every `RequestReview` caller waiting for
// this session's open.
func ResolveConfirmOpenWaiters(sync *ReviewOpenSync) {
	waiters := sync.ConfirmOpenWaiters
	sync.ConfirmOpenWaiters = nil
	for _, waiter := range waiters {
		waiter.Send(struct{}{})
	}
}
