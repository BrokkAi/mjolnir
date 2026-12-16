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
}
type activityPublication struct {
	state *store.ActivityState
	feed  *core.ActivityFeed
}

func (o *activityOwner) publish(s *store.ActivityState) {
	f := &core.ActivityFeed{Incarnation: o.incarnation, Revision: s.Revision, ReadThroughSeq: s.ReadThroughSeq, HighWaterSeq: s.HighWaterSeq, Entries: []core.ActivityFeedEntry{}}
	for _, r := range s.Rows {
		if r.State == store.ActivityRetained {
			f.Entries = append(f.Entries, r.ActivityFeedEntry)
		}
	}
	slices.SortFunc(f.Entries, func(a, b core.ActivityFeedEntry) int { return cmp.Compare(a.Seq, b.Seq) })
	o.current.Store(&activityPublication{s, f})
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
		request := e.RequestID
		if role, inner, ok := wiretypes.ParseReviewerQuestionID(request); !e.Native && ok && role == e.Holder {
			request = inner
		}
		// A muted holder can route the same request through a different ancestor.
		return fmt.Sprintf("%s:%q:%t:%q", e.Kind, e.Holder, e.Native, request)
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

func activityCandidates(p *wiretypes.RuntimeProjection, decisions []core.ActivityFeedEntry) (map[string]store.ActivityRow, []string) {
	var keys []string
	result := map[string]store.ActivityRow{}
	add := func(e core.ActivityFeedEntry, muted bool) {
		state := store.ActivityRetained
		if muted {
			state = store.ActivitySuppressed
		}
		key := activityKey(e)
		if _, ok := result[key]; !ok {
			keys = append(keys, key)
		}
		result[key] = store.ActivityRow{ActivityFeedEntry: e, State: state}
	}
	for _, launch := range p.ActivityLaunches {
		// Launches without a session (including a rolled-back provisional
		// record) still belong in the browser. Muted launches use no slot.
		record := p.Records.GetShared(launch.SessionID)
		add(launch, record != nil && record.NotificationsIgnored)
	}
	for _, form := range p.ActivityForms {
		if record := p.Records.GetShared(form.SessionID); record != nil && !record.Archived {
			add(form, record.NotificationsIgnored)
		}
	}
	// The live projection can add actions but cannot reorder or erase a
	// committed arrival. It also seeds cards already open at upgrade.
	for _, event := range decisions {
		if record := p.Records.GetShared(event.SessionID); record != nil && !record.Archived {
			if event.Kind == core.ActivityResponse && record.NotificationsIgnored {
				continue
			}
			add(event, record.NotificationsIgnored)
		}
	}
	for _, c := range p.DecisionCards.All() {
		add(core.ActivityFeedEntry{Kind: core.ActivityDecision, SessionID: c.SessionID, DecisionID: c.DecisionID, Headline: c.Headline, CreatedAtMs: c.CreatedAtMs}, c.HiddenInPriority)
	}
	for id, record := range p.Records.All() {
		if record.Archived {
			continue
		}
		muted := record.NotificationsIgnored
		attention, _ := p.Metadata.SessionAttention.Get(id)
		if attention == core.SessionAttentionFailed || attention == core.SessionAttentionUnreachable {
			var generation uint64
			// A lifecycle failure has a recorded transition. A live condition
			// (for example a disconnect) starts when the daemon observes it.
			raised, _ := p.ActivityFailureTimes.Get(id)
			if target, ok := p.Metadata.NotificationDismissals.Get(id); ok {
				if failure, ok := target.(core.NotificationDismissalFailure); ok {
					generation = failure.Value.Generation
					if changed, ok := core.ParseChronoRFC3339(record.UpdatedAt); ok {
						raised = changed.UnixMilli()
					}
				}
			}
			var detail string
			if record.LastError != nil {
				detail = *record.LastError
			}
			add(core.ActivityFeedEntry{Kind: core.ActivityFailure, SessionID: id, CreatedAtMs: raised, FailureGen: generation, FailureAttention: attention, Headline: detail}, muted)
		}
		if w, ok := p.ActivityWork[id]; ok && muted {
			add(core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: id, EpisodeID: w.EpisodeID, CreatedAtMs: w.IdleSinceMs}, true)
		} else if v := p.Verdicts.GetShared(id); v != nil && v.WorkComplete != nil {
			w := v.WorkComplete
			add(core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: id, EpisodeID: w.EpisodeID, CreatedAtMs: w.IdleSinceMs}, muted)
		}
		card := p.ActivityMutedCards.GetShared(id)
		if card == nil && p.Metadata.NotificationCards != nil {
			card = p.Metadata.NotificationCards.GetShared(id)
		}
		if card == nil {
			continue
		}
		for _, e := range card.Entries {
			if e.CompletedOrdinal <= p.ActivityCutoffs[id] {
				continue
			}
			e.Kind = core.NotificationKindImportant
			if _, locating := e.Message.(core.EntryMessageLocating); locating || e.Message == nil {
				e.Message = core.EntryMessageNone{}
			}
			add(core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: id, CreatedAtMs: e.CompletedAtMs, Completion: &e}, muted)
		}
	}
	return result, keys
}

func activityResolved(p *wiretypes.RuntimeProjection, r store.ActivityRow) bool {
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
		return true // absent from the complete list of live browser alerts
	case core.ActivityDecision:
		// The question is itself an event. Only an eviction or mute
		// tombstone expires when the live card is gone.
		return r.State != store.ActivityRetained && !p.ActivityOpenCards.ContainsKey(r.DecisionID)
	case core.ActivityWorkComplete:
		return p.ActivityWork[id].EpisodeID != r.EpisodeID
	case core.ActivityResponse:
		return record.NotificationsIgnored
	case core.ActivityCompletion:
		return false
	case core.ActivityFailure:
		if r.FailureGen != 0 {
			return true
		}
	case core.ActivityForm:
		// Wait for the holder's authoritative publication below.
	}
	v := p.Sessions.GetShared(id)
	if record.State == core.SessionStateCheckpointing || record.State == core.SessionStateParked || p.Moves.ContainsKey(id) {
		return false
	}
	for _, op := range p.Metadata.Lifecycles {
		if op.SessionID == id {
			return false
		}
	}
	return !record.State.IsActive() || v != nil && v.Connected
}

// A slot can be reused between two publications. A missing raise time
// alone is not evidence that the request changed.
func replacedActivity(old, current store.ActivityRow) bool {
	switch old.Kind {
	case core.ActivityForm:
		return old.CreatedAtMs > 0 && current.CreatedAtMs > 0 && old.CreatedAtMs != current.CreatedAtMs
	case core.ActivityFailure:
		return old.FailureGen != current.FailureGen || old.FailureAttention != current.FailureAttention
	case core.ActivityResponse, core.ActivityDecision, core.ActivityCompletion, core.ActivityWorkComplete, core.ActivityLaunch:
		return false
	}
	panic("unknown Activity kind")
}

// Releasing a live control only frees its reusable key. The event
// keeps its FIFO position and text until eviction.
func finishActivity(s *store.ActivityState, p *wiretypes.RuntimeProjection, key string, r store.ActivityRow) {
	delete(s.Rows, key)
	if r.State != store.ActivityRetained || r.Kind == core.ActivityLaunch {
		return
	}
	record := p.Records.GetShared(r.SessionID)
	if record == nil || record.Archived || record.NotificationsIgnored {
		return
	}
	r.Historical = true
	s.Rows[activityKey(r.ActivityFeedEntry)] = r
}

// Assign stable FIFO positions only on first observation. Keep tombstones
// for evicted live items so removing a newer item never backfills the deck.
func reconcileActivity(s *store.ActivityState, p *wiretypes.RuntimeProjection, decisions ...core.ActivityFeedEntry) {
	fresh, keys := activityCandidates(p, decisions)
	for key, r := range s.Rows {
		if r.Historical {
			if record := p.Records.GetShared(r.SessionID); record == nil || record.Archived || record.NotificationsIgnored {
				delete(s.Rows, key)
			}
			continue
		}
		if current, ok := fresh[key]; ok {
			if replacedActivity(r, current) {
				finishActivity(s, p, key, r)
				continue
			}
			delete(fresh, key)
			current.Seq = r.Seq
			if current.State != store.ActivitySuppressed {
				current.State = r.State
			}
			if current.CreatedAtMs == 0 || current.Kind == core.ActivityFailure {
				current.CreatedAtMs = r.CreatedAtMs
			}
			if current.Completion != nil && r.Completion != nil {
				if _, found := r.Completion.Message.(core.EntryMessageFound); found {
					current.Completion.Message = r.Completion.Message
				}
			}
			s.Rows[key] = current
		} else if r.Kind == core.ActivityCompletion {
			// The live notification card stops including a completion at read time.
			// Its worker may still finish locating the question in an earlier reply.
			if view := p.Sessions.GetShared(r.SessionID); view != nil && view.Operational != nil {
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
		} else if activityResolved(p, r) {
			finishActivity(s, p, key, r)
		} else if r.Kind != core.ActivityForm {
			// Only a current form publication knows its route. During
			// reconnect the old display session may already be muted.
			if record := p.Records.GetShared(r.SessionID); record.NotificationsIgnored {
				r.State = store.ActivitySuppressed
				s.Rows[key] = r
			}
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
		s.HighWaterSeq++
		r.Seq = s.HighWaterSeq
		if r.Kind == core.ActivityResponse {
			r.Historical = true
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
			if r.Historical {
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
		return cmp.Compare(a.Completion.CompletedOrdinal, b.Completion.CompletedOrdinal)
	})
	blocked := map[string]bool{}
	for _, r := range completions {
		if r.State == store.ActivityRetained && r.Seq > s.ReadThroughSeq {
			blocked[r.SessionID] = true
		}
		if !blocked[r.SessionID] {
			s.Cutoffs[r.SessionID] = max(s.Cutoffs[r.SessionID], r.Completion.CompletedOrdinal)
		}
		if r.State != store.ActivityRetained && r.Completion.CompletedOrdinal <= s.Cutoffs[r.SessionID] {
			delete(s.Rows, activityKey(r.ActivityFeedEntry))
		}
	}
}

func (r *RuntimeState) updateActivity(p *wiretypes.RuntimeProjection, through uint64) (*core.ActivityFeed, error) {
	o := &r.activity
	o.mu.Lock()
	defer o.mu.Unlock()
	current := o.current.Load()
	if current == nil {
		return nil, fmt.Errorf("Activity unavailable")
	}
	if p != nil && p.ActivityFeed != current.feed {
		return current.feed, nil
	} // a read already woke the follower
	before := current.state
	after := *before
	after.Rows = maps.Clone(before.Rows)
	after.Cutoffs = maps.Clone(before.Cutoffs)
	if p != nil {
		var decisions []core.ActivityFeedEntry
		if p.ActivityDecisionSeq > before.DecisionSeq {
			var err error
			decisions, err = store.LoadDecisionActivity(before.DecisionSeq, p.ActivityDecisionSeq)
			if err != nil {
				return nil, err
			}
			after.DecisionSeq = p.ActivityDecisionSeq
		}
		reconcileActivity(&after, p, decisions...)
	}
	advanceActivity(&after, through)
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

func runActivityFeedTracker(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	if core.UpgradeWaitForStartupRecovery(cancellation) != nil {
		return nil
	}
	revisions := state.Revisions()
	defer revisions.Close()
	backoff := alertRetryFirst
	for cancellation.Err() == nil {
		revisions.BorrowAndUpdate()
		p, err := state.runtimePublication()
		if err != nil {
			return err
		}
		var observation notificationObservation = notificationObservationDeferred{}
		if admission, err := core.UpgradeActivityUnlessDraining("Activity reconciliation"); err == nil {
			_, err = state.updateActivity(&p, 0)
			admission.Release()
			observation = notificationObservationObserved{}
			if err != nil {
				slog.Warn("Activity reconciliation failed, retrying", "error", err)
				observation = notificationObservationFailed{}
			}
		}
		proceed, err := waitForNotificationChange(ctx, observation, revisions, cancellation, backoff)
		if err != nil || !proceed {
			return err
		}
		if _, failed := observation.(notificationObservationFailed); failed {
			backoff = min(backoff*2, alertRetryLongest)
		} else {
			backoff = alertRetryFirst
		}
	}
	return nil
}
