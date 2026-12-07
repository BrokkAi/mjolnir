// Port of mj-server/src/server/viewer_feed.rs.
//
// Encode browser views from the daemon's retained runtime captures.

package server

import (
	"encoding/json"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const maxDeltaBytes = 16 * 1024 * 1024

// alwaysMetadata names the metadata members every delta carries.
var alwaysMetadata = [3]string{"revision", "server_time_ms", "generated_at"}

// BrowserViews is what the daemon hands the browser feed for one read.
type BrowserViews struct {
	Cursor  client.RuntimeCursor
	Current *ViewerSnapshot
	// Base is present only when the requested cursor belongs to a retained
	// capture.
	Base *ViewerSnapshot
}

// ReadBrowserViews reads the views at or after a cursor.
type ReadBrowserViews func(cursor *client.RuntimeCursor) (BrowserViews, error)

// BrowserSource is where the browser feed reads: a revision that moves when
// anything is published, and a reader of the retained captures.
type BrowserSource struct {
	Revisions *sessionruntime.WatchReceiver[uint64]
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
type viewerFrame interface {
	isViewerFrame()
}

// viewerFrameSnapshot is the whole projection (`"kind":"snapshot"`).
type viewerFrameSnapshot struct {
	Cursor               client.RuntimeCursor           `json:"cursor"`
	Snapshot             json.RawMessage                `json:"snapshot"`
	ConversationVersions map[string]conversationVersion `json:"conversation_versions,omitempty" serde:"default"`
}

// viewerFrameDelta is what changed since a retained capture (`"kind":"delta"`).
type viewerFrameDelta struct {
	From                 client.RuntimeCursor           `json:"from"`
	Cursor               client.RuntimeCursor           `json:"cursor"`
	Metadata             jsonvalue.Object               `json:"metadata"`
	Sessions             []viewerDeltaSession           `json:"sessions"`
	DetailChanged        []string                       `json:"detail_changed"`
	Interned             map[string]json.RawMessage     `json:"interned"`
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
	Row json.RawMessage
}

// MarshalJSON writes `[id, row]`.
func (s viewerDeltaSession) MarshalJSON() ([]byte, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFrame::serialize (session pair)")
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameSnapshot) MarshalJSON() ([]byte, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFrame::serialize")
}

// MarshalJSON writes a frame with its `kind` tag.
func (f viewerFrameDelta) MarshalJSON() ([]byte, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFrame::serialize")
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
	cursor   client.RuntimeCursor
	snapshot *ViewerSnapshot
}

// encode turns one read into the frames the client needs.
func (f *viewerFeed) encode(views BrowserViews, reconnect *client.RuntimeCursor, conversationVersions map[string]conversationVersion) ([]encodedFrame, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFeed::encode")
}

// takeChangedVersions returns the entries whose version (sequence or
// presentation key) is new or differs from the last frame. It records current
// as sent.
func (f *viewerFeed) takeChangedVersions(current map[string]conversationVersion) map[string]conversationVersion {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFeed::take_changed_versions")
}

func (f *viewerFeed) encodeFrame(cursor client.RuntimeCursor, frame viewerFrame) ([]encodedFrame, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFeed::encode_frame")
}

func (f *viewerFeed) delta(
	previous, current *ViewerSnapshot,
	from, cursor client.RuntimeCursor,
	changedVersions, allVersions map[string]conversationVersion,
) ([]encodedFrame, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFeed::delta")
}

func (f *viewerFeed) snapshotFrame(cursor client.RuntimeCursor, body json.RawMessage, conversationVersions map[string]conversationVersion) (encodedFrame, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs ViewerFeed::snapshot_frame")
}

func cursorText(cursor client.RuntimeCursor) string {
	panic("unported: mj-server/src/server/viewer_feed.rs cursor_text")
}

func parseCursor(text string) *client.RuntimeCursor {
	panic("unported: mj-server/src/server/viewer_feed.rs parse_cursor")
}

func changedMetadata(previous, current *ViewerSnapshot, serverTimeMs int64) (jsonvalue.Object, error) {
	panic("unported: mj-server/src/server/viewer_feed.rs changed_metadata")
}
