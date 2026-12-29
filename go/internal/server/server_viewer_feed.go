// Port of mj-server/src/server/viewer_feed.rs.
//
// Encode browser views from the daemon's retained runtime captures.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const maxDeltaBytes = 16 * 1024 * 1024

// alwaysMetadata names the metadata members every delta carries.
var alwaysMetadata = [3]string{"revision", "server_time_ms", "generated_at"}

// BrowserViews is what the daemon hands the browser feed for one read.
type BrowserViews struct {
	Cursor  wiretypes.RuntimeCursor
	Current *ViewerSnapshot
	// Base is present only when the requested cursor belongs to a retained
	// capture.
	Base *ViewerSnapshot
}

// ReadBrowserViews reads the views at or after a cursor.
type ReadBrowserViews func(cursor *wiretypes.RuntimeCursor) (BrowserViews, error)

// BrowserSource is where the browser feed reads: a revision that moves when
// anything is published, and a reader of the retained captures.
type BrowserSource struct {
	WatchConversations  func() func()
	ProjectConversation func(context.Context, string) (*client.WebBrowserTranscript, error)
	Revisions           *async.WatchReceiver[uint64]
	Views               ReadBrowserViews
}

// currentViewerSnapshot asks the daemon for its newest view. A decision that
// must see newly saved profiles, targets, bundles or registered sessions
// reads this instead of state.snapshotRx. The watch follows
// the daemon asynchronously, so a writer would otherwise have to refresh it
// before answering. A failed capture logs the cause and answers a fixed 503.
func currentViewerSnapshot(state *serverState) (*ViewerSnapshot, error) {
	views, err := state.browser.Views(nil)
	if err != nil {
		slog.Error("could not read browser view", "error", err.Error())
		return nil, newApiError(http.StatusServiceUnavailable, "could not read viewer state") //l10n:ignore an internal failure that deliberately tells a browser only which step failed
	}
	return views.Current, nil
}

// decideOnView runs decide against snapshot, usually from state.snapshotRx.
// The watch follows the daemon asynchronously and can miss a session just
// registered. On that refusal alone, decide again on the daemon's newest
// view. Reading it also advances the watch. Return the view that decided
// so the caller reads the remaining facts from it. A failed read answers
// that failure, never "unknown session".
func decideOnView(state *serverState, snapshot *ViewerSnapshot, decide func(*ViewerSnapshot) error) (*ViewerSnapshot, error) {
	err := decide(snapshot)
	var unknown unknownSessionError
	if !errors.As(err, &unknown) {
		return snapshot, err
	}
	newest, readErr := currentViewerSnapshot(state)
	if readErr != nil {
		return nil, readErr
	}
	return newest, decide(newest)
}

// sessionView returns the view that lists id and its row.
func sessionView(state *serverState, snapshot *ViewerSnapshot, id string) (*ViewerSnapshot, *ViewerSession, error) {
	var row *ViewerSession
	view, err := decideOnView(state, snapshot, func(view *ViewerSnapshot) error {
		var err error
		row, err = requireSessionRecord(view, id)
		return err
	})
	return view, row, err
}

// encodedFrame is one server-sent event: its id and data.
type encodedFrame struct {
	id   string
	data string
}

// conversationVersion is what a client needs to know a transcript changed:
// new rows move LatestSeq; a regrouping of the same rows moves only
// PresentationKey.
type conversationVersion struct {
	LatestSeq       uint64 `json:"latest_seq"`
	PresentationKey string `json:"presentation_key"`
}

// viewerFrame is one frame of the browser feed: serde's internally tagged enum
// (`tag = "kind"`, snake_case).
//
//sumtype:decl
type viewerFrame interface {
	json.Marshaler
	isViewerFrame()
}

// viewerFrameSnapshot is the whole projection (`"kind":"snapshot"`).
type viewerFrameSnapshot struct {
	Cursor               wiretypes.RuntimeCursor        `json:"cursor"`
	Snapshot             jsonvalue.Object               `json:"snapshot"`
	ConversationVersions map[string]conversationVersion `json:"conversation_versions,omitempty" serde:"default"`
}

// viewerFrameDelta is what changed since a retained capture (`"kind":"delta"`).
type viewerFrameDelta struct {
	From                 wiretypes.RuntimeCursor        `json:"from"`
	Cursor               wiretypes.RuntimeCursor        `json:"cursor"`
	Metadata             jsonvalue.Object               `json:"metadata"`
	Sessions             []viewerDeltaSession           `json:"sessions"`
	DetailChanged        []string                       `json:"detail_changed"`
	Interned             map[string]any                 `json:"interned"`
	ConversationVersions map[string]conversationVersion `json:"conversation_versions,omitempty" serde:"default"`
	// DecisionCardsChanged: the open cards changed, and a batch of them
	// follows this delta. A client that holds the cards does not move its
	// card cursor until the batch ends; without it, the cursor moves with the
	// delta.
	DecisionCardsChanged     bool     `json:"decision_cards_changed,omitempty" serde:"default"`
	SuspendedSessionsChanged bool     `json:"suspended_sessions_changed,omitempty"`
	ChildrenChangedParents   []string `json:"children_changed_parents,omitempty"`
}

// viewerFrameResetRequired tells the client to start again from a snapshot
// (`"kind":"reset_required"`).
type viewerFrameResetRequired struct{}

// The open Decision Cards are not part of a snapshot or a delta: the
// collection has no size bound. A client is sent them one frame per card,
// from decision_cards_reset to decision_cards_synced, then one frame per
// card that changed or closed.

// viewerFrameDecisionCardsReset starts a full catch-up: the client drops the
// cards it holds (`"kind":"decision_cards_reset"`).
type viewerFrameDecisionCardsReset struct{}

// viewerFrameDecisionCardsBatch starts a batch of changes: the client holds
// its publishing until the synced marker that ends it
// (`"kind":"decision_cards_batch"`).
type viewerFrameDecisionCardsBatch struct{}

// viewerFrameDecisionCard is one open card, new or changed
// (`"kind":"decision_card"`).
type viewerFrameDecisionCard struct{ Card core.DecisionCard }

// viewerFrameDecisionCardsSynced ends a catch-up
// (`"kind":"decision_cards_synced"`).
type viewerFrameDecisionCardsSynced struct{}

// viewerFrameDecisionCardRemoved is a card that is no longer open
// (`"kind":"decision_card_removed"`).
type viewerFrameDecisionCardRemoved struct{ DecisionID string }

func (viewerFrameSnapshot) isViewerFrame()            {}
func (viewerFrameDelta) isViewerFrame()               {}
func (viewerFrameResetRequired) isViewerFrame()       {}
func (viewerFrameDecisionCardsReset) isViewerFrame()  {}
func (viewerFrameDecisionCardsBatch) isViewerFrame()  {}
func (viewerFrameDecisionCard) isViewerFrame()        {}
func (viewerFrameDecisionCardsSynced) isViewerFrame() {}
func (viewerFrameDecisionCardRemoved) isViewerFrame() {}

// viewerDeltaSession is Rust's `(String, Option<Value>)`: a two-element array,
// the session id and its row, or null when the session is gone.
type viewerDeltaSession struct {
	ID string
	// Row is nil for None.
	Row jsonvalue.Object
}

// MarshalJSON writes `[id, row]`.
func (s viewerDeltaSession) MarshalJSON() ([]byte, error) {
	if s.Row == nil {
		return jsonvalue.Marshal([]any{s.ID, nil})
	}
	return jsonvalue.Marshal([]any{s.ID, s.Row})
}

// conversationVersionsValue is the BTreeMap of versions as serde_json writes
// it: an object in key order.
func conversationVersionsValue(versions map[string]conversationVersion) (any, error) {
	if len(versions) == 0 {
		return jsonvalue.Object{}, nil
	}
	return serdeValue(versions)
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameSnapshot) MarshalJSON() ([]byte, error) {
	cursor, err := serdeValue(f.Cursor)
	if err != nil {
		return nil, err
	}
	frame := jsonvalue.Object{}
	frame.Set("kind", "snapshot")
	frame.Set("cursor", cursor)
	frame.Set("snapshot", f.Snapshot)
	if len(f.ConversationVersions) > 0 {
		versions, err := conversationVersionsValue(f.ConversationVersions)
		if err != nil {
			return nil, err
		}
		frame.Set("conversation_versions", versions)
	}
	return frame.MarshalJSON()
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameDelta) MarshalJSON() ([]byte, error) {
	from, err := serdeValue(f.From)
	if err != nil {
		return nil, err
	}
	cursor, err := serdeValue(f.Cursor)
	if err != nil {
		return nil, err
	}
	metadata := f.Metadata
	if metadata == nil {
		metadata = jsonvalue.Object{}
	}
	sessions := make([]any, 0, len(f.Sessions))
	for _, session := range f.Sessions {
		if session.Row == nil {
			sessions = append(sessions, []any{session.ID, nil})
		} else {
			sessions = append(sessions, []any{session.ID, session.Row})
		}
	}
	detailChanged := make([]any, 0, len(f.DetailChanged))
	for _, id := range f.DetailChanged {
		detailChanged = append(detailChanged, id)
	}
	interned := jsonvalue.Object{}
	if len(f.Interned) > 0 {
		interned = jsonvalue.ObjectOf(f.Interned)
	}
	frame := jsonvalue.Object{}
	frame.Set("kind", "delta")
	frame.Set("from", from)
	frame.Set("cursor", cursor)
	frame.Set("metadata", metadata)
	frame.Set("sessions", sessions)
	frame.Set("detail_changed", detailChanged)
	frame.Set("interned", interned)
	if len(f.ConversationVersions) > 0 {
		versions, err := conversationVersionsValue(f.ConversationVersions)
		if err != nil {
			return nil, err
		}
		frame.Set("conversation_versions", versions)
	}
	if f.DecisionCardsChanged {
		frame.Set("decision_cards_changed", true)
	}
	if f.SuspendedSessionsChanged {
		frame.Set("suspended_sessions_changed", true)
	}
	if len(f.ChildrenChangedParents) > 0 {
		parents := make([]any, 0, len(f.ChildrenChangedParents))
		for _, id := range f.ChildrenChangedParents {
			parents = append(parents, id)
		}
		frame.Set("children_changed_parents", parents)
	}
	return frame.MarshalJSON()
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameResetRequired) MarshalJSON() ([]byte, error) {
	return []byte(`{"kind":"reset_required"}`), nil
}

// MarshalJSON writes a frame with its `kind` tag.
func (viewerFrameDecisionCardsReset) MarshalJSON() ([]byte, error) {
	return []byte(`{"kind":"decision_cards_reset"}`), nil
}

// MarshalJSON writes a frame with its `kind` tag.
func (viewerFrameDecisionCardsBatch) MarshalJSON() ([]byte, error) {
	return []byte(`{"kind":"decision_cards_batch"}`), nil
}

// MarshalJSON writes a frame with its `kind` tag.
//
// The browser draws the card's text as it is, so the frame carries the card as
// a terminal draws it (DecisionCard.Drawn); the feed compares and stores the
// card as received. The review root stays as received, and the frame adds
// review_root_name, its base name drawn as the terminal's header draws it
// (core.VisiblePath escapes what DecisionCard.Drawn would delete).
func (f viewerFrameDecisionCard) MarshalJSON() ([]byte, error) {
	drawn := f.Card.Drawn()
	card, err := serdeObject(&drawn, "decision card")
	if err != nil {
		return nil, err
	}
	if root := f.Card.ReviewRoot; root != "" {
		name, ok := core.ProjectFileName(root)
		if !ok {
			name = root
		}
		card.Set("review_root_name", core.VisiblePath(name))
	}
	return json.Marshal(struct {
		Kind string           `json:"kind"`
		Card jsonvalue.Object `json:"card"`
	}{"decision_card", card})
}

// MarshalJSON writes a frame with its `kind` tag.
func (viewerFrameDecisionCardsSynced) MarshalJSON() ([]byte, error) {
	return []byte(`{"kind":"decision_cards_synced"}`), nil
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameDecisionCardRemoved) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind       string `json:"kind"`
		DecisionID string `json:"decision_id"`
	}{"decision_card_removed", f.DecisionID})
}

// viewerFeed is one client's feed: the capture it last saw, the interned
// values it already holds, and the transcript versions it was sent.
type viewerFeed struct {
	previous         *viewerFeedCapture
	previousMetadata jsonvalue.Object
	previousSnapshot *ViewerSnapshot
	scope            *browserFeedScope
	knownInterned    map[string]struct{}
	// previousConversationVersions are the transcript cursors already sent to
	// this client. Transcripts publish on their own watch channel, so they can
	// move while the runtime cursor stays put.
	previousConversationVersions map[string]conversationVersion
	// decisionCardsSent is whether this client has been caught up on the open
	// Decision Cards; until it has, changes to them mean nothing to it.
	decisionCardsSent bool
	// language words what the daemon says in this feed: the notices.
	language l10n.Localizer
}

type viewerFeedCapture struct {
	cursor   wiretypes.RuntimeCursor
	snapshot *ViewerSnapshot
}

// encode is write collected: every frame the client needs for one read.
func (f *viewerFeed) encode(views BrowserViews, reconnect *wiretypes.RuntimeCursor, conversationVersions map[string]conversationVersion) ([]encodedFrame, error) {
	var frames []encodedFrame
	err := f.write(views, reconnect, false, conversationVersions, func(frame encodedFrame) bool {
		frames = append(frames, frame)
		return true
	})
	return frames, err
}

// write turns one read into the frames the client needs, handing each to
// emit as soon as it is encoded. The open cards have no size bound, so none
// is encoded before the one ahead of it has been taken; emit returning false
// ends the write at once, without encoding what remains.
//
// reconnectCardsSynced is whether a client resuming at reconnect has already
// taken every open card through that cursor: then a retained base is all the
// cards need, and only what changed since is sent.
func (f *viewerFeed) write(views BrowserViews, reconnect *wiretypes.RuntimeCursor, reconnectCardsSynced bool, conversationVersions map[string]conversationVersion, emit func(encodedFrame) bool) error {
	cursor, current := views.Cursor, views.Current
	var resumed *viewerFeedCapture
	if reconnect != nil && views.Base != nil {
		resumed = &viewerFeedCapture{cursor: *reconnect, snapshot: views.Base}
	}
	previous := f.previous
	f.previous = &viewerFeedCapture{cursor: cursor, snapshot: current}
	if previous == nil {
		previous = resumed
		if resumed != nil && reconnectCardsSynced && resumed.cursor.Incarnation == cursor.Incarnation {
			f.decisionCardsSent = true
		}
	}
	if previous != nil && previous.cursor.Incarnation == cursor.Incarnation {
		from, base := previous.cursor, previous.snapshot
		if f.scope == nil {
			scope := browserFeedScopeOf(base)
			f.scope = &scope
		}
		if f.knownInterned == nil {
			keys, err := internedKeysFromSnapshot(base, *f.scope)
			if err != nil {
				return err
			}
			f.knownInterned = keys
		}
		var candidates map[string]bool
		if from.Sequence != cursor.Sequence {
			candidates = f.scope.advance(base, current)
		}
		conversationVersions = filterConversationVersions(conversationVersions, *f.scope)
		changedVersions := f.takeChangedVersions(conversationVersions)
		if from.Sequence == cursor.Sequence {
			if !f.decisionCardsSent {
				// A client that took its snapshot from the snapshot endpoint
				// has no cards yet, even with nothing else to send.
				if more, err := f.writeDecisionCardCatchUp(cursor, current, emit); err != nil || !more {
					return err
				}
			}
			if len(changedVersions) == 0 {
				return nil
			}
			// Only a transcript moved: wake the client without a runtime row.
			transcript, err := f.encodeFrame(cursor, viewerFrameDelta{
				From:                 from,
				Cursor:               cursor,
				Metadata:             jsonvalue.Object{},
				ConversationVersions: changedVersions,
			})
			if err != nil {
				return err
			}
			emitAll(transcript, emit)
			return nil
		}
		cardsChanged := f.decisionCardsSent && !base.DecisionCards.Equal(current.DecisionCards, DecisionCardWireEqual)
		frames, reset, err := f.delta(base, current, from, cursor, changedVersions, conversationVersions, cardsChanged, candidates)
		if err != nil {
			return err
		}
		if reset {
			// The client starts over, so it is not caught up until the
			// whole deck has been sent.
			f.decisionCardsSent = false
		}
		if !emitAll(frames, emit) {
			return nil
		}
		if !f.decisionCardsSent {
			_, err = f.writeDecisionCardCatchUp(cursor, current, emit)
		} else {
			_, err = f.writeDecisionCardDelta(cursor, base, current, emit)
		}
		return err
	}

	f.previousMetadata = nil
	f.previousSnapshot = nil
	scope := browserFeedScopeOf(current)
	f.scope = &scope
	conversationVersions = filterConversationVersions(conversationVersions, scope)
	body, err := wireSnapshotWithScope(current, scope, &cursor, core.EpochMillis(), f.language)
	if err != nil {
		return err
	}
	known, err := internedKeysOf(body)
	if err != nil {
		return err
	}
	f.knownInterned = known
	f.previousConversationVersions = maps.Clone(conversationVersions)
	frame, err := f.snapshotFrame(cursor, body, conversationVersions)
	if err != nil {
		return err
	}
	if !emit(frame) {
		return nil
	}
	_, err = f.writeDecisionCardCatchUp(cursor, current, emit)
	return err
}

func filterConversationVersions(versions map[string]conversationVersion, scope browserFeedScope) map[string]conversationVersion {
	filtered := make(map[string]conversationVersion)
	for id, version := range versions {
		if scope.includes(id) {
			filtered[id] = version
		}
	}
	return filtered
}

// emitAll hands frames to emit in order; false once emit has refused one.
func emitAll(frames []encodedFrame, emit func(encodedFrame) bool) bool {
	for _, frame := range frames {
		if !emit(frame) {
			return false
		}
	}
	return true
}

// emitViewerFrame encodes one frame and hands it to emit; false once emit has
// refused it.
func emitViewerFrame(cursor wiretypes.RuntimeCursor, frame viewerFrame, emit func(encodedFrame) bool) (bool, error) {
	data, err := frame.MarshalJSON()
	if err != nil {
		return false, err
	}
	return emit(encodedFrame{id: cursorText(cursor), data: string(data)}), nil
}

// writeDecisionCardCatchUp sends every open card, newest first, between a
// reset and a synced marker. The client counts as caught up only once the
// synced marker has been taken; false means emit stopped before that.
func (f *viewerFeed) writeDecisionCardCatchUp(cursor wiretypes.RuntimeCursor, current *ViewerSnapshot, emit func(encodedFrame) bool) (bool, error) {
	if more, err := emitViewerFrame(cursor, viewerFrameDecisionCardsReset{}, emit); err != nil || !more {
		return false, err
	}
	for _, card := range core.SortedDecisionCards(current.DecisionCards) {
		if more, err := emitViewerFrame(cursor, viewerFrameDecisionCard{Card: card}, emit); err != nil || !more {
			return false, err
		}
	}
	if more, err := emitViewerFrame(cursor, viewerFrameDecisionCardsSynced{}, emit); err != nil || !more {
		return false, err
	}
	f.decisionCardsSent = true
	return true, nil
}

// writeDecisionCardDelta sends the cards that changed or closed between two
// publications, as one batch from a batch marker to a synced marker, so a
// client catching up on many publishes once: changed cards newest first, then
// closed ones by ID. Nothing is sent when no card changed.
func (f *viewerFeed) writeDecisionCardDelta(cursor wiretypes.RuntimeCursor, previous, current *ViewerSnapshot, emit func(encodedFrame) bool) (bool, error) {
	var changed []*core.DecisionCard
	var removed []string
	for id, card := range previous.DecisionCards.Changes(current.DecisionCards, DecisionCardWireEqual) {
		if card == nil {
			removed = append(removed, id)
		} else {
			changed = append(changed, card)
		}
	}
	if len(changed) == 0 && len(removed) == 0 {
		return true, nil
	}
	slices.SortFunc(changed, func(a, b *core.DecisionCard) int { return core.CompareDecisionCards(*a, *b) })
	slices.Sort(removed)
	if more, err := emitViewerFrame(cursor, viewerFrameDecisionCardsBatch{}, emit); err != nil || !more {
		return false, err
	}
	for _, card := range changed {
		if more, err := emitViewerFrame(cursor, viewerFrameDecisionCard{Card: *card}, emit); err != nil || !more {
			return false, err
		}
	}
	for _, id := range removed {
		if more, err := emitViewerFrame(cursor, viewerFrameDecisionCardRemoved{DecisionID: id}, emit); err != nil || !more {
			return false, err
		}
	}
	return emitViewerFrame(cursor, viewerFrameDecisionCardsSynced{}, emit)
}

// DecisionCardWireEqual is whether two cards serialize alike: the same to
// every client.
func DecisionCardWireEqual(a, b *core.DecisionCard) bool {
	left, leftErr := core.SerdeJSON(a)
	right, rightErr := core.SerdeJSON(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// internedKeysOf is the keys of a snapshot body's interned table.
func internedKeysOf(body jsonvalue.Object) (map[string]struct{}, error) {
	interned, ok := body.Get("interned")
	if !ok {
		return nil, errors.New("snapshot interned table must be an object")
	}
	table, ok := interned.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("snapshot interned table must be an object")
	}
	keys := map[string]struct{}{}
	for _, key := range table.Keys() {
		keys[key] = struct{}{}
	}
	return keys, nil
}

// takeChangedVersions returns the entries whose version (sequence or
// presentation key) is new or differs from the last frame. It records current
// as sent.
func (f *viewerFeed) takeChangedVersions(current map[string]conversationVersion) map[string]conversationVersion {
	changed := map[string]conversationVersion{}
	for id, version := range current {
		if previous, ok := f.previousConversationVersions[id]; !ok || previous != version {
			changed[id] = version
		}
	}
	f.previousConversationVersions = maps.Clone(current)
	return changed
}

func (f *viewerFeed) encodeFrame(cursor wiretypes.RuntimeCursor, frame viewerFrame) ([]encodedFrame, error) {
	data, err := frame.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return []encodedFrame{{id: cursorText(cursor), data: string(data)}}, nil
}

func (f *viewerFeed) delta(
	previous, current *ViewerSnapshot,
	from, cursor wiretypes.RuntimeCursor,
	changedVersions, allVersions map[string]conversationVersion,
	cardsChanged bool,
	candidates map[string]bool,
) ([]encodedFrame, bool, error) {
	now := core.EpochMillis()
	before := f.previousMetadata
	base := f.previousSnapshot
	if before == nil {
		var err error
		base = previous
		before, err = wireMetadata(previous, now, f.language)
		if err != nil {
			return nil, false, err
		}
	}
	metadata, after, err := wireMetadataDelta(base, before, current, now, f.language)
	if err != nil {
		return nil, false, err
	}
	f.previousSnapshot = current
	f.previousMetadata = after
	var sessions []viewerDeltaSession
	var detailChanged []string
	interned := map[string]any{}

	ids := slices.Sorted(maps.Keys(candidates))
	suspendedChanged := false
	childrenChangedParents := map[string]struct{}{}
	for _, id := range ids {
		wasIn, nowIn := candidates[id], f.scope.includes(id)
		prevRow, currRow := previous.Sessions.getShared(id), current.Sessions.getShared(id)
		if viewerStoppedRoot(prevRow) || viewerStoppedRoot(currRow) {
			suspendedChanged = true
		}
		if !wasIn || !nowIn {
			for _, row := range []*ViewerSession{prevRow, currRow} {
				if row != nil && row.SubagentParentID != nil {
					childrenChangedParents[*row.SubagentParentID] = struct{}{}
				}
			}
		}
		if !wasIn && !nowIn {
			if prevRow != currRow {
				detailChanged = append(detailChanged, id)
			}
			continue
		}
		if !nowIn {
			sessions = append(sessions, viewerDeltaSession{ID: id})
			continue
		}
		nextRow := currRow
		if nextRow == nil {
			continue
		}
		projected, err := WireRowOf(nextRow, f.language)
		if err != nil {
			return nil, false, err
		}
		unchanged := false
		if wasIn {
			if previousRow := previous.Sessions.getShared(id); previousRow != nil {
				before, err := WireRowOf(previousRow, f.language)
				if err != nil {
					return nil, false, err
				}
				unchanged = before.Row.Equal(projected.Row)
			}
		}
		if unchanged {
			if detail, ok := projected.Row.Get("detail"); ok && detail == false {
				detailChanged = append(detailChanged, id)
			}
			continue
		}
		for key, value := range projected.Interned {
			if _, known := f.knownInterned[key]; !known {
				if f.knownInterned == nil {
					f.knownInterned = map[string]struct{}{}
				}
				f.knownInterned[key] = struct{}{}
				interned[key] = value
			}
		}
		sessions = append(sessions, viewerDeltaSession{ID: id, Row: projected.Row})
	}

	// The cursor and three clock/revision fields advance on every real
	// publication, including those with no wire-visible row changes.
	delta := viewerFrameDelta{
		From:                     from,
		Cursor:                   cursor,
		Metadata:                 metadata,
		Sessions:                 sessions,
		DetailChanged:            detailChanged,
		Interned:                 interned,
		ConversationVersions:     changedVersions,
		DecisionCardsChanged:     cardsChanged,
		SuspendedSessionsChanged: suspendedChanged,
		ChildrenChangedParents:   slices.Sorted(maps.Keys(childrenChangedParents)),
	}
	data, err := delta.MarshalJSON()
	if err != nil {
		return nil, false, err
	}
	if len(data) <= maxDeltaBytes {
		return []encodedFrame{{id: cursorText(cursor), data: string(data)}}, false, nil
	}

	f.previousMetadata = nil
	f.previousSnapshot = nil
	body, err := wireSnapshotWithScope(current, *f.scope, &cursor, now, f.language)
	if err != nil {
		return nil, false, err
	}
	known, err := internedKeysOf(body)
	if err != nil {
		return nil, false, err
	}
	f.knownInterned = known
	reset, err := viewerFrameResetRequired{}.MarshalJSON()
	if err != nil {
		return nil, false, err
	}
	// The caller emits reset_required then this replacement snapshot. It uses
	// the same event id so EventSource resumes from this boundary.
	resetFrame := encodedFrame{id: cursorText(cursor), data: string(reset)}
	snapshotFrame, err := f.snapshotFrame(cursor, body, allVersions)
	if err != nil {
		return nil, false, err
	}
	return []encodedFrame{resetFrame, snapshotFrame}, true, nil
}

func (f *viewerFeed) snapshotFrame(cursor wiretypes.RuntimeCursor, body jsonvalue.Object, conversationVersions map[string]conversationVersion) (encodedFrame, error) {
	data, err := viewerFrameSnapshot{Cursor: cursor, Snapshot: body, ConversationVersions: conversationVersions}.MarshalJSON()
	if err != nil {
		return encodedFrame{}, err
	}
	return encodedFrame{id: cursorText(cursor), data: string(data)}, nil
}

func cursorText(cursor wiretypes.RuntimeCursor) string {
	return fmt.Sprintf("%s:%d", cursor.Incarnation, cursor.Sequence)
}

func parseCursor(text string) *wiretypes.RuntimeCursor {
	split := strings.LastIndex(text, ":")
	if split < 0 {
		return nil
	}
	incarnation, sequence := text[:split], text[split+1:]
	if incarnation == "" {
		return nil
	}
	parsed, ok := parseRustU64(sequence)
	if !ok {
		return nil
	}
	return &wiretypes.RuntimeCursor{Incarnation: incarnation, Sequence: parsed}
}

func compareMetadata(before, after jsonvalue.Object) jsonvalue.Object {
	changed := jsonvalue.Object{}
	for _, key := range metadataFields {
		if slices.Contains(alwaysMetadata[:], key) {
			if value, ok := after.Get(key); ok {
				changed.Set(key, jsonvalueClone(value))
			}
			continue
		}
		beforeValue, hadBefore := before.Get(key)
		afterValue, hasAfter := after.Get(key)
		if hadBefore == hasAfter && (!hasAfter || jsonvalue.Equal(beforeValue, afterValue)) {
			continue
		}
		if hasAfter {
			changed.Set(key, jsonvalueClone(afterValue))
		} else if hadBefore {
			var empty any
			switch key {
			case "server_version":
				empty = ""
			case "workspaces", "capacity", "launch_failures", "notices":
				empty = []any{}
			case "no_container_engine":
				empty = false
			}
			changed.Set(key, empty)
		}
	}
	return changed
}
