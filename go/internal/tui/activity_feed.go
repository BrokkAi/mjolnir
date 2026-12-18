package tui

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func (d *DashboardState) SetActivityFeed(feed *core.ActivityFeed) bool {
	q := &d.activity
	reset := q.feed != nil && (feed == nil || feed.Incarnation != q.feed.Incarnation || feed.HighWaterSeq < q.feed.HighWaterSeq)
	if reset {
		q.optimistic, q.drawn = 0, 0
	}
	q.feed = feed
	return reset
}

func (d *DashboardState) ActivityIncarnation() string {
	if d.activity.feed == nil {
		return ""
	}
	return d.activity.feed.Incarnation
}

func (d *DashboardState) TakeDrawnActivity() uint64 {
	q := &d.activity
	through := q.drawn
	q.drawn = 0
	if q.feed == nil || through <= max(q.feed.ReadThroughSeq, q.optimistic) {
		return 0
	}
	return through
}

func (d *DashboardState) SetActivityReadPending(through uint64) {
	d.activity.optimistic = through
}

// The live deck supplies interactive payloads. A completion is independent
// of its worker once retained and uses the normal lazy transcript reader.
func (d *DashboardState) daemonActivityDeck(live map[priorityCardKey]NotificationEntry) []NotificationEntry {
	refs := d.activity.feed.Entries
	result := make([]NotificationEntry, 0, len(refs))
	for _, ref := range refs {
		id := ref.SessionID
		key := priorityCardKey{sessionID: id}
		history := func() {
			if session := d.state.Get().Sessions.GetShared(id); session != nil && (!session.NotificationsIgnored || ref.ReviewCheckin) {
				entry := d.sessionNotificationEntry(session, AttentionLevelIdle, nil, nil)
				entry.activitySeq = ref.Seq
				entry.history = &ref
				if ref.Kind != core.ActivityDecision {
					entry.event = priorityEventKey{kind: priorityEventHistory, ordinal: ref.Seq}
				}
				entry.recency = uint64(max(ref.CreatedAtMs, 0))
				result = append(result, *entry)
			}
		}
		if ref.Historical {
			history()
			continue
		}
		switch ref.Kind {
		case core.ActivityResponse:
			history()
			continue
		case core.ActivityLaunch:
			continue // only browsers receive the launch alert
		case core.ActivityDecision:
			key.decisionID = ref.DecisionID
		case core.ActivityWorkComplete:
			key.episodeID = ref.EpisodeID
		case core.ActivityForm:
			if ref.FormMessage == nil {
				continue
			}
			source := wiretypes.CardFormSourceElicitation
			if ref.Native {
				source = wiretypes.CardFormSourceNative
			}
			form := wiretypes.CardForm{Source: source, RequestID: ref.RequestID, RaisedAtMs: ref.CreatedAtMs, Message: *ref.FormMessage}
			card := &wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput, SinceMs: ref.CreatedAtMs, Holder: &ref.Holder, Form: &form}
			if entry := d.notificationEntry(id, AttentionLevelWaiting, nil, card); entry != nil {
				entry.activitySeq = ref.Seq
				entry.event = priorityEventKey{kind: priorityEventForm, holder: ref.Holder, requestID: ref.RequestID, raisedAtMs: ref.CreatedAtMs}
				entry.unstamped = ref.CreatedAtMs <= 0
				result = append(result, *entry)
			}
			continue
		case core.ActivityFailure:
			episode, ok := d.notifications.failureEpisodes[id]
			attention, _ := d.servedAttention.Get().Get(id)
			var generation uint64
			if episode.event.kind == priorityEventRecordedFailure {
				generation = episode.event.ordinal
			}
			if !ok || attention != ref.FailureAttention || generation != ref.FailureGen {
				history()
				continue
			}
			key.event = episode.event
		case core.ActivityCompletion:
			if entry := d.completionEntry(ref, nil); entry != nil {
				result = append(result, *entry)
			}
			continue
		}
		if entry, ok := live[key]; ok {
			entry.activitySeq = ref.Seq
			result = append(result, entry)
		} else {
			history()
		}
	}
	return result
}

func (d *DashboardState) completionEntry(ref core.ActivityFeedEntry, target core.NotificationDismissal) *NotificationEntry {
	if ref.Completion == nil {
		return nil
	}
	card := &wiretypes.NotificationCard{Badge: core.NotificationKindImportant, SinceMs: ref.CreatedAtMs, Entries: []core.NotificationStackEntry{*ref.Completion}}
	entry := d.notificationEntry(ref.SessionID, AttentionLevelImportant, target, card)
	if entry != nil {
		entry.activitySeq = ref.Seq
		entry.answer = ref.Completion.Relevance != nil && ref.Completion.Relevance.Answer
		entry.event = priorityEventKey{kind: priorityEventCompletion, ordinal: ref.Completion.CompletedOrdinal}
		entry.unstamped = ref.CreatedAtMs <= 0
	}
	return entry
}

func (d *DashboardState) pendingAnswers() []NotificationEntry {
	var entries []NotificationEntry
	if feed := d.activity.feed; feed != nil {
		for _, ref := range feed.Answers {
			target := core.NotificationDismissalAnswer{CompletedOrdinal: ref.Completion.CompletedOrdinal}
			if entry := d.completionEntry(ref, target); entry != nil && d.entryIsDecision(entry) {
				entries = append(entries, *entry)
			}
		}
	}
	return entries
}
