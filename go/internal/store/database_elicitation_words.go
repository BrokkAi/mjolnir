package store

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func migrateElicitationWords(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "materialized_sessions", "pending_elicitation_words")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE materialized_sessions ADD COLUMN pending_elicitation_words TEXT"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, elicitationWordsRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// pendingElicitationColumns is the pending questions as
// pending_elicitations_json and pending_elicitation_words store them: the
// questions, and the words of those that have them by question ID, nil when
// none has. The two are written in one statement.
func pendingElicitationColumns(requests []core.ElicitationRequest) (questions string, words any, err error) {
	encoded, err := databaseMarshalJSON(nonNilSlice(requests))
	if err != nil {
		return "", nil, err
	}
	byID := map[string]*core.ElicitationWords{}
	for i := range requests {
		if requests[i].Words != nil {
			byID[requests[i].ID] = requests[i].Words
		}
	}
	if len(byID) == 0 {
		return string(encoded), nil, nil
	}
	encodedWords, err := databaseMarshalJSON(byID)
	if err != nil {
		return "", nil, err
	}
	return string(encoded), string(encodedWords), nil
}

// parsePendingElicitations reads those two columns. Words that cannot be read
// leave their questions in English, which every question keeps.
func parsePendingElicitations(sessionID, questions string, words *string) ([]core.ElicitationRequest, error) {
	var requests []core.ElicitationRequest
	if err := json.Unmarshal([]byte(questions), &requests); err != nil {
		return nil, fmt.Errorf("parse pending elicitations for session %s: %w", sessionID, err)
	}
	if words == nil {
		return requests, nil
	}
	var byID map[string]*core.ElicitationWords
	if err := json.Unmarshal([]byte(*words), &byID); err != nil {
		slog.Warn("could not read the words of the pending questions; they show in English", "session_id", sessionID, "error", err)
		return requests, nil
	}
	for i := range requests {
		requests[i].Words = byID[requests[i].ID]
	}
	return requests, nil
}
