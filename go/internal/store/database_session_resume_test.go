package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// resumeIntentFixture saves a session and returns an intent for its bound
// environment.
func resumeIntentFixture(t *testing.T, id string, state core.SessionState) (core.SessionRecord, SessionResumeIntent) {
	t.Helper()
	record := session(id, "project")
	record.State = state
	mailboxTestMust(t, SaveSession(&record))
	environment, err := SessionEnvironment(id)
	mailboxTestMust(t, err)
	return record, SessionResumeIntent{
		SessionID:            id,
		OperationID:          "resume-op-1",
		Phase:                SessionResumePhaseRepairing,
		BindingEnvironmentID: environment.ID,
		Origin:               SessionResumeOriginParent,
		RequestJSON:          []byte(`{"discard_queue":true}`),
	}
}

func resumeIntentOf(t *testing.T, id string) *SessionResumeIntent {
	t.Helper()
	intent, err := LoadSessionResumeIntent(id)
	mailboxTestMust(t, err)
	return intent
}

func TestSessionResumeIntentAcceptanceIsIdempotentAndExclusive(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_RESUME_INTENT_ACCEPT") {
		return
	}
	_, intent := resumeIntentFixture(t, "resume-accept", core.SessionStateError)

	refused := 0
	err := AcceptSessionResumeIntent(intent, func() bool { refused++; return false })
	if !errors.Is(err, core.ErrOperationCancelled) || refused != 1 || resumeIntentOf(t, intent.SessionID) != nil {
		t.Fatalf("denied grant: err %v after %d questions, row %+v; want a cancellation and no row", err, refused, resumeIntentOf(t, intent.SessionID))
	}
	mailboxTestMust(t, AcceptSessionResumeIntent(intent, nil))
	boot := "boot-1"
	mailboxTestMust(t, PublishSessionResumeCheckout(intent.SessionID, intent.OperationID, &boot))
	if err := PublishSessionResumeCheckout(intent.SessionID, intent.OperationID, nil); !errors.Is(err, ErrSessionResumeIntentStale) {
		t.Fatalf("repeated publication: %v", err)
	}

	// The same operation again keeps what the first pass recorded, and is not
	// asked for a grant: its row already exists.
	again := intent
	again.ReopenedKept, again.CheckoutSwapBootID = true, nil
	mailboxTestMust(t, AcceptSessionResumeIntent(again, func() bool { t.Fatal("re-acceptance asked for a grant"); return false }))
	stored := resumeIntentOf(t, intent.SessionID)
	if stored.Phase != SessionResumePhaseCheckoutPublished || stored.ReopenedKept || stored.CheckoutSwapBootID == nil || *stored.CheckoutSwapBootID != boot ||
		!reflect.DeepEqual(stored.RequestJSON, intent.RequestJSON) || stored.Origin != SessionResumeOriginParent {
		t.Fatalf("re-acceptance changed the row: %+v", stored)
	}

	other := intent
	other.OperationID = "resume-op-2"
	if err := AcceptSessionResumeIntent(other, nil); !errors.Is(err, ErrSessionResumeIntentConflict) {
		t.Fatalf("a second operation: %v, want ErrSessionResumeIntentConflict", err)
	}
	// Only the owning operation edits or retires the row.
	if err := PublishSessionResumeCheckout(intent.SessionID, other.OperationID, nil); !errors.Is(err, ErrSessionResumeIntentStale) {
		t.Fatalf("a stale operation recorded a boot: %v", err)
	}
	mailboxTestMust(t, DeleteSessionResumeIntent(intent.SessionID, other.OperationID))
	if resumeIntentOf(t, intent.SessionID) == nil {
		t.Fatal("another operation retired the row")
	}
	mailboxTestMust(t, DeleteSessionResumeIntent(intent.SessionID, intent.OperationID))
	if resumeIntentOf(t, intent.SessionID) != nil {
		t.Fatal("the owning operation did not retire the row")
	}

	// A binding that is not the session's refuses without a row.
	_, wrong := resumeIntentFixture(t, "resume-wrong-binding", core.SessionStateError)
	wrong.BindingEnvironmentID = "not-bound"
	if err := AcceptSessionResumeIntent(wrong, nil); !errors.Is(err, ErrSessionResumeIntentStale) || resumeIntentOf(t, wrong.SessionID) != nil {
		t.Fatalf("wrong binding: %v", err)
	}
}

// The reopen and the intent are one decision: a refused grant leaves the
// stopped record, the retiring environment and the intent table as they were.
func TestReopenKeptEnvironmentAcceptsTheResumeIntentAtomically(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_RESUME_INTENT_REOPEN") {
		return
	}
	const id = "resume-reopen"
	stopped, environment := reopenKeptFixture(t, id)
	intent := SessionResumeIntent{
		SessionID: id, OperationID: "resume-op-1", Phase: SessionResumePhaseRepairing,
		BindingEnvironmentID: environment.ID, Origin: SessionResumeOriginOrdinary, ReopenedKept: true,
		RequestJSON: []byte(`{"discard_queue":true}`),
	}
	before := reopenKeptSnapshot(t, id, environment.ID)
	err := ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), &intent, func() bool { return false })
	if !errors.Is(err, core.ErrOperationCancelled) || resumeIntentOf(t, id) != nil {
		t.Fatalf("denied grant: %v, row %+v", err, resumeIntentOf(t, id))
	}
	if after := reopenKeptSnapshot(t, id, environment.ID); after != before {
		t.Fatalf("a denied reopen changed the store:\nbefore %s\nafter  %s", before, after)
	}

	// An intent for another environment refuses the reopen as a whole.
	wrong := intent
	wrong.BindingEnvironmentID = "other"
	if err := ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), &wrong, nil); err == nil {
		t.Fatal("reopened with an intent for another environment")
	}
	if after := reopenKeptSnapshot(t, id, environment.ID); after != before || resumeIntentOf(t, id) != nil {
		t.Fatal("a refused intent left the reopen committed")
	}

	mailboxTestMust(t, ReopenKeptEnvironment(ptrTo(reopenKeptRecord(stopped)), &intent, func() bool { return true }))
	stored := resumeIntentOf(t, id)
	durable, err := ReadDurableSessionRecord(id)
	mailboxTestMust(t, err)
	if stored == nil || !stored.ReopenedKept || durable.State != core.SessionStateError {
		t.Fatalf("after a granted reopen: row %+v, state %v", stored, durable.State)
	}
}

// Every write that ends or replaces the repair retires its row in the same
// commit, so a later daemon never replays a finished or superseded Resume.
func TestSessionResumeIntentIsRetiredByTheWriteThatEndsTheRepair(t *testing.T) {
	if !mailboxIsolatedChild(t, t.Name(), "MJ_TEST_RESUME_INTENT_RETIRE") {
		return
	}
	connect := func(id string, operationID *string) error {
		_, err := markSessionWorkerConnectedInWorkspaceTo(DatabasePath(), id, nil, "2030-01-01T00:00:00Z", false, nil, operationID)
		return err
	}

	_, done := resumeIntentFixture(t, "resume-running", core.SessionStateError)
	done.Origin = SessionResumeOriginParent
	mailboxTestMust(t, AcceptSessionResumeIntent(done, nil))
	stale := "resume-op-stale"
	mailboxTestMust(t, connect(done.SessionID, &stale))
	if resumeIntentOf(t, done.SessionID) == nil {
		t.Fatal("publishing Running for another operation retired the row")
	}
	mailboxTestMust(t, connect(done.SessionID, &done.OperationID))
	durable, err := ReadDurableSessionRecord(done.SessionID)
	mailboxTestMust(t, err)
	if row := resumeIntentOf(t, done.SessionID); row == nil || row.Phase != SessionResumePhasePostRunning || durable.State != core.SessionStateRunning {
		t.Fatalf("publishing Running left row %+v, state %v", resumeIntentOf(t, done.SessionID), durable.State)
	}

	_, fanOut := resumeIntentFixture(t, "resume-post-running", core.SessionStateError)
	mailboxTestMust(t, AcceptSessionResumeIntent(fanOut, nil))
	mailboxTestMust(t, connect(fanOut.SessionID, &fanOut.OperationID))
	if stored := resumeIntentOf(t, fanOut.SessionID); stored == nil || stored.Phase != SessionResumePhasePostRunning {
		t.Fatalf("publishing Running for a parent left %+v, want post_running", stored)
	}
	boot := "boot-1"
	if err := PublishSessionResumeCheckout(fanOut.SessionID, fanOut.OperationID, &boot); !errors.Is(err, ErrSessionResumeIntentStale) {
		t.Fatalf("a post_running row took a checkout swap boot: %v", err)
	}

	closing, closeIntent := resumeIntentFixture(t, "resume-close", core.SessionStateRunning)
	mailboxTestMust(t, AcceptSessionResumeIntent(closeIntent, nil))
	mailboxTestMust(t, SaveSuspensionIntent(&closing, nil, nil))
	if resumeIntentOf(t, closing.ID) != nil {
		t.Fatal("SaveSuspensionIntent left the row")
	}

	lost, lostIntent := resumeIntentFixture(t, "resume-lost", core.SessionStateError)
	mailboxTestMust(t, AcceptSessionResumeIntent(lostIntent, nil))
	schemaTestExec(t, mailboxTestOpenDefault(t), "DELETE FROM session_checkpoints WHERE session_id=?", lost.ID)
	lost.State = core.SessionStateLost
	saved, err := SaveLostIfNoCheckpoint(&lost)
	mailboxTestMust(t, err)
	if !saved || resumeIntentOf(t, lost.ID) != nil {
		t.Fatal("expected Lost to commit and retire the row")
	}

	destroyed, destroy := resumeIntentFixture(t, "resume-destroy", core.SessionStateError)
	mailboxTestMust(t, AcceptSessionResumeIntent(destroy, nil))
	_, err = BeginSessionDestroy(destroyed.ID)
	mailboxTestMust(t, err)
	if resumeIntentOf(t, destroyed.ID) != nil {
		t.Fatal("BeginSessionDestroy left the row")
	}
	if err := AcceptSessionResumeIntent(destroy, nil); !errors.Is(err, ErrSessionResumeIntentStale) {
		t.Fatalf("accepted a Resume for a destroying session: %v", err)
	}

	restored, restore := resumeIntentFixture(t, "resume-restore", core.SessionStateError)
	mailboxTestMust(t, AcceptSessionResumeIntent(restore, nil))
	restored.State = core.SessionStateProvisioning
	mailboxTestMust(t, AcceptResumedSession(&restored, &SessionResumeOptions{}))
	if resumeIntentOf(t, restored.ID) != nil {
		t.Fatal("AcceptResumedSession left the row")
	}

	_, cascade := resumeIntentFixture(t, "resume-cascade", core.SessionStateError)
	mailboxTestMust(t, AcceptSessionResumeIntent(cascade, nil))
	mailboxTestMust(t, DeleteSession(cascade.SessionID))
	var rows int
	mailboxTestMust(t, mailboxTestOpenDefault(t).QueryRow("SELECT count(*) FROM session_resume_intents WHERE session_id=?1", cascade.SessionID).Scan(&rows))
	if rows != 0 {
		t.Fatal("deleting the session left its Resume intent")
	}
}
