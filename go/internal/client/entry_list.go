package client

import (
	"iter"
	"slices"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// EntryList owns the entries of one conversation. Update is the only way to
// change them, and it gives the list a new revision, so whatever a reader
// worked out from the list is current for as long as the revision is the same.
//
// Readers get copies of entries, so none can edit one behind the revision.
// What an entry points to is shared: an update replaces it, never edits it.
type EntryList struct {
	entries  []core.ChatEntry
	revision uint64
}

// entryListRevisions numbers every change to every list, so two lists have
// the same revision only while neither has any entries.
var entryListRevisions atomic.Uint64

// NewEntryList takes over entries: the caller must not write them again.
func NewEntryList(entries []core.ChatEntry) *EntryList {
	list := &EntryList{}
	if len(entries) > 0 {
		list.Update(func([]core.ChatEntry) []core.ChatEntry { return entries })
	}
	return list
}

// Update replaces the entries with what change returns. It may edit the slice
// it is given, and must not keep it.
func (l *EntryList) Update(change func(entries []core.ChatEntry) []core.ChatEntry) {
	defer func() { l.revision = entryListRevisions.Add(1) }()
	l.entries = change(l.entries)
}

func (l *EntryList) Append(entries ...core.ChatEntry) {
	l.Update(func(current []core.ChatEntry) []core.ChatEntry { return append(current, entries...) })
}

// Revision names the current contents. No other contents of any list ever
// have the same one.
func (l *EntryList) Revision() uint64 { return l.revision }

func (l *EntryList) Len() int { return len(l.entries) }

func (l *EntryList) At(index int) core.ChatEntry { return l.entries[index] }

func (l *EntryList) All() iter.Seq2[int, core.ChatEntry] { return slices.All(l.entries) }

// Range is a copy of the entries from start up to end.
func (l *EntryList) Range(start, end int) []core.ChatEntry {
	return slices.Clone(l.entries[start:end])
}

// Collapse adds bounds for the runs a row walker can always skip. A group
// member may be visible, so it splits a run even inside a single streak.
func (l *EntryList) Collapse(mode TranscriptRenderMode, tools core.ToolOutput, expandedToolCalls map[uint64]struct{}) []EntryCollapse {
	states := EntryCollapseStates(l.entries, mode, tools, expandedToolCalls)
	start := 0
	for i := range states {
		if states[i].Kind == EntryCollapseHidden || states[i].Kind == EntryCollapseOmitted {
			states[i].Start = start
			states[start].End = i + 1
		} else {
			start = i + 1
		}
	}
	return states
}

// CollapsedStreak returns the newest thought followed by all tools.
func (l *EntryList) CollapsedStreak(start, end int) StreakGroupInfo {
	return streakGroup(l.entries, start, end)
}
