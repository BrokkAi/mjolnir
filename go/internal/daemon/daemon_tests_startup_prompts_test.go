// Port of the startup-prompt tests of mj-daemon/src/daemon/tests.rs, from
// `queued_startup_prompts_are_delivered_in_order_once_the_harness_is_ready`
// to `withdrawing_a_startup_prompt_after_delivery_started_is_refused`
// (tests.rs 6834-7781), and of the startup-queue helpers only they use
// (`queue_startup_step`, a cfg(test) item of state.rs, and the shared reply
// and polling helpers of the startup tests).

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	schema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// durableRuntimeStateWithManager is `test_runtime_state_with_manager` as the
// durable-startup tests need it: Rust's helper subscribes the runtime to the
// store's committed state when MJ_TEST_DURABLE_STARTUP is set, so a session
// saved to the store is the daemon's own. The shared Go helper leaves that to
// its callers (other tests set `state.committed` themselves, as this does).
func durableRuntimeStateWithManager(t *testing.T, manager *testRemoteManager) *RuntimeState {
	t.Helper()
	state := testRuntimeStateWithManager(t, manager)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatalf("subscribe to the committed state: %v", err)
	}
	state.committed = committed
	return state
}

// startupPollUntil waits for condition, polling every interval, and fails the
// test with what when it does not hold within timeout (Rust:
// `timeout(d, async { while !condition { sleep } }).await.expect(what)`).
func startupPollUntil(t *testing.T, timeout time.Duration, interval time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(interval)
	}
}

// queueStartupStep is `RuntimeState::queue_startup_step`, a cfg(test) item of
// state.rs: one startup step under a fresh command ID.
func queueStartupStep(ctx context.Context, state *RuntimeState, sessionID string, step store.StartupStep) error {
	commandID, err := core.NewCommandID("startup")
	if err != nil {
		return err
	}
	return state.queueStartupStepsWithIDs(ctx, sessionID, []struct {
		V0 string
		V1 store.StartupStep
	}{{commandID, step}}, nil)
}

// queueStartupPromptStep is the text-only `StartupStep::Prompt` the tests
// queue.
func queueStartupPromptStep(ctx context.Context, state *RuntimeState, sessionID string, text string) error {
	return queueStartupStep(ctx, state, sessionID, store.StartupStepPrompt{Text: text})
}

// replyAccepted is `Ok(ordinal)` on a submit's reply channel.
func replyAccepted(ordinal uint64) sessionruntime.ClientSubmitReply {
	return sessionruntime.ClientSubmitReply{Ordinal: ordinal}
}

// replyFailed is `Err(failure)` on a submit's reply channel.
func replyFailed(failure client.SubmitFailure) sessionruntime.ClientSubmitReply {
	return sessionruntime.ClientSubmitReply{Failure: &failure}
}

// answerStartupSubmit is `reply.send(answer).expect("the drain awaits the
// submit reply")`.
func answerStartupSubmit(t *testing.T, reply *async.OneshotSender[sessionruntime.ClientSubmitReply], answer sessionruntime.ClientSubmitReply) {
	t.Helper()
	if !reply.Send(answer) {
		t.Fatal("the drain no longer awaits the submit reply")
	}
}

// nextRawSubmit is `timeout(10 s, manager.requests.recv())` followed by the
// `let RemoteSessionRequest::Submit { .. } = request else { panic! }` the
// tests that read the command itself use.
func nextRawSubmit(t *testing.T, manager *testRemoteManager) sessionruntime.RemoteSessionRequestSubmit {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request, ok := manager.requests.Recv(ctx)
	if !ok {
		t.Fatal("a queued command did not reach the session manager")
	}
	submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatalf("expected a submitted command, got %T", request)
	}
	return submit
}

// nextPromptSubmit is nextRawSubmit for the queue's next prompt. A refused
// prompt's notice can reach the worker before it; each such notice is
// accepted and returned.
func nextPromptSubmit(t *testing.T, manager *testRemoteManager) (sessionruntime.RemoteSessionRequestSubmit, []string) {
	t.Helper()
	var notices []string
	for {
		submit := nextRawSubmit(t, manager)
		notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			return submit, notices
		}
		notices = append(notices, notice.Text)
		answerStartupSubmit(t, submit.Reply, replyAccepted(1))
	}
}

// publishStartupView is `manager.publisher.publish("session-1", view).await`.
func publishStartupView(t *testing.T, manager *testRemoteManager, view client.ManagedSessionView) {
	t.Helper()
	if err := manager.publisher.Publish(t.Context(), "session-1", view); err != nil {
		t.Fatalf("publish the ready view: %v", err)
	}
}

// armedReviewChain is `turn_review_state(session)
// .review_chains[&PathBuf::from("/workspace/app")].is_armed()`.
func armedReviewChain(t *testing.T, sessionID string) bool {
	t.Helper()
	review, err := store.TurnReviewState(sessionID)
	if err != nil {
		t.Fatalf("read the turn review state: %v", err)
	}
	chain, found := review.ReviewChains["/workspace/app"]
	if !found {
		t.Fatalf("the turn review state has no chain for /workspace/app: %+v", review)
	}
	return chain.IsArmed()
}

// seedThreeFindingRounds is the `TurnReviewState` the startup tests save: three
// findings rounds on `/workspace/app`, so its chain is armed.
func seedThreeFindingRounds(t *testing.T, sessionID string) {
	t.Helper()
	var review core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		review.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	if err := store.SaveTurnReviewState(sessionID, &review); err != nil {
		t.Fatalf("save the turn review state: %v", err)
	}
}

// loadedStartupDeliveries is `load_startup_deliveries().unwrap()`.
func loadedStartupDeliveries(t *testing.T) []store.StartupDelivery {
	t.Helper()
	deliveries, err := store.LoadStartupDeliveries()
	if err != nil {
		t.Fatalf("load the startup deliveries: %v", err)
	}
	return deliveries
}

// The text is held until the harness reports itself ready, and queued
// prompts are then delivered in the order they were typed.
func TestQueuedStartupPromptsAreDeliveredInOrderOnceTheHarnessIsReady(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("first prompt")); err != nil {
		t.Fatalf("queue the first startup prompt: %v", err)
	}

	// Nothing is submitted while the published view says the session is not
	// connected yet.
	if !manager.noRequestWithin(600 * time.Millisecond) {
		t.Fatal("a prompt was submitted before the harness was ready")
	}

	publishStartupView(t, manager, readyStartupView())

	text, reply := nextSubmit(t, manager)
	if text != "first prompt" {
		t.Fatalf("first submission = %q, want %q", text, "first prompt")
	}
	answerStartupSubmit(t, reply, replyAccepted(1))

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("second prompt")); err != nil {
		t.Fatalf("queue the second startup prompt: %v", err)
	}
	text, reply = nextSubmit(t, manager)
	if text != "second prompt" {
		t.Fatalf("second submission = %q, want %q", text, "second prompt")
	}
	answerStartupSubmit(t, reply, replyAccepted(2))
	if notices := noticeTexts(state); len(notices) != 0 {
		t.Fatalf("delivery posted a notice: %q", notices)
	}
}

func TestStartupPromptDeliversInstalledFileWithoutImageCapability(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	bytes := []byte("example file")
	reference, err := core.NewFileAttachmentRef(bytes, "report.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	attachments, err := core.AttachmentStoreController("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := attachments.InstallFile(&reference, bytes); err != nil {
		t.Fatal(err)
	}
	text := core.FileMarker(1, reference.Filename)
	attached, err := chat.AttachedFileFromReference(reference)
	if err != nil {
		t.Fatal(err)
	}
	payload := chat.PromptPayload{
		Files: []chat.PromptFile{{
			Range:  chat.ByteRange{Start: 0, End: len(text)},
			Number: 1,
			File:   attached,
		}},
		Text:   text,
		Images: []chat.PromptImage{},
	}
	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", client.StartupPromptRequest{
		MoveOperationID: nil,
		CommandID:       "startup-file",
		Text:            payload.Text,
		Prompt:          payload.ContentBlocks(),
		EncodedDraft:    payload.EncodeDraft(),
		InheritedDraft:  nil,
	}); err != nil {
		t.Fatalf("queue file prompt: %v", err)
	}
	view := readyStartupView()
	if view.Snapshot.Operational.Get().AcceptsPromptImages() {
		t.Fatal("the ready view accepts prompt images")
	}
	publishStartupView(t, manager, view)
	submit := nextRawSubmit(t, manager)
	command, isPrompt := submit.Command.(core.RelayCommandPrompt)
	if !isPrompt {
		t.Fatalf("expected a submitted prompt, got %T", submit.Command)
	}
	encoded, err := json.Marshal(reference.ContentBlock())
	if err != nil {
		t.Fatal(err)
	}
	var expected schema.ContentBlock
	if err := json.Unmarshal(encoded, &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(command.Prompt, []schema.ContentBlock{expected}) {
		t.Fatalf("prompt = %+v, want %+v", command.Prompt, []schema.ContentBlock{expected})
	}
	answerStartupSubmit(t, submit.Reply, replyAccepted(1))
}

// Peer messages accepted while a session is starting stay behind its first
// prompt, then land in the mailbox in send order. They are not a second
// prompt (#1553).
func TestSessionMessagesWhileStartingFollowTheFirstPrompt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedThreeFindingRounds(t, "session-1")
	prompt := "open the brief"
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-startup-order", store.StartFollowup{Prompt: &prompt}); err != nil {
		t.Fatalf("queue the startup prompt: %v", err)
	}
	group := "api-startup-order"
	for _, note := range []struct {
		requestID string
		text      string
		at        uint64
	}{
		{"first-note", "first note", 1},
		{"second-note", "second note", 2},
	} {
		if err := state.queueStartupSessionMessage(t.Context(), "session-1", queuedSessionMessage{
			RequestID:     note.requestID,
			SenderID:      "sender-1",
			SenderTitle:   "sender",
			Text:          note.text,
			CreatedAtMs:   note.at,
			WaitedOnGroup: &group,
		}); err != nil {
			t.Fatalf("queue the session message: %v", err)
		}
	}
	publishStartupView(t, manager, readyStartupView())

	text, reply := nextSubmit(t, manager)
	if text != "open the brief" {
		t.Fatalf("first submission = %q, want %q", text, "open the brief")
	}
	answerStartupSubmit(t, reply, replyAccepted(1))

	var pending []store.MailboxOutboxEntry
	startupPollUntil(t, 10*time.Second, 50*time.Millisecond, "the session messages were not queued behind the prompt", func() bool {
		var err error
		pending, err = store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatalf("read the pending mailbox events: %v", err)
		}
		return len(pending) >= 2
	})
	var texts []string
	for _, row := range pending {
		if row.TargetSessionID != "session-1" {
			t.Fatalf("mailbox row target = %q, want session-1", row.TargetSessionID)
		}
		if !row.Unpark {
			t.Fatal("a session message cannot start a target that is parked later")
		}
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(row.EventJSON), &event); err != nil {
			t.Fatal(err)
		}
		if event.Source != "session_message" {
			t.Fatalf("event source = %q, want session_message", event.Source)
		}
		if !event.Wake {
			t.Fatal("a session message does not wake its target")
		}
		body, isMessage := event.Body.(core.MailboxEventBodySessionMessage)
		if !isMessage {
			t.Fatalf("expected a session message, got %T", event.Body)
		}
		texts = append(texts, body.Text)
	}
	if want := []string{"first note", "second note"}; !reflect.DeepEqual(texts, want) {
		t.Fatalf("session message texts = %q, want %q", texts, want)
	}
	if !armedReviewChain(t, "session-1") {
		t.Fatal("the review chain was checked in by a startup prompt")
	}
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("a held session message was submitted as its own prompt")
	}
}

// A message held for a session that will never finish starting is returned
// to the sender, and the startup row stays so a retry is not delivered later.
func TestASessionMessageWhileStartingIsReturnedWhenStartupFails(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	sender := runtimeTestSession("sender-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&sender); err != nil {
		t.Fatal(err)
	}
	commandID := core.GeneratedPromptSessionMessageTurn.CommandID("bring-logs")
	if err := state.queueStartupSessionMessage(t.Context(), "session-1", queuedSessionMessage{
		RequestID:     "bring-logs",
		SenderID:      "sender-1",
		SenderTitle:   "sender",
		Text:          "bring the logs",
		CreatedAtMs:   5,
		WaitedOnGroup: nil,
	}); err != nil {
		t.Fatalf("queue the session message: %v", err)
	}

	session, found := state.SessionRecord("session-1")
	if !found {
		t.Fatal("the starting session is not published")
	}
	session.State = core.SessionStateError
	failure := "provisioning failed"
	session.LastError = &failure
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	// The notice and the failed phase are committed together.
	var notice, storedError string
	startupPollUntil(t, 10*time.Second, 50*time.Millisecond, "the sender was not told the message was dropped", func() bool {
		pending, err := store.PendingMailboxEvents(10)
		if err != nil {
			t.Fatalf("read the pending mailbox events: %v", err)
		}
		var foundNotice *string
		for _, row := range pending {
			if row.TargetSessionID == "sender-1" {
				eventJSON := row.EventJSON
				foundNotice = &eventJSON
				break
			}
		}
		row, err := store.LoadStartupDelivery(commandID)
		if err != nil {
			t.Fatalf("read the startup row: %v", err)
		}
		if foundNotice == nil || row == nil || row.Phase != "failed" || row.Error == nil {
			return false
		}
		notice, storedError = *foundNotice, *row.Error
		return true
	})
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(notice), &event); err != nil {
		t.Fatal(err)
	}
	plain, isPlain := event.Body.(core.MailboxEventBodyPlainText)
	if !isPlain {
		t.Fatalf("the undelivered notice is plain text, not a reply from the target: %T", event.Body)
	}
	for _, want := range []string{"was not delivered", "bring the logs", "provisioning failed"} {
		if !strings.Contains(plain.Text, want) {
			t.Fatalf("the notice lacks %q: %s", want, plain.Text)
		}
	}
	if !strings.Contains(storedError, "was not delivered") {
		t.Fatalf("a retry has to read that the message was not delivered: %s", storedError)
	}
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("the undelivered message was submitted")
	}
}

func groupedAPIPrompt(t *testing.T) (*RuntimeState, *testRemoteManager, store.StartupDelivery) {
	t.Helper()
	const id = "session-1"
	manager := newTestRemoteManager(t, id)
	state := testRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	startupTestPublish(t, manager, id, readyStartupView())

	group := "api-brief"
	payload, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: "open the brief"})
	if err != nil {
		t.Fatal(err)
	}
	steps, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID: id, GroupID: &group, CommandID: group, StepJSON: string(payload), Phase: "pending",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return state, manager, steps[0]
}

// The remote test manager's client reply drops relay codes. Keep its ready
// view but answer the actor directly so PendingRelaySubmit.Wait sees the code.
func groupedAPIDrain(t *testing.T) (string, func(sessionruntime.SubmitReply) error) {
	t.Helper()
	state, manager, delivery := groupedAPIPrompt(t)
	handle, err := manager.control.Session(t.Context(), delivery.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	sessions, lookups := async.NewMpsc[sessionruntime.ManagerCommand](1)
	commands, actor := async.NewMpsc[sessionruntime.ActorCommand](1)
	state.sessionManager.Commands = sessions
	handle.Commands = commands
	var retry startupRetry
	return delivery.CommandID, func(answer sessionruntime.SubmitReply) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		drained := make(chan error, 1)
		go func() { drained <- state.drainStartupStep(ctx, delivery.SessionID, "", ctx, &delivery, &retry) }()
		lookup, ok := lookups.Recv(ctx)
		if !ok {
			t.Fatal("missing session lookup")
		}
		lookup.(sessionruntime.ManagerCommandSession).Reply.Send(handle.Clone())
		command, ok := actor.Recv(ctx)
		if !ok {
			t.Fatal("missing prompt submit")
		}
		submit := command.(sessionruntime.ActorCommandSubmit)
		if submit.CommandID != delivery.CommandID {
			t.Errorf("command ID = %q, want %q", submit.CommandID, delivery.CommandID)
		}
		if !submit.Reply.Send(answer) {
			t.Fatal("submit abandoned")
		}
		return <-drained
	}
}

func TestGroupedAPIPromptRetriesInvalidStateWithSameID(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	id, drain := groupedAPIDrain(t)
	code := core.RelayErrorCodeInvalidState
	err := drain(sessionruntime.SubmitReply{Failure: &sessionruntime.SubmitFailure{Failure: refused("/clear is in progress"), Code: &code}})
	if !errors.Is(err, client.Refused{}) || !errors.Is(err, sessionruntime.SubmitRefusalCode{Code: code}) {
		t.Fatalf("first drain = %v, want invalid state refusal for retry", err)
	}
	if err := drain(sessionruntime.SubmitReply{Ordinal: 1}); err != nil {
		t.Fatal(err)
	}
	step, err := store.LoadStartupDelivery(id)
	if err != nil || step == nil || step.Phase != "done" || step.AcceptedOrdinal == nil || *step.AcceptedOrdinal != 1 {
		t.Fatalf("delivery = %+v, %v, want done with ordinal 1", step, err)
	}
}

func TestGroupedAPIPromptFailsOnFirstWorkerRefusal(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	id, drain := groupedAPIDrain(t)
	const reason = "the harness refused the brief"
	code := core.RelayErrorCodeInvalidRequest
	err := drain(sessionruntime.SubmitReply{Failure: &sessionruntime.SubmitFailure{Failure: refused(reason), Code: &code}})
	if err != nil {
		t.Fatalf("worker refusal returned for retry: %v", err)
	}
	step, err := store.LoadStartupDelivery(id)
	if err != nil || step == nil || step.Phase != "failed" || step.Error == nil || !strings.Contains(*step.Error, reason) {
		t.Fatalf("delivery = %+v, %v, want failed with %q", step, err, reason)
	}
}

func TestGroupedAPIPromptRetriesUnconfirmedDeliveryWithSameID(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	state, manager, delivery := groupedAPIPrompt(t)
	state.startPersistedStartupDelivery(delivery.SessionID)
	defer startupTestCancelAndJoin(t, state)
	submit := nextRawSubmit(t, manager)
	answerStartupSubmit(t, submit.Reply, replyFailed(unconfirmed("lost reply")))
	retry := nextRawSubmit(t, manager)
	if submit.CommandID != delivery.CommandID || retry.CommandID != delivery.CommandID {
		t.Fatalf("command IDs = %q then %q, want %q both times", submit.CommandID, retry.CommandID, delivery.CommandID)
	}
	answerStartupSubmit(t, retry.Reply, replyAccepted(1))
}

// A restored session's hand-off is queued ahead of any prompt, so the prompt
// is never submitted before the context it is meant to read.
func TestAQueuedHandOffRunsBeforeThePromptBehindIt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	snapshot := emptyArchiveSnapshot()
	if err := queueStartupStep(t.Context(), state, "session-1", store.StartupStepInstallHandoff{Value: &snapshot}); err != nil {
		t.Fatalf("queue the hand-off: %v", err)
	}
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "after the hand-off"); err != nil {
		t.Fatalf("queue the prompt behind the hand-off: %v", err)
	}
	publishStartupView(t, manager, readyStartupView())

	submit := nextRawSubmit(t, manager)
	handoff, ok := submit.Command.(core.RelayCommandInstallPromptContext)
	if !ok {
		t.Fatalf("expected the hand-off command, got %T", submit.Command)
	}
	answerStartupSubmit(t, submit.Reply, replyFailed(refused("cannot replace prompt context while its prompt is active")))
	retry := nextRawSubmit(t, manager)
	if retry.CommandID != submit.CommandID || retry.Command != handoff {
		t.Fatalf("retry = %q %#v, want %q %#v", retry.CommandID, retry.Command, submit.CommandID, handoff)
	}
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Fatalf("draft = %q, want empty", draft)
	}
	if rows := loadedStartupDeliveries(t); len(rows) != 2 {
		t.Fatalf("the startup queue holds %d rows, want 2: %+v", len(rows), rows)
	}
	answerStartupSubmit(t, retry.Reply, replyAccepted(1))
	text, reply := nextSubmit(t, manager)
	if text != "after the hand-off" {
		t.Fatalf("prompt after installing context = %q", text)
	}
	answerStartupSubmit(t, reply, replyAccepted(2))
}

// A session that stops while its prompt waits ends the wait at once, and the
// queue remains durable and its independent draft is preserved.
func TestASessionThatStopsPreservesItsDurableStartupQueue(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "half-written note")

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("undelivered prompt")); err != nil {
		t.Fatalf("queue the startup prompt: %v", err)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			session := sessions.GetMut("session-1")
			if session == nil {
				t.Error("the starting session is not in the owner")
				return nil
			}
			session.State = core.SessionStateStopped
			return nil
		})
		return struct{}{}
	})

	waitForStartupPause(t, state)
	if draft := sessionDraftInput(t, state); draft != "half-written note" {
		t.Fatalf("draft = %q, want %q", draft, "half-written note")
	}
	saved := loadedStartupDeliveries(t)
	if len(saved) != 1 {
		t.Fatalf("the startup queue holds %d rows, want 1: %+v", len(saved), saved)
	}
	if !strings.Contains(saved[0].StepJSON, "undelivered prompt") {
		t.Fatalf("the saved step lost the prompt: %s", saved[0].StepJSON)
	}
}

// An uncertain submit keeps its stable command and the following prompts
// without creating a second copy in the composer.
func TestARefusedSubmitPreservesOrderWithoutCreatingDuplicateDrafts(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	for _, text := range []string{"refused prompt", "prompt behind it"} {
		if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction(text)); err != nil {
			t.Fatalf("queue a startup prompt: %v", err)
		}
	}
	publishStartupView(t, manager, readyStartupView())

	text, reply := nextSubmit(t, manager)
	if text != "refused prompt" {
		t.Fatalf("first submission = %q, want %q", text, "refused prompt")
	}
	answerStartupSubmit(t, reply, replyFailed(unconfirmed("the reply to the prompt was lost")))

	waitForStartupPause(t, state)
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Fatalf("draft = %q, want empty", draft)
	}
	saved := loadedStartupDeliveries(t)
	if len(saved) != 2 {
		t.Fatalf("the startup queue holds %d rows, want 2: %+v", len(saved), saved)
	}
	if saved[0].Phase != "delivering" {
		t.Fatalf("first row phase = %q, want delivering", saved[0].Phase)
	}
	if saved[1].Phase != "pending" {
		t.Fatalf("second row phase = %q, want pending", saved[1].Phase)
	}
}

// Shutdown cancels a drain that is still waiting for a harness and returns
// well inside its own bound, so quitting the daemon stays responsive.
func TestCancellingStartupPromptsReturnsWhileADrainIsWaiting(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("never delivered")); err != nil {
		t.Fatalf("queue the startup prompt: %v", err)
	}

	started := time.Now()
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatalf("the waiting drain stopped cleanly: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("cancelling the startup queues took %v", elapsed)
	}
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Fatalf("draft = %q, want empty", draft)
	}
	if rows := loadedStartupDeliveries(t); len(rows) != 1 {
		t.Fatalf("the startup queue holds %d rows, want 1: %+v", len(rows), rows)
	}
}

func TestStartupRestartReusesTheDurableCommandIdentityAfterALostReply(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "once"); err != nil {
		t.Fatal(err)
	}
	savedID := loadedStartupDeliveries(t)[0].CommandID
	publishStartupView(t, manager, readyStartupView())
	submit := nextRawSubmit(t, manager)
	if submit.CommandID != savedID {
		t.Fatalf("command ID = %q, want the saved %q", submit.CommandID, savedID)
	}
	answerStartupSubmit(t, submit.Reply, replyFailed(unconfirmed("connection lost after acceptance")))
	waitForStartupPause(t, state)
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Fatalf("draft = %q, want empty", draft)
	}
	recovered := durableRuntimeStateWithManager(t, manager)
	if err := recovered.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	submit = nextRawSubmit(t, manager)
	if submit.CommandID != savedID {
		t.Fatalf("restart assigned a new execution identity: %q, want %q", submit.CommandID, savedID)
	}
	answerStartupSubmit(t, submit.Reply, replyAccepted(7))
	startupPollUntil(t, 10*time.Second, 10*time.Millisecond, "the delivered step stayed in the startup table", func() bool {
		return len(loadedStartupDeliveries(t)) == 0
	})
}

func TestADefinitelyRefusedStartupPromptBecomesADetachedDraft(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	for _, text := range []string{"refused prompt", "prompt behind it"} {
		if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction(text)); err != nil {
			t.Fatalf("queue a startup prompt: %v", err)
		}
	}
	publishStartupView(t, manager, readyStartupView())

	text, reply := nextSubmit(t, manager)
	if text != "refused prompt" {
		t.Fatalf("first submission = %q, want %q", text, "refused prompt")
	}
	answerStartupSubmit(t, reply, replyFailed(refused("the harness refused the prompt")))
	// The queue continues past the refusal while the conversation records the
	// refusal's notice, in either order.
	submit, recorded := nextPromptSubmit(t, manager)
	if text := submittedPromptText(t, submit.Command); text != "prompt behind it" {
		t.Fatalf("the queue continues past a refusal: submission = %q, want %q", text, "prompt behind it")
	}
	answerStartupSubmit(t, submit.Reply, replyAccepted(9))
	if len(recorded) == 0 {
		notice := nextRawSubmit(t, manager)
		if text, isNotice := notice.Command.(core.RelayCommandRecordNotice); isNotice {
			recorded = append(recorded, text.Text)
		}
		answerStartupSubmit(t, notice.Reply, replyAccepted(10))
	}
	if len(recorded) != 1 || recorded[0] != detachedStartupNotice {
		t.Fatalf("recorded notices %q, want the refusal's", recorded)
	}

	startupPollUntil(t, 10*time.Second, 10*time.Millisecond, "settled steps outside an API group leave the table", func() bool {
		return len(loadedStartupDeliveries(t)) == 0
	})
	waitForSessionDraftToMatchStore(t, state, "session-1")
	checkDetachedStartupDrafts(t, "session-1", "refused prompt")
	if draft := sessionDraftInput(t, state); draft != "" {
		t.Fatalf("session draft = %q, want empty", draft)
	}
	explained := false
	for _, notice := range noticeTexts(state) {
		if strings.Contains(notice, "choose Drafts") && strings.Contains(notice, "the harness refused the prompt") {
			explained = true
		}
	}
	if !explained {
		t.Fatalf("the refusal is explained: %q", noticeTexts(state))
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestStartupBatchIdentityRejectsChangedPayloadAndKeepsOrder(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	steps := func() []struct {
		V0 string
		V1 store.StartupStep
	} {
		return []struct {
			V0 string
			V1 store.StartupStep
		}{
			{"request-first", store.StartupStepPrompt{Text: "first"}},
			{"request-second", store.StartupStepPrompt{Text: "second"}},
		}
	}
	group := "request"
	if err := state.queueStartupStepsWithIDs(t.Context(), "session-1", steps(), &group); err != nil {
		t.Fatal(err)
	}
	if err := state.queueStartupStepsWithIDs(t.Context(), "session-1", steps(), &group); err != nil {
		t.Fatal(err)
	}
	changed := steps()
	changed = changed[:len(changed)-1]
	if err := state.queueStartupStepsWithIDs(t.Context(), "session-1", changed, &group); err == nil {
		t.Fatal("a changed payload under the same group was accepted")
	}
	rows := loadedStartupDeliveries(t)
	if len(rows) != 2 {
		t.Fatalf("the startup queue holds %d rows, want 2: %+v", len(rows), rows)
	}
	if rows[0].CommandID != "request-first" {
		t.Fatalf("first row = %q, want request-first", rows[0].CommandID)
	}
	if rows[1].CommandID != "request-second" {
		t.Fatalf("second row = %q, want request-second", rows[1].CommandID)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.CancelStartupGroups("session-1", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetStartupDeliveryPhase("request-first", "delivering", nil); err == nil {
		t.Fatal("a cancelled step moved to delivering")
	}
	nine := uint64(9)
	if err := store.SetStartupDeliveryAccepted("request-first", &nine); err == nil {
		t.Fatal("a cancelled step was accepted")
	}
	next, err := store.NextStartupDelivery("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if next == nil {
		t.Fatal("the cancelled group left no step to settle")
	}
	if next.Phase != "cancelling" {
		t.Fatalf("next phase = %q, want cancelling", next.Phase)
	}
}

// Withdrawing a queued prompt before delivery cancels it: nothing is
// submitted when the harness becomes ready, the drain still delivers what is
// queued afterwards, and no durable row is left to send it later.
// Hard-won: 888bd1d6: the composer removed a prompt preview while the durable queue still sent it.
func TestWithdrawingAQueuedStartupPromptBeforeDeliveryCancelsIt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedThreeFindingRounds(t, "session-1")

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("edit me")); err != nil {
		t.Fatalf("queue the prompt: %v", err)
	}
	withdrawn, err := state.TerminalWithdrawStartupPrompt(t.Context(), "session-1", "startup-edit me")
	if err != nil {
		t.Fatalf("withdraw the queued prompt: %v", err)
	}
	if !withdrawn {
		t.Fatal("the queued prompt was not withdrawn")
	}

	publishStartupView(t, manager, readyStartupView())
	if !manager.noRequestWithin(800 * time.Millisecond) {
		t.Fatal("a withdrawn prompt was delivered")
	}

	if !armedReviewChain(t, "session-1") {
		t.Fatal("withdrawing a prompt checked the review chain in")
	}
	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("the edited prompt")); err != nil {
		t.Fatalf("queue the edited prompt: %v", err)
	}
	text, reply := nextSubmit(t, manager)
	if text != "the edited prompt" {
		t.Fatalf("submission = %q, want %q", text, "the edited prompt")
	}
	answerStartupSubmit(t, reply, replyAccepted(1))
	startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "the delivered prompt did not check the review chain in", func() bool {
		return !armedReviewChain(t, "session-1")
	})
	if notices := noticeTexts(state); len(notices) != 0 {
		t.Fatalf("withdrawal posted a notice: %q", notices)
	}
}

func TestSubmitHumanPromptChecksInOnlyForANewAcceptance(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedThreeFindingRounds(t, "session-1")
	view := readyStartupView()
	view.Snapshot.Materialized.AppliedEventOrdinal = 10
	publishStartupView(t, manager, view)
	managed, err := manager.control.Session(t.Context(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	handle := managed.Client()
	published := handle.View()
	if published.Snapshot == nil {
		t.Fatal("the handle's view has no snapshot")
	}
	if ordinal := published.Snapshot.Materialized.AppliedEventOrdinal; ordinal != 10 {
		t.Fatalf("applied event ordinal = %d, want 10", ordinal)
	}
	for _, step := range []struct {
		id       string
		response sessionruntime.ClientSubmitReply
		accepted bool
	}{
		{"failed", replyFailed(refused("not accepted")), false},
		{"replayed", replyAccepted(10), false},
		{"new", replyAccepted(11), true},
	} {
		result := make(chan error, 1)
		go func() {
			_, err := state.submitHumanPrompt(t.Context(), "session-1", &handle, step.id, nil, nil, nil)
			result <- err
		}()
		submitted := manager.nextSubmit()
		if submitted.commandID != step.id {
			t.Fatalf("submitted command = %q, want %q", submitted.commandID, step.id)
		}
		answerStartupSubmit(t, submitted.reply, step.response)
		select {
		case err := <-result:
			if (err == nil) != (step.id != "failed") {
				t.Fatalf("submit_human_prompt(%s) error = %v", step.id, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("submit_human_prompt(%s) did not return", step.id)
		}
		if step.accepted {
			startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "a new acceptance did not check the review chain in", func() bool {
				return !armedReviewChain(t, "session-1")
			})
			continue
		}
		startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "the review host never answered", func() bool {
			_, err := state.ReviewHost().HasOpenReview(t.Context(), "session-1")
			return err == nil
		})
		time.Sleep(50 * time.Millisecond)
		if !armedReviewChain(t, "session-1") {
			t.Fatalf("%s checked the review chain in", step.id)
		}
	}
	if err := state.ReviewHost().Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Once the daemon has started delivering, the prompt is on its way and a
// withdrawal is refused with the fact that it was sent.
func TestWithdrawingAStartupPromptAfterDeliveryStartedIsRefused(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")

	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", queuedPromptAction("already going")); err != nil {
		t.Fatalf("queue the prompt: %v", err)
	}
	publishStartupView(t, manager, readyStartupView())
	text, reply := nextSubmit(t, manager)
	if text != "already going" {
		t.Fatalf("submission = %q, want %q", text, "already going")
	}

	answer, err := state.TerminalWithdrawStartupPrompt(t.Context(), "session-1", "startup-already going")
	if err != nil {
		t.Fatalf("the daemon answers a late withdrawal: %v", err)
	}
	if answer {
		t.Fatal("a prompt being delivered was withdrawn")
	}
	answerStartupSubmit(t, reply, replyAccepted(1))
}
