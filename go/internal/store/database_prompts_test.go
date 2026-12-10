// Port of mj-store/src/database/prompts.rs (its #[cfg(test)] items).

package store

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// recordPromptTo records a delivered prompt keyed by its event ordinal, for
// fixtures that need several rows of the same text. submittedAt nil records
// the current time.
func recordPromptTo(path, sessionID, bundleID string, eventOrdinal uint64, submittedAt *string, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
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
	canonicalBundle, err := sessionProjectID(tx, sessionID, bundleID)
	if err != nil {
		return err
	}
	contextCreated := "unknown"
	if submittedAt != nil {
		contextCreated = *submittedAt
	}
	if _, err := tx.Exec(`INSERT INTO session_contexts(session_id, bundle_id, created_at) VALUES (?1, ?2, ?3)
         ON CONFLICT(session_id) DO NOTHING`, sessionID, canonicalBundle, contextCreated); err != nil {
		return err
	}
	var actualBundle string
	if err := tx.QueryRow("SELECT bundle_id FROM session_contexts WHERE session_id = ?1", sessionID).Scan(&actualBundle); err != nil {
		return err
	}
	if actualBundle != canonicalBundle {
		return fmt.Errorf("session %s belongs to bundle %s, not %s", sessionID, actualBundle, bundleID)
	}
	stamp := core.FormatChronoRFC3339(time.Now())
	if submittedAt != nil {
		stamp = *submittedAt
	}
	if _, err := tx.Exec(`INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
         VALUES (?1, ?2, ?3, ?4)
         ON CONFLICT(session_id, event_ordinal) DO NOTHING`, sessionID, int64(eventOrdinal), stamp, text); err != nil {
		return err
	}
	return tx.Commit()
}

// searchPromptsFrom is every match in one page, for tests that check what a
// search finds rather than how it pages.
func searchPromptsFrom(path, sessionID, bundleID string, scope core.HistoryScope, query string) ([]core.PromptHistoryEntry, error) {
	page, err := searchPromptPageFrom(path, sessionID, bundleID, scope, query, nil, 10_000)
	if err != nil {
		return nil, err
	}
	if page.Next != nil {
		panic("the test history fits in one page")
	}
	return page.Entries, nil
}

func TestPromptWriterQueueAndPersistentConnection(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	liveSessions(t, database, [][2]string{{"session-1", "project-1"}})
	owner := dtMust(startDatabaseWriterAt(database, true))
	defer func() { dtOK(t, owner.Shutdown()) }()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := DatabaseWriterExecute(owner.Writer(), "held", func(*Connection) (struct{}, error) {
			close(started)
			<-release
			return struct{}{}, nil
		})
		done <- err
	}()
	<-started
	returned := make(chan struct{})
	go func() {
		EnqueueUserPrompt("session-1", "cmd-1", "first")
		EnqueueUserPrompt("session-1", "cmd-1", "duplicate")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("enqueue blocked behind the writer")
	}
	close(release)
	dtOK(t, <-done)
	dtOK(t, FlushUserPrompts(context.Background()))
	dtOK(t, RecordUserPrompt("session-1", "cmd-2", "second"))
	dtEqual(t, dtPromptTexts(dtMust(sessionPromptsFrom(database, "session-1"))), []string{"second", "first"})
	EnqueueUserPrompt("session-1", "cmd-3", "shutdown")
	dtOK(t, owner.Shutdown())
	dtEqual(t, dtPromptTexts(dtMust(sessionPromptsFrom(database, "session-1"))), []string{"shutdown", "second", "first"})
}

// Force the synchronous job to be selected before the queued prompt's wake,
// so the test covers ordering even when both channels are ready.
func TestPromptQueuePrecedesAbandonedPrompt(t *testing.T) {
	for _, draft := range []string{"same text", "later draft"} {
		t.Run(draft, func(t *testing.T) {
			database := dtDatabase(t, "hel.sqlite3")
			liveSessions(t, database, [][2]string{{"session-1", "project-1"}})
			owner := dtMust(startDatabaseWriterAt(database, true))
			defer func() { dtOK(t, owner.Shutdown()) }()
			started, release, heldDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				_, err := DatabaseWriterExecute(owner.Writer(), "held", func(*Connection) (struct{}, error) {
					close(started)
					<-release
					return struct{}{}, nil
				})
				heldDone <- err
			}()
			<-started
			EnqueueUserPrompt("session-1", "cmd-1", "same text")
			// Suppress the wake to deterministically exercise the synchronous job's
			// own drain instead of relying on select's random choice.
			<-owner.Writer().promptHistoryNotify
			draftDone := make(chan error, 1)
			go func() { draftDone <- RecordAbandonedPrompt("session-1", "project-1", draft) }()
			deadline := time.Now().Add(5 * time.Second)
			for len(owner.Writer().sender) == 0 && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if len(owner.Writer().sender) == 0 {
				close(release)
				<-heldDone
				<-draftDone
				t.Fatal("abandoned prompt was not queued")
			}
			close(release)
			dtOK(t, <-heldDone)
			dtOK(t, <-draftDone)
			conn := dtMust(openReader(database))
			defer conn.Close()
			rows := dtMust(conn.Query("SELECT text, command_id FROM prompt_history WHERE session_id = ?1 ORDER BY history_id", "session-1"))
			defer rows.Close()
			var texts []string
			var commands []sql.NullString
			for rows.Next() {
				var text string
				var command sql.NullString
				dtOK(t, rows.Scan(&text, &command))
				texts = append(texts, text)
				commands = append(commands, command)
			}
			dtOK(t, rows.Err())
			expected := []string{"same text"}
			if draft != "same text" {
				expected = append(expected, draft)
			}
			dtEqual(t, texts, expected)
			dtEqual(t, commands[0], sql.NullString{String: "cmd-1", Valid: true})
			if len(commands) > 1 {
				dtEqual(t, commands[1], sql.NullString{})
			}
		})
	}
}
