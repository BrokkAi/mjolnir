package daemon

import (
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	schema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// startupRetryLogs captures what the daemon logs until the test ends.
func startupRetryLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// startupLogLines counts the lines of one level that name commandID.
func startupLogLines(logs *lockedBuffer, level, commandID string) int {
	count := 0
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "level="+level+" ") && strings.Contains(line, commandID) {
			count++
		}
	}
	return count
}

func startupRetryExec(t *testing.T, statement string, args ...any) {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec(statement, args...); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func TestUnreadableStartupStepsEndInEveryPhase(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	cancelled, rejected := "unreadable-group-1", "unreadable-group-2"
	for _, step := range []struct {
		id, phase string
		group     *string
	}{
		{"unreadable-accepted", "accepted", nil},
		{"unreadable-cancelling", "cancelling", nil},
		{"unreadable-rejecting", "rejecting", nil},
		{"unreadable-pending", "pending", nil},
		{"unreadable-group-cancelling", "cancelling", &cancelled},
		{"unreadable-group-pending", "pending", &rejected},
	} {
		if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
			SessionID: "session-1", CommandID: step.id, StepJSON: `{"Prompt":{"text":"` + step.id, GroupID: step.group,
		}}); err != nil {
			t.Fatal(err)
		}
		startupRetryExec(t, "UPDATE startup_steps SET phase=?2 WHERE command_id=?1", step.id, step.phase)
	}
	restart := func() {
		t.Helper()
		if err := state.restoreStartupDeliveries(t.Context()); err != nil {
			t.Fatal(err)
		}
		startupPollUntil(t, 10*time.Second, 5*time.Millisecond, "every unreadable step should end", func() bool {
			return len(loadedStartupDeliveries(t)) == 0
		})
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	for id, want := range map[string]int{
		"unreadable-accepted": 0, "unreadable-cancelling": 0, "unreadable-rejecting": 1,
		"unreadable-pending": 1, "unreadable-group-cancelling": 0, "unreadable-group-pending": 1,
	} {
		if got := startupLogLines(logs, "ERROR", "command_id="+id+" "); got != want {
			t.Errorf("%s logged %d errors, want %d", id, got, want)
		}
	}
	saved, err := store.ListAllDetachedDrafts()
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]bool{}
	for _, draft := range saved {
		texts[draft.Text] = true
	}
	if len(saved) != 2 || !texts[`{"Prompt":{"text":"unreadable-rejecting`] || !texts[`{"Prompt":{"text":"unreadable-pending`] {
		t.Fatalf("saved drafts = %+v, want the two undelivered payloads", saved)
	}
	before := strings.Count(logs.String(), "level=ERROR")
	restart()
	if after := strings.Count(logs.String(), "level=ERROR"); after != before {
		t.Fatalf("a restart logged %d more errors:\n%s", after-before, logs.String())
	}
}

func TestAStartupStepThatCannotBeSettledReportsOnceAndSettlesLater(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	const unreadableDraft = "mjolnir-chat-draft-v1:broken"
	startupTestSeedDraft(t, "session-1", unreadableDraft)
	blockSettlement := func() {
		startupRetryExec(t, `CREATE TRIGGER refuse_settlement BEFORE UPDATE OF phase ON startup_steps
			WHEN NEW.phase IN ('failed','dismissed') BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	}
	// Once a refusal is decided, this daemon tries only its settlement again,
	// also after it could not read the queue for a while.
	waitWhileBlocked := func(commandID string) {
		t.Helper()
		startupTestWaitUntil(t, 10*time.Second, "the settlement to be retried past its attempts", func() bool {
			return startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") >= 2*int(startupStepAttempts)
		})
		outages := strings.Count(logs.String(), "read the startup queue")
		startupRetryExec(t, "ALTER TABLE startup_steps RENAME TO unreadable_steps")
		startupTestWaitUntil(t, 10*time.Second, "the queue read to fail", func() bool {
			return strings.Count(logs.String(), "read the startup queue") > outages+int(startupStepAttempts)
		})
		startupRetryExec(t, "ALTER TABLE unreadable_steps RENAME TO startup_steps")
		retried := startupLogLines(logs, "DEBUG", "command_id="+commandID+" ")
		startupTestWaitUntil(t, 10*time.Second, "the settlement to be retried after the outage", func() bool {
			return startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") > retried+1
		})
		if !manager.noRequestWithin(50 * time.Millisecond) {
			t.Fatalf("%s reached the worker after it was refused", commandID)
		}
		// The outage of the queue has its own report, which can name the step.
		for _, level := range []string{"WARN", "ERROR"} {
			if got := startupLogLines(logs, level, "command_id="+commandID+" error=\"constraint failed"); got != 1 {
				t.Fatalf("%d %s lines for %s, want 1:\n%s", got, level, commandID, logs.String())
			}
		}
		if drafts, err := store.ListAllDetachedDrafts(); err != nil || len(drafts) != 0 {
			t.Fatalf("a refusal that rolled back left drafts %+v (%v)", drafts, err)
		}
		startupRetryExec(t, "DROP TRIGGER refuse_settlement")
	}
	// The conversation is told about each saved draft, at any point after its
	// settlement.
	acceptNotice := func(submit sessionruntime.RemoteSessionRequestSubmit) bool {
		_, isNotice := submit.Command.(core.RelayCommandRecordNotice)
		if isNotice {
			startupTestAccept(submit.Reply, 1)
		}
		return isNotice
	}
	nextPrompt := func(want string) sessionruntime.RemoteSessionRequestSubmit {
		t.Helper()
		submit := startupTestRecvSubmit(t, manager, 10*time.Second, want)
		for acceptNotice(submit) {
			submit = startupTestRecvSubmit(t, manager, 10*time.Second, want)
		}
		if submit.CommandID != want {
			t.Fatalf("submitted %q, want %q", submit.CommandID, want)
		}
		return submit
	}
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\n"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	image := queuedPromptAction("image")
	image.Prompt = []schema.ContentBlock{startupTestImageBlock(t, reference)}

	// The daemon refuses the image itself, before it claims the step.
	blockSettlement()
	startupTestQueue(t, state, image)
	startupTestPublish(t, manager, "session-1", readyStartupView())
	waitWhileBlocked("startup-image")
	startupTestWaitUntil(t, 5*time.Second, "the image prompt to settle", func() bool { return len(startupTestDeliveries(t)) == 0 })
	if discarded, err := store.DiscardDetachedDrafts(core.DefaultWorkspaceID, nil); err != nil || discarded != 1 {
		t.Fatalf("the image prompt left %d drafts (%v), want 1", discarded, err)
	}
	if submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the image prompt's notice"); !acceptNotice(submit) {
		t.Fatalf("submitted %q, want the notice of the saved draft", submit.CommandID)
	}

	// The worker refuses this one.
	blockSettlement()
	startupTestQueue(t, state, queuedPromptAction("refused"))
	startupTestQueue(t, state, queuedPromptAction("behind"))
	submit := nextPrompt("startup-refused")
	submit.Reply.Send(replyFailed(refused("the harness refused the prompt")))
	waitWhileBlocked("startup-refused")
	startupTestAccept(nextPrompt("startup-behind").Reply, 5)
	startupTestWaitUntil(t, 5*time.Second, "the queue to finish", func() bool { return len(startupTestDeliveries(t)) == 0 })
	drafts, err := store.ListAllDetachedDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || drafts[0].Text != "refused" {
		t.Fatalf("detached drafts = %+v, want the refused prompt once", drafts)
	}
	waitForSessionDraftToMatchStore(t, state, "session-1")
	if got := sessionDraftInput(t, state); got != unreadableDraft {
		t.Fatalf("the unreadable session draft changed: %q", got)
	}
	explained := false
	for _, notice := range noticeTexts(state) {
		explained = explained || (strings.Contains(notice, "choose Drafts") && strings.Contains(notice, "the harness refused the prompt"))
	}
	if !explained {
		t.Fatalf("nobody was told where the prompt went: %q", noticeTexts(state))
	}
	startupTestCancelAndJoin(t, state)
}

// Hard-won: #2261: a sender was told its message was not delivered, and the message was then delivered.
func TestASenderIsToldOnlyAboutAMessageThatHasEnded(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	sender := runtimeTestSession("sender-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&sender); err != nil {
		t.Fatal(err)
	}
	startupRetryExec(t, `CREATE TRIGGER refuse_settlement BEFORE UPDATE OF phase ON startup_steps
		WHEN NEW.phase='failed' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	if err := state.queueStartupSessionMessage(t.Context(), "session-1", queuedSessionMessage{
		RequestID: "bring-logs", SenderID: "sender-1", SenderTitle: "sender", Text: "bring the logs", CreatedAtMs: 5,
	}); err != nil {
		t.Fatal(err)
	}
	commandID := core.GeneratedPromptSessionMessageTurn.CommandID("bring-logs")
	eventExists := func(key string) bool {
		t.Helper()
		exists, err := store.MailboxEventExists(key)
		if err != nil {
			t.Fatal(err)
		}
		return exists
	}
	setState := func(want core.SessionState) {
		t.Helper()
		session, found := state.SessionRecord("session-1")
		if !found {
			t.Fatal("the starting session is not published")
		}
		session.State = want
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		startupTestWaitUntil(t, 5*time.Second, "the session state to be published", func() bool {
			current, known := state.SessionState("session-1")
			return known && current == want
		})
	}
	setState(core.SessionStateError)
	startupTestWaitUntil(t, 10*time.Second, "the settlement to be retried past the step's attempts", func() bool {
		return startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") >= 2*int(startupStepAttempts)
	})
	if eventExists("undelivered-" + commandID) {
		t.Fatal("the sender was told the message was not delivered while it could still be")
	}

	// The session recovers before the settlement can be saved.
	setState(core.SessionStateProvisioning)
	startupRetryExec(t, "DROP TRIGGER refuse_settlement")
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestWaitUntil(t, 10*time.Second, "the message to be delivered", func() bool {
		return eventExists("session-message-bring-logs") && len(startupTestDeliveries(t)) == 0
	})
	if eventExists("undelivered-" + commandID) {
		t.Fatal("the sender was told that a delivered message was not delivered")
	}
	startupTestCancelAndJoin(t, state)
}

// Hard-won: #2261: failed store writes used up a step's attempts, so a prompt the worker had accepted was reported as failed.
func TestOnlyFailedDeliveriesUseUpAStartupStep(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	startupTestPublish(t, manager, "session-1", readyStartupView())
	refusePhase := func(phase string) string {
		return `CREATE TRIGGER refuse_write BEFORE UPDATE OF phase ON startup_steps
			WHEN NEW.phase='` + phase + `' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	}
	const allowWrites = "DROP TRIGGER refuse_write"
	// outage runs block and returns what ends it, at the latest with the test.
	outage := func(t *testing.T, block, allow string) func() {
		t.Helper()
		startupRetryExec(t, block)
		end := sync.OnceFunc(func() { startupRetryExec(t, allow) })
		t.Cleanup(end)
		return end
	}
	queuePrompt := func(t *testing.T, name string) {
		t.Helper()
		if err := state.queueStartupStepsWithIDs(t.Context(), "session-1", []struct {
			V0 string
			V1 store.StartupStep
		}{{name, store.StartupStepApiPrompt{Text: name}}}, &name); err != nil {
			t.Fatal(err)
		}
	}
	phaseOf := func(t *testing.T, commandID string) string {
		t.Helper()
		step, err := store.LoadStartupDelivery(commandID)
		if err != nil || step == nil {
			t.Fatalf("step %s = %+v, %v", commandID, step, err)
		}
		return step.Phase
	}
	outlastAttempts := func(t *testing.T, commandID string) {
		t.Helper()
		startupTestWaitUntil(t, 10*time.Second, "the failed write to be retried past the step's attempts", func() bool {
			return startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") >= 2*int(startupStepAttempts)
		})
	}
	for _, tc := range []struct{ name, block, allow string }{
		{"the acceptance", refusePhase("accepted"), allowWrites},
		{"the child's awaited turn", "ALTER TABLE subagent_handbacks RENAME TO unwritable_handbacks",
			"ALTER TABLE unwritable_handbacks RENAME TO subagent_handbacks"},
		{"the final phase", refusePhase("done"), allowWrites},
	} {
		t.Run("cannot save "+tc.name, func(t *testing.T) {
			commandID := "accepted-" + strings.Fields(tc.name)[1]
			end := outage(t, tc.block, tc.allow)
			queuePrompt(t, commandID)
			startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, commandID).Reply, 7)
			outlastAttempts(t, commandID)
			if !manager.noRequestWithin(50 * time.Millisecond) {
				t.Fatal("the worker was asked again for a step it had accepted")
			}
			end()
			startupTestWaitUntil(t, 5*time.Second, "the accepted step to finish", func() bool { return phaseOf(t, commandID) == "done" })
		})
	}
	t.Run("cannot clear the sent draft", func(t *testing.T) {
		const sent, commandID = "typed before attaching", "accepted-draft"
		startupTestSeedDraft(t, "session-1", sent)
		draft := sent
		// Both writes fail, as they do while the store is unavailable.
		endAcceptance := outage(t, refusePhase("accepted"), allowWrites)
		endClear := outage(t, `CREATE TRIGGER refuse_clear BEFORE UPDATE OF draft_input ON sessions
			WHEN NEW.draft_input='' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`, "DROP TRIGGER refuse_clear")
		if err := state.queueStartupStepsWithIDs(t.Context(), "session-1", []struct {
			V0 string
			V1 store.StartupStep
		}{{commandID, store.StartupStepPrompt{Text: sent, InheritedDraft: &draft}}}, nil); err != nil {
			t.Fatal(err)
		}
		startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, commandID).Reply, 9)
		outlastAttempts(t, commandID)
		// The acceptance alone does not end the step while the draft remains.
		endAcceptance()
		retried := startupLogLines(logs, "DEBUG", "command_id="+commandID+" ")
		startupTestWaitUntil(t, 10*time.Second, "the clear to be retried", func() bool {
			return len(startupTestDeliveries(t)) == 0 || startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") > retried+1
		})
		endClear()
		startupTestWaitUntil(t, 5*time.Second, "the accepted step to finish", func() bool { return len(startupTestDeliveries(t)) == 0 })
		waitForSessionDraftToMatchStore(t, state, "session-1")
		if got := sessionDraftInput(t, state); got != "" {
			t.Fatalf("the sent prompt is still in the draft: %q", got)
		}
		if !manager.noRequestWithin(50 * time.Millisecond) {
			t.Fatal("the worker was asked again for a step it had accepted")
		}
	})
	t.Run("cannot save the claim", func(t *testing.T) {
		end := outage(t, refusePhase("delivering"), allowWrites)
		queuePrompt(t, "unclaimed")
		outlastAttempts(t, "unclaimed")
		end()
		startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, "the prompt after the outage").Reply, 8)
		startupTestWaitUntil(t, 5*time.Second, "the claimed step to finish", func() bool { return phaseOf(t, "unclaimed") == "done" })
	})
	t.Run("cannot save a peer message", func(t *testing.T) {
		// RAISE would break a constraint, which is no failure of the store.
		end := outage(t, `CREATE TRIGGER refuse_write BEFORE INSERT ON mailbox_outbox
			BEGIN INSERT INTO missing_table VALUES (1); END`, allowWrites)
		if err := state.queueStartupSessionMessage(t.Context(), "session-1", queuedSessionMessage{
			RequestID: "note", SenderID: "sender-1", SenderTitle: "sender", Text: "a note", CreatedAtMs: 5,
		}); err != nil {
			t.Fatal(err)
		}
		commandID := core.GeneratedPromptSessionMessageTurn.CommandID("note")
		outlastAttempts(t, commandID)
		end()
		startupTestWaitUntil(t, 5*time.Second, "the message to be delivered", func() bool {
			exists, err := store.MailboxEventExists("session-message-note")
			return err == nil && exists && len(startupTestDeliveries(t)) == 0
		})
	})
	t.Run("cannot reach the worker", func(t *testing.T) {
		// Failed claims before the first delivery leave it all its attempts.
		end := outage(t, refusePhase("delivering"), allowWrites)
		queuePrompt(t, "unreachable")
		outlastAttempts(t, "unreachable")
		end()
		for range startupStepAttempts {
			startupTestRecvSubmit(t, manager, 10*time.Second, "another delivery").Reply.Send(replyFailed(client.SubmitFailureFrom("the worker could not be reached")))
		}
		startupTestWaitUntil(t, 5*time.Second, "the undeliverable step to end", func() bool { return phaseOf(t, "unreachable") == "failed" })
		if !manager.noRequestWithin(50 * time.Millisecond) {
			t.Fatal("the worker was asked again after the last attempt")
		}
	})
	startupTestCancelAndJoin(t, state)
}

// What follows from an accepted step is saved with the acceptance: a failed
// save leaves neither behind, and a step that is accepted has nothing left to
// apply to what came after it.
func TestAcceptingAStartupStepSavesItsEffectsWithIt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1", "child-1")
	state := durableRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	child := runtimeTestSession("child-1", core.DefaultWorkspaceID, core.SessionStateProvisioning)
	relation := runtimeTestSubagent("child-1", "session-1")
	if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	startupTestWaitUntil(t, 5*time.Second, "the child to be published", func() bool {
		_, known := state.SessionState("child-1")
		return known
	})
	startupTestPublish(t, manager, "session-1", readyStartupView())
	startupTestPublish(t, manager, "child-1", readyStartupView())
	const refuseAcceptance = `CREATE TRIGGER refuse_acceptance AFTER UPDATE OF phase ON startup_steps
		WHEN NEW.phase='accepted' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	const refuseDone = `CREATE TRIGGER refuse_done BEFORE UPDATE OF phase ON startup_steps
		WHEN NEW.phase='done' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	queue := func(sessionID, commandID string, step store.StartupStep, group *string) {
		t.Helper()
		if err := state.queueStartupStepsWithIDs(t.Context(), sessionID, []struct {
			V0 string
			V1 store.StartupStep
		}{{commandID, step}}, group); err != nil {
			t.Fatal(err)
		}
	}
	outlastAttempts := func(commandID string) {
		t.Helper()
		retried := startupLogLines(logs, "DEBUG", "command_id="+commandID+" ")
		startupTestWaitUntil(t, 10*time.Second, "the failed write to be retried", func() bool {
			return startupLogLines(logs, "DEBUG", "command_id="+commandID+" ") >= retried+2*int(startupStepAttempts)
		})
	}
	phaseOf := func(commandID string) string {
		t.Helper()
		step, err := store.LoadStartupDelivery(commandID)
		if err != nil || step == nil {
			t.Fatalf("step %s = %+v, %v", commandID, step, err)
		}
		return step.Phase
	}
	awaited := func() *uint64 {
		t.Helper()
		report, err := store.LoadSubagentReport("child-1")
		if err != nil {
			t.Fatal(err)
		}
		return report.AwaitedOrdinal
	}
	savedDraft := func() string {
		t.Helper()
		record, err := store.ReadDurableSessionRecord("session-1")
		if err != nil || record == nil {
			t.Fatalf("session-1 = %+v, %v", record, err)
		}
		return record.DraftInput
	}

	const sent = "typed before attaching"
	draft, group := sent, "a later prompt"
	startupTestSeedDraft(t, "session-1", sent)
	startupRetryExec(t, refuseAcceptance)
	queue("session-1", "prompt", store.StartupStepPrompt{Text: sent, InheritedDraft: &draft}, nil)
	startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, "the prompt").Reply, 9)
	outlastAttempts("prompt")
	if got := savedDraft(); got != sent {
		t.Fatalf("the draft was changed to %q by an acceptance that was not saved", got)
	}
	queue("child-1", "child-prompt", store.StartupStepApiPrompt{Text: "go on"}, &group)
	startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, "the child's prompt").Reply, 7)
	outlastAttempts("child-prompt")
	if got := awaited(); got != nil {
		t.Fatalf("the parent waits for turn %d of an acceptance that was not saved", *got)
	}

	startupRetryExec(t, refuseDone)
	startupRetryExec(t, "DROP TRIGGER refuse_acceptance")
	startupTestWaitUntil(t, 5*time.Second, "both acceptances to be saved", func() bool {
		return phaseOf("prompt") == "accepted" && phaseOf("child-prompt") == "accepted"
	})
	if got := savedDraft(); got != "" {
		t.Fatalf("the sent prompt is still in the draft: %q", got)
	}
	if got := awaited(); got == nil || *got != 7 {
		t.Fatalf("awaited turn = %v, want 7", got)
	}

	// The same text is typed again before the step is finished.
	startupTestSeedDraft(t, "session-1", sent)
	outlastAttempts("prompt")
	startupTestCancelAndJoin(t, state)
	if err := state.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	outlastAttempts("prompt")
	startupRetryExec(t, "DROP TRIGGER refuse_done")
	startupTestWaitUntil(t, 5*time.Second, "the accepted steps to finish", func() bool { return len(startupTestDeliveries(t)) == 0 })
	if got := savedDraft(); got != sent {
		t.Fatalf("the new draft was replaced by %q", got)
	}
	if !manager.noRequestWithin(50 * time.Millisecond) {
		t.Fatal("the worker was asked again for a step it had accepted")
	}
	startupTestCancelAndJoin(t, state)
}

// Cancelling a child's startup prompt after its worker took the prompt keeps
// the turn the parent waits for: when the daemon holds the worker's answer but
// could not save it, when it has only the worker's projected receipt, and when
// the worker took its seeded prompt while the daemon still watched an earlier
// step (#2351).
func TestCancellingAChildsStartupPromptKeepsTheTurnItsWorkerTook(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1", "answered", "projected", "seeded")
	state := durableRuntimeStateWithManager(t, manager)
	// The drain waits in its backoff after a failed save until it is cancelled.
	state.startupRetryBackoff = time.Hour
	insertStartingSession(t, state, "")
	var seededGroup string
	for _, childID := range []string{"answered", "projected", "seeded"} {
		child := runtimeTestSession(childID, core.DefaultWorkspaceID, core.SessionStateProvisioning)
		relation := runtimeTestSubagent(childID, "session-1")
		if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false); err != nil {
			t.Fatal(err)
		}
		if childID == "seeded" {
			seededGroup = relation.StartupGroupID()
		}
		startupTestWaitUntil(t, 5*time.Second, "the child to be published", func() bool {
			_, known := state.SessionState(childID)
			return known
		})
		startupTestPublish(t, manager, childID, readyStartupView())
	}
	queue := func(childID, group string, followup store.StartFollowup) {
		t.Helper()
		if err := state.queueAPIFollowup(t.Context(), childID, group, followup); err != nil {
			t.Fatal(err)
		}
	}
	project := func(childID, commandID string, ordinal uint64) {
		t.Helper()
		startupRetryExec(t, `INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES(?1)`, childID)
		startupRetryExec(t, `INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest)
			VALUES(?1,?2,?3,'digest')`, childID, commandID, ordinal)
	}
	dismissed := func(childID string) {
		t.Helper()
		startupTestWaitUntil(t, 5*time.Second, "the cancelled step to be dismissed", func() bool {
			next, err := store.NextStartupDelivery(childID)
			if err != nil {
				t.Fatal(err)
			}
			return next == nil
		})
	}
	cancel := func(childID string) {
		t.Helper()
		if err := state.cancelAPIFollowup(t.Context(), childID); err != nil {
			t.Fatal(err)
		}
		dismissed(childID)
	}
	// awaited is the turn the parent waits for, 0 when none is recorded.
	awaited := func(childID string) uint64 {
		t.Helper()
		report, err := store.LoadSubagentReport(childID)
		if err != nil {
			t.Fatal(err)
		}
		if report.AwaitedOrdinal == nil {
			return 0
		}
		return *report.AwaitedOrdinal
	}

	// The worker answers, saving the answer fails, and the cancel comes before
	// a retry. The worker's receipt has not been projected yet.
	answered := store.StartupStepID("answered-group", "prompt")
	startupRetryExec(t, `CREATE TRIGGER refuse_acceptance AFTER UPDATE OF phase ON startup_steps
		WHEN NEW.phase='accepted' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	queue("answered", "answered-group", store.StartFollowup{Prompt: ptr("go on")})
	startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, "the answered prompt").Reply, 7)
	startupTestWaitUntil(t, 10*time.Second, "saving the answer to fail", func() bool {
		return startupLogLines(logs, "WARN", "command_id="+answered+" ") > 0
	})
	startupRetryExec(t, "DROP TRIGGER refuse_acceptance")
	// Recording the turn fails too: the step stays cancelled, holding the
	// answer, and the next daemon records the turn as it dismisses the step.
	startupRetryExec(t, `CREATE TRIGGER refuse_turn BEFORE INSERT ON subagent_handbacks
		BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	warned := startupLogLines(logs, "WARN", "command_id="+answered+" ")
	if err := state.cancelAPIFollowup(t.Context(), "answered"); err != nil {
		t.Fatal(err)
	}
	startupTestWaitUntil(t, 10*time.Second, "the dismissal to fail or finish", func() bool {
		step, err := store.LoadStartupDelivery(answered)
		if err != nil {
			t.Fatal(err)
		}
		return startupLogLines(logs, "WARN", "command_id="+answered+" ") > warned || step == nil || step.Phase == "dismissed"
	})
	if step, err := store.LoadStartupDelivery(answered); err != nil || step == nil || step.Phase != "cancelling" ||
		step.AcceptedOrdinal == nil || *step.AcceptedOrdinal != 7 {
		t.Errorf("the cancelled step after a failed dismissal = %+v, %v; want it cancelling with answer 7", step, err)
	}
	if got := awaited("answered"); got != 0 {
		t.Errorf("awaited turn = %d before the dismissal was saved", got)
	}
	startupTestCancelAndJoin(t, state)
	startupRetryExec(t, "DROP TRIGGER refuse_turn")
	if err := state.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	dismissed("answered")
	if got := awaited("answered"); got != 7 {
		t.Errorf("awaited turn after cancelling a held answer = %d, want 7", got)
	}

	// The worker takes the prompt and its receipt is projected, but the cancel
	// comes before the daemon has the worker's answer.
	projected := store.StartupStepID("projected-group", "prompt")
	queue("projected", "projected-group", store.StartFollowup{Prompt: ptr("go on")})
	submit := startupTestRecvSubmit(t, manager, 10*time.Second, "the projected prompt")
	project("projected", projected, 5)
	cancel("projected")
	if got := awaited("projected"); got != 5 {
		t.Errorf("awaited turn after cancelling a projected receipt = %d, want 5", got)
	}
	startupTestAccept(submit.Reply, 5)

	// The worker has its seeded prompt from its launch and takes it while the
	// daemon still waits for the model setting's result, with the prompt's
	// step not yet claimed.
	queue("seeded", seededGroup, store.StartFollowup{Model: ptr("model"), Prompt: ptr("go on")})
	startupTestWaitUntil(t, 5*time.Second, "the model setting to be watched", func() bool {
		step, err := store.LoadStartupDelivery(store.StartupStepID(seededGroup, "model"))
		if err != nil {
			t.Fatal(err)
		}
		return step != nil && step.Phase == "delivering"
	})
	project("seeded", store.StartupStepID(seededGroup, "prompt"), 4)
	cancel("seeded")
	if got := awaited("seeded"); got != 4 {
		t.Errorf("awaited turn after cancelling a seeded prompt = %d, want 4", got)
	}
	if !manager.noRequestWithin(10 * time.Millisecond) {
		t.Error("the daemon submitted a seeded step")
	}
	startupTestCancelAndJoin(t, state)
}

// A store that the queue cannot use says nothing about the step's delivery: one
// notice and one warning report the outage, and nothing says that the step may
// have been accepted. A delivery that fails between outages is still reported.
func TestTheStartupQueueReportsAStoreOutageOnce(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := startupRetryLogs(t)
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = time.Millisecond
	insertStartingSession(t, state, "")
	startupTestPublish(t, manager, "session-1", readyStartupView())
	const outageNotice, deliveryNotice = "Mjolnir cannot use its database: ", "delivery may have been accepted"
	// refuseWrite makes saving phase fail as a broken store does: a phase is no
	// JSON. RAISE would break a constraint, which is no failure of the store.
	refuseWrite := func(t *testing.T, phase string) (repair func()) {
		t.Helper()
		startupRetryExec(t, `CREATE TRIGGER refuse_write BEFORE UPDATE OF phase ON startup_steps
			WHEN NEW.phase='`+phase+`' BEGIN SELECT json(NEW.phase); END`)
		repair = sync.OnceFunc(func() { startupRetryExec(t, "DROP TRIGGER refuse_write") })
		t.Cleanup(repair)
		return repair
	}
	// enqueue saves a step that no queue delivers yet.
	enqueue := func(t *testing.T, commandID string) store.StartupDelivery {
		t.Helper()
		startupTestCancelAndJoin(t, state)
		encoded, err := core.SerdeJSON(store.StartupStep(store.StartupStepApiPrompt{Text: commandID}))
		if err != nil {
			t.Fatal(err)
		}
		delivery := store.StartupDelivery{SessionID: "session-1", CommandID: commandID, StepJSON: string(encoded), GroupID: &commandID}
		if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{delivery}); err != nil {
			t.Fatal(err)
		}
		return delivery
	}
	notices := func(text string) int {
		count := 0
		for _, notice := range noticeTexts(state) {
			if strings.Contains(notice, text) {
				count++
			}
		}
		return count
	}
	// outlast waits until the outage outlasted a step's attempts, and returns
	// how much was reported since the log had the given length.
	outlast := func(t *testing.T, commandID string, from int) (warnings, errors int) {
		t.Helper()
		since := func(level string) int {
			count := 0
			for line := range strings.Lines(logs.String()[from:]) {
				if strings.Contains(line, "level="+level+" ") && strings.Contains(line, "command_id="+commandID+" ") {
					count++
				}
			}
			return count
		}
		startupTestWaitUntil(t, 10*time.Second, "the store to be tried past the step's attempts", func() bool {
			return since("DEBUG") >= 2*int(startupStepAttempts)
		})
		return since("WARN"), since("ERROR")
	}
	finish := func(t *testing.T, commandID string) {
		t.Helper()
		startupTestWaitUntil(t, 5*time.Second, commandID+" to finish", func() bool { return startupStorePhase(t, commandID) == "done" })
	}
	for _, tc := range []struct {
		name, commandID, logged string
		block                   func(t *testing.T) (repair func())
		// sent: the worker accepts the step before the store fails.
		sent bool
	}{
		{"cannot read the queue", "unread", `""`, func(t *testing.T) func() { return startupUnreadable(t, "startup_steps") }, false},
		{"cannot save the claim", "unclaimed", "unclaimed", func(t *testing.T) func() { return refuseWrite(t, "delivering") }, false},
		{"cannot save the acceptance", "unsaved", "unsaved", func(t *testing.T) func() { return refuseWrite(t, "accepted") }, true},
		{"cannot save the final phase", "unfinished", "unfinished", func(t *testing.T) func() { return refuseWrite(t, "done") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outages, deliveries, from := notices(outageNotice), notices(deliveryNotice), len(logs.String())
			delivery := enqueue(t, tc.commandID)
			repair := tc.block(t)
			state.startPersistedStartupDelivery(delivery.SessionID)
			if tc.sent {
				startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, tc.commandID).Reply, 7)
			}
			if warnings, errors := outlast(t, tc.logged, from); warnings != 1 || errors != 0 {
				t.Errorf("the outage logged %d warnings and %d errors, want one warning:\n%s", warnings, errors, logs.String()[from:])
			}
			if got := notices(deliveryNotice) - deliveries; got != 0 {
				t.Errorf("%d notices say that the step may have been accepted: %q", got, noticeTexts(state))
			}
			if got := notices(outageNotice) - outages; got != 1 {
				t.Errorf("%d notices about the store, want 1: %q", got, noticeTexts(state))
			}
			if !manager.noRequestWithin(50 * time.Millisecond) {
				t.Fatal("the worker was asked during the outage")
			}
			repair()
			if !tc.sent {
				startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, tc.commandID).Reply, 7)
			}
			finish(t, tc.commandID)
		})
	}
	t.Run("a failed delivery between two outages", func(t *testing.T) {
		const commandID = "retried"
		outages, deliveries, from := notices(outageNotice), notices(deliveryNotice), len(logs.String())
		delivery := enqueue(t, commandID)
		repair := refuseWrite(t, "delivering")
		state.startPersistedStartupDelivery(delivery.SessionID)
		outlast(t, commandID, from)
		repair()
		submit := startupTestRecvSubmit(t, manager, 10*time.Second, commandID)
		repair = refuseWrite(t, "delivering")
		between := len(logs.String())
		submit.Reply.Send(replyFailed(client.SubmitFailureFrom("the worker could not be reached")))
		// The failed delivery and the second outage are reported once each.
		if warnings, errors := outlast(t, commandID, between); warnings != 2 || errors != 0 {
			t.Errorf("%d warnings and %d errors after the first outage, want two warnings:\n%s", warnings, errors, logs.String()[between:])
		}
		if got := notices(deliveryNotice) - deliveries; got != 1 {
			t.Errorf("%d notices about the failed delivery, want 1: %q", got, noticeTexts(state))
		}
		if got := notices(outageNotice) - outages; got != 2 {
			t.Errorf("%d notices about two outages: %q", got, noticeTexts(state))
		}
		repair()
		startupTestAccept(startupTestRecvSubmit(t, manager, 10*time.Second, commandID).Reply, 8)
		finish(t, commandID)
	})
	startupTestCancelAndJoin(t, state)
}

// Only a step that was claimed for delivery can have reached the worker. One
// that fails before it is ever sent says that it will be tried again; one that
// an earlier round or daemon claimed may have been accepted, although this
// round failed before sending it.
func TestOnlyASentStartupStepIsReportedAsPossiblyAccepted(t *testing.T) {
	const unsent, mayBeAccepted = "It has not been sent yet and will be tried again.", "delivery may have been accepted"
	for _, tc := range []struct {
		name, phase, want, unwanted string
	}{
		{"never sent", "pending", unsent, mayBeAccepted},
		{"claimed before a restart", "delivering", mayBeAccepted, unsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !startupPromptTestStore(t) {
				return
			}
			manager := newTestRemoteManager(t, "session-1")
			state := durableRuntimeStateWithManager(t, manager)
			insertStartingSession(t, state, "")
			// A stopped session fails the wait for it before anything is sent.
			withOwner(state, func(owner *runtimeStateOwner) struct{} {
				owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
					sessions.GetMut("session-1").State = core.SessionStateStopped
					return nil
				})
				return struct{}{}
			})
			encoded, err := core.SerdeJSON(store.StartupStep(store.StartupStepPrompt{Text: "queued prompt"}))
			if err != nil {
				t.Fatal(err)
			}
			delivery := store.StartupDelivery{SessionID: "session-1", CommandID: "prompt", StepJSON: string(encoded)}
			if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{delivery}); err != nil {
				t.Fatal(err)
			}
			if tc.phase != "pending" {
				if err := store.SetStartupDeliveryPhase(delivery.CommandID, tc.phase, nil); err != nil {
					t.Fatal(err)
				}
			}
			state.startPersistedStartupDelivery(delivery.SessionID)
			waitForStartupPause(t, state)
			startupTestCancelAndJoin(t, state)
			var saved []string
			for _, notice := range noticeTexts(state) {
				if strings.Contains(notice, "remains saved") {
					saved = append(saved, notice)
				}
			}
			if len(saved) != 1 || !strings.Contains(saved[0], tc.want) || strings.Contains(saved[0], tc.unwanted) {
				t.Fatalf("notices = %q, want one that says %q", saved, tc.want)
			}
			if got := startupStorePhase(t, delivery.CommandID); got != tc.phase {
				t.Fatalf("phase = %q, want %q", got, tc.phase)
			}
			if !manager.noRequestWithin(50 * time.Millisecond) {
				t.Fatal("the step was sent to a stopped session")
			}
		})
	}
}
