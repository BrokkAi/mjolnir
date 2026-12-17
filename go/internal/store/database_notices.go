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
		return enqueueSessionNotice(connection, sessionID, text, nil)
	})
}

// EnqueueSessionNoticeOf queues words. The row keeps their English sentence in
// text, so a daemon that does not know the words column delivers it as it
// delivers any other row.
func EnqueueSessionNoticeOf(sessionID string, words l10n.Message) (SessionNotice, error) {
	return submitDatabaseWrite("enqueue session notice", func(connection *Connection) (SessionNotice, error) {
		return enqueueSessionNotice(connection, sessionID, words.English(), &words)
	})
}

// enqueueSessionNotice is insertSessionNotice in a transaction: a row that a
// query inserts is not checked like a write otherwise.
func enqueueSessionNotice(connection *Connection, sessionID, text string, words *l10n.Message) (SessionNotice, error) {
	transaction, err := connection.Begin()
	if err != nil {
		return SessionNotice{}, err
	}
	defer transaction.Rollback()
	notice, err := insertSessionNotice(transaction, sessionID, text, words)
	if err == nil {
		err = transaction.Commit()
	}
	if err != nil {
		return SessionNotice{}, err
	}
	return notice, nil
}

func insertSessionNotice(connection Queryer, sessionID, text string, words *l10n.Message) (SessionNotice, error) {
	var stored any
	if words != nil {
		encoded, err := json.Marshal(words)
		if err != nil {
			return SessionNotice{}, fmt.Errorf("encode session notice words: %w", err)
		}
		stored = string(encoded)
	}
	var commandID string
	err := connection.QueryRow(`INSERT INTO session_notices(command_id, session_id, text, created_at_ms, words)
         VALUES ('action-notice-' || replace(gen_random_uuid()::text,'-',''), $1, $2, $3, $4)
         RETURNING command_id`, sessionID, text, uint64(max(core.EpochMillis(), 0)), stored).Scan(&commandID)
	if err != nil {
		return SessionNotice{}, err
	}
	return SessionNotice{CommandID: commandID, SessionID: sessionID, Text: text, Words: words}, nil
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
         FROM session_notices ORDER BY session_id, created_at_ms, row_seq`, nil, scanSessionNotices)
}

func loadSessionNoticesFrom(connection Queryer, sessionID string) ([]SessionNotice, error) {
	return valuesQueryMap(connection, `SELECT command_id, session_id, text, words
         FROM session_notices WHERE session_id = $1
         ORDER BY created_at_ms, row_seq`, []any{sessionID}, scanSessionNotices)
}

func DeleteSessionNotice(commandID string) error {
	_, err := submitDatabaseWrite("delete session notice", func(connection *Connection) (struct{}, error) {
		return struct{}{}, deleteSessionNoticeWith(connection, commandID)
	})
	return err
}

func deleteSessionNoticeWith(connection Queryer, commandID string) error {
	_, err := connection.Exec("DELETE FROM session_notices WHERE command_id = $1", commandID)
	return err
}
