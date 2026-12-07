// Port of mj-sessionwiki/src/sessionwiki/indexed_messages.rs.
//
// The one owner of a session's message index and character offsets.
//
// `read_session` pages and every search hit that cites `(session, i,
// offset)` must agree character for character, so both take their
// messages, redaction and slicing from here.

package sessionwiki

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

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
	statement, err := conn.Prepare("SELECT id, role, text FROM messages WHERE session_id = ?1 ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("prepare the session message query: %w", err)
	}
	defer statement.Close()
	rows, err := statement.Query(sessionID)
	if err != nil {
		return nil, fmt.Errorf("query session messages: %w", err)
	}
	defer rows.Close()
	messages := []indexedMessage{}
	for i := 0; rows.Next(); i++ {
		var id int64
		var role, raw string
		if err := rows.Scan(&id, &role, &raw); err != nil {
			return nil, fmt.Errorf("read a session message: %w", err)
		}
		messages = append(messages, indexedMessagesMessage(id, i, role, raw))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read a session message: %w", err)
	}
	return messages, nil
}

// indexedMessagesExcerpt is Rust's `excerpt`: at most take characters of
// text from character skip. A skip past the end yields an empty excerpt that
// still reports the requested offset.
func indexedMessagesExcerpt(text string, skip, take int) messageExcerpt {
	characters := []rune(text)
	textChars := len(characters)
	from := min(skip, textChars)
	part := characters[from : from+min(take, textChars-from)]
	end := skip + len(part)
	excerpt := messageExcerpt{text: string(part), offset: skip, textChars: textChars}
	if end < textChars {
		excerpt.nextOffset = &end
	}
	return excerpt
}

// indexedMessagesMessage is the single place that maps a stored role and raw
// text to what `read_session` serves.
func indexedMessagesMessage(id int64, i int, role, raw string) indexedMessage {
	servedRole := "tool"
	switch role {
	case "user":
		servedRole = "user"
	case "assistant":
		servedRole = "assistant"
	}
	return indexedMessage{id: id, i: i, role: servedRole, text: brokksessionwiki.Redact(raw)}
}

// indexedMessagesLoadIDs is the row ids of a session's messages in i order,
// without reading any text. ids[i] is the id of message i, and the ids
// ascend, so a binary search turns an id back into i.
func indexedMessagesLoadIDs(conn store.Queryer, sessionID string) ([]int64, error) {
	statement, err := conn.Prepare("SELECT id FROM messages WHERE session_id = ?1 ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("prepare the session message id query: %w", err)
	}
	defer statement.Close()
	rows, err := statement.Query(sessionID)
	if err != nil {
		return nil, fmt.Errorf("query session message ids: %w", err)
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read a session message id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read a session message id: %w", err)
	}
	return ids, nil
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
	statement, err := conn.Prepare("SELECT role, text FROM messages WHERE id = ?1")
	if err != nil {
		return nil, fmt.Errorf("prepare the message body query: %w", err)
	}
	defer statement.Close()
	messages := make(map[int]indexedMessage, len(idsWithIndices))
	for _, wanted := range idsWithIndices {
		var role, raw string
		err := statement.QueryRow(wanted.id).Scan(&role, &raw)
		switch {
		case err == nil:
			messages[wanted.i] = indexedMessagesMessage(wanted.id, wanted.i, role, raw)
		case errors.Is(err, sql.ErrNoRows):
		default:
			return nil, fmt.Errorf("read a session message: %w", err)
		}
	}
	return messages, nil
}
