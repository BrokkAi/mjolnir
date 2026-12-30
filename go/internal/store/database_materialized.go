// Port of mj-store/src/database/materialized.rs.

package store

import (
	"database/sql"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// LoadMaterializedSession loads a session's whole projection, transcript and
// all.
//
// Crate-private on purpose in Rust. The cost of this call is everything that
// has ever happened in the conversation, and the callers that made that a
// visible problem — the runtime poll and the resume reply — were both outside
// this crate. What they wanted was LoadMaterializedProjectionTail; what they
// reached for was this, because it was public and its name did not say
// otherwise. The remaining caller owns a live projection and genuinely needs
// all of it.
func LoadMaterializedSession(sessionID string) (*core.MaterializedSession, error) {
	return LoadMaterializedSessionFrom(DatabasePath(), sessionID)
}

// ProjectionSupersededError is the failure of a projection write whose
// generation is no longer the durable one.
type ProjectionSupersededError struct {
	SessionID          string
	ExpectedGeneration uint64
	DurableGeneration  uint64
}

func (e *ProjectionSupersededError) Error() string {
	return fmt.Sprintf("projection for %s was superseded (expected generation %d, durable generation %d)",
		e.SessionID, e.ExpectedGeneration, e.DurableGeneration)
}

func generationWith(connection Queryer, sessionID string) (uint64, error) {
	generation, present, err := generationIfPresentWith(connection, sessionID)
	if err != nil {
		return 0, err
	}
	if !present {
		return 0, fmt.Errorf("missing projection for %s", sessionID)
	}
	return generation, nil
}

func generationIfPresentWith(connection Queryer, sessionID string) (uint64, bool, error) {
	var generation uint64
	err := connection.QueryRow("SELECT projection_generation FROM materialized_sessions WHERE session_id=?1", sessionID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return generation, true, nil
}

func checkGeneration(connection Queryer, sessionID string, expected uint64) error {
	durable, err := generationWith(connection, sessionID)
	if err != nil {
		return err
	}
	if durable != expected {
		return &ProjectionSupersededError{SessionID: sessionID, ExpectedGeneration: expected, DurableGeneration: durable}
	}
	return nil
}

func ReadProjectionGeneration(sessionID string) (uint64, error) {
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return 0, err
	}
	defer done()
	return generationWith(tx, sessionID)
}

func ReadProjectionGenerationIfPresent(sessionID string) (uint64, bool, error) {
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return 0, false, err
	}
	defer done()
	return generationIfPresentWith(tx, sessionID)
}

// LoadMaterializedSessionWithGeneration loads a projection and its
// generation from one snapshot. The session is nil when it has none.
func LoadMaterializedSessionWithGeneration(sessionID string) (*core.MaterializedSession, uint64, error) {
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, 0, err
	}
	defer done()
	projection, err := loadMaterializedSessionWith(tx, sessionID)
	if err != nil || projection == nil {
		return nil, 0, err
	}
	generation, err := generationWith(tx, sessionID)
	if err != nil {
		return nil, 0, err
	}
	return projection, generation, nil
}

// AdvanceProjectionGenerationIfFrontier supersedes the projection's
// generation when its frontier is still the one the caller observed. A
// non-nil replaceQueue replaces the queue in the same transaction.
func AdvanceProjectionGenerationIfFrontier(sessionID string, expectedOrdinal uint64, expectedDigest string, replaceQueue *[]core.MaterializedQueuedPrompt) (bool, error) {
	return AdvanceProjectionGenerationIfFrontierWithMirror(sessionID, expectedOrdinal, expectedDigest, replaceQueue, nil, nil)
}

// MirrorMailboxSeed is the mirror mailbox a restore captured and the fields
// ordinal of its cut (Rust's `(&CanonicalMailbox, u64)`).
type MirrorMailboxSeed struct {
	Mailbox *core.CanonicalMailbox
	Ordinal uint64
}

// AdvanceProjectionGenerationIfFrontierWithMirror advances a matching
// restored frontier and reconciles its mirror mail atomically.
func AdvanceProjectionGenerationIfFrontierWithMirror(sessionID string, expectedOrdinal uint64, expectedDigest string, replaceQueue *[]core.MaterializedQueuedPrompt, mirrorMailbox *MirrorMailboxSeed, steering *core.SteeringOperation) (bool, error) {
	var queue *[]core.MaterializedQueuedPrompt
	if replaceQueue != nil {
		cloned := slices.Clone(*replaceQueue)
		queue = &cloned
	}
	var cut *mirrorMailboxCut
	if mirrorMailbox != nil {
		built, err := buildMirrorMailboxCut(mirrorMailbox.Mailbox, mirrorMailbox.Ordinal)
		if err != nil {
			return false, err
		}
		cut = &built
	}
	return submitDatabaseWrite("restore projection frontier with mirror mail", func(connection *Connection) (bool, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		var mirrorCutOrdinal *uint64
		if mirrorMailbox != nil {
			ordinal := mirrorMailbox.Ordinal
			mirrorCutOrdinal = &ordinal
		}
		matched, err := advanceProjectionGenerationIfFrontierWithMirrorCut(tx, sessionID, expectedOrdinal, expectedDigest, queue, mirrorCutOrdinal)
		if err != nil {
			return false, err
		}
		if !matched {
			return false, nil
		}
		if err := writeSessionSteering(tx, sessionID, expectedOrdinal, expectedDigest, steering); err != nil {
			return false, err
		}
		if cut != nil {
			if err := reofferMirrorMailboxEventsInTx(tx, sessionID, cut, false); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return matched, nil
	})
}

func advanceProjectionGenerationIfFrontierWith(tx *Transaction, sessionID string, expectedOrdinal uint64, expectedDigest string, replaceQueue *[]core.MaterializedQueuedPrompt) (bool, error) {
	return advanceProjectionGenerationIfFrontierWithMirrorCut(tx, sessionID, expectedOrdinal, expectedDigest, replaceQueue, nil)
}

func advanceProjectionGenerationIfFrontierWithMirrorCut(tx *Transaction, sessionID string, expectedOrdinal uint64, expectedDigest string, replaceQueue *[]core.MaterializedQueuedPrompt, mirrorCutOrdinal *uint64) (bool, error) {
	result, err := tx.Exec(`UPDATE materialized_sessions SET projection_generation = projection_generation + 1,
         harness_touch_base_ordinal = `+harnessTouchAtFrontier+`, harness_touch_base_digest = applied_event_digest
         WHERE session_id=?1 AND applied_event_ordinal=?2 AND applied_event_digest=?3`,
		sessionID, expectedOrdinal, expectedDigest)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed == 0 {
		return false, nil
	}
	if replaceQueue != nil {
		if err := replaceRestoredMaterializedQueue(tx, sessionID, *replaceQueue, mirrorCutOrdinal); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ProjectedSteering is the worker-reported steering state at the projection
// frontier. Present only when a projection page committed the state for that
// exact frontier; an older or missing row leaves the caller to fall back to
// its recovery copy.
type ProjectedSteering struct {
	// AcceptedOrdinal is zero when the restored hold has no local acceptance receipt.
	AcceptedOrdinal uint64
	ThroughOrdinal  uint64
	ThroughDigest   string
	Steering        *core.SteeringOperation
}

// LoadSessionSteering reads the projected steering state; nil when the
// session has none.
func LoadSessionSteering(sessionID string) (*ProjectedSteering, error) {
	return loadSessionSteeringFrom(DatabasePath(), sessionID)
}

func loadSessionSteeringFrom(path string, sessionID string) (*ProjectedSteering, error) {
	tx, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	projected, err := readSessionSteering(tx, sessionID)
	if err != nil || projected == nil || projected.Steering == nil || !projected.Steering.HoldsQueue() {
		return projected, err
	}
	// Read the steer's acceptance at the same snapshot, including after a
	// settlement has removed it from the set of unfinished commands.
	receipt, err := loadPromptAcceptanceStateWith(tx, sessionID, projected.Steering.CommandID)
	if err != nil {
		return nil, err
	}
	if accepted, ok := receipt.(CommandSubmissionStateAccepted); ok {
		projected.AcceptedOrdinal = accepted.Value
	}
	return projected, nil
}

func writeSessionSteering(tx *Transaction, sessionID string, ordinal uint64, digest string, steering *core.SteeringOperation) error {
	steeringJSON, err := databaseMarshalJSON(steering)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO session_steering(session_id, through_ordinal, through_digest, steering_json)
         VALUES (?1, ?2, ?3, ?4)
         ON CONFLICT(session_id) DO UPDATE SET
             through_ordinal = excluded.through_ordinal,
             through_digest = excluded.through_digest,
             steering_json = excluded.steering_json`,
		sessionID, ordinal, digest, string(steeringJSON))
	return err
}

func readSessionSteering(connection Queryer, sessionID string) (*ProjectedSteering, error) {
	var throughOrdinal uint64
	var throughDigest, steeringJSON string
	err := connection.QueryRow(`SELECT through_ordinal, through_digest, steering_json
             FROM session_steering WHERE session_id = ?1`, sessionID).Scan(&throughOrdinal, &throughDigest, &steeringJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The sidecar is advisory: a value this build cannot read (a newer status,
	// or storage damage) leaves the state unknown so the caller falls back to
	// its recovery copy instead of failing the repair.
	var steering *core.SteeringOperation
	if err := json.Unmarshal([]byte(steeringJSON), &steering); err != nil {
		slog.Warn("ignoring unreadable projected steering state", "session_id", sessionID, "error", err)
		return nil, nil
	}
	return &ProjectedSteering{ThroughOrdinal: throughOrdinal, ThroughDigest: throughDigest, Steering: steering}, nil
}

// LoadMaterializedSessionSummary loads only the projection fields needed by
// dashboard session summaries. Transcript bodies for tools, plans, thoughts,
// and old messages stay in SQLite, which keeps dashboard startup independent
// of transcript size.
func LoadMaterializedSessionSummary(sessionID string) (*core.MaterializedSessionSummary, error) {
	return loadMaterializedSessionSummaryFrom(DatabasePath(), sessionID)
}

// MaterializedActivity is one session's durable activity watermark and
// execution state: Rust's `(Option<i64>, MaterializedExecutionState)`.
type MaterializedActivity struct {
	LastActivityAtMs *int64
	// LastMessageAtMs is the newest agent or user text time. It is stored in
	// the column last_agent_text_at_ms, which keeps its original name so the
	// schema stays compatible.
	LastMessageAtMs *int64
	Execution       core.MaterializedExecutionState
}

// LoadMaterializedActivity loads durable activity for every materialized
// session so startup does not read transcripts.
func LoadMaterializedActivity() (map[string]MaterializedActivity, error) {
	return loadMaterializedActivityFrom(DatabasePath())
}

// openReadSnapshot opens a reader on path and begins its read transaction:
// Rust's `open_reader(path)?.transaction()?`. done rolls the snapshot back
// and returns the reader.
func openReadSnapshot(path string) (*Transaction, func(), error) {
	reader, err := openReader(path)
	if err != nil {
		return nil, nil, err
	}
	connection, err := reader.Begin()
	if err != nil {
		reader.Close()
		return nil, nil, err
	}
	return connection, func() {
		_ = connection.Rollback()
		reader.Close()
	}, nil
}

func loadMaterializedActivityFrom(path string) (map[string]MaterializedActivity, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	type stored struct {
		sessionID          string
		lastActivityAtMs   *int64
		lastMessageAtMs    *int64
		executionState     string
		runningStartedAtMs *int64
	}
	var rows []stored
	err = func() error {
		result, err := connection.Query(`SELECT session_id, last_activity_at_ms, last_agent_text_at_ms, execution_state, running_started_at_ms
         FROM materialized_sessions`)
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var row stored
			if err := result.Scan(&row.sessionID, &row.lastActivityAtMs, &row.lastMessageAtMs, &row.executionState, &row.runningStartedAtMs); err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return result.Err()
	}()
	if err != nil {
		return nil, err
	}
	activity := make(map[string]MaterializedActivity, len(rows))
	for _, row := range rows {
		execution, err := parseMaterializedExecution(row.executionState, row.runningStartedAtMs)
		if err != nil {
			return nil, err
		}
		activity[row.sessionID] = MaterializedActivity{LastActivityAtMs: row.lastActivityAtMs, LastMessageAtMs: row.lastMessageAtMs, Execution: execution}
	}
	return activity, nil
}

func loadMaterializedSessionSummaryFrom(path string, sessionID string) (*core.MaterializedSessionSummary, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	var appliedEventOrdinal uint64
	var lastActivityAtMs, runningStartedAtMs *int64
	var execution string
	var sessionTitle *string
	err = connection.QueryRow(`SELECT applied_event_ordinal, last_activity_at_ms, execution_state,
                    running_started_at_ms, session_title
             FROM materialized_sessions WHERE session_id = ?1`, sessionID).
		Scan(&appliedEventOrdinal, &lastActivityAtMs, &execution, &runningStartedAtMs, &sessionTitle)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Rust's cfg(test) hook between the frontier and transcript reads.
	afterMaterializedFrontierRead()
	// `/clear` starts a new conversation; the summary describes only that
	// conversation, never the one before the boundary.
	conversationStart, err := lastMaterializedContextBoundary(connection, sessionID)
	if err != nil {
		return nil, err
	}
	userPosition, userText, hasUser, err := lastMaterializedUserMessage(connection, sessionID)
	if err != nil {
		return nil, err
	}
	if hasUser && conversationStart != nil && userPosition <= *conversationStart {
		hasUser = false
	}
	after := uint64(0)
	if conversationStart != nil {
		after = *conversationStart
	}
	agentWritten, agentText, hasAgent, err := lastMaterializedAgentMessageIn(connection, sessionID, after, nil)
	if err != nil {
		return nil, err
	}
	// A reply that began before the last prompt and was written after it
	// follows the prompt.
	followsUser := hasAgent && (!hasUser || agentWritten > userPosition)
	agentOrdinals, interruptionOrdinals, err := readMaterializedUnreadOrdinals(connection, sessionID)
	if err != nil {
		return nil, err
	}
	parsed, err := parseMaterializedExecution(execution, runningStartedAtMs)
	if err != nil {
		return nil, err
	}
	summary := &core.MaterializedSessionSummary{
		SessionID:                         sessionID,
		AppliedEventOrdinal:               appliedEventOrdinal,
		LastActivityAtMs:                  lastActivityAtMs,
		Execution:                         parsed,
		SessionTitle:                      sessionTitle,
		LastAgentMessageFollowsLastUser:   followsUser,
		AgentMessageLatestContentOrdinals: agentOrdinals,
		InterruptionEventOrdinals:         interruptionOrdinals,
	}
	if hasAgent {
		summary.LastAgentMessage = &agentText
	}
	if hasUser {
		summary.LastUserMessage = &userText
	}
	return summary, nil
}

// queryUnsignedColumn collects the single unsigned integer column of every row.
func queryUnsignedColumn(connection Queryer, query string, args ...any) ([]uint64, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []uint64{}
	for rows.Next() {
		var value uint64
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// readMaterializedUnreadOrdinals reads the summary's ordinal facts without
// deserializing transcript bodies: the agent messages' latest content
// ordinals, then the interruption event ordinals.
func readMaterializedUnreadOrdinals(connection Queryer, sessionID string) ([]uint64, []uint64, error) {
	agentOrdinals, err := queryUnsignedColumn(connection, `SELECT latest_content_event_ordinal
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND latest_content_event_ordinal IS NOT NULL
           AND EXISTS (
               SELECT 1 FROM json_each(
                   CASE WHEN latest_content_event_ordinal IS NOT NULL AND json_valid(body_json)
                        THEN body_json ELSE '{}' END, '$.chunks'
               ) AS chunk
               WHERE json_extract(chunk.value, '$.content.type') IS NOT NULL
                 AND (json_extract(chunk.value, '$.content.type') <> 'text'
                      OR trim(coalesce(json_extract(chunk.value, '$.content.text'), '')) <> '')
           )
         ORDER BY position, stable_id`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	interruptions, err := queryUnsignedColumn(connection, `SELECT position
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id GLOB ?2
         ORDER BY position, stable_id`, sessionID, core.WorkInterruptedItemPrefix+"*")
	if err != nil {
		return nil, nil, err
	}
	var outcome *string
	if err := connection.QueryRow("SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&outcome); err != nil {
		return nil, nil, err
	}
	if outcome != nil {
		turn, err := deserializeTurnOutcome(*outcome)
		if err != nil {
			return nil, nil, err
		}
		if ordinal, ok := turn.InterruptionOrdinal(); ok {
			interruptions = append(interruptions, ordinal)
		}
	}
	slices.Sort(interruptions)
	interruptions = slices.Compact(interruptions)
	return agentOrdinals, interruptions, nil
}

func readLatestUnreadEventOrdinal(connection Queryer, sessionID string) (*uint64, error) {
	var latest, interrupted *uint64
	if err := connection.QueryRow(`SELECT MAX(latest_content_event_ordinal)
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND latest_content_event_ordinal IS NOT NULL
           AND EXISTS (
               SELECT 1 FROM json_each(
                   CASE WHEN latest_content_event_ordinal IS NOT NULL AND json_valid(body_json)
                        THEN body_json ELSE '{}' END, '$.chunks'
               ) AS chunk
               WHERE json_extract(chunk.value, '$.content.type') IS NOT NULL
                 AND (json_extract(chunk.value, '$.content.type') <> 'text'
                      OR trim(coalesce(json_extract(chunk.value, '$.content.text'), '')) <> '')
           )`, sessionID).Scan(&latest); err != nil {
		return nil, err
	}
	if err := connection.QueryRow(`SELECT MAX(position) FROM materialized_transcript_items
 WHERE session_id = ?1 AND stable_id GLOB ?2`, sessionID, core.WorkInterruptedItemPrefix+"*").Scan(&interrupted); err != nil {
		return nil, err
	}
	if interrupted != nil && (latest == nil || *interrupted > *latest) {
		latest = interrupted
	}
	var outcome *string
	if err := connection.QueryRow("SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&outcome); err != nil {
		return nil, err
	}
	if outcome != nil {
		turn, err := deserializeTurnOutcome(*outcome)
		if err != nil {
			return nil, err
		}
		if ordinal, ok := turn.InterruptionOrdinal(); ok && (latest == nil || ordinal > *latest) {
			latest = &ordinal
		}
	}
	return latest, nil
}

// firstMaterializedUserMessage is the oldest visible user message, which is
// where a session's provisional title comes from. It sits at the head of the
// transcript, so a projection loaded as a tail cannot find it by scanning;
// this reads it directly. It returns the item's position and text.
func firstMaterializedUserMessage(connection Queryer, sessionID string) (uint64, string, bool, error) {
	return materializedUserMessage(connection, sessionID, true)
}

func lastMaterializedUserMessage(connection Queryer, sessionID string) (uint64, string, bool, error) {
	return materializedUserMessage(connection, sessionID, false)
}

func materializedUserMessage(connection Queryer, sessionID string, oldestFirst bool) (uint64, string, bool, error) {
	order := "ORDER BY position DESC, stable_id DESC"
	if oldestFirst {
		order = "ORDER BY position, stable_id"
	}
	rows, err := connection.Query(`SELECT position, body_json
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND json_extract(
               CASE
                   WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                   THEN body_json
                   ELSE '{}'
               END,
               '$.kind'
           ) = 'user'
         `+order, sessionID)
	if err != nil {
		return 0, "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var position uint64
		var bodyJSON string
		if err := rows.Scan(&position, &bodyJSON); err != nil {
			return 0, "", false, err
		}
		body, err := core.DecodeTranscriptBody([]byte(bodyJSON))
		if err != nil {
			return 0, "", false, fmt.Errorf("parse materialized user message for session %s: %w", sessionID, err)
		}
		user, ok := body.(core.TranscriptBodyUser)
		if !ok {
			continue
		}
		text := core.MaterializedContentText(user.Content)
		if !core.VisibleTextBlank(text) {
			return position, text, true, nil
		}
	}
	return 0, "", false, rows.Err()
}

// lastMaterializedContextBoundary is where the newest /clear boundary sits,
// if the session has one.
func lastMaterializedContextBoundary(connection Queryer, sessionID string) (*uint64, error) {
	var position *uint64
	err := connection.QueryRow(`SELECT MAX(position) FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id GLOB ?2`, sessionID, core.ContextBoundaryPrefix+"*").Scan(&position)
	return position, err
}

// turnStartSQL is the SQL form of TranscriptItem::is_turn_start: a user
// prompt (a user item that is not an elicitation reply) or a harness-started
// turn marker. Every store query that finds turn boundaries uses this, so
// loaded windows agree with ProjectionWindow::trim.
func turnStartSQL() string {
	return fmt.Sprintf(
		"(stable_id GLOB '%s*' OR (stable_id NOT GLOB '%s*' AND item_kind='user'))",
		core.HarnessTurnItemPrefix,
		core.ElicitationReplyItemPrefix,
	)
}

// lastMaterializedTurnStart is where the newest turn began: a user message,
// or the marker for a turn the harness started on its own. This is the
// recovery boundary; it reads a position only, scanning back from the newest
// item.
func lastMaterializedTurnStart(connection Queryer, sessionID string) (*uint64, error) {
	var position uint64
	err := connection.QueryRow(fmt.Sprintf(`SELECT position FROM materialized_transcript_items
                 WHERE session_id = ?1 AND %s
                 ORDER BY position DESC, stable_id DESC
                 LIMIT 1`, turnStartSQL()), sessionID).Scan(&position)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &position, nil
}

// lastMaterializedAgentMessageWithin is the turn's message, flattened to
// text: the reply written last among those that began after afterPosition
// and were complete at throughPosition.
//
// The turn is a span, not a starting point. A harness can put an agent
// message in the transcript after the turn it answered has ended — a resume
// notice is one — and reading everything after the turn's start would return
// that notice as the turn's answer.
func lastMaterializedAgentMessageWithin(connection Queryer, sessionID string, afterPosition uint64, throughPosition uint64) (*string, error) {
	_, text, ok, err := lastMaterializedAgentMessageIn(connection, sessionID, afterPosition, &throughPosition)
	if err != nil || !ok {
		return nil, err
	}
	return &text, nil
}

// lastMaterializedAgentMessageIn is lastMaterializedAgentItemIn's reply as
// text, with the ordinal it was last written at.
func lastMaterializedAgentMessageIn(connection Queryer, sessionID string, afterPosition uint64, through *uint64) (uint64, string, bool, error) {
	item, err := lastMaterializedAgentItemIn(connection, sessionID, afterPosition, through, core.MaterializedChunksText)
	if err != nil || item == nil {
		return 0, "", false, err
	}
	agent, ok := item.Body.(core.TranscriptBodyAgent)
	if !ok {
		return 0, "", false, nil
	}
	return item.Seq(), core.MaterializedChunksText(agent.Chunks), true, nil
}

// scanStoredTranscriptItem reads the stable_id, position,
// latest_content_event_ordinal, created_at_ms, last_changed_at_ms and
// body_json columns of a transcript row.
func scanStoredTranscriptItem(scan func(dest ...any) error, sessionID string) (*core.TranscriptItem, error) {
	item := new(core.TranscriptItem)
	var body string
	if err := scan(&item.StableID, &item.Position, &item.LatestContentEventOrdinal, &item.CreatedAtMs, &item.LastChangedAtMs, &body); err != nil {
		return nil, err
	}
	// A failed decode still has a valid row key for resumable scans.
	var err error
	item.Body, err = decodeTranscriptBody(body, sessionID)
	return item, err
}

// queryStoredTranscriptItems decodes every row of a query selecting the transcript
// item columns scanStoredTranscriptItem reads, in order.
func queryStoredTranscriptItems(connection Queryer, sessionID string, query string, args ...any) ([]*core.TranscriptItem, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []*core.TranscriptItem{}
	for rows.Next() {
		item, err := scanStoredTranscriptItem(rows.Scan, sessionID)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// lastMaterializedAgentItemIn is the reply written last: of the agent
// messages with visible text that began after afterPosition and were complete
// at through (every one, when through is nil), the one whose latest content
// ordinal is greatest. Every store surface that names a turn's or a session's
// message asks this.
//
// A message keeps the position where it began, though the transcript joins
// every later fragment of its message ID into it, so a reply that resumed
// after a later one is still the reply written last. The latest content
// ordinal advances on every chunk, including one that draws nothing, and the
// store keeps no ordinal of the last chunk that drew: a trailing chunk that
// draws nothing can make an earlier reply the one written last. Only the
// worker sees each chunk; it names the turn's reply exactly where it reports
// one.
//
// A message whose text draws nothing (only white space, an escape sequence
// or bidirectional marks) is passed over, as the worker's local report passes
// it over, so it never hides the reply before it. A message that began before
// afterPosition, or was written after through, holds text from outside the
// span that cannot be cut at the bound, so it is never the span's message.
//
// update_ordinal is the latest content ordinal of an agent message, and the
// order and bounds read it so the query walks the update-ordinal index from
// through down and stops at the first reply with text.
//
// replyText is the text of a message's chunks that is judged:
// core.MaterializedChunksText counts every chunk, and
// core.MaterializedReplyText counts text chunks only, as the worker does when
// it names a turn's reply.
func lastMaterializedAgentItemIn(connection Queryer, sessionID string, afterPosition uint64, through *uint64, replyText func([]json.RawMessage) string) (*core.TranscriptItem, error) {
	// SQLite integers are signed 64-bit; an ordinal never exceeds that.
	bound := uint64(math.MaxInt64)
	if through != nil {
		bound = *through
	}
	rows, err := connection.Query(`SELECT stable_id, position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
               AND update_ordinal > ?2
               AND update_ordinal <= ?3
               AND position > ?2
               AND item_kind = 'agent'
               AND EXISTS (
                   SELECT 1 FROM json_each(
                       CASE WHEN json_valid(body_json) THEN body_json ELSE '{}' END,
                       '$.chunks'
                   ) AS chunk
                   WHERE json_extract(chunk.value, '$.content.type') IS NOT NULL
                     AND (
                         json_extract(chunk.value, '$.content.type') <> 'text'
                         OR trim(coalesce(json_extract(chunk.value, '$.content.text'), '')) <> ''
                     )
               )
             ORDER BY update_ordinal DESC, position DESC, stable_id DESC`, sessionID, afterPosition, bound)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanStoredTranscriptItem(rows.Scan, sessionID)
		if err != nil {
			return nil, err
		}
		if agent, ok := item.Body.(core.TranscriptBodyAgent); ok && !core.VisibleTextBlank(replyText(agent.Chunks)) {
			return item, nil
		}
	}
	return nil, rows.Err()
}

// MaterializedTurnState is the execution state, the running turn, and the
// last finished turn's outcome.
type MaterializedTurnState struct {
	Execution       core.MaterializedExecutionState
	ActiveTurn      *core.MaterializedTurn
	LastTurnOutcome *core.MaterializedTurnOutcome
}

// LoadMaterializedTurnOutcome is where a session stands turn by turn: what is
// running now, and how the last finished prompt ended. Returns nil when the
// session has no projection row. The API's wait loop reads this for sessions
// whose actor is gone.
func LoadMaterializedTurnOutcome(sessionID string) (*MaterializedTurnState, error) {
	return loadMaterializedTurnOutcomeFrom(DatabasePath(), sessionID)
}

// MaterializedTurnWithQueue is a session's turn state, the command IDs
// queued behind it in order, and the last command result (Rust returns them
// as a triple).
type MaterializedTurnWithQueue struct {
	State             MaterializedTurnState
	QueuedCommandIDs  []string
	LastCommandResult *core.CommandResult
}

// LoadMaterializedTurnWithQueue reads the turn and its queued continuations
// from the same committed projection. Nil when the session has no
// projection row.
func LoadMaterializedTurnWithQueue(sessionID string) (*MaterializedTurnWithQueue, error) {
	return loadMaterializedTurnWithQueueFrom(DatabasePath(), sessionID)
}

func loadMaterializedTurnWithQueueFrom(path string, sessionID string) (*MaterializedTurnWithQueue, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	state, result, err := readMaterializedTurnAndCommandResult(connection, sessionID)
	if err != nil || state == nil {
		return nil, err
	}
	queuedCommandIDs, err := readMaterializedQueuedCommandIDs(connection, sessionID)
	if err != nil {
		return nil, err
	}
	return &MaterializedTurnWithQueue{State: *state, QueuedCommandIDs: queuedCommandIDs, LastCommandResult: result}, nil
}

// LoadPromptAcceptance reconciles a replayed input after the worker has
// collected its command ledger. Queued, active and historical turns are read
// from one projection transaction.
func LoadPromptAcceptance(sessionID string, commandID string) (uint64, bool, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return 0, false, err
	}
	defer done()
	state, err := loadPromptAcceptanceStateWith(connection, sessionID, commandID)
	if err != nil {
		return 0, false, err
	}
	switch state := state.(type) {
	case CommandSubmissionStateAccepted:
		return state.Value, true, nil
	case CommandSubmissionStateDeliveredWithoutOrdinal:
		return 0, false, errors.New(DeliveredWithoutOrdinalMessage)
	case CommandSubmissionStatePending:
		return 0, false, nil
	case CommandSubmissionStateConflict, CommandSubmissionStateUnverifiable:
		panic("prompt acceptance cannot report a conflict or unverifiable payload")
	}
	panic("unexpected prompt acceptance state")
}

// CutCommand identifies a command open or just settled at a projection cut.
type CutCommand struct {
	CommandID string
	Kind      core.RelayCommandKind
}

// MaterializedCut is a projection read together with what its commands have
// done, all from one read snapshot, so every settlement returned is already
// part of Projection.
type MaterializedCut struct {
	Projection *core.MaterializedSession
	Generation uint64
	// Settled is the subset of the requested command IDs that reached a
	// terminal outcome at or before the projection's frontier: completion,
	// rejection, interruption or removal from the queue.
	Settled map[string]struct{}
	// Unfinished lists the commands accepted at or before the frontier with
	// no terminal outcome at or before it and a known kind, in acceptance
	// order: the complement of Settled at the frontier. Rows written before
	// revision 238 have no kind and are not listed.
	Unfinished []CutCommand
	// AtFrontier identifies commands finished by the last event. A retry
	// can use them to recognize a synthetic settlement at the frontier.
	AtFrontier []CutCommand
	// HarnessTouchOrdinal is the ordinal of the last projected event that may
	// have reached the harness, as of the projection's frontier
	// (harnessTouchAt).
	HarnessTouchOrdinal uint64
}

// LoadMaterializedCut reads a session's projection and generation, which of
// commandIDs have settled, and the commands still unfinished. It returns a
// nil Projection when the session has none.
func LoadMaterializedCut(sessionID string, commandIDs []string) (*MaterializedCut, error) {
	encoded, err := json.Marshal(nonNilSlice(commandIDs))
	if err != nil {
		return nil, err
	}
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	projection, err := loadMaterializedSessionWith(tx, sessionID)
	if err != nil || projection == nil {
		return &MaterializedCut{}, err
	}
	generation, err := generationWith(tx, sessionID)
	if err != nil {
		return nil, err
	}
	cut := &MaterializedCut{Projection: projection, Generation: generation, Settled: map[string]struct{}{}}
	if err := tx.QueryRow("SELECT "+harnessTouchAtFrontier+" FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&cut.HarnessTouchOrdinal); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT command_id FROM materialized_accepted_commands
 WHERE session_id = ?1 AND discarded = 0 AND terminal_ordinal <= ?2
 AND command_id IN (SELECT value FROM json_each(?3))`,
		sessionID, projection.AppliedEventOrdinal, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var commandID string
		if err := rows.Scan(&commandID); err != nil {
			return nil, err
		}
		cut.Settled[commandID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	commands, err := tx.Query(`SELECT command_id, command_kind, terminal_ordinal FROM materialized_accepted_commands
 WHERE session_id = ?1 AND discarded = 0 AND (terminal_ordinal IS NULL OR terminal_ordinal >= ?2) AND accepted_ordinal <= ?2
 AND command_kind IS NOT NULL ORDER BY accepted_ordinal, command_id`,
		sessionID, projection.AppliedEventOrdinal)
	if err != nil {
		return nil, err
	}
	defer commands.Close()
	for commands.Next() {
		var command CutCommand
		var kind string
		var terminal *uint64
		if err := commands.Scan(&command.CommandID, &kind, &terminal); err != nil {
			return nil, err
		}
		command.Kind = core.RelayCommandKind(kind)
		if terminal != nil && *terminal == projection.AppliedEventOrdinal {
			cut.AtFrontier = append(cut.AtFrontier, command)
		} else {
			cut.Unfinished = append(cut.Unfinished, command)
		}
	}
	return cut, commands.Err()
}

func loadPromptAcceptanceStateWith(connection Queryer, sessionID, commandID string) (CommandSubmissionState, error) {
	var acceptedOrdinal uint64
	var discarded bool
	err := connection.QueryRow("SELECT accepted_ordinal, discarded FROM materialized_accepted_commands WHERE session_id=?1 AND command_id=?2", sessionID, commandID).Scan(&acceptedOrdinal, &discarded)
	if err == nil {
		if discarded {
			return loadLegacyPromptAcceptanceStateWith(connection, sessionID, commandID, true)
		}
		return CommandSubmissionStateAccepted{Value: acceptedOrdinal}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	return loadLegacyPromptAcceptanceStateWith(connection, sessionID, commandID, false)
}

func loadLegacyPromptAcceptanceStateWith(connection Queryer, sessionID, commandID string, ignoreUsage bool) (CommandSubmissionState, error) {
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil {
		return nil, err
	}
	if fields != nil {
		if turn := fields.activeTurn; turn != nil && turn.CommandID == commandID {
			if turn.AcceptedOrdinal == nil {
				return CommandSubmissionStateDeliveredWithoutOrdinal{}, nil
			}
			return CommandSubmissionStateAccepted{Value: *turn.AcceptedOrdinal}, nil
		}
		if turn := fields.lastTurnOutcome; turn != nil && turn.CommandID == commandID {
			if turn.AcceptedOrdinal == nil {
				return CommandSubmissionStateDeliveredWithoutOrdinal{}, nil
			}
			return CommandSubmissionStateAccepted{Value: *turn.AcceptedOrdinal}, nil
		}
	}
	frontier := int64(math.MaxInt64)
	if fields != nil && fields.appliedEventOrdinal <= math.MaxInt64 {
		frontier = int64(fields.appliedEventOrdinal)
	}
	var ordinal uint64
	err = connection.QueryRow(`SELECT accepted_ordinal FROM materialized_queued_prompts WHERE session_id=?1 AND command_id=?2 AND accepted_ordinal IS NOT NULL
		UNION ALL SELECT json_extract(body, '$.accepted_ordinal') FROM session_turn_usage WHERE session_id=?1 AND command_id=?2 AND NOT ?5 AND completed_ordinal <= ?4 AND json_extract(body, '$.accepted_ordinal') IS NOT NULL AND json_extract(body, '$.accepted_ordinal') <= ?4
		UNION ALL SELECT position FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?3 LIMIT 1`, sessionID, commandID, core.ClearContextQueuedItemPrefix+commandID, frontier, ignoreUsage).Scan(&ordinal)
	if err == nil {
		return CommandSubmissionStateAccepted{Value: ordinal}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var delivered bool
	err = connection.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_queued_prompts WHERE session_id=?1 AND command_id=?2
		UNION ALL SELECT 1 FROM session_turn_usage WHERE session_id=?1 AND command_id=?2 AND NOT ?7 AND completed_ordinal <= ?6
		UNION ALL SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND (stable_id IN (?3, ?5) OR (stable_id = ?4 AND stable_id <> 'harness-turn:' || CAST(position AS TEXT))))`, sessionID, commandID, "user:"+commandID, core.HarnessTurnItemPrefix+commandID, core.ContextBoundaryPrefix+commandID, frontier, ignoreUsage).Scan(&delivered)
	if err != nil {
		return nil, err
	}
	if delivered {
		return CommandSubmissionStateDeliveredWithoutOrdinal{}, nil
	}
	return CommandSubmissionStatePending{}, nil
}

// legacyCommandEvidence uses only evidence whose original command kind or prompt
// content is still available in pre-ledger projections.
func legacyCommandEvidence(connection Queryer, sessionID, commandID string, command core.RelayCommand, ignoreUsage bool) (CommandSubmissionState, error) {
	var queued, queuedKind, userBody, shellBody *string
	var clear, hasConfigResult, hasLegacyTurn bool
	err := connection.QueryRow(`SELECT
  (SELECT content_json FROM materialized_queued_prompts WHERE session_id=?1 AND command_id=?2),
  (SELECT kind_json FROM materialized_queued_prompts WHERE session_id=?1 AND command_id=?2),
  (SELECT body_json FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?3),
  EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id IN (?4,?5)),
  (SELECT body_json FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?6),
  EXISTS(SELECT 1 FROM api_config_results WHERE session_id=?1 AND command_id=?2),
  EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?7 AND stable_id <> 'harness-turn:' || CAST(position AS TEXT))
   OR EXISTS(SELECT 1 FROM session_turn_usage WHERE session_id=?1 AND command_id=?2 AND NOT ?8 AND completed_ordinal <= COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1), 9223372036854775807))`, sessionID, commandID, "user:"+commandID, core.ClearContextQueuedItemPrefix+commandID, core.ContextBoundaryPrefix+commandID, core.UserShellItemPrefix+commandID, core.HarnessTurnItemPrefix+commandID, ignoreUsage).Scan(&queued, &queuedKind, &userBody, &clear, &shellBody, &hasConfigResult, &hasLegacyTurn)
	if err != nil {
		return nil, err
	}
	normalized := core.NormalizeRelayCommand(command)
	if hasConfigResult {
		if core.RelayCommandIsConfiguration(normalized) {
			return CommandSubmissionStateDeliveredWithoutOrdinal{}, nil
		}
		return CommandSubmissionStateConflict{}, nil
	}
	_, isPrompt := core.RelayCommandPromptBlocks(normalized)
	if hasLegacyTurn && !isPrompt {
		return CommandSubmissionStateConflict{}, nil
	}
	if queuedKind != nil {
		kind, err := core.UnmarshalQueuedCommandKindJSON([]byte(*queuedKind))
		if err != nil {
			return nil, err
		}
		if !kind.IsPrompt() {
			if core.QueueKind(command) != core.CanonicalQueueKind(kind) {
				return CommandSubmissionStateConflict{}, nil
			}
			return nil, nil
		}
	}
	_, isClear := normalized.(core.RelayCommandClearContext)
	blocks, _ := core.RelayCommandPromptBlocks(normalized)
	shellCommand, isShell := normalized.(core.RelayCommandRunUserShell)
	shell := shellBody != nil
	if clear && !isClear || shell && !isShell || (queued != nil || userBody != nil) && !isPrompt {
		return CommandSubmissionStateConflict{}, nil
	}
	if shell && isShell {
		body, err := core.DecodeTranscriptBody([]byte(*shellBody))
		if err != nil {
			return nil, err
		}
		system, ok := body.(core.TranscriptBodySystem)
		if !ok {
			return nil, fmt.Errorf("invalid shell transcript body for command %s", commandID)
		}
		if system.Words == nil || system.Words.IsZero() {
			return CommandSubmissionStateUnverifiable{}, nil
		}
		stored, ok := system.Words.StringArg(1)
		if !ok {
			return nil, fmt.Errorf("missing shell command in transcript for %s", commandID)
		}
		if stored != shellCommand.Command {
			return CommandSubmissionStateConflict{}, nil
		}
		return nil, nil
	}
	if !isPrompt {
		return nil, nil
	}
	var content []byte
	if queued != nil {
		content = []byte(*queued)
		if core.CarriesMailboxWake(commandID) {
			blocks = nil
		}
	} else if userBody != nil {
		body, err := core.DecodeTranscriptBody([]byte(*userBody))
		if err != nil {
			return nil, err
		}
		user, ok := body.(core.TranscriptBodyUser)
		if !ok {
			return nil, fmt.Errorf("invalid user transcript body for command %s", commandID)
		}
		content, err = json.Marshal(user.Content)
		if err != nil {
			return nil, err
		}
		if effective, ok := core.RelayCommandPromptBlocksForCommand(normalized, commandID); ok {
			blocks = effective
		}
	} else {
		return nil, nil
	}
	var stored any
	if err := json.Unmarshal(content, &stored); err != nil {
		return nil, err
	}
	incoming, err := json.Marshal(blocks)
	if blocks == nil {
		incoming = []byte("[]")
	}
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(incoming, &decoded); err != nil {
		return nil, err
	}
	storedJSON, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	incomingJSON, err := json.Marshal(decoded)
	if err != nil {
		return nil, err
	}
	if string(storedJSON) != string(incomingJSON) {
		return CommandSubmissionStateConflict{}, nil
	}
	return nil, nil
}

func loadCommandAcceptanceStateWith(connection Queryer, sessionID, commandID string, command core.RelayCommand) (CommandSubmissionState, error) {
	if command == nil || commandID == "" {
		return nil, nil
	}
	if _, ok := command.(core.RelayCommandDeliverMailboxEvent); ok {
		return nil, nil
	}
	var acceptedOrdinal uint64
	var storedDigest string
	var terminalOrdinal *uint64
	var discarded bool
	err := connection.QueryRow("SELECT accepted_ordinal, command_digest, terminal_ordinal, discarded FROM materialized_accepted_commands WHERE session_id=?1 AND command_id=?2", sessionID, commandID).Scan(&acceptedOrdinal, &storedDigest, &terminalOrdinal, &discarded)
	if err == nil {
		if !discarded {
			digest, err := core.RelayCommandIdentityDigest(command)
			if err != nil {
				return nil, err
			}
			if digest != storedDigest {
				return CommandSubmissionStateConflict{}, nil
			}
			if terminalOrdinal == nil && core.RelayCommandNeedsRetryFinish(core.NormalizeRelayCommand(command)) {
				return CommandSubmissionStatePending{}, nil
			}
			return CommandSubmissionStateAccepted{Value: acceptedOrdinal}, nil
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	legacy, err := legacyCommandEvidence(connection, sessionID, commandID, command, discarded)
	if err != nil {
		return nil, err
	}
	if legacy != nil {
		return legacy, nil
	}
	if _, ok := core.RelayCommandPromptBlocks(command); ok {
		return loadLegacyPromptAcceptanceStateWith(connection, sessionID, commandID, discarded)
	}
	var id string
	clear := false
	switch command.(type) {
	case core.RelayCommandClearContext:
		id, clear = core.ClearContextQueuedItemPrefix+commandID, true
	case core.RelayCommandRunUserShell:
		id = core.UserShellItemPrefix + commandID
	default:
		return CommandSubmissionStatePending{}, nil
	}
	var ordinal uint64
	err = connection.QueryRow("SELECT position FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2", sessionID, id).Scan(&ordinal)
	if err == nil {
		return CommandSubmissionStateAccepted{Value: ordinal}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if clear {
		var delivered bool
		if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2)", sessionID, core.ContextBoundaryPrefix+commandID).Scan(&delivered); err != nil {
			return nil, err
		}
		if delivered {
			return CommandSubmissionStateDeliveredWithoutOrdinal{}, nil
		}
	}
	return CommandSubmissionStatePending{}, nil
}

func LoadMaterializedAgentItemThrough(sessionID string, through uint64) (*core.TranscriptItem, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return MaterializedAgentItemThrough(connection, sessionID, through)
}

// MaterializedAgentItemThrough is the message of the turn that completed at
// through, bounded to that turn: a turn that left no text has none, never an
// earlier turn's. Every reader of a notification entry without a message id
// asks this.
func MaterializedAgentItemThrough(connection Queryer, sessionID string, through uint64) (*core.TranscriptItem, error) {
	start, err := materializedTurnStartThrough(connection, sessionID, through)
	if err != nil || start == nil {
		return nil, err
	}
	return lastMaterializedAgentItemIn(connection, sessionID, *start, &through, core.MaterializedChunksText)
}

// materializedTurnStartThrough is where the turn that completed at through
// began, nil when no turn completed exactly there.
func materializedTurnStartThrough(connection Queryer, sessionID string, through uint64) (*uint64, error) {
	var historicalStart *uint64
	err := connection.QueryRow(`SELECT turn_start_position FROM session_turn_usage
             WHERE session_id = ?1 AND completed_ordinal = ?2`, sessionID, through).Scan(&historicalStart)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if historicalStart != nil {
		return historicalStart, nil
	}
	// Restoring a canonical snapshot can supply a last outcome without its
	// historical usage row. Its completion must match exactly too.
	state, err := readMaterializedTurnState(connection, sessionID)
	if err != nil {
		return nil, err
	}
	if state != nil && state.LastTurnOutcome != nil && state.LastTurnOutcome.CompletedOrdinal == through {
		return state.LastTurnOutcome.TurnStartPosition, nil
	}
	return nil, nil
}

// LoadMaterializedTranscriptItem: whether the stored projection holds a
// transcript item with this stable id. A prompt's item appears when the
// prompt starts, so this tells a started prompt from one that was only
// queued. Exact primary-key lookup; the runtime tail need not contain this
// message.
func LoadMaterializedTranscriptItem(sessionID string, stableID string) (*core.TranscriptItem, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	item := &core.TranscriptItem{StableID: stableID}
	var body string
	err = connection.QueryRow(`SELECT position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
         FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2`, sessionID, stableID).
		Scan(&item.Position, &item.LatestContentEventOrdinal, &item.CreatedAtMs, &item.LastChangedAtMs, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if item.Body, err = decodeTranscriptBody(body, sessionID); err != nil {
		return nil, err
	}
	return item, nil
}

func MaterializedTranscriptItemExists(sessionID string, stableID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var exists bool
	err = connection.QueryRow("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2)",
		sessionID, stableID).Scan(&exists)
	return exists, err
}

func loadMaterializedTurnOutcomeFrom(path string, sessionID string) (*MaterializedTurnState, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return readMaterializedTurnState(connection, sessionID)
}

// decodeMaterializedTurn decodes an active turn column, with the context its
// readers give a malformed one.
func decodeMaterializedTurn(text *string, sessionID string) (*core.MaterializedTurn, error) {
	if text == nil {
		return nil, nil
	}
	turn := new(core.MaterializedTurn)
	if err := json.Unmarshal([]byte(*text), turn); err != nil {
		return nil, fmt.Errorf("parse active turn for session %s: %w", sessionID, err)
	}
	return turn, nil
}

// decodeLastTurnOutcome decodes a last turn outcome column, with the context
// its readers give a malformed one.
func decodeLastTurnOutcome(text *string, sessionID string) (*core.MaterializedTurnOutcome, error) {
	if text == nil {
		return nil, nil
	}
	turn, err := deserializeTurnOutcome(*text)
	if err != nil {
		return nil, fmt.Errorf("parse last turn outcome for session %s: %w", sessionID, err)
	}
	return &turn, nil
}

// readMaterializedTurnState: turn observation does not need configuration,
// forms, or transcript bodies.
func readMaterializedTurnState(connection Queryer, sessionID string) (*MaterializedTurnState, error) {
	var execution string
	var started *int64
	var active, last *string
	err := connection.QueryRow(`SELECT execution_state, running_started_at_ms, active_turn_json, last_turn_outcome_json
         FROM materialized_sessions WHERE session_id=?1`, sessionID).Scan(&execution, &started, &active, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state := &MaterializedTurnState{}
	if state.Execution, err = parseMaterializedExecution(execution, started); err != nil {
		return nil, err
	}
	if state.ActiveTurn, err = decodeMaterializedTurn(active, sessionID); err != nil {
		return nil, err
	}
	if state.LastTurnOutcome, err = decodeLastTurnOutcome(last, sessionID); err != nil {
		return nil, err
	}
	return state, nil
}

// readMaterializedTurnAndCommandResult is readMaterializedTurnState with the
// session's last command result, from the same row.
func readMaterializedTurnAndCommandResult(connection Queryer, sessionID string) (*MaterializedTurnState, *core.CommandResult, error) {
	var execution string
	var started *int64
	var active, last, command *string
	err := connection.QueryRow(`SELECT execution_state, running_started_at_ms, active_turn_json, last_turn_outcome_json, last_command_result_json
         FROM materialized_sessions WHERE session_id=?1`, sessionID).Scan(&execution, &started, &active, &last, &command)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	state := &MaterializedTurnState{}
	if state.Execution, err = parseMaterializedExecution(execution, started); err != nil {
		return nil, nil, err
	}
	if state.ActiveTurn, err = decodeMaterializedTurn(active, sessionID); err != nil {
		return nil, nil, err
	}
	if state.LastTurnOutcome, err = decodeLastTurnOutcome(last, sessionID); err != nil {
		return nil, nil, err
	}
	result, err := parseCommandResult(command)
	if err != nil {
		return nil, nil, err
	}
	return state, result, nil
}

// LoadMaterializedFinishedTurnMessage is the answer a session's last
// finished turn ended with.
//
// This is what a finished child session reports back to the agent that
// delegated to it, so it has to be that turn's own last agent message. The
// session-wide last agent message is not the same thing: a harness records
// messages of its own outside any turn, and a resume notice arriving after
// the child finished would then stand in for the child's report.
//
// false means the session has no projection row, or no finished turn whose
// span is recorded, and the caller decides what to show instead.
func LoadMaterializedFinishedTurnMessage(sessionID string) (string, bool, error) {
	return loadMaterializedFinishedTurnMessageFrom(DatabasePath(), sessionID)
}

// ChildAnswerSpan is one child and the (start, end) positions of the turn
// whose completion was observed: Rust's `(String, Option<(u64, u64)>)`.
type ChildAnswerSpan struct {
	SessionID string
	Span      *[2]uint64
}

// LoadChildAnswerMessages reads report text within the turn bounds that
// decided completion, even if the child has started another turn since that
// observation.
func LoadChildAnswerMessages(children []ChildAnswerSpan) (map[string]*string, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	answers := make(map[string]*string, len(children))
	for _, child := range children {
		var finished *string
		if child.Span != nil {
			finished, err = lastMaterializedAgentMessageWithin(connection, child.SessionID, child.Span[0], child.Span[1])
			if err != nil {
				return nil, err
			}
		}
		answers[child.SessionID] = finished
	}
	return answers, nil
}

func loadMaterializedFinishedTurnMessageFrom(path string, sessionID string) (string, bool, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return "", false, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return "", false, err
	}
	turn := fields.lastTurnOutcome
	if turn == nil || turn.TurnStartPosition == nil {
		return "", false, nil
	}
	message, err := lastMaterializedAgentMessageWithin(connection, sessionID, *turn.TurnStartPosition, turn.CompletedOrdinal)
	if err != nil || message == nil {
		return "", false, err
	}
	return *message, true, nil
}

// LoadMaterializedTurnSummary summarizes the turn that ran from
// turnStartPosition to turnCompletedPosition.
//
// Both bounds come from the turn's own record: a transcript item's position
// and a completed turn's completed_ordinal are the same relay ordinal, so the
// completion ordinal is the last position the turn can own. Anything the
// session records afterwards belongs to no turn, or to the next one.
func LoadMaterializedTurnSummary(sessionID string, turnStartPosition uint64, turnCompletedPosition uint64) (core.TurnSummary, error) {
	return loadMaterializedTurnSummaryFrom(DatabasePath(), sessionID, turnStartPosition, turnCompletedPosition)
}

func loadMaterializedTurnSummaryFrom(path string, sessionID string, turnStartPosition uint64, turnCompletedPosition uint64) (core.TurnSummary, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return core.TurnSummary{}, err
	}
	defer done()
	var summary core.TurnSummary
	if err := connection.QueryRow(`SELECT COUNT(*)
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND position <= ?3
           AND (
               stable_id GLOB ?2
               OR json_extract(
                   CASE
                       WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                       THEN body_json
                       ELSE '{}'
                   END,
                   '$.kind'
               ) = 'user'
           )`, sessionID, core.HarnessTurnItemPrefix+"*", turnStartPosition).Scan(&summary.TurnNumber); err != nil {
		return core.TurnSummary{}, err
	}
	if err := connection.QueryRow(`SELECT COALESCE(MIN(created_at_ms), 0), COALESCE(MAX(last_changed_at_ms), 0)
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND position >= ?2 AND position <= ?3`,
		sessionID, turnStartPosition, turnCompletedPosition).Scan(&summary.TurnStartedAtMs, &summary.LastChangedAtMs); err != nil {
		return core.TurnSummary{}, err
	}
	if summary.FinalMessage, err = lastMaterializedAgentMessageWithin(connection, sessionID, turnStartPosition, turnCompletedPosition); err != nil {
		return core.TurnSummary{}, err
	}
	if err := connection.QueryRow(`SELECT COUNT(*)
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND position >= ?2 AND position <= ?3
           AND item_kind = 'tool'`, sessionID, turnStartPosition, turnCompletedPosition).Scan(&summary.ToolCalls); err != nil {
		return core.TurnSummary{}, err
	}
	return summary, nil
}

func LoadMaterializedTranscriptFiltered(sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error) {
	return loadMaterializedTranscriptFilteredFrom(DatabasePath(), sessionID, afterSeq, limit, roles, finishedOnly)
}

// hydrateTerminalOutputs joins parked output for presentation without
// changing stored bodies or page boundaries. An item it changes is replaced
// by a changed copy (Rust's Arc::make_mut), so shared items stay unchanged.
func hydrateTerminalOutputs(connection Queryer, sessionID string, items []*core.TranscriptItem) error {
	held := core.TerminalOutputsOf(derefTranscriptItems(items))
	idSet := map[string]struct{}{}
	for _, id := range held.ReferencedTerminalIDs() {
		idSet["terminal:"+id] = struct{}{}
	}
	if len(idSet) == 0 {
		return nil
	}
	statement, err := connection.Prepare("SELECT body_json FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2")
	if err != nil {
		return err
	}
	defer statement.Close()
	var context []core.TranscriptItem
	var decodeErr error
	for _, id := range slices.Sorted(maps.Keys(idSet)) {
		var body string
		err := statement.QueryRow(sessionID, id).Scan(&body)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		decoded, err := decodeTranscriptBody(body, sessionID)
		if err != nil {
			decodeErr = err
			continue
		}
		context = append(context, core.TranscriptItem{StableID: id, Body: decoded})
	}
	outputs := core.TerminalOutputsOf(append(derefTranscriptItems(items), context...))
	applyTerminalOutputs(items, outputs)
	return decodeErr
}

func applyTerminalOutputs(items []*core.TranscriptItem, outputs *core.TerminalOutputs[core.TerminalOutputRecord]) {
	for i, item := range items {
		tool, ok := item.Body.(core.TranscriptBodyTool)
		if !ok {
			continue
		}
		tool.TerminalOutputs = outputs.ForTool(item.StableID)
		copied := *item
		copied.Body = tool
		items[i] = &copied
	}
}

const filteredTranscriptMatch = `session_id = ?1 AND update_ordinal > ?2
    AND (json_array_length(?4) = 0 OR item_kind IN (SELECT value FROM json_each(?4)))
    AND (?5 = 0 OR (settled = 1 AND (?6 IS NULL OR update_ordinal < ?6)))`

func filteredTranscriptPageSQL() string {
	return `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json
         FROM materialized_transcript_items
         WHERE ` + filteredTranscriptMatch + `
           AND update_ordinal <= (
               SELECT MAX(update_ordinal) FROM (
                   SELECT update_ordinal FROM materialized_transcript_items
                   WHERE ` + filteredTranscriptMatch + `
                   ORDER BY update_ordinal, position, stable_id LIMIT ?3
               )
           )
         ORDER BY update_ordinal, position, stable_id`
}

func loadMaterializedTranscriptFilteredFrom(path string, sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return nil, err
	}
	roleKinds := []string{}
	if finishedOnly {
		roleKinds = []string{"agent"}
	} else {
		for _, role := range roles {
			roleKinds = append(roleKinds, role.StorageKind())
		}
	}
	roleKindsJSON, err := databaseMarshalJSON(roleKinds)
	if err != nil {
		return nil, err
	}
	finished := int64(0)
	if finishedOnly {
		finished = 1
	}
	var openAgentSeq *uint64
	if finishedOnly {
		if err := connection.QueryRow(`SELECT MIN(update_ordinal) FROM materialized_transcript_items
             WHERE session_id = ?1 AND update_ordinal > ?2 AND item_kind = 'agent' AND settled = 0`,
			sessionID, afterSeq).Scan(&openAgentSeq); err != nil {
			return nil, err
		}
	}
	items, err := queryStoredTranscriptItems(connection, sessionID, filteredTranscriptPageSQL(),
		sessionID, afterSeq, int64(min(max(limit, 1), 1000)), string(roleKindsJSON), finished, openAgentSeq)
	if err != nil {
		return nil, err
	}
	// A sequence is indivisible as a cursor. Preserve the historical
	// stable-ID order within each tie while reading both ranges in index
	// order.
	slices.SortStableFunc(items, func(a, b *core.TranscriptItem) int {
		if a.Seq() != b.Seq() {
			if a.Seq() < b.Seq() {
				return -1
			}
			return 1
		}
		return strings.Compare(a.StableID, b.StableID)
	})
	var latestSeq uint64
	if err := connection.QueryRow(`SELECT COALESCE(MAX(update_ordinal), 0)
         FROM materialized_transcript_items WHERE session_id = ?1`, sessionID).Scan(&latestSeq); err != nil {
		return nil, err
	}
	lastSeq := afterSeq
	if len(items) != 0 {
		lastSeq = items[len(items)-1].Seq()
	}
	var more bool
	if err := connection.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
                  WHERE `+filteredTranscriptMatch+`)`,
		sessionID, lastSeq, nil, string(roleKindsJSON), finished, openAgentSeq).Scan(&more); err != nil {
		return nil, err
	}
	var nextAfterSeq uint64
	switch {
	case more:
		nextAfterSeq = lastSeq
	case finishedOnly && openAgentSeq != nil:
		open := *openAgentSeq
		if open > 0 {
			open--
		}
		nextAfterSeq = max(open, afterSeq)
	default:
		nextAfterSeq = max(latestSeq, afterSeq)
	}
	if len(roles) != 0 && !slices.Contains(roles, core.TranscriptRoleTerminal) {
		if err := hydrateTerminalOutputs(connection, sessionID, items); err != nil {
			return nil, err
		}
	}
	return &core.TranscriptPage{
		NextAfterSeq: nextAfterSeq,
		Items:        items,
		LatestSeq:    latestSeq,
		Execution:    fields.execution,
	}, nil
}

// retentionBatchItems: use the same bounded pass for turn completion,
// checkpoint retention, and backfill.
const retentionBatchItems = 32

// SpilledToolBody is one compacted tool body: Rust's
// `(String, TranscriptBody)`, the stable id and the trimmed body.
type SpilledToolBody struct {
	StableID string
	Body     core.TranscriptBody
}

func SpillAndTrimSettledToolsThrough(sessionID string, frontierOrdinal uint64) ([]SpilledToolBody, error) {
	batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
		return submitToolDetailBatch(sessionID, nil, frontierOrdinal, after.clone())
	})
	if err != nil {
		return nil, err
	}
	return spilledBodies(batch.items), nil
}

func SpillAndTrimSettledToolsThroughFrom(path string, sessionID string, frontierOrdinal uint64) ([]SpilledToolBody, error) {
	connection, err := open(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
		return spillToolDetailBatch(connection, path, sessionID, frontierOrdinal, after, retentionBatchItems)
	})
	if err != nil {
		return nil, err
	}
	return spilledBodies(batch.items), nil
}

func spilledBodies(items []core.TranscriptItem) []SpilledToolBody {
	bodies := make([]SpilledToolBody, 0, len(items))
	for _, item := range items {
		bodies = append(bodies, SpilledToolBody{StableID: item.StableID, Body: item.Body})
	}
	return bodies
}

// SpillAndTrimSettledToolsVersioned returns the durable identity and version
// with each changed body so actors can reconcile the result with their own
// committed window.
func SpillAndTrimSettledToolsVersioned(sessionID string, expectedGeneration uint64, frontierOrdinal uint64) ([]core.TranscriptItem, error) {
	batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
		return submitToolDetailBatch(sessionID, &expectedGeneration, frontierOrdinal, after.clone())
	})
	if err != nil {
		return nil, err
	}
	return batch.items, nil
}

func CompactMaterializedTranscriptThrough(sessionID string, eventFrontier uint64) (core.TranscriptRetention, error) {
	batch, err := submitToolDetailBatch(sessionID, nil, eventFrontier, nil)
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	return batch.retention, nil
}

func CompactMaterializedTranscriptAllThrough(sessionID string, eventFrontier uint64) (core.TranscriptRetention, error) {
	batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
		batch, err := submitToolDetailBatch(sessionID, nil, eventFrontier, after.clone())
		batch.items = nil
		return batch, err
	})
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	return batch.retention, nil
}

// compactMaterializedTranscriptIn is test-only in Rust.
func compactMaterializedTranscriptIn(path string, sessionID string, eventFrontier uint64) (core.TranscriptRetention, error) {
	connection, err := open(path)
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	defer connection.Close()
	batch, err := spillToolDetailBatch(connection, path, sessionID, eventFrontier, nil, retentionBatchItems)
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	return batch.retention, nil
}

// compactMaterializedTranscriptAllIn is test-only in Rust.
func compactMaterializedTranscriptAllIn(path string, sessionID string, eventFrontier uint64, batchSize int) (core.TranscriptRetention, error) {
	connection, err := open(path)
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	defer connection.Close()
	batch, err := drainToolDetailBatches(func(after *ToolDetailCursor) (spilledToolBatch, error) {
		return spillToolDetailBatch(connection, path, sessionID, eventFrontier, after, batchSize)
	})
	if err != nil {
		return core.TranscriptRetention{}, err
	}
	return batch.retention, nil
}

// ToolDetailCursor is where a tool detail backfill resumes: Rust's
// `(u64, String)`, the position and stable id of the last row it read.
type ToolDetailCursor struct {
	Position uint64
	StableID string
}

// clone is Rust's Option<&ToolDetailCursor>::cloned.
func (c *ToolDetailCursor) clone() *ToolDetailCursor {
	if c == nil {
		return nil
	}
	copied := *c
	return &copied
}

type spilledToolBatch struct {
	retention core.TranscriptRetention
	items     []core.TranscriptItem
	next      *ToolDetailCursor
}

func drainToolDetailBatches(spill func(after *ToolDetailCursor) (spilledToolBatch, error)) (spilledToolBatch, error) {
	var total spilledToolBatch
	for {
		batch, err := spill(total.next)
		if err != nil {
			return spilledToolBatch{}, err
		}
		total.retention.Items += batch.retention.Items
		total.retention.Bytes += batch.retention.Bytes
		total.items = append(total.items, batch.items...)
		total.next = batch.next
		if total.next == nil {
			return total, nil
		}
	}
}

func submitToolDetailBatch(sessionID string, expectedGeneration *uint64, frontier uint64, after *ToolDetailCursor) (spilledToolBatch, error) {
	const label = "spill_tool_details"
	if !DatabaseWriterInstalled() {
		return spilledToolBatch{}, errDatabaseWriterUnavailable(label)
	}
	path := DatabasePath()
	batch, err := prepareToolDetailBatch(path, sessionID, expectedGeneration, frontier, after, retentionBatchItems)
	if err != nil || len(batch.entries) == 0 {
		return spilledToolBatch{}, err
	}
	return submitDatabaseWrite(label, func(c *Connection) (spilledToolBatch, error) {
		return batch.commit(c, dataDirFrom(path))
	})
}

// Find one pending session by index seek, including after a failed spill
// or interrupted daemon. The caller advances past deferred sessions.
func NextToolDetailBackfillSession(after string) (string, uint64, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", 0, false, err
	}
	defer connection.Close()
	var sessionID string
	var frontier uint64
	err = connection.QueryRow(`SELECT session_id, applied_event_ordinal FROM materialized_sessions
         WHERE session_id = (SELECT session_id FROM tool_detail_pending
                             WHERE session_id > ?1 ORDER BY session_id LIMIT 1)`, after).Scan(&sessionID, &frontier)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	return sessionID, frontier, err == nil, err
}

// BackfillToolDetailsBatch spills one maintenance batch.
func BackfillToolDetailsBatch(sessionID string, frontier uint64, after *ToolDetailCursor) (*ToolDetailCursor, error) {
	batch, err := submitToolDetailBatch(sessionID, nil, frontier, after)
	return batch.next, err
}

func spillToolDetailBatch(c *Connection, path, sessionID string, frontier uint64, after *ToolDetailCursor, batchSize int) (spilledToolBatch, error) {
	batch, err := prepareToolDetailBatch(path, sessionID, nil, frontier, after, batchSize)
	if err != nil || len(batch.entries) == 0 {
		return spilledToolBatch{}, err
	}
	return batch.commit(c, dataDirFrom(path))
}

type toolDetailEntry struct {
	id       int64
	terminal bool
	item     core.TranscriptItem
	body     string
	frame    encodedToolDetail
	saved    int
}

type toolDetailBatch struct {
	sessionID  string
	generation uint64
	versioned  bool
	entries    []toolDetailEntry
	next       *ToolDetailCursor
}

// A fallback terminal may still be claimed by matching a provider tool's
// raw output. Other open tools need only their standalone terminal output.
func unsettledTools(q Queryer, sessionID string) (open, fallback bool, err error) {
	err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
         INDEXED BY materialized_transcript_unsettled
         WHERE session_id=?1 AND settled=0 AND item_kind='tool')`, sessionID).Scan(&open)
	if err == nil && open {
		err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
             INDEXED BY materialized_transcript_unsettled
             WHERE session_id=?1 AND settled=0 AND item_kind='tool'
               AND stable_id LIKE 'tool:hel-terminal:%')`, sessionID).Scan(&fallback)
	}
	return open, fallback, err
}

const pendingToolDetailsSQL = `SELECT pending_id, stable_id, position, item_kind='terminal_output'
 FROM tool_detail_pending
 WHERE session_id=?1 AND position<=?2 AND update_ordinal<=?2
 AND (?3=0 OR item_kind='tool') AND (position, stable_id)>(?4,?5)
 ORDER BY position, stable_id LIMIT ?6`

func (b *toolDetailBatch) read(q Queryer, frontier uint64, after *ToolDetailCursor, size int) error {
	if b.versioned {
		if err := checkGeneration(q, b.sessionID, b.generation); err != nil {
			return err
		}
	} else {
		generation, present, err := generationIfPresentWith(q, b.sessionID)
		if err != nil || !present {
			return err
		}
		b.generation = generation
	}
	open, fallback, err := unsettledTools(q, b.sessionID)
	if err != nil || fallback {
		return err
	}
	if after == nil {
		after = &ToolDetailCursor{}
	}
	rows, err := q.Query(pendingToolDetailsSQL, b.sessionID, frontier, open, after.Position, after.StableID, size+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e toolDetailEntry
		if err := rows.Scan(&e.id, &e.item.StableID, &e.item.Position, &e.terminal); err != nil {
			return err
		}
		b.entries = append(b.entries, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(b.entries) == 0 {
		return nil
	}
	if len(b.entries) > size {
		b.entries = b.entries[:size]
		last := &b.entries[size-1].item
		b.next = &ToolDetailCursor{Position: last.Position, StableID: last.StableID}
	}
	stmt, err := q.Prepare(`SELECT latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i := range b.entries {
		e := &b.entries[i]
		if err := stmt.QueryRow(b.sessionID, e.item.StableID).Scan(&e.item.LatestContentEventOrdinal, &e.item.CreatedAtMs, &e.item.LastChangedAtMs, &e.body); err != nil {
			return err
		}
	}
	return nil
}

func prepareToolDetailBatch(path, sessionID string, expected *uint64, frontier uint64, after *ToolDetailCursor, size int) (toolDetailBatch, error) {
	b := toolDetailBatch{sessionID: sessionID, versioned: expected != nil}
	if expected != nil {
		b.generation = *expected
	}
	tx, done, err := openReadSnapshot(path)
	if err != nil {
		return toolDetailBatch{}, err
	}
	err = b.read(tx, frontier, after, size)
	done()
	if err != nil {
		return toolDetailBatch{}, err
	}
	// Release the snapshot before CPU work or waiting on the writer.
	for i := range b.entries {
		e := &b.entries[i]
		raw := e.body
		e.body = ""
		body, err := core.DecodeTranscriptBody([]byte(raw))
		if err != nil {
			slog.Error("unreadable transcript body left inline", "session_id", sessionID, "stable_id", e.item.StableID, "error", err)
			continue
		}
		if core.TranscriptBodyIsLegacyCompactedTool(body) || !transcript.CompactTranscriptBodyForRetention(&body) {
			continue
		}
		compact, err := databaseMarshalJSON(body)
		if err != nil {
			return toolDetailBatch{}, fmt.Errorf("serialize compacted transcript body %s: %w", e.item.StableID, err)
		}
		if len(compact) >= len(raw) {
			continue
		}
		e.frame, err = encodeToolDetail(e.item.StableID, raw)
		if err != nil {
			return toolDetailBatch{}, err
		}
		e.body = string(compact)
		e.item.Body = body
		e.saved = len(raw) - len(compact)
	}
	return b, nil
}

func (b *toolDetailBatch) commit(c *Connection, dataDir string) (spilledToolBatch, error) {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return spilledToolBatch{}, err
	}
	defer tx.Rollback()
	if b.versioned {
		if err := checkGeneration(tx, b.sessionID, b.generation); err != nil {
			return spilledToolBatch{}, err
		}
	} else {
		generation, present, err := generationIfPresentWith(tx, b.sessionID)
		if err != nil || !present || generation != b.generation {
			return spilledToolBatch{}, err
		}
	}
	open, fallback, err := unsettledTools(tx, b.sessionID)
	if err != nil || fallback {
		return spilledToolBatch{}, err
	}
	batch := spilledToolBatch{next: b.next}
	batch.retention.Remaining = b.next != nil
	var claimed bool
	var encoded []encodedToolDetail
	del, err := tx.Prepare("DELETE FROM tool_detail_pending WHERE pending_id=?1")
	if err != nil {
		return spilledToolBatch{}, err
	}
	defer del.Close()
	var ready []*toolDetailEntry
	for i := range b.entries {
		e := &b.entries[i]
		if open && e.terminal {
			continue
		}
		// A rewrite, removal or competing spill retires this exact version.
		// Claim before appending. Rollback restores every claimed entry.
		n, err := changedRows(del.Exec(e.id))
		if err != nil {
			return spilledToolBatch{}, err
		}
		if n == 0 {
			continue
		}
		claimed = true
		if e.saved > 0 {
			encoded = append(encoded, e.frame)
			ready = append(ready, e)
		}
	}
	if !claimed {
		return batch, nil
	}
	frames, err := appendEncodedToolDetails(dataDir, b.sessionID, encoded)
	if err != nil {
		return spilledToolBatch{}, err
	}
	upd, err := tx.Prepare(`UPDATE materialized_transcript_items SET body_json=?1, detail_offset=?2, detail_len=?3
 WHERE session_id=?4 AND stable_id=?5`)
	if err != nil {
		return spilledToolBatch{}, err
	}
	defer upd.Close()
	for i, e := range ready {
		n, err := changedRows(upd.Exec(e.body, frames[i].Offset, frames[i].Len, b.sessionID, e.item.StableID))
		if err != nil {
			return spilledToolBatch{}, err
		}
		if n != 1 {
			return spilledToolBatch{}, fmt.Errorf("missing tool detail row %s for session %s", e.item.StableID, b.sessionID)
		}
		batch.items = append(batch.items, e.item)
		batch.retention.Bytes += e.saved
	}
	batch.retention.Items = len(batch.items)
	if err := tx.Commit(); err != nil {
		return spilledToolBatch{}, err
	}
	return batch, nil
}

// LoadToolCallDetail reads the current detail by stable identity without
// paging the transcript. A nil result is no such item.
func LoadToolCallDetail(sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	return LoadToolCallDetailFrom(DatabasePath(), sessionID, stableID)
}

func LoadToolCallDetailFrom(path string, sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return LoadToolCallDetailIn(connection, dataDirFrom(path), sessionID, stableID)
}

// LoadToolCallDetailIn reads detail against the same snapshot as its history row.
func LoadToolCallDetailIn(connection Queryer, dataDir, sessionID, stableID string) (core.ToolCallDetailResult, error) {
	var summaryJSON string
	var offset *uint64
	var length *uint32
	err := connection.QueryRow(`SELECT body_json, detail_offset, detail_len FROM materialized_transcript_items
             WHERE session_id = ?1 AND stable_id = ?2`, sessionID, stableID).Scan(&summaryJSON, &offset, &length)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	summary, err := core.DecodeTranscriptBody([]byte(summaryJSON))
	if err != nil {
		return nil, err
	}
	var body core.TranscriptBody
	switch {
	case offset != nil && length != nil:
		body, err = ReadToolDetail(dataDir, sessionID, stableID, *offset, *length)
		if err != nil {
			return core.ToolCallDetailResultUnavailable{Summary: summary, Reason: err.Error()}, nil
		}
	case offset == nil && !core.TranscriptBodyHasTrimmedDetail(summary):
		body = summary
	default:
		return core.ToolCallDetailResultUnavailable{Summary: summary, Reason: "full tool detail is not stored locally"}, nil
	}
	reason, err := hydrateFullToolTerminalOutputs(connection, dataDir, sessionID, stableID, &body)
	if err != nil {
		return nil, err
	}
	if reason != nil {
		return core.ToolCallDetailResultUnavailable{Summary: summary, Reason: *reason}, nil
	}
	return core.ToolCallDetailResultFull{Body: body}, nil
}

// hydrateFullToolTerminalOutputs joins authoritative standalone terminal rows
// referenced by a full tool detail, resolving their .mjtd cold frames when
// spilled independently. A non-nil reason is Rust's inner Err: the detail is
// unavailable for that reason.
func hydrateFullToolTerminalOutputs(connection Queryer, dataDir string, sessionID string, stableID string, body *core.TranscriptBody) (*string, error) {
	tool, ok := (*body).(core.TranscriptBodyTool)
	if !ok {
		return nil, nil
	}
	idSet := map[string]struct{}{}
	for _, id := range tool.TerminalRefs {
		idSet["terminal:"+id] = struct{}{}
	}
	for _, record := range tool.TerminalOutputs {
		idSet["terminal:"+record.TerminalID] = struct{}{}
	}
	if len(idSet) == 0 {
		return nil, nil
	}
	statement, err := connection.Prepare(`SELECT body_json, detail_offset, detail_len FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id = ?2`)
	if err != nil {
		return nil, err
	}
	defer statement.Close()
	var context []core.TranscriptItem
	for _, id := range slices.Sorted(maps.Keys(idSet)) {
		var inlineJSON string
		var offset *uint64
		var length *uint32
		err := statement.QueryRow(sessionID, id).Scan(&inlineJSON, &offset, &length)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var terminalBody core.TranscriptBody
		if offset != nil && length != nil {
			terminalBody, err = ReadToolDetail(dataDir, sessionID, id, *offset, *length)
		} else {
			terminalBody, err = decodeTranscriptBody(inlineJSON, sessionID)
		}
		if err != nil {
			reason := err.Error()
			return &reason, nil
		}
		if core.TranscriptBodyHasTrimmedDetail(terminalBody) {
			reason := "full referenced terminal detail is not stored locally"
			return &reason, nil
		}
		context = append(context, core.TranscriptItem{StableID: id, Body: terminalBody})
	}
	if len(context) == 0 {
		return nil, nil
	}
	toolItem := core.TranscriptItem{StableID: stableID, Body: tool}
	outputs := core.TerminalOutputsOf(append([]core.TranscriptItem{toolItem}, context...))
	tool.TerminalOutputs = outputs.ForTool(stableID)
	*body = tool
	return nil, nil
}

// ReadStoredToolDetail reads the spill associated with a specific projected
// revision. A newer inline update or an already-trimmed legacy row has no
// matching detail (nil).
func ReadStoredToolDetail(sessionID string, item *core.TranscriptItem) (core.TranscriptBody, error) {
	return ReadStoredToolDetailFrom(DatabasePath(), sessionID, item)
}

func ReadStoredToolDetailFrom(path string, sessionID string, item *core.TranscriptItem) (core.TranscriptBody, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var offset uint64
	var length uint32
	err = connection.QueryRow(`SELECT detail_offset, detail_len FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id = ?2 AND last_changed_at_ms = ?3
           AND latest_content_event_ordinal IS ?4 AND detail_offset IS NOT NULL`,
		sessionID, item.StableID, item.LastChangedAtMs, item.LatestContentEventOrdinal).Scan(&offset, &length)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ReadToolDetail(dataDirFrom(path), sessionID, item.StableID, offset, length)
}

const actorUnsettledItemsSQL = `SELECT position FROM materialized_transcript_items INDEXED BY materialized_transcript_unsettled
     WHERE session_id = ?1 AND position < ?2 AND settled = 0`

func actorUnsettledTurnsSQL() string {
	turnStart := turnStartSQL()
	return `WITH unsettled AS (` + actorUnsettledItemsSQL + `)
         SELECT COALESCE((
                    SELECT MAX(position) FROM materialized_transcript_items
                    WHERE session_id = ?1 AND position <= u.position AND ` + turnStart + `
                ), 0),
                COALESCE((
                    SELECT MIN(position) FROM materialized_transcript_items
                    WHERE session_id = ?1 AND position > u.position AND ` + turnStart + `
                ), ?2)
         FROM unsettled u`
}

// ProjectionTailItems is how many transcript items a polled projection
// carries.
//
// Both the browser and TUI page older history inline from the store. Keep
// twice the TUI's 256 seed entries for the initial window; the browser's
// independent 1,000 rendered-line budget may clip this window further.
const ProjectionTailItems = 512

// LoadMaterializedActorProjection loads the same safe window the live
// projector maintains, without first deserializing all of the conversation.
// Read metadata and bodies together. Both results are nil when the session
// has no projection.
func LoadMaterializedActorProjection(sessionID string) (*core.MaterializedSession, *core.ProjectionWindow, error) {
	return loadMaterializedActorProjectionFrom(DatabasePath(), sessionID)
}

// LoadMaterializedActorProjectionWithGeneration is the actor projection and
// the generation it was read at, from one snapshot.
func LoadMaterializedActorProjectionWithGeneration(sessionID string) (*core.MaterializedSession, *core.ProjectionWindow, uint64, error) {
	return loadMaterializedActorProjectionWithGenerationFrom(DatabasePath(), sessionID)
}

// materializedProvisionalTitle is the provisional title derived from the oldest user
// message, if any.
func materializedProvisionalTitle(connection Queryer, sessionID string) (*string, error) {
	_, text, ok, err := firstMaterializedUserMessage(connection, sessionID)
	if err != nil || !ok {
		return nil, err
	}
	title, ok := core.ProvisionalSessionTitle(text)
	if !ok {
		return nil, nil
	}
	return &title, nil
}

// materializedFromFields assembles a projection from its stored fields,
// transcript and queue.
func materializedFromFields(sessionID string, fields *materializedSessionFields, transcript []*core.TranscriptItem, queuedPrompts []core.MaterializedQueuedPrompt) core.MaterializedSession {
	return core.MaterializedSession{
		SessionID:           sessionID,
		AppliedEventOrdinal: fields.appliedEventOrdinal,
		AppliedEventDigest:  fields.appliedEventDigest,
		LastActivityAtMs:    fields.lastActivityAtMs,
		LastMessageAtMs:     fields.lastMessageAtMs,
		Execution:           fields.execution,
		SessionTitle:        fields.sessionTitle,
		Configuration:       fields.configuration,
		Transcript:          transcript,
		QueuedPrompts:       queuedPrompts,
		PendingElicitations: fields.pendingElicitations,
		ActiveTurn:          fields.activeTurn,
		LastTurnOutcome:     fields.lastTurnOutcome,
		LastCommandResult:   fields.lastCommandResult,
	}
}

func loadMaterializedActorProjectionFrom(path string, sessionID string) (*core.MaterializedSession, *core.ProjectionWindow, error) {
	projection, window, _, err := loadMaterializedActorProjectionWithGenerationFrom(path, sessionID)
	return projection, window, err
}

func loadMaterializedActorProjectionWithGenerationFrom(path string, sessionID string) (*core.MaterializedSession, *core.ProjectionWindow, uint64, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, nil, 0, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return nil, nil, 0, err
	}
	generation, err := generationWith(connection, sessionID)
	if err != nil {
		return nil, nil, 0, err
	}
	latestTurn, err := lastMaterializedTurnStart(connection, sessionID)
	if err != nil {
		return nil, nil, 0, err
	}
	var desired uint64
	err = connection.QueryRow(`SELECT position FROM materialized_transcript_items WHERE session_id=?1
         ORDER BY position DESC, stable_id DESC LIMIT 1 OFFSET ?2`, sessionID, ProjectionTailItems-1).Scan(&desired)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, 0, err
	}
	boundary := desired
	if latestTurn == nil {
		boundary = 0
	} else {
		boundary = min(boundary, *latestTurn)
	}
	var start uint64
	if err := connection.QueryRow(fmt.Sprintf(`SELECT COALESCE(MAX(position),0) FROM materialized_transcript_items
             WHERE session_id=?1 AND position<=?2 AND %s`, turnStartSQL()), sessionID, boundary).Scan(&start); err != nil {
		return nil, nil, 0, err
	}
	// Find old unsettled turns, then read only their distinct ranges.
	type span struct{ begin, end uint64 }
	rangeSet := map[span]struct{}{}
	err = func() error {
		rows, err := connection.Query(actorUnsettledTurnsSQL(), sessionID, start)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s span
			if err := rows.Scan(&s.begin, &s.end); err != nil {
				return err
			}
			rangeSet[s] = struct{}{}
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, nil, 0, err
	}
	ranges := slices.SortedFunc(maps.Keys(rangeSet), func(a, b span) int {
		if a.begin != b.begin {
			if a.begin < b.begin {
				return -1
			}
			return 1
		}
		if a.end < b.end {
			return -1
		}
		if a.end > b.end {
			return 1
		}
		return 0
	})
	var transcriptItems []*core.TranscriptItem
	for _, r := range ranges {
		before := &core.TranscriptCursor{Position: r.end, StableID: ""}
		items, err := readTranscriptRange(connection, sessionID, r.begin, before, nil)
		if err != nil {
			return nil, nil, 0, err
		}
		transcriptItems = append(transcriptItems, items...)
	}
	tail, err := readTranscriptRange(connection, sessionID, start, nil, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	transcriptItems = append(transcriptItems, tail...)
	var total int
	if err := connection.QueryRow("SELECT COUNT(*) FROM materialized_transcript_items WHERE session_id=?1", sessionID).Scan(&total); err != nil {
		return nil, nil, 0, err
	}
	window := &core.ProjectionWindow{
		OmittedItems:            total - len(transcriptItems),
		LatestTurnStartPosition: latestTurn,
	}
	if window.LatestUnreadEventOrdinal, err = readLatestUnreadEventOrdinal(connection, sessionID); err != nil {
		return nil, nil, 0, err
	}
	if window.ProvisionalTitle, err = materializedProvisionalTitle(connection, sessionID); err != nil {
		return nil, nil, 0, err
	}
	queued, err := readMaterializedQueuedPrompts(connection, sessionID)
	if err != nil {
		return nil, nil, 0, err
	}
	materialized := materializedFromFields(sessionID, fields, transcriptItems, queued)
	if err := materialized.Validate(); err != nil {
		return nil, nil, 0, err
	}
	return &materialized, window, generation, nil
}

func LoadTranscriptHistory(sessionID string, before *core.TranscriptCursor, limit int) (*core.TranscriptHistoryPage, error) {
	return loadTranscriptHistoryFrom(DatabasePath(), sessionID, before, limit)
}

func loadTranscriptHistoryFrom(path string, sessionID string, before *core.TranscriptCursor, limit int) (*core.TranscriptHistoryPage, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return nil, err
	}
	limit = min(max(limit, 1), 256)
	pageLimit := limit + 1
	items, err := readTranscriptRange(connection, sessionID, 0, before, &pageLimit)
	if err != nil {
		return nil, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[1:]
	}
	page := &core.TranscriptHistoryPage{
		Items: items, Frontier: fields.appliedEventOrdinal,
		PendingElicitations: fields.pendingElicitations,
	}
	if hasMore {
		cursor := core.TranscriptCursorOf(items[0])
		page.Before = &cursor
	}
	if before != nil {
		page.TailTurnInterruptedAtMs, err = historyTailInterrupt(connection, sessionID, items)
		if err != nil {
			return nil, err
		}
	}
	return page, nil
}

// Materialize the stable ID range so SQLite cannot scan the entire position
// suffix for each older page of an uninterrupted turn.
const nextInterruptSQL = `WITH interrupts AS MATERIALIZED (
	SELECT position,stable_id,created_at_ms FROM materialized_transcript_items
	WHERE session_id=?1 AND stable_id>=?2 AND stable_id<?3 AND item_kind='system'
)
SELECT position,stable_id,created_at_ms FROM interrupts
WHERE (position,stable_id)>(?4,?5) ORDER BY position,stable_id LIMIT 1`

// MarkToolsEndedAfterInterrupt treats every user item as a boundary,
// including the elicitation replies excluded by turnStartSQL.
const interruptBoundarySQL = `SELECT EXISTS (
	SELECT 1 FROM materialized_transcript_items INDEXED BY materialized_transcript_position
	WHERE session_id=?1 AND (position,stable_id)>(?2,?3) AND (position,stable_id)<(?4,?5)
	AND (item_kind='user' OR (item_kind='system' AND stable_id>=?6 AND stable_id<?7))
)`

// Transcript marker prefixes end in an ASCII colon.
func prefixUpperBound(prefix string) string {
	last := len(prefix) - 1
	return prefix[:last] + string(prefix[last]+1)
}

func historyTailInterrupt(connection Queryer, sessionID string, items []*core.TranscriptItem) (*int64, error) {
	var maxToolLastChanged int64
	hasTool := false
	for _, item := range items {
		if _, ok := item.Body.(core.TranscriptBodyTool); ok {
			if !hasTool || item.LastChangedAtMs > maxToolLastChanged {
				maxToolLastChanged = item.LastChangedAtMs
			}
			hasTool = true
		}
	}
	if !hasTool {
		return nil, nil
	}
	last := items[len(items)-1]
	var marker core.TranscriptCursor
	var at int64
	err := connection.QueryRow(nextInterruptSQL, sessionID, core.TurnInterruptedItemPrefix, prefixUpperBound(core.TurnInterruptedItemPrefix),
		last.Position, last.StableID).Scan(&marker.Position, &marker.StableID, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The nearest interruption wins even if a later one has an earlier timestamp.
	if at >= maxToolLastChanged {
		return nil, nil
	}
	var boundary bool
	err = connection.QueryRow(interruptBoundarySQL, sessionID, last.Position, last.StableID, marker.Position, marker.StableID,
		core.HarnessTurnItemPrefix, prefixUpperBound(core.HarnessTurnItemPrefix)).Scan(&boundary)
	if err != nil || boundary {
		return nil, err
	}
	return &at, nil
}

func readTranscriptRange(connection Queryer, sessionID string, start uint64, before *core.TranscriptCursor, limit *int) ([]*core.TranscriptItem, error) {
	position, stableID := uint64(math.MaxInt64), ""
	if before != nil {
		position, stableID = before.Position, before.StableID
	}
	rowLimit := int64(-1)
	if limit != nil {
		rowLimit = int64(*limit)
	}
	items, err := queryStoredTranscriptItems(connection, sessionID, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json FROM materialized_transcript_items
         WHERE session_id=?1 AND position>=?2
           AND (position,stable_id)<(?3,?4)
         ORDER BY position DESC, stable_id DESC LIMIT ?5`, sessionID, start, position, stableID, rowLimit)
	if err != nil {
		return nil, err
	}
	slices.Reverse(items)
	return items, nil
}

// LoadProjectionReferences rehydrates referenced historical tools and
// possible raw-result terminal matches before deriving a delta. A window is a
// cache, never evidence that a durable tool does not exist.
func LoadProjectionReferences(projection *core.MaterializedSession, events []core.RelayEvent) ([]*core.TranscriptItem, error) {
	return loadProjectionReferencesFrom(DatabasePath(), projection, events)
}

func loadProjectionReferencesFrom(path string, projection *core.MaterializedSession, events []core.RelayEvent) ([]*core.TranscriptItem, error) {
	references, err := transcript.HistoricalReferencesOf(events)
	if err != nil {
		return nil, err
	}
	retained := make(map[string]struct{}, len(projection.Transcript))
	for _, item := range projection.Transcript {
		retained[item.StableID] = struct{}{}
	}
	ids := make([]string, 0, len(references.IDs))
	for _, id := range references.IDs {
		if _, ok := retained[id]; !ok {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []*core.TranscriptItem{}, nil
	}
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	// Reconcile only explicit keys. Terminal owners are indexed in the live
	// projection; output for evicted owners stays parked until read or
	// claimed.
	encoded, err := databaseMarshalJSON(ids)
	if err != nil {
		return nil, err
	}
	return queryStoredTranscriptItems(connection, projection.SessionID, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json FROM materialized_transcript_items
         WHERE session_id=?1 AND stable_id IN (SELECT value FROM json_each(?2))
         ORDER BY position,stable_id`, projection.SessionID, string(encoded))
}

// LoadMaterializedProjectionTail loads a projection carrying only the end of
// its transcript.
//
// The steady-state poll reloads a session's projection every time anything
// about it moves. Loading the whole transcript to do that is work
// proportional to everything that has ever happened in the conversation —
// 635 MiB and 28,066 items on one measured session — for a view that shows
// the last few hundred entries. This reads the window instead, plus the two
// facts that live outside it, each with one indexed query. See
// core.ProjectionWindow. Both results are nil when the session has no
// projection.
func LoadMaterializedProjectionTail(sessionID string, transcriptLimit int) (*core.MaterializedSession, *core.ProjectionWindow, error) {
	return loadMaterializedProjectionTailFrom(DatabasePath(), sessionID, transcriptLimit)
}

func loadMaterializedProjectionTailFrom(path string, sessionID string, transcriptLimit int) (*core.MaterializedSession, *core.ProjectionWindow, error) {
	// Frontier, mutable transcript bodies, and window metadata must describe
	// one WAL snapshot even if the daemon commits between these queries.
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return nil, nil, err
	}
	transcriptItems, err := readMaterializedTranscript(connection, sessionID, &transcriptLimit)
	if err != nil {
		return nil, nil, err
	}
	var totalItems int
	if err := connection.QueryRow("SELECT COUNT(*) FROM materialized_transcript_items WHERE session_id = ?1", sessionID).Scan(&totalItems); err != nil {
		return nil, nil, err
	}
	window := &core.ProjectionWindow{OmittedItems: max(totalItems-len(transcriptItems), 0)}
	if window.LatestUnreadEventOrdinal, err = readLatestUnreadEventOrdinal(connection, sessionID); err != nil {
		return nil, nil, err
	}
	if window.ProvisionalTitle, err = materializedProvisionalTitle(connection, sessionID); err != nil {
		return nil, nil, err
	}
	if window.LatestTurnStartPosition, err = lastMaterializedTurnStart(connection, sessionID); err != nil {
		return nil, nil, err
	}
	queued, err := readMaterializedQueuedPrompts(connection, sessionID)
	if err != nil {
		return nil, nil, err
	}
	materialized := materializedFromFields(sessionID, fields, transcriptItems, queued)
	if err := materialized.Validate(); err != nil {
		return nil, nil, err
	}
	return &materialized, window, nil
}

// MaterializedEventFrontier reads only the projection's event frontier
// (ordinal and digest). Deciding whether a stored projection already matches
// an archive costs one row this way, instead of deserializing every
// transcript item to compare two integers.
func MaterializedEventFrontier(sessionID string) (uint64, string, bool, error) {
	return materializedEventFrontierFrom(DatabasePath(), sessionID)
}

func materializedEventFrontierFrom(path string, sessionID string) (uint64, string, bool, error) {
	connection, err := openReader(path)
	if err != nil {
		return 0, "", false, err
	}
	defer connection.Close()
	var ordinal uint64
	var digest string
	err = connection.QueryRow(`SELECT applied_event_ordinal, applied_event_digest
             FROM materialized_sessions WHERE session_id = ?1`, sessionID).Scan(&ordinal, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return ordinal, digest, true, nil
}

// ReplaceMaterializedQueuedPrompts replaces a session's durable prompt queue
// without touching its transcript or event frontier. Resume uses this when it
// keeps the stored projection but still has to drop the queue the archive
// carried.
func ReplaceMaterializedQueuedPrompts(sessionID string, queuedPrompts []core.MaterializedQueuedPrompt) error {
	prompts := append([]core.MaterializedQueuedPrompt(nil), queuedPrompts...)
	_, err := submitDatabaseWrite("replace_materialized_queued_prompts", func(*Connection) (unitResult, error) {
		return unitResult{}, replaceMaterializedQueuedPromptsIn(DatabasePath(), sessionID, prompts)
	})
	return err
}

func replaceMaterializedQueuedPromptsIn(path string, sessionID string, queuedPrompts []core.MaterializedQueuedPrompt) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exists, err := sessionExists(tx, sessionID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if err := replaceMaterializedQueue(tx, sessionID, queuedPrompts); err != nil {
		return err
	}
	return tx.Commit()
}

// LoadTranscribedSessionActivity is the activity watermark of every session
// whose projection holds at least one transcript item, by session id.
//
// This is a change token, not a projection: session indexing needs to know
// which live conversations have moved since it last looked, and loading each
// one's transcript to find out would cost the whole corpus every sync.
func LoadTranscribedSessionActivity() (map[string]*int64, error) {
	return LoadTranscribedSessionActivityFrom(DatabasePath())
}

// LoadTranscribedSessionActivityFrom is LoadTranscribedSessionActivity over
// the database at path.
func LoadTranscribedSessionActivityFrom(path string) (map[string]*int64, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query(`SELECT session_id, last_activity_at_ms
         FROM materialized_sessions s
         WHERE EXISTS (
             SELECT 1 FROM materialized_transcript_items i
             WHERE i.session_id = s.session_id
         )`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	activity := map[string]*int64{}
	for rows.Next() {
		var sessionID string
		var lastActivityAtMs *int64
		if err := rows.Scan(&sessionID, &lastActivityAtMs); err != nil {
			return nil, err
		}
		activity[sessionID] = lastActivityAtMs
	}
	return activity, rows.Err()
}

// LoadMaterializedQueuedPrompts loads only the durable prompt queues without
// deserializing transcript rows. Dashboard startup uses this path so work is
// proportional to queued prompts, not to the complete retained conversation
// history.
func LoadMaterializedQueuedPrompts() (map[string][]core.MaterializedQueuedPrompt, error) {
	return loadMaterializedQueuedPromptsFrom(DatabasePath())
}

func loadMaterializedQueuedPromptsFrom(path string) (map[string][]core.MaterializedQueuedPrompt, error) {
	return readAllMaterializedQueuedPrompts(path, func(_ string, err error) error { return err })
}

// LoadMaterializedQueuedPromptsForStartup seeds independent browser queues at
// daemon startup. A malformed queue stays in SQLite for recovery and does not
// hide the other sessions' queues.
func LoadMaterializedQueuedPromptsForStartup() (map[string][]core.MaterializedQueuedPrompt, error) {
	return readAllMaterializedQueuedPrompts(DatabasePath(), func(sessionID string, err error) error {
		slog.Warn("could not seed the session's stored prompt queue", "session_id", sessionID, "error", err)
		return nil
	})
}

// decodeQueuedPrompt decodes one materialized_queued_prompts row's columns.
func decodeQueuedPrompt(sessionID, commandID, kindJSON, contentJSON string, queuedAtMs int64, acceptedOrdinal *uint64) (core.MaterializedQueuedPrompt, error) {
	kind, err := core.UnmarshalQueuedCommandKindJSON([]byte(kindJSON))
	if err != nil {
		return core.MaterializedQueuedPrompt{}, fmt.Errorf("parse materialized queue entry kind for session %s: %w", sessionID, err)
	}
	var content []any
	if err := json.Unmarshal([]byte(contentJSON), &content); err != nil {
		return core.MaterializedQueuedPrompt{}, fmt.Errorf("parse materialized queued prompt for session %s: %w", sessionID, err)
	}
	if content == nil {
		return core.MaterializedQueuedPrompt{}, fmt.Errorf("parse materialized queued prompt for session %s: invalid type: null, expected a sequence", sessionID)
	}
	return core.MaterializedQueuedPrompt{
		CommandID:       commandID,
		Kind:            kind,
		Content:         content,
		QueuedAtMs:      queuedAtMs,
		AcceptedOrdinal: acceptedOrdinal,
	}, nil
}

func readAllMaterializedQueuedPrompts(path string, invalidQueue func(sessionID string, err error) error) (map[string][]core.MaterializedQueuedPrompt, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query(`SELECT session_id, command_id, kind_json, content_json, queued_at_ms, accepted_ordinal
         FROM materialized_queued_prompts
         ORDER BY session_id, ordinal`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	queues := map[string][]core.MaterializedQueuedPrompt{}
	var invalidSession *string
	for rows.Next() {
		row, err := scanSQLRow(rows, 6)
		if err != nil {
			return nil, err
		}
		sessionID, err := sqlRowText(row, 0)
		if err != nil {
			return nil, err
		}
		if invalidSession != nil && *invalidSession == sessionID {
			continue
		}
		prompt, err := func() (core.MaterializedQueuedPrompt, error) {
			commandID, err := sqlRowText(row, 1)
			if err != nil {
				return core.MaterializedQueuedPrompt{}, err
			}
			kindJSON, err := sqlRowText(row, 2)
			if err != nil {
				return core.MaterializedQueuedPrompt{}, err
			}
			contentJSON, err := sqlRowText(row, 3)
			if err != nil {
				return core.MaterializedQueuedPrompt{}, err
			}
			queuedAtMs, err := sqlRowInt64(row, 4)
			if err != nil {
				return core.MaterializedQueuedPrompt{}, err
			}
			var acceptedOrdinal *uint64
			if row[5] != nil {
				ordinal, err := sqlRowUint64(row, 5)
				if err != nil {
					return core.MaterializedQueuedPrompt{}, err
				}
				acceptedOrdinal = &ordinal
			}
			return decodeQueuedPrompt(sessionID, commandID, kindJSON, contentJSON, queuedAtMs, acceptedOrdinal)
		}()
		if err != nil {
			if err := invalidQueue(sessionID, err); err != nil {
				return nil, err
			}
			delete(queues, sessionID)
			id := sessionID
			invalidSession = &id
			continue
		}
		queues[sessionID] = append(queues[sessionID], prompt)
	}
	return queues, rows.Err()
}

func LoadMaterializedSessionFrom(path string, sessionID string) (*core.MaterializedSession, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	return loadMaterializedSessionWith(connection, sessionID)
}

func loadMaterializedSessionWith(connection *Transaction, sessionID string) (*core.MaterializedSession, error) {
	return loadMaterializedSessionBounded(connection, sessionID, nil)
}

// LoadMaterializedRecentTurns is the projection with its transcript cut to
// the session's last turns user turns. Rendering a session's recent turns
// then reads those turns rather than everything that ever happened in it. A
// session with fewer turns is loaded whole.
func LoadMaterializedRecentTurns(sessionID string, turns int) (*core.MaterializedSession, error) {
	return LoadMaterializedRecentTurnsFrom(DatabasePath(), sessionID, turns)
}

func LoadMaterializedRecentTurnsFrom(path string, sessionID string, turns int) (*core.MaterializedSession, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	var limit *int
	if turns == 0 {
		zero := 0
		limit = &zero
	} else {
		var position uint64
		var stableID string
		err := connection.QueryRow(`SELECT position, stable_id
                 FROM materialized_transcript_items
                 WHERE session_id = ?1
                   AND json_extract(
                       CASE
                           WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                           THEN body_json
                           ELSE '{}'
                       END,
                       '$.kind'
                   ) = 'user'
                 ORDER BY position DESC, stable_id DESC
                 LIMIT 1 OFFSET ?2`, sessionID, int64(turns-1)).Scan(&position, &stableID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			// The transcript is ordered by position, then stable id, so the
			// items from the start onward are exactly the newest this many.
			var count int
			if err := connection.QueryRow(`SELECT COUNT(*)
             FROM materialized_transcript_items
             WHERE session_id = ?1
               AND (position > ?2 OR (position = ?2 AND stable_id >= ?3))`,
				sessionID, int64(position), stableID).Scan(&count); err != nil {
				return nil, err
			}
			limit = &count
		}
	}
	return loadMaterializedSessionBounded(connection, sessionID, limit)
}

func loadMaterializedSessionBounded(connection *Transaction, sessionID string, transcriptLimit *int) (*core.MaterializedSession, error) {
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil || fields == nil {
		return nil, err
	}
	transcriptItems, err := readMaterializedTranscript(connection, sessionID, transcriptLimit)
	if err != nil {
		return nil, err
	}
	queued, err := readMaterializedQueuedPrompts(connection, sessionID)
	if err != nil {
		return nil, err
	}
	materialized := materializedFromFields(sessionID, fields, transcriptItems, queued)
	if err := materialized.Validate(); err != nil {
		return nil, err
	}
	return &materialized, nil
}

// materializedSessionFields is everything a projection holds apart from its
// transcript and its queue.
type materializedSessionFields struct {
	appliedEventOrdinal uint64
	appliedEventDigest  string
	lastActivityAtMs    *int64
	lastMessageAtMs     *int64
	execution           core.MaterializedExecutionState
	sessionTitle        *string
	configuration       core.SessionConfiguration
	pendingElicitations []core.ElicitationRequest
	activeTurn          *core.MaterializedTurn
	lastTurnOutcome     *core.MaterializedTurnOutcome
	lastCommandResult   *core.CommandResult
}

func readMaterializedSessionFields(connection Queryer, sessionID string) (*materializedSessionFields, error) {
	var fields materializedSessionFields
	var execution, configurationJSON, pendingElicitationsJSON string
	var runningStartedAtMs *int64
	var activeTurnJSON, lastTurnOutcomeJSON, lastCommandResultJSON, pendingElicitationWords *string
	err := connection.QueryRow(`SELECT applied_event_ordinal, applied_event_digest, last_activity_at_ms, last_agent_text_at_ms,
                    execution_state, running_started_at_ms, session_title, configuration_json,
                    pending_elicitations_json, active_turn_json, last_turn_outcome_json, last_command_result_json,
                    pending_elicitation_words
             FROM materialized_sessions WHERE session_id = ?1`, sessionID).
		Scan(&fields.appliedEventOrdinal, &fields.appliedEventDigest, &fields.lastActivityAtMs, &fields.lastMessageAtMs, &execution,
			&runningStartedAtMs, &fields.sessionTitle, &configurationJSON, &pendingElicitationsJSON,
			&activeTurnJSON, &lastTurnOutcomeJSON, &lastCommandResultJSON, &pendingElicitationWords)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Rust's cfg(test) hook between the frontier and transcript reads.
	afterMaterializedFrontierRead()
	if fields.lastCommandResult, err = parseCommandResult(lastCommandResultJSON); err != nil {
		return nil, err
	}
	if fields.execution, err = parseMaterializedExecution(execution, runningStartedAtMs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(configurationJSON), &fields.configuration); err != nil {
		return nil, fmt.Errorf("parse materialized configuration for session %s: %w", sessionID, err)
	}
	if fields.pendingElicitations, err = parsePendingElicitations(sessionID, pendingElicitationsJSON, pendingElicitationWords); err != nil {
		return nil, err
	}
	if fields.activeTurn, err = decodeMaterializedTurn(activeTurnJSON, sessionID); err != nil {
		return nil, err
	}
	if fields.lastTurnOutcome, err = decodeLastTurnOutcome(lastTurnOutcomeJSON, sessionID); err != nil {
		return nil, err
	}
	return &fields, nil
}

// readMaterializedTranscript reads a session's transcript, oldest first. A
// non-nil limit reads only that many items from the end, walking the
// materialized_transcript_position index backwards so the read costs the rows
// it returns.
func readMaterializedTranscript(connection Queryer, sessionID string, limit *int) ([]*core.TranscriptItem, error) {
	if limit == nil {
		return queryStoredTranscriptItems(connection, sessionID, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                    last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
             ORDER BY position, stable_id`, sessionID)
	}
	items, err := queryStoredTranscriptItems(connection, sessionID, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                    last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
             ORDER BY position DESC, stable_id DESC
             LIMIT ?2`, sessionID, int64(*limit))
	if err != nil {
		return nil, err
	}
	// The bounded query walks the index backwards to bound what it reads;
	// every caller wants the transcript in the order it was written.
	slices.Reverse(items)
	return items, nil
}

// TranscriptItemHeader is the part of a stored transcript item that sits before
// its body in the row, so reading it never touches the body's overflow pages.
// The writer refuses to move Position, to move LastChangedAtMs or
// LatestContentEventOrdinal backwards, so a change to an item's body shows in
// its header. Retention compaction rewrites a settled tool's body without
// moving any of those; it shows in Compacted instead.
type TranscriptItemHeader struct {
	StableID                  string
	Position                  uint64
	LatestContentEventOrdinal *uint64
	LastChangedAtMs           int64
	// Compacted is whether retention spilled the item's full body to a detail
	// file. The column is stored after the body, and typeof() is the one
	// expression SQLite answers from the record header alone, without reading
	// the body's overflow pages (a plain IS NOT NULL does read them).
	Compacted bool
}

// MaterializedTranscriptTail is the part of a session's stored transcript a
// reader needs to resume from a position: the session's title, the header of
// every item, and the decoded items at or after the position. All three come
// from one read snapshot.
type MaterializedTranscriptTail struct {
	SessionTitle *string
	// Headers are every item's header in position, stable id order.
	Headers []TranscriptItemHeader
	// Items are the items with Position at or above the requested position, in
	// the same order.
	Items []*core.TranscriptItem
}

// LoadMaterializedTranscriptTailFrom reads a session's transcript headers and
// the bodies of its items at or after position from. It is nil when the
// session has no projection.
func LoadMaterializedTranscriptTailFrom(path string, sessionID string, from uint64) (*MaterializedTranscriptTail, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	tail := &MaterializedTranscriptTail{}
	err = connection.QueryRow("SELECT session_title FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&tail.SessionTitle)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query(`SELECT stable_id, position, latest_content_event_ordinal, last_changed_at_ms,
                typeof(detail_offset) <> 'null'
         FROM materialized_transcript_items
         WHERE session_id = ?1
         ORDER BY position, stable_id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var header TranscriptItemHeader
		if err := rows.Scan(&header.StableID, &header.Position, &header.LatestContentEventOrdinal, &header.LastChangedAtMs, &header.Compacted); err != nil {
			return nil, err
		}
		tail.Headers = append(tail.Headers, header)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	tail.Items, err = queryStoredTranscriptItems(connection, sessionID, `SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND position >= ?2
         ORDER BY position, stable_id`, sessionID, from)
	if err != nil {
		return nil, err
	}
	return tail, nil
}

func readMaterializedQueuedCommandIDs(connection Queryer, sessionID string) ([]string, error) {
	return committedStrings(connection,
		"SELECT command_id FROM materialized_queued_prompts WHERE session_id = ?1 ORDER BY ordinal", sessionID)
}

func readMaterializedQueuedPrompts(connection Queryer, sessionID string) ([]core.MaterializedQueuedPrompt, error) {
	rows, err := connection.Query(`SELECT command_id, kind_json, content_json, queued_at_ms, accepted_ordinal
         FROM materialized_queued_prompts
         WHERE session_id = ?1
         ORDER BY ordinal`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type stored struct {
		commandID, kindJSON, contentJSON string
		queuedAtMs                       int64
		acceptedOrdinal                  *uint64
	}
	var storedRows []stored
	for rows.Next() {
		var row stored
		if err := rows.Scan(&row.commandID, &row.kindJSON, &row.contentJSON, &row.queuedAtMs, &row.acceptedOrdinal); err != nil {
			return nil, err
		}
		storedRows = append(storedRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prompts := make([]core.MaterializedQueuedPrompt, 0, len(storedRows))
	for _, row := range storedRows {
		prompt, err := decodeQueuedPrompt(sessionID, row.commandID, row.kindJSON, row.contentJSON, row.queuedAtMs, row.acceptedOrdinal)
		if err != nil {
			return nil, err
		}
		prompts = append(prompts, prompt)
	}
	return prompts, nil
}

// LoadSessionQueuedPrompts is a session's queued prompts, in queue order.
func LoadSessionQueuedPrompts(sessionID string) ([]core.MaterializedQueuedPrompt, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	return readMaterializedQueuedPrompts(connection, sessionID)
}

// SaveMaterializedSession replaces a complete projection, primarily when
// seeding a restored checkpoint. Operational SessionRecord metadata and read
// receipts are not modified.
func SaveMaterializedSession(materialized *core.MaterializedSession) error {
	materializedCopy := *materialized
	_, err := submitDatabaseWrite("save_materialized_session", func(*Connection) (unitResult, error) {
		return unitResult{}, SaveMaterializedSessionTo(DatabasePath(), &materializedCopy)
	})
	return err
}

// SaveRestoredMaterializedSession installs a restored projection and its
// mirror mailbox cut in one transaction.
func SaveRestoredMaterializedSession(materialized *core.MaterializedSession, preserveQueue bool, mirrorMailbox *MirrorMailboxSeed, steering *core.SteeringOperation) error {
	if err := materialized.Validate(); err != nil {
		return err
	}
	materializedCopy := *materialized
	var cut *mirrorMailboxCut
	if mirrorMailbox != nil {
		built, err := buildMirrorMailboxCut(mirrorMailbox.Mailbox, mirrorMailbox.Ordinal)
		if err != nil {
			return err
		}
		cut = &built
	}
	_, err := submitDatabaseWrite("save restored projection with mirror mail", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		exists, err := sessionExists(tx, materializedCopy.SessionID)
		if err != nil {
			return unitResult{}, err
		}
		if !exists {
			return unitResult{}, fmt.Errorf("unknown session %s", materializedCopy.SessionID)
		}
		// The replacement must fence generation zero even without a prior row.
		if _, err := tx.Exec("INSERT INTO materialized_sessions(session_id,projection_generation) VALUES (?1,0) ON CONFLICT(session_id) DO NOTHING", materializedCopy.SessionID); err != nil {
			return unitResult{}, err
		}
		var mirrorCutOrdinal *uint64
		if mirrorMailbox != nil {
			ordinal := mirrorMailbox.Ordinal
			mirrorCutOrdinal = &ordinal
		}
		if err := writeMaterializedSessionWithMirrorCut(tx, &materializedCopy, preserveQueue, true, mirrorCutOrdinal); err != nil {
			return unitResult{}, err
		}
		if err := writeSessionSteering(tx, materializedCopy.SessionID, materializedCopy.AppliedEventOrdinal, materializedCopy.AppliedEventDigest, steering); err != nil {
			return unitResult{}, err
		}
		if cut != nil {
			if err := reofferMirrorMailboxEventsInTx(tx, materializedCopy.SessionID, cut, false); err != nil {
				return unitResult{}, err
			}
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// SaveMoveMaterializedSession rebuilds a Move destination's projection
// without taking ownership of its queue.
func SaveMoveMaterializedSession(materialized *core.MaterializedSession) error {
	materializedCopy := *materialized
	_, err := submitDatabaseWrite("save Move projection", func(connection *Connection) (unitResult, error) {
		return unitResult{}, saveMoveMaterializedSessionWith(connection, &materializedCopy)
	})
	return err
}

func saveMoveMaterializedSessionWith(connection *Connection, materialized *core.MaterializedSession) error {
	if err := materialized.Validate(); err != nil {
		return err
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exists, err := sessionExists(tx, materialized.SessionID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("unknown session %s", materialized.SessionID)
	}
	if err := writeMaterializedSession(tx, materialized, true, true); err != nil {
		return err
	}
	return tx.Commit()
}

// RepairMaterializedSessionIfCurrent repairs only the projection whose exact
// cursor the caller observed. A concurrent projector owns its committed
// history, even when repair rewinds.
func RepairMaterializedSessionIfCurrent(materialized *core.MaterializedSession, expectedGeneration uint64, expectedOrdinal uint64, expectedDigest string) (bool, error) {
	materializedCopy := *materialized
	return submitDatabaseWrite("repair_materialized_session_if_current", func(*Connection) (bool, error) {
		return repairMaterializedSessionIfCurrentTo(DatabasePath(), &materializedCopy, expectedGeneration, expectedOrdinal, expectedDigest)
	})
}

func repairMaterializedSessionIfCurrentTo(path string, materialized *core.MaterializedSession, expectedGeneration uint64, expectedOrdinal uint64, expectedDigest string) (bool, error) {
	if err := materialized.Validate(); err != nil {
		return false, err
	}
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := checkGeneration(tx, materialized.SessionID, expectedGeneration); err != nil {
		return false, err
	}
	currentOrdinal, currentDigest := uint64(0), core.RelayEventGenesisDigest
	err = tx.QueryRow("SELECT applied_event_ordinal, applied_event_digest FROM materialized_sessions WHERE session_id=?1",
		materialized.SessionID).Scan(&currentOrdinal, &currentDigest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		currentOrdinal, currentDigest = 0, core.RelayEventGenesisDigest
	}
	if currentOrdinal != expectedOrdinal || currentDigest != expectedDigest {
		return false, nil
	}
	// A connection may already owe an ACK for this durable frontier. That ACK
	// needs no database write, so even a successful CAS cannot authorize
	// rewind.
	if materialized.AppliedEventOrdinal < currentOrdinal {
		return false, fmt.Errorf("refusing projection repair from durable frontier %d:%s to older frontier %d:%s; the durable projection is unchanged",
			currentOrdinal, currentDigest, materialized.AppliedEventOrdinal, materialized.AppliedEventDigest)
	}
	exists, err := sessionExists(tx, materialized.SessionID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("unknown session %s", materialized.SessionID)
	}
	if err := writeMaterializedSession(tx, materialized, false, false); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func SaveMaterializedSessionTo(path string, materialized *core.MaterializedSession) error {
	if err := materialized.Validate(); err != nil {
		return err
	}
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	exists, err := sessionExists(tx, materialized.SessionID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("unknown session %s", materialized.SessionID)
	}
	if err := writeMaterializedSession(tx, materialized, false, true); err != nil {
		return err
	}
	return tx.Commit()
}

// InstallLiveSessionBaseline installs one current-state cut only before any
// attachment establishes history. The notice, live owner state, and both
// native replay phases commit together.
func InstallLiveSessionBaseline(materialized *core.MaterializedSession, baseline core.LiveSessionBaseline, expectedGeneration uint64) (bool, error) {
	materializedCopy := *materialized
	return submitDatabaseWrite("install_live_session_baseline", func(*Connection) (bool, error) {
		return installLiveSessionBaselineTo(DatabasePath(), &materializedCopy, &baseline, expectedGeneration)
	})
}

func installLiveSessionBaselineTo(path string, materialized *core.MaterializedSession, baseline *core.LiveSessionBaseline, expectedGeneration uint64) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	committed := false
	defer trackTxMailboxTargets(tx)(&committed)
	installed, err := installLiveSessionBaselineWith(tx, materialized, baseline, expectedGeneration)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	committed = true
	return installed, nil
}

func installLiveSessionBaselineWith(tx *Transaction, materialized *core.MaterializedSession, baseline *core.LiveSessionBaseline, expectedGeneration uint64) (bool, error) {
	durable, _, err := generationIfPresentWith(tx, materialized.SessionID)
	if err != nil {
		return false, err
	}
	if durable != expectedGeneration {
		return false, &ProjectionSupersededError{
			SessionID:          materialized.SessionID,
			ExpectedGeneration: expectedGeneration,
			DurableGeneration:  durable,
		}
	}
	if err := materialized.Validate(); err != nil {
		return false, err
	}
	if materialized.SessionID != baseline.State.SessionID ||
		materialized.AppliedEventOrdinal != baseline.State.LatestOrdinal ||
		materialized.AppliedEventDigest != baseline.State.LatestDigest {
		return false, errors.New("live baseline projection does not match its worker cut")
	}
	exists, err := sessionExists(tx, materialized.SessionID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("unknown session %s", materialized.SessionID)
	}
	var frontier uint64
	err = tx.QueryRow("SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1", materialized.SessionID).Scan(&frontier)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && frontier > 0 {
		return false, nil
	}
	cursor := core.RelayCursor{Ordinal: baseline.State.LatestOrdinal, Digest: baseline.State.LatestDigest}
	if err := seedAdoptedNativeAgents(tx, materialized.SessionID, baseline.State.NativeAgents, &cursor, 0); err != nil {
		return false, err
	}
	if staged := baseline.NativeAgentReplay; staged != nil {
		if _, err := tx.Exec("INSERT OR IGNORE INTO native_agent_replay(owner) VALUES (?1)", materialized.SessionID); err != nil {
			return false, err
		}
		if err := seedAdoptedNativeAgents(tx, materialized.SessionID, *staged, &cursor, 1); err != nil {
			return false, err
		}
	}
	if err := writeMaterializedSession(tx, materialized, false, false); err != nil {
		return false, err
	}
	for _, pin := range baseline.FinishedKeyPins {
		if pin.PinID == "" || !core.IsSubagentFinishedKey(pin.EventKey) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,pin_id) VALUES (?1,?2,?3,0,?4)
 ON CONFLICT(session_id,event_key) DO UPDATE SET pin_id=excluded.pin_id, accepted_ordinal=COALESCE(mailbox_delivery_state.accepted_ordinal,excluded.accepted_ordinal)`, materialized.SessionID, pin.EventKey, baseline.State.LatestOrdinal, pin.PinID); err != nil {
			return false, err
		}
		if _, err := reconcileProjectedReceiptWith(tx, materialized.SessionID, pin.EventKey); err != nil {
			return false, err
		}
	}
	// The baseline carries the worker's full operational state at this cut, so
	// its steering is known even when no steering event was projected yet.
	if err := writeSessionSteering(tx, materialized.SessionID, baseline.State.LatestOrdinal, baseline.State.LatestDigest, baseline.State.Steering); err != nil {
		return false, err
	}
	var turnID *uint64
	if materialized.ActiveTurn != nil {
		turnID = materialized.ActiveTurn.AcceptedOrdinal
	}
	for _, request := range materialized.PendingElicitations {
		recordedAtMs := core.EpochMillis()
		if materialized.LastActivityAtMs != nil {
			recordedAtMs = *materialized.LastActivityAtMs
		}
		request := request
		if err := insertAPIEvent(tx, materialized.SessionID, recordedAtMs, core.ApiEventDataInputRequired{
			Request: &request,
			TurnID:  turnID,
		}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// harnessTouchAt is the SQL for the ordinal of the last projected event that
// may have reached the harness, as of the frontier whose digest is the SQL
// expression digest. A projection page records it with the frontier it
// reached (harness_touch_ordinal, harness_touch_digest); an install pins the
// value at the frontier it lands on (harness_touch_base_ordinal,
// harness_touch_base_digest), so rolling a projection back to that frontier
// returns its value. A frontier neither recorded, which a store from before
// revision 239 or an older daemon leaves, counts every event through it:
// fallback is that frontier's ordinal. Like a generation advance, an equal
// ordinal and digest is taken as the same history (the digest covers the
// ordinal).
func harnessTouchAt(digest, fallback string) string {
	return fmt.Sprintf(`CASE WHEN materialized_sessions.harness_touch_digest = %[1]s THEN materialized_sessions.harness_touch_ordinal
     WHEN materialized_sessions.harness_touch_base_digest = %[1]s THEN materialized_sessions.harness_touch_base_ordinal
     ELSE %[2]s END`, digest, fallback)
}

// harnessTouchAtFrontier is harnessTouchAt for the row's own frontier.
var harnessTouchAtFrontier = harnessTouchAt("materialized_sessions.applied_event_digest", "materialized_sessions.applied_event_ordinal")

// ProjectionPage is one relay page being applied inside a single write
// transaction. The relay retains everything past the last acknowledgement,
// so a page that fails part-way rolls back to the previous durable frontier
// and is simply redelivered. Only a committed page may be acknowledged.
type ProjectionPage struct {
	sessionID      string
	transaction    *Transaction
	appliedOrdinal uint64
	appliedDigest  string
	// inputRequiredEventFrontier survives a projection reset so historical
	// forms never become new mail.
	inputRequiredEventFrontier uint64
	operatorAwayEventFrontier  uint64
	// harnessTouchOrdinal is the ordinal of the last event that may have
	// reached the harness (core.MaterializedSessionMutation.OutsideHarness).
	harnessTouchOrdinal uint64
	dirty               bool
	mailboxChanged      bool
	reportChanged       bool
	pending             core.MaterializedSessionMutation
	// pendingTranscript is keyed by stable id; Flush writes it in key order,
	// as Rust's BTreeMap iterates.
	pendingTranscript map[string]*pendingTranscriptMutation
	pendingTurns      []core.MaterializedTurnOutcome
	pendingQuietTurns []core.MaterializedTurnOutcome
	// usageConfiguration: configuration changes are coalesced for the
	// session, but selection is captured at each turn start before later
	// events can overwrite it.
	usageConfiguration core.SessionConfiguration
	pendingEvents      []pendingAPIEvent
	// steering is the worker-owned steering state at this page's committed
	// frontier, and queuedCommandIDs the queue the fold uses to resolve a
	// hold whose prompt is gone. Until a page has observed a steering
	// lifecycle, the projection does not know the state and must not claim
	// it.
	steering         *core.SteeringOperation
	steeringKnown    bool
	queuedCommandIDs []string
}

type pendingTranscriptMutation struct {
	finalMutation      core.TranscriptMutation
	removeBeforeUpsert bool
}

// pendingAPIEvent is one entry of ProjectionPage.pendingEvents: Rust's
// `(i64, ApiEventData)`, the receipt time and the event.
type pendingAPIEvent struct {
	recordedAtMs int64
	event        core.ApiEventData
}

// Apply applies the projection effects of the next relay event to the open
// page, including its steering transition (mutation.Steering). The event
// must continue the chain the page has reached so far, which is the
// persisted frontier plus every event already applied to this page.
func (p *ProjectionPage) Apply(eventOrdinal uint64, previousEventDigest string, eventDigest string, mutation *core.MaterializedSessionMutation) (core.ProjectionApplyOutcome, error) {
	if eventOrdinal == 0 {
		return 0, errors.New("relay event ordinal must be positive")
	}
	// A v2 event carries no chain link (empty previous digest). Its
	// continuity to the projection frontier is proven by ordinal contiguity
	// plus the attach cursor the controller validated against the worker, not
	// by an in-record back-reference; divergence is caught there, before any
	// event is applied.
	chained := previousEventDigest != ""
	if chained {
		if err := core.ValidateRelayEventDigest(previousEventDigest, "previous relay event digest"); err != nil {
			return 0, err
		}
	}
	if err := core.ValidateRelayEventFrontier(eventOrdinal, eventDigest, "relay event frontier"); err != nil {
		return 0, err
	}
	sessionID := p.sessionID
	applied := p.appliedOrdinal
	if eventOrdinal < applied {
		return core.ProjectionApplyOutcomeAlreadyApplied, nil
	}
	if eventOrdinal == applied {
		if eventDigest != p.appliedDigest {
			return 0, fmt.Errorf("relay event digest mismatch for session %s at ordinal %d: projection has %s, received %s",
				sessionID, eventOrdinal, p.appliedDigest, eventDigest)
		}
		return core.ProjectionApplyOutcomeAlreadyApplied, nil
	}
	if applied == math.MaxUint64 {
		return 0, errors.New("materialized event ordinal overflow")
	}
	expected := applied + 1
	if eventOrdinal != expected {
		return 0, fmt.Errorf("relay event gap for session %s: expected ordinal %d, received %d", sessionID, expected, eventOrdinal)
	}
	if chained && previousEventDigest != p.appliedDigest {
		return 0, fmt.Errorf("relay event chain diverged for session %s before ordinal %d: projection has %s, event follows %s",
			sessionID, eventOrdinal, p.appliedDigest, previousEventDigest)
	}

	if len(mutation.MailboxDeliveries) > 0 || mutation.ClearMailbox {
		p.mailboxChanged = true
	}
	for _, delivery := range mutation.MailboxDeliveries {
		now := int64(0)
		if mutation.LastActivityAtMs != nil {
			now = *mutation.LastActivityAtMs
		}
		switch delivery := delivery.(type) {
		case core.MaterializedMailboxDeliveryEventAccepted:
			if _, err := p.transaction.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,sender_session_id,from_parent,accepted_ordinal,updated_at_ms) VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(session_id,event_key) DO UPDATE SET sender_session_id=COALESCE(mailbox_delivery_state.sender_session_id,excluded.sender_session_id), from_parent=MAX(mailbox_delivery_state.from_parent,excluded.from_parent), accepted_ordinal=COALESCE(mailbox_delivery_state.accepted_ordinal,excluded.accepted_ordinal), updated_at_ms=excluded.updated_at_ms",
				sessionID, delivery.EventKey, delivery.SenderSessionID, delivery.FromParent, int64(delivery.Ordinal), now); err != nil {
				return 0, err
			}
			if _, err := reconcileProjectedReceiptWith(p.transaction, sessionID, delivery.EventKey); err != nil {
				return 0, err
			}
		case core.MaterializedMailboxDeliveryEventClaimedByCommand:
			for _, key := range delivery.EventKeys {
				if _, err := p.transaction.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,carrier_command_id,claimed_ordinal,updated_at_ms) VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(session_id,event_key) DO UPDATE SET delivery_path=excluded.delivery_path, carrier_command_id=excluded.carrier_command_id, claimed_ordinal=excluded.claimed_ordinal, discarded_reason=NULL, updated_at_ms=excluded.updated_at_ms",
					sessionID, key, mailboxPath(delivery.Path), delivery.CarrierCommandID, int64(delivery.Ordinal), now); err != nil {
					return 0, err
				}
			}
		case core.MaterializedMailboxDeliveryEventExplicitlyAcknowledged:
			for _, key := range delivery.EventKeys {
				if _, err := p.transaction.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,explicitly_acknowledged,claimed_ordinal,updated_at_ms) VALUES (?1,?2,?3,1,?4,?5) ON CONFLICT(session_id,event_key) DO UPDATE SET delivery_path=excluded.delivery_path, explicitly_acknowledged=1, claimed_ordinal=excluded.claimed_ordinal, discarded_reason=NULL, updated_at_ms=excluded.updated_at_ms",
					sessionID, key, mailboxPath(delivery.Path), int64(delivery.Ordinal), now); err != nil {
					return 0, err
				}
			}
		}
	}
	for _, pin := range mutation.FinishedKeyPins {
		if pin.PinID == "" || !core.IsSubagentFinishedKey(pin.EventKey) {
			continue
		}
		if _, err := p.transaction.Exec("UPDATE mailbox_delivery_state SET pin_id=?3 WHERE session_id=?1 AND event_key=?2", sessionID, pin.EventKey, pin.PinID); err != nil {
			return 0, err
		}
	}
	if mutation.NativeAgent != nil {
		if err := applyNativeAgentEvent(p.transaction, sessionID, mutation.NativeAgent); err != nil {
			return 0, err
		}
	}
	if mutation.ClearMailbox {
		if err := clearMailboxWith(p.transaction, sessionID, eventOrdinal); err != nil {
			return 0, err
		}
	}
	// Persisted in materialized_sessions.last_agent_text_at_ms (the column
	// keeps its original name; it now holds agent and user text time).
	if text := mutation.LastMessageAtMs; text != nil && (p.pending.LastMessageAtMs == nil || *text > *p.pending.LastMessageAtMs) {
		p.pending.LastMessageAtMs = text
	}
	if activityAtMs := mutation.LastActivityAtMs; activityAtMs != nil {
		latest := *activityAtMs
		if p.pending.LastActivityAtMs != nil {
			latest = max(*p.pending.LastActivityAtMs, latest)
		}
		p.pending.LastActivityAtMs = &latest
	}
	if mutation.Execution != nil {
		execution := *mutation.Execution
		p.pending.Execution = &execution
	}
	if mutation.SessionTitle != nil {
		title := *mutation.SessionTitle
		if title != nil && isRustBlank(*title) {
			return 0, errors.New("materialized session title cannot be empty")
		}
		var copied *string
		if title != nil {
			text := *title
			copied = &text
		}
		p.pending.SessionTitle = &copied
	}
	if mutation.Configuration != nil {
		p.usageConfiguration = *mutation.Configuration
		configuration := *mutation.Configuration
		p.pending.Configuration = &configuration
	}
	if p.pendingTranscript == nil {
		p.pendingTranscript = map[string]*pendingTranscriptMutation{}
	}
	for _, itemMutation := range mutation.Transcript {
		switch change := itemMutation.(type) {
		case core.TranscriptMutationUpsert:
			item := change.Item
			if err := item.Validate(eventOrdinal); err != nil {
				return 0, err
			}
			entry, ok := p.pendingTranscript[item.StableID]
			if !ok {
				entry = &pendingTranscriptMutation{finalMutation: core.TranscriptMutationUpsert{Item: item}}
				p.pendingTranscript[item.StableID] = entry
			}
			if _, removed := entry.finalMutation.(core.TranscriptMutationRemove); removed {
				entry.removeBeforeUpsert = true
			}
			entry.finalMutation = core.TranscriptMutationUpsert{Item: item}
		case core.TranscriptMutationRemove:
			if isRustBlank(change.StableID) {
				return 0, errors.New("cannot remove a transcript item with an empty stable id")
			}
			removed := core.TranscriptMutationRemove{StableID: change.StableID}
			if entry, ok := p.pendingTranscript[change.StableID]; ok {
				entry.finalMutation = removed
			} else {
				p.pendingTranscript[change.StableID] = &pendingTranscriptMutation{finalMutation: removed}
			}
		}
	}
	if mutation.QueuedPrompts != nil {
		p.queuedCommandIDs = make([]string, 0, len(*mutation.QueuedPrompts))
		for _, queued := range *mutation.QueuedPrompts {
			p.queuedCommandIDs = append(p.queuedCommandIDs, queued.CommandID)
		}
		queued := append([]core.MaterializedQueuedPrompt(nil), (*mutation.QueuedPrompts)...)
		p.pending.QueuedPrompts = &queued
	}
	if mutation.PendingElicitations != nil {
		pending := append([]core.ElicitationRequest(nil), (*mutation.PendingElicitations)...)
		p.pending.PendingElicitations = &pending
	}
	p.pending.ConfigResults = append(p.pending.ConfigResults, mutation.ConfigResults...)
	p.pending.AcceptedCommands = append(p.pending.AcceptedCommands, mutation.AcceptedCommands...)
	p.pending.CompletedCommands = append(p.pending.CompletedCommands, mutation.CompletedCommands...)
	if commandID := mutation.RequeuedCommandID; commandID != "" {
		if err := forgetTurnSelection(p.transaction, sessionID, commandID); err != nil {
			return 0, err
		}
	}
	if mutation.ActiveTurn != nil {
		turn := *mutation.ActiveTurn
		if turn != nil && turn.SteeredInto == nil {
			startedAtMs := turn.StartedAtMs
			if err := recordTurnSelectionAt(p.transaction, sessionID, turn.CommandID, &p.usageConfiguration, &startedAtMs); err != nil {
				return 0, err
			}
		}
		var copied *core.MaterializedTurn
		if turn != nil {
			value := *turn
			copied = &value
		}
		p.pending.ActiveTurn = &copied
	}
	if mutation.ClearTurnOutcome {
		p.pending.ClearTurnOutcome = true
		p.pending.LastTurnOutcome = nil
	}
	if mutation.LastTurnOutcome != nil {
		outcome := *mutation.LastTurnOutcome
		p.pendingTurns = append(p.pendingTurns, outcome)
		p.pending.LastTurnOutcome = &outcome
	}
	if turn := mutation.QuietTurnStarted; turn != nil {
		if err := recordTurnSelectionAt(p.transaction, sessionID, turn.CommandID, &p.usageConfiguration, &turn.StartedAtMs); err != nil {
			return 0, err
		}
	}
	if mutation.QuietTurn != nil {
		p.pendingQuietTurns = append(p.pendingQuietTurns, *mutation.QuietTurn)
	}
	if mutation.LastCommandResult != nil {
		result := *mutation.LastCommandResult
		p.pending.LastCommandResult = &result
	}
	if mutation.ProviderCost != nil {
		cost := *mutation.ProviderCost
		p.pending.ProviderCost = &cost
	}
	recordedAtMs := int64(0)
	if mutation.LastActivityAtMs != nil {
		recordedAtMs = *mutation.LastActivityAtMs
	}
	for _, event := range mutation.APIEvents {
		switch event.(type) {
		case core.ApiEventDataInputRequired:
			if eventOrdinal <= p.inputRequiredEventFrontier {
				continue
			}
		case core.ApiEventDataInputResolved:
			if eventOrdinal <= p.operatorAwayEventFrontier {
				continue
			}
		}
		p.pendingEvents = append(p.pendingEvents, pendingAPIEvent{recordedAtMs: recordedAtMs, event: event})
	}
	outsideHarness := mutation.OutsideHarness
	if mutation.StartedCommandID != "" {
		kind, err := p.acceptedCommandKind(mutation.StartedCommandID)
		if err != nil {
			return 0, err
		}
		outsideHarness = core.RelayCommandKindRunsOutsideHarness(kind)
	}
	p.appliedOrdinal = eventOrdinal
	p.appliedDigest = eventDigest
	if !outsideHarness {
		p.harnessTouchOrdinal = max(p.harnessTouchOrdinal, eventOrdinal)
	}
	// After the queue update, so a queue removal in the same event resolves
	// a hold.
	p.applySteering(mutation.Steering)
	p.dirty = true
	return core.ProjectionApplyOutcomeApplied, nil
}

// ApplyUnreadable applies the tombstone of an event the worker could not
// read. Whatever steering transition that event carried is lost, so the page
// forgets the steering state; it stays unknown until a later transition
// states it again.
func (p *ProjectionPage) ApplyUnreadable(eventOrdinal uint64, previousEventDigest string, eventDigest string, mutation *core.MaterializedSessionMutation) (core.ProjectionApplyOutcome, error) {
	outcome, err := p.Apply(eventOrdinal, previousEventDigest, eventDigest, mutation)
	if err != nil || outcome != core.ProjectionApplyOutcomeApplied {
		return outcome, err
	}
	p.steering, p.steeringKnown = nil, false
	return outcome, nil
}

// applySteering folds one event's steering transition (nil for none) into
// the page.
func (p *ProjectionPage) applySteering(transition core.SteeringEvent) {
	if transition != nil {
		// An unconfirmed delivery or interrupted steer names an operation
		// this projection never saw queued (its state predates the
		// projection); without the operation there is no held prompt to
		// record, so the state stays unknown. Every other transition is an
		// outcome whose result the projection can state.
		if !p.steeringKnown {
			switch transition.(type) {
			case core.SteeringEventDeliveryUnconfirmed, core.SteeringEventInterrupted:
			default:
				p.steeringKnown = true
			}
		}
		p.steering = core.SteeringEventApply(transition, p.steering)
	}
	p.steering = core.SteeringEventFinalize(p.steering, p.queuedCommandIDs)
}

// acceptedCommandKind is the kind the page's session accepted a command
// with: this page's latest acceptance of it, else its stored row. It is empty
// when the kind is not known, as for a row written before revision 238.
func (p *ProjectionPage) acceptedCommandKind(commandID string) (core.RelayCommandKind, error) {
	for _, accepted := range slices.Backward(p.pending.AcceptedCommands) {
		if accepted.CommandID == commandID {
			return accepted.Kind, nil
		}
	}
	var kind sql.NullString
	err := p.transaction.QueryRow("SELECT command_kind FROM materialized_accepted_commands WHERE session_id = ?1 AND command_id = ?2 AND discarded = 0",
		p.sessionID, commandID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return core.RelayCommandKind(kind.String), nil
}

// HarnessTouchOrdinal is the ordinal of the last event, committed or applied
// to this page, that may have reached the harness.
func (p *ProjectionPage) HarnessTouchOrdinal() uint64 {
	return p.harnessTouchOrdinal
}

// SetResolvedTitle publishes a session title with the same SQLite commit as
// its relay page. A checkpoint can retire the actor immediately after this
// commit.
func (p *ProjectionPage) SetResolvedTitle(title *string) error {
	_, err := p.transaction.Exec(`UPDATE sessions SET acp_session_title = ?2
             WHERE session_id = ?1 AND acp_session_title IS NOT ?2`,
		p.sessionID, title)
	return err
}

// Flush persists the coalesced final state of this page. Intermediate event
// frontiers are useful only for chain validation: a page commits or rolls
// back as a unit, so writing them individually adds no recovery value.
func (p *ProjectionPage) Flush() error {
	if !p.dirty {
		return nil
	}
	tx := p.transaction
	sessionID := p.sessionID
	if p.pending.Execution != nil {
		state, startedAtMs := materializedExecutionColumns(*p.pending.Execution)
		if _, err := tx.Exec(`UPDATE materialized_sessions
                 SET execution_state = ?2, running_started_at_ms = ?3
                 WHERE session_id = ?1`, sessionID, state, startedAtMs); err != nil {
			return err
		}
	}
	if p.pending.SessionTitle != nil {
		if _, err := tx.Exec("UPDATE materialized_sessions SET session_title = ?2 WHERE session_id = ?1", sessionID, *p.pending.SessionTitle); err != nil {
			return err
		}
	}
	if p.pending.Configuration != nil {
		configuration, err := databaseMarshalJSON(p.pending.Configuration)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE materialized_sessions SET configuration_json = ?2 WHERE session_id = ?1", sessionID, string(configuration)); err != nil {
			return err
		}
	}
	for _, stableID := range slices.Sorted(maps.Keys(p.pendingTranscript)) {
		pending := p.pendingTranscript[stableID]
		switch change := pending.finalMutation.(type) {
		case core.TranscriptMutationUpsert:
			// A remove followed by an upsert deliberately starts a new item
			// identity. Preserve that boundary even though other repeated
			// updates are coalesced to one write.
			if pending.removeBeforeUpsert {
				if _, err := tx.Exec(`DELETE FROM materialized_transcript_items
                             WHERE session_id = ?1 AND stable_id = ?2`, sessionID, change.Item.StableID); err != nil {
					return err
				}
			}
			item := change.Item
			if err := upsertTranscriptItem(tx, sessionID, &item); err != nil {
				return err
			}
		case core.TranscriptMutationRemove:
			if _, err := tx.Exec(`DELETE FROM materialized_transcript_items
                         WHERE session_id = ?1 AND stable_id = ?2`, sessionID, change.StableID); err != nil {
				return err
			}
		}
	}
	projectHistoryPage(p)
	if p.pending.QueuedPrompts != nil {
		p.reportChanged = true
		if err := replaceMaterializedQueue(tx, sessionID, *p.pending.QueuedPrompts); err != nil {
			return err
		}
	}
	if p.pending.PendingElicitations != nil {
		questions, words, err := pendingElicitationColumns(*p.pending.PendingElicitations)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE materialized_sessions
                 SET pending_elicitations_json = ?2, pending_elicitation_words = ?3 WHERE session_id = ?1`, sessionID, questions, words); err != nil {
			return err
		}
	}
	for _, pending := range p.pendingEvents {
		if err := insertAPIEvent(tx, sessionID, pending.recordedAtMs, pending.event); err != nil {
			return err
		}
	}
	if len(p.pendingTurns) > 0 {
		p.reportChanged = true
	}
	for i := range p.pendingTurns {
		turn := &p.pendingTurns[i]
		if _, err := tx.Exec("DELETE FROM materialized_accepted_commands WHERE session_id = ?1 AND command_id = ?2 AND discarded = 1", sessionID, turn.CommandID); err != nil {
			return err
		}
		body, err := serializeTurnOutcome(turn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body) VALUES (?1, ?2, ?3, ?4, ?5)",
			sessionID, turn.CommandID, turn.CompletedOrdinal, turn.TurnStartPosition, body); err != nil {
			return err
		}
	}
	for i := range p.pendingQuietTurns {
		turn := &p.pendingQuietTurns[i]
		body, err := serializeTurnOutcome(turn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO session_quiet_turn_usage(session_id, command_id, completed_ordinal, body) VALUES (?1, ?2, ?3, ?4)",
			sessionID, turn.CommandID, turn.CompletedOrdinal, body); err != nil {
			return err
		}
	}
	if p.pending.ProviderCost != nil {
		cost, err := databaseMarshalJSON(p.pending.ProviderCost)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO session_provider_cost(session_id, body) VALUES (?1, ?2)", sessionID, string(cost)); err != nil {
			return err
		}
	}
	for _, accepted := range p.pending.AcceptedCommands {
		var kind any
		if accepted.Kind != "" {
			kind = string(accepted.Kind)
		}
		if _, err := tx.Exec("INSERT INTO materialized_accepted_commands(session_id, command_id, accepted_ordinal, command_digest, terminal_ordinal, discarded, command_kind) VALUES (?1, ?2, ?3, ?4, NULL, 0, ?5) ON CONFLICT(session_id, command_id) DO UPDATE SET accepted_ordinal=excluded.accepted_ordinal, command_digest=excluded.command_digest, terminal_ordinal=NULL, discarded=0, command_kind=excluded.command_kind", sessionID, accepted.CommandID, accepted.AcceptedOrdinal, accepted.CommandDigest, kind); err != nil {
			return err
		}
		if err := recordLateStartupTurnWith(tx, sessionID, &accepted); err != nil {
			return err
		}
	}
	// A replay can queue the same ID after its earlier completion in this page.
	for _, completed := range p.pending.CompletedCommands {
		if _, err := tx.Exec("UPDATE materialized_accepted_commands SET terminal_ordinal = ?3 WHERE session_id = ?1 AND command_id = ?2 AND discarded = 0 AND accepted_ordinal <= ?3", sessionID, completed.CommandID, completed.TerminalOrdinal); err != nil {
			return err
		}
	}
	for _, result := range p.pending.ConfigResults {
		words, err := optionalJSONColumn(result.Words)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO api_config_results(session_id, command_id, error, words) VALUES (?1, ?2, ?3, ?4)", sessionID, result.ConfigID, result.Value, words); err != nil {
			return err
		}
	}
	if p.pending.ActiveTurn != nil {
		activeTurn, err := optionalJSONColumn(*p.pending.ActiveTurn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE materialized_sessions SET active_turn_json = ?2 WHERE session_id = ?1", sessionID, activeTurn); err != nil {
			return err
		}
	}
	if p.pending.ClearTurnOutcome {
		if _, err := tx.Exec("UPDATE materialized_sessions SET last_turn_outcome_json = NULL WHERE session_id = ?1", sessionID); err != nil {
			return err
		}
	}
	if p.pending.LastTurnOutcome != nil {
		body, err := serializeTurnOutcome(p.pending.LastTurnOutcome)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE materialized_sessions
                 SET last_turn_outcome_json = ?2 WHERE session_id = ?1`, sessionID, body); err != nil {
			return err
		}
	}
	if p.pending.LastCommandResult != nil {
		result, err := commandResultColumn(p.pending.LastCommandResult)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE materialized_sessions SET last_command_result_json = ?2 WHERE session_id = ?1", sessionID, result); err != nil {
			return err
		}
	}
	if p.steeringKnown {
		if err := writeSessionSteering(tx, sessionID, p.appliedOrdinal, p.appliedDigest, p.steering); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE materialized_sessions
             SET last_activity_at_ms = CASE
                     WHEN ?2 IS NULL THEN last_activity_at_ms
                     WHEN last_activity_at_ms IS NULL OR last_activity_at_ms < ?2 THEN ?2
                     ELSE last_activity_at_ms
                 END,
                 last_agent_text_at_ms = CASE WHEN ?5 IS NULL THEN last_agent_text_at_ms WHEN last_agent_text_at_ms IS NULL OR last_agent_text_at_ms < ?5 THEN ?5 ELSE last_agent_text_at_ms END,
                 applied_event_ordinal = ?3,
                 applied_event_digest = ?4,
                 input_required_event_frontier = max(input_required_event_frontier, ?3),
                 operator_away_event_frontier = max(operator_away_event_frontier, ?3),
                 harness_touch_ordinal = ?6,
                 harness_touch_digest = ?4
             WHERE session_id = ?1`,
		sessionID, p.pending.LastActivityAtMs, p.appliedOrdinal, p.appliedDigest, p.pending.LastMessageAtMs, p.harnessTouchOrdinal)
	return err
}

// ApplyProjectionPage applies one relay page in a single transaction. fill
// feeds the page's events through ProjectionPage.Apply; the projection
// changes and the event frontier commit together only when fill succeeds, so
// callers may acknowledge the page's last ordinal to the relay after this
// returns.
func ApplyProjectionPage[T any](sessionID string, expectedGeneration uint64, fill func(*ProjectionPage) (T, error)) (T, error) {
	return submitDatabaseWrite("apply_projection_page", func(connection *Connection) (T, error) {
		return applyProjectionPageWith(connection, sessionID, expectedGeneration, fill)
	})
}

// applyProjectionPageTo is test-only in Rust.
func applyProjectionPageTo[T any](path string, sessionID string, expectedGeneration uint64, fill func(*ProjectionPage) (T, error)) (T, error) {
	connection, err := open(path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer connection.Close()
	return applyProjectionPageWith(connection, sessionID, expectedGeneration, fill)
}

func applyProjectionPageWith[T any](connection *Connection, sessionID string, expectedGeneration uint64, fill func(*ProjectionPage) (T, error)) (T, error) {
	var zero T
	transaction, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return zero, err
	}
	// Rolling back on failure leaves the projection at the frontier the relay
	// last saw acknowledged.
	defer transaction.Rollback()
	committed := false
	defer trackTxMailboxTargets(transaction)(&committed)
	page, err := loadProjectionPage(transaction, sessionID, expectedGeneration)
	if err != nil {
		return zero, err
	}
	filled, err := fill(page)
	if err != nil {
		return zero, err
	}
	if err := page.Flush(); err != nil {
		return zero, err
	}
	if err := commitProjectionPage(page); err != nil {
		return zero, err
	}
	committed = true
	if page.reportChanged && !page.mailboxChanged {
		NotifyReportTargetChanged(page.sessionID)
	}
	return filled, nil
}

func commitProjectionPage(page *ProjectionPage) error {
	if page.mailboxChanged {
		recordTxMailboxTarget(page.transaction, page.sessionID)
	}
	return page.transaction.Commit()
}

func loadProjectionPage(transaction *Transaction, sessionID string, expectedGeneration uint64) (*ProjectionPage, error) {
	if err := checkGeneration(transaction, sessionID, expectedGeneration); err != nil {
		return nil, err
	}
	page := &ProjectionPage{sessionID: sessionID, transaction: transaction, pendingTranscript: map[string]*pendingTranscriptMutation{}}
	err := transaction.QueryRow(`SELECT applied_event_ordinal, applied_event_digest, input_required_event_frontier, operator_away_event_frontier,
                 `+harnessTouchAtFrontier+`
             FROM materialized_sessions WHERE session_id = ?1`, sessionID).
		Scan(&page.appliedOrdinal, &page.appliedDigest, &page.inputRequiredEventFrontier, &page.operatorAwayEventFrontier,
			&page.harnessTouchOrdinal)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	if err != nil {
		return nil, err
	}
	if err := core.ValidateRelayEventFrontier(page.appliedOrdinal, page.appliedDigest, "persisted relay event frontier"); err != nil {
		return nil, err
	}
	fields, err := readMaterializedSessionFields(transaction, sessionID)
	if err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("projection session disappeared")
	}
	page.usageConfiguration = fields.configuration
	storedSteering, err := readSessionSteering(transaction, sessionID)
	if err != nil {
		return nil, err
	}
	page.steeringKnown = storedSteering != nil &&
		storedSteering.ThroughOrdinal == page.appliedOrdinal && storedSteering.ThroughDigest == page.appliedDigest
	if page.steeringKnown {
		page.steering = storedSteering.Steering
	}
	queued, err := readMaterializedQueuedPrompts(transaction, sessionID)
	if err != nil {
		return nil, err
	}
	page.queuedCommandIDs = make([]string, 0, len(queued))
	for _, prompt := range queued {
		page.queuedCommandIDs = append(page.queuedCommandIDs, prompt.CommandID)
	}
	return page, nil
}

// ApplyProjectionEvent applies exactly one relay event, as a page of one.
func ApplyProjectionEvent(sessionID string, expectedGeneration uint64, eventOrdinal uint64, previousEventDigest string, eventDigest string, mutation *core.MaterializedSessionMutation) (core.ProjectionApplyOutcome, error) {
	return submitDatabaseWrite("apply_projection_event", func(connection *Connection) (core.ProjectionApplyOutcome, error) {
		return applyProjectionPageWith(connection, sessionID, expectedGeneration, func(page *ProjectionPage) (core.ProjectionApplyOutcome, error) {
			return page.Apply(eventOrdinal, previousEventDigest, eventDigest, mutation)
		})
	})
}

// applyProjectionEventTo is test-only in Rust.
func applyProjectionEventTo(path string, sessionID string, expectedGeneration uint64, eventOrdinal uint64, previousEventDigest string, eventDigest string, mutation *core.MaterializedSessionMutation) (core.ProjectionApplyOutcome, error) {
	return applyProjectionPageTo(path, sessionID, expectedGeneration, func(page *ProjectionPage) (core.ProjectionApplyOutcome, error) {
		return page.Apply(eventOrdinal, previousEventDigest, eventDigest, mutation)
	})
}

// AdvanceViewedThroughEventOrdinal advances the persisted detach/read receipt
// monotonically. A receipt cannot acknowledge an event the controller
// projection has not durably applied.
func AdvanceViewedThroughEventOrdinal(sessionID string, through uint64) (uint64, error) {
	return submitDatabaseWrite("advance_viewed_through_event_ordinal", func(*Connection) (uint64, error) {
		return advanceViewedThroughEventOrdinalTo(DatabasePath(), sessionID, through)
	})
}

func advanceViewedThroughEventOrdinalTo(path string, sessionID string, through uint64) (uint64, error) {
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var applied uint64
	err = tx.QueryRow("SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id = ?1", sessionID).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("unknown session %s", sessionID)
	}
	if err != nil {
		return 0, err
	}
	if through > applied {
		return 0, fmt.Errorf("cannot acknowledge event ordinal %d for session %s; projection is at %d", through, sessionID, applied)
	}
	if _, err := tx.Exec(`UPDATE sessions
         SET viewed_through_event_ordinal = max(viewed_through_event_ordinal, ?2)
         WHERE session_id = ?1`, sessionID, through); err != nil {
		return 0, err
	}
	var receipt uint64
	if err := tx.QueryRow("SELECT viewed_through_event_ordinal FROM sessions WHERE session_id = ?1", sessionID).Scan(&receipt); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return receipt, nil
}

var errTranscriptDecode = errors.New("parse materialized transcript body")

// decodeTranscriptBody decodes a stored transcript body, merging runs of
// streamed text chunks.
//
// Rows written before streamed text was merged on the way in hold one chunk
// per token, which costs far more memory decoded than the text it carries.
// Collapsing them here shrinks long sessions without rewriting stored JSON.
func decodeTranscriptBody(bodyJSON string, sessionID string) (core.TranscriptBody, error) {
	body, err := core.DecodeTranscriptBody([]byte(bodyJSON))
	if err != nil {
		return nil, fmt.Errorf("%w for session %s: %w", errTranscriptDecode, sessionID, err)
	}
	switch decoded := body.(type) {
	case core.TranscriptBodyAgent:
		core.CoalesceContentChunks(&decoded.Chunks)
		return decoded, nil
	case core.TranscriptBodyThought:
		core.CoalesceContentChunks(&decoded.Chunks)
		return decoded, nil
	default:
		return body, nil
	}
}

// LoadContinuationEvidence reads complete authorization and recent replies
// in one consistent snapshot. Runs on the continuation service's blocking
// pool, never a render/event loop. The items it reads are those of the
// frontier (ordinal, digest): each change to them applies an event, which
// moves the frontier. A refusal they decide is a transcript.EvidenceRefusal.
func LoadContinuationEvidence(sessionID string, ordinal uint64, digest string) (core.ContinuationEvidence, error) {
	return loadContinuationEvidenceFrom(DatabasePath(), sessionID, ordinal, digest)
}

func loadContinuationEvidenceFrom(path string, sessionID string, ordinal uint64, digest string) (core.ContinuationEvidence, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return core.ContinuationEvidence{}, err
	}
	defer done()
	fields, err := readMaterializedSessionFields(connection, sessionID)
	if err != nil {
		return core.ContinuationEvidence{}, err
	}
	if fields == nil {
		return core.ContinuationEvidence{}, errors.New("continuation projection is missing")
	}
	if fields.appliedEventOrdinal != ordinal || fields.appliedEventDigest != digest {
		return core.ContinuationEvidence{}, errors.New("continuation projection changed")
	}
	rows, err := connection.Query(`SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json
         FROM materialized_transcript_items WHERE session_id = ?1
         AND (json_extract(body_json, '$.kind') IN ('user', 'agent')
              OR stable_id LIKE 'context-cleared:%')
         ORDER BY position DESC, stable_id DESC`, sessionID)
	if err != nil {
		return core.ContinuationEvidence{}, err
	}
	defer rows.Close()
	items := iter.Seq2[*core.TranscriptItem, error](func(yield func(*core.TranscriptItem, error) bool) {
		for rows.Next() {
			item := new(core.TranscriptItem)
			var bodyJSON string
			if err := rows.Scan(&item.StableID, &item.Position, &item.LatestContentEventOrdinal,
				&item.CreatedAtMs, &item.LastChangedAtMs, &bodyJSON); err != nil {
				yield(nil, err)
				return
			}
			// Refuse exceptionally large source messages rather than clip
			// consent.
			if len(bodyJSON) > 1024*1024 {
				yield(nil, transcript.RefuseEvidence(errors.New("continuation source message exceeds budget")))
				return
			}
			body, err := decodeTranscriptBody(bodyJSON, sessionID)
			if err != nil {
				yield(nil, err)
				return
			}
			item.Body = body
			if !yield(item, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(nil, err)
		}
	})
	return transcript.EvidenceFromItems(items)
}

// derefTranscriptItems copies shared transcript items into the value slice
// the core joins read (Rust's iterator of references).
func derefTranscriptItems(items []*core.TranscriptItem) []core.TranscriptItem {
	values := make([]core.TranscriptItem, len(items))
	for i, item := range items {
		values[i] = *item
	}
	return values
}

func mailboxPath(path core.ProjectedMailboxPath) string {
	switch path {
	case core.ProjectedMailboxPathWake:
		return "wake"
	case core.ProjectedMailboxPathPrompt:
		return "prompt"
	case core.ProjectedMailboxPathToolHook:
		return "tool_hook"
	case core.ProjectedMailboxPathSteering:
		return "steering"
	}
	panic(fmt.Sprintf("unknown mailbox delivery path %d", path))
}

// ProjectedMailboxDelivery is one mailbox event's delivery and response
// state, as the projection and the outbox tell it.
type ProjectedMailboxDelivery struct {
	EventKey         string
	CreatedAtMs      *uint64
	SenderSessionID  *string
	FromParent       bool
	WakesRecipient   bool `json:"-"` // The outbox still requests an unpark.
	DeliveryPath     *core.ProjectedMailboxPath
	Status           core.ProjectedMailboxStatus
	CarrierCommandID *string
	AcceptedOrdinal  *uint64
	Reason           *string
	// The daemon holds this failure while the worker decides whether to retry this exact completion.
	QuotaFailureOrdinal *uint64 `json:"-"`
}

// ChildReportView is the child turn a finish report describes.
type ChildReportView struct {
	Turn              core.MaterializedTurnOutcome
	CommandID         string
	Outcome           core.TurnOutcomeKind
	TurnStartPosition uint64
	CompletedOrdinal  uint64
	FinalMessage      *string
	Handback          *core.SubagentHandback
}

// projectedTurnSummary holds only fields used to select and classify a turn.
// latestFull retains the decoded materialized_sessions.last_turn_outcome_json
// row so choosing it avoids decoding it a second time.
type projectedTurnSummary struct {
	core.MaterializedTurnOutcome
	latestFull *core.MaterializedTurnOutcome
	usageKey   string
}

// Decode only the fields used for classification. The full decoder owns
// unusual rows and their diagnostics.
func projectedTurn(body []byte) (core.MaterializedTurnOutcome, error) {
	var envelope struct {
		Raw struct {
			ID        *string `json:"command_id"`
			Accepted  *uint64 `json:"accepted_ordinal"`
			Start     *uint64 `json:"turn_start_position"`
			Completed *uint64 `json:"completed_ordinal"`
			At        *int64  `json:"completed_at_ms"`
			Outcome   struct {
				Kind    string  `json:"kind"`
				Stop    *string `json:"stop_reason"`
				Message *string `json:"message"`
				Reason  *string `json:"reason"`
			} `json:"outcome"`
			Diagnostic *struct {
				Message *string `json:"message"`
			} `json:"diagnostic"`
		} `json:"raw_outcome"`
	}
	err := jsonv2.Unmarshal(body, &envelope)
	r := envelope.Raw
	// SQLite used the full decoder outside its signed integer range.
	large := func(n *uint64) bool { return n != nil && *n > math.MaxInt64 }
	if err != nil || r.ID == nil || r.Completed == nil || r.At == nil ||
		large(r.Accepted) || large(r.Start) || large(r.Completed) ||
		(r.Diagnostic != nil && r.Diagnostic.Message == nil) {
		return deserializeTurnOutcome(string(body))
	}
	turn := core.MaterializedTurnOutcome{CommandID: *r.ID, AcceptedOrdinal: r.Accepted, TurnStartPosition: r.Start, CompletedOrdinal: *r.Completed}
	if r.Diagnostic != nil {
		turn.Diagnostic = &core.TurnDiagnostic{Message: *r.Diagnostic.Message}
	}
	o := r.Outcome
	reason := (*core.OutcomeReason)(o.Reason)
	switch {
	case o.Kind == "completed" && o.Stop != nil:
		turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: *o.Stop}
	case o.Kind == "rejected" && o.Message != nil:
		turn.Outcome = core.TurnOutcomeKindRejected{Message: *o.Message, Reason: reason}
	case o.Kind == "interrupted" && o.Message != nil:
		turn.Outcome = core.TurnOutcomeKindInterrupted{Message: *o.Message, Reason: reason}
	default:
		return deserializeTurnOutcome(string(body))
	}
	return turn, nil
}

func projectedTurnSummaries(connection Queryer, sessionID string) ([]projectedTurnSummary, error) {
	var latest *string
	err := connection.QueryRow("SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id=?1", sessionID).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var full *core.MaterializedTurnOutcome
	if latest != nil {
		turn, err := deserializeTurnOutcome(*latest)
		if err != nil {
			return nil, err
		}
		full = &turn
	}
	return projectedTurnsWithLatest(connection, sessionID, full)
}

func projectedTurnsWithLatest(connection Queryer, sessionID string, latest *core.MaterializedTurnOutcome) ([]projectedTurnSummary, error) {
	turns, err := valuesQueryMap(connection, `SELECT command_id,body FROM session_turn_usage WHERE session_id=?1 ORDER BY completed_ordinal DESC`, []any{sessionID}, func(rows *sql.Rows) (projectedTurnSummary, error) {
		var key string
		var body sql.RawBytes
		if err := rows.Scan(&key, &body); err != nil {
			return projectedTurnSummary{}, err
		}
		turn, err := projectedTurn(body)
		return projectedTurnSummary{MaterializedTurnOutcome: turn, usageKey: key}, err
	})
	if err != nil {
		return nil, err
	}
	// A restored projection may contain its latest turn without a usage row.
	if latest != nil {
		turn := projectedTurnSummary{MaterializedTurnOutcome: *latest, latestFull: latest}
		turns = slices.DeleteFunc(turns, func(existing projectedTurnSummary) bool { return existing.CommandID == turn.CommandID })
		turns = slices.Insert(turns, 0, turn)
	}
	return turns, nil
}

func turnHandbacks(connection Queryer, sessionID string) (map[string]core.SubagentHandback, error) {
	reports := map[string]core.SubagentHandback{}
	rows, err := connection.Query(`SELECT command_id,message,recorded_at_ms FROM (
		SELECT root_command_id AS command_id,message,recorded_at_ms,0 AS priority FROM subagent_turn_handbacks WHERE session_id=?1
		UNION ALL
		SELECT handback_command_id,handback_message,handback_recorded_at_ms,1 FROM subagent_handbacks
		WHERE child_session_id=?1 AND handback_command_id IS NOT NULL AND handback_message IS NOT NULL AND handback_recorded_at_ms IS NOT NULL
	) ORDER BY priority`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var handback core.SubagentHandback
		if err := rows.Scan(&handback.CommandID, &handback.Message, &handback.RecordedAtMs); err != nil {
			return nil, err
		}
		root := core.CarriedCommand(handback.CommandID)
		if _, exists := reports[root]; !exists {
			reports[root] = handback
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return reports, nil
}

type mailboxEnvelope struct {
	valid                   bool
	created                 any
	timestampType, bodyType sql.NullString
	kind, from, id          sql.NullString
}

func (e mailboxEnvelope) project() (uint64, bool, *string, bool) {
	// SQLite returns REAL for integers beyond int64 and INTEGER for booleans.
	created, ok := e.created.(int64)
	if !e.valid || !ok || created < 0 || e.timestampType.String != "integer" {
		return 0, false, nil, false
	}
	if !e.bodyType.Valid {
		return uint64(created), false, nil, true
	}
	if !e.kind.Valid {
		return 0, false, nil, false
	}
	if e.kind.String != "session_message" {
		return uint64(created), e.kind.String == "parent_message", nil, true
	}
	switch e.from.String {
	case string(core.SenderUser):
		return uint64(created), false, nil, true
	case string(core.SenderSession):
		if e.id.Valid {
			return uint64(created), false, &e.id.String, true
		}
	}
	return 0, false, nil, false
}

func fullMailboxEnvelope(data []byte) (uint64, bool, *string, error) {
	var full core.MailboxEvent
	if err := json.Unmarshal(data, &full); err != nil {
		return 0, false, nil, err
	}
	var sender *string
	if body, ok := full.Body.(core.MailboxEventBodySessionMessage); ok && body.From.Type == core.SenderSession {
		sender = &body.From.ID
	}
	return full.CreatedAtMs, full.IsParentMessage(), sender, nil
}

// LoadProjectedMailboxDeliveries reads the delivery facts and their current
// turn outcomes in one store snapshot.
func LoadProjectedMailboxDeliveries(connection Queryer, sessionID string) ([]ProjectedMailboxDelivery, error) {
	turns, err := projectedTurnSummaries(connection, sessionID)
	if err != nil {
		return nil, err
	}
	reports, err := turnHandbacks(connection, sessionID)
	if err != nil {
		return nil, err
	}
	var activeJSON *string
	err = connection.QueryRow("SELECT active_turn_json FROM materialized_sessions WHERE session_id=?1", sessionID).Scan(&activeJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var active *core.MaterializedTurn
	if activeJSON != nil {
		active = new(core.MaterializedTurn)
		if err := json.Unmarshal([]byte(*activeJSON), active); err != nil {
			return nil, err
		}
	}
	return loadProjectedMailboxDeliveriesFromParts(connection, sessionID, turns, reports, active)
}

func loadProjectedMailboxDeliveriesFromParts(connection Queryer, sessionID string, turns []projectedTurnSummary, reports map[string]core.SubagentHandback, active *core.MaterializedTurn) ([]ProjectedMailboxDelivery, error) {
	queued, err := readMaterializedQueuedCommandIDs(connection, sessionID)
	if err != nil {
		return nil, err
	}
	// turns is newest-first. Index each root once: the first entry is the
	// turn the parent sees, and a later (older) entry says whether an
	// interrupted or cancelled attempt preceded it.
	type rootTurn struct {
		turn                          *projectedTurnSummary
		earlierInterruptedOrCancelled bool
		status                        core.ProjectedMailboxStatus
		quotaFailureOrdinal           *uint64
	}
	turnsByRoot := map[string]*rootTurn{}
	var quotaStops []*projectedTurnSummary
	for index := range turns {
		turn := &turns[index]
		root := core.CarriedCommand(turn.CommandID)
		entry, ok := turnsByRoot[root]
		if !ok {
			entry = &rootTurn{turn: turn}
			turnsByRoot[root] = entry
			if completed, ok := turn.Outcome.(core.TurnOutcomeKindCompleted); ok &&
				core.ClassifyPromptCompletion(completed.StopReason) == core.PromptCompletionQuotaLimit {
				entry.quotaFailureOrdinal = new(turn.CompletedOrdinal)
				quotaStops = append(quotaStops, turn)
			}
			continue
		}
		if kind := turn.Result().Kind; kind == core.TurnResultKindInterrupted || kind == core.TurnResultKindCancelled {
			entry.earlierInterruptedOrCancelled = true
		}
	}
	sent := &rootTurn{status: core.ProjectedMailboxStatusSent}
	if active != nil {
		turnsByRoot[core.CarriedCommand(active.CommandID)] = sent
	}
	for _, id := range queued {
		turnsByRoot[core.CarriedCommand(id)] = sent
	}
	for root := range reports {
		turnsByRoot[root] = &rootTurn{status: core.ProjectedMailboxStatusAcknowledged}
	}
	// Newest first, so a retry that also stopped for quota already points
	// to its own retry. A handback or live attempt takes precedence.
	for _, stop := range quotaStops {
		root := core.CarriedCommand(stop.CommandID)
		current := turnsByRoot[root]
		if current.turn != stop {
			continue
		}
		if retry := turnsByRoot[core.GeneratedPromptQuotaRetry.CommandID(stop.CompletedOrdinal)]; retry != nil {
			// Only the original carrier inherits its pre-retry history.
			resolved := *retry
			resolved.earlierInterruptedOrCancelled = resolved.earlierInterruptedOrCancelled || current.earlierInterruptedOrCancelled
			turnsByRoot[root] = &resolved
		}
	}
	type stateRow struct {
		eventKey        string
		senderSessionID *string
		fromParent      bool
		path            *string
		carrier         *string
		acknowledged    bool
		acceptedOrdinal *uint64
		discarded       *string
	}
	stateRows, err := valuesQueryMap(connection,
		"SELECT event_key,sender_session_id,from_parent,delivery_path,carrier_command_id,explicitly_acknowledged,accepted_ordinal,discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 ORDER BY event_key",
		[]any{sessionID}, func(rows *sql.Rows) (stateRow, error) {
			var row stateRow
			err := rows.Scan(&row.eventKey, &row.senderSessionID, &row.fromParent, &row.path, &row.carrier, &row.acknowledged, &row.acceptedOrdinal, &row.discarded)
			return row, err
		})
	if err != nil {
		return nil, err
	}
	unanswered := func(turn *projectedTurnSummary) bool {
		completed, ok := turn.Outcome.(core.TurnOutcomeKindCompleted)
		return ok && completed.StopReason == core.PromptUnansweredStopReason
	}
	deliveries := map[string]ProjectedMailboxDelivery{}
	for _, row := range stateRows {
		var deliveryPath *core.ProjectedMailboxPath
		if row.path != nil {
			var path core.ProjectedMailboxPath
			switch *row.path {
			case "wake":
				path = core.ProjectedMailboxPathWake
			case "prompt":
				path = core.ProjectedMailboxPathPrompt
			case "tool_hook":
				path = core.ProjectedMailboxPathToolHook
			case "steering":
				path = core.ProjectedMailboxPathSteering
			default:
				return nil, fmt.Errorf("unknown mailbox delivery path %s", *row.path)
			}
			deliveryPath = &path
		}
		var quotaFailureOrdinal *uint64
		var reason *string
		var status core.ProjectedMailboxStatus
		switch {
		case row.acknowledged:
			status = core.ProjectedMailboxStatusAcknowledged
		case row.carrier != nil:
			indexed := turnsByRoot[*row.carrier]
			if indexed == nil {
				indexed = sent
			}
			if indexed.turn == nil {
				status = indexed.status
			} else {
				turn := indexed.turn
				if unanswered(turn) {
					// An empty recovery cannot say what the interrupted
					// attempt saw.
					_, isQuotaRetry := core.GeneratedPromptQuotaRetry.RetryOrdinal(turn.CommandID)
					interrupted := (core.IsRestartContinuation(turn.CommandID) || isQuotaRetry) &&
						indexed.earlierInterruptedOrCancelled
					if interrupted {
						status = core.ProjectedMailboxStatusUnknown
					} else {
						status = core.ProjectedMailboxStatusUnanswered
					}
				} else {
					result := turn.Result()
					switch result.Kind {
					case core.TurnResultKindCompleted:
						status = core.ProjectedMailboxStatusAcknowledged
					case core.TurnResultKindFailed, core.TurnResultKindRejected:
						reason = result.Message
						quotaFailureOrdinal = indexed.quotaFailureOrdinal
						status = core.ProjectedMailboxStatusFailed
					case core.TurnResultKindCancelled, core.TurnResultKindInterrupted, core.TurnResultKindInputRequired:
						status = core.ProjectedMailboxStatusUnknown
					default:
						panic(fmt.Sprintf("unknown turn result kind %s", result.Kind))
					}
				}
			}
		case row.discarded != nil:
			reason = row.discarded
			status = core.ProjectedMailboxStatusFailed
		case row.acceptedOrdinal != nil:
			status = core.ProjectedMailboxStatusAccepted
		default:
			status = core.ProjectedMailboxStatusUnknown
		}
		deliveries[row.eventKey] = ProjectedMailboxDelivery{
			EventKey:            row.eventKey,
			SenderSessionID:     row.senderSessionID,
			FromParent:          row.fromParent,
			DeliveryPath:        deliveryPath,
			Status:              status,
			CarrierCommandID:    row.carrier,
			AcceptedOrdinal:     row.acceptedOrdinal,
			Reason:              reason,
			QuotaFailureOrdinal: quotaFailureOrdinal,
		}
	}
	type outboxRow struct {
		eventKey                 string
		accepted, wakesRecipient bool
		failure                  *string
		acceptedOrdinal          *uint64
		created                  uint64
		fromParent               bool
		sender                   *string
		projected                bool
	}
	// Select only envelope fields. Legacy messages omit body entirely.
	// A present body without a string type needs the full decoder below.
	// OFFSET 0 prevents SQLite from flattening the subquery and repeating
	// jsonb(event_json) for each field. LIMIT -1 leaves the row count unrestricted.
	outboxRows, err := valuesQueryMap(connection, `SELECT event_key, accepted_at IS NOT NULL,
        unpark AND accepted_at IS NULL, failure, accepted_ordinal,
        envelope IS NOT NULL,
        json_extract(envelope, '$.created_at_ms'), json_type(envelope, '$.created_at_ms'),
        json_type(envelope, '$.body'),
        CASE WHEN json_type(envelope, '$.body.type')='text'
              AND coalesce(json_type(envelope, '$.body.from.type'), 'null') IN ('null','text')
              AND coalesce(json_type(envelope, '$.body.from.id'), 'null') IN ('null','text')
             THEN json_extract(envelope, '$.body.type') END,
        json_extract(envelope, '$.body.from.type'), json_extract(envelope, '$.body.from.id')
    FROM (SELECT event_key, accepted_at, unpark, failure, accepted_ordinal,
                 CASE WHEN json_valid(event_json) THEN jsonb(event_json) END AS envelope
          FROM mailbox_outbox WHERE target_session_id=?1 LIMIT -1 OFFSET 0)`, []any{sessionID}, func(rows *sql.Rows) (outboxRow, error) {
		var row outboxRow
		var envelope mailboxEnvelope
		if err := rows.Scan(&row.eventKey, &row.accepted, &row.wakesRecipient, &row.failure, &row.acceptedOrdinal, &envelope.valid, &envelope.created, &envelope.timestampType, &envelope.bodyType, &envelope.kind, &envelope.from, &envelope.id); err != nil {
			return row, err
		}
		row.created, row.fromParent, row.sender, row.projected = envelope.project()
		return row, nil
	})
	if err != nil {
		return nil, err
	}
	for _, row := range outboxRows {
		createdAtMs, fromParent, senderSessionID := row.created, row.fromParent, row.sender
		if !row.projected {
			// Close the cursor before fetching the original event for the full decoder.
			var data []byte
			if err := connection.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1", row.eventKey).Scan(&data); err != nil {
				return nil, err
			}
			createdAtMs, fromParent, senderSessionID, err = fullMailboxEnvelope(data)
			if err != nil {
				return nil, err
			}
		}
		if existing, ok := deliveries[row.eventKey]; ok {
			existing.WakesRecipient = row.wakesRecipient
			existing.CreatedAtMs = &createdAtMs
			if existing.SenderSessionID == nil {
				existing.SenderSessionID = senderSessionID
			}
			existing.FromParent = existing.FromParent || fromParent
			if existing.AcceptedOrdinal == nil &&
				existing.CarrierCommandID == nil &&
				existing.Status == core.ProjectedMailboxStatusUnknown {
				switch {
				case row.failure != nil:
					existing.Status = core.ProjectedMailboxStatusFailed
				case row.accepted:
					existing.Status = core.ProjectedMailboxStatusUnknown
				default:
					existing.Status = core.ProjectedMailboxStatusQueued
				}
				existing.Reason = row.failure
			}
			if existing.AcceptedOrdinal == nil {
				existing.AcceptedOrdinal = row.acceptedOrdinal
			}
			deliveries[row.eventKey] = existing
			continue
		}
		status := core.ProjectedMailboxStatusQueued
		switch {
		case row.failure != nil:
			status = core.ProjectedMailboxStatusFailed
		case row.accepted:
			status = core.ProjectedMailboxStatusUnknown
		}
		deliveries[row.eventKey] = ProjectedMailboxDelivery{
			EventKey:         row.eventKey,
			CreatedAtMs:      &createdAtMs,
			SenderSessionID:  senderSessionID,
			FromParent:       fromParent,
			WakesRecipient:   row.wakesRecipient,
			DeliveryPath:     nil,
			Status:           status,
			CarrierCommandID: nil,
			AcceptedOrdinal:  row.acceptedOrdinal,
			Reason:           row.failure,
		}
	}
	ordered := make([]ProjectedMailboxDelivery, 0, len(deliveries))
	for _, key := range slices.Sorted(maps.Keys(deliveries)) {
		ordered = append(ordered, deliveries[key])
	}
	return ordered, nil
}

func ProjectedMailboxDeliveries(sessionID string) ([]ProjectedMailboxDelivery, error) {
	return ProjectedMailboxDeliveriesFrom(DatabasePath(), sessionID)
}

func ProjectedMailboxDeliveriesFrom(path, sessionID string) ([]ProjectedMailboxDelivery, error) {
	reader, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return LoadProjectedMailboxDeliveries(tx, sessionID)
}

// LoadChildReportView selects the latest substantive child turn, including
// pre-sidecar wakes.
func LoadChildReportView(connection Queryer, sessionID string) (*ChildReportView, error) {
	reports, err := turnHandbacks(connection, sessionID)
	if err != nil {
		return nil, err
	}
	turns, err := projectedTurnSummaries(connection, sessionID)
	if err != nil {
		return nil, err
	}
	return loadChildReportViewFromParts(connection, sessionID, turns, reports)
}

func loadChildReportViewFromParts(connection Queryer, sessionID string, turns []projectedTurnSummary, reports map[string]core.SubagentHandback) (*ChildReportView, error) {
	var err error
	for _, turn := range turns {
		root := core.CarriedCommand(turn.CommandID)
		var handback *core.SubagentHandback
		if report, ok := reports[root]; ok {
			handback = &report
		}
		start := turn.CompletedOrdinal
		if turn.TurnStartPosition != nil {
			start = *turn.TurnStartPosition
		} else if turn.AcceptedOrdinal != nil {
			start = *turn.AcceptedOrdinal
		}
		if core.CarriesMailboxWake(turn.CommandID) && handback == nil {
			if completed, ok := turn.Outcome.(core.TurnOutcomeKindCompleted); ok && completed.StopReason == core.PromptUnansweredStopReason {
				continue
			}
			if kind := turn.Outcome.Result().Kind; kind == core.TurnResultKindInterrupted || kind == core.TurnResultKindCancelled {
				var output bool
				if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND position>?2 AND position<=?3 AND item_kind IN ('agent','thought','tool'))",
					sessionID, int64(start), int64(turn.CompletedOrdinal)).Scan(&output); err != nil {
					return nil, err
				}
				if !output {
					continue
				}
			}
		}
		var finalMessage *string
		if handback != nil {
			message := handback.Message
			finalMessage = &message
		} else if finalMessage, err = lastMaterializedAgentMessageWithin(connection, sessionID, start, turn.CompletedOrdinal); err != nil {
			return nil, err
		}
		var full core.MaterializedTurnOutcome
		if turn.latestFull != nil {
			full = *turn.latestFull
		} else {
			var body string
			if err := connection.QueryRow("SELECT body FROM session_turn_usage WHERE session_id=?1 AND command_id=?2", sessionID, turn.usageKey).Scan(&body); err != nil {
				return nil, err
			}
			full, err = deserializeTurnOutcome(body)
			if err != nil {
				return nil, err
			}
		}
		return &ChildReportView{
			Turn:              full,
			CommandID:         turn.CommandID,
			Outcome:           full.Outcome,
			TurnStartPosition: start,
			CompletedOrdinal:  turn.CompletedOrdinal,
			FinalMessage:      finalMessage,
			Handback:          handback,
		}, nil
	}
	return nil, nil
}

func ChildReportViewOf(sessionID string) (*ChildReportView, error) {
	return ChildReportViewFrom(DatabasePath(), sessionID)
}

func ChildReportViewFrom(path, sessionID string) (*ChildReportView, error) {
	reader, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return LoadChildReportView(tx, sessionID)
}

// ChildProgressSnapshot is one child's turn, startup, report, and mailbox
// facts from one SQLite snapshot.
type ChildProgressSnapshot struct {
	// TurnState is nil when the session has no materialized projection row.
	TurnState *MaterializedTurnState
	Subagent  *core.SubagentRecord
	Report    core.SubagentReport
	// Session carries only the ID, state and last wake error.
	Session                  *core.SessionRecord
	ParkedHostLossSuppressed bool
	StartupStatus            *StartupGroupStatus
	ReportView               *ChildReportView
	MailboxDeliveries        []ProjectedMailboxDelivery
}

// LoadChildProgressSnapshots reads child facts from one SQLite snapshot, so a
// turn completing between two reads cannot pair an older finish identity with
// a newer report. Published startup statuses only cache immutable step decoding.
func LoadChildProgressSnapshots(ids []string) (map[string]ChildProgressSnapshot, error) {
	committed, err := WriterCommittedState()
	if err != nil {
		return nil, err
	}
	return loadChildProgressSnapshotsFrom(DatabasePath(), ids, committed)
}

func loadChildProgressSnapshotsFrom(path string, ids []string, committed *CommittedState) (map[string]ChildProgressSnapshot, error) {
	reader, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	connection, err := reader.Begin()
	if err != nil {
		return nil, err
	}
	defer connection.Rollback()
	startupStatement, err := connection.Prepare(startupStatusQuery)
	if err != nil {
		return nil, err
	}
	defer startupStatement.Close()

	snapshots := make(map[string]ChildProgressSnapshot, len(ids))
	for _, id := range ids {
		turnState, err := readMaterializedTurnState(connection, id)
		if err != nil {
			return nil, err
		}
		subagent, suppressed, err := loadSubagentWithSuppression(connection, id)
		if err != nil {
			return nil, err
		}
		report, err := loadSubagentReportWith(connection, id)
		if err != nil {
			return nil, err
		}
		if report == nil {
			report = &core.SubagentReport{}
		}
		session := &core.SessionRecord{ID: id}
		var state string
		err = connection.QueryRow("SELECT state,last_error FROM sessions WHERE session_id=?1", id).Scan(&state, &session.LastError)
		if errors.Is(err, sql.ErrNoRows) {
			session = nil
		} else if err != nil {
			return nil, err
		}
		var startupStatus *StartupGroupStatus
		if session != nil {
			session.State = storedSessionState(state)
			hint, _ := committed.StartupStatus(id)
			startupStatus, err = loadStartupStatusWith(connection, startupStatement, id, hint)
			if err != nil {
				return nil, err
			}
		}
		var active *core.MaterializedTurn
		var latest *core.MaterializedTurnOutcome
		if turnState != nil {
			active, latest = turnState.ActiveTurn, turnState.LastTurnOutcome
		}
		turns, err := projectedTurnsWithLatest(connection, id, latest)
		if err != nil {
			return nil, err
		}
		handbacks, err := turnHandbacks(connection, id)
		if err != nil {
			return nil, err
		}
		reportView, err := loadChildReportViewFromParts(connection, id, turns, handbacks)
		if err != nil {
			return nil, err
		}
		mailboxDeliveries, err := loadProjectedMailboxDeliveriesFromParts(connection, id, turns, handbacks, active)
		if err != nil {
			return nil, err
		}
		snapshots[id] = ChildProgressSnapshot{ParkedHostLossSuppressed: suppressed,
			TurnState:         turnState,
			Subagent:          subagent,
			Report:            *report,
			Session:           session,
			StartupStatus:     startupStatus,
			ReportView:        reportView,
			MailboxDeliveries: mailboxDeliveries,
		}
	}
	return snapshots, nil
}

// LastMaterializedTextAgentReplyIDs resolves fallback text reply IDs in one
// read snapshot, skipping sessions whose work-complete baseline already covers
// the candidate completion ordinal.
func LastMaterializedTextAgentReplyIDs(candidates map[string]uint64) (map[string]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := loadWorkCompleteStatesWith(connection)
	if err != nil {
		return nil, err
	}
	replies := map[string]string{}
	for id, through := range candidates {
		row, exists := rows[id]
		if !exists || through <= row.CompletedOrdinal {
			continue
		}
		reply, err := lastMaterializedTextAgentReplyID(connection, id, through)
		if err != nil {
			return nil, err
		}
		replies[id] = reply
	}
	return replies, nil
}

// lastMaterializedTextAgentReplyID is the Work Complete fallback reply ID,
// for when the worker named none: lastMaterializedAgentItemIn's reply in the
// turn that completed at through and after the last context boundary,
// counting text chunks only, as the worker does.
func lastMaterializedTextAgentReplyID(connection Queryer, sessionID string, through uint64) (string, error) {
	start, err := materializedTurnStartThrough(connection, sessionID, through)
	if err != nil || start == nil {
		return "", err
	}
	boundary, err := lastMaterializedContextBoundary(connection, sessionID)
	if err != nil {
		return "", err
	}
	after := *start
	if boundary != nil {
		after = max(after, *boundary)
	}
	item, err := lastMaterializedAgentItemIn(connection, sessionID, after, &through, core.MaterializedReplyText)
	if err != nil || item == nil {
		return "", err
	}
	return item.StableID, nil
}
