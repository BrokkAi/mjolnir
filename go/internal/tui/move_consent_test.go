package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func losingPreparation(consent core.SuspendConsent, files int) core.MovePreparation {
	preparation := movePreparation()
	preparation.Active = false
	preparation.Selection.ClearResourceAllocation = true
	preparation.Selection.Consent = consent
	checkout := core.CheckoutKey{RepositoryID: "api", CheckoutPath: "linked"}
	preflight := &core.SuspendPreflight{
		SessionID:          "session-1",
		NestedRepositories: []core.UntrackedPath{{Checkout: checkout, Path: "vendor/lib"}},
		UntrackedStashes:   []core.SuspendUntrackedStash{{Checkout: checkout, Commit: "0123456789abcdef", Message: "WIP"}},
		KeepDirs:           []core.KeepDir{{SessionID: "child", Title: "api: Reviewer"}},
		KeepDirBytes:       1999,
		KeepSizeGaps:       core.KeepSizeGaps{KeepDirBytesIncomplete: true},
		Operations:         []core.GitOperation{{Checkout: checkout, Kind: core.GitOperationKindMerge}},
	}
	for index := range files {
		preflight.Untracked = append(preflight.Untracked, core.UntrackedPath{Checkout: checkout, Path: fmt.Sprintf("notes-%d.txt", index)})
	}
	preparation.SuspendPreflight = preflight
	return preparation
}

// answerMoveQuestion presses Space on one question and returns the
// preparation the dashboard then asks for.
func answerMoveQuestion(t *testing.T, dashboard *DashboardState, id WizardControl) DashboardActionMoveSession {
	t.Helper()
	resumeWizard(dashboard).form.Focus(id)
	capturedDrawn(dashboard, 100, 44)
	readyKey(dashboard, key(tea.KeySpace))
	check, _ := dashboard.TakePrerequisiteCheck()
	captureAction(check)
	move, ok := check.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("an answer must prepare the Move again, got %s", wzDebug(check))
	}
	return move
}

func pressMove(dashboard *DashboardState) (DashboardActionMoveSession, bool) {
	resumeWizard(dashboard).form.Focus(WizardControlSubmit)
	capturedDrawn(dashboard, 100, 44)
	move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	return move, ok && move.PreparedMove != nil
}

func moveAsksBeforeItDiscards(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	first := openMoveReview(t, dashboard)
	if !dashboard.ApplyMovePreparation(first, losingPreparation(core.SuspendConsent{}, 9)) {
		t.Fatal("the preparation applies")
	}
	if _, submitted := pressMove(dashboard); submitted {
		t.Fatal("a Move that discards files was submitted without an answer")
	}

	abort := answerMoveQuestion(t, dashboard, WizardControlAbortOperations)
	if !abort.Consent.AbortOperations || abort.Consent.DiscardUntracked {
		t.Fatalf("the two answers are separate: %+v", abort.Consent)
	}
	if !dashboard.ApplyMovePreparation(*abort.PreparationRequestID, losingPreparation(abort.Consent, 9)) {
		t.Fatal("the preparation applies")
	}
	if _, submitted := pressMove(dashboard); submitted {
		t.Fatal("one answer must not stand for both")
	}

	// Listing every path and going back changes neither the answers nor the
	// preparation.
	wizard := resumeWizard(dashboard)
	preparation, consent := wizard.preparation, wizard.consent
	for _, all := range []bool{true, false} {
		wzAction(t, readyKey(dashboard, key('v')), DashboardActionNone{})
		text := wzSpacedText(drawn(dashboard, 100, 44))
		if check, ok := dashboard.TakePrerequisiteCheck(); ok {
			t.Fatalf("viewing the paths prepared the Move again: %s", wzDebug(check))
		}
		if wizard.consent.viewingAll != all || strings.Contains(text, "v to view all") == all {
			t.Fatalf("v must switch the full list to %v:\n%s", all, text)
		}
		if wizard.preparation != preparation || wizard.consent.given != consent.given || wizard.consent.found != consent.found {
			t.Fatal("viewing the paths changed the reviewed Move")
		}
	}

	discard := answerMoveQuestion(t, dashboard, WizardControlDiscardUntracked)
	if _, submitted := pressMove(dashboard); submitted {
		t.Fatal("a superseded preparation was submitted")
	}
	if dashboard.ApplyMovePreparation(*abort.PreparationRequestID, losingPreparation(abort.Consent, 9)) {
		t.Fatal("a late answer replaced the newer request")
	}
	// The yes covers the session: files that appear later ask nothing.
	prepared := losingPreparation(discard.Consent, 12)
	if !dashboard.ApplyMovePreparation(*discard.PreparationRequestID, prepared) {
		t.Fatal("the preparation applies")
	}
	move, submitted := pressMove(dashboard)
	if !submitted || !bool(move.PreparedMove.Selection.Consent.DiscardUntracked) || !bool(move.PreparedMove.Selection.Consent.AbortOperations) {
		t.Fatalf("the answered Move must be submitted as prepared: %+v", move)
	}
}

func moveListsSourceBlockersAndChecksAgain(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	first := openMoveReview(t, dashboard)
	preparation := movePreparation()
	preparation.SuspendPreflight = &core.SuspendPreflight{Blockers: []core.SuspendBlocker{{
		Kind: "dirty_submodule", Paths: []string{"vendor/sub"}, Remedy: "commit or stash the submodule's changes",
	}}}
	if !dashboard.ApplyMovePreparation(first, preparation) {
		t.Fatal("the preparation applies")
	}
	capturedDrawn(dashboard, 100, 44)
	wzPreparationRequest(t, readyKey(dashboard, key(tea.KeyEnter)), "Retry checks the source again")
}

// A Move leaves a raw checkout as it is, so it aborts and discards nothing
// there and has nothing to ask.
func moveOfARawCheckoutAsksNothing(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	first := openMoveReview(t, dashboard)
	preparation := losingPreparation(core.SuspendConsent{}, 1)
	preparation.CarriedCommands = []core.MaterializedQueuedPrompt{{CommandID: "Continue", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "Continue"}}}}
	preparation.QueuedCommands = []core.MaterializedQueuedPrompt{{CommandID: "Summarize", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "Summarize"}}}}
	preparation.SuspendPreflight.Raw = true
	if !dashboard.ApplyMovePreparation(first, preparation) {
		t.Fatal("the preparation applies")
	}
	capturedDrawn(dashboard, 100, 44)
	readyKey(dashboard, key(tea.KeyPgDown))
	move, submitted := pressMove(dashboard)
	if !submitted || move.PreparedMove.Selection.Consent != (core.SuspendConsent{}) {
		t.Fatalf("a raw checkout must move without an answer: %+v", move)
	}
}

func TestGoldenMoveConsent(t *testing.T) {
	wzCaptureGolden(t, "move-consent", []wzScenario{
		{"failed_inventory", func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			first := openMoveReview(t, d)
			p := movePreparation()
			p.Active = false
			p.SuspendPreflightFailure = &core.SuspendPreflightFailure{Detail: "source offline"}
			if !d.ApplyMovePreparation(first, p) {
				t.Fatal("the preparation applies")
			}
			capturedDrawn(d, 100, 44)
			wzPreparationRequest(t, readyKey(d, key(tea.KeyEnter)), "Retry checks the source again")
		}},
		{"move_asks_before_it_discards", moveAsksBeforeItDiscards},
		{"move_lists_source_blockers_and_checks_again", moveListsSourceBlockersAndChecksAgain},
		{"move_of_a_raw_checkout_asks_nothing", moveOfARawCheckoutAsksNothing},
	})
}

// An answer belongs to one destination. It survives a failed preparation, and
// an edit that changes the destination asks again.
func TestMoveConsentOutlivesAFailedPreparationButNotADestinationChange(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.config.Mut().Subagents.Oracle = []core.SubagentChoice{{Model: "advisor"}}
	first := openMoveReview(t, dashboard)
	dashboard.takeSubagentDiscovery()
	preparation := losingPreparation(core.SuspendConsent{}, 1)
	preparation.SuspendPreflight.Operations = nil
	preparation.Selection.SkipKeepPaths = []string{"build/cache"}
	if !dashboard.ApplyMovePreparation(first, preparation) {
		t.Fatal("the preparation applies")
	}
	discard := answerMoveQuestion(t, dashboard, WizardControlDiscardUntracked)
	if !dashboard.SetMovePreparationFailed("session-1", *discard.PreparationRequestID, errors.New("destination is unavailable")) {
		t.Fatal("the failure applies")
	}
	capturedDrawn(dashboard, 100, 44)
	resumeWizard(dashboard).form.Focus(WizardControlSubmit)
	retry, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || retry.PreparationRequestID == nil || !bool(retry.Consent.DiscardUntracked) || !slices.Equal(retry.SkipKeepPaths, preparation.Selection.SkipKeepPaths) {
		t.Fatalf("Retry must keep the answer: %+v", retry)
	}
	preparation.Selection.Consent = retry.Consent
	if !dashboard.ApplyMovePreparation(*retry.PreparationRequestID, preparation) {
		t.Fatal("the preparation applies")
	}

	wizard := resumeWizard(dashboard)
	wizard.ApplyExtraInteraction(dashboard, chat.InteractionToggle[WizardControl]{ID: WizardControlOracle})
	check, _ := dashboard.TakePrerequisiteCheck()
	changed, ok := check.(DashboardActionMoveSession)
	if !ok || changed.PreparationRequestID == nil || changed.Consent != (core.SuspendConsent{}) || len(changed.SkipKeepPaths) != 0 {
		t.Fatalf("a changed destination must ask again: %+v", check)
	}
}

// A Move carries this session's keep files, so the preflight lists none and
// the review must not ask about them.
func TestMoveAsksNothingAboutKeepFilesItCarries(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	first := openMoveReview(t, dashboard)
	preparation := movePreparation()
	preparation.SuspendPreflight = &core.SuspendPreflight{SessionID: "session-1"}
	if !dashboard.ApplyMovePreparation(first, preparation) {
		t.Fatal("the preparation applies")
	}
	text := wzSpacedText(drawn(dashboard, 100, 44))
	wzNotContains(t, text, "I understand")
	wzNotContains(t, text, "Keep directory contents")
	if _, submitted := pressMove(dashboard); !submitted {
		t.Fatal("a Move that loses nothing needs no answer")
	}
}

func TestSealedMoveRetryKeepsItsConsentUnasked(t *testing.T) {
	session := runningSession()
	dashboard := dashboardWithSession(session)
	operation := resumeIncompleteMove()
	operation.InPlace = true
	operation.InPlaceState.FenceDispatch("store")
	operation.CaptureContainerSettings(&session, dashboard.state.Get().MoveInheritedSettings(&session))
	operation.QueueAdmissionStarted = false
	operation.Selection.TargetTemplateID = wzPtr("podman")
	operation.Selection.Consent.DiscardUntracked = true
	dashboard.BeginMoveRecovery(operation)
	move, ok := dashboard.startMovePreparation(resumeWizard(dashboard)).(DashboardActionMoveSession)
	if !ok || move.Consent != operation.Selection.Consent {
		t.Fatalf("the retry sends its own consent: %+v", move)
	}
	preparation := losingPreparation(operation.Selection.Consent, 1)
	preparation.Selection = operation.Selection
	preparation.OperationID = operation.OperationID
	if !dashboard.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("the preparation applies")
	}
	wzNotContains(t, wzSpacedText(drawn(dashboard, 100, 44)), "I understand")
	if move, submitted := pressMove(dashboard); !submitted || move.PreparedMove.Selection.Consent != operation.Selection.Consent {
		t.Fatalf("the sealed retry is submitted unchanged: %+v", move)
	}
}

// #2598: the terminal Move review named uncopyable files without offering to skip them.
func TestMoveReviewSkipsNamedKeepPaths(t *testing.T) {
	d := dashboardWithSession(runningSession())
	first := openMoveReview(t, d)
	const root = "/work/.mj/keep/session-1/repo/.mj/keep/session-1/"
	const name = "cache/notes\\draft\nbackup"
	const pipe = "tmp/pipe"
	p := movePreparation()
	p.SuspendPreflight = &core.SuspendPreflight{SessionID: "session-1", Blockers: []core.SuspendBlocker{
		{
			Kind:      core.SuspendBlockerUncopyableKeepFiles,
			Paths:     []string{root + name, `C:/work/.mj/keep/session-1\tmp\pipe`},
			SkipPaths: []string{name, pipe},
		},
	}}
	if !d.ApplyMovePreparation(first, p) {
		t.Fatal("the blocked preparation must apply")
	}
	lines := drawn(d, 100, 44)
	label := "Skip " + core.VisiblePath(name)
	before, _, found := strings.Cut(wzModalText(lines, "Move ·"), label)
	if !found {
		t.Fatalf("no way to skip the named file:\n%s", strings.Join(lines, "\n"))
	}
	wzContains(t, before, "Skipped paths are deleted")
	wzContains(t, before, "kept on a raw checkout")
	wzClick(d, point(lines, label))
	prepare := func(paths ...string) DashboardActionMoveSession {
		t.Helper()
		check, _ := d.TakePrerequisiteCheck()
		move, ok := check.(DashboardActionMoveSession)
		if !ok || move.PreparationRequestID == nil || !slices.Equal(move.SkipKeepPaths, paths) {
			t.Fatalf("want new preparation skipping %q, got %+v", paths, check)
		}
		return move
	}
	one := prepare(name)
	drawn(d, 60, 20)
	readyKey(d, key(tea.KeyTab))
	readyKey(d, key(tea.KeySpace))
	both := prepare(name, pipe)
	if d.ApplyMovePreparation(*one.PreparationRequestID, p) {
		t.Fatal("a late result displaced the second edit")
	}
	p.Selection = both.MoveSelection
	p.SuspendPreflight.Blockers = nil
	if !d.ApplyMovePreparation(*both.PreparationRequestID, p) {
		t.Fatal("the new preparation must apply")
	}
	drawn(d, 60, 20)
	readyKey(d, key(tea.KeySpace))
	undo := prepare(name)
	if !slices.Equal(both.SkipKeepPaths, []string{name, pipe}) {
		t.Fatal("undo changed an earlier request")
	}
	if _, submitted := pressMove(d); submitted {
		t.Fatal("submitted a superseded preparation")
	}
	p.Selection = undo.MoveSelection
	p.SuspendPreflight.KeepDirs = []core.KeepDir{{SessionID: "session-1", Title: "This session"}}
	if !d.ApplyMovePreparation(*undo.PreparationRequestID, p) {
		t.Fatal("the preparation after undo must apply")
	}
	if _, submitted := pressMove(d); submitted {
		t.Fatal("skipping a file cannot answer the discard question")
	}
	answer := answerMoveQuestion(t, d, WizardControlDiscardUntracked)
	p.Selection = answer.MoveSelection
	if !d.ApplyMovePreparation(*answer.PreparationRequestID, p) {
		t.Fatal("the answered preparation must apply")
	}
	move, submitted := pressMove(d)
	if !submitted || !slices.Equal(move.PreparedMove.Selection.SkipKeepPaths, []string{name}) {
		t.Fatalf("Move must submit only the reviewed exclusions: %+v", move)
	}
}

func moveSkipPreparation(paths ...string) core.MovePreparation {
	p := movePreparation()
	p.SuspendPreflight = &core.SuspendPreflight{SessionID: "session-1", Blockers: []core.SuspendBlocker{{
		Kind: core.SuspendBlockerUncopyableKeepFiles, Paths: paths, SkipPaths: paths,
	}}}
	return p
}

func TestMoveSkipFocusAfterInsertion(t *testing.T) {
	d := dashboardWithSession(runningSession())
	if !d.ApplyMovePreparation(openMoveReview(t, d), moveSkipPreparation("target")) {
		t.Fatal("initial preparation rejected")
	}
	edit := answerMoveQuestion(t, d, skipKeepControl(0))
	p := moveSkipPreparation("a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l")
	p.Selection = edit.MoveSelection
	if !d.ApplyMovePreparation(*edit.PreparationRequestID, p) {
		t.Fatal("edited preparation rejected")
	}
	lines := drawn(d, 60, 20)
	if id, _ := resumeWizard(d).form.Focused(); id != skipKeepControl(12) || !strings.Contains(strings.Join(lines, "\n"), "Skip target") {
		t.Errorf("expected focus on visible target, got %v:\n%s", id, strings.Join(lines, "\n"))
	}
	readyKey(d, key(tea.KeySpace))
	check, _ := d.TakePrerequisiteCheck()
	undo, ok := check.(DashboardActionMoveSession)
	if !ok || len(undo.SkipKeepPaths) != 0 {
		t.Fatalf("Space must undo target, got %q", undo.SkipKeepPaths)
	}
}

func TestMoveSkipFocusAfterRemoval(t *testing.T) {
	d := dashboardWithSession(runningSession())
	if !d.ApplyMovePreparation(openMoveReview(t, d), moveSkipPreparation("a", "b", "c")) {
		t.Fatal("initial preparation rejected")
	}
	edit := answerMoveQuestion(t, d, skipKeepControl(0))
	drawn(d, 60, 20)
	readyKey(d, key(tea.KeyTab))
	p := moveSkipPreparation("c")
	p.Selection = edit.MoveSelection
	if !d.ApplyMovePreparation(*edit.PreparationRequestID, p) {
		t.Fatal("edited preparation rejected")
	}
	drawn(d, 60, 20)
	if id, _ := resumeWizard(d).form.Focused(); id != WizardControlCancel {
		t.Errorf("expected Cancel after b vanished, got %v", id)
	}
	readyKey(d, key(tea.KeySpace))
	if check, ok := d.TakePrerequisiteCheck(); ok {
		t.Fatalf("Space changed another path: %s", wzDebug(check))
	}
}

func TestMoveSkipASCIIWrap(t *testing.T) {
	d := dashboardWithSession(runningSession())
	ascii := core.SymbolSetAscii
	d.config.Mut().Advanced.Symbols = &ascii
	name := strings.Repeat("x", 39) + "suffix"
	if !d.ApplyMovePreparation(openMoveReview(t, d), moveSkipPreparation(name)) {
		t.Fatal("initial preparation rejected")
	}
	lines := drawn(d, 60, 32)
	text := strings.Join(lines, "\n")
	_, control, found := strings.Cut(text, "[ ] Skip")
	if !found || !strings.HasPrefix(strings.NewReplacer("|", "", " ", "", "\n", "").Replace(control), name) {
		t.Fatalf("missing end of skip label:\n%s", text)
	}
}
