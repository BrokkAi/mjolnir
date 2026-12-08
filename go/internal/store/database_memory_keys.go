// Port of mj-store/src/database/memory_keys.rs.
//
// Stable legacy project-memory identities retained during host migration.

package store

import (
	"database/sql"
	"errors"
)

// ReadPinnedMemoryKey is the memory key pinned for a session; nil when none
// is.
func ReadPinnedMemoryKey(sessionID string) (*string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return readPinnedMemoryKeyWith(connection, sessionID)
}

// ReadPinnedMemoryKeyWith is the memory key pinned for a session, read
// through connection (Rust read_pinned_memory_key_with); nil when none is.
func ReadPinnedMemoryKeyWith(connection Queryer, sessionID string) (*string, error) {
	return readPinnedMemoryKeyWith(connection, sessionID)
}

func readPinnedMemoryKeyWith(connection Queryer, sessionID string) (*string, error) {
	var key string
	err := connection.QueryRow("SELECT memory_key FROM session_memory_keys WHERE session_id = ?1", sessionID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &key, nil
}

// PinSessionMemoryKeyWith pins a session's legacy project-memory key through
// connection (Rust pin_session_memory_key_with).
func PinSessionMemoryKeyWith(connection Queryer, sessionID, memoryKey string) error {
	return pinSessionMemoryKeyWith(connection, sessionID, memoryKey)
}

func pinSessionMemoryKeyWith(connection Queryer, sessionID, memoryKey string) error {
	_, err := connection.Exec(`INSERT INTO session_memory_keys(session_id, memory_key) VALUES (?1, ?2)
         ON CONFLICT(session_id) DO UPDATE SET memory_key = excluded.memory_key`, sessionID, memoryKey)
	return err
}

// PinSessionMemoryKey pins a session's legacy project-memory key.
func PinSessionMemoryKey(sessionID, memoryKey string) error {
	_, err := submitDatabaseWrite("pin_session_memory_key", func(connection *Connection) (struct{}, error) {
		return struct{}{}, pinSessionMemoryKeyWith(connection, sessionID, memoryKey)
	})
	return err
}
