// Port of mj-sessionwiki/src/sessionwiki/indexed_messages.rs.
//
// The one owner of a session's message index and character offsets.
//
// `read_session` pages and every search hit that cites `(session, i,
// offset)` must agree character for character, so both take their
// messages, redaction and slicing from here.

package sessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/store"

// indexedMessage is one message as `read_session` shows it: i is its
// 0-based position in the session's messages ordered by row id, and text is
// already redacted.
type indexedMessage struct {
	id   int64
	i    int
	role string
	text string
}

// messageExcerpt is a slice of one message's redacted text, in Unicode
// scalar values (Rust: Excerpt; the transcript grep module's excerpt takes
// the plain name).
type messageExcerpt struct {
	text string
	// offset is where text starts in the redacted message.
	offset int
	// nextOffset is where the next excerpt starts, or nil when text reaches
	// the end.
	nextOffset *int
	// textChars is the length of the whole redacted message.
	textChars int
}

// indexedMessagesLoad is Rust's `load`: a session's messages with the roles
// and redaction `read_session` serves. Roles other than user and assistant
// read as `tool`, as in `sessionwiki::index::session_from_index`.
func indexedMessagesLoad(conn store.Queryer, sessionID string) ([]indexedMessage, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs load")
}

// indexedMessagesExcerpt is Rust's `excerpt`: at most take characters of
// text from character skip. A skip past the end yields an empty excerpt that
// still reports the requested offset.
func indexedMessagesExcerpt(text string, skip, take int) messageExcerpt {
	panic("unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs excerpt")
}

// indexedMessagesMessage is the single place that maps a stored role and raw
// text to what `read_session` serves.
func indexedMessagesMessage(id int64, i int, role, raw string) indexedMessage {
	panic("unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs message")
}

// indexedMessagesLoadIDs is the row ids of a session's messages in i order,
// without reading any text. ids[i] is the id of message i, and the ids
// ascend, so a binary search turns an id back into i.
func indexedMessagesLoadIDs(conn store.Queryer, sessionID string) ([]int64, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs load_ids")
}

// messageIDWithIndex is one (row id, i) pair for indexedMessagesLoadByIDs.
type messageIDWithIndex struct {
	id int64
	i  int
}

// indexedMessagesLoadByIDs is only the requested messages, keyed by i, with
// the same roles and redaction as indexedMessagesLoad. An id that no longer
// exists is absent.
func indexedMessagesLoadByIDs(conn store.Queryer, idsWithIndices []messageIDWithIndex) (map[int]indexedMessage, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs load_by_ids")
}
