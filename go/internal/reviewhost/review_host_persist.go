// Port of mj-review-host/src/review_host/persist.rs.

package reviewhost

import (
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
)

// BriefSkippedNotice is what the requester is told when the reviewers run
// without a brief.
func BriefSkippedNotice(reason string) l10n.Message {
	return l10n.Msg("Review started without a relation brief: %s", reason)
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
	// A root whose reviewed commit has landed on the remote default branch
	// starts a new chain. Live state stays untouched until the review's open
	// marker is durable (Compose overlays landed onto the saved row), so
	// refusals and save failures never mutate or roll back owner.Part.
	landed := s.landedReviewRoots(sessionID, ready)
	unlanded := make([]string, 0, len(roots))
	for _, root := range roots {
		if !slices.Contains(landed, root) {
			unlanded = append(unlanded, root)
		}
	}
	if refusal := s.CheckinRefusal(sessionID, unlanded); refusal != nil {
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
	s.openReview(sessionID, ready, preparation.Cancel, preparation.Reply, landed)
}

// openReview opens a review that may open: allocates it, writes its durable
// marker, and holds its roots from here on. landed names the captured roots
// whose landing reset is overlaid into the persisted row and applied to
// owner.Part once the write succeeds.
func (s *HostState) openReview(sessionID string, prepared Prepared, cancel *async.CancellationToken, reply *async.OneshotSender[async.Result[any]], landed []string) {
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	epoch := s.NextEpoch
	accepted := AcceptedReview(prepared.Captured)
	fail := func(what string, err error) {
		s.Publish(sessionID)
		reply.Send(async.Result[any]{Err: StartRefusal(fmt.Sprintf("%s: %v", what, err))})
		prepared.release()
	}
	reviewID, err := core.NewCommandID("review-group")
	if err != nil {
		fail("could not allocate review id", err)
		return
	}
	seed := prepared.Seed
	seed.Declined = []core.ReviewOverride{}
	var previousHeads map[string]string
	if owner, held := s.ReviewState[sessionID]; held {
		for _, delta := range prepared.Captured {
			if slices.Contains(landed, delta.Root) {
				continue
			}
			chain, ok := owner.Part.ReviewChains[delta.Root]
			if ok && chain.Round > 0 && chain.LastHeadCommit != nil && *chain.LastHeadCommit != "" && (delta.BaseCommit == nil || *chain.LastHeadCommit != *delta.BaseCommit) && (delta.HeadCommit == nil || *chain.LastHeadCommit != *delta.HeadCommit) {
				if previousHeads == nil {
					previousHeads = make(map[string]string)
				}
				previousHeads[delta.Root] = *chain.LastHeadCommit
			}
		}
		effective := core.TurnReviewState{DeclinedFindings: cloneDeclined(owner.Part.DeclinedFindings)}
		effective.AdvanceReviewBases(landed)
		for index := range effective.DeclinedFindings {
			entry := &effective.DeclinedFindings[index]
			if slices.ContainsFunc(prepared.Captured, func(delta core.RepoDelta) bool { return entry.Covers(delta.Root) }) {
				seed.Declined = append(seed.Declined, entry.ReviewOverride)
			}
		}
	}
	seed.PreviousHeads = previousHeads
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
			fail("could not allocate reviewer request", err)
			return
		}
		registrations = append(registrations, core.ReviewerRegistration{Role: role.Role, RequestKey: requestKey})
	}
	if prepared.BriefWriter != nil {
		requestKey, err := core.NewCommandID("reviewer-child")
		if err != nil {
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
		Landed:   landed,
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
			s.Fail(key, l10n.Msg("%s", result))
		} else {
			s.Run(key, requests)
		}
	case PersistenceCompletionLaunchChild:
		if result != nil {
			if slot, held := s.Reviews[key]; held {
				s.RoleFailed(sessionID, slot.Epoch, completion.Role, nil, l10n.Msg("%s", result))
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
		if result == nil && len(pending.Landed) > 0 {
			if owner, held := s.ReviewState[sessionID]; held {
				owner.Part.AdvanceReviewBases(pending.Landed)
			}
			s.MovedBase(sessionID)
		}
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
			// Another review's save queued meanwhile listed this one (and its
			// overlaid landing reset). Removing pending above restores the
			// live state in the repair save.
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
			RetryDelay: s.initialRetryDelay(),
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
		var notice l10n.Message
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
			// The worker wrote the warning, in English.
			s.RecordNotice(sessionID, l10n.Msg("%s", warning))
		}
		s.Publish(sessionID)
	}
}
