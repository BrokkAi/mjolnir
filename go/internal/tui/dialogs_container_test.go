// Port of the tests in mj-tui/src/dialogs/container.rs.

package tui

import (
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func dialogsOpenContainerEditor(t *testing.T) *DashboardState {
	t.Helper()
	dashboard := dashboardWithSession(runningSession())
	openLoadedContainerEditor(dashboard)
	if _, ok := dashboard.mode.(ModeEditContainer); !ok {
		t.Fatalf("expected the container editor, got %T", dashboard.mode)
	}
	return dashboard
}

func dialogsContainerDraw(dashboard *DashboardState, width, height int) []string {
	terminal := newDialogsTerminal(width, height)
	terminal.draw(dashboard)
	return bufferLines(terminal.buffer)
}

func dialogsContainsLine(lines []string, text string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, text) })
}

func TestContainerPathApplyWaitsForResolutionAndPreservesFailure(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	editor := containerEditor(t, dashboard)
	editor.source.SetValue("~/cache")
	editor.destination.SetValue("/mnt/cache")
	editor.form.Focus(ContainerEditFocusSource)
	original := len(editor.mounts)
	if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionResolveContainerPath); !ok {
		t.Fatal("a home-relative source is resolved on the target first")
	}
	context := dashboard.PathInputContext()
	dashboard.ContainerPathResolved(context, "", errors.New("SSH failed"))
	editor = containerEditor(t, dashboard)
	if source := editor.source.Value(); source != "~/cache" {
		t.Fatalf("source %q", source)
	}
	if mounts := len(editor.mounts); mounts != original {
		t.Fatalf("%d mounts", mounts)
	}
	if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionResolveContainerPath); !ok {
		t.Fatal("the failed source is not resolved again")
	}
	dashboard.ContainerPathResolved(dashboard.PathInputContext(), "/remote/cache", nil)
	editor = containerEditor(t, dashboard)
	if source := editor.mounts[len(editor.mounts)-1].Source; source != "/remote/cache" {
		t.Fatalf("attached %q", source)
	}
	if !editor.source.IsEmpty() {
		t.Fatalf("source %q", editor.source.Value())
	}
}

// The editor must not say "Resolving attached directory…" for good when its
// target changes or a dialog covers it during the check.
func TestContainerPathCheckEndsWhateverHappensToItsTarget(t *testing.T) {
	for name, test := range map[string]struct {
		target  core.TargetTemplate
		covered bool
		// says is the reason the answer cannot be used, empty when it is.
		says string
	}{
		"new image":       {target: containerTarget("alpha", "newer")},
		"dialogs":         {target: containerTarget("alpha", "image"), covered: true},
		"another machine": {target: containerTarget("beta", "image"), says: "The configuration of podman changed. Check your choices before you continue."},
		"covered machine": {target: containerTarget("beta", "image"), covered: true, says: "The configuration of podman changed. Check your choices before you continue."},
		"target removed":  {says: "podman is no longer available."},
	} {
		t.Run(name, func(t *testing.T) {
			dashboard := dialogsOpenContainerEditor(t)
			configure := func(target core.TargetTemplate) {
				configuration := *dashboard.config.Get()
				configuration.Targets = maps.Clone(configuration.Targets)
				delete(configuration.Targets, "podman")
				if target != nil {
					configuration.Targets["podman"] = target
				}
				dashboard.SetRuntimeConfig(configuration, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
			}
			configure(containerTarget("alpha", "image"))
			ask := func() string {
				t.Helper()
				containerEditor(t, dashboard).form.Focus(ContainerEditFocusSource)
				if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionResolveContainerPath); !ok {
					t.Fatal("no path check")
				}
				return dashboard.PathInputContext()
			}
			editor := containerEditor(t, dashboard)
			editor.source.SetValue("~/old")
			editor.destination.SetValue("/mnt/cache")
			// The same text is checked twice, and the first check, which the
			// edit cancelled, answers during the second.
			old := ask()
			dashboard.HandleKey(key('x'))
			dashboard.HandleKey(key(tea.KeyBackspace))
			if containerEditor(t, dashboard).form.SubmissionPending() {
				t.Fatal("an edited directory still waits")
			}
			context := ask()
			dashboard.ContainerPathResolved(old, "", errors.New("machine request cancelled"))
			lines := dialogsContainerDraw(dashboard, 100, 40)
			if !dialogsContainsLine(lines, "Resolving attached directory…") || !dialogsContainsLine(lines, "Working…") {
				t.Fatalf("the wait is not shown:\n%s", strings.Join(lines, "\n"))
			}
			// Save waits too, or it would leave the directory out. A new size
			// does not end the wait.
			containerEditor(t, dashboard).memory.SetValue("8")
			containerEditor(t, dashboard).form.Focus(ContainerEditFocusCpus)
			dashboard.HandleKey(key('4'))
			if action := dashboard.HandleKey(key(tea.KeyEnter)); !wizardActionIsNone(action) || containerEditor(t, dashboard).cpus.Value() != "4" {
				t.Fatalf("saved during the check: %#v", action)
			}

			if test.covered {
				coverWizard(dashboard)
			}
			configure(test.target)
			dashboard.ContainerPathResolved(context, "/remote/old", nil)
			if test.covered {
				uncoverWizard(dashboard)
			}
			editor = containerEditor(t, dashboard)
			lines = dialogsContainerDraw(dashboard, 100, 40)
			if editor.form.SubmissionPending() || dialogsContainsLine(lines, "Resolving attached directory…") {
				t.Fatalf("still waiting:\n%s", strings.Join(lines, "\n"))
			}
			if test.says == "" {
				if len(editor.mounts) != 1 || editor.mounts[0].Source != "/remote/old" || editor.error != nil {
					t.Fatalf("directories %v, error %v", editor.mounts, editor.error)
				}
				return
			}
			if len(editor.mounts) != 0 || editor.source.Value() != "~/old" || editor.error == nil || *editor.error != test.says {
				t.Fatalf("directories %v, source %q, error %v", editor.mounts, editor.source.Value(), editor.error)
			}
		})
	}
}

// The editor waits only for a check of the directory it still holds, and an
// answer to an earlier one attaches nothing.
func TestContainerPathCheckEndsWhenItsDirectoryChanges(t *testing.T) {
	for name, change := range map[string]func(*DashboardState){
		"completion": func(dashboard *DashboardState) {
			if _, ok := dashboard.HandleKey(setupCtrlSpace()).(DashboardActionCompletePath); !ok {
				t.Fatal("no completion")
			}
			insert := "~/older/"
			dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "~/old", core.PathCompletion{Insert: &insert}, nil)
		},
		"edited entry removed": func(dashboard *DashboardState) {
			containerEditor(t, dashboard).form.Focus(ContainerEditFocusMounts)
			dashboard.HandleKey(key('d'))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dashboard := dialogsOpenContainerEditor(t)
			editor := containerEditor(t, dashboard)
			editor.mounts = []core.AdditionalMount{cacheMount()}
			editor.editSelectedMount()
			editor.source.SetValue("~/old")
			editor.prepare()
			if _, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionResolveContainerPath); !ok {
				t.Fatal("no path check")
			}
			context := dashboard.PathInputContext()
			change(dashboard)
			editor = containerEditor(t, dashboard)
			if editor.pathCheck != nil || editor.form.SubmissionPending() {
				t.Fatal("still waiting for a check of another directory")
			}
			before := slices.Clone(editor.mounts)
			dashboard.ContainerPathResolved(context, "/remote/old", nil)
			dashboard.ContainerPathResolved(context, "", errors.New("machine request cancelled"))
			if editor = containerEditor(t, dashboard); !slices.Equal(editor.mounts, before) || editor.error != nil {
				t.Fatalf("directories %v, want %v; error %v", editor.mounts, before, editor.error)
			}
		})
	}
}

// Another client can delete the session while its editor is open. No check
// can answer then, so the editor must not wait for one.
func TestContainerPathCheckIsNotAskedForAMissingSession(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	editor := containerEditor(t, dashboard)
	editor.source.SetValue("~/old")
	editor.form.Focus(ContainerEditFocusSource)
	dashboard.SetState(core.NewStateState())
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !wizardActionIsNone(action) {
		t.Fatalf("asked for %#v", action)
	}
	lines := dialogsContainerDraw(dashboard, 100, 40)
	if containerEditor(t, dashboard).form.SubmissionPending() || !dialogsContainsLine(lines, "This session is no longer available.") {
		t.Fatalf("the missing session is not reported:\n%s", strings.Join(lines, "\n"))
	}
	if source := containerEditor(t, dashboard).source.Value(); source != "~/old" {
		t.Fatalf("source %q", source)
	}
}

// savingContainerEditor is the editor of a session with an attached directory,
// waiting for its first save after the CPUs were set to 4.
func savingContainerEditor(t *testing.T) (*DashboardState, DashboardActionSaveContainerSettings) {
	t.Helper()
	dashboard := dashboardWithContainerSession()
	return dashboard, saveContainerCpus(t, dashboard)
}

func saveContainerCpus(t *testing.T, dashboard *DashboardState) DashboardActionSaveContainerSettings {
	t.Helper()
	openLoadedContainerEditor(dashboard)
	dashboard.HandleKey(key('4'))
	containerEditor(t, dashboard).memory.SetValue("8")
	action, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionSaveContainerSettings)
	if !ok {
		t.Fatal("Enter did not save")
	}
	return action
}

// The answer to a save is about the values that were sent, so nothing changes
// them or sends them again before it comes. A failure gives them back.
func TestContainerEditsWaitForTheirSave(t *testing.T) {
	dashboard, action := savingContainerEditor(t)
	draft := func() string {
		editor := containerEditor(t, dashboard)
		return editor.cpus.Value() + "/" + editor.memory.Value() + "/" + editor.directoryDraft() + "/" + strconv.Itoa(len(editor.mounts)+len(editor.suggestions))
	}
	sent := draft()
	press := func(what string, handle func() DashboardAction) {
		t.Helper()
		if follow := handle(); !wizardActionIsNone(follow) {
			t.Fatalf("%s while saving: %#v", what, follow)
		}
		if now := draft(); now != sent || containerEditor(t, dashboard).saving != action.SaveID {
			t.Fatalf("%s while saving: draft %s, want %s", what, now, sent)
		}
		dialogsContainerDraw(dashboard, 100, 40)
	}
	// A second Enter follows the first before and after the next frame.
	press("Enter", func() DashboardAction { return dashboard.HandleKey(key(tea.KeyEnter)) })
	press("Enter", func() DashboardAction { return dashboard.HandleKey(key(tea.KeyEnter)) })
	containerEditor(t, dashboard).form.Focus(ContainerEditFocusSave)
	dialogsContainerDraw(dashboard, 100, 40)
	press("Enter on Save", func() DashboardAction { return dashboard.HandleKey(key(tea.KeyEnter)) })
	for _, focus := range []ContainerEditFocus{
		ContainerEditFocusCpus, ContainerEditFocusSource, ContainerEditFocusAccess, ContainerEditFocusMounts, ContainerEditFocusSuggestions,
	} {
		containerEditor(t, dashboard).form.Focus(focus)
		dialogsContainerDraw(dashboard, 100, 40)
		for _, event := range []tea.KeyPressMsg{key('d'), key('?'), key(tea.KeyDelete), key(' '), key(tea.KeyDown), dialogsControlKey(' '), key(tea.KeyEnter)} {
			containerEditor(t, dashboard).form.Focus(focus)
			press(event.String(), func() DashboardAction { return dashboard.HandleKey(event) })
		}
		press("paste", func() DashboardAction { dashboard.HandlePaste("/srv/new"); return DashboardActionNone{} })
	}

	containerEditor(t, dashboard).form.Focus(ContainerEditFocusCpus)
	dashboard.HandleKey(dialogsControlKey('v'))
	pasting := dashboard.PasteTarget()
	if !dashboard.ContainerSettingsFailed(action.SaveID, errors.New("offline")) {
		t.Fatal("the editor did not take its failure")
	}
	if dashboard.ApplyClipboardText(&pasting, "2") {
		t.Error("the text asked for during the save was applied")
	}
	if now := draft(); now != sent {
		t.Fatalf("draft after the failure %s, want %s", now, sent)
	}
	// The failed edits are unsaved again, so Escape asks about them.
	dashboard.HandleKey(key(tea.KeyEscape))
	if !containerEditor(t, dashboard).form.ConfirmationOpen() {
		t.Fatal("Escape discards the edits unasked")
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	containerEditor(t, dashboard).form.Focus(ContainerEditFocusCpus)
	again, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionSaveContainerSettings)
	if !ok || again.SaveID == action.SaveID {
		t.Fatalf("second save %#v", again)
	}
	again.SaveID = action.SaveID
	if !reflect.DeepEqual(again, action) {
		t.Fatalf("second save %#v, want %#v", again, action)
	}
}

// The person can leave a save to itself. Its answer then finds no editor, also
// when another one is open for the same session, saving or not.
func TestALateContainerSaveLeavesANewerEditorAlone(t *testing.T) {
	preview := core.ContainerUpgradePreview{SessionID: "session-1", Available: true, Settings: &core.ContainerSettingsChange{}}
	for name, answer := range map[string]func(*DashboardState, uint64){
		"saved": func(d *DashboardState, id uint64) { d.ContainerSettingsSaved(id) },
		"failed": func(d *DashboardState, id uint64) {
			if d.ContainerSettingsFailed(id, errors.New("offline")) {
				t.Error("a closed editor took the failure")
			}
		},
		"recreate": func(d *DashboardState, id uint64) { d.ContainerSettingsNeedRecreation(id, preview) },
	} {
		for _, saving := range []bool{false, true} {
			dashboard, first := savingContainerEditor(t)
			dashboard.HandleKey(key(tea.KeyEscape))
			if !isMode[ModeDashboard](dashboard.mode) {
				t.Fatalf("Escape while saving leaves %T", dashboard.mode)
			}
			if saving {
				saveContainerCpus(t, dashboard)
			} else {
				openLoadedContainerEditor(dashboard)
			}
			editor := containerEditor(t, dashboard)
			before := dialogsContainerDraw(dashboard, 100, 40)
			answer(dashboard, first.SaveID)
			if containerEditor(t, dashboard) != editor {
				t.Errorf("%s, saving %v: the newer editor was replaced", name, saving)
			}
			dashboard.notices.ClearAny()
			if after := dialogsContainerDraw(dashboard, 100, 40); !slices.Equal(after, before) {
				t.Errorf("%s, saving %v: the newer editor shows\n%s", name, saving, strings.Join(after, "\n"))
			}
		}
	}
}

func TestSaveClickRequiresReleaseInsideAndFocusesOnFirstPress(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	dashboard.HandleKey(key('4'))
	containerEditor(t, dashboard).memory.SetValue("8")
	lines := dialogsContainerDraw(dashboard, 100, 40)
	save := point(lines, "  Save  ")
	if action := dashboard.HandleMouse(mouseAt(dialogsLeftDown, save)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("press: %#v", action)
	}
	if focused := containerEditor(t, dashboard).focused(); focused != ContainerEditFocusSave {
		t.Fatalf("editor closed on press or focused %v", focused)
	}
	if !dashboard.ComponentHandlesMouse(mouseAt(dialogsLeftUp, uv.Pos(0, 0))) {
		t.Fatal("the pressed button owns the release")
	}
	if action := dashboard.HandleMouse(mouseAt(dialogsLeftUp, uv.Pos(0, 0))); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("release outside: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeEditContainer); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	dashboard.HandleMouse(mouseAt(dialogsLeftDown, save))
	action, ok := dashboard.HandleMouse(mouseAt(dialogsLeftUp, save)).(DashboardActionSaveContainerSettings)
	if !ok {
		t.Fatal("a release inside saves")
	}
	if allocation, ok := action.ResourceAllocation.(core.SessionResourceAllocationContainer); !ok || allocation.Cpus != 4 {
		t.Fatalf("allocation %#v", action.ResourceAllocation)
	}
}

func TestSmallFormScrollsToFieldAndPaletteChordKeepsItsDraft(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key(tea.KeyTab))
	if focused := containerEditor(t, dashboard).focused(); focused != ContainerEditFocusSource {
		t.Fatalf("focused %v", focused)
	}
	dashboard.HandlePaste("/srv/資料 with spaces")
	if lines := dialogsContainerDraw(dashboard, 80, 18); !dialogsContainsLine(lines, "Attach host directory:") {
		t.Fatal(strings.Join(lines, "\n"))
	}
	route(dashboard, []tea.KeyMsg{prefixKey(), key('?')})
	mode, ok := dashboard.mode.(ModeEditContainer)
	if !ok {
		t.Fatalf("help did not restore editor, got %T", dashboard.mode)
	}
	if focused := mode.focused(); focused != ContainerEditFocusSource {
		t.Fatalf("focused %v", focused)
	}
	if source := mode.source.Value(); source != "/srv/資料 with spaces" {
		t.Fatalf("source %q", source)
	}
	if lines := dialogsContainerDraw(dashboard, 40, 10); !dialogsContainsLine(lines, "Terminal too small") {
		t.Fatal(strings.Join(lines, "\n"))
	}
	if lines := dialogsContainerDraw(dashboard, 80, 18); !dialogsContainsLine(lines, "  Save  ") {
		t.Fatal(strings.Join(lines, "\n"))
	}
}

func TestTooSmallFrameRemovesStaleButtonHitboxes(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	save := point(dialogsContainerDraw(dashboard, 100, 40), "  Save  ")
	if lines := dialogsContainerDraw(dashboard, 20, 8); !dialogsContainsLine(lines, "Terminal too small") {
		t.Fatal(strings.Join(lines, "\n"))
	}
	down := mouseAt(dialogsLeftDown, save)
	if dashboard.ComponentHandlesMouse(down) {
		t.Fatal("a hidden button keeps no hitbox")
	}
	if action := dashboard.HandleMouse(down); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("press: %#v", action)
	}
	if action := dashboard.HandleMouse(mouseAt(dialogsLeftUp, save)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("release: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeEditContainer); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
}

// The attached directory is a path on the host that runs the session's
// container, so its completions come from that target.
func TestContainerEditorCompletesOnTheSessionTarget(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	editor := containerEditor(t, dashboard)
	editor.form.Focus(ContainerEditFocusSource)
	editor.source.SetValue("/opt/c")
	editor.prepare()
	complete := dialogsControlKey(' ')

	if action := dashboard.HandleKey(complete); !reflect.DeepEqual(action, DashboardActionCompletePath{
		Host:   core.CompletionHostTarget{ID: "podman"},
		Kind:   core.CompletionKindDirectories,
		Prefix: "/opt/c",
	}) {
		t.Fatalf("complete: %#v", action)
	}
	context := dashboard.PathInputContext()
	dashboard.ApplyPathCompletions(context, "/opt/c", core.PathCompletion{
		Candidates: []string{"/opt/cache/", "/opt/config/"},
	}, nil)
	if !containerEditor(t, dashboard).source.IsCompleting() {
		t.Fatal("the completions open")
	}

	dashboard.HandleKey(key(tea.KeyDown))
	dashboard.HandleKey(key(tea.KeyEnter))
	editor = containerEditor(t, dashboard)
	if source := editor.source.Value(); source != "/opt/config/" {
		t.Fatalf("source %q", source)
	}
	if editor.source.IsCompleting() {
		t.Fatal("accepting closes the completions")
	}
	// Accepting a candidate is not attaching it: the editor keeps the entry
	// open so a destination can still be chosen.
	if len(editor.mounts) != 0 {
		t.Fatalf("%d mounts", len(editor.mounts))
	}
}

// A failed completion is reported and ends the field's wait, so the same
// text can be completed again.
func TestFailedPathCompletionCanBeAskedAgain(t *testing.T) {
	dashboard := dialogsOpenContainerEditor(t)
	editor := containerEditor(t, dashboard)
	editor.form.Focus(ContainerEditFocusSource)
	editor.source.SetValue("/opt/c")
	editor.prepare()
	complete := dialogsControlKey(' ')
	if _, ok := dashboard.HandleKey(complete).(DashboardActionCompletePath); !ok {
		t.Fatal("the field did not ask for completions")
	}

	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt/c", core.PathCompletion{}, errors.New("host unreachable"))
	if notice, _ := dashboard.Notice(); notice != "Path completion failed: host unreachable" {
		t.Fatalf("notice %q", notice)
	}
	if _, ok := dashboard.HandleKey(complete).(DashboardActionCompletePath); !ok {
		t.Fatal("the field cannot ask again after a failure")
	}
}

// A field that stopped waiting for a completion ignores its late answer:
// leaving the field and coming back, or dismissing the popup, ends the wait
// while the draft stays the same.
func TestDismissedPathCompletionIgnoresItsLateAnswer(t *testing.T) {
	failure := errors.New("host unreachable")
	late := core.PathCompletion{Candidates: []string{"/opt/cache/", "/opt/config/"}}
	for _, leave := range []struct {
		name string
		keys []tea.KeyPressMsg
	}{
		{"tab away and back", []tea.KeyPressMsg{key(tea.KeyTab), {Code: tea.KeyTab, Mod: tea.ModShift}}},
		{"escape", []tea.KeyPressMsg{key(tea.KeyEscape)}},
	} {
		t.Run(leave.name, func(t *testing.T) {
			dashboard := dialogsOpenContainerEditor(t)
			editor := containerEditor(t, dashboard)
			editor.form.Focus(ContainerEditFocusSource)
			editor.source.SetValue("/opt/c")
			editor.prepare()
			complete := dialogsControlKey(' ')
			// An open popup makes Escape dismiss the completion rather than
			// close the editor.
			dashboard.HandleKey(complete)
			dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt/c", late, nil)
			if _, ok := dashboard.HandleKey(complete).(DashboardActionCompletePath); !ok {
				t.Fatal("the field did not ask for completions again")
			}
			for _, event := range leave.keys {
				dashboard.HandleKey(event)
			}
			if focused := containerEditor(t, dashboard).focused(); focused != ContainerEditFocusSource {
				t.Fatalf("focus %v", focused)
			}
			if containerEditor(t, dashboard).source.IsCompleting() {
				t.Fatal("the popup is still open")
			}

			dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt/c", core.PathCompletion{}, failure)
			if notice, ok := dashboard.Notice(); ok {
				t.Fatalf("notice %q", notice)
			}
			dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt/c", late, nil)
			if containerEditor(t, dashboard).source.IsCompleting() {
				t.Fatal("a late answer opened the popup")
			}
		})
	}
}

// On a target that cannot attach directories, the editor only lists and removes
// the saved ones and saves their size without refusing a saved directory the
// launch checks would refuse; the daemon decides (#3081).
func TestContainerSettingsLegacyDirectoryOnNitro(t *testing.T) {
	session := runningSession()
	session.AdditionalMounts = []core.AdditionalMount{{Source: "/srv/a,b", Destination: "/mnt/a", Access: core.MountAccessRo}}
	dashboard := dashboardWithSession(session)
	openLoadedContainerEditor(dashboard)
	if !dialogsContainsLine(dialogsContainerDraw(dashboard, 100, 40), "Attach host directory:") {
		t.Fatal("missing attachment editor on Podman")
	}
	configuration := *dashboard.config.Get()
	configuration.Targets = maps.Clone(configuration.Targets)
	configuration.Targets[session.TargetTemplateID] = core.TargetTemplateSshNitro{}
	dashboard.SetRuntimeConfig(configuration, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
	openLoadedContainerEditor(dashboard)
	editor := containerEditor(t, dashboard)
	editor.suggestions = []string{"/remembered"}
	editor.prepare()
	lines := dialogsContainerDraw(dashboard, 100, 40)
	for _, label := range []string{"Attach host directory:", "Container destination:", "Access:", "Remembered directories"} {
		if dialogsContainsLine(lines, label) {
			t.Errorf("unexpected %s on Nitro", label)
		}
	}
	if !dialogsContainsLine(lines, "This target cannot attach directories.") || !dialogsContainsLine(lines, "/srv/a,b -> /mnt/a") {
		t.Error("missing warning or directory")
	}
	editor.form.Focus(ContainerEditFocusMounts)
	dashboard.HandleKey(key(' '))
	editor = containerEditor(t, dashboard)
	if editor.focused() != ContainerEditFocusMounts || !editor.source.IsEmpty() {
		t.Error("Space edited a directory on Nitro")
	}
	editor.form.Focus(ContainerEditFocusMounts)
	dashboard.HandleKey(key(tea.KeyDelete))
	editor = containerEditor(t, dashboard)
	lines = dialogsContainerDraw(dashboard, 100, 40)
	if len(editor.mounts) != 0 || editor.focused() != ContainerEditFocusSave || dialogsContainsLine(lines, "Attached directories") || dialogsContainsLine(lines, "This target cannot attach directories.") {
		t.Error("Delete did not clear directories and focus Save")
	}
	openLoadedContainerEditor(dashboard)
	containerEditor(t, dashboard).form.Focus(ContainerEditFocusMounts)
	if _, saved := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionSaveContainerSettings); !saved {
		t.Error("Enter on a directory did not save on Nitro")
	}
	if !containerEditor(t, dashboard).source.IsEmpty() {
		t.Error("Enter edited a directory on Nitro")
	}
	action := saveContainerCpus(t, dashboard)
	if !slices.Equal(action.AdditionalMounts, session.AdditionalMounts) {
		t.Fatal("size change lost saved directory")
	}
}

// openLoadedContainerEditor opens the editor and answers its read of the
// remembered directories with the dashboard's own history.
func openLoadedContainerEditor(d *DashboardState) {
	if load, ok := d.beginContainerEdit().(DashboardActionLoadContainerHistory); ok {
		d.ContainerHistoryLoaded(load.LoadID, d.state.Get().MountHistory, nil)
	}
}

// The container editor saves only after its own read of the remembered
// directories answered: Enter while it waits sends nothing, a failed read
// makes Save read again with a new id, an answer for an older id is
// ignored, and a suggestion removed after the read stays removed (#3247).
func TestContainerEditWaitsForCurrentHistoryBeforeSaving(t *testing.T) {
	d := dashboardWithSession(runningSession())
	open := func() uint64 { return d.beginContainerEdit().(DashboardActionLoadContainerHistory).LoadID }
	first := open()
	d.HandleKey(key(tea.KeyEsc))
	history := core.NewSnapshotMap[string, []string]()
	history.Insert("local", []string{"/remove", "/keep"})
	d.ContainerHistoryLoaded(first, history, nil)
	if d.ModalOpen() {
		t.Fatal("late load reopened editor")
	}
	second := open()
	d.ContainerHistoryLoaded(first, history, nil)
	if !wizardActionIsNone(d.HandleKey(key(tea.KeyEnter))) {
		t.Fatal("submitted while loading")
	}
	d.ContainerHistoryLoaded(second, history, errors.New("offline"))
	d.HandleKey(key('4'))
	containerEditor(t, d).memory.SetValue("8")
	retry := d.HandleKey(key(tea.KeyEnter)).(DashboardActionLoadContainerHistory)
	if retry.LoadID == second {
		t.Fatal("retry reused id")
	}
	d.ContainerHistoryLoaded(second, history, nil)
	d.HandleKey(key('5'))
	d.ContainerHistoryLoaded(retry.LoadID, history, nil)
	containerEditor(t, d).form.Focus(ContainerEditFocusSuggestions)
	d.HandleKey(key(tea.KeyDelete))
	containerEditor(t, d).form.Focus(ContainerEditFocusSave)
	save := d.HandleKey(key(tea.KeyEnter)).(DashboardActionSaveContainerSettings)
	if !slices.Equal(save.ForgottenMountSources, []string{"/remove"}) || containerEditor(t, d).cpus.Value() != "4" {
		t.Fatalf("save after retry %#v", save)
	}
}

// A daemon refusal reaches the container editor as the daemon wrote it,
// inside each place's own wording; any other failure keeps its error text.
func TestContainerEditorDaemonFailureText(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&client.HttpApiError{Status: http.StatusConflict, Message: "The session is moving."}, "The session is moving."},
		{&client.HttpApiError{Status: http.StatusInternalServerError, Message: "Offline."}, "HTTP 500 Internal Server Error: Offline."},
	} {
		shown := func(d *DashboardState) string {
			if failure := containerEditor(t, d).error; failure != nil {
				return *failure
			}
			return ""
		}

		d := dashboardWithSession(runningSession())
		load := d.beginContainerEdit().(DashboardActionLoadContainerHistory)
		d.ContainerHistoryLoaded(load.LoadID, d.state.Get().MountHistory, tc.err)
		if got, want := shown(d), "Could not load remembered directories: "+tc.want+". Select Save to try again."; got != want {
			t.Errorf("history: %q, want %q", got, want)
		}

		d = dialogsOpenContainerEditor(t)
		editor := containerEditor(t, d)
		editor.source.SetValue("~/cache")
		editor.destination.SetValue("/mnt/cache")
		editor.form.Focus(ContainerEditFocusSource)
		if _, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionResolveContainerPath); !ok {
			t.Fatal("a home-relative source is resolved on the target first")
		}
		d.ContainerPathResolved(d.PathInputContext(), "", tc.err)
		if got := shown(d); got != tc.want {
			t.Errorf("path: %q, want %q", got, tc.want)
		}

		d = dashboardWithSession(runningSession())
		save := saveContainerCpus(t, d)
		if !d.ContainerSettingsFailed(save.SaveID, tc.err) {
			t.Fatal("the editor did not take its failure")
		}
		if got, want := shown(d), "Could not save: "+tc.want; got != want {
			t.Errorf("save: %q, want %q", got, want)
		}
	}
}
