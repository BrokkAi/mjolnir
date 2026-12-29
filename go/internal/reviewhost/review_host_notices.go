// Port of mj-review-host/src/review_host/notices.rs.

package reviewhost

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// RecordNotice puts one controller-authored line into the session's
// conversation, so a resolution is visible on every surface rather than in
// one UI's notice bar.
func (s *HostState) RecordNotice(sessionID string, words l10n.Message) {
	control := s.Control
	ctx := s.taskContext()
	spawnTask("record review notice", func() {
		recorded := func() error {
			handle, err := control.Session(ctx, sessionID)
			if err != nil {
				return err
			}
			commandID, err := core.NewCommandID("turn-review-notice")
			if err != nil {
				return err
			}
			_, err = handle.Submit(ctx, commandID, core.RecordNoticeOf(words))
			return err
		}()
		// The conversation line is a courtesy; a relay that refuses it has
		// not damaged the review.
		if recorded != nil {
			slog.Debug("could not record a review notice in the conversation", "session_id", sessionID, "error", recorded)
		}
	})
}

// ReviewStep runs one reviewer action for the default role and feeds its
// outcome back to the review that asked for it.
func (s *HostState) ReviewStep(key ReviewKey, action client.ReviewerAction, intoStep func(async.Result[client.ReviewerOutcome]) ReviewStep) {
	slot, found := s.Reviews[key]
	if !found {
		return
	}
	epoch := slot.Epoch
	owner := key.SessionID
	s.SpawnReviewer(owner, nil, action, func(outcome async.Result[client.ReviewerOutcome]) HostEvent {
		return HostEventStep{SessionID: owner, Epoch: epoch, Step: intoStep(outcome)}
	})
}

// SpawnReviewer runs one reviewer action and hands its outcome to intoEvent,
// which returns the event to send the host, or nil for none.
func (s *HostState) SpawnReviewer(sessionID string, role *string, action client.ReviewerAction, intoEvent func(async.Result[client.ReviewerOutcome]) HostEvent) {
	control := s.Control
	events := s.Events
	ctx := s.taskContext()
	spawnTask("reviewer action", func() {
		outcome, err := ReviewerAction(ctx, control, sessionID, role, action)
		if event := intoEvent(async.Result[client.ReviewerOutcome]{Value: outcome, Err: err}); event != nil {
			_ = events.Send(event)
		}
	})
}

// Publish republishes what surfaces read: one view for each of the session's
// open reviews, and a placeholder for each preparation and operation in
// flight. Called after every state change, so a snapshot poll and a phone
// request see the same reviews.
func (s *HostState) Publish(sessionID string) {
	next := map[string]wiretypes.RuntimeReviewView{}
	for _, key := range sortedKeys(s.Reviews) {
		if key.SessionID != sessionID {
			continue
		}
		slot := s.Reviews[key]
		view := slot.View(sessionID, key.ReviewID)
		if group := slot.Open.ActiveGroup; group != nil {
			for _, registration := range group.Registrations {
				if registration.ChildSessionID == nil {
					continue
				}
				child := *registration.ChildSessionID
				watch, watched := s.Sessions[child]
				if !watched || watch.Materialized == nil {
					continue
				}
				for _, request := range watch.Materialized.PendingElicitations {
					if !core.IsPlanReviewID(request.ID) {
						view.Questions = append(view.Questions, wiretypes.ReviewerQuestion{Role: child, Request: request})
					}
				}
			}
		}
		next[key.ReviewID] = view
	}
	// A placeholder sorts after every review (`~` follows the letters), so
	// a surface that shows one view per session shows a real review first.
	placeholder := func(status l10n.Message) wiretypes.RuntimeReviewView {
		return wiretypes.RuntimeReviewView{
			SessionID:   sessionID,
			Phase:       core.TurnReviewPhaseLaunchingReviewer{},
			Status:      status.English(),
			StatusWords: &status,
		}
	}
	for request, preparation := range s.Preparations {
		if preparation.SessionID == sessionID {
			next[fmt.Sprintf("~preparing-%d", request)] = placeholder(l10n.Msg("Preparing reviewer…"))
		}
	}
	for operation, held := range s.Operations {
		if held.SessionID == sessionID {
			next[fmt.Sprintf("~operation-%d", operation)] = placeholder(l10n.Msg("Overriding review…"))
		}
	}
	changed := s.Shared.updateViews(sessionID, next)
	if changed {
		s.notifyChanged()
	}
}

func (s *HostState) notifyChanged() {
	if s != nil && s.Shared != nil && s.Shared.Changed != nil {
		s.Shared.Changed()
	}
}

func (s *HostState) notifySettled() {
	if s != nil && s.Shared != nil && s.Shared.Settled != nil {
		s.Shared.Settled()
	}
}

// updateViews makes the session's published views exactly next, and reports
// whether anything changed.
func (h *HostShared) updateViews(sessionID string, next map[string]wiretypes.RuntimeReviewView) bool {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	changed := false
	for key := range h.Views {
		if _, kept := next[key.ReviewKey]; key.SessionID == sessionID && !kept {
			delete(h.Views, key)
			changed = true
		}
	}
	for id, view := range next {
		key := ViewKey{SessionID: sessionID, ReviewKey: id}
		if existing, held := h.Views[key]; !held || !reflect.DeepEqual(existing, view) {
			h.Views[key] = view
			changed = true
		}
	}
	return changed
}

// Shutdown stops the host's work and drains the persistence lane; the error
// is why the lane did not end cleanly.
func (s *HostState) Shutdown(ctx context.Context) error {
	// The child index and its durable close intent survive this host.
	// Never hold daemon handoff for a retry or an unavailable worker.
	s.ChildClosures.Shutdown()
	clear(s.ChildClosureOwners)
	// Events that waited for a session's state will not run.
	waitingSessions := slices.Sorted(maps.Keys(s.Loading))
	for _, sessionID := range waitingSessions {
		for _, event := range s.Loading[sessionID] {
			refuseShuttingDown(event)
		}
		delete(s.Loading, sessionID)
	}
	for _, id := range slices.Sorted(maps.Keys(s.deferredPushes)) {
		for _, event := range s.deferredPushes[id] {
			refuseShuttingDown(event)
		}
		delete(s.deferredPushes, id)
	}
	clear(s.settlementHolds)
	for id, pending := range s.PendingDeliveries {
		for _, event := range pending.Events {
			refuseShuttingDown(event)
		}
		delete(s.PendingDeliveries, id)
	}
	// Worker requests are repeatable user operations. Stop waiting during
	// handoff; the persistence lane still drains each accepted local save.
	for _, operation := range s.Operations {
		operation.Abort()
	}
	operations := s.Operations
	s.Operations = map[uint64]*Operation{}
	for _, id := range slices.Sorted(maps.Keys(operations)) {
		operation := operations[id]
		if _, err := operation.Task.Join(ctx); err != nil {
			slog.Warn("push review operation task stopped during shutdown", "error", err)
		}
		response, pending, err := operation.Result.TryRecv()
		if pending || err != nil {
			response = async.Result[any]{Err: StartRefusal("push review operation stopped during shutdown; repeat the request after restart. The worker may already have applied it")}
		}
		operation.Reply.Send(response)
	}
	sessionIDs := map[string]struct{}{}
	for _, preparation := range s.Preparations {
		sessionIDs[preparation.SessionID] = struct{}{}
	}
	for key := range s.Reviews {
		sessionIDs[key.SessionID] = struct{}{}
	}
	sortedSessions := slices.Sorted(maps.Keys(sessionIDs))
	// The stored rows to leave behind, composed while the pending reviews
	// are still listed: a review whose marker was queued stays restorable.
	type row struct {
		sessionID string
		state     core.TurnReviewState
	}
	var rows []row
	for _, sessionID := range sortedSessions {
		interrupted := false
		for _, preparation := range s.Preparations {
			if preparation.SessionID == sessionID {
				interrupted = true
			}
		}
		listed := false
		for key, slot := range s.Reviews {
			if key.SessionID == sessionID && !slot.LeavingRow && !slot.Finishing {
				listed = true
			}
		}
		if !interrupted && !listed {
			continue
		}
		state, err := s.Compose(sessionID)
		if err != nil {
			slog.Warn("could not compose review shutdown persistence", "session_id", sessionID, "error", err)
			continue
		}
		// A review still preparing has no state row of its own yet. The
		// marker lets the next daemon's startup sweep report it like any
		// other interrupted review.
		if interrupted {
			marker := "review-preparing"
			state.OpenReviews = append(state.OpenReviews, core.OpenReview{Active: &marker})
		}
		rows = append(rows, row{sessionID, state})
	}
	pending := s.PendingOpen
	s.PendingOpen = map[ReviewKey]*PendingOpen{}
	for _, key := range sortedKeys(pending) {
		Answer(pending[key].Reply, StartRefusal("the daemon is shutting down"))
		pending[key].release()
	}

	// Take the lane once and use that single sender for every final write.
	// No sender may survive the join below or the receiver can never observe
	// EOF.
	for _, slot := range s.Reviews {
		// Recording is recoverable from the saved terminal snapshot. Stop
		// waiting for the worker during daemon shutdown.
		slot.Delivery.Cancel()
		Answer(slot.StartReply, StartRefusal("the daemon is shutting down"))
		slot.StartReply = nil
	}
	lane := s.Persistence
	s.Persistence = nil
	// A review open now keeps its in-flight marker. The next daemon's startup
	// sweep reads it to tell the person the review was cancelled; clearing it
	// here made the restart silent. The baseline has not advanced, so the next
	// review covers the same changes.
	for _, row := range rows {
		state := row.state
		queued := errPersistenceStopped
		if lane != nil {
			if err := lane.Send(PersistenceRequestSave{SessionID: row.sessionID, State: &state}); err == nil {
				queued = nil
			}
		}
		if queued != nil {
			slog.Warn("could not queue review shutdown persistence", "session_id", row.sessionID, "error", queued)
		}
	}
	for _, preparation := range s.Preparations {
		preparation.Cancel.Cancel()
		preparation.Reply.Drop()
	}
	s.Preparations = map[uint64]*Preparation{}
	clear(s.Closing)
	reviews := s.Reviews
	s.Reviews = map[ReviewKey]*ReviewSlot{}
	for _, slot := range reviews {
		slot.release()
	}
	for _, sessionID := range sortedSessions {
		s.Publish(sessionID)
	}

	if lane != nil {
		lane.Close()
	}
	task := s.PersistenceTask
	s.PersistenceTask = nil
	if task == nil {
		return nil
	}
	if _, err := task.Join(ctx); err != nil {
		return fmt.Errorf("review persistence lane panicked: %w", err)
	}
	return nil
}

// refuseShuttingDown answers an event that waited for a session's state, as a
// shutdown leaves it: a caller waiting for a push review is refused.
func refuseShuttingDown(event HostEvent) {
	switch event := event.(type) {
	case HostEventStartPush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal("the daemon is shutting down")})
	case HostEventOverridePush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal("the daemon is shutting down")})
	case HostEventSetPushBase:
		event.Reply.Send(async.Result[any]{Err: StartRefusal("the daemon is shutting down")})
	default:
		dropHostEvent(event)
	}
}
