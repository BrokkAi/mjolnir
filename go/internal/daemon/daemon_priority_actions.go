package daemon

import (
	"context"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// priorityAction identifies follow-ups by their durable subject, so a replay
// cannot dismiss a newer episode or an unrelated answer.
func (r *RuntimeState) priorityAction(ctx context.Context, req core.PriorityActionRequest) (core.PriorityActionResult, error) {
	if req.SessionID == "" || req.ItemID == "" {
		return core.PriorityActionResult{}, core.RefusalUnusablef("session and item are required")
	}
	var err error
	switch req.Action {
	case core.PriorityActionAcknowledgeWork:
		if req.EpisodeID == "" {
			return core.PriorityActionResult{}, core.RefusalUnusablef("episode is required")
		}
		err = r.dismissPriorityWork(ctx, req.SessionID, req.EpisodeID)
	case core.PriorityActionDismiss:
		err = r.dismissPriorityFollowUp(ctx, req.SessionID, req.ItemID)
	default:
		return core.PriorityActionResult{}, core.RefusalUnusablef("invalid priority action")
	}
	if err != nil {
		return core.PriorityActionResult{}, err
	}

	// The dismissal is saved. If we cannot project it, zero revisions tell
	// clients there is no marker to wait for on either feed.
	result := core.PriorityActionResult{Incarnation: r.activity.incarnation}
	view, err := r.runtimePublication()
	if err != nil {
		slog.Warn("could not refresh priority views after a dismissal", "session_id", req.SessionID, "error", err)
		return result, nil
	}
	if notifications := view.PriorityNotifications; notifications != nil {
		if notifications.Incarnation != "" {
			result.Incarnation = notifications.Incarnation
		}
		result.NotificationsRevision = notifications.Revision
	}
	if activity := view.PriorityActivity; activity != nil {
		if activity.Incarnation != "" {
			result.Incarnation = activity.Incarnation
		}
		result.ActivityRevision = activity.Revision
	}
	return result, nil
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
	return r.dismissPriorityWork(ctx, sessionID, id)
}

func (r *RuntimeState) dismissPriorityWork(ctx context.Context, sessionID, episodeID string) error {
	changed, err := blocking(ctx, func() (bool, error) {
		return store.DismissWorkComplete(sessionID, episodeID, core.EpochMillis())
	})
	if err == nil && changed {
		r.publishRevision()
	}
	return err
}
