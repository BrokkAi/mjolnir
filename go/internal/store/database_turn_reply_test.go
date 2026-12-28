package store

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// turnReplyFixture applies one relay event per step to session-1 at the
// data directory's database, so readers that open DatabasePath() see it.
type turnReplyFixture struct {
	t        *testing.T
	database string
	steps    []core.MaterializedSessionMutation
}

func newTurnReplyFixture(t *testing.T) *turnReplyFixture {
	t.Helper()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	database := DatabasePath()
	t.Cleanup(func() { discardIdleReaders(database) })
	record := session("session-1", "project-1")
	dtOK(t, SaveSessionTo(database, &record))
	return &turnReplyFixture{t: t, database: database}
}

// prompt starts a turn at the next ordinal and returns that ordinal.
func (f *turnReplyFixture) prompt(text string) uint64 {
	position := uint64(len(f.steps)) + 1
	running := core.MaterializedExecutionState(core.MaterializedExecutionStateRunning{StartedAtMs: int64(position) * 100})
	turn := &core.MaterializedTurn{
		CommandID:         fmt.Sprintf("prompt-%d", position),
		AcceptedOrdinal:   dtPtr(position),
		TurnStartPosition: position,
		StartedAtMs:       int64(position) * 100,
	}
	f.steps = append(f.steps, core.MaterializedSessionMutation{
		Transcript: []core.TranscriptMutation{core.TranscriptMutationUpsert{Item: core.TranscriptItem{
			StableID:        fmt.Sprintf("user:%d", position),
			Position:        position,
			CreatedAtMs:     int64(position) * 100,
			LastChangedAtMs: int64(position) * 100,
			Body:            core.TranscriptBodyUser{Content: dtTextContent(f.t, text)},
		}}},
		Execution:  &running,
		ActiveTurn: &turn,
	})
	return position
}

// write appends text to the reply id, which began at position, at the next
// ordinal: the transcript joins every fragment of one message ID into one
// item that keeps its first position.
func (f *turnReplyFixture) write(id string, position uint64, text ...string) {
	ordinal := uint64(len(f.steps)) + 1
	chunks := make([]json.RawMessage, 0, len(text))
	for _, fragment := range text {
		chunks = append(chunks, dtAgentText(f.t, fragment))
	}
	f.steps = append(f.steps, dtUpsertOnly(core.TranscriptItem{
		StableID:                  id,
		Position:                  position,
		LatestContentEventOrdinal: dtPtr(ordinal),
		CreatedAtMs:               int64(position) * 100,
		LastChangedAtMs:           int64(ordinal) * 100,
		Body:                      core.TranscriptBodyAgent{Chunks: chunks},
	}))
}

// complete ends the turn that started at start and returns its ordinal.
func (f *turnReplyFixture) complete(start uint64) uint64 {
	ordinal := uint64(len(f.steps)) + 1
	idle := core.MaterializedExecutionState(core.MaterializedExecutionStateIdle{})
	var noTurn *core.MaterializedTurn
	f.steps = append(f.steps, core.MaterializedSessionMutation{
		Execution:  &idle,
		ActiveTurn: &noTurn,
		LastTurnOutcome: &core.MaterializedTurnOutcome{
			CommandID:         fmt.Sprintf("prompt-%d", start),
			AcceptedOrdinal:   dtPtr(start),
			TurnStartPosition: dtPtr(start),
			CompletedOrdinal:  ordinal,
			CompletedAtMs:     int64(ordinal) * 100,
			Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
		},
	})
	return ordinal
}

func (f *turnReplyFixture) apply() {
	f.t.Helper()
	dtApplyEach(f.t, f.database, f.steps)
}

// turnMessages is what every store surface that names a turn's message
// returns for the turn from start to completed.
func turnMessages(t *testing.T, database string, start, completed uint64) map[string]*string {
	t.Helper()
	connection := dtOpen(t, database)
	defer connection.Close()
	messages := map[string]*string{}
	summary := dtMust(loadMaterializedTurnSummaryFrom(database, "session-1", start, completed))
	messages["turn summary"] = summary.FinalMessage
	answers := dtMust(LoadChildAnswerMessages([]ChildAnswerSpan{{SessionID: "session-1", Span: &[2]uint64{start, completed}}}))
	messages["child answer"] = answers["session-1"]
	if item := dtMust(MaterializedAgentItemThrough(connection, "session-1", completed)); item != nil {
		text, _ := core.MaterializedAgentMessageText([]core.TranscriptItem{*item}, item.StableID)
		messages["notification through"] = &text
	} else {
		messages["notification through"] = nil
	}
	return messages
}

func checkTurnMessages(t *testing.T, got map[string]*string, want *string) {
	t.Helper()
	for surface, message := range got {
		switch {
		case want == nil && message != nil:
			t.Errorf("%s: %q, want none", surface, *message)
		case want != nil && message == nil:
			t.Errorf("%s: none, want %q", surface, *want)
		case want != nil && *message != *want:
			t.Errorf("%s: %q, want %q", surface, *message, *want)
		}
	}
}

// A reply that began early and resumed after a later reply wrote last, so it
// is the turn's message on every surface, though it keeps its first
// position. A newer reply that draws nothing never answers for the turn.
func TestEveryTurnMessageSurfaceNamesTheReplyWrittenLast(t *testing.T) {
	f := newTurnReplyFixture(t)
	start := f.prompt("first prompt")
	f.write("agent:a", 2, "A begins.")
	f.write("agent:b", 3, "B writes.")
	f.write("agent:a", 2, "A begins.", " A ends.")
	f.write("agent:blank", 5, "\x1b[0m\n")
	completed := f.complete(start)
	f.apply()

	checkTurnMessages(t, turnMessages(t, f.database, start, completed), dtPtr("A begins. A ends."))
	connection := dtOpen(t, f.database)
	defer connection.Close()
	dtEqual(t, dtMust(lastMaterializedTextAgentReplyID(connection, "session-1", completed)), "agent:a", "work-complete reply ID")
	message, ok := dtMust2(loadMaterializedFinishedTurnMessageFrom(f.database, "session-1"))
	dtTrue(t, ok)
	dtEqual(t, message, "A begins. A ends.", "finished-turn message")
	summary := dtMust(loadMaterializedSessionSummaryFrom(f.database, "session-1"))
	dtEqual(t, summary.LastAgentMessage, dtPtr("A begins. A ends."), "session summary")
	dtTrue(t, summary.LastAgentMessageFollowsLastUser)
}

// A turn's message is a reply whose text all arrived within the turn. A
// reply that resumed after the turn completed holds text the turn never
// wrote, and one that began before the prompt holds text from before it; the
// store cannot cut either at the bound, so neither answers for the turn.
func TestATurnMessageNeverCarriesTextFromOutsideTheTurn(t *testing.T) {
	f := newTurnReplyFixture(t)
	first := f.prompt("first prompt")
	f.write("agent:a", 2, "A answers the first prompt.")
	f.complete(first)
	second := f.prompt("second prompt")
	f.write("agent:a", 2, "A answers the first prompt.", " A continues.")
	f.write("agent:c", 6, "C answers.")
	f.write("agent:d", 7, "D begins.")
	completed := f.complete(second)
	f.write("agent:d", 7, "D begins.", " D writes after the turn.")
	f.apply()

	checkTurnMessages(t, turnMessages(t, f.database, second, completed), dtPtr("C answers."))
	// The session-wide summary has no turn bound: the reply written last is
	// the one that resumed after the turn, and it follows the last prompt.
	summary := dtMust(loadMaterializedSessionSummaryFrom(f.database, "session-1"))
	dtEqual(t, summary.LastAgentMessage, dtPtr("D begins. D writes after the turn."), "session summary")
	dtTrue(t, summary.LastAgentMessageFollowsLastUser)
}

// A reply that began before the last prompt and wrote after it follows the
// prompt, though its item sits before the prompt.
func TestASessionSummaryReplyResumedAfterThePromptFollowsIt(t *testing.T) {
	f := newTurnReplyFixture(t)
	first := f.prompt("first prompt")
	f.write("agent:a", 2, "A begins.")
	f.write("agent:b", 3, "B writes.")
	f.complete(first)
	f.prompt("second prompt")
	f.write("agent:a", 2, "A begins.", " A answers the second prompt.")
	f.apply()

	summary := dtMust(loadMaterializedSessionSummaryFrom(f.database, "session-1"))
	dtEqual(t, summary.LastAgentMessage, dtPtr("A begins. A answers the second prompt."), "session summary")
	dtTrue(t, summary.LastAgentMessageFollowsLastUser)
	dtEqual(t, summary.LastUserMessage, dtPtr("second prompt"))
}

func dtMust2[T, U any](first T, second U, err error) (T, U) {
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	return first, second
}
