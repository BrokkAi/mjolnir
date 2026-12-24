// Port of mj-store/src/database/turn_outcome.rs.

// Semantic database bodies retain the exact internal turn for existing
// clients.

package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// storedTurnOutcome is a turn's stored body: the semantic outcome's fields
// (serde flatten) followed by raw_outcome and, when the turn's message is a
// sentence of ours, words: that message in pieces.
type storedTurnOutcome struct {
	semantic   core.ApiTurnOutcome
	rawOutcome core.MaterializedTurnOutcome
}

// MarshalJSON writes the flattened semantic fields, then raw_outcome and words.
func (s storedTurnOutcome) MarshalJSON() ([]byte, error) {
	semantic, err := databaseMarshalJSON(s.semantic)
	if err != nil {
		return nil, err
	}
	raw, err := databaseMarshalJSON(s.rawOutcome)
	if err != nil {
		return nil, err
	}
	semantic = bytes.TrimSpace(semantic)
	if len(semantic) < 2 || semantic[0] != '{' || semantic[len(semantic)-1] != '}' {
		return nil, errors.New("can only flatten structs and maps")
	}
	out := append([]byte{}, semantic[:len(semantic)-1]...)
	if len(bytes.TrimSpace(semantic[1:len(semantic)-1])) > 0 {
		out = append(out, ',')
	}
	out = append(out, `"raw_outcome":`...)
	out = append(out, raw...)
	if s.rawOutcome.Words != nil {
		words, err := databaseMarshalJSON(s.rawOutcome.Words)
		if err != nil {
			return nil, err
		}
		out = append(append(out, `,"words":`...), bytes.TrimSpace(words)...)
	}
	return append(out, '}'), nil
}

func serializeTurnOutcome(turn *core.MaterializedTurnOutcome) (string, error) {
	encoded, err := databaseMarshalJSON(storedTurnOutcome{semantic: core.ApiTurnOutcomeFrom(turn), rawOutcome: *turn})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func deserializeTurnOutcome(body string) (core.MaterializedTurnOutcome, error) {
	var raw struct {
		RawOutcome *core.MaterializedTurnOutcome `json:"raw_outcome"`
		Words      json.RawMessage               `json:"words"`
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return core.MaterializedTurnOutcome{}, err
	}
	if raw.RawOutcome == nil {
		return core.MaterializedTurnOutcome{}, errors.New("missing field `raw_outcome`")
	}
	// The words count only while they say the stored message; a body rewritten
	// by a build that did not know them reads in English.
	raw.RawOutcome.Words = wordsSaying(raw.RawOutcome.Result().Message, raw.Words)
	return *raw.RawOutcome, nil
}

// commandResultColumn is a session's last command result as
// last_command_result_json stores it, with its words beside its fields; nil
// for none. Older readers ignore the words.
func commandResultColumn(result *core.CommandResult) (any, error) {
	if result == nil {
		return nil, nil
	}
	encoded, err := databaseMarshalJSON(struct {
		*core.CommandResult
		Words *l10n.Message `json:"words,omitempty"`
	}{result, result.Words})
	if err != nil {
		return nil, err
	}
	return string(encoded), nil
}

// parseCommandResult reads that column. Like a turn's, the words count only
// while they say the stored message.
func parseCommandResult(column *string) (*core.CommandResult, error) {
	if column == nil {
		return nil, nil
	}
	result := new(core.CommandResult)
	stored := struct {
		*core.CommandResult
		Words json.RawMessage `json:"words"`
	}{CommandResult: result}
	if err := json.Unmarshal([]byte(*column), &stored); err != nil {
		return nil, err
	}
	result.Words = wordsSaying(result.Message, stored.Words)
	return result, nil
}

// wordsSaying is stored words that say text in English; nil otherwise, as when
// a build that did not know them rewrote the text.
func wordsSaying(text *string, stored json.RawMessage) *l10n.Message {
	words := decodeSessionNoticeWords(sql.NullString{String: string(stored), Valid: stored != nil})
	if words == nil || text == nil || *text != words.English() {
		return nil
	}
	return words
}

// migrateTurnOutcomes rewrites legacy turn bodies in the semantic form.
func migrateTurnOutcomes(tx *Transaction) error {
	type usageRow struct{ session, command, body string }
	rows, err := tx.Query("SELECT session_id, command_id, body FROM session_turn_usage")
	if err != nil {
		return err
	}
	var usage []usageRow
	for rows.Next() {
		var row usageRow
		if err := rows.Scan(&row.session, &row.command, &row.body); err != nil {
			rows.Close()
			return err
		}
		usage = append(usage, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range usage {
		var turn core.MaterializedTurnOutcome
		if err := json.Unmarshal([]byte(row.body), &turn); err != nil {
			return fmt.Errorf("decode legacy session_turn_usage for %s/%s: %w", row.session, row.command, err)
		}
		body, err := serializeTurnOutcome(&turn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE session_turn_usage SET body=?3 WHERE session_id=?1 AND command_id=?2", row.session, row.command, body); err != nil {
			return err
		}
	}
	type lastRow struct{ session, body string }
	rows, err = tx.Query("SELECT session_id, last_turn_outcome_json FROM materialized_sessions WHERE last_turn_outcome_json IS NOT NULL")
	if err != nil {
		return err
	}
	var last []lastRow
	for rows.Next() {
		var row lastRow
		if err := rows.Scan(&row.session, &row.body); err != nil {
			rows.Close()
			return err
		}
		last = append(last, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range last {
		var turn core.MaterializedTurnOutcome
		if err := json.Unmarshal([]byte(row.body), &turn); err != nil {
			return fmt.Errorf("decode legacy materialized last turn for %s: %w", row.session, err)
		}
		body, err := serializeTurnOutcome(&turn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE materialized_sessions SET last_turn_outcome_json=?2 WHERE session_id=?1", row.session, body); err != nil {
			return err
		}
	}
	return nil
}
