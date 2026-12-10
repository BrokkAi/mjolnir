// Port of mj-daemon/src/daemon/browser.rs.

// Browser-only facts captured alongside the terminal projection.

package daemon

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type conversationPreview struct {
	key             conversationProjectionKey
	resetThroughSeq uint64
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

type browserConversationDemand struct {
	active     bool
	generation uint64
}

type browserOneShotKey struct {
	sessionID string
	key       conversationProjectionKey
}

type browserOneShotFlight struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	started    bool
	resolved   bool
	transcript client.WebBrowserTranscript
	err        error
}

type browserState struct {
	incarnation       string
	viewers           int
	demandGeneration  uint64
	demandTx          *async.WatchSender[browserConversationDemand]
	projectionPermits *conversationProjectionGate
	oneShots          map[browserOneShotKey]*browserOneShotFlight
	inputs            browserInputs
	// The conversation endpoint reads the latest transcript. History needs
	// only the summary that the session row reads.
	transcripts *async.WatchSender[core.SnapshotMap[string, client.WebBrowserTranscript]]
}

// Rust: `Default::default` for `BrowserState`. `NewRuntimeState` installs it.
func defaultBrowserState() browserState {
	transcripts, initial := async.NewWatch(core.NewSnapshotMap[string, client.WebBrowserTranscript]())
	// Rust keeps only the sender; receivers come from `subscribe`.
	initial.Close()
	demand, rx := async.NewWatch(browserConversationDemand{})
	rx.Close()
	incarnation, err := core.NewCommandID("browser-conv")
	if err != nil {
		panic(fmt.Sprintf("browser conversation incarnation: %v", err))
	}
	return browserState{
		incarnation:       incarnation,
		projectionPermits: newConversationProjectionGate(maxConcurrentConversationProjections),
		oneShots:          map[browserOneShotKey]*browserOneShotFlight{},
		transcripts:       transcripts,
		demandTx:          demand,
	}
}

func (b *browserState) cachedConversationForKey(id string, wanted conversationProjectionKey) (client.WebBrowserTranscript, bool) {
	if preview := b.inputs.conversations.GetShared(id); preview != nil && wanted.satisfiedBy(preview.key) {
		if cached := b.transcripts.Borrow().GetShared(id); cached != nil {
			return *cached, true
		}
	}
	return client.WebBrowserTranscript{}, false
}

func (b *browserState) finishOneShot(flightKey browserOneShotKey, flight *browserOneShotFlight, transcript client.WebBrowserTranscript, err error) bool {
	if flight.resolved {
		return false
	}
	flight.resolved = true
	flight.transcript = transcript
	flight.err = err
	flight.cancel()
	if b.oneShots[flightKey] == flight {
		delete(b.oneShots, flightKey)
	}
	close(flight.done)
	return true
}

func (r *RuntimeState) browserProjectionPermits() *conversationProjectionGate {
	var permits *conversationProjectionGate
	r.browser.With(func(b *browserState) { permits = b.projectionPermits })
	return permits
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

func (r *RuntimeState) browserConversationDemandWatch() *async.WatchReceiver[browserConversationDemand] {
	var rx *async.WatchReceiver[browserConversationDemand]
	r.browser.With(func(b *browserState) { rx = b.demandTx.Subscribe() })
	return rx
}

func (r *RuntimeState) acquireBrowserConversations() (uint64, func()) {
	var gen uint64
	r.browser.With(func(b *browserState) {
		b.viewers++
		if b.viewers == 1 {
			b.demandGeneration++
			if b.demandGeneration == 0 {
				b.demandGeneration++
			}
			b.demandTx.SendReplace(browserConversationDemand{true, b.demandGeneration})
		}
		gen = b.demandGeneration
	})
	return gen, sync.OnceFunc(func() {
		r.browser.With(func(b *browserState) {
			b.viewers--
			if b.viewers != 0 {
				return
			}
			b.demandTx.SendReplace(browserConversationDemand{false, b.demandGeneration})
			changed := b.inputs.conversations.Len() != 0 || b.transcripts.Borrow().Len() != 0
			if changed {
				b.inputs.conversations = core.NewSnapshotMap[string, conversationPreview]()
				b.transcripts.SendReplace(core.NewSnapshotMap[string, client.WebBrowserTranscript]())
				r.publishRevision()
			}
		})
	})
}

func (r *RuntimeState) installBrowserConversation(id string, key conversationProjectionKey, transcriptArg client.WebBrowserTranscript, demandGen uint64) {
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
			if demandGen == 0 || browser.viewers == 0 || browser.demandGeneration != demandGen {
				return
			}
			previous := browser.inputs.conversations.GetShared(id)
			if previous != nil &&
				(key.ordinal < previous.key.ordinal ||
					(key.ordinal == previous.key.ordinal && (key == previous.key || key != latest))) {
				return
			}
			preview := conversationPreviewOf(key, &transcriptArg)
			if previous != nil {
				preview.resetThroughSeq = previous.resetThroughSeq
			} else {
				preview.resetThroughSeq = transcriptArg.LatestSeq
			}
			// Scope the opaque presentation key to this daemon incarnation and
			// demand generation so clients carrying cursors across a restart or
			// projector clear reset instead of filtering against discarded
			// per-entry UpdatedSeq state.
			transcriptArg.PresentationKey = fmt.Sprintf("%s:g%d:%s", browser.incarnation, demandGen, transcriptArg.PresentationKey)
			transcriptArg.ResetThroughSeq = preview.resetThroughSeq
			browser.inputs.conversations.Insert(id, preview)
			browser.transcripts.SendModify(func(transcripts *core.SnapshotMap[string, client.WebBrowserTranscript]) {
				transcripts.InsertShared(id, transcriptArg)
			})
			for flightKey, flight := range browser.oneShots {
				if flightKey.sessionID == id && flightKey.key.satisfiedBy(key) {
					browser.finishOneShot(flightKey, flight, transcriptArg, nil)
				}
			}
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

type browserProjectionCapture struct {
	materialized core.MaterializedSession
	key          conversationProjectionKey
	found        bool
}

func (r *RuntimeState) captureBrowserProjection(id string) browserProjectionCapture {
	return withOwner(r, func(owner *runtimeStateOwner) browserProjectionCapture {
		record := owner.controller().State.Sessions.GetShared(id)
		tail := owner.transcripts.GetShared(id)
		if record == nil || !record.State.IsActive() || tail == nil {
			return browserProjectionCapture{}
		}
		m := tail.Materialized()
		return browserProjectionCapture{materialized: m, key: conversationProjectionKeyOf(&m), found: true}
	})
}
func (r *RuntimeState) projectBrowserConversation(ctx context.Context, shutdown context.Context, id string) (*client.WebBrowserTranscript, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	capture := r.captureBrowserProjection(id)
	if !capture.found {
		return nil, nil
	}
	flightKey := browserOneShotKey{sessionID: id, key: capture.key}
	var (
		flight    *browserOneShotFlight
		flightCtx context.Context
		permits   *conversationProjectionGate
		immediate client.WebBrowserTranscript
		hit       bool
		leader    bool
	)
	r.browser.With(func(b *browserState) {
		if cached, ok := b.cachedConversationForKey(id, capture.key); ok {
			immediate, hit = cached, true
			return
		}
		permits = b.projectionPermits
		if existing, ok := b.oneShots[flightKey]; ok {
			existing.waiters++
			flight = existing
			return
		}
		var cancel context.CancelFunc
		flightCtx, cancel = context.WithCancel(shutdown)
		flight = &browserOneShotFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
		b.oneShots[flightKey] = flight
		leader = true
	})
	if hit {
		return &immediate, nil
	}
	if leader {
		goLogged("on-demand conversation projection", func() {
			var (
				transcript client.WebBrowserTranscript
				resultErr  error
				haveResult bool
			)
			defer func() {
				if !haveResult && resultErr == nil {
					resultErr = context.Canceled
				}
				r.browser.With(func(b *browserState) {
					b.finishOneShot(flightKey, flight, transcript, resultErr)
				})
			}()
			releasePermit, err := permits.acquire(flightCtx, true)
			if err != nil {
				resultErr = err
				return
			}
			defer releasePermit()
			admitted := false
			r.browser.With(func(b *browserState) {
				if flight.resolved {
					return
				}
				if cached, ok := b.cachedConversationForKey(id, capture.key); ok {
					transcript = cached
					haveResult = true
					return
				}
				if flightCtx.Err() == nil && flight.waiters > 0 {
					flight.started = true
					admitted = true
				}
			})
			if !admitted {
				if !haveResult {
					if resultErr = flightCtx.Err(); resultErr == nil {
						resultErr = context.Canceled
					}
				}
				return
			}
			job := core.SpawnBlockingIn(flightCtx, func() client.WebBrowserTranscript {
				var p client.BrowserTranscriptProjector
				return p.Project(&capture.materialized)
			})
			// Hold the shared permit until the blocking projection exits so
			// canceled callers cannot stack renders past the concurrency bound.
			projected, joinErr := job.Join(context.Background())
			if joinErr != nil {
				resultErr = fmt.Errorf("transcript projection task failed: %w", joinErr)
				return
			}
			// Distinct from cached "<incarnation>:g<demandGen>:" keys so the
			// client resets once the dispatcher publishes an incremental view.
			projected.PresentationKey = "oneshot:" + projected.PresentationKey
			transcript = projected
			haveResult = true
		})
	}
	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		copied := flight.transcript
		return &copied, nil
	case <-ctx.Done():
		r.browser.With(func(b *browserState) {
			flight.waiters--
			if flight.waiters == 0 && !flight.started {
				b.finishOneShot(flightKey, flight, client.WebBrowserTranscript{}, ctx.Err())
			}
		})
		return nil, ctx.Err()
	}
}
