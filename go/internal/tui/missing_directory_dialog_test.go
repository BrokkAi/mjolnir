package tui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const missingDirectoryReplacement = "/srv/replacement"

// missingDirectoryPreflight is what the daemon answers when the session's
// working directory is gone.
func missingDirectoryPreflight(savedEdits bool) core.ResumeRepositorySourcePreflightMissingDirectory {
	return core.ResumeRepositorySourcePreflightMissingDirectory{
		Receipt:                  core.ResumeRepositorySourceReceipt{CheckpointSha256: "abc123"},
		OriginalDirectory:        "/home/dev/deleted-project",
		TargetID:                 "podman",
		HasSavedUncommittedEdits: savedEdits,
	}
}

// openMissingDirectoryFromResume opens the dialog the way the dashboard does:
// from the Resume wizard's repository preflight.
func openMissingDirectoryFromResume(t *testing.T, savedEdits bool) (*DashboardState, *dialogsTerminal) {
	t.Helper()
	dashboard := dashboardWithSession(stoppedSession())
	check, ok := pressResume(t, dashboard).(DashboardActionPreflightResumeRepositories)
	if !ok {
		t.Fatal("Resume sends a repository check")
	}
	launch, ok := check.Launch.(DashboardActionResumeSession)
	if !ok {
		t.Fatalf("launch %T", check.Launch)
	}
	generation := dashboard.SessionPreflightGeneration()
	if !deliverResumeCheckResult(dashboard, generation, func(dashboard *DashboardState) {
		dashboard.ShowMissingDirectoryDialog(launch, missingDirectoryPreflight(savedEdits))
	}) {
		t.Fatal("the check's result applies")
	}
	terminal := newDialogsTerminal(100, 24)
	terminal.draw(dashboard)
	return dashboard, terminal
}

func missingDirectory(t *testing.T, dashboard *DashboardState) *MissingDirectoryDialog {
	t.Helper()
	mode, ok := dashboard.mode.(ModeMissingDirectory)
	if !ok {
		t.Fatalf("mode %T, want the missing-directory dialog", dashboard.mode)
	}
	return mode.MissingDirectoryDialog
}

// typeAndCheck types text and presses Enter, answering the check it starts.
func typeAndCheck(t *testing.T, dashboard *DashboardState, terminal *dialogsTerminal, text string) DashboardActionValidateReplacementDirectory {
	t.Helper()
	// After an answer the focus is on the opt-in or Resume.
	missingDirectory(t, dashboard).form.Focus(DialogControlField)
	terminal.draw(dashboard)
	dashboard.HandlePaste(text)
	terminal.draw(dashboard)
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionValidateReplacementDirectory)
	if !ok {
		t.Fatalf("Enter in the field checks %q", text)
	}
	terminal.draw(dashboard)
	return check
}

// The dialog is a golden of what a person sees at each step: nothing checked,
// a check running, a refusal, a Git checkout with and without saved edits and
// the opt-in, and a plain folder that cannot take them.
func TestGoldenTuiMissingDirectoryDialog(t *testing.T) {
	var output strings.Builder
	capture := func(label string, terminal *dialogsTerminal, dashboard *DashboardState, width, height int) {
		terminal.draw(dashboard)
		appendDialogRender(&output, label, width, height, bufferLines(terminal.buffer))
	}

	dashboard, terminal := openMissingDirectoryFromResume(t, true)
	capture("nothing checked", terminal, dashboard, 100, 24)

	typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
	capture("checking", terminal, dashboard, 100, 24)

	context := dashboard.PathInputContext()
	dashboard.ApplyReplacementDirectoryValidation(context, "", "", errors.New("/srv/replacement does not exist on podman"))
	capture("refused", terminal, dashboard, 100, 24)

	typeAndCheck(t, dashboard, terminal, "2")
	context = dashboard.PathInputContext()
	dashboard.ApplyReplacementDirectoryValidation(context, "/srv/replacement2", "", nil)
	capture("git checkout, saved edits offered, unchecked", terminal, dashboard, 100, 24)

	dashboard.HandleKey(key(' '))
	capture("opt-in ticked", terminal, dashboard, 100, 24)

	typeAndCheck(t, dashboard, terminal, "3")
	context = dashboard.PathInputContext()
	dashboard.ApplyReplacementDirectoryValidation(context, "/srv/replacement23", core.PlainDirectoryNoRepository, nil)
	capture("plain folder, saved edits cannot be restored", terminal, dashboard, 100, 24)

	// The field scrolls into view while it has focus.
	shortDashboard, _ := openMissingDirectoryFromResume(t, true)
	capture("short terminal, field focused", newDialogsTerminal(60, 12), shortDashboard, 60, 12)

	noEdits, noEditsTerminal := openMissingDirectoryFromResume(t, false)
	typeAndCheck(t, noEdits, noEditsTerminal, missingDirectoryReplacement)
	noEdits.ApplyReplacementDirectoryValidation(noEdits.PathInputContext(), missingDirectoryReplacement, "", nil)
	capture("git checkout, no saved edits", noEditsTerminal, noEdits, 100, 24)

	core.AssertGolden(t, "testdata", "tui-missing-directory-dialog", output.String())
}

// A check's answer counts only for the dialog and text it was asked about.
func TestMissingDirectoryDialogDropsStaleValidationAnswers(t *testing.T) {
	t.Run("the text changed", func(t *testing.T) {
		dashboard, terminal := openMissingDirectoryFromResume(t, true)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		asked := dashboard.PathInputContext()
		dashboard.HandlePaste("x")
		dashboard.ApplyReplacementDirectoryValidation(asked, missingDirectoryReplacement, "", nil)
		if dialog := missingDirectory(t, dashboard); dialog.phase != missingDirectoryUnchecked || dialog.resolved != "" {
			t.Fatalf("a stale answer reached the edited dialog: phase %v, resolved %q", dialog.phase, dialog.resolved)
		}
	})

	t.Run("the text changed and changed back", func(t *testing.T) {
		dashboard, terminal := openMissingDirectoryFromResume(t, true)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		asked := dashboard.PathInputContext()
		dashboard.HandlePaste("x")
		dashboard.HandleKey(key(tea.KeyBackspace))
		if text := missingDirectory(t, dashboard).directory.Value(); text != missingDirectoryReplacement {
			t.Fatalf("text %q", text)
		}
		dashboard.ApplyReplacementDirectoryValidation(asked, missingDirectoryReplacement, "", nil)
		if phase := missingDirectory(t, dashboard).phase; phase != missingDirectoryUnchecked {
			t.Fatalf("an answer for an earlier check was taken: phase %v", phase)
		}
	})

	t.Run("a newer check replaced it", func(t *testing.T) {
		dashboard, terminal := openMissingDirectoryFromResume(t, true)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		first := dashboard.PathInputContext()
		dashboard.HandlePaste("2")
		terminal.draw(dashboard)
		if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionValidateReplacementDirectory); !ok {
			t.Fatal("the second check starts")
		}
		dashboard.ApplyReplacementDirectoryValidation(first, missingDirectoryReplacement, "", nil)
		if dialog := missingDirectory(t, dashboard); dialog.phase != missingDirectoryChecking {
			t.Fatalf("the first check's answer ended the second: phase %v", dialog.phase)
		}
	})

	t.Run("cancelled and reopened with the same text", func(t *testing.T) {
		dashboard, terminal := openMissingDirectoryFromResume(t, true)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		asked := dashboard.PathInputContext()
		cancelMissingDirectory(t, dashboard, terminal)
		if _, ok := dashboard.mode.(ModeResume); !ok {
			t.Fatalf("Cancel returns to the Resume wizard, not %T", dashboard.mode)
		}
		dashboard.ApplyReplacementDirectoryValidation(asked, missingDirectoryReplacement, "", nil)
		if _, ok := dashboard.mode.(ModeResume); !ok {
			t.Fatalf("a late answer changed %T", dashboard.mode)
		}

		launch := resumeLaunch(t, readyKey(dashboard, key(tea.KeyEnter))).(DashboardActionResumeSession)
		dashboard.ShowMissingDirectoryDialog(launch, missingDirectoryPreflight(true))
		terminal.draw(dashboard)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		dashboard.ApplyReplacementDirectoryValidation(asked, missingDirectoryReplacement, "", nil)
		dialog := missingDirectory(t, dashboard)
		if dialog.phase != missingDirectoryChecking {
			t.Fatalf("the earlier dialog's answer reached the reopened one: phase %v", dialog.phase)
		}
		dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), missingDirectoryReplacement, "", nil)
		if phase := missingDirectory(t, dashboard).phase; phase != missingDirectoryAccepted {
			t.Fatalf("the reopened dialog's own answer was dropped: phase %v", phase)
		}
	})

	t.Run("a reopened dialog starts clean", func(t *testing.T) {
		dashboard, terminal := openMissingDirectoryFromResume(t, true)
		typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
		dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), missingDirectoryReplacement, "", nil)
		terminal.draw(dashboard)
		dashboard.HandleKey(key(' '))
		if !missingDirectory(t, dashboard).restore {
			t.Fatal("the opt-in was not ticked")
		}
		launch := missingDirectory(t, dashboard).launch
		dashboard.ShowMissingDirectoryDialog(launch, missingDirectoryPreflight(true))
		dialog := missingDirectory(t, dashboard)
		if dialog.directory.Value() != "" || dialog.phase != missingDirectoryUnchecked || dialog.restore || dialog.resolved != "" {
			t.Fatalf("reopened with %q, phase %v, restore %t, resolved %q", dialog.directory.Value(), dialog.phase, dialog.restore, dialog.resolved)
		}
	})
}

// Saved edits are offered only for a committed Git checkout, start unticked,
// and are asked again for every directory; Resume waits for the check.
func TestMissingDirectoryRestoreIsAnOptInForGitCheckoutsOnly(t *testing.T) {
	dashboard, terminal := openMissingDirectoryFromResume(t, true)

	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Enter on an empty field: %#v", action)
	}
	if dialog := missingDirectory(t, dashboard); dialog.phase != missingDirectoryRefused || dialog.failure == "" {
		t.Fatalf("an empty field is refused with a reason: phase %v, %q", dialog.phase, dialog.failure)
	}

	typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
	// Resume is not offered until the answer arrives.
	if action := dashboard.HandleKey(key(tea.KeyTab)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Tab: %#v", action)
	}
	if _, resumed := dashboard.mode.(ModeMissingDirectory); !resumed {
		t.Fatal("the dialog closed before its check was answered")
	}

	dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), "/srv/real/replacement", "", nil)
	terminal.draw(dashboard)
	dialog := missingDirectory(t, dashboard)
	if !dialog.offersRestore() || dialog.restore {
		t.Fatalf("a Git checkout offers the opt-in unticked: offered %t, ticked %t", dialog.offersRestore(), dialog.restore)
	}
	if !strings.Contains(strings.Join(bufferLines(terminal.buffer), "\n"), "Restore saved uncommitted edits") {
		t.Fatal("the opt-in is not drawn")
	}

	// Resume without ticking carries no restore, and the checked directory.
	resumed, ok := pressPrimary(t, dashboard, terminal).(DashboardActionConfirmMissingDirectoryResume)
	if !ok {
		t.Fatal("Resume confirms the replacement")
	}
	wantDirectory := "/srv/real/replacement"
	if resumed.Launch.ProjectDirectory == nil || *resumed.Launch.ProjectDirectory != wantDirectory || resumed.Launch.RestoreUncommittedEdits {
		t.Fatalf("unticked launch %#v", resumed.Launch)
	}
	if resumed.Receipt.CheckpointSha256 != "abc123" {
		t.Fatalf("the receipt from the preflight was lost: %#v", resumed.Receipt)
	}
	wzInDashboard(t, dashboard)
}

func TestMissingDirectoryRestoreCarriesTheTickAndNotesAPlainFolder(t *testing.T) {
	dashboard, terminal := openMissingDirectoryFromResume(t, true)
	typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
	dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), missingDirectoryReplacement, "", nil)
	terminal.draw(dashboard)
	dashboard.HandleKey(key(' '))
	if !missingDirectory(t, dashboard).restore {
		t.Fatal("Space ticks the opt-in")
	}
	// Editing the directory makes the check and the opt-in start over.
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key(tea.KeyTab))
	terminal.draw(dashboard)
	if focused, _ := missingDirectory(t, dashboard).form.Focused(); focused != DialogControlField {
		t.Fatalf("focus %v, want the directory field", focused)
	}
	dashboard.HandlePaste("x")
	if dialog := missingDirectory(t, dashboard); dialog.restore || dialog.phase != missingDirectoryUnchecked {
		t.Fatalf("an edit kept phase %v, restore %t", dialog.phase, dialog.restore)
	}

	// Ticked and unedited: the launch carries it.
	dashboard.HandleKey(key(tea.KeyBackspace))
	terminal.draw(dashboard)
	if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionValidateReplacementDirectory); !ok {
		t.Fatal("Enter checks again")
	}
	dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), missingDirectoryReplacement, "", nil)
	terminal.draw(dashboard)
	dashboard.HandleKey(key(' '))
	resumed, ok := pressPrimary(t, dashboard, terminal).(DashboardActionConfirmMissingDirectoryResume)
	if !ok || !resumed.Launch.RestoreUncommittedEdits || *resumed.Launch.ProjectDirectory != missingDirectoryReplacement {
		t.Fatalf("ticked launch %#v", resumed)
	}

	// A plain folder cannot take saved edits, so the opt-in is not offered
	// and a launch never carries it.
	plain, plainTerminal := openMissingDirectoryFromResume(t, true)
	typeAndCheck(t, plain, plainTerminal, missingDirectoryReplacement)
	plain.ApplyReplacementDirectoryValidation(plain.PathInputContext(), missingDirectoryReplacement, core.PlainDirectoryNoRepository, nil)
	plainTerminal.draw(plain)
	if dialog := missingDirectory(t, plain); dialog.offersRestore() {
		t.Fatal("a plain folder offers to restore saved edits")
	}
	if strings.Contains(strings.Join(bufferLines(plainTerminal.buffer), "\n"), "Restore saved uncommitted edits") {
		t.Fatal("the opt-in is drawn for a plain folder")
	}
	if missingDirectory(t, plain).restore {
		t.Fatal("an opt-in that is not offered is ticked")
	}
	resumed, ok = pressPrimary(t, plain, plainTerminal).(DashboardActionConfirmMissingDirectoryResume)
	if !ok || resumed.Launch.RestoreUncommittedEdits {
		t.Fatalf("plain folder launch %#v", resumed)
	}

	// With nothing saved, a Git checkout offers nothing either.
	clean, cleanTerminal := openMissingDirectoryFromResume(t, false)
	typeAndCheck(t, clean, cleanTerminal, missingDirectoryReplacement)
	clean.ApplyReplacementDirectoryValidation(clean.PathInputContext(), missingDirectoryReplacement, "", nil)
	if missingDirectory(t, clean).offersRestore() {
		t.Fatal("the opt-in is offered when no edits were saved")
	}
}

// Cancel leaves the Resume wizard as it was, so a person can change the
// target or profile; Resume there starts a new check, whose dialog is new.
func TestMissingDirectoryCancelReturnsToTheResumeWizard(t *testing.T) {
	dashboard, terminal := openMissingDirectoryFromResume(t, true)
	if _, ok := dashboard.HandleKey(key(tea.KeyTab)).(DashboardActionNone); !ok {
		t.Fatal("Tab")
	}
	terminal.draw(dashboard)
	if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionNone); !ok { // Cancel is the first button.
		t.Fatal("Cancel")
	}
	if _, ok := dashboard.mode.(ModeResume); !ok {
		t.Fatalf("mode %T, want the Resume wizard", dashboard.mode)
	}
	if again, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatalf("Resume sends a new check, got %#v", again)
	}
}

// An answer for a dialog that closed is not applied to the screen that
// replaced it.
func TestMissingDirectoryAnswerIsDroppedWhenAnotherScreenOpens(t *testing.T) {
	dashboard, terminal := openMissingDirectoryFromResume(t, false)
	typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
	asked := dashboard.PathInputContext()
	dashboard.CancelModal()
	dashboard.ApplyReplacementDirectoryValidation(asked, missingDirectoryReplacement, "", nil)
	wzInDashboard(t, dashboard)
}

// pressPrimary moves focus to Resume and presses it.
func pressPrimary(t *testing.T, dashboard *DashboardState, terminal *dialogsTerminal) DashboardAction {
	t.Helper()
	for range 6 {
		terminal.draw(dashboard)
		if focused, ok := missingDirectory(t, dashboard).form.Focused(); ok && focused == DialogControlPrimary {
			return dashboard.HandleKey(key(tea.KeyEnter))
		}
		dashboard.HandleKey(key(tea.KeyTab))
	}
	t.Fatal("Resume cannot be reached")
	return nil
}

// cancelMissingDirectory presses Escape and confirms discarding the typed
// directory.
func cancelMissingDirectory(t *testing.T, dashboard *DashboardState, terminal *dialogsTerminal) {
	t.Helper()
	dashboard.HandleKey(key(tea.KeyEscape))
	terminal.draw(dashboard)
	dashboard.HandleKey(key(tea.KeyTab))
	terminal.draw(dashboard)
	dashboard.HandleKey(key(tea.KeyEnter))
}

// acceptedWithRestoreTicked validates missingDirectoryReplacement, ticks the
// opt-in and returns focus to the field.
func acceptedWithRestoreTicked(t *testing.T) (*DashboardState, *dialogsTerminal) {
	t.Helper()
	dashboard, terminal := openMissingDirectoryFromResume(t, true)
	typeAndCheck(t, dashboard, terminal, missingDirectoryReplacement)
	dashboard.ApplyReplacementDirectoryValidation(dashboard.PathInputContext(), "/srv/real/replacement", "", nil)
	terminal.draw(dashboard)
	dashboard.HandleKey(key(' '))
	dialog := missingDirectory(t, dashboard)
	if dialog.currentPhase() != missingDirectoryAccepted || !dialog.restore {
		t.Fatalf("phase %v, restore %t", dialog.currentPhase(), dialog.restore)
	}
	dialog.form.Focus(DialogControlField)
	terminal.draw(dashboard)
	return dashboard, terminal
}

// requireInvalidated fails unless the dialog no longer treats the text as
// checked: Resume is off, the opt-in is gone and cleared, and Enter checks the
// text the field now holds.
func requireInvalidated(t *testing.T, dashboard *DashboardState, terminal *dialogsTerminal) {
	t.Helper()
	dialog := missingDirectory(t, dashboard)
	if dialog.currentPhase() != missingDirectoryUnchecked || dialog.offersRestore() || dialog.restore {
		t.Fatalf("phase %v, offered %t, ticked %t", dialog.currentPhase(), dialog.offersRestore(), dialog.restore)
	}
	terminal.draw(dashboard)
	if strings.Contains(strings.Join(bufferLines(terminal.buffer), "\n"), "Restore saved uncommitted edits") {
		t.Fatal("the opt-in is still drawn")
	}
	// Resume is disabled, so no key reaches it.
	for range 6 {
		if focused, _ := dialog.form.Focused(); focused == DialogControlPrimary {
			t.Fatal("Resume can take focus for a directory that was not checked")
		}
		dashboard.HandleKey(key(tea.KeyTab))
		terminal.draw(dashboard)
		dialog = missingDirectory(t, dashboard)
	}
	dialog.form.Focus(DialogControlField)
	terminal.draw(dashboard)
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionValidateReplacementDirectory)
	if !ok || check.Directory != strings.TrimSpace(dialog.directory.Value()) {
		t.Fatalf("Enter checks the new text: %#v", check)
	}
}

// Accepting a path completion changes the text without an edit, and must end
// the check like one.
func TestMissingDirectoryAcceptedCompletionEndsTheCheck(t *testing.T) {
	dashboard, terminal := acceptedWithRestoreTicked(t)
	dashboard.HandleKey(dialogsControlKey(' '))
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), missingDirectoryReplacement, core.PathCompletion{
		Candidates: []string{missingDirectoryReplacement + "-a/", missingDirectoryReplacement + "-b/"},
	}, nil)
	dialog := missingDirectory(t, dashboard)
	if !dialog.directory.IsCompleting() || dialog.currentPhase() != missingDirectoryAccepted || !dialog.restore {
		t.Fatal("opening the popup without changing the text keeps the check")
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if text := missingDirectory(t, dashboard).directory.Value(); text != missingDirectoryReplacement+"-a/" {
		t.Fatalf("the completion was not accepted: %q", text)
	}
	requireInvalidated(t, dashboard, terminal)
}

func TestMissingDirectoryInsertedCompletionEndsTheCheckForGood(t *testing.T) {
	dashboard, terminal := acceptedWithRestoreTicked(t)
	insert := missingDirectoryReplacement + "-a/"
	dashboard.HandleKey(dialogsControlKey(' '))
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), missingDirectoryReplacement, core.PathCompletion{
		Candidates: []string{insert},
		Insert:     &insert,
	}, nil)
	if text := missingDirectory(t, dashboard).directory.Value(); text != insert {
		t.Fatalf("the single match was not inserted: %q", text)
	}
	requireInvalidated(t, dashboard, terminal)

	// Editing back to the checked text does not bring the check back.
	dashboard, terminal = acceptedWithRestoreTicked(t)
	dashboard.HandleKey(dialogsControlKey(' '))
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), missingDirectoryReplacement, core.PathCompletion{
		Candidates: []string{insert},
		Insert:     &insert,
	}, nil)
	for range len("-a/") {
		dashboard.HandleKey(key(tea.KeyBackspace))
	}
	dialog := missingDirectory(t, dashboard)
	if dialog.directory.Value() != missingDirectoryReplacement {
		t.Fatalf("text %q", dialog.directory.Value())
	}
	requireInvalidated(t, dashboard, terminal)
}
