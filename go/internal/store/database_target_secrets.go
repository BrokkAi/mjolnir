// Port of mj-store/src/database/target_secrets.rs.
//
// Moves resolved secret values out of recorded target runtime settings.
//
// Revision 157 records a target's secret-sourced environment entries as
// references. Rows written before it hold the resolved values in
// `environment`, and the database cannot tell which values were secrets.
// The configuration can: this rewrites each recorded runtime so that every
// key the session's target now defines as a reference becomes that reference.
// Revision 157 marks a store upgraded from an earlier revision in
// `target_secret_scrub_pending`; the first daemon start rewrites it and
// clears the mark in the same transaction. A later start does nothing, so a
// literal a session recorded after the upgrade is never mistaken for a legacy
// secret when its target's configuration later turns that key into a
// reference.
//
// The JSON is rewritten as a serde_json::Value with preserve_order: members
// keep their order, a removed member is swap-removed, and a new member goes
// last (jsonvalue.Object).

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TargetEnvironmentReferences is what the configuration says about
// secret-sourced target environment entries.
type TargetEnvironmentReferences struct {
	// byTarget is each target's references, by target template id. Targets
	// without one are omitted.
	byTarget map[string]map[string]core.EnvironmentValue
	// literalKeys is the keys some target gives a plain value.
	literalKeys map[string]struct{}
}

func TargetEnvironmentReferencesFromConfig(config *core.Config) TargetEnvironmentReferences {
	references := TargetEnvironmentReferences{
		byTarget:    map[string]map[string]core.EnvironmentValue{},
		literalKeys: map[string]struct{}{},
	}
	for id, template := range config.Targets {
		container := template.Container()
		if container == nil {
			continue
		}
		named := map[string]core.EnvironmentValue{}
		for key, value := range container.Environment.Sources() {
			if value.IsReference() {
				named[key] = value
			} else {
				references.literalKeys[key] = struct{}{}
			}
		}
		if len(named) > 0 {
			references.byTarget[id] = named
		}
	}
	return references
}

// withoutATarget is the references for a runtime whose target is not
// recorded beside it: a key counts only when every target that names it
// agrees it is the same reference, so a plain value another target gives it
// is never rewritten.
func (r *TargetEnvironmentReferences) withoutATarget() map[string]core.EnvironmentValue {
	type agreement struct {
		reference core.EnvironmentValue
		agreed    bool
	}
	agreed := map[string]agreement{}
	for _, references := range r.byTarget {
		for key, reference := range references {
			known, seen := agreed[key]
			if !seen {
				agreed[key] = agreement{reference: reference, agreed: true}
			} else if known.agreed && known.reference != reference {
				agreed[key] = agreement{}
			}
		}
	}
	result := map[string]core.EnvironmentValue{}
	for key, entry := range agreed {
		if !entry.agreed {
			continue
		}
		if _, literal := r.literalKeys[key]; literal {
			continue
		}
		result[key] = entry.reference
	}
	return result
}

// targetSecretsReferenceValue is serde_json::to_value of a reference.
func targetSecretsReferenceValue(reference core.EnvironmentValue) (any, error) {
	encoded, err := reference.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

// scrubRuntime moves the entries references defines out of
// runtime.environment into runtime.environment_references. It returns the
// rewritten runtime and whether anything changed.
func scrubRuntime(runtime any, references map[string]core.EnvironmentValue) (any, bool, error) {
	object, ok := runtime.(jsonvalue.Object)
	if !ok {
		return runtime, false, nil
	}
	environmentValue, _ := object.Get("environment")
	environment, ok := environmentValue.(jsonvalue.Object)
	if !ok {
		return runtime, false, nil
	}
	var keys []string
	for _, key := range environment.Keys() {
		if _, named := references[key]; named {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return runtime, false, nil
	}
	environment = environment.Clone()
	for _, key := range keys {
		environment.SwapDelete(key)
	}
	object = object.Clone()
	object.Set("environment", environment)
	recordedValue, present := object.Get("environment_references")
	if !present {
		recordedValue = jsonvalue.Object{}
		object.Set("environment_references", recordedValue)
	}
	recorded, ok := recordedValue.(jsonvalue.Object)
	if !ok {
		return nil, false, errors.New("recorded environment_references is not a table")
	}
	recorded = recorded.Clone()
	if recorded == nil {
		recorded = jsonvalue.Object{}
	}
	for _, key := range keys {
		reference, err := targetSecretsReferenceValue(references[key])
		if err != nil {
			return nil, false, err
		}
		recorded.Set(key, reference)
	}
	object.Set("environment_references", recorded)
	return object, true, nil
}

// targetSecretsPointerTokens splits a JSON pointer as serde_json's
// Value::pointer does; false for one that does not start with `/`.
func targetSecretsPointerTokens(pointer string) ([]string, bool) {
	if pointer == "" {
		return nil, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	tokens := strings.Split(pointer[1:], "/")
	for i, token := range tokens {
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
	}
	return tokens, true
}

// targetSecretsArrayIndex parses an array token as serde_json does: decimal
// digits, no leading `+` or zero.
func targetSecretsArrayIndex(token string, length int) (int, bool) {
	if token == "" || strings.HasPrefix(token, "+") || (len(token) > 1 && token[0] == '0') {
		return 0, false
	}
	index, err := strconv.ParseUint(token, 10, 64)
	if err != nil || index >= uint64(length) {
		return 0, false
	}
	return int(index), true
}

// targetSecretsPointer is serde_json's Value::pointer.
func targetSecretsPointer(value any, pointer string) (any, bool) {
	tokens, ok := targetSecretsPointerTokens(pointer)
	if !ok {
		return nil, false
	}
	for _, token := range tokens {
		switch target := value.(type) {
		case jsonvalue.Object:
			next, found := target.Get(token)
			if !found {
				return nil, false
			}
			value = next
		case []any:
			index, found := targetSecretsArrayIndex(token, len(target))
			if !found {
				return nil, false
			}
			value = target[index]
		default:
			return nil, false
		}
	}
	return value, true
}

// targetSecretsRewriteAt applies rewrite to the value at tokens, as
// serde_json's Value::pointer_mut followed by a write through it, and
// returns the containing value with the result in place. Nothing happens
// when the pointer names nothing.
func targetSecretsRewriteAt(value any, tokens []string, rewrite func(any) (any, bool, error)) (any, bool, error) {
	if len(tokens) == 0 {
		return rewrite(value)
	}
	switch target := value.(type) {
	case jsonvalue.Object:
		child, found := target.Get(tokens[0])
		if !found {
			return value, false, nil
		}
		rewritten, changed, err := targetSecretsRewriteAt(child, tokens[1:], rewrite)
		if err != nil || !changed {
			return value, false, err
		}
		target = target.Clone()
		target.Set(tokens[0], rewritten)
		return target, true, nil
	case []any:
		index, found := targetSecretsArrayIndex(tokens[0], len(target))
		if !found {
			return value, false, nil
		}
		rewritten, changed, err := targetSecretsRewriteAt(target[index], tokens[1:], rewrite)
		if err != nil || !changed {
			return value, false, err
		}
		target = append([]any(nil), target...)
		target[index] = rewritten
		return target, true, nil
	}
	return value, false, nil
}

// runtimeLocation is a runtime at runtimePointer, and where beside it the
// row names its target template (nil: the row's own rowTemplate, else
// unknown).
type runtimeLocation struct {
	runtimePointer  string
	templatePointer *string
}

func scrubValue(value any, locations []runtimeLocation, rowTemplate *string, references *TargetEnvironmentReferences, withoutATarget map[string]core.EnvironmentValue) (any, bool, error) {
	changed := false
	for _, location := range locations {
		var template *string
		if location.templatePointer != nil {
			if found, ok := targetSecretsPointer(value, *location.templatePointer); ok {
				if text, isText := found.(string); isText {
					template = &text
				}
			}
		} else {
			template = rowTemplate
		}
		named := withoutATarget
		if template != nil {
			byTarget, ok := references.byTarget[*template]
			if !ok {
				continue
			}
			named = byTarget
		}
		tokens, ok := targetSecretsPointerTokens(location.runtimePointer)
		if !ok {
			continue
		}
		rewritten, scrubbed, err := targetSecretsRewriteAt(value, tokens, func(runtime any) (any, bool, error) {
			return scrubRuntime(runtime, named)
		})
		if err != nil {
			return nil, false, err
		}
		if scrubbed {
			value = rewritten
			changed = true
		}
	}
	return value, changed, nil
}

// runtimeCopies is a table that persists a copy of TargetRuntimeSettings
// outside `sessions` (the locations container_size converts): its key, JSON
// column, where each runtime sits in that JSON, and an SQL expression for
// the target template of runtimes that do not record one beside them.
type runtimeCopies struct {
	table       string
	idColumn    string
	jsonColumn  string
	locations   []runtimeLocation
	rowTemplate string
}

func targetSecretsPointerText(pointer string) *string { return &pointer }

var targetSecretsCopies = [4]runtimeCopies{
	{
		table:      "session_moves",
		idColumn:   "operation_id",
		jsonColumn: "operation_json",
		locations: []runtimeLocation{
			{
				"/recovery_session/target_runtime",
				targetSecretsPointerText("/recovery_session/target_template_id"),
			},
			{
				"/workspace_transfer/source/target_runtime",
				targetSecretsPointerText("/workspace_transfer/source/target_template_id"),
			},
			// A prepared destination belongs to the target the Move
			// selected, or to the source target for an in-place Move.
			{"/prepared_destination/runtime", nil},
		},
		rowTemplate: `COALESCE(json_extract(operation_json,'$.selection.target_template_id'),
                                json_extract(operation_json,'$.source_target_template_id'))`,
	},
	{
		table:       "retained_move_sources",
		idColumn:    "operation_id",
		jsonColumn:  "source_json",
		locations:   []runtimeLocation{{"/target_runtime", targetSecretsPointerText("/target_template_id")}},
		rowTemplate: "NULL",
	},
	{
		table:      "environments",
		idColumn:   "environment_id",
		jsonColumn: "placement_json",
		locations: []runtimeLocation{
			{"/runtime", targetSecretsPointerText("/target_template_id")},
			// A prepared destination names its Move, which names the target.
			{"/prepared_destination/destination/runtime", nil},
		},
		rowTemplate: `(SELECT COALESCE(json_extract(m.operation_json,'$.selection.target_template_id'),
                                        json_extract(m.operation_json,'$.source_target_template_id'))
                           FROM session_moves m
                          WHERE m.operation_id=json_extract(placement_json,'$.prepared_destination.operation_id'))`,
	},
	{
		table:      "environment_workers",
		idColumn:   "lease_id",
		jsonColumn: "runtime_json",
		locations:  []runtimeLocation{{"", nil}},
		// A lease keeps the target it was created on, which differs from its
		// session's current target for a Move's retained source.
		rowTemplate: "target_template_id",
	},
}

// ScrubResolvedTargetSecrets rewrites every recorded runtime that still
// holds a value the current configuration defines as a reference. It
// returns the rows changed.
func ScrubResolvedTargetSecrets(config *core.Config) (int, error) {
	references := TargetEnvironmentReferencesFromConfig(config)
	return submitDatabaseWrite("scrub_resolved_target_secrets", func(connection *Connection) (int, error) {
		return scrubResolvedTargetSecretsIn(connection, &references)
	})
}

// secureDelete overwrites what an update or delete frees instead of
// leaving it in the page, for as long as it lives. The setting belongs to
// the connection, so restore puts the previous one back (Rust restores it
// on drop).
type secureDelete struct {
	connection *Connection
	previous   int64
}

func enableSecureDelete(connection *Connection) (*secureDelete, error) {
	var previous int64
	if err := connection.QueryRow("PRAGMA secure_delete").Scan(&previous); err != nil {
		return nil, err
	}
	if _, err := connection.Exec("PRAGMA secure_delete = ON;"); err != nil {
		return nil, err
	}
	return &secureDelete{connection: connection, previous: previous}, nil
}

func (s *secureDelete) restore() {
	if _, err := s.connection.Exec(fmt.Sprintf("PRAGMA secure_delete = %d;", s.previous)); err != nil {
		slog.Warn("could not restore the secure_delete setting", "error", err)
	}
}

// truncateWAL folds the write-ahead log into the database file and
// truncates it, so frames that held a page's earlier content are gone. It
// returns whether every frame was written back; a reader that still holds
// the log leaves it in place.
func truncateWAL(connection Queryer, purpose string) (bool, error) {
	var busy, log, checkpointed int64
	if err := connection.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed); err != nil {
		return false, err
	}
	if busy != 0 {
		slog.Warn(fmt.Sprintf("could not truncate the write-ahead log after %s: a reader holds it", purpose),
			"log_frames", log, "checkpointed_frames", checkpointed)
	}
	return busy == 0, nil
}

// scrubResolvedTargetSecretsIn runs the repair in two steps so that no
// secret outlives it on disk. The rewrite commits with secure_delete on,
// which zeroes the bytes it frees, and the log is then truncated, which
// drops the frames that still held the earlier page images. Only a
// completed truncation clears the mark; a store whose log could not be
// truncated is finished by the next start. Unlike a VACUUM, the cost is
// proportional to the rows rewritten.
func scrubResolvedTargetSecretsIn(connection *Connection, references *TargetEnvironmentReferences) (int, error) {
	pending := func() (bool, error) {
		var pending bool
		err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM target_secret_scrub_pending WHERE singleton=1)").Scan(&pending)
		return pending, err
	}
	if marked, err := pending(); err != nil || !marked {
		return 0, err
	}
	secure, err := enableSecureDelete(connection)
	if err != nil {
		return 0, err
	}
	defer secure.restore()
	changed, err := func() (int, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		// The mark was read outside the transaction; it is only ever
		// cleared by this function, which the writer runs one at a time.
		changed := 0
		if len(references.byTarget) != 0 {
			// Otherwise nothing is configured as a reference, so no
			// recorded value can be one.
			changed, err = rewriteRuntimes(tx, references)
			if err != nil {
				return 0, err
			}
		}
		return changed, tx.Commit()
	}()
	if err != nil {
		return 0, err
	}
	truncated, err := truncateWAL(connection, "removing resolved target secrets")
	if err != nil {
		return 0, err
	}
	if truncated {
		if _, err := connection.Exec("DELETE FROM target_secret_scrub_pending WHERE singleton=1"); err != nil {
			return 0, err
		}
	}
	return changed, nil
}

func rewriteRuntimes(tx *Transaction, references *TargetEnvironmentReferences) (int, error) {
	withoutATarget := references.withoutATarget()
	changed := 0
	type sessionRow struct{ sessionID, template, json string }
	sessions, err := valuesQueryMap(tx, `SELECT session_id, target_template_id, target_runtime_json FROM sessions
             WHERE target_runtime_json IS NOT NULL`, nil, func(rows *sql.Rows) (sessionRow, error) {
		var row sessionRow
		err := rows.Scan(&row.sessionID, &row.template, &row.json)
		return row, err
	})
	if err != nil {
		return 0, err
	}
	for _, session := range sessions {
		named, ok := references.byTarget[session.template]
		if !ok {
			continue
		}
		runtime, err := jsonvalue.Parse([]byte(session.json))
		if err != nil {
			return 0, fmt.Errorf("read recorded target runtime of session %s: %w", session.sessionID, err)
		}
		scrubbed, didScrub, err := scrubRuntime(runtime, named)
		if err != nil {
			return 0, err
		}
		if didScrub {
			encoded, err := jsonvalue.Marshal(scrubbed)
			if err != nil {
				return 0, err
			}
			if _, err := tx.Exec("UPDATE sessions SET target_runtime_json=?2 WHERE session_id=?1", session.sessionID, string(encoded)); err != nil {
				return 0, err
			}
			changed++
		}
	}
	for _, copies := range targetSecretsCopies {
		type copyRow struct {
			id, json    string
			rowTemplate *string
		}
		rows, err := valuesQueryMap(tx, fmt.Sprintf(`SELECT %s, %s, %s FROM %s
                 WHERE %s IS NOT NULL`, copies.idColumn, copies.jsonColumn, copies.rowTemplate, copies.table, copies.jsonColumn),
			nil, func(rows *sql.Rows) (copyRow, error) {
				var row copyRow
				var template sql.NullString
				if err := rows.Scan(&row.id, &row.json, &template); err != nil {
					return row, err
				}
				if template.Valid {
					row.rowTemplate = &template.String
				}
				return row, nil
			})
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			value, err := jsonvalue.Parse([]byte(row.json))
			if err != nil {
				return 0, fmt.Errorf("read %s row %s to remove resolved secrets: %w", copies.table, row.id, err)
			}
			scrubbed, didScrub, err := scrubValue(value, copies.locations, row.rowTemplate, references, withoutATarget)
			if err != nil {
				return 0, err
			}
			if didScrub {
				encoded, err := jsonvalue.Marshal(scrubbed)
				if err != nil {
					return 0, err
				}
				if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=?2 WHERE %s=?1", copies.table, copies.jsonColumn, copies.idColumn), row.id, string(encoded)); err != nil {
					return 0, err
				}
				changed++
			}
		}
	}
	return changed, nil
}
