// What the migrations need from the store as it was when they were written.
//
// A migration reads and writes an old store's rows, so what it calls must
// keep doing what it did when its revision shipped. These are copies, frozen
// with the migrations: a change to the PostgreSQL store's own functions does
// not belong here.

package sqliteimport

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"math/bits"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const mirrorSealRevision int64 = 173

const spawnWorktreeRevision int64 = 176

const historyOnlyIntentRevision int64 = 178

const mailboxAttemptRevision int64 = 179

const lifecycleMirrorIntentRevision int64 = 180

const ProjectionGenerationRevision int64 = 181

const turnSelectionStartRevision int64 = 182

const nativeConversationLogRevision int64 = 183

const interruptConsentRevision int64 = 184

const commandResultsRevision int64 = 185

const closeKindRevision int64 = 186

const windowsSSHTargetRevision int64 = 187

const githubQueryRevision int64 = 188

const decisionCardsRevision int64 = 189

const reviewCheckinCardsRevision int64 = 190

const subagentReportMarksRevision int64 = 191

const agentTextWatermarkRevision int64 = 192

const finishedPinRevision int64 = 193

const sessionNoticeWordsRevision int64 = 194

const sessionFailureFactsRevision int64 = 195

const sessionFailureWordsRevision int64 = 196

const ec2HostReplacementsRevision int64 = 197

const oraclePoolRevision int64 = 198

const phoneEligibleRevision int64 = 199

const acceptedCommandsRevision int64 = phoneEligibleRevision + 1

const harnessScopedChoicesRevision int64 = acceptedCommandsRevision + 1

const startupStepsMetadataIndexRevision int64 = harnessScopedChoicesRevision + 1

const sessionKeepS3Revision int64 = startupStepsMetadataIndexRevision + 1

const descendantInterruptsRevision int64 = sessionKeepS3Revision + 1

const workCompleteRevision int64 = descendantInterruptsRevision + 1

const reviewRunsRevision int64 = workCompleteRevision + 1

const decisionCardQuestionsRevision int64 = reviewRunsRevision + 1

const workCompleteIgnoredRevision int64 = decisionCardQuestionsRevision + 1

const activityFrontierRevision int64 = workCompleteIgnoredRevision + 1

const internalInferenceUsageRevision int64 = activityFrontierRevision + 1

const historyStoreRevision int64 = internalInferenceUsageRevision + 1

const activityLegacyRevision int64 = historyStoreRevision + 1

const activityResponsesRevision int64 = activityLegacyRevision + 1

const schemaVersion int64 = activityResponsesRevision

// databaseMarshalJSON is serde_json::to_vec: core.SerdeJSON, so stored JSON
// also gets serde's nil-collection normalization and minimal string escaping
// (no HTML escapes, no \u2028/\u2029), matching what Rust writes byte for byte.
func databaseMarshalJSON(v any) ([]byte, error) {
	return core.SerdeJSON(v)
}

// databaseCheckFields is the part of serde's derived decoding that
// encoding/json lacks: a missing required member is an error and, with deny
// (serde's deny_unknown_fields), so is a member that is not in known.
func databaseCheckFields(data []byte, deny bool, known, required []string) error {
	members, isObject, err := serdejson.ReadObject(data, func(name string) error {
		if deny && !slices.Contains(known, name) {
			return serdejson.Unknown(name, known)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !isObject {
		_, err := serdejson.Check(data, nil, serdejson.Options{Required: required})
		return err
	}
	return serdejson.CheckMembers(members, nil, serdejson.Options{Required: required})
}

func migrateActivityFeed(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS activity_read_frontier (
 id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL,
 read_through_seq INTEGER NOT NULL, high_water_seq INTEGER NOT NULL, evicted_through_seq INTEGER NOT NULL
) STRICT;
INSERT OR IGNORE INTO activity_read_frontier(id,revision,read_through_seq,high_water_seq,evicted_through_seq) VALUES (1,1,0,0,0);
CREATE TABLE IF NOT EXISTS session_activity_cutoffs (
 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
 important_read_through_ordinal INTEGER NOT NULL
) STRICT;
INSERT OR IGNORE INTO session_activity_cutoffs(session_id,important_read_through_ordinal) SELECT session_id,viewed_through_event_ordinal FROM sessions WHERE viewed_through_event_ordinal>0;
CREATE TABLE IF NOT EXISTS activity_feed_entries (
 seq INTEGER PRIMARY KEY, state TEXT NOT NULL, event_key TEXT NOT NULL UNIQUE, entry_json TEXT NOT NULL
) STRICT;
INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
PRAGMA user_version=%[1]d;`, activityFrontierRevision))
	if err != nil {
		return err
	}
	return tx.Commit()
}

func migrateLegacyActivityReceipts(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "session_activity_cutoffs", "legacy_important_ordinal")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE session_activity_cutoffs ADD COLUMN legacy_important_ordinal INTEGER NOT NULL DEFAULT 0;
 UPDATE session_activity_cutoffs SET legacy_important_ordinal=(SELECT viewed_through_event_ordinal FROM sessions WHERE sessions.session_id=session_activity_cutoffs.session_id),important_read_through_ordinal=0;
 INSERT OR IGNORE INTO session_activity_cutoffs SELECT session_id,0,viewed_through_event_ordinal FROM sessions WHERE viewed_through_event_ordinal>0;`); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
 PRAGMA user_version=%[1]d;`, activityLegacyRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// Start with responses made after upgrade. A response is immutable, so
// recording the card sequence with the feed avoids replay after eviction.
func migrateActivityResponses(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "decision_cards", "created_seq")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE decision_cards ADD COLUMN created_seq INTEGER NOT NULL DEFAULT 0;
 CREATE INDEX idx_decision_created_seq ON decision_cards(created_seq);`); err != nil {
			return err
		}
	}
	present, err = tableHasColumn(tx, "activity_read_frontier", "decision_seq")
	if err != nil {
		return err
	}
	if !present {
		if _, err = tx.Exec(`ALTER TABLE activity_read_frontier ADD COLUMN decision_seq INTEGER NOT NULL DEFAULT 0;
 UPDATE activity_read_frontier SET decision_seq=(SELECT seq FROM decision_card_sequence WHERE singleton=1);`); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS activity_native_arrivals (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, source TEXT NOT NULL,
 generation INTEGER NOT NULL, request TEXT NOT NULL, raised INTEGER, message TEXT
 ) STRICT;
 INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now'));
 PRAGMA user_version=%[1]d;`, activityResponsesRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// committedStrings collects one text column, as Rust collects a query_map
// before reading anything else on the connection.
func committedStrings(connection Queryer, query string, args ...any) ([]string, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// decimalUnits parses positive decimal engine sizes exactly, rounding up
// only the final unit; false when text is not one or the size is zero or
// overflows.
func decimalUnits(text string, multiplier uint64) (uint64, bool) {
	text = strings.TrimSpace(text)
	whole, fraction, _ := strings.Cut(text, ".")
	if whole == "" && fraction == "" {
		return 0, false
	}
	for _, digit := range []byte(whole + fraction) {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	var wholeValue uint64
	if whole != "" {
		parsed, err := strconv.ParseUint(whole, 10, 64)
		if err != nil {
			return 0, false
		}
		wholeValue = parsed
	}
	high, units := bits.Mul64(wholeValue, multiplier)
	if high != 0 {
		return 0, false
	}
	// Trim trailing zeros so long decimal representations remain exact.
	fraction = strings.TrimRight(fraction, "0")
	if fraction != "" {
		// Rust computes in u128: 10^39 and larger do not fit.
		if len(fraction) > 38 {
			return 0, false
		}
		denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fraction))), nil)
		numerator, ok := new(big.Int).SetString(fraction, 10)
		if !ok {
			return 0, false
		}
		numerator.Mul(numerator, new(big.Int).SetUint64(multiplier))
		if numerator.BitLen() > 128 {
			return 0, false
		}
		rounded, remainder := new(big.Int).QuoRem(numerator, denominator, new(big.Int))
		if remainder.Sign() != 0 {
			rounded.Add(rounded, big.NewInt(1))
		}
		if !rounded.IsUint64() {
			return 0, false
		}
		sum, carry := bits.Add64(units, rounded.Uint64(), 0)
		if carry != 0 {
			return 0, false
		}
		units = sum
	}
	return units, units > 0
}

func memoryBytes(text string) (uint64, bool) {
	text = strings.TrimSpace(text)
	split := strings.IndexFunc(text, func(c rune) bool { return (c < '0' || c > '9') && c != '.' })
	if split < 0 {
		split = len(text)
	}
	var multiplier uint64
	switch strings.ToLower(text[split:]) {
	case "", "b":
		multiplier = 1
	case "k", "kb", "kib":
		multiplier = 1 << 10
	case "m", "mb", "mib":
		multiplier = 1 << 20
	case "g", "gb", "gib":
		multiplier = 1 << 30
	case "t", "tb", "tib":
		multiplier = 1 << 40
	default:
		return 0, false
	}
	return decimalUnits(text[:split], multiplier)
}

// fold combines a legacy allocation with the session's legacy cpu and memory
// override strings.
func fold(allocation core.SessionResourceAllocation, cpus, memory *string) core.SessionResourceAllocation {
	if _, ec2 := allocation.(core.SessionResourceAllocationAwsEc2); ec2 {
		return allocation
	}
	var foldedCpus, foldedMemory *uint64
	if container, ok := allocation.(core.SessionResourceAllocationContainer); ok {
		foldedCpus, foldedMemory = &container.Cpus, &container.MemoryBytes
	}
	if cpus != nil {
		if parsed, ok := decimalUnits(*cpus, 1); ok {
			foldedCpus = &parsed
		}
	}
	if memory != nil {
		if parsed, ok := memoryBytes(*memory); ok {
			foldedMemory = &parsed
		}
	}
	if foldedCpus != nil && foldedMemory != nil {
		return core.SessionResourceAllocationContainer{Cpus: *foldedCpus, MemoryBytes: *foldedMemory}
	}
	return allocation
}

// containerSizeDecode reads JSON text as serde_json::Value: objects as
// map[string]any, whose keys Go encodes sorted as serde_json's map does, and
// numbers as json.Number so none is rounded.
func containerSizeDecode(text []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, fmt.Errorf("trailing characters")
	}
	return value, nil
}

// containerSizeToValue is serde_json::to_value.
func containerSizeToValue(value any) (any, error) {
	encoded, err := databaseMarshalJSON(value)
	if err != nil {
		return nil, err
	}
	return containerSizeDecode(encoded)
}

// containerSizePointer is serde_json's Value::pointer_mut: the value a JSON
// pointer names, or nil when it names nothing.
func containerSizePointer(value any, pointer string) any {
	if pointer == "" {
		return value
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch target := value.(type) {
		case map[string]any:
			next, ok := target[token]
			if !ok {
				return nil
			}
			value = next
		case []any:
			if token == "" || token[0] == '+' || (len(token) > 1 && token[0] == '0') {
				return nil
			}
			index, err := strconv.ParseUint(token, 10, 64)
			if err != nil || index >= uint64(len(target)) {
				return nil
			}
			value = target[index]
		default:
			return nil
		}
	}
	return value
}

// rewriteEmbeddedSizes uses persisted type locations rather than
// interpreting arbitrary JSON keys (a runtime environment map may itself
// contain a variable named container_cpus). value is a decoded JSON value
// (map[string]any and friends) rewritten in place.
func rewriteEmbeddedSizes(value any, sessionPaths, snapshotPaths []string, changes *[]any) error {
	for _, path := range sessionPaths {
		if fields, ok := containerSizePointer(value, path).(map[string]any); ok {
			if err := foldFields(fields, "container_cpus", "container_memory", path, changes); err != nil {
				return err
			}
		}
	}
	for _, path := range snapshotPaths {
		if fields, ok := containerSizePointer(value, path).(map[string]any); ok {
			if err := foldFields(fields, "cpus", "memory", path, changes); err != nil {
				return err
			}
		}
	}
	return nil
}

// foldJSONAllocation folds decoded JSON values (nil when absent): a stored
// allocation and override strings, of which anything but a string counts as
// no override.
func foldJSONAllocation(allocation, cpus, memory any) (core.SessionResourceAllocation, error) {
	var decoded core.SessionResourceAllocation
	if allocation != nil {
		encoded, err := databaseMarshalJSON(allocation)
		if err != nil {
			return nil, err
		}
		decoded, err = core.UnmarshalSessionResourceAllocationJSON(encoded)
		if err != nil {
			return nil, err
		}
	}
	text := func(value any) *string {
		if text, ok := value.(string); ok {
			return &text
		}
		return nil
	}
	return fold(decoded, text(cpus), text(memory)), nil
}

// containerSizeAllocationValue is an allocation as serde_json::to_value
// writes an Option<SessionResourceAllocation>.
func containerSizeAllocationValue(allocation core.SessionResourceAllocation) (any, error) {
	if allocation == nil {
		return nil, nil
	}
	return containerSizeToValue(allocation)
}

// rewriteMoveSource preserves the effective source size of a legacy failed
// Move: its Resume restored this allocation together with the recovery
// session's override strings.
func rewriteMoveSource(value any, inheritedCpus, inheritedMemory *string, changes *[]any) error {
	record, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	// Without a recovery snapshot, legacy Resume kept the session row's
	// strings.
	var cpus, memory any
	var hasCpus, hasMemory bool
	if recovery, ok := record["recovery_session"]; ok && recovery != nil {
		if fields, isObject := recovery.(map[string]any); isObject {
			cpus, hasCpus = fields["container_cpus"]
			memory, hasMemory = fields["container_memory"]
		}
	} else {
		if inheritedCpus != nil {
			cpus, hasCpus = *inheritedCpus, true
		}
		if inheritedMemory != nil {
			memory, hasMemory = *inheritedMemory, true
		}
	}
	if !hasCpus && !hasMemory {
		return nil
	}
	allocation, err := foldJSONAllocation(record["source_resource_allocation"], cpus, memory)
	if err != nil {
		return err
	}
	encoded, err := containerSizeAllocationValue(allocation)
	if err != nil {
		return err
	}
	record["source_resource_allocation"] = encoded
	*changes = append(*changes, map[string]any{
		"path": "/source_resource_allocation", "old_cpus": cpus, "old_memory": memory, "allocation": encoded,
	})
	return nil
}

func foldFields(fields map[string]any, cpuKey, memoryKey, path string, changes *[]any) error {
	cpus, hasCpus := fields[cpuKey]
	memory, hasMemory := fields[memoryKey]
	delete(fields, cpuKey)
	delete(fields, memoryKey)
	if !hasCpus && !hasMemory {
		return nil
	}
	allocation, err := foldJSONAllocation(fields["resource_allocation"], cpus, memory)
	if err != nil {
		return err
	}
	encoded, err := containerSizeAllocationValue(allocation)
	if err != nil {
		return err
	}
	fields["resource_allocation"] = encoded
	*changes = append(*changes, map[string]any{
		"path": path, "old_cpus": cpus, "old_memory": memory, "allocation": encoded,
	})
	return nil
}

type conversion struct {
	table      string
	recordID   string
	sessionID  string
	cpus       *string
	memory     *string
	allocation core.SessionResourceAllocation
	snapshot   any
}

// migrate converts every stored container size and returns the
// changed/dropped rows after committing, so no rolled-back change is
// reported.
func migrate(conn *Connection) ([]conversion, error) {
	tx, err := conn.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type sessionRow struct {
		sessionID           string
		cpus, memory        *string
		allocation, runtime *string
	}
	rows, err := valuesQueryMap(tx, "SELECT session_id, container_cpus, container_memory, resource_allocation, target_runtime_json FROM sessions", nil,
		func(rows *sql.Rows) (sessionRow, error) {
			var row sessionRow
			err := rows.Scan(&row.sessionID, &row.cpus, &row.memory, &row.allocation, &row.runtime)
			return row, err
		})
	if err != nil {
		return nil, err
	}
	var changes []conversion
	for _, row := range rows {
		var allocation core.SessionResourceAllocation
		if row.allocation != nil {
			decoded, err := core.UnmarshalSessionResourceAllocationJSON([]byte(*row.allocation))
			if err != nil {
				return nil, err
			}
			allocation = decoded
		}
		allocation = fold(allocation, row.cpus, row.memory)
		var runtime any
		if row.runtime != nil {
			runtime, err = containerSizeDecode([]byte(*row.runtime))
			if err != nil {
				return nil, err
			}
		}
		var details []any
		if row.runtime != nil {
			if err := rewriteEmbeddedSizes(runtime, nil, []string{"/container_settings"}, &details); err != nil {
				return nil, err
			}
		}
		var snapshot any
		if len(details) > 0 {
			snapshot = details
		}
		if row.cpus != nil || row.memory != nil || snapshot != nil {
			var storedAllocation, storedRuntime *string
			if allocation != nil {
				encoded, err := databaseMarshalJSON(allocation)
				if err != nil {
					return nil, err
				}
				text := string(encoded)
				storedAllocation = &text
			}
			if row.runtime != nil {
				encoded, err := databaseMarshalJSON(runtime)
				if err != nil {
					return nil, err
				}
				text := string(encoded)
				storedRuntime = &text
			}
			if _, err := tx.Exec("UPDATE sessions SET resource_allocation=?2, target_runtime_json=?3 WHERE session_id=?1",
				row.sessionID, storedAllocation, storedRuntime); err != nil {
				return nil, err
			}
			changes = append(changes, conversion{
				table:      "sessions",
				recordID:   row.sessionID,
				sessionID:  row.sessionID,
				cpus:       row.cpus,
				memory:     row.memory,
				allocation: allocation,
				snapshot:   snapshot,
			})
		}
	}
	// These durable records also embed SessionRecord or
	// TargetRuntimeSettings. Convert all copies before committing the new
	// incompatible schema revision.
	for _, record := range []struct {
		table, idColumn, sessionColumn, jsonColumn string
		sessionPaths, snapshotPaths                []string
	}{
		{
			"session_moves", "operation_id", "session_id", "operation_json",
			[]string{"/recovery_session", "/workspace_transfer/source"},
			[]string{
				"/recovery_session/target_runtime/container_settings",
				"/workspace_transfer/source/target_runtime/container_settings",
				"/prepared_destination/runtime/container_settings",
			},
		},
		{
			"retained_move_sources", "operation_id", "session_id", "source_json",
			[]string{""},
			[]string{"/target_runtime/container_settings"},
		},
		{
			"environments", "environment_id", "owner_session_id", "placement_json",
			nil,
			[]string{
				"/runtime/container_settings",
				"/prepared_destination/destination/runtime/container_settings",
			},
		},
		{
			"environment_workers", "lease_id", "worker_session_id", "runtime_json",
			nil,
			[]string{"/container_settings"},
		},
	} {
		type jsonRow struct{ recordID, sessionID, json string }
		rows, err := valuesQueryMap(tx, fmt.Sprintf("SELECT %s, %s, %s FROM %s WHERE %s IS NOT NULL",
			record.idColumn, record.sessionColumn, record.jsonColumn, record.table, record.jsonColumn), nil,
			func(rows *sql.Rows) (jsonRow, error) {
				var row jsonRow
				err := rows.Scan(&row.recordID, &row.sessionID, &row.json)
				return row, err
			})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			value, err := containerSizeDecode([]byte(row.json))
			if err != nil {
				return nil, fmt.Errorf("read %s row %s for container size conversion: %w", record.table, row.recordID, err)
			}
			var details []any
			if record.table == "session_moves" {
				var cpus, memory *string
				object, _ := value.(map[string]any)
				if recovery, ok := object["recovery_session"]; !ok || recovery == nil {
					if _, err := valuesOptional(tx.QueryRow("SELECT container_cpus,container_memory FROM sessions WHERE session_id=?1", row.sessionID).
						Scan(&cpus, &memory)); err != nil {
						return nil, err
					}
				}
				if err := rewriteMoveSource(value, cpus, memory, &details); err != nil {
					return nil, err
				}
			}
			if err := rewriteEmbeddedSizes(value, record.sessionPaths, record.snapshotPaths, &details); err != nil {
				return nil, fmt.Errorf("convert container sizes in %s row %s: %w", record.table, row.recordID, err)
			}
			if len(details) > 0 {
				encoded, err := databaseMarshalJSON(value)
				if err != nil {
					return nil, err
				}
				if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=?2 WHERE %s=?1", record.table, record.jsonColumn, record.idColumn),
					row.recordID, string(encoded)); err != nil {
					return nil, err
				}
				changes = append(changes, conversion{
					table:     record.table,
					recordID:  row.recordID,
					sessionID: row.sessionID,
					snapshot:  details,
				})
			}
		}
	}
	if _, err := tx.Exec(`ALTER TABLE sessions DROP COLUMN container_cpus;
        ALTER TABLE sessions DROP COLUMN container_memory;
        UPDATE schema_compatibility SET minimum_compatible_version=132 WHERE singleton=1;
        INSERT INTO schema_migrations(version,applied_at) VALUES(132,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
        PRAGMA user_version=132;`); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return changes, nil
}

// Report logs each conversion migrate made.
func Report(changes []conversion) {
	for _, change := range changes {
		attrs := []any{"table", change.table, "record_id", change.recordID, "session_id", change.sessionID,
			"old_cpus", containerSizeDebugOption(change.cpus), "old_memory", containerSizeDebugOption(change.memory)}
		if allocation, ok := change.allocation.(core.SessionResourceAllocationContainer); ok {
			attrs = append(attrs, "cpus", allocation.Cpus, "memory_bytes", allocation.MemoryBytes)
		}
		slog.Warn("converted or dropped legacy container size overrides", attrs...)
	}
}

// containerSizeDebugOption is an Option<String> as Rust's Debug writes it.
func containerSizeDebugOption(value *string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + core.RustDebugString(*value) + ")"
}

type EnvironmentPhase string

const EnvironmentPhaseActive EnvironmentPhase = "active"

const EnvironmentPhaseRetiring EnvironmentPhase = "retiring"

const EnvironmentPhaseReclaimed EnvironmentPhase = "reclaimed"

func environmentPhaseFromStored(value string) (EnvironmentPhase, error) {
	switch phase := EnvironmentPhase(value); phase {
	case EnvironmentPhaseActive, EnvironmentPhaseRetiring, EnvironmentPhaseReclaimed:
		return phase, nil
	}
	return "", fmt.Errorf("unknown environment phase %q", value)
}

type EnvironmentPlacement struct {
	Target core.TargetLocator
	// MachineID is the machine recorded on the lease row of Target. Stored
	// in the column, never in the placement JSON.
	MachineID          *core.MachineID
	TargetTemplateID   string
	Runtime            *core.TargetRuntimeSettings
	ManagedWorktree    *core.ManagedWorktree
	ProjectDirectory   *string
	ContainerWorkspace *string
	BuildCache         *core.SessionBuildCache
	// Repositories is nil when unknown; a non-nil empty slice is a project
	// with no repositories.
	Repositories        *[]string
	BundleID            string
	PreparedDestination *EnvironmentPreparedDestination
}

func (p EnvironmentPlacement) MarshalJSON() ([]byte, error) {
	return databaseMarshalJSON(environmentPlacementJSON{
		TargetTemplateID:    p.TargetTemplateID,
		Runtime:             p.Runtime,
		ManagedWorktree:     p.ManagedWorktree,
		ProjectDirectory:    optionalPathSerialize(p.ProjectDirectory),
		ContainerWorkspace:  optionalPathSerialize(p.ContainerWorkspace),
		BuildCache:          p.BuildCache,
		Repositories:        p.Repositories,
		BundleID:            p.BundleID,
		PreparedDestination: p.PreparedDestination,
	})
}

func (p *EnvironmentPlacement) UnmarshalJSON(data []byte) error {
	if err := databaseCheckFields(data, true,
		[]string{"target_template_id", "runtime", "managed_worktree", "project_directory",
			"container_workspace", "build_cache", "repositories", "bundle_id", "prepared_destination"},
		[]string{"target_template_id", "project_directory", "container_workspace", "bundle_id"}); err != nil {
		return err
	}
	var wire struct {
		environmentPlacementJSON
		ProjectDirectory   *[]uint8 `json:"project_directory"`
		ContainerWorkspace *[]uint8 `json:"container_workspace"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*p = EnvironmentPlacement{
		TargetTemplateID:    wire.TargetTemplateID,
		Runtime:             wire.Runtime,
		ManagedWorktree:     wire.ManagedWorktree,
		ProjectDirectory:    optionalPathDeserialize(wire.ProjectDirectory),
		ContainerWorkspace:  optionalPathDeserialize(wire.ContainerWorkspace),
		BuildCache:          wire.BuildCache,
		Repositories:        wire.Repositories,
		BundleID:            wire.BundleID,
		PreparedDestination: wire.PreparedDestination,
	}
	return nil
}

type environmentPlacementJSON struct {
	TargetTemplateID    string                          `json:"target_template_id"`
	Runtime             *core.TargetRuntimeSettings     `json:"runtime"`
	ManagedWorktree     *core.ManagedWorktree           `json:"managed_worktree"`
	ProjectDirectory    any                             `json:"project_directory"`
	ContainerWorkspace  any                             `json:"container_workspace"`
	BuildCache          *core.SessionBuildCache         `json:"build_cache"`
	Repositories        *[]string                       `json:"repositories"`
	BundleID            string                          `json:"bundle_id"`
	PreparedDestination *EnvironmentPreparedDestination `json:"prepared_destination,omitempty"`
}

type EnvironmentPreparedDestination struct {
	OperationID string                       `json:"operation_id"`
	Destination core.PreparedMoveDestination `json:"destination"`
}

// UnmarshalJSON requires both members and denies unknown ones, as serde does.
func (d *EnvironmentPreparedDestination) UnmarshalJSON(data []byte) error {
	fields := []string{"operation_id", "destination"}
	if err := databaseCheckFields(data, true, fields, fields); err != nil {
		return err
	}
	type plain EnvironmentPreparedDestination
	return json.Unmarshal(data, (*plain)(d))
}

type EnvironmentRecord struct {
	ID             string
	OwnerSessionID string
	Phase          EnvironmentPhase
	Placement      EnvironmentPlacement
}

type EnvironmentWorker struct {
	leaseID          string
	SessionID        string
	Target           core.TargetLocator
	TargetTemplateID string
	Runtime          *core.TargetRuntimeSettings
	// MachineID is the machine recorded on this lease; nil when unknown.
	MachineID *core.MachineID
}

// environmentRowValues scans one row's first n columns as rusqlite's Row
// holds them: a NULL column is nil.
func environmentRowValues(scan func(dest ...any) error, n int) ([]any, error) {
	values := make([]any, n)
	pointers := make([]any, n)
	for i := range values {
		pointers[i] = &values[i]
	}
	if err := scan(pointers...); err != nil {
		return nil, err
	}
	return values, nil
}

// readEnvironmentBeforeMachineID is readEnvironment for the migrations
// before revision 161, whose environment_workers has no machine_id column.
func readEnvironmentBeforeMachineID(connection Queryer, id string) (*EnvironmentRecord, error) {
	return readEnvironmentWith(connection, id, "NULL")
}

// environmentWorkersDataRoot is the environment_workers data_root column, or
// NULL in a store from before revision 163.
func environmentWorkersDataRoot(connection Queryer, column string) (string, error) {
	present, err := tableHasColumn(connection, "environment_workers", "data_root")
	if err != nil {
		return "", err
	}
	if present {
		return column, nil
	}
	return "NULL", nil
}

func readEnvironmentWith(connection Queryer, id, machineColumn string) (*EnvironmentRecord, error) {
	extra, err := environmentWorkersDataRoot(connection, "data_root")
	if err != nil {
		return nil, err
	}
	var owner, phase, text string
	var lease *string
	err = connection.QueryRow("SELECT owner_session_id,phase,placement_json,target_lease_id FROM environments WHERE environment_id=?1", id).
		Scan(&owner, &phase, &text, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var placement EnvironmentPlacement
	if err := json.Unmarshal([]byte(text), &placement); err != nil {
		return nil, fmt.Errorf("read environment placement: %w", err)
	}
	if lease != nil {
		row, err := environmentRowValues(connection.QueryRow("SELECT worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,"+extra+","+machineColumn+" FROM environment_workers WHERE lease_id=?1", *lease).Scan, 11)
		if err != nil {
			return nil, err
		}
		workerSessionID, err := sqlRowText(row, 0)
		if err != nil {
			return nil, err
		}
		if placement.Target, err = decodeTarget(row, 1, workerSessionID); err != nil {
			return nil, err
		}
		if placement.MachineID, err = decodeMachine(row, 10); err != nil {
			return nil, err
		}
	}
	stored, err := environmentPhaseFromStored(phase)
	if err != nil {
		return nil, err
	}
	return &EnvironmentRecord{ID: id, OwnerSessionID: owner, Phase: stored, Placement: placement}, nil
}

// environmentOptionalString is a query_row(...).optional() of one nullable
// text column: nil for no row or NULL.
func environmentOptionalString(connection Queryer, query string, args ...any) (*string, error) {
	var value *string
	err := connection.QueryRow(query, args...).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return value, err
}

// environmentColumnText is a TEXT column of a row scanned by
// environmentRowValues.
func environmentColumnText(row []any, index int, name string) (string, error) {
	text, ok := row[index].(string)
	if !ok {
		return "", fmt.Errorf("Invalid column type %T at index: %d, name: %s", row[index], index, name)
	}
	return text, nil
}

func readEnvironmentWorkersWith(connection Queryer, environmentID, machineColumn string) ([]EnvironmentWorker, error) {
	extra, err := environmentWorkersDataRoot(connection, "data_root")
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query("SELECT worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,"+extra+",target_template_id,runtime_json,lease_id,"+machineColumn+" FROM environment_workers WHERE environment_id=?1 ORDER BY worker_session_id,lease_id", environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	workers := []EnvironmentWorker{}
	for rows.Next() {
		row, err := environmentRowValues(rows.Scan, 14)
		if err != nil {
			return nil, err
		}
		sessionID, err := environmentColumnText(row, 0, "worker_session_id")
		if err != nil {
			return nil, err
		}
		target, err := decodeTarget(row, 1, sessionID)
		if err != nil {
			return nil, err
		}
		templateID, err := environmentColumnText(row, 10, "target_template_id")
		if err != nil {
			return nil, err
		}
		leaseID, err := environmentColumnText(row, 12, "lease_id")
		if err != nil {
			return nil, err
		}
		machineID, err := decodeMachine(row, 13)
		if err != nil {
			return nil, err
		}
		worker := EnvironmentWorker{
			leaseID:          leaseID,
			SessionID:        sessionID,
			Target:           target,
			TargetTemplateID: templateID,
			MachineID:        machineID,
		}
		if row[11] != nil {
			runtime, err := environmentColumnText(row, 11, "runtime_json")
			if err != nil {
				return nil, err
			}
			var settings core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(runtime), &settings); err != nil {
				return nil, fmt.Errorf("read environment worker access: %w", err)
			}
			worker.Runtime = &settings
		}
		workers = append(workers, worker)
	}
	return workers, rows.Err()
}

// workerLease is the lease an existing worker row already holds for target,
// or a new id.
func workerLease(transaction *Transaction, environmentID, sessionID string, target core.TargetLocator) (string, error) {
	// Also run by the revision-122 backfill, before `machine_id` exists.
	workers, err := readEnvironmentWorkersWith(transaction, environmentID, "NULL")
	if err != nil {
		return "", err
	}
	for _, worker := range workers {
		if worker.SessionID == sessionID && worker.Target.SameResource(target) {
			return worker.leaseID, nil
		}
	}
	return core.NewSessionID()
}

// pointEnvironmentAtLease publishes the environment's lease for target, when
// this transaction owns it.
func pointEnvironmentAtLease(transaction *Transaction, environmentID, sessionID, lease string) error {
	owner, err := environmentOptionalString(transaction, "SELECT owner_session_id FROM environments WHERE environment_id=?1", environmentID)
	if err != nil {
		return err
	}
	if owner != nil && *owner == sessionID {
		if _, err := transaction.Exec("UPDATE environments SET target_lease_id=?2 WHERE environment_id=?1", environmentID, lease); err != nil {
			return err
		}
	}
	return nil
}

func workerRuntimeJSON(runtime *core.TargetRuntimeSettings) (*string, error) {
	if runtime == nil {
		return nil, nil
	}
	encoded, err := databaseMarshalJSON(runtime)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	return &text, nil
}

// storeWorkerBeforeMachineID is storeWorker as it was before revision 161
// added `machine_id`. The environment backfills of revision 122 run against
// that schema, so they cannot name the column.
func storeWorkerBeforeMachineID(
	transaction *Transaction,
	environmentID, sessionID, targetTemplateID string,
	runtime *core.TargetRuntimeSettings,
	target core.TargetLocator,
) (string, error) {
	lease, err := workerLease(transaction, environmentID, sessionID, target)
	if err != nil {
		return "", err
	}
	fields, err := storedTargetValues(target)
	if err != nil {
		return "", err
	}
	runtimeJSON, err := workerRuntimeJSON(runtime)
	if err != nil {
		return "", err
	}
	if _, err := transaction.Exec("INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,target_template_id,runtime_json,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13) ON CONFLICT(lease_id) DO UPDATE SET address=excluded.address,workspace_storage=excluded.workspace_storage,runtime_json=coalesce(environment_workers.runtime_json,excluded.runtime_json)",
		lease, environmentID, sessionID, targetTemplateID, runtimeJSON, fields.Kind, fields.Host, fields.Resource,
		fields.Address, fields.Workspace, fields.WorkerID, fields.WorkspaceStorage, fields.BorrowedFrom); err != nil {
		return "", err
	}
	if err := pointEnvironmentAtLease(transaction, environmentID, sessionID, lease); err != nil {
		return "", err
	}
	return lease, nil
}

// insertEnvironment records a new active environment owned by owner.
func insertEnvironment(connection Queryer, id, owner string, placement *EnvironmentPlacement) error {
	encoded, err := databaseMarshalJSON(placement)
	if err != nil {
		return err
	}
	_, err = connection.Exec("INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES (?1,?2,'active',?3)",
		id, owner, string(encoded))
	return err
}

// environmentParents is every recorded sub-agent's parent, by child.
func environmentParents(connection Queryer) (map[string]string, error) {
	rows, err := connection.Query("SELECT child_session_id,parent_session_id FROM subagent_sessions")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parents := map[string]string{}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		parents[child] = parent
	}
	return parents, rows.Err()
}

// backfillEnvironments: migration uses the existing target decoder,
// including targets whose harness is no longer supported. Physical ownership
// must not depend on that parser.
func backfillEnvironments(transaction *Transaction) error {
	targets, err := readTargets(transaction, nil)
	if err != nil {
		return err
	}
	parents, err := environmentParents(transaction)
	if err != nil {
		return err
	}
	records, err := environmentSessionPlacements(transaction, targets)
	if err != nil {
		return err
	}
	ids := slices.Sorted(maps.Keys(records))
	owners := map[string]string{}
	for _, id := range ids {
		owner := id
		visited := map[string]struct{}{}
		for {
			parent, ok := parents[owner]
			if !ok {
				break
			}
			if _, repeated := visited[owner]; repeated {
				return errors.New("cyclic environment ownership in stored sub-agents")
			}
			visited[owner] = struct{}{}
			owner = parent
		}
		if _, ok := records[owner]; !ok {
			return fmt.Errorf("environment owner %s has no recorded placement", owner)
		}
		owners[id] = owner
	}
	distinctOwners := map[string]struct{}{}
	for _, owner := range owners {
		distinctOwners[owner] = struct{}{}
	}
	environmentIDs := map[string]string{}
	for _, owner := range slices.Sorted(maps.Keys(distinctOwners)) {
		id, err := core.NewSessionID()
		if err != nil {
			return err
		}
		placement := records[owner]
		if err := insertEnvironment(transaction, id, owner, &placement); err != nil {
			return err
		}
		environmentIDs[owner] = id
	}
	for _, worker := range ids {
		placement := records[worker]
		id := environmentIDs[owners[worker]]
		if _, err := transaction.Exec("INSERT INTO environment_bindings(session_id,environment_id) VALUES (?1,?2)", worker, id); err != nil {
			return err
		}
		if placement.Target != nil {
			if _, err := storeWorkerBeforeMachineID(transaction, id, worker, placement.TargetTemplateID, placement.Runtime, placement.Target); err != nil {
				return err
			}
		}
	}
	_, err = transaction.Exec("INSERT OR IGNORE INTO environment_reports SELECT b.environment_id,h.child_session_id,h.report_dir FROM subagent_handbacks h JOIN environment_bindings b ON b.session_id=h.child_session_id WHERE h.report_dir IS NOT NULL")
	return err
}

// environmentSessionPlacements is each stored session's physical placement,
// read the way backfillEnvironments needs it.
func environmentSessionPlacements(transaction *Transaction, targets map[string]core.TargetLocator) (map[string]EnvironmentPlacement, error) {
	rows, err := transaction.Query("SELECT s.session_id,s.target_template_id,s.target_runtime_json,s.managed_worktree,s.project_directory,s.container_workspace,s.build_cache_json,s.project_json,c.bundle_id FROM sessions s JOIN session_contexts c USING(session_id)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := map[string]EnvironmentPlacement{}
	for rows.Next() {
		var id, templateID, bundleID string
		var runtime, worktree, containerWorkspace, cache, project *string
		var projectDirectory any
		if err := rows.Scan(&id, &templateID, &runtime, &worktree, &projectDirectory, &containerWorkspace, &cache, &project, &bundleID); err != nil {
			return nil, err
		}
		placement := EnvironmentPlacement{TargetTemplateID: templateID, BundleID: bundleID}
		if target, ok := targets[id]; ok {
			placement.Target = target
		}
		if runtime != nil {
			var settings core.TargetRuntimeSettings
			if err := json.Unmarshal([]byte(*runtime), &settings); err != nil {
				return nil, err
			}
			placement.Runtime = &settings
		}
		if worktree != nil {
			var managed core.ManagedWorktree
			if err := json.Unmarshal([]byte(*worktree), &managed); err != nil {
				return nil, err
			}
			placement.ManagedWorktree = &managed
		}
		blob, present, err := blobOrNull(projectDirectory)
		if err != nil {
			return nil, err
		}
		if present {
			path := blobToPath(blob)
			placement.ProjectDirectory = &path
		}
		placement.ContainerWorkspace = containerWorkspace
		if cache != nil {
			var buildCache core.SessionBuildCache
			if err := json.Unmarshal([]byte(*cache), &buildCache); err != nil {
				return nil, err
			}
			placement.BuildCache = &buildCache
		}
		if project != nil {
			value, err := jsonvalue.Parse([]byte(*project))
			if err != nil {
				return nil, err
			}
			placement.Repositories = projectRepositories(value)
		}
		records[id] = placement
	}
	return records, rows.Err()
}

// optionalPathSerialize keeps the existing database path encoding instead of
// forcing user paths into JSON strings. On Unix this preserves arbitrary
// bytes; Windows uses UTF-16. The bytes are a JSON array of numbers, as serde
// writes a Vec<u8>.
func optionalPathSerialize(path *string) any {
	if path == nil {
		return nil
	}
	blob := pathToBlob(*path)
	numbers := make([]uint16, len(blob))
	for i, b := range blob {
		numbers[i] = uint16(b)
	}
	return numbers
}

// optionalPathDeserialize reads optionalPathSerialize's form.
func optionalPathDeserialize(blob *[]uint8) *string {
	if blob == nil {
		return nil
	}
	path := blobToPath(*blob)
	return &path
}

// jsonValueGet is serde_json's Value::get with a key: a member of an object,
// absent for anything else.
func jsonValueGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// jsonValueDecode is serde_json::from_value into target.
func jsonValueDecode(value any, target any) error {
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

// jsonValueKind is serde's description of a JSON value in an invalid-type
// error.
func jsonValueKind(value any) string {
	switch value := value.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprintf("boolean `%t`", value)
	case int64:
		return fmt.Sprintf("integer `%d`", value)
	case uint64:
		return fmt.Sprintf("integer `%d`", value)
	case float64:
		return fmt.Sprintf("floating point `%v`", value)
	case string:
		return fmt.Sprintf("string %q", value)
	case []any:
		return "sequence"
	}
	return "map"
}

// historicalPlacement reads the physical fields from an old saved
// SessionRecord, a JSON value in github.com/BrokkAi/acp-go/jsonvalue form.
// Harness parsing must not erase an independently persisted Move source
// during upgrade.
func historicalPlacement(value any) (EnvironmentPlacement, error) {
	metadata := jsonvalue.Object{}
	for _, key := range []string{"target_template_id", "managed_worktree", "build_cache", "bundle_id"} {
		member, ok := jsonValueGet(value, key)
		if !ok {
			if key == "target_template_id" || key == "bundle_id" {
				member = ""
			} else {
				member = nil
			}
		}
		metadata.Set(key, member)
	}
	project, _ := jsonValueGet(value, "project")
	if repositories := projectRepositories(project); repositories != nil {
		list := make([]any, len(*repositories))
		for i, repository := range *repositories {
			list[i] = repository
		}
		metadata.Set("repositories", list)
	} else {
		metadata.Set("repositories", nil)
	}
	runtime, _ := jsonValueGet(value, "target_runtime")
	metadata.Set("runtime", runtime)
	for _, key := range []string{"project_directory", "container_workspace"} {
		member, _ := jsonValueGet(value, key)
		switch path := member.(type) {
		case nil:
			metadata.Set(key, nil)
		case string:
			blob := pathToBlob(path)
			numbers := make([]any, len(blob))
			for i, b := range blob {
				numbers[i] = int64(b)
			}
			metadata.Set(key, numbers)
		default:
			return EnvironmentPlacement{}, fmt.Errorf("invalid type: %s, expected path string", jsonValueKind(member))
		}
	}
	var placement EnvironmentPlacement
	if err := jsonValueDecode(metadata, &placement); err != nil {
		return EnvironmentPlacement{}, err
	}
	if target, ok := jsonValueGet(value, "target"); ok && target != nil {
		encoded, err := jsonvalue.Marshal(target)
		if err != nil {
			return EnvironmentPlacement{}, err
		}
		if placement.Target, err = core.UnmarshalTargetLocator(encoded); err != nil {
			return EnvironmentPlacement{}, err
		}
	}
	return placement, nil
}

func registerHistoricalEnvironment(transaction *Transaction, owner string, placement EnvironmentPlacement) (string, error) {
	ids, err := committedStrings(transaction, "SELECT environment_id FROM environments WHERE owner_session_id=?1 ORDER BY rowid", owner)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		candidate, err := readEnvironmentBeforeMachineID(transaction, id)
		if err != nil {
			return "", err
		}
		if candidate == nil {
			return "", errors.New("historical environment disappeared")
		}
		var sameTarget bool
		if left, right := candidate.Placement.Target, placement.Target; left != nil && right != nil {
			sameTarget = left.SameResource(right)
		} else {
			sameTarget = left == nil && right == nil
		}
		var sameCheckout bool
		if left, right := candidate.Placement.ManagedWorktree, placement.ManagedWorktree; left != nil && right != nil {
			sameCheckout = left.WorktreeRoot == right.WorktreeRoot && left.Target.SameLocation(right.Target)
		} else {
			sameCheckout = left == nil && right == nil
		}
		if sameTarget && sameCheckout {
			return id, nil
		}
	}
	id, err := core.NewSessionID()
	if err != nil {
		return "", err
	}
	if err := insertEnvironment(transaction, id, owner, &placement); err != nil {
		return "", err
	}
	if placement.Target != nil {
		if _, err := storeWorkerBeforeMachineID(transaction, id, owner, placement.TargetTemplateID, placement.Runtime, placement.Target); err != nil {
			return "", err
		}
	}
	return id, nil
}

// environmentTextRows collects rows of text columns, as Rust collects a
// query_map before reading anything else on the connection.
func environmentTextRows(connection Queryer, columns int, query string, args ...any) ([][]string, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var collected [][]string
	for rows.Next() {
		values := make([]string, columns)
		pointers := make([]any, columns)
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		collected = append(collected, values)
	}
	return collected, rows.Err()
}

func backfillMoveEnvironments(transaction *Transaction) error {
	retained, err := environmentTextRows(transaction, 3, "SELECT operation_id,session_id,source_json FROM retained_move_sources")
	if err != nil {
		return err
	}
	for _, source := range retained {
		operation, owner, text := source[0], source[1], source[2]
		value, err := jsonvalue.Parse([]byte(text))
		if err != nil {
			return err
		}
		placement, err := historicalPlacement(value)
		if err != nil {
			return err
		}
		id, err := registerHistoricalEnvironment(transaction, owner, placement)
		if err != nil {
			return err
		}
		if _, err := transaction.Exec("UPDATE retained_move_sources SET environment_id=?2 WHERE operation_id=?1", operation, id); err != nil {
			return err
		}
	}
	moves, err := environmentTextRows(transaction, 2, "SELECT session_id,operation_json FROM session_moves")
	if err != nil {
		return err
	}
	for _, move := range moves {
		owner, text := move[0], move[1]
		value, err := jsonvalue.Parse([]byte(text))
		if err != nil {
			return err
		}
		if prepared, ok := jsonValueGet(value, "prepared_destination"); ok && prepared != nil {
			var destination core.PreparedMoveDestination
			if err := jsonValueDecode(prepared, &destination); err != nil {
				return err
			}
			if adopted, ok := destination.State.(core.PreparedDestinationStateAdopted); ok {
				runtime := destination.Runtime
				if _, err := registerHistoricalEnvironment(transaction, owner, EnvironmentPlacement{
					Target:  adopted.Target,
					Runtime: &runtime,
				}); err != nil {
					return err
				}
			} else if destination.OwnsResource() {
				member, _ := jsonValueGet(value, "operation_id")
				operationID, ok := member.(string)
				if !ok {
					return errors.New("prepared Move has no operation ID")
				}
				placement := EnvironmentPlacement{PreparedDestination: &EnvironmentPreparedDestination{
					OperationID: operationID,
					Destination: destination,
				}}
				id, err := core.NewSessionID()
				if err != nil {
					return err
				}
				if err := insertEnvironment(transaction, id, owner, &placement); err != nil {
					return err
				}
			}
		}
		// serde_json's pointer finds a member even when it is null; only an
		// absent one falls back to the recovery snapshot.
		var source any
		found := false
		if transfer, ok := jsonValueGet(value, "workspace_transfer"); ok {
			source, found = jsonValueGet(transfer, "source")
		}
		if !found {
			if recovery, ok := jsonValueGet(value, "recovery_session"); ok && recovery != nil {
				source, found = recovery, true
			}
		}
		var id string
		if found {
			placement, err := historicalPlacement(source)
			if err != nil {
				return err
			}
			if id, err = registerHistoricalEnvironment(transaction, owner, placement); err != nil {
				return err
			}
		} else if err := transaction.QueryRow("SELECT environment_id FROM environment_bindings WHERE session_id=?1", owner).Scan(&id); err != nil {
			return err
		}
		if _, err := transaction.Exec("UPDATE session_moves SET source_environment_id=?2 WHERE session_id=?1", owner, id); err != nil {
			return err
		}
	}
	return nil
}

// projectRepositories reads a stored project's repository destinations from
// a jsonvalue-form value; nil when any is missing or unsafe.
func projectRepositories(value any) *[]string {
	bundle, ok := jsonValueGet(value, "bundle")
	if !ok {
		return nil
	}
	member, ok := jsonValueGet(bundle, "repositories")
	if !ok {
		return nil
	}
	list, ok := member.([]any)
	if !ok {
		return nil
	}
	repositories := make([]string, 0, len(list))
	for _, repository := range list {
		destination, ok := jsonValueGet(repository, "destination")
		if !ok {
			return nil
		}
		path, ok := destination.(string)
		if !ok {
			return nil
		}
		if core.ValidateRelativeDestination(path) != nil {
			return nil
		}
		repositories = append(repositories, path)
	}
	return &repositories
}

// eventsSerdeText is serde_json::to_string over encoding/json's output:
// the same JSON without Go's HTML escapes (`<`, `>`, `&`, U+2028 and U+2029
// stay as written), so stored bodies match the ones Rust writes.
func eventsSerdeText(data []byte, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if !bytes.Contains(data, []byte(`\u`)) {
		return string(data), nil
	}
	output := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			output = append(output, c)
			continue
		}
		switch c {
		case '"':
			inString = false
			output = append(output, c)
		case '\\':
			if i+5 < len(data) && data[i+1] == 'u' {
				replacement := ""
				switch string(data[i+2 : i+6]) {
				case "003c":
					replacement = "<"
				case "003e":
					replacement = ">"
				case "0026":
					replacement = "&"
				case "2028":
					replacement = " "
				case "2029":
					replacement = " "
				}
				if replacement != "" {
					output = append(output, replacement...)
					i += 5
					continue
				}
			}
			output = append(output, c, data[i+1])
			i++
		default:
			output = append(output, c)
		}
	}
	return string(output), nil
}

type eventsMember struct {
	key   string
	value json.RawMessage
}

// eventsObject reads a JSON object's members in order. A repeated key keeps
// its first position and its last value, as indexmap's insert does.
func eventsObject(data []byte) ([]eventsMember, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return nil, fmt.Errorf("expected a JSON object, found %s", data)
	}
	members := []eventsMember{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("expected an object key, found %v", token)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		members = eventsSet(members, key, value)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return members, nil
}

// eventsSet is serde_json's `object[key] = value`: an existing member keeps
// its position, a new one goes last.
func eventsSet(members []eventsMember, key string, value json.RawMessage) []eventsMember {
	for i := range members {
		if members[i].key == key {
			members[i].value = value
			return members
		}
	}
	return append(members, eventsMember{key: key, value: value})
}

// eventsGet is serde_json's `object[key]`: the member's value, or null.
func eventsGet(members []eventsMember, key string) json.RawMessage {
	for _, member := range members {
		if member.key == key {
			return member.value
		}
	}
	return json.RawMessage("null")
}

// eventsObjectJSON writes the members as compact JSON, in order.
func eventsObjectJSON(members []eventsMember) ([]byte, error) {
	var output bytes.Buffer
	output.WriteByte('{')
	for i, member := range members {
		if i > 0 {
			output.WriteByte(',')
		}
		key, err := eventsSerdeText(json.Marshal(member.key))
		if err != nil {
			return nil, err
		}
		output.WriteString(key)
		output.WriteByte(':')
		if err := json.Compact(&output, member.value); err != nil {
			return nil, err
		}
	}
	output.WriteByte('}')
	return output.Bytes(), nil
}

// eventsChild is serde_json's IndexMut on `object[key]` for a nested
// object: null (or a missing member) becomes an empty object.
func eventsChild(members []eventsMember, key string) ([]eventsMember, error) {
	value := eventsGet(members, key)
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return []eventsMember{}, nil
	}
	return eventsObject(value)
}

// migrateEventOutcomes upgrades bodies in place: sequence identity and the
// AUTOINCREMENT frontier stay unchanged.
func migrateEventOutcomes(tx *Transaction) error {
	rows, err := tx.Query("SELECT seq, body FROM api_events WHERE json_extract(body, '$.type') IN ('error', 'turn_ended')")
	if err != nil {
		return err
	}
	type stored struct {
		seq  uint64
		body string
	}
	var bodies []stored
	for rows.Next() {
		var row stored
		if err := rows.Scan(&row.seq, &row.body); err != nil {
			rows.Close()
			return err
		}
		bodies = append(bodies, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range bodies {
		value, err := eventsObject([]byte(row.body))
		if err != nil {
			return err
		}
		var kind string
		isError := json.Unmarshal(eventsGet(value, "type"), &kind) == nil && kind == "error"
		data, err := eventsChild(value, "data")
		if err != nil {
			return err
		}
		if isError {
			value = eventsSet(value, "type", json.RawMessage(`"legacy_notice"`))
			data = eventsSet(data, "original_type", json.RawMessage(`"error"`))
		} else {
			var turn core.MaterializedTurnOutcome
			if err := json.Unmarshal(eventsGet(data, "turn"), &turn); err != nil {
				return err
			}
			outcome, err := eventsSerdeText(json.Marshal(core.ApiTurnOutcomeFrom(&turn)))
			if err != nil {
				return err
			}
			data = eventsSet(data, "turn", json.RawMessage(outcome))
		}
		encodedData, err := eventsObjectJSON(data)
		if err != nil {
			return err
		}
		value = eventsSet(value, "data", encodedData)
		encoded, err := eventsObjectJSON(value)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE api_events SET body = ?2 WHERE seq = ?1", row.seq, string(encoded)); err != nil {
			return err
		}
	}
	return nil
}

type MoveRecoveryOwner = core.MoveRecoveryOwner

// MoveRecoveryOwnerFor is Rust's move_recovery_owner, renamed because the
// type takes the name. False means no owner.
func MoveRecoveryOwnerFor(state *core.SessionState, exactCloseIntent bool) (MoveRecoveryOwner, bool) {
	return core.MoveRecoveryOwnerOf(state, exactCloseIntent)
}

// sqlConversionFailure is rusqlite's FromSqlConversionFailure for a TEXT column.
func sqlConversionFailure(column int, err error) error {
	return fmt.Errorf("Conversion error from type Text at index: %d, %w", column, err)
}

func sqlInvalidColumnType(column int, value any) error {
	return fmt.Errorf("Invalid column type %s at index: %d", sqlRowStorageClass(value), column)
}

func sqlRowOptText(row []any, column int) (*string, error) {
	switch value := row[column].(type) {
	case nil:
		return nil, nil
	case string:
		return &value, nil
	default:
		return nil, sqlInvalidColumnType(column, value)
	}
}

func sqlRowText(row []any, column int) (string, error) {
	text, err := sqlRowOptText(row, column)
	if err != nil {
		return "", err
	}
	if text == nil {
		return "", sqlInvalidColumnType(column, nil)
	}
	return *text, nil
}

// scanSQLRow scans the current row into one any per column.
func scanSQLRow(rows *sql.Rows, columns int) ([]any, error) {
	values := make([]any, columns)
	targets := make([]any, columns)
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, err
	}
	return values, nil
}

// sessionsRootFor is the managed archive directory for the store at dbPath:
// the `sessions/` directory beside the database file, derived from the path
// the store was opened with, as dataDirFrom derives the tool details root.
// SQLite's own name for the database file is absolute and normalized, so it
// never matches the sessions directory writers store when the data
// directory is relative or reached through a symlink.
func sessionsRootFor(dbPath string) string {
	return filepath.Join(dataDirFrom(dbPath), "sessions")
}

// encodeCheckpointArchivePath stores a direct child of sessionsRoot as its
// bare file name so the store resolves it under whatever directory it now
// lives in. Other paths stay absolute. Writers store the raw sessions_dir()
// join, so stripping the prefix lexically is exact.
func encodeCheckpointArchivePath(path, sessionsRoot string) string {
	parent, hasParent := core.HostPathParent(path)
	name, hasName := core.HostPathFileName(path)
	if hasParent && hasName && core.HostPathEqual(parent, sessionsRoot) {
		return name
	}
	return path
}

// relativizeCheckpointArchivePaths is migration 160: rewrite managed
// absolute archive paths to bare file names. The table holds one small row
// per suspended session. Rows outside `sessions/` are left alone.
//
// Writers stored the lexical `sessions_dir()` join, but the store may now be
// opened through another spelling of the same directory (a symlink, `..`).
// A row that misses the lexical match is also compared by canonical parent
// directory, so it is not left absolute while the revision advances. A
// parent that cannot be canonicalized leaves the row unchanged.
func relativizeCheckpointArchivePaths(connection Queryer, sessionsRoot string) error {
	type storedRow struct {
		sessionID string
		stored    string
	}
	rows, err := connection.Query("SELECT session_id, archive_path FROM session_checkpoints")
	if err != nil {
		return err
	}
	var stored []storedRow
	for rows.Next() {
		var row storedRow
		var blob []byte
		if err := rows.Scan(&row.sessionID, &blob); err != nil {
			rows.Close()
			return err
		}
		row.stored = blobToPath(blob)
		stored = append(stored, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	canonicalRoot, rootErr := core.Canonicalize(sessionsRoot)
	// Rows share a parent, so each distinct parent is canonicalized once.
	managedParents := map[string]bool{}
	for _, row := range stored {
		encoded := encodeCheckpointArchivePath(row.stored, sessionsRoot)
		if encoded == row.stored && filepath.IsAbs(row.stored) && rootErr == nil {
			parent, hasParent := core.HostPathParent(row.stored)
			name, hasName := core.HostPathFileName(row.stored)
			if hasParent && hasName {
				managed, seen := managedParents[parent]
				if !seen {
					real, err := core.Canonicalize(parent)
					managed = err == nil && core.HostPathEqual(real, canonicalRoot)
					managedParents[parent] = managed
				}
				if managed {
					encoded = name
				}
			}
		}
		if encoded != row.stored {
			if _, err := connection.Exec("UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
				row.sessionID, pathToBlob(encoded)); err != nil {
				return err
			}
		}
	}
	return nil
}

type storedTargetColumns struct {
	Kind             string
	Host             *string
	Resource         *string
	Address          *string
	Workspace        []byte
	WorkerID         *string
	WorkspaceStorage *string
	BorrowedFrom     *string
	DataRoot         []byte
}

// podmanStorageJSON serializes a Podman workspace locator; an unset one is
// the Rust default, the container layer.
func podmanStorageJSON(storage core.PodmanWorkspaceLocator) (*string, error) {
	if storage == nil {
		storage = core.PodmanWorkspaceLocatorContainerLayer{}
	}
	encoded, err := databaseMarshalJSON(storage)
	if err != nil {
		return nil, err
	}
	text := string(encoded)
	return &text, nil
}

func storedTargetValues(target core.TargetLocator) (storedTargetColumns, error) {
	switch target := target.(type) {
	case core.TargetLocatorLocalBare:
		return storedTargetColumns{Kind: "local-bare", Workspace: pathToBlob(target.WorkerRoot)}, nil
	case core.TargetLocatorLocalPodman:
		storage, err := podmanStorageJSON(target.WorkspaceStorage)
		if err != nil {
			return storedTargetColumns{}, err
		}
		containerID := target.ContainerID
		return storedTargetColumns{Kind: "local-podman", Resource: &containerID, WorkspaceStorage: storage, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorLocalDocker:
		containerID := target.ContainerID
		return storedTargetColumns{Kind: "local-docker", Resource: &containerID, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorSshAppleContainer:
		host, containerID := target.Host, target.ContainerID
		return storedTargetColumns{Kind: "ssh-apple-container", Host: &host, Resource: &containerID, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorSshNitro:
		host, containerID := target.Host, target.ContainerID
		return storedTargetColumns{Kind: "ssh-nitro", Host: &host, Resource: &containerID, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorSshDocker:
		host, containerID := target.Host, target.ContainerID
		return storedTargetColumns{Kind: "ssh-docker", Host: &host, Resource: &containerID, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorAppleContainer:
		containerID := target.ContainerID
		return storedTargetColumns{Kind: "apple-container", Resource: &containerID, BorrowedFrom: target.BorrowedFrom}, nil
	case core.TargetLocatorAwsEc2:
		instanceID := target.InstanceID
		return storedTargetColumns{Kind: "aws-ec2", Resource: &instanceID, Address: target.Address}, nil
	case core.TargetLocatorSshHostBare:
		host := target.Host
		return storedTargetColumns{Kind: "ssh-host-bare", Host: &host, DataRoot: pathToBlob(target.DataRoot)}, nil
	case core.TargetLocatorSshBare:
		host := target.Host
		return storedTargetColumns{Kind: "ssh-bare", Host: &host, Workspace: pathToBlob(target.Workspace), WorkerID: target.WorkerID}, nil
	case core.TargetLocatorSshPodman:
		storage, err := podmanStorageJSON(target.WorkspaceStorage)
		if err != nil {
			return storedTargetColumns{}, err
		}
		host, containerID := target.Host, target.ContainerID
		return storedTargetColumns{Kind: "ssh-podman", Host: &host, Resource: &containerID, WorkspaceStorage: storage, BorrowedFrom: target.BorrowedFrom}, nil
	}
	return storedTargetColumns{}, fmt.Errorf("unknown target locator %T", target)
}

// validateTargetForStore refuses a placement whose stored columns could not
// be read back.
func validateTargetForStore(target core.TargetLocator, sessionID string) error {
	fields, err := storedTargetValues(target)
	if err != nil {
		return err
	}
	if host := fields.Host; host != nil && (strings.TrimSpace(*host) == "" || strings.HasPrefix(*host, "-")) {
		return fmt.Errorf("empty or invalid target host for session %s", sessionID)
	}
	if resource := fields.Resource; resource != nil && strings.TrimSpace(*resource) == "" {
		return fmt.Errorf("empty target resource for session %s", sessionID)
	}
	if fields.Workspace != nil && len(fields.Workspace) == 0 {
		return fmt.Errorf("empty target workspace for session %s", sessionID)
	}
	if hostBare, ok := target.(core.TargetLocatorSshHostBare); ok {
		if err := core.ValidateHostBare(hostBare.DataRoot, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// blobColumn is a byte column's SQL value: NULL for nil.
func blobColumn(value []byte) any {
	if value == nil {
		return nil
	}
	return value
}

func readTargets(connection Queryer, id *string) (map[string]core.TargetLocator, error) {
	predicate := ""
	var arguments []any
	if id != nil {
		predicate = " WHERE session_id=?1"
		arguments = append(arguments, *id)
	}
	extra := "NULL"
	if present, err := tableHasColumn(connection, "session_targets", "data_root"); err != nil {
		return nil, err
	} else if present {
		extra = "data_root"
	}
	rows, err := connection.Query(`SELECT session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, `+extra+`
         FROM session_targets`+predicate, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := map[string]core.TargetLocator{}
	for rows.Next() {
		row, err := scanSQLRow(rows, 10)
		if err != nil {
			return nil, err
		}
		sessionID, err := sqlRowText(row, 0)
		if err != nil {
			return nil, err
		}
		target, err := decodeTarget(row, 1, sessionID)
		if err != nil {
			return nil, err
		}
		targets[sessionID] = target
	}
	return targets, rows.Err()
}

// decodeMachine is the optional machine id in column index.
func decodeMachine(row []any, index int) (*core.MachineID, error) {
	text, err := sqlRowOptText(row, index)
	if err != nil || text == nil {
		return nil, err
	}
	machineID, err := core.NewMachineID(*text)
	if err != nil {
		return nil, sqlConversionFailure(index, err)
	}
	return &machineID, nil
}

// decodeTarget decodes the nine target columns (kind, host, resource_id,
// address, workspace, worker_id, workspace_storage, borrowed_from,
// data_root) that start at column start of a scanned row, for session
// sessionID. row holds the row's column values as scanned (rusqlite's Row);
// a NULL column is nil. Any failure names the session.
func decodeTarget(row []any, start int, sessionID string) (core.TargetLocator, error) {
	target, err := decodeTargetInner(row, start, sessionID)
	if err != nil {
		return nil, sqlConversionFailure(start,
			fmt.Errorf("invalid target for session %s: %w", core.RustDebugString(sessionID), err))
	}
	return target, nil
}

func decodeTargetInner(row []any, start int, sessionID string) (core.TargetLocator, error) {
	kind, err := sqlRowText(row, start)
	if err != nil {
		return nil, err
	}
	host, err := sqlRowOptText(row, start+1)
	if err != nil {
		return nil, err
	}
	resource, err := sqlRowOptText(row, start+2)
	if err != nil {
		return nil, err
	}
	address, err := sqlRowOptText(row, start+3)
	if err != nil {
		return nil, err
	}
	workspaceBlob, present, err := blobOrNull(row[start+4])
	if err != nil {
		return nil, err
	}
	var workspace *string
	if present {
		path := blobToPath(workspaceBlob)
		workspace = &path
	}
	workerID, err := sqlRowOptText(row, start+5)
	if err != nil {
		return nil, err
	}
	storageText, err := sqlRowOptText(row, start+6)
	if err != nil {
		return nil, err
	}
	var workspaceStorage core.PodmanWorkspaceLocator = core.PodmanWorkspaceLocatorContainerLayer{}
	if storageText != nil {
		workspaceStorage, err = core.UnmarshalPodmanWorkspaceLocatorJSON([]byte(*storageText))
		if err != nil {
			return nil, sqlConversionFailure(start+6, err)
		}
	}
	borrowedFrom, err := sqlRowOptText(row, start+7)
	if err != nil {
		return nil, err
	}
	dataRootBlob, dataRootPresent, err := blobOrNull(row[start+8])
	if err != nil {
		return nil, err
	}
	var dataRoot *string
	if dataRootPresent {
		path := blobToPath(dataRootBlob)
		dataRoot = &path
	}
	invalid := sqlConversionFailure(start,
		fmt.Errorf("invalid target columns for session %s, kind %s", core.RustDebugString(sessionID), kind))
	hostPresent, resourcePresent, workspacePresent := host != nil, resource != nil, workspace != nil
	var baseValid bool
	switch kind {
	case "local-bare":
		baseValid = !hostPresent && !resourcePresent && address == nil && workspacePresent && workerID == nil &&
			storageText == nil && borrowedFrom == nil
	case "local-podman":
		baseValid = !hostPresent && resourcePresent && address == nil && !workspacePresent && workerID == nil
	case "local-docker", "apple-container":
		baseValid = !hostPresent && resourcePresent && address == nil && !workspacePresent && workerID == nil &&
			storageText == nil
	case "aws-ec2":
		baseValid = !hostPresent && resourcePresent && !workspacePresent && workerID == nil && storageText == nil &&
			borrowedFrom == nil
	case "ssh-bare":
		baseValid = hostPresent && !resourcePresent && address == nil && workspacePresent && storageText == nil &&
			borrowedFrom == nil
	case "ssh-host-bare":
		baseValid = hostPresent && !resourcePresent && address == nil && !workspacePresent && workerID == nil &&
			storageText == nil && borrowedFrom == nil
	case "ssh-podman":
		baseValid = hostPresent && resourcePresent && address == nil && !workspacePresent && workerID == nil
	case "ssh-docker", "ssh-apple-container", "ssh-nitro":
		baseValid = hostPresent && resourcePresent && address == nil && !workspacePresent && workerID == nil &&
			storageText == nil
	}
	var extraValid bool
	if kind == "ssh-host-bare" {
		extraValid = dataRoot != nil && core.ValidateHostBare(*dataRoot, sessionID) == nil
	} else {
		extraValid = dataRoot == nil
	}
	if !baseValid || !extraValid {
		return nil, invalid
	}
	switch kind {
	case "local-bare":
		return core.TargetLocatorLocalBare{WorkerRoot: *workspace}, nil
	case "local-podman":
		return core.TargetLocatorLocalPodman{BorrowedFrom: borrowedFrom, ContainerID: *resource, WorkspaceStorage: workspaceStorage}, nil
	case "local-docker":
		return core.TargetLocatorLocalDocker{BorrowedFrom: borrowedFrom, ContainerID: *resource}, nil
	case "apple-container":
		return core.TargetLocatorAppleContainer{BorrowedFrom: borrowedFrom, ContainerID: *resource}, nil
	case "aws-ec2":
		return core.TargetLocatorAwsEc2{InstanceID: *resource, Address: address}, nil
	case "ssh-host-bare":
		return core.TargetLocatorSshHostBare{Host: *host, DataRoot: *dataRoot}, nil
	case "ssh-bare":
		return core.TargetLocatorSshBare{Host: *host, Workspace: *workspace, WorkerID: workerID}, nil
	case "ssh-docker":
		return core.TargetLocatorSshDocker{BorrowedFrom: borrowedFrom, Host: *host, ContainerID: *resource}, nil
	case "ssh-apple-container":
		return core.TargetLocatorSshAppleContainer{BorrowedFrom: borrowedFrom, Host: *host, ContainerID: *resource}, nil
	case "ssh-nitro":
		return core.TargetLocatorSshNitro{BorrowedFrom: borrowedFrom, Host: *host, ContainerID: *resource}, nil
	case "ssh-podman":
		return core.TargetLocatorSshPodman{BorrowedFrom: borrowedFrom, Host: *host, ContainerID: *resource, WorkspaceStorage: workspaceStorage}, nil
	}
	return nil, invalid
}

// sqlRowStorageClass names the storage class of a column value scanned into
// an any, as rusqlite's Type does.
func sqlRowStorageClass(value any) string {
	switch value.(type) {
	case nil:
		return "Null"
	case int64:
		return "Integer"
	case float64:
		return "Real"
	case string:
		return "Text"
	case []byte:
		return "Blob"
	}
	return fmt.Sprintf("%T", value)
}

type StoreFenceRecord struct {
	Destination   string  `json:"destination"`
	FencedAt      string  `json:"fenced_at"`
	FencedHost    string  `json:"fenced_host"`
	FencedDataDir string  `json:"fenced_data_dir"`
	Note          *string `json:"note"`
}

// UnmarshalJSON decodes as serde's derive does: every field but the note is
// required.
func (r *StoreFenceRecord) UnmarshalJSON(data []byte) error {
	type plain StoreFenceRecord
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*r = StoreFenceRecord(decoded)
	return nil
}

// MatchesSnapshot matches the source snapshot identity; the optional note is
// informational.
func (r *StoreFenceRecord) MatchesSnapshot(other *StoreFenceRecord) bool {
	return r.Destination == other.Destination && r.FencedAt == other.FencedAt &&
		r.FencedHost == other.FencedHost && core.PathEqual(r.FencedDataDir, other.FencedDataDir)
}

// Refusal is the refusal a daemon or client at currentDataDir on this host
// gets.
func (r *StoreFenceRecord) Refusal(currentDataDir string) core.StoreFenced {
	return core.NewStoreFenced(r.Destination, r.FencedAt, r.FencedHost, r.FencedDataDir, r.Note,
		core.LocalHostName(), currentDataDir)
}

var subagentReportMarkSources = []struct{ table, column string }{
	{"materialized_sessions", "session_id"},
	{"materialized_queued_prompts", "session_id"},
	{"session_turn_usage", "session_id"},
	{"subagent_handbacks", "child_session_id"},
	{"subagent_turn_handbacks", "session_id"},
	{"mailbox_outbox", "target_session_id"},
	{"mailbox_delivery_state", "session_id"},
	{"startup_steps", "session_id"},
}

// subagentReportMarksSQL creates the report marks of revision 191.
//
// One row per sub-agent child holds two counters. `input_seq` moves, in the
// transaction that makes the change, on every write to a row the report
// reconcile reads for that child. `checked_seq` is the `input_seq` at which a
// reconcile last reached a conclusion that rests on stored rows alone. A child
// whose counters differ has changed since it was last checked.
//
// The counters live beside `subagent_sessions`, not in it: the daemon's
// committed-state observer publishes a change of that table as a relation
// change, and a counter that moves on every projected event must not.
func subagentReportMarksSQL() string {
	var sql strings.Builder
	sql.WriteString(`
CREATE TABLE IF NOT EXISTS subagent_report_marks (
    child_session_id TEXT PRIMARY KEY REFERENCES subagent_sessions(child_session_id) ON DELETE CASCADE,
    input_seq INTEGER NOT NULL DEFAULT 1,
    checked_seq INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX IF NOT EXISTS subagent_report_marks_unchecked
    ON subagent_report_marks(child_session_id) WHERE input_seq <> checked_seq;
INSERT OR IGNORE INTO subagent_report_marks(child_session_id) SELECT child_session_id FROM subagent_sessions;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_subagent_sessions_insert
AFTER INSERT ON subagent_sessions BEGIN
    INSERT OR IGNORE INTO subagent_report_marks(child_session_id) VALUES (NEW.child_session_id);
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_subagent_sessions_update
AFTER UPDATE OF record_json, parent_session_id ON subagent_sessions BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = NEW.child_session_id;
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_sessions_update
AFTER UPDATE ON sessions BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id IN (OLD.session_id, NEW.session_id);
END;
`)
	for _, source := range subagentReportMarkSources {
		table, column := source.table, source.column
		fmt.Fprintf(&sql, `
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_insert AFTER INSERT ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = NEW.%[2]s;
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_update AFTER UPDATE ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id IN (OLD.%[2]s, NEW.%[2]s);
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_delete AFTER DELETE ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = OLD.%[2]s;
END;
`, table, column)
	}
	return sql.String()
}

type secureDelete struct {
	connection *Connection
	previous   int64
}

func (s *secureDelete) restore() {
	if _, err := s.connection.Exec(fmt.Sprintf("PRAGMA secure_delete = %d;", s.previous)); err != nil {
		slog.Warn("could not restore the secure_delete setting", "error", err)
	}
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
		slog.Warn("could not truncate the write-ahead log; a reader holds it", "operation", purpose,
			"log_frames", log, "checkpointed_frames", checkpointed)
	}
	return busy == 0, nil
}

// dataDirFrom is the data directory holding dbPath: its parent, or "." for a
// bare file name.
func dataDirFrom(dbPath string) string {
	parent := filepath.Dir(dbPath)
	if parent == "" || parent == dbPath {
		return "."
	}
	return parent
}

type storedTurnOutcome struct {
	semantic   core.ApiTurnOutcome
	rawOutcome core.MaterializedTurnOutcome
}

// MarshalJSON writes the flattened semantic fields, then raw_outcome.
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
	return append(out, '}'), nil
}

func serializeTurnOutcome(turn *core.MaterializedTurnOutcome) (string, error) {
	encoded, err := databaseMarshalJSON(storedTurnOutcome{semantic: core.ApiTurnOutcomeFrom(turn), rawOutcome: *turn})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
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

// pathToBlob is a path's stored form: its bytes on Unix, its UTF-16LE code
// units on Windows, as Rust stores an OsStr.
func pathToBlob(path string) []byte {
	if runtime.GOOS != "windows" {
		return []byte(path)
	}
	wide := utf16.Encode([]rune(path))
	blob := make([]byte, 0, 2*len(wide))
	for _, unit := range wide {
		blob = binary.LittleEndian.AppendUint16(blob, unit)
	}
	return blob
}

// blobToPath reads a path stored by pathToBlob. On Windows a trailing odd
// byte is ignored, as Rust's as_chunks does.
func blobToPath(bytes []byte) string {
	if runtime.GOOS != "windows" {
		return string(bytes)
	}
	wide := make([]uint16, 0, len(bytes)/2)
	for index := 0; index+1 < len(bytes); index += 2 {
		wide = append(wide, binary.LittleEndian.Uint16(bytes[index:]))
	}
	return string(utf16.Decode(wide))
}

// blobOrNull is Rust's ValueRefExt::blob_or_null on a column value scanned
// into an any: false for SQL NULL, the bytes for a BLOB, and rusqlite's
// invalid-type error for any other storage class.
func blobOrNull(value any) ([]byte, bool, error) {
	switch value := value.(type) {
	case nil:
		return nil, false, nil
	case []byte:
		return value, true, nil
	case int64:
		return nil, false, fmt.Errorf("Invalid column type Integer")
	case float64:
		return nil, false, fmt.Errorf("Invalid column type Real")
	case string:
		return nil, false, fmt.Errorf("Invalid column type Text")
	default:
		return nil, false, fmt.Errorf("Invalid column type %T", value)
	}
}

// valuesQueryMap runs query and decodes every row with scan, collecting the
// results: rusqlite's prepare(..).query_map(..).collect(). The rows are
// closed before it returns, so the caller may write on the same connection.
func valuesQueryMap[T any](conn Queryer, query string, args []any, scan func(rows *sql.Rows) (T, error)) ([]T, error) {
	rows, err := conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return valuesScanRows(rows, scan)
}

func valuesScanRows[T any](rows *sql.Rows, scan func(rows *sql.Rows) (T, error)) ([]T, error) {
	var collected []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		collected = append(collected, value)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return collected, nil
}

// valuesOptional is rusqlite's query_row(..).optional(): false without an
// error when the query returned no row.
func valuesOptional(err error) (bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
