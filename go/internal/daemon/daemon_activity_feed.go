package daemon

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const activityWindow = 1000

// Reconciliation and reads share a single writer. Capture and pruning
// only load immutable publications and never wait for a database commit.
type activityOwner struct {
	incarnation string
	mu          sync.Mutex
	current     atomic.Pointer[activityPublication]
	reconciled  *activityReconciliation // protected by mu, invalidated by every publication
}
type activityPublication struct {
	state               *store.ActivityState
	feed                *core.ActivityFeed
	sessions, decisions map[string]struct{}
}

func pendingAnswer(r store.ActivityRow) bool {
	return !r.AnswerDismissed && r.Completion != nil && r.Completion.Relevance != nil && r.Completion.Relevance.Answer
}

func (o *activityOwner) publish(s *store.ActivityState) {
	f := &core.ActivityFeed{Incarnation: o.incarnation, Revision: s.Revision, ReadThroughSeq: s.ReadThroughSeq, HighWaterSeq: s.HighWaterSeq, Entries: []core.ActivityFeedEntry{}}
	c := &activityPublication{state: s, feed: f, sessions: map[string]struct{}{}, decisions: map[string]struct{}{}}
	for id := range s.DismissedReplies {
		c.sessions[id] = struct{}{}
	}
	for _, r := range s.Rows {
		c.sessions[r.SessionID] = struct{}{}
		if r.Kind == core.ActivityForm {
			c.sessions[r.Holder] = struct{}{}
		}
		if r.Kind == core.ActivityDecision {
			c.decisions[r.DecisionID] = struct{}{}
		}

		if r.State == store.ActivityRetained {
			f.Entries = append(f.Entries, r.ActivityFeedEntry)
		}
		if answerPendingInDecisions(s, r) {
			f.Answers = append(f.Answers, r.ActivityFeedEntry)
		}
	}
	bySeq := func(a, b core.ActivityFeedEntry) int { return cmp.Compare(a.Seq, b.Seq) }
	slices.SortFunc(f.Entries, bySeq)
	slices.SortFunc(f.Answers, bySeq)
	o.reconciled = nil
	o.current.Store(c)
}

// initActivity seeds the runtime feed and Activity owner with one shared
// immutable incarnation before either publishes. A daemon passes its
// instance ID (DaemonIdentity.InstanceID), so a client can tell which of
// the daemons it reached published a snapshot; "" makes one up, for a state
// that no daemon serves.
func (r *RuntimeState) initActivity(instanceID string, activity *store.ActivityState) error {
	feed := r.feed.Lock()
	if instanceID != "" && feed.incarnation != "" {
		r.feed.Unlock()
		return fmt.Errorf("the runtime feed chose incarnation %s before the daemon seeded it", feed.incarnation)
	}
	if instanceID != "" {
		feed.incarnation = instanceID
	}
	incarnation, err := feed.ensureIncarnation()
	r.feed.Unlock()
	if err != nil {
		return err
	}
	r.activity.incarnation = incarnation
	r.activity.publish(activity)
	return nil
}

// unreadNotice is whether a notice on a session's stack is past what was read.
func unreadNotice(entry *core.NotificationStackEntry, cutoff, legacyImportant uint64) bool {
	return entry.ReadOrdinal() > cutoff && (entry.Kind == core.NotificationKindNeedsInput || entry.ReadOrdinal() > legacyImportant)
}

// tookIn is whether the feed holds every unread notice of a session's stack as
// it was last published.
func (o *activityOwner) tookIn(sessionID string, stack *core.NotificationStack) bool {
	current := o.current.Load()
	if current == nil {
		return false
	}
	for _, entry := range stack.Entries {
		if !unreadNotice(&entry, current.state.Cutoffs[sessionID], current.state.LegacyImportant[sessionID]) {
			continue
		}
		row, listed := current.state.Rows[activityKey(core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: sessionID, Completion: &entry})]
		if !listed || row.Completion.ReadOrdinal() < entry.ReadOrdinal() {
			return false
		}
	}
	return true
}

func activityKey(e core.ActivityFeedEntry) string {
	// Quote each string independently. Holder, request and episode IDs can contain colons.
	if e.Historical {
		return fmt.Sprintf("history:%d", e.Seq)
	}
	prefix := fmt.Sprintf("%s:%q:", e.Kind, e.SessionID)
	switch e.Kind {
	case core.ActivityDecision, core.ActivityResponse:
		return prefix + e.DecisionID
	case core.ActivityForm:
		// A muted holder can route the same request through a different ancestor.
		return string(e.Kind) + ":" + core.FormSlotKey(e.Holder, e.Native, e.RequestID)
	case core.ActivityLaunch:
		return string(e.Kind) + ":" + e.LaunchID
	case core.ActivityFailure:
		return prefix
	case core.ActivityWorkComplete:
		return prefix + e.EpisodeID
	case core.ActivityCompletion:
		return prefix + fmt.Sprint(e.Completion.CompletedOrdinal)
	}
	panic("unknown Activity kind")
}

// liveActivity is the only inventory of events exposed by the runtime.
// Capture and the writer use the same rows, so a new kind cannot be visible
// in a dashboard but accidentally omitted from the queue.
func liveActivity(p *wiretypes.RuntimeProjection) []core.ActivityFeedEntry {
	events := nonSessionActivity(p)
	return appendSessionActivity(events, p)
}

func nonSessionActivity(p *wiretypes.RuntimeProjection) []core.ActivityFeedEntry {
	var events []core.ActivityFeedEntry
	add := func(e core.ActivityFeedEntry) { events = append(events, e) }
	events = append(events, p.ActivityLaunches...)
	events = append(events, p.ActivityForms...)
	for _, c := range p.DecisionCards.All() {
		add(core.ActivityFeedEntry{Kind: core.ActivityDecision, SessionID: c.SessionID, DecisionID: c.DecisionID, ReviewCheckin: c.IsReviewCheckin(), Headline: c.Headline, CreatedAtMs: c.CreatedAtMs})
	}
	return events
}

func appendSessionActivity(events []core.ActivityFeedEntry, p *wiretypes.RuntimeProjection) []core.ActivityFeedEntry {
	if !p.ActivityIndexed {
		for id, record := range p.Records.All() {
			events = appendRecordLiveActivity(events, p, id, record)
		}
		return events
	}
	// Capture indexes failures by transition time and stamps verdicts
	// exclusively from ActivityWork. Preserve Records.All's key order.
	ids := map[string]struct{}{}
	for id := range p.ActivityFailureTimes.Keys() {
		ids[id] = struct{}{}
	}
	for id := range p.ActivityWork {
		ids[id] = struct{}{}
	}
	for id := range p.ActivityMutedCards.Keys() {
		ids[id] = struct{}{}
	}
	if p.Metadata.NotificationCards != nil {
		for id := range p.Metadata.NotificationCards.Keys() {
			ids[id] = struct{}{}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if record := p.Records.GetShared(id); record != nil {
			events = appendRecordLiveActivity(events, p, id, record)
		}
	}
	return events
}

type activitySnapshot struct {
	projection wiretypes.RuntimeProjection
	liveSeq    uint64
	liveEvents []core.ActivityFeedEntry
}

type liveActivityIndex struct {
	previous                 wiretypes.RuntimeProjection
	cards                    core.SnapshotMap[string, wiretypes.NotificationCard]
	bySession                map[string][]core.ActivityFeedEntry
	nonSession, cachedEvents []core.ActivityFeedEntry
	seq                      uint64
}

func activityEventEqual(a, b core.ActivityFeedEntry) bool { return reflect.DeepEqual(a, b) }

func (idx *liveActivityIndex) update(p *wiretypes.RuntimeProjection) bool {
	if idx.bySession == nil {
		idx.bySession = map[string][]core.ActivityFeedEntry{}
		idx.seq = 1
	}
	prev := &idx.previous
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	if p.Metadata.NotificationCards != nil {
		cards = *p.Metadata.NotificationCards
	}
	sameOthers := prev.DecisionCards == p.DecisionCards && prev.ActivityOpenCards == p.ActivityOpenCards && prev.LiveFormSessions == p.LiveFormSessions &&
		slices.EqualFunc(prev.ActivityLaunches, p.ActivityLaunches, activityEventEqual) && slices.EqualFunc(prev.ActivityForms, p.ActivityForms, activityEventEqual)
	if sameOthers && prev.ActivityIndexed == p.ActivityIndexed && prev.Records == p.Records && prev.Subagents == p.Subagents &&
		prev.Sessions == p.Sessions && prev.Moves == p.Moves && prev.Metadata.SessionAttention == p.Metadata.SessionAttention &&
		prev.ActivityFailureTimes == p.ActivityFailureTimes && prev.Metadata.NotificationDismissals == p.Metadata.NotificationDismissals &&
		prev.ActivityMutedCards == p.ActivityMutedCards && prev.Verdicts == p.Verdicts && idx.cards == cards && maps.Equal(prev.ActivityWork, p.ActivityWork) {
		return false
	}
	dirty := map[string]struct{}{}
	markPriorityChanges(dirty, prev.Records, p.Records)
	markPriorityChanges(dirty, prev.Subagents, p.Subagents)
	markPriorityChanges(dirty, prev.Sessions, p.Sessions)
	markPriorityChanges(dirty, prev.Moves, p.Moves)
	markPriorityChanges(dirty, prev.Metadata.SessionAttention, p.Metadata.SessionAttention)
	markPriorityChanges(dirty, prev.ActivityFailureTimes, p.ActivityFailureTimes)
	markPriorityChanges(dirty, prev.Metadata.NotificationDismissals, p.Metadata.NotificationDismissals)
	markPriorityChanges(dirty, prev.ActivityMutedCards, p.ActivityMutedCards)
	markPriorityChanges(dirty, prev.Verdicts, p.Verdicts)
	markPriorityChanges(dirty, idx.cards, cards)
	idx.cards = cards
	for id, w := range p.ActivityWork {
		if old, ok := prev.ActivityWork[id]; !ok || old != w {
			dirty[id] = struct{}{}
		}
	}
	for id := range prev.ActivityWork {
		if _, ok := p.ActivityWork[id]; !ok {
			dirty[id] = struct{}{}
		}
	}
	if prev.ActivityIndexed != p.ActivityIndexed {
		for id := range p.Records.Keys() {
			dirty[id] = struct{}{}
		}
	}
	changed := false
	for id := range dirty {
		var events []core.ActivityFeedEntry
		_, work := p.ActivityWork[id]
		if !p.ActivityIndexed || work || p.ActivityFailureTimes.ContainsKey(id) || p.ActivityMutedCards.ContainsKey(id) || cards.ContainsKey(id) {
			if record := p.Records.GetShared(id); record != nil {
				events = appendRecordLiveActivity(nil, p, id, record)
			}
		}
		if !reflect.DeepEqual(events, idx.bySession[id]) {
			changed = true
			if events == nil {
				delete(idx.bySession, id)
			} else {
				idx.bySession[id] = events
			}
		}
	}
	// These entries are already routed and filtered by the producer.
	if !sameOthers {
		events := nonSessionActivity(p)
		if !reflect.DeepEqual(events, idx.nonSession) {
			changed = true
			idx.nonSession = events
		}
	}
	*prev = *p
	if !changed {
		return false
	}
	idx.seq++
	events := slices.Clone(idx.nonSession)
	for _, id := range slices.Sorted(maps.Keys(idx.bySession)) {
		events = append(events, idx.bySession[id]...)
	}
	idx.cachedEvents = events
	return true
}

func appendRecordLiveActivity(events []core.ActivityFeedEntry, p *wiretypes.RuntimeProjection, id string, record *core.SessionRecord) []core.ActivityFeedEntry {
	add := func(e core.ActivityFeedEntry) { events = append(events, e) }
	if record.Archived {
		return events
	}
	muted := record.NotificationsIgnored
	attention, _ := p.Metadata.SessionAttention.Get(id)
	if attention == core.SessionAttentionFailed || attention == core.SessionAttentionUnreachable {
		// A lifecycle failure has a recorded transition. A live condition
		// (for example a disconnect) starts when the daemon observes it.
		raised, _ := p.ActivityFailureTimes.Get(id)
		generation, hasFailureDismissal := currentFailureGeneration(p, id)
		if hasFailureDismissal {
			if changed, ok := core.ParseChronoRFC3339(record.UpdatedAt); ok {
				raised = changed.UnixMilli()
			}
		}
		var detail string
		if record.LastError != nil {
			detail = *record.LastError
		}
		add(core.ActivityFeedEntry{Kind: core.ActivityFailure, SessionID: id, CreatedAtMs: raised, FailureGen: generation, FailureAttention: attention, Headline: detail})
	}
	if w, ok := p.ActivityWork[id]; ok && muted {
		add(core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: id, EpisodeID: w.EpisodeID, ReplyID: w.ReplyID, CreatedAtMs: w.IdleSinceMs})
	} else if v := p.Verdicts.GetShared(id); v != nil && v.WorkComplete != nil {
		w := v.WorkComplete
		add(core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: id, EpisodeID: w.EpisodeID, ReplyID: w.ReplyID, CreatedAtMs: w.IdleSinceMs})
	}
	// A parked root's card is a view of this very feed.
	if parkedRoot(record, &p.Subagents) {
		return events
	}
	card := p.ActivityMutedCards.GetShared(id)
	if card == nil && p.Metadata.NotificationCards != nil {
		card = p.Metadata.NotificationCards.GetShared(id)
	}
	if card == nil {
		return events
	}
	for _, e := range card.Entries {
		e.Kind = core.NotificationKindImportant
		if _, locating := e.Message.(core.EntryMessageLocating); locating || e.Message == nil {
			e.Message = core.EntryMessageNone{}
		}
		add(core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: id, CreatedAtMs: e.CompletedAtMs, Completion: &e})
	}
	return events
}

func replyDismissed(s *store.ActivityState, sessionID string, c *core.NotificationStackEntry) bool {
	if c == nil {
		return false
	}
	m, ok := c.Message.(core.EntryMessageFound)
	if !ok {
		return false
	}
	_, dismissed := s.DismissedReplies[sessionID][m.Value]
	return dismissed
}

func answerPendingInDecisions(s *store.ActivityState, r store.ActivityRow) bool {
	return pendingAnswer(r) && !replyDismissed(s, r.SessionID, r.Completion)
}

// Durable arrivals reserve their place first. A live projection can
// refresh the payload at that position but cannot move it to the end.
func activityCandidates(s *store.ActivityState, p *wiretypes.RuntimeProjection, live, arrivals []core.ActivityFeedEntry) (map[string]store.ActivityRow, []string) {
	result := map[string]store.ActivityRow{}
	var keys []string
	add := func(event core.ActivityFeedEntry) {
		// A queued projection may predate a read or an eviction. Only the
		// writer knows which completions have already left the unread prefix.
		if event.Completion != nil && event.Completion.ReadOrdinal() <= s.Cutoffs[event.SessionID] {
			return
		}
		record := p.Records.GetShared(event.SessionID)
		if record == nil && event.Kind != core.ActivityLaunch || record != nil && record.Archived {
			return
		}
		state := store.ActivityRetained
		if record != nil && record.NotificationsIgnored && !event.ExemptFromMute() {
			if event.Kind == core.ActivityLaunch || event.Historical {
				return
			}
			state = store.ActivitySuppressed
		}
		if record.CompletionDiscarded(event.Completion) {
			event.AnswerDismissed = true
		}
		key := activityKey(event)
		if event.Historical {
			key = fmt.Sprintf("arrival:%d", len(keys))
		}
		if _, ok := result[key]; !ok {
			keys = append(keys, key)
		}
		result[key] = store.ActivityRow{ActivityFeedEntry: event, State: state}
	}
	// Only one occurrence of any request can own its live control. Older
	// occurrences remain ordinary FIFO entries, even when the ID is reused.
	controls := map[string]int{}
	for _, event := range live {
		if event.Native {
			controls[activityKey(event)] = -1
		}
	}
	for i, event := range arrivals {
		if event.Native {
			key := activityKey(event)
			if _, ok := controls[key]; ok {
				controls[key] = i
			}
		}
	}
	for i, event := range arrivals {
		event.Historical = event.Kind == core.ActivityResponse
		if event.Native {
			key := activityKey(event)
			// A durable arrival always starts a new occurrence, even when
			// both the ID and timestamp were reused.
			if old, ok := s.Rows[key]; ok {
				finishActivity(s, p, key, old)
			}
			current, ok := controls[key]
			event.Historical = !ok || current != i
		}
		add(event)
	}
	for _, event := range live {
		add(event)
	}
	return result, keys
}

func activityResolved(p *wiretypes.RuntimeProjection, r store.ActivityRow, lifecycles map[string]struct{}) bool {
	// A routed request belongs to the worker holding it. The display
	// session may already be connected while the holder has no view yet.
	id := r.SessionID
	if r.Kind == core.ActivityForm {
		id = r.Holder
	}
	record := p.Records.GetShared(id)
	if record == nil || record.Archived {
		return true
	}
	switch r.Kind {
	case core.ActivityLaunch:
		return false
	case core.ActivityDecision:
		// The question is itself an event. Only an eviction or mute
		// tombstone expires when the live card is gone.
		return r.State != store.ActivityRetained && !p.ActivityOpenCards.ContainsKey(r.DecisionID)
	case core.ActivityWorkComplete:
		return p.ActivityWork[id].EpisodeID != r.EpisodeID
	case core.ActivityResponse, core.ActivityCompletion:
		return false
	case core.ActivityFailure:
		if r.FailureGen != 0 {
			return true
		}
	case core.ActivityForm:
		// The holder's last report ends the request, even while a lifecycle
		// operation holds the session. Without one, wait for the holder's
		// authoritative publication below.
		if elicitationDropped(p, id, r) {
			return true
		}
	}
	v := p.Sessions.GetShared(id)
	if record.State == core.SessionStateCheckpointing || record.State == core.SessionStateParked || p.Moves.ContainsKey(id) {
		return false
	}
	if _, active := lifecycles[id]; active {
		return false
	}
	return !record.State.IsActive() || v != nil && v.Connected
}

// elicitationDropped is whether the holder's last report, which its transcript
// tail keeps while the worker is unreachable, no longer lists the elicitation
// r: it has ended. Native requests are not in that report.
func elicitationDropped(p *wiretypes.RuntimeProjection, holder string, r store.ActivityRow) bool {
	tail := p.Transcripts.GetShared(holder)
	if r.Kind != core.ActivityForm || r.Native || tail == nil {
		return false
	}
	slot := core.FormSlotKey(holder, false, r.RequestID)
	return !slices.ContainsFunc(tail.Header.PendingElicitations, func(request core.ElicitationRequest) bool {
		return core.FormSlotKey(holder, false, request.ID) == slot
	})
}

// activityLifecycles is the sessions with a lifecycle operation in progress,
// for activityResolved.
func activityLifecycles(p *wiretypes.RuntimeProjection) map[string]struct{} {
	if len(p.Metadata.Lifecycles) == 0 {
		return nil
	}
	lifecycles := make(map[string]struct{}, len(p.Metadata.Lifecycles))
	for _, op := range p.Metadata.Lifecycles {
		lifecycles[op.SessionID] = struct{}{}
	}
	return lifecycles
}

// A slot can be reused between two publications. A missing raise time
// alone is not evidence that the request changed.
func replacedActivity(old, current store.ActivityRow) bool {
	switch old.Kind {
	case core.ActivityForm:
		return core.FormOccurrenceChanged(old.ActivityFeedEntry, current.ActivityFeedEntry)
	case core.ActivityFailure:
		return old.FailureGen != current.FailureGen || old.FailureAttention != current.FailureAttention
	case core.ActivityResponse, core.ActivityDecision, core.ActivityCompletion, core.ActivityWorkComplete, core.ActivityLaunch:
		return false
	}
	panic("unknown Activity kind")
}

func currentFailureGeneration(p *wiretypes.RuntimeProjection, sessionID string) (uint64, bool) {
	if target, ok := p.Metadata.NotificationDismissals.Get(sessionID); ok {
		if failure, ok := target.(core.NotificationDismissalFailure); ok {
			return failure.Value.Generation, true
		}
	}
	return 0, false
}

// Releasing a live control only frees its reusable key. The event
// keeps its FIFO position and text until eviction.
func finishActivity(s *store.ActivityState, p *wiretypes.RuntimeProjection, key string, r store.ActivityRow) {
	delete(s.Rows, key)
	if r.State != store.ActivityRetained {
		return
	}
	record := p.Records.GetShared(r.SessionID)
	if record == nil || record.Archived || (record.NotificationsIgnored && !r.ExemptFromMute()) {
		return
	}
	r.Historical = true
	s.Rows[activityKey(r.ActivityFeedEntry)] = r
}

// Assign stable FIFO positions only on first observation. Keep tombstones
// for evicted live items so removing a newer item never backfills the deck.
func reconcileActivity(s *store.ActivityState, p *wiretypes.RuntimeProjection, arrivals ...core.ActivityFeedEntry) {
	reconcileLiveActivity(s, p, liveActivity(p), arrivals)
}

func reconcileLiveActivity(s *store.ActivityState, p *wiretypes.RuntimeProjection, live, arrivals []core.ActivityFeedEntry) {
	fresh, keys := activityCandidates(s, p, live, arrivals)
	lifecycles := activityLifecycles(p)
	for key, r := range s.Rows {
		if record := p.Records.GetShared(r.SessionID); record.CompletionDiscarded(r.Completion) {
			r.AnswerDismissed = true
			s.Rows[key] = r
		}
		// Launches are one-shot arrivals, including attempts that never
		// created a session. They have no corresponding live slot to free.
		if r.Kind == core.ActivityLaunch {
			delete(fresh, key)
			if record := p.Records.GetShared(r.SessionID); record != nil && (record.Archived || record.NotificationsIgnored) {
				delete(s.Rows, key)
			}
			continue
		}
		if r.Historical {
			if record := p.Records.GetShared(r.SessionID); record == nil || record.Archived || (record.NotificationsIgnored && !r.ExemptFromMute()) {
				delete(s.Rows, key)
			}
			continue
		}
		if current, ok := fresh[key]; ok {
			// First becoming an answer is a new publication of the same
			// message. Give it a fresh slot even if the old update is
			// still here as an eviction or read receipt.
			if pendingAnswer(current) && current.Completion.PublishedOrdinal > r.Completion.PublishedOrdinal {
				delete(s.Rows, key)
				continue
			}
			if replacedActivity(r, current) {
				finishActivity(s, p, key, r)
				continue
			}
			delete(fresh, key)
			current.Seq = r.Seq
			current.AnswerDismissed = current.AnswerDismissed || r.AnswerDismissed
			if current.State != store.ActivitySuppressed {
				if r.State != store.ActivitySuppressed || !current.ExemptFromMute() {
					current.State = r.State
				} else if r.Seq <= s.EvictedThroughSeq {
					current.State = store.ActivityEvicted
				}
			}
			if current.CreatedAtMs == 0 || current.Kind == core.ActivityFailure {
				current.CreatedAtMs = r.CreatedAtMs
			}
			// A resumed assistant message refreshes the same row, even
			// after a read. A delayed snapshot cannot undo the revision.
			if prior, next := r.Completion, current.Completion; prior != nil && next != nil && next.MessageRevision > prior.MessageRevision {
				current.CreatedAtMs = r.CreatedAtMs
			} else if pendingAnswer(r) || prior != nil && prior.MessageRevision != 0 {
				current.Completion = r.Completion
			} else if current.Completion != nil && r.Completion != nil && !pendingAnswer(current) {
				if _, found := r.Completion.Message.(core.EntryMessageFound); found {
					// The index and queued snapshots share this completion.
					entry := *current.Completion
					entry.Message = r.Completion.Message
					current.Completion = &entry
				}
			}
			s.Rows[key] = current
		} else if r.Kind == core.ActivityCompletion {
			// The live notification card stops including a completion at read time.
			// Its worker may still finish locating the question in an earlier reply.
			if view := p.Sessions.GetShared(r.SessionID); !pendingAnswer(r) && view != nil && view.Operational != nil {
				for _, item := range view.Operational.Get().NotificationStack.Entries {
					if item.CompletedOrdinal != r.Completion.CompletedOrdinal {
						continue
					}
					if located, ok := item.Message.(core.EntryMessageFound); ok {
						entry := *r.Completion
						entry.Message = located
						r.Completion = &entry
					}
					break
				}
			}
			record := p.Records.GetShared(r.SessionID)
			if record == nil || record.Archived {
				delete(s.Rows, key)
				continue
			}
			if record.NotificationsIgnored {
				r.State = store.ActivitySuppressed
			}
			s.Rows[key] = r
		} else if activityResolved(p, r, lifecycles) {
			finishActivity(s, p, key, r)
		} else if record := p.Records.GetShared(r.SessionID); record != nil && record.NotificationsIgnored && !r.ExemptFromMute() {
			r.State = store.ActivitySuppressed
			s.Rows[key] = r
		}
	}
	// Sort per-session completions by ordinal before merging by timestamp.
	// Clamping backwards clocks keeps the final comparator transitive.
	keys = slices.DeleteFunc(keys, func(k string) bool { _, newEvent := fresh[k]; return !newEvent })
	slices.SortStableFunc(keys, func(a, b string) int {
		x, y := fresh[a], fresh[b]
		// A question and its response share one commit order, even
		// if both arrived between captures in the same millisecond.
		if x.Kind == core.ActivityResponse {
			x.Kind = core.ActivityDecision
		}
		if y.Kind == core.ActivityResponse {
			y.Kind = core.ActivityDecision
		}
		if c := cmp.Compare(x.Kind, y.Kind); c != 0 {
			return c
		}
		// Preserve the ordered launch list and request lists across routes.
		// Session IDs supply no ordering information for either source.
		if x.Kind == core.ActivityForm || x.Kind == core.ActivityLaunch || x.Kind == core.ActivityDecision {
			return 0
		}
		if c := cmp.Compare(x.SessionID, y.SessionID); c != 0 {
			return c
		}
		if x.Completion != nil {
			return cmp.Compare(x.Completion.CompletedOrdinal, y.Completion.CompletedOrdinal)
		}
		return strings.Compare(a, b)
	})
	var decisionTime int64
	times := map[string]int64{}
	latest := map[string]int64{}
	for _, key := range keys {
		r := fresh[key]
		t := r.CreatedAtMs
		if r.DecisionID != "" {
			decisionTime = max(decisionTime, t)
			t = decisionTime
		}
		if r.Completion != nil {
			t = max(t, latest[r.SessionID])
			latest[r.SessionID] = t
		}
		times[key] = t
	}
	slices.SortStableFunc(keys, func(a, b string) int {
		return cmp.Compare(times[a], times[b])
	})
	for _, key := range keys {
		r := fresh[key]
		// A dismissed, evicted, or discarded message has no remaining row.
		// Acknowledge its new text or rating without recreating it in either list.
		if c := r.Completion; c != nil && ((c.PublishedOrdinal != 0 && c.PublishedOrdinal <= s.Cutoffs[r.SessionID]) || p.Records.GetShared(r.SessionID).CompletionDiscarded(c)) {
			r.State = store.ActivityEvicted
			r.AnswerDismissed = true
		}
		// Muting hides existing answers with their session. Do not enqueue
		// new ones while muted.
		if r.State == store.ActivitySuppressed && pendingAnswer(r) {
			r.AnswerDismissed = true
		}
		s.HighWaterSeq++
		r.Seq = s.HighWaterSeq
		if r.Historical {
			key = activityKey(r.ActivityFeedEntry)
		}
		s.Rows[key] = r
	}
	var retained []string
	for key, r := range s.Rows {
		if r.State == store.ActivityRetained {
			retained = append(retained, key)
		}
	}
	if len(retained) > activityWindow {
		slices.SortFunc(retained, func(a, b string) int { return cmp.Compare(s.Rows[a].Seq, s.Rows[b].Seq) })
		for _, k := range retained[:len(retained)-activityWindow] {
			r := s.Rows[k]
			if r.Historical || r.Kind == core.ActivityLaunch {
				delete(s.Rows, k)
			} else {
				r.State = store.ActivityEvicted
				s.Rows[k] = r
			}
			s.EvictedThroughSeq = max(s.EvictedThroughSeq, r.Seq)
		}
	}
}

// A worker discards a prefix, not individual entries. A read higher ordinal
// must wait behind every lower ordinal still unread in the retained feed.
// Eviction retires the Activity reminder without touching conversation receipts.
func advanceActivity(s *store.ActivityState, through uint64) {
	s.ReadThroughSeq = max(s.ReadThroughSeq, min(through, s.HighWaterSeq))
	var completions []store.ActivityRow
	for _, r := range s.Rows {
		if r.Completion != nil {
			completions = append(completions, r)
		}
	}
	slices.SortFunc(completions, func(a, b store.ActivityRow) int {
		return cmp.Compare(a.Completion.ReadOrdinal(), b.Completion.ReadOrdinal())
	})
	blocked := map[string]bool{}
	for _, r := range completions {
		if r.State == store.ActivityRetained && r.Seq > s.ReadThroughSeq {
			blocked[r.SessionID] = true
		}
		if !blocked[r.SessionID] {
			s.Cutoffs[r.SessionID] = max(s.Cutoffs[r.SessionID], r.Completion.ReadOrdinal())
		}
		if r.State != store.ActivityRetained && !answerPendingInDecisions(s, r) && r.Completion.ReadOrdinal() <= s.Cutoffs[r.SessionID] {
			delete(s.Rows, activityKey(r.ActivityFeedEntry))
		}
	}
}

// Cache only a fixed point. A commit (including a read or dismissal)
// can change cutoffs and tombstones used by the next reconciliation.
type activityReconciliation struct {
	liveSeq      uint64
	liveSessions map[string]struct{}
	projection   wiretypes.RuntimeProjection
	live         []core.ActivityFeedEntry
}

func trackedActivityChanged[T any](before, after core.SnapshotMap[string, T], ids map[string]struct{}) bool {
	for id := range before.Changes(after, func(a, b *T) bool { return a == b }) {
		if _, ok := ids[id]; ok {
			return true
		}
	}
	return false
}

func (c *activityReconciliation) unchanged(current *activityPublication, p *wiretypes.RuntimeProjection, seq uint64, live []core.ActivityFeedEntry) bool {
	prev := &c.projection
	if seq != 0 && c.liveSeq != 0 {
		if seq != c.liveSeq {
			return false
		}
	} else if !reflect.DeepEqual(c.live, live) {
		return false
	}
	// Even excluded candidates depend on whether their session exists.
	if trackedActivityChanged(prev.Records, p.Records, c.liveSessions) {
		return false
	}
	s := current.state
	return p.ActivityDecisionSeq <= s.DecisionSeq && p.ActivityNativeSeq <= s.NativeSeq &&
		maps.Equal(prev.ActivityWork, p.ActivityWork) &&
		slices.EqualFunc(prev.Metadata.Lifecycles, p.Metadata.Lifecycles, func(a, b wiretypes.RuntimeLifecycleView) bool { return a.SessionID == b.SessionID }) &&
		!trackedActivityChanged(prev.Records, p.Records, current.sessions) &&
		!trackedActivityChanged(prev.Sessions, p.Sessions, current.sessions) &&
		// elicitationDropped reads each form holder's tail; publish tracks holders.
		!trackedActivityChanged(prev.Transcripts, p.Transcripts, current.sessions) &&
		!trackedActivityChanged(prev.Moves, p.Moves, current.sessions) &&
		!trackedActivityChanged(prev.ActivityOpenCards, p.ActivityOpenCards, current.decisions)
}

func (r *RuntimeState) updateActivity(p *wiretypes.RuntimeProjection, expected *core.ActivityFeed, through uint64, pending ...wiretypes.RuntimeProjection) (*core.ActivityFeed, error) {
	var snapshots []activitySnapshot
	for i := range pending {
		snapshots = append(snapshots, activitySnapshot{projection: pending[i], liveEvents: liveActivity(&pending[i])})
	}
	var live []core.ActivityFeedEntry
	if p != nil {
		live = liveActivity(p)
	}
	return r.updateLiveActivity(p, expected, through, 0, live, snapshots)
}

func (r *RuntimeState) updateLiveActivity(p *wiretypes.RuntimeProjection, expected *core.ActivityFeed, through, seq uint64, live []core.ActivityFeedEntry, pending []activitySnapshot) (*core.ActivityFeed, error) {
	o := &r.activity
	o.mu.Lock()
	defer o.mu.Unlock()
	current, err := o.forEdit(expected)
	if current == nil {
		return nil, err
	}
	plain := p != nil && through == 0 && len(pending) == 0
	if plain {
		if c := o.reconciled; c != nil && c.unchanged(current, p, seq, live) {
			c.projection = *p
			return current.feed, nil
		}
	}
	feed, err := r.editActivityLocked(current, func(after *store.ActivityState) error {
		if p != nil {
			for i := 0; i <= len(pending); i++ {
				snapshot, events := p, live
				if i < len(pending) {
					snapshot, events = &pending[i].projection, pending[i].liveEvents
				}
				var arrivals []core.ActivityFeedEntry
				if snapshot.ActivityDecisionSeq > after.DecisionSeq {
					var err error
					arrivals, err = store.LoadDecisionActivity(after.DecisionSeq, snapshot.ActivityDecisionSeq)
					if err != nil {
						return err
					}
					after.DecisionSeq = snapshot.ActivityDecisionSeq
				}
				if snapshot.ActivityNativeSeq > after.NativeSeq {
					native, err := store.LoadNativeArrivals(after.NativeSeq, snapshot.ActivityNativeSeq)
					if err != nil {
						return err
					}
					for _, a := range native {
						form := wiretypes.CardFormNative(a.Source, a.Generation, a.Request, a.Raised, a.Message)
						arrivals = append(arrivals, core.ActivityFeedEntry{Kind: core.ActivityForm, SessionID: nativeFormRoute(snapshot, a.Owner, nil), Holder: a.Owner, Native: true, RequestID: form.RequestID, CreatedAtMs: a.Raised, FormMessage: &form.Message})
					}
					after.NativeSeq = snapshot.ActivityNativeSeq
				}
				reconcileLiveActivity(after, snapshot, events, arrivals)
			}
			// Only prune dismissed-reply tombstones against the committed store
			// when the final snapshot marks a session missing or archived, so
			// neither queued snapshots nor a capture racing a new dismissal can
			// drop a live session's tombstones.
			var stale []string
			for id := range after.DismissedReplies {
				if record := p.Records.GetShared(id); record == nil || record.Archived {
					stale = append(stale, id)
				}
			}
			if len(stale) > 0 {
				plain = false // The store may change independently of this projection.
				active, err := store.ActiveSessionIDs(stale)
				if err != nil {
					return err
				}
				for _, id := range stale {
					if _, ok := active[id]; !ok {
						delete(after.DismissedReplies, id)
					}
				}
			}
		}
		advanceActivity(after, through)
		return nil
	})
	if plain && err == nil && feed == current.feed {
		ids := map[string]struct{}{}
		for _, e := range live {
			ids[e.SessionID] = struct{}{}
		}
		o.reconciled = &activityReconciliation{projection: *p, live: live, liveSeq: seq, liveSessions: ids}
	}
	return feed, err
}

func (r *RuntimeState) dismissAnswer(sessionID string, target core.NotificationDismissalAnswer) error {
	_, err := r.editActivity(nil, func(after *store.ActivityState) error {
		key := activityKey(core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: sessionID, Completion: &core.NotificationStackEntry{CompletedOrdinal: target.CompletedOrdinal}})
		row, ok := after.Rows[key]
		if !ok || !pendingAnswer(row) {
			return core.RefusalPreconditionf("notification is no longer current")
		}
		row.AnswerDismissed = true
		after.Rows[key] = row
		advanceActivity(after, 0)
		return nil
	})
	return err
}

func cloneActivityState(before *store.ActivityState) store.ActivityState {
	after := *before
	after.Rows = maps.Clone(before.Rows)
	after.Cutoffs = maps.Clone(before.Cutoffs)
	after.DismissedReplies = maps.Clone(before.DismissedReplies)
	for id, replies := range after.DismissedReplies {
		after.DismissedReplies[id] = maps.Clone(replies)
	}
	return after
}

// All writers serialize against the same publication, including a dismissal
// racing a pending capture of the worker's original notification.
func (r *RuntimeState) editActivity(expected *core.ActivityFeed, edit func(*store.ActivityState) error) (*core.ActivityFeed, error) {
	o := &r.activity
	o.mu.Lock()
	defer o.mu.Unlock()
	current, err := o.forEdit(expected)
	if current == nil {
		return nil, err
	}
	return r.editActivityLocked(current, edit)
}

func (o *activityOwner) forEdit(expected *core.ActivityFeed) (*activityPublication, error) {
	current := o.current.Load()
	if current == nil {
		return nil, fmt.Errorf("Activity unavailable")
	}
	if expected != nil && (expected.Revision != current.feed.Revision || expected.Incarnation != current.feed.Incarnation) {
		return nil, nil
	} // a read already woke the follower
	return current, nil
}

func (r *RuntimeState) editActivityLocked(current *activityPublication, edit func(*store.ActivityState) error) (*core.ActivityFeed, error) {
	o := &r.activity
	before := current.state
	after := cloneActivityState(before)
	if err := edit(&after); err != nil {
		return nil, err
	}
	if reflect.DeepEqual(before, &after) {
		return current.feed, nil
	}
	after.Revision++
	if err := store.CommitActivity(before, &after); err != nil {
		return nil, err
	}
	o.publish(&after)
	r.publishRevision()
	return o.current.Load().feed, nil
}

// A watch wakeup may cover several publications. Keep the immutable roots
// for transitions that can disappear before the writer next wakes. The
// final publication still supplies the current controls and selectors.
func (h *runtimeHistory) recordActivityTransitions(next *wiretypes.RuntimeProjection) {
	if h.lastActivityFeed == nil {
		return
	}
	if h.live.update(next) {
		h.pendingActivity = append(h.pendingActivity, activitySnapshot{projection: *next, liveSeq: h.live.seq, liveEvents: h.live.cachedEvents})
	}
}

// One consumer at a time takes from this queue: the tracker, or a park that
// needs a session's notices stored. Concurrent publications append to its
// tail. A failed commit or a racing read leaves the whole prefix intact;
// stored is false after a racing read.
func (r *RuntimeState) flushActivity() (stored bool, err error) {
	r.activityFlush.Lock()
	defer r.activityFlush.Unlock()
	h := r.feed.Lock()
	pending, expected := h.pendingActivity, h.lastActivityFeed
	latest := activitySnapshot{projection: h.full, liveSeq: h.live.seq, liveEvents: h.live.cachedEvents}
	r.feed.Unlock()
	// Each launch is in exactly one queued publication. The last capture
	// can remain current for multiple wakeups.
	if latest.liveSeq == 0 {
		latest.liveEvents = liveActivity(&latest.projection)
	}
	latest.liveEvents = latest.liveEvents[len(latest.projection.ActivityLaunches):]
	latest.projection.ActivityLaunches = nil
	feed, err := r.updateLiveActivity(&latest.projection, expected, 0, latest.liveSeq, latest.liveEvents, pending)
	if err == nil && feed != nil && len(pending) > 0 {
		h = r.feed.Lock()
		h.pendingActivity = slices.Delete(h.pendingActivity, 0, len(pending))
		r.feed.Unlock()
	}
	return feed != nil, err
}

// After the producers stop there is no competing reader or writer.
// Capture any launch errors recorded after the tracker stopped, then
// commit the remaining prefix in the shutdown path that owns the writer.
func (r *RuntimeState) drainActivity() error {
	if _, err := r.captureRuntime(); err != nil {
		return err
	}
	_, err := r.flushActivity()
	return err
}

func runActivityFeedTracker(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	return runNotificationTracker(ctx, state, cancellation, func() (notificationObservation, error) {
		if _, err := state.captureRuntime(); err != nil {
			return nil, err
		}
		admission, err := core.UpgradeActivityUnlessDraining("Activity reconciliation")
		if err != nil {
			return notificationObservationDeferred{}, nil
		}
		_, err = state.flushActivity()
		admission.Release()
		if err != nil {
			slog.Warn("Activity reconciliation failed, retrying", "error", err)
			return notificationObservationFailed{}, nil
		}
		return notificationObservationObserved{}, nil
	})
}
