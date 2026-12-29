package daemon

import (
	"maps"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// prioritySources are the per-session maps the cached Priority sessions were
// last brought up to date with.
type prioritySources struct {
	incarnation   string
	feed          *core.ActivityFeed
	feedReplies   map[string]struct{}
	transcripts   core.SnapshotMap[string, wiretypes.SessionTail]
	rows          map[string]store.ActivityRow
	forms         []core.ActivityFeedEntry
	waitingForms  []core.ActivityFeedEntry
	openWork      map[string]core.WorkCompleteNotice
	cards         core.SnapshotMap[string, core.DecisionCard]
	notifications *core.PriorityNotifications
	activity      *core.PriorityActivity
	records       core.SnapshotMap[string, core.SessionRecord]
	moves         core.SnapshotMap[string, core.MoveOperation]
	subagents     core.SnapshotMap[string, core.SubagentMetadata]
	attention     core.SnapshotMap[string, core.SessionAttention]
	dismissals    core.SnapshotMap[string, core.NotificationDismissal]
	verdicts      core.SnapshotMap[string, wiretypes.SessionVerdict]
}

// projectPriority constructs both views from the same runtime publication.
// Session inputs are kept between publications and rebuilt only for sessions
// whose records or other per-session facts changed.
func (h *runtimeHistory) projectPriority(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed, committed *store.CommittedState) {
	in := core.PriorityProjectionInput{Incarnation: h.incarnation, Feed: feed, RecordedSeq: h.recordedSeq, OpenWork: p.ActivityWork}
	for _, f := range p.ActivityForms {
		if p.LiveFormSessions.ContainsKey(f.SessionID) && p.LiveFormSessions.ContainsKey(f.Holder) {
			in.Forms = append(in.Forms, f)
		} else {
			// The form its worker last reported, while its session cannot show it.
			in.WaitingForms = append(in.WaitingForms, f)
		}
	}
	in.WaitingForms = append(in.WaitingForms, h.unreportedForms(p, committed)...)
	before := h.prioritySources
	tails, revisionsChanged := h.updatePriorityTailRevisions(p, feed)
	sessionsChanged := h.refreshPrioritySessions(p, tails)
	h.prioritySources.incarnation = h.incarnation
	h.prioritySources.feed = feed
	h.prioritySources.transcripts = p.Transcripts
	h.prioritySources.rows = h.activityRows
	h.prioritySources.forms = in.Forms
	h.prioritySources.waitingForms = in.WaitingForms
	h.prioritySources.openWork = in.OpenWork
	h.prioritySources.cards = p.DecisionCards
	defer func() {
		h.prioritySources.notifications = p.PriorityNotifications
		h.prioritySources.activity = p.PriorityActivity
	}()
	// Each Activity publication owns immutable rows, including rows outside the feed.
	if !sessionsChanged && !revisionsChanged && before.notifications != nil && before.activity != nil &&
		before.notifications == h.full.PriorityNotifications && before.activity == h.full.PriorityActivity &&
		before.incarnation == h.incarnation && before.feed == feed && reflect.ValueOf(before.rows).Pointer() == reflect.ValueOf(h.activityRows).Pointer() &&
		before.cards == p.DecisionCards && reflect.DeepEqual(before.forms, in.Forms) &&
		reflect.DeepEqual(before.waitingForms, in.WaitingForms) && maps.Equal(before.openWork, in.OpenWork) {
		p.PriorityNotifications, p.PriorityActivity = before.notifications, before.activity
		return
	}
	in.Sessions = h.prioritySessions
	in.WorkCompleteIDs = h.priorityWorkCompleteIDs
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

// unreportedForms is the recorded questions of holders that have not
// reported since the daemon started, while the store still holds them
// pending. The store says whether a question waits; the Activity row gives
// back how it was shown. Native requests come from the committed native
// agents, so they never need this.
func (h *runtimeHistory) unreportedForms(p *wiretypes.RuntimeProjection, committed *store.CommittedState) []core.ActivityFeedEntry {
	if committed == nil || len(h.activityForms) == 0 {
		return nil
	}
	carried := map[string]bool{}
	for _, f := range p.ActivityForms {
		carried[activityKey(f)] = true
	}
	var forms []core.ActivityFeedEntry
	for _, form := range h.activityForms {
		turn := committed.Turns.GetShared(form.Holder)
		if turn == nil || p.Transcripts.ContainsKey(form.Holder) || carried[activityKey(form)] {
			continue
		}
		id := core.CanonicalFormRequestID(form.Holder, form.Native, form.RequestID)
		seq, pending := turn.PendingFormSeqs[id]
		if pending && !core.FormOccurrenceChanged(form, core.ActivityFeedEntry{OccurrenceSeq: seq, CreatedAtMs: turn.PendingFormTimes[id]}) {
			forms = append(forms, form)
		}
	}
	return forms
}

// refreshPrioritySessions rebuilds the cached Priority input of each session
// whose facts changed since the last projection, plus the sessions in dirty.
func (h *runtimeHistory) refreshPrioritySessions(p *wiretypes.RuntimeProjection, dirty map[string]struct{}) bool {
	changed := false
	if h.priorityWorkCompleteIDs == nil {
		h.priorityWorkCompleteIDs = map[string]struct{}{}
	}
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
			if _, ok := h.prioritySessions[id]; ok {
				changed = true
			}
			delete(h.priorityWorkCompleteIDs, id)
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
		if s.WorkComplete != nil {
			h.priorityWorkCompleteIDs[id] = struct{}{}
		} else {
			delete(h.priorityWorkCompleteIDs, id)
		}
		old, ok := h.prioritySessions[id]
		if !ok || !prioritySessionEqual(old, s) {
			changed = true
		}
		h.prioritySessions[id] = s
	}
	h.prioritySources.records = p.Records
	h.prioritySources.moves = p.Moves
	h.prioritySources.subagents = p.Subagents
	h.prioritySources.attention = p.Metadata.SessionAttention
	h.prioritySources.dismissals = p.Metadata.NotificationDismissals
	h.prioritySources.verdicts = p.Verdicts
	return changed
}

// Compare the fields ProjectPriority reads. Tail revisions change in place
// and are tracked separately by updatePriorityTailRevisions.
func prioritySessionEqual(a, b core.PriorityProjectionSession) bool {
	return a.DecisionVisible == b.DecisionVisible && a.IsSubagent == b.IsSubagent && a.Attention == b.Attention &&
		a.FailureGen == b.FailureGen && a.Record.State == b.Record.State && a.Record.Archived == b.Record.Archived &&
		a.Record.NotificationsIgnored == b.Record.NotificationsIgnored && a.Record.WorkCompleteIgnored == b.Record.WorkCompleteIgnored &&
		a.Record.DecisionsDiscardedThroughOrdinal == b.Record.DecisionsDiscardedThroughOrdinal &&
		(a.WorkComplete == b.WorkComplete || a.WorkComplete != nil && b.WorkComplete != nil && *a.WorkComplete == *b.WorkComplete)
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
func (h *runtimeHistory) updatePriorityTailRevisions(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) (map[string]struct{}, bool) {
	revisionsChanged := false
	replaced := map[string]struct{}{}
	// Revisit only changed references or changed tails. In particular, don't
	// walk the Activity feed again on every transcript update.
	candidates := map[string]struct{}{}
	if h.prioritySources.feed != feed {
		next := map[string]struct{}{}
		if feed != nil {
			for e := range feed.References() {
				if e.ReplyID != "" {
					next[e.SessionID] = struct{}{}
					continue
				}
				if e.Completion != nil {
					if msg, ok := e.Completion.Message.(core.EntryMessageFound); ok && msg.Value != "" {
						next[e.SessionID] = struct{}{}
					}
				}
			}
		}

		maps.Copy(candidates, h.prioritySources.feedReplies)
		maps.Copy(candidates, next)
		h.prioritySources.feedReplies = next
	}
	if h.priorityWorkReplyIDs == nil {
		h.priorityWorkReplyIDs = map[string]struct{}{}
	}
	// Listed finished work names its reply in the verdict; unlisted finished
	// work names it only in its open notice.
	workChanged := func(id string) {
		candidates[id] = struct{}{}
		verdict := p.Verdicts.GetShared(id)
		if verdict != nil && verdict.WorkComplete != nil && verdict.WorkComplete.ReplyID != "" || p.ActivityWork[id].ReplyID != "" {
			h.priorityWorkReplyIDs[id] = struct{}{}
		} else {
			delete(h.priorityWorkReplyIDs, id)
		}
	}
	for id := range h.prioritySources.verdicts.Changes(p.Verdicts, sessionVerdictsEqual) {
		workChanged(id)
	}
	for id, notice := range p.ActivityWork {
		if old, ok := h.prioritySources.openWork[id]; !ok || old != notice {
			workChanged(id)
		}
	}
	for id := range h.prioritySources.openWork {
		if _, ok := p.ActivityWork[id]; !ok {
			workChanged(id)
		}
	}
	markPriorityChanges(candidates, h.prioritySources.transcripts, p.Transcripts)
	if h.priorityTailRevs == nil {
		h.priorityTailRevs = map[string]priorityTailRevCache{}
	}
	for id := range candidates {
		_, feedReply := h.prioritySources.feedReplies[id]
		_, workReply := h.priorityWorkReplyIDs[id]
		tail := p.Transcripts.GetShared(id)
		if (!feedReply && !workReply) || tail == nil {
			if _, ok := h.priorityTailRevs[id]; ok {
				delete(h.priorityTailRevs, id)
				replaced[id] = struct{}{}
			}
			continue
		}
		cached, ok := h.priorityTailRevs[id]
		if !ok {
			cached.revs = map[string]uint64{}
			replaced[id] = struct{}{}
		}
		// A replacement may keep the same stable ID and ordinal. Compare
		// the final revisions so harmless tail edits don't invalidate both views.
		updates := map[string]*uint64{}
		var changed []*core.TranscriptItem
		for key, item := range cached.items.Changes(tail.Items, func(a, b **core.TranscriptItem) bool { return *a == *b }) {
			if old := cached.items.GetShared(key); old != nil && *old != nil {
				updates[(*old).StableID] = nil
			}
			if item != nil && *item != nil {
				changed = append(changed, *item)
			}
		}
		for _, item := range changed {
			updates[item.StableID] = item.LatestContentEventOrdinal
		}
		for stable, ordinal := range updates {
			old, ok := cached.revs[stable]
			if ordinal == nil {
				if ok {
					delete(cached.revs, stable)
					revisionsChanged = true
				}
			} else if !ok || old != *ordinal {
				cached.revs[stable] = *ordinal
				revisionsChanged = true
			}
		}
		cached.items = tail.Items
		h.priorityTailRevs[id] = cached
	}
	return replaced, revisionsChanged || len(replaced) > 0
}
