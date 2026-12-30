package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func WithHistoryReadTx(ctx context.Context, fn func(Queryer) error) error {
	tx, closeSnapshot, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return err
	}
	defer closeSnapshot()
	return fn(tx.WithContext(ctx))
}

// A projection failure must not prevent delivery of the event or session cleanup.
func historySavepoint(tx *Transaction, id string, write func() error) {
	_, err := tx.Exec("SAVEPOINT mj_history_flush")
	if err == nil {
		err = write()
		if err != nil {
			_, rollback := tx.Exec("ROLLBACK TO mj_history_flush")
			err = errors.Join(err, rollback)
		}
		_, release := tx.Exec("RELEASE mj_history_flush")
		err = errors.Join(err, release)
	}
	if err != nil {
		slog.Error("could not retain session history", "session_id", id, "error", err)
	}
}

func historyParent(q Queryer, id string) (bool, error) {
	var title, harness, profile, target, native string
	var record core.SessionRecord
	var managed []byte
	var override, acp *string
	err := q.QueryRow(`SELECT title,session_title_override,acp_session_title,harness_kind,last_profile,target_template_id,
 CAST(project_directory AS TEXT),managed_worktree,coalesce(native_session_id,'') FROM sessions s
 WHERE session_id=? AND NOT EXISTS(SELECT 1 FROM subagent_accounting WHERE child_session_id=s.session_id)`, id).Scan(&title, &override, &acp, &harness, &profile, &target, &record.ProjectDirectory, &managed, &native)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if managed != nil {
		if err := json.Unmarshal(managed, &record.ManagedWorktree); err != nil {
			return false, err
		}
	}
	dir, _ := record.RecordCheckout().ProjectDirectory()
	_, err = q.Exec(`INSERT INTO history_sessions(session_id,source,backfill_state,tool,harness,profile,target,project,title,native_id,sort_at_ms)
 VALUES(?,'mjolnir',CASE WHEN EXISTS(SELECT 1 FROM history_meta WHERE key='live_complete') THEN 'complete' ELSE 'partial' END,'mjolnir',?,?,?,?,?,?,
 coalesce((SELECT CAST(round(unixepoch(created_at,'subsec')*1000) AS INTEGER) FROM session_contexts WHERE session_id=?1),0))
 ON CONFLICT(session_id) DO UPDATE SET harness=excluded.harness,profile=excluded.profile,target=excluded.target,project=excluded.project,
 title=excluded.title,native_id=excluded.native_id,archived_at_ms=NULL`, id, harness, profile, target, dir, core.ListedSessionTitle(id, title, override, acp), native)
	return true, err
}

func rememberHistoryOwnership(q Queryer, id string) error {
	rows, err := q.Query(`SELECT harness_kind,native_session_id FROM sessions WHERE session_id=?1 AND native_session_id IS NOT NULL
 UNION SELECT harness_kind,native_session_id FROM session_native_conversations WHERE session_id=?1`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var keys []core.NativeIdentity
	for rows.Next() {
		var h, n string
		if err := rows.Scan(&h, &n); err != nil {
			return err
		}
		// Nothing scans the native files of a removed harness, so its
		// conversations need no owner. The session's history still counts.
		kind, err := core.ParseHarnessKind(h)
		if err != nil {
			warnUnsupportedNativeHarnessOnce(h)
			continue
		}
		if n != "" {
			keys = append(keys, core.NativeIdentityKey(kind, n))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range keys {
		if _, err = q.Exec(`INSERT INTO history_native_ownership VALUES(?,?,?) ON CONFLICT(harness,native_id) DO UPDATE SET session_id=excluded.session_id`, key.Harness.ID(), key.NativeSessionID, id); err != nil {
			return err
		}
		if _, err = q.Exec(`DELETE FROM history_sessions WHERE source='native' AND harness=? AND native_id=?`, key.Harness.ID(), key.NativeSessionID); err != nil {
			return err
		}
	}
	return nil
}

type HistoryMessage struct {
	Key, Role, Text string
	Position        uint64
	Created         *int64
	Action          *HistoryAction
}
type HistoryAction struct {
	StableID, Name, Status, Preview, Snippet string
	Exit, Duration                           *int64
	Signal                                   *string
	Params                                   json.RawMessage `json:",omitempty"`
}

func HistoryItem(item *core.TranscriptItem) (HistoryMessage, error) {
	m := HistoryMessage{Key: item.StableID, Position: item.Position, Created: &item.CreatedAtMs, Role: "assistant"}
	switch b := item.Body.(type) {
	case core.TranscriptBodyUser:
		m.Role = "user"
		// The drawn prompt, like agent rows below.
		m.Text = transcript.UserText(transcript.TranscriptItemDrawnText(item))
	case core.TranscriptBodyMessage:
		m.Role = "tool"
		// A child's report reaches the parent agent as the child wrote it;
		// the index keeps the drawn text, as for every other row.
		m.Text = core.SanitizeTerminalText(core.RenderMailboxEvent(b.Event))
	case core.TranscriptBodyAgent, core.TranscriptBodyPlan, core.TranscriptBodyPlanProposal, core.TranscriptBodyThought:
		// The index is a redacted search copy of what a reader sees, so it
		// takes the drawn text: escape sequences removed before redaction
		// and before full-text search splits the text into words.
		m.Text = transcript.TranscriptItemDrawnText(item)
	case core.TranscriptBodySystem:
		m.Role = "tool"
		m.Text = transcript.TranscriptItemDrawnText(item)
	case core.TranscriptBodyTerminalOutput:
		return m, nil
	case core.TranscriptBodyTool:
		call, err := b.Call.Decode()
		if err != nil {
			return m, err
		}
		name, protected := transcript.HistoryToolName(&call)
		a := &HistoryAction{StableID: item.StableID, Name: name, Status: "unsettled"}
		status, _ := b.Call.RawStatus()
		switch status {
		case "completed", "failed":
			a.Status = status
		}
		p := b.Presentation
		if p == nil || (!p.DetailTrimmed && p.OutputIsError == nil) {
			body := item.Body
			if transcript.CompactToolCallForRetention(&body) {
				p = body.(core.TranscriptBodyTool).Presentation
			}
		}
		if p != nil {
			// Imported tools are frozen, even when the source has no result.
			if p.OutputIsError == nil && strings.HasPrefix(string(call.ToolCallID), "import-") {
				a.Status = "unsettled"
			}
			a.Exit, a.Signal, a.Duration = p.ExitCode, p.Signal, p.DurationMs
			if p.OutputIsError != nil && *p.OutputIsError {
				a.Status = "failed"
			}
			if !protected {
				if p.CommandPreview != nil {
					a.Preview = *p.CommandPreview
				}
				if p.ErrorSnippet != nil {
					a.Snippet = *p.ErrorSnippet
				}
			}
			if strings.HasPrefix(name, "spawn_") {
				a.Params = p.RetainedParams
			}
		}
		if strings.HasPrefix(name, "spawn_") && len(a.Params) == 0 {
			a.Params = core.HistorySpawnParams(call.RawInput)
		}
		outcome := transcript.ToolOutcome{ExitCode: a.Exit, Signal: a.Signal}
		for _, terminal := range b.TerminalOutputs {
			outcome.ObserveTerminal(terminal.ExitCode, terminal.Signal)
		}
		a.Exit, a.Signal = outcome.ExitCode, outcome.Signal
		if outcome.IsError() {
			a.Status = "failed"
		}
		m.Role, m.Action = "tool", a
		a.Preview = sanitizeAndRedactHistory(a.Preview)
		a.Snippet = sanitizeAndRedactHistory(a.Snippet)
		summary := map[string]any{
			"toolCallId": sanitizeAndRedactHistory(string(call.ToolCallID)),
			"name":       sanitizeAndRedactHistory(strings.TrimSpace(name + " " + a.Preview)),
			"status":     a.Status,
		}
		if a.Exit != nil {
			summary["exit_code"] = *a.Exit
		}
		if a.Signal != nil {
			summary["signal"] = *a.Signal
		}
		encoded, err := json.Marshal(summary)
		if err != nil {
			return m, err
		}
		m.Text = string(encoded)
	}
	return m, nil
}

func sanitizeAndRedactHistory(s string) string {
	return core.RedactHistorySecrets(core.SanitizeTerminalText(s))
}

func removeHistoryItem(q Queryer, id, key string) error {
	_, err := q.Exec("DELETE FROM history_messages WHERE session_id=? AND item_key=?", id, key)
	return err
}

// Compare native messages in the same form that reaches SQLite.
func storedMessage(m HistoryMessage) HistoryMessage {
	if m.Action == nil || m.Action.StableID == "" {
		m.Text = sanitizeAndRedactHistory(m.Text)
	}
	if m.Action != nil {
		a := *m.Action
		a.Preview = sanitizeAndRedactHistory(a.Preview)
		a.Snippet = sanitizeAndRedactHistory(a.Snippet)
		if a.Signal != nil && *a.Signal == "" {
			a.Signal = nil
		}
		if !strings.HasPrefix(a.Name, "spawn_") || len(a.Params) == 0 {
			a.Params = nil
		}
		m.Action = &a
	}
	return m
}

func writeHistoryMessage(q Queryer, id string, m HistoryMessage) error {
	m = storedMessage(m)
	if strings.TrimSpace(m.Text) == "" {
		return removeHistoryItem(q, id, m.Key)
	}
	var messageID int64
	err := q.QueryRow(`INSERT INTO history_messages(session_id,item_key,sort_pos,role,created_at_ms,text)
 VALUES(?,?,?,?,?,?) ON CONFLICT(session_id,item_key) DO UPDATE SET sort_pos=excluded.sort_pos,role=excluded.role,
 created_at_ms=excluded.created_at_ms,text=excluded.text RETURNING id`, id, m.Key, m.Position, m.Role, m.Created, m.Text).Scan(&messageID)
	if err != nil {
		return err
	}
	a := m.Action
	if a == nil {
		_, err = q.Exec("DELETE FROM history_actions WHERE message_id=?", messageID)
		return err
	}
	var params *string
	if len(a.Params) > 0 {
		s := string(a.Params)
		params = &s
	}
	_, err = q.Exec(`INSERT INTO history_actions(action_key,session_id,message_id,stable_id,tool_name,status,is_error,exit_code,signal,duration_ms,started_at_ms,command_preview,error_snippet,params_json)
 VALUES(lower(hex(randomblob(16))),?,?,?,?,?,?,?,coalesce(?,''),?,?,?,?,?)
 ON CONFLICT(message_id) DO UPDATE SET stable_id=excluded.stable_id,tool_name=excluded.tool_name,status=excluded.status,is_error=excluded.is_error,
 exit_code=excluded.exit_code,signal=excluded.signal,duration_ms=excluded.duration_ms,started_at_ms=excluded.started_at_ms,
 command_preview=excluded.command_preview,error_snippet=excluded.error_snippet,params_json=excluded.params_json`,
		id, messageID, a.StableID, a.Name, a.Status, a.Status == "failed", a.Exit, a.Signal, a.Duration, m.Created, a.Preview, a.Snippet, params)
	return err
}

func projectHistoryItems(q Queryer, id string, items []*core.TranscriptItem, archive bool) error {
	return writeHistoryItems(q, id, items, archive, nil)
}
func writeHistoryItems(q Queryer, id string, items []*core.TranscriptItem, archive bool, prepared map[string]HistoryMessage) error {
	var clear uint64
	var initial bool
	if err := q.QueryRow("SELECT clear_pos,backfill_state='partial' AND backfill_pos=0 FROM history_sessions WHERE session_id=?", id).Scan(&clear, &initial); err != nil {
		return err
	}
	before := clear
	// Live mutations can precede the first backfill batch. Neither may
	// expose an old item while the cursor is still before the last /clear.
	if initial {
		boundary, err := lastMaterializedContextBoundary(q, id)
		if err != nil {
			return err
		}
		if boundary != nil {
			clear = max(clear, *boundary)
		}
	}
	for _, item := range items {
		if core.IsContextBoundary(item.StableID) {
			clear = max(clear, item.Position)
		}
	}
	if clear > before {
		if _, err := q.Exec("UPDATE history_sessions SET clear_pos=? WHERE session_id=?", clear, id); err != nil {
			return err
		}
		if _, err := q.Exec("DELETE FROM history_messages WHERE session_id=? AND sort_pos<=?", id, clear); err != nil {
			return err
		}
	}
	var start, end *int64
	for _, item := range items {
		if item.Position <= clear {
			continue
		}
		if _, settled, _ := transcriptStorageMetadata(item.Body, item.Position, item.LatestContentEventOrdinal); !settled && !archive {
			continue
		}
		m, ok := prepared[item.StableID]
		if !ok {
			var err error
			m, err = HistoryItem(item)
			if err != nil {
				return err
			}
		}
		if err := writeHistoryMessage(q, id, m); err != nil {
			return err
		}
		if start == nil || *start > item.CreatedAtMs {
			start = &item.CreatedAtMs
		}
		if end == nil || *end < item.LastChangedAtMs {
			end = &item.LastChangedAtMs
		}
	}
	if start == nil {
		return nil
	}
	_, err := q.Exec(`UPDATE history_sessions SET started_at_ms=min(coalesce(started_at_ms,?1),?1),ended_at_ms=max(coalesce(ended_at_ms,?2),?2) WHERE session_id=?3`, start, end, id)
	return err
}

func projectHistoryPage(p *ProjectionPage) {
	var items []*core.TranscriptItem
	var remove []string
	for key, pending := range p.pendingTranscript {
		switch change := pending.finalMutation.(type) {
		case core.TranscriptMutationRemove:
			remove = append(remove, key)
		case core.TranscriptMutationUpsert:
			if pending.removeBeforeUpsert {
				remove = append(remove, key)
			}
			item := change.Item
			if _, settled, _ := transcriptStorageMetadata(item.Body, item.Position, item.LatestContentEventOrdinal); settled {
				items = append(items, &item)
			}
		}
	}
	if len(items)+len(remove) == 0 {
		return
	}
	tx, id := p.transaction, p.sessionID
	historySavepoint(tx, id, func() error {
		if ok, err := historyParent(tx, id); !ok || err != nil {
			return err
		}
		for _, key := range remove {
			if err := removeHistoryItem(tx, id, key); err != nil {
				return err
			}
		}
		return projectHistoryItems(tx, id, items, false)
	})
}

func replaceHistory(tx *Transaction, id string, items []*core.TranscriptItem) {
	historySavepoint(tx, id, func() error { return replaceHistoryIn(tx, id, items) })
}
func replaceHistoryIn(q Queryer, id string, items []*core.TranscriptItem) error {
	if ok, err := historyParent(q, id); !ok || err != nil {
		return err
	}
	// The restored items are already in this transaction. Keep matching rows
	// so the upsert preserves their action IDs across suspend and resume.
	if _, err := q.Exec(`DELETE FROM history_messages WHERE session_id=?1 AND item_key NOT IN (
 SELECT stable_id FROM materialized_transcript_items WHERE session_id=?1 AND settled=1)`, id); err != nil {
		return err
	}
	if _, err := q.Exec("UPDATE history_sessions SET clear_pos=0,started_at_ms=NULL,ended_at_ms=NULL,backfill_state='complete' WHERE session_id=?", id); err != nil {
		return err
	}
	if err := rememberHistoryOwnership(q, id); err != nil {
		return err
	}
	// A complete checkpoint can carry the final exit status in a separate
	// terminal item, even when there are no materialized rows to query.
	if outputs := core.TerminalOutputsOf(derefTranscriptItems(items)); outputs.HasStandalone() {
		items = slices.Clone(items)
		applyTerminalOutputs(items, outputs)
	}
	return projectHistoryItems(q, id, items, false)
}

const historySelectItems = `SELECT stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,body_json FROM materialized_transcript_items WHERE session_id=?1 `

func archiveHistory(tx *Transaction, id string) {
	historySavepoint(tx, id, func() error {
		if err := rememberHistoryOwnership(tx, id); err != nil {
			return err
		}
		if ok, err := historyParent(tx, id); !ok || err != nil {
			return err
		}
		var complete bool
		if err := tx.QueryRow("SELECT backfill_state='complete' FROM history_sessions WHERE session_id=?", id).Scan(&complete); err != nil {
			return err
		}
		where := ""
		if complete {
			where = "AND settled=0"
		}
		items, err := queryStoredTranscriptItems(tx, id, historySelectItems+where, id)
		if err != nil {
			return err
		}
		if err := hydrateTerminalOutputs(tx, id, items); err != nil {
			return err
		}
		if err := projectHistoryItems(tx, id, items, true); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM history_sessions WHERE session_id=?1 AND NOT EXISTS(SELECT 1 FROM history_messages WHERE session_id=?1)", id); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE history_sessions SET archived_at_ms=?,backfill_state='complete' WHERE session_id=?", time.Now().UnixMilli(), id)
		return err
	})
}

// Decode the old transcript on a read snapshot. Even 16 inline tool
// results can take hundreds of milliseconds to decode. The writer only
// receives compact rows and checks their identity against current state.
const historyBatchSize = 16

type historyBatch struct {
	id         string
	pos        uint64
	key        string
	items      []*core.TranscriptItem
	messages   map[string]HistoryMessage
	unreadable error
}

func BackfillHistoryBatch(ctx context.Context) (bool, error) {
	batch, err := prepareHistoryBatch(ctx, DatabasePath())
	if err != nil {
		return false, err
	}
	return submitDatabaseWrite("backfill history", func(c *Connection) (bool, error) { return batch.commit(ctx, c) })
}

func prepareHistoryBatch(ctx context.Context, path string) (historyBatch, error) {
	var b historyBatch
	tx, closeSnapshot, err := openReadSnapshot(path)
	if err != nil {
		return b, err
	}
	defer closeSnapshot()
	q := tx.WithContext(ctx)
	err = q.QueryRow(`SELECT s.session_id,coalesce(h.backfill_pos,0),coalesce(h.backfill_key,'')
 FROM sessions s LEFT JOIN history_sessions h USING(session_id)
 WHERE NOT EXISTS(SELECT 1 FROM history_meta WHERE key='live_complete')
 AND NOT EXISTS(SELECT 1 FROM subagent_accounting WHERE child_session_id=s.session_id)
 AND coalesce(h.backfill_state,'partial') IN ('partial','damaged') ORDER BY s.session_id LIMIT 1`).Scan(&b.id, &b.pos, &b.key)
	if errors.Is(err, sql.ErrNoRows) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	// Skip decoding cleared bodies on the read snapshot. The writer
	// independently owns the current boundary, including concurrent clears.
	var floor uint64
	if b.pos == 0 {
		boundary, err := lastMaterializedContextBoundary(q, b.id)
		if err != nil {
			return b, err
		}
		if boundary != nil {
			floor = *boundary
		}
	}
	rows, err := q.Query(historySelectItems+"AND (position,stable_id)>(?2,?3) AND position>?4 ORDER BY position,stable_id LIMIT ?5", b.id, b.pos, b.key, floor, historyBatchSize)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return b, err
		}
		// Advance over every row, but publish only successfully decoded items.
		item, err := scanStoredTranscriptItem(rows.Scan, b.id)
		if item == nil {
			return b, err
		}
		b.items = append(b.items, item)
		if err != nil {
			b.unreadable = err
		}
	}
	if err := rows.Err(); err != nil {
		return b, err
	}
	// Calls remain readable even if a separate terminal record is not.
	if err := hydrateTerminalOutputs(q, b.id, b.items); err != nil {
		if !errors.Is(err, errTranscriptDecode) {
			return b, err
		}
		b.unreadable = err
	}
	b.messages = make(map[string]HistoryMessage, len(b.items))
	for _, item := range b.items {
		if item.Body == nil {
			continue
		}
		m, err := HistoryItem(item)
		if err != nil {
			b.unreadable = err
			continue
		}
		b.messages[item.StableID] = m
	}
	return b, nil
}

func (b historyBatch) commit(ctx context.Context, c *Connection) (bool, error) {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	q := tx.WithContext(ctx)
	if b.id == "" {
		_, err = q.Exec("INSERT OR IGNORE INTO history_meta VALUES('live_complete','1')")
		if err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if ok, err := historyParent(q, b.id); !ok || err != nil {
		return false, err
	}
	// A replacement or reset owns the whole transcript. Live mutations own
	// every changed item, including removals on either side of our cursor.
	var state string
	err = q.QueryRow("SELECT backfill_state FROM history_sessions WHERE session_id=? AND backfill_pos=? AND backfill_key=?", b.id, b.pos, b.key).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || (state != "partial" && state != "damaged") {
		return false, err
	}
	var kept []*core.TranscriptItem
	for _, item := range b.items {
		if _, ok := b.messages[item.StableID]; !ok {
			continue
		}
		var current bool
		err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2 AND position=?3 AND latest_content_event_ordinal IS ?4 AND last_changed_at_ms=?5 AND settled=1)
 AND NOT EXISTS(SELECT 1 FROM history_messages WHERE session_id=?1 AND item_key=?2)`, b.id, item.StableID, item.Position, item.LatestContentEventOrdinal, item.LastChangedAtMs).Scan(&current)
		if err != nil {
			return false, err
		}
		if current {
			kept = append(kept, item)
		}
	}
	if err := writeHistoryItems(q, b.id, kept, false, b.messages); err != nil {
		return false, err
	}
	if b.unreadable != nil && state == "partial" {
		slog.Error("skipping unreadable transcript items during history backfill", "session_id", b.id, "error", b.unreadable)
		state = "damaged"
	}
	if len(b.items) == historyBatchSize {
		last := b.items[len(b.items)-1]
		b.pos, b.key = last.Position, last.StableID
	} else {
		if err := rememberHistoryOwnership(q, b.id); err != nil {
			return false, err
		}
		// Only a fully readable session is eligible for automatic archival.
		if state == "damaged" {
			state = "unreadable"
		} else {
			state = "complete"
		}
	}
	_, err = q.Exec("UPDATE history_sessions SET backfill_state=?,backfill_pos=?,backfill_key=? WHERE session_id=?", state, b.pos, b.key, b.id)
	if err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func needsCheckpointHistory(q Queryer, id, digest string) (bool, error) {
	var need bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM session_checkpoints WHERE session_id=?1 AND sha256=?2)
 AND NOT EXISTS(SELECT 1 FROM subagent_accounting WHERE child_session_id=?1)
 AND NOT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1)
 AND NOT EXISTS(SELECT 1 FROM history_messages WHERE session_id=?1)`, id, digest).Scan(&need)
	return need, err
}

func SeedHistoryFromCheckpoint(id, digest string, read func() (*core.CanonicalSessionSnapshot, error)) error {
	var need bool
	err := WithHistoryReadTx(context.Background(), func(q Queryer) error {
		var err error
		need, err = needsCheckpointHistory(q, id, digest)
		return err
	})
	if err != nil || !need {
		return err
	}
	snapshot, err := read()
	if err != nil {
		return err
	}
	projection, err := transcript.MaterializedSessionFromCanonical(id, snapshot)
	if err != nil {
		return err
	}
	_, err = submitDatabaseWrite("retain checkpoint history", func(c *Connection) (unitResult, error) {
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if need, err := needsCheckpointHistory(tx, id, digest); err != nil || !need {
			return unitResult{}, err
		}
		if err := replaceHistoryIn(tx, id, projection.Transcript); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}
