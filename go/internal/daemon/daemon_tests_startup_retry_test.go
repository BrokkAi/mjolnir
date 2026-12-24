package daemon

import (
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"

	schema "github.com/BrokkAi/acp-go/schema"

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
		if err := state.restoreStartupDeliveries(t.Context(), startupCancellation(t)); err != nil {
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
		for _, level := range []string{"WARN", "ERROR"} {
			if got := startupLogLines(logs, level, "command_id="+commandID+" "); got != 1 {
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
		t.Fatalf("the draft that could not be merged changed: %q", got)
	}
	explained := false
	for _, notice := range noticeTexts(state) {
		explained = explained || strings.Contains(notice, "saved as a detached draft")
	}
	if !explained {
		t.Fatalf("nobody was told where the prompt went: %q", noticeTexts(state))
	}
	startupTestCancelAndJoin(t, state)
}
