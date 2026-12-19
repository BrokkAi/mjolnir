// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 2372-2541, 2634-2741, 2773-2796 and
// 2904-2935: read receipts, how a phone action is answered and admitted, and
// what a failed action reports.

package daemon

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestReadReceiptOnlyPersistsAndRefreshesWhenTheCursorAdvances(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, phoneSession(sessionID, 5))

	// The viewer re-posts its cursor after every refresh; a repeat must
	// not reach the database and must not move the revision.
	for _, check := range []struct {
		name      string
		sessionID string
		through   uint64
		want      readReceiptPlan
	}{
		{"the cursor it already has", sessionID, 5, readReceiptPlanAlreadyRead},
		{"an older cursor", sessionID, 4, readReceiptPlanAlreadyRead},
		{"a session it does not know", "missing", 9, readReceiptPlanUnknownSession},
		{"a cursor that advanced", sessionID, 9, readReceiptPlanPersist},
	} {
		if got := planReadReceipt(&state, check.sessionID, check.through); got != check.want {
			t.Fatalf("plan for %s = %v, want %v", check.name, got, check.want)
		}
	}

	if !applyReadReceipt(&state, sessionID, 9) {
		t.Fatal("applying an advanced cursor did not report a change")
	}
	if got := state.Sessions.GetShared(sessionID).ViewedThroughEventOrdinal; got != 9 {
		t.Fatalf("viewed through = %d, want 9", got)
	}
	if applyReadReceipt(&state, sessionID, 9) {
		t.Fatal("applying the same cursor again reported a change")
	}
	if applyReadReceipt(&state, sessionID, 7) {
		t.Fatal("applying an older cursor reported a change")
	}
	if applyReadReceipt(&state, "missing", 9) {
		t.Fatal("applying a cursor to a missing session reported a change")
	}
	if got := planReadReceipt(&state, sessionID, 9); got != readReceiptPlanAlreadyRead {
		t.Fatalf("plan after applying = %v, want already read", got)
	}
}

func TestANewActionAnswersOnceItsProvisionalSessionIsPublished(t *testing.T) {
	var replies pendingActionReplies
	reply, answer := async.NewOneshot[server.ActionOutcome]()

	replies.accept(7, newAction(), reply)
	if _, pending, err := answer.TryRecv(); !pending || err != nil {
		t.Fatalf("a new session has no id to report before it is published: pending = %v, err = %v", pending, err)
	}

	replies.resolve(7, server.AcceptedOutcome())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := answer.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, server.AcceptedOutcome()) {
		t.Fatalf("answer = %#v, want %#v", got, server.AcceptedOutcome())
	}
}

func TestANewActionThatNeverPublishesStillAnswersItsPhone(t *testing.T) {
	var replies pendingActionReplies
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	replies.accept(7, newAction(), reply)

	// Registration failed before the session reached the loop, which is
	// the completion path rather than the publication path.
	failed := server.ActionOutcomeFailed{Reference: "1234-7"}
	replies.resolve(7, failed)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := answer.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, server.ActionOutcome(failed)) {
		t.Fatalf("answer = %#v, want %#v", got, failed)
	}
	// A second resolution is a no-op, so a completion after a publication
	// cannot overwrite the answer already sent.
	replies.resolve(7, server.AcceptedOutcome())
}

func TestForceCloseIsAdmittedLikeClose(t *testing.T) {
	active := map[string]struct{}{"session-1": {}}
	forceClose := server.ControllerActionDestroy{SessionID: "session-1"}
	// A session already busy with a stuck close is exactly when a force
	// close has to get through.
	sessionID, hasSession, outcome := admitPhoneAction(forceClose, active, map[uint64]string{}, map[uint64]phoneActionControl{})
	if outcome != nil || !hasSession || sessionID != "session-1" {
		t.Fatalf("admission = %q, %v, %#v, want session-1 admitted", sessionID, hasSession, outcome)
	}
	if got, found := controllerActionSessionID(forceClose); !found || got != "session-1" {
		t.Fatalf("controller action session id = %q, %v, want session-1", got, found)
	}
}

// Hard-won: 6c53a7462: the shared action cap let unrelated provisioning block session controls.
func TestActionsOnOtherSessionsDoNotBlockAdmissionButSameSessionActionsDo(t *testing.T) {
	active := map[string]struct{}{}
	sessions := map[uint64]string{}
	cancellations := map[uint64]phoneActionControl{}
	for index := 1; index <= 8; index++ {
		sessionID := "session-" + strconv.Itoa(index)
		action := server.ControllerActionPrompt{
			SessionID: sessionID,
			Text:      "continue",
			Files:     nil,
			Images:    nil,
			CommandID: nil,
		}
		admitted, hasSession, outcome := admitPhoneAction(action, active, sessions, cancellations)
		if outcome != nil || !hasSession || admitted != sessionID {
			t.Fatalf("prompt for %s: admission = %q, %v, %#v", sessionID, admitted, hasSession, outcome)
		}
	}
	requireSessionBusy := func(action server.ControllerAction, what string) {
		t.Helper()
		_, _, outcome := admitPhoneAction(action, active, sessions, cancellations)
		if !reflect.DeepEqual(outcome, server.ActionOutcome(server.ActionOutcomeSessionBusy{})) {
			t.Fatalf("%s: outcome = %#v, want SessionBusy", what, outcome)
		}
	}
	requireSessionBusy(promptAction(), "a second prompt for session-1")
	closeAction := server.ControllerActionSuspend{
		Interrupt:           false,
		SessionID:           "session-1",
		DiscardUntracked:    core.UntrackedConsent{Kind: core.ConsentNone},
		AbortOperations:     core.OperationConsent{Kind: core.ConsentNone},
		WithoutCheckpoint:   false,
		ConfirmNoCheckpoint: false,
		HistoryOnly:         false,
	}
	admitted, hasSession, outcome := admitPhoneAction(closeAction, active, sessions, cancellations)
	if outcome != nil || !hasSession || admitted != "session-1" {
		t.Fatalf("close of session-1: admission = %q, %v, %#v", admitted, hasSession, outcome)
	}
	requireSessionBusy(promptAction(), "a prompt for session-1 after the close")
}

// Hard-won: f1947384e: overlapping Interrupt All requests could cancel a queued successor.
func TestInterruptAllCanOverlapAMoveButNotAnotherInterruptAll(t *testing.T) {
	sessionID := "session-1"
	moveAction := phoneMoveAction(t, sessionID)
	interrupt := server.ControllerActionInterruptAll{SessionID: sessionID}
	active := map[string]struct{}{sessionID: {}}
	sessions := map[uint64]string{1: sessionID}
	cancellations := map[uint64]phoneActionControl{1: phoneActionControlForAction(moveAction)}
	admitted, hasSession, outcome := admitPhoneAction(interrupt, active, sessions, cancellations)
	if outcome != nil || !hasSession || admitted != sessionID {
		t.Fatalf("Interrupt All beside a Move: admission = %q, %v, %#v", admitted, hasSession, outcome)
	}

	sessions[2] = sessionID
	cancellations[2] = phoneActionControlForAction(interrupt)
	requireBusy := func(what string) {
		t.Helper()
		_, _, outcome := admitPhoneAction(interrupt, active, sessions, cancellations)
		if !reflect.DeepEqual(outcome, server.ActionOutcome(server.ActionOutcomeSessionBusy{})) {
			t.Fatalf("%s: outcome = %#v, want SessionBusy", what, outcome)
		}
	}
	requireBusy("a second Interrupt All")
	delete(sessions, 1)
	delete(cancellations, 1)
	requireBusy("a second Interrupt All once the Move ended")
}

// contextOver is anyhow's `.context(message)`: an error that adds message
// around cause.
func contextOver(message string, cause error) error {
	return &errorContext{message: message, cause: cause}
}

// Hard-won: #1057: Callers need a correction for refusals without receiving private controller details.
func TestARefusedActionReportsItsReasonAndAnyOtherFailureReportsAReference(t *testing.T) {
	const precondition = "this instance has no workspace yet; create one before starting a session"
	refused := phoneActionFailureOf(contextOver("start a phone session", core.RefusalPrecondition(precondition)))
	if got, want := refused.outcome("77-4"), server.ActionOutcome(server.ActionOutcomeRefused{Refusal: core.RefusalPrecondition(precondition)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("refused outcome = %#v, want %#v", got, want)
	}

	internal := phoneActionFailureOf(contextOver("provision the target", errors.New("ssh host build-07 refused the connection")))
	// An unmarked failure must not put its own text on the wire.
	if got, want := internal.outcome("77-4"), server.ActionOutcome(server.ActionOutcomeFailed{Reference: "77-4"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("internal outcome = %#v, want %#v", got, want)
	}
	// The daemon log still gets the whole chain.
	if !strings.Contains(internal.detail, "build-07") {
		t.Fatalf("the daemon log still gets the whole chain: %s", internal.detail)
	}
}

// Hard-won: ce490a90: A prior action failure must not make all later waits report the session as errored.
func TestALaterSuccessfulActionClearsASessionSRecordedFailure(t *testing.T) {
	var browser browserInputs
	session1, session2 := "session-1", "session-2"
	hiccup := "relay hiccup"
	browser.recordAction(&session1, &hiccup, nil)
	if held := browser.actionErrors.GetShared("session-1"); held == nil || *held != "relay hiccup" {
		t.Fatalf("recorded error = %v, want %q", held, "relay hiccup")
	}

	browser.recordAction(&session2, nil, nil)
	browser.recordAction(&session1, nil, nil)
	// The overlay has no other expiry, so a stale error would badge the
	// session forever.
	if !browser.actionErrors.IsEmpty() {
		t.Fatalf("a successful action left errors behind: %d", browser.actionErrors.Len())
	}

	// A completion with no session cannot clear or record anything.
	orphaned := "orphaned"
	browser.recordAction(nil, &orphaned, nil)
	if !browser.actionErrors.IsEmpty() {
		t.Fatalf("an action with no session recorded an error: %d", browser.actionErrors.Len())
	}
}

func TestPhoneNewCancelAndRunningCommitHaveOneAtomicWinner(t *testing.T) {
	for range 100 {
		create := NewLifecycleControl()
		control := phoneActionControl{
			cancelled: create.Cancelled,
			lifecycle: &create,
			kind:      nil,
		}
		var cancelled, committed bool
		var group sync.WaitGroup
		group.Add(2)
		go func() {
			defer group.Done()
			cancelling := control
			cancelled = cancelling.requestCancel("concurrent test cancellation")
		}()
		go func() {
			defer group.Done()
			committing := control
			committed = committing.grantNewCommit()
		}()
		group.Wait()

		if cancelled == committed {
			t.Fatalf("cancel = %v and commit = %v: exactly one must win", cancelled, committed)
		}
		if got := control.cancelled.Load(); got != cancelled {
			t.Fatalf("cancelled flag = %v, want %v", got, cancelled)
		}
		if control.requestCancel("test cancellation") {
			t.Fatal("a second cancellation was accepted")
		}
		if control.grantNewCommit() {
			t.Fatal("a commit was granted after the race was decided")
		}
	}
}

func TestCorrelatedPromptReplyWaitsForRelaySubmissionWithoutDelayingLegacyAdmission(t *testing.T) {
	var replies pendingActionReplies
	action := promptAction()
	commandID := "web-prompt-example"
	action.CommandID = &commandID
	tx, rx := async.NewOneshot[server.ActionOutcome]()
	replies.accept(7, action, tx)
	if _, pending, err := rx.TryRecv(); !pending || err != nil {
		t.Fatalf("a correlated prompt answered at admission: pending = %v, err = %v", pending, err)
	}
	const message = "The session queue is full. Wait for queued prompts to run or remove queued input, then try again."
	code := &errorContext{
		message: sessionruntime.SubmitRefusalCode{Code: core.RelayErrorCodeInvalidState}.Error(),
		cause:   errors.New(message),
		value:   sessionruntime.SubmitRefusalCode{Code: core.RelayErrorCodeInvalidState},
	}
	rejected := &errorContext{message: client.Refused{}.Error(), cause: code, value: client.Refused{}}
	refused := promptSubmissionError(rejected)
	failure := phoneActionFailureOf(refused)
	replies.resolve(7, failure.outcome("queue-full-test"))
	got, pending, err := rx.TryRecv()
	if pending || err != nil {
		t.Fatalf("the resolved reply is not ready: pending = %v, err = %v", pending, err)
	}
	if want := server.ActionOutcome(server.ActionOutcomeRefused{Refusal: core.RefusalPrecondition(message)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("reply = %#v, want %#v", got, want)
	}

	tx, rx = async.NewOneshot[server.ActionOutcome]()
	replies.accept(8, promptAction(), tx)
	got, pending, err = rx.TryRecv()
	if pending || err != nil {
		t.Fatalf("a legacy prompt was not answered at admission: pending = %v, err = %v", pending, err)
	}
	if !reflect.DeepEqual(got, server.AcceptedOutcome()) {
		t.Fatalf("legacy reply = %#v, want %#v", got, server.AcceptedOutcome())
	}
}

func TestDismissNotificationReplyWaitsForOutcomeAndPreservesStaleCode(t *testing.T) {
	var replies pendingActionReplies
	action := server.ControllerActionDismissNotification{
		SessionID: "session-1",
		Target:    core.NotificationDismissalAnswer{CompletedOrdinal: 7},
	}

	tx, rx := async.NewOneshot[server.ActionOutcome]()
	replies.accept(11, action, tx)
	if _, pending, err := rx.TryRecv(); !pending || err != nil {
		t.Fatalf("dismiss-notification answered at admission: pending = %v, err = %v", pending, err)
	}
	stale := core.RefusalPreconditionf("notification is no longer current").WithCode(core.NotificationStaleCode)
	staleFailure := phoneActionFailureOf(stale)
	replies.resolve(11, staleFailure.outcome("dismiss-stale-test"))
	got, pending, err := rx.TryRecv()
	if pending || err != nil {
		t.Fatalf("resolved stale reply is not ready: pending = %v, err = %v", pending, err)
	}
	refused, ok := got.(server.ActionOutcomeRefused)
	if !ok || refused.Refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("stale reply = %#v, want precondition refusal", got)
	}
	if code, hasCode := refused.Refusal.Code(); !hasCode || code != core.NotificationStaleCode {
		t.Fatalf("stale refusal code = %q (present %v), want %q", code, hasCode, core.NotificationStaleCode)
	}

	tx, rx = async.NewOneshot[server.ActionOutcome]()
	replies.accept(12, action, tx)
	if _, pending, err := rx.TryRecv(); !pending || err != nil {
		t.Fatalf("dismiss-notification failure test answered at admission: pending = %v, err = %v", pending, err)
	}
	dbFailure := phoneActionFailureOf(errors.New("database locked"))
	replies.resolve(12, dbFailure.outcome("dismiss-fail-test"))
	got, pending, err = rx.TryRecv()
	if pending || err != nil {
		t.Fatalf("resolved failure reply is not ready: pending = %v, err = %v", pending, err)
	}
	if want := server.ActionOutcome(server.ActionOutcomeFailed{Reference: "dismiss-fail-test"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("failure reply = %#v, want %#v", got, want)
	}
}

// A failed action's notice is stored in the conversation for every reader, and
// the refusal's own sentence inside it is worded with it: a French notice does
// not hold an English clause.
func TestAFailedActionNoticeWordsTheRefusalItReportsInTheReadersLanguage(t *testing.T) {
	refusal := core.RefusalPreconditionf("unknown session")
	failure := phoneActionFailureOf(refusal)
	notice := failure.conversationNotice(phoneNoticeConfigurationChange, 7)
	if got, want := notice.English(), "Configuration change failed: unknown session"; got != want {
		t.Errorf("the English notice is %q, want %q", got, want)
	}
	french := l10n.For("fr")
	if got, want := notice.In(french), french.F("Configuration change failed: %s", french.T("unknown session")); got != want || got == notice.English() {
		t.Errorf("the French notice is %q, want %q", got, want)
	}
	plain := phoneActionFailureOf(core.RefusalPrecondition("written without words"))
	if got := plain.conversationNotice(phoneNoticeCancellation, 7).English(); got != "Cancellation failed: written without words" {
		t.Errorf("a refusal without words gives %q", got)
	}
}
