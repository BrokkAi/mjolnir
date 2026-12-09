// Port of mj-review-host/src/review_host/persist.rs.

package reviewhost

import (
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
)

// BriefSkippedNotice is what the requester is told when the reviewers run
// without a brief.
func BriefSkippedNotice(reason string) string {
	return fmt.Sprintf("Review started without a relation brief: %s", reason)
}

// prepared is one preparation finished. This is the one place that decides
// whether the review may open: only now are its roots known, and nothing else
// can run between this decision and the insert into PendingOpen.
func (s *HostState) prepared(request uint64, prepared async.Result[Prepared]) {
	preparation, found := s.Preparations[request]
	if !found {
		// Rust drops the prepared review, which releases its hold.
		if prepared.Err == nil {
			prepared.Value.release()
		}
		return
	}
	delete(s.Preparations, request)
	sessionID := preparation.SessionID
	// A cancellation that arrives after preparation succeeded still wins:
	// nothing has opened yet. A preparation that failed keeps its own reason,
	// which says more than the cancellation that followed it.
	if prepared.Err == nil && preparation.Cancel.IsCancelled() {
		prepared.Value.release()
		prepared = async.Result[Prepared]{Err: StartRefusal("review preparation cancelled")}
	}
	if prepared.Err != nil {
		s.Publish(sessionID)
		preparation.Reply.Send(async.Result[any]{Err: prepared.Err})
		return
	}
	ready := prepared.Value
	// Whatever this function does not hand on, it releases, as Rust's drop
	// does at the end of its scope.
	handedOn := false
	defer func() {
		if !handedOn {
			ready.release()
		}
	}()
	// A review of this session closed, or a base moved, since this capture
	// began, and the capture may be older than that. It captures again rather
	// than opening a review of a stale range; each restart follows a real base
	// move, so they end.
	if s.BaseGeneration(sessionID) != preparation.BaseGeneration {
		slog.Info("a review base moved while a review was being prepared; capturing again", "session_id", sessionID)
		preparation.BaseGeneration = s.BaseGeneration(sessionID)
		s.Preparations[request] = preparation
		s.SpawnPreparation(request, sessionID, preparation.Scope, preparation.DefaultBase, preparation.Cancel, s.Config(sessionID))
		return
	}
	roots := make([]string, len(ready.Captured))
	for index, delta := range ready.Captured {
		roots[index] = delta.Root
	}
	var staleRoots []string
	if owner := s.ReviewState[sessionID]; owner != nil {
		for _, delta := range ready.Captured {
			chain, ok := owner.Part.ReviewChains[delta.Root]
			if ok && chain.BaseState != nil && delta.ReviewBase != nil && *chain.BaseState != *delta.ReviewBase {
				staleRoots = append(staleRoots, delta.Root)
			}
		}
	}
	if len(staleRoots) > 0 {
		candidate, err := s.Compose(sessionID)
		if err != nil {
			s.Publish(sessionID)
			preparation.Reply.Send(async.Result[any]{Err: StartRefusal(fmt.Sprintf("could not reconcile review base: %s", err))})
			return
		}
		candidate.AdvanceReviewBases(staleRoots)
		if s.Persistence == nil {
			s.Publish(sessionID)
			preparation.Reply.Send(async.Result[any]{Err: StartRefusal("could not reconcile review base: persistence stopped")})
			return
		}
		if s.PendingRootCheckins == nil {
			s.PendingRootCheckins = make(map[string][]HostEvent)
		}
		s.PendingRootCheckins[sessionID] = nil
		s.Preparations[request] = preparation
		if err := s.Persistence.Send(PersistenceRequestSaveRootCheckin{SessionID: sessionID, BaselineRoots: staleRoots, State: &candidate, ReconcileRequest: request, Reconciled: &ready}); err != nil {
			delete(s.PendingRootCheckins, sessionID)
			delete(s.Preparations, request)
			s.Publish(sessionID)
			preparation.Reply.Send(async.Result[any]{Err: StartRefusal("could not reconcile review base: persistence stopped")})
			return
		}
		handedOn = true
		return
	}
	if refusal := s.CheckinRefusal(sessionID, roots); refusal != nil {
		s.Publish(sessionID)
		preparation.Reply.Send(async.Result[any]{Err: refusal})
		return
	}
	if refusal := s.OpenRefusal(sessionID, ready.Protocol, roots); refusal != nil {
		s.Publish(sessionID)
		preparation.Reply.Send(async.Result[any]{Err: refusal})
		return
	}
	handedOn = true
	s.openReview(sessionID, ready, preparation.Cancel, preparation.Reply)
}

// openReview opens a review that may open: allocates it, writes its durable
// marker, and holds its roots from here on.
func (s *HostState) openReview(sessionID string, prepared Prepared, cancel *async.CancellationToken, reply *async.OneshotSender[async.Result[any]]) {
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	epoch := s.NextEpoch
	accepted := AcceptedReview(prepared.Captured)
	fail := func(what string, err error) {
		reply.Send(async.Result[any]{Err: StartRefusal(fmt.Sprintf("%s: %v", what, err))})
		prepared.release()
	}
	reviewID, err := core.NewCommandID("review-group")
	if err != nil {
		s.Publish(sessionID)
		fail("could not allocate review id", err)
		return
	}
	seed := prepared.Seed
	seed.Declined = []core.ReviewOverride{}
	if owner, held := s.ReviewState[sessionID]; held {
		for index := range owner.Part.DeclinedFindings {
			entry := &owner.Part.DeclinedFindings[index]
			if slices.ContainsFunc(prepared.Captured, func(delta core.RepoDelta) bool { return entry.Covers(delta.Root) }) {
				seed.Declined = append(seed.Declined, entry.ReviewOverride)
			}
		}
	}
	driver, _ := review.TurnReviewDriverStart(seed, reviewID, max(len(prepared.Reviewers), 1))
	deltas := slices.Clone(prepared.Captured)
	var requests []core.ReviewRequest
	if review.TreesUnchanged(deltas) {
		requests = driver.EmptyPushDeltaCaptured(deltas)
	} else {
		requests = driver.DeltaCapturedWithWriter(deltas, prepared.BriefWriter != nil)
	}
	var registrations []core.ReviewerRegistration
	for _, role := range driver.Snapshot().Roles {
		requestKey, err := core.NewCommandID("reviewer-child")
		if err != nil {
			s.Publish(sessionID)
			fail("could not allocate reviewer request", err)
			return
		}
		registrations = append(registrations, core.ReviewerRegistration{Role: role.Role, RequestKey: requestKey})
	}
	if prepared.BriefWriter != nil {
		requestKey, err := core.NewCommandID("reviewer-child")
		if err != nil {
			s.Publish(sessionID)
			fail("could not allocate brief writer request", err)
			return
		}
		registrations = append(registrations, core.ReviewerRegistration{Role: core.BriefWriterRole, RequestKey: requestKey})
	}
	var briefWriter *core.ResolvedReviewSettings
	if prepared.BriefWriter != nil {
		writer := *prepared.BriefWriter
		briefWriter = &writer
	}
	open := core.OpenReview{
		Active: &reviewID,
		ActiveGroup: &core.ActiveReviewGroup{
			Driver:        driver.Snapshot(),
			Reviewers:     slices.Clone(prepared.Reviewers),
			Registrations: registrations,
			BriefWriter:   briefWriter,
		},
	}
	key := ReviewKey{SessionID: sessionID, ReviewID: reviewID}
	// The review owns its roots from here, before its marker is durable.
	s.PendingOpen[key] = &PendingOpen{
		Epoch:    epoch,
		Reply:    &OpenReply{Reply: reply, Accepted: accepted},
		Prepared: prepared,
		Open:     open,
		Cancel:   cancel,
		Driver:   driver,
		Requests: requests,
	}
	if err := s.Persist(sessionID, PersistenceCompletionOpen{ReviewID: reviewID}); err != nil {
		pending := s.PendingOpen[key]
		delete(s.PendingOpen, key)
		s.Publish(sessionID)
		Answer(pending.Reply, StartRefusal(fmt.Sprintf("could not record the active review: %s", err)))
		pending.release()
	}
}

func (s *HostState) StateSaved(sessionID string, completion PersistenceCompletion, result error) {
	key := ReviewKey{SessionID: sessionID, ReviewID: PersistenceCompletionReviewID(completion)}
	switch completion := completion.(type) {
	case PersistenceCompletionCaptured:
		requests, waiting := s.AwaitingCapturePersistence[key]
		if !waiting {
			return
		}
		delete(s.AwaitingCapturePersistence, key)
		if result != nil {
			s.Fail(key, result.Error())
		} else {
			s.Run(key, requests)
		}
	case PersistenceCompletionLaunchChild:
		if result != nil {
			if slot, held := s.Reviews[key]; held {
				s.RoleFailed(sessionID, slot.Epoch, completion.Role, nil, result.Error())
			}
			return
		}
		// Registration is durable. Provisioning and harness readiness continue
		// asynchronously, within the accepted review.
		if slot, held := s.Reviews[key]; held {
			Answer(slot.StartReply, nil)
			slot.StartReply = nil
		}
		s.LaunchReviewerChild(key, completion.Role, true)
	case PersistenceCompletionOpen:
		pending, held := s.PendingOpen[key]
		if !held {
			return
		}
		delete(s.PendingOpen, key)
		if pending.Cancel.IsCancelled() && result == nil {
			// The marker is durable; a save that leaves this review out clears
			// it.
			if err := s.Persist(sessionID, nil); err != nil {
				slog.Warn("could not clear cancelled review preparation", "session_id", sessionID, "error", err)
			}
			s.Publish(sessionID)
			Answer(pending.Reply, StartRefusal("review preparation cancelled"))
			pending.release()
			return
		}
		if result != nil {
			// Another review's save queued meanwhile listed this one. A save
			// that leaves it out takes its marker back.
			if repair := s.Persist(sessionID, nil); repair != nil {
				slog.Warn("could not clear a review that failed to open", "session_id", sessionID, "error", repair)
			}
			s.Publish(sessionID)
			Answer(pending.Reply, StartRefusal(fmt.Sprintf("could not record the active review: %s", result)))
			pending.release()
			return
		}
		briefSkipped := pending.Prepared.BriefSkipped
		slot := &ReviewSlot{
			Epoch:      pending.Epoch,
			Driver:     pending.Driver,
			Reviewers:  pending.Prepared.Reviewers,
			Open:       pending.Open,
			Protocol:   pending.Prepared.Protocol,
			Background: pending.Prepared.Background,
			Delivery:   &Delivery{},
			RetryDelay: time.Second,
			StartReply: pending.Reply,
		}
		pending.Prepared.Background = nil
		s.Reviews[key] = slot
		if _, clean := slot.Driver.LastVerdict().(core.ReviewVerdictClean); clean {
			Answer(slot.StartReply, nil)
			slot.StartReply = nil
		}
		if briefSkipped != nil {
			s.RecordNotice(sessionID, BriefSkippedNotice(*briefSkipped))
		}
		s.Run(key, pending.Requests)
	case PersistenceCompletionClose:
		delete(s.Closing, key)
		if result != nil {
			slog.Warn("could not clear the active review marker", "session_id", sessionID, "error", result)
		}
		var notice string
		var hasNotice bool
		var warnings []string
		if slot, held := s.Reviews[key]; held {
			notice, hasNotice = ResolutionNotice(slot.Driver.Phase(), slot.Driver.LastVerdict())
			if _, clean := slot.Driver.LastVerdict().(core.ReviewVerdictClean); clean {
				warnings = slot.Driver.PushReviewWarnings()
			}
		}
		s.DropSlot(key)
		if hasNotice {
			s.RecordNotice(sessionID, notice)
		}
		for _, warning := range warnings {
			s.RecordNotice(sessionID, warning)
		}
		s.Publish(sessionID)
	}
}
