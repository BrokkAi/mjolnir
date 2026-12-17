// Port of the tests in mj-store/src/database/turn_outcome.rs.

package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// legacyTurns is one stored turn for every legacy outcome shape, with and
// without a provider diagnostic.
func legacyTurns(t testing.TB) []core.MaterializedTurnOutcome {
	t.Helper()
	var outcomes []core.TurnOutcomeKind
	for _, stopReason := range []string{
		"EndTurn",
		"Cancelled",
		"error",
		"awaiting_input",
		"QuotaLimit",
		"prompt_unanswered",
		"ModelCapacity",
		"Refusal",
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindCompleted{StopReason: stopReason})
	}
	reason := func(reason core.OutcomeReason) *core.OutcomeReason { return &reason }
	for _, why := range []*core.OutcomeReason{
		nil,
		reason(core.OutcomeReasonLegacyUnclassified),
		reason(core.OutcomeReasonRequestedCancellation),
		reason(core.OutcomeReasonWorkerRestarted),
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindInterrupted{Message: "original interruption", Reason: why})
	}
	for _, why := range []*core.OutcomeReason{
		nil,
		reason(core.OutcomeReasonAdmissionRejected),
		reason(core.OutcomeReasonRuntimeFailure),
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindRejected{Message: "original rejection", Reason: why})
	}
	var turns []core.MaterializedTurnOutcome
	for index, outcome := range outcomes {
		for _, diagnostic := range []bool{false, true} {
			var diagnosticValue any
			if diagnostic {
				diagnosticValue = map[string]any{"message": "different provider diagnostic", "code": "service"}
			}
			encoded, err := json.Marshal(map[string]any{
				"command_id":       fmt.Sprintf("turn-%d-%v", index, diagnostic),
				"accepted_ordinal": index + 1, "turn_start_position": index + 1,
				"completed_ordinal": index + 2, "completed_at_ms": 100,
				"outcome":    outcome,
				"diagnostic": diagnosticValue,
				"usage":      map[string]any{"scope": "turn", "input_tokens": 42, "output_tokens": 10, "total_tokens": 52},
			})
			if err != nil {
				t.Fatal(err)
			}
			var turn core.MaterializedTurnOutcome
			if err := json.Unmarshal(encoded, &turn); err != nil {
				t.Fatal(err)
			}
			turns = append(turns, turn)
		}
	}
	return turns
}

func TestStoredSemanticTurnsPreserveRawReasonsAndDiagnosticsExactly(t *testing.T) {
	for _, turn := range legacyTurns(t) {
		body, err := serializeTurnOutcome(&turn)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := deserializeTurnOutcome(body)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded, turn) {
			t.Fatalf("round trip changed the turn:\n got %#v\nwant %#v", decoded, turn)
		}
		var raw core.MaterializedTurnOutcome
		if json.Unmarshal([]byte(body), &raw) == nil {
			t.Fatalf("a stored body must not decode as a raw turn: %s", body)
		}
		var semantic core.ApiTurnOutcome
		if err := json.Unmarshal([]byte(body), &semantic); err != nil {
			t.Fatal(err)
		}
		if want := core.ApiTurnOutcomeFrom(&turn); !reflect.DeepEqual(semantic, want) {
			t.Fatalf("semantic outcome:\n got %#v\nwant %#v", semantic, want)
		}
		if completed, ok := turn.Outcome.(core.TurnOutcomeKindCompleted); ok && completed.StopReason == "Cancelled" {
			if semantic.Outcome.Kind != core.TurnResultKindCancelled {
				t.Fatalf("a cancelled stop reason reads as %v", semantic.Outcome.Kind)
			}
		}
	}
}

func TestProjectedTurnSummariesMatchFullResults(t *testing.T) {
	path := dtDatabase(t, "summaries.sqlite3")
	record := session("summary-results", "project-1")
	dtOK(t, SaveSessionTo(path, &record))
	connection := dtOpen(t, path)
	want := map[string]core.TurnResult{}
	for _, turn := range legacyTurns(t) {
		mailboxInsertTurn(t, connection, record.ID, turn)
		want[turn.CommandID] = turn.Result()
	}
	turns := dtMust(projectedTurnSummaries(connection, record.ID))
	if len(turns) != len(want) {
		t.Fatalf("got %d summaries, want %d", len(turns), len(want))
	}
	for _, turn := range turns {
		if got := turn.Result(); !reflect.DeepEqual(got, want[turn.CommandID]) {
			t.Errorf("%s result = %#v, want %#v", turn.CommandID, got, want[turn.CommandID])
		}
	}
}
