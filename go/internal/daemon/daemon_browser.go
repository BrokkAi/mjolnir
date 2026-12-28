// Port of mj-daemon/src/daemon/browser.rs.

// Browser-only facts captured alongside the terminal projection.

package daemon

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type conversationPreview struct {
	key conversationProjectionKey
	// lines is the preview in English; entries are what each reader's
	// preview is worded from (client.PreviewLines).
	lines   []string
	entries []*client.BrowserTranscriptEntry
}

// Rust: `ConversationPreview::of`.
func conversationPreviewOf(key conversationProjectionKey, transcriptArg *client.WebBrowserTranscript) conversationPreview {
	entries := client.PreviewEntries(transcriptArg.Entries)
	return conversationPreview{key: key, lines: client.PreviewLines(entries, l10n.For(l10n.English)), entries: entries}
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

// dismiss marks the launch failure with this id dismissed and reports whether
// that changed anything. An id the ring has evicted, or one already dismissed,
// changes nothing.
func (b *browserInputs) dismiss(id string) bool {
	failures := b.launchFailures.Get()
	index := slices.IndexFunc(*failures, func(failure server.ViewerLaunchFailure) bool { return failure.ID == id && !failure.Dismissed })
	if index < 0 {
		return false
	}
	// Mut copies only the slice header; viewers hold the published backing
	// array, so the edit goes into a copy of it.
	edited := b.launchFailures.Mut()
	*edited = slices.Clone(*edited)
	(*edited)[index].Dismissed = true
	return true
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
	sessionID            string
	messageNamesRevision uint64
	key                  conversationProjectionKey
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
	oneShotFloor      map[string]conversationProjectionKey
	inputs            browserInputs
	// display is the configured tool-call layout, and displayRevision changes
	// whenever it changes so cached and in-flight projections of the old
	// layout cannot be served as current.
	display         client.BrowserToolDisplay
	displayRevision uint64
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
		display:           client.DefaultBrowserToolDisplay(),
		transcripts:       transcripts,
		demandTx:          demand,
	}
}

// setBrowserToolDisplay records the configured tool-call display and returns
// the new revision and whether it changed.
func (r *RuntimeState) setBrowserToolDisplay(display client.BrowserToolDisplay) (uint64, bool) {
	var revision uint64
	changed := false
	r.browser.With(func(b *browserState) {
		if b.display != display {
			b.display = display
			b.displayRevision++
			changed = true
		}
		revision = b.displayRevision
	})
	return revision, changed
}

func (r *RuntimeState) browserToolDisplay() (client.BrowserToolDisplay, uint64) {
	var display client.BrowserToolDisplay
	var revision uint64
	r.browser.With(func(b *browserState) {
		display, revision = b.display, b.displayRevision
	})
	return display, revision
}

func (b *browserState) recordOneShotFloor(id string, key conversationProjectionKey) {
	if prev, ok := b.oneShotFloor[id]; !ok || key.isNewerThan(&prev) {
		if b.oneShotFloor == nil {
			b.oneShotFloor = map[string]conversationProjectionKey{}
		}
		b.oneShotFloor[id] = key
	}
}

func (b *browserState) clearOneShotFloor(id string) {
	delete(b.oneShotFloor, id)
	if len(b.oneShotFloor) == 0 {
		b.oneShotFloor = nil
	}
}

func (b *browserState) satisfiesOneShot(id string, published conversationProjectionKey) bool {
	floor, ok := b.oneShotFloor[id]
	return !ok || floor.satisfiedBy(published)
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
		if conversationEnded {
			b.clearOneShotFloor(id)
			if b.inputs.conversations.RemoveShared(id) != nil {
				b.transcripts.SendModify(func(transcripts *core.SnapshotMap[string, client.WebBrowserTranscript]) {
					transcripts.RemoveShared(id)
				})
			}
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

// installBrowserConversation reports whether the dispatcher should retry
// from its latest published transcript.
func (r *RuntimeState) installBrowserConversation(id string, key conversationProjectionKey, transcriptArg client.WebBrowserTranscript, demandGen uint64) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		record := owner.controller().State.Sessions.GetShared(id)
		if record == nil || !record.State.IsActive() {
			return false
		}
		tail := owner.transcripts.GetShared(id)
		if tail == nil {
			return false
		}
		latest := conversationProjectionKeyOf(&tail.Header)
		var retryNeeded bool
		r.browser.With(func(browser *browserState) {
			if demandGen == 0 || browser.viewers == 0 || browser.demandGeneration != demandGen {
				return
			}
			latest.display = browser.displayRevision
			if key.display != browser.displayRevision {
				retryNeeded = true
				return
			}
			previous := browser.inputs.conversations.GetShared(id)
			if latest.ordinal < key.ordinal {
				if previous == nil {
					retryNeeded = true
				}
				return
			}
			if previous != nil &&
				(key.ordinal < previous.key.ordinal ||
					(key.ordinal == previous.key.ordinal && key != latest)) {
				return
			}
			// A newer one-shot read or a same-ordinal repair can supersede
			// a warmup before the first cached conversation is installed.
			if key != latest && (!browser.satisfiesOneShot(id, key) || (previous == nil && key.ordinal == latest.ordinal)) {
				retryNeeded = true
				return
			}
			browser.clearOneShotFloor(id)
			// Scope the opaque presentation key to this daemon incarnation and
			// demand generation so clients carrying cursors across a restart or
			// projector clear reset instead of filtering against discarded
			// per-entry UpdatedSeq state.
			transcriptArg.PresentationKey = fmt.Sprintf("%s:g%d:%s", browser.incarnation, demandGen, transcriptArg.PresentationKey)
			browser.inputs.conversations.Insert(id, conversationPreviewOf(key, &transcriptArg))
			browser.transcripts.SendModify(func(transcripts *core.SnapshotMap[string, client.WebBrowserTranscript]) {
				// A keyless poll can miss rewritten rows from an earlier presentation.
				prior := transcripts.GetShared(id)
				if prior != nil && prior.PresentationKey == transcriptArg.PresentationKey {
					transcriptArg.ResetThroughSeq = prior.ResetThroughSeq
				} else {
					transcriptArg.ResetThroughSeq = transcriptArg.LatestSeq
				}
				transcripts.InsertShared(id, transcriptArg)
			})
			for flightKey, flight := range browser.oneShots {
				if flightKey.sessionID == id {
					browser.finishOneShot(flightKey, flight, transcriptArg, nil)
				}
			}
			r.publishRevision()
		})
		return retryNeeded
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
	if launchFailure != nil {
		// Match captureRuntime's lock order. The alert and its FIFO event
		// become visible together, even if 16 more alerts arrive before capture.
		h := r.feed.Lock()
		defer r.feed.Unlock()
		e := core.ActivityFeedEntry{Kind: core.ActivityLaunch, LaunchID: launchFailure.ID, LaunchWorkspaceID: launchFailure.WorkspaceID, CreatedAtMs: launchFailure.CreatedAtMs}
		if launchFailure.SessionID != nil {
			e.SessionID = *launchFailure.SessionID
		}
		if launchFailure.Error != nil {
			e.Headline = *launchFailure.Error
		}
		h.launchArrivals = append(h.launchArrivals, e)
	}
	withOwner(r, func(*runtimeStateOwner) struct{} {
		r.browser.With(func(browser *browserState) {
			if browser.inputs.recordAction(id, errorArg, launchFailure) {
				r.publishRevision()
			}
		})
		return struct{}{}
	})
}

// dismissBrowserLaunchFailure records a person's dismissal of one launch
// alert, so a viewer opened later does not draw it again.
func (r *RuntimeState) dismissBrowserLaunchFailure(id string) {
	withOwner(r, func(*runtimeStateOwner) struct{} {
		r.browser.With(func(browser *browserState) {
			if browser.inputs.dismiss(id) {
				r.publishRevision()
			}
		})
		return struct{}{}
	})
}

type browserProjectionCapture struct {
	browserOneShotKey
	state core.StateState
	tail  *wiretypes.SessionTail
	found bool
}

func captureBrowserProjectionLocked(owner *runtimeStateOwner, id string) browserProjectionCapture {
	record := owner.controller().State.Sessions.GetShared(id)
	tail := owner.transcripts.GetShared(id)
	if record == nil || !record.State.IsActive() || tail == nil {
		return browserProjectionCapture{}
	}
	return browserProjectionCapture{
		browserOneShotKey: browserOneShotKey{
			sessionID:            id,
			key:                  conversationProjectionKeyOf(&tail.Header),
			messageNamesRevision: owner.messageNamesRevision,
		},
		state: owner.controller().State,
		tail:  tail,
		found: true,
	}
}

func (r *RuntimeState) projectBrowserConversation(ctx context.Context, shutdown context.Context, id string) (*client.WebBrowserTranscript, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parked := withOwner(r, func(owner *runtimeStateOwner) *core.SessionRecord {
		state := &owner.controllerField.State
		record := state.Sessions.GetShared(id)
		if !owner.transcripts.ContainsKey(id) && parkedRoot(record, &state.Subagents) {
			return record
		}
		return nil
	}); parked != nil {
		if _, err := r.loadParkedTail(ctx, parked); err != nil {
			return nil, err
		}
	}
	var (
		capture   browserProjectionCapture
		flightKey browserOneShotKey
		flight    *browserOneShotFlight
		flightCtx context.Context
		permits   *conversationProjectionGate
		display   client.BrowserToolDisplay
		immediate client.WebBrowserTranscript
		hit       bool
		leader    bool
	)
	// Capture the immutable tail and register the flight under the shared
	// owner-before-browser lock order so session teardown or cache install
	// cannot interleave between reading liveness and joining b.oneShots.
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		capture = captureBrowserProjectionLocked(owner, id)
		if !capture.found {
			return struct{}{}
		}
		r.browser.With(func(b *browserState) {
			capture.key.display = b.displayRevision
			display = b.display
			flightKey = capture.browserOneShotKey
			previous := b.inputs.conversations.GetShared(id)
			if cached := b.transcripts.Borrow().GetShared(id); cached != nil && previous != nil && previous.key.display == b.displayRevision {
				immediate, hit = *cached, true
				return
			}
			// Record the floor in serialized owner capture order (even when
			// joining an existing flight) so out-of-order render completions
			// across equal-ordinal digest repairs cannot regress it.
			b.recordOneShotFloor(id, capture.key)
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
		return struct{}{}
	})
	if !capture.found {
		return nil, nil
	}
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
				previous := b.inputs.conversations.GetShared(id)
				if cached := b.transcripts.Borrow().GetShared(id); cached != nil && previous != nil && previous.key.display == b.displayRevision {
					transcript = *cached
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
				materialized := capture.tail.Materialized()
				names := messageNames{state: &capture.state}
				names.apply(materialized.Transcript)
				var p client.BrowserTranscriptProjector
				return p.ProjectWithDisplay(&materialized, display, browserToolDetailLoader(materialized.SessionID))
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
