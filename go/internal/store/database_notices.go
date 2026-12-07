// Port of mj-store/src/database/notices.rs.

package store

import (
	"database/sql"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionNotice is a public failure sentence waiting to be recorded in a
// session's conversation. The command ID is the notice's relay identity and
// stays the same across delivery attempts, so the relay accepts a retry once
// and never records the sentence twice.
type SessionNotice struct {
	CommandID string
	SessionID string
	Text      string
}

func EnqueueSessionNotice(sessionID, text string) (SessionNotice, error) {
	return submitDatabaseWrite("enqueue session notice", func(connection *Connection) (SessionNotice, error) {
		return enqueueSessionNoticeWith(connection, sessionID, text)
	})
}

func enqueueSessionNoticeWith(connection Queryer, sessionID, text string) (SessionNotice, error) {
	var commandID string
	err := connection.QueryRow(`INSERT INTO session_notices(command_id, session_id, text, created_at_ms)
         VALUES ('action-notice-' || lower(hex(randomblob(16))), ?1, ?2, ?3)
         RETURNING command_id`, sessionID, text, uint64(max(core.EpochMillis(), 0))).Scan(&commandID)
	if err != nil {
		return SessionNotice{}, err
	}
	return SessionNotice{CommandID: commandID, SessionID: sessionID, Text: text}, nil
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
	err := rows.Scan(&notice.CommandID, &notice.SessionID, &notice.Text)
	return notice, err
}

func loadAllSessionNoticesFrom(connection Queryer) ([]SessionNotice, error) {
	return valuesQueryMap(connection, `SELECT command_id, session_id, text
         FROM session_notices ORDER BY session_id, created_at_ms, rowid`, nil, scanSessionNotices)
}

func loadSessionNoticesFrom(connection Queryer, sessionID string) ([]SessionNotice, error) {
	return valuesQueryMap(connection, `SELECT command_id, session_id, text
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
