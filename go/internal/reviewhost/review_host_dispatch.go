// Port of mj-review-host/src/review_host/dispatch.rs.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Handle processes one event and reports true once shutdown has drained
// persistence and the host loop may stop.
func (s *HostState) Handle(ctx context.Context, event HostEvent) bool {
	if s.deferDuringRootCheckin(event) {
		return false
	}
	var waiting []HostEvent
	if saved, ok := event.(HostEventStateSaved); ok {
		if open, ok := saved.Completion.(PersistenceCompletionOpen); ok {
			if pending := s.PendingOpen[ReviewKey{SessionID: saved.SessionID, ReviewID: open.ReviewID}]; pending != nil {
				waiting, pending.WaitingCheckins = pending.WaitingCheckins, nil
			}
		}
	}
	if s.deferDuringLandingOpen(event) {
		return false
	}
	if closed, isClose := event.(HostEventChildClosed); isClose {
		// Rust's host loop reads the close tasks beside its events and hands
		// each to `child_closed` directly, outside `handle`.
		s.ChildClosed(closed.ID, closed.Result, closed.Stopped)
		return false
	}
	stopped := s.dispatch(ctx, event)
	// Every handling path can open, close, prepare or cancel a review.
	// Reconciling here catches all of them, including recovery settling.
	s.SyncAllReviewOpen()
	if e, ok := event.(HostEventStep); ok {
		if _, delivered := e.Step.(ReviewStepPushDelivered); delivered {
			if pending, ok := s.PendingDeliveries[e.SessionID]; ok && pending.Epoch == e.Epoch {
				delete(s.PendingDeliveries, e.SessionID)
				for i, next := range pending.Events {
					if s.Handle(ctx, next) {
						for _, rest := range pending.Events[i+1:] {
							refuseShuttingDown(rest)
						}
						return true
					}
				}
			}
		}
	}

	for i, next := range waiting {
		if s.Handle(ctx, next) {
			for _, rest := range waiting[i+1:] {
				refuseShuttingDown(rest)
			}
			return true
		}
	}
	return stopped
}

// deferDuringLandingOpen waits for the durable landing decision before answering a gate.
func (s *HostState) deferDuringLandingOpen(event HostEvent) bool {
	var session string
	switch e := event.(type) {
	case HostEventSessionSuspended:
		session = e.SessionID
	case HostEventProposeReviewCheckin:
		session = e.In.SessionID
	case HostEventWithdrawReviewCheckin:
		session = e.SessionID
	case HostEventRespondReviewCheckin:
		session = e.In.SessionID
	case HostEventRecordRootCheckin:
		session = e.SessionID
	case HostEventRecordSupervisorCheckin:
		session = e.SessionID
	default:
		return false
	}
	for _, key := range sortedKeys(s.PendingOpen) {
		if pending := s.PendingOpen[key]; key.SessionID == session && len(pending.Landed) > 0 {
			pending.WaitingCheckins = append(pending.WaitingCheckins, event)
			return true
		}
	}
	return false
}

// deferDuringRootCheckin serializes changes to a session with the candidate
// row being committed; a later save must never overwrite that candidate.
func (s *HostState) deferDuringRootCheckin(event HostEvent) bool {
	if len(s.PendingRootCheckins) == 0 && len(s.PendingDeliveries) == 0 {
		return false
	}
	session := ""
	switch e := event.(type) {
	case HostEventRootCheckinSaved, HostEventRetain, HostEventChildClosed, HostEventCloseChild, HostEventHasOpenReview, releaseSettlement,
		HostEventInterrupted, HostEventQuestionTarget, HostEventRestoreGroups, HostEventReviewOpenSessions, HostEventStartupRecoveryFailed:
		return false
	case hostEventRetainSession:
		session = e.SessionID
	case HostEventSessionSuspended:
		session = e.SessionID
	case HostEventProposeReviewCheckin:
		session = e.In.SessionID
	case HostEventWithdrawReviewCheckin:
		session = e.SessionID
	case HostEventRespondReviewCheckin:
		session = e.In.SessionID
	case HostEventRecordRootCheckin:
		session = e.SessionID
	case HostEventRecordSupervisorCheckin:
		session = e.SessionID
	case HostEventView:
		session = e.SessionID
	case HostEventReviewOpenPublished:
		session = e.SessionID
	case HostEventConfirmReviewOpen:
		session = e.SessionID
	case HostEventStartPush:
		session = e.SessionID
	case HostEventOverridePush:
		session = e.SessionID
	case HostEventSetPushBase:
		session = e.SessionID
	case HostEventOperationRequest:
		if op := s.Operations[e.Operation]; op != nil {
			session = op.SessionID
		}
	case HostEventOperationFinished:
		if op := s.Operations[e.Operation]; op != nil {
			session = op.SessionID
		}
	case HostEventPrepared:
		if p := s.Preparations[e.Request]; p != nil {
			session = p.SessionID
		}
	case HostEventSessionLoaded:
		session = e.SessionID
	case HostEventStateSaved:
		session = e.SessionID
	case HostEventStep:
		session = e.SessionID
	case HostEventReviewerFinished:
		session = e.SessionID
	case HostEventReviewerOutcomeSaved:
		session = e.SessionID
	case HostEventChildRegistered:
		session = e.SessionID
	case HostEventRoleFailed:
		session = e.SessionID
	case HostEventRetryPushDelivery:
		session = e.SessionID
	case HostEventReviewerStandingUnread:
		session = e.SessionID
	case HostEventRetryReviewerStanding:
		session = e.SessionID
	case HostEventResolve:
		session = e.SessionID
	case HostEventChildEnded:
		session = s.sessionForChild(e.ChildSessionID)
	case HostEventReviewerEndNotSaved:
		session = s.sessionForChild(e.ChildSessionID)
	case HostEventShutdown:
		for id := range s.PendingRootCheckins {
			session = id
			break
		}
		if session == "" {
			for id := range s.PendingDeliveries {
				session = id
				break
			}
		}
	}
	if pending, saving := s.PendingDeliveries[session]; saving {
		if step, ok := event.(HostEventStep); ok {
			if _, delivered := step.Step.(ReviewStepPushDelivered); delivered && step.Epoch == pending.Epoch {
				return false
			}
		}
		pending.Events = append(pending.Events, event)
		return true
	}
	if _, saving := s.PendingRootCheckins[session]; saving {
		s.PendingRootCheckins[session] = append(s.PendingRootCheckins[session], event)
		return true
	}
	return false
}

func (s *HostState) settling(id string) bool {
	for _, session := range s.settlementHolds {
		if session == id {
			return true
		}
	}
	return false
}

func (s *HostState) dispatch(ctx context.Context, event HostEvent) bool {
	if s.StartupFailure == nil {
		return s.handleWithoutStartupFailure(ctx, event)
	}
	reason := *s.StartupFailure
	// A group restored before recovery failed still runs: its events, and
	// questions about whether it is open, are answered as usual.
	var activeOwner *string
	switch event := event.(type) {
	case HostEventReviewerFinished:
		activeOwner = &event.SessionID
	case HostEventResolve:
		activeOwner = &event.SessionID
	case HostEventHasOpenReview:
		activeOwner = &event.SessionID
	default:
	}
	if activeOwner != nil && s.HasSlot(*activeOwner) {
		return s.handleWithoutStartupFailure(ctx, event)
	}
	switch event := event.(type) {
	case HostEventProposeReviewCheckin:
		event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: errors.New(reason)})
		return false
	case HostEventWithdrawReviewCheckin:
		event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: errors.New(reason)})
		return false
	case HostEventRespondReviewCheckin:
		event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: errors.New(reason)})
		return false
	case HostEventRecordRootCheckin:
		event.Reply.Send(errors.New(reason))
		return false
	case HostEventRecordSupervisorCheckin:
		slog.Warn("dropping review check-in after startup failure", "session_id", event.SessionID, "reason", reason)
		return false
	case HostEventStartPush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
		return false
	case HostEventOverridePush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
		return false
	case HostEventSetPushBase:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
		return false
	case HostEventReviewerFinished:
		event.Reply.Send(errors.New(reason))
		return false
	case HostEventResolve:
		event.Reply.Send(errors.New(reason))
		return false
	case HostEventQuestionTarget:
		event.Reply.Send(nil)
		return false
	// A session recovery did not restore is missing from the maps, so "no
	// review" cannot be answered truthfully. (Restored ones were answered
	// above as active owners.)
	case HostEventHasOpenReview:
		event.Reply.Send(async.Result[bool]{Err: OpenReviewUnknownRecoveryFailed(reason)})
		return false
	default:
	}
	return s.handleWithoutStartupFailure(ctx, event)
}

func (s *HostState) handleWithoutStartupFailure(ctx context.Context, event HostEvent) bool {
	if !s.StartupReady {
		switch event.(type) {
		case HostEventProposeReviewCheckin, HostEventWithdrawReviewCheckin, HostEventRespondReviewCheckin, HostEventRecordRootCheckin, HostEventRecordSupervisorCheckin, HostEventStartPush, HostEventOverridePush,
			HostEventSetPushBase, HostEventResolve, HostEventQuestionTarget:
			s.DeferredAdmissions = append(s.DeferredAdmissions, event)
			return false
		default:
		}
	}
	// These need the session's stored review state, which the host reads
	// once and then owns. They wait for it.
	var waitsFor *string
	push := false
	switch event := event.(type) {
	case HostEventSessionSuspended:
		waitsFor = &event.SessionID
	case HostEventProposeReviewCheckin:
		waitsFor = &event.In.SessionID
	case HostEventWithdrawReviewCheckin:
		waitsFor = &event.SessionID
	case HostEventRespondReviewCheckin:
		waitsFor = &event.In.SessionID
	case HostEventRecordRootCheckin:
		waitsFor = &event.SessionID
	case HostEventRecordSupervisorCheckin:
		waitsFor = &event.SessionID
	case HostEventStartPush:
		push = true
		waitsFor = &event.SessionID
	case HostEventOverridePush:
		push = true
		waitsFor = &event.SessionID
	case HostEventSetPushBase:
		push = true
		waitsFor = &event.SessionID
	default:
	}
	if waitsFor != nil {
		if event = s.WhenLoaded(*waitsFor, event); event == nil {
			return false
		}
		if push && s.settling(*waitsFor) {
			if s.deferredPushes == nil {
				s.deferredPushes = make(map[string][]HostEvent)
			}
			s.deferredPushes[*waitsFor] = append(s.deferredPushes[*waitsFor], event)
			return false
		}
	}
	switch event := event.(type) {
	case HostEventSessionSuspended:
		event.Reply.Send(s.healCheckins(event.SessionID))
	case HostEventProposeReviewCheckin:
		if strings.TrimSpace(event.In.RequestID) == "" {
			event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: errors.New("request id required")})
			break
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[event.In.SessionID] = nil
		if s.Persistence == nil {
			delete(s.PendingRootCheckins, event.In.SessionID)
			event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: errPersistenceStopped})
			break
		}
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.In.SessionID, Lookup: &event}); err != nil {
			delete(s.PendingRootCheckins, event.In.SessionID)
			event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: errPersistenceStopped})
		}
	case HostEventWithdrawReviewCheckin:
		candidate, err := s.Compose(event.SessionID)
		if err != nil {
			event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: err})
			break
		}
		var state *core.TurnReviewState
		if chain, ok := candidate.ReviewChains[event.Root]; ok && chain.CheckinDecisionID != nil && *chain.CheckinDecisionID == event.DecisionID {
			candidate.ReviewChains = maps.Clone(candidate.ReviewChains)
			chain.CheckinDecisionID = nil
			target := core.ReviewCheckinTargetCard
			chain.CheckinTarget = &target
			candidate.ReviewChains[event.Root] = chain
			state = &candidate
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[event.SessionID] = nil
		if s.Persistence == nil {
			delete(s.PendingRootCheckins, event.SessionID)
			event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: errPersistenceStopped})
			break
		}
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.SessionID, Root: event.Root, Round: event.Round, DecisionID: event.DecisionID, State: state, Withdrawal: &event}); err != nil {
			delete(s.PendingRootCheckins, event.SessionID)
			event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: errPersistenceStopped})
		}
	case HostEventRespondReviewCheckin:
		candidate, err := s.Compose(event.In.SessionID)
		if err != nil {
			event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: err})
			break
		}
		changed := candidate.RecordRootCheckinForDecision(event.Root, event.Round, event.In.DecisionID)
		var state *core.TurnReviewState
		if changed {
			state = &candidate
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[event.In.SessionID] = nil
		if s.Persistence == nil {
			delete(s.PendingRootCheckins, event.In.SessionID)
			event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: errPersistenceStopped})
			break
		}
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.In.SessionID, Root: event.Root, Round: event.Round, DecisionID: event.In.DecisionID, State: state, Changed: changed, ResponseInput: &event.In, Response: event.Reply}); err != nil {
			delete(s.PendingRootCheckins, event.In.SessionID)
			event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: errPersistenceStopped})
		}
	case HostEventRecordRootCheckin:
		candidate, err := s.Compose(event.SessionID)
		if err != nil {
			event.Reply.Send(err)
			break
		}
		if !candidate.RecordRootCheckin(event.Root, event.Round) {
			event.Reply.Send(nil)
			break
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[event.SessionID] = nil
		if s.Persistence == nil {
			delete(s.PendingRootCheckins, event.SessionID)
			event.Reply.Send(errPersistenceStopped)
			break
		}
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.SessionID, Root: event.Root, Round: event.Round, State: &candidate, Reply: event.Reply}); err != nil {
			delete(s.PendingRootCheckins, event.SessionID)
			event.Reply.Send(errPersistenceStopped)
		}
	case HostEventRootCheckinSaved:
		if event.Lookup != nil {
			proposal := event.Lookup
			var state *core.TurnReviewState
			var root string
			var round uint32
			if event.Err == nil && !event.Found {
				var candidate core.TurnReviewState
				candidate, event.Err = s.Compose(event.SessionID)
				if event.Err == nil {
					root, round, event.Err = reviewCheckinRoot(candidate, proposal.In.Proposal.ReviewRoot)
				}
				if event.Err == nil {
					candidate.ReviewChains = maps.Clone(candidate.ReviewChains)
					chain := candidate.ReviewChains[root]
					id := "dec_" + proposal.In.RequestID
					chain.CheckinDecisionID = &id
					candidate.ReviewChains[root] = chain
					state = &candidate
				}
			}
			if event.Err == nil {
				if s.Persistence == nil {
					event.Err = errPersistenceStopped
				} else if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.SessionID, Root: root, Round: round, State: state, Proposal: proposal}); err == nil {
					break
				} else {
					event.Err = errPersistenceStopped
				}
			}
			event.Proposal = proposal
		}
		waiting := s.PendingRootCheckins[event.SessionID]
		delete(s.PendingRootCheckins, event.SessionID)
		if event.Err == nil {
			if owner := s.ReviewState[event.SessionID]; owner != nil {
				if event.Supervisor {
					owner.Part.ClearSupervisorRoots(event.SupervisorRoots)
				} else if event.Proposal != nil {
					if event.ProposalOutcome.Card.Status == core.DecisionCardStatusOpen {
						if chain, ok := owner.Part.ReviewChains[event.Root]; ok && chain.Round == event.Round && chain.IsArmed() {
							id := event.ProposalOutcome.Card.DecisionID
							chain.CheckinDecisionID = &id
							owner.Part.ReviewChains[event.Root] = chain
						}
					}
				} else if event.Withdrawal != nil {
					if event.WithdrawalOutcome.Status == "withdrawn" {
						if chain, ok := owner.Part.ReviewChains[event.Root]; ok && chain.CheckinDecisionID != nil && *chain.CheckinDecisionID == event.DecisionID {
							chain.CheckinDecisionID = nil
							target := core.ReviewCheckinTargetCard
							chain.CheckinTarget = &target
							owner.Part.ReviewChains[event.Root] = chain
						}
					}
				} else if event.Response == nil || (event.Changed && !event.Outcome.Duplicate) {
					owner.Part.RecordRootCheckinForDecision(event.Root, event.Round, event.DecisionID)
				}
			}
		} else if event.Supervisor {
			if errors.Is(event.Err, context.Canceled) || errors.Is(event.Err, core.ErrOperationCancelled) || core.IsRuntimeShuttingDown(event.Err) {
				slog.Debug("supervisor review check-in persistence stopped", "session_id", event.SessionID, "error", event.Err)
			} else {
				slog.Error("could not persist supervisor review check-in", "session_id", event.SessionID, "error", event.Err)
			}
		}
		if event.Proposal != nil {
			event.Proposal.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Value: event.ProposalOutcome, Err: event.Err})
		}
		if event.Withdrawal != nil {
			event.Withdrawal.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Value: event.WithdrawalOutcome, Err: event.Err})
		}
		if event.Reply != nil {
			event.Reply.Send(event.Err)
		}
		if event.Response != nil {
			event.Response.Send(async.Result[store.RespondDecisionOutcome]{Value: event.Outcome, Err: event.Err})
		}
		for i, next := range waiting {
			if s.Handle(ctx, next) {
				for _, remaining := range waiting[i+1:] {
					refuseShuttingDown(remaining)
				}
				return true
			}
		}
	case HostEventRecordSupervisorCheckin:
		candidate, err := s.Compose(event.SessionID)
		if err != nil {
			slog.Warn("could not compose supervisor check-in", "session_id", event.SessionID, "error", err)
			break
		}
		probe := candidate
		probe.ReviewChains = maps.Clone(candidate.ReviewChains)
		roots := probe.RecordSupervisorCheckinRoots()
		if len(roots) == 0 {
			break
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[event.SessionID] = nil
		if s.Persistence == nil {
			delete(s.PendingRootCheckins, event.SessionID)
			slog.Warn("could not persist supervisor check-in", "session_id", event.SessionID, "error", errPersistenceStopped)
			break
		}
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: event.SessionID, SupervisorRoots: roots, Supervisor: true, State: &candidate}); err != nil {
			delete(s.PendingRootCheckins, event.SessionID)
			slog.Warn("could not persist supervisor check-in", "session_id", event.SessionID, "error", err)
		}
	case HostEventView:
		s.view(event)
	case HostEventReviewOpenPublished:
		s.reviewOpenPublished(event)
		// `handle` reconciles after this event: a success sends any newer
		// desired value in order, and a failure is not retried until a view
		// reports the worker still disagrees.
	case HostEventConfirmReviewOpen:
		s.ConfirmReviewOpen(event.SessionID, event.Reply)
	case HostEventRetain:
		s.RetainSessions(event.Live)
	case hostEventRetainSession:
		if s.LastRetainLive != nil {
			if _, isLive := s.LastRetainLive[event.SessionID]; !isLive {
				s.dropRemovedSession(event.SessionID)
			}
		}
	case HostEventStartPush:
		s.BeginPush(event.SessionID, event.Scope, event.DefaultBase, event.Reply)
	case HostEventOverridePush:
		s.OverridePush(event.SessionID, event.Path, event.Overrides, event.Reply)
	case HostEventSetPushBase:
		s.SetPushBase(event.SessionID, event.Commit, event.Path, event.Reply)
	case HostEventOperationRequest:
		s.OperationRequest(event.Operation, event.Request, event.Reply)
	case HostEventOperationFinished:
		s.OperationFinished(event.Operation)
	case HostEventPrepared:
		s.prepared(event.Request, event.Prepared)
	case HostEventSessionLoaded:
		s.SessionLoaded(ctx, event.SessionID, event.Result)
	case HostEventStateSaved:
		s.StateSaved(event.SessionID, event.Completion, event.Result)
	case HostEventChildRegistered:
		s.ChildRegistered(event.SessionID, event.Epoch, event.Role, event.Result)
	case HostEventRoleFailed:
		s.RoleFailed(event.SessionID, event.Epoch, event.Role, event.ChildSessionID, event.Reason)
	case HostEventReviewerEndNotSaved:
		s.ReviewerEndNotSaved(event.ChildSessionID, event.Reason, event.Error)
	case HostEventReviewerStandingUnread:
		s.ReviewerStandingUnread(event.SessionID, event.Epoch, event.Role, event.Origin, event.Error)
	case HostEventRetryReviewerStanding:
		if key, found := s.KeyForEpoch(event.SessionID, event.Epoch); found {
			switch origin := event.Origin.(type) {
			case StandingReadRestored:
				s.LaunchReviewerChild(key, event.Role, false)
			case StandingReadEnded:
				s.ChildEnded(origin.ChildSessionID, origin.Reason)
			}
		}
	case HostEventRetryPushDelivery:
		if key, found := s.KeyForEpoch(event.SessionID, event.Epoch); found {
			if slot := s.Reviews[key]; !slot.Finishing {
				s.Run(key, slot.Driver.RecoveryRequests())
			}
		}
	case HostEventReviewerOutcomeSaved:
		s.ReviewerOutcomeSaved(event.SessionID, event.Epoch, event.Requests, event.Result)
	case HostEventQuestionTarget:
		var target *QuestionTarget
		if _, found := s.KeyForChild(event.SessionID, event.ChildSessionID); found {
			target = &QuestionTarget{ChildSessionID: event.ChildSessionID, QuestionID: event.QuestionID}
		}
		event.Reply.Send(target)
	// Never deferred: callers hold admissions or deliver other events while
	// they ask, so before the startup sweep finishes a session it has not
	// restored yet answers "not ready".
	case releaseSettlement:
		id, held := s.settlementHolds[event.token]
		delete(s.settlementHolds, event.token)
		if held && !s.settling(id) {
			waiting := s.deferredPushes[id]
			delete(s.deferredPushes, id)
			for _, push := range waiting {
				s.Handle(ctx, push)
			}
		}
	case HostEventHasOpenReview:
		open := s.HasOpenWork(event.SessionID)
		if !open && s.StartupReady && event.hold != 0 {
			if s.settlementHolds == nil {
				s.settlementHolds = make(map[uint64]string)
			}
			s.settlementHolds[event.hold] = event.SessionID
		}
		if open || s.StartupReady {
			event.Reply.Send(async.Result[bool]{Value: open})
		} else {
			event.Reply.Send(async.Result[bool]{Err: OpenReviewUnknown{Kind: OpenReviewUnknownKindNotReady}})
		}
	case HostEventCloseChild:
		s.CloseChild(event.ChildSessionID)
	case HostEventChildEnded:
		s.ChildEnded(event.ChildSessionID, event.Reason)
	case HostEventReviewerFinished:
		if !s.StartupReady && !s.HasSlot(event.SessionID) {
			s.DeferredHandbacks = append(s.DeferredHandbacks, DeferredHandback{
				SessionID: event.SessionID,
				Handback:  ReviewerHandback{ChildSessionID: event.ChildSessionID, Report: event.Report, Reply: event.Reply},
			})
		} else {
			s.ReviewerFinished(event.SessionID, event.ChildSessionID, event.Report, event.Reply)
		}
	case HostEventResolve:
		event.Reply.Send(s.Resolve(event.SessionID, event.Resolution))
	case HostEventStep:
		s.Step(event.SessionID, event.Epoch, event.Step)
	case HostEventInterrupted:
		for _, sessionID := range event.Interrupted {
			s.RecordNotice(sessionID, l10n.Msg("Review was cancelled when Mjolnir restarted; request review again."))
		}
	case HostEventRestoreGroups:
		return s.restoreGroups(ctx, event)
	case HostEventStartupRecoveryFailed:
		s.startupRecoveryFailed(event.Error)
	case HostEventReviewOpenSessions:
		event.Reply.Send(slices.Sorted(maps.Keys(s.ReviewOpen)))
	case HostEventShutdown:
		result := s.Shutdown(ctx)
		event.Reply.Send(result)
		return true
	case HostEventChildClosed:
		panic("a child close is handled by Handle, outside dispatch")
	default:
		panic(fmt.Sprintf("review host event %T has no handler", event))
	}
	return false
}

// view records one session's latest view.
func (s *HostState) view(event HostEventView) {
	sync, held := s.ReviewOpen[event.SessionID]
	if held {
		sync.Protocol = event.Protocol
		sync.WorkerOpen = event.WorkerReviewOpen
		// A fresh view is the retry trigger after a failed publication.
		sync.FailedDesired = nil
		// A disconnected worker reports no protocol: that is not evidence that
		// it can never apply the command, so the caller keeps waiting. Only a
		// worker that says it already holds the open review, or one that
		// proves an older protocol, can release the confirmation here.
		if sync.InFlight == nil &&
			((event.WorkerReviewOpen != nil && *event.WorkerReviewOpen) ||
				(event.Protocol != nil && *event.Protocol < core.RelayColocatedP2PProtocol)) {
			ResolveConfirmOpenWaiters(sync)
		}
	} else {
		s.ReviewOpen[event.SessionID] = &ReviewOpenSync{
			Protocol:   event.Protocol,
			WorkerOpen: event.WorkerReviewOpen,
		}
	}
	s.Observe(event.SessionID, event.Snapshot, event.Protocol, event.ReviewTools)
}

// reviewOpenPublished records how a `SetReviewOpen` publication ended.
func (s *HostState) reviewOpenPublished(event HostEventReviewOpenPublished) {
	stillDesired := s.DesiredReviewOpen(event.SessionID)
	sync, held := s.ReviewOpen[event.SessionID]
	if !held {
		return
	}
	desired := event.Desired
	if sync.InFlight != nil && *sync.InFlight == desired {
		sync.InFlight = nil
	}
	if event.Result == nil {
		sync.WorkerOpen = &desired
		sync.FailedDesired = nil
		// A close that committed while a review is open now must not release
		// the caller: the next reconcile publishes `true` first.
		if desired || !stillDesired {
			ResolveConfirmOpenWaiters(sync)
		}
		return
	}
	sync.FailedDesired = &desired
	switch {
	case !stillDesired:
		// The review closed or was cancelled while this publication ran; no
		// caller is waiting for it any more.
		slog.Debug("could not publish review-open; the review already closed",
			"session_id", event.SessionID, "open", desired, "error", event.Result)
		ResolveConfirmOpenWaiters(sync)
	case !desired:
		// A close failed while a review is open now. A failed close may still
		// have reached the worker before the link broke, so forget the assumed
		// open state and let the follow-up reconcile publish `true`; waiters
		// keep waiting for that commit.
		sync.WorkerOpen = nil
		slog.Debug("could not publish a review close; publishing open again",
			"session_id", event.SessionID, "open", desired, "error", event.Result)
	default:
		// The open itself failed. A RequestReview caller must keep waiting for
		// a retry to commit: releasing it would clear the worker-side guard
		// before the worker knows a review is open.
		slog.Warn("could not publish review-open; RequestReview waits for the next view to retry",
			"session_id", event.SessionID, "error", event.Result)
	}
}

// restoreGroups restores the durable review groups the startup sweep found,
// then ends the startup wait. It reports whether the host loop may stop,
// which it never does.
func (s *HostState) restoreGroups(ctx context.Context, event HostEventRestoreGroups) bool {
	for _, group := range event.Groups {
		state := group.State
		s.Adopt(group.SessionID, &state)
		// A review without a group was cut off before it opened; the sweep
		// reported it and cleared it.
		for _, review := range state.OpenReviews {
			if review.ActiveGroup == nil {
				continue
			}
			if err := s.RestoreGroup(group.SessionID, review); err != nil {
				s.Handle(ctx, HostEventStartupRecoveryFailed{Error: err.Error()})
				return false
			}
		}
	}
	s.SweepQueue = slices.Clone(event.AbandonedChildren)
	for range SweepCloseWidth {
		s.CloseNextSweptChild()
	}
	s.StartupReady = true
	defer s.notifySettled()
	handbacks := s.DeferredHandbacks
	s.DeferredHandbacks = nil
	for _, deferred := range handbacks {
		s.ReviewerFinished(deferred.SessionID, deferred.Handback.ChildSessionID, deferred.Handback.Report, deferred.Handback.Reply)
	}
	admissions := s.DeferredAdmissions
	s.DeferredAdmissions = nil
	for _, deferred := range admissions {
		s.Handle(ctx, deferred)
	}
	return false
}

// startupRecoveryFailed ends the startup wait with a failure: nothing the
// sweep did not restore can be answered, and what waited is refused.
func (s *HostState) startupRecoveryFailed(reason string) {
	failure := "review startup recovery failed: " + reason
	s.StartupFailure = &failure
	s.StartupReady = true
	defer s.notifySettled()
	handbacks := s.DeferredHandbacks
	s.DeferredHandbacks = nil
	for _, deferred := range handbacks {
		deferred.Handback.Reply.Send(errors.New(failure))
	}
	admissions := s.DeferredAdmissions
	s.DeferredAdmissions = nil
	for _, deferred := range admissions {
		switch event := deferred.(type) {
		case HostEventProposeReviewCheckin:
			event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: errors.New(failure)})
		case HostEventWithdrawReviewCheckin:
			event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: errors.New(failure)})
		case HostEventRespondReviewCheckin:
			event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: errors.New(failure)})
		case HostEventSessionSuspended:
			event.Reply.Send(errors.New(failure))
		case HostEventRecordRootCheckin:
			event.Reply.Send(errors.New(failure))
		case HostEventRecordSupervisorCheckin:
			slog.Warn("dropping review check-in after startup failure", "session_id", event.SessionID, "error", reason)
		case HostEventStartPush:
			event.Reply.Send(async.Result[any]{Err: StartRefusal(failure)})
		case HostEventOverridePush:
			event.Reply.Send(async.Result[any]{Err: StartRefusal(failure)})
		case HostEventSetPushBase:
			event.Reply.Send(async.Result[any]{Err: StartRefusal(failure)})
		case HostEventResolve:
			event.Reply.Send(errors.New(failure))
		// A group restored before the failure still runs.
		case HostEventHasOpenReview:
			if s.HasSlot(event.SessionID) {
				event.Reply.Send(async.Result[bool]{Value: true})
			} else {
				event.Reply.Send(async.Result[bool]{Err: OpenReviewUnknownRecoveryFailed(failure)})
			}
		case HostEventQuestionTarget:
			event.Reply.Send(nil)
		case HostEventRootCheckinSaved, HostEventView, HostEventReviewOpenPublished, HostEventConfirmReviewOpen, HostEventRetain, hostEventRetainSession,
			HostEventOperationRequest, HostEventOperationFinished, HostEventPrepared, HostEventSessionLoaded,
			HostEventStateSaved, HostEventStep, HostEventCloseChild, HostEventChildEnded, HostEventReviewerFinished,
			HostEventReviewerEndNotSaved, HostEventReviewerOutcomeSaved, HostEventChildRegistered, HostEventRoleFailed,
			HostEventRetryPushDelivery, HostEventReviewerStandingUnread, HostEventRetryReviewerStanding,
			HostEventInterrupted, HostEventRestoreGroups, HostEventStartupRecoveryFailed, HostEventReviewOpenSessions,
			HostEventShutdown, HostEventChildClosed, releaseSettlement:
			panic(fmt.Sprintf("review host event %T was never deferred", deferred))
		default:
			panic(fmt.Sprintf("unclassified review host event %T", deferred))
		}
	}
}

// Step applies one asynchronous result to the review that asked for it.
func (s *HostState) Step(sessionID string, epoch uint64, step ReviewStep) {
	// A result from a review that has since been cancelled, resolved, or
	// replaced is not this review's business.
	key, found := s.KeyForEpoch(sessionID, epoch)
	if !found {
		return
	}
	switch step := step.(type) {
	case ReviewStepPushRecorded:
		if step.Result.Err == nil {
			s.Deliver(key, step.Result.Value)
		} else {
			s.DeliveryFailed(key, step.Result.Err.Error())
		}
	case ReviewStepPushDelivered:
		if step.Result.Err == nil {
			if owner := s.ReviewState[sessionID]; owner != nil {
				owner.Part.ReviewChains = step.State.ReviewChains
				owner.Part.PushFindings = step.State.PushFindings
				owner.Part.DeclinedFindings = step.State.DeclinedFindings
				for root, delivered := range step.Chains {
					if cur, ok := owner.Part.ReviewChains[root]; ok && cur.Round == delivered.Round {
						cur.CheckinDecisionID = delivered.CheckinDecisionID
						cur.CheckinTarget = delivered.CheckinTarget
						owner.Part.ReviewChains[root] = cur
					}
				}
			}
		}
		if step.Result.Err != nil {
			s.DeliveryFailed(key, step.Result.Err.Error())
			return
		}
		if slot, held := s.Reviews[key]; held {
			if failed, isFailed := step.Result.Value.(core.ReviewVerdictFailed); isFailed {
				slot.Driver.RequestFailed(failed.Message())
			}
			logPushReviewCompleted(sessionID, key.ReviewID, slot, step.State.ReviewChains, step.Chains, step.Runs)
			slot.Driver.Complete()
		}
		s.CloseReviewerChild(key)
		s.RunOne(key, core.ReviewRequestClose{})
	case ReviewStepPushRetry:
		s.RetryPushDelivery(key, step.Error)
	case ReviewStepOwnerGone:
		// Nothing to tell the person: the session is destroyed, and its
		// review state went with its record.
		slog.Info("dropping the review of a session that no longer exists",
			"session_id", sessionID, "review_id", key.ReviewID)
		s.CloseReviewerChild(key)
		s.DropSlot(key)
		s.Publish(sessionID)
	case ReviewStepDelta:
		var requests []core.ReviewRequest
		if step.Result.Err != nil {
			s.Fail(key, l10n.Msg("the change could not be captured: %s", step.Result.Err))
			return
		}
		deltas := step.Result.Value
		if slot, held := s.Reviews[key]; held {
			if review.TreesUnchanged(deltas) {
				requests = slot.Driver.EmptyPushDeltaCaptured(deltas)
			} else {
				requests = slot.Driver.DeltaCaptured(deltas)
			}
		}
		if slot, held := s.Reviews[key]; held {
			slot.SyncGroup()
			s.AwaitingCapturePersistence[key] = requests
			if err := s.Persist(sessionID, PersistenceCompletionCaptured{ReviewID: key.ReviewID}); err != nil {
				delete(s.AwaitingCapturePersistence, key)
				s.Fail(key, l10n.Msg("%s", err))
			}
		}
	}
}

// DropReviewIfOwnerGone is the one decision for "the requester is gone",
// asked after any save of this review's state fails: the real store refuses
// every such save once the session's record is deleted. A record that is
// definitely gone ends the review through ReviewStepOwnerGone; otherwise,
// including when the lookup fails, otherwise (nil for none) is applied and the
// caller's own retry stands. The lookup runs off the host loop.
func (s *HostState) DropReviewIfOwnerGone(sessionID string, epoch uint64, otherwise ReviewStep) {
	environment := s.Environment
	events := s.Events
	ctx := s.taskContext()
	spawnTask("review owner lookup", func() {
		type lookup struct {
			exists bool
			err    error
		}
		joined, joinErr := core.SpawnBlocking(func() lookup {
			exists, err := environment.SessionExists(sessionID)
			return lookup{exists, err}
		}).Join(ctx)
		var step ReviewStep
		switch {
		case joinErr != nil:
			slog.Warn("the session lookup task failed; keeping the review", "session_id", sessionID, "error", joinErr)
			step = otherwise
		case joined.err != nil:
			slog.Warn("could not check whether the review's session still exists; keeping the review", "session_id", sessionID, "error", joined.err)
			step = otherwise
		case !joined.exists:
			step = ReviewStepOwnerGone{}
		default:
			step = otherwise
		}
		if step != nil {
			_ = events.Send(HostEventStep{SessionID: sessionID, Epoch: epoch, Step: step})
		}
	})
}

func (s *HostState) sessionForChild(child string) string {
	for _, key := range sortedKeys(s.Reviews) {
		if registeredChild(&s.Reviews[key].Open, child) {
			return key.SessionID
		}
	}
	return ""
}

func (s *HostState) hasPendingSave(sessionID string) bool {
	if _, saving := s.PendingDeliveries[sessionID]; saving {
		return true
	}
	_, saving := s.PendingRootCheckins[sessionID]
	return saving
}

// RetainSessions releases the retained last-view for every session no longer
// in the live set, so a stopped or destroyed session's MaterializedSession
// (its full transcript) does not linger. The in-flight review state in
// `reviews`/`closing` is separate and keeps its own lifetime.
func (s *HostState) RetainSessions(live map[string]struct{}) {
	snapshot := maps.Clone(live)
	if snapshot == nil {
		snapshot = map[string]struct{}{}
	}
	s.LastRetainLive = snapshot
	candidates := map[string]struct{}{}
	for key := range s.Reviews {
		if _, isLive := snapshot[key.SessionID]; !isLive {
			candidates[key.SessionID] = struct{}{}
		}
	}
	for sessionID := range s.Sessions {
		if _, isLive := snapshot[sessionID]; !isLive {
			candidates[sessionID] = struct{}{}
		}
	}
	for sessionID := range s.ReviewOpen {
		if _, isLive := snapshot[sessionID]; !isLive {
			candidates[sessionID] = struct{}{}
		}
	}
	for sessionID := range s.ReviewState {
		if _, isLive := snapshot[sessionID]; !isLive {
			candidates[sessionID] = struct{}{}
		}
	}
	for sessionID := range s.PendingRootCheckins {
		if _, isLive := snapshot[sessionID]; !isLive {
			candidates[sessionID] = struct{}{}
		}
	}
	for sessionID := range s.PendingDeliveries {
		if _, isLive := snapshot[sessionID]; !isLive {
			candidates[sessionID] = struct{}{}
		}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(candidates)) {
		if s.hasPendingSave(sessionID) {
			s.deferDuringRootCheckin(hostEventRetainSession{SessionID: sessionID})
			continue
		}
		s.dropRemovedSession(sessionID)
	}
}

func (s *HostState) dropRemovedSession(sessionID string) {
	hasReview := false
	for key := range s.Reviews {
		if key.SessionID == sessionID {
			hasReview = true
			break
		}
	}
	if hasReview {
		if err := s.Resolve(sessionID, core.ResolutionCancelled); err != nil {
			slog.Debug("review was already committing when its session was removed", "session_id", sessionID, "error", err)
		}
	}
	delete(s.Sessions, sessionID)
	// A removed session's publication state is only worth keeping until its
	// last in-flight command finishes or a caller is still waiting on it; the
	// next retain drops it then. Dropping an entry drops any waiting oneshot
	// cleanly when a session is removed or destroyed; only an actual
	// publication keeps it.
	if sync, ok := s.ReviewOpen[sessionID]; ok && sync.InFlight == nil {
		for _, waiter := range sync.ConfirmOpenWaiters {
			waiter.Drop()
		}
		delete(s.ReviewOpen, sessionID)
	}
	s.releaseIdleSession(sessionID)
}

func reviewCheckinRoot(state core.TurnReviewState, requested string) (string, uint32, error) {
	var user, parent []string
	for root, chain := range state.ReviewChains {
		if chain.IsArmed() {
			if chain.CheckinTarget != nil && *chain.CheckinTarget == core.ReviewCheckinTargetParent {
				parent = append(parent, root)
			} else {
				user = append(user, root)
			}
		}
	}
	slices.Sort(user)
	slices.Sort(parent)
	if strings.TrimSpace(requested) != "" {
		root := requested
		if _, ok := state.ReviewChains[root]; !ok {
			normalized := core.Normalize(requested)
			for _, candidate := range append(slices.Clone(user), parent...) {
				if core.Normalize(candidate) == normalized {
					root = candidate
					break
				}
			}
		}
		chain, ok := state.ReviewChains[root]
		if !ok || !chain.IsArmed() {
			paused := append(slices.Clone(user), parent...)
			slices.Sort(paused)
			if len(paused) == 0 {
				return "", 0, fmt.Errorf("review check-in for %s is not paused; no roots are paused", requested)
			}
			return "", 0, fmt.Errorf("review check-in for %s is not paused; paused roots: %v", requested, paused)
		}
		if chain.CheckinTarget != nil && *chain.CheckinTarget == core.ReviewCheckinTargetParent {
			return "", 0, fmt.Errorf("review check-in for %s requires calling handback to your parent, not propose_decision", root)
		}
		return root, chain.Round, nil
	}
	if len(user) == 0 {
		if len(parent) != 0 {
			return "", 0, fmt.Errorf("review check-in requires calling handback to your parent for paused roots: %v", parent)
		}
		return "", 0, errors.New("No review check-in gate is currently paused for this session; omit review_checkin to open an ordinary Decision Card.")
	}
	if len(user) > 1 {
		return "", 0, fmt.Errorf("multiple review check-in roots are paused: %v; pass review_root, one card per root", user)
	}
	return user[0], state.ReviewChains[user[0]].Round, nil
}

func reviewVerdictLabel(verdict core.ReviewVerdict) string {
	switch verdict.(type) {
	case core.ReviewVerdictClean:
		return "clean"
	case core.ReviewVerdictFindings:
		return "findings"
	case core.ReviewVerdictFailed:
		return "failed"
	default:
		return "pending"
	}
}

func logPushReviewCompleted(sessionID, reviewID string, slot *ReviewSlot, chains, deliveredChains map[string]core.ReviewChainState, runs []core.ReviewRunRecord) {
	snap := slot.Driver.Snapshot()
	for _, run := range runs {
		chain := chains[run.Root]
		slog.Info("push review completed", "session_id", sessionID, "review_id", reviewID, "root", run.Root, "chain_round", run.ChainRound, "checkin_armed", chain.IsArmed() || deliveredChains[run.Root].CheckinTarget != nil, "base_commit", optionalString(run.BaseCommit), "previous_head", run.PreviousHead, "head_commit", optionalString(run.HeadCommit), "stacked", run.Stacked, "changed_files", run.ChangedFiles, "changed_lines", run.ChangedLines, "verdict", run.Verdict, "complete", run.Complete)
	}
	for i, role := range snap.Roles {
		profile, model, effort := "", "", ""
		if i < len(slot.Reviewers) {
			r := slot.Reviewers[i]
			profile = r.Profile
			if r.Main.Model != nil {
				model = *r.Main.Model
			}
			if r.Main.Effort != nil {
				effort = *r.Main.Effort
			}
		}
		slog.Info("push review reviewer", "session_id", sessionID, "review_id", reviewID, "role", string(role.Role), "profile_id", profile, "model", model, "effort", effort, "outcome", reviewVerdictLabel(role.Outcome))
	}
}
