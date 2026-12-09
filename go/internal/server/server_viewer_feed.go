// Port of mj-server/src/server/viewer_feed.rs.
//
// Encode browser views from the daemon's retained runtime captures.

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	Revisions *async.WatchReceiver[uint64]
	Views     ReadBrowserViews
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
}

// viewerFrameResetRequired tells the client to start again from a snapshot
// (`"kind":"reset_required"`).
type viewerFrameResetRequired struct{}

func (viewerFrameSnapshot) isViewerFrame()      {}
func (viewerFrameDelta) isViewerFrame()         {}
func (viewerFrameResetRequired) isViewerFrame() {}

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
	return frame.MarshalJSON()
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameResetRequired) MarshalJSON() ([]byte, error) {
	return []byte(`{"kind":"reset_required"}`), nil
}

// viewerFeed is one client's feed: the capture it last saw, the interned
// values it already holds, and the transcript versions it was sent.
type viewerFeed struct {
	previous      *viewerFeedCapture
	knownInterned map[string]struct{}
	// previousConversationVersions are the transcript cursors already sent to
	// this client. Transcripts publish on their own watch channel, so they can
	// move while the runtime cursor stays put.
	previousConversationVersions map[string]conversationVersion
}

type viewerFeedCapture struct {
	cursor   wiretypes.RuntimeCursor
	snapshot *ViewerSnapshot
}

// encode turns one read into the frames the client needs.
func (f *viewerFeed) encode(views BrowserViews, reconnect *wiretypes.RuntimeCursor, conversationVersions map[string]conversationVersion) ([]encodedFrame, error) {
	cursor, current := views.Cursor, views.Current
	var resumed *viewerFeedCapture
	if reconnect != nil && views.Base != nil {
		resumed = &viewerFeedCapture{cursor: *reconnect, snapshot: views.Base}
	}
	previous := f.previous
	f.previous = &viewerFeedCapture{cursor: cursor, snapshot: current}
	if previous == nil {
		previous = resumed
	}
	if previous != nil && previous.cursor.Incarnation == cursor.Incarnation {
		from, base := previous.cursor, previous.snapshot
		if len(f.knownInterned) == 0 {
			keys, err := internedKeysFromSessions(&base.Sessions)
			if err != nil {
				return nil, err
			}
			f.knownInterned = keys
		}
		changedVersions := f.takeChangedVersions(conversationVersions)
		if from.Sequence == cursor.Sequence {
			if len(changedVersions) == 0 {
				return nil, nil
			}
			// Only a transcript moved: wake the client without a runtime row.
			return f.encodeFrame(cursor, viewerFrameDelta{
				From:                 from,
				Cursor:               cursor,
				Metadata:             jsonvalue.Object{},
				ConversationVersions: changedVersions,
			})
		}
		return f.delta(base, current, from, cursor, changedVersions, conversationVersions)
	}

	body, err := wireSnapshot(current, &cursor, core.EpochMillis())
	if err != nil {
		return nil, err
	}
	known, err := internedKeysOf(body)
	if err != nil {
		return nil, err
	}
	f.knownInterned = known
	f.previousConversationVersions = maps.Clone(conversationVersions)
	frame, err := f.snapshotFrame(cursor, body, conversationVersions)
	if err != nil {
		return nil, err
	}
	return []encodedFrame{frame}, nil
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
) ([]encodedFrame, error) {
	now := core.EpochMillis()
	metadata, err := changedMetadata(previous, current, now)
	if err != nil {
		return nil, err
	}
	var sessions []viewerDeltaSession
	var detailChanged []string
	interned := map[string]any{}

	for id, next := range previous.Sessions.Rows.Changes(current.Sessions.Rows, (*ViewerSession).Equal) {
		previousRow := previous.Sessions.getShared(id)
		var nextRow *ViewerSession
		if next != nil {
			nextRow = current.Sessions.getShared(id)
		}
		if nextRow == nil {
			sessions = append(sessions, viewerDeltaSession{ID: id})
			continue
		}
		projected, err := WireRowOf(nextRow)
		if err != nil {
			return nil, err
		}
		unchanged := false
		if previousRow != nil {
			before, err := WireRowOf(previousRow)
			if err != nil {
				return nil, err
			}
			unchanged = before.Row.Equal(projected.Row)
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
		From:                 from,
		Cursor:               cursor,
		Metadata:             metadata,
		Sessions:             sessions,
		DetailChanged:        detailChanged,
		Interned:             interned,
		ConversationVersions: changedVersions,
	}
	data, err := delta.MarshalJSON()
	if err != nil {
		return nil, err
	}
	if len(data) <= maxDeltaBytes {
		return []encodedFrame{{id: cursorText(cursor), data: string(data)}}, nil
	}

	body, err := wireSnapshot(current, &cursor, now)
	if err != nil {
		return nil, err
	}
	known, err := internedKeysOf(body)
	if err != nil {
		return nil, err
	}
	f.knownInterned = known
	reset, err := viewerFrameResetRequired{}.MarshalJSON()
	if err != nil {
		return nil, err
	}
	// The caller emits reset_required then this replacement snapshot. It uses
	// the same event id so EventSource resumes from this boundary.
	resetFrame := encodedFrame{id: cursorText(cursor), data: string(reset)}
	snapshotFrame, err := f.snapshotFrame(cursor, body, allVersions)
	if err != nil {
		return nil, err
	}
	return []encodedFrame{resetFrame, snapshotFrame}, nil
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

func changedMetadata(previous, current *ViewerSnapshot, serverTimeMs int64) (jsonvalue.Object, error) {
	before, err := wireMetadata(previous, serverTimeMs)
	if err != nil {
		return nil, err
	}
	after, err := wireMetadata(current, serverTimeMs)
	if err != nil {
		return nil, err
	}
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
			}
			changed.Set(key, empty)
		}
	}
	return changed, nil
}
