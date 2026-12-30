// Port of mj-worker/src/relay/verdict.rs (its #[cfg(test)] items and its
// tests and settled_task_tests modules).

package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func (r *DurableRelay) storeQuestionTarget(revision uint64, stableID string) (bool, error) {
	completed, ok := r.questionLocatorCompletion(revision)
	if !ok {
		return false, nil
	}
	return r.finishQuestionLocator(completed, &stableID)
}

func (r *DurableRelay) resolveRetryAssessment(identity *TurnAssessmentIdentity, retryable bool) (bool, error) {
	if identity == nil {
		return false, nil
	}
	current := r.snapshot.Assessment
	if current == nil || current.TurnID != identity.TurnID ||
		current.CompletedOrdinal != identity.CompletedOrdinal || !current.Current() {
		return false, nil
	}
	a := *current
	a.Status = core.StatusAssessed
	action := core.AssessmentActionUncertain
	if retryable {
		a.Status = core.StatusScheduled
		action = core.AssessmentActionRetryProvider
	}
	a.Action = &action
	if err := r.storeAssessment(a); err != nil {
		return false, err
	}
	return retryable, nil
}

func (r *DurableRelay) retryAssessmentIdentity() *TurnAssessmentIdentity {
	a := r.snapshot.Assessment
	if a == nil || !a.Current() {
		return nil
	}
	return &TurnAssessmentIdentity{TurnID: a.TurnID, CompletedOrdinal: a.CompletedOrdinal}
}

// ExpectContinuation is a test helper: apply an expected-continuation decision
// directly.
func (r *DurableRelay) ExpectContinuation(sinceMs int64, _ string, generation uint64) error {
	_, err := r.applyRepliedDecision(generation, core.DecisionExpectContinuation, sinceMs)
	return err
}

// --- helpers for the verdict tests ---

// verdictSamples is glide_turn::test_samples() as decoded JSON objects.
func verdictSamples(t *testing.T) []map[string]any {
	t.Helper()
	encoded, err := json.Marshal(testSamples())
	if err != nil {
		t.Fatal(err)
	}
	var samples []map[string]any
	if err := json.Unmarshal(encoded, &samples); err != nil {
		t.Fatal(err)
	}
	return samples
}

func verdictSample(t *testing.T, expected string) map[string]any {
	t.Helper()
	for _, sample := range verdictSamples(t) {
		if sample["expected"] == expected {
			return sample
		}
	}
	t.Fatalf("no %s sample", expected)
	return nil
}

// verdictWithBackground is a copy of sample whose background distribution is
// replaced by [needed, unneeded, unclear].
func verdictWithBackground(t *testing.T, sample map[string]any, needed, unneeded, unclear float64) map[string]any {
	t.Helper()
	copied := core.DeepClone(sample)
	answers := copied["answers"].(map[string]any)
	answers["background"].(map[string]any)["probabilities"] = map[string]any{
		"needed": needed, "unneeded": unneeded, "unclear": unclear,
	}
	return copied
}

func verdictParse(t *testing.T, sample map[string]any) core.Probabilities {
	t.Helper()
	probabilities, err := core.ProbabilitiesParse(sample)
	if err != nil {
		t.Fatal(err)
	}
	return probabilities
}

func verdictOpen(t *testing.T, root, sessionID string) *DurableRelay {
	t.Helper()
	return journalTestOpen(t, root, sessionID, "test")
}

// verdictStateOf is the relay's published state, addressable for the
// pointer-receiver queries Rust calls on a temporary.
func verdictStateOf(relay *DurableRelay) *core.RelayOperationalState {
	state := relay.OperationalState()
	return &state
}

func verdictPrepare(t *testing.T, relay *DurableRelay) {
	t.Helper()
	if err := relay.preparePendingAssessment(); err != nil {
		t.Fatal(err)
	}
}

func verdictPending(t *testing.T, relay *DurableRelay) PendingRepliedVerdict {
	t.Helper()
	pending, ok := relay.PendingRepliedVerdict()
	if !ok {
		t.Fatal("no completed-turn verdict is pending")
	}
	return pending
}

func verdictNonePending(t *testing.T, relay *DurableRelay) {
	t.Helper()
	if pending, ok := relay.PendingRepliedVerdict(); ok {
		t.Fatalf("unexpected pending verdict %+v", pending)
	}
}

func verdictApplyGlide(t *testing.T, relay *DurableRelay, revision uint64, glide core.Probabilities) string {
	t.Helper()
	reason, err := relay.applyGlideAssessment(revision, glide)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func verdictApplyDecision(t *testing.T, relay *DurableRelay, generation uint64, decision core.Decision, sinceMs int64) string {
	t.Helper()
	reason, err := relay.applyRepliedDecision(generation, decision, sinceMs)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func verdictStore(t *testing.T, relay *DurableRelay, assessment core.TurnAssessment) {
	t.Helper()
	if err := relay.storeAssessment(assessment); err != nil {
		t.Fatal(err)
	}
}

// verdictAssessment is a private copy of the current assessment (Rust's
// `.as_deref().cloned()`).
func verdictAssessment(t *testing.T, relay *DurableRelay) core.TurnAssessment {
	t.Helper()
	if relay.snapshot.Assessment == nil {
		t.Fatal("no assessment")
	}
	return core.DeepClone(*relay.snapshot.Assessment)
}

func verdictAction(action core.AssessmentAction) *core.AssessmentAction {
	return &action
}

func verdictSameAction(a, b *core.AssessmentAction) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func verdictUpdateFromJSON(t *testing.T, encoded string) acpschema.SessionUpdate {
	t.Helper()
	var update acpschema.SessionUpdate
	if err := json.Unmarshal([]byte(encoded), &update); err != nil {
		t.Fatal(err)
	}
	return update
}

func verdictTerminal(t *testing.T, relay *DurableRelay, terminal core.ActiveAgentTerminal) {
	t.Helper()
	if err := relay.AgentTerminalStarted(terminal); err != nil {
		t.Fatal(err)
	}
}

func verdictSetAirTasks(t *testing.T, relay *DurableRelay, tasks []AirTaskFixture) {
	t.Helper()
	if err := relay.setAirTasks(tasks); err != nil {
		t.Fatal(err)
	}
}

func verdictAirTaskChanged(t *testing.T, relay *DurableRelay, update core.AirTaskUpdate) {
	t.Helper()
	if err := relay.AirTaskChanged("root", update); err != nil {
		t.Fatal(err)
	}
}

func verdictSettle(t *testing.T, relay *DurableRelay, origin string) {
	t.Helper()
	if err := relay.settleHarnessTurn(&origin, "end_turn"); err != nil {
		t.Fatal(err)
	}
}

// --- tests ---

func TestGlideCompletedTurnTransportAndReplayPreserveActionWithoutContinue(t *testing.T) {
	for _, sample := range verdictSamples(t) {
		temp := t.TempDir()
		relay := verdictOpen(t, temp, "glide-replay")
		relay.setAcpReady(true)
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		submitRelay(relay, "user-turn", prompt("Complete the task"))
		journalTestClaim(t, relay)
		finishPrompt(relay, "user-turn")
		verdictPrepare(t, relay)
		pending := verdictPending(t, relay)
		revision, evidence := pending.Generation, pending.Evidence
		facts, native := relay.glideRuntime()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		endpoint := fmt.Sprintf("http://%s/v7/turn-verdict", listener.Addr())
		response, err := json.Marshal(map[string]any{"answers": sample["answers"]})
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() {
			served <- func() error {
				defer listener.Close()
				socket, err := listener.Accept()
				if err != nil {
					return err
				}
				defer socket.Close()
				reader := bufio.NewReader(socket)
				line, err := reader.ReadString('\n')
				if err != nil {
					return err
				}
				if !strings.HasPrefix(line, "POST /v1/glide-turn-verdict ") {
					return fmt.Errorf("request line %q", line)
				}
				length := 0
				for {
					line, err = reader.ReadString('\n')
					if err != nil {
						return err
					}
					if line == "\r\n" {
						break
					}
					if value, found := strings.CutPrefix(strings.ToLower(line), "content-length:"); found {
						if length, err = strconv.Atoi(strings.TrimSpace(value)); err != nil {
							return err
						}
					}
				}
				body := make([]byte, length)
				if _, err := io.ReadFull(reader, body); err != nil {
					return err
				}
				var request map[string]any
				if err := json.Unmarshal(body, &request); err != nil {
					return err
				}
				if request["latest_user_message"] != "Complete the task" {
					return fmt.Errorf("latest user message %v", request["latest_user_message"])
				}
				if _, found := request["questions"]; found {
					return errors.New("the request carries questions")
				}
				_, err = fmt.Fprintf(socket, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(response), response)
				return err
			}()
		}()
		client, err := newVerdictClient(VerdictSourceHosted{Endpoint: endpoint})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := client.askGlideTurn(context.Background(), &evidence, core.DeepClone(*evidence.Authorization), &facts, native)
		if err != nil {
			t.Fatal(err)
		}
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		verdictApplyGlide(t, relay, revision, answer)
		assessment := verdictAssessment(t, relay)
		if assessment.Action != nil && *assessment.Action == core.AssessmentActionContinue {
			t.Fatal("the legacy Continue action was produced")
		}
		if assessment.Glide == nil {
			t.Fatal("the GLiDE distributions were not stored")
		}
		if assessment.Attention != nil || len(relay.snapshot.NotificationStack.Entries) > 0 && assessment.Action != nil && *assessment.Action != core.AssessmentActionAwaitInput {
			t.Fatal("a control judgment published an assistant message")
		}
		legacy := snapshotTestDecode[jsonvalue.Object](t, journalTestJSON(t, assessment.Glide))
		legacy.Delete("attention")
		if parsed := snapshotTestDecode[core.Probabilities](t, journalTestJSON(t, legacy)); parsed.Attention != nil {
			t.Fatal("a legacy distribution grew an attention answer")
		}
		relay.Shutdown()
		replay := verdictOpen(t, temp, "glide-replay")
		replayed := replay.snapshot.Assessment
		if !verdictSameAction(replayed.Action, assessment.Action) {
			t.Fatalf("replayed action %v, want %v", replayed.Action, assessment.Action)
		}
		if !reflect.DeepEqual(replayed.Attention, assessment.Attention) {
			t.Fatalf("replayed attention %v, want %v", replayed.Attention, assessment.Attention)
		}
		if journalTestJSON(t, replayed.Glide) != journalTestJSON(t, assessment.Glide) {
			t.Fatal("replay changed the GLiDE distributions")
		}
		old := snapshotTestDecode[jsonvalue.Object](t, journalTestJSON(t, assessment))
		old.Delete("glide")
		decoded := snapshotTestDecode[core.TurnAssessment](t, journalTestJSON(t, old))
		if !verdictSameAction(decoded.Action, assessment.Action) || decoded.Glide != nil {
			t.Fatalf("an assessment without GLiDE decoded as %+v", decoded)
		}
	}
}

// Hard-won: 2e95f7097: late background inventory reused probabilities for absent processes.
func TestGlideLateBackgroundInventoryRefreshesOnceAfterRestart(t *testing.T) {
	answer := verdictWithBackground(t, verdictSample(t, "finished"), 0.0, 0.0, 1.0)
	for _, restart := range []bool{false, true} {
		temp := t.TempDir()
		relay := verdictOpen(t, temp, "late-background")
		relay.setAcpReady(true)
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		submitRelay(relay, "user-turn", prompt("Complete the task"))
		journalTestClaim(t, relay)
		finishPrompt(relay, "user-turn")
		verdictPrepare(t, relay)
		verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, verdictParse(t, answer))
		action := relay.snapshot.Assessment.Action
		if restart {
			relay.Shutdown()
			relay = verdictOpen(t, temp, "late-background")
			relay.setAcpReady(true)
			setVerdictHarness(t, relay, core.HarnessKindClaude)
		}
		verdictTerminal(t, relay, core.ActiveAgentTerminal{TerminalID: "late", Command: "server", StartedAtMs: 100})
		if verdictStateOf(relay).IsQuiet() {
			t.Fatal("a live terminal is quiet")
		}
		verdictPrepare(t, relay)
		pending := verdictPending(t, relay)
		if len(pending.Evidence.Background) != 1 {
			t.Fatalf("background evidence = %+v", pending.Evidence.Background)
		}
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
		refreshed := verdictWithBackground(t, answer, 0.0, 1.0, 0.0)
		verdictApplyGlide(t, relay, pending.Generation, verdictParse(t, refreshed))
		if needed := relay.ActivityFacts().BackgroundNeeded; needed == nil || *needed {
			t.Fatalf("background needed = %v", needed)
		}
		if !verdictStateOf(relay).IsQuiet() {
			t.Fatal("an unneeded leftover process keeps the session busy")
		}
		if !verdictSameAction(relay.snapshot.Assessment.Action, action) {
			t.Fatal("the background refresh changed the turn's action")
		}
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
	}
}

// Hard-won: 8ad2f6a1d: Wait survived changed and empty background inventories forever.
func TestGlideWaitInventoryChangesReclassifyOnce(t *testing.T) {
	finished := verdictSample(t, "finished")
	waiting := verdictSample(t, "wait")
	for _, remaining := range []bool{false, true} {
		temp := t.TempDir()
		relay := verdictOpen(t, temp, "wait-background")
		relay.setAcpReady(true)
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		submitRelay(relay, "user-turn", prompt("Finish the task"))
		journalTestClaim(t, relay)
		verdictTerminal(t, relay, core.ActiveAgentTerminal{TerminalID: "first", Command: "checks", StartedAtMs: 100})
		finishPrompt(relay, "user-turn")
		verdictPrepare(t, relay)
		verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, verdictParse(t, waiting))
		if action := relay.snapshot.Assessment.Action; action == nil || *action != core.AssessmentActionWait {
			t.Fatalf("action = %v", action)
		}
		if relay.ActivityFacts().ExpectedContinuation == nil {
			t.Fatal("Wait did not expect a continuation")
		}
		if remaining {
			verdictTerminal(t, relay, core.ActiveAgentTerminal{TerminalID: "second", Command: "more checks", StartedAtMs: 200})
		}
		if err := relay.AgentTerminalClosed("first"); err != nil {
			t.Fatal(err)
		}
		verdictPrepare(t, relay)
		pending := verdictPending(t, relay)
		expected := 0
		if remaining {
			expected = 1
		}
		if len(pending.Evidence.Background) != expected {
			t.Fatalf("background evidence = %+v", pending.Evidence.Background)
		}
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
		verdictApplyGlide(t, relay, pending.Generation, verdictParse(t, finished))
		if action := relay.snapshot.Assessment.Action; action == nil || *action != core.AssessmentActionFinished {
			t.Fatalf("action = %v", action)
		}
		if relay.ActivityFacts().ExpectedContinuation != nil {
			t.Fatal("Finished still expects a continuation")
		}
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
	}
}

// verdictNormalized decodes a JSON value through encoding/json, so values
// built by different encoders compare by content.
func verdictNormalized(t *testing.T, value any) map[string]any {
	t.Helper()
	var normalized map[string]any
	if err := json.Unmarshal([]byte(journalTestJSON(t, value)), &normalized); err != nil {
		t.Fatal(err)
	}
	return normalized
}

// Hard-won: 2e95f7097: a large current exchange could never fit the GLiDE request.
func TestGlideWorkerProjectionCaptureAndLargeHistoryBound(t *testing.T) {
	temp := t.TempDir()
	relay := verdictOpen(t, temp, "glide-projection-test")
	relay.setAcpReady(true)
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "user-turn", prompt("Run the workspace checks and report failures."))
	journalTestClaim(t, relay)
	journalTestSessionUpdate(t, relay, verdictUpdateFromJSON(t,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"The workspace checks passed. All requested checks are complete."}}`))
	finishPrompt(relay, "user-turn")
	facts := relay.ActivityFacts()
	evidence := relay.turnContext.Evidence(core.HarnessKindClaude, core.TurnPhaseReplied, &facts, 200)
	completion := core.CompletionEvidenceBounded("end_turn", nil)
	evidence.Completion = &completion
	history := core.DeepClone(*relay.snapshot.AuthorizationContext())
	projected, err := project(&evidence, core.DeepClone(history), &facts, relay.nativeAgentCount())
	if err != nil {
		t.Fatal(err)
	}
	body := verdictNormalized(t, projected)
	// The capture is kept twice: here, and as the fixture the jev-proxy's
	// own tests replay. MJ_UPDATE_GLIDE_FIXTURE rewrites both from this
	// projection; without it both must already hold it.
	own := filepath.Join("testdata", "relay_verdict", "eot-glide-worker.json")
	proxy := filepath.Join("..", "..", "..", "services", "jev-proxy", "tests", "fixtures", "eot-glide-worker.json")
	if _, update := os.LookupEnv("MJ_UPDATE_GLIDE_FIXTURE"); update {
		pretty, err := workerRuntimeMarshalPretty(projected)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{own, proxy} {
			if err := os.WriteFile(path, append(pretty, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	fixture, err := os.ReadFile(own)
	if err != nil {
		t.Fatal(err)
	}
	proxyFixture, err := os.ReadFile(proxy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fixture, proxyFixture) {
		t.Fatalf("%s differs from %s; set MJ_UPDATE_GLIDE_FIXTURE=1 to rewrite both", proxy, own)
	}
	var captured map[string]any
	if err := json.Unmarshal(fixture, &captured); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, captured) {
		t.Fatalf("projection differs from the capture:\n%s", journalTestJSON(t, body))
	}
	current := core.DeepClone(history)
	for index := range 100 {
		current.Messages = slices.Insert(current.Messages, 1, core.EvidenceMessage{
			ID:   fmt.Sprintf("current:%d", index),
			Role: "assistant",
			Text: strings.Repeat("progress ", 500),
		})
	}
	boundedCurrentValue, err := project(&evidence, current, &facts, relay.nativeAgentCount())
	if err != nil {
		t.Fatal(err)
	}
	if size := len(journalTestJSON(t, boundedCurrentValue)); size <= 200*1024 {
		t.Fatalf("current-exchange projection is only %d bytes", size)
	}
	boundedCurrent := verdictNormalized(t, boundedCurrentValue)
	if !reflect.DeepEqual(boundedCurrent["latest_user_message"], body["latest_user_message"]) {
		t.Fatal("the latest user message changed")
	}
	lastReply := func(value map[string]any) any {
		replies := value["current_assistant_replies"].([]any)
		return replies[len(replies)-1]
	}
	if !reflect.DeepEqual(lastReply(boundedCurrent), lastReply(body)) {
		t.Fatal("the final assistant reply changed")
	}
	large := history
	for index := range 500 {
		large.Messages = slices.Insert(large.Messages, 0, core.EvidenceMessage{
			ID:   fmt.Sprintf("old:%d", index),
			Role: "assistant",
			Text: strings.Repeat("historical context ", 100),
		})
	}
	boundedValue, err := project(&evidence, large, &facts, relay.nativeAgentCount())
	if err != nil {
		t.Fatal(err)
	}
	if size := len(journalTestJSON(t, boundedValue)); size <= 800*1024 {
		t.Fatalf("large-history projection is only %d bytes", size)
	}
	bounded := verdictNormalized(t, boundedValue)
	if !reflect.DeepEqual(bounded["latest_user_message"], body["latest_user_message"]) {
		t.Fatal("the latest user message changed")
	}
	if !reflect.DeepEqual(bounded["runtime_observations"], body["runtime_observations"]) {
		t.Fatal("the runtime observations changed")
	}
	if _, found := bounded["questions"]; found {
		t.Fatal("the projection carries questions")
	}
	if strings.Contains(journalTestJSON(t, bounded["runtime_observations"]), "historical context") {
		t.Fatal("history leaked into the runtime observations")
	}
}

func TestManagedChildCompletionAndSilentTurnNeverRequestClassification(t *testing.T) {
	for _, managed := range []bool{false, true} {
		temp := t.TempDir()
		relay := verdictOpen(t, temp, "child-verdict-test")
		relay.setAcpReady(true)
		if err := relay.setManagedSubagent(managed); err != nil {
			t.Fatal(err)
		}
		setVerdictHarness(t, relay, core.HarnessKindClaude)
		submitRelay(relay, "user-turn", prompt("Do the assigned work."))
		journalTestClaim(t, relay)
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
		// Silence alone never ends an observed open turn.
		if relay.ActivityFacts().PromptStartedAtMs == nil {
			t.Fatal("the open turn has no start")
		}
		finishPrompt(relay, "user-turn")
		verdictPrepare(t, relay)
		if _, pending := relay.PendingRepliedVerdict(); pending != !managed {
			t.Fatalf("managed=%v: pending = %v", managed, pending)
		}
		if pending := relay.OperationalState().RetryAssessmentPending; pending != !managed {
			t.Fatalf("managed=%v: retry assessment pending = %v", managed, pending)
		}
		if relay.ActivityFacts().PromptStartedAtMs != nil {
			t.Fatal("the finished turn still has a start")
		}
		if managed {
			if !verdictStateOf(relay).IsQuiet() {
				t.Fatal("a finished managed child is not quiet")
			}
			if relay.snapshot.Assessment.Current() {
				t.Fatal("a managed child's assessment is current")
			}
		}
		submitRelay(relay, "required-turn", prompt("Choose the next step"))
		journalTestClaim(t, relay)
		// An explicit ACP message ID becomes the transcript's agent: identity.
		messageID := acpschema.MessageId("msg_question")
		journalTestSessionUpdate(t, relay, acpschema.SessionUpdate{
			Kind: acpschema.SessionUpdateKindAgentMessageChunk,
			AgentMessageChunk: &acpschema.ContentChunk{
				Content:   journalTestTextBlock("Keep the old format?"),
				MessageID: &messageID,
			},
		})
		journalTestComplete(t, relay, "required-turn", core.RelayCommandOutcomePrompt{StopReason: core.AwaitingInputStopReason})
		if open := relay.snapshot.OpenRequest(); (open != nil) != !managed {
			t.Fatalf("managed=%v: open request = %+v", managed, open)
		}
		if !managed {
			if question := relay.snapshot.OpenRequest().QuestionMessage; question == nil || *question != "agent:msg_question" {
				t.Fatalf("question message = %v", question)
			}
		}
		relay.Shutdown()
		relay = verdictOpen(t, temp, "child-verdict-test")
		if relay.snapshot.ManagedSubagent != managed {
			t.Fatal("the managed flag did not survive reopening")
		}
		if open := relay.snapshot.OpenRequest(); (open != nil) != !managed {
			t.Fatalf("managed=%v: open request after reopening = %+v", managed, open)
		}
	}
	// An old worker's durable pending assessment is superseded on launch.
	temp := t.TempDir()
	relay := verdictOpen(t, temp, "legacy-child")
	submitRelay(relay, "old-turn", prompt("Work"))
	journalTestClaim(t, relay)
	finishPrompt(relay, "old-turn")
	relay.Shutdown()
	relay = verdictOpen(t, temp, "legacy-child")
	if err := relay.setManagedSubagent(true); err != nil {
		t.Fatal(err)
	}
	if relay.OperationalState().RetryAssessmentPending {
		t.Fatal("the legacy assessment is still pending")
	}
	if relay.snapshot.Assessment.Current() {
		t.Fatal("the legacy assessment is current")
	}
}

// Hard-won: 97731d30a: an assessment classified with a peer message as user authorization kept its action.
func TestAnAssessmentRestingOnANowGeneratedPromptIsClassifiedAgain(t *testing.T) {
	temp := t.TempDir()
	relay := verdictOpen(t, temp, "reclassify-test")
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "user-turn", prompt("Fix the build."))
	journalTestClaim(t, relay)
	finishPrompt(relay, "user-turn")
	verdictPrepare(t, relay)
	assessed := func(peer bool) core.TurnAssessment {
		assessment := verdictAssessment(t, relay)
		facts := relay.ActivityFacts()
		evidence := relay.turnContext.Evidence(core.HarnessKindClaude, core.TurnPhaseReplied, &facts, 0)
		messages := []core.EvidenceMessage{{ID: "user:user-turn", Role: "user", Text: "Fix the build."}}
		if peer {
			messages = append(messages, core.EvidenceMessage{ID: "user:session-message-turn-peer-1", Role: "user", Text: "Please also push it."})
		}
		messages = append(messages, core.EvidenceMessage{ID: "agent:reply", Role: "assistant", Text: "Fixed; pushing next."})
		history := core.DefaultContextHistory()
		history.Messages = messages
		evidence.Authorization = &history
		assessment.Evidence = &evidence
		assessment.Action = verdictAction(core.AssessmentActionContinue)
		assessment.Status = core.StatusAssessed
		return assessment
	}
	verdictStore(t, relay, assessed(false))
	verdictPrepare(t, relay)
	if status := relay.snapshot.Assessment.Status; status != core.StatusAssessed {
		t.Fatalf("status = %v", status)
	}

	stale := assessed(true)
	reply := "agent:reply"
	stale.QuestionMessage = &reply
	verdictStore(t, relay, stale)
	verdictPrepare(t, relay)
	a := relay.snapshot.Assessment
	if a.Status != core.StatusPending || a.Action != nil || a.Reason != "authorization_evidence_changed" || a.QuestionMessage != nil {
		t.Fatalf("assessment = %+v", a)
	}
}

func TestQuestionTargetIsStoredOnlyForCurrentInputGateAssessment(t *testing.T) {
	temp := t.TempDir()
	relay := verdictOpen(t, temp, "locator-test")
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	submitRelay(relay, "question-turn", prompt("Choose."))
	journalTestClaim(t, relay)
	finishPrompt(relay, "question-turn")
	verdictPrepare(t, relay)
	revision := verdictPending(t, relay).Generation
	assessment := verdictAssessment(t, relay)
	facts := relay.ActivityFacts()
	evidence := relay.turnContext.Evidence(core.HarnessKindClaude, core.TurnPhaseReplied, &facts, 0)
	history := core.DefaultContextHistory()
	history.Messages = []core.EvidenceMessage{
		{ID: "user:1", Role: "user", Text: "task"},
		{ID: "agent:one", Role: "assistant", Text: "Choose?"},
		{ID: "agent:two", Role: "assistant", Text: "Waiting."},
	}
	evidence.Authorization = &history
	assessment.Evidence = &evidence
	assessment.Verdict = &core.Verdict{
		Failure: core.Judgment[core.AssessmentFailure]{Choice: core.AssessmentFailureNone, Confidence: 1.0, Probabilities: map[string]float64{}},
		Input:   core.Judgment[core.AssessmentInput]{Choice: core.AssessmentInputRequired, Confidence: 1.0, Probabilities: map[string]float64{"required": 1.0}},
		Work:    core.Judgment[core.AssessmentWork]{Choice: core.AssessmentWorkWaiting, Confidence: 1.0, Probabilities: map[string]float64{}},
	}
	assessment.Action = verdictAction(core.AssessmentActionAwaitInput)
	assessment.Status = core.StatusAssessed
	verdictStore(t, relay, assessment)
	request := relay.questionLocatorRequest(revision)
	if request == nil || !slices.Equal(request.MessageIDs, []string{"agent:one", "agent:two"}) {
		t.Fatalf("request = %+v", request)
	}
	storeTarget := func(revision uint64, stableID string) bool {
		t.Helper()
		stored, err := relay.storeQuestionTarget(revision, stableID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	if storeTarget(revision+1, "agent:one") {
		t.Fatal("a target was stored for another revision")
	}
	if !storeTarget(revision, "agent:one") {
		t.Fatal("the target was not stored")
	}
	if question := relay.snapshot.Assessment.QuestionMessage; question == nil || *question != "agent:one" {
		t.Fatalf("question message = %v", question)
	}
	if storeTarget(revision, "agent:two") {
		t.Fatal("a second target was stored")
	}

	oneReply := verdictAssessment(t, relay)
	oneReply.QuestionMessage = nil
	messages := oneReply.Evidence.Authorization.Messages
	oneReply.Evidence.Authorization.Messages = messages[:len(messages)-1]
	verdictStore(t, relay, oneReply)
	if request := relay.questionLocatorRequest(revision); request == nil || !slices.Equal(request.MessageIDs, []string{"agent:one"}) {
		t.Fatalf("request = %+v", request)
	}

	for _, action := range []core.AssessmentAction{core.AssessmentActionFinished, core.AssessmentActionWait} {
		nonInput := verdictAssessment(t, relay)
		nonInput.Action = verdictAction(action)
		verdictStore(t, relay, nonInput)
		if request := relay.questionLocatorRequest(revision); request != nil {
			t.Fatalf("%v: request = %+v", action, request)
		}
	}
	otherFailure := verdictAssessment(t, relay)
	otherFailure.Action = verdictAction(core.AssessmentActionAwaitInput)
	otherFailure.Verdict.Input.Choice = core.AssessmentInputNone
	otherFailure.Verdict.Failure.Choice = core.AssessmentFailureOther
	verdictStore(t, relay, otherFailure)
	if request := relay.questionLocatorRequest(revision); request != nil {
		t.Fatalf("request = %+v", request)
	}
}

func verdictCompleted(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := verdictOpen(t, root, "jev-test")
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	relay.backgroundWork = BackgroundWorkPolicyAirTasks
	relay.turnContext.Reset(nil, "How many tickets fell out of s21?")
	journalTestSessionUpdate(t, relay, verdictUpdateFromJSON(t,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"One ticket so far: #3486."}}`))
	verdictSetAirTasks(t, relay, verdictTasks())
	for _, task := range relay.airTasks {
		if task.state.Kind == AirTaskStateKindBackground {
			task.state.Background.StartedAtMs = 100
		}
	}
	relay.ActivityFacts()
	return relay
}

func verdictTasks() []AirTaskFixture {
	var tasks []AirTaskFixture
	for id := range 4 {
		tasks = append(tasks, AirTaskFixture{TaskID: strconv.Itoa(id), Description: fmt.Sprintf("Old provisioning wait %d", id)})
	}
	return tasks
}

func TestFinishedReplyOverridesOldTasksWithoutLosingInventoryOrSafety(t *testing.T) {
	temp := t.TempDir()
	relay := verdictCompleted(t, temp)
	canStop := true
	verdictAirTaskChanged(t, relay, core.AirTaskUpdateChanged{TaskID: "0", CanStop: &canStop})
	before := relay.OperationalState().BackgroundCommands
	if !slices.ContainsFunc(before, func(task core.BackgroundCommand) bool { return task.ID == "air:4:root:0" && task.CanStop }) {
		t.Fatalf("background commands = %+v", before)
	}
	generation := relay.turnContext.Generation()
	facts := relay.ActivityFacts()
	evidence := relay.turnContext.Evidence(core.HarnessKindClaude, core.TurnPhaseReplied, &facts, 200)
	if evidence.BackgroundCommands != 4 || evidence.AssistantTextTail != "One ticket so far: #3486." {
		t.Fatalf("evidence = %+v", evidence)
	}
	if reason := verdictApplyDecision(t, relay, generation, core.DecisionInferIdle, 200); reason != "applied" {
		t.Fatalf("reason %q", reason)
	}
	state := relay.OperationalState()
	since := int64(200)
	if activity := state.ActivityState(); !reflect.DeepEqual(activity, core.ActivityState{Kind: core.ActivityStateIdle, SinceMs: &since}) {
		t.Fatalf("activity = %+v", activity)
	}
	if !reflect.DeepEqual(state.BackgroundCommands, before) {
		t.Fatalf("background commands changed: %+v", state.BackgroundCommands)
	}
	target, err := relay.BackgroundTaskStopTarget("air:4:root:0")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(target, core.BackgroundTaskStopTarget(core.BackgroundTaskStopTargetAirAsyncTask{SessionID: "root", TaskID: "0"})) {
		t.Fatalf("stop target = %#v", target)
	}
	if journalTestJSON(t, state.Facts()) != journalTestJSON(t, relay.ActivityFacts()) {
		t.Fatal("the published facts differ from the worker's")
	}
	stateFacts := state.Facts()
	if core.SafeToReplace(&stateFacts, core.HarnessKindClaude) {
		t.Fatal("an inferred-idle session with background tasks is replaceable")
	}
	if state.IsQuiet() {
		t.Fatal("an inferred-idle session with background tasks is quiet")
	}
	verdictNonePending(t, relay)
	relay.Shutdown()
	reopened := verdictOpen(t, temp, "jev-test")
	if reopened.ActivityFacts().InferredIdleSinceMs != nil {
		t.Fatal("a process-local inference survived reopening")
	}
}

func TestIdenticalInventoryPreservesVerdictButSameCountReplacementInvalidatesIt(t *testing.T) {
	temp := t.TempDir()
	relay := verdictCompleted(t, temp)
	generation := relay.turnContext.Generation()
	verdictApplyDecision(t, relay, generation, core.DecisionInferIdle, 200)
	unchanged := verdictTasks()
	slices.Reverse(unchanged)
	verdictSetAirTasks(t, relay, unchanged)
	if relay.turnContext.Generation() != generation {
		t.Fatal("an identical inventory moved the generation")
	}
	activity := verdictStateOf(relay).ActivityState()
	if !activity.IsIdle() {
		t.Fatalf("activity = %+v", activity)
	}
	verdictNonePending(t, relay)
	// A repeated informational update is not resumed foreground work.
	journalTestSessionUpdate(t, relay, verdictUpdateFromJSON(t, `{"sessionUpdate":"usage_update","used":10,"size":100}`))
	activity = verdictStateOf(relay).ActivityState()
	if !activity.IsIdle() {
		t.Fatalf("activity after usage = %+v", activity)
	}
	replaced := verdictTasks()
	replaced[0].TaskID = "replacement"
	verdictSetAirTasks(t, relay, replaced)
	if kind := verdictStateOf(relay).ActivityState().Kind; kind != core.ActivityStateBackground {
		t.Fatalf("activity kind = %v", kind)
	}
	newGeneration := relay.turnContext.Generation()
	if newGeneration == generation {
		t.Fatal("a replaced inventory kept the generation")
	}
	if reason := verdictApplyDecision(t, relay, generation, core.DecisionInferIdle, 300); reason != "stale_generation" {
		t.Fatalf("reason %q", reason)
	}
	verdictApplyDecision(t, relay, newGeneration, core.DecisionExpectContinuation, 400)
	if kind := verdictStateOf(relay).ActivityState().Kind; kind != core.ActivityStateBackground {
		t.Fatalf("activity kind = %v", kind)
	}
}

func TestHarnessRestartInvalidatesTheCompletedTurnInferenceAndRequest(t *testing.T) {
	temp := t.TempDir()
	relay := verdictCompleted(t, temp)
	generation := relay.turnContext.Generation()
	verdictApplyDecision(t, relay, generation, core.DecisionInferIdle, 200)
	journalTestRecord(t, relay, core.RelayObservationSessionRestarted{})
	if relay.ActivityFacts().InferredIdleSinceMs != nil {
		t.Fatal("the inference survived a harness restart")
	}
	if relay.repliedVerdictIsCurrent(generation) {
		t.Fatal("the old verdict is still current")
	}
	verdictNonePending(t, relay)
	if reason := verdictApplyDecision(t, relay, generation, core.DecisionInferIdle, 300); reason != "stale_generation" {
		t.Fatalf("reason %q", reason)
	}
}

// --- settled_task_tests ---

func settledClaudeRelay(t *testing.T, root string) *DurableRelay {
	t.Helper()
	relay := verdictOpen(t, root, "settle-test")
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	relay.backgroundWork = BackgroundWorkPolicyAirTasks
	return relay
}

func settledRemoveState(t *testing.T, root string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, core.RelayStateFile)); err != nil {
		t.Fatal(err)
	}
}

func TestPersonInputFrontierFencesLateAssessmentsAndLocatorsAcrossReplay(t *testing.T) {
	for _, formAnswer := range []bool{true, false} {
		for _, replayBeforeLate := range []bool{false, true} {
			dir := t.TempDir()
			relay := settledClaudeRelay(t, dir)
			relay.setAcpReady(true)
			submitRelay(relay, "original-person", prompt("Choose the format"))
			journalTestClaim(t, relay)
			finishPrompt(relay, "original-person")
			assessment := verdictAssessment(t, relay)
			assessment.Status = core.StatusAssessed
			assessment.Action = verdictAction(core.AssessmentActionAwaitInput)
			revision := assessment.Revision
			if formAnswer {
				verdictStore(t, relay, core.DeepClone(assessment))
				reply := "Old format"
				journalTestRecord(t, relay, core.RelayObservationElicitationResolved{ElicitationID: "human-form", Action: "accept", Reply: &reply})
			} else {
				submitRelay(relay, "new-person-input", prompt("Use the old format"))
			}
			frontier := relay.snapshot.PersonInputThrough
			if frontier <= assessment.CompletedOrdinal {
				t.Fatalf("frontier %d is not past the completion %d", frontier, assessment.CompletedOrdinal)
			}
			if relay.snapshot.OpenRequest() != nil {
				t.Fatal("the answered request is still open")
			}
			if replayBeforeLate {
				settledRemoveState(t, dir)
				relay.Shutdown()
				relay = settledClaudeRelay(t, dir)
				if relay.snapshot.PersonInputThrough != frontier {
					t.Fatalf("replayed frontier %d, want %d", relay.snapshot.PersonInputThrough, frontier)
				}
			}
			if formAnswer {
				verdictStore(t, relay, assessment)
				stored, err := relay.storeQuestionTarget(revision, "agent:original")
				if err != nil {
					t.Fatal(err)
				}
				if stored {
					t.Fatal("a late locator stored a target")
				}
				if len(relay.snapshot.NotificationStack.Entries) != 0 {
					t.Fatalf("notification entries = %+v", relay.snapshot.NotificationStack.Entries)
				}
			} else if reason := verdictApplyGlide(t, relay, revision, glideAnswer("await_input", nil)); reason != "stale_turn" {
				t.Fatalf("reason %q", reason)
			}
			if relay.snapshot.OpenRequest() != nil || relay.OperationalState().OpenRequest != nil {
				t.Fatal("a late assessment reopened the answered request")
			}
			settledRemoveState(t, dir)
			relay.Shutdown()
			relay = settledClaudeRelay(t, dir)
			if relay.snapshot.PersonInputThrough != frontier {
				t.Fatalf("replayed frontier %d, want %d", relay.snapshot.PersonInputThrough, frontier)
			}
			if relay.OperationalState().OpenRequest != nil {
				t.Fatal("replay reopened the answered request")
			}
		}
	}
}

func TestOpenRequestSurvivesAgentOnlyCompletionReplayAndOriginalDismissal(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	submitRelay(relay, "person-command", prompt("Choose a target"))
	journalTestClaim(t, relay)
	finishPrompt(relay, "person-command")
	assessment := verdictAssessment(t, relay)
	assessment.Status = core.StatusAssessed
	assessment.Action = verdictAction(core.AssessmentActionAwaitInput)
	verdictStore(t, relay, assessment)
	revision := relay.snapshot.Assessment.Revision
	if stored, err := relay.storeQuestionTarget(revision, "agent:original-question"); err != nil || !stored {
		t.Fatalf("store target: %v %v", stored, err)
	}
	request := core.DeepClone(*relay.snapshot.OpenRequest())
	if request.QuestionMessage == nil || *request.QuestionMessage != "agent:original-question" {
		t.Fatalf("question message = %v", request.QuestionMessage)
	}
	id := core.GeneratedPromptSessionMessageTurn.CommandID("follow-up")
	submitRelay(relay, id, prompt("An agent-only follow-up"))
	journalTestClaim(t, relay)
	finishPrompt(relay, id)
	if journalTestJSON(t, relay.snapshot.OpenRequest()) != journalTestJSON(t, request) {
		t.Fatalf("open request = %+v", relay.snapshot.OpenRequest())
	}
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	if journalTestJSON(t, relay.snapshot.OpenRequest()) != journalTestJSON(t, request) {
		t.Fatalf("open request after reopening = %+v", relay.snapshot.OpenRequest())
	}
	submitRelay(relay, "dismiss-original", core.RelayCommandDismissQuestion{Question: request.Question})
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("the dismissed request is still open")
	}
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("the dismissal did not survive reopening")
	}
	relay.setAcpReady(true)
	submitRelay(relay, "fresh-user-turn", prompt("Ask another question"))
	journalTestClaim(t, relay)
	finishPrompt(relay, "fresh-user-turn")
	assessment = verdictAssessment(t, relay)
	assessment.Status = core.StatusAssessed
	assessment.Action = verdictAction(core.AssessmentActionAwaitInput)
	verdictStore(t, relay, assessment)
	if relay.snapshot.OpenRequest() == nil {
		t.Fatal("a fresh question did not open a request")
	}
	submitRelay(relay, "person-answer", prompt("Keep the old format"))
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("the answer did not close the request")
	}
	relay.Shutdown()
	if settledClaudeRelay(t, dir).snapshot.OpenRequest() != nil {
		t.Fatal("the answer did not survive reopening")
	}
}

func settledReply(t *testing.T, relay *DurableRelay, text string) {
	t.Helper()
	settledReplyWithID(t, relay, nil, text)
}

func settledReplyWithID(t *testing.T, relay *DurableRelay, id *string, text string) {
	t.Helper()
	chunk := &acpschema.ContentChunk{Content: journalTestTextBlock(text)}
	if id != nil {
		messageID := acpschema.MessageId(*id)
		chunk.MessageID = &messageID
	}
	journalTestSessionUpdate(t, relay, acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: chunk})
}

func settledAnswerElicitation(t *testing.T, relay *DurableRelay) {
	t.Helper()
	reply := "Yes"
	journalTestRecord(t, relay, core.RelayObservationElicitationResolved{ElicitationID: "form", Action: "accept", Reply: &reply})
}

func settledVisibleReplies(relay *DurableRelay) []string {
	var texts []string
	for _, message := range relay.snapshot.AuthorizationContext().Messages {
		runes := []rune(message.Text)
		texts = append(texts, string(runes[:min(len(runes), 24)]))
	}
	return texts
}

func settledReopen(t *testing.T, dir string) *DurableRelay {
	t.Helper()
	settledRemoveState(t, dir)
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	return relay
}

func settledID(id string) *string {
	return &id
}

// Hard-won: 4206e12f7: upgrading lost Important replies with no native message ID.
func TestNotificationStackReplaysAfterMailboxWakesAndFencesStaleClear(t *testing.T) {
	for _, replyID := range []*string{settledID("retained-reply"), nil} {
		checkNotificationStackAfterUpgrade(t, replyID)
	}
}

func checkNotificationStackAfterUpgrade(t *testing.T, replyID *string) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	run := func(relay *DurableRelay, id string, replyID *string) core.TurnAssessment {
		submitRelay(relay, id, prompt("Check results"))
		journalTestClaim(t, relay)
		settledReplyWithID(t, relay, replyID, "Turn result")
		finishPrompt(relay, id)
		assessment := verdictAssessment(t, relay)
		assessment.Status = core.StatusAssessed
		return assessment
	}
	important := run(relay, "first-person", replyID)
	attention := core.AssessmentAttentionImportant
	important.Attention = &attention
	important.Action = verdictAction(core.AssessmentActionFinished)
	verdictStore(t, relay, core.DeepClone(important))
	firstRevision := relay.snapshot.NotificationStack.Revision
	verdictStore(t, relay, core.DeepClone(important))
	if relay.snapshot.NotificationStack.Revision != firstRevision {
		t.Fatal("an identical assessment moved the notification revision")
	}

	ordinary := core.DeepClone(important)
	ordinary.Attention = nil
	verdictStore(t, relay, core.DeepClone(ordinary))
	if len(relay.snapshot.NotificationStack.Entries) != 0 {
		t.Fatalf("entries = %+v", relay.snapshot.NotificationStack.Entries)
	}
	withdrawnRevision := relay.snapshot.NotificationStack.Revision
	if withdrawnRevision != relay.snapshot.LatestOrdinal || withdrawnRevision <= firstRevision {
		t.Fatalf("withdrawn revision %d", withdrawnRevision)
	}
	verdictStore(t, relay, ordinary)
	if relay.snapshot.NotificationStack.Revision != withdrawnRevision {
		t.Fatal("an identical withdrawal moved the notification revision")
	}
	verdictStore(t, relay, core.DeepClone(important))

	legacy := snapshotTestDecode[jsonvalue.Object](t, journalTestJSON(t, relay.snapshot))
	legacy.Set("format_version", json.Number("26"))
	legacy.Delete("notification_stack")
	legacy.Delete("notifications_read_through")
	exportLegacyRoot(relay)
	journalTestWriteFile(t, filepath.Join(dir, core.RelayStateFile), []byte(journalTestJSON(t, legacy)))
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	var expected core.EntryMessage = core.EntryMessageNone{}
	if replyID != nil {
		expected = core.EntryMessageFound{Value: "agent:" + *replyID}
	}
	if message := relay.snapshot.NotificationStack.Entries[0].Message; !reflect.DeepEqual(message, expected) {
		t.Fatalf("upgraded entry message = %#v, want %#v", message, expected)
	}
	generated := core.GeneratedPromptSessionMessageTurn
	question := run(relay, generated.CommandID("first-wake"), nil)
	question.Action = verdictAction(core.AssessmentActionAwaitInput)
	verdictStore(t, relay, core.DeepClone(question))
	ordinary = core.DeepClone(question)
	ordinary.Action = verdictAction(core.AssessmentActionFinished)
	verdictStore(t, relay, ordinary)
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("a finished turn left its request open")
	}
	if relay.snapshot.NotificationStack.Revision != relay.snapshot.LatestOrdinal {
		t.Fatal("the stack revision is not the latest ordinal")
	}
	if entries := relay.snapshot.NotificationStack.Entries; len(entries) != 1 || entries[0].CompletedOrdinal != important.CompletedOrdinal {
		t.Fatalf("entries = %+v", entries)
	}
	finish := func(completed uint64) bool {
		t.Helper()
		finished, err := relay.finishQuestionLocator(completed, nil)
		if err != nil {
			t.Fatal(err)
		}
		return finished
	}
	if finish(question.CompletedOrdinal) {
		t.Fatal("a locator finished for a turn without an entry")
	}
	verdictStore(t, relay, core.DeepClone(question))
	if !finish(question.CompletedOrdinal) {
		t.Fatal("the locator did not finish")
	}
	if important.CompletedAtMs <= 0 || question.CompletedAtMs <= 0 {
		t.Fatal("a completion has no time")
	}
	var times []int64
	for _, entry := range relay.snapshot.NotificationStack.Entries {
		times = append(times, entry.CompletedAtMs)
	}
	if !slices.Equal(times, []int64{important.CompletedAtMs, question.CompletedAtMs}) {
		t.Fatalf("entry times = %v", times)
	}
	stack := core.DeepClone(relay.snapshot.NotificationStack)
	if len(stack.Entries) != 2 ||
		stack.Entries[0].Kind != core.NotificationKindImportant || !reflect.DeepEqual(stack.Entries[0].Message, expected) ||
		stack.Entries[1].Kind != core.NotificationKindNeedsInput || !reflect.DeepEqual(stack.Entries[1].Message, core.EntryMessage(core.EntryMessageNone{})) {
		t.Fatalf("stack = %+v", stack.Entries)
	}
	relay.Shutdown()
	replayed := settledReopen(t, dir)
	if journalTestJSON(t, replayed.snapshot.NotificationStack) != journalTestJSON(t, stack) {
		t.Fatal("replay changed the notification stack")
	}
	replayed.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)

	// Clear stays available during an automated turn, but a gesture captured
	// before a later entry was appended cannot clear it.
	commandID := generated.CommandID("second-wake")
	submitRelay(relay, commandID, prompt("Continue"))
	journalTestClaim(t, relay)
	result := relay.Handle(relayRequest("stale-clear", core.RelayRequestSubmit{
		CommandID: "stale-clear",
		Command:   core.RelayCommandClearNotifications{Revision: firstRevision},
	}))
	if _, failed := result.Body.(core.RelayResponseBodyError); !failed {
		t.Fatalf("stale clear = %#v", result.Body)
	}
	for _, read := range []struct {
		id      string
		through uint64
	}{{"new-read", question.CompletedOrdinal}, {"old-read", important.CompletedOrdinal}} {
		submitRelay(relay, read.id, core.RelayCommandNotificationsRead{Through: read.through})
	}
	if len(relay.snapshot.NotificationStack.Entries) != 1 {
		t.Fatalf("entries = %+v", relay.snapshot.NotificationStack.Entries)
	}
	if relay.snapshot.NotificationsReadThrough != question.CompletedOrdinal {
		t.Fatalf("read through %d", relay.snapshot.NotificationsReadThrough)
	}
	clear := core.RelayCommandClearNotifications{Revision: relay.snapshot.NotificationStack.Revision}
	accepted := submitRelay(relay, "current-clear", clear)
	if repeated := submitRelay(relay, "current-clear", clear); repeated != accepted {
		t.Fatalf("repeated clear accepted at %d, want %d", repeated, accepted)
	}
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("a request is open after the clear")
	}
	if relay.snapshot.ActivePrompt == nil {
		t.Fatal("the clear ended the automated turn")
	}
	relay.Shutdown()
	relay = settledReopen(t, dir)
	if len(relay.snapshot.NotificationStack.Entries) != 0 || relay.snapshot.OpenRequest() != nil {
		t.Fatal("the clear did not survive replay")
	}
}

func TestDismissedQuestionsSurviveJournalReplayAndRejectStaleRequests(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "first-turn", prompt("Choose a target."))
	journalTestClaim(t, relay)
	settledReply(t, relay, "Which target: A or B?")
	finishPrompt(relay, "first-turn")
	verdictPrepare(t, relay)
	revision := verdictPending(t, relay).Generation
	verdictApplyGlide(t, relay, revision, glideAnswer("await_input", nil))
	question := *relay.snapshot.Assessment.InferredQuestion()
	messages := core.DeepClone(relay.snapshot.AssessmentContext.Messages)
	if count := len(relay.snapshot.AuthorizationContext().Messages); count != 2 {
		t.Fatalf("%d authorization messages", count)
	}
	command := core.RelayCommandDismissQuestion{Question: question}
	accepted := submitRelay(relay, "dismiss-first", command)
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("the dismissed request is still open")
	}
	if repeated := submitRelay(relay, "dismiss-first", command); repeated != accepted {
		t.Fatalf("repeated dismissal accepted at %d, want %d", repeated, accepted)
	}
	if claimed := journalTestClaim(t, relay); len(claimed) != 0 {
		t.Fatalf("dismissal never reaches the harness: %+v", claimed)
	}
	if !reflect.DeepEqual(relay.snapshot.AssessmentContext.Messages, messages) {
		t.Fatal("dismissal grants no new authorization and the stored history stays as written")
	}
	setAside := func(relay *DurableRelay) []string {
		var texts []string
		for _, message := range relay.snapshot.AuthorizationContext().Messages {
			texts = append(texts, message.Text)
		}
		return texts
	}
	if texts := setAside(relay); !slices.Equal(texts, []string{"Choose a target."}) {
		t.Fatalf("authorization texts = %q", texts)
	}
	// Late classification can finish without reopening the answered request.
	verdictApplyGlide(t, relay, revision, glideAnswer("await_input", nil))
	if relay.OperationalState().OpenRequest != nil {
		t.Fatal("a late classification reopened the dismissed request")
	}

	// Force reconstruction from the journal, rather than merely reading the
	// latest snapshot, to exercise serialization and replay together.
	settledRemoveState(t, dir)
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	if relay.snapshot.OpenRequest() != nil {
		t.Fatal("replay reopened the dismissed request")
	}
	verdictPrepare(t, relay)
	verdictNonePending(t, relay)
	if repeated := submitRelay(relay, "dismiss-first", command); repeated != accepted {
		t.Fatalf("replayed dismissal accepted at %d, want %d", repeated, accepted)
	}
	// Replay rebuilt the fence.
	if texts := setAside(relay); !slices.Equal(texts, []string{"Choose a target."}) {
		t.Fatalf("authorization texts after replay = %q", texts)
	}

	// A generated prompt (a mailbox wake) is not the person's message: it
	// leaves the fence in force, and the reply it produces is new.
	submitRelay(relay, "mailbox-wake-1", prompt("[mailbox] wake"))
	journalTestClaim(t, relay)
	settledReply(t, relay, "Background work finished.")
	finishPrompt(relay, "mailbox-wake-1")
	if texts := setAside(relay); !slices.Equal(texts, []string{"Choose a target.", "Background work finished."}) {
		t.Fatalf("authorization texts after the wake = %q", texts)
	}

	submitRelay(relay, "second-turn", prompt("What about the other target?"))
	journalTestClaim(t, relay)
	finishPrompt(relay, "second-turn")
	verdictPrepare(t, relay)
	revision = verdictPending(t, relay).Generation
	verdictApplyGlide(t, relay, revision, glideAnswer("await_input", nil))
	next := *relay.snapshot.Assessment.InferredQuestion()
	if question == next {
		t.Fatal("the new question is the dismissed one")
	}
	if texts := setAside(relay); !slices.Equal(texts, []string{
		"Choose a target.",
		"Which target: A or B?",
		"Background work finished.",
		"What about the other target?",
	}) {
		t.Fatalf("a person message ends the fence's effect: older replies are history again: %q", texts)
	}
	response := relay.Handle(relayRequest("stale-dismissal", core.RelayRequestSubmit{CommandID: "delayed-dismissal", Command: command}))
	if _, failed := response.Body.(core.RelayResponseBodyError); !failed {
		t.Fatalf("%#v", response)
	}
	if current := relay.snapshot.Assessment.InferredQuestion(); current == nil || *current != next {
		t.Fatalf("inferred question = %+v", current)
	}
	journalTestRecord(t, relay, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{
		ID:      "permission",
		Message: "May I deploy?",
		Fields:  []core.ElicitationField{},
	}})
	response = relay.Handle(relayRequest("form-owns-input", core.RelayRequestSubmit{
		CommandID: "dismiss-form",
		Command:   core.RelayCommandDismissQuestion{Question: next},
	}))
	if _, failed := response.Body.(core.RelayResponseBodyError); !failed {
		t.Fatalf("%#v", response)
	}
	if !slices.Contains(relay.snapshot.AssessmentQuestions, "permission") {
		t.Fatalf("assessment questions = %v", relay.snapshot.AssessmentQuestions)
	}
}

func TestAnAnsweredElicitationSetsAsideEarlierRepliesAcrossReplay(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	submitRelay(relay, "deploy-turn", prompt("Deploy it."))
	journalTestClaim(t, relay)
	// The answer arrives mid-turn, and the chunks carry no message id.
	settledReply(t, relay, "Should I deploy?")
	reply := "Yes"
	journalTestRecord(t, relay, core.RelayObservationElicitationResolved{ElicitationID: "form", Action: "accept", Reply: &reply})
	settledReply(t, relay, "Deployed.")
	finishPrompt(relay, "deploy-turn")
	settledRemoveState(t, dir)
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	var texts []string
	for _, message := range relay.snapshot.AuthorizationContext().Messages {
		texts = append(texts, message.Text)
	}
	if !slices.Equal(texts, []string{"Deploy it.", "Deployed."}) {
		t.Fatalf("authorization texts = %q", texts)
	}

	// A turn that ends with no text after the answer still names its reply
	// as the question message.
	dir = t.TempDir()
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	submitRelay(relay, "silent-turn", prompt("Deploy it."))
	journalTestClaim(t, relay)
	settledReplyWithID(t, relay, settledID("m-ask"), "Should I deploy?")
	settledAnswerElicitation(t, relay)
	finishPrompt(relay, "silent-turn")
	if replies := settledVisibleReplies(relay); !slices.Equal(replies, []string{"Deploy it."}) {
		t.Fatalf("visible replies = %q", replies)
	}
	if message := relay.snapshot.CompletedReplyMessage; message == nil || *message != "agent:m-ask" {
		t.Fatalf("completed reply message = %v", message)
	}

	// A harness that reuses one message id before and after the answer: the
	// later entry shares the id, and a dismissal sets both aside.
	dir = t.TempDir()
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "reuse-turn", prompt("Deploy it."))
	journalTestClaim(t, relay)
	settledReplyWithID(t, relay, settledID("m1"), "Should I deploy?")
	settledAnswerElicitation(t, relay)
	settledReplyWithID(t, relay, settledID("m1"), "Deployed. Want me to also tag it?")
	rtNoErr(relay.flushPendingTextChunk())
	if replies := settledVisibleReplies(relay); !slices.Equal(replies, []string{"Deploy it.", "Deployed. Want me to als"}) {
		t.Fatalf("the answer set aside only the question: %q", replies)
	}
	finishPrompt(relay, "reuse-turn")
	verdictPrepare(t, relay)
	verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, glideAnswer("await_input", nil))
	question := *relay.snapshot.Assessment.InferredQuestion()
	submitRelay(relay, "dismiss-reuse", core.RelayCommandDismissQuestion{Question: question})
	if replies := settledVisibleReplies(relay); !slices.Equal(replies, []string{"Deploy it."}) {
		t.Fatalf("visible replies after the dismissal = %q", replies)
	}
	settledReplyWithID(t, relay, settledID("m1"), "Later news.")
	rtNoErr(relay.flushForCleanShutdown())
	relay.Shutdown()
	relay = settledReopen(t, dir)
	if replies := settledVisibleReplies(relay); !slices.Equal(replies, []string{"Deploy it.", "Later news."}) {
		t.Fatalf("visible replies after replay = %q", replies)
	}

	// Eviction after the fence is set keeps it on the same entries.
	dir = t.TempDir()
	relay.Shutdown()
	relay = settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	submitRelay(relay, "evict-turn", prompt("Deploy it."))
	journalTestClaim(t, relay)
	block := func(letter string) string { return strings.Repeat(letter, 5000) }
	settledReplyWithID(t, relay, settledID("a"), block("A"))
	settledReplyWithID(t, relay, settledID("b"), block("B"))
	settledAnswerElicitation(t, relay)
	settledReplyWithID(t, relay, settledID("c"), block("C"))
	settledReplyWithID(t, relay, settledID("d"), block("D"))
	rtNoErr(relay.flushPendingTextChunk())
	// 20,000 bytes exceed the 16 KiB budget: A was evicted, B stays stored.
	stored := func(relay *DurableRelay) string {
		var letters strings.Builder
		for _, message := range relay.snapshot.AssessmentContext.Messages {
			if message.Role == "assistant" && message.Text != "" {
				letters.WriteString(message.Text[:1])
			}
		}
		return letters.String()
	}
	if got := stored(relay); got != "BCD" {
		t.Fatalf("stored replies %q", got)
	}
	letters := func(relay *DurableRelay) string {
		var letters strings.Builder
		for _, text := range settledVisibleReplies(relay) {
			if !strings.HasPrefix(text, "Deploy") && text != "" {
				letters.WriteString(text[:1])
			}
		}
		return letters.String()
	}
	if got := letters(relay); got != "CD" {
		t.Fatalf("visible replies %q", got)
	}
	settledReplyWithID(t, relay, settledID("e"), block("E"))
	rtNoErr(relay.flushPendingTextChunk())
	// E's arrival evicts B, the last set-aside entry; the fence reaches 0.
	if got := stored(relay); got != "CDE" {
		t.Fatalf("stored replies %q", got)
	}
	if got := letters(relay); got != "CDE" {
		t.Fatalf("visible replies %q", got)
	}
	relay.Shutdown()
	relay = settledReopen(t, dir)
	if got := stored(relay); got != "CDE" {
		t.Fatalf("stored replies after replay %q", got)
	}
	if got := letters(relay); got != "CDE" {
		t.Fatalf("visible replies after replay %q", got)
	}
}

func settledTask(id string) AirTaskFixture {
	return AirTaskFixture{TaskID: id, Description: fmt.Sprintf("cargo test (%s)", id)}
}

// Hard-won: 295a3f85: a completed Claude task looked idle during the gap before its task-notification turn.
func TestACompletedTaskKeepsTheSessionBusyUntilItsTurnOpens(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	// Nothing but the settle keeps this session busy.
	relay.setAcpReady(true)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("a")})
	if relay.ActivityFacts().TurnImminent {
		t.Fatal("a settle was recorded before any task ended")
	}

	// The adapter's edge update for a completed task.
	verdictAirTaskChanged(t, relay, core.AirTaskUpdateFinished{TaskID: "a", Settled: true, Failed: false})
	settled := *relay.taskSettledAtMs
	if !relay.ActivityFacts().TurnImminent {
		t.Fatal("a settled task does not predict a turn")
	}
	open := relay.OperationalState()
	if !open.TurnImminent || open.TaskSettledAtMs != nil {
		t.Fatalf("published imminent = %v, settle = %v", open.TurnImminent, open.TaskSettledAtMs)
	}
	if verdictStateOf(relay).IsQuiet() {
		t.Fatal("a settled task is a turn about to start")
	}

	// A turn that never opens: the window ends on the worker's clock, and the
	// state it publishes changes, which is what tells the daemon.
	if !relay.turnImminent(settled+core.ImminentTurnWindowMs) || relay.turnImminent(settled+core.ImminentTurnWindowMs+1) {
		t.Fatal("the window does not end where it should")
	}
	expired := core.EpochMillis() - core.ImminentTurnWindowMs - 1
	relay.taskSettledAtMs = &expired
	over := relay.OperationalState()
	if over.TurnImminent || !over.IsQuiet() {
		t.Fatal("the window outlasted its deadline")
	}
	if rtMust(core.RelayStateDigest(&open)) == rtMust(core.RelayStateDigest(&over)) {
		t.Fatal("the end of the window did not change the published state")
	}
	relay.taskSettledAtMs = &settled

	// The notification turn opens: the settle has done its job, and the turn
	// itself is now the reason the session is busy.
	journalTestRecord(t, relay, core.RelayObservationHarnessTurnStarted{StartedAtMs: settled + 2_000})
	if relay.ActivityFacts().TurnImminent {
		t.Fatal("the settle survived the turn that answers it")
	}
	if relay.ActivityFacts().HarnessTurnStartedAtMs == nil {
		t.Fatal("the notification turn has no start")
	}
}

// Hard-won: agentclientprotocol/claude-agent-acp#1390: an autonomous turn's task end predicted a notification turn for 60 s.
func TestAnAutonomousTurnTaskDoesNotSettleOrOfferStop(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	relay.setAcpReady(true)
	relay.snapshot.NativeSessionID = settledID("root")

	// claude-agent-acp 0.97.0's autonomousTurnStarted payload canStop=true
	// although this synthetic turn is not background work.
	if err := relay.applyClaudeTaskFixture("autonomous-turn-uuid", true, true, false, false); err != nil {
		t.Fatal(err)
	}
	if commands := relay.OperationalState().BackgroundCommands; len(commands) != 0 {
		t.Fatalf("background commands = %+v", commands)
	}
	if _, err := relay.BackgroundTaskStopTarget("air:4:root:autonomous-turn-uuid"); err == nil {
		t.Fatal("an autonomous turn offers a stop")
	}

	// autonomousTurnEnded is an ordinary terminal update without taskType.
	if err := relay.applyClaudeTaskFixture("autonomous-turn-uuid", false, false, true, false); err != nil {
		t.Fatal(err)
	}
	if relay.ActivityFacts().TurnImminent {
		t.Fatal("an autonomous turn's end predicted a notification turn")
	}
	if !verdictStateOf(relay).IsQuiet() {
		t.Fatal("the session is not quiet after the autonomous turn")
	}
	if _, err := relay.BackgroundTaskStopTarget("air:4:root:autonomous-turn-uuid"); err == nil {
		t.Fatal("an ended autonomous turn offers a stop")
	}
}

func settledFinishedTurnWithServer(t *testing.T, relay *DurableRelay) {
	t.Helper()
	journalTestRecord(t, relay, core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
	journalTestSessionUpdate(t, relay, verdictUpdateFromJSON(t,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done; the dev server stays up for you."}}`))
	verdictSettle(t, relay, "test")
}

// Hard-won: eea01fbdb: suspend refused work the shared idle judgment had released.
func TestAConfidentUnneededJudgmentReleasesTheLeftoverTasksUntilTheEvidenceMoves(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	// A configured harness session; otherwise nothing is ever quiet.
	relay.setAcpReady(true)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("srv")})
	settledFinishedTurnWithServer(t, relay)
	verdictPrepare(t, relay)
	pending := verdictPending(t, relay)
	if len(pending.Evidence.Background) != 1 {
		t.Fatalf("the leftover task is named in the evidence: %+v", pending.Evidence.Background)
	}
	if !strings.Contains(pending.Evidence.Background[0].Command, "srv") {
		t.Fatalf("background evidence = %+v", pending.Evidence.Background[0])
	}
	before := relay.ActivityFacts()
	if !core.DriverPresent(&before) {
		t.Fatal("the leftover task does not drive the session")
	}
	if reason := verdictStateOf(relay).Quiet().Reason(); reason != "background work" {
		t.Fatalf("quiet reason %q", reason)
	}

	checkStop := func(stage string, wantIdle bool) {
		t.Helper()
		state := relay.OperationalState()
		for _, replacement := range []core.WorkerReplacement{core.WorkerReplacementOther, core.WorkerReplacementAutomaticUpgrade, core.WorkerReplacementIdlePark} {
			context := core.NewIdleContext(core.HarnessKindClaude, replacement)
			if verdict := state.IdleFor(&context); verdict.IsIdle() != wantIdle {
				t.Errorf("%s replacement %v: %#v", stage, replacement, verdict)
			}
		}
		for _, purpose := range []core.MovePurpose{core.MovePurposeManual, core.MovePurposeQuotaRetry} {
			if move := state.SafeToMove(core.HarnessKindClaude, purpose); move != wantIdle {
				t.Errorf("%s move %v = %t, want %t", stage, purpose, move, wantIdle)
			}
		}
		command := "suspend-" + stage
		request := core.RelayRequestReserveSuspendIdle{CommandID: command}
		response := relay.Handle(relayRequest("reserve-"+stage, request))
		reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadSuspendReservation)
		if !ok || (reservation.Ordinal != nil) != wantIdle || (reservation.Refused == nil) != wantIdle {
			t.Errorf("%s suspend: %#v", stage, response.Body)
		}
		if reservation.Ordinal != nil {
			rtMust(relay.ClaimPendingCommands(true))
			rtMust(relay.RecordCheckpointReady(command))
			confirmed := rtOkPayload(t, relay.Handle(relayRequest("confirm-"+stage, request)))
			rtEqual(t, confirmed, reservation)
			_, _, err := relay.CancelCheckpointBarrierOnDisconnect(command)
			rtNoErr(err)
		}
	}
	checkStop("before", false)
	verdictApplyGlide(t, relay, pending.Generation, glideAnswer("finished", &[3]float64{0.0, 1.0, 0.0}))
	checkStop("after", true)
	after := relay.ActivityFacts()
	if after.BackgroundNeeded == nil || *after.BackgroundNeeded {
		t.Fatalf("background needed = %v", after.BackgroundNeeded)
	}
	if after.BackgroundCommands != 1 {
		t.Fatalf("the task list itself is untouched: %d", after.BackgroundCommands)
	}
	if core.DriverPresent(&after) {
		t.Fatal("an unneeded task still drives the session")
	}
	quiet := verdictStateOf(relay).Quiet()
	if !quiet.IsYes() {
		t.Fatal(quiet.Reason())
	}
	if needed := relay.OperationalState().BackgroundNeeded; needed == nil || *needed {
		t.Fatalf("published background needed = %v", needed)
	}

	// New foreground work invalidates the judgment with the rest of the
	// inference.
	journalTestRecord(t, relay, core.RelayObservationHarnessTurnStarted{StartedAtMs: 2})
	if relay.ActivityFacts().BackgroundNeeded != nil {
		t.Fatal("the judgment survived new foreground work")
	}
}

// #1202: a legacy (Jev-era) background judgment is process-local, so a
// restarted worker holds none. When the new harness reports leftover
// processes again (Kimi re-reads its task journal on attach), the worker asks
// once more instead of leaving the session busy for good. An unclear answer
// is asked again at the next restart, not within the same process.
// Hard-won: 9cb9d651: after restart, leftover processes kept `mj wait` blocked because Jev was never asked again.
// Hard-won: dc4c34617: a restored unclear GLiDE background answer was never re-asked after restart, so mj wait stayed blocked
func TestARestartedWorkerAsksAgainAboutLeftoverProcessesOnce(t *testing.T) {
	restart := func(root string) *DurableRelay {
		// What the worker records when it starts on an existing root.
		relay := settledClaudeRelay(t, root)
		journalTestRecord(t, relay, core.RelayObservationSessionRestarted{})
		relay.setAcpReady(true)
		return relay
	}
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("srv")})
	settledFinishedTurnWithServer(t, relay)
	verdictPrepare(t, relay)
	verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, glideAnswer("finished", &[3]float64{0.0, 1.0, 0.0}))
	if !verdictStateOf(relay).Quiet().IsYes() {
		t.Fatal("the confident answer did not quiet the session")
	}
	// The answer was applied by this process: nothing more to ask.
	verdictPrepare(t, relay)
	verdictNonePending(t, relay)
	// Store the judgment in the legacy shape an older worker wrote: no GLiDE
	// distribution, so only this process remembers the background answer.
	legacy := verdictAssessment(t, relay)
	legacy.Glide = nil
	legacy.Attention = nil
	verdictStore(t, relay, legacy)

	relay.Shutdown()
	relay = restart(dir)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("srv")})
	if relay.ActivityFacts().BackgroundNeeded != nil {
		t.Fatal("a restarted worker remembers a process-local judgment")
	}
	verdictPrepare(t, relay)
	pending, ok := relay.PendingRepliedVerdict()
	if !ok {
		t.Fatal("the restarted worker asks about the leftover process")
	}
	if len(pending.Evidence.Background) != 1 || !strings.Contains(pending.Evidence.Background[0].Command, "srv") {
		t.Fatalf("background evidence = %+v", pending.Evidence.Background)
	}
	// One request per restart: an unclear answer is not asked again.
	verdictApplyGlide(t, relay, pending.Generation, glideAnswer("finished", &[3]float64{0.0, 0.0, 1.0}))
	if relay.ActivityFacts().BackgroundNeeded != nil {
		t.Fatal("an unclear answer became a judgment")
	}
	for range 3 {
		verdictPrepare(t, relay)
		verdictNonePending(t, relay)
	}

	// The next restart asks once more, and a confident answer applies.
	relay.Shutdown()
	relay = restart(dir)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("srv")})
	verdictPrepare(t, relay)
	verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, glideAnswer("finished", &[3]float64{0.0, 1.0, 0.0}))
	if needed := relay.ActivityFacts().BackgroundNeeded; needed == nil || *needed {
		t.Fatalf("background needed = %v", needed)
	}
	quiet := verdictStateOf(relay).Quiet()
	if !quiet.IsYes() {
		t.Fatal(quiet.Reason())
	}
	verdictPrepare(t, relay)
	verdictNonePending(t, relay)
}

// Session 979dc, through the worker: prompt turn 20 ends while a build runs
// in the background and Jev says Wait; the build finishes, Claude Code runs
// and ends a turn of its own, and Jev says Uncertain about it. The assessment
// record holds each verdict for its own turn. The worker publishes no other
// copy of a verdict: daemons older than #1304 still read
// turn_completion.decision, and a Wait left there for turn 20 kept their
// waits open for good.
// Hard-won: #1304: the worker kept turn 20's Wait verdict after the session went idle.
func TestAVerdictStaysWithItsOwnTurnInThePublishedState(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	relay.setAcpReady(true)
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "api-turn-20", prompt("Build it and report."))
	journalTestClaim(t, relay)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("build")})
	journalTestSessionUpdate(t, relay, journalTestTextChunk("The build is running in the background."))
	journalTestComplete(t, relay, "api-turn-20", journalTestEndTurn())
	verdictPrepare(t, relay)
	if reason := verdictApplyGlide(t, relay, verdictPending(t, relay).Generation, glideAnswer("wait", nil)); reason != "background_work_pending" {
		t.Fatalf("reason %q", reason)
	}

	// The build finishes and Claude Code answers it with its own turn.
	verdictAirTaskChanged(t, relay, core.AirTaskUpdateFinished{TaskID: "build", Settled: true, Failed: false})
	verdictSetAirTasks(t, relay, nil)
	journalTestRecord(t, relay, core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
	journalTestSessionUpdate(t, relay, journalTestTextChunk("The build passed."))
	verdictSettle(t, relay, "end_turn")
	completion := core.DeepClone(relay.OperationalState().TurnCompletion)
	verdictPrepare(t, relay)
	pending := verdictPending(t, relay)
	if pending.Turn == nil || !strings.HasPrefix(pending.Turn.TurnID, "harness-turn-") {
		t.Fatalf("Jev is asked about the harness's own turn: %+v", pending.Turn)
	}
	if reason := verdictApplyGlide(t, relay, pending.Generation, glideAnswer("uncertain", nil)); reason != "assessment_uncertain" {
		t.Fatalf("reason %q", reason)
	}

	state := relay.OperationalState()
	activity := state.ActivityState()
	if !activity.IsIdle() {
		t.Fatalf("%+v", activity)
	}
	assessment := state.Assessment
	if !strings.HasPrefix(assessment.TurnID, "harness-turn-") {
		t.Fatalf("assessment turn %s", assessment.TurnID)
	}
	if assessment.Action == nil || *assessment.Action != core.AssessmentActionUncertain {
		t.Fatalf("action = %v", assessment.Action)
	}
	if !reflect.DeepEqual(state.TurnCompletion, completion) {
		t.Fatalf("assessment keeps the harness settlement identity: %+v != %+v", state.TurnCompletion, completion)
	}
	if state.TurnCompletion.CommandID != assessment.TurnID {
		t.Fatalf("completion command %s, assessment turn %s", state.TurnCompletion.CommandID, assessment.TurnID)
	}
	if state.TurnCompletion.Decision != core.DecisionKeepCurrent {
		t.Fatalf("completion decision %v", state.TurnCompletion.Decision)
	}
}

func TestStoppedTasksDoNotAnticipateANotificationTurn(t *testing.T) {
	dir := t.TempDir()
	relay := settledClaudeRelay(t, dir)
	verdictSetAirTasks(t, relay, []AirTaskFixture{settledTask("a"), settledTask("b")})
	// A stop the user asked for is answered with a notice, not a turn.
	verdictAirTaskChanged(t, relay, core.AirTaskUpdateFinished{TaskID: "b", Settled: false, Failed: false})
	if relay.ActivityFacts().TurnImminent {
		t.Fatal("a stopped task predicted a turn")
	}
	if count := len(relay.OperationalState().BackgroundCommands); count != 1 {
		t.Fatalf("%d background commands", count)
	}
	verdictAirTaskChanged(t, relay, core.AirTaskUpdateFinished{TaskID: "a", Settled: true, Failed: false})
	if !relay.ActivityFacts().TurnImminent {
		t.Fatal("a completed task did not predict a turn")
	}
	// A restart forgets it with the rest of the harness's processes.
	relay.forgetHarnessProcesses()
	if relay.ActivityFacts().TurnImminent {
		t.Fatal("the settle survived forgetting the harness's processes")
	}
}

// Hard-won: #1751: a retryable stale MiniMax runtime turn was treated as user input.
func TestMcodeStaleTurnRetryRequiresCurrentTypedEvidenceAndNoQuestion(t *testing.T) {
	for _, row := range []struct {
		harness   core.HarnessKind
		confirmed bool
		required  bool
		suppress  bool
		expected  core.AssessmentAction
	}{
		{core.HarnessKindMcode, true, false, false, core.AssessmentActionRetryProvider},
		{core.HarnessKindMcode, false, false, false, core.AssessmentActionAwaitInput},
		{core.HarnessKindMcode, true, true, false, core.AssessmentActionAwaitInput},
		{core.HarnessKindCodex, true, false, false, core.AssessmentActionAwaitInput},
		{core.HarnessKindMcode, true, false, true, core.AssessmentActionRetryProvider},
	} {
		temp := t.TempDir()
		relay := verdictOpen(t, temp, "mcode-stale")
		relay.setAcpReady(true)
		setVerdictHarness(t, relay, row.harness)
		submitRelay(relay, "turn-0001", prompt("Complete the task"))
		journalTestClaim(t, relay)
		if row.confirmed {
			relay.recordMcodeStaleTurn("turn-0001")
		}
		diagnostic := core.TurnDiagnosticFromACP(row.harness, acpTestsRPCError(rpcCodeInternalError, "Internal error", map[string]any{
			"code": "local_session_busy", "retryable": row.confirmed, "reason": "turn-wait-timeout",
		}))
		journalTestComplete(t, relay, "turn-0001", core.RelayCommandOutcomePrompt{
			StopReason: "error",
			Diagnostic: &diagnostic,
		})
		verdictPrepare(t, relay)
		revision := verdictPending(t, relay).Generation
		if row.suppress {
			relay.snapshot.AssessmentQuestions = []string{"pending-question"}
		}
		glide := glideAnswer("await_input", nil)
		glide.Failure.Probabilities.Other = 1.0
		glide.Failure.Probabilities.None = 0.0
		glide.Failure.Probabilities.TransientProvider = 0.0
		glide.Failure.Probabilities.Quota = 0.0
		if row.required {
			glide.Input.Probabilities.None, glide.Input.Probabilities.Required = 0.0, 1.0
		} else {
			glide.Input.Probabilities.None, glide.Input.Probabilities.Required = 1.0, 0.0
		}
		verdictApplyGlide(t, relay, revision, glide)
		assessment := relay.snapshot.Assessment
		if assessment == nil || assessment.Action == nil || *assessment.Action != row.expected {
			t.Fatalf("%+v: action %+v, want %v", row, assessment, row.expected)
		}
		if row.suppress {
			if assessment.Status != core.StatusSuperseded {
				t.Fatalf("%+v: status %v", row, assessment.Status)
			}
			if _, armed := relay.CapacityRetryDeadline(); armed {
				t.Fatalf("%+v: a suppressed retry stayed armed", row)
			}
		}
	}
}

// The worker keeps the control request and the scored reply independently.
// A late locator can change which question opens, never which answer is read.
func TestGlideEarlierUnnamedAnswerSelectsItsMaterializedMessage(t *testing.T) {
	relay := ratingRelay(t, t.TempDir())
	defer relay.Shutdown()
	relay.setAcpReady(true)
	journalTestSessionConfigured(t, relay)
	submitRelay(relay, "ask-turn", prompt("How many jobs remain?"))
	journalTestClaim(t, relay)
	settledReplyWithID(t, relay, nil, "One job ")
	settledReplyWithID(t, relay, nil, "remains.")
	settledReplyWithID(t, relay, settledID("offer"), "Would you like its name?")
	rtNoErr(relay.flushPendingTextChunk())
	pending := takeMessage(t, relay)
	verdictApplyGlide(t, relay, pending.Generation, messageScores(true, 1))
	if relay.snapshot.ActivePrompt == nil {
		t.Fatal("waited for completion")
	}

	materialized := reportingProjected(t, retainedEvents(relay))
	target := relay.snapshot.NotificationStack.Entries[0].Message.(core.EntryMessageFound)
	for _, item := range materialized.Transcript {
		if item.StableID == target.Value {
			if text, ok := core.MaterializedAgentMessageText([]core.TranscriptItem{*item}, target.Value); ok && text == "One job remains." {
				return
			}
		}
	}
	t.Fatalf("target %q did not select the answer", target.Value)
}

func ratingRelay(t *testing.T, dir string) *DurableRelay {
	t.Helper()
	r := settledClaudeRelay(t, dir)
	r.verdictClient = &VerdictClient{}
	return r
}

func takeMessage(t *testing.T, r *DurableRelay) PendingRepliedVerdict {
	t.Helper()
	p, ok := r.pendingMessageRating()
	if !ok || p.Evidence.Phase != core.TurnPhaseMessage {
		t.Fatal("no pending message")
	}
	return p
}

func messageScores(answer bool, level int) core.Probabilities {
	var scores core.ImportanceScores
	*([]*float64{&scores.Zero, &scores.One, &scores.Two, &scores.Three, &scores.Four, &scores.Five}[level]) = 1
	yn := core.AnswerScores{No: 1}
	if answer {
		yn = core.AnswerScores{Yes: 1}
	}
	return core.Probabilities{Answer: &core.Distribution[core.AnswerScores]{Probabilities: yn}, Importance: &core.Distribution[core.ImportanceScores]{Probabilities: scores}}
}

func messageScoresAt(yes, cutoff float64, level int) core.Probabilities {
	var scores core.ImportanceScores
	*([]*float64{&scores.Zero, &scores.One, &scores.Two, &scores.Three, &scores.Four, &scores.Five}[level]) = 1
	c := cutoff
	return core.Probabilities{
		AnswerCutoff: &c,
		Answer:       &core.Distribution[core.AnswerScores]{Probabilities: core.AnswerScores{Yes: yes, No: 1 - yes}},
		Importance:   &core.Distribution[core.ImportanceScores]{Probabilities: scores},
	}
}

func TestGlideLiveMessagesAndForm(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "first-turn", prompt("How many jobs remain?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("a"), "One job remains.")
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "form"}})
	first := takeMessage(t, r)
	verdictApplyGlide(t, r, first.Generation, messageScores(true, 1))
	if r.snapshot.ActivePrompt == nil || len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatal("answer did not arrive during the form")
	}
	reply := "Details\n\nComment: What is its name?"
	answers := []core.TrustedUserAnswerField{
		{FieldLabel: "Include details?", SelectedOption: true, OptionLabel: settledID("Yes")},
		{FieldLabel: "Comment", Value: "What is its name?"},
	}
	journalTestRecord(t, r, core.RelayObservationElicitationResolved{ElicitationID: "form", Action: "accept", Reply: &reply, Answers: &answers})
	if q, _ := first.Evidence.Authorization.LatestExchange(); q != "How many jobs remain?" {
		t.Fatalf("form changed earlier evidence %q", q)
	}
	settledReplyWithID(t, r, settledID("b"), "Its name is build.")
	settledReplyWithID(t, r, settledID("offer"), "Which target?")
	finishPrompt(r, "first-turn")
	verdictPrepare(t, r)
	live := verdictPending(t, r)
	second := takeMessage(t, r)
	if live.Evidence.AssistantTextTail != "Which target?" {
		t.Fatalf("control included resolved text %q", live.Evidence.AssistantTextTail)
	}
	value, err := project(&second.Evidence, *second.Evidence.Authorization, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	body := verdictNormalized(t, value)
	if body["latest_user_message"] != "How many jobs remain?\n\nUser follow-up\nWhat is its name?" || body["message"] != "Its name is build." || !reflect.DeepEqual(body["previous_replies"], []any{"One job remains."}) {
		t.Fatalf("message request = %v", body)
	}
	rtNoErr(r.failTurnAssessment(second.Generation, "request_failed"))
	verdictApplyGlide(t, r, live.Generation, glideAnswer("await_input", nil))
	if req := r.questionLocatorRequest(live.Generation); req == nil || !slices.Equal(req.MessageIDs, []string{"b", "offer"}) {
		t.Fatalf("locator %v", req)
	}
	if r.snapshot.OpenRequest() == nil || r.snapshot.PendingRating(second.Generation).RetryAtMs == nil {
		t.Fatal("message failure blocked the live action or lost retry")
	}
	verdictApplyGlide(t, r, takeMessage(t, r).Generation, messageScores(false, 1))
	verdictApplyGlide(t, r, second.Generation, messageScores(true, 2))
	if _, err := r.finishQuestionLocator(live.Turn.CompletedOrdinal, settledID("agent:offer")); err != nil {
		t.Fatal(err)
	}
	entries := r.snapshot.NotificationStack.Entries
	if len(entries) != 3 || !entries[0].Relevance.Answer || !entries[1].Relevance.Answer || entries[2].Kind != core.NotificationKindNeedsInput || entries[2].Message != (core.EntryMessageFound{Value: "agent:offer"}) {
		t.Fatalf("answers and request = %+v", entries)
	}
}

func TestGlideMessageResumesThroughToolAndRestart(t *testing.T) {
	dir := t.TempDir()
	r := ratingRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "first-turn", prompt("How many jobs remain?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("a"), "One job remains.")
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call","toolCallId":"check","title":"Check"}`))
	first := takeMessage(t, r)
	verdictApplyGlide(t, r, first.Generation, messageScores(true, 1))
	entry := r.snapshot.NotificationStack.Entries[0]
	settledReplyWithID(t, r, settledID("status"), "Deploy failed, rollout blocked.")
	settledReplyWithID(t, r, settledID("a"), " It is called build.")
	finishPrompt(r, "first-turn")
	verdictPrepare(t, r)
	rtNoErr(r.failTurnAssessment(verdictPending(t, r).Generation, "classifier_rejected"))
	urgent := takeMessage(t, r)
	verdictApplyGlide(t, r, urgent.Generation, messageScores(false, 4))
	fields, err := r.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	cp, err := core.CheckpointDecode(fields.AssessmentState)
	if err != nil || len(cp.PendingRatings) != 1 {
		t.Fatalf("lost unfinished rating: %v", err)
	}
	r.Shutdown()
	r = settledReopen(t, dir)
	defer r.Shutdown()
	resumed := takeMessage(t, r)
	_, replies := resumed.Evidence.Authorization.LatestExchange()
	if len(replies) != 2 || replies[1].Text != "One job remains. It is called build." {
		t.Fatalf("reassembled: %v", replies)
	}
	verdictApplyGlide(t, r, resumed.Generation, messageScores(true, 2))
	entries := r.snapshot.NotificationStack.Entries
	if len(entries) != 2 || entries[0].CompletedOrdinal != entry.CompletedOrdinal || entries[0].PublishedOrdinal != entry.PublishedOrdinal || entries[0].MessageRevision <= entry.MessageRevision || entries[0].Relevance.Importance != 2 || entries[1].Relevance.Answer || entries[1].Relevance.Importance != 4 {
		t.Fatalf("resumed = %+v", entries)
	}
	if r.snapshot.Assessment.Reason != "classifier_rejected" {
		t.Fatal("message changed the live result")
	}
}

// A reply that draws nothing shows nothing to rate, and the reply before it
// must not be rated again in its place, however long the invisible reply is.
// Text that follows an invisible first chunk is still one message.
func TestGlideMessageSkipsRepliesThatDrawNothing(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "invisible", prompt("What was built?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("built"), "The worker.")
	settledReplyWithID(t, r, settledID("reset"), "\x1b[0m")
	settledReplyWithID(t, r, settledID("marks"), "\u202c\u2066")
	settledReplyWithID(t, r, settledID("spaces"), "  ")
	settledReplyWithID(t, r, settledID("spaces"), "\n")
	long := strings.Repeat("\x1b[0m\u202c", 1000)
	settledReplyWithID(t, r, settledID("long"), long)
	settledReplyWithID(t, r, settledID("split"), long+"\x1b[")
	settledReplyWithID(t, r, settledID("split"), "0m")
	settledReplyWithID(t, r, settledID("title"), "\x1b]0;"+strings.Repeat("a", 7000))
	settledReplyWithID(t, r, settledID("title"), "bbb\x07")
	settledReplyWithID(t, r, settledID("late"), "\x1b[0m")
	settledReplyWithID(t, r, settledID("late"), "Tests pass.")
	finishPrompt(r, "invisible")
	rated := map[string]string{}
	for id, rating := range r.snapshot.PendingRatings {
		_, replies := rating.Get().Evidence.Authorization.LatestExchange()
		rated[id] = replies[len(replies)-1].Text
	}
	want := map[string]string{"agent:built": "The worker.", "agent:late": "\x1b[0mTests pass."}
	if !reflect.DeepEqual(rated, want) {
		t.Fatalf("rated %q, want %q", rated, want)
	}
}

// A reply that draws nothing after a question leaves the question the turn's
// question message: the request and its notification name the reply the
// evidence ends with.
func TestBlankReplyAfterAQuestionLeavesItTheQuestionMessage(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "ask-commit", prompt("Fix the build."))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("question"), "Shall I commit?")
	settledReplyWithID(t, r, settledID("reset"), "\x1b[0m")
	rtMust(r.RecordCommandCompleted("ask-commit", core.RelayCommandOutcomePrompt{StopReason: "awaiting_input"}))
	if message := r.snapshot.CompletedReplyMessage; message == nil || *message != "agent:question" {
		t.Fatalf("completed reply message = %v", message)
	}
	request := r.snapshot.OpenRequest()
	if request == nil || request.QuestionMessage == nil || *request.QuestionMessage != "agent:question" {
		t.Fatalf("open request = %+v", request)
	}
	entries := r.snapshot.NotificationStack.Entries
	if len(entries) == 0 || entries[len(entries)-1].Message != (core.EntryMessageFound{Value: "agent:question"}) {
		t.Fatalf("notifications = %+v", entries)
	}
	messages := r.snapshot.AuthorizationContext().Messages
	if last := messages[len(messages)-1]; last.Text != "Shall I commit?" {
		t.Fatalf("evidence ends with %q", last.Text)
	}
}

func TestGlideDisabledDoesNotBackfillMessagesOnReplay(t *testing.T) {
	dir := t.TempDir()
	r := settledClaudeRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "disabled", prompt("How many jobs remain?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("a"), "One job remains.")
	settledReplyWithID(t, r, settledID("b"), "It is building.")
	finishPrompt(r, "disabled")
	// The relay follows each reply's item in every session, but rates none
	// without a classifier.
	if len(r.snapshot.PendingRatings) != 0 {
		t.Fatal("queued ratings without a classifier")
	}
	r.Shutdown()
	settledRemoveState(t, dir)
	r = ratingRelay(t, dir)
	defer r.Shutdown()
	if len(r.snapshot.PendingRatings) != 0 {
		t.Fatal("replay queued disabled messages")
	}
}

// Without a classifier, the worker and the daemon give text that names no
// reply to the same item: the relay names it as the turn's reply, the
// history ends with its text, and nothing is rated (#3147).
func TestUnratedTextWithoutANameJoinsTheTranscriptsReply(t *testing.T) {
	type step func(*testing.T, *DurableRelay)
	text := func(id *string, value string) step {
		return func(t *testing.T, r *DurableRelay) { settledReplyWithID(t, r, id, value) }
	}
	update := func(raw string) step {
		return func(t *testing.T, r *DurableRelay) { journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, raw)) }
	}
	nextTurn := func(t *testing.T, r *DurableRelay) {
		finishPrompt(r, "first-turn")
		submitRelay(r, "second-turn", prompt("And then?"))
		journalTestClaim(t, r)
	}
	a, b := settledID("A"), settledID("B")
	cases := map[string][]step{
		"after a resumed reply": {text(a, "One."), text(b, "Two."), text(a, " More."), text(nil, " Tail.")},
		"after a reply begun with an image": {text(a, "One."),
			update(`{"sessionUpdate":"agent_message_chunk","messageId":"B","content":{"type":"image","data":"YQ==","mimeType":"image/png"}}`),
			text(nil, "Two.")},
		"after a tool call": {text(a, "One."), update(`{"sessionUpdate":"tool_call","toolCallId":"build","title":"Build"}`), text(nil, "Two.")},
		"after a thought":   {text(nil, "One."), update(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Thinking."}}`), text(nil, "Two.")},
		"after a plan": {text(nil, "One."),
			update(`{"sessionUpdate":"plan","entries":[{"content":"Build","priority":"high","status":"in_progress"}]}`), text(nil, "Two.")},
		"after a turn": {text(nil, "One."), nextTurn, text(nil, "Two.")},
	}
	relays := map[string]func(*testing.T, string) *DurableRelay{
		"no classifier": settledClaudeRelay,
		"managed child": func(t *testing.T, dir string) *DurableRelay {
			r := ratingRelay(t, dir)
			rtNoErr(r.setManagedSubagent(true))
			return r
		},
	}
	for relayName, open := range relays {
		for name, steps := range cases {
			t.Run(relayName+"/"+name, func(t *testing.T) {
				r := open(t, t.TempDir())
				defer r.Shutdown()
				r.setAcpReady(true)
				journalTestSessionConfigured(t, r)
				submitRelay(r, "first-turn", prompt("Build it."))
				journalTestClaim(t, r)
				for _, step := range steps {
					step(t, r)
				}
				// The turn's end writes its last chunk.
				finishPrompt(r, r.snapshot.ActivePrompt.CommandID)
				if len(r.snapshot.PendingRatings) != 0 {
					t.Fatalf("rated %d replies without a classifier", len(r.snapshot.PendingRatings))
				}
				materialized := reportingProjected(t, retainedEvents(r))
				var last *core.TranscriptItem
				for _, item := range materialized.Transcript {
					if item.LatestContentEventOrdinal != nil && (last == nil || *item.LatestContentEventOrdinal > *last.LatestContentEventOrdinal) {
						last = item
					}
				}
				if !r.snapshot.LastReplyItemKnown || r.snapshot.LastReplyItemID != last.StableID {
					t.Fatalf("the relay names %q (known %v) as the reply, the transcript wrote last to %q",
						r.snapshot.LastReplyItemID, r.snapshot.LastReplyItemKnown, last.StableID)
				}
				messages := r.snapshot.AuthorizationContext().Messages
				worker := messages[len(messages)-1]
				if agent, ok := last.Body.(core.TranscriptBodyAgent); !ok || worker.Text != core.MaterializedReplyText(agent.Chunks) {
					t.Fatalf("the worker's reply %s=%q, the transcript item %s=%#v", worker.ID, worker.Text, last.StableID, last.Body)
				}
				// A daemon seeding a restarted worker refuses an interleaved
				// resumed reply (#3203) and rebuilds the same reply otherwise.
				rebuilt, err := transcript.Evidence(&materialized)
				if name == "after a resumed reply" {
					if err == nil || !strings.Contains(err.Error(), "resumed after a later reply began") {
						t.Fatalf("evidence %v, %v", rebuilt.Messages, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				at := slices.IndexFunc(rebuilt.Messages, func(m core.EvidenceMessage) bool { return m.ID == last.StableID })
				if at < 0 || worker.Text != rebuilt.Messages[at].Text {
					t.Fatalf("the worker's reply %s=%q, the daemon's evidence %v", worker.ID, worker.Text, rebuilt.Messages)
				}
			})
		}
	}
}

func checkRatedText(t *testing.T, r *DurableRelay, want string) core.NotificationStackEntry {
	t.Helper()
	return checkRatedTextWith(t, r, want, messageScores(true, 2))
}

func checkRatedTextWith(t *testing.T, r *DurableRelay, want string, probs core.Probabilities) core.NotificationStackEntry {
	t.Helper()
	p := takeMessage(t, r)
	_, replies := p.Evidence.Authorization.LatestExchange()
	verdictApplyGlide(t, r, p.Generation, probs)
	entries := r.snapshot.NotificationStack.Entries
	entry := entries[len(entries)-1]
	id := entry.Message.(core.EntryMessageFound).Value
	for _, item := range reportingProjected(t, retainedEvents(r)).Transcript {
		if agent, ok := item.Body.(core.TranscriptBodyAgent); ok && item.StableID == id {
			if text := core.MaterializedChunksText(agent.Chunks); text != want {
				t.Fatalf("opened %q, want %q", text, want)
			}
			// The rating reads the reply's text chunks, as the daemon's
			// evidence does.
			if len(replies) == 0 || replies[len(replies)-1].Text != core.MaterializedReplyText(agent.Chunks) {
				t.Fatalf("rating evidence %v, want the text of %q", replies, want)
			}
			return entry
		}
	}
	t.Fatalf("missing rated item %q", id)
	return core.NotificationStackEntry{}
}

func TestGlideUnnamedMessageBoundaries(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "ask-message", prompt("What was built?"))
	journalTestClaim(t, r)
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call","toolCallId":"build","title":"Build"}`))
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"agent_message_chunk","content":{"type":"image","data":"YQ==","mimeType":"image/png"}}`))
	settledReplyWithID(t, r, nil, "The ")
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call_update","toolCallId":"build","status":"completed"}`))
	if len(r.snapshot.PendingRatings) != 0 {
		t.Fatal("tool completion queued a partial sentence")
	}
	settledReplyWithID(t, r, nil, "wo")
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call_update","toolCallId":"missing","status":"completed"}`))
	settledReplyWithID(t, r, nil, "rk")
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call_update","toolCallId":"build","status":"in_progress"}`))
	settledReplyWithID(t, r, nil, "er.")
	journalTestSessionUpdate(t, r, verdictUpdateFromJSON(t, `{"sessionUpdate":"tool_call","toolCallId":"test","title":"Test"}`))
	if tail := rtJudgeEvidence(r, core.HarnessKindClaude, core.TurnPhaseRunning).AssistantTextTail; tail != "The worker." {
		t.Fatalf("tool progress split the worker's reply %q", tail)
	}
	checkRatedTextWith(t, r, "[image]The worker.", messageScores(false, 3))
	settledReplyWithID(t, r, nil, "The app")
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "form"}})
	first := checkRatedText(t, r, "The app")
	settledReplyWithID(t, r, nil, " too.")
	settledAnswerElicitation(t, r)
	second := checkRatedText(t, r, "The app too.")
	if first.PublishedOrdinal != second.PublishedOrdinal || len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatal("form split a single answer")
	}
}

func TestGlideTrailingMessageKeepsIdentity(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.SetHarnessTurnPolicy(HarnessTurnPolicyDisabled)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "ask-message", prompt("What was built?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, nil, "The app")
	finishPrompt(r, "ask-message")
	first := checkRatedText(t, r, "The app")
	settledReplyWithID(t, r, nil, " and the worker.")
	rtNoErr(r.flushPendingTextChunk())
	second := checkRatedText(t, r, "The app and the worker.")
	if first.PublishedOrdinal != second.PublishedOrdinal || len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatal("trailing chunk split a single answer")
	}
}

// Text that arrives after a turn stopped early belongs below the marker the
// transcript shows there, not to the reply above it.
func TestGlideTrailingTextStaysBelowTheMarkerOfAStoppedTurn(t *testing.T) {
	const reply, trailing = "The app", " and the worker."
	for name, test := range map[string]struct {
		stop func(*testing.T, *DurableRelay)
		want []string
	}{
		"cancelled": {func(t *testing.T, r *DurableRelay) {
			rtMust(r.RecordCommandCompleted("ask-message", core.RelayCommandOutcomePrompt{StopReason: "cancelled"}))
		}, []string{reply, core.TurnInterruptedText, trailing}},
		"interrupted": {func(t *testing.T, r *DurableRelay) {
			rtMust(r.RecordCommandInterrupted("ask-message", core.OutcomeReasonRuntimeFailure, "bridge failed"))
		}, []string{reply, "Work interrupted: bridge failed", trailing}},
		"rejected": {func(t *testing.T, r *DurableRelay) {
			rtMust(r.RecordCommandRejected("ask-message", core.OutcomeReasonCommandFailed, "refused"))
		}, []string{reply, "refused", trailing}},
		"cancelled autonomous turn": {func(t *testing.T, r *DurableRelay) {
			finishPrompt(r, "ask-message")
			rtNoErr(r.openHarnessTurnIfAllowed())
			settledReplyWithID(t, r, nil, "Continuing")
			rtNoErr(r.settleHarnessTurn(nil, "cancelled"))
		}, []string{reply, core.HarnessTurnText, "Continuing", core.TurnInterruptedText, trailing}},
		"interrupted after a steer": {func(t *testing.T, r *DurableRelay) {
			submitRelay(r, "next-message", prompt("Name both."))
			submitRelay(r, "steer-message", core.RelayCommandSteer{ActivePromptID: "ask-message", QueuedPromptID: "next-message"})
			journalTestClaim(t, r)
			rtMust(r.RecordCommandCompleted("steer-message", core.RelayCommandOutcomeSteered{QueuedCommandID: "next-message"}))
			settledReplyWithID(t, r, nil, "Both")
			rtMust(r.RecordCommandInterrupted("ask-message", core.OutcomeReasonRuntimeFailure, "bridge failed"))
		}, []string{reply, "Both", "Work interrupted: bridge failed", trailing}},
		// The reply is still running, so its text stays in one message.
		"queued prompt rejected": {func(t *testing.T, r *DurableRelay) {
			submitRelay(r, "next-message", prompt("Name both."))
			rtMust(r.RecordCommandRejected("next-message", core.OutcomeReasonCommandFailed, "refused"))
		}, []string{reply + trailing, "refused"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := ratingRelay(t, t.TempDir())
			defer r.Shutdown()
			r.SetHarnessTurnPolicy(HarnessTurnPolicyDisabled)
			r.setAcpReady(true)
			journalTestSessionConfigured(t, r)
			submitRelay(r, "ask-message", prompt("What was built?"))
			journalTestClaim(t, r)
			settledReplyWithID(t, r, nil, reply)
			test.stop(t, r)
			settledReplyWithID(t, r, nil, trailing)
			rtNoErr(r.flushPendingTextChunk())
			var got []string
			for _, item := range reportingProjected(t, retainedEvents(r)).Transcript {
				switch body := item.Body.(type) {
				case core.TranscriptBodyAgent:
					got = append(got, core.MaterializedChunksText(body.Chunks))
				case core.TranscriptBodySystem:
					got = append(got, body.Text)
				default:
				}
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("transcript %q, want %q", got, test.want)
			}
		})
	}
}

func TestGlidePublishedMessageResumesAfterReadAndNewTurn(t *testing.T) {
	dir := t.TempDir()
	r := ratingRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "first-message", prompt("What was built?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), "The app.")
	finishPrompt(r, "first-message")
	first := checkRatedText(t, r, "The app.")
	submitRelay(r, "read-message", core.RelayCommandNotificationsRead{Through: first.ReadOrdinal()})
	if len(r.snapshot.NotificationStack.Entries) != 0 {
		t.Fatal("read did not clear the stack")
	}
	r.Shutdown()
	r = settledReopen(t, dir)
	defer r.Shutdown()
	r.verdictClient = &VerdictClient{}
	submitRelay(r, "second-message", prompt("Anything else?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), " The worker too.")
	finishPrompt(r, "second-message")
	checkRatedText(t, r, "The app. The worker too.")
	entries := r.snapshot.NotificationStack.Entries
	if len(entries) != 1 || entries[0].CompletedOrdinal != first.CompletedOrdinal || entries[0].PublishedOrdinal != first.PublishedOrdinal || entries[0].MessageRevision <= first.MessageRevision {
		t.Fatalf("resumed answer lost its dismissal identity: %+v", entries)
	}
}

func TestGlideFormFollowUpBeforeFirstMessageSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	r := ratingRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "first-prompt", prompt("Build the app."))
	journalTestClaim(t, r)
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "form", Message: "Build options"}})
	reply := "Build options\n\nWhen will it be ready?"
	journalTestRecord(t, r, core.RelayObservationElicitationResolved{ElicitationID: "form", Action: "accept", Reply: &reply})
	settledReplyWithID(t, r, settledID("estimate"), "At noon.")
	finishPrompt(r, "first-prompt")
	r.Shutdown()
	r = settledReopen(t, dir)
	defer r.Shutdown()
	r.verdictClient = &VerdictClient{}
	submitRelay(r, "next-prompt", prompt("Which package?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("package"), "The GUI.")
	finishPrompt(r, "next-prompt")
	for _, want := range []string{"Build the app.\n\nUser follow-up\nWhen will it be ready?", "Which package?"} {
		pending := takeMessage(t, r)
		if user, _ := pending.Evidence.Authorization.LatestExchange(); user != want {
			t.Fatalf("rating user = %q, want %q", user, want)
		}
		verdictApplyGlide(t, r, pending.Generation, messageScores(true, 2))
	}
}

func TestGlideAnswerLatchConfidentClosesAndReopens(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "question-1", prompt("Is there other work to do in parallel?"))
	journalTestClaim(t, r)

	// Below-floor reply stays open and does not card.
	settledReplyWithID(t, r, settledID("plan"), "Checking running lanes.")
	settledReplyWithID(t, r, settledID("ans1"), "Yes, #6945 and #7424 can run in parallel.")
	rtNoErr(r.flushPendingTextChunk())
	plan := takeMessage(t, r)
	verdictApplyGlide(t, r, plan.Generation, messageScoresAt(0.14, 0.30, 1))
	if len(r.snapshot.NotificationStack.Entries) != 0 {
		t.Fatalf("below-floor reply created entry: %+v", r.snapshot.NotificationStack.Entries)
	}
	if len(r.snapshot.MessageStream.AnswerLatches) != 0 {
		t.Fatalf("below-floor reply moved latch: %+v", r.snapshot.MessageStream.AnswerLatches)
	}

	// Confident answer (>= 0.85) cards and immediately closes the exchange.
	settledReplyWithID(t, r, settledID("prog1"), "Lane R finished.")
	rtNoErr(r.flushPendingTextChunk())
	ans1 := takeMessage(t, r)
	verdictApplyGlide(t, r, ans1.Generation, messageScoresAt(0.99, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 1 || !r.snapshot.NotificationStack.Entries[0].Relevance.Answer {
		t.Fatalf("first confident answer not carded: %+v", r.snapshot.NotificationStack.Entries)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || !latches[0].Closed {
		t.Fatalf("AnswerLatches = %+v, want single closed latch", latches)
	}

	// Subsequent low-importance progress update is suppressed even with high raw p(yes).
	settledReplyWithID(t, r, settledID("prog2"), "Major milestone landed.")
	rtNoErr(r.flushPendingTextChunk())
	prog1 := takeMessage(t, r)
	reason, applied, err := r.applyGlideAssessmentWithRating(prog1.Generation, messageScoresAt(0.95, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil {
		t.Fatalf("apply prog1: reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if applied.QuestionState != "closed" || applied.RawCutoff != 0.30 || applied.AppliedCutoff != 1.01 || applied.Answer {
		t.Fatalf("closed suppression metadata = %+v", applied)
	}
	if len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatalf("closed exchange admitted low-importance follow-up: %+v", r.snapshot.NotificationStack.Entries)
	}

	// High-importance (>= 3) follow-up still reaches Activity with Answer=false.
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "opt-form"}})
	prog2 := takeMessage(t, r)
	verdictApplyGlide(t, r, prog2.Generation, messageScoresAt(0.95, 0.30, 3))
	if len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatalf("high-importance milestone dropped: %+v", r.snapshot.NotificationStack.Entries)
	}
	if last := r.snapshot.NotificationStack.Entries[1]; last.Relevance.Answer || last.Relevance.Importance != 3 {
		t.Fatalf("milestone entry = %+v, want Answer=false Importance=3", last.Relevance)
	}

	// Option-only form click does NOT reopen the closed exchange.
	optAnswers := []core.TrustedUserAnswerField{{FieldLabel: "Continue?", SelectedOption: true, OptionLabel: settledID("Yes")}}
	journalTestRecord(t, r, core.RelayObservationElicitationResolved{ElicitationID: "opt-form", Action: "accept", Answers: &optAnswers})
	settledReplyWithID(t, r, settledID("prog3"), "Continuing.")
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "text-form"}})
	prog3 := takeMessage(t, r)
	verdictApplyGlide(t, r, prog3.Generation, messageScoresAt(0.95, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatalf("option-only form reopened closed exchange: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Typed free-text form follow-up DOES reopen the exchange.
	textAnswers := []core.TrustedUserAnswerField{{FieldLabel: "Follow-up", Value: "What about #6945?"}}
	journalTestRecord(t, r, core.RelayObservationElicitationResolved{ElicitationID: "text-form", Action: "accept", Answers: &textAnswers})
	settledReplyWithID(t, r, settledID("ans2"), "#6945 is on transfer 4.")
	finishPrompt(r, "question-1")
	ans2 := takeMessage(t, r)
	verdictApplyGlide(t, r, ans2.Generation, messageScoresAt(0.92, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 3 || !r.snapshot.NotificationStack.Entries[2].Relevance.Answer {
		t.Fatalf("typed form follow-up did not reopen exchange: %+v", r.snapshot.NotificationStack.Entries)
	}

	// New genuine user prompt also reopens the exchange.
	submitRelay(r, "question-2", prompt("Status of #7424?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("ans3"), "#7424 is ready for review.")
	finishPrompt(r, "question-2")
	ans3 := takeMessage(t, r)
	verdictApplyGlide(t, r, ans3.Generation, messageScoresAt(0.91, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 4 || !r.snapshot.NotificationStack.Entries[3].Relevance.Answer {
		t.Fatalf("new user prompt did not reopen exchange: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Generated attachment-only prompt does NOT reopen the closed exchange.
	imageOnly := core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{
			{Kind: acpschema.ContentBlockKindImage, Image: &acpschema.ImageContent{Data: "aW1hZ2U=", MimeType: "image/png"}},
		},
	}
	submitRelay(r, core.GeneratedPromptSessionMessageTurn.CommandID("peer-img"), imageOnly)
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("gen-img-reply"), "Noted.")
	finishPrompt(r, core.GeneratedPromptSessionMessageTurn.CommandID("peer-img"))
	genImg := takeMessage(t, r)
	verdictApplyGlide(t, r, genImg.Generation, messageScoresAt(0.95, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 4 {
		t.Fatalf("generated attachment-only prompt reopened closed exchange: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Human attachment-only prompt (no text) DOES reopen the closed exchange.
	submitRelay(r, "question-3-img", imageOnly)
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("ans4"), "The screenshot shows a lock timeout.")
	finishPrompt(r, "question-3-img")
	ans4 := takeMessage(t, r)
	verdictApplyGlide(t, r, ans4.Generation, messageScoresAt(0.93, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 5 || !r.snapshot.NotificationStack.Entries[4].Relevance.Answer {
		t.Fatalf("attachment-only prompt did not reopen exchange: %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchTentativeAllowsOneConfidentThenClosesAndReplays(t *testing.T) {
	dir := t.TempDir()
	r := ratingRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "question-1", prompt("Why did CI fail?"))
	journalTestClaim(t, r)

	// Tentative answer (0.30 <= p < 0.85) cards as #1 and raises cutoff to 0.85.
	settledReplyWithID(t, r, settledID("m1"), "Initial finding: lock timeout in worker.")
	settledReplyWithID(t, r, settledID("m2"), "Still digging into logs.")
	rtNoErr(r.flushPendingTextChunk())
	m1 := takeMessage(t, r)
	verdictApplyGlide(t, r, m1.Generation, messageScoresAt(0.45, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 1 || !r.snapshot.NotificationStack.Entries[0].Relevance.Answer {
		t.Fatalf("tentative answer not carded: %+v", r.snapshot.NotificationStack.Entries)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Tentative != "agent:m1" || latches[0].Closed {
		t.Fatalf("unexpected latch after tentative: %+v", latches)
	}

	// Second weak reply (0.70 < 0.85) is suppressed while Tentative.
	settledReplyWithID(t, r, settledID("m3"), "Root cause confirmed: leaked mutex in relay.")
	rtNoErr(r.flushPendingTextChunk())
	m2 := takeMessage(t, r)
	reason, applied, err := r.applyGlideAssessmentWithRating(m2.Generation, messageScoresAt(0.70, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil {
		t.Fatalf("apply m2: reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if applied.QuestionState != "tentative" || applied.AppliedCutoff != 0.85 || applied.Answer {
		t.Fatalf("tentative suppression = %+v", applied)
	}
	if len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatalf("second weak reply carded in tentative state: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Confident answer (>= 0.85) cards as #2 and closes the exchange.
	settledReplyWithID(t, r, settledID("m4"), "Committed the fix.")
	rtNoErr(r.flushPendingTextChunk())
	m3 := takeMessage(t, r)
	verdictApplyGlide(t, r, m3.Generation, messageScoresAt(0.90, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 || !r.snapshot.NotificationStack.Entries[1].Relevance.Answer {
		t.Fatalf("confident follow-up answer not carded: %+v", r.snapshot.NotificationStack.Entries)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || !latches[0].Closed || latches[0].Tentative != "" {
		t.Fatalf("AnswerLatches after confident answer = %+v, want closed with empty tentative", latches)
	}

	// Third reply is suppressed even at 0.99.
	finishPrompt(r, "question-1")
	m4 := takeMessage(t, r)
	verdictApplyGlide(t, r, m4.Generation, messageScoresAt(0.99, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatalf("closed exchange admitted third card: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Checkpoint encode/decode, genesis-to-HEAD event replay, and restart all
	// preserve the closed latch state identically.
	fields, err := r.liveSyncFields()
	if err != nil {
		t.Fatal(err)
	}
	cp, err := core.CheckpointDecode(fields.AssessmentState)
	if err != nil || cp.MessageStream == nil || len(cp.MessageStream.AnswerLatches) != 1 || !cp.MessageStream.AnswerLatches[0].Closed || cp.MessageStream.AnswerLatches[0].Tentative != "" {
		t.Fatalf("checkpoint lost latch state: cp=%+v err=%v", cp.MessageStream, err)
	}
	events, err := r.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil || len(events) == 0 {
		t.Fatalf("EventsAfter: len=%d err=%v", len(events), err)
	}
	replayed := core.NewRelaySnapshot(r.snapshot.SessionID)
	for i := range events {
		if err := core.ApplyRelayEvent(&replayed, &events[i]); err != nil {
			t.Fatalf("ApplyRelayEvent[%d] ordinal=%d: %v", i, events[i].Ordinal, err)
		}
		replayed.LatestOrdinal = events[i].Ordinal
		replayed.LatestDigest = events[i].Digest
	}
	if replayed.MessageStream == nil || !reflect.DeepEqual(replayed.MessageStream.AnswerLatches, r.snapshot.MessageStream.AnswerLatches) {
		t.Fatalf("genesis replay latches = %+v, want %+v", replayed.MessageStream, r.snapshot.MessageStream.AnswerLatches)
	}
	if !reflect.DeepEqual(replayed.NotificationStack.Entries, r.snapshot.NotificationStack.Entries) {
		t.Fatalf("genesis replay notifications = %+v, want %+v", replayed.NotificationStack.Entries, r.snapshot.NotificationStack.Entries)
	}
	r.Shutdown()
	settledRemoveState(t, dir)
	r = ratingRelay(t, dir)
	defer r.Shutdown()
	if r.snapshot.MessageStream == nil || len(r.snapshot.MessageStream.AnswerLatches) != 1 || !r.snapshot.MessageStream.AnswerLatches[0].Closed || r.snapshot.MessageStream.AnswerLatches[0].Tentative != "" {
		t.Fatalf("reopened relay lost latch state: %+v", r.snapshot.MessageStream)
	}
	settledReplyWithID(t, r, settledID("m5"), "Pushed to master.")
	settledReplyWithID(t, r, settledID("m6"), "Waiting on CI.")
	rtNoErr(r.flushPendingTextChunk())
	m5 := takeMessage(t, r)
	verdictApplyGlide(t, r, m5.Generation, messageScoresAt(0.99, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatalf("replayed closed exchange admitted card: %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchOutOfOrderEnforcesTwoCardLimit(t *testing.T) {
	t.Run("reverse_confident_burst_emits_one_card", func(t *testing.T) {
		r := ratingRelay(t, t.TempDir())
		defer r.Shutdown()
		r.setAcpReady(true)
		journalTestSessionConfigured(t, r)
		submitRelay(r, "question-1", prompt("How is progress coming?"))
		journalTestClaim(t, r)

		settledReplyWithID(t, r, settledID("a"), "First reply.")
		settledReplyWithID(t, r, settledID("b"), "Second reply.")
		settledReplyWithID(t, r, settledID("c"), "Third reply.")
		finishPrompt(r, "question-1")
		msgA := takeMessage(t, r)
		msgB := takeMessage(t, r)
		msgC := takeMessage(t, r)

		// Verdicts arrive newest-first; only the first confident verdict cards.
		verdictApplyGlide(t, r, msgC.Generation, messageScoresAt(0.95, 0.30, 2))
		for _, earlier := range []PendingRepliedVerdict{msgB, msgA} {
			reason, applied, err := r.applyGlideAssessmentWithRating(earlier.Generation, messageScoresAt(0.95, 0.30, 2))
			if err != nil || reason != "rating_only" || applied == nil {
				t.Fatalf("apply earlier: reason=%q applied=%+v err=%v", reason, applied, err)
			}
			if applied.QuestionState != "closed" || applied.AppliedCutoff != 1.01 || applied.Answer {
				t.Fatalf("reverse-order verdict bypassed closed latch: %+v", applied)
			}
		}
		if len(r.snapshot.NotificationStack.Entries) != 1 {
			t.Fatalf("reverse-order burst emitted %d cards, want 1: %+v", len(r.snapshot.NotificationStack.Entries), r.snapshot.NotificationStack.Entries)
		}
	})

	t.Run("weak_later_still_allows_earlier_confident_then_closes", func(t *testing.T) {
		r := ratingRelay(t, t.TempDir())
		defer r.Shutdown()
		r.setAcpReady(true)
		journalTestSessionConfigured(t, r)
		submitRelay(r, "question-1", prompt("Why did CI fail?"))
		journalTestClaim(t, r)

		settledReplyWithID(t, r, settledID("a"), "Root cause is the lock timeout.")
		settledReplyWithID(t, r, settledID("b"), "Partial update.")
		settledReplyWithID(t, r, settledID("c"), "Another weak update.")
		settledReplyWithID(t, r, settledID("d"), "Late recap.")
		finishPrompt(r, "question-1")
		msgA := takeMessage(t, r)
		msgB := takeMessage(t, r)
		msgC := takeMessage(t, r)
		msgD := takeMessage(t, r)

		// Weak reply B finishes first (Tentative, card #1).
		verdictApplyGlide(t, r, msgB.Generation, messageScoresAt(0.45, 0.30, 2))
		// Weak reply C is suppressed while Tentative.
		verdictApplyGlide(t, r, msgC.Generation, messageScoresAt(0.50, 0.30, 2))
		// Strong earlier answer A finishes next (>= 0.85): passes Tentative (card #2) and closes.
		verdictApplyGlide(t, r, msgA.Generation, messageScoresAt(0.95, 0.30, 2))
		// Fourth reply D is suppressed even at 0.99.
		verdictApplyGlide(t, r, msgD.Generation, messageScoresAt(0.99, 0.30, 2))
		if len(r.snapshot.NotificationStack.Entries) != 2 {
			t.Fatalf("expected exactly 2 cards (tentative + confident), got %+v", r.snapshot.NotificationStack.Entries)
		}
	})
}

func TestGlideAnswerLatchPriorExchangeRetainsClosedAndPrunes(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "question-1", prompt("First question?"))
	journalTestClaim(t, r)

	settledReplyWithID(t, r, settledID("a"), "Direct answer to q1.")
	settledReplyWithID(t, r, settledID("b"), "Follow-up 1 on q1.")
	settledReplyWithID(t, r, settledID("c"), "Follow-up 2 on q1.")
	finishPrompt(r, "question-1")
	msgA := takeMessage(t, r)
	msgB := takeMessage(t, r)
	msgC := takeMessage(t, r)

	// msgA closes question-1 while msgB and msgC are still pending.
	verdictApplyGlide(t, r, msgA.Generation, messageScoresAt(0.95, 0.30, 2))
	// question-2 starts before msgB and msgC settle; question-1's closed latch must stay retained.
	submitRelay(r, "question-2", prompt("Second question?"))
	journalTestClaim(t, r)
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 2 || !latches[0].Closed || latches[1].Closed {
		t.Fatalf("expected [closed q1, open q2], got %+v", latches)
	}

	// Delayed verdicts for msgB and msgC stay suppressed by question-1's closed latch.
	for _, stale := range []PendingRepliedVerdict{msgB, msgC} {
		reason, applied, err := r.applyGlideAssessmentWithRating(stale.Generation, messageScoresAt(0.99, 0.30, 2))
		if err != nil || reason != "rating_only" || applied == nil {
			t.Fatalf("apply delayed q1 reply: reason=%q applied=%+v err=%v", reason, applied, err)
		}
		if applied.QuestionState != "closed" || applied.AppliedCutoff != 1.01 || applied.Answer {
			t.Fatalf("delayed q1 reply bypassed closed latch: %+v", applied)
		}
	}
	// Once all pending q1 ratings settle, q1's latch is pruned automatically.
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Closed {
		t.Fatalf("expected pruned single open q2 latch, got %+v", latches)
	}

	// Open prior exchange with multiple delayed replies also enforces its own 1-confident cap without closing question-3.
	settledReplyWithID(t, r, settledID("d1"), "Answer to q2.")
	settledReplyWithID(t, r, settledID("d2"), "Second reply to q2.")
	finishPrompt(r, "question-2")
	msgD1 := takeMessage(t, r)
	msgD2 := takeMessage(t, r)
	submitRelay(r, "question-3", prompt("Third question?"))
	journalTestClaim(t, r)

	verdictApplyGlide(t, r, msgD1.Generation, messageScoresAt(0.94, 0.30, 2))
	reason, applied, err := r.applyGlideAssessmentWithRating(msgD2.Generation, messageScoresAt(0.96, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil || applied.QuestionState != "closed" || applied.Answer {
		t.Fatalf("second delayed q2 reply not suppressed: reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Closed {
		t.Fatalf("q2 delayed replies contaminated q3 latch: %+v", latches)
	}
	settledReplyWithID(t, r, settledID("e"), "Answer to q3.")
	finishPrompt(r, "question-3")
	msgE := takeMessage(t, r)
	verdictApplyGlide(t, r, msgE.Generation, messageScoresAt(0.92, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 3 || !r.snapshot.NotificationStack.Entries[2].Relevance.Answer {
		t.Fatalf("expected 3 Answer cards (q1, q2, q3), got %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchResumedNamedAnswerDoesNotCloseNewExchange(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)
	submitRelay(r, "question-1", prompt("What was built?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), "The app.")
	finishPrompt(r, "question-1")
	first := takeMessage(t, r)
	verdictApplyGlide(t, r, first.Generation, messageScoresAt(0.98, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatalf("q1 answer not carded: %+v", r.snapshot.NotificationStack.Entries)
	}

	// Start question-2, then resume the named item from question-1 before answering question-2.
	submitRelay(r, "question-2", prompt("Anything else?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), " Plus docs.")
	settledReplyWithID(t, r, settledID("q2ans"), "The worker was built too.")
	finishPrompt(r, "question-2")

	resumed := takeMessage(t, r)
	reason, applied, err := r.applyGlideAssessmentWithRating(resumed.Generation, messageScoresAt(0.96, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil || applied.QuestionState != "resumed_answer" {
		t.Fatalf("resumed item policy = reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Closed || latches[0].Tentative != "" {
		t.Fatalf("resumed prior-exchange Answer card closed question-2: %+v", latches)
	}

	q2Ans := takeMessage(t, r)
	verdictApplyGlide(t, r, q2Ans.Generation, messageScoresAt(0.92, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 || !r.snapshot.NotificationStack.Entries[1].Relevance.Answer {
		t.Fatalf("distinct answer to question-2 lost its card: %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchResumedOrdinaryItemPromotedInNewExchangeClosesIt(t *testing.T) {
	r := ratingRelay(t, t.TempDir())
	defer r.Shutdown()
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)

	// Q1: named item "build" starts as an ordinary non-answer; "q1ans" closes Q1.
	submitRelay(r, "question-1", prompt("Did the build start?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), "Running build.")
	settledReplyWithID(t, r, settledID("q1ans"), "Yes, build started.")
	finishPrompt(r, "question-1")
	buildQ1 := takeMessage(t, r)
	verdictApplyGlide(t, r, buildQ1.Generation, messageScoresAt(0.10, 0.30, 1))
	q1Ans := takeMessage(t, r)
	verdictApplyGlide(t, r, q1Ans.Generation, messageScoresAt(0.96, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 1 {
		t.Fatalf("expected only q1ans carded, got %+v", r.snapshot.NotificationStack.Entries)
	}

	// Q2: prior ordinary item "build" resumes and earns a Tentative Answer card in Q2,
	// then firms up with a confident revision in Q2; it must close Q2.
	submitRelay(r, "question-2", prompt("Why did it fail?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("build"), " Initial hint: token rejected.")
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "pause-1"}})
	buildTentative := takeMessage(t, r)
	verdictApplyGlide(t, r, buildTentative.Generation, messageScoresAt(0.45, 0.30, 2))
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Tentative != "agent:build" || latches[0].Closed {
		t.Fatalf("expected Q2 latch tentative on agent:build, got %+v", latches)
	}

	settledReplyWithID(t, r, settledID("build"), " Confirmed root cause: expired token.")
	settledReplyWithID(t, r, settledID("q2extra"), "Additional confident recap.")
	finishPrompt(r, "question-2")
	buildConfident := takeMessage(t, r)
	verdictApplyGlide(t, r, buildConfident.Generation, messageScoresAt(0.96, 0.30, 2))
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || !latches[0].Closed || latches[0].Tentative != "" {
		t.Fatalf("confident revision of Q2 tentative item did not close Q2: %+v", latches)
	}

	q2Extra := takeMessage(t, r)
	reason, applied, err := r.applyGlideAssessmentWithRating(q2Extra.Generation, messageScoresAt(0.98, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil || applied.QuestionState != "closed" || applied.Answer {
		t.Fatalf("reply after Q2 closed was not suppressed: reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if len(r.snapshot.NotificationStack.Entries) != 2 {
		t.Fatalf("expected 2 cards total (q1ans + build), got %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchDelayedPriorTentativeDoesNotCloseNewExchange(t *testing.T) {
	dir := t.TempDir()
	r := ratingRelay(t, dir)
	r.setAcpReady(true)
	journalTestSessionConfigured(t, r)

	// Q1 streams named item "m1" whose rating stays pending until after Q2 begins.
	submitRelay(r, "question-1", prompt("First question?"))
	journalTestClaim(t, r)
	settledReplyWithID(t, r, settledID("m1"), "Initial hint for Q1.")
	finishPrompt(r, "question-1")
	m1Q1 := takeMessage(t, r)

	submitRelay(r, "question-2", prompt("Second question?"))
	journalTestClaim(t, r)
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 2 {
		t.Fatalf("expected [q1, q2] latches while m1 pending, got %+v", latches)
	}

	// Delayed Q1 tentative promotion settles on Q1's latch, not Q2's, and prunes Q1.
	verdictApplyGlide(t, r, m1Q1.Generation, messageScoresAt(0.45, 0.30, 2))
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Tentative != "" || latches[0].Closed {
		t.Fatalf("delayed Q1 tentative contaminated Q2 latch: %+v", latches)
	}

	// Restart while Q2 is open, then resume "m1" in Q2 with a confident score:
	// it must NOT close Q2.
	r.Shutdown()
	settledRemoveState(t, dir)
	r = ratingRelay(t, dir)
	defer r.Shutdown()
	if !r.snapshot.PublishedRatings["agent:m1"].Answer {
		t.Fatalf("restarted relay lost agent:m1 answer state: %+v", r.snapshot.PublishedRatings)
	}
	settledReplyWithID(t, r, settledID("m1"), " More context on Q1.")
	settledReplyWithID(t, r, settledID("q2ans"), "Direct answer to Q2.")
	journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "flush-q2"}})

	m1Resumed := takeMessage(t, r)
	reason, applied, err := r.applyGlideAssessmentWithRating(m1Resumed.Generation, messageScoresAt(0.96, 0.30, 2))
	if err != nil || reason != "rating_only" || applied == nil || applied.QuestionState != "resumed_answer" {
		t.Fatalf("resumed delayed-tentative item policy = reason=%q applied=%+v err=%v", reason, applied, err)
	}
	if latches := r.snapshot.MessageStream.AnswerLatches; len(latches) != 1 || latches[0].Tentative != "" || latches[0].Closed {
		t.Fatalf("resumed Q1 tentative item closed Q2: %+v", latches)
	}

	q2Ans := takeMessage(t, r)
	verdictApplyGlide(t, r, q2Ans.Generation, messageScoresAt(0.92, 0.30, 2))
	if len(r.snapshot.NotificationStack.Entries) != 2 || !r.snapshot.NotificationStack.Entries[1].Relevance.Answer {
		t.Fatalf("Q2 answer lost its card: %+v", r.snapshot.NotificationStack.Entries)
	}
}

func TestGlideAnswerLatchDecisionLogRecordsAppliedCutoff(t *testing.T) {
	logDir := t.TempDir()
	log, err := core.DecisionLogOpen(logDir)
	if err != nil {
		t.Fatal(err)
	}
	client := VerdictClient{log: &log}
	diag := log.Start("latch-diag", "activity", "Rate the assistant message", "User question and recent replies.")
	attempt := client.newAttempt(&diag, "latch-diag", 42, core.TurnPhaseMessage)
	diag.Update(nil, verdictTechnical(jsonvalue.Object{
		{Key: "answer", Value: true},
		{Key: "importance", Value: 2},
	}))
	attempt.recordAppliedRating(core.MessageRatingPolicyResult{
		QuestionState: "closed",
		RawCutoff:     0.30,
		AppliedCutoff: 1.01,
		Answer:        false,
	})
	attempt.finish("applied", "rating_only")
	log.Close()

	page, err := core.JevRead(logDir, "latch-diag", nil)
	if err != nil || len(page.Decisions) != 1 {
		t.Fatalf("JevRead page: %+v err=%v", page, err)
	}
	id := page.Decisions[0].ID
	detail, err := core.JevRead(logDir, "latch-diag", &id)
	if err != nil {
		t.Fatal(err)
	}
	tech, err := jsonvalue.Parse(detail.Decisions[0].Technical)
	if err != nil {
		t.Fatal(err)
	}
	obj := tech.(jsonvalue.Object)
	if got, _ := obj.Get("question_state"); got != "closed" {
		t.Fatalf("question_state = %v, want closed", got)
	}
	if got, _ := obj.Get("raw_answer_cutoff"); got != 0.30 {
		t.Fatalf("raw_answer_cutoff = %v, want 0.30", got)
	}
	if got, _ := obj.Get("applied_answer_cutoff"); got != 1.01 {
		t.Fatalf("applied_answer_cutoff = %v, want 1.01", got)
	}
	if got, _ := obj.Get("answer"); got != false {
		t.Fatalf("answer = %v, want false", got)
	}
}

func TestGlideResumedReplyAfterForm(t *testing.T) {
	for _, count := range []int{1, 32} {
		t.Run(fmt.Sprintf("%d intervening replies", count), func(t *testing.T) {
			r := ratingRelay(t, t.TempDir())
			defer r.Shutdown()
			r.setAcpReady(true)
			journalTestSessionConfigured(t, r)
			submitRelay(r, "first-turn", prompt("Fix it."))
			journalTestClaim(t, r)
			journalTestRecord(t, r, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "form"}})
			settledAnswerElicitation(t, r)
			settledReplyWithID(t, r, settledID("A"), "Shall I ")
			for i := range count {
				settledReplyWithID(t, r, settledID(fmt.Sprintf("B%d", i)), "Report.")
			}
			settledReplyWithID(t, r, settledID("A"), "commit?")
			finishPrompt(r, "first-turn")
			verdictPrepare(t, r)
			evidence := verdictPending(t, r).Evidence
			if evidence.AssistantTextTail != "Shall I commit?" {
				t.Errorf("post-form tail = %q", evidence.AssistantTextTail)
			}
			if ids := core.Build(evidence.Authorization).MessageIDs; !slices.Contains(ids, "A") {
				t.Errorf("locator omitted resumed question: %q", ids)
			}
		})
	}
}

// decisionCardFixture drives one turn that opens, withdraws and has answered
// Decision Cards through the real relay paths, then ends with a prose reply.
type decisionCardFixture struct {
	t        *testing.T
	dir      string
	relay    *DurableRelay
	endpoint *SubagentEndpoint
	turn     string
}

func newDecisionCardFixture(t *testing.T) *decisionCardFixture {
	t.Helper()
	f := &decisionCardFixture{t: t, dir: t.TempDir(), turn: "question-turn"}
	f.relay = settledClaudeRelay(t, f.dir)
	t.Cleanup(func() { f.relay.Shutdown() })
	f.relay.setAcpReady(true)
	submitRelay(f.relay, f.turn, prompt("Check results"))
	journalTestClaim(t, f.relay)
	endpoint, err := SubagentEndpointOpen(f.dir)
	subagentsMust(t, err)
	f.endpoint = endpoint
	return f
}

func (f *decisionCardFixture) enqueue(key string, action core.SubagentToolAction) {
	f.t.Helper()
	_, err := f.endpoint.enqueue(core.SubagentToolRequest{RequestID: key, OriginatingCommandID: &f.turn, Action: action})
	subagentsMust(f.t, err)
}

func (f *decisionCardFixture) result(key, message string) {
	f.t.Helper()
	_, err := f.relay.completeSubagentRequest(f.endpoint, core.SubagentToolResult{RequestID: key, Message: message})
	subagentsMust(f.t, err)
}

func (f *decisionCardFixture) complete(key string, action core.SubagentToolAction, message string) {
	f.t.Helper()
	f.enqueue(key, action)
	f.result(key, message)
}

func (f *decisionCardFixture) propose(key, card string, review bool) {
	f.t.Helper()
	f.complete(key, core.SubagentToolActionProposeDecision{Proposal: core.DecisionProposalInput{ReviewCheckin: review}},
		fmt.Sprintf(`{"decision_id":%q,"status":"open"}`, card))
}

// answer submits the person's answer to a card. Draining delivers it to the
// agent. Without a drain the answer only has to be accepted, and it does not
// wake the agent, as when the operator interrupted the session: a waking
// answer to an idle session starts a turn that consumes the verdict.
func (f *decisionCardFixture) answer(card string, drain bool) {
	f.t.Helper()
	event := core.DecisionResponseMailboxEvent(core.DecisionCard{DecisionID: card}, core.DecisionResponseKindDismiss, "", "", 1)
	event.Wake = drain
	submitRelay(f.relay, "answer-"+card, core.RelayCommandDeliverMailboxEvent{Event: event})
	if drain {
		_, count := drainMailboxForTest(f.t, f.relay, "answer-drain-"+card)
		rtEqual(f.t, count, 1)
	}
}

// churn leaves the relay's delivered-key window as it is once more than
// RelayRetryIDRetention newer mailbox events were delivered: the oldest keys,
// including the card's answer, are gone. It seeds that state because
// delivering the events one by one takes a journal commit each.
func (f *decisionCardFixture) churn(answerKey string) {
	f.t.Helper()
	delivered := f.relay.snapshot.DeliveredMailboxEventKeys
	oldest, ok := delivered[answerKey]
	if !ok {
		f.t.Fatalf("%s was never delivered", answerKey)
	}
	for i := range core.RelayRetryIDRetention {
		delivered[fmt.Sprintf("churn-event-%d", i)] = oldest + 1 + uint64(i)
	}
	for key, ordinal := range delivered {
		if ordinal <= oldest {
			delete(delivered, key)
		}
	}
	if _, known := delivered[answerKey]; known || len(delivered) != core.RelayRetryIDRetention {
		f.t.Fatalf("the window holds %d keys and %s: %v", len(delivered), answerKey, known)
	}
}

// ask ends the turn with a prose question and applies Jev's verdict.
// afterFinish runs once the turn has physically ended, before the verdict.
func (f *decisionCardFixture) ask(turn string, failure bool, afterFinish func()) {
	f.t.Helper()
	settledReply(f.t, f.relay, "Which target?")
	finishPrompt(f.relay, turn)
	if afterFinish != nil {
		afterFinish()
	}
	verdictPrepare(f.t, f.relay)
	glide := verdictParse(f.t, verdictSample(f.t, "finished"))
	if failure {
		glide.Failure.Probabilities.None, glide.Failure.Probabilities.Other = 0, 1
	} else {
		glide.Input.Probabilities.None, glide.Input.Probabilities.Required = 0, 1
	}
	verdictApplyGlide(f.t, f.relay, verdictPending(f.t, f.relay).Generation, glide)
}

// check expects the turn to wait for the person, with its question either
// carried by the card or published as a request and an alert.
func (f *decisionCardFixture) check(turn string, carried bool) {
	f.t.Helper()
	a := verdictAssessment(f.t, f.relay)
	if a.TurnID != turn || a.Status != core.StatusAssessed || a.Action == nil || *a.Action != core.AssessmentActionAwaitInput {
		f.t.Fatalf("expected assessed input for %s: %+v", turn, a)
	}
	outcome := core.MaterializedTurnOutcome{CommandID: turn, CompletedOrdinal: a.CompletedOrdinal}
	if !outcome.RequiresInput(&a) {
		f.t.Fatalf("the turn does not require input: %+v", a)
	}
	stack := f.relay.snapshot.NotificationStack.Entries
	request := f.relay.snapshot.Request
	if carried {
		if a.Attention == nil || *a.Attention != core.AssessmentAttentionDecisionCard || request != nil || len(stack) != 0 ||
			f.relay.questionLocatorRequest(a.Revision) != nil {
			f.t.Fatalf("expected card only, got attention %v request %+v stack %+v", a.Attention, request, stack)
		}
	} else if a.Attention != nil || request == nil || request.Question.TurnID != turn || len(stack) != 1 ||
		stack[0].Kind != core.NotificationKindNeedsInput || stack[0].CompletedOrdinal != a.CompletedOrdinal {
		f.t.Fatalf("expected prose question for %s, got attention %v request %+v stack %+v", turn, a.Attention, request, stack)
	}
}

// A turn's open ordinary Decision Card carries its prose question (#1915);
// review check-ins, withdrawn or answered cards, failures, results that
// belong to another turn and later turns still publish it.
func TestGlideDecisionCardQuestion(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		review, withdraw, second, answer, failure   bool
		churn, answerFirst, lateAnswer, earlierTurn bool
		laterCard, lateTurnAnswer, carried          bool
	}{
		{name: "open", carried: true},
		{name: "review", review: true},
		{name: "withdrawn", withdraw: true},
		{name: "one remains", withdraw: true, second: true, carried: true},
		{name: "answered", answer: true},
		{name: "answered before more than the retained mailbox keys", answer: true, churn: true},
		{name: "answer before its proposal result", answer: true, answerFirst: true},
		{name: "answer after the turn ended", lateAnswer: true, carried: true},
		{name: "result from an earlier turn", earlierTurn: true},
		{name: "result from an earlier turn beside the later turn's own card", earlierTurn: true, laterCard: true, carried: true},
		{name: "failure", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDecisionCardFixture(t)
			if tc.earlierTurn {
				// The daemon's result for a card the first turn proposed arrives
				// while a later turn runs, and says nothing about that turn.
				f.enqueue("proposal", core.SubagentToolActionProposeDecision{})
				finishPrompt(f.relay, f.turn)
				submitRelay(f.relay, "later-turn", prompt("Next task"))
				journalTestClaim(t, f.relay)
				if tc.laterCard {
					f.turn = "later-turn"
					f.propose("later-proposal", "two", false)
				}
				f.result("proposal", `{"decision_id":"one","status":"open"}`)
				f.ask("later-turn", false, nil)
				f.check("later-turn", tc.carried)
				return
			}
			if tc.answerFirst {
				f.answer("one", true)
			}
			f.propose("proposal", "one", tc.review)
			if tc.second {
				f.propose("proposal-two", "two", false)
			}
			if tc.withdraw {
				f.complete("withdraw", core.SubagentToolActionWithdrawDecision{DecisionID: "one"}, `{"status":"withdrawn"}`)
			}
			if tc.answer && !tc.answerFirst {
				f.answer("one", true)
			}
			if tc.churn {
				f.churn(core.DecisionResponseMailboxKey("one"))
			}
			var afterFinish func()
			if tc.lateAnswer {
				// The answer lands after the turn ended, before Jev's verdict:
				// the card carried the question, so there is nothing to publish.
				afterFinish = func() { f.answer("one", false) }
			}
			f.ask(f.turn, tc.failure, afterFinish)
			f.check(f.turn, tc.carried)
			if tc.name == "open" {
				submitRelay(f.relay, "later-turn", prompt("Next task"))
				journalTestClaim(t, f.relay)
				f.ask("later-turn", false, nil)
				f.check("later-turn", false)
			} else if tc.carried {
				f.relay.Shutdown()
				f.relay = settledReopen(t, f.dir)
				f.check(f.turn, true)
			}
		})
	}
}

// The card-carried question keeps its place when the leftover-process
// judgment is restored after a restart, or refreshed for changed processes.
func TestGlideDecisionCardQuestionSurvivesBackgroundJudgment(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed processes %v", changed), func(t *testing.T) {
			f := newDecisionCardFixture(t)
			verdictSetAirTasks(t, f.relay, []AirTaskFixture{settledTask("srv")})
			f.propose("proposal", "one", false)
			answer := verdictParse(t, verdictWithBackground(t, verdictSample(t, "finished"), 0, 1, 0))
			answer.Input.Probabilities.None, answer.Input.Probabilities.Required = 0, 1
			settledReply(t, f.relay, "Which target?")
			finishPrompt(f.relay, f.turn)
			verdictPrepare(t, f.relay)
			verdictApplyGlide(t, f.relay, verdictPending(t, f.relay).Generation, answer)
			f.check(f.turn, true)

			f.relay.Shutdown()
			f.relay = settledReopen(t, f.dir)
			tasks := []AirTaskFixture{settledTask("srv")}
			if changed {
				tasks = append(tasks, settledTask("other"))
			}
			verdictSetAirTasks(t, f.relay, tasks)
			verdictPrepare(t, f.relay)
			if changed {
				verdictApplyGlide(t, f.relay, verdictPending(t, f.relay).Generation, answer)
			} else {
				verdictNonePending(t, f.relay)
			}
			if needed := f.relay.ActivityFacts().BackgroundNeeded; needed == nil || *needed {
				t.Fatalf("background needed = %v, want a stored judgment that the process is not needed", needed)
			}
			f.check(f.turn, true)
		})
	}
}
