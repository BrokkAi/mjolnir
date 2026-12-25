package daemon

import (
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// prioritySources are the per-session maps the cached Priority sessions were
// last brought up to date with.
type prioritySources struct {
	records    core.SnapshotMap[string, core.SessionRecord]
	moves      core.SnapshotMap[string, core.MoveOperation]
	subagents  core.SnapshotMap[string, core.SubagentMetadata]
	attention  core.SnapshotMap[string, core.SessionAttention]
	dismissals core.SnapshotMap[string, core.NotificationDismissal]
	verdicts   core.SnapshotMap[string, wiretypes.SessionVerdict]
}

// projectPriority constructs both views from the same runtime publication.
// Session inputs are kept between publications and rebuilt only for sessions
// whose records or other per-session facts changed; cards, forms and the feed
// are read whole each time, so every ordered Activity transition in the feed
// reaches the projection.
func (h *runtimeHistory) projectPriority(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) {
	in := core.PriorityProjectionInput{Incarnation: h.incarnation, Feed: feed, RecordedSeq: h.recordedSeq}
	for _, f := range p.ActivityForms {
		if p.LiveFormSessions.ContainsKey(f.SessionID) && p.LiveFormSessions.ContainsKey(f.Holder) {
			in.Forms = append(in.Forms, f)
		}
	}
	tails := h.updatePriorityTailRevisions(p, feed)
	h.refreshPrioritySessions(p, tails)
	in.Sessions = h.prioritySessions
	// Use the same deck that delivers full card bodies to clients.
	for _, card := range p.DecisionCards.All() {
		in.Cards = append(in.Cards, *card)
	}
	decisions, activity := core.ProjectPriority(in)
	oldD, oldA := h.full.PriorityNotifications, h.full.PriorityActivity
	if oldD != nil {
		decisions.Revision = oldD.Revision
	}
	if oldA != nil {
		activity.Revision = oldA.Revision
	}
	if oldD != nil && reflect.DeepEqual(oldD, &decisions) {
		p.PriorityNotifications = oldD
	} else {
		h.priorityNotificationsRev++
		decisions.Revision = h.priorityNotificationsRev
		p.PriorityNotifications = &decisions
	}
	if oldA != nil && reflect.DeepEqual(oldA, &activity) {
		p.PriorityActivity = oldA
	} else {
		h.priorityActivityRev++
		activity.Revision = h.priorityActivityRev
		p.PriorityActivity = &activity
	}
}

// recordedSeq is the sequence Activity recorded event at, including an event
// that has left the recent window or whose session is muted. It is 0 until the
// Activity writer commits the event.
func (h *runtimeHistory) recordedSeq(event core.ActivityFeedEntry) uint64 {
	row, ok := h.activityRows[activityKey(event)]
	if !ok || replacedActivity(row, store.ActivityRow{ActivityFeedEntry: event}) {
		return 0
	}
	return row.Seq
}

// refreshPrioritySessions rebuilds the cached Priority input of each session
// whose facts changed since the last projection, plus the sessions in dirty.
func (h *runtimeHistory) refreshPrioritySessions(p *wiretypes.RuntimeProjection, dirty map[string]struct{}) {
	if h.prioritySessions == nil {
		h.prioritySessions = map[string]core.PriorityProjectionSession{}
	}
	before := h.prioritySources
	markPriorityChanges(dirty, before.records, p.Records)
	markPriorityChanges(dirty, before.moves, p.Moves)
	markPriorityChanges(dirty, before.subagents, p.Subagents)
	markPriorityChanges(dirty, before.attention, p.Metadata.SessionAttention)
	markPriorityChanges(dirty, before.dismissals, p.Metadata.NotificationDismissals)
	markPriorityChanges(dirty, before.verdicts, p.Verdicts)
	for id := range dirty {
		record := p.Records.GetShared(id)
		if record == nil {
			delete(h.prioritySessions, id)
			continue
		}
		visible := core.DecisionSessionVisible(record.State, record.Archived)
		if record.State == core.SessionStateStopped {
			move := p.Moves.GetShared(id)
			visible = move != nil && move.RetainsStoppedSession(record.LifecycleGenerationPinned) && !record.Archived
		}
		s := core.PriorityProjectionSession{Record: *record, DecisionVisible: visible, IsSubagent: p.Subagents.ContainsKey(id)}
		if attention := p.Metadata.SessionAttention.GetShared(id); attention != nil {
			s.Attention = *attention
		}
		s.FailureGen, _ = currentFailureGeneration(p, id)
		if verdict := p.Verdicts.GetShared(id); verdict != nil {
			// verdict.WorkComplete already enforces CanShowWorkComplete, SubtreeIdle, unmuted,
			// non-subagent, and non-blocked attention while remaining present when
			// only WorkCompleteIgnored is set (so Activity stays live).
			s.WorkComplete = verdict.WorkComplete
			s.LiveWorkComplete = verdict.WorkComplete
		}
		// The tail cache updates this map in place, so the session keeps
		// reading current revisions until its cache entry is replaced.
		if cached, ok := h.priorityTailRevs[id]; ok {
			s.ContentRevisions = cached.revs
		}
		h.prioritySessions[id] = s
	}
	h.prioritySources = prioritySources{
		records:    p.Records,
		moves:      p.Moves,
		subagents:  p.Subagents,
		attention:  p.Metadata.SessionAttention,
		dismissals: p.Metadata.NotificationDismissals,
		verdicts:   p.Verdicts,
	}
}

// markPriorityChanges adds every session whose entry differs between before
// and after. Changes already skips entries the two maps share; any other entry
// is rebuilt, which costs less than comparing it.
func markPriorityChanges[V any](dirty map[string]struct{}, before, after core.SnapshotMap[string, V]) {
	for id := range before.Changes(after, func(*V, *V) bool { return false }) {
		dirty[id] = struct{}{}
	}
}

// updatePriorityTailRevisions follows only tails referenced by Priority. It
// returns the sessions whose revision map was created or dropped.
func (h *runtimeHistory) updatePriorityTailRevisions(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) map[string]struct{} {
	replaced := map[string]struct{}{}
	referenced := map[string]struct{}{}
	if feed != nil {
		for e := range feed.References() {
			if e.ReplyID != "" {
				referenced[e.SessionID] = struct{}{}
				continue
			}
			if e.Completion != nil {
				if msg, ok := e.Completion.Message.(core.EntryMessageFound); ok && msg.Value != "" {
					referenced[e.SessionID] = struct{}{}
				}
			}
		}
	}
	for id, verdict := range p.Verdicts.All() {
		if verdict.WorkComplete != nil && verdict.WorkComplete.ReplyID != "" {
			referenced[id] = struct{}{}
		}
	}
	if h.priorityTailRevs == nil {
		h.priorityTailRevs = map[string]priorityTailRevCache{}
	}
	for id := range h.priorityTailRevs {
		if _, ok := referenced[id]; !ok || p.Transcripts.GetShared(id) == nil {
			delete(h.priorityTailRevs, id)
			replaced[id] = struct{}{}
		}
	}
	for id := range referenced {
		tail := p.Transcripts.GetShared(id)
		if tail == nil {
			continue
		}
		cached, ok := h.priorityTailRevs[id]
		if !ok {
			cached.revs = map[string]uint64{}
			replaced[id] = struct{}{}
		}
		var removed []string
		var changed []*core.TranscriptItem
		for key, item := range cached.items.Changes(tail.Items, func(a, b **core.TranscriptItem) bool { return *a == *b }) {
			if old := cached.items.GetShared(key); old != nil && *old != nil {
				removed = append(removed, (*old).StableID)
			}
			if item != nil && *item != nil {
				changed = append(changed, *item)
			}
		}
		for _, id := range removed {
			delete(cached.revs, id)
		}
		for _, item := range changed {
			if item.LatestContentEventOrdinal != nil {
				cached.revs[item.StableID] = *item.LatestContentEventOrdinal
			}
		}
		cached.items = tail.Items
		h.priorityTailRevs[id] = cached
	}
	return replaced
}
