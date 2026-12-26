// Port of the inline `#[cfg(all(test, unix))] mod tests` of
// mj-daemon/src/daemon/continuation/quota.rs (dmn-t): the `quota_child_move`
// family. It also holds `view` and `quota_assessed` of
// continuation/tests.rs, the two helpers these tests use, under the names
// `continuationTestView` and `continuationQuotaAssessed`.

package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// quotaTestsModule is `module_path!()` of the test module of quota.rs.
const quotaTestsModule = "mj_daemon::daemon::continuation::quota::tests"

// continuationTestView is `view` of continuation/tests.rs: a connected
// session whose transcript holds one request and its reply, and, when
// completed, whose last turn ended normally. Its worker predates the
// assessment protocol.
func continuationTestView(id string, completed bool) client.ManagedSessionView {
	materialized := core.MaterializedSessionEmpty(id)
	one := uint64(1)
	two := uint64(2)
	materialized.Transcript = []*core.TranscriptItem{
		{
			StableID:                  "user:request",
			Position:                  1,
			LatestContentEventOrdinal: &one,
			CreatedAtMs:               1,
			LastChangedAtMs:           1,
			Body: core.TranscriptBodyUser{
				Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"Implement the fix and run the tests."}`)},
			},
		},
		{
			StableID:                  "agent:reply",
			Position:                  2,
			LatestContentEventOrdinal: &two,
			CreatedAtMs:               2,
			LastChangedAtMs:           2,
			Body: core.TranscriptBodyAgent{
				Chunks: []json.RawMessage{
					json.RawMessage(`{"content":{"type":"text","text":"Implemented. Shall I run the tests?"}}`),
				},
				Streaming: false,
			},
		},
	}
	if completed {
		accepted := uint64(1)
		start := uint64(1)
		materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
			WorkFacts:         nil,
			AnsweredThrough:   nil,
			Diagnostic:        nil,
			Usage:             nil,
			CommandID:         "request",
			AcceptedOrdinal:   &accepted,
			TurnStartPosition: &start,
			CompletedOrdinal:  3,
			CompletedAtMs:     3,
			Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
		}
	}
	operational := runtimeTestOperational(id)
	// A worker before the assessment protocol: its recoveries are resumed,
	// but the daemon never classifies its turns.
	protocol := uint32(24)
	operational.RelayProtocolVersion = &protocol
	request := "request"
	operational.Continuation = core.ContinuationState{UserCommandID: &request}
	if completed {
		operational.Continuation.CompletedCommandID = &request
	}
	return client.ManagedSessionView{
		Connected:            true,
		ConnectionGeneration: 1,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
	}
}

// continuationQuotaAssessed is `quota_assessed` of continuation/tests.rs: it
// marks the view's last turn as one the worker's own assessment found blocked
// by a provider quota, as a worker on the assessment protocol reports it.
// The daemon acts on that assessment and never classifies a turn itself.
func continuationQuotaAssessed(v *client.ManagedSessionView) {
	state := v.Snapshot.Operational.Mut()
	protocol := core.Protocol
	state.RelayProtocolVersion = &protocol
	state.AssessmentContext = &core.ContextHistory{}
	assessment := core.TurnAssessmentPending(
		*state.Continuation.CompletedCommandID,
		99,
		99,
		core.CompletionEvidenceBounded("harness_turn_settled", nil),
	)
	assessment.Verdict = &core.Verdict{
		Failure: core.Judgment[core.AssessmentFailure]{
			Choice:        core.AssessmentFailureQuota,
			Confidence:    0.99,
			Probabilities: map[string]float64{},
		},
		Input: core.Judgment[core.AssessmentInput]{
			Choice:        core.AssessmentInputUnclear,
			Confidence:    0.5,
			Probabilities: map[string]float64{},
		},
		Work: core.Judgment[core.AssessmentWork]{
			Choice:        core.AssessmentWorkUnclear,
			Confidence:    0.5,
			Probabilities: map[string]float64{},
		},
		Background: nil,
		Reply:      nil,
	}
	action := core.AssessmentActionRecoverQuota
	assessment.Action = &action
	assessment.Status = core.StatusDeferred
	state.Assessment = &assessment
}

// Hard-won: default models were omitted from accepted overrides, silently preventing quota Move.
// The transcript keeps the agent's reply as written, colour codes and all,
// but the reset time is read from the sentence a person sees. A colour reset
// after "40s", an escape sequence split across chunks, or a window title
// saying "reset" must not change or hide the stated reset.
func TestQuotaResetIsReadFromTheReplyAsAPersonSeesIt(t *testing.T) {
	chunk := func(text string) json.RawMessage {
		encoded, err := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	start := uint64(1)
	materialized := core.MaterializedSessionEmpty("quota-session")
	materialized.Transcript = []*core.TranscriptItem{{StableID: "agent:2", Position: 2, Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{
		chunk("Usage limit reached \x1b]0;reset tomorrow\x07. \x1b[3"), chunk("1mResets in 40s\x1b[0m"),
	}}}}
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "prompt", TurnStartPosition: &start, CompletedOrdinal: 3, CompletedAtMs: 1_000}
	relay := core.NewRelaySnapshot("quota-session")
	snapshot := &core.ManagedSessionSnapshot{Materialized: materialized, Operational: core.NewSharedSnapshot(relay.OperationalState())}
	texts := messages(snapshot)
	if len(texts) != 1 {
		t.Fatalf("read %q, want the one reply", texts)
	}
	text := texts[0]
	const observedMs = 1_800_000_000_000
	if reset := accounts.MessageReset(text, observedMs); reset == nil || !reset.Relative || reset.At != observedMs/1000+40 {
		t.Fatalf("reset from %q = %+v, want 40 seconds after the refusal", text, reset)
	}
}

func TestQuotaForAnOwnedChildSelectsTheInPlaceMove(t *testing.T) {
	skipLocalBareOnWindows(t)
	quotaChildMove(t, true, true, false)
}

func TestQuotaForABorrowedChildSelectsTheInPlaceMove(t *testing.T) {
	skipLocalBareOnWindows(t)
	quotaChildMove(t, false, true, false)
}

func TestQuotaMoveReportsAnUnknownModel(t *testing.T) {
	skipLocalBareOnWindows(t)
	quotaChildMove(t, true, false, false)
}

func TestWorkerHandbackBlocksChildQuotaMoveBeforeStoreSync(t *testing.T) {
	skipLocalBareOnWindows(t)
	quotaChildMove(t, false, true, true)
}

// quotaChildMove is `quota_child_move`: a quota-stopped child of a live
// parent, in a child process of its own with its own store.
func quotaChildMove(t *testing.T, owned bool, hasModel bool, handedBack bool) {
	t.Helper()
	const marker = "MJ_QUOTA_OWNED_CHILD_TEST"
	if _, isChild := os.LookupEnv(marker); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(quotaTestsModule, t.Name())).
			Env(marker, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	root := core.CurrentDataLayout().Root()
	for _, id := range []string{"source", "destination"} {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0o777); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, home)
	}
	workspace := core.DefaultWorkspaceID
	parent := runtimeTestSession("parent-session", workspace, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "parent-session")}
	owner := runtimeTestSession("owner-session", workspace, core.SessionStateParked)
	owner.HarnessKind = core.HarnessKindClaude
	owner.LastProfile = "source"
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(checkout, 0o777); err != nil {
		t.Fatal(err)
	}
	parent.ProjectDirectory = &checkout
	owner.ProjectDirectory = &checkout
	owner.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "owner-session")}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	relation := runtimeTestSubagent("owner-session", "parent-session")
	if err := store.RegisterSubagentWithStartup(&owner, &relation, nil, nil, nil, owned); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loadedState, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: loadedState})
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("the profile catalog was already installed")
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)

	view := continuationTestView("owner-session", true)
	continuationQuotaAssessed(&view)
	operational := view.Snapshot.Operational.Mut()
	protocol := core.RelayProtocolVersion
	operational.RelayProtocolVersion = &protocol
	native := "native-owner"
	operational.NativeSessionID = &native
	if handedBack {
		operational.RecordedHandbacks = append(operational.RecordedHandbacks, core.SubagentHandback{
			CommandID:    "request",
			Message:      "Finished",
			RecordedAtMs: core.EpochMillis(),
		})
	}
	operational.Config = map[string]string{"mode": "agent"}
	if hasModel {
		var option acpschema.SessionConfigOption
		if err := json.Unmarshal([]byte(`{
			"id": "model", "name": "Model", "type": "select",
			"currentValue": "destination-model",
			"options": [{"value": "destination-model", "name": "Destination"}]
		}`), &option); err != nil {
			t.Fatal(err)
		}
		operational.ConfigOptions = []acpschema.SessionConfigOption{option}
	}
	now := core.EpochMillis()
	turn := view.Snapshot.Materialized.LastTurnOutcome
	turn.CompletedAtMs = now
	code := "usageLimitExceeded"
	resetAt := strconv.FormatInt(now/1000+10*3600, 10)
	turn.Diagnostic = &core.TurnDiagnostic{
		Message:           "usage limit reached",
		Code:              &code,
		HTTPStatus:        nil,
		ResetAt:           &resetAt,
		RetryAfterSeconds: nil,
		LoginFingerprint:  nil,
	}
	planned, err := prepare(t.Context(), state, "owner-session", &view, false)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if handedBack {
		wait, ok := planned.(planWait)
		if !ok || wait.value.RetryAtMs != nil {
			t.Fatalf("plan = %+v, want a Wait with no retry time", planned)
		}
		return
	}
	if !hasModel {
		wait, ok := planned.(planWait)
		const want = "Automatic Move was skipped because the session's current model is unknown."
		if !ok || !strings.Contains(wait.value.Notice, want) {
			t.Fatalf("plan = %+v, want a Wait whose notice says %q", planned, want)
		}
		return
	}
	if wait, ok := planned.(planWait); ok {
		result, prepareErr := state.prepareQuotaMove(t.Context(), "owner-session", "destination", &wait.value)
		t.Fatalf("quota Move unexpectedly refused: %+v, %v", result, prepareErr)
	}
	if move, ok := planned.(planMove); !ok || move.destination != "destination" {
		t.Fatalf("plan = %+v, want a Move to destination", planned)
	}
}
