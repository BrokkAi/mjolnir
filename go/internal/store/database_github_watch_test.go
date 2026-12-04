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
	_, err = applyProjectionPageTo(path, "session-1", func(page *ProjectionPage) (struct{}, error) {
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
