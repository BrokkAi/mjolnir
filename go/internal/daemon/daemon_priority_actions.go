package daemon

import (
	"context"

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
	if err := r.dismissPriorityFollowUp(ctx, req.SessionID, req.ItemID); err != nil {
		return core.PriorityActionResult{}, err
	}
	return r.priorityActionResult()
}

func (r *RuntimeState) dismissPriorityFollowUp(ctx context.Context, sessionID, itemID string) error {
	kind, id, ordinal, ok := core.ParsePriorityFollowUpSubject(sessionID, itemID)
	if !ok {
		return core.RefusalUnusablef("invalid priority item")
	}

	if kind == "reply" {
		_, err := r.editActivity(nil, func(after *store.ActivityState) error {
			if after.DismissedReplies == nil {
				after.DismissedReplies = map[string]map[string]struct{}{}
			}
			if after.DismissedReplies[sessionID] == nil {
				after.DismissedReplies[sessionID] = map[string]struct{}{}
			}
			_, exists := after.DismissedReplies[sessionID][id]
			after.DismissedReplies[sessionID][id] = struct{}{}
			changed := !exists
			for key, row := range after.Rows {
				if row.SessionID != sessionID || !pendingAnswer(row) {
					continue
				}
				if msg, ok := row.Completion.Message.(core.EntryMessageFound); ok && msg.Value == id {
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
		return err
	}
	if kind == "answer" {
		_, err := r.editActivity(nil, func(after *store.ActivityState) error {
			changed := false
			for key, row := range after.Rows {
				if row.SessionID == sessionID && pendingAnswer(row) && row.Completion.CompletedOrdinal == ordinal {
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
		return err
	}
	changed, err := blocking(ctx, func() (bool, error) { return store.DismissWorkComplete(sessionID, id, core.EpochMillis()) })
	if err != nil {
		return err
	}
	if changed {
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
	if history.full.PriorityNotifications != nil {
		result.NotificationsRevision = history.full.PriorityNotifications.Revision
	}
	if history.full.PriorityActivity != nil {
		result.ActivityRevision = history.full.PriorityActivity.Revision
	}
	return result, nil
}
