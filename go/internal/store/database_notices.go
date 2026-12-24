// Port of mj-store/src/database/notices.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SessionNotice is a public failure sentence waiting to be recorded in a
// session's conversation. The command ID is the notice's relay identity and
// stays the same across delivery attempts, so the relay accepts a retry once
// and never records the sentence twice.
type SessionNotice struct {
	CommandID string
	SessionID string
	// Text is the sentence in English: what a row written without words
	// holds, and what an older daemon reads from every row.
	Text string
	// Words is Text in pieces, for each reader to word in its own language;
	// nil for a row written without them (before revision 194, or by
	// EnqueueSessionNotice).
	Words *l10n.Message
}

// EnqueueSessionNotice queues a sentence that is recorded in English only.
func EnqueueSessionNotice(sessionID, text string) (SessionNotice, error) {
	return submitDatabaseWrite("enqueue session notice", func(connection *Connection) (SessionNotice, error) {
		return enqueueSessionNoticeWith(connection, sessionID, text)
	})
}

// EnqueueSessionNoticeOf queues words. The row keeps their English sentence in
// text, so a daemon that does not know the words column delivers it as it
// delivers any other row.
func EnqueueSessionNoticeOf(sessionID string, words l10n.Message) (SessionNotice, error) {
	return submitDatabaseWrite("enqueue session notice", func(connection *Connection) (SessionNotice, error) {
		return insertSessionNotice(connection, sessionID, words.English(), &words)
	})
}

func enqueueSessionNoticeWith(connection Queryer, sessionID, text string) (SessionNotice, error) {
	return insertSessionNotice(connection, sessionID, text, nil)
}

func insertSessionNotice(connection Queryer, sessionID, text string, words *l10n.Message) (SessionNotice, error) {
	commandID, err := core.NewCommandID("action-notice")
	if err != nil {
		return SessionNotice{}, err
	}
	return insertSessionNoticeAs(connection, commandID, sessionID, text, words)
}

// insertSessionNoticeAs queues a notice under a command ID its caller derived
// from the operation it reports. Queueing the same one again changes nothing.
func insertSessionNoticeAs(connection Queryer, commandID, sessionID, text string, words *l10n.Message) (SessionNotice, error) {
	var stored any
	if words != nil {
		encoded, err := json.Marshal(words)
		if err != nil {
			return SessionNotice{}, fmt.Errorf("encode session notice words: %w", err)
		}
		stored = string(encoded)
	}
	if _, err := connection.Exec(`INSERT INTO session_notices(command_id, session_id, text, created_at_ms, words)
         VALUES (?1, ?2, ?3, ?4, ?5) ON CONFLICT(command_id) DO NOTHING`,
		commandID, sessionID, text, uint64(max(core.EpochMillis(), 0)), stored); err != nil {
		return SessionNotice{}, err
	}
	return SessionNotice{CommandID: commandID, SessionID: sessionID, Text: text, Words: words}, nil
}

// Command records the notice in the conversation. A row written with words is
// recorded with them, so each reader words it in their own language; any other
// row is its English.
func (n SessionNotice) Command() core.RelayCommandRecordNotice {
	if n.Words != nil {
		return core.RecordNoticeOf(*n.Words)
	}
	return core.RelayCommandRecordNotice{Text: n.Text}
}

func LoadSessionNotices(sessionID string) ([]SessionNotice, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return loadSessionNoticesFrom(connection, sessionID)
}

func LoadAllSessionNotices() ([]SessionNotice, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return loadAllSessionNoticesFrom(connection)
}

func scanSessionNotices(rows *sql.Rows) (SessionNotice, error) {
	var notice SessionNotice
	var words sql.NullString
	if err := rows.Scan(&notice.CommandID, &notice.SessionID, &notice.Text, &words); err != nil {
		return notice, err
	}
	notice.Words = decodeSessionNoticeWords(words)
	return notice, nil
}

// Invalid or missing words leave the row's English text in use.
func decodeSessionNoticeWords(words sql.NullString) *l10n.Message {
	if words.Valid {
		var decoded l10n.Message
		if err := json.Unmarshal([]byte(words.String), &decoded); err == nil && !decoded.IsZero() {
			return &decoded
		}
	}
	return nil
}

func loadAllSessionNoticesFrom(connection Queryer) ([]SessionNotice, error) {
	return valuesQueryMap(connection, `SELECT command_id, session_id, text, words
         FROM session_notices ORDER BY session_id, created_at_ms, rowid`, nil, scanSessionNotices)
}

func loadSessionNoticesFrom(connection Queryer, sessionID string) ([]SessionNotice, error) {
	return valuesQueryMap(connection, `SELECT command_id, session_id, text, words
         FROM session_notices WHERE session_id = ?1
         ORDER BY created_at_ms, rowid`, []any{sessionID}, scanSessionNotices)
}

func DeleteSessionNotice(commandID string) error {
	_, err := submitDatabaseWrite("delete session notice", func(connection *Connection) (struct{}, error) {
		return struct{}{}, deleteSessionNoticeWith(connection, commandID)
	})
	return err
}

func deleteSessionNoticeWith(connection Queryer, commandID string) error {
	_, err := connection.Exec("DELETE FROM session_notices WHERE command_id = ?1", commandID)
	return err
}
