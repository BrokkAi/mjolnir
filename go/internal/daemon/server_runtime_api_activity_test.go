package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// `ViewerSession` has no `Default`, and only its id and state matter here, so
// the fixture decodes the required fields.
func activitySnapshot(t *testing.T, sessions [][2]string) server.ViewerSnapshot {
	t.Helper()
	capabilities, err := json.Marshal(server.ViewerSessionCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]server.ViewerSession, 0, len(sessions))
	for _, session := range sessions {
		id, state := session[0], session[1]
		data, err := json.Marshal(map[string]any{
			"id":                     id,
			"title":                  id,
			"harness_kind":           "claude",
			"profile_id":             "profile-1",
			"bundle_id":              "bundle-1",
			"target_id":              "target-1",
			"state":                  state,
			"created_at":             "2026-01-01T00:00:00Z",
			"updated_at":             "2026-01-01T00:00:00Z",
			"has_error":              false,
			"conversation_available": false,
			"lifecycle":              "live",
			"capabilities":           json.RawMessage(capabilities),
		})
		if err != nil {
			t.Fatal(err)
		}
		var row server.ViewerSession
		if err := json.Unmarshal(data, &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return server.ViewerSnapshot{Sessions: server.ViewerSessionsFromRows(rows)}
}

// busyActivityError is SQLite's own answer to a write that meets another
// writer, wrapped as the recorder wraps it.
func busyActivityError(t *testing.T) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "busy.sqlite3")
	holder, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Close() })
	holder.SetMaxOpenConns(1)
	if _, err := holder.Exec("CREATE TABLE activity (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	_, err = writer.Exec("INSERT INTO activity (id) VALUES ('x')")
	if err == nil || !store.IsBusyError(err) {
		t.Fatalf("the second writer meets a busy database: %v", err)
	}
	return fmt.Errorf("record_api_activities: %w", err)
}

// Hard-won: 3c668c3d: one SQLITE_BUSY recorder failure terminated the native API server.
func TestRecorderRetriesTheSameDiffAfterAFailureAndKeepsRunning(t *testing.T) {
	sender, receiver := sessionruntime.NewWatch(activitySnapshot(t, nil))
	type changeList = []struct {
		V0 string
		V1 core.ApiActivityState
	}
	calls := make(chan changeList, 8)
	busy := busyActivityError(t)
	attempt := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recorder := make(chan error, 1)
	go func() {
		recorder <- recordActivityStream(ctx, receiver, func(changed changeList, _ int64) error {
			attempt++
			calls <- changed
			if attempt == 1 {
				return busy
			}
			return nil
		})
	}()
	next := func() changeList {
		t.Helper()
		select {
		case changed := <-calls:
			return changed
		case <-time.After(10 * time.Second):
			t.Fatal("the recorder was not called")
			return nil
		}
	}
	ids := func(changed changeList) []string {
		names := make([]string, 0, len(changed))
		for _, entry := range changed {
			names = append(names, entry.V0)
		}
		return names
	}

	if err := sender.Send(activitySnapshot(t, [][2]string{{"session-1", "working"}})); err != nil {
		t.Fatal(err)
	}
	first := next()
	if len(first) != 1 || first[0].V0 != "session-1" {
		t.Fatalf("first = %v", first)
	}

	// The failed diff was not retired, so the next attempt carries
	// session-1 again alongside the new session.
	if err := sender.Send(activitySnapshot(t, [][2]string{{"session-1", "working"}, {"session-2", "idle"}})); err != nil {
		t.Fatal(err)
	}
	second := next()
	if got := ids(second); !slices.Equal(got, []string{"session-1", "session-2"}) {
		t.Fatalf("second = %v", got)
	}

	// The loop is still alive after the failure.
	if err := sender.Send(activitySnapshot(t, [][2]string{{"session-1", "done"}, {"session-2", "idle"}})); err != nil {
		t.Fatal(err)
	}
	third := next()
	if got := ids(third); !slices.Equal(got, []string{"session-1"}) {
		t.Fatalf("third = %v", got)
	}

	sender.Close()
	select {
	case err := <-recorder:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the recorder did not stop when the sender went away")
	}
}
