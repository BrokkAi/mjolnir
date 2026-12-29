package core

import (
	"fmt"
	"iter"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type PriorityItemKind string

const (
	PriorityKindDecision    PriorityItemKind = "decision"
	PriorityKindElicitation PriorityItemKind = "elicitation"
	PriorityKindNative      PriorityItemKind = "native"
	PriorityKindFollowUp    PriorityItemKind = "follow_up"
	PriorityKindUpdate      PriorityItemKind = "update"
	PriorityKindForm        PriorityItemKind = "form"
	PriorityKindResponse    PriorityItemKind = "response"
	PriorityKindFailure     PriorityItemKind = "failure"
	PriorityKindLaunch      PriorityItemKind = "launch"
)

type PriorityReason string

const (
	PriorityReasonAnswer        PriorityReason = "answer"
	PriorityReasonWorkComplete  PriorityReason = "work_complete"
	PriorityReasonReviewCheckin PriorityReason = "review_checkin"
)

type PriorityActions struct {
	QuickReply          bool `json:"quick_reply,omitempty"`
	Suspend             bool `json:"suspend,omitempty"`
	Dismiss             bool `json:"dismiss,omitempty"`
	IgnoreFollowUps     bool `json:"ignore_follow_ups,omitempty"`
	AckWorkOnOpen       bool `json:"ack_work_on_open,omitempty"`
	Skip                bool `json:"skip,omitempty"`
	OpenSession         bool `json:"open_session,omitempty"`
	OpenInNotifications bool `json:"open_in_notifications,omitempty"`
}
type PriorityMessageRef struct {
	MessageID      string `json:"message_id,omitempty"`
	ThroughOrdinal uint64 `json:"through_ordinal,omitempty"`
	Revision       uint64 `json:"revision,omitempty"`
}
type PriorityFormRef struct {
	Holder     string `json:"holder"`
	RequestID  string `json:"request_id"`
	RaisedAtMs int64  `json:"raised_at_ms"`
	Native     bool   `json:"native,omitempty"`
	Message    string `json:"message"`
	// Words is Message in pieces, when it is a sentence of ours. A client gets
	// the message in its own language instead (PriorityFormRef.In).
	Words *l10n.Message `json:"-"`
}
type PriorityLaunchRef struct {
	LaunchID    string `json:"launch_id"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Error       string `json:"error,omitempty"`
}
type PriorityItem struct {
	ID               string                   `json:"id"`
	Seq              uint64                   `json:"seq,omitempty"`
	UnreadSeq        uint64                   `json:"unread_seq,omitempty"`
	SessionID        string                   `json:"session_id"`
	TargetSessionID  string                   `json:"target_session_id,omitempty"`
	Kind             PriorityItemKind         `json:"kind"`
	Reasons          []PriorityReason         `json:"reasons,omitempty"`
	GroupTier        int                      `json:"group_tier,omitempty"`
	CreatedAtMs      int64                    `json:"created_at_ms"`
	Historical       bool                     `json:"historical,omitempty"`
	Importance       int                      `json:"importance,omitempty"`
	Headline         string                   `json:"headline,omitempty"`
	FailureAttention SessionAttention         `json:"failure_attention,omitempty"`
	DecisionID       string                   `json:"decision_id,omitempty"`
	EpisodeID        string                   `json:"episode_id,omitempty"`
	ReviewCheckin    bool                     `json:"review_checkin,omitempty"`
	Response         *ActivityResponseContent `json:"response,omitempty"`
	Message          *PriorityMessageRef      `json:"message,omitempty"`
	Form             *PriorityFormRef         `json:"form,omitempty"`
	Launch           *PriorityLaunchRef       `json:"launch,omitempty"`
	Actions          PriorityActions          `json:"actions"`
}
type PriorityNotifications struct {
	Incarnation       string         `json:"incarnation"`
	Revision          uint64         `json:"revision"`
	Items             []PriorityItem `json:"items"`
	Count             int            `json:"count"`
	WaitingSessionIDs []string       `json:"waiting_session_ids"`
	// UnlistedItems still wait, but Items leaves them out while their session
	// cannot show them: its worker is unreachable or has not reported yet,
	// the session has failed, or, for a form, a lifecycle operation holds the
	// session. Each keeps the ID it has in Items. Count and WaitingSessionIDs
	// cover Items only.
	UnlistedItems []PriorityItem `json:"unlisted_items,omitempty"`
}
type PriorityActivity struct {
	Incarnation    string         `json:"incarnation"`
	Revision       uint64         `json:"revision"`
	ReadThroughSeq uint64         `json:"read_through_seq"`
	HighWaterSeq   uint64         `json:"high_water_seq"`
	UnreadCount    int            `json:"unread_count"`
	Items          []PriorityItem `json:"items"`
}
type PriorityActionKind string

const (
	PriorityActionDismiss         PriorityActionKind = "dismiss"
	PriorityActionAcknowledgeWork PriorityActionKind = "acknowledge_work"
)

type PriorityActionResult struct {
	Incarnation           string `json:"incarnation"`
	NotificationsRevision uint64 `json:"notifications_revision"`
	ActivityRevision      uint64 `json:"activity_revision"`
}

type PriorityActionRequest struct {
	SessionID string             `json:"session_id"`
	ItemID    string             `json:"item_id"`
	Action    PriorityActionKind `json:"action"`
	EpisodeID string             `json:"episode_id,omitempty"`
}

func PriorityReplyItemID(sessionID, replyID string) string {
	return "reply:" + sessionID + ":" + replyID
}
func PriorityTurnItemID(sessionID, episodeID string) string {
	return "turn:" + sessionID + ":" + episodeID
}
func PriorityAnswerOrdinalItemID(sessionID string, ordinal uint64) string {
	return fmt.Sprintf("answer:%s:%d", sessionID, ordinal)
}
func PriorityDecisionItemID(id string) string { return "decision:" + id }
func PriorityResponseItemID(id string) string { return "response:" + id }

// FormSlotKey identifies the reusable slot of a pending form across routing
// changes, normalizing reviewer question IDs in one place.
func FormSlotKey(holder string, native bool, requestID string) string {
	return fmt.Sprintf("%q:%t:%q", holder, native, CanonicalFormRequestID(holder, native, requestID))
}

// CanonicalFormRequestID is the ID the holder itself gives the request: the
// review host's mirror routes a reviewer's question under its own ID.
func CanonicalFormRequestID(holder string, native bool, requestID string) string {
	if role, inner, ok := ParseReviewerQuestionID(requestID); !native && ok && role == holder {
		return inner
	}
	return requestID
}

// FormOccurrenceChanged reports whether two observations of the same form slot
// belong to different occurrences.
func FormOccurrenceChanged(prev, next ActivityFeedEntry) bool {
	return prev.OccurrenceSeq > 0 && next.OccurrenceSeq > 0 && prev.OccurrenceSeq != next.OccurrenceSeq ||
		prev.CreatedAtMs > 0 && next.CreatedAtMs > 0 && prev.CreatedAtMs != next.CreatedAtMs
}

func PriorityFormItemID(kind PriorityItemKind, holder string, native bool, requestID string, seq uint64) string {
	id := string(kind) + ":" + FormSlotKey(holder, native, requestID)
	if seq > 0 {
		id += fmt.Sprintf(":%d", seq)
	}
	return id
}

// ParsePriorityFollowUpSubject parses a subject within its known session, preserving colons in IDs.
func ParsePriorityFollowUpSubject(sessionID, itemID string) (kind string, id string, ordinal uint64, ok bool) {
	if sessionID == "" {
		return "", "", 0, false
	}
	for _, prefix := range []string{"reply", "turn", "answer"} {
		rest, found := strings.CutPrefix(itemID, prefix+":"+sessionID+":")
		if !found {
			continue
		}
		if rest == "" {
			return "", "", 0, false
		}
		if prefix == "answer" {
			n, err := strconv.ParseUint(rest, 10, 64)
			if err != nil || n == 0 || strconv.FormatUint(n, 10) != rest {
				return "", "", 0, false
			}
			return prefix, "", n, true
		}
		return prefix, rest, 0, true
	}
	return "", "", 0, false
}
func PriorityReferences(decisions *PriorityNotifications, activity *PriorityActivity) iter.Seq[PriorityItem] {
	return func(yield func(PriorityItem) bool) {
		if decisions != nil {
			for _, item := range decisions.Items {
				if !yield(item) {
					return
				}
			}
		}
		if activity != nil {
			for _, item := range activity.Items {
				if !yield(item) {
					return
				}
			}
		}
	}
}

// In is the notifications with their questions in l's language; n itself when
// none was asked in pieces.
func (n *PriorityNotifications) In(l l10n.Localizer) *PriorityNotifications {
	if n == nil {
		return nil
	}
	items, unlisted := priorityItemsIn(n.Items, l), priorityItemsIn(n.UnlistedItems, l)
	if items == nil && unlisted == nil {
		return n
	}
	worded := *n
	if items != nil {
		worded.Items = items
	}
	if unlisted != nil {
		worded.UnlistedItems = unlisted
	}
	return &worded
}

// In is the activity with its questions in l's language; a itself when none was
// asked in pieces.
func (a *PriorityActivity) In(l l10n.Localizer) *PriorityActivity {
	if a == nil {
		return nil
	}
	items := priorityItemsIn(a.Items, l)
	if items == nil {
		return a
	}
	worded := *a
	worded.Items = items
	return &worded
}

// In is the form with its message in l's language.
func (f *PriorityFormRef) In(l l10n.Localizer) *PriorityFormRef {
	worded := *f
	worded.Message = f.Words.WordedAs(f.Message, l)
	return &worded
}

// priorityItemsIn is a copy of items with their questions in l's language, or
// nil when none was asked in pieces. Clients share the items.
func priorityItemsIn(items []PriorityItem, l l10n.Localizer) []PriorityItem {
	var worded []PriorityItem
	for i := range items {
		if form := items[i].Form; form != nil && form.Words != nil {
			if worded == nil {
				worded = slices.Clone(items)
			}
			worded[i].Form = form.In(l)
		}
	}
	return worded
}

// Drawn is the notifications as a browser draws them: every item is
// PriorityItem.Drawn. n itself stays raw, because the TUI and the guardian
// read it as written.
func (n *PriorityNotifications) Drawn() *PriorityNotifications {
	if n == nil {
		return nil
	}
	drawn := *n
	drawn.Items = priorityItemsDrawn(n.Items)
	drawn.UnlistedItems = priorityItemsDrawn(n.UnlistedItems)
	return &drawn
}

// Drawn is the activity as a browser draws it: every item is
// PriorityItem.Drawn. a itself stays raw.
func (a *PriorityActivity) Drawn() *PriorityActivity {
	if a == nil {
		return nil
	}
	drawn := *a
	drawn.Items = priorityItemsDrawn(a.Items)
	return &drawn
}

// Drawn is the item as a browser draws it: SanitizeTerminalText removes
// escape sequences and other draw controls from every text a person reads
// (the headline, the form's message, and the answer's choice and note). An
// agent, an MCP server or the guardian model wrote those texts, and a
// sequence's payload would otherwise draw as visible text or reorder what the
// person reads. The launch error, which a provisioning tool may have written,
// is a report whose exact characters matter, so VisibleReport escapes its
// controls in place instead. IDs and references stay as received: they are
// keys, not labels. The item itself stays raw, because the TUI and the
// guardian read it as written.
func (i *PriorityItem) Drawn() PriorityItem {
	drawn := *i
	drawn.Headline = SanitizeTerminalText(i.Headline)
	if launch := i.Launch; launch != nil {
		copied := *launch
		copied.Error = VisibleReport(launch.Error)
		drawn.Launch = &copied
	}
	if form := i.Form; form != nil {
		copied := *form
		copied.Message = SanitizeTerminalText(form.Message)
		drawn.Form = &copied
	}
	if response := i.Response; response != nil {
		copied := *response
		copied.Choice = SanitizeTerminalText(response.Choice)
		copied.Note = SanitizeTerminalText(response.Note)
		drawn.Response = &copied
	}
	return drawn
}

// priorityItemsDrawn is a copy of items with each drawn. A nil list stays nil.
func priorityItemsDrawn(items []PriorityItem) []PriorityItem {
	if items == nil {
		return nil
	}
	drawn := make([]PriorityItem, len(items))
	for i := range items {
		drawn[i] = items[i].Drawn()
	}
	return drawn
}

func TerminalPriorityActivity(a *PriorityActivity) *PriorityActivity {
	if a == nil {
		return nil
	}
	found := false
	for _, item := range a.Items {
		if item.Kind == PriorityKindLaunch {
			found = true
			break
		}
	}
	if !found {
		return a
	}
	result := *a
	result.Items = make([]PriorityItem, 0, len(a.Items))
	for _, item := range a.Items {
		if item.Kind != PriorityKindLaunch {
			result.Items = append(result.Items, item)
		}
	}
	return &result
}

// PriorityProjectionSession gathers the session-owned facts used by both views.
type PriorityProjectionSession struct {
	Record           SessionRecord
	DecisionVisible  bool
	IsSubagent       bool
	Attention        SessionAttention
	FailureGen       uint64
	WorkComplete     *WorkCompleteNotice
	LiveWorkComplete *WorkCompleteNotice
	ContentRevisions map[string]uint64
}

type PriorityProjectionInput struct {
	// WorkCompleteIDs optionally indexes sessions with a work-complete notice.
	WorkCompleteIDs map[string]struct{}
	Incarnation     string
	Sessions        map[string]PriorityProjectionSession
	Cards           []DecisionCard
	Forms           []ActivityFeedEntry
	// WaitingForms and OpenWork still wait though Forms and the sessions'
	// WorkComplete may leave them out: the forms a worker last reported or,
	// before it reports after a restart, the store still holds pending, and
	// the finished work nobody has acknowledged, by session. Those that Items
	// does not list become UnlistedItems.
	WaitingForms []ActivityFeedEntry
	OpenWork     map[string]WorkCompleteNotice
	Feed         *ActivityFeed
	// RecordedSeq is the Activity sequence an event was first recorded at, or 0
	// when it is not recorded yet. The daemon records an event once, so the
	// sequence outlives a list that drops the item and shows it again.
	RecordedSeq func(ActivityFeedEntry) uint64
}

// ProjectPriority derives the two immutable user-facing queues from durable facts.
func ProjectPriority(in PriorityProjectionInput) (PriorityNotifications, PriorityActivity) {
	d := PriorityNotifications{Incarnation: in.Incarnation, Items: []PriorityItem{}, WaitingSessionIDs: []string{}}
	a := PriorityActivity{Incarnation: in.Incarnation, Items: []PriorityItem{}}
	if in.Feed != nil {
		a.ReadThroughSeq = in.Feed.ReadThroughSeq
		a.HighWaterSeq = in.Feed.HighWaterSeq
	}
	groups := map[string][]PriorityItem{}
	positions := map[string]int{}
	open := map[string]bool{}
	recorded := func(event ActivityFeedEntry) uint64 {
		if in.RecordedSeq == nil {
			return 0
		}
		return in.RecordedSeq(event)
	}
	add := func(item PriorityItem) {
		positions[item.ID] = len(groups[item.SessionID])
		groups[item.SessionID] = append(groups[item.SessionID], item)
	}
	for _, c := range in.Cards {
		s, ok := in.Sessions[c.SessionID]
		if !ok || s.Record.Archived || !s.DecisionVisible {
			continue
		}
		// Card bodies, including headlines, arrive on the decision-card stream.
		item := PriorityItem{ID: PriorityDecisionItemID(c.DecisionID), Seq: recorded(ActivityFeedEntry{Kind: ActivityDecision, SessionID: c.SessionID, DecisionID: c.DecisionID}), SessionID: c.SessionID, Kind: PriorityKindDecision, DecisionID: c.DecisionID, ReviewCheckin: c.IsReviewCheckin(), CreatedAtMs: c.CreatedAtMs, Actions: PriorityActions{Dismiss: !c.IsReviewCheckin(), Skip: true, OpenSession: true}}
		if item.ReviewCheckin {
			item.Reasons = []PriorityReason{PriorityReasonReviewCheckin}
		}
		add(item)
		open[c.DecisionID] = true
	}
	liveForms := map[string]ActivityFeedEntry{}
	for _, f := range in.Forms {
		s, ok := in.Sessions[f.SessionID]
		if !ok || s.Record.Archived || !s.DecisionVisible {
			continue
		}
		item := priorityFormItem(f, recorded(f))
		if _, dup := positions[item.ID]; dup {
			continue
		}
		add(item)
		liveForms[FormSlotKey(f.Holder, f.Native, f.RequestID)] = f
	}
	if in.Feed != nil {
		for _, e := range in.Feed.Answers {
			s, ok := in.Sessions[e.SessionID]
			if !ok || s.Record.Archived || !s.DecisionVisible || s.Record.NotificationsIgnored || s.Record.WorkCompleteIgnored || e.AnswerDismissed || e.Completion == nil || s.Record.CompletionDiscarded(e.Completion) {
				continue
			}
			c := e.Completion
			ref := &PriorityMessageRef{ThroughOrdinal: c.CompletedOrdinal, Revision: c.MessageRevision}
			id := PriorityAnswerOrdinalItemID(e.SessionID, c.CompletedOrdinal)
			if m, ok := c.Message.(EntryMessageFound); ok && m.Value != "" {
				id = PriorityReplyItemID(e.SessionID, m.Value)
				ref.MessageID = m.Value
				ref.ThroughOrdinal = 0
				ref.Revision = priorityContentRevision(s, m.Value, ref.Revision)
			}
			importance := 0
			if c.Relevance != nil {
				importance = c.Relevance.Importance
			}
			item := PriorityItem{ID: id, Seq: e.Seq, SessionID: e.SessionID, Kind: PriorityKindFollowUp, GroupTier: 1, CreatedAtMs: e.CreatedAtMs, Reasons: []PriorityReason{PriorityReasonAnswer}, Importance: importance, Message: ref, Actions: PriorityActions{QuickReply: true, Dismiss: true, IgnoreFollowUps: true, Skip: true, OpenSession: true}}
			if i, found := positions[id]; found {
				old := &groups[e.SessionID][i]
				old.Seq = minPositive(old.Seq, item.Seq)
				old.CreatedAtMs = minPositive(old.CreatedAtMs, item.CreatedAtMs)
				old.Importance = max(old.Importance, item.Importance)
				old.Message.Revision = max(old.Message.Revision, item.Message.Revision)
			} else {
				add(item)
			}
		}
	}
	idsWithWork := maps.Keys(in.Sessions)
	if in.WorkCompleteIDs != nil {
		idsWithWork = maps.Keys(in.WorkCompleteIDs)
	}
	for sid := range idsWithWork {
		// Read the field in place: most sessions have no notice, and copying
		// each record to find that out dominates with thousands of sessions.
		if in.Sessions[sid].WorkComplete == nil {
			continue
		}
		s := in.Sessions[sid]
		w := s.WorkComplete
		if !s.followsUpWork() || !s.Record.State.CanShowWorkComplete() || s.Attention == SessionAttentionNeedsInput || s.Attention == SessionAttentionFailed || s.Attention == SessionAttentionUnreachable {
			continue
		}
		suppressed := false
		for _, item := range groups[sid] {
			if item.GroupTier == 0 {
				suppressed = true
				break
			}
		}
		if suppressed {
			continue
		}
		work := priorityWorkItem(s, sid, w, recorded)
		if i, found := positions[work.ID]; found {
			item := &groups[sid][i]
			item.Reasons = addPriorityReason(item.Reasons, PriorityReasonWorkComplete)
			item.EpisodeID = work.EpisodeID
			item.Seq = minPositive(item.Seq, work.Seq)
			item.CreatedAtMs = minPositive(item.CreatedAtMs, work.CreatedAtMs)
			item.Actions = work.Actions
			if work.Message != nil && item.Message != nil {
				item.Message.Revision = max(item.Message.Revision, work.Message.Revision)
			}
		} else {
			add(work)
		}
	}
	ids := make([]string, 0, len(groups))
	for id, items := range groups {
		ids = append(ids, id)
		sort.Slice(items, func(i, j int) bool {
			if items[i].GroupTier != items[j].GroupTier {
				return items[i].GroupTier < items[j].GroupTier
			}
			if items[i].CreatedAtMs != items[j].CreatedAtMs {
				return items[i].CreatedAtMs > items[j].CreatedAtMs
			}
			return items[i].ID < items[j].ID
		})
	}
	newest := func(id string) int64 {
		n := groups[id][0].CreatedAtMs
		for _, i := range groups[id] {
			n = max(n, i.CreatedAtMs)
		}
		return n
	}
	sort.Slice(ids, func(i, j int) bool {
		x, y := ids[i], ids[j]
		if groups[x][0].GroupTier != groups[y][0].GroupTier {
			return groups[x][0].GroupTier < groups[y][0].GroupTier
		}
		if newest(x) != newest(y) {
			return newest(x) > newest(y)
		}
		return x < y
	})
	for _, id := range ids {
		d.Items = append(d.Items, groups[id]...)
		d.WaitingSessionIDs = append(d.WaitingSessionIDs, id)
	}
	d.Count = len(d.Items)
	d.UnlistedItems = priorityUnlisted(in, d.Items, positions, recorded)
	projectPriorityActivity(&a, in, open, liveForms)
	return d, a
}

// priorityFormItem is the Notifications item of form f, recorded at seq.
func priorityFormItem(f ActivityFeedEntry, seq uint64) PriorityItem {
	occ := f.OccurrenceSeq
	if occ == 0 {
		occ = f.Seq
	}
	kind := PriorityKindElicitation
	if f.Native {
		kind = PriorityKindNative
	}
	id := PriorityFormItemID(kind, f.Holder, f.Native, f.RequestID, occ)
	if occ == 0 && f.CreatedAtMs > 0 {
		id = fmt.Sprintf("%s:t:%d", id, f.CreatedAtMs)
	}
	message := ""
	if f.FormMessage != nil {
		message = *f.FormMessage
	}
	return PriorityItem{ID: id, Seq: seq, SessionID: f.SessionID, TargetSessionID: f.Holder, Kind: kind, CreatedAtMs: f.CreatedAtMs, Form: &PriorityFormRef{Holder: f.Holder, RequestID: f.RequestID, RaisedAtMs: f.CreatedAtMs, Native: f.Native, Message: message, Words: f.FormWords}, Actions: PriorityActions{QuickReply: f.Native, Skip: true, OpenSession: true}}
}

// priorityWorkItem is the Notifications item of session s's finished work w,
// whose session ID is sid.
func priorityWorkItem(s PriorityProjectionSession, sid string, w *WorkCompleteNotice, recorded func(ActivityFeedEntry) uint64) PriorityItem {
	item := PriorityItem{ID: PriorityTurnItemID(sid, w.EpisodeID), Seq: recorded(ActivityFeedEntry{Kind: ActivityWorkComplete, SessionID: sid, EpisodeID: w.EpisodeID}), SessionID: sid, Kind: PriorityKindFollowUp, GroupTier: 1, CreatedAtMs: w.IdleSinceMs, Reasons: []PriorityReason{PriorityReasonWorkComplete}, EpisodeID: w.EpisodeID, Actions: PriorityActions{QuickReply: true, Suspend: true, Dismiss: true, IgnoreFollowUps: true, AckWorkOnOpen: true, Skip: true, OpenSession: true}}
	if w.ReplyID != "" {
		item.ID = PriorityReplyItemID(sid, w.ReplyID)
		item.Message = &PriorityMessageRef{MessageID: w.ReplyID, Revision: s.ContentRevisions[w.ReplyID]}
		if w.CompletedAtMs > 0 {
			item.CreatedAtMs = w.CompletedAtMs
		}
	}
	return item
}

// followsUpWork is whether Notifications shows the session's finished work at
// all: not when the session is hidden, archived, muted or a sub-agent, or its
// finished work is ignored.
func (s *PriorityProjectionSession) followsUpWork() bool {
	return !s.Record.Archived && s.DecisionVisible && !s.Record.NotificationsIgnored && !s.Record.WorkCompleteIgnored && !s.IsSubagent
}

// cannotReport is whether a session in this state cannot say what it holds:
// its worker is unreachable or has not reported yet, or the session has
// failed.
func (a SessionAttention) cannotReport() bool {
	return a == SessionAttentionFailed || a == SessionAttentionUnreachable || a == SessionAttentionUnknown
}

// priorityUnlisted is what in.WaitingForms and in.OpenWork hold that the
// listed items, whose IDs key listedIDs, leave out. Each is built as Items
// would show it. Notifications' own rules still apply: hidden and archived
// sessions show no form, a session's finished work waits only while the
// session cannot report and Notifications would otherwise follow it up, and
// a question supersedes finished work.
func priorityUnlisted(in PriorityProjectionInput, listed []PriorityItem, listedIDs map[string]int, recorded func(ActivityFeedEntry) uint64) []PriorityItem {
	var items []PriorityItem
	taken := map[string]bool{}
	asks := map[string]bool{}
	for _, item := range listed {
		if item.GroupTier == 0 {
			asks[item.SessionID] = true
		}
	}
	keep := func(item PriorityItem) bool {
		if _, dup := listedIDs[item.ID]; dup || taken[item.ID] {
			return false
		}
		taken[item.ID] = true
		items = append(items, item)
		return true
	}
	shown := func(id string) bool {
		s, ok := in.Sessions[id]
		return ok && !s.Record.Archived && s.DecisionVisible
	}
	for _, f := range in.WaitingForms {
		// Items lists a form only while both its sessions can show it.
		if shown(f.SessionID) && shown(f.Holder) && keep(priorityFormItem(f, recorded(f))) {
			asks[f.SessionID] = true
		}
	}
	for sid, w := range in.OpenWork {
		if s, ok := in.Sessions[sid]; ok && s.followsUpWork() && s.Attention.cannotReport() && !asks[sid] {
			keep(priorityWorkItem(s, sid, &w, recorded))
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAtMs != items[j].CreatedAtMs {
			return items[i].CreatedAtMs > items[j].CreatedAtMs
		}
		return items[i].ID < items[j].ID
	})
	return items
}

func projectPriorityActivity(a *PriorityActivity, in PriorityProjectionInput, open map[string]bool, liveForms map[string]ActivityFeedEntry) {
	if in.Feed == nil {
		return
	}
	entries := append([]ActivityFeedEntry(nil), in.Feed.Entries...)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Seq < entries[j].Seq })
	byID := map[string]int{}
	for _, e := range entries {
		s, hasSession := in.Sessions[e.SessionID]
		if e.Kind == ActivityLaunch {
			if hasSession && (s.Record.Archived || s.Record.NotificationsIgnored) {
				continue
			}
		} else {
			if !hasSession || s.Record.Archived {
				continue
			}
			if s.Record.NotificationsIgnored && !e.ExemptFromMute() {
				continue
			}
		}
		item := PriorityItem{Seq: e.Seq, UnreadSeq: e.Seq, SessionID: e.SessionID, CreatedAtMs: e.CreatedAtMs, Historical: true, Actions: PriorityActions{OpenSession: true}}
		switch e.Kind {
		case ActivityCompletion:
			if e.Completion == nil {
				continue
			}
			c := e.Completion
			answer := c.Relevance != nil && c.Relevance.Answer
			if c.Relevance != nil {
				item.Importance = c.Relevance.Importance
			}
			id := ""
			if m, ok := c.Message.(EntryMessageFound); ok {
				id = m.Value
			}
			if id != "" {
				item.ID = PriorityReplyItemID(e.SessionID, id)
				item.Message = &PriorityMessageRef{MessageID: id, Revision: priorityContentRevision(s, id, c.MessageRevision)}
			} else {
				item.ID = fmt.Sprintf("update:%s:%d", e.SessionID, e.Seq)
				item.Message = &PriorityMessageRef{ThroughOrdinal: c.CompletedOrdinal, Revision: c.MessageRevision}
				if answer {
					item.ID = PriorityAnswerOrdinalItemID(e.SessionID, c.CompletedOrdinal)
				}
			}
			item.Kind = PriorityKindUpdate
			if answer {
				item.Kind = PriorityKindFollowUp
				item.Reasons = []PriorityReason{PriorityReasonAnswer}
			}
		case ActivityWorkComplete:
			item.Kind = PriorityKindFollowUp
			item.EpisodeID = e.EpisodeID
			item.Reasons = []PriorityReason{PriorityReasonWorkComplete}
			item.ID = PriorityTurnItemID(e.SessionID, e.EpisodeID)
			if e.ReplyID != "" {
				item.ID = PriorityReplyItemID(e.SessionID, e.ReplyID)
				item.Message = &PriorityMessageRef{MessageID: e.ReplyID, Revision: s.ContentRevisions[e.ReplyID]}
			}
		case ActivityDecision:
			item.Kind = PriorityKindDecision
			item.ID = PriorityDecisionItemID(e.DecisionID)
			item.DecisionID = e.DecisionID
			item.Headline = e.Headline
			item.ReviewCheckin = e.ReviewCheckin
			item.Historical = !open[e.DecisionID]
			item.Actions.OpenInNotifications = open[e.DecisionID]
		case ActivityResponse:
			item.Kind = PriorityKindResponse
			item.ID = PriorityResponseItemID(e.DecisionID)
			item.DecisionID = e.DecisionID
			item.Headline = e.Headline
			item.Response = e.Response
		case ActivityForm:
			item.Kind = PriorityKindForm
			item.ID = PriorityFormItemID(item.Kind, e.Holder, e.Native, e.RequestID, e.Seq)
			live, hasLive := liveForms[FormSlotKey(e.Holder, e.Native, e.RequestID)]
			item.Historical = e.Historical || !hasLive || live.SessionID != e.SessionID || FormOccurrenceChanged(e, live)
			item.TargetSessionID = e.Holder
			message := ""
			if e.FormMessage != nil {
				message = *e.FormMessage
			}
			item.Form = &PriorityFormRef{Holder: e.Holder, RequestID: e.RequestID, RaisedAtMs: e.CreatedAtMs, Native: e.Native, Message: message, Words: e.FormWords}
		case ActivityFailure:
			item.FailureAttention = e.FailureAttention
			item.Kind = PriorityKindFailure
			item.ID = fmt.Sprintf("failure:%s:%d", e.SessionID, e.Seq)
			item.Headline = e.Headline
			liveFailure := (s.Attention == SessionAttentionFailed || s.Attention == SessionAttentionUnreachable) &&
				s.Attention == e.FailureAttention && s.FailureGen == e.FailureGen
			item.Historical = e.Historical || !liveFailure
		case ActivityLaunch:
			item.Kind = PriorityKindLaunch
			item.ID = "launch:" + e.LaunchID
			item.Launch = &PriorityLaunchRef{LaunchID: e.LaunchID, WorkspaceID: e.LaunchWorkspaceID, Error: e.Headline}
			item.Actions = PriorityActions{}
		default:
			continue
		}
		if s.LiveWorkComplete != nil && s.Record.State.CanShowWorkComplete() && !s.Record.Archived && !s.Record.NotificationsIgnored && !s.IsSubagent && ((e.Kind == ActivityWorkComplete && e.EpisodeID == s.LiveWorkComplete.EpisodeID) || (item.Message != nil && item.Message.MessageID != "" && item.Message.MessageID == s.LiveWorkComplete.ReplyID)) {
			item.Kind = PriorityKindFollowUp
			item.Historical = false
			item.EpisodeID = s.LiveWorkComplete.EpisodeID
			item.Reasons = addPriorityReason(item.Reasons, PriorityReasonWorkComplete)
			item.Actions = PriorityActions{QuickReply: true, Suspend: true, OpenSession: true}
		}
		if index, ok := byID[item.ID]; ok {
			old := &a.Items[index]
			old.UnreadSeq = max(old.UnreadSeq, item.UnreadSeq)
			if item.Kind == PriorityKindFollowUp {
				old.Kind = PriorityKindFollowUp
			}
			old.Importance = max(old.Importance, item.Importance)
			if item.Message != nil && old.Message != nil {
				old.Message.Revision = max(old.Message.Revision, item.Message.Revision)
			}
			if !item.Historical && item.Kind == PriorityKindFollowUp {
				old.Kind = item.Kind
				old.Historical = false
				old.EpisodeID = item.EpisodeID
				old.Actions = item.Actions
			}
			for _, reason := range item.Reasons {
				old.Reasons = addPriorityReason(old.Reasons, reason)
			}
			continue
		}
		byID[item.ID] = len(a.Items)
		a.Items = append(a.Items, item)
	}
	for _, item := range a.Items {
		if item.Kind != PriorityKindLaunch && item.UnreadSeq > a.ReadThroughSeq {
			a.UnreadCount++
		}
	}
}

// ParseReviewerQuestionID returns the role and original ID in a routed form ID.
func ParseReviewerQuestionID(id string) (role, inner string, ok bool) {
	rest, found := strings.CutPrefix(id, "review.")
	if !found {
		return "", "", false
	}
	role, inner, found = strings.Cut(rest, ".")
	if !found || role == "" || inner == "" {
		return "", "", false
	}
	return role, inner, true
}

func priorityContentRevision(s PriorityProjectionSession, id string, fallback uint64) uint64 {
	return max(s.ContentRevisions[id], fallback)
}

func minPositive[T int64 | uint64](a, b T) T {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

func priorityReasonOrder(r PriorityReason) int {
	switch r {
	case PriorityReasonAnswer:
		return 0
	case PriorityReasonWorkComplete:
		return 1
	case PriorityReasonReviewCheckin:
		return 2
	default:
		return 3
	}
}

func addPriorityReason(reasons []PriorityReason, next PriorityReason) []PriorityReason {
	for _, r := range reasons {
		if r == next {
			return reasons
		}
	}
	reasons = append(reasons, next)
	sort.Slice(reasons, func(i, j int) bool {
		return priorityReasonOrder(reasons[i]) < priorityReasonOrder(reasons[j])
	})
	return reasons
}

// CanShowWorkComplete keeps an open episode visible while its worker is parked.
func (s SessionState) CanShowWorkComplete() bool {
	return s == SessionStateRunning || s == SessionStateParked
}
