// Port of the tests in mj-store/src/database/github_watch.rs.

package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestSelfActionExactIDIsScopedToEventKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-watch.sqlite")
	creator := session("session-1", "project-1")
	if err := SaveSessionTo(path, &creator); err != nil {
		t.Fatal(err)
	}
	connection, err := openWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	timestamp := "2026-01-01T00:00:00Z"
	commentKind := core.GithubEventKindComment
	id := int64(42)
	reg := GithubWatchRegistration{
		Owner:        "owner",
		Repo:         "repo",
		Number:       1,
		SessionID:    "session-1",
		ClearOrdinal: 0,
		Role:         GithubSubscriptionRoleParticipant,
		SubscribedAt: timestamp,
		Kind:         "pull_request",
		Title:        "title",
		URL:          "url",
		CreatedAt:    timestamp,
		SelfAction: &GithubSelfAction{
			ToolStableID:    "tool",
			GithubEventKind: &commentKind,
			GithubEventID:   &id,
			StartedAtMs:     0,
			CompletedAtMs:   1,
		},
	}
	if committed, err := commitGithubWatchRegistrationWith(connection, reg); err != nil || !committed {
		t.Fatalf("registration committed %v, %v", committed, err)
	}
	watch := GithubItemWatch{
		Owner: "owner", Repo: "repo", Number: 1, Kind: "pull_request", Title: "title", URL: "url",
		CreatedAt: timestamp, TimelineAt: timestamp, TimelineID: 0, ReviewCommentsAt: timestamp,
		ReviewCommentsID: 0, ProcessedAt: timestamp, RecordedUpdatedAt: nil,
	}
	progress := GithubItemProgress{
		TimelineAt: timestamp, TimelineID: 42, ReviewCommentsAt: timestamp, ReviewCommentsID: 42, ProcessedAt: timestamp,
	}
	review, reviewComment := core.GithubEventKindReview, core.GithubEventKindReviewComment
	var events []MappedGithubEvent
	for _, entry := range []struct {
		key  string
		kind *core.GithubEventKind
	}{
		{"comment", &commentKind},
		{"review", &review},
		{"review_comment", &reviewComment},
		{"lifecycle", nil},
	} {
		author := "author"
		events = append(events, MappedGithubEvent{
			Key:             entry.key,
			GithubID:        &id,
			GithubEventKind: entry.kind,
			Body:            core.MailboxEventBodyPlainText{Text: entry.key},
			Author:          &author,
			Timestamp:       timestamp,
			Lifecycle:       entry.kind == nil,
		})
	}
	outcome, err := commitGithubTimelineWith(connection, watch, progress, events, nil, map[string][]string{})
	if err != nil || outcome != (githubTimelineOutcome{committed: true, enqueued: true}) {
		t.Fatalf("timeline outcome %+v, %v", outcome, err)
	}
	rows, err := connection.Query("SELECT event_key, unpark FROM mailbox_outbox ORDER BY event_key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		var unpark bool
		if err := rows.Scan(&key, &unpark); err != nil {
			t.Fatal(err)
		}
		if !unpark {
			t.Fatalf("GitHub event %s cannot start a parked session", key)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lifecycle:session-1", "review:session-1", "review_comment:session-1"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
}

func githubTestUpdate(t *testing.T, update string) core.RelayObservation {
	t.Helper()
	var decoded acpschema.SessionUpdate
	if err := json.Unmarshal([]byte(update), &decoded); err != nil {
		t.Fatal(err)
	}
	return core.RelayObservationSessionUpdate{Update: decoded}
}

func githubTestAgentMessage(t *testing.T, text string, messageID string) core.RelayObservation {
	t.Helper()
	return githubTestUpdate(t, fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q},"messageId":%q}`, text, messageID))
}

// Hard-won: #1763: a steered wake shifted the running turn's start.
func TestSteeredWakeKeepsTheReceivingTurnWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steered-window.sqlite")
	record := session("session-1", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	empty := core.MaterializedSessionEmpty("session-1")
	if err := SaveMaterializedSessionTo(path, &empty); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	start := `{"type":"turn_started","data":{"turn":{"command_id":"T0","turn_start_position":1,"started_at_ms":100}}}`
	wake := `{"type":"turn_started","data":{"turn":{"command_id":"W1","turn_start_position":2,"started_at_ms":200,"steered_into":"T0"}}}`
	for _, event := range []struct {
		time int64
		body string
	}{{100, start}, {200, wake}} {
		if _, err := connection.Exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('session-1',?1,?2)", event.time, event.body); err != nil {
			t.Fatal(err)
		}
	}
	active := `{"command_id":"W1","turn_start_position":2,"started_at_ms":200,"steered_into":"T0"}`
	if _, err := connection.Exec("UPDATE materialized_sessions SET active_turn_json=?1, execution_state='running', running_started_at_ms=100 WHERE session_id='session-1'", active); err != nil {
		t.Fatal(err)
	}
	windows, err := loadGithubSessionTurnWindowsFrom(path, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []GithubSessionTurnWindow{{StartedAtMs: 100}}; !reflect.DeepEqual(windows, want) {
		t.Fatalf("turn windows = %+v, want %+v", windows, want)
	}
	end := `{"type":"turn_ended","data":{"turn":{"command_id":"T0","completed_ordinal":3,"completed_at_ms":300,"outcome":{"kind":"completed"}}}}`
	if _, err := connection.Exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('session-1',300,?1)", end); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("UPDATE materialized_sessions SET active_turn_json=NULL, execution_state='idle', running_started_at_ms=NULL WHERE session_id='session-1'"); err != nil {
		t.Fatal(err)
	}
	windows, err = loadGithubSessionTurnWindowsFrom(path, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	completed := int64(300)
	if want := []GithubSessionTurnWindow{{StartedAtMs: 100, CompletedAtMs: &completed}}; !reflect.DeepEqual(windows, want) {
		t.Fatalf("turn windows = %+v, want %+v", windows, want)
	}
}

// Hard-won: b4476dc76: comments a session posted in turns the harness started on its own still came back to it.
func TestTurnsTheHarnessStartsEndWithItsLastWorkBeforeTheNextTurnOrRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harness-turns.sqlite")
	record := session("session-1", "project-1")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	observations := []struct {
		recordedAtMs int64
		observation  core.RelayObservation
	}{
		{1_000, core.RelayObservationHarnessTurnStarted{StartedAtMs: 1_000}},
		{1_500, githubTestUpdate(t, `{"sessionUpdate":"tool_call","toolCallId":"comment","title":"gh issue comment"}`)},
		{4_000, githubTestUpdate(t, `{"sessionUpdate":"tool_call_update","toolCallId":"comment","status":"completed"}`)},
		{5_000, githubTestAgentMessage(t, "Posted.", "reply")},
		{5_200, core.RelayObservationHarnessTurnSettled{}},
		// A notice while idle is not the agent's work.
		{60_000, core.RelayObservationNotice{Message: "Delivered 1 mailbox event"}},
		{100_000, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100_000}},
		{100_500, githubTestAgentMessage(t, "Working.", "interrupted")},
		{200_000, core.RelayObservationSessionRestarted{}},
		// A message after the restart does not stretch the interrupted turn.
		{300_000, githubTestAgentMessage(t, "Resumed.", "resume-notice")},
		{400_000, core.RelayObservationHarnessTurnStarted{StartedAtMs: 400_000}},
		{400_500, githubTestAgentMessage(t, "Still working.", "running")},
	}
	current, err := LoadMaterializedSessionFrom(path, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	if current == nil {
		t.Fatal("the saved session has no projection")
	}
	_, err = applyProjectionPageTest(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
		for _, observed := range observations {
			event := &core.RelayEvent{
				Format:         core.RelayEventFormatV1,
				Ordinal:        current.AppliedEventOrdinal + 1,
				PreviousDigest: current.AppliedEventDigest,
				RecordedAtMs:   observed.recordedAtMs,
				Observation:    observed.observation,
			}
			digest, err := core.RelayEventDigest(event)
			if err != nil {
				return struct{}{}, err
			}
			event.Digest = digest
			projected, err := transcript.ProjectRelayEvent(current, event)
			if err != nil {
				return struct{}{}, err
			}
			mutation := projected.Mutation
			if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &mutation); err != nil {
				return struct{}{}, err
			}
			if err := transcript.ApplyCommittedProjectionEvent(current, event, mutation); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	window := func(startedAtMs int64, completedAtMs *int64) GithubSessionTurnWindow {
		return GithubSessionTurnWindow{StartedAtMs: startedAtMs, CompletedAtMs: completedAtMs}
	}
	at := func(ms int64) *int64 { return &ms }
	windows, err := loadGithubSessionTurnWindowsFrom(path, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []GithubSessionTurnWindow{
		window(1_000, at(5_200)),
		window(100_000, at(200_000)),
		window(400_000, nil),
	}
	if !reflect.DeepEqual(windows, want) {
		t.Fatalf("turn windows = %+v, want %+v", windows, want)
	}
}

// loadGithubSessionTurnWindowsFrom is test-only in Rust.
func loadGithubSessionTurnWindowsFrom(path string, sessionID string) ([]GithubSessionTurnWindow, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	windows, err := sessionTurnWindows(tx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return windows, nil
}
