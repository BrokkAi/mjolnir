package daemon

import (
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// projectPriority constructs both views from the same runtime publication.
func (h *runtimeHistory) projectPriority(p *wiretypes.RuntimeProjection) {
	in := core.PriorityProjectionInput{Incarnation: h.incarnation, Sessions: make(map[string]core.PriorityProjectionSession), Feed: p.ActivityFeed, Forms: p.ActivityForms}
	// Raw cards retain stopped sessions in an active move; session visibility is
	// decided below from the same captured move and record.
	for _, card := range p.ActivityOpenCards.All() {
		in.Cards = append(in.Cards, *card)
	}
	for id, record := range p.Records.All() {
		visible := core.DecisionSessionVisible(record.State, record.Archived) && record.State != core.SessionStateStopped
		if move := p.Moves.GetShared(id); move != nil && move.RetainsStoppedSession(record.LifecycleGenerationPinned) && !record.Archived {
			visible = true
		}
		s := core.PriorityProjectionSession{Record: *record, DecisionVisible: visible, IsSubagent: p.Subagents.ContainsKey(id), ContentRevisions: map[string]uint64{}}
		if attention := p.Metadata.SessionAttention.GetShared(id); attention != nil {
			s.Attention = *attention
		}
		if verdict := p.Verdicts.GetShared(id); verdict != nil {
			// verdict.WorkComplete already enforces Running, SubtreeIdle, unmuted,
			// non-subagent, and non-blocked attention while remaining present when
			// only WorkCompleteIgnored is set (so Activity stays live).
			s.WorkComplete = verdict.WorkComplete
			s.LiveWorkComplete = verdict.WorkComplete
		}
		if tail := p.Transcripts.GetShared(id); tail != nil {
			for _, item := range tail.Items.All() {
				if *item != nil && (*item).LatestContentEventOrdinal != nil {
					s.ContentRevisions[(*item).StableID] = *(*item).LatestContentEventOrdinal
				}
			}
		}
		in.Sessions[id] = s
	}
	decisions, activity := core.ProjectPriority(in)
	oldD, oldA := h.full.PriorityDecisions, h.full.PriorityActivity
	if oldD != nil {
		decisions.Revision = oldD.Revision
	}
	if oldA != nil {
		activity.Revision = oldA.Revision
	}
	if oldD != nil && reflect.DeepEqual(oldD, &decisions) {
		p.PriorityDecisions = oldD
	} else {
		h.priorityDecisionsRev++
		decisions.Revision = h.priorityDecisionsRev
		p.PriorityDecisions = &decisions
	}
	if oldA != nil && reflect.DeepEqual(oldA, &activity) {
		p.PriorityActivity = oldA
	} else {
		h.priorityActivityRev++
		activity.Revision = h.priorityActivityRev
		p.PriorityActivity = &activity
	}
}
