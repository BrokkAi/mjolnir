package chat

import (
	"iter"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// NoticeNameCells is the common comparison width, even for lists with room
// for more. Two different titles can make the very same notice.
const NoticeNameCells = 40

// SessionName keeps the generated suffix separate until the renderer knows
// how much space it has. Neither part is an input to Rename.
type SessionName struct {
	Title  string
	Suffix string
}

func (n SessionName) String() string { return n.Title + n.Suffix }

// FitDisambiguated leaves a plain title to the enclosing layout. Use it
// where only a generated ID needs special treatment before wrapping or
// clipping the rest of the line.
func (n SessionName) FitDisambiguated(room int, options Truncate) string {
	if n.Suffix == "" {
		return n.Title
	}
	return n.Fit(max(room, 0), options)
}

// Fit gives the short ID priority over the title on a narrow row.
func (n SessionName) Fit(room int, options Truncate) string {
	if n.Suffix == "" {
		return TruncateToCells(n.Title, room, options)
	}
	left := room - displayWidth(n.Suffix)
	if left <= 0 {
		return TruncateToCells(n.Suffix[len(sessionSeparator):], room, TruncatePlain)
	}
	return TruncateToCells(n.Title, left, options) + n.Suffix
}

// ShortIDWidth is the terminal cells the short ID takes without its separator,
// or zero when the name has none.
func (n SessionName) ShortIDWidth() int {
	if n.Suffix == "" {
		return 0
	}
	return displayWidth(n.Suffix[len(sessionSeparator):])
}

// Bounded uses the agent-facing character limit instead of terminal cells.
func (n SessionName) Bounded(maxChars int) string {
	return core.BoundedOneLine(n.Title, maxChars-utf8.RuneCountInString(n.Suffix)) + n.Suffix
}

const sessionSeparator = " · "

// SessionDisplayLabel restores the layout boundary in a display-only label
// received with its session ID. Detached drafts can belong to sessions outside
// the dashboard's projection. Only protect the exact ID of this draft's owner.
func SessionDisplayLabel(label, id string) SessionName {
	suffix := sessionSeparator + core.ShortID(id)
	if title, ok := strings.CutSuffix(label, suffix); ok && id != "" {
		return SessionName{Title: title, Suffix: suffix}
	}
	return SessionName{Title: label}
}

// SessionNames tracks peers across workspace filters. Its owner updates the
// index in place and can publish immutable copies of Suffixes to readers.
type SessionNames struct {
	records   core.SnapshotMap[string, core.SessionRecord]
	subagents core.SnapshotMap[string, core.SubagentMetadata]
	groups    map[sessionNameKey]map[string]struct{}
	Suffixes  core.SnapshotMap[string, string]
}

type sessionNameKey struct {
	title     string
	parent    string
	reviewer  bool
	suspended bool
}

// Compare both notice renderings regardless of the theme in use when the
// index is updated. The ASCII ellipsis takes one more cell than the Unicode one.
func (key sessionNameKey) yieldTitles(title string, yield func(sessionNameKey) bool) bool {
	key.title = truncateWithEllipsis(title, NoticeNameCells, TruncateSummary, UnicodeGlyphs.Ellipsis)
	if !yield(key) {
		return false
	}
	if key.title == title {
		return true
	}
	ascii := truncateWithEllipsis(title, NoticeNameCells, TruncateSummary, ASCIIGlyphs.Ellipsis)
	if ascii == key.title {
		return true
	}
	key.title = ascii
	return yield(key)
}

func suspended(record *core.SessionRecord) bool {
	return record.State == core.SessionStateStopped || record.State == core.SessionStateLost
}

func visibleName(record *core.SessionRecord) bool {
	return record != nil && !record.Archived && !core.IsViewID(record.ID) && record.State != core.SessionStateDestroyedWithDataLoss
}

func stoppedFailure(record *core.SessionRecord) bool {
	return record.State == core.SessionStateStopped && record.LastError != nil
}

// keys includes each presentation in which the session can have peers.
func (n *SessionNames) keys(record *core.SessionRecord) iter.Seq[sessionNameKey] {
	return func(yield func(sessionNameKey) bool) {
		if !visibleName(record) {
			return
		}
		var key sessionNameKey
		if child := n.subagents.GetShared(record.ID); child != nil {
			// Oracles share the workers list. Reviewers have a separate list.
			key.parent, key.reviewer = child.ParentSessionID, child.Kind == core.SubagentKindReviewer
		} else {
			key.suspended = suspended(record)
		}
		title, short := record.ListedTitle(), core.ShortID(record.ID)
		for {
			if !key.yieldTitles(title, yield) {
				return
			}
			// ID-only sessions show their short ID in notices.
			if title == record.ID && title != short && !key.yieldTitles(short, yield) {
				return
			}
			// A failed suspension or resume also stays in the live list.
			if !key.suspended || !stoppedFailure(record) {
				return
			}
			key.suspended = false
		}
	}
}

func sameName(a, b *core.SessionRecord) bool {
	return a.ListedTitle() == b.ListedTitle() && visibleName(a) == visibleName(b) &&
		suspended(a) == suspended(b) && stoppedFailure(a) == stoppedFailure(b)
}

func sameParent(a, b *core.SubagentMetadata) bool {
	return a.ParentSessionID == b.ParentSessionID && a.Kind == b.Kind
}

// SessionNameInputsChanged invalidates cached pages that resolve message recipients.
func SessionNameInputsChanged(before, after *core.StateState) bool {
	return !before.Sessions.Equal(after.Sessions, sameName) || !before.Subagents.Equal(after.Subagents, sameParent)
}

func NewSessionNames(state *core.StateState) SessionNames {
	var names SessionNames
	names.Update(state)
	return names
}

// Update visits only changed records and their affected peers. The runtime
// and dashboard may retain years of suspended sessions.
func (n *SessionNames) Update(state *core.StateState) {
	if n.records == state.Sessions && n.subagents == state.Subagents {
		return
	}
	prior := *n
	n.records, n.subagents = state.Sessions, state.Subagents
	// Only a singleton can gain or lose its suffix when another session
	// joins or leaves. Mark those peers, then resolve against the final groups.
	changed := make(map[string]string)
	refresh := func(id string) {
		changed[id] = ""
		for key := range prior.keys(prior.records.GetShared(id)) {
			group := n.groups[key]
			delete(group, id)
			if len(group) == 0 {
				delete(n.groups, key)
			} else if len(group) == 1 {
				for peer := range group {
					changed[peer] = ""
				}
			}
		}
		n.add(n.records.GetShared(id), changed)
	}
	for id := range prior.records.Changes(n.records, sameName) {
		refresh(id)
	}
	for id := range prior.subagents.Changes(n.subagents, sameParent) {
		before, after := prior.records.GetShared(id), n.records.GetShared(id)
		if before != nil && after != nil && sameName(before, after) {
			refresh(id)
		}
	}
	if len(changed) == 0 {
		return
	}
	for id := range changed {
		record := n.records.GetShared(id)
		if suffix := n.suffix(record); suffix != "" {
			changed[id] = suffix
		} else {
			delete(changed, id)
			n.Suffixes.Remove(id)
		}
	}
	// Extend builds the initial tree in place, even for a large history.
	n.Suffixes.Extend(maps.All(changed))
}

func (n *SessionNames) add(record *core.SessionRecord, changed map[string]string) {
	for key := range n.keys(record) {
		if n.groups == nil {
			n.groups = make(map[sessionNameKey]map[string]struct{})
		}
		group := n.groups[key]
		if group == nil {
			group = make(map[string]struct{})
			n.groups[key] = group
		} else if changed != nil && len(group) == 1 {
			for peer := range group {
				changed[peer] = ""
			}
		}
		group[record.ID] = struct{}{}
	}
}

// The resume picker also has candidates absent from the live feed. It
// indexes all candidates before filtering or drawing any of their names.
func (n *SessionNames) AddSuspended(id, title string) {
	n.add(&core.SessionRecord{ID: id, Title: title, State: core.SessionStateStopped}, nil)
}

func (n *SessionNames) SuspendedSuffix(id, title string) string {
	return n.suffix(&core.SessionRecord{ID: id, Title: title, State: core.SessionStateStopped})
}

func (n *SessionNames) suffix(record *core.SessionRecord) string {
	if record == nil || record.IsNamedByID() || record.ListedTitle() == core.ShortID(record.ID) {
		return ""
	}
	for key := range n.keys(record) {
		group := n.groups[key]
		// An early launch or rename reply may not yet belong to this group.
		if _, self := group[record.ID]; len(group) > 1 || len(group) == 1 && !self {
			return sessionSeparator + core.ShortID(record.ID)
		}
	}
	return ""
}

func (n SessionNames) Name(record *core.SessionRecord) SessionName {
	suffix, _ := n.Suffixes.Get(record.ID)
	return SessionName{Title: record.ListedTitle(), Suffix: suffix}
}

func (n SessionNames) NoticeName(record *core.SessionRecord) SessionName {
	name := n.Name(record)
	name.Title = record.NoticeName()
	return name
}

func (n SessionNames) Notice(id string) string {
	if record := n.records.GetShared(id); record != nil {
		return n.NoticeName(record).FitDisambiguated(NoticeNameCells, TruncateSummary)
	}
	return core.ShortID(id)
}

func (name SessionName) noticeLabel() SessionName {
	name.Title = TruncateToCells(name.Title, NoticeNameCells-displayWidth(name.Suffix), TruncateSummary)
	return name
}

func (n SessionNames) NoticeLabel(id string) SessionName {
	if record := n.records.GetShared(id); record != nil {
		return n.NoticeName(record).noticeLabel()
	}
	return SessionName{Title: core.ShortID(id)}
}

func (n SessionNames) NoticeTitle(id string) string {
	return n.NoticeLabel(id).String()
}

// NoticeLabelForRecord compares a launch or rename reply with the current
// peers without changing the index before the feed catches up.
func (n *SessionNames) NoticeLabelForRecord(record *core.SessionRecord) SessionName {
	return SessionName{Title: record.NoticeName(), Suffix: n.suffix(record)}.noticeLabel()
}

// A notice can outlive the session it names. Capture just the generated
// labels in the localized sentence, in display order, when it is posted.
type noticeNameSpan struct {
	before string
	name   SessionName
	end    int
}

func noticeNameSpans(text string, names []SessionName) []noticeNameSpan {
	var spans []noticeNameSpan
	start := 0
	for _, name := range names {
		if name.Suffix == "" {
			continue
		}
		name.Title = core.SanitizeTerminalLine(name.noticeLabel().Title)
		before, after, ok := strings.Cut(text[start:], name.String())
		if ok {
			start = len(text) - len(after)
			spans = append(spans, noticeNameSpan{before, name, start})
		}
	}
	return spans
}

// fitNoticeNames reserves room for the IDs before clipping a localized
// sentence. A history hint is useful only if the IDs still fit beside it.
func fitNoticeNames(text string, spans []noticeNameSpan, width int, hint string) string {
	ordinary := FitNotice(text, width, hint)
	if len(spans) == 0 || strings.HasPrefix(ordinary, text[:spans[len(spans)-1].end]) {
		return ordinary
	}
	marker := ThemeGlyphs().Ellipsis
	minimum := displayWidth(marker)
	for _, span := range spans {
		minimum += displayWidth(span.before) + span.name.ShortIDWidth()
	}
	history := ""
	if suffix := FooterSeparator() + hint; hint != "" && minimum+displayWidth(suffix) <= width {
		history = suffix
	}
	// Omit later names whole rather than show an ambiguous fragment.
	tail := text[spans[len(spans)-1].end:]
	for minimum > width && len(spans) > 1 {
		last := spans[len(spans)-1]
		minimum -= displayWidth(last.before) + last.name.ShortIDWidth()
		spans = spans[:len(spans)-1]
		tail = marker
	}
	if minimum > width {
		first := spans[0]
		room := max(width-first.name.ShortIDWidth(), 0)
		return TruncateToCells(first.before, room, TruncatePlain) + first.name.Fit(max(0, width-room), TruncateSummary)
	}
	extra := width - displayWidth(history) - minimum
	var line strings.Builder
	for i, span := range spans {
		line.WriteString(span.before)
		idWidth := span.name.ShortIDWidth()
		label := span.name.Fit(min(NoticeNameCells, idWidth+extra/(len(spans)-i)), TruncateSummary)
		extra -= displayWidth(label) - idWidth
		line.WriteString(label)
	}
	return line.String() + TruncateToCells(tail, extra+displayWidth(marker), TruncatePlain) + history
}
