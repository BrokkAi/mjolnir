package tui

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

	keep := longErrorDialogs["suspend: keep listing failure"](t, failure)
	state("suspend: failed keep listing", keep, 80, 24)
	state("suspend: failed keep listing on a short terminal", keep, 60, 12)

	usage := dashboardWithSession(stoppedSession())
	usage.beginSessionUsageReport(nil)
	state("usage: loading", usage, 60, 9)
	usage.ApplySessionUsageResult(usage.usageRequestGeneration, core.SessionUsageReport{
		Sessions: []core.SessionUsageEstimate{{SessionID: "one", Profile: "work", Title: "First session"}, {SessionID: "two", Profile: "work", Title: "Second session"}},
	}, nil)
	state("usage: one result row", usage, 60, 8)
	state("usage: load failure", longErrorDialogs["usage dashboard"](t, failure+"\nPlease contact the owner."), 60, 12)

	importing := dashboardWithSession(stoppedSession())
	var checkouts []string
	for index := range 10 {
		checkouts = append(checkouts, fmt.Sprintf("/work/repo-%02d — 1 tracked change", index+1))
	}
	importing.ShowImportProgress("Chosen session")
	importing.ShowImportBundleConfirmation(checkouts, nil, nil, nil, core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, "/work/repo")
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
	targets.ApplyTargetTest(mode.testing.Run, nil, errors.New(failure))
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
	openLoadedContainerEditor(container)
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
	container.ApplyPathCompletions(container.PathInputContext(), "~/caches", core.PathCompletion{Candidates: candidates}, nil)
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
	container.ApplyPathCompletions(container.PathInputContext(), "~/caches", core.PathCompletion{Candidates: candidates}, nil)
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
	openLoadedContainerEditor(container)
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

	container = dashboardWithContainerSession()
	openLoadedContainerEditor(container)
	for containerEditor(t, container).focused() != ContainerEditFocusSave {
		container.HandleKey(key(tea.KeyTab))
	}
	drawn(container, 60, 12)
	save, ok := container.HandleKey(key(tea.KeyEnter)).(DashboardActionSaveContainerSettings)
	if !ok {
		t.Fatal("Save did not save")
	}
	state("container: a save shows its status", container, 60, 12)
	container.HandleKey(key(tea.KeyTab))
	container.HandleKey(key('x'))
	state("container: other keys leave the status in view", container, 60, 12)
	container.HandleKey(key(tea.KeyPgDown))
	state("container: Page Down while saving", container, 60, 12)
	state("container: saving", container, 80, 40)
	container.ContainerSettingsFailed(save.SaveID, errors.New(failure))
	state("container: a failed save comes into view", container, 60, 12)
	state("container: the failed save", container, 80, 40)

	wizard := dashboardAtMountEditor("/opt")
	newWizard(wizard).form.Focus(WizardControlMountSource)
	drawn(wizard, 60, 14)
	wizard.HandleKey(dialogsControlKey(' '))
	wizard.ApplyPathCompletions(wizard.PathInputContext(), "/opt", core.PathCompletion{Candidates: []string{"/opt/one/", "/opt/two/"}}, nil)
	state("wizard: completions beside their field", wizard, 60, 14)
	for range 20 {
		wizard.HandleMouse(tea.MouseWheelMsg{X: 12, Y: 4, Button: tea.MouseWheelUp})
	}
	state("wizard: no completions without their field", wizard, 60, 14)
	wizard.HandleKey(key(tea.KeyDown))
	state("wizard: Down brings back the field and its completions", wizard, 60, 14)

	lines31 := make([]string, 31)
	for index := range lines31 {
		lines31[index] = fmt.Sprintf("line %02d of the failure", index+1)
	}
	launching := launchFailure(t, strings.Join(lines31, "\n"))
	state("launch: the first lines of a failure", launching, 60, 12)
	launching.HandleKey(key(tea.KeyPgDown))
	state("launch: Page Down", launching, 60, 12)
	launching.HandleKey(key(tea.KeyEnd))
	state("launch: End", launching, 60, 12)
	launching.HandleKey(key(tea.KeyHome))
	launching.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 5, Button: tea.MouseWheelDown})
	state("launch: the wheel after Home", launching, 60, 12)
	state("launch: one row of the failure", launching, 60, 8)
	state("launch: the blank rows stay while the failure fits", launchFailure(t, failure), 80, 24)

	changed := changedFilesFailure(t, failure)
	state("changed files: the whole failure", changed, 100, 40)
	state("changed files: a failure on a short terminal", changed, 60, 9)
	changed.HandleKey(key(tea.KeyPgDown))
	state("changed files: Page Down", changed, 60, 9)
	changed.HandleKey(key(tea.KeyUp))
	state("changed files: Up moves one row", changed, 60, 9)
	other := "ssh: connect to host build.example.com port 22: Connection timed out\nfatal: the checkout could not be reached"
	changed.SetGitStatus("session-1", client.DaemonResult[core.SessionGitStatus]{Err: &other})
	state("changed files: another failure from its start", changed, 60, 9)
	changed.SetGitStatus("session-1", client.DaemonOk(core.ParseGitStatus("/work", "## main\x00 M one.go\x00 M two.go\x00 M three.go\x00", "1\t0\tone.go\x002\t0\ttwo.go\x003\t0\tthree.go\x00")))
	state("changed files: the list keeps a row", changed, 60, 9)
	changed.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 4, Button: tea.MouseWheelDown})
	state("changed files: the wheel moves the list", changed, 60, 8)

	review := codeReviewSettings(t, "")
	reviewTestEditor(t, review).setSaveError(optionalText(failure))
	state("code review: the whole refusal", review, 100, 40)
	reviewTestEditor(t, review).setSaveError(optionalText(failure))
	state("code review: a refusal on a short terminal", review, 60, 9)
	review.HandleKey(key(tea.KeyPgDown))
	state("code review: Page Down", review, 60, 9)
	reviewTestEditor(t, review).form.Focus(ReviewSettingsFocusModel(1))
	state("code review: the focused reviewer comes into view", review, 60, 9)
	state("code review: what is wrong with each effort", codeReviewSettings(t, failure), 60, 30)

	confirm := func(confirmation Confirmation) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dialog := newConfirmDialog(confirmation)
		dashboard.mode = ModeConfirm{&dialog}
		return dashboard
	}
	upgrade := confirm(containerUpgradeConfirmation())
	state("confirmation: more text than fits", upgrade, 60, 15)
	for page := range 3 {
		upgrade.HandleKey(key(tea.KeyPgDown))
		state(fmt.Sprintf("confirmation: page %d", page+2), upgrade, 60, 15)
	}
	upgrade.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 5, Button: tea.MouseWheelUp})
	state("confirmation: the wheel", upgrade, 60, 15)
	upgrade = confirm(containerUpgradeConfirmation())
	state("confirmation: the buttons leave a row of text", upgrade, 60, 8)
	upgrade.HandleKey(key(tea.KeyRight))
	upgrade.HandleKey(key(tea.KeyRight))
	state("confirmation: the row of buttons follows the focus", upgrade, 60, 8)

	webListeners := func() *DashboardState {
		dashboard := failedWebDashboard()
		dashboard.ApplyWebListeners([]client.WebListenerProcess{
			{Pid: 41, Name: "nginx", Executable: "/usr/sbin/nginx", StopDisabledReason: optionalText("It belongs to another user.")},
			{Pid: 42, Name: "caddy", Executable: "/usr/bin/caddy"},
		}, nil)
		return dashboard
	}
	web := webListeners()
	state("web: more text than fits", web, 60, 12)
	for page := range 2 {
		web.HandleKey(key(tea.KeyPgDown))
		state(fmt.Sprintf("web: page %d", page+2), web, 60, 12)
	}
	state("web: the buttons leave a row of text", webListeners(), 60, 8)

	rename := dashboardWithSession(runningSession())
	rename.FocusSessions()
	rename.DispatchCommand(CommandIdRenameSession)
	state("rename: the field on a short terminal", rename, 60, 9)

	workspaces := func() (*DashboardState, uint64) {
		dashboard := dashboardWithSession(runningSession())
		generation := workspacesLoadGeneration(t, dashboard.BeginWorkspaceManager())
		alpha := workspacesEntry("alpha", "Alpha")
		alpha.Drafts = []WorkspaceDraftEntry{workspacesDraft()}
		dashboard.FinishWorkspaceManagement(generation, []WorkspaceManagementEntry{
			alpha, workspacesEntry("beta", "Beta"), workspacesEntry("gamma", "Gamma"),
		}, nil, false)
		return dashboard, generation
	}
	// fail opens a page of the manager and refuses the request it makes.
	fail := func(open ...WorkspaceControl) *DashboardState {
		dashboard, generation := workspaces()
		for _, control := range open {
			workspacesManagerOf(t, dashboard).form.Focus(control)
			dashboard.HandleKey(key(tea.KeyEnter))
			if control == WorkspaceControlNew {
				dashboard.HandlePaste("Delta")
			}
		}
		dashboard.FinishWorkspaceManagement(generation, nil, errors.New(failure), false)
		return dashboard
	}
	list, listGeneration := workspaces()
	state("workspaces: every button on a short terminal", list, 60, 12)
	list.BeginWorkspaceManager()
	listGeneration++
	list.FinishWorkspaceManagement(listGeneration, []WorkspaceManagementEntry{
		workspacesEntry("alpha", "Alpha"), workspacesEntry("beta", "Beta"), workspacesEntry("gamma", "Gamma"),
	}, nil, true)
	list.FinishWorkspaceManagement(listGeneration, nil, errors.New(failure), false)
	state("workspaces: a failure above the list", list, 60, 12)
	list.HandleKey(key(tea.KeyPgDown))
	state("workspaces: Page Down scrolls the failure", list, 60, 12)
	list.HandleKey(key(tea.KeyEnd))
	if selected := workspacesManagerOf(t, list).selected; selected != 2 {
		t.Fatalf("End selected workspace %d", selected)
	}
	state("workspaces: End moves the selection and leaves the failure", list, 60, 12)
	state("workspaces: the whole failure", list, 80, 24)
	create := fail(WorkspaceControlNew, WorkspaceControlCreate)
	state("workspaces: a failure on the New page", create, 60, 9)
	for range 6 {
		create.HandleKey(key(tea.KeyPgDown))
		drawn(create, 60, 9)
	}
	state("workspaces: the end of the failure on the New page", create, 60, 9)
	state("workspaces: a failure on the Rename page", fail(WorkspaceControlRename, WorkspaceControlSave), 60, 15)
	state("workspaces: a failure on the Drafts page", fail(WorkspaceControlDrafts, WorkspaceControlRecover), 80, 24)
	remove, _ := workspaces()
	workspacesManagerOf(t, remove).form.Focus(WorkspaceControlDelete)
	remove.HandleKey(key(tea.KeyEnter))
	state("workspaces: more to confirm than fits", remove, 60, 12)
	remove.HandleKey(key(tea.KeyEnd))
	state("workspaces: End shows what Delete discards", remove, 60, 12)
	state("workspaces: a refused delete", fail(WorkspaceControlDelete, WorkspaceControlConfirmClose), 60, 9)

	apiKey := dashboardAtManagedKeyPage(t)
	state("managed key: the field on a short terminal", apiKey, 60, 9)
	apiKey.HandleKey(key(tea.KeyEnter))
	state("managed key: a refusal", apiKey, 60, 9)
	apiKey.HandlePaste("sk-test")
	state("managed key: one row shows what is typed", apiKey, 60, 8)

	settings := setupAt(t, "bundles")
	state("settings: a page keeps a row under its header", settings, 60, 9)
	setupDialog(t, settings).form.Focus(SetupControlAdd)
	settings.HandleKey(key(tea.KeyEnter))
	state("settings: naming a new entry", settings, 60, 12)
	state("settings: the field without its prompt", settings, 60, 8)
	state("settings: no row for the field", settings, 60, 7)
	search := setupAt(t)
	search.HandleKey(key('/'))
	state("settings: search", search, 60, 10)
	state("settings: a result without the query", search, 60, 8)
	refused := setupAt(t, "bundles")
	refusal := strings.Repeat("The value cannot be saved because it names something that is gone. ", 3)
	setupDialog(t, refused).notice = &refusal
	state("settings: a setting, a notice and its indicator", refused, 60, 10)
	state("settings: a setting and a line of its notice", refused, 60, 9)
	state("settings: a setting without its notice", refused, 60, 8)
	managed := dashboardWithSession(stoppedSession())
	managed.beginSettingsSection("profiles", nil)
	setupClick(managed, "Set up managed")
	state("settings: one managed agent", managed, 60, 10)
	detected := setupAt(t)
	report := setupDialog(t, detected)
	report.detectionRejected = []wiretypes.RejectedRuntime{{Kind: "podman", Label: "Podman on nas", Detail: "Podman is not installed."}}
	report.report = &ReportState{}
	state("settings: detection results", detected, 60, 10)
	state("sessions: import scan failure", longErrorDialogs["sessions: import scan failure"](t, failure), 60, 12)
	state("sessions: import scan failure keeps its tabs", longErrorDialogs["sessions: import scan failure"](t, failure), 60, 15)
	state("sessions: the bands on a short terminal", openedSessions(t), 60, 16)
	state("sessions: the search and the list", openedSessions(t), 60, 13)
	unavailable := unavailableImport(t)
	state("sessions: two rows of buttons", unavailable, 60, 15)
	state("sessions: a row for the buttons that work", unavailable, 60, 14)

	core.AssertGolden(t, "testdata", "tui-dialog-long-text", strings.TrimRight(output.String(), "\n"))
}

// launchFailure is a new session whose launch stopped at failure.
func launchFailure(t *testing.T, failure string) *DashboardState {
	t.Helper()
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginNewWizard()
	newWizard(dashboard).step = WizardStepLaunching
	newWizard(dashboard).remotePreflightError = &failure
	return dashboard
}

func TestChangedFilesShowsTheCheckoutProblemInsteadOfBranchText(t *testing.T) {
	dashboard := changedFilesFailure(t, "")
	dashboard.SetGitStatus("session-1", client.DaemonOk(core.SessionGitStatus{Problem: core.GitStatusUnreadable, Branch: "other-language"}))
	lines := drawn(dashboard, 100, 30)
	if !anyLineContains(lines, "Git could not read this checkout.") || anyLineContains(lines, "other-language") {
		t.Fatalf("changed files: %q", lines)
	}
}

// changedFilesFailure has Changed files open on a checkout that failure kept
// from being read.
func changedFilesFailure(t *testing.T, failure string) *DashboardState {
	t.Helper()
	dashboard := dashboardWithSession(runningSession())
	dashboard.FocusSessions()
	dashboard.DispatchCommand(CommandIdChangedFiles)
	dashboard.SetGitStatus("session-1", client.DaemonResult[core.SessionGitStatus]{Err: &failure})
	return dashboard
}

// codeReviewSettings has two reviewers in Settings › Code Review. A failure is
// why no profile could report their efforts.
func codeReviewSettings(t *testing.T, failure string) *DashboardState {
	t.Helper()
	dashboard := reviewTestSetupDashboard(config())
	snapshot := reviewTestCatalog(dashboard.config.Get(), []string{"gpt-6-terra", "gpt-6-sol"})
	dashboard.SetProfileCapabilities(snapshot)
	reviewTestPressAutoconfigure(t, dashboard)
	if failure != "" {
		reviewTestEditEfforts(&snapshot, func(efforts map[string]core.CapabilityState[[]core.SessionConfigChoice]) {
			for model := range efforts {
				efforts[model] = core.CapabilityState[[]core.SessionConfigChoice]{Kind: core.CapabilityStateFailed, Error: failure}
			}
		})
		dashboard.SetProfileCapabilities(snapshot)
	}
	return dashboard
}

// longErrorDialogs opens each dialog that shows an error of any length.
var longErrorDialogs = map[string]func(t *testing.T, failure string) *DashboardState{
	"suspend: keep listing failure": func(t *testing.T, failure string) *DashboardState {
		d, request := suspendWithKeep(t)
		d.HandleKey(key(tea.KeyTab))
		d.ApplyKeepListing(request, wiretypes.SessionListing{}, errors.New(failure))
		return d
	},
	"sessions: import scan failure": func(t *testing.T, failure string) *DashboardState {
		dashboard := resumeNewDashboard(config(), resumeStateWith(nil))
		openResumeDialog(dashboard, 1, []ImportProfileOption{
			{ProfileID: "codex-1", HarnessKind: core.HarnessKindCodex, Scan: ImportScanFailed{Message: "line-00: denied"}},
			{ProfileID: "codex-2", HarnessKind: core.HarnessKindCodex, Scan: ImportScanFailed{Message: failure}},
		})
		resumeSwitchToImport(t, dashboard)
		return dashboard
	},
	"session launch": launchFailure,
	"changed files":  changedFilesFailure,
	"code review: refused save": func(t *testing.T, failure string) *DashboardState {
		dashboard := codeReviewSettings(t, "")
		reviewTestEditor(t, dashboard).setSaveError(&failure)
		return dashboard
	},
	"code review: note": func(t *testing.T, failure string) *DashboardState {
		dashboard := codeReviewSettings(t, "")
		reviewTestEditor(t, dashboard).effortNotice = &failure
		return dashboard
	},
	"code review: efforts": codeReviewSettings,
	"usage dashboard": func(t *testing.T, failure string) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dashboard.beginSessionUsageReport(nil)
		dashboard.ApplySessionUsageResult(dashboard.usageRequestGeneration, core.SessionUsageReport{}, errors.New(failure))
		return dashboard
	},
	"session wizard: profile list": func(t *testing.T, failure string) *DashboardState {
		dashboard := dashboardWithSession(stoppedSession())
		answerAvailability(dashboard, func(d *DashboardState) wiretypes.RuntimeAvailability {
			answer := availabilityAnswer(d, nil, nil)
			id, _ := d.nthOfferedProfile(0)
			answer.Profiles[id] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: failure}
			return answer
		})
		dashboard.beginNewWizard()
		newWizard(dashboard).step = WizardStepProfile
		return dashboard
	},
	"session wizard: project list": wizardFailure(WizardStepBundle, func(wizard *NewWizard, failure *string) {
		wizard.bundleRemovalOutcome = failure
	}),
	"session wizard: target list": wizardFailure(WizardStepTarget, func(wizard *NewWizard, failure *string) {
		wizard.sizingError = failure
	}),
	"session wizard: project directory": wizardFailure(WizardStepProjectDirectory, func(wizard *NewWizard, failure *string) {
		wizard.projectDirectoryError = failure
	}),
	"session wizard: attached directory": wizardFailure(WizardStepMounts, func(wizard *NewWizard, failure *string) {
		wizard.mounts.error = failure
	}),
	"session wizard: review": wizardFailure(WizardStepReview, func(wizard *NewWizard, failure *string) {
		wizard.remotePreflightError = failure
	}),
	"session wizard: choose a project": func(t *testing.T, failure string) *DashboardState {
		dashboard := dashboardWithSession(stoppedSession())
		dashboard.beginNewWizard()
		newWizard(dashboard).openProjects(dashboard)
		newWizard(dashboard).projectPicker.creationError = &failure
		return dashboard
	},
}

func wizardFailure(step WizardStep, fail func(wizard *NewWizard, failure *string)) func(*testing.T, string) *DashboardState {
	return func(t *testing.T, failure string) *DashboardState {
		dashboard := dashboardWithSession(stoppedSession())
		dashboard.beginNewWizard()
		newWizard(dashboard).step = step
		fail(newWizard(dashboard), &failure)
		return dashboard
	}
}

// longErrorShortTerminals is the shortest terminal each dialog is checked on,
// where it is not 60x12.
var longErrorShortTerminals = map[string][2]int{
	"session wizard: profile list":       {60, 9},
	"session wizard: project list":       {60, 9},
	"session wizard: target list":        {60, 9},
	"session wizard: project directory":  {60, 9},
	"session wizard: attached directory": {60, 9},
	"session wizard: review":             {60, 9},
	"session wizard: choose a project":   {60, 9},
	"usage dashboard":                    {60, 12},
}

// #2634: these dialogs cut off a long error, with no way to scroll to the rest.
func TestEveryLineOfALongErrorCanBeRead(t *testing.T) {
	lines := make([]string, 31)
	for index := range lines {
		lines[index] = fmt.Sprintf("line-%02d", index+1)
	}
	for name, open := range longErrorDialogs {
		short, ok := longErrorShortTerminals[name]
		if !ok {
			short = [2]int{60, 12}
		}
		for text, failure := range map[string]string{
			"lines":    strings.Join(lines, "\n"),
			"sentence": strings.Join(lines, " is one part of a long reason, "),
		} {
			for _, size := range [][2]int{{100, 40}, short} {
				wheel := func(button tea.MouseButton) func(*DashboardState) {
					return func(d *DashboardState) {
						over := slices.IndexFunc(drawn(d, size[0], size[1]), func(row string) bool { return strings.Contains(row, "line-") })
						if over < 0 {
							over = size[1] / 2
						}
						d.HandleMouse(tea.MouseWheelMsg{X: size[0] / 2, Y: over, Button: button})
					}
				}
				page := func(code rune) func(*DashboardState) {
					return func(d *DashboardState) { d.HandleKey(key(code)) }
				}
				for input, ways := range map[string][]func(*DashboardState){
					"the page keys": {page(tea.KeyPgDown), page(tea.KeyPgUp)},
					"the wheel":     {wheel(tea.MouseWheelDown), wheel(tea.MouseWheelUp)},
				} {
					dashboard := open(t, failure)
					unread := slices.Clone(lines)
					for _, move := range ways {
						for previous := ""; ; {
							screen := strings.Join(drawn(dashboard, size[0], size[1]), "\n")
							unread = slices.DeleteFunc(unread, func(line string) bool { return strings.Contains(screen, line) })
							if screen == previous {
								break
							}
							previous = screen
							move(dashboard)
						}
					}
					if len(unread) > 0 {
						t.Errorf("%s at %dx%d: %v of the %s cannot be reached with %s", name, size[0], size[1], unread, text, input)
					}
				}
			}
		}
	}
}

// #2634: the error went away with the first key, so scrolling to its end
// removed it.
func TestARefusedReviewSaveStaysUntilSomethingIsChosen(t *testing.T) {
	dashboard := codeReviewSettings(t, "")
	editor := reviewTestEditor(t, dashboard)
	editor.setSaveError(optionalText("the configuration is refused"))
	drawn(dashboard, 100, 30)
	for _, event := range []tea.KeyPressMsg{key(tea.KeyPgDown), key(tea.KeyTab), key(tea.KeyDown)} {
		dashboard.HandleKey(event)
		drawn(dashboard, 100, 30)
	}
	dashboard.HandleMouse(tea.MouseMotionMsg{X: 20, Y: 10})
	if editor.saveError == nil {
		t.Fatal("moving about removed the refusal")
	}
	editor.form.Focus(ReviewSettingsFocusRemove(1))
	dashboard.HandleKey(key(tea.KeyEnter))
	if editor = reviewTestEditor(t, dashboard); editor.saveError != nil || len(editor.review.Reviewers) != 1 {
		t.Fatalf("the refusal outlived the reviewer it was about: %v with %d reviewers", editor.saveError, len(editor.review.Reviewers))
	}
}

// The buttons stay on their row, and act, while the error over them scrolls.
func TestButtonsWorkUnderAnErrorThatScrolls(t *testing.T) {
	failure := "the first line" + strings.Repeat("\nanother line", 30)
	for _, size := range [][2]int{{60, 12}, {60, 8}} {
		scrolled := func(dashboard *DashboardState) []string {
			drawn(dashboard, size[0], size[1])
			dashboard.HandleKey(key(tea.KeyPgDown))
			return drawn(dashboard, size[0], size[1])
		}
		changed := changedFilesFailure(t, failure)
		if action := clickDialogLabel(changed, scrolled(changed), "Refresh (r)"); !reflect.DeepEqual(action, DashboardActionProbeGitStatus{SessionID: "session-1"}) {
			t.Errorf("%v: Refresh: %#v", size, action)
		}
		if clickDialogLabel(changed, scrolled(changed), "Close"); !isDashboardMode(changed) {
			t.Errorf("%v: Close left %T", size, changed.mode)
		}
		launching := launchFailure(t, failure)
		lines := scrolled(launching)
		if focused, _ := newWizard(launching).form.Focused(); focused != WizardControlSubmit {
			t.Errorf("%v: %v has the focus, want Retry", size, focused)
		}
		clickDialogLabel(launching, lines, "Retry")
		if newWizard(launching).remotePreflightError != nil {
			t.Errorf("%v: Retry kept the failure", size)
		}
		newWizard(launching).remotePreflightError = &failure
		if screen := strings.Join(drawn(launching, size[0], size[1]), "\n"); !strings.Contains(screen, "the first line") {
			t.Errorf("%v: the answer to the retry does not start at its first line:\n%s", size, screen)
		}
		if launching.HandleKey(key(tea.KeyEscape)); !isDashboardMode(launching) {
			t.Errorf("%v: Escape left %T", size, launching.mode)
		}
		review := codeReviewSettings(t, "")
		reviewTestEditor(t, review).setSaveError(&failure)
		clickDialogLabel(review, scrolled(review), "Back")
		if setupDialog(t, review).reviewEditor != nil {
			t.Errorf("%v: Back left the editor open", size)
		}
	}
}

// The help under a picker is about the selected row, so another row shows its
// own help from the start, however it was selected.
func TestAnotherPickerRowShowsItsHelpFromTheStart(t *testing.T) {
	for _, input := range []string{"arrow", "click"} {
		dashboard := dashboardWithSession(stoppedSession())
		configuration := dashboard.config.Mut()
		bundle := configuration.Bundles["hel"]
		bundle.Repositories = slices.Repeat(bundle.Repositories, 25)
		configuration.Bundles["hel"] = bundle
		configuration.Bundles["hel-b"] = bundle
		dashboard.beginNewWizard()
		newWizard(dashboard).step = WizardStepBundle
		drawn(dashboard, 60, 24)
		dashboard.HandleKey(key(tea.KeyPgDown))
		lines := drawn(dashboard, 60, 24)
		if strings.Contains(strings.Join(lines, "\n"), "25 repositories") {
			t.Fatal("Page Down did not scroll the help")
		}
		if input == "arrow" {
			dashboard.HandleKey(key(tea.KeyDown))
		} else {
			// The list has one row here, so the wheel brings the other to it.
			row := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "+24 more") })
			dashboard.HandleMouse(tea.MouseWheelMsg{X: 12, Y: row, Button: tea.MouseWheelDown})
			drawn(dashboard, 60, 24)
			dashboard.HandleMouse(tea.MouseClickMsg{X: 12, Y: row, Button: tea.MouseLeft})
			dashboard.HandleMouse(tea.MouseReleaseMsg{X: 12, Y: row, Button: tea.MouseLeft})
		}
		if screen := strings.Join(drawn(dashboard, 60, 24), "\n"); !strings.Contains(screen, "hel-b · 25 repositories") {
			t.Errorf("%s: the help does not start at its first line:\n%s", input, screen)
		}
	}
}

// dashboardAtManagedKeyPage has Settings open on the page that asks for the
// key of an agent that signs in with one.
func dashboardAtManagedKeyPage(t *testing.T) *DashboardState {
	t.Helper()
	t.Setenv("DEEPSEEK_API_KEY", "")
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginSettingsSection("profiles", nil)
	setupClick(dashboard, "Set up managed")
	for range slices.Index(managedSetupHarnesses[:], core.HarnessKindDsh) {
		dashboard.HandleKey(key(tea.KeyDown))
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if setupDialog(t, dashboard).managedKey == nil {
		t.Fatal("the key page is not open")
	}
	return dashboard
}

// #2575: the page took typed and pasted text on a terminal with no row for it.
func TestTheManagedKeyPageIgnoresInputTheTerminalCannotShow(t *testing.T) {
	dashboard := dashboardAtManagedKeyPage(t)
	dashboard.HandleKey(key('a'))
	want := func(when, value string) {
		t.Helper()
		if got := setupDialog(t, dashboard).managedKey; got == nil || got.input.Value() != value {
			t.Fatalf("%s: %#v, want the key %q", when, got, value)
		}
	}
	want("before the first frame", "a")
	// No row for the body, no room inside the border, and no dialog at all.
	for _, size := range [][2]int{{60, 7}, {60, 6}, {50, 12}} {
		drawn(dashboard, size[0], size[1])
		dashboard.HandleKey(key('b'))
		dashboard.HandlePaste("b")
		dashboard.HandleKey(key(tea.KeyBackspace))
		if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
			t.Fatalf("Enter at %dx%d: %#v", size[0], size[1], action)
		}
		want(fmt.Sprintf("at %dx%d", size[0], size[1]), "a")
	}
	drawn(dashboard, 60, 8)
	dashboard.HandlePaste("c")
	want("with room for the field", "ac")
	if screen := strings.Join(drawn(dashboard, 100, 30), "\n"); strings.Contains(screen, " ac ") || !strings.Contains(screen, "••") {
		t.Fatalf("the key is not masked:\n%s", screen)
	}
	drawn(dashboard, 60, 7)
	dashboard.HandleKey(key(tea.KeyEscape))
	if dialog := setupDialog(t, dashboard); dialog.managedKey != nil || dialog.managedSetup == nil {
		t.Fatal("Escape did not return to the chooser")
	}
}

func containerUpgradeConfirmation() ConfirmationRestartContainer {
	target := "sha256:2222"
	return ConfirmationRestartContainer{SessionID: "session-1", Preview: core.ContainerUpgradePreview{
		SessionID: "session-1", CurrentImage: "localhost/agent:1", CurrentImageID: "sha256:1111",
		TargetImage: "localhost/agent:2", TargetImageID: &target, Available: true,
	}}
}

// Hard-won: #2565: a dialog with no room for a row of its body changed fields
// and lists that it did not show.
func TestDialogsIgnoreInputForAControlTheTerminalCannotShow(t *testing.T) {
	dashboard := dashboardWithContainerSession()
	openLoadedContainerEditor(dashboard)
	editor := func() *ContainerEditor { return containerEditor(t, dashboard) }
	want := func(when, source string, mounts int) {
		t.Helper()
		if got := editor(); got.source.Value() != source || len(got.mounts) != mounts {
			t.Fatalf("%s: source %q with %d mounts, want %q with %d", when, got.source.Value(), len(got.mounts), source, mounts)
		}
	}
	editor().form.Focus(ContainerEditFocusSource)
	dashboard.HandleKey(key('a'))
	want("before the first frame", "a", 1)
	// No row for the body, no room inside the border, and no dialog at all.
	for _, size := range [][2]int{{60, 8}, {60, 6}, {50, 12}} {
		editor().form.Focus(ContainerEditFocusSource)
		drawn(dashboard, size[0], size[1])
		dashboard.HandleKey(key('b'))
		dashboard.HandlePaste("b")
		dashboard.HandleKey(key(tea.KeyEnter))
		editor().form.Focus(ContainerEditFocusMounts)
		drawn(dashboard, size[0], size[1])
		dashboard.HandleKey(key('d'))
		want(fmt.Sprintf("at %dx%d", size[0], size[1]), "a", 1)
	}
	editor().form.Focus(ContainerEditFocusSource)
	drawn(dashboard, 60, 12)
	dashboard.HandleKey(key('c'))
	want("with room for the field", "ac", 1)
	drawn(dashboard, 60, 8)
	dashboard.simpleMode, dashboard.keybinds = true, core.SimpleKeybinds()
	keybindsRequireRoute(t, dashboard.RouteBoundKey(dialogsControlKey('q')), KeyRouteCommand{ID: CommandIdQuitDetach})
	if !dashboard.CommandAllowedNow(CommandIdQuitDetach) {
		t.Fatal("Ctrl-Q does not detach")
	}
	dashboard.HandleKey(dialogsControlKey('c'))
	if !editor().form.ConfirmationOpen() {
		t.Fatal("Ctrl-C did not ask about the changes")
	}
	drawn(dashboard, 60, 8)
	dashboard.HandleKey(key(tea.KeyEscape))
	if editor().form.ConfirmationOpen() {
		t.Fatal("Escape did not return to the editor")
	}
	drawn(dashboard, 60, 8)
	dashboard.HandleKey(key(tea.KeyTab))
	if editor().form.IsFocused(ContainerEditFocusSource) {
		t.Fatal("Tab did not leave the field")
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	if !editor().form.ConfirmationOpen() {
		t.Fatal("Escape did not ask about the changes")
	}
	drawn(dashboard, 60, 8)
	dashboard.HandleKey(key(tea.KeyRight))
	dashboard.HandleKey(key(tea.KeyEnter))
	if !isDashboardMode(dashboard) {
		t.Fatalf("the prompt over the dialog did not take its keys: %T", dashboard.mode)
	}
}

// Hard-won: #2565: text pasted while the identity was being saved landed in
// the field once the save had failed.
func TestClipboardTextAskedForWhileADialogIsBusyIsDropped(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.RequireGitIdentityCheck()
	dashboard.DispatchCommand(CommandIdNewSessionWizard)
	name := "Ada Lovelace"
	dashboard.ApplyGitIdentityCheck(client.GitIdentity{Name: &name}, nil)
	dashboard.HandleKey(key('a'))
	dashboard.HandleKey(key(tea.KeyEnter))
	paste := func() DashboardPasteTarget {
		dashboard.HandleKey(dialogsControlKey('v'))
		return dashboard.PasteTarget()
	}
	busy := paste()
	dashboard.ApplyGitIdentitySave(client.GitIdentity{}, errors.New("disk is full"))
	if dashboard.ApplyClipboardText(&busy, "late") {
		t.Error("the text asked for during the save was applied")
	}
	ready := paste()
	if !dashboard.ApplyClipboardText(&ready, "da@example.com") {
		t.Error("the text asked for after the save was dropped")
	}
	if email := dashboard.mode.(ModeGitIdentity).email.Value(); email != "ada@example.com" {
		t.Errorf("email %q", email)
	}
}

func TestHomeReturnsAConfirmationToItsFirstRow(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dialog := newConfirmDialog(ConfirmationLaunchFailed{Error: strings.Repeat("a line of the failure\n", 60)})
	dashboard.mode = ModeConfirm{&dialog}
	top := drawn(dashboard, 80, 24)
	// Several bodies down, so scrolling up by one body would not be enough.
	for range 8 {
		dashboard.HandleKey(key(tea.KeyPgDown))
		drawn(dashboard, 80, 24)
	}
	if reflect.DeepEqual(drawn(dashboard, 80, 24), top) {
		t.Fatal("Page Down did not scroll the failure")
	}
	dashboard.HandleKey(key(tea.KeyHome))
	if got := drawn(dashboard, 80, 24); !reflect.DeepEqual(got, top) {
		t.Errorf("Home did not return to the first row:\n%s", strings.Join(got, "\n"))
	}
}

func TestPageKeysMoveTheFocusedKeepListBesideTextThatScrolls(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.FocusSessions()
	id := suspendPreflightRequest(t, dashboard.DispatchCommand(CommandIdSuspendSession), "session-1")
	var dirs []core.KeepDir
	for index := range 40 {
		name := fmt.Sprintf("dir-%d", index)
		dirs = append(dirs, core.KeepDir{SessionID: name, Title: name, Path: "/keep/" + name})
	}
	dashboard.ApplySuspendPreflight(id, core.SuspendPreflight{SessionID: "session-1", KeepDirs: dirs})
	screen := strings.Join(drawn(dashboard, 60, 24), "\n")
	browser := func() *keepBrowser {
		return dashboard.mode.(ModeConfirm).confirmation.(ConfirmationSuspendSession).keep
	}
	if browser().hidden || !strings.Contains(screen, "PgUp/PgDn scroll") {
		t.Fatalf("the list is not beside text that scrolls:\n%s", screen)
	}
	text := func() string {
		before, _, _ := strings.Cut(strings.Join(drawn(dashboard, 60, 24), "\n"), "Suspend deletes")
		return before
	}
	dashboard.HandleKey(key(tea.KeyTab))
	top := text()
	dashboard.HandleKey(key(tea.KeyPgDown))
	if browser().current().selected == 0 || text() != top {
		t.Fatalf("Page Down on the list selected row %d and drew:\n%s", browser().current().selected, text())
	}
	dashboard.HandleKey(key(tea.KeyPgUp))
	if selected := browser().current().selected; selected != 0 {
		t.Fatalf("Page Up on the list selected row %d", selected)
	}
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key(tea.KeyPgDown))
	if browser().current().selected != 0 || text() == top {
		t.Fatalf("Page Down on a button did not scroll the text:\n%s", text())
	}
}

// Hard-won: #2565: four confirmations ran the lines of an error together, as
// in "access deniedfatal: could not fetch".
func TestConfirmationsKeepTheLinesOfAnError(t *testing.T) {
	failure := "access denied\nfatal: could not fetch"
	for _, confirmation := range []Confirmation{
		ConfirmationConfigurationRepair{SessionID: "session-1", Error: failure},
		ConfirmationSuspendInterrupt{SessionID: "session-1", Error: failure},
		ConfirmationCloseFailed{SessionID: "session-1", Error: failure},
		ConfirmationRecoverFailed{SessionID: "session-1", Error: &failure},
	} {
		dashboard := dashboardWithSession(runningSession())
		dialog := newConfirmDialog(confirmation)
		dashboard.mode = ModeConfirm{&dialog}
		terminal := newDialogsTerminal(100, 40)
		terminal.draw(dashboard)
		lines := bufferLines(terminal.buffer)
		first, second := point(lines, "access denied"), point(lines, "fatal: could not fetch")
		if second.Y != first.Y+1 {
			t.Errorf("%T: the lines of the error are in rows %d and %d", confirmation, first.Y, second.Y)
		}
		if _, plain := confirmation.(ConfirmationConfigurationRepair); plain {
			continue
		}
		for _, at := range []uv.Position{first, second} {
			if got, want := chat.CellStyle(terminal.buffer.CellAt(at.X, at.Y)).Fg, chat.ThemePalette().Warning; got != want {
				t.Errorf("%T: row %d is drawn in %v, want %v", confirmation, at.Y, got, want)
			}
		}
	}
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
	importing.ShowImportProgress("Chosen session")
	importing.ShowImportBundleConfirmation([]string{"/work/dirty"}, []string{"/work/omitted"}, []string{"/work/scratch"},
		[]string{"/work/left-out — the import uses /work/dirty"}, core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, "/work/repo")
	for _, path := range []string{"/work/dirty", "/work/omitted", "/work/scratch", "/work/left-out"} {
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
	targets.ApplyTargetTest(targets.targetTestRun, nil, errors.New(failure))
	shows(targets, failure, palette.Warning)
	targets.HandleKey(key(tea.KeyEnter))
	targets.ApplyTargetTest(targets.targetTestRun, []string{"linger\x1b[31m disabled", "memory limit ignored"}, nil)
	shows(targets, "podman: ready", palette.Warning)
	shows(targets, "linger disabled", palette.Warning)
	shows(targets, "memory limit ignored", palette.Warning)

	container := dashboardWithContainerSession()
	openLoadedContainerEditor(container)
	editor := containerEditor(t, container)
	editor.source.SetValue("~/cache")
	editor.form.Focus(ContainerEditFocusSource)
	container.HandleKey(key(tea.KeyEnter))
	container.ContainerPathResolved(container.PathInputContext(), "", errors.New(failure))
	shows(container, failure, palette.Warning)

	origin := dashboardWithSession(stoppedSession())
	origin.ShowRepositoryOriginDialog("session-1", "repo", "b41dc78", "/work/archived", "/work/configured", DashboardActionNone{})
	shows(origin, "Type or paste into Source", palette.Muted)

	upgrade := dashboardWithSession(runningSession())
	dialog := newConfirmDialog(containerUpgradeConfirmation())
	upgrade.mode = ModeConfirm{&dialog}
	shows(upgrade, "Writable-layer state", palette.Warning)
	shows(upgrade, "╭ × ", palette.Error)
	keep, _ := suspendWithKeep(t)
	shows(keep, "Suspend deletes the keep directory", palette.Warning)

	web := failedWebDashboard()
	shows(web, "Port 37650 is already in use.", palette.Warning)

	manager := workspaceManagerLoading(1, nil)
	manager.busy, manager.loading = nil, false
	workspaces := dashboardWithSession(runningSession())
	workspaces.mode = ModeWorkspaceManager{&manager}
	shows(workspaces, "Enter opens the selected workspace", palette.Muted)
	manager.setError("access denied\n" + failure)
	shows(workspaces, "access denied", palette.Error)
	shows(workspaces, failure, palette.Error)

	menu := dashboardWithSession(runningSession())
	menu.FocusSessions()
	menu.DispatchCommand(CommandIdSessionActions)
	shows(menu, "Sub-agents", palette.Muted)
}

// #2633: these dialogs took text on a terminal with no row for the field.
func TestDialogsTakeTextOnlyWhileTheirFieldIsOnScreen(t *testing.T) {
	const text = "qzj"
	cases := map[string]struct {
		open  func() *DashboardState
		value func(*DashboardState) string
		// rows is the shortest terminal that shows the field.
		rows int
	}{
		"settings: new entry": {func() *DashboardState {
			dashboard := setupAt(t, "bundles")
			setupDialog(t, dashboard).form.Focus(SetupControlAdd)
			dashboard.HandleKey(key(tea.KeyEnter))
			return dashboard
		}, func(d *DashboardState) string { return setupDialog(t, d).editor.input.String() }, 8},
		"settings: search": {func() *DashboardState {
			dashboard := setupAt(t)
			dashboard.HandleKey(key('/'))
			return dashboard
		}, func(d *DashboardState) string { return setupDialog(t, d).search.input.Value() }, 9},
		"sessions": {func() *DashboardState {
			dashboard := openedSessions(t)
			dashboard.mode.(ModeResumeDialog).form.Focus(ResumeFocusSearch)
			return dashboard
		}, func(d *DashboardState) string { return d.mode.(ModeResumeDialog).search.Value() }, 13},
		"palette": {func() *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.beginPalette()
			return dashboard
		}, func(d *DashboardState) string { return d.mode.(ModePalette).query.Value() }, 8},
		"repository history": {func() *DashboardState {
			dashboard := dashboardWithSession(stoppedSession())
			dashboard.ShowRepositoryOriginDialog("session-1", "repo", "b41dc78", "/work/archived", "/work/configured", DashboardActionNone{})
			return dashboard
		}, func(d *DashboardState) string { return d.mode.(ModeRepositoryOrigin).replacement.Value() }, 8},
		"new session: container size": {func() *DashboardState {
			configuration := config()
			configuration.Targets = map[string]core.TargetTemplate{"podman": containerTarget("", "image"), "spare": containerTarget("", "image")}
			dashboard := wzNewDashboard(configuration, core.NewStateState())
			readyOpenNewWizard(dashboard)
			readyKey(dashboard, key(tea.KeyEnter))
			wizard := newWizard(dashboard)
			wizard.form.Focus(WizardControlResourceCpu)
			return dashboard
		}, func(d *DashboardState) string { return newWizard(d).resourceEditor.cpu.Value() }, 9},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			dashboard := test.open()
			dashboard.HandlePaste(text)
			before, typed := strings.CutSuffix(test.value(dashboard), text)
			if !typed {
				t.Fatalf("before the first frame: %q does not end in %q", before, text)
			}
			for range text {
				dashboard.HandleKey(key(tea.KeyBackspace))
			}
			for rows := 24; rows >= 5; rows-- {
				drawn(dashboard, 60, rows)
				dashboard.HandlePaste(text)
				taken := test.value(dashboard) == before+text
				shown := strings.Contains(strings.Join(drawn(dashboard, 60, rows), "\n"), text)
				if want := rows >= test.rows; taken != want || shown != want {
					t.Fatalf("at 60x%d: taken %t, shown %t, want %t", rows, taken, shown, want)
				}
				if taken {
					for range text {
						dashboard.HandleKey(key(tea.KeyBackspace))
					}
				}
				if got := test.value(dashboard); got != before {
					t.Fatalf("at 60x%d: %q, want %q", rows, got, before)
				}
			}
		})
	}
}

// unavailableImport has the Sessions dialog open on a session that cannot be
// imported, which gives a narrow footer two rows of buttons.
func unavailableImport(t *testing.T) *DashboardState {
	t.Helper()
	dashboard := resumeNewDashboard(config(), resumeStateWith(nil))
	session := resumeNative("native-unavailable", "Unavailable", resumeNewerThanTheCheckpoint)
	reason := "missing Git repo"
	session.UnavailableReason, session.MissingGitRepo = &reason, true
	openResumeDialog(dashboard, 1, []ImportProfileOption{resumeCodexProfile([]ImportSessionOption{session})})
	resumeSwitchToImport(t, dashboard)
	return dashboard
}

func TestAShortSessionsDialogKeepsItsButtonsInTheFooter(t *testing.T) {
	dashboard := unavailableImport(t)
	for rows := 24; rows >= 14; rows-- {
		lines := drawn(dashboard, 60, rows)
		footer := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "│   Cancel     Copy session ID   ") })
		if footer < 1 || !slices.ContainsFunc(lines[:footer], func(line string) bool {
			return strings.Contains(line, "│ ╰─") && strings.Contains(line, "─╯ │")
		}) {
			t.Fatalf("at 60x%d:\n%s", rows, strings.Join(lines, "\n"))
		}
	}
}

// The arrows switch tabs from every control but the search text, so they must
// not stop because the focused one has no row.
func TestAShortSessionsDialogSwitchesTabsFromAHiddenControl(t *testing.T) {
	for rows := 12; rows <= 15; rows++ {
		for _, focus := range []ResumeFocus{ResumeFocusTabs, ResumeFocusSessions, ResumeFocusSort, ResumeFocusCancel} {
			for _, arrow := range []rune{tea.KeyLeft, tea.KeyRight} {
				dashboard := openedSessions(t)
				dialog := resumeOpenDialog(t, dashboard)
				dialog.form.Focus(focus)
				drawn(dashboard, 60, rows)
				before := dialog.tab
				dashboard.HandleKey(key(arrow))
				if resumeOpenDialog(t, dashboard).tab == before {
					t.Fatalf("at 60x%d: focus %v keeps %v from switching tabs", rows, focus, arrow)
				}
			}
		}
	}
}

// Enter and Space change the search only while the focused control is on
// screen. The arrows are the dialog's own and switch tabs either way.
func TestAShortSessionsDialogChangesTheSearchOnlyFromAControlItShows(t *testing.T) {
	for focus, label := range map[ResumeFocus]string{ResumeFocusSort: "Sort: Best match", ResumeFocusUserOnly: "User messages only"} {
		seen := map[bool]bool{}
		for rows := 10; rows <= 20; rows++ {
			for _, press := range []rune{tea.KeyEnter, ' ', tea.KeyLeft, tea.KeyRight} {
				dashboard := openedSessions(t)
				dialog := resumeOpenDialog(t, dashboard)
				dialog.form.Focus(ResumeFocusSearch)
				dashboard.HandleKey(key('x'))
				drawn(dashboard, 100, 40)
				dialog = resumeOpenDialog(t, dashboard)
				dialog.form.Focus(focus)
				shown := strings.Contains(strings.Join(drawn(dashboard, 100, rows), "\n"), label)
				if dialog.focused() != focus {
					t.Fatalf("at 100x%d: focus moved from %q to %v", rows, label, dialog.focused())
				}
				seen[shown] = true
				tab, recent, userOnly := dialog.tab, dialog.mostRecent, dialog.userOnly
				dashboard.HandleKey(key(press))
				dialog = resumeOpenDialog(t, dashboard)
				arrow := press == tea.KeyLeft || press == tea.KeyRight
				if switched := dialog.tab != tab; switched != arrow {
					t.Fatalf("at 100x%d: %v on %q switched tabs %t, want %t", rows, press, label, switched, arrow)
				}
				if changed := dialog.mostRecent != recent || dialog.userOnly != userOnly; changed != (shown && !arrow) {
					t.Fatalf("at 100x%d: %v on %q changed the search %t, the control was shown %t", rows, press, label, changed, shown)
				}
			}
		}
		if len(seen) != 2 {
			t.Fatalf("%q was expected on screen at some heights and not at others: %v", label, seen)
		}
	}
}

// At 60x7 the palette shows its list but not its query. The arrows browse the
// list and Enter runs the selected command, from the query or from Run, while
// text for the query is dropped.
func TestAShortPaletteBrowsesTheCommandsItShows(t *testing.T) {
	for _, focus := range []PaletteControl{PaletteControlQuery, PaletteControlRun} {
		dashboard := dashboardWithSession(runningSession())
		dashboard.beginPalette()
		palette := func() ModePalette { return dashboard.mode.(ModePalette) }
		before := strings.Join(drawn(dashboard, 60, 7), "\n")
		palette().form.Focus(focus)
		selected := palette().selected
		dashboard.HandleKey(key(tea.KeyDown))
		after := strings.Join(drawn(dashboard, 60, 7), "\n")
		if focus == PaletteControlQuery && (palette().selected == selected || after == before) {
			t.Fatalf("Down did not move the selection from %d:\n%s", selected, after)
		}
		if focus == PaletteControlQuery {
			dashboard.HandleKey(key('x'))
			dashboard.HandlePaste("y")
			if query := palette().query.Value(); query != "" {
				t.Fatalf("the hidden query took %q", query)
			}
		}
		palette().form.Focus(focus)
		dashboard.HandleKey(key(tea.KeyEnter))
		if _, open := dashboard.mode.(ModePalette); open {
			t.Fatalf("Enter on %v did not run the command on screen", focus)
		}
	}
}

// A row of buttons scrolls to the focused one, so Enter right after Shift-Tab
// presses a button that the last frame cut off.
func TestEnterPressesAButtonTheRowScrollsTo(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dialog := newConfirmDialog(ConfirmationCloseFailed{SessionID: "session-1", Error: "x"})
	dashboard.mode = ModeConfirm{&dialog}
	drawn(dashboard, 60, 8)
	dashboard.HandleKey(key(tea.KeyTab))
	drawn(dashboard, 60, 8)
	dashboard.HandleKey(key(tea.KeyTab))
	if screen := strings.Join(drawn(dashboard, 60, 8), "\n"); strings.Contains(screen, "Cancel") {
		t.Fatalf("Cancel was expected out of view:\n%s", screen)
	}
	dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	dashboard.HandleKey(key(tea.KeyEnter))
	if !isDashboardMode(dashboard) {
		t.Fatalf("Enter did not press Cancel: %T", dashboard.mode)
	}
}

// Shortcuts that a dialog handles itself, rather than its form, act only while
// the last frame showed what they act on: `q` on the Move review toggles the
// queue checkbox with Move focused, and a digit picks the pane menu entry on
// that row, which a short menu may have scrolled out of view.
func TestDialogShortcutsActOnlyOnWhatTheFrameShows(t *testing.T) {
	type shortcut struct {
		dashboard *DashboardState
		press     rune
		shown     func(screen string) bool
		acted     func() bool
	}
	menu := func(dashboard *DashboardState, press rune, label string) shortcut {
		return shortcut{dashboard, press,
			func(screen string) bool { return strings.Contains(screen, label) },
			func() bool { return dashboard.paneMenu == nil }}
	}
	cases := map[string]func() shortcut{
		"queue": func() shortcut {
			session := runningSession()
			session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
			dashboard := dashboardWithSession(session)
			request := openMoveReview(t, dashboard)
			preparation := movePreparation()
			preparation.QueuedCommands = []core.MaterializedQueuedPrompt{{CommandID: "queued-1", Kind: core.QueuedCommandKindPrompt{}}}
			dashboard.ApplyMovePreparation(request, preparation)
			wizard := resumeWizard(dashboard)
			// With Submit focused, nothing scrolls the body to the checkbox
			// below it.
			wizard.form.Focus(WizardControlSubmit)
			before := wizard.discardQueue
			return shortcut{dashboard, 'q', func(screen string) bool { return strings.Contains(screen, "1 queued command after move") },
				func() bool { return resumeWizard(dashboard).discardQueue != before }}
		},
		"pane menu": func() shortcut {
			dashboard := dashboardWithSession(runningSession())
			dashboard.beginSupportPaneMenu(SupportPaneQuota)
			return menu(dashboard, '3', dashboard.paneMenu.entries[2].label)
		},
		"scrolled pane menu": func() shortcut {
			dashboard := dashboardWithSession(runningSession())
			entries := make([]paneMenuEntry, 30)
			for index := range entries {
				entries[index] = paneMenuEntry{label: fmt.Sprintf("Entry %d.", index+1), operation: PaneOperationInformation{}}
			}
			dashboard.showPaneMenu("Entries", entries)
			// The list scrolls to its last entry, past the first ones.
			dashboard.paneMenu.form.SetSelected(0, len(entries)-1)
			return menu(dashboard, '1', "Entry 1.")
		},
	}
	for name, open := range cases {
		seen := map[bool]bool{}
		for rows := 5; rows <= 40; rows++ {
			test := open()
			visible := test.shown(strings.Join(drawn(test.dashboard, 60, rows), "\n"))
			seen[visible] = true
			test.dashboard.HandleKey(key(test.press))
			if got := test.acted(); got != visible {
				t.Fatalf("%s at 60x%d: %q acted %t, its target was shown %t", name, rows, test.press, got, visible)
			}
		}
		if len(seen) != 2 {
			t.Fatalf("%s: the target was expected on screen at some heights and not at others: %v", name, seen)
		}
	}
}

// Tab leaves an open combo box with the highlighted choice, unless the last
// frame had no room for the box: then it closes the list without the choice.
func TestTabTakesTheChoiceOfAnOpenComboBoxOnlyWhileItIsShown(t *testing.T) {
	seen := map[bool]bool{}
	for rows := 5; rows <= 30; rows++ {
		dashboard := dashboardWithContainerSession()
		openContainerEditor(t, dashboard)
		drawn(dashboard, 60, 30)
		for containerEditor(t, dashboard).focused() != ContainerEditFocusAccess {
			dashboard.HandleKey(key(tea.KeyTab))
		}
		dashboard.HandleKey(key(tea.KeyEnter))
		dashboard.HandleKey(key(tea.KeyDown))
		drawn(dashboard, 60, rows)
		editor := containerEditor(t, dashboard)
		shown := editor.form.Shows(ContainerEditFocusAccess)
		seen[shown] = true
		before := editor.access
		dashboard.HandleKey(key(tea.KeyTab))
		editor = containerEditor(t, dashboard)
		if took := editor.access != before; took != shown {
			t.Fatalf("at 60x%d: Tab took the choice %t, the box was shown %t", rows, took, shown)
		}
		if editor.accessCombo.IsOpen(ContainerEditFocusAccess) {
			t.Fatalf("at 60x%d: the list stayed open", rows)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("the box was expected on screen at some heights and not at others: %v", seen)
	}

	// The wheel scrolls the box out of the body while its list is open, so
	// the frame draws no choice. Keys do not move or take the highlighted
	// one, but they bring the box back, and then Enter takes it.
	for _, leave := range []rune{tea.KeyEnter, tea.KeyTab} {
		dashboard := dashboardWithContainerSession()
		openContainerEditor(t, dashboard)
		for containerEditor(t, dashboard).focused() != ContainerEditFocusAccess {
			dashboard.HandleKey(key(tea.KeyTab))
		}
		drawn(dashboard, 60, 15)
		dashboard.HandleKey(key(tea.KeyEnter))
		dashboard.HandleKey(key(tea.KeyDown))
		drawn(dashboard, 60, 15)
		editor := containerEditor(t, dashboard)
		access, highlighted := editor.access, editor.accessCombo.Selection(ContainerEditFocusAccess, -1)
		for range 20 {
			dashboard.HandleMouse(tea.MouseWheelMsg{X: 12, Y: 3, Button: tea.MouseWheelUp})
		}
		drawn(dashboard, 60, 15)
		for _, press := range []rune{tea.KeyDown, tea.KeyUp, leave} {
			dashboard.HandleKey(key(press))
		}
		editor = containerEditor(t, dashboard)
		if editor.access != access {
			t.Fatalf("%v took a choice the frame did not show", leave)
		}
		if open := editor.accessCombo.IsOpen(ContainerEditFocusAccess); open != (leave == tea.KeyEnter) {
			t.Fatalf("after %v the list is open %t", leave, open)
		}
		if leave == tea.KeyTab {
			continue
		}
		if selection := editor.accessCombo.Selection(ContainerEditFocusAccess, -1); selection != highlighted {
			t.Fatalf("the arrows moved the highlighted choice from %d to %d", highlighted, selection)
		}
		drawn(dashboard, 60, 15)
		dashboard.HandleKey(key(tea.KeyEnter))
		if editor := containerEditor(t, dashboard); editor.access == access || editor.accessCombo.IsOpen(ContainerEditFocusAccess) {
			t.Fatal("Enter did not take the choice once the frame showed it")
		}
	}
}

// In a short dialog the completions of a path field may get a border with no
// row for a match. Enter then leaves the field's text alone.
func TestEnterTakesOnlyACompletionTheFrameShows(t *testing.T) {
	cases := map[string]int{}
	for rows := 5; rows <= 16; rows++ {
		dashboard := dashboardAtMountEditor("/opt")
		newWizard(dashboard).form.Focus(WizardControlMountSource)
		drawn(dashboard, 60, 30)
		dashboard.HandleKey(dialogsControlKey(' '))
		dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt", core.PathCompletion{Candidates: []string{"/opt/one/", "/opt/two/"}}, nil)
		shown := strings.Contains(strings.Join(drawn(dashboard, 60, rows), "\n"), "/opt/one/")
		field := newWizard(dashboard).form.Shows(WizardControlMountSource)
		dashboard.HandleKey(key(tea.KeyEnter))
		took := wizardMounts(dashboard).source.Value() == "/opt/one/"
		if took != shown {
			t.Fatalf("at 60x%d: Enter took the first match %t, it was shown %t", rows, took, shown)
		}
		cases[fmt.Sprintf("field %t, match %t", field, shown)]++
	}
	if cases["field true, match false"] == 0 || cases["field true, match true"] == 0 {
		t.Fatalf("a field shown with and without its matches was expected: %v", cases)
	}
}

// The prompt that asks about unsaved changes discards them only from a button
// it shows. Without a row for its buttons, Escape still returns to the editor.
func TestAShortDiscardPromptDiscardsOnlyFromAButtonItShows(t *testing.T) {
	seen := map[bool]bool{}
	for rows := 4; rows <= 10; rows++ {
		dashboard := dashboardWithContainerSession()
		openLoadedContainerEditor(dashboard)
		containerEditor(t, dashboard).form.Focus(ContainerEditFocusSource)
		dashboard.HandleKey(key('a'))
		drawn(dashboard, 60, 30)
		dashboard.HandleKey(key(tea.KeyEscape))
		shown := strings.Contains(strings.Join(drawn(dashboard, 60, rows), "\n"), "  Discard  ")
		seen[shown] = true
		dashboard.HandleKey(key(tea.KeyRight))
		dashboard.HandleKey(key(tea.KeyEnter))
		if _, editing := dashboard.mode.(ModeEditContainer); editing == shown {
			t.Fatalf("at 60x%d: Right and Enter discarded %t, Discard was shown %t", rows, !editing, shown)
		}
		if shown {
			continue
		}
		dashboard.HandleKey(key(tea.KeyEscape))
		if editor := containerEditor(t, dashboard); editor.form.ConfirmationOpen() || editor.source.Value() != "a" {
			t.Fatalf("at 60x%d: Escape did not return to the changed editor", rows)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("Discard was expected on screen at some heights and not at others: %v", seen)
	}
}

func TestAShortSettingsSearchOpensOnlyAResultItShows(t *testing.T) {
	for rows := 5; rows <= 12; rows++ {
		dashboard := setupAt(t)
		dashboard.HandleKey(key('/'))
		for _, letter := range "tele" {
			dashboard.HandleKey(key(letter))
		}
		query := setupDialog(t, dashboard).search.input.Value()
		shown := strings.Contains(strings.Join(drawn(dashboard, 60, rows), "\n"), "Telemetry")
		withheld := rows <= 8
		dashboard.HandleKey(key('m'))
		if got := setupDialog(t, dashboard).search.input.Value() == query; got != withheld {
			t.Fatalf("at 60x%d: typing withheld %t, want %t", rows, got, withheld)
		}
		dashboard.HandleKey(key(tea.KeyEnter))
		if opened := setupDialog(t, dashboard).search == nil; opened == withheld || opened && !shown {
			t.Fatalf("at 60x%d: Enter in the query opened a result %t, the result was shown %t", rows, opened, shown)
		}
		if rows != 8 {
			continue
		}
		dashboard.HandleKey(key(tea.KeyTab))
		drawn(dashboard, 60, rows)
		dashboard.HandleKey(key(tea.KeyEnter))
		if path := setupDialog(t, dashboard).path; !shown || !slices.Equal(path, []string{"telemetry"}) {
			t.Fatalf("Tab and Enter opened %v, the result was shown %t", path, shown)
		}
		dashboard = setupAt(t)
		dashboard.HandleKey(key('/'))
		drawn(dashboard, 60, rows)
		dashboard.HandleKey(key(tea.KeyEscape))
		if setupDialog(t, dashboard).search != nil {
			t.Fatal("Escape did not leave the search")
		}
	}
}

func TestDeleteRemovesASettingsEntryOnlyWhileRemoveIsOnScreen(t *testing.T) {
	refusal := strings.Repeat("The value cannot be saved because it names something that is gone. ", 3)
	for _, notice := range []*string{nil, &refusal} {
		for rows := 5; rows <= 16; rows++ {
			dashboard := setupAt(t, "bundles", "hel")
			drawn(dashboard, 60, 30)
			dialog := setupDialog(t, dashboard)
			dialog.form.Focus(SetupControlRemove)
			dialog.notice = notice
			shown := strings.Contains(strings.Join(drawn(dashboard, 60, rows), "\n"), "  Remove  ")
			dashboard.HandleKey(key(tea.KeyDelete))
			if removed := !setupValueHas(setupValueGet(setupDialog(t, dashboard).draft, "bundles"), "hel"); removed != shown {
				t.Fatalf("at 60x%d: removed %t, Remove shown %t", rows, removed, shown)
			}
		}
	}
}

// A reviewer that is scrolled out of view must not draw or take clicks on the
// row that shows another one.
func TestAShortReviewPageShowsOneReviewerPerRow(t *testing.T) {
	dashboard := reviewTestSetupDashboard(config())
	snapshot := reviewTestCatalog(dashboard.config.Get(), []string{"gpt-6-terra", "gpt-6-sol"})
	dashboard.SetProfileCapabilities(reviewTestCloneSnapshot(snapshot))
	config := *dashboard.config.Get()
	editor := reviewTestEditor(t, dashboard)
	editor.review.Reviewers = reviewTestSuggested(t, editor)
	editor.updateChoices(&config, &snapshot, map[string]struct{}{}, core.DaemonCapabilityKeys(&config))
	for _, width := range []int{60, 100} {
		for reviewer := range editor.review.Reviewers {
			editor.form.Focus(ReviewSettingsFocusModel(reviewer))
			text := strings.Join(drawn(dashboard, width, 9), "\n")
			for other := range editor.review.Reviewers {
				if shown := strings.Contains(text, fmt.Sprintf("Reviewer %d", other+1)); shown != (other == reviewer) {
					t.Fatalf("at %dx9 with reviewer %d focused:\n%s", width, reviewer+1, text)
				}
				if area, _ := editor.form.ControlArea(ReviewSettingsFocusRemove(other)); other != reviewer && !area.Empty() {
					t.Fatalf("at %dx9 with reviewer %d focused: Remove %d takes clicks at %v", width, reviewer+1, other+1, area)
				}
			}
		}
	}
}

// The session list has the focus but no row, while the machine tabs are shown.
func TestAShortCpuReportSwitchesTheTabsItShows(t *testing.T) {
	dashboard, _ := twoMachineCPUReport()
	screen := func() string { return strings.Join(drawn(dashboard, 60, 10), "\n") }
	first := screen()
	if !strings.Contains(first, "machine-a") || strings.Contains(first, "codex-1") {
		t.Fatalf("the tabs without the list were expected:\n%s", first)
	}
	dashboard.HandleKey(key(tea.KeyRight))
	if second := screen(); second == first || !strings.Contains(second, "machine-b") {
		t.Fatalf("Right did not switch the tab:\n%s", second)
	}
	dashboard.HandleKey(key(tea.KeyLeft))
	if back := screen(); back != first {
		t.Fatalf("Left did not switch back:\n%s", back)
	}
	// The keys of the list do nothing while it has no row.
	selected := *dashboard.mode.(ModeSessionCpuReport).selectedSessionID
	for _, press := range []rune{tea.KeyDown, 'j', tea.KeyEnd, tea.KeyEnter} {
		dashboard.HandleKey(key(press))
		report, open := dashboard.mode.(ModeSessionCpuReport)
		if !open || *report.selectedSessionID != selected {
			t.Fatalf("%v acted on the hidden list: %#v", press, dashboard.mode)
		}
	}
}
