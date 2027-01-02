// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise
// pollers/credential_sync.rs.

package daemon

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func pointerTo[T any](value T) *T { return &value }

// Hard-won: #1547: a cooldown held an authentication failure until the profile had been renewed, so the decision mistook the renewal for a refusal.
func TestAnAuthenticationFailureIsHandledAtOnceButAnEmptyResponseWaitsOutTheCooldown(t *testing.T) {
	signal := func(ordinal uint64, reason core.CredentialSyncReason, token *string) core.CredentialSyncSignal {
		return core.CredentialSyncSignal{Ordinal: ordinal, Reason: reason, LoginFingerprint: token}
	}
	type due = []struct {
		V0 string
		V1 core.CredentialSyncCause
	}
	var tracker CredentialSyncSignalTracker
	started := time.Now()
	tracker.Observe("session", "work", signal(41, core.CredentialSyncReasonAuthenticationFailure, pointerTo("old")))
	want := due{{"work", core.CredentialSyncCause{
		SessionID:        "session",
		Ordinal:          41,
		Reason:           core.CredentialSyncReasonAuthenticationFailure,
		LoginFingerprint: pointerTo("old"),
	}}}
	if got := tracker.drainDue(started); !reflect.DeepEqual(got, want) {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}

	// A second failure inside the old cooldown is still handled at once.
	tracker.Observe("session", "work", signal(42, core.CredentialSyncReasonAuthenticationFailure, nil))
	want = due{{"work", core.CredentialSyncCause{
		SessionID: "session",
		Ordinal:   42,
		Reason:    core.CredentialSyncReasonAuthenticationFailure,
	}}}
	if got := tracker.drainDue(started.Add(time.Second)); !reflect.DeepEqual(got, want) {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}
	// An observation already handled is not handled twice.
	tracker.Observe("session", "work", signal(42, core.CredentialSyncReasonAuthenticationFailure, nil))
	if got := tracker.drainDue(started.Add(2 * time.Second)); len(got) != 0 {
		t.Fatalf("a handled observation was drained again: %+v", got)
	}

	tracker.Observe("session", "new-profile", signal(43, core.CredentialSyncReasonEmptyPromptResponse, nil))
	if got := tracker.drainDue(started.Add(60 * time.Second)); len(got) != 0 {
		t.Fatalf("an empty response inside the cooldown was drained: %+v", got)
	}
	// No repeated observation is needed: the loop timer drains the sticky
	// failure once its cooldown expires.
	want = due{{"new-profile", core.CredentialSyncCause{
		SessionID: "session",
		Ordinal:   43,
		Reason:    core.CredentialSyncReasonEmptyPromptResponse,
	}}}
	if got := tracker.drainDue(started.Add(time.Second + ImmediateCredentialSyncCooldown)); !reflect.DeepEqual(got, want) {
		t.Fatalf("drain = %+v, want %+v", got, want)
	}
}

func TestAStaleLoginStaysQuietAndEveryOtherAuthFailureReachesThePerson(t *testing.T) {
	result := core.CredentialSyncResult{
		ProfileID: "claude-max",
		Trigger: &core.CredentialSyncCause{
			SessionID:        "018f9dd2-a3b4",
			Ordinal:          1,
			Reason:           core.CredentialSyncReasonAuthenticationFailure,
			LoginFingerprint: pointerTo("failed-token"),
		},
		Outcomes: []core.CredentialSyncOutcome{{
			UnchangedLogin:     core.LoginFingerprintAccessToken{Value: "fixture"},
			CurrentAccessToken: pointerTo("failed-token"),
			SessionID:          "018f9dd2-a3b4",
			Actions:            []core.CredentialSyncAction{},
		}},
	}
	// withOutcome is the result with its one outcome edited: Rust clones the
	// result, and the outcome list must not be shared with the original.
	withOutcome := func(result core.CredentialSyncResult, edit func(*core.CredentialSyncOutcome)) core.CredentialSyncResult {
		result.Outcomes = append([]core.CredentialSyncOutcome(nil), result.Outcomes...)
		edit(&result.Outcomes[0])
		return result
	}

	home := t.TempDir()
	notice := func(result core.CredentialSyncResult, harness core.HarnessKind) (string, bool) {
		profile := core.NewHarnessProfile(harness, home)
		var registry core.RejectedLogins
		registry.Accept(result.ProfileID, result.Trigger)
		verdict := registry.Conclude(&result, &profile)
		var notices CredentialSyncNotices
		leveled, ok := notices.LeveledNotice(&result, pointerTo(core.NewStateState()), verdict)
		return leveled.Text(), ok
	}
	claude, ok := notice(result, core.HarnessKindClaude)
	if !ok {
		t.Fatal("a refused Claude login reaches the person")
	}
	if !strings.HasSuffix(claude, "Run `mj login --profile claude-max`.") {
		t.Fatalf("%s", claude)
	}
	if strings.Contains(claude, "setup-token") {
		t.Fatalf("%s", claude)
	}

	// Codex has no locked evidence: the staged login itself names the token.
	codexLogin := func(token string) core.CredentialSyncResult {
		return withOutcome(result, func(outcome *core.CredentialSyncOutcome) {
			outcome.UnchangedLogin = core.LoginFingerprintAccessToken{Value: token}
			outcome.CurrentAccessToken = nil
		})
	}
	codex, ok := notice(codexLogin("failed-token"), core.HarnessKindCodex)
	if !ok {
		t.Fatal("a refused Codex login reaches the person")
	}
	if !strings.HasSuffix(codex, "Run `mj login --profile claude-max`.") {
		t.Fatalf("%s", codex)
	}
	if text, ok := notice(codexLogin("renewed-token"), core.HarnessKindCodex); ok {
		t.Fatalf("a renewed Codex login produced a notice: %s", text)
	}

	// A stale login that the renewed one replaces needs nothing from the person.
	stale := withOutcome(result, func(outcome *core.CredentialSyncOutcome) {
		outcome.CurrentAccessToken = pointerTo("renewed-token")
	})
	if text, ok := notice(stale, core.HarnessKindClaude); ok {
		t.Fatalf("a renewed login produced a notice: %s", text)
	}

	// A cause that stays unknown always reaches the person, whatever was
	// pushed (nothing, the login, or only AWS credentials): no refusal was
	// established, and nothing here knows the worker will retry.
	for _, pushed := range [][]core.CredentialSyncAction{
		{},
		{core.CredentialSyncActionPushed},
		{core.CredentialSyncActionAwsCredentialsPushed},
	} {
		unidentified := withOutcome(result, func(outcome *core.CredentialSyncOutcome) {
			outcome.CurrentAccessToken = nil
			outcome.Actions = pushed
		})
		unknown, ok := notice(unidentified, core.HarnessKindClaude)
		if !ok {
			t.Fatalf("an unknown cause did not reach the person (pushed %v)", pushed)
		}
		if !strings.Contains(unknown, "was not established") {
			t.Fatalf("%s", unknown)
		}
		if strings.Contains(unknown, "mj login") {
			t.Fatalf("%s", unknown)
		}
	}

	// A failed check cannot establish that signing in again will help.
	failed := result
	failed.Outcomes = []core.CredentialSyncOutcome{{
		SessionID: "018f9dd2-a3b4",
		Failure:   pointerTo("worker proxy disconnected"),
	}}
	claudeFailure, _ := notice(failed, core.HarnessKindClaude)
	if strings.Contains(claudeFailure, "mj login") {
		t.Fatalf("%s", claudeFailure)
	}
}

func TestAnEmptyPromptNoticeDoesNotClaimAuthenticationFailed(t *testing.T) {
	result := core.CredentialSyncResult{
		ProfileID: "work",
		Trigger: &core.CredentialSyncCause{
			SessionID: "018f9dd2-a3b4",
			Ordinal:   1,
			Reason:    core.CredentialSyncReasonEmptyPromptResponse,
		},
		Outcomes: []core.CredentialSyncOutcome{{
			SessionID: "018f9dd2-a3b4",
			Actions:   []core.CredentialSyncAction{core.CredentialSyncActionPushed},
		}},
	}
	var notices CredentialSyncNotices
	state := core.NewStateState()
	notice, ok := notices.notice(&result, &state)
	if !ok {
		t.Fatal("an empty response with a push produces a notice")
	}
	if !strings.Contains(notice, "returned no response") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "were pushed") {
		t.Fatalf("%s", notice)
	}
	if strings.Contains(notice, "Auth failure") {
		t.Fatalf("%s", notice)
	}

	// Replacing only AWS credentials is also worth a retry.
	awsOnly := result
	awsOnly.Outcomes = []core.CredentialSyncOutcome{{
		SessionID: "018f9dd2-a3b4",
		Actions:   []core.CredentialSyncAction{core.CredentialSyncActionAwsCredentialsPushed},
	}}
	var awsNotices CredentialSyncNotices
	notice, ok = awsNotices.notice(&awsOnly, &state)
	if !ok {
		t.Fatal("an AWS-only push produces a notice")
	}
	if !strings.Contains(notice, "were pushed") || !strings.Contains(notice, "Retry the prompt") {
		t.Fatalf("%s", notice)
	}
}

func TestAnImmediateSyncFailureIsNotReportedAsNoNewCredentials(t *testing.T) {
	result := core.CredentialSyncResult{
		ProfileID: "work",
		Trigger: &core.CredentialSyncCause{
			SessionID: "018f9dd2-a3b4",
			Ordinal:   1,
			Reason:    core.CredentialSyncReasonAuthenticationFailure,
		},
		Failure: pointerTo("controller credential file is unreadable"),
	}
	var notices CredentialSyncNotices
	state := core.NewStateState()
	leveled, ok := notices.LeveledNotice(&result, &state, nil)
	if !ok {
		t.Fatal("a failed sync produces a notice")
	}
	if leveled.Routine {
		t.Fatal("a failed sync stays a warning")
	}
	notice := leveled.Text()
	if !strings.Contains(notice, "reconciliation failed") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "credential file is unreadable") {
		t.Fatalf("%s", notice)
	}
	if strings.Contains(notice, "nothing fresher") {
		t.Fatalf("%s", notice)
	}
}

// Hard-won: 9805bf67: a dead worker repeated the same credential-sync failure notice every poll
func TestARepeatedCredentialFailureIsReportedOnceUntilItChanges(t *testing.T) {
	failed := func(detail string) *core.CredentialSyncResult {
		return &core.CredentialSyncResult{
			ProfileID: "work",
			Outcomes: []core.CredentialSyncOutcome{{
				SessionID: "018f9dd2-a3b4",
				Failure:   pointerTo(detail),
			}},
		}
	}
	var notices CredentialSyncNotices
	state := core.NewStateState()

	if _, ok := notices.notice(failed("worker proxy disconnected"), &state); !ok {
		t.Fatal("the first failure is reported")
	}
	if text, ok := notices.notice(failed("worker proxy disconnected"), &state); ok {
		t.Fatalf("the same failure is reported again: %s", text)
	}

	changed, ok := notices.notice(failed("container is gone"), &state)
	if !ok {
		t.Fatal("a changed failure is reported")
	}
	if !strings.Contains(changed, "container is gone") {
		t.Fatalf("%s", changed)
	}
	if text, ok := notices.notice(failed("container is gone"), &state); ok {
		t.Fatalf("the changed failure is reported again: %s", text)
	}

	// A clean cycle forgets the failure, so a recurrence is reported again.
	healthy := &core.CredentialSyncResult{
		ProfileID: "work",
		Outcomes: []core.CredentialSyncOutcome{{
			SessionID: "018f9dd2-a3b4",
			Actions:   []core.CredentialSyncAction{core.CredentialSyncActionPushed},
		}},
	}
	if text, ok := notices.notice(healthy, &state); ok {
		t.Fatalf("a clean cycle produced a notice: %s", text)
	}
	if _, ok := notices.notice(failed("container is gone"), &state); !ok {
		t.Fatal("a recurrence after a clean cycle is reported")
	}
}

func TestAResultClearsOnlyTheFailuresOfTheStepsItChecked(t *testing.T) {
	result := func(partial bool, stepFailures []core.StepFailure) *core.CredentialSyncResult {
		return &core.CredentialSyncResult{
			ProfileID: "work",
			Outcomes: []core.CredentialSyncOutcome{{
				SessionID:    "018f9dd2-a3b4",
				Actions:      []core.CredentialSyncAction{core.CredentialSyncActionPushed},
				StepFailures: stepFailures,
			}},
			Partial: partial,
		}
	}
	failure := func(step core.SyncStep, detail string) []core.StepFailure {
		return []core.StepFailure{{Step: step, Detail: detail}}
	}
	// The session's own AWS renewal reports (a partial result); the profile's
	// pass reports the login (a full one).
	awsFailed := func() *core.CredentialSyncResult {
		return result(true, failure(core.SyncStepAws, "AWS credentials: refused"))
	}
	awsFine := func() *core.CredentialSyncResult { return result(true, nil) }
	loginFailed := func() *core.CredentialSyncResult {
		return result(false, failure(core.SyncStepHarnessLogin, "harness login: refused"))
	}
	loginFine := func() *core.CredentialSyncResult { return result(false, nil) }
	var notices CredentialSyncNotices
	state := core.NewStateState()
	said := func(result *core.CredentialSyncResult) bool {
		_, ok := notices.notice(result, &state)
		return ok
	}

	if !said(awsFailed()) {
		t.Fatal("the AWS failure is reported")
	}
	if !said(loginFailed()) {
		t.Fatal("the login failure is reported")
	}

	// The AWS success ends the AWS failure only: the login failure is not
	// reported again, and a recurrence of the AWS one is.
	if said(awsFine()) {
		t.Fatal("an AWS success produced a notice")
	}
	if said(loginFailed()) {
		t.Fatal("the login failure was reported again")
	}
	if !said(awsFailed()) {
		t.Fatal("a recurrence of the AWS failure is reported")
	}

	// The login success ends the login failure only.
	if said(loginFine()) {
		t.Fatal("a login success produced a notice")
	}
	if said(awsFailed()) {
		t.Fatal("the AWS failure was reported again")
	}
	if !said(loginFailed()) {
		t.Fatal("a recurrence of the login failure is reported")
	}

	// Two steps failing in one pass are both said, in one notice.
	twoSteps := loginFailed()
	twoSteps.Outcomes[0].StepFailures = append(twoSteps.Outcomes[0].StepFailures, core.StepFailure{
		Step:   core.SyncStepSkills,
		Detail: "skills: archive unreadable",
	})
	var twoStepNotices CredentialSyncNotices
	text, ok := twoStepNotices.notice(twoSteps, &state)
	if !ok {
		t.Fatal("two failing steps are reported")
	}
	if !strings.Contains(text, "harness login: refused") || !strings.Contains(text, "skills: archive unreadable") {
		t.Fatalf("%s", text)
	}

	// Two failures of one step are both said.
	both := awsFailed()
	both.Outcomes[0].StepFailures = append(both.Outcomes[0].StepFailures, core.StepFailure{
		Step:   core.SyncStepAws,
		Detail: "AWS credentials withdrawal: worker too old",
	})
	var bothNotices CredentialSyncNotices
	text, ok = bothNotices.notice(both, &state)
	if !ok {
		t.Fatal("two failures of one step are reported")
	}
	if !strings.Contains(text, "AWS credentials: refused") || !strings.Contains(text, "worker too old") {
		t.Fatalf("%s", text)
	}
}

// Hard-won: 9805bf67: a dead worker repeated the same credential-sync failure notice every poll
func TestARepeatedWholeSyncFailureIsReportedOncePerProfile(t *testing.T) {
	failed := func(profileID string) *core.CredentialSyncResult {
		return &core.CredentialSyncResult{
			ProfileID: profileID,
			Failure:   pointerTo("controller home is unreadable"),
		}
	}
	var notices CredentialSyncNotices
	state := core.NewStateState()

	notice, ok := notices.notice(failed("work"), &state)
	if !ok {
		t.Fatal("the first whole-sync failure is reported")
	}
	if !strings.Contains(notice, "profile work") {
		t.Fatalf("%s", notice)
	}
	if text, ok := notices.notice(failed("work"), &state); ok {
		t.Fatalf("the same failure is reported again: %s", text)
	}
	// Another profile failing the same way is its own key.
	if _, ok := notices.notice(failed("personal"), &state); !ok {
		t.Fatal("another profile's failure is reported")
	}
	if text, ok := notices.notice(failed("work"), &state); ok {
		t.Fatalf("the first profile's failure is reported again: %s", text)
	}
}

// R8-3: every credential-sync notice named its session by short id ("Session
// 790051c5 returned no response; ...", tmux/047). A notice names a session
// the way the session list does, and by short id only when it has no title
// or its record is gone (the R5-4/R5-5 rule).
//
// Hard-won: 3ce5c293: credential notices showed short IDs instead of the title users saw
func TestCredentialSyncNoticesNameTheSessionByItsListedTitle(t *testing.T) {
	sessionID := "790051c5fe0447276d78ee1e5548bd4e"
	state := core.NewStateState()
	session := store.CheckpointTestSession(sessionID)
	session.ACPSessionTitle = pointerTo("claude-a")
	state.Sessions.Insert(sessionID, session)

	triggered := func(reason core.CredentialSyncReason, failure *string, outcome *core.CredentialSyncOutcome) core.CredentialSyncResult {
		result := core.CredentialSyncResult{
			ProfileID: "claude",
			Trigger: &core.CredentialSyncCause{
				SessionID: sessionID,
				Ordinal:   1,
				Reason:    reason,
			},
			Failure: failure,
		}
		if outcome != nil {
			result.Outcomes = []core.CredentialSyncOutcome{*outcome}
		}
		return result
	}
	outcomeOf := func(actions []core.CredentialSyncAction) *core.CredentialSyncOutcome {
		return &core.CredentialSyncOutcome{SessionID: sessionID, Actions: actions}
	}
	unreadable := "credential file is unreadable"
	results := []core.CredentialSyncResult{
		triggered(core.CredentialSyncReasonAuthenticationFailure, &unreadable, nil),
		triggered(core.CredentialSyncReasonEmptyPromptResponse, &unreadable, nil),
		triggered(core.CredentialSyncReasonAuthenticationFailure, nil, outcomeOf([]core.CredentialSyncAction{core.CredentialSyncActionPushed})),
		triggered(core.CredentialSyncReasonAuthenticationFailure, nil, outcomeOf([]core.CredentialSyncAction{})),
		triggered(core.CredentialSyncReasonEmptyPromptResponse, nil, outcomeOf([]core.CredentialSyncAction{core.CredentialSyncActionPushed})),
		triggered(core.CredentialSyncReasonEmptyPromptResponse, nil, outcomeOf([]core.CredentialSyncAction{})),
		{
			ProfileID: "claude",
			Outcomes: []core.CredentialSyncOutcome{{
				SessionID: sessionID,
				Failure:   pointerTo("worker proxy disconnected"),
			}},
		},
	}
	for index := range results {
		var notices CredentialSyncNotices
		leveled, ok := notices.LeveledNotice(&results[index], &state, core.LoginFailureVerdictRefused{})
		if !ok {
			t.Fatalf("result %d produced no notice", index)
		}
		if !strings.Contains(leveled.Text(), "claude-a") {
			t.Fatalf("%s", leveled.Text())
		}
		if strings.Contains(leveled.Text(), "790051c5") {
			t.Fatalf("%s", leveled.Text())
		}
	}

	// A session whose record is gone is still named, by its short id.
	var notices CredentialSyncNotices
	empty := core.NewStateState()
	notice, ok := notices.notice(&results[5], &empty)
	if !ok {
		t.Fatal("a session without a record produces a notice")
	}
	if !strings.HasPrefix(notice, "Session 790051c5 returned no response") {
		t.Fatalf("%s", notice)
	}

	session.ACPSessionTitle = pointerTo(strings.Repeat("a", 80))
	state.Sessions.Insert(sessionID, session)
	peer := session
	peer.ID = "bbbbbbbb111122223333"
	state.Sessions.Insert(peer.ID, peer)
	for _, i := range []int{5, 6} {
		var colliding CredentialSyncNotices
		got, ok := colliding.notice(&results[i], &state)
		if !ok || !strings.Contains(got, strings.Repeat("a", 28)+"… · 790051c5") {
			t.Fatalf("credential notice lost the session ID: %q", got)
		}
	}
}

func TestADeferredCredentialSyncDoesNotClaimTheLoginWasChecked(t *testing.T) {
	for _, reason := range []core.CredentialSyncReason{
		core.CredentialSyncReasonAuthenticationFailure,
		core.CredentialSyncReasonEmptyPromptResponse,
	} {
		result := core.CredentialSyncResult{
			ProfileID: "work",
			Trigger: &core.CredentialSyncCause{
				SessionID: "parked-child",
				Ordinal:   1,
				Reason:    reason,
			},
		}
		var notices CredentialSyncNotices
		state := core.NewStateState()
		if text, ok := notices.notice(&result, &state); ok {
			t.Fatalf("%s: a deferred sync produced a notice: %s", reason, text)
		}
	}
}

func TestAResultAboutOneSessionsAwsRenewalDoesNotEndOtherSessionsFailures(t *testing.T) {
	outcome := func(session string, detail *string) core.CredentialSyncOutcome {
		outcome := core.CredentialSyncOutcome{SessionID: session, Actions: []core.CredentialSyncAction{}}
		if detail != nil {
			outcome.StepFailures = []core.StepFailure{{Step: core.SyncStepAws, Detail: *detail}}
		}
		return outcome
	}
	result := func(partial bool, outcomes ...core.CredentialSyncOutcome) *core.CredentialSyncResult {
		return &core.CredentialSyncResult{ProfileID: "work", Outcomes: outcomes, Partial: partial}
	}
	var notices CredentialSyncNotices
	state := core.NewStateState()
	// The first session sorts before the second, so if its failure were forgotten it
	// would be the notice's first new message.
	bothFailing := func() *core.CredentialSyncResult {
		return result(false,
			outcome("0-first-session", pointerTo("container is gone")),
			outcome("a-second-session", pointerTo("worker is gone")),
		)
	}
	if _, ok := notices.notice(bothFailing(), &state); !ok {
		t.Fatal("both failures are reported")
	}
	if text, ok := notices.notice(bothFailing(), &state); ok {
		t.Fatalf("both failures are reported again: %s", text)
	}

	// The second session's AWS renewal succeeds. That ends its failure and says nothing
	// about the first's, which must not be announced again.
	if text, ok := notices.notice(result(true, outcome("a-second-session", nil)), &state); ok {
		t.Fatalf("a renewal success produced a notice: %s", text)
	}
	again, ok := notices.notice(bothFailing(), &state)
	if !ok {
		t.Fatal("the second session's recurrence is reported")
	}
	if !strings.Contains(again, "a-second") {
		t.Fatalf("%s", again)
	}
	if strings.Contains(again, "0-first-") {
		t.Fatalf("%s", again)
	}
}
