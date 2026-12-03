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
