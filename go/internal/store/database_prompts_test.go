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
	connection, err := openWritable(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.Begin()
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
	if _, err := tx.Exec(`INSERT INTO session_contexts(session_id, bundle_id, created_at) VALUES ($1, $2, $3)
         ON CONFLICT(session_id) DO NOTHING`, sessionID, canonicalBundle, contextCreated); err != nil {
		return err
	}
	var actualBundle string
	if err := tx.QueryRow("SELECT bundle_id FROM session_contexts WHERE session_id = $1", sessionID).Scan(&actualBundle); err != nil {
		return err
	}
	if actualBundle != canonicalBundle {
		return fmt.Errorf("session %s belongs to bundle %s, not %s", sessionID, actualBundle, bundleID)
	}
	stamp := core.FormatChronoRFC3339(time.Now())
	if submittedAt != nil {
		stamp = *submittedAt
	}
	if _, err := tx.Exec(`INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text, folded_text)
         VALUES ($1, $2, $3, $4, $5)
         ON CONFLICT(session_id, event_ordinal) DO NOTHING`, sessionID, int64(eventOrdinal), stamp, text, foldPrompt(text)); err != nil {
		return err
	}
	return tx.Commit()
}

// searchPromptsFrom is every match in one page, for tests that check what a
// search finds rather than how it pages.
func searchPromptsFrom(path, sessionID, bundleID string, scope core.HistoryScope, query string) ([]core.PromptHistoryEntry, error) {
	page, err := searchPromptPageFrom(context.Background(), path, sessionID, bundleID, scope, query, nil, 10_000)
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
	// With no prompt waiting to be written, recall does not wait behind an
	// unrelated write.
	idle := make(chan error, 1)
	go func() {
		_, err := sessionPromptsFrom(context.Background(), database, "session-1")
		idle <- err
	}()
	select {
	case err := <-idle:
		dtOK(t, err)
	case <-time.After(time.Second):
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
		t.Fatal("prompt history read waited behind an unrelated write")
	}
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
		if err := <-done; err != nil {
			t.Error(err)
		}
		t.Fatal("enqueue blocked behind the writer")
	}
	// Recall right after a send shows it, though the prompt still waits
	// behind the busy writer.
	read := make(chan []core.PromptHistoryEntry, 1)
	go func() {
		entries, err := sessionPromptsFrom(context.Background(), database, "session-1")
		if err != nil {
			t.Error(err)
		}
		read <- entries
	}()
	select {
	case entries := <-read:
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
		t.Fatalf("prompt history read %v while its prompt was still queued", dtPromptTexts(entries))
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	dtOK(t, <-done)
	dtEqual(t, dtPromptTexts(<-read), []string{"first"})
	dtOK(t, RecordUserPrompt("session-1", "cmd-2", "second"))
	dtEqual(t, dtPromptTexts(dtMust(sessionPromptsFrom(context.Background(), database, "session-1"))), []string{"second", "first"})
	EnqueueUserPrompt("session-1", "cmd-3", "shutdown")
	dtOK(t, owner.Shutdown())
	dtEqual(t, dtPromptTexts(dtMust(sessionPromptsFrom(context.Background(), database, "session-1"))), []string{"shutdown", "second", "first"})

	// With no writer installed, prompt history is refused like every other
	// write instead of opening the database directly.
	if err := RecordUserPrompt("session-1", "cmd-4", "after shutdown"); err == nil {
		t.Fatal("RecordUserPrompt wrote without a writer")
	}
	if err := RecordAbandonedPrompt("session-1", "project-1", "draft after shutdown"); err == nil {
		t.Fatal("RecordAbandonedPrompt wrote without a writer")
	}
	EnqueueUserPrompt("session-1", "cmd-5", "queued after shutdown")
	dtEqual(t, dtPromptTexts(dtMust(sessionPromptsFrom(context.Background(), database, "session-1"))), []string{"shutdown", "second", "first"})
}

// A prompt accepted before shutdown must finish draining before recall reads,
// even though admission closes before the writer drains its queue.
func TestPromptRecallWaitsForAcceptedPromptDuringShutdown(t *testing.T) {
	database := dtDatabase(t, "hel.sqlite3")
	liveSessions(t, database, [][2]string{{"session-1", "project-1"}})
	owner := dtMust(startDatabaseWriterAt(database, true))
	defer func() { dtOK(t, owner.Shutdown()) }()
	started, release := make(chan struct{}), make(chan struct{})
	heldDone := make(chan error, 1)
	go func() {
		_, err := DatabaseWriterExecute(owner.Writer(), "held", func(*Connection) (struct{}, error) {
			close(started)
			<-release
			return struct{}{}, nil
		})
		heldDone <- err
	}()
	<-started
	EnqueueUserPrompt("session-1", "cmd-shutdown", "during shutdown")
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- owner.Shutdown() }()
	deadline := time.Now().Add(5 * time.Second)
	for DatabaseWriterInstalled() {
		if time.Now().After(deadline) {
			close(release)
			if err := <-heldDone; err != nil {
				t.Error(err)
			}
			if err := <-shutdownDone; err != nil {
				t.Error(err)
			}
			t.Fatal("writer admission did not close")
		}
		runtime.Gosched()
	}
	type recallResult struct {
		entries []core.PromptHistoryEntry
		err     error
	}
	recall := make(chan recallResult, 1)
	go func() {
		entries, err := sessionPromptsFrom(context.Background(), database, "session-1")
		recall <- recallResult{entries, err}
	}()
	select {
	case result := <-recall:
		close(release)
		if err := <-heldDone; err != nil {
			t.Error(err)
		}
		if err := <-shutdownDone; err != nil {
			t.Error(err)
		}
		if result.err != nil {
			t.Error(result.err)
		}
		t.Fatalf("prompt history read %v while accepted prompt was still queued during shutdown", dtPromptTexts(result.entries))
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-heldDone; err != nil {
		t.Error(err)
	}
	result := <-recall
	if result.err != nil {
		t.Errorf("read prompt history: %v", result.err)
	}
	dtEqual(t, dtPromptTexts(result.entries), []string{"during shutdown"})
	dtOK(t, <-shutdownDone)
}

// Verify strict FIFO ordering in both directions between EnqueueUserPrompt and
// synchronous RecordAbandonedPrompt while a slow database job holds the writer.
func TestPromptQueuePreservesOrderWithAbandonedPrompts(t *testing.T) {
	waitQueueLen := func(w *DatabaseWriter, want int) bool {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			w.promptHistoryMu.Lock()
			n := len(w.promptHistoryQueue)
			w.promptHistoryMu.Unlock()
			if n >= want {
				return true
			}
			runtime.Gosched()
		}
		return false
	}

	readHistory := func(t *testing.T, database string) ([]string, []sql.NullString) {
		t.Helper()
		conn := dtMust(openReader(database))
		defer conn.Close()
		rows := dtMust(conn.Query("SELECT text, command_id FROM prompt_history WHERE session_id = $1 ORDER BY history_id", "session-1"))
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
		return texts, commands
	}

	for _, draft := range []string{"same text", "later draft"} {
		t.Run("prompt_before_"+draft, func(t *testing.T) {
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
			draftDone := make(chan error, 1)
			go func() { draftDone <- RecordAbandonedPrompt("session-1", "project-1", draft) }()
			if !waitQueueLen(owner.Writer(), 2) {
				close(release)
				for _, err := range []error{<-heldDone, <-draftDone} {
					if err != nil {
						t.Error(err)
					}
				}
				t.Fatal("abandoned prompt was not queued")
			}
			close(release)
			dtOK(t, <-heldDone)
			dtOK(t, <-draftDone)
			texts, commands := readHistory(t, database)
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

	for _, draft := range []string{"same text", "earlier draft"} {
		t.Run("draft_before_"+draft, func(t *testing.T) {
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
			draftDone := make(chan error, 1)
			go func() { draftDone <- RecordAbandonedPrompt("session-1", "project-1", draft) }()
			if !waitQueueLen(owner.Writer(), 1) {
				close(release)
				for _, err := range []error{<-heldDone, <-draftDone} {
					if err != nil {
						t.Error(err)
					}
				}
				t.Fatal("earlier abandoned prompt was not queued")
			}
			EnqueueUserPrompt("session-1", "cmd-1", "same text")
			close(release)
			dtOK(t, <-heldDone)
			dtOK(t, <-draftDone)
			dtOK(t, FlushUserPrompts(context.Background()))
			texts, commands := readHistory(t, database)
			dtEqual(t, texts, []string{draft, "same text"})
			dtEqual(t, commands, []sql.NullString{{}, {String: "cmd-1", Valid: true}})
		})
	}
}
