package tui

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const testPriorityIncarnation = "test-incarnation"

func nextTestPriorityRevision(d *DashboardState) uint64 {
	var rev uint64
	if d.activity.decisions != nil {
		rev = max(rev, d.activity.decisions.Revision)
	}
	if d.activity.activity != nil {
		rev = max(rev, d.activity.activity.Revision)
	}
	return rev + 1
}

// setTestPriority installs explicit PriorityNotifications and PriorityActivity
// projections directly for tests that assert daemon-projection behavior.
func setTestPriority(d *DashboardState, decItems, actItems []core.PriorityItem) {
	rev := nextTestPriorityRevision(d)
	waiting := make([]string, 0, len(decItems))
	seen := map[string]struct{}{}
	for _, item := range decItems {
		if _, ok := seen[item.SessionID]; !ok {
			seen[item.SessionID] = struct{}{}
			waiting = append(waiting, item.SessionID)
		}
	}
	var readThrough uint64
	if d.activity.activity != nil && d.activity.activity.Incarnation == testPriorityIncarnation {
		readThrough = d.activity.activity.ReadThroughSeq
	}
	var highWater uint64
	unread := 0
	for i := range actItems {
		if actItems[i].Seq == 0 {
			actItems[i].Seq = uint64(i + 1)
		}
		if actItems[i].UnreadSeq == 0 {
			actItems[i].UnreadSeq = actItems[i].Seq
		}
		highWater = max(highWater, actItems[i].Seq, actItems[i].UnreadSeq)
		if actItems[i].Kind != core.PriorityKindLaunch && actItems[i].UnreadSeq > readThrough {
			unread++
		}
	}
	dec := &core.PriorityNotifications{
		Incarnation:       testPriorityIncarnation,
		Revision:          rev,
		Items:             decItems,
		Count:             len(decItems),
		WaitingSessionIDs: waiting,
	}
	act := &core.PriorityActivity{
		Incarnation:    testPriorityIncarnation,
		Revision:       rev,
		ReadThroughSeq: readThrough,
		HighWaterSeq:   highWater,
		UnreadCount:    unread,
		Items:          actItems,
	}
	d.SetPriority(dec, act)
}

// projectTestPriority derives genuine daemon PriorityNotifications and
// PriorityActivity projections via core.ProjectPriority from the dashboard's
// current test fixture state (sessions, decision cards, notification cards,
// attention, verdicts, and pending elicitations).
func projectTestPriority(d *DashboardState) {
	state := d.state.Get()
	details := *d.sessionDetails.Get()
	sessions := make(map[string]core.PriorityProjectionSession, state.Sessions.Len())
	for id, record := range state.Sessions.All() {
		att, _ := d.servedAttention.Get().Get(id)
		var failureGen uint64 = 1
		if target, ok := d.notificationDismissals.Get().Get(id); ok {
			if f, ok := target.(core.NotificationDismissalFailure); ok && f.Value.Generation > 0 {
				failureGen = f.Value.Generation
			}
		}
		verdict := d.verdict(id)
		var work, liveWork *core.WorkCompleteNotice
		if verdict.WorkComplete != nil {
			copied := *verdict.WorkComplete
			work = &copied
			liveWork = &copied
		}
		decisionVisible := !record.Archived && record.State != core.SessionStateStopped && record.State != core.SessionStateLost
		sessions[id] = core.PriorityProjectionSession{
			Record:           *record,
			DecisionVisible:  decisionVisible,
			IsSubagent:       state.Subagents.ContainsKey(id),
			Attention:        att,
			FailureGen:       failureGen,
			WorkComplete:     work,
			LiveWorkComplete: liveWork,
		}
	}

	cards := slices.Clone(d.decisionCards.Get().list)
	var forms []core.ActivityFeedEntry
	var entries []core.ActivityFeedEntry
	var answers []core.ActivityFeedEntry

	for _, card := range cards {
		entries = append(entries, core.ActivityFeedEntry{
			Kind:          core.ActivityDecision,
			SessionID:     card.SessionID,
			DecisionID:    card.DecisionID,
			Headline:      card.Headline,
			ReviewCheckin: card.IsReviewCheckin(),
			CreatedAtMs:   card.CreatedAtMs,
		})
	}

	if published := d.notificationCards; published != nil {
		for _, sid := range slices.Sorted(published.Keys()) {
			card := published.GetShared(sid)
			if card == nil {
				continue
			}
			for i := range card.Entries {
				comp := card.Entries[i]
				entry := core.ActivityFeedEntry{
					Kind:        core.ActivityCompletion,
					SessionID:   sid,
					CreatedAtMs: comp.CompletedAtMs,
					Completion:  &comp,
				}
				entries = append(entries, entry)
				if comp.Relevance != nil && comp.Relevance.Answer {
					answers = append(answers, entry)
				}
			}
			if card.Form != nil {
				holder := card.ItemDestination(sid, len(card.Entries))
				msg := card.Form.Message
				formEntry := core.ActivityFeedEntry{
					Kind:        core.ActivityForm,
					SessionID:   sid,
					Holder:      holder,
					RequestID:   card.Form.RequestID,
					Native:      card.Form.IsNative(),
					FormMessage: &msg,
					CreatedAtMs: card.Form.RaisedAtMs,
				}
				forms = append(forms, formEntry)
				entries = append(entries, formEntry)
			}
		}
	} else {
		for _, sid := range slices.Sorted(state.Sessions.Keys()) {
			att, _ := d.servedAttention.Get().Get(sid)
			if att != core.SessionAttentionNeedsInput && att != core.SessionAttentionImportant {
				continue
			}
			detail := details[sid]
			createdAt := testSessionFallbackMs(sessions[sid].Record, detail)
			if att == core.SessionAttentionNeedsInput && detail != nil && len(detail.pendingElicitations) > 0 {
				req := detail.pendingElicitations[0]
				msg := req.Message
				formEntry := core.ActivityFeedEntry{
					Kind:        core.ActivityForm,
					SessionID:   sid,
					Holder:      sid,
					RequestID:   req.ID,
					FormMessage: &msg,
					CreatedAtMs: createdAt,
				}
				forms = append(forms, formEntry)
				entries = append(entries, formEntry)
				continue
			}
			comp := core.NotificationStackEntry{
				CompletedOrdinal: 1,
				CompletedAtMs:    createdAt,
				Kind:             core.NotificationKindImportant,
				Message:          core.EntryMessageNone{},
			}
			if att == core.SessionAttentionNeedsInput {
				comp.Kind = core.NotificationKindNeedsInput
			}
			if detail != nil && detail.questionMessage != nil {
				comp.Message = core.EntryMessageFound{Value: *detail.questionMessage}
			}
			entries = append(entries, core.ActivityFeedEntry{
				Kind:        core.ActivityCompletion,
				SessionID:   sid,
				CreatedAtMs: createdAt,
				Completion:  &comp,
			})
		}
	}

	for _, sid := range slices.Sorted(state.Sessions.Keys()) {
		s := sessions[sid]
		if s.Attention == core.SessionAttentionFailed || s.Attention == core.SessionAttentionUnreachable {
			headline := ""
			if s.Record.LastError != nil {
				headline = *s.Record.LastError
			}
			createdAt := testSessionFallbackMs(s.Record, details[sid])
			entries = append(entries, core.ActivityFeedEntry{
				Kind:             core.ActivityFailure,
				SessionID:        sid,
				Headline:         headline,
				FailureAttention: s.Attention,
				FailureGen:       s.FailureGen,
				CreatedAtMs:      createdAt,
			})
		}
		if s.WorkComplete != nil {
			createdAt := s.WorkComplete.IdleSinceMs
			if s.WorkComplete.ReplyID != "" && s.WorkComplete.CompletedAtMs > 0 {
				createdAt = s.WorkComplete.CompletedAtMs
			}
			entries = append(entries, core.ActivityFeedEntry{
				Kind:        core.ActivityWorkComplete,
				SessionID:   sid,
				EpisodeID:   s.WorkComplete.EpisodeID,
				ReplyID:     s.WorkComplete.ReplyID,
				CreatedAtMs: createdAt,
			})
		}
	}

	entrySortID := func(e core.ActivityFeedEntry) string {
		if e.DecisionID != "" {
			return e.DecisionID
		}
		if e.RequestID != "" {
			return e.SessionID + ":" + e.RequestID
		}
		if e.EpisodeID != "" {
			return e.SessionID + ":" + e.EpisodeID
		}
		return e.SessionID
	}
	slices.SortStableFunc(entries, func(a, b core.ActivityFeedEntry) int {
		return cmp.Or(
			cmp.Compare(a.CreatedAtMs, b.CreatedAtMs),
			boolCompare(a.Kind == core.ActivityDecision, b.Kind == core.ActivityDecision),
			strings.Compare(entrySortID(b), entrySortID(a)),
		)
	})
	formSeqBySlot := map[string]uint64{}
	for i := range entries {
		entries[i].Seq = uint64(i + 1)
		if entries[i].Kind == core.ActivityForm {
			formSeqBySlot[core.FormSlotKey(entries[i].Holder, entries[i].Native, entries[i].RequestID)] = entries[i].Seq
		}
	}
	for i := range forms {
		if seq, ok := formSeqBySlot[core.FormSlotKey(forms[i].Holder, forms[i].Native, forms[i].RequestID)]; ok {
			forms[i].Seq = seq
			forms[i].OccurrenceSeq = seq
		}
	}
	var readThrough uint64
	if d.activity.activity != nil && d.activity.activity.Incarnation == testPriorityIncarnation {
		readThrough = d.activity.activity.ReadThroughSeq
	}
	feed := &core.ActivityFeed{
		Incarnation:    testPriorityIncarnation,
		ReadThroughSeq: readThrough,
		HighWaterSeq:   uint64(len(entries)),
		Entries:        entries,
		Answers:        answers,
	}
	dec, act := core.ProjectPriority(core.PriorityProjectionInput{
		Incarnation: testPriorityIncarnation,
		Sessions:    sessions,
		Cards:       cards,
		Forms:       forms,
		Feed:        feed,
	})
	rev := nextTestPriorityRevision(d)
	dec.Revision = rev
	act.Revision = rev
	d.SetPriority(&dec, &act)
}

func testSessionFallbackMs(record core.SessionRecord, detail *SessionDetail) int64 {
	if detail != nil && detail.lastActivityAtMs != nil {
		return int64(*detail.lastActivityAtMs)
	}
	if ts, err := time.Parse(time.RFC3339, record.UpdatedAt); err == nil {
		return ts.UnixMilli()
	}
	return 0
}

func boolCompare(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return 1
	}
	return -1
}

// setDecisionCardsForTest installs DecisionCard bodies and updates Priority
// projections via core.ProjectPriority.
func setDecisionCardsForTest(d *DashboardState, cards []core.DecisionCard) {
	d.SetDecisionCards(cards)
	projectTestPriority(d)
}

// setNotificationCardsForTest installs legacy notification cards and updates
// Priority projections via core.ProjectPriority.
func setNotificationCardsForTest(d *DashboardState, cards *core.SnapshotMap[string, wiretypes.NotificationCard]) {
	d.SetNotificationCards(cards)
	projectTestPriority(d)
}
