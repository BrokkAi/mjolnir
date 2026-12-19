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
	if kind == "reply" || kind == "answer" {
		_, err := r.editActivity(nil, func(after *store.ActivityState) error {
			changed := false
			for key, row := range after.Rows {
				if row.SessionID != req.SessionID || !pendingAnswer(row) {
					continue
				}
				match := kind == "answer" && row.Completion.CompletedOrdinal == ordinal
				if kind == "reply" {
					message, found := row.Completion.Message.(core.EntryMessageFound)
					match = found && message.Value == id
				}
				if match {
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
	}
	if kind == "reply" || kind == "turn" {
		changed, err := blocking(ctx, func() (bool, error) {
			if kind == "reply" {
				return store.DismissWorkCompleteByReply(req.SessionID, id, core.EpochMillis())
			}
			return store.DismissWorkComplete(req.SessionID, id, core.EpochMillis())
		})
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
