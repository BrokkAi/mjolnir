package daemon

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// priorityAction identifies follow-ups by their durable subject, so a replay
// cannot dismiss a newer episode or an unrelated answer.
func (r *RuntimeState) priorityAction(ctx context.Context, req core.PriorityActionRequest) (core.PriorityActionResult, error) {
	if req.SessionID == "" || req.ItemID == "" {
		return core.PriorityActionResult{}, core.RefusalUnusablef("session and item are required")
	}
	if req.Action == core.PriorityActionAcknowledgeWork {
		if req.EpisodeID == "" {
			return core.PriorityActionResult{}, core.RefusalUnusablef("episode is required")
		}
		changed, err := blocking(ctx, func() (bool, error) {
			return store.DismissWorkComplete(req.SessionID, req.EpisodeID, core.EpochMillis())
		})
		if err != nil {
			return core.PriorityActionResult{}, err
		}
		if changed {
			r.publishRevision()
		}
		return r.priorityActionResult()
	}
	if req.Action != core.PriorityActionDismiss {
		return core.PriorityActionResult{}, core.RefusalUnusablef("invalid priority action")
	}
	kind, id, ordinal, ok := core.ParsePriorityFollowUpSubject(req.SessionID, req.ItemID)
	if !ok {
		return core.PriorityActionResult{}, core.RefusalUnusablef("invalid priority item")
	}

	if kind == "reply" {
		if err := r.dismissPriorityReply(ctx, req.SessionID, id); err != nil {
			return core.PriorityActionResult{}, err
		}
	} else if kind == "answer" {
		_, err := r.editActivity(nil, func(after *store.ActivityState) error {
			changed := false
			for key, row := range after.Rows {
				if row.SessionID == req.SessionID && pendingAnswer(row) && row.Completion.CompletedOrdinal == ordinal {
					row.AnswerDismissed = true
					after.Rows[key] = row
					changed = true
				}
			}
			if changed {
				advanceActivity(after, 0)
			}
			return nil
		})
		if err != nil {
			return core.PriorityActionResult{}, err
		}
	} else if kind == "turn" {
		changed, err := blocking(ctx, func() (bool, error) { return store.DismissWorkComplete(req.SessionID, id, core.EpochMillis()) })
		if err != nil {
			return core.PriorityActionResult{}, err
		}
		if changed {
			r.publishRevision()
		}
	}
	return r.priorityActionResult()
}

// dismissPriorityReply publishes the Activity state and work-complete revision together.
func (r *RuntimeState) dismissPriorityReply(ctx context.Context, sessionID, replyID string) error {
	o := &r.activity
	o.mu.Lock()
	defer o.mu.Unlock()
	current := o.current.Load()
	if current == nil {
		return fmt.Errorf("Activity unavailable")
	}
	before := current.state
	after := cloneActivityState(before)
	if after.DismissedReplies == nil {
		after.DismissedReplies = map[string]map[string]struct{}{}
	}
	if after.DismissedReplies[sessionID] == nil {
		after.DismissedReplies[sessionID] = map[string]struct{}{}
	}
	after.DismissedReplies[sessionID][replyID] = struct{}{}
	for key, row := range after.Rows {
		if row.SessionID != sessionID || row.Kind != core.ActivityCompletion || row.Completion == nil {
			continue
		}
		if msg, ok := row.Completion.Message.(core.EntryMessageFound); ok && msg.Value == replyID {
			row.AnswerDismissed = true
			after.Rows[key] = row
		}
	}
	var changedState *store.ActivityState
	var publication *activityPublication
	if !reflect.DeepEqual(before, &after) {
		advanceActivity(&after, 0)
		after.Revision++
		changedState = &after
		publication = o.buildPublication(&after)
	}
	done := make(chan struct{})
	var finishOnce sync.Once
	finishGate := func() {
		finishOnce.Do(func() {
			r.prioritySnapshotMu.Lock()
			if r.priorityCommitDone == done {
				r.priorityCommitDone = nil
			}
			r.prioritySnapshotMu.Unlock()
			close(done)
		})
	}
	r.prioritySnapshotMu.Lock()
	r.priorityCommitSeq++
	r.priorityCommitDone = done
	r.prioritySnapshotMu.Unlock()
	defer finishGate()
	// Once accepted, the write must settle before its gate and Activity lock are released.
	changed, err := blocking(context.WithoutCancel(ctx), func() (bool, error) {
		return store.DismissPriorityReply(before, changedState, sessionID, replyID, core.EpochMillis(), func(workChanged bool) {
			r.prioritySnapshotMu.Lock()
			if publication != nil {
				o.current.Store(publication)
			}
			if workChanged {
				store.BumpDecisionCardsWriteRevision()
			}
			if r.priorityCommitDone == done {
				r.priorityCommitDone = nil
			}
			r.prioritySnapshotMu.Unlock()
			finishGate()
		})
	})
	finishGate()
	if err != nil {
		return err
	}
	if publication != nil || changed {
		r.publishRevision()
	}
	return nil
}

func (r *RuntimeState) priorityActionResult() (core.PriorityActionResult, error) {
	if _, err := r.captureRuntime(); err != nil {
		return core.PriorityActionResult{}, err
	}
	history := r.feed.Lock()
	defer r.feed.Unlock()
	result := core.PriorityActionResult{Incarnation: history.incarnation}
	if history.full.PriorityDecisions != nil {
		result.DecisionsRevision = history.full.PriorityDecisions.Revision
	}
	if history.full.PriorityActivity != nil {
		result.ActivityRevision = history.full.PriorityActivity.Revision
	}
	return result, nil
}
