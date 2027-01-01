package chat

import (
	"iter"
	"maps"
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

// Bounded uses the agent-facing character limit instead of terminal cells.
func (n SessionName) Bounded(maxChars int) string {
	return core.BoundedOneLine(n.Title, maxChars-utf8.RuneCountInString(n.Suffix)) + n.Suffix
}

const sessionSeparator = " · "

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

func noticeKey(title string) string {
	// Compare against the notice even inside an ASCII list render. Its
	// two-dot ellipsis changes the available width only for that render.
	return truncateWithEllipsis(title, NoticeNameCells, TruncateSummary, UnicodeGlyphs.Ellipsis)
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
		key := sessionNameKey{title: noticeKey(record.ListedTitle())}
		if child := n.subagents.GetShared(record.ID); child != nil {
			// Oracles share the workers list. Reviewers have a separate list.
			key.parent, key.reviewer = child.ParentSessionID, child.Kind == core.SubagentKindReviewer
		} else {
			key.suspended = suspended(record)
		}
		short := core.ShortID(record.ID)
		for {
			if !yield(key) {
				return
			}
			// ID-only sessions show their short ID in notices.
			if record.IsNamedByID() && record.ID != short {
				alias := key
				alias.title = noticeKey(short)
				if !yield(alias) {
					return
				}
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
		if len(n.groups[key]) > 1 {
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
		return n.NoticeName(record).String()
	}
	return core.ShortID(id)
}

func (n SessionNames) NoticeTitle(id string) string {
	if record := n.records.GetShared(id); record != nil {
		return n.NoticeName(record).Fit(NoticeNameCells, TruncateSummary)
	}
	return core.ShortID(id)
}

func SessionNoticeTitle(state *core.StateState, id string) string {
	return NewSessionNames(state).NoticeTitle(id)
}
