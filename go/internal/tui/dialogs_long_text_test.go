package tui

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #2554: five dialogs cut off warnings and errors that did not fit,
// with no way to scroll to the rest.
func TestGoldenTuiDialogLongText(t *testing.T) {
	const failure = "could not lock config file /home/ada/.config/git/config: Permission denied\n" +
		"fatal: unable to write the new configuration because the directory is owned by another user"
	var output strings.Builder
	state := func(label string, dashboard *DashboardState, width, height int) {
		t.Helper()
		appendDialogRender(&output, label, width, height, drawn(dashboard, width, height))
	}

	importing := dashboardWithSession(stoppedSession())
	var checkouts []string
	for index := range 10 {
		checkouts = append(checkouts, fmt.Sprintf("/work/repo-%02d — 1 tracked change", index+1))
	}
	importing.ShowImportBundleConfirmation(checkouts, nil, nil, core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, "/work/repo")
	state("import: every checkout fits", importing, 80, 24)
	state("import: the first checkouts on a short terminal", importing, 60, 12)
	importing.HandleKey(key(tea.KeyPgDown))
	state("import: Page Down", importing, 60, 12)
	importing.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 5, Button: tea.MouseWheelDown})
	state("import: the wheel", importing, 60, 12)
	for !dialogsImportBundleFocused(importing, DialogControlField) {
		importing.HandleKey(key(tea.KeyTab))
	}
	state("import: Tab shows the project root", importing, 60, 12)
	pageUp := func() {
		for range 4 {
			importing.HandleKey(key(tea.KeyPgUp))
		}
	}
	pageUp()
	state("import: Page Up from the project root", importing, 60, 12)
	importing.HandleKey(key('2'))
	state("import: typing returns to the project root", importing, 60, 12)
	for !dialogsImportBundleFocused(importing, DialogControlImportManagedWorktree) {
		importing.HandleKey(key(tea.KeyTab))
	}
	drawn(importing, 60, 12)
	pageUp()
	drawn(importing, 60, 12)
	importing.HandleKey(key(' '))
	state("import: Space returns to the checkbox it changes", importing, 60, 12)
	importing.HandleKey(wzBackTab())
	state("import: Shift-Tab shows the project root under its label", importing, 60, 9)
	drawn(importing, 60, 8)
	importing.HandleKey(key(tea.KeyPgUp))
	drawn(importing, 60, 8)
	importing.HandleKey(key('6'))
	state("import: one row shows what is typed", importing, 60, 8)

	importing.ShowImportProgress("Chosen session")
	importing.UpdateImportProgress(2, nil, failure)
	state("progress: a long message", importing, 80, 24)
	importing.ShowImportRegistration()
	importing.UpdateImportProgress(3, nil, failure)
	state("progress: a short terminal", importing, 60, 12)
	importing.HandleKey(key(tea.KeyPgDown))
	state("progress: Page Down while it cannot be cancelled", importing, 60, 12)

	identity := dashboardWithSession(runningSession())
	identity.RequireGitIdentityCheck()
	identity.DispatchCommand(CommandIdNewSessionWizard)
	name := "Ada Lovelace"
	identity.ApplyGitIdentityCheck(client.GitIdentity{Name: &name}, nil)
	state("identity: the explanation comes first on a short terminal", identity, 60, 9)
	identity.HandleKey(key('a'))
	identity.HandleKey(key(tea.KeyEnter))
	identity.ApplyGitIdentitySave(client.GitIdentity{}, errors.New(failure))
	state("identity: a failure comes into view", identity, 60, 9)
	for !identity.mode.(ModeGitIdentity).form.IsFocused(GitIdentityControlSave) {
		identity.HandleKey(key(tea.KeyTab))
	}
	identity.HandleKey(key(tea.KeyEnter))
	drawn(identity, 60, 9)
	state("identity: a second save shows its status", identity, 60, 9)
	saving := func() GitIdentityControl {
		t.Helper()
		mode, ok := identity.mode.(ModeGitIdentity)
		if !ok || !mode.saving || mode.form.ConfirmationOpen() {
			t.Fatalf("the save does not hold the dialog: %#v", identity.mode)
		}
		focused, _ := mode.form.Focused()
		return focused
	}
	focused := saving()
	for _, event := range []tea.KeyPressMsg{
		key(tea.KeyTab), key(tea.KeyDown), key(tea.KeyEscape), key(tea.KeyEnter), key('x'),
	} {
		if action := identity.HandleKey(event); !reflect.DeepEqual(action, DashboardActionNone{}) {
			t.Fatalf("%v while saving: %#v", event, action)
		}
		if now := saving(); now != focused {
			t.Fatalf("%v while saving moved the focus from %v to %v", event, focused, now)
		}
	}
	state("identity: other keys leave the status in view", identity, 60, 9)
	identity.HandleKey(key(tea.KeyPgDown))
	state("identity: Page Down while saving", identity, 60, 9)
	identity.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 4, Button: tea.MouseWheelUp})
	state("identity: the wheel while saving", identity, 60, 9)
	saving()
	identity.ApplyGitIdentitySave(client.GitIdentity{}, errors.New(failure))
	identity.HandleKey(key(tea.KeyTab))
	identity.HandleKey(key('b'))
	state("identity: typing returns to the field", identity, 60, 9)
	state("identity: the whole failure", identity, 80, 24)

	targets := dashboardWithSession(runningSession())
	template := targets.config.Get().Targets["podman"]
	for index := range 9 {
		targets.config.Mut().Targets[fmt.Sprintf("spare-%d", index)] = template
	}
	targets.beginTargetActions()
	drawn(targets, 60, 12)
	targets.HandleKey(key(tea.KeyPgDown))
	state("targets: Page Down moves the selection while nothing scrolls", targets, 60, 12)
	for range 2 {
		targets.HandleKey(key(tea.KeyTab))
	}
	targets.HandleKey(key(tea.KeyEnter))
	mode, ok := targets.mode.(ModeTargetActions)
	if !ok || mode.testing == nil {
		t.Fatalf("no test runs in %T", targets.mode)
	}
	targets.ApplyTargetTest(*mode.testing, errors.New(failure))
	state("targets: a failure beside the list", targets, 60, 12)
	targets.HandleKey(key(tea.KeyPgDown))
	state("targets: Page Down scrolls the failure", targets, 60, 12)
	targets.HandleKey(key(tea.KeyDown))
	state("targets: Down moves the selection", targets, 60, 12)
	state("targets: the whole failure", targets, 100, 40)
	drawn(targets, 60, 8)
	targets.HandleKey(key(tea.KeyPgDown))
	state("targets: Page Down moves the selection while no text fits", targets, 60, 8)

	container := dashboardWithContainerSession()
	container.beginContainerEdit()
	editor := containerEditor(t, container)
	editor.source.SetValue("~/cache")
	editor.form.Focus(ContainerEditFocusSource)
	state("container: the focused field on a short terminal", container, 60, 12)
	container.HandleKey(key(tea.KeyEnter))
	container.ContainerPathResolved(container.PathInputContext(), "", errors.New(failure))
	state("container: a failure comes into view", container, 60, 12)
	container.HandleKey(key(tea.KeyPgDown))
	state("container: Page Down", container, 60, 12)
	container.HandleKey(key('s'))
	state("container: typing returns to the field", container, 60, 12)
	var candidates []string
	for index := range 9 {
		candidates = append(candidates, fmt.Sprintf("~/caches-%d/", index))
	}
	container.HandleKey(dialogsControlKey(' '))
	container.ApplyPathCompletions(container.PathInputContext(), "~/caches", core.PathCompletion{Candidates: candidates})
	drawn(container, 60, 15)
	container.HandleKey(key(tea.KeyPgDown))
	state("container: Page Down moves in the open completions", container, 60, 15)
	wheelAway := func() {
		for range 20 {
			container.HandleMouse(tea.MouseWheelMsg{X: 12, Y: 3, Button: tea.MouseWheelUp})
		}
	}
	wheelAway()
	state("container: no completions without their field", container, 60, 15)
	container.HandleKey(key(tea.KeyDown))
	state("container: Down brings back the field and its completions", container, 60, 15)
	container.HandleKey(key(tea.KeyEscape))
	wheelAway()
	drawn(container, 60, 15)
	container.HandleKey(dialogsControlKey(' '))
	state("container: asking for completions returns to the field", container, 60, 15)
	container.HandleKey(key(tea.KeyPgUp))
	container.HandleKey(key(tea.KeyPgUp))
	drawn(container, 60, 15)
	container.ApplyPathCompletions(container.PathInputContext(), "~/caches", core.PathCompletion{Candidates: candidates})
	state("container: completions return to the field", container, 60, 15)
	container.HandleKey(key(tea.KeyEscape))
	for containerEditor(t, container).focused() != ContainerEditFocusAccess {
		container.HandleKey(key(tea.KeyTab))
	}
	drawn(container, 60, 15)
	container.HandleKey(key(tea.KeyPgUp))
	container.HandleKey(key(tea.KeyPgUp))
	drawn(container, 60, 15)
	container.HandleKey(key(tea.KeyEnter))
	state("container: opening the access list returns to its field", container, 60, 15)
	wheelAway()
	state("container: no access list without its field", container, 60, 15)

	container = dashboardWithContainerSession()
	container.beginContainerEdit()
	editor = containerEditor(t, container)
	for _, name := range []string{"b", "c"} {
		editor.mounts = append(editor.mounts, core.AdditionalMount{Source: "/srv/" + name, Destination: "/mnt/" + name})
	}
	editor.prepare()
	editor.form.Focus(ContainerEditFocusMounts)
	drawn(container, 60, 12)
	scrollAway := func() {
		for range 3 {
			// The wheel would move the selection while it is over the list.
			container.HandleKey(key(tea.KeyPgDown))
			drawn(container, 60, 12)
		}
	}
	scrollAway()
	state("container: the attached directories scrolled away", container, 60, 12)
	container.HandleKey(key(tea.KeyDown))
	state("container: Down returns to the attached directories", container, 60, 12)
	scrollAway()
	container.HandleKey(key('d'))
	state("container: d returns to the list it shortens", container, 60, 12)

	wizard := dashboardAtMountEditor("/opt")
	newWizard(wizard).form.Focus(WizardControlMountSource)
	drawn(wizard, 60, 14)
	wizard.HandleKey(dialogsControlKey(' '))
	wizard.ApplyPathCompletions(wizard.PathInputContext(), "/opt", core.PathCompletion{Candidates: []string{"/opt/one/", "/opt/two/"}})
	state("wizard: completions beside their field", wizard, 60, 14)
	for range 20 {
		wizard.HandleMouse(tea.MouseWheelMsg{X: 12, Y: 4, Button: tea.MouseWheelUp})
	}
	state("wizard: no completions without their field", wizard, 60, 14)
	wizard.HandleKey(key(tea.KeyDown))
	state("wizard: Down brings back the field and its completions", wizard, 60, 14)

	core.AssertGolden(t, "testdata", "tui-dialog-long-text", strings.TrimRight(output.String(), "\n"))
}

// The text goldens do not record colors, which a modal's background resets in
// everything drawn before it.
func TestScrollingDialogsKeepTheColorsOfTheirText(t *testing.T) {
	const failure = "disk is full"
	palette := chat.ThemePalette()
	shows := func(dashboard *DashboardState, text string, want chat.Color) {
		t.Helper()
		terminal := newDialogsTerminal(100, 40)
		terminal.draw(dashboard)
		at := point(bufferLines(terminal.buffer), text)
		if got := chat.CellStyle(terminal.buffer.CellAt(at.X, at.Y)).Fg; got != want {
			t.Errorf("%q is drawn in %v, want %v", text, got, want)
		}
	}

	importing := dashboardWithSession(stoppedSession())
	importing.ShowImportBundleConfirmation([]string{"/work/dirty"}, []string{"/work/omitted"}, []string{"/work/scratch"},
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, "/work/repo")
	for _, path := range []string{"/work/dirty", "/work/omitted", "/work/scratch"} {
		shows(importing, path, palette.Warning)
	}
	importing.ShowImportProgress("Chosen session")
	shows(importing, "The dashboard remains responsive", palette.Muted)

	identity := dashboardWithSession(runningSession())
	identity.RequireGitIdentityCheck()
	identity.DispatchCommand(CommandIdNewSessionWizard)
	name := "Ada Lovelace"
	identity.ApplyGitIdentityCheck(client.GitIdentity{Name: &name}, nil)
	shows(identity, "Git on this host", palette.Muted)
	identity.HandleKey(key('a'))
	identity.HandleKey(key(tea.KeyEnter))
	shows(identity, "Saving Git identity", palette.Muted)
	identity.ApplyGitIdentitySave(client.GitIdentity{}, errors.New(failure))
	shows(identity, failure, palette.Warning)

	targets := dashboardWithSession(runningSession())
	targets.beginTargetActions()
	for range 2 {
		targets.HandleKey(key(tea.KeyTab))
	}
	targets.HandleKey(key(tea.KeyEnter))
	shows(targets, "Testing podman", palette.Accent)
	shows(targets, "Up/Down selects target", palette.Muted)
	targets.ApplyTargetTest("podman", errors.New(failure))
	shows(targets, failure, palette.Warning)

	container := dashboardWithContainerSession()
	container.beginContainerEdit()
	editor := containerEditor(t, container)
	editor.source.SetValue("~/cache")
	editor.form.Focus(ContainerEditFocusSource)
	container.HandleKey(key(tea.KeyEnter))
	container.ContainerPathResolved(container.PathInputContext(), "", errors.New(failure))
	shows(container, failure, palette.Warning)

	origin := dashboardWithSession(stoppedSession())
	origin.ShowRepositoryOriginDialog("session-1", "repo", "b41dc78", "/work/archived", "/work/configured", DashboardActionNone{})
	shows(origin, "Type or paste into Source", palette.Muted)
}
