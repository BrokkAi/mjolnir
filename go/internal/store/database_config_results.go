// Port of mj-store/src/database/config_results.rs.

package store

import (
	"database/sql"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// LoadConfigResult is the exact result of a configuration command, once
// durably projected. done is false while the command has no projected result
// (Rust's outer None); rejection is the recorded error, nil when the command
// was accepted (Rust's inner None). The shape matches
// client.SessionHandleBackend's ConfigResult.
func LoadConfigResult(sessionID, commandID string) (rejection *l10n.Message, done bool, err error) {
	reader, err := openReader(DatabasePath())
	if err != nil {
		return nil, false, err
	}
	defer reader.Close()
	var stored, words sql.NullString
	err = reader.QueryRow(
		"SELECT error,words FROM api_config_results WHERE session_id = ?1 AND command_id = ?2",
		sessionID, commandID,
	).Scan(&stored, &words)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !stored.Valid {
		return nil, true, nil
	}
	if words.Valid {
		if message := wordsSaying(&stored.String, []byte(words.String)); message != nil {
			return message, true, nil
		}
	}
	message := l10n.Msg("%s", stored.String)
	return &message, true, nil
}
