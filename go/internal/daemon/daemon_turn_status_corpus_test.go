// The turn-status corpus covers dashboard and API projections of the same runtime.

package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// corpusStrict decodes data into target and refuses unknown members, as the
// Rust fixture types' `deny_unknown_fields` does.
func corpusStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

type corpusCase struct {
	Name                   string                    `json:"name"`
	Description            string                    `json:"description"`
	Sessions               []corpusSession           `json:"sessions"`
	Subagents              []corpusRelation          `json:"subagents"`
	NativeAgents           []corpusNative            `json:"native_agents"`
	Reviews                []corpusReview            `json:"reviews"`
	CommittedSubagentHolds []corpusHold              `json:"committed_subagent_holds"`
	Expected               map[string]corpusExpected `json:"expected"`
}

func (c *corpusCase) UnmarshalJSON(data []byte) error {
	type plain corpusCase
	return corpusStrict(data, (*plain)(c))
}

type corpusSession struct {
	ID                        string                          `json:"id"`
	State                     core.SessionState               `json:"state"`
	Connected                 bool                            `json:"connected"`
	Error                     *wiretypes.ViewError            `json:"error"`
	Archived                  bool                            `json:"archived"`
	Lifecycle                 *wiretypes.RuntimeLifecycleKind `json:"lifecycle"`
	HarnessKind               core.HarnessKind                `json:"harness_kind"`
	Operational               map[string]json.RawMessage      `json:"operational"`
	Transcript                corpusTranscript                `json:"transcript"`
	LastError                 *string                         `json:"last_error"`
	ViewedThroughEventOrdinal uint64                          `json:"viewed_through_event_ordinal"`
}

func (s *corpusSession) UnmarshalJSON(data []byte) error {
	type plain corpusSession
	return corpusStrict(data, (*plain)(s))
}

type corpusTranscript struct {
	Execution           core.MaterializedExecutionState
	ActiveTurn          *core.MaterializedTurn
	PendingElicitations []core.ElicitationRequest
	Unread              *uint64
	LastTurnOutcome     *core.MaterializedTurnOutcome
}

func (t *corpusTranscript) UnmarshalJSON(data []byte) error {
	var raw struct {
		Execution           json.RawMessage               `json:"execution"`
		ActiveTurn          *core.MaterializedTurn        `json:"active_turn"`
		PendingElicitations []core.ElicitationRequest     `json:"pending_elicitations"`
		Unread              *uint64                       `json:"unread"`
		LastTurnOutcome     *core.MaterializedTurnOutcome `json:"last_turn_outcome"`
	}
	if err := corpusStrict(data, &raw); err != nil {
		return err
	}
	*t = corpusTranscript{
		Execution:           core.MaterializedExecutionStateIdle{},
		ActiveTurn:          raw.ActiveTurn,
		PendingElicitations: raw.PendingElicitations,
		Unread:              raw.Unread,
		LastTurnOutcome:     raw.LastTurnOutcome,
	}
	if len(raw.Execution) > 0 {
		execution, err := core.UnmarshalMaterializedExecutionStateJSON(raw.Execution)
		if err != nil {
			return err
		}
		t.Execution = execution
	}
	return nil
}

type corpusRelation struct {
	Child  string            `json:"child"`
	Parent string            `json:"parent"`
	Kind   core.SubagentKind `json:"kind"`
}

func (r *corpusRelation) UnmarshalJSON(data []byte) error {
	type plain corpusRelation
	return corpusStrict(data, (*plain)(r))
}

type corpusNative struct {
	Owner           string                `json:"owner"`
	ParentSessionID *string               `json:"parent_session_id"`
	SessionID       string                `json:"session_id"`
	StableID        *string               `json:"stable_id"`
	State           core.NativeAgentState `json:"state"`
	PendingInput    bool                  `json:"pending_input"`
}

func (n *corpusNative) UnmarshalJSON(data []byte) error {
	type plain corpusNative
	return corpusStrict(data, (*plain)(n))
}

type corpusReview struct {
	SessionID    string
	Phase        core.TurnReviewPhase
	HasQuestions bool
}

func (r *corpusReview) UnmarshalJSON(data []byte) error {
	var raw struct {
		SessionID    string          `json:"session_id"`
		Phase        json.RawMessage `json:"phase"`
		HasQuestions bool            `json:"has_questions"`
	}
	if err := corpusStrict(data, &raw); err != nil {
		return err
	}
	phase, err := core.UnmarshalTurnReviewPhase(raw.Phase)
	if err != nil {
		return err
	}
	*r = corpusReview{SessionID: raw.SessionID, Phase: phase, HasQuestions: raw.HasQuestions}
	return nil
}

type corpusHold struct {
	Child            string `json:"child"`
	HandbackRecorded bool   `json:"handback_recorded"`
}

func (h *corpusHold) UnmarshalJSON(data []byte) error {
	type plain corpusHold
	return corpusStrict(data, (*plain)(h))
}

type corpusExpected struct {
	Attention          core.SessionAttention `json:"attention"`
	Working            bool                  `json:"working"`
	Idle               bool                  `json:"idle"`
	WorkingChildren    int                   `json:"working_children"`
	WorkingDescendants int                   `json:"working_descendants"`
	UnfinishedChildren int                   `json:"unfinished_children"`
	SubtreeIdle        bool                  `json:"subtree_idle"`
	WorkingSubagents   int                   `json:"working_subagents"`
	ActivityKind       string                `json:"activity_kind"`
	// DescendantsDisconnected is omitted from the fixture when false.
	DescendantsDisconnected bool `json:"descendants_disconnected"`
}

func (e *corpusExpected) UnmarshalJSON(data []byte) error {
	type plain corpusExpected
	return corpusStrict(data, (*plain)(e))
}

// corpusBuild is `build`: the projection and durable state a case describes.
func corpusBuild(t *testing.T, c *corpusCase) (wiretypes.RuntimeProjection, store.CommittedState) {
	t.Helper()
	var runtime wiretypes.RuntimeProjection
	config := runtimeTestConfig()
	var turns core.SnapshotMap[string, store.CommittedTurn]
	var subagentReports core.SnapshotMap[string, core.SubagentReport]
	for i := range c.Sessions {
		session := &c.Sessions[i]
		id := session.ID
		record := runtimeTestSession(id, "workspace", session.State)
		record.HarnessKind = session.HarnessKind
		profileID, err := json.Marshal(session.HarnessKind)
		if err != nil {
			t.Fatal(err)
		}
		var kindName string
		if err := json.Unmarshal(profileID, &kindName); err != nil {
			t.Fatal(err)
		}
		record.LastProfile = kindName
		if _, ok := config.Profiles[record.LastProfile]; !ok {
			config.Profiles[record.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "fixture-profile")
		}
		record.Archived = session.Archived
		record.LastError = session.LastError
		record.ViewedThroughEventOrdinal = session.ViewedThroughEventOrdinal
		if runtime.Records.ContainsKey(id) {
			t.Fatalf("%s: duplicate session %s", c.Name, id)
		}
		runtime.Records.Insert(id, record)
		if session.Lifecycle != nil {
			runtime.Metadata.Lifecycles = append(runtime.Metadata.Lifecycles, wiretypes.RuntimeLifecycleView{
				OperationID: "operation-" + id,
				SessionID:   id,
				Kind:        *session.Lifecycle,
			})
		}

		var operational *core.SharedSnapshot[core.RelayOperationalState]
		if session.Operational != nil {
			defaults := runtimeTestOperational(id)
			// A connected worker has reported its goal and execution state. The
			// dashboard reads a Codex worker that has not as unknown, not idle.
			defaults.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
			encoded, err := json.Marshal(defaults)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &body); err != nil {
				t.Fatal(err)
			}
			for key, value := range session.Operational {
				body[key] = value
			}
			merged, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			var live core.RelayOperationalState
			if err := json.Unmarshal(merged, &live); err != nil {
				t.Fatalf("%s/%s operational: %v", c.Name, id, err)
			}
			publishedBytes, err := json.Marshal(live)
			if err != nil {
				t.Fatal(err)
			}
			var published map[string]json.RawMessage
			if err := json.Unmarshal(publishedBytes, &published); err != nil {
				t.Fatal(err)
			}
			for key, value := range session.Operational {
				if _, present := published[key]; !present && string(value) != "null" {
					t.Fatalf("%s/%s: unused operational field %s", c.Name, id, key)
				}
			}
			snapshot := core.NewSharedSnapshot(live)
			operational = &snapshot
		}
		transcript := &session.Transcript
		materialized := core.MaterializedSessionEmpty(id)
		materialized.Execution = transcript.Execution
		materialized.PendingElicitations = slices.Clone(transcript.PendingElicitations)
		materialized.ActiveTurn = transcript.ActiveTurn
		materialized.LastTurnOutcome = transcript.LastTurnOutcome
		window := core.ProjectionWindow{LatestUnreadEventOrdinal: transcript.Unread}
		runtime.Transcripts.Insert(id, wiretypes.SessionTailOf(&materialized, &window, 0))
		turns.Insert(id, store.CommittedTurn{
			State: store.MaterializedTurnState{
				Execution:       materialized.Execution,
				ActiveTurn:      materialized.ActiveTurn,
				LastTurnOutcome: materialized.LastTurnOutcome,
			},
			QueuedCommandIDs: []string{},
			PendingFormTimes: map[string]int64{},
		})
		snapshot := core.NewSharedSnapshot(wiretypes.RuntimeMaterializedSession{
			Execution:           materialized.Execution,
			PendingElicitations: materialized.PendingElicitations,
		})
		runtime.Sessions.Insert(id, wiretypes.RuntimeSessionView{
			Materialized:     &snapshot,
			MaterializedOnly: operational == nil && session.Error == nil,
			Error:            session.Error,
			Attention:        core.SessionAttentionUnknown,
			PolicyConfigKeys: []string{},
			SessionID:        id,
			Operational:      operational,
			Connected:        session.Connected,
		})
	}
	for _, relation := range c.Subagents {
		if !runtime.Records.ContainsKey(relation.Parent) || !runtime.Records.ContainsKey(relation.Child) {
			t.Fatalf("%s: relation %s -> %s names an unknown session", c.Name, relation.Parent, relation.Child)
		}
		record := runtimeTestSubagent(relation.Child, relation.Parent)
		record.Kind = relation.Kind
		record.HandbackTool = slices.ContainsFunc(c.CommittedSubagentHolds, func(hold corpusHold) bool {
			return hold.Child == relation.Child
		})
		runtime.Subagents.Insert(relation.Child, core.SubagentMetadataFrom(&record))
	}
	for _, hold := range c.CommittedSubagentHolds {
		if !runtime.Subagents.ContainsKey(hold.Child) {
			t.Fatalf("%s: hold of an unknown child %s", c.Name, hold.Child)
		}
		turn := turns.GetShared(hold.Child)
		if turn == nil || turn.State.LastTurnOutcome == nil {
			t.Fatalf("%s: held child %s has no last turn outcome", c.Name, hold.Child)
		}
		outcome := turn.State.LastTurnOutcome
		report := core.SubagentReport{AwaitedOrdinal: outcome.AcceptedOrdinal}
		if hold.HandbackRecorded {
			report.Handback = &core.SubagentHandback{
				CommandID:    outcome.CommandID,
				Message:      "Work complete.",
				RecordedAtMs: outcome.CompletedAtMs,
			}
		}
		subagentReports.Insert(hold.Child, report)
	}
	for _, spec := range c.NativeAgents {
		if !runtime.Records.ContainsKey(spec.Owner) {
			t.Fatalf("%s: native agent of an unknown owner %s", c.Name, spec.Owner)
		}
		agent := core.NativeAgent{
			OwnerSessionID:  spec.Owner,
			SessionID:       spec.SessionID,
			ParentSessionID: spec.ParentSessionID,
			Name:            "Native task",
			Task:            "Inspect files",
			State:           spec.State,
			StableID:        spec.StableID,
		}
		summary := core.NativeAgentSummary{Agent: agent, GenerationOrdinal: 1, PendingInput: spec.PendingInput}
		if spec.PendingInput {
			requestID, message, raisedAt := "question", "Proceed?", int64(1)
			summary.PendingInputRequestID = &requestID
			summary.PendingInputMessage = &message
			summary.PendingInputRaisedAtMs = &raisedAt
		}
		runtime.NativeAgents.Insert(agent.ViewID(), summary)
	}
	for _, review := range c.Reviews {
		questions := []wiretypes.ReviewerQuestion{}
		if review.HasQuestions {
			var request core.ElicitationRequest
			if err := json.Unmarshal([]byte(`{"id": "question", "message": "Proceed?", "fields": []}`), &request); err != nil {
				t.Fatal(err)
			}
			questions = append(questions, wiretypes.ReviewerQuestion{Role: "reviewer", Request: request})
		}
		runtime.Metadata.Reviews = append(runtime.Metadata.Reviews, wiretypes.RuntimeReviewView{
			ReviewID:  "review",
			Roots:     []string{},
			SessionID: review.SessionID,
			Phase:     review.Phase,
			Roles:     []core.RoleStatus{},
			Status:    "Review status",
			Questions: questions,
		})
	}
	runtime.Metadata.Config = core.NewSharedSnapshot(config)
	state := core.NewStateState()
	state.Sessions = runtime.Records
	for id := range runtime.Records.Keys() {
		state.EnvironmentOwners.Insert(id, "parent")
	}
	state.Subagents = runtime.Subagents
	committed := store.CommittedState{
		Sequence:        1,
		State:           state,
		SubagentReports: subagentReports,
		Turns:           turns,
	}
	return runtime, committed
}

// corpusActivityKind is `activity_kind`.
func corpusActivityKind(t *testing.T, activity *core.ActivityState) string {
	t.Helper()
	encoded, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	var kind string
	if err := json.Unmarshal(wire["state"], &kind); err != nil {
		t.Fatalf("activity %s has no state: %v", encoded, err)
	}
	if activity.Kind == core.ActivityStateUnknown && activity.LastKnown != nil {
		return kind + "/" + corpusActivityKind(t, activity.LastKnown)
	}
	return kind
}

func TestTurnStatusCorpus(t *testing.T) {
	data, err := os.ReadFile("testdata/turn-status-corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []corpusCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the corpus has no cases")
	}
	caseCount := len(cases)
	rows, absent, disagreements := 0, 0, 0
	jsonOf := func(value any) string {
		encoded, err := core.SerdeJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for i := range cases {
		c := &cases[i]
		runtime, committed := corpusBuild(t, c)
		if c.Description == "" {
			t.Fatalf("%s: no description", c.Name)
		}
		var expectedIDs []string
		for id := range c.Expected {
			expectedIDs = append(expectedIDs, id)
		}
		slices.Sort(expectedIDs)
		if !slices.Equal(expectedIDs, slices.Collect(runtime.Records.Keys())) {
			t.Fatalf("%s: expected rows %v, records %v", c.Name, expectedIDs, slices.Collect(runtime.Records.Keys()))
		}
		var previous wiretypes.RuntimeProjection
		projectActivity(&runtime, &previous, &committed, nil)
		update(&previous, &runtime, &committed)
		for id := range runtime.Records.Keys() {
			attention := runtime.Metadata.SessionAttention.GetShared(id)
			if attention == nil {
				t.Fatalf("%s/%s: no attention was published", c.Name, id)
			}
			runtime.Sessions.GetMut(id).Attention = *attention
		}
		stampNeedsPerson(&runtime, &previous)
		viewer := turnStatusCorpusViewer(&runtime, &committed)
		rows += len(c.Expected)
		for _, id := range expectedIDs {
			want := c.Expected[id]
			row, ok := viewer.Sessions.Get(id)
			if !ok {
				t.Fatalf("%s: the viewer has no row %s", c.Name, id)
			}
			api := server.ApiSessionFromViewer(row, l10n.Localizer{})
			verdict := verdictOf(t, &runtime, id)
			apiWire := map[string]json.RawMessage{}
			if err := json.Unmarshal([]byte(jsonOf(api)), &apiWire); err != nil {
				t.Fatal(err)
			}
			if api.ActivityState == nil {
				t.Fatalf("%s/%s: the API row has no activity state", c.Name, id)
			}
			attention := runtime.Metadata.SessionAttention.GetShared(id)
			type field struct {
				name     string
				got      *string
				expected string
			}
			some := func(value any) *string {
				encoded := jsonOf(value)
				return &encoded
			}
			wire := func(name string) *string {
				value, ok := apiWire[name]
				if !ok {
					return nil
				}
				encoded := string(value)
				return &encoded
			}
			fields := []field{
				{"attention", some(attention), jsonOf(want.Attention)},
				{"viewer.attention", some(row.Attention), jsonOf(want.Attention)},
				{"api.attention", some(api.Attention), jsonOf(want.Attention)},
				{"working", some(verdict.Working), jsonOf(want.Working)},
				{"idle", some(verdict.OwnIdle), jsonOf(want.Idle)},
				{"working_children", some(verdict.WorkingChildren), jsonOf(want.WorkingChildren)},
				{"unfinished_children", some(verdict.UnfinishedChildren), jsonOf(want.UnfinishedChildren)},
				{"api.is_idle", some(api.IsIdle), jsonOf(want.Idle)},
				{"activity_state", some(corpusActivityKind(t, api.ActivityState)), jsonOf(want.ActivityKind)},
				{"working_descendants", some(verdict.WorkingDescendants), jsonOf(want.WorkingDescendants)},
				{"api.subtree_idle", wire("subtree_idle"), jsonOf(want.SubtreeIdle)},
				{"api.working_subagents", wire("working_subagents"), jsonOf(want.WorkingSubagents)},
				{"descendants_disconnected", some(verdict.DescendantsDisconnected), jsonOf(want.DescendantsDisconnected)},
			}
			for _, f := range fields {
				prefix := fmt.Sprintf("%s/%s %s", c.Name, id, f.name)
				switch {
				case f.got != nil && *f.got == f.expected:
					t.Logf("PASS %s = %s", prefix, *f.got)
				case f.got != nil:
					t.Logf("DIFF %s expected %s, got %s", prefix, f.expected, *f.got)
					disagreements++
				default:
					t.Logf("ABSENT %s expected %s", prefix, f.expected)
					absent++
				}
			}
		}
	}
	t.Logf("%d cases, %d rows, %d absent, %d disagreements", caseCount, rows, absent, disagreements)
	if absent != 0 {
		t.Errorf("turn-status corpus missing fields printed above: %d", absent)
	}
	if disagreements != 0 {
		t.Errorf("turn-status corpus disagreements printed above: %d", disagreements)
	}
}
