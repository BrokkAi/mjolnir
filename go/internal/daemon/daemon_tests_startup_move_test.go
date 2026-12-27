// Port of the tests of mj-daemon/src/daemon/tests.rs at 16064-17249 (dmn-t):
// startup delivery against Move sealing, durable Move recovery, oversized
// and image startup prompts, cancelled and failed Moves, uncertain delivery
// and the failed-Move notice, with the helper `startup_image_draft`
// (`retained_startup_test_move` is `retainedStartupTestMove` in
// daemon_tests_support_test.go).

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"

	schema "github.com/BrokkAi/acp-go/schema"
)

// startupImageDraft is `startup_image_draft`.
func startupImageDraft(t *testing.T, label string, reference core.AttachmentRef) string {
	t.Helper()
	text := label + "[image 1]"
	encoded, err := core.SerdeJSON(map[string]any{
		"text": text,
		"images": []any{map[string]any{
			"range":  map[string]any{"start": len(label), "end": len(text)},
			"number": 1,
			"image":  map[string]any{"mime_type": reference.MimeType, "reference": reference},
		}},
		"retained_metadata": map[string]any{"revision": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return core.ChatDraftPrefix + string(encoded)
}

// startupTestJSONValue is a `serde_json::Value`: v encoded and decoded again,
// with numbers kept as written.
func startupTestJSONValue(t *testing.T, v any) any {
	t.Helper()
	encoded, err := core.SerdeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	return startupTestParseJSON(t, string(encoded))
}

// startupTestParseJSON is `serde_json::from_str::<Value>(text).unwrap()`.
func startupTestParseJSON(t *testing.T, text string) any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	return value
}

// startupTestDraftEnvelope is `serde_json::from_str(draft.strip_prefix(CHAT_DRAFT_PREFIX).unwrap())`.
func startupTestDraftEnvelope(t *testing.T, draft string) map[string]any {
	t.Helper()
	body, found := strings.CutPrefix(draft, core.ChatDraftPrefix)
	if !found {
		t.Fatalf("draft %q has no chat draft prefix", draft)
	}
	envelope, ok := startupTestParseJSON(t, body).(map[string]any)
	if !ok {
		t.Fatalf("draft %q is not an object", draft)
	}
	return envelope
}

// startupTestTextBlock is `ContentBlock::Text(TextContent::new(text))`.
func startupTestTextBlock(text string) schema.ContentBlock {
	return schema.ContentBlock{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}
}

// startupTestImageBlock is `reference.content_block()`: the attachment's
// image block in the prompt schema (the attachment package builds the
// unstable-schema type, which the daemon converts the same way).
func startupTestImageBlock(t *testing.T, reference core.AttachmentRef) schema.ContentBlock {
	t.Helper()
	encoded, err := json.Marshal(reference.ContentBlock())
	if err != nil {
		t.Fatal(err)
	}
	var block schema.ContentBlock
	if err := json.Unmarshal(encoded, &block); err != nil {
		t.Fatal(err)
	}
	return block
}

// startupTestPublish is `manager.publisher.publish(id, view).await.unwrap()`.
func startupTestPublish(t *testing.T, manager *testRemoteManager, id string, view client.ManagedSessionView) {
	t.Helper()
	if err := manager.publisher.Publish(t.Context(), id, view); err != nil {
		t.Fatalf("publish the session view: %v", err)
	}
}

// startupTestQueue is `TerminalOperations::terminal_queue_startup_prompt(..).await.unwrap()`.
func startupTestQueue(t *testing.T, state *RuntimeState, action client.StartupPromptRequest) {
	t.Helper()
	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", action); err != nil {
		t.Fatalf("queue the startup prompt %q: %v", action.CommandID, err)
	}
}

// startupTestAccept is `reply.send(Ok(ordinal)).unwrap()`.
func startupTestAccept(reply *async.OneshotSender[sessionruntime.ClientSubmitReply], ordinal uint64) {
	reply.Send(sessionruntime.ClientSubmitReply{Ordinal: ordinal})
}

// startupTestNotifiedWithin is `timeout(d, notify.notified()).await.is_ok()`.
func startupTestNotifiedWithin(t *testing.T, notify *async.Notify, d time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	return notify.Notified(ctx) == nil
}

// startupTestRecvSubmit is `timeout(d, manager.requests.recv()).await` for a
// request that must be a submitted command.
func startupTestRecvSubmit(t *testing.T, manager *testRemoteManager, d time.Duration, what string) sessionruntime.RemoteSessionRequestSubmit {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	request, ok := manager.requests.Recv(ctx)
	if !ok {
		t.Fatalf("no request arrived: %s", what)
	}
	submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatalf("expected a submitted command (%s), got %T", what, request)
	}
	return submit
}

// startupTestWaitUntil polls condition every 10 ms for up to timeout, as the Rust
// tests' `timeout(.., loop { .. sleep(10ms) })` do.
func startupTestWaitUntil(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startupTestDeliveries is `load_startup_deliveries().unwrap()`.
func startupTestDeliveries(t *testing.T) []store.StartupDelivery {
	t.Helper()
	deliveries, err := store.LoadStartupDeliveries()
	if err != nil {
		t.Fatal(err)
	}
	return deliveries
}

// startupTestOutcomes is `startup_prompt_outcomes(session, ids).unwrap()`.
func startupTestOutcomes(t *testing.T, sessionID string, commandIDs ...string) map[string]wiretypes.StartupPromptOutcome {
	t.Helper()
	outcomes, err := store.StartupPromptOutcomes(sessionID, commandIDs)
	if err != nil {
		t.Fatal(err)
	}
	return outcomes
}

// startupTestFirstOutcome is `outcomes.values().next()` of the outcomes of one
// command.
func startupTestFirstOutcome(t *testing.T, sessionID string, commandID string) wiretypes.StartupPromptOutcome {
	t.Helper()
	for _, outcome := range startupTestOutcomes(t, sessionID, commandID) {
		return outcome
	}
	return nil
}

// waitForSessionDraftToMatchStore waits until the daemon's in-memory committed
// session record reflects the draft already committed to SQLite. Callers that
// poll startup_steps directly can observe tx.Commit() before the writer thread
// publishes the matching CommittedState snapshot to RuntimeState.
func waitForSessionDraftToMatchStore(t *testing.T, state *RuntimeState, sessionID string) {
	t.Helper()
	startupTestWaitUntil(t, 10*time.Second, "the daemon's draft to catch up with the committed store", func() bool {
		durable, err := store.ReadDurableSessionRecord(sessionID)
		if err != nil || durable == nil {
			t.Fatalf("read durable session %s: %v", sessionID, err)
		}
		record, found := state.SessionRecord(sessionID)
		return found && durable.DraftInput == record.DraftInput
	})
}

// startupTestSaveMove is `save_move_operation(&operation).unwrap()`.
func startupTestSaveMove(t *testing.T, operation *core.MoveOperation) {
	t.Helper()
	if err := store.SaveMoveOperation(operation); err != nil {
		t.Fatal(err)
	}
}

// startupTestSeedDraft is `test_fixtures::seed_session_draft_input(id, draft).unwrap()`.
func startupTestSeedDraft(t *testing.T, sessionID string, draft string) {
	t.Helper()
	if err := store.SeedSessionDraftInput(sessionID, draft); err != nil {
		t.Fatal(err)
	}
}

// startupTestCancelAndJoin returns once every drain has ended. A drain finishes
// the database work it is in, which can outlast the bound on a busy machine.
func startupTestCancelAndJoin(t *testing.T, state *RuntimeState) {
	t.Helper()
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil && !errors.Is(err, errStartupDrainSlow) {
		t.Fatal(err)
	}
}

// startupTestWaitResult is `RuntimeState::wait_lifecycle_result(watch).await`
// under a bound that fails the test instead of hanging it.
func startupTestWaitResult(t *testing.T, watch lifecycleWatch, bound time.Duration) (daemonLifecycleResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	result, err := runtimeStateWaitLifecycleResult(ctx, watch)
	if ctx.Err() != nil {
		t.Fatalf("the lifecycle result did not arrive within %v: %v", bound, err)
	}
	return result, err
}

// startupTestSession is `state.session_record("session-1").unwrap()`.
func startupTestSession(t *testing.T, state *RuntimeState) core.SessionRecord {
	t.Helper()
	session, found := state.SessionRecord("session-1")
	if !found {
		t.Fatal("the starting session is not in the daemon's controller")
	}
	return session
}

// Move admission and startup delivery share one reservation: an earlier
// acceptance finishes before source work, and source readiness cannot admit
// anything queued during Move ahead of its archived queue disposition.
func TestStartupDeliveryAndMoveSourceSealingAreSerialized(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestQueue(t, state, queuedPromptAction("before move"))
	text, accepted := nextSubmit(t, manager)
	if text != "before move" {
		t.Fatalf("first submitted prompt = %q, want %q", text, "before move")
	}
	startupTestPublish(t, manager, "session-1", client.ManagedSessionView{})
	startupTestQueue(t, state, queuedPromptAction("waiting before move"))
	sourceStarted := async.NewNotify()
	destinationReady := async.NewNotify()
	watch, err := state.startOrJoinLifecycle(t.Context(), "session-1", lifecycleKindMove,
		func(ctx context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			sourceStarted.NotifyOne()
			if err := destinationReady.Notified(ctx); err != nil {
				return nil, err
			}
			// The Move owns archive disposition while holding the reservation.
			handle, err := state.sessionManager.Session(ctx, id)
			if err != nil {
				return nil, err
			}
			if _, err := handle.Submit(ctx, "archived-move-command",
				core.RelayCommandPrompt{Prompt: []schema.ContentBlock{startupTestTextBlock("archived queue")}}); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	startupTestQueue(t, state, queuedPromptAction("during move"))
	if startupTestNotifiedWithin(t, sourceStarted, 100*time.Millisecond) {
		t.Fatal("Move source sealing overtook an already admitted startup submit")
	}
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestAccept(accepted, 1)
	if !startupTestNotifiedWithin(t, sourceStarted, 5*time.Second) {
		t.Fatal("the Move never started its source work")
	}
	// A still-ready source never receives the newly queued prompt.
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("a still-ready source received the newly queued prompt")
	}
	destinationReady.NotifyOne()
	text, archived := nextSubmit(t, manager)
	if text != "archived queue" {
		t.Fatalf("archived queue submit = %q, want %q", text, "archived queue")
	}
	startupTestAccept(archived, 2)
	if _, err := startupTestWaitResult(t, watch, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	text, delivered := nextSubmit(t, manager)
	if text != "waiting before move" {
		t.Fatalf("submit after the Move = %q, want %q", text, "waiting before move")
	}
	startupTestAccept(delivered, 3)
	text, delivered = nextSubmit(t, manager)
	if text != "during move" {
		t.Fatalf("last submit = %q, want %q", text, "during move")
	}
	startupTestAccept(delivered, 4)
	startupTestCancelAndJoin(t, state)
}

func TestStartupDeliveryWaitsForDurableMoveAfterDaemonRestart(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	session := startupTestSession(t, state)
	operation := retainedStartupTestMove(&session)
	startupTestSaveMove(t, &operation)
	startupTestQueue(t, state, queuedPromptAction("queued before move"))
	startupTestQueue(t, state, queuedMovePromptAction("destination only", operation.OperationID))
	startupTestPublish(t, manager, "session-1", readyStartupView())
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("a request reached the worker before the durable Move finished")
	}
	startupTestCancelAndJoin(t, state)
	restarted := testRuntimeStateWithManager(t, manager)
	if err := restarted.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("restored startup work was sent before durable archived queue admission")
	}
	destinationStore := "destination-store"
	operation.DestinationStoreID = &destinationStore
	operation.Phase = core.MovePhaseCompleted
	operation.QueueAdmissionFinished = true
	startupTestSaveMove(t, &operation)
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("completed Move admitted a stale ready source actor")
	}
	destination := readyStartupView()
	destination.Snapshot.Operational.Mut().StoreID = &destinationStore
	startupTestPublish(t, manager, "session-1", destination)
	text, delivered := nextSubmit(t, manager)
	if text != "queued before move" {
		t.Fatalf("first delivered prompt = %q, want %q", text, "queued before move")
	}
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestAccept(delivered, 9)
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("Move-origin input admitted a stale ready source actor")
	}
	startupTestPublish(t, manager, "session-1", destination)
	text, delivered = nextSubmit(t, manager)
	if text != "destination only" {
		t.Fatalf("second delivered prompt = %q, want %q", text, "destination only")
	}
	startupTestAccept(delivered, 10)
	startupTestCancelAndJoin(t, restarted)
}

func TestOversizedStartupPromptIsRefusedBeforePersistence(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	action := queuedPromptAction("oversized")
	action.Prompt = []schema.ContentBlock{startupTestTextBlock(strings.Repeat("x", core.RelayCommandByteBudget))}
	err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", action)
	if err == nil {
		t.Fatal("oversized startup prompt was accepted")
	}
	var budget *core.RelayBudgetExceeded
	if !errors.As(err, &budget) {
		t.Fatalf("the refusal is %T (%v), want a RelayBudgetExceeded", err, err)
	}
	if deliveries := startupTestDeliveries(t); len(deliveries) != 0 {
		t.Fatalf("the refused prompt left %d durable startup rows", len(deliveries))
	}
}

func TestStartupImageRefusalRecoversCompleteDraftsAndInvalidMergesStayDurable(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\n"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	recovered := startupImageDraft(t, "queued ", reference)
	existing := startupImageDraft(t, "existing 🐈 ", reference)
	saved := startupTestDraftEnvelope(t, existing)
	payload := startupTestDraftEnvelope(t, recovered)
	pending := func(id string, startup bool) map[string]any {
		submission := map[string]any{
			"id": id, "kind": "Prompt", "payload": payload,
			"status": "Delivery unconfirmed", "represented": false,
			"finished": true, "recorded_at_ms": 1,
		}
		if startup {
			submission["startup_origin"] = map[string]any{"move_operation_id": nil, "inherited_draft": nil}
		}
		return submission
	}
	saved["pending"] = []any{
		pending("image-startup", true),
		pending("unrelated-native", false),
		pending("unrelated-startup", true),
	}
	savedJSON, err := core.SerdeJSON(saved)
	if err != nil {
		t.Fatal(err)
	}
	existing = core.ChatDraftPrefix + string(savedJSON)
	startupTestSeedDraft(t, "session-1", existing)
	imageBlock := startupTestImageBlock(t, reference)
	action := client.StartupPromptRequest{
		MoveOperationID: nil,
		CommandID:       "image-startup",
		Text:            "queued [image 1]",
		Prompt:          []schema.ContentBlock{imageBlock},
		InheritedDraft:  nil,
		EncodedDraft:    recovered,
	}
	// Stable retries persist one structured row, rather than another text row.
	for range 2 {
		startupTestQueue(t, state, action)
	}
	if rows := startupTestDeliveries(t); len(rows) != 1 {
		t.Fatalf("stable retries persisted %d startup rows, want 1", len(rows))
	}
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestWaitUntil(t, 10*time.Second, "the refused startup row to settle", func() bool {
		return len(startupTestDeliveries(t)) == 0
	})
	// The store row is gone once the refusal's draft merge commits in SQLite;
	// the daemon's own copy of the draft follows when the writer publishes that
	// commit. Compare against ReadDurableSessionRecord (SQLite), not
	// LoadSessionRecord (which reads the same in-memory committed snapshot as
	// sessionDraftInput).
	waitForSessionDraftToMatchStore(t, state, "session-1")
	beforeRetry := sessionDraftInput(t, state)
	startupTestQueue(t, state, action)
	if got := sessionDraftInput(t, state); got != beforeRetry {
		t.Fatalf("settled enqueue retry restored input twice: draft %q, was %q", got, beforeRetry)
	}
	changed := action
	changed.Text += " changed"
	api := startTestDashboardHTTPAPI(t, state)
	err = api.HTTP.QueueStartupPrompt(t.Context(), "session-1", changed)
	var conflict wiretypes.StartupPromptIdentityConflict
	if err == nil || !errors.As(err, &conflict) {
		t.Fatalf("a changed payload under the same command ID gave %v, want a StartupPromptIdentityConflict", err)
	}
	api.Stop(t)
	outcomes, err := state.TerminalStartupPromptOutcomes(t.Context(), "session-1",
		client.StartupPromptOutcomesRequest{CommandIDs: []string{"image-startup", "missing"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %v, want only the one for image-startup", outcomes)
	}
	refusal, isRefused := outcomes["image-startup"].(wiretypes.StartupPromptOutcomeRefused)
	if !isRefused || refusal.EncodedDraft != recovered || !strings.Contains(refusal.Reason, "does not support image prompts") {
		t.Fatalf("outcome of image-startup = %#v, want a refusal carrying the recovered draft and the image reason", outcomes["image-startup"])
	}
	draft := sessionDraftInput(t, state)
	envelope := startupTestDraftEnvelope(t, draft)
	if envelope["text"] != "existing 🐈 [image 1]\n\nqueued [image 2]" {
		t.Fatalf("envelope text = %q", envelope["text"])
	}
	envelopeText, _ := envelope["text"].(string)
	images, _ := envelope["images"].([]any)
	if len(images) == 0 {
		t.Fatal("the recovered draft holds no images")
	}
	wantReference := startupTestJSONValue(t, reference)
	for _, entry := range images {
		image, _ := entry.(map[string]any)
		rangeValue, _ := image["range"].(map[string]any)
		start, startErr := rangeValue["start"].(json.Number).Int64()
		end, endErr := rangeValue["end"].(json.Number).Int64()
		if startErr != nil || endErr != nil || start < 0 || end > int64(len(envelopeText)) || start > end {
			t.Fatalf("image range %v does not lie in the text %q", rangeValue, envelopeText)
		}
		if got, want := envelopeText[start:end], "[image "+string(image["number"].(json.Number))+"]"; got != want {
			t.Fatalf("image text = %q, want %q", got, want)
		}
		imageValue, _ := image["image"].(map[string]any)
		if !reflect.DeepEqual(imageValue["reference"], wantReference) {
			t.Fatalf("image reference = %v, want %v", imageValue["reference"], wantReference)
		}
	}
	if !reflect.DeepEqual(envelope["retained_metadata"], startupTestParseJSON(t, `{"revision": 1}`)) {
		t.Fatalf("retained_metadata = %v", envelope["retained_metadata"])
	}
	var pendingIDs []string
	pendingRows, _ := envelope["pending"].([]any)
	for _, row := range pendingRows {
		submission, _ := row.(map[string]any)
		id, _ := submission["id"].(string)
		pendingIDs = append(pendingIDs, id)
	}
	if want := []string{"unrelated-native", "unrelated-startup"}; !reflect.DeepEqual(pendingIDs, want) {
		t.Fatalf("reopening a recovered draft must not retry its already restored startup payload: pending = %v, want %v", pendingIDs, want)
	}
	refusedNotice := false
	for _, notice := range noticeTexts(state) {
		refusedNotice = refusedNotice || strings.Contains(notice, "does not support image prompts")
	}
	if !refusedNotice {
		t.Fatalf("no notice names the refused image prompt: %v", noticeTexts(state))
	}
	// The conversation records the same sentence; the image never reaches it.
	recorded := startupTestRecvSubmit(t, manager, 10*time.Second, "the refused image prompt's notice")
	if notice, isNotice := recorded.Command.(core.RelayCommandRecordNotice); !isNotice || !strings.Contains(notice.Text, "does not support image prompts") {
		t.Fatalf("submitted %#v, want the refused image prompt's notice", recorded.Command)
	}
	startupTestAccept(recorded.Reply, 1)
	if !manager.noRequestWithin(100 * time.Millisecond) {
		t.Fatal("unsupported image reached the worker")
	}
	// Duplicate visible text has distinct caller identities. Recall only the
	// chosen message, then deliver the remaining installed image unchanged.
	startupTestPublish(t, manager, "session-1", client.ManagedSessionView{})
	for _, commandID := range []string{"image-keep", "image-recall"} {
		startupTestQueue(t, state, client.StartupPromptRequest{
			MoveOperationID: nil,
			CommandID:       commandID,
			Text:            "queued [image 1]",
			Prompt:          []schema.ContentBlock{startupTestImageBlock(t, reference)},
			EncodedDraft:    recovered,
			InheritedDraft:  nil,
		})
	}
	withdrawn, err := state.TerminalWithdrawStartupPrompt(t.Context(), "session-1", "image-recall")
	if err != nil {
		t.Fatal(err)
	}
	if !withdrawn {
		t.Fatal("the recalled startup prompt was not withdrawn")
	}
	supported := readyStartupView()
	var capabilities schema.AgentCapabilities
	if err := json.Unmarshal([]byte(`{"promptCapabilities": {"image": true}}`), &capabilities); err != nil {
		t.Fatal(err)
	}
	supported.Snapshot.Operational.Mut().AgentCapabilities = &capabilities
	startupTestPublish(t, manager, "session-1", supported)
	submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the structured image prompt")
	if submit.CommandID != "image-keep" {
		t.Fatalf("submitted command id = %q, want image-keep", submit.CommandID)
	}
	if got, want := startupTestJSONValue(t, submit.Command),
		startupTestJSONValue(t, core.RelayCommandPrompt{Prompt: []schema.ContentBlock{startupTestImageBlock(t, reference)}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("submitted command = %v, want %v", got, want)
	}
	startupTestAccept(submit.Reply, 12)
	startupTestWaitUntil(t, 10*time.Second, "the delivered startup row to settle", func() bool {
		return len(startupTestDeliveries(t)) == 0
	})
	if _, err := store.PruneSettledStartupDeliveries(); err != nil {
		t.Fatal(err)
	}
	outcomes = startupTestOutcomes(t, "session-1", "image-keep", "image-recall")
	if !reflect.DeepEqual(outcomes["image-keep"], wiretypes.StartupPromptOutcome(wiretypes.StartupPromptOutcomeAccepted{})) {
		t.Fatalf("outcome of image-keep = %#v, want Accepted", outcomes["image-keep"])
	}
	if !reflect.DeepEqual(outcomes["image-recall"], wiretypes.StartupPromptOutcome(wiretypes.StartupPromptOutcomeWithdrawn{})) {
		t.Fatalf("outcome of image-recall = %#v, want Withdrawn", outcomes["image-recall"])
	}
	recoveredBeforeConflict := sessionDraftInput(t, state)
	inherited := "different inherited draft"
	err = state.TerminalQueueStartupPrompt(t.Context(), "session-1", client.StartupPromptRequest{
		MoveOperationID: nil,
		CommandID:       "image-keep",
		Text:            "queued [image 1]",
		Prompt:          []schema.ContentBlock{startupTestImageBlock(t, reference)},
		EncodedDraft:    recovered,
		InheritedDraft:  &inherited,
	})
	if err == nil || !errors.As(err, &conflict) {
		t.Fatalf("a conflicting replay gave %v, want a StartupPromptIdentityConflict", err)
	}
	if !reflect.DeepEqual(startupTestOutcomes(t, "session-1", "image-keep")["image-keep"], wiretypes.StartupPromptOutcome(wiretypes.StartupPromptOutcomeAccepted{})) {
		t.Fatal("a conflicting replay must retain the original accepted receipt")
	}
	if got := sessionDraftInput(t, state); got != recoveredBeforeConflict {
		t.Fatalf("a conflicting replay changed the draft: %q, was %q", got, recoveredBeforeConflict)
	}
	startupTestSeedDraft(t, "session-1", "mjolnir-chat-draft-v1:broken")
	stepJSON, err := json.Marshal(store.StartupStepPrompt{
		MoveOperationID: nil,
		Text:            "queued [image 1]",
		Prompt:          []schema.ContentBlock{startupTestImageBlock(t, reference)},
		EncodedDraft:    &recovered,
		InheritedDraft:  nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID:       "session-1",
		CommandID:       "recover-invalid",
		StepJSON:        string(stepJSON),
		Phase:           "pending",
		GroupID:         nil,
		AcceptedOrdinal: nil,
		Error:           nil,
	}}); err != nil {
		t.Fatal(err)
	}
	unmerged, err := store.RefuseStartupPrompt("recover-invalid", "unsupported image", l10n.Msg("%s", "unsupported image"))
	if err != nil {
		t.Fatal(err)
	}
	if unmerged == nil || unmerged.Notice == nil {
		t.Fatalf("an invalid draft merge was not reported: %+v", unmerged)
	}
	if rows := startupTestDeliveries(t); len(rows) != 0 {
		t.Fatalf("a refused startup row is still unfinished: %+v", rows)
	}
	detached, err := store.ListAllDetachedDrafts()
	if err != nil {
		t.Fatal(err)
	}
	// The detached draft owns the prompt from here on. Its receipt says so
	// however often it is read, also once that draft is gone.
	checkReceipt := func() {
		t.Helper()
		receipt, isRefused := startupTestFirstOutcome(t, "session-1", "recover-invalid").(wiretypes.StartupPromptOutcomeRefused)
		if !isRefused || receipt.EncodedDraft != "" || !strings.Contains(receipt.Reason, "saved as a detached draft") {
			t.Fatalf("receipt = %#v, want a refusal without a second copy", receipt)
		}
	}
	checkReceipt()
	if len(detached) != 1 || detached[0].Text != recovered || detached[0].SessionID == nil || *detached[0].SessionID != "session-1" {
		t.Fatalf("detached drafts = %+v, want the complete refused draft", detached)
	}
	if got := sessionDraftInput(t, state); got != "mjolnir-chat-draft-v1:broken" {
		t.Fatalf("an invalid merge changed the draft: %q", got)
	}
	if _, err := store.DiscardDetachedDrafts(core.DefaultWorkspaceID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneSettledStartupDeliveries(); err != nil {
		t.Fatal(err)
	}
	checkReceipt()
	if again, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: "session-1", CommandID: "recover-invalid", StepJSON: string(stepJSON)}}); err != nil || len(again) != 0 {
		t.Fatalf("a repeated request queued %+v (%v), want its receipt to answer", again, err)
	}
	startupTestCancelAndJoin(t, state)
	if err := store.DeleteSession("session-1"); err != nil {
		t.Fatal(err)
	}
	if left := startupTestOutcomes(t, "session-1", "image-startup", "image-keep", "image-recall"); len(left) != 0 {
		t.Fatalf("deleting the session left its startup receipts: %v", left)
	}
}

func TestStartupDeliveryReservationWaitDoesNotPreventMoveCancellation(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	const sessionID = "session-1"
	gate := state.startupDeliveryGate(sessionID)
	// The reservation is held (`lock_owned`) until the test drops it; the
	// cleanup releases it if the test fails first.
	held := false
	acquire := func() {
		gate.Lock()
		held = true
	}
	release := func() {
		if held {
			held = false
			gate.Unlock()
		}
	}
	t.Cleanup(release)
	acquire()
	startupTestQueue(t, state, queuedMovePromptAction("cancelled before source", "pre-reservation-origin"))
	var enteredSource atomic.Bool
	control := NewLifecycleControl()
	origin := "pre-reservation-origin"
	watch, err := state.admitLifecycle(t.Context(), sessionID, lifecycleKindMove,
		lifecycleStart{
			origin:            core.LifecycleOriginAutomatic,
			resumeWorkspaceID: nil,
			requestKey:        nil,
			control:           &control,
			phase:             lifecyclePhaseExecuting{},
			moveOperationID:   &origin,
		},
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			enteredSource.Store(true)
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	active := state.ActiveLifecycles()
	if len(active) == 0 || active[0].MoveOperationID == nil || *active[0].MoveOperationID != "pre-reservation-origin" {
		t.Fatalf("active lifecycles = %+v, want the Move of pre-reservation-origin", active)
	}
	if !control.RequestCancel("test cancellation") {
		t.Fatal("the cancel of the waiting Move was refused")
	}
	if _, err := startupTestWaitResult(t, watch, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if enteredSource.Load() {
		t.Fatal("cancelled Move started source work")
	}
	if got := sessionDraftInput(t, state); got != "cancelled before source" {
		t.Fatalf("draft = %q, want %q", got, "cancelled before source")
	}
	if _, refused := startupTestFirstOutcome(t, sessionID, "startup-cancelled before source").(wiretypes.StartupPromptOutcomeRefused); !refused {
		t.Fatal("the cancelled Move's input was not refused")
	}
	release()
	startupTestCancelAndJoin(t, state)
	// A stale frontend finishes enqueueing after cancellation and after the
	// ephemeral owner has disappeared. No durable Move ever existed.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		delete(owner.lifecycle, sessionID)
		return struct{}{}
	})
	if operation, err := store.LoadMoveOperation(sessionID); err != nil || operation != nil {
		t.Fatalf("durable Move = %v (error %v), want none", operation, err)
	}
	startupTestPublish(t, manager, sessionID, readyStartupView())
	startupTestQueue(t, state, queuedMovePromptAction("late destination draft", "pre-reservation-origin"))
	startupTestWaitUntil(t, 5*time.Second, "the late cancelled-origin prompt to be refused", func() bool {
		_, refused := startupTestFirstOutcome(t, sessionID, "startup-late destination draft").(wiretypes.StartupPromptOutcomeRefused)
		return refused
	})
	waitForSessionDraftToMatchStore(t, state, sessionID)
	if got := sessionDraftInput(t, state); !strings.Contains(got, "late destination draft") {
		t.Fatalf("draft = %q, want it to hold the late destination draft", got)
	}
	// The ready source records the cancelled Move's notice about the prompt it
	// returned and the drain's notice about the late one, and nothing else.
	// Two delivery rounds can each submit a notice; the relay keeps one per
	// command ID.
	recorded := map[string]string{}
	for len(recorded) < 2 {
		submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the notices of the returned prompts")
		notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			t.Fatalf("submitted %#v, want a notice", submit.Command)
		}
		recorded[submit.CommandID] = notice.Text
		startupTestAccept(submit.Reply, 1)
	}
	texts := slices.Sorted(maps.Values(recorded))
	if want := []string{
		"A Move did not deliver your queued prompts; they were returned to your draft.",
		"A queued prompt was refused and returned to your draft: the prompt could not be delivered",
	}; !slices.Equal(texts, want) {
		t.Fatalf("recorded notices %q, want %q", texts, want)
	}
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			break
		}
		submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
		if _, again := recorded[submit.CommandID]; !isSubmit || !again {
			t.Fatalf("late cancelled-origin enqueue reached the ready source: %#v", request)
		}
		startupTestAccept(submit.Reply, 1)
	}
	startupTestCancelAndJoin(t, state)
	startupTestPublish(t, manager, sessionID, client.ManagedSessionView{})
	// A daemon handoff interrupts resumable work; it is not a user refusal.
	startupTestSeedDraft(t, sessionID, "")
	acquire()
	startupTestQueue(t, state, queuedPromptAction("keep through handoff"))
	control = NewLifecycleControl()
	// Clear the earlier completed operation as an ordinary caller does.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		delete(owner.lifecycle, sessionID)
		return struct{}{}
	})
	watch, err = state.startOrJoinLifecycleControlled(t.Context(), sessionID, lifecycleKindMove, nil, nil, &control,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			t.Error("handoff interrupted before source work")
			return nil, errors.New("handoff interrupted before source work")
		})
	if err != nil {
		t.Fatal(err)
	}
	if !control.cancelForShutdown() {
		t.Fatal("the shutdown cancel of the waiting Move was refused")
	}
	if _, err := startupTestWaitResult(t, watch, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := sessionDraftInput(t, state); got != "" {
		t.Fatalf("draft = %q, want it empty", got)
	}
	pendingStep := false
	for _, step := range startupTestDeliveries(t) {
		pendingStep = pendingStep || (step.CommandID == "startup-keep through handoff" && step.Phase == "pending")
	}
	if !pendingStep {
		t.Fatal("the prompt kept through the handoff is not pending")
	}
	release()
	startupTestCancelAndJoin(t, state)
}

func TestStartupFailedAndCancelledMovesRestoreImagesInsteadOfUsingRetainedSource(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\n"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	draft := startupImageDraft(t, "destination image ", reference)
	for index, phase := range []core.MovePhase{core.MovePhaseFailed, core.MovePhaseCancelled} {
		startupTestSeedDraft(t, "session-1", "")
		session := startupTestSession(t, state)
		session.State = core.SessionStateRunning
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		operation := retainedStartupTestMove(&session)
		operation.InPlace = true
		operation.QueueAdmissionStarted = index != 0
		operation.Phase = core.MovePhaseCapturing
		startupTestSaveMove(t, &operation)
		startupTestPublish(t, manager, "session-1", readyStartupView())
		commandID := fmt.Sprintf("failed-move-image-%d", index)
		operationID := operation.OperationID
		startupTestQueue(t, state, client.StartupPromptRequest{
			MoveOperationID: &operationID,
			CommandID:       commandID,
			Text:            "destination image [image 1]",
			Prompt:          []schema.ContentBlock{startupTestImageBlock(t, reference)},
			EncodedDraft:    draft,
			InheritedDraft:  nil,
		})
		if !manager.noRequestWithin(100 * time.Millisecond) {
			t.Fatalf("round %d: a request reached the worker while the Move was running", index)
		}
		operation.Phase = phase
		failure := "test destination failure"
		operation.Error = &failure
		startupTestSaveMove(t, &operation)
		if got := sessionDraftInput(t, state); got != draft {
			t.Fatalf("round %d: draft = %q, want the destination draft %q", index, got, draft)
		}
		refusal, isRefused := startupTestFirstOutcome(t, "session-1", commandID).(wiretypes.StartupPromptOutcomeRefused)
		if !isRefused || refusal.EncodedDraft != draft || !strings.Contains(refusal.Reason, "test destination failure") {
			t.Fatalf("round %d: outcome = %#v, want a refusal carrying the draft and the Move's failure", index, refusal)
		}
		if !manager.noRequestWithin(300 * time.Millisecond) {
			t.Fatalf("round %d: failed Move delivered destination input to source", index)
		}
	}
	startupTestCancelAndJoin(t, state)
}

func TestStartupRetryExhaustionPreservesUncertainCommandIdentity(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = 5 * time.Millisecond
	insertStartingSession(t, state, "")
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestQueue(t, state, queuedPromptAction("uncertain original"))
	const attempts = 3 * startupStepAttempts
	for attempt := uint32(0); attempt <= attempts; attempt++ {
		submit := startupTestRecvSubmit(t, manager, 20*time.Second, "receipt reconciliation")
		if submit.CommandID != "startup-uncertain original" {
			t.Fatalf("attempt %d submitted command %q, want startup-uncertain original", attempt, submit.CommandID)
		}
		if got := sessionDraftInput(t, state); got != "" {
			t.Fatalf("uncertain acceptance became editable input: %q", got)
		}
		if attempt == attempts {
			startupTestAccept(submit.Reply, 77)
		} else {
			failure := unconfirmed(fmt.Sprintf("receipt lookup %d unavailable after original acceptance", attempt))
			submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &failure})
		}
	}
	startupTestWaitUntil(t, 5*time.Second, "the accepted startup row to settle", func() bool {
		return len(startupTestDeliveries(t)) == 0
	})
	if got := sessionDraftInput(t, state); got != "" {
		t.Fatalf("draft = %q, want it empty", got)
	}
	// It is reported when it first pauses and when its attempts run out,
	// however long it lasts and however its reason changes.
	paused := 0
	for _, notice := range noticeTexts(state) {
		if strings.Contains(notice, "remains saved") {
			paused++
		}
	}
	if paused != 2 {
		t.Fatalf("%d pause notices, want 2: %q", paused, noticeTexts(state))
	}
	if outcome := startupTestOutcomes(t, "session-1", "startup-uncertain original")["startup-uncertain original"]; !reflect.DeepEqual(outcome, wiretypes.StartupPromptOutcome(wiretypes.StartupPromptOutcomeAccepted{})) {
		t.Fatalf("outcome = %#v, want Accepted", outcome)
	}
	startupTestCancelAndJoin(t, state)
}

// Hard-won: 8c1ac6387: a failed Move notice held the lifecycle result indefinitely.
func TestStartupWithoutMoveOriginIgnoresHistoricalFailedMoveAfterResume(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	session := startupTestSession(t, state)
	historical := retainedStartupTestMove(&session)
	historical.Phase = core.MovePhaseFailed
	historical.QueueAdmissionStarted = false
	historical.QueueAdmissionFinished = false
	historicalError := "historical destination failed"
	historical.Error = &historicalError
	startupTestSaveMove(t, &historical)
	// Ordinary Resume installs its current state without erasing old Move history.
	session.State = core.SessionStateRunning
	resumed := "resumed-native"
	session.NativeSessionID = &resumed
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	ready := readyStartupView()
	ready.Snapshot.Operational.Mut().NativeSessionID = &resumed
	startupTestPublish(t, manager, "session-1", ready)
	startupTestQueue(t, state, queuedPromptAction("ordinary resumed startup"))
	text, reply := nextSubmit(t, manager)
	if text != "ordinary resumed startup" {
		t.Fatalf("submitted prompt = %q, want %q", text, "ordinary resumed startup")
	}
	startupTestAccept(reply, 91)
	startupTestWaitUntil(t, 5*time.Second, "the resumed startup prompt to be accepted", func() bool {
		_, accepted := startupTestFirstOutcome(t, "session-1", "startup-ordinary resumed startup").(wiretypes.StartupPromptOutcomeAccepted)
		return accepted
	})
	if got := sessionDraftInput(t, state); got != "" {
		t.Fatalf("draft = %q, want it empty", got)
	}
	if durable, err := store.LoadMoveOperation("session-1"); err != nil || durable == nil || durable.Phase != core.MovePhaseFailed {
		t.Fatalf("durable Move = %+v (error %v), want the failed historical Move", durable, err)
	}
	// Retrying that same Move is a current owner, even while its older
	// failure is still the committed durable snapshot.
	control := NewLifecycleControl()
	release := async.NewNotify()
	started := async.NewNotify()
	historicalID := historical.OperationID
	watch, err := state.admitLifecycle(t.Context(), "session-1", lifecycleKindMove,
		lifecycleStart{
			origin:          core.LifecycleOriginAutomatic,
			control:         &control,
			phase:           lifecyclePhaseExecuting{},
			moveOperationID: &historicalID,
		},
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			started.NotifyOne()
			if err := release.Notified(ctx); err != nil {
				return nil, err
			}
			return nil, errors.New("matching Move retry cancelled")
		})
	if err != nil {
		t.Fatal(err)
	}
	if !startupTestNotifiedWithin(t, started, 5*time.Second) {
		t.Fatal("the matching Move retry never started")
	}
	startupTestQueue(t, state, queuedMovePromptAction("matching active retry", historical.OperationID))
	if !manager.noRequestWithin(200 * time.Millisecond) {
		t.Fatal("input of a matching active Move retry reached the worker")
	}
	if outcomes := startupTestOutcomes(t, "session-1", "startup-matching active retry"); len(outcomes) != 0 {
		t.Fatalf("old durable failure overrode the matching current Move owner: %v", outcomes)
	}
	if got := sessionDraftInput(t, state); got != "" {
		t.Fatalf("draft = %q, want it empty", got)
	}
	if !control.RequestCancel("test cancellation") {
		t.Fatal("the cancel of the matching Move retry was refused")
	}
	release.NotifyOne()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	_, err = runtimeStateWaitLifecycleResult(ctx, watch)
	waited := ctx.Err() == nil
	cancel()
	if !waited {
		t.Fatal("lifecycle result must not wait for notice acceptance")
	}
	if err == nil {
		t.Fatal("the cancelled matching Move retry reported success")
	}
	submit := startupTestRecvSubmit(t, manager, 30*time.Second, "the failure notice")
	if _, isNotice := submit.Command.(core.RelayCommandRecordNotice); !isNotice {
		t.Fatalf("submitted command = %T, want the failure notice", submit.Command)
	}
	startupTestAccept(submit.Reply, 92)
	if got := sessionDraftInput(t, state); got != "matching active retry" {
		t.Fatalf("draft = %q, want %q", got, "matching active retry")
	}
	startupTestCancelAndJoin(t, state)
}

// A queued turn starting on the retained worker can clear the session's
// `last_error` before the daemon records a failed Move's notice. The sentence
// the Move published must survive that.
func TestFailedMoveNoticeUsesTheSentenceTheOutcomeCarried(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	// The session record no longer holds the failure, as a queued turn would
	// have cleared it.
	session := startupTestSession(t, state)
	session.LastError = nil
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	const sentence = "Move failed: the destination profile was refused; retry after fixing it"
	watch, err := state.admitLifecycle(t.Context(), "session-1", lifecycleKindMove,
		lifecycleStart{
			origin:          core.LifecycleOriginAutomatic,
			control:         nil,
			phase:           lifecyclePhaseExecuting{},
			moveOperationID: nil,
		},
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			technical := "technical detail"
			public := sentence
			recovery := "Retry the Move."
			return daemonLifecycleResultMove{value: core.MoveOutcome{
				OperationID:      "move-operation",
				SessionID:        "session-1",
				ProfileID:        "destination",
				TargetTemplateID: "local",
				Outcome:          "failed",
				Error:            &technical,
				PublicError:      &public,
				Recovery:         &recovery,
			}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := startupTestWaitResult(t, watch, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	submit := startupTestRecvSubmit(t, manager, 5*time.Second, "the failed Move notice is delivered")
	notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
	if !isNotice || notice.Text != sentence {
		t.Fatalf("submitted command = %#v, want the notice %q the Move published", submit.Command, sentence)
	}
	startupTestAccept(submit.Reply, 93)
	startupTestCancelAndJoin(t, state)
}

// A queued prompt refused by a refusal, a startup group whose setting the
// agent does not offer, and a Move that fails before destination delivery tell
// each reader why in their language: the reason inside the notice too, not
// only the sentence around it. The stored reason keeps the whole English chain.
// A Move's returned prompts are told to the conversation once, whether saving
// the failed Move or the lifecycle that ran it returned them.
func TestStartupRefusalNoticeLanguages(t *testing.T) {
	t.Run("group", func(t *testing.T) {
		if !startupPromptTestStore(t) {
			return
		}
		const id, commandID = "session-1", "required-setting"
		manager := newTestRemoteManager(t, id)
		state := testRuntimeStateWithManager(t, manager)
		insertStartingSession(t, state, "")
		view := readyStartupView()
		operational := *view.Snapshot.Operational.Get()
		operational.ConfigOptions = []schema.SessionConfigOption{startupStoreChoice("model", "model-b")}
		view.Snapshot.Operational = core.NewSharedSnapshot(operational)
		startupTestPublish(t, manager, id, view)
		group := commandID
		payload, err := core.SerdeJSON(store.StartupStepConfigure{Key: "model", Value: "model-a"})
		if err != nil {
			t.Fatal(err)
		}
		steps, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: commandID, GroupID: &group, StepJSON: string(payload), Phase: "pending"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.drainStartupStep(t.Context(), id, t.Context(), &steps[0], &startupRetry{}); err != nil {
			t.Fatal(err)
		}
		saved, err := store.LoadStartupDelivery(commandID)
		if err != nil || saved == nil || saved.Error == nil ||
			!strings.HasPrefix(*saved.Error, "startup configuration model=model-a for session session-1 (") ||
			!strings.HasSuffix(*saved.Error, ") failed: this agent does not offer model-a as a model") {
			t.Fatalf("saved step = %+v (%v), want the English reason", saved, err)
		}
		context := state.startupConfigurationContext(id, "model", "model-a")
		if !strings.HasPrefix(*saved.Error, context.English()+": ") {
			t.Fatalf("saved reason %q does not start with %q", *saved.Error, context.English())
		}
		for _, lang := range []l10n.Language{"fr", "es", "pt-BR"} {
			l := l10n.For(lang)
			want := l.F("Session startup failed: %s", l.F("%s: %s", context.In(l), l.F("this agent does not offer %s as a %s", "model-a", "model")))
			got := noticeTextsIn(state, l)
			if !slices.Contains(got, want) || strings.Contains(want, "this agent does not offer") || strings.Contains(want, "startup configuration") {
				t.Errorf("%s notices = %q, want %q", lang, got, want)
			}
		}
	})
	for _, path := range []string{"wake", "wake diagnostic", "wake English refusal", "Move", "saved failure"} {
		t.Run(path, func(t *testing.T) {
			if !startupPromptTestStore(t) {
				return
			}
			const id = "session-1"
			// A saved Move keeps its raw diagnostic, which only the terminal
			// that queued the prompt reads.
			const raw = "ssh: exit status 255: /var/lib/mjolnir/workers/session-1"
			state := durableRuntimeStateWithManager(t, newTestRemoteManager(t, id))
			record := saveTopLevel(t, id, core.SessionStateParked)
			origin := "move-origin"
			action := queuedPromptAction("question")
			if !strings.HasPrefix(path, "wake") {
				action.MoveOperationID = &origin
			}
			payload, err := core.SerdeJSON(store.StartupStepPrompt{Text: action.Text, Prompt: action.Prompt, EncodedDraft: &action.EncodedDraft, MoveOperationID: action.MoveOperationID})
			if err != nil {
				t.Fatal(err)
			}
			step := store.StartupDelivery{SessionID: id, CommandID: action.CommandID, StepJSON: string(payload), Phase: "pending"}
			steps, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{step})
			if err != nil {
				t.Fatal(err)
			}
			refusal := core.RefusalPreconditionf("session %s is closing; its worker was not started", id)
			// told is the refusal as the conversation is told it: only words
			// written for people, which a refusal made from an English sentence
			// alone is not known to be.
			told := refusal.Words()
			undelivered := l10n.Msg("the prompt could not be delivered")
			var reason string
			switch path {
			case "wake", "wake diagnostic", "wake English refusal":
				// Join a wake whose result carries diagnostic context and a
				// refusal, a bare diagnostic, or a refusal with English only.
				cause := error(refusal)
				switch path {
				case "wake diagnostic":
					cause, told = errors.New(raw), undelivered
				case "wake English refusal":
					cause, told = core.RefusalPrecondition("worker-host has 0 B free on /var; a write failed: scp: write remote \"/var/lib/mjolnir/workers/x\": No space left on device"), undelivered
				}
				failure := lifecycleFailureOf(fmt.Errorf("wake: %w", cause))
				reason = errorChainText(&startupWakeFailure{cause: lifecycleResultError(&failure)})
				finish, result := async.NewWatch(&lifecycleResult{Err: &failure})
				defer finish.Close()
				accepted, acceptance := async.NewWatch[*async.Result[struct{}]](nil)
				defer accepted.Close()
				withOwner(state, func(owner *runtimeStateOwner) struct{} {
					owner.lifecycle[id] = &activeLifecycle{kind: lifecycleKindUnpark, phase: lifecyclePhaseExecuting{}, control: NewLifecycleControl(), result: result, acceptance: acceptance}
					return struct{}{}
				})
				if err := state.drainStartupStep(t.Context(), id, t.Context(), &steps[0], &startupRetry{}); err != nil {
					t.Fatal(err)
				}
			case "Move", "saved failure":
				failure := fmt.Errorf("prepare destination: %w", refusal)
				reason = "Move failed before destination delivery: " + errorChainText(failure)
				if path == "saved failure" {
					reason = "Move failed: " + raw
				}
				control := NewLifecycleControl()
				watch, err := state.admitLifecycle(t.Context(), id, lifecycleKindMove, lifecycleStart{
					origin: core.LifecycleOriginAutomatic, control: &control,
					phase: lifecyclePhaseExecuting{}, moveOperationID: &origin,
				}, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					if path == "saved failure" {
						// Saving the failed Move returns its prompts first.
						operation := controller.SourceRecoveryOperation(&record)
						operation.OperationID = origin
						operation.Phase = core.MovePhaseFailed
						detail := raw
						operation.Error = &detail
						if err := store.SaveMoveOperation(&operation); err != nil {
							return nil, err
						}
					}
					return nil, failure
				})
				if err != nil {
					t.Fatal(err)
				}
				defer watch.Close()
				if _, err := startupTestWaitResult(t, watch, daemonTestWait); err == nil {
					t.Fatal("expected Move failure")
				}
			}
			saved, err := store.LoadStartupDelivery(action.CommandID)
			if err != nil || saved == nil || saved.Error == nil || *saved.Error != reason {
				t.Fatalf("saved step = %+v (%v), want reason %q", saved, err, reason)
			}
			// Every reader of the conversation is told, once, and an attached
			// terminal sees the same sentence at once; none of them sees the
			// diagnostic.
			for _, lang := range []l10n.Language{"fr", "es", "pt-BR"} {
				l := l10n.For(lang)
				want := l.T("A Move did not deliver your queued prompts; they were returned to your draft.")
				live := noticeTextsIn(state, l)
				stored := storedNoticeTextsIn(t, id, l)
				if strings.HasPrefix(path, "wake") {
					want = l.F("A queued prompt was refused and returned to your draft: %s", told.In(l))
					if !slices.Contains(live, want) {
						t.Errorf("%s notices = %q, want %q", lang, live, want)
					}
				}
				if index := slices.Index(stored, want); index < 0 || slices.Contains(stored[index+1:], want) {
					t.Errorf("%s stored notices = %q, want %q once", lang, stored, want)
				}
				for _, text := range append(live, stored...) {
					if strings.Contains(text, "/var/lib/mjolnir") || strings.Contains(text, "prepare destination") || strings.Contains(text, refusal.Message()) {
						t.Errorf("%s notice %q shows the raw diagnostic", lang, text)
					}
				}
			}
			// The terminal reads the refusal from the stored outcome, which
			// keeps the English reason for API clients and its words for the
			// terminal's language.
			outcomes, err := store.StartupPromptOutcomes(id, []string{action.CommandID})
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(outcomes[action.CommandID])
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := wiretypes.UnmarshalStartupPromptOutcomeJSON(encoded)
			if err != nil {
				t.Fatal(err)
			}
			refused, ok := decoded.(wiretypes.StartupPromptOutcomeRefused)
			if !ok || refused.Reason != reason {
				t.Fatalf("outcome = %#v, want reason %q", decoded, reason)
			}
			// Words written for people reach that terminal in its language.
			// Without them it reads the full reason, as the terminal may.
			if path != "wake" && refused.Words != nil {
				t.Errorf("outcome words = %#v, want none", refused.Words)
			}
			for _, lang := range []l10n.Language{"fr", "es", "pt-BR"} {
				l := l10n.For(lang)
				want := reason
				if path == "wake" {
					want = told.In(l)
				}
				if got := refused.ReasonIn(l); got != want {
					t.Errorf("%s outcome reason = %q, want %q", lang, got, want)
				}
			}
		})
	}
}

// A startup step that is not a prompt and gives up names the failure to the
// terminal, alone or in its group; only a returned prompt is told in the
// fixed words the conversation may show.
func TestStartupStepsThatGiveUpNameTheirFailure(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			if !startupPromptTestStore(t) {
				return
			}
			const id, commandID, cause = "session-1", "required-setting", "ssh: exit status 255"
			manager := newTestRemoteManager(t, id)
			state := testRuntimeStateWithManager(t, manager)
			insertStartingSession(t, state, "")
			// Settled as every startup step that is not a prompt, such as an
			// archive's handoff.
			payload, err := core.SerdeJSON(store.StartupStepConfigure{Key: "model", Value: "model-a"})
			if err != nil {
				t.Fatal(err)
			}
			step := store.StartupDelivery{SessionID: id, CommandID: commandID, StepJSON: string(payload), Phase: "pending"}
			if grouped {
				group := commandID
				step.GroupID = &group
			}
			steps, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{step})
			if err != nil {
				t.Fatal(err)
			}
			retry := &startupRetry{attempts: startupStepAttempts, attemptError: cause}
			if err := state.drainStartupStep(t.Context(), id, t.Context(), &steps[0], retry); err != nil {
				t.Fatal(err)
			}
			l := l10n.For("fr")
			want := l.F("startup delivery gave up after %d attempts: %s", startupStepAttempts, cause)
			if grouped {
				want = l.F("Session startup failed: %s", want)
			}
			got := noticeTextsIn(state, l)
			if !slices.Contains(got, want) || slices.ContainsFunc(got, func(text string) bool { return strings.Contains(text, l.T("the prompt could not be delivered")) }) {
				t.Errorf("notices = %q, want %q", got, want)
			}
		})
	}
}

// storedNoticeTextsIn is every notice the session's conversation is still owed,
// worded in l's language.
func storedNoticeTextsIn(t *testing.T, sessionID string, l l10n.Localizer) []string {
	t.Helper()
	notices, err := store.LoadSessionNotices(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, notice := range notices {
		text := notice.Text
		if notice.Words != nil {
			text = notice.Words.In(l)
		}
		texts = append(texts, text)
	}
	return texts
}

// noticeTextsIn is every notice the daemon holds, worded in l's language.
func noticeTextsIn(state *RuntimeState, l l10n.Localizer) []string {
	notices := state.notices.Lock()
	defer state.notices.Unlock()
	var texts []string
	for _, entry := range *notices {
		texts = append(texts, entry.notice.In(l).Text)
	}
	return texts
}
