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
	kind, id, ordinal, ok := core.ParsePriorityFollowUpSubject(req.SessionID, req.ItemID)
	if !ok {
		return core.PriorityActionResult{}, core.RefusalUnusablef("invalid priority item")
	}

	if kind == "reply" {
		_, err := r.editActivity(nil, func(after *store.ActivityState) error {
			if after.DismissedReplies == nil {
				after.DismissedReplies = map[string]map[string]struct{}{}
			}
			if after.DismissedReplies[req.SessionID] == nil {
				after.DismissedReplies[req.SessionID] = map[string]struct{}{}
			}
			_, exists := after.DismissedReplies[req.SessionID][id]
			after.DismissedReplies[req.SessionID][id] = struct{}{}
			changed := !exists
			for key, row := range after.Rows {
				if row.SessionID != req.SessionID || !pendingAnswer(row) {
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
		if err != nil {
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
