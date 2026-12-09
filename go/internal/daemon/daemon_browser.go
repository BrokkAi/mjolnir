// Port of mj-daemon/src/daemon/browser.rs.

// Browser-only facts captured alongside the terminal projection.

package daemon

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type conversationPreview struct {
	key             conversationProjectionKey
	lastMessageAtMs *int64
	lines           []string
}

// Rust: `ConversationPreview::of`.
func conversationPreviewOf(key conversationProjectionKey, transcriptArg *client.WebBrowserTranscript) conversationPreview {
	var lastMessageAtMs *int64
	for _, entry := range transcriptArg.Entries {
		if (entry.Role == "user" || entry.Role == "agent") && entry.RecordedAtMs != nil {
			if lastMessageAtMs == nil || *entry.RecordedAtMs > *lastMessageAtMs {
				recorded := *entry.RecordedAtMs
				lastMessageAtMs = &recorded
			}
		}
	}
	// The newest four non-empty lines, newest first, then put back in order.
	// Only a line that starts its entry carries the entry's label.
	lines := make([]string, 0, 4)
newest:
	for entryIndex := len(transcriptArg.Entries) - 1; entryIndex >= 0; entryIndex-- {
		entry := transcriptArg.Entries[entryIndex]
		for index := len(entry.Lines) - 1; index >= 0; index-- {
			line := strings.TrimSpace(entry.Lines[index])
			if line == "" {
				continue
			}
			if index == 0 {
				lines = append(lines, entry.Label+": "+line)
			} else {
				lines = append(lines, line)
			}
			if len(lines) == 4 {
				break newest
			}
		}
	}
	slices.Reverse(lines)
	return conversationPreview{key: key, lastMessageAtMs: lastMessageAtMs, lines: lines}
}

type resolvedProjectSource struct {
	key    projectSourceKey
	source core.ProjectSourceIdentity
}

// equal is the derived `PartialEq`.
func (r *resolvedProjectSource) equal(other *resolvedProjectSource) bool {
	return reflect.DeepEqual(r, other)
}

// Rust derives: Clone, Default
type browserInputs struct {
	conversations     core.SnapshotMap[string, conversationPreview]
	launchFailures    core.SharedSnapshot[[]server.ViewerLaunchFailure]
	actionErrors      core.SnapshotMap[string, string]
	projectSources    core.SnapshotMap[string, resolvedProjectSource]
	retiredSessionIDs core.SharedSnapshot[map[string]struct{}]
	notices           core.SharedSnapshot[[]wiretypes.RuntimeNotice]
}

// maxBrowserLaunchFailures is how many launch notices the browser keeps; the
// oldest goes first (Rust's `failures.len() > 16`).
const maxBrowserLaunchFailures = 16

// Preserve the last web action error until a later successful action for
// the same session. Retain launch notices even if provisioning rolled
// back its provisional record.
func (b *browserInputs) recordAction(id *string, errorArg *string, launchFailure *server.ViewerLaunchFailure) bool {
	changed := false
	if id != nil {
		held := b.actionErrors.GetShared(*id)
		if (held == nil) != (errorArg == nil) || (held != nil && *held != *errorArg) {
			if errorArg != nil {
				b.actionErrors.Insert(*id, *errorArg)
			} else {
				b.actionErrors.RemoveShared(*id)
			}
			changed = true
		}
	}
	if launchFailure != nil {
		failures := b.launchFailures.Mut()
		*failures = append(*failures, *launchFailure)
		if len(*failures) > maxBrowserLaunchFailures {
			*failures = slices.Delete(*failures, 0, 1)
		}
		changed = true
	}
	return changed
}

func (b *browserInputs) sameAs(other *browserInputs) bool {
	return snapshotMapUnchanged(b.conversations, other.conversations) &&
		b.launchFailures.Equal(other.launchFailures, func(x, y *[]server.ViewerLaunchFailure) bool {
			return slices.EqualFunc(*x, *y, func(p, q server.ViewerLaunchFailure) bool { return reflect.DeepEqual(p, q) })
		}) &&
		snapshotMapUnchanged(b.actionErrors, other.actionErrors) &&
		snapshotMapUnchanged(b.projectSources, other.projectSources) &&
		b.retiredSessionIDs.Equal(other.retiredSessionIDs, func(x, y *map[string]struct{}) bool { return maps.Equal(*x, *y) }) &&
		b.notices.Equal(other.notices, func(x, y *[]wiretypes.RuntimeNotice) bool { return slices.Equal(*x, *y) })
}

type browserState struct {
	inputs browserInputs
	// The conversation endpoint reads the latest transcript. History needs
	// only the summary that the session row reads.
	transcripts *async.WatchSender[core.SnapshotMap[string, client.WebBrowserTranscript]]
}

// Rust: `Default::default` for `BrowserState`. `NewRuntimeState` installs it.
func defaultBrowserState() browserState {
	transcripts, initial := async.NewWatch(core.NewSnapshotMap[string, client.WebBrowserTranscript]())
	// Rust keeps only the sender; receivers come from `subscribe`.
	initial.Close()
	return browserState{transcripts: transcripts}
}

func (b *browserState) capture(owner *runtimeStateOwner, before *wiretypes.RuntimeProjection, records *core.SnapshotMap[string, core.SessionRecord]) browserInputs {
	controllerView := owner.controller()
	tails := owner.transcripts
	changedIDs := func(yield func(string) bool) {
		for id := range before.Records.Changes(*records, deepEqualValues[core.SessionRecord]) {
			if !yield(id) {
				return
			}
		}
		for id := range before.Transcripts.Changes(tails, wiretypes.SessionTailEqual) {
			if !yield(id) {
				return
			}
		}
	}
	for id := range changedIDs {
		record := records.GetShared(id)
		conversationEnded := record == nil || !record.State.IsActive() || !tails.ContainsKey(id)
		if conversationEnded && b.inputs.conversations.RemoveShared(id) != nil {
			b.transcripts.SendModify(func(transcripts *core.SnapshotMap[string, client.WebBrowserTranscript]) {
				transcripts.RemoveShared(id)
			})
		}
		if !records.ContainsKey(id) {
			b.inputs.actionErrors.RemoveShared(id)
		}
	}
	invalidIDs := map[string]struct{}{}
	if before.Metadata.Config.Equal(owner.configSnapshot, deepEqualValues[core.Config]) {
		check := func(id string) {
			if resolved := b.inputs.projectSources.GetShared(id); resolved != nil && !resolved.key.matches(id, controllerView) {
				invalidIDs[id] = struct{}{}
			}
		}
		for id := range before.Records.Changes(*records, deepEqualValues[core.SessionRecord]) {
			check(id)
		}
		for id := range before.EnvironmentOwners.Changes(controllerView.State.EnvironmentOwners, deepEqualValues[string]) {
			check(id)
		}
	} else {
		for id, resolved := range b.inputs.projectSources.All() {
			if !resolved.key.matches(id, controllerView) {
				invalidIDs[id] = struct{}{}
			}
		}
	}
	for id := range invalidIDs {
		b.inputs.projectSources.RemoveShared(id)
	}
	if committed := owner.committed(); committed != nil {
		retired := committed.RetiredContainerAllocations
		held := *b.inputs.retiredSessionIDs.Get()
		differs := retired.Len() != len(held)
		if !differs {
			for id := range retired.Keys() {
				if _, found := held[id]; !found {
					differs = true
					break
				}
			}
		}
		if differs {
			ids := make(map[string]struct{}, retired.Len())
			for id := range retired.Keys() {
				ids[id] = struct{}{}
			}
			b.inputs.retiredSessionIDs = core.NewSharedSnapshot(ids)
		}
	} else if len(*b.inputs.retiredSessionIDs.Get()) != 0 {
		b.inputs.retiredSessionIDs = core.SharedSnapshot[map[string]struct{}]{}
	}
	return b.inputs
}

func (r *RuntimeState) browserConversations() *async.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]] {
	var receiver *async.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]]
	r.browser.With(func(browser *browserState) {
		receiver = browser.transcripts.Subscribe()
	})
	return receiver
}

func (r *RuntimeState) installBrowserConversation(id string, key conversationProjectionKey, transcriptArg client.WebBrowserTranscript) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		record := owner.controller().State.Sessions.GetShared(id)
		if record == nil || !record.State.IsActive() {
			return struct{}{}
		}
		tail := owner.transcripts.GetShared(id)
		if tail == nil {
			return struct{}{}
		}
		latest := conversationProjectionKeyOf(&tail.Header)
		if latest.ordinal < key.ordinal {
			return struct{}{}
		}
		r.browser.With(func(browser *browserState) {
			if previous := browser.inputs.conversations.GetShared(id); previous != nil &&
				(key.ordinal < previous.key.ordinal ||
					(key.ordinal == previous.key.ordinal && (key == previous.key || key != latest))) {
				return
			}
			browser.inputs.conversations.Insert(id, conversationPreviewOf(key, &transcriptArg))
			browser.transcripts.SendModify(func(transcripts *core.SnapshotMap[string, client.WebBrowserTranscript]) {
				transcripts.InsertShared(id, transcriptArg)
			})
			r.publishRevision()
		})
		return struct{}{}
	})
}

func (r *RuntimeState) installBrowserProjectSource(id string, resolved resolvedProjectSource) {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if !resolved.key.matches(id, owner.controller()) {
			return struct{}{}
		}
		r.browser.With(func(browser *browserState) {
			if held := browser.inputs.projectSources.GetShared(id); held == nil || !held.equal(&resolved) {
				browser.inputs.projectSources.InsertShared(id, resolved)
				r.publishRevision()
			}
		})
		return struct{}{}
	})
}

func (r *RuntimeState) recordBrowserAction(id *string, errorArg *string, launchFailure *server.ViewerLaunchFailure) {
	withOwner(r, func(*runtimeStateOwner) struct{} {
		r.browser.With(func(browser *browserState) {
			if browser.inputs.recordAction(id, errorArg, launchFailure) {
				r.publishRevision()
			}
		})
		return struct{}{}
	})
}
