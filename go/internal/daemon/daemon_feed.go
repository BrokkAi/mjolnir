// Port of mj-daemon/src/daemon/feed.rs.

// Bounded cursor history over immutable owner snapshots.

package daemon

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type nativeOwners = core.SnapshotMap[string, core.SnapshotMap[string, core.NativeAgentSummary]]

// Bounded immutable source snapshots. Each terminal projects its opened
// families from these same roots, so scope changes can include old history.
//
// Rust derives: Default
type priorityTailRevCache struct {
	items core.SnapshotMap[wiretypes.TailMapKey, *core.TranscriptItem]
	revs  map[string]uint64
}

// Only rows that requested a name depend on the recipient registry.
type messageRowDeps = core.SnapshotMap[wiretypes.TailMapKey, []string]
type messageDependencies = core.SnapshotMap[string, messageRowDeps]

type runtimeHistory struct {
	priorityWorkReplyIDs, priorityWorkCompleteIDs map[string]struct{}
	own                                           ownVerdictCache
	stampedWorkComplete                           map[string]struct{}
	priorityTailRevs                              map[string]priorityTailRevCache
	prioritySessions                              map[string]core.PriorityProjectionSession
	prioritySources                               prioritySources
	priorityNotificationsRev                      uint64
	priorityActivityRev                           uint64
	// Keep arrivals independent of the live alert list and of the rate
	// at which the SQLite writer consumes publications.
	launchArrivals   []core.ActivityFeedEntry
	pendingActivity  []activitySnapshot
	live             liveActivityIndex
	lastActivityFeed *core.ActivityFeed
	// activityRows are the rows the feed was published from, never changed
	// after they are published.
	activityRows map[string]store.ActivityRow
	// activityForms are the open questions among them (activityPublication.forms).
	activityForms []core.ActivityFeedEntry

	workCompleteLoaded   bool
	workCompleteStoreRev uint64
	workCompleteDBPath   string
	openWorkComplete     map[string]core.WorkCompleteNotice
	hostCapacity         *hostCapacityProjection
	installedEngines     installedEngines
	incarnation          string
	sequence             uint64
	snapshots            []runtimeCapture
	viewer               viewerPublication
	latestView           *struct {
		V0 uint64
		V1 *server.ViewerSnapshot
	}
	browserWatch   *async.WatchSender[server.ViewerSnapshot]
	bytes          int
	nativeOwners   nativeOwners
	activeChildren activeChildrenIndex
	metadataSizes  metadataSizeCache
	lastInputs     *runtimeCaptureInputs
	full           wiretypes.RuntimeProjection
	messageDeps    messageDependencies
	sessionNames   chat.SessionNames
	// The open cards in full were read from this store at this card change
	// sequence. While no decision write commits (decisionCardsStoreRev) and
	// no session changes state or archival, they are still the open cards;
	// after either, only the cards written since the sequence, and the
	// cards of the sessions that changed, are read again.
	decisionCardsLoaded    bool
	decisionCardsStoreRev  uint64
	decisionCardsDBPath    string
	decisionCardsChangeSeq int64
	// rawOpenDecisionCards is every open card in the store at that sequence,
	// whatever its session; full.DecisionCards is the deck shown, derived
	// from it and full.Records alone.
	rawOpenDecisionCards          core.SnapshotMap[string, core.DecisionCard]
	rawOpenDecisionCardsBySession core.SnapshotMap[string, core.SnapshotMap[string, struct{}]]
	attentionSource               wiretypes.RuntimeProjection
	committed                     *store.CommittedState
	// Family-scoped views recently served, oldest first. A terminal's next
	// poll finds its base here and scopes only the changes since.
	scopedField []struct {
		V0 uint64
		V1 *wiretypes.ScopedProjection
	}
}

type runtimeCapture struct {
	sequence   uint64
	runtime    wiretypes.RuntimeProjection
	browser    browserInputs
	capturedAt uint64
	bytes      int
}

func (r *runtimeCapture) browserView(cache *viewerPublication) server.ViewerSnapshot {
	return cache.project(&r.runtime, &r.browser, r.sequence, r.capturedAt)
}

// Scoped views kept for reuse; one per terminal scope covers the usual case.
const scopedViews int = 32

// The history budget: how many publications, and how many bytes of their
// deltas, stay replayable. Rust writes them inline in `retain`.
const (
	historyEntries = 4096
	historyBytes   = 16 * 1024 * 1024
)

// decisionCardDeltaBytes is the size of a card delta as JSON, measured one
// entry at a time. It stops as soon as the total passes budget, so what it
// has encoded is at most one card past it, however large the batch is.
func decisionCardDeltaBytes(changes wiretypes.KeyChanges[core.DecisionCard], budget int) (exceeded bool, total int, err error) {
	if len(changes) == 0 {
		return false, 0, nil
	}
	total = 2 // "[]"
	for i, change := range changes {
		if i > 0 {
			total++ // ","
		}
		if total > budget {
			return true, total, nil
		}
		encoded, err := core.SerdeJSON(change)
		if err != nil {
			return false, 0, err
		}
		total += len(encoded)
		if total > budget {
			return true, total, nil
		}
	}
	return false, total, nil
}

func (r *runtimeHistory) cursor() wiretypes.RuntimeCursor {
	return wiretypes.RuntimeCursor{
		AlertSequence: 0,
		Incarnation:   r.incarnation,
		Sequence:      r.sequence,
	}
}

// mapSizeCache tracks the exact serialized size of an immutable map.
type mapSizeCache[V any] struct {
	previous core.SnapshotMap[string, V]
	entries  map[string]int
	total    int
}

func (c *mapSizeCache[V]) size(next core.SnapshotMap[string, V]) (int, error) {
	entries := c.entries
	if entries == nil {
		entries = map[string]int{}
	}
	changes := map[string]int{}
	total := c.total
	for key, value := range c.previous.Changes(next, deepEqualValues[V]) {
		total -= entries[key]
		changes[key] = 0
		if value != nil {
			var one core.SnapshotMap[string, V]
			one.Insert(key, *value)
			n, err := serializedSize(one)
			if err != nil {
				return 0, err
			}
			changes[key] = n - 2
			total += changes[key]
		}
	}
	for key, size := range changes {
		if size == 0 {
			delete(entries, key)
		} else {
			entries[key] = size
		}
	}
	c.previous, c.entries, c.total = next, entries, total
	commas := len(entries) - 1
	if commas < 0 {
		commas = 0
	}
	return 2 + total + commas, nil
}

type countingWriter int

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}
func serializedSize(v any) (int, error) {
	var cw countingWriter
	err := jsonv2.MarshalWrite(&cw, core.SerdeCollections(v), json.DefaultOptionsV1(), jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.PreserveRawStrings(false))
	return int(cw), err
}

type sharedSnapshotSizeCache[T any] struct {
	last, placeholder     core.SharedSnapshot[T]
	size, placeholderSize int
	valid                 bool
}

// RuntimeMetadata writes nil collection snapshots as empty collections.
func sharedFieldSize[T any](value core.SharedSnapshot[T]) (int, error) {
	v := reflect.ValueOf(value.Get()).Elem()
	if (v.Kind() == reflect.Map || v.Kind() == reflect.Slice) && v.IsNil() {
		return 2, nil
	}
	return serializedSize(value)
}

// Replace the field with a shared zero value and count only the difference.
func (c *sharedSnapshotSizeCache[T]) replace(field *core.SharedSnapshot[T], extra *int) error {
	if !c.valid || !c.last.PtrEq(*field) {
		if !c.valid {
			var zero T
			c.placeholder = core.NewSharedSnapshot(zero)
			n, err := sharedFieldSize(c.placeholder)
			if err != nil {
				return err
			}
			c.placeholderSize = n
		}
		n, err := sharedFieldSize(*field)
		if err != nil {
			return err
		}
		c.last, c.size, c.valid = *field, n, true
	}
	*field = c.placeholder
	*extra += c.size - c.placeholderSize
	return nil
}

type metadataSizeCache struct {
	defaultConfig       core.SharedSnapshot[core.Config]
	sizes               mapSizeCache[core.HostContainerSize]
	config              sharedSnapshotSizeCache[core.Config]
	quotas              sharedSnapshotSizeCache[wiretypes.QuotaSnapshot]
	storage             sharedSnapshotSizeCache[[]core.TargetStorageView]
	hostCapacities      sharedSnapshotSizeCache[[]wiretypes.RuntimeHostCapacity]
	containerCapacities sharedSnapshotSizeCache[map[string]wiretypes.RuntimeContainerCapacity]
	profileCapabilities sharedSnapshotSizeCache[core.ProfileCapabilitiesSnapshot]
	availability        sharedSnapshotSizeCache[wiretypes.RuntimeAvailability]
	launchRecency       sharedSnapshotSizeCache[[]wiretypes.LaunchRecency]

	attention  mapSizeCache[core.SessionAttention]
	frontiers  mapSizeCache[uint64]
	dismissals mapSizeCache[core.NotificationDismissal]
	holders    mapSizeCache[string]
	cards      mapSizeCache[wiretypes.NotificationCard]
}

func (c *metadataSizeCache) deltaSize(delta wiretypes.RuntimeDelta) (int, error) {
	if delta.Metadata == nil {
		return serializedSize(delta)
	}
	metadata := *delta.Metadata
	extra := 0
	add := func(n int, err error) error {
		if err != nil {
			return err
		}
		extra += n - 2
		return nil
	}
	if metadata.Config.PtrEq(core.SharedSnapshot[core.Config]{}) {
		if c.defaultConfig.PtrEq(core.SharedSnapshot[core.Config]{}) {
			c.defaultConfig = core.NewSharedSnapshot(core.DefaultConfig())
		}
		metadata.Config = c.defaultConfig
	}
	// MountHistory is browser-only (json:"-"). ContainerSizes omits the entire member when empty.
	if !metadata.ContainerSizes.IsEmpty() {
		n, err := c.sizes.size(metadata.ContainerSizes)
		if err != nil {
			return 0, err
		}
		extra += len(`,"container_sizes":`) + n
		metadata.ContainerSizes = core.SnapshotMap[string, core.HostContainerSize]{}
	}
	if err := c.config.replace(&metadata.Config, &extra); err != nil {
		return 0, err
	}
	if err := c.quotas.replace(&metadata.Quotas, &extra); err != nil {
		return 0, err
	}
	if err := c.storage.replace(&metadata.Storage, &extra); err != nil {
		return 0, err
	}
	if err := c.hostCapacities.replace(&metadata.HostCapacities, &extra); err != nil {
		return 0, err
	}
	if err := c.containerCapacities.replace(&metadata.ContainerCapacities, &extra); err != nil {
		return 0, err
	}
	if err := c.profileCapabilities.replace(&metadata.ProfileCapabilities, &extra); err != nil {
		return 0, err
	}
	if err := c.availability.replace(&metadata.Availability, &extra); err != nil {
		return 0, err
	}
	if err := c.launchRecency.replace(&metadata.LaunchRecency, &extra); err != nil {
		return 0, err
	}
	if err := add(c.attention.size(metadata.SessionAttention)); err != nil {
		return 0, err
	}
	if err := add(c.frontiers.size(metadata.UnreadFrontiers)); err != nil {
		return 0, err
	}
	if err := add(c.dismissals.size(metadata.NotificationDismissals)); err != nil {
		return 0, err
	}
	if err := add(c.holders.size(metadata.FormHolders)); err != nil {
		return 0, err
	}
	metadata.SessionAttention = core.SnapshotMap[string, core.SessionAttention]{}
	metadata.UnreadFrontiers = core.SnapshotMap[string, uint64]{}
	metadata.NotificationDismissals = core.SnapshotMap[string, core.NotificationDismissal]{}
	metadata.FormHolders = core.SnapshotMap[string, string]{}
	if metadata.NotificationCards != nil {
		if err := add(c.cards.size(*metadata.NotificationCards)); err != nil {
			return 0, err
		}
		empty := core.SnapshotMap[string, wiretypes.NotificationCard]{}
		metadata.NotificationCards = &empty
	}
	delta.Metadata = &metadata
	n, err := serializedSize(delta)
	return n + extra, err
}

func (r *runtimeHistory) ensureIncarnation() (string, error) {
	if r.incarnation == "" {
		incarnation, err := core.NewCommandID("runtime-feed")
		if err != nil {
			return "", err
		}
		r.incarnation = incarnation
	}
	return r.incarnation, nil
}

func (r *runtimeHistory) retain(next wiretypes.RuntimeProjection, browser browserInputs) error {
	if _, err := r.ensureIncarnation(); err != nil {
		return err
	}
	size := 0
	if len(r.snapshots) > 0 {
		previous := &r.snapshots[len(r.snapshots)-1]
		delta := wiretypes.RuntimeDeltaBetween(&previous.runtime, &next)
		if delta.IsEmpty() && previous.browser.sameAs(&browser) {
			return nil
		}
		// The cards are measured entry by entry, so a burst of them is never
		// held as one buffer, and one past the budget is not measured further.
		cardBytes := 0
		if len(delta.DecisionCards) > 0 {
			exceeded, total, err := decisionCardDeltaBytes(delta.DecisionCards, historyBytes)
			if err != nil {
				return err
			}
			if exceeded {
				// Past the budget, the history is discarded down to this
				// publication, so the rest of the delta is not measured.
				size = historyBytes + 1
			}
			cardBytes = total + len(`,"decision_cards":`)
			delta.DecisionCards = nil
		}
		if size == 0 {
			measured, err := r.metadataSizes.deltaSize(delta)
			if err != nil {
				return err
			}
			size = measured + cardBytes
		}
	}
	r.sequence++
	// `u64::try_from(epoch_millis()).unwrap_or_default() / 1_000`
	capturedAt := uint64(0)
	if millis := core.EpochMillis(); millis > 0 {
		capturedAt = uint64(millis) / 1_000
	}
	r.snapshots = append(r.snapshots, runtimeCapture{
		sequence:   r.sequence,
		runtime:    next,
		browser:    browser,
		capturedAt: capturedAt,
		bytes:      size,
	})
	r.bytes += size
	for len(r.snapshots) > 1 && (len(r.snapshots) > historyEntries || r.bytes > historyBytes) {
		r.bytes -= r.snapshots[0].bytes
		// Release the evicted publication's references with its slot.
		r.snapshots[0] = runtimeCapture{}
		r.snapshots = r.snapshots[1:]
	}
	// The current projection is required even when one change exceeds the
	// history budget. It establishes a new snapshot boundary without retaining
	// that oversized change as a replayable batch.
	if r.bytes > historyBytes {
		r.snapshots[len(r.snapshots)-1].bytes = 0
		r.bytes = 0
	}
	// A view of an evicted publication can no longer be served, and would
	// keep that publication's rows and tails alive.
	oldest := r.snapshots[0].sequence
	r.scopedField = slices.DeleteFunc(r.scopedField, func(held struct {
		V0 uint64
		V1 *wiretypes.ScopedProjection
	}) bool {
		return held.V0 < oldest
	})
	return nil
}

// A session's tail as it was at `cursor`. Answering from the retained
// version rather than the newest one is what makes every delta after
// `cursor` apply to it.
func (r *runtimeHistory) sessionTail(cursor *wiretypes.RuntimeCursor, sessionID string) wiretypes.SessionTailReply {
	if cursor.Incarnation != r.incarnation {
		return wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyResetRequired}
	}
	projection := r.snapshot(cursor.Sequence)
	if projection == nil {
		return wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyResetRequired}
	}
	tail := projection.Transcripts.GetShared(sessionID)
	if tail == nil {
		return wiretypes.SessionTailReply{Kind: wiretypes.SessionTailReplyNoTail}
	}
	return wiretypes.SessionTailReplyOf(tail)
}

// The open Decision Cards as they were at `cursor`, newest first, or when
// `from` is given the cards that changed or closed between the two cursors;
// false when the daemon holds neither. Like a tail, they are read at the
// client's own versions so the deltas after `cursor` apply to them. The cards
// are the shared entries of the retained publications, not copies.
func (r *runtimeHistory) decisionCardChanges(from, cursor *wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool) {
	if cursor.Incarnation != r.incarnation {
		return nil, false
	}
	after := r.snapshot(cursor.Sequence)
	if after == nil {
		return nil, false
	}
	var changes wiretypes.KeyChanges[core.DecisionCard]
	if from == nil {
		cards := make([]*core.DecisionCard, 0, after.DecisionCards.Len())
		for _, card := range after.DecisionCards.All() {
			cards = append(cards, card)
		}
		slices.SortFunc(cards, func(a, b *core.DecisionCard) int {
			return core.CompareDecisionCards(*a, *b)
		})
		for _, card := range cards {
			changes = append(changes, wiretypes.KeyChange[core.DecisionCard]{ID: card.DecisionID, Value: card})
		}
		return changes, true
	}
	if from.Incarnation != r.incarnation {
		return nil, false
	}
	before := r.snapshot(from.Sequence)
	if before == nil {
		return nil, false
	}
	for id, card := range before.DecisionCards.Changes(after.DecisionCards, server.DecisionCardWireEqual) {
		changes = append(changes, wiretypes.KeyChange[core.DecisionCard]{ID: id, Value: card})
	}
	return changes, true
}

func (r *runtimeHistory) index(sequence uint64) (int, bool) {
	if len(r.snapshots) == 0 || sequence < r.snapshots[0].sequence {
		return 0, false
	}
	offset := sequence - r.snapshots[0].sequence
	if offset >= uint64(len(r.snapshots)) {
		return 0, false
	}
	return int(offset), true
}

func (r *runtimeHistory) snapshot(sequence uint64) *wiretypes.RuntimeProjection {
	index, ok := r.index(sequence)
	if !ok {
		return nil
	}
	return &r.snapshots[index].runtime
}

func (r *runtimeHistory) latestBrowserView() *server.ViewerSnapshot {
	if r.latestView != nil && r.latestView.V0 == r.sequence {
		return r.latestView.V1
	}
	if len(r.snapshots) == 0 {
		panic("captured browser view")
	}
	capture := &r.snapshots[len(r.snapshots)-1]
	built := capture.browserView(&r.viewer)
	view := &built
	r.latestView = &struct {
		V0 uint64
		V1 *server.ViewerSnapshot
	}{V0: r.sequence, V1: view}
	if r.browserWatch != nil {
		r.browserWatch.SendReplace(*view)
	}
	return view
}

func (r *runtimeHistory) browserViews(requested *wiretypes.RuntimeCursor) server.BrowserViews {
	cursor := r.cursor()
	current := r.latestBrowserView()
	var base *server.ViewerSnapshot
	if requested != nil && requested.Incarnation == cursor.Incarnation {
		if index, ok := r.index(requested.Sequence); ok {
			capture := &r.snapshots[index]
			if capture.sequence == cursor.Sequence {
				base = current
			} else {
				// Walk the dependency differences in reverse. Unaffected rows
				// keep their allocations and the latest cache keeps its state.
				scratch := cloneViewerPublication(&r.viewer)
				view := capture.browserView(&scratch)
				base = &view
			}
		}
	}
	return server.BrowserViews{Cursor: cursor, Current: current, Base: base}
}

// cloneViewerPublication is `ViewerPublication::clone`: the persistent maps
// share their nodes, and the plain maps are copied so a projection on the
// copy cannot edit the original's.
func cloneViewerPublication(v *viewerPublication) viewerPublication {
	clone := *v
	clone.nativeAgents = make(map[string][]core.NativeAgent, len(v.nativeAgents))
	for id, agents := range v.nativeAgents {
		clone.nativeAgents[id] = slices.Clone(agents)
	}
	clone.reviews = make(map[string][]wiretypes.RuntimeReviewView, len(v.reviews))
	for id, reviews := range v.reviews {
		clone.reviews[id] = slices.Clone(reviews)
	}
	clone.moveRecoveries = maps.Clone(v.moveRecoveries)
	clone.operations = maps.Clone(v.operations)
	clone.dirty = maps.Clone(v.dirty)
	clone.projectDirty = maps.Clone(v.projectDirty)
	return clone
}

// The retained publication at `sequence` scoped to `parents`. A view
// served earlier is reused; otherwise the newest earlier view for the same
// parents is advanced, and only a scope never served is filtered whole.
func (r *runtimeHistory) scoped(sequence uint64, parents map[string]struct{}) *wiretypes.ScopedProjection {
	after := r.snapshot(sequence)
	if after == nil {
		return nil
	}
	sameScope := func(view *wiretypes.ScopedProjection) bool {
		return maps.Equal(view.Projection.SubagentParents, parents)
	}
	for _, held := range r.scopedField {
		if held.V0 == sequence && sameScope(held.V1) {
			return held.V1
		}
	}
	var baseView *wiretypes.ScopedProjection
	var before *wiretypes.RuntimeProjection
	for i := len(r.scopedField) - 1; i >= 0; i-- {
		held := r.scopedField[i]
		if held.V0 >= sequence || !sameScope(held.V1) {
			continue
		}
		if snapshot := r.snapshot(held.V0); snapshot != nil {
			baseView, before = held.V1, snapshot
			break
		}
	}
	var built wiretypes.ScopedProjection
	if baseView != nil {
		built = baseView.Advance(before, after)
	} else {
		built = wiretypes.NewScopedProjection(after, maps.Clone(parents))
	}
	view := &built
	r.scopedField = append(r.scopedField, struct {
		V0 uint64
		V1 *wiretypes.ScopedProjection
	}{V0: sequence, V1: view})
	if len(r.scopedField) > scopedViews {
		r.scopedField[0].V1 = nil
		r.scopedField = r.scopedField[1:]
	}
	return view
}

func (r *runtimeHistory) frameForSubagentParents(requested *wiretypes.RuntimeCursor, parents map[string]struct{}) wiretypes.RuntimeFrame {
	cursor := r.cursor()
	cursor.SubagentParents = maps.Clone(parents)
	sequence := r.sequence
	if requested != nil && !maps.Equal(requested.SubagentParents, parents) {
		requested = nil
	}
	// Scope the client's base first so the current view can advance from it.
	var before *wiretypes.ScopedProjection
	if requested != nil && requested.Incarnation == r.incarnation {
		before = r.scoped(requested.Sequence, parents)
	}
	current := r.scoped(sequence, parents)
	if current == nil {
		panic("captured projection")
	}
	switch {
	case requested == nil:
		projection := current.Projection
		return wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameSnapshot, Cursor: cursor, Projection: &projection}
	case before != nil:
		from := *requested
		from.SubagentParents = maps.Clone(requested.SubagentParents)
		changes := wiretypes.RuntimeDeltaBetween(&before.Projection, &current.Projection)
		if len(changes.DecisionCards) > 0 {
			// A burst of card changes is not sent in one frame: the delta
			// says so, and the client streams the changes between the two
			// cursors, keeping the cards it holds.
			exceeded, _, err := decisionCardDeltaBytes(changes.DecisionCards, core.MaxFrameBytes/2)
			if err != nil {
				return wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameResetRequired}
			}
			if exceeded {
				changes.DecisionCards = nil
				changes.DecisionCardsDeferred = true
			}
		}
		return wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameDelta, From: from, Cursor: cursor, Changes: &changes}
	default:
		return wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameResetRequired}
	}
}

// Whether a record was added, removed, or changed in what
// [`mj_client::runtime_feed::launch_recency`] reads. Most publications change
// neither, and the summary reads every record.
func launchInputsChanged(before *wiretypes.RuntimeProjection, after *wiretypes.RuntimeProjection) bool {
	type inputs struct {
		bundleID         string
		lastProfile      string
		targetTemplateID string
		createdAt        string
	}
	inputsOf := func(record *core.SessionRecord) (inputs, bool) {
		if record == nil {
			return inputs{}, false
		}
		return inputs{record.BundleID, record.LastProfile, record.TargetTemplateID, record.CreatedAt}, true
	}
	for id, record := range before.Records.Changes(after.Records, deepEqualValues[core.SessionRecord]) {
		beforeInputs, beforeOK := inputsOf(before.Records.GetShared(id))
		afterInputs, afterOK := inputsOf(record)
		if beforeOK != afterOK || beforeInputs != afterInputs {
			return true
		}
	}
	return false
}

// Every session, stopped ones included, for the in-process web server.
// Terminal clients receive a scoped projection through
// [`Self::runtime_changes_for_subagent_parents`].
func (r *RuntimeState) runtimePublication() (wiretypes.RuntimeProjection, error) {
	if _, err := r.captureRuntime(); err != nil {
		return wiretypes.RuntimeProjection{}, err
	}
	history := r.feed.Lock()
	defer r.feed.Unlock()
	return history.full, nil
}

func (r *RuntimeState) browserViews(requested *wiretypes.RuntimeCursor) (server.BrowserViews, error) {
	if _, err := r.captureRuntime(); err != nil {
		return server.BrowserViews{}, err
	}
	history := r.feed.Lock()
	defer r.feed.Unlock()
	return history.browserViews(requested), nil
}

func (r *RuntimeState) subscribeBrowserViews() (*async.WatchReceiver[server.ViewerSnapshot], error) {
	if _, err := r.captureRuntime(); err != nil {
		return nil, err
	}
	history := r.feed.Lock()
	defer r.feed.Unlock()
	current := history.latestBrowserView()
	if history.browserWatch == nil {
		sender, initial := async.NewWatch(*current)
		// Subscribers come from `Subscribe`; Rust drops the first receiver.
		initial.Close()
		history.browserWatch = sender
	}
	return history.browserWatch.Subscribe(), nil
}

// followBrowserViews keeps the browser watch at the newest view, capturing
// once per runtime revision. A failed capture is logged and the next revision
// captures again: stopping here would end the API server for a failure the
// phone control loop's own capture of the same revision may not see. A
// failure that persists also fails that capture, which ends the server.
func (r *RuntimeState) followBrowserViews(ctx context.Context, revisions *async.WatchReceiver[uint64]) error {
	for revisions.Changed(ctx) == nil {
		revisions.BorrowAndUpdate()
		captureErr, err := core.SpawnBlockingIn(ctx, func() error {
			_, err := r.browserViews(nil)
			return err
		}).Join(ctx)
		if err != nil {
			return err
		}
		if captureErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("could not refresh the browser view", "error", captureErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("daemon stopped publishing runtime revisions to the browser")
}

// ownerCapture is what one pass under the operational owner reads. History
// serialization never holds the owner: only immutable roots and the bounded
// active-operation projection cross that lock.
type ownerCapture struct {
	full         wiretypes.RuntimeProjection
	browser      browserInputs
	nativeOwners nativeOwners
	committed    *store.CommittedState
	// capacityHosts is the grouping of full.Metadata.Config, which every
	// capacity row published with that configuration follows.
	capacityHosts   []core.DeploymentCapacityTarget
	capacityRecords core.SnapshotMap[string, core.SessionRecord]
	reservations    map[string]containerCapacityReservation
	retired         store.RetiredContainerAllocations
}

// runtimeCaptureInputs holds the immutable handles and small values read before
// deriving the publication. It is installed only after a successful capture.
type runtimeCaptureInputs struct {
	activity     *activityPublication
	capture      ownerCapture
	storeRev     uint64
	dbPath       string
	availability *setup.AvailabilityReport
}

func (a *runtimeCaptureInputs) same(b *runtimeCaptureInputs) bool {
	x, y := &a.capture.full, &b.capture.full
	if a.activity != b.activity || x.Revision != y.Revision || a.storeRev != b.storeRev || a.dbPath != b.dbPath ||
		a.availability != b.availability || a.capture.committed != b.capture.committed ||
		!a.capture.browser.sameAs(&b.capture.browser) {
		return false
	}
	if !snapshotMapUnchanged(x.Records, y.Records) || !snapshotMapUnchanged(x.Subagents, y.Subagents) ||
		!snapshotMapUnchanged(x.EnvironmentOwners, y.EnvironmentOwners) || !snapshotMapUnchanged(x.Sessions, y.Sessions) ||
		!snapshotMapUnchanged(x.Transcripts, y.Transcripts) || !snapshotMapUnchanged(x.Moves, y.Moves) ||
		!snapshotMapUnchanged(x.SessionCPU, y.SessionCPU) ||
		!a.capture.nativeOwners.Equal(b.capture.nativeOwners, func(a, b *core.SnapshotMap[string, core.NativeAgentSummary]) bool {
			return snapshotMapUnchanged(*a, *b)
		}) {
		return false
	}
	m, n := x.Metadata, y.Metadata
	if !m.Config.PtrEq(n.Config) || !m.Quotas.PtrEq(n.Quotas) || !m.Storage.PtrEq(n.Storage) ||
		!m.HostCapacities.PtrEq(n.HostCapacities) || !m.ContainerCapacities.PtrEq(n.ContainerCapacities) ||
		!m.ProfileCapabilities.PtrEq(n.ProfileCapabilities) ||
		!snapshotMapUnchanged(m.ContainerSizes, n.ContainerSizes) || !snapshotMapUnchanged(m.MountHistory, n.MountHistory) {
		return false
	}
	m.Config, n.Config = core.SharedSnapshot[core.Config]{}, core.SharedSnapshot[core.Config]{}
	m.Quotas, n.Quotas = core.SharedSnapshot[wiretypes.QuotaSnapshot]{}, core.SharedSnapshot[wiretypes.QuotaSnapshot]{}
	m.Storage, n.Storage = core.SharedSnapshot[[]core.TargetStorageView]{}, core.SharedSnapshot[[]core.TargetStorageView]{}
	m.HostCapacities, n.HostCapacities = core.SharedSnapshot[[]wiretypes.RuntimeHostCapacity]{}, core.SharedSnapshot[[]wiretypes.RuntimeHostCapacity]{}
	m.ContainerCapacities, n.ContainerCapacities = core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity]{}, core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity]{}
	m.ProfileCapabilities, n.ProfileCapabilities = core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]{}, core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]{}
	m.ContainerSizes, n.ContainerSizes = core.SnapshotMap[string, core.HostContainerSize]{}, core.SnapshotMap[string, core.HostContainerSize]{}
	m.MountHistory, n.MountHistory = core.SnapshotMap[string, []string]{}, core.SnapshotMap[string, []string]{}
	return reflect.DeepEqual(m, n)
}

func (r *RuntimeState) captureRuntime() (wiretypes.RuntimeCursor, error) {
	history := r.feed.Lock()
	defer r.feed.Unlock()
	reviews := r.reviewHost.Views()
	captured, err := withOwner2(r, func(owner *runtimeStateOwner) (ownerCapture, error) {
		if err := owner.ensureAvailable(); err != nil {
			return ownerCapture{}, err
		}
		controllerView := owner.controller()
		committed := owner.committed()
		var moves core.SnapshotMap[string, core.MoveOperation]
		var retired store.RetiredContainerAllocations
		var native nativeOwners
		if committed != nil {
			moves = committed.Moves
			retired = committed.RetiredContainerAllocations
			native = committed.NativeAgents
		}
		lifecycles, waking := runtimeStateActiveLifecyclesWith(owner)
		records := owner.projectedRecords()
		capacityHosts := targets.CapacityHosts(owner.configSnapshot.Get(), owner.activeRecords())
		var browser browserInputs
		r.browser.With(func(state *browserState) {
			// Compare actor tails with actor tails, before display-only changes.
			previous := &history.full
			if history.lastInputs != nil {
				previous = &history.lastInputs.capture.full
			}
			browser = state.capture(owner, previous, &records)
		})
		return ownerCapture{
			full: wiretypes.RuntimeProjection{
				Revision:          r.revisions.current(),
				Records:           records,
				Subagents:         controllerView.State.Subagents,
				EnvironmentOwners: controllerView.State.EnvironmentOwners,
				Sessions:          owner.sessions,
				Transcripts:       owner.transcripts,
				SessionCPU:        r.sessionManager.SessionCPU.Borrow(),
				Moves:             moves,
				Metadata: wiretypes.RuntimeMetadata{
					OperatorPresence:      controllerView.State.OperatorPresence,
					Config:                owner.configSnapshot,
					ProfileCapabilityKeys: owner.configKeys,
					DefaultTargets:        maps.Clone(controllerView.Config.DefaultTargets),
					ContainerSizes:        controllerView.State.ContainerSizes,
					MountHistory:          controllerView.State.MountHistory,
					LaunchPreferences:     controllerView.State.LaunchPreferences(),
					Lifecycles:            lifecycles,
					WakingSessions:        waking,
				},
			},
			browser:         browser,
			nativeOwners:    native,
			committed:       committed,
			capacityHosts:   capacityHosts,
			capacityRecords: controllerView.State.Sessions,
			reservations:    maps.Clone(owner.containerReservations),
			retired:         retired,
		}, nil
	})
	if err != nil {
		return wiretypes.RuntimeCursor{}, err
	}
	full, browser, native, committed := captured.full, captured.browser, captured.nativeOwners, captured.committed
	storeRev, dbPath := store.DecisionCardsRevision(), store.DatabasePath()
	if !history.workCompleteLoaded || history.workCompleteStoreRev != storeRev || history.workCompleteDBPath != dbPath {
		history.openWorkComplete, err = store.LoadOpenWorkCompleteNotices()
		if err != nil {
			return wiretypes.RuntimeCursor{}, err
		}
		history.workCompleteLoaded = true
		history.workCompleteStoreRev, history.workCompleteDBPath = storeRev, dbPath
	}
	// The Activity publication follows the work read, so a dismissed reply
	// cannot reappear when its work-complete notice arrives late.
	activity := r.activity.current.Load()
	var feed *core.ActivityFeed
	if activity != nil {
		feed = activity.feed
		for _, answer := range activity.feed.Answers {
			if record := full.Records.GetShared(answer.SessionID); record.CompletionDiscarded(answer.Completion) {
				filtered := *activity.feed
				filtered.Answers = slices.DeleteFunc(slices.Clone(activity.feed.Answers), func(entry core.ActivityFeedEntry) bool {
					r := full.Records.GetShared(entry.SessionID)
					return r.CompletionDiscarded(entry.Completion)
				})
				if reflect.DeepEqual(history.lastActivityFeed, &filtered) {
					feed = history.lastActivityFeed
				} else {
					feed = &filtered
				}
				break
			}
		}
		full.ActivityCutoffs = activity.state.Cutoffs
		full.LegacyImportant = activity.state.LegacyImportant
	}
	var availabilityReport *setup.AvailabilityReport
	r.availabilityField.With(func(state *availability) { availabilityReport = state.report })
	if committed != nil {
		full.Metadata.Workspaces = committed.Workspaces.Workspaces
		full.Metadata.DefaultWorkspaceExists = committed.Workspaces.DefaultWorkspaceExists
	}
	full.Metadata.Reviews = reviews
	if words := r.stagingWarning.Load(); words != nil {
		full.Metadata.StagingWarningWords = words
		full.Metadata.StagingWarning = words.English()
	}
	r.startupDiagnostics.With(func(diagnostics *[]l10n.Message) {
		for _, words := range *diagnostics {
			full.Metadata.StartupDiagnostics = append(full.Metadata.StartupDiagnostics, wiretypes.StartupDiagnostic{Text: words.English(), Words: &words})
		}
	})
	r.notices.With(func(notices *[]surfaceNotice) {
		full.Metadata.Notices = make([]wiretypes.RuntimeNotice, 0, len(*notices))
		public := make([]wiretypes.RuntimeNotice, 0, len(*notices))
		for _, entry := range *notices {
			full.Metadata.Notices = append(full.Metadata.Notices, entry.notice)
			if entry.creation {
				full.Metadata.CreationNoticeIDs = append(full.Metadata.CreationNoticeIDs, entry.notice.ID)
			}
			if entry.publicText != nil {
				visible := entry.notice
				visible.Text = *entry.publicText
				visible.Words = entry.publicWords
				public = append(public, visible)
			}
		}
		if len(history.snapshots) > 0 {
			previous := history.snapshots[len(history.snapshots)-1].browser.notices
			if slices.Equal(*previous.Get(), public) {
				browser.notices = previous
				return
			}
		}
		browser.notices = core.NewSharedSnapshot(public)
	})
	r.uiRequests.With(func(board *uiRequestBoard) {
		full.Metadata.UIRequests = board.published()
	})
	r.quota.With(func(board *quotaBoard) {
		full.Metadata.Quotas = board.snapshot
	})
	if feed := r.capacityFeed(); feed != nil {
		if history.hostCapacity == nil {
			projection := newHostCapacityProjection(feed)
			history.hostCapacity = &projection
		}
		history.hostCapacity.publish(&captured, &full.Metadata)
	} else {
		full.Metadata.Storage = targets.ViewsSnapshot()
	}
	if catalog, ok := r.profileCatalog.Get(); ok {
		full.Metadata.ProfileCapabilities = catalog.Snapshot()
	} else {
		full.Metadata.ProfileCapabilities = core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]{}
	}
	if launch := r.recentLaunch.Borrow(); launch != nil {
		held := *launch
		full.Metadata.RecentLaunch = &held
	}
	inputs := runtimeCaptureInputs{activity: activity, capture: ownerCapture{full: full, browser: browser, nativeOwners: native, committed: committed}, storeRev: storeRev, dbPath: dbPath, availability: availabilityReport}
	if history.incarnation != "" && history.lastInputs != nil && history.lastInputs.same(&inputs) && history.installedEngines.isFresh(availabilityReport, currentEnvPath()) {
		return history.cursor(), nil
	}
	full.Metadata.WorkspaceNames = make(map[string]string, len(full.Metadata.Workspaces))
	for _, workspace := range full.Metadata.Workspaces {
		full.Metadata.WorkspaceNames[workspace.ID] = workspace.Name
	}
	openCards, err := history.readOpenDecisionCards(full.Records, storeRev, dbPath)
	if err != nil {
		return wiretypes.RuntimeCursor{}, err
	}
	full.DecisionCards = openCards.visible
	full.ActivityOpenCards = openCards.raw
	full.ActivityDecisionSeq = openCards.changeSeq
	if committed != nil {
		full.ActivityNativeSeq = committed.NativeArrivalSeq
	}

	history.installedEngines.observeCheck(availabilityReport)
	projected := project(availabilityReport, full.Metadata.Config.Get(), &history.installedEngines)
	previousAvailability := history.full.Metadata.Availability
	if reflect.DeepEqual(previousAvailability.Get(), &projected) {
		full.Metadata.Availability = previousAvailability
	} else {
		full.Metadata.Availability = core.NewSharedSnapshot(projected)
	}
	full.Metadata.ContainerUpgradeSessions = maps.Clone(history.full.Metadata.ContainerUpgradeSessions)
	if full.Metadata.ContainerUpgradeSessions == nil {
		full.Metadata.ContainerUpgradeSessions = map[string]struct{}{}
	}
	for id, record := range history.full.Records.Changes(full.Records, deepEqualValues[core.SessionRecord]) {
		if record != nil && core.ContainerSettingsUpgradeSupported(record) {
			full.Metadata.ContainerUpgradeSessions[id] = struct{}{}
		} else {
			delete(full.Metadata.ContainerUpgradeSessions, id)
		}
	}
	full.Metadata.FailedLaunchRetries = maps.Clone(history.full.Metadata.FailedLaunchRetries)
	if full.Metadata.FailedLaunchRetries == nil {
		full.Metadata.FailedLaunchRetries = map[string]struct{}{}
	}
	refreshFailedLaunch := func(id string) {
		record := full.Records.GetShared(id)
		if record != nil && store.FailedFirstLaunch(record, full.Subagents.ContainsKey(id), full.Moves.GetShared(id)) {
			full.Metadata.FailedLaunchRetries[id] = struct{}{}
		} else {
			delete(full.Metadata.FailedLaunchRetries, id)
		}
	}
	for id := range history.full.Records.Changes(full.Records, deepEqualValues[core.SessionRecord]) {
		refreshFailedLaunch(id)
	}
	for id := range history.full.Subagents.Changes(full.Subagents, deepEqualValues[core.SubagentMetadata]) {
		refreshFailedLaunch(id)
	}
	for id := range history.full.Moves.Changes(full.Moves, deepEqualValues[core.MoveOperation]) {
		refreshFailedLaunch(id)
	}
	full.NativeAgents = history.full.NativeAgents
	sameOwnerChildren := func(a, b *core.SnapshotMap[string, core.NativeAgentSummary]) bool {
		return a.Equal(*b, deepEqualValues[core.NativeAgentSummary])
	}
	for ownerID, children := range history.nativeOwners.Changes(native, sameOwnerChildren) {
		var before, after core.SnapshotMap[string, core.NativeAgentSummary]
		if held := history.nativeOwners.GetShared(ownerID); held != nil {
			before = *held
		}
		if children != nil {
			after = *children
		}
		for child, value := range before.Changes(after, deepEqualValues[core.NativeAgentSummary]) {
			if old := before.GetShared(child); old != nil {
				full.NativeAgents.Remove(old.Agent.ViewID())
			}
			if value != nil {
				full.NativeAgents.Insert(value.Agent.ViewID(), *value)
			}
		}
	}
	if launchInputsChanged(&history.full, &full) {
		full.Metadata.LaunchRecency = core.NewSharedSnapshot(wiretypes.LaunchRecencyOf(full.Records))
	} else {
		full.Metadata.LaunchRecency = history.full.Metadata.LaunchRecency
	}
	nowMs := core.EpochMillis()
	projectActivityWithChildren(&full, &history.attentionSource, committed, history.committed, history.activeChildren.update(&full), nowMs, &history.own)
	source := full
	updateAttention(&history.attentionSource, &full, committed, history.lastActivityFeed, feed)
	full.ActivityLaunches = history.launchArrivals
	effectiveWork := filterDismissedWorkComplete(history.openWorkComplete, activity)
	full.ActivityWork = effectiveWork
	stamped := stampWorkCompleteIncremental(&full, effectiveWork, history.stampedWorkComplete)
	if history.incarnation == "" {
		if r.activity.incarnation != "" {
			history.incarnation = r.activity.incarnation
		} else if _, err := history.ensureIncarnation(); err != nil {
			return wiretypes.RuntimeCursor{}, err
		}
	}
	history.activityRows, history.activityForms = nil, nil
	if activity != nil {
		history.activityRows, history.activityForms = activity.state.Rows, activity.forms
	}
	history.projectPriority(&full, feed, committed)
	history.lastActivityFeed = feed
	// Preserve decorated rows as well as the attention tree across polls.
	sessions := history.full.Sessions
	for id, view := range history.attentionSource.Sessions.Changes(source.Sessions, wiretypes.RuntimeSessionViewEqual) {
		if view == nil {
			sessions.Remove(id)
			continue
		}
		decorated := *view
		decorated.Attention = core.SessionAttentionUnknown
		if attention := full.Metadata.SessionAttention.GetShared(id); attention != nil {
			decorated.Attention = *attention
		}
		sessions.Insert(id, decorated)
	}
	// Keep the time a live failure first appeared, even if more runtime
	// publications arrive before the Activity writer reads this snapshot.
	full.ActivityFailureTimes = history.full.ActivityFailureTimes
	for id, state := range history.full.Metadata.SessionAttention.Changes(full.Metadata.SessionAttention, func(a, b *core.SessionAttention) bool { return *a == *b }) {
		if state != nil && (*state == core.SessionAttentionFailed || *state == core.SessionAttentionUnreachable) {
			full.ActivityFailureTimes.Insert(id, nowMs)
		} else {
			full.ActivityFailureTimes.Remove(id)
		}
		view := sessions.GetShared(id)
		if view == nil {
			continue
		}
		attention := core.SessionAttentionUnknown
		if state != nil {
			attention = *state
		}
		if view.Attention != attention {
			sessions.GetMut(id).Attention = attention
		}
	}
	full.Sessions = sessions
	stampNeedsPerson(&full, &history.full)
	nextDeps := history.nameMessages(&full)
	full.ActivityIndexed = true
	if err := history.retain(full, browser); err != nil {
		history.own = nil
		return wiretypes.RuntimeCursor{}, err
	}
	source.Metadata.UnreadFrontiers = full.Metadata.UnreadFrontiers
	source.Metadata.NotificationDismissals = full.Metadata.NotificationDismissals
	source.Metadata.NotificationCards = full.Metadata.NotificationCards
	source.ActivityMutedCards = full.ActivityMutedCards
	source.ActivityForms = full.ActivityForms
	source.LiveFormSessions = full.LiveFormSessions
	source.DecisionCards = full.DecisionCards
	source.Metadata.FormHolders = full.Metadata.FormHolders
	source.Metadata.SessionAttention = full.Metadata.SessionAttention
	source.Verdicts = full.Verdicts
	history.attentionSource = source
	history.nativeOwners = native
	history.committed = committed
	history.stampedWorkComplete = stamped
	history.recordActivityTransitions(&full)
	history.launchArrivals = nil
	history.full = full
	history.messageDeps = nextDeps
	history.lastInputs = &inputs
	history.decisionCardsLoaded = true
	history.decisionCardsStoreRev = storeRev
	history.decisionCardsDBPath = dbPath
	history.decisionCardsChangeSeq = openCards.changeSeq
	history.rawOpenDecisionCards = openCards.raw
	history.rawOpenDecisionCardsBySession = openCards.bySession
	return history.cursor(), nil
}

// filterDismissedWorkComplete uses the same Activity publication as the capture.
func filterDismissedWorkComplete(open map[string]core.WorkCompleteNotice, activity *activityPublication) map[string]core.WorkCompleteNotice {
	if activity == nil || len(activity.state.DismissedReplies) == 0 {
		return open
	}
	var filtered map[string]core.WorkCompleteNotice
	for id, notice := range open {
		if notice.ReplyID == "" {
			continue
		}
		if _, dismissed := activity.state.DismissedReplies[id][notice.ReplyID]; !dismissed {
			continue
		}
		if filtered == nil {
			filtered = maps.Clone(open)
		}
		delete(filtered, id)
	}
	if filtered == nil {
		return open
	}
	return filtered
}

// sessionDecisionVisibilityChanges is the sessions that were added or
// removed or changed state or archival status: what decides whether
// their open cards are shown.
func sessionDecisionVisibilityChanges(before, after core.SnapshotMap[string, core.SessionRecord]) []string {
	var changed []string
	for id := range before.Changes(after, func(a, b *core.SessionRecord) bool {
		return a.State == b.State && a.Archived == b.Archived
	}) {
		changed = append(changed, id)
	}
	return changed
}

// decisionCardIndex is every open card in the store, with what finds them
// again, and the deck shown, derived from them and the session records alone.
type decisionCardIndex struct {
	// raw is every open card whatever its session.
	raw core.SnapshotMap[string, core.DecisionCard]
	// bySession is the IDs of the open cards of each session.
	bySession core.SnapshotMap[string, core.SnapshotMap[string, struct{}]]
	// visible is the deck shown for visible sessions.
	visible core.SnapshotMap[string, core.DecisionCard]
	// changeSeq is the card change sequence raw was read at.
	changeSeq int64
}

// putRaw makes card the open card with its ID, keeping the entry already held
// when it is the same to every client.
func (i *decisionCardIndex) putRaw(card core.DecisionCard) *core.DecisionCard {
	held := i.raw.GetShared(card.DecisionID)
	if held == nil || !server.DecisionCardWireEqual(held, &card) {
		i.raw.Insert(card.DecisionID, card)
		held = i.raw.GetShared(card.DecisionID)
	}
	ids, _ := i.bySession.Get(card.SessionID)
	ids.Insert(card.DecisionID, struct{}{})
	i.bySession.Insert(card.SessionID, ids)
	return held
}

// dropRaw makes the card with this ID not open.
func (i *decisionCardIndex) dropRaw(id, session string) {
	i.raw.Remove(id)
	i.visible.Remove(id)
	ids, found := i.bySession.Get(session)
	if !found {
		return
	}
	ids.Remove(id)
	if ids.Len() == 0 {
		i.bySession.Remove(session)
	} else {
		i.bySession.Insert(session, ids)
	}
}

// reconcile brings the shown deck to what raw says about one card, as its
// session's record says it is to be shown: the one place a card's visibility
// is decided from the record the capture holds.
func (i *decisionCardIndex) reconcile(raw *core.DecisionCard, records core.SnapshotMap[string, core.SessionRecord]) {
	record := records.GetShared(raw.SessionID)
	if record == nil || !core.DecisionSessionVisible(record.State, record.Archived) {
		i.visible.Remove(raw.DecisionID)
		return
	}
	if held := i.visible.GetShared(raw.DecisionID); held == nil || !server.DecisionCardWireEqual(held, raw) {
		i.visible.Insert(raw.DecisionID, *raw)
	}
}

// readOpenDecisionCards is the deck for the capture being made. The store is
// read for the cards alone: all of them the first time, then only those
// written since the sequence they were last read at, and only when a decision
// write has committed. Which cards are shown comes from
// the session records of this capture, so a session changing state costs no
// read at all, and every card not touched keeps its shared entry.
func (r *runtimeHistory) readOpenDecisionCards(records core.SnapshotMap[string, core.SessionRecord], storeRev uint64, dbPath string) (decisionCardIndex, error) {
	held := decisionCardIndex{raw: r.rawOpenDecisionCards, bySession: r.rawOpenDecisionCardsBySession, visible: r.full.DecisionCards, changeSeq: r.decisionCardsChangeSeq}
	if r.decisionCardsLoaded && r.decisionCardsDBPath == dbPath {
		changedSessions := sessionDecisionVisibilityChanges(r.full.Records, records)
		if r.decisionCardsStoreRev == storeRev && len(changedSessions) == 0 {
			return held, nil
		}
		incremental := true
		if r.decisionCardsStoreRev != storeRev {
			delta, err := store.LoadRawDecisionCardDelta(r.decisionCardsChangeSeq)
			if err != nil {
				return decisionCardIndex{}, err
			}
			if incremental = !delta.NeedFullReload; incremental {
				for _, change := range delta.Changes {
					if !change.Open {
						held.dropRaw(change.DecisionID, change.SessionID)
						continue
					}
					held.reconcile(held.putRaw(*change.Card), records)
				}
				held.changeSeq = delta.Seq
			}
		}
		if incremental {
			for _, session := range changedSessions {
				ids, found := held.bySession.Get(session)
				if !found {
					continue
				}
				// A destroyed session's cards are deleted by the store without a
				// card write, while its record stays.
				record := records.GetShared(session)
				gone := record == nil || record.State == core.SessionStateDestroyedWithDataLoss
				var open []string
				for id := range ids.Keys() {
					open = append(open, id)
				}
				for _, id := range open {
					if gone {
						held.dropRaw(id, session)
					} else {
						held.reconcile(held.raw.GetShared(id), records)
					}
				}
			}
			return held, nil
		}
	}
	// First read, another store, or one that is not the one read before:
	// every open card, still keeping the entries that did not change.
	cards, seq, err := store.LoadRawOpenDecisionCardsSnapshot()
	if err != nil {
		return decisionCardIndex{}, err
	}
	fresh := decisionCardIndex{changeSeq: seq}
	if r.decisionCardsDBPath == dbPath {
		fresh.raw, fresh.visible = r.rawOpenDecisionCards, r.full.DecisionCards
	}
	open := make(map[string]struct{}, len(cards))
	for _, card := range cards {
		open[card.DecisionID] = struct{}{}
		fresh.reconcile(fresh.putRaw(card), records)
	}
	var closed []string
	for id := range fresh.raw.All() {
		if _, stillOpen := open[id]; !stillOpen {
			closed = append(closed, id)
		}
	}
	for _, id := range closed {
		card := fresh.raw.GetShared(id)
		fresh.dropRaw(id, card.SessionID)
	}
	for id := range fresh.visible.All() {
		if _, stillOpen := open[id]; !stillOpen {
			fresh.visible.Remove(id)
		}
	}
	return fresh, nil
}

func (r *RuntimeState) decisionCardsAt(from, cursor *wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool) {
	history := r.feed.Lock()
	defer r.feed.Unlock()
	return history.decisionCardChanges(from, cursor)
}

func (r *RuntimeState) runtimeChangesForSubagentParents(ctx context.Context, cursor *wiretypes.RuntimeCursor, wait bool, subagentParents map[string]struct{}) (wiretypes.RuntimeFrame, error) {
	// Subscribe and mark the observed notification BEFORE capture. A change
	// during capture remains pending, so attachment cannot lose its wakeup.
	revisions := r.revisions.subscribe()
	defer revisions.Close()
	revisions.BorrowAndUpdate()
	mayWait := wait
	for {
		if _, err := r.captureRuntime(); err != nil {
			return wiretypes.RuntimeFrame{}, err
		}
		type captured struct {
			frame       wiretypes.RuntimeFrame
			sameRuntime bool
			metadata    wiretypes.RuntimeMetadata
		}
		view, err := func() (captured, error) {
			history := r.feed.Lock()
			defer r.feed.Unlock()
			current := history.cursor()
			sameRuntime := cursor != nil && cursor.Incarnation == current.Incarnation &&
				cursor.Sequence == current.Sequence && maps.Equal(cursor.SubagentParents, subagentParents)
			metadata := history.full.Metadata
			frame := history.frameForSubagentParents(cursor, subagentParents)
			if frame.Kind == wiretypes.RuntimeFrameResetRequired {
				resetCursor := history.cursor()
				resetCursor.SubagentParents = maps.Clone(subagentParents)
				scoped := history.scoped(resetCursor.Sequence, subagentParents)
				if scoped == nil {
					return captured{}, errors.New("current runtime scope")
				}
				projection := scoped.Projection
				frame = wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameSnapshot, Cursor: resetCursor, Projection: &projection}
			}
			return captured{frame, sameRuntime, metadata}, nil
		}()
		if err != nil {
			return wiretypes.RuntimeFrame{}, err
		}
		frame := view.frame
		// A frozen frame can receive a newer alert frontier, never an older
		// frontier paired with a newer runtime cursor. Subscribe before both.
		var after *uint64
		if cursor != nil {
			sequence := cursor.AlertSequence
			after = &sequence
		}
		type alertRead struct {
			high   uint64
			events []wiretypes.AlertEvent
		}
		read, readErr := store.Blocking(ctx, func() (alertRead, error) {
			high, events, err := store.AlertEventsSince(after)
			return alertRead{high, events}, err
		})
		if readErr != nil && ctx.Err() != nil {
			return wiretypes.RuntimeFrame{}, ctx.Err()
		}
		// An unreadable alert ledger must not stop runtime updates. A client
		// that already holds a frontier keeps it, with no events, and gets
		// them on a later request once the ledger reads again. A fresh
		// attach has no frontier to keep, and its read touches only the
		// sequence, so a failure there means the store itself is unreadable.
		if readErr != nil {
			if after == nil {
				return wiretypes.RuntimeFrame{}, readErr
			}
			slog.Warn("alert events could not be read; serving runtime updates without them",
				"error", readErr.Error(), "after", *after)
			read = alertRead{high: *after}
		}
		high, events := read.high, read.events
		if mayWait && view.sameRuntime && after != nil && *after == high {
			waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			// A timeout and a closed feed both just end the wait.
			waitStarted := time.Now()
			_ = revisions.Changed(waitCtx)
			server.RecordRequestWait(ctx, time.Since(waitStarted))
			cancel()
			if err := ctx.Err(); err != nil {
				return wiretypes.RuntimeFrame{}, err
			}
			mayWait = false
			continue
		}
		switch frame.Kind {
		case wiretypes.RuntimeFrameSnapshot:
			frame.Cursor.AlertSequence = high
			frame.Projection.Metadata.AlertHighSequence = high
			frame.Projection.Metadata.AlertEvents = events
		case wiretypes.RuntimeFrameDelta:
			frame.Cursor.AlertSequence = high
			if frame.Changes.Metadata != nil || after == nil || *after != high {
				if frame.Changes.Metadata == nil {
					metadata := view.metadata
					frame.Changes.Metadata = &metadata
				}
				frame.Changes.Metadata.AlertHighSequence = high
				frame.Changes.Metadata.AlertEvents = events
			}
		case wiretypes.RuntimeFrameResetRequired:
		default:
			return wiretypes.RuntimeFrame{}, fmt.Errorf("unknown runtime frame kind %d", frame.Kind)
		}
		return frame, nil
	}
}

// A page shares one snapshot. Stored reads load it only if a send needs
// a name. LoadState uses the committed writer in the daemon and the local
// database in the terminal, whose runtime feed omits out-of-scope children.
type messageNames struct {
	state *core.StateState
	names *chat.SessionNames
	err   error
}

func sameMessageName(a, b *core.SessionRecord) bool {
	return a.CreatedAt == b.CreatedAt && a.ListedTitle() == b.ListedTitle()
}

func sameMessageVisibility(a, b *core.SubagentMetadata) bool {
	return a.Kind.IsHiddenFromAgents() == b.Kind.IsHiddenFromAgents()
}

func (m *messageNames) name(item *core.TranscriptItem, requestedIDs *[]string) *core.TranscriptItem {
	return transcript.WithMessageNames(item, func(requested string, limit int) string {
		if m.state == nil {
			var state core.StateState
			state, m.err = store.LoadState()
			m.state = &state
		}
		if m.err != nil {
			return ""
		}
		// Delivery owns exact ID, prefix and hidden-session semantics.
		requested = strings.TrimSpace(requested)
		// A missing or ambiguous prefix can become resolvable later.
		if requestedIDs != nil {
			*requestedIDs = append(*requestedIDs, requested)
		}
		id, err := resolveSessionTarget(m.state, targetResolutionScopeAgentPeer{}, requested)
		if err != nil {
			return ""
		}
		record := m.state.Sessions.Index(id)
		// A legacy prefix may now identify a different, newer session.
		if len(requested) < len(id) && item.CreatedAtMs > 0 {
			created, ok := core.ParseChronoRFC3339(record.CreatedAt)
			if !ok || created.UnixMilli() > item.CreatedAtMs {
				return ""
			}
		}
		if m.names == nil {
			names := chat.NewSessionNames(m.state)
			m.names = &names
		}
		name := m.names.NoticeName(record)
		full := name.Bounded(core.MessageNameChars)
		if name.Suffix == "" || limit >= core.MessageNameChars {
			return full
		}
		// Screen the same text as before. Fitting the title around the ID
		// first could leave a partial token that no longer looks secret.
		if transcript.SafeSessionTitle(full, core.MessageNameChars) == "" {
			return ""
		}
		return name.Bounded(limit)
	})
}

func (m *messageNames) apply(items []*core.TranscriptItem) {
	for i, item := range items {
		items[i] = m.name(item, nil)
	}
}

func nameStoredMessages(items []*core.TranscriptItem) error {
	var names messageNames
	names.apply(items)
	return names.err
}

func namedTail(tail wiretypes.SessionTail, state *core.StateState) wiretypes.SessionTail {
	names := messageNames{state: state}
	for key, row := range tail.Items.All() {
		if named := names.name(*row, nil); named != *row {
			tail.Items.Insert(key, named)
		}
	}
	return tail
}

func referencesChangedSession(requests []string, changed map[string]struct{}) bool {
	for _, requested := range requests {
		for id := range changed {
			if sessionIDMatches(id, requested) {
				return true
			}
		}
	}
	return false
}

// Carry the new header and window forward even when only the queue changed.
// Refresh each affected row once, always from the raw actor snapshot.
func (m *messageNames) updateTail(
	raw wiretypes.SessionTail, prevRaw, prevNamed *wiretypes.SessionTail,
	deps messageRowDeps, renamed map[wiretypes.TailMapKey]struct{},
) (wiretypes.SessionTail, messageRowDeps) {
	next := raw
	var previous core.SnapshotMap[wiretypes.TailMapKey, *core.TranscriptItem]
	reuse := prevRaw != nil && prevNamed != nil
	if reuse {
		previous = prevRaw.Items
		next.Items = prevNamed.Items
	} else {
		deps.Clear()
	}
	refresh := func(key wiretypes.TailMapKey, row **core.TranscriptItem) {
		deps.Remove(key)
		if row == nil {
			next.Items.Remove(key)
			return
		}
		var requests []string
		item := m.name(*row, &requests)
		if reuse || item != *row {
			next.Items.Insert(key, item)
		}
		if len(requests) != 0 {
			deps.Insert(key, requests)
		}
	}
	same := func(a, b **core.TranscriptItem) bool { return wiretypes.TranscriptItemEqual(*a, *b) }
	for key, row := range previous.Changes(raw.Items, same) {
		delete(renamed, key)
		refresh(key, row)
	}
	for key := range renamed {
		refresh(key, raw.Items.GetShared(key))
	}
	return next, deps
}

// Reuse the last rendered tails until their source or the names visible to
// them change. Always start from the unmodified actor snapshot, so losing a
// recipient restores the recorded label.
func (h *runtimeHistory) nameMessages(full *wiretypes.RuntimeProjection) messageDependencies {
	var before wiretypes.RuntimeProjection
	if h.lastInputs != nil {
		before = h.lastInputs.capture.full
	}
	state := core.StateState{Sessions: full.Records, Subagents: full.Subagents}
	named := h.full.Transcripts
	changed := make(map[string]struct{})
	for id := range before.Records.Changes(full.Records, sameMessageName) {
		changed[id] = struct{}{}
	}
	for id := range before.Subagents.Changes(full.Subagents, sameMessageVisibility) {
		changed[id] = struct{}{}
	}
	dirty := make(map[string]map[wiretypes.TailMapKey]struct{})
	for id := range before.Transcripts.Changes(full.Transcripts, wiretypes.SessionTailEqual) {
		dirty[id] = nil
	}
	h.sessionNames.Update(&state)
	full.SessionNameSuffixes = h.sessionNames.Suffixes
	// Compare with the last successful publication, even after a failed retain.
	for id := range h.full.SessionNameSuffixes.Changes(full.SessionNameSuffixes, deepEqualValues[string]) {
		changed[id] = struct{}{}
	}
	if len(changed) > 0 {
		for sender, rows := range h.messageDeps.All() {
			for key, requests := range rows.All() {
				if !referencesChangedSession(*requests, changed) {
					continue
				}
				if dirty[sender] == nil {
					dirty[sender] = make(map[wiretypes.TailMapKey]struct{})
				}
				dirty[sender][key] = struct{}{}
			}
		}
	}

	names := messageNames{state: &state, names: &h.sessionNames}
	nextDeps := h.messageDeps
	for sender, renamed := range dirty {
		tail := full.Transcripts.GetShared(sender)
		if tail == nil {
			named.Remove(sender)
			nextDeps.Remove(sender)
			continue
		}
		previous, _ := h.messageDeps.Get(sender)
		next, deps := names.updateTail(*tail, before.Transcripts.GetShared(sender), named.GetShared(sender), previous, renamed)
		named.Insert(sender, next)
		if deps == previous {
			continue
		}
		if deps.IsEmpty() {
			nextDeps.Remove(sender)
		} else {
			nextDeps.Insert(sender, deps)
		}
	}
	full.Transcripts = named
	return nextDeps
}

// Only current candidates and previously stamped verdicts can change.
// Publish the returned set together with the retained verdict tree.
func stampWorkCompleteIncremental(full *wiretypes.RuntimeProjection, notices map[string]core.WorkCompleteNotice, previous map[string]struct{}) map[string]struct{} {
	stamped := make(map[string]struct{}, len(notices))
	for id := range previous {
		if _, ok := notices[id]; ok {
			continue
		}
		if verdict := full.Verdicts.GetShared(id); verdict != nil && verdict.WorkComplete != nil {
			full.Verdicts.GetMut(id).WorkComplete = nil
		}
	}
	for id, candidate := range notices {
		verdict := full.Verdicts.GetShared(id)
		if verdict == nil {
			continue
		}

		var notice *core.WorkCompleteNotice
		record := full.Records.GetShared(id)
		attention := full.Metadata.SessionAttention.GetShared(id)
		if record != nil && record.State.CanShowWorkComplete() && !record.Archived && !record.NotificationsIgnored && !full.Subagents.ContainsKey(id) && verdict.SubtreeIdle && (attention == nil || (*attention != core.SessionAttentionNeedsInput && *attention != core.SessionAttentionFailed && *attention != core.SessionAttentionUnreachable)) {
			stamped[id] = struct{}{}
			candidate.CanIgnore = true
			notice = &candidate
		}
		if !reflect.DeepEqual(verdict.WorkComplete, notice) {
			updated := *verdict
			updated.WorkComplete = notice
			full.Verdicts.Insert(id, updated)
		}
	}
	return stamped
}
