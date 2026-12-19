package daemon

import (
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// projectPriority constructs both views from the same runtime publication.
func (h *runtimeHistory) projectPriority(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) {
	in := core.PriorityProjectionInput{Incarnation: h.incarnation, Sessions: make(map[string]core.PriorityProjectionSession), Feed: feed}
	for _, f := range p.ActivityForms {
		if p.LiveFormSessions.ContainsKey(f.SessionID) && p.LiveFormSessions.ContainsKey(f.Holder) {
			in.Forms = append(in.Forms, f)
		}
	}
	h.updatePriorityTailRevisions(p, feed)
	// Use the same deck that delivers full card bodies to clients.
	for _, card := range p.DecisionCards.All() {
		in.Cards = append(in.Cards, *card)
	}
	for id, record := range p.Records.All() {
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
			// verdict.WorkComplete already enforces Running, SubtreeIdle, unmuted,
			// non-subagent, and non-blocked attention while remaining present when
			// only WorkCompleteIgnored is set (so Activity stays live).
			s.WorkComplete = verdict.WorkComplete
			s.LiveWorkComplete = verdict.WorkComplete
		}
		if cached, ok := h.priorityTailRevs[id]; ok {
			s.ContentRevisions = cached.revs
		}
		in.Sessions[id] = s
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

// updatePriorityTailRevisions follows only tails referenced by Priority.
func (h *runtimeHistory) updatePriorityTailRevisions(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) {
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
}
