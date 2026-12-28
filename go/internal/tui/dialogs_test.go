// Port of mj-tui/src/dialogs/tests.rs.

package tui

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dialogsRender is Rust's test-only `crate::render::render`: the combined
// surface with no conversation on it.
func dialogsRender(frame *chat.Frame, dashboard *DashboardState) {
	withNoColorOverrideForTest(true, func() struct{} {
		renderCombinedForTest(frame, dashboard, map[string]*chat.ActiveChat{}, map[PaneId]string{}, false)
		return struct{}{}
	})
}

// dialogsTerminal is a TestBackend terminal: one buffer the dashboard is
// drawn into, and the cursor position the backend holds. Like ratatui's
// TestBackend, the position starts at the origin, moves only when a draw
// shows the cursor, and keeps its last value while the cursor is hidden, so
// reading it always succeeds.
type dialogsTerminal struct {
	buffer *uv.Buffer
	cursor uv.Position
}

func newDialogsTerminal(width, height int) *dialogsTerminal {
	return &dialogsTerminal{buffer: uv.NewBuffer(width, height)}
}

// draw renders the dashboard into a cleared buffer, as each ratatui draw
// does.
func (t *dialogsTerminal) draw(dashboard *DashboardState) {
	area := t.buffer.Bounds()
	t.buffer = uv.NewBuffer(area.Dx(), area.Dy())
	frame := chat.NewFrame(t.buffer)
	dialogsRender(frame, dashboard)
	if position, ok := frame.CursorPosition(); ok {
		t.cursor = position
	}
}

// text is every cell's symbol in order, as the Rust tests join them.
func (t *dialogsTerminal) text() string {
	var text strings.Builder
	area := t.buffer.Bounds()
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			cell := t.buffer.CellAt(x, y)
			if cell == nil || cell.Content == "" {
				text.WriteByte(' ')
				continue
			}
			text.WriteString(cell.Content)
		}
	}
	return text.String()
}

// dialogsSnapshotMode is Rust's Mode::clone for the modes these tests compare
// against later.
func dialogsSnapshotMode(t *testing.T, mode Mode) Mode {
	t.Helper()
	switch mode := mode.(type) {
	case ModeDashboard:
		return mode
	case ModeConfirm:
		clone := mode.Clone()
		return ModeConfirm{&clone}
	case ModeWeb:
		clone := mode.Clone()
		return ModeWeb{&clone}
	default:
	}
	t.Fatalf("no snapshot for mode %T", mode)
	return nil
}

// dialogsModesEqual is Rust's derived Mode PartialEq for the modes these
// tests compare: a dialog's form compares by chat.Dialog.Equal, as Rust's
// Form has its own PartialEq, not field by field.
func dialogsModesEqual(a, b Mode) bool {
	switch a := a.(type) {
	case ModeDashboard:
		_, ok := b.(ModeDashboard)
		return ok
	case ModeConfirm:
		other, ok := b.(ModeConfirm)
		if !ok {
			return false
		}
		left, right := a.ConfirmDialog, other.ConfirmDialog
		namesEqual := (left.sessionName == nil) == (right.sessionName == nil) &&
			(left.sessionName == nil || *left.sessionName == *right.sessionName)
		return reflect.DeepEqual(left.confirmation, right.confirmation) &&
			namesEqual &&
			left.form.Equal(&right.form)
	default:
	}
	return reflect.DeepEqual(a, b)
}

// dialogsDebugAction is Rust's `{:?}` of the actions the dialog goldens
// record.
func dialogsDebugAction(action DashboardAction) string {
	switch action := action.(type) {
	case DashboardActionNone:
		return "None"
	case DashboardActionCheckGitIdentity:
		return "CheckGitIdentity"
	case DashboardActionTestTarget:
		return fmt.Sprintf("TestTarget { target_id: %s }", core.RustDebugString(action.TargetID))
	case DashboardActionRenameTarget:
		return fmt.Sprintf("RenameTarget { old_id: %s, new_id: %s }",
			core.RustDebugString(action.OldID), core.RustDebugString(action.NewID))
	case DashboardActionProbeGitStatus:
		return fmt.Sprintf("ProbeGitStatus { session_id: %s }", core.RustDebugString(action.SessionID))
	case DashboardActionSaveGitIdentity:
		return fmt.Sprintf("SaveGitIdentity { name: %s, email: %s }",
			core.RustDebugString(action.Name), core.RustDebugString(action.Email))
	case DashboardActionSuspend:
		return fmt.Sprintf("Suspend { session_id: %s, consent: %s }",
			core.RustDebugString(action.SessionID), dialogsDebugConsent(action.Consent))
	default:
	}
	return fmt.Sprintf("%#v", action)
}

func dialogsDebugConsent(consent core.SuspendConsent) string {
	kind := func(yes core.DiscardConsent) string {
		if yes {
			return "Some(Any)"
		}
		return "None"
	}
	return fmt.Sprintf(
		"SuspendConsent { interrupt: %t, discard_untracked: %s, abort_operations: %s, without_checkpoint: %t, confirm_no_checkpoint: %t, history_only: %t }",
		consent.Interrupt,
		kind(consent.DiscardUntracked),
		kind(consent.AbortOperations),
		consent.WithoutCheckpoint,
		consent.ConfirmNoCheckpoint,
		consent.HistoryOnly,
	)
}

// dialogsDebugOptionalAction is Rust's `{:?}` of an Option<DashboardAction>.
func dialogsDebugOptionalAction(action DashboardAction) string {
	if action == nil {
		return "None"
	}
	return "Some(" + dialogsDebugAction(action) + ")"
}

// dialogsDebugNotice is Rust's `{:?}` of the current notice.
func dialogsDebugNotice(dashboard *DashboardState) string {
	notice, ok := dashboard.notices.Current()
	if !ok {
		return "None"
	}
	return "Some(" + core.RustDebugString(notice) + ")"
}

var (
	dialogsLeftDown = tea.MouseClickMsg{Button: tea.MouseLeft}
	dialogsLeftUp   = tea.MouseReleaseMsg{Button: tea.MouseLeft}
)

func dialogsControlKey(character rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: character, Mod: tea.ModCtrl}
}

func dialogsTestRepair() core.LocalRemoteRepair {
	return core.LocalRemoteRepair{
		Path:              "/project",
		Branch:            "main",
		MissingRemote:     "upstream",
		ReplacementRemote: "origin",
		FetchURL:          "https://example.com/repo.git",
		PushURLs:          []string{"ssh://git@example.com/repo.git"},
	}
}

func TestRemoteRepairRequiresConfirmationAndRestoresThePreviousScreen(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowCloseFailure("session-1", "prior dialog")
	previous := dialogsSnapshotMode(t, dashboard.mode)
	repair := dialogsTestRepair()
	worktree := false
	retry := DashboardActionCreateSession{
		WorkspaceID:           core.DefaultWorkspaceID,
		ProfileID:             "codex",
		TargetTemplateID:      "docker",
		BundleID:              "project",
		CreateManagedWorktree: &worktree,
	}
	dashboard.ShowRemoteRepairConfirmation("repo", []core.LocalRemoteRepair{repair}, retry)
	terminal := newDialogsTerminal(100, 25)
	terminal.draw(dashboard)
	text := terminal.text()
	if !strings.Contains(text, "Repair Git tracking?") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "ssh://git@example.com/repo.git") {
		t.Fatal(text)
	}
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Esc: %#v", action)
	}
	if !dialogsModesEqual(dashboard.mode, previous) {
		t.Fatalf("mode %#v, want %#v", dashboard.mode, previous)
	}
	dashboard.ShowRemoteRepairConfirmation("repo", []core.LocalRemoteRepair{repair}, retry)
	dashboard.HandleKey(key(tea.KeyRight))
	want := DashboardActionRepairRepositoryRemotes{
		BundleID: "repo",
		Repairs:  []core.LocalRemoteRepair{repair},
		Retry:    retry,
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, want) {
		t.Fatalf("Enter: %#v", action)
	}
	if !dialogsModesEqual(dashboard.mode, previous) {
		t.Fatalf("mode %#v, want %#v", dashboard.mode, previous)
	}
}

// After a failed launch, the footer still said "Launching demo via codex…"
// 40 seconds later, under the Launch failed dialog (launch finding R13-8).
// A success replaces that notice with "Session … is ready"; a failure now
// replaces it too.
// Hard-won: 968e8ad2: After failure, the footer no longer says Launching and instead shows the terminal failure notice.
func TestLaunchFailureReplacesTheLaunchingNotice(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.SetNotice("Launching demo via codex…")

	dashboard.ShowLaunchFailure("Codex is not installed on local host", nil)

	if notice, ok := dashboard.Notice(); !ok || notice != "The session could not start." {
		t.Fatalf("notice %q, %t", notice, ok)
	}
	if _, ok := dashboard.mode.(ModeConfirm); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
}

func TestLaunchFailureScrollsLongDetailsAndRestoresInterruptedDialog(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowCloseFailure("session-1", "prior error")
	previous := dialogsSnapshotMode(t, dashboard.mode)
	var details strings.Builder
	for index := range 60 {
		fmt.Fprintf(&details, "diagnostic line %d\n", index)
	}
	dashboard.ShowLaunchFailure(details.String(), nil)
	terminal := newDialogsTerminal(90, 20)
	terminal.draw(dashboard)
	for range 30 {
		dashboard.HandleKey(key(tea.KeyPgDown))
	}
	terminal.draw(dashboard)
	text := terminal.text()
	if !strings.Contains(text, "diagnostic line 59") {
		t.Fatal(text)
	}
	if strings.Contains(text, "Retry launch") {
		t.Fatal(text)
	}
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Esc: %#v", action)
	}
	if !dialogsModesEqual(dashboard.mode, previous) {
		t.Fatalf("mode %#v, want %#v", dashboard.mode, previous)
	}
}

// A failed import used to report only on the footer, which cut the reason
// off and cleared on the next key press, so pressing Okay seemed to do
// nothing. The reason now stays in a dialog until dismissed.
func TestImportFailureShowsTheReasonUntilDismissed(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	previous := dialogsSnapshotMode(t, dashboard.mode)
	dashboard.ShowImportFailure("the project's Git repository has no remote")
	if notice, ok := dashboard.Notice(); !ok || notice != "The session import failed." {
		t.Fatalf("notice %q, %t", notice, ok)
	}
	terminal := newDialogsTerminal(90, 20)
	terminal.draw(dashboard)
	text := terminal.text()
	if !strings.Contains(text, "Import failed") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "has no remote") {
		t.Fatal(text)
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Enter: %#v", action)
	}
	if !dialogsModesEqual(dashboard.mode, previous) {
		t.Fatalf("mode %#v, want %#v", dashboard.mode, previous)
	}
}

func drawWebDialog(dialog *WebDialog, width, height int) []string {
	buffer := uv.NewBuffer(width, height)
	frame := chat.NewFrame(buffer)
	surfaces := chat.NewFrameSurfaces()
	renderWebDialog(frame, frame.Area(), dialog, &surfaces)
	return bufferLines(buffer)
}

func failedWebDashboard() *DashboardState {
	dashboard := dashboardWithSession(runningSession())
	dashboard.OpenWebDialog()
	dashboard.ApplyWebAccess(client.WebViewerAccessFailed{
		Address:      netip.MustParseAddrPort("127.0.0.1:37650"),
		Message:      "Port 37650 is already in use.",
		PortConflict: true,
	})
	return dashboard
}

func dialogsWebDialog(t *testing.T, dashboard *DashboardState) *WebDialog {
	t.Helper()
	mode, ok := dashboard.mode.(ModeWeb)
	if !ok {
		t.Fatalf("web dialog expected, got %T", dashboard.mode)
	}
	return mode.WebDialog
}

func activateWeb(t *testing.T, dashboard *DashboardState, control DialogControl) DashboardAction {
	t.Helper()
	dialog := dialogsWebDialog(t, dashboard).Clone()
	drawWebDialog(&dialog, 80, 24)
	dialog.form.Focus(control)
	return dashboard.handleWebEvent(key(tea.KeyEnter), dialog)
}

func TestWebRecoveryEntersLoadingImmediatelyAndDismissCancelsStatusPolling(t *testing.T) {
	dashboard := failedWebDashboard()
	if action := activateWeb(t, dashboard, DialogControlWebAnotherPort); !reflect.DeepEqual(action,
		DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryAnotherPort{}}) {
		t.Fatalf("Use another port: %#v", action)
	}
	dialog := dialogsWebDialog(t, dashboard)
	if !dialog.loading {
		t.Fatal("recovery must enter loading")
	}
	rendered := strings.Join(drawWebDialog(dialog, 80, 24), "\n")
	if !strings.Contains(rendered, "Starting web viewer") {
		t.Fatal(rendered)
	}
	if !strings.Contains(rendered, "× Web viewer") {
		t.Fatal(rendered)
	}
	if strings.Contains(rendered, "  Use another port  ") {
		t.Fatal(rendered)
	}
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionCancelWebAccess{}) {
		t.Fatalf("Esc: %#v", action)
	}
	dashboard.ApplyWebAccess(client.WebViewerAccessStarting{})
	if _, ok := dashboard.mode.(ModeWeb); ok {
		t.Fatal("late results must not reopen the dialog")
	}
}

func TestWebRetryAndInspectionDispatchRealActionsAndInspectionCanFailInPlace(t *testing.T) {
	dashboard := failedWebDashboard()
	if action := activateWeb(t, dashboard, DialogControlWebRetry); !reflect.DeepEqual(action,
		DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryRetry{}}) {
		t.Fatalf("Retry: %#v", action)
	}
	dashboard = failedWebDashboard()
	if action := activateWeb(t, dashboard, DialogControlWebInspect); !reflect.DeepEqual(action, DashboardActionInspectWebListener{}) {
		t.Fatalf("Inspect: %#v", action)
	}
	if !dialogsWebDialog(t, dashboard).inspecting {
		t.Fatal("inspection must start")
	}
	dashboard.ApplyWebListeners(nil, errors.New("Permission denied while inspecting listeners."))
	dialog := dialogsWebDialog(t, dashboard)
	if dialog.inspecting {
		t.Fatal("a failed inspection must end")
	}
	rendered := strings.Join(drawWebDialog(dialog, 80, 24), "\n")
	if !strings.Contains(rendered, "Permission denied") {
		t.Fatal(rendered)
	}
	if !strings.Contains(rendered, "  Use another port  ") {
		t.Fatal(rendered)
	}
}

func TestStoppingAWebListenerRequiresASeparateConfirmationWithCancelSelected(t *testing.T) {
	dashboard := failedWebDashboard()
	process := client.WebListenerProcess{
		Pid:        4242,
		Name:       "mj",
		Executable: "/opt/mj/bin/mj",
		StartedAt:  123,
	}
	dashboard.ApplyWebListeners([]client.WebListenerProcess{process}, nil)
	if action := activateWeb(t, dashboard, DialogControlWebStop); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Stop: %#v", action)
	}
	dialog := dialogsWebDialog(t, dashboard)
	if focused, ok := dialog.form.Focused(); !ok || focused != DialogControlWebCancelStop {
		t.Fatalf("focused %v, %t", focused, ok)
	}
	rendered := strings.Join(drawWebDialog(dialog, 80, 24), "\n")
	for _, wanted := range []string{"PID 4242", "/opt/mj/bin/mj", "  Stop and retry  "} {
		if !strings.Contains(rendered, wanted) {
			t.Fatalf("missing %q in\n%s", wanted, rendered)
		}
	}
	if action := activateWeb(t, dashboard, DialogControlWebCancelStop); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Cancel stop: %#v", action)
	}
	if dialogsWebDialog(t, dashboard).confirmStop != nil {
		t.Fatal("cancelling must drop the stop confirmation")
	}
	activateWeb(t, dashboard, DialogControlWebStop)
	if action := activateWeb(t, dashboard, DialogControlWebConfirmStop); !reflect.DeepEqual(action,
		DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryStopAndRetry{Process: process}}) {
		t.Fatalf("Confirm stop: %#v", action)
	}
}

func TestAnUnrelatedListenerHasNoEnabledStopAction(t *testing.T) {
	dashboard := failedWebDashboard()
	reason := "This is not an identified Mjolnir server."
	dashboard.ApplyWebListeners([]client.WebListenerProcess{{
		Pid:                4242,
		Name:               "other-server",
		Executable:         "/opt/other-server",
		StartedAt:          123,
		StopDisabledReason: &reason,
	}}, nil)
	rendered := drawWebDialog(dialogsWebDialog(t, dashboard), 80, 24)
	row := slices.IndexFunc(rendered, func(line string) bool { return strings.Contains(line, "  Stop server…  ") })
	if row < 0 {
		t.Fatalf("no stop button:\n%s", strings.Join(rendered, "\n"))
	}
	// Rust's str::find is a byte offset.
	column := strings.Index(rendered[row], "  Stop server…  ")
	for _, kind := range []tea.MouseMsg{dialogsLeftDown, dialogsLeftUp} {
		dialog := dialogsWebDialog(t, dashboard).Clone()
		if action := dashboard.handleWebEvent(mouseAt(kind, uv.Pos(column+2, row)), dialog); !reflect.DeepEqual(action, DashboardActionNone{}) {
			t.Fatalf("click: %#v", action)
		}
	}
	if dialogsWebDialog(t, dashboard).confirmStop != nil {
		t.Fatal("a disabled stop must not ask for confirmation")
	}
}

// Launch finding R3-11 (with J-24): the container editor named the session
// by its 32-hex id where the row and every other dialog use its title, and
// drew its access choice with two dropdown glyphs ("ro · read-only ▾ ▾").
// Hard-won: b313aacd: The header uses the session title instead of its id and the mount access row contains one dropdown glyph.
func TestTheContainerEditorNamesTheSessionAndDrawsOneDropdownGlyph(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	openContainerEditor(t, dashboard)
	shown := strings.Join(drawn(dashboard, 120, 40), "\n")
	if !strings.Contains(shown, "Session: ACP pretty name") {
		t.Fatal(shown)
	}
	if strings.Contains(shown, "Session: session-1") {
		t.Fatal(shown)
	}
	var access string
	for _, line := range strings.Split(shown, "\n") {
		if strings.Contains(line, "Access:") {
			access = line
			break
		}
	}
	if access == "" {
		t.Fatalf("no access row:\n%s", shown)
	}
	if count := strings.Count(access, chat.ComboBoxGlyph); count != 1 {
		t.Fatalf("%d dropdown glyphs: %s", count, access)
	}
}

func dashboardWithContainerSession() *DashboardState {
	session := runningSession()
	session.AdditionalMounts = []core.AdditionalMount{{
		Source:      "/srv/data",
		Destination: "/mnt/data",
		Access:      core.MountAccessCow,
	}}
	dashboard := dashboardWithSession(session)
	dashboard.state.Mut().MountHistory.Insert("local", []string{"/srv/models"})
	return dashboard
}

func containerEditor(t *testing.T, dashboard *DashboardState) *ContainerEditor {
	t.Helper()
	mode, ok := dashboard.mode.(ModeEditContainer)
	if !ok {
		t.Fatalf("expected the container editor, got %T", dashboard.mode)
	}
	return mode.ContainerEditor
}

// throughThePalette reaches a session command the way the user does now: the
// palette chord, type enough of the name to pick it out, Enter. The session
// edit dialog these fixtures used to press `e` for no longer exists.
func throughThePalette(t *testing.T, dashboard *DashboardState, query string) DashboardAction {
	t.Helper()
	openPalette(dashboard)
	if _, ok := dashboard.mode.(ModePalette); !ok {
		t.Fatalf("the palette chord opens the palette, got %T", dashboard.mode)
	}
	for _, character := range query {
		dashboard.HandleKey(key(character))
	}
	return dashboard.HandleKey(key(tea.KeyEnter))
}

func openContainerEditor(t *testing.T, dashboard *DashboardState) {
	t.Helper()
	load := throughThePalette(t, dashboard, "container").(DashboardActionLoadContainerHistory)
	dashboard.ContainerHistoryLoaded(load.LoadID, dashboard.state.Get().MountHistory, nil)
	if _, ok := dashboard.mode.(ModeEditContainer); !ok {
		t.Fatalf("expected the container editor, got %T", dashboard.mode)
	}
}

func TestContainerEditorEditsAListedMountInPlace(t *testing.T) {
	dashboard := dashboardWithContainerSession()
	openContainerEditor(t, dashboard)

	// A new directory starts read-only; the combobox moves it to
	// copy-on-write.
	for containerEditor(t, dashboard).focused() != ContainerEditFocusSource {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	for _, character := range "/nfs/share" {
		dashboard.HandleKey(key(character))
	}
	dashboard.HandleKey(key(tea.KeyTab))
	dashboard.HandleKey(key(tea.KeyTab))
	if focused := containerEditor(t, dashboard).focused(); focused != ContainerEditFocusAccess {
		t.Fatalf("focused %v", focused)
	}
	if access := containerEditor(t, dashboard).access; access != core.MountAccessRo {
		t.Fatalf("access %v", access)
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if !containerEditor(t, dashboard).accessCombo.IsOpen(ContainerEditFocusAccess) {
		t.Fatal("Enter opens the access combobox")
	}
	dashboard.HandleKey(key(tea.KeyDown))
	dashboard.HandleKey(key(tea.KeyEnter))
	if access := containerEditor(t, dashboard).access; access != core.MountAccessCow {
		t.Fatalf("access %v", access)
	}
	for containerEditor(t, dashboard).focused() != ContainerEditFocusSource {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if mounts := len(containerEditor(t, dashboard).mounts); mounts != 2 {
		t.Fatalf("%d mounts", mounts)
	}

	// Space on a listed row loads that attachment into the editor fields,
	// where the combobox is the only way to change its access mode.
	for containerEditor(t, dashboard).focused() != ContainerEditFocusMounts {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	dashboard.HandleKey(key(tea.KeyUp))
	if index := containerEditor(t, dashboard).mountIndex; index != 0 {
		t.Fatalf("mount index %d", index)
	}
	dashboard.HandleKey(key(' '))
	editor := containerEditor(t, dashboard)
	if editor.focused() != ContainerEditFocusSource {
		t.Fatalf("focused %v", editor.focused())
	}
	if editor.source.Value() != "/srv/data" || editor.destination.Value() != "/mnt/data" {
		t.Fatalf("source %q, destination %q", editor.source.Value(), editor.destination.Value())
	}
	if editor.access != core.MountAccessCow {
		t.Fatalf("access %v", editor.access)
	}
	if editor.editingMount == nil || *editor.editingMount != 0 {
		t.Fatalf("editing mount %v", editor.editingMount)
	}

	for containerEditor(t, dashboard).focused() != ContainerEditFocusAccess {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	dashboard.HandleKey(key(tea.KeyDown))
	dashboard.HandleKey(key(tea.KeyEnter))
	if access := containerEditor(t, dashboard).access; access != core.MountAccessRw {
		t.Fatalf("access %v", access)
	}

	// Accepting the edited entry replaces the row it came from instead of
	// attaching the same directory twice.
	for containerEditor(t, dashboard).focused() != ContainerEditFocusSource {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if editing := containerEditor(t, dashboard).editingMount; editing != nil {
		t.Fatalf("editing mount %d", *editing)
	}
	if source := containerEditor(t, dashboard).source.Value(); strings.TrimSpace(source) != "" {
		t.Fatalf("source %q", source)
	}

	for containerEditor(t, dashboard).focused() != ContainerEditFocusSave {
		dashboard.HandleKey(key(tea.KeyTab))
	}
	want := DashboardActionSaveContainerSettings{
		SaveID:    1,
		SessionID: "session-1",
		AdditionalMounts: []core.AdditionalMount{
			{Source: "/srv/data", Destination: "/mnt/data", Access: core.MountAccessRw},
			{Source: "/nfs/share", Destination: "/mnt/share", Access: core.MountAccessCow},
		},
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, want) {
		t.Fatalf("Save: %#v", action)
	}
}

func TestFocusedTextFieldsOwnReadlineKeysAndControlCCancels(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.beginRename()
	for _, character := range " alpha beta" {
		dashboard.HandleKey(key(character))
	}

	if action := dashboard.HandleKey(dialogsControlKey('w')); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Ctrl-W: %#v", action)
	}
	mode, ok := dashboard.mode.(ModeRename)
	if !ok {
		t.Fatalf("expected rename editor, got %T", dashboard.mode)
	}
	if title := mode.title.Value(); !strings.HasSuffix(title, "alpha ") {
		t.Fatalf("title %q", title)
	}

	if action := dashboard.HandleKey(dialogsControlKey('c')); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Ctrl-C: %#v", action)
	}
	if !dashboard.dialogConfirmationOpen() {
		t.Fatal("Ctrl-C asks before discarding the draft")
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	if dashboard.dialogConfirmationOpen() {
		t.Fatal("Enter keeps editing")
	}
	if focus := renameFocus(t, dashboard); focus != DialogControlField {
		t.Fatalf("focus %v", focus)
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	dashboard.HandleKey(key(tea.KeyRight))
	dashboard.HandleKey(key(tea.KeyEnter))
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
}

func renameFocus(t *testing.T, dashboard *DashboardState) DialogControl {
	t.Helper()
	mode, ok := dashboard.mode.(ModeRename)
	if !ok {
		t.Fatalf("expected rename editor, got %T", dashboard.mode)
	}
	focused, ok := mode.form.Focused()
	if !ok {
		t.Fatal("unexpected rename focus: None")
	}
	switch focused {
	case DialogControlField, DialogControlCancel, DialogControlSave:
		return focused
	default:
	}
	t.Fatalf("unexpected rename focus: %v", focused)
	return 0
}

func dialogsImportBundleFocused(dashboard *DashboardState, control DialogControl) bool {
	mode, ok := dashboard.mode.(ModeConfirmImportBundle)
	if !ok {
		return false
	}
	focused, ok := mode.form.Focused()
	return ok && focused == control
}

func TestImportSafetyKeepsManagedCheckoutChoiceWithoutFileInclusionToggle(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowImportProgress("Chosen session")
	dashboard.ShowImportBundleConfirmation(
		[]string{"/work/repo — 1 tracked change · 222561 untracked paths"},
		nil,
		nil,
		nil,
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: false},
		"/work/repo",
	)
	terminal := newDialogsTerminal(120, 30)
	terminal.draw(dashboard)
	rendered := terminal.text()
	for _, wanted := range []string{
		"☐ Create isolated checkout",
		"Checked creates a clean, separate checkout.",
		"These checkouts have uncommitted changes:",
		" Cancel ",
		" Continue ",
	} {
		if !strings.Contains(rendered, wanted) {
			t.Fatalf("missing %q", wanted)
		}
	}
	create := false
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionConfirmImportBundle{
		ProjectRoot:           "/work/repo",
		CreateManagedWorktree: &create,
		Accepted:              true,
	}) {
		t.Fatalf("Enter: %#v", action)
	}

	dashboard.ShowImportProgress("Chosen session")
	dashboard.ShowImportBundleConfirmation(
		nil,
		nil,
		nil,
		nil,
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: false},
		"/work/repo",
	)
	terminal.draw(dashboard)
	for range 3 {
		if dialogsImportBundleFocused(dashboard, DialogControlImportManagedWorktree) {
			break
		}
		dashboard.HandleKey(key(tea.KeyTab))
	}
	if !dialogsImportBundleFocused(dashboard, DialogControlImportManagedWorktree) {
		t.Fatal("Tab reaches the managed checkout choice")
	}
	dashboard.HandleKey(key(' '))
	for range 3 {
		if dialogsImportBundleFocused(dashboard, DialogControlImportContinue) {
			break
		}
		dashboard.HandleKey(key(tea.KeyTab))
	}
	if !dialogsImportBundleFocused(dashboard, DialogControlImportContinue) {
		t.Fatal("Tab reaches Continue")
	}
	create = true
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionConfirmImportBundle{
		ProjectRoot:           "/work/repo",
		CreateManagedWorktree: &create,
		Accepted:              true,
	}) {
		t.Fatalf("Enter: %#v", action)
	}
}

func TestImportingSessionRendersUnknownThenKnownProgressAndIgnoresNavigation(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowImportProgress("Chosen session")
	if action := dashboard.HandleKey(key(tea.KeyDown)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Down: %#v", action)
	}
	terminal := newDialogsTerminal(100, 24)
	terminal.draw(dashboard)
	if rendered := terminal.text(); !strings.Contains(rendered, "Importing session · progress 1/?") {
		t.Fatal(rendered)
	}

	total := 4
	dashboard.UpdateImportProgress(2, &total, "Native session parsed.")
	terminal.draw(dashboard)
	rendered := terminal.text()
	if !strings.Contains(rendered, "Importing session · progress 2/4") {
		t.Fatal(rendered)
	}
	if !strings.Contains(rendered, "Native session parsed.") {
		t.Fatal(rendered)
	}

	mode, ok := dashboard.mode.(ModeImporting)
	if !ok {
		t.Fatalf("expected import progress, got %T", dashboard.mode)
	}
	mode.lastUpdated = time.Now().Add(-importStallWarningAfter)
	terminal.draw(dashboard)
	if rendered := terminal.text(); !strings.Contains(rendered, "filesystem may be stalled") {
		t.Fatal(rendered)
	}
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Esc: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeConfirm); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	if action := dashboard.HandleKey(key(tea.KeyRight)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Right: %#v", action)
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionCancelImport{}) {
		t.Fatalf("Enter: %#v", action)
	}
}

func TestDeletingASessionKeepsItsBranchUnlessAsked(t *testing.T) {
	dashboard := dashboardWithSession(legacyManagedSession(runningSession()))
	dashboard.FocusSessions()
	dashboard.DispatchCommand(CommandIdDestroySession)
	mode, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("delete confirmation, got %T", dashboard.mode)
	}
	if buttons := confirmationButtons(mode.confirmation); !slices.Equal(buttons, []string{"Cancel", "Destroy session"}) {
		t.Fatalf("buttons %q", buttons)
	}
	if action := dashboard.HandleKey(key('c')); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("c: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	dashboard.DispatchCommand(CommandIdDestroySession)
	if action := dashboard.HandleKey(key('d')); !reflect.DeepEqual(action, DashboardActionForceDestroy{SessionID: "session-1"}) {
		t.Fatalf("d: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
}

// Hard-won: #3182: the retry dialog let users delete their only copy without a warning.
func TestFailedSuspensionOffersRetryAndSuspendWithoutCheckpoint(t *testing.T) {
	session := stoppedSession()
	session.State = core.SessionStateRunning
	dashboard := dashboardWithSession(session)
	dashboard.ShowCloseFailure("session-1", "archive unavailable")
	mode, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("confirmation, got %T", dashboard.mode)
	}
	if buttons := confirmationButtons(mode.confirmation); !slices.Equal(buttons,
		[]string{"Cancel", "Retry suspension", "Suspend without checkpoint…"}) {
		t.Fatalf("buttons %q", buttons)
	}
	dashboard.HandleKey(key(tea.KeyRight))
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionSuspend{
		SessionID: "session-1",
		Consent:   core.SuspendConsent{},
	}) {
		t.Fatalf("Retry: %#v", action)
	}
	dashboard.ShowCloseFailure("session-1", "archive unavailable")
	dashboard.HandleKey(key(tea.KeyRight))
	dashboard.HandleKey(key(tea.KeyRight))
	if screen := strings.Join(drawn(dashboard, 70, 24), "\n"); !strings.Contains(screen, "is lost forever.") {
		t.Fatalf("missing warning before discard:\n%s", screen)
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionSuspend{
		SessionID: "session-1",
		Consent: core.SuspendConsent{
			WithoutCheckpoint:   true,
			ConfirmNoCheckpoint: true,
		},
	}) {
		t.Fatalf("Suspend without checkpoint: %#v", action)
	}
}

func TestButtonConfirmationsKeepTheirButtonRowVisible(t *testing.T) {
	confirmations := []Confirmation{
		ConfirmationDestroyStopped{SessionID: "session-1"},
		ConfirmationCloseFailed{SessionID: "session-1", Error: "archive unavailable"},
		ConfirmationForceDestroy{SessionID: "session-1"},
	}
	for _, confirmation := range confirmations {
		for _, size := range [][2]int{{120, 30}, {100, 24}, {80, 22}} {
			dashboard := dashboardWithSession(stoppedSession())
			dialog := newConfirmDialog(confirmation)
			dashboard.mode = ModeConfirm{&dialog}
			terminal := newDialogsTerminal(size[0], size[1])
			terminal.draw(dashboard)
			rendered := strings.Join(bufferLines(terminal.buffer), "\n")
			for _, label := range confirmationButtons(confirmation) {
				if !strings.Contains(rendered, " "+label+" ") {
					t.Fatalf("%#v at %dx%d hides %s", confirmation, size[0], size[1], label)
				}
			}
		}
	}
}

func TestDestroyStoppedConfirmationDestroysFromItsPrimaryButton(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	openResumeDialog(dashboard, 1, nil)
	focusResumeHelRows(dashboard)
	dashboard.HandleKey(key(tea.KeyDelete))
	mode, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("expected destroy confirmation, got %T", dashboard.mode)
	}
	if buttons := confirmationButtons(mode.confirmation); !slices.Equal(buttons, []string{"Cancel", "Destroy session"}) {
		t.Fatalf("buttons %q", buttons)
	}
	if focused, ok := mode.form.Focused(); !ok || focused != DialogControlConfirmButton(0) {
		t.Fatalf("focused %v, %t", focused, ok)
	}
	dashboard.HandleKey(key(tea.KeyRight))
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionDestroyStopped{SessionID: "session-1"}) {
		t.Fatalf("Destroy: %#v", action)
	}
	// Destroying from the dialog leaves the user in the dialog.
	if _, ok := dashboard.mode.(ModeResumeDialog); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
}

func appendDialogRender(output *strings.Builder, label string, width, height int, lines []string) {
	if output.Len() > 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (%dx%d) ===\n", label, width, height)
	output.WriteString(strings.Join(lines, "\n"))
	output.WriteByte('\n')
}

func clickDialogLabel(dashboard *DashboardState, lines []string, label string) DashboardAction {
	position := point(lines, label)
	var action DashboardAction = DashboardActionNone{}
	for _, kind := range []tea.MouseMsg{dialogsLeftDown, dialogsLeftUp} {
		action = dashboard.HandleMouse(mouseAt(kind, position))
	}
	return action
}

// normalizeNoticeLogAges replaces the renderer's relative age with a
// same-width marker so the golden pins the complete modal without pinning
// wall time.
func normalizeNoticeLogAges(lines []string) {
	for index, line := range lines {
		ago := strings.Index(line, " ago ")
		if ago < 0 {
			continue
		}
		tokenStart := strings.LastIndex(line[:ago], " ") + 1
		lines[index] = line[:tokenStart] + strings.Repeat("?", ago-tokenStart) + line[ago:]
	}
}

func TestGoldenDashboardDialogs(t *testing.T) {
	var output strings.Builder

	for _, disposition := range []core.RecoveryHold{core.RecoveryHoldHeldUpgrade, core.RecoveryHoldCommittedUpgrade} {
		dashboard := recoveryHoldDashboard(disposition)
		dashboard.HandleKey(key(tea.KeyEnter))
		appendDialogRender(&output, "container upgrade "+string(disposition), 100, 28, drawn(dashboard, 100, 28))
	}

	{
		dashboard := dashboardWithSession(runningSession())
		dashboard.ShowCloseFailure("session-1", "archive unavailable")
		lines := drawn(dashboard, 100, 28)
		appendDialogRender(&output, "close failure", 100, 28, lines)
		action := dashboard.HandleKey(key('r'))
		if !reflect.DeepEqual(action, DashboardActionSuspend{SessionID: "session-1", Consent: core.SuspendConsent{}}) {
			t.Fatalf("r: %#v", action)
		}
		fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	}

	untracked := make([]core.UntrackedPath, 0, 7)
	for index := 1; index <= 7; index++ {
		untracked = append(untracked, core.UntrackedPath{
			Checkout: core.DefaultCheckoutKey(),
			Path:     fmt.Sprintf("scratch-%d.txt", index),
		})
	}
	for _, preflight := range []struct {
		label     string
		preflight core.SuspendPreflight
	}{
		{"suspend dialog with untracked files", core.SuspendPreflight{SessionID: "session-1", Untracked: untracked}},
		{"suspend dialog with keep directories", core.SuspendPreflight{SessionID: "session-1", KeepDirs: []core.KeepDir{{SessionID: "session-1", Title: "This session", Path: "/repo/.mj/keep/session-1"}, {SessionID: "review", Title: "Review changes", Path: "/repo/.mj/keep/review"}}}},
		{"suspend dialog with in-progress operation", core.SuspendPreflight{
			SessionID: "session-1",
			Operations: []core.GitOperation{{
				Checkout: core.DefaultCheckoutKey(),
				Kind:     core.GitOperationKindRebase,
			}},
		}},
		// A raw checkout keeps its Git operation. The dialog must say so, not that it is aborted.
		{"suspend dialog with raw checkout", core.SuspendPreflight{
			SessionID: "session-1", Raw: true, Untracked: untracked,
			Operations: []core.GitOperation{{Checkout: core.DefaultCheckoutKey(), Kind: core.GitOperationKindRebase}},
		}},
		{"suspend dialog with blockers", core.SuspendPreflight{
			SessionID: "session-1",
			Blockers: []core.SuspendBlocker{{
				Kind: "hidden_tracked_edits",
				Paths: func() []string {
					paths := []string{"a\x1b[2Jb\r\n\t\u009b\u202e", "notes  draft.txt"}
					for i := 3; i <= 7; i++ {
						paths = append(paths, fmt.Sprintf("linked/file-%d.txt", i))
					}
					return paths
				}(),
				Remedy: "Clear index flags for a\x1b[2Jb\r\n\t\u009b\u202e",
			}},
		}},
		// Hard-won: #1679: backend-only warnings showed Continue anyway without a reason.
		{"suspend dialog with backend-only warnings", core.SuspendPreflight{
			SessionID:             "session-1",
			ChildrenNotHandedBack: []string{"native-child"},
			Interrupting:          true,
		}},
	} {
		dashboard := dashboardWithSession(runningSession())
		requestID := uint64(1)
		dialog := newConfirmDialog(ConfirmationSuspendSession{
			SessionID:           "session-1",
			RequestID:           requestID,
			ChildWarningTitles:  []string{},
			Preflight:           nil,
			ViewingAllUntracked: false,
			ResolvingBlockers:   false,
			CanPrompt:           true,
		})
		dashboard.mode = ModeConfirm{&dialog}
		action := dashboard.ApplySuspendPreflight(requestID, preflight.preflight)
		if len(preflight.preflight.KeepDirs) > 0 {
			appendDialogRender(&output, preflight.label, 80, 24, drawn(dashboard, 80, 24))
			dashboard.HandleKey(key(tea.KeyTab))
			request := dashboard.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep)
			total := uint64(164)
			entries := make([]wiretypes.ListedEntry, 30)
			for i := range entries {
				entries[i] = wiretypes.ListedEntry{Name: fmt.Sprintf("report-%d.log", i), Kind: wiretypes.ListedKindFile, Size: 12345, Modified: optionalText("2026-12-23T13:00:00Z")}
			}
			entries[26] = wiretypes.ListedEntry{Name: "evidence", Kind: wiretypes.ListedKindDirectory, Modified: optionalText("2026-12-23T13:00:00Z")}
			entries[28].Name = "ログ\n2026-12-23-long-build-report.log"
			dashboard.ApplyKeepListing(request, wiretypes.SessionListing{Entries: entries, Total: &total}, nil)
			drawn(dashboard, 80, 24)
			dashboard.HandleKey(key(tea.KeyEnd))
			// Also a terminal with room to spare, and one too short for the list.
			for _, size := range [][2]int{{80, 24}, {100, 36}, {80, 9}} {
				appendDialogRender(&output, preflight.label+", one open", size[0], size[1], drawn(dashboard, size[0], size[1]))
			}
			// All of the text must stay in reach when the list is not there.
			for page := range 5 {
				dashboard.HandleKey(key(tea.KeyPgDown))
				appendDialogRender(&output, fmt.Sprintf("%s, page %d", preflight.label, page+2), 80, 9, drawn(dashboard, 80, 9))
			}
			continue
		}
		if !reflect.DeepEqual(action, DashboardAction(DashboardActionNone{})) {
			t.Fatalf("%s: action %#v, want None", preflight.label, action)
		}
		lines := drawn(dashboard, 100, 28)
		appendDialogRender(&output, preflight.label, 100, 28, lines)
		if preflight.label == "suspend dialog with raw checkout" {
			dashboard.HandleKey(key('v'))
			appendDialogRender(&output, "raw checkout files expanded", 100, 28, drawn(dashboard, 100, 28))
			action := dashboard.HandleKey(key('s'))
			if !reflect.DeepEqual(action, DashboardAction(DashboardActionSuspend{SessionID: "session-1", Consent: core.SuspendConsent{}})) {
				t.Fatalf("%#v", action)
			}
		}
		if preflight.label == "suspend dialog with blockers" {
			dashboard.HandleKey(key('v'))
			lines := drawn(dashboard, 100, 28)
			appendDialogRender(&output, "suspend blockers expanded", 100, 28, lines)
			confirm, ok := dashboard.mode.(ModeConfirm)
			if !ok {
				t.Fatal("confirmation")
			}
			history := slices.Index(confirmationButtons(confirm.confirmation), "Suspend (history only)…")
			if history < 0 {
				t.Fatalf("%q", confirmationButtons(confirm.confirmation))
			}
			dashboard.activateConfirmationButton(confirm.confirmation, history)
			appendDialogRender(&output, "history-only external worktree warning", 100, 28, drawn(dashboard, 100, 28))
			confirm, ok = dashboard.mode.(ModeConfirm)
			if !ok {
				t.Fatal("confirmation")
			}
			dashboard.activateConfirmationButton(confirm.confirmation, 0)
			prompt, ok := dashboard.HandleKey(key('a')).(DashboardActionPromptSession)
			if !ok || !strings.Contains(prompt.Text, "linked/file-7.txt") || !strings.Contains(prompt.Text, "Clear index flags") {
				t.Fatalf("%#v", prompt)
			}
		}
	}

	targets := dashboardWithSession(runningSession())
	targets.CycleFocus(false)
	targets.CycleFocus(false)
	targets.CycleFocus(false)
	action := targets.HandleKey(key('e'))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	lines := drawn(targets, 120, 34)
	appendDialogRender(&output, "target actions", 120, 34, lines)
	action = clickDialogLabel(targets, lines, "Test")
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	// Rename waits for the test, as Settings and Test do, so the result still
	// finds the dialog that started it.
	lines = drawn(targets, 120, 34)
	appendDialogRender(&output, "target test running", 120, 34, lines)
	action = clickDialogLabel(targets, lines, "Rename")
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	targets.ApplyTargetTest(targets.targetTestRun, nil, nil)
	lines = drawn(targets, 120, 34)
	appendDialogRender(&output, "target test result", 120, 34, lines)

	clickDialogLabel(targets, lines, "Rename")
	lines = drawn(targets, 120, 34)
	appendDialogRender(&output, "target ID editor", 120, 34, lines)
	targets.HandleKey(key(tea.KeyEnd))
	for _, character := range []rune{'-', 'v', '2'} {
		targets.HandleKey(key(character))
	}
	lines = drawn(targets, 120, 34)
	appendDialogRender(&output, "edited target ID", 120, 34, lines)
	action = targets.HandleKey(key(tea.KeyEnter))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))

	action = targets.HandleKey(key('e'))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	lines = drawn(targets, 120, 34)
	clickDialogLabel(targets, lines, "Rename")
	action = targets.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	appendDialogRender(
		&output,
		"cancelled target ID editor returns to actions",
		120,
		34,
		drawn(targets, 120, 34),
	)

	changed := dashboardWithSession(runningSession())
	changed.FocusSessions()
	action = chord(changed, CommandIdChangedFiles)
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	appendDialogRender(
		&output,
		"changed files while the checkout probe is pending",
		100,
		24,
		drawn(changed, 100, 24),
	)
	var numstat, porcelain strings.Builder
	for index := range 36 {
		fmt.Fprintf(&numstat, "%d\t%d\tsrc/module-%02d.rs\x00", index+1, index, index)
		fmt.Fprintf(&porcelain, " M src/module-%02d.rs\x00", index)
	}
	changed.SetGitStatus("session-1", client.DaemonOk(core.ParseGitStatus(
		"/workspace/project",
		"## feature/dialogs...origin/dialogs [ahead 3, behind 1]\x00"+porcelain.String(),
		numstat.String(),
	)))
	lines = drawn(changed, 100, 24)
	appendDialogRender(&output, "changed files first page", 100, 24, lines)
	changed.HandleKey(key(tea.KeyPgDown))
	appendDialogRender(
		&output,
		"changed files after paging down",
		100,
		24,
		drawn(changed, 100, 24),
	)
	action = changed.HandleKey(key('r'))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	action = changed.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	appendDialogRender(
		&output,
		"dashboard after closing changed files",
		100,
		24,
		drawn(changed, 100, 24),
	)

	notices := dashboardWithSession(runningSession())
	for index := range 12 {
		notices.SetFailureNotice(fmt.Sprintf(
			"Build step %02d failed: the remote worker could not start its checkout or load the requested profile",
			index,
		))
	}
	openPalette(notices)
	for _, character := range "Recent messages" {
		notices.HandleKey(key(character))
	}
	appendDialogRender(
		&output,
		"command palette search for recent messages",
		100,
		28,
		drawn(notices, 100, 28),
	)
	action = notices.HandleKey(key(tea.KeyEnter))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	lines = drawn(notices, 100, 28)
	normalizeNoticeLogAges(lines)
	appendDialogRender(&output, "recent messages", 100, 28, lines)
	notices.HandleKey(key(tea.KeyPgDown))
	lines = drawn(notices, 100, 28)
	normalizeNoticeLogAges(lines)
	appendDialogRender(&output, "recent messages after paging down", 100, 28, lines)
	notices.HandleKey(key(tea.KeyHome))
	action = notices.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))

	cpu := dashboardWithSession(runningSession())
	sessionCPU := core.NewSnapshotMap[string, wiretypes.SessionCpuView]()
	sessionCPU.Insert("session-1", wiretypes.SessionCpuView{
		State: wiretypes.SessionCpuViewMeasured,
		Usage: core.SessionCpuUsage{
			RecentPermille:    230,
			HourlyPermille:    180,
			HourlyCoveredSecs: 3600,
			OnlineCpus:        8,
			Scope:             core.CpuSampleScopeProcessTree,
		},
	})
	for index := 2; index <= 18; index++ {
		id := fmt.Sprintf("session-%02d", index)
		session := runningSession()
		session.ID = id
		session.Title = fmt.Sprintf("CPU session %02d", index)
		session.ACPSessionTitle = nil
		cpu.state.Mut().Sessions.Insert(id, session)
		sessionCPU.Insert(id, wiretypes.SessionCpuView{
			State: wiretypes.SessionCpuViewMeasured,
			Usage: core.SessionCpuUsage{
				RecentPermille:    uint16(100 + index),
				HourlyPermille:    uint16(80 + index),
				HourlyCoveredSecs: 3600,
				OnlineCpus:        8,
				Scope:             core.CpuSampleScopeProcessTree,
			},
		})
	}
	publishFixtureVerdicts(cpu)
	cpu.SetSessionCPU(sessionCPU)
	openPalette(cpu)
	for _, character := range "CPU by session" {
		cpu.HandleKey(key(character))
	}
	appendDialogRender(
		&output,
		"command palette search for CPU by session",
		120,
		36,
		drawn(cpu, 120, 36),
	)
	action = cpu.HandleKey(key(tea.KeyEnter))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	appendDialogRender(&output, "CPU by session", 120, 36, drawn(cpu, 120, 36))
	cpu.HandleKey(key(tea.KeyPgDown))
	appendDialogRender(&output, "CPU by session after paging down", 120, 36, drawn(cpu, 120, 36))
	action = cpu.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))

	// Extend the full dialog golden through the Profiles menu and real
	// controls.
	usage := dashboardWithSession(runningSession())
	usage.beginSupportPaneMenu(SupportPaneQuota)
	appendDialogRender(&output, "Profiles menu with usage report", 120, 36, drawn(usage, 120, 36))
	usage.HandleKey(key('3'))
	appendDialogRender(&output, "Usage Dashboard loading", 120, 36, drawn(usage, 120, 36))
	first, query, ok := usage.SessionUsageRequest()
	if !ok {
		t.Fatal("the usage report asks for its rows")
	}
	if !reflect.DeepEqual(query, core.SessionUsageQuery{}) {
		t.Fatalf("query %#v", query)
	}
	model := func(name string) *string { return &name }
	deepseekFlash := core.ModelUsageEstimate{
		Model:           model("deepseek-flash"),
		UnreportedTurns: 2,
		CostUsdTicks:    core.KnownCost(0),
	}
	report := core.SessionUsageReport{
		Profiles: []string{"claude", "codex"},
		ProfileProviders: map[string]string{
			"claude":      "Anthropic",
			"claude-idle": "Anthropic",
			"codex":       "OpenAI",
		},
		CostUsdTicks: core.CostUsdTicks{Unknown: true},
		Sessions: []core.SessionUsageEstimate{
			{
				SessionID:    "session-2",
				Title:        "Write release notes",
				Profile:      "claude",
				CostUsdTicks: core.KnownCost(82_000_000_000),
				Models: []core.ModelUsageEstimate{
					{Model: model("claude-opus-5-5"), CostUsdTicks: core.KnownCost(62_000_000_000)},
					{
						Model: model("gpt-6.1-sol"),
						Totals: map[string]core.UsageCounterTotal{
							"total_tokens": {Tokens: 1_100_000, ReportedTurns: 1},
						},
						UnreportedTurns: 1,
						CostUsdTicks:    core.KnownCost(20_000_000_000),
					},
				},
				Coverage: core.UsageCoverage{RecordedTurns: 5, FullTurnReports: 3, MissingReports: 2},
			},
			{
				SessionID:     "session-1",
				Title:         "Investigate recovery",
				Profile:       "codex",
				SubagentCount: 2,
				CostUsdTicks:  core.CostUsdTicks{Unknown: true},
				Models: []core.ModelUsageEstimate{
					{Model: model("gpt-6.1-sol"), CostUsdTicks: core.KnownCost(30_000_000_000)},
					{Model: model("gpt-6.1-terra"), CostUsdTicks: core.KnownCost(10_000_000_000)},
					{Model: model("claude-opus-5-5"), CostUsdTicks: core.KnownCost(71_000_000_000)},
					{Model: model("gpt-6-luna"), CostUsdTicks: core.KnownCost(1_050_000_000)},
					{Model: model("custom-model"), CostUsdTicks: core.CostUsdTicks{Unknown: true}},
					deepseekFlash,
				},
				Coverage: core.UsageCoverage{RecordedTurns: 6, FullTurnReports: 4, MissingReports: 2},
			},
		},
	}
	roleModel := func(role core.UsageAgentRole, model core.ModelUsageEstimate) core.AgentUsageEstimate {
		return core.AgentUsageEstimate{Role: role, CostUsdTicks: model.CostUsdTicks, Models: []core.ModelUsageEstimate{model}}
	}
	codexModels := report.Sessions[1].Models
	splitSol := func(cost uint64) core.ModelUsageEstimate {
		split := codexModels[0]
		split.CostUsdTicks = core.KnownCost(cost)
		return split
	}
	report.AgentUsage = []core.AgentUsageEstimate{
		{
			Role:         core.UsageAgentRolePrimary,
			Models:       []core.ModelUsageEstimate{report.Sessions[0].Models[0], report.Sessions[0].Models[1], codexModels[1]},
			CostUsdTicks: core.KnownCost(1_234_598_000_000_000),
		},
		roleModel(core.UsageAgentRoleOrchestrator, splitSol(20_000_000_000)),
		{
			Role:         core.UsageAgentRoleSubtle,
			Models:       []core.ModelUsageEstimate{splitSol(15_000_000_000), deepseekFlash},
			CostUsdTicks: core.KnownCost(15_000_000_000),
		},
		roleModel(core.UsageAgentRoleStraightforward, splitSol(10_000_000_000)),
		roleModel(core.UsageAgentRoleOracle, splitSol(5_000_000_000)),
		roleModel(core.UsageAgentRoleReviewer, codexModels[2]),
		roleModel(core.UsageAgentRoleSubagent, codexModels[3]),
		roleModel(core.UsageAgentRoleUnclassifiedSubagent, codexModels[4]),
	}
	report.AgentUsage[0].Models[0].CostUsdTicks = core.KnownCost(1_234_568_000_000_000)
	claudeName, codexName := "claude", "codex"
	u64 := func(value uint64) *uint64 { return &value }
	u32 := func(value uint32) *uint32 { return &value }
	report.ProfileUsage = []core.ProfileUsageEstimate{
		{Profile: &claudeName, CostUsdTicks: core.KnownCost(82_000_000_000), Coverage: report.Sessions[0].Coverage},
		{Profile: &codexName, CostUsdTicks: core.CostUsdTicks{Unknown: true}},
	}
	report.QuotaUsage = []core.ProfileQuotaUsage{
		{Profile: "claude", ConsumedBasisPoints: u64(1000), CoveredSeconds: u64(86_400), Partial: false, MonthlyPriceUsd: u32(200)},
		{Profile: "claude-idle", ConsumedBasisPoints: u64(0), CoveredSeconds: u64(86_400), Partial: false, MonthlyPriceUsd: u32(100)},
		{Profile: "codex", ConsumedBasisPoints: u64(2000), CoveredSeconds: u64(86_400), Partial: false, MonthlyPriceUsd: u32(200)},
	}
	// usageReportCopy is report.clone(): the per-profile lists are its own.
	usageReportCopy := func(report core.SessionUsageReport) core.SessionUsageReport {
		report.ProfileUsage = slices.Clone(report.ProfileUsage)
		report.QuotaUsage = slices.Clone(report.QuotaUsage)
		report.ProfileProviders = maps.Clone(report.ProfileProviders)
		return report
	}
	// Dollars per hour; the 20th bar also ran a model with no known rate,
	// and the 14th ran only such models.
	hourDollars := []uint64{0, 0, 3, 8, 5, 0, 0, 12, 30, 22, 18, 9, 4, 0, 0, 0, 6, 14, 26, 41, 35, 20, 11, 7}
	for n, dollars := range hourDollars {
		report.Hours = append(report.Hours, core.HourlyUsage{
			StartMs:           (490_000 + int64(n)) * core.HourMs,
			KnownCostUsdTicks: dollars * 10_000_000_000,
			HasUnknownCost:    n == 19 || n == 13,
		})
	}
	known := usageReportCopy(report)
	known.ProfileUsage[1].CostUsdTicks = core.KnownCost(30_000_000_000)
	known.CostUsdTicks = core.KnownCost(112_000_000_000)
	// The idle member still makes the provider's quota coverage incomplete.
	known.QuotaUsage[1].Partial = true
	usage.ApplySessionUsageResult(first, known, nil)
	appendDialogRender(&output, "Usage known provider totals with partial coverage", 120, 36, drawn(usage, 120, 36))
	unweighted := usageReportCopy(report)
	unweighted.QuotaUsage[1].MonthlyPriceUsd = nil
	usage.ApplySessionUsageResult(first, unweighted, nil)
	appendDialogRender(&output, "Usage unknown plan weight", 70, 22, drawn(usage, 70, 22))
	missing := usageReportCopy(report)
	missing.QuotaUsage[1].ConsumedBasisPoints = nil
	missing.QuotaUsage[1].Partial = true
	usage.ApplySessionUsageResult(first, missing, nil)
	appendDialogRender(&output, "Usage missing idle account reading", 70, 17, drawn(usage, 70, 17))
	manyProviders := usageReportCopy(report)
	for n := range 12 {
		name := fmt.Sprintf("provider-with-long-name-%02d", n)
		manyProviders.ProfileProviders[name] = name
		manyProviders.ProfileUsage = append(manyProviders.ProfileUsage, core.ProfileUsageEstimate{
			Profile:      &name,
			CostUsdTicks: core.KnownCost(5_000_000_000),
		})
	}
	usage.ApplySessionUsageResult(first, manyProviders, nil)
	appendDialogRender(&output, "Usage many providers preserves details and chart footer", 70, 30, drawn(usage, 70, 30))
	retained := usageReportCopy(report)
	retiredName := "retired-account"
	retained.ProfileUsage = append(retained.ProfileUsage,
		core.ProfileUsageEstimate{Profile: &retiredName, CostUsdTicks: core.KnownCost(5_000_000_000)},
		core.ProfileUsageEstimate{Profile: nil, CostUsdTicks: core.CostUsdTicks{Unknown: true}},
	)
	usage.ApplySessionUsageResult(first, retained, nil)
	appendDialogRender(&output, "Usage unattributed and retained provider labels", 120, 36, drawn(usage, 120, 36))
	appendDialogRender(&output, "Usage unattributed and retained providers", 70, 17, drawn(usage, 70, 17))
	now := int64(core.EpochSeconds())
	forecastReport := report
	forecastReport.QuotaUsage = append(slices.Clone(report.QuotaUsage), core.ProfileQuotaUsage{Profile: "codex4"})
	resets, exhausts := now+54*3600+30, now+28*3600+30
	observed, sustainable, pace := 1.0, 0.625, 1.6
	forecastReport.QuotaProjections = []core.ProfileQuotaProjection{{
		ProfileID:                       "codex4",
		WindowLabel:                     "Week",
		IsShortWindow:                   false,
		RemainingPercent:                38,
		ResetsAtEpochSeconds:            &resets,
		ObservedPctPerHour:              &observed,
		SustainablePctPerHour:           &sustainable,
		PaceRatio:                       &pace,
		ProjectedExhaustionEpochSeconds: &exhausts,
	}}
	usage.ApplySessionUsageResult(first, forecastReport, nil)
	appendDialogRender(&output, "Usage quota forecast", 120, 36, drawn(usage, 120, 36))
	usage.ApplySessionUsageResult(first, report, nil)
	appendDialogRender(&output, "Usage Dashboard All with model costs", 120, 36, drawn(usage, 120, 36))
	screen := drawn(usage, 120, 36)
	locate := func(text string) int {
		t.Helper()
		row := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, text) })
		if row < 0 {
			t.Fatalf("missing %q:\n%s", text, strings.Join(screen, "\n"))
		}
		return row
	}
	if !(locate("$0 ") < locate("Total ")) || !(locate("Total ") < locate("Weekly Pace")) ||
		!(locate("Weekly Pace") < locate("Usage by Role")) {
		t.Fatalf("layout order:\n%s", strings.Join(screen, "\n"))
	}
	hasLine := func(screen []string, text string) bool {
		return slices.ContainsFunc(screen, func(line string) bool { return strings.Contains(line, text) })
	}
	pressAt := func(position uv.Position) {
		for _, kind := range []tea.MouseMsg{dialogsLeftDown, dialogsLeftUp} {
			usage.HandleMouse(mouseAt(kind, position))
		}
	}
	headerY := locate("▾ Weekly Pace")
	pressAt(uv.Pos(slices.Index([]rune(screen[headerY]), '▾'), headerY))
	if collapsed := drawn(usage, 120, 36); !hasLine(collapsed, "▸ Weekly Pace · Forecast: Anthropic unmeasured, OpenAI unmeasured") {
		t.Fatalf("provider pace did not collapse:\n%s", strings.Join(collapsed, "\n"))
	}
	usage.HandleKey(key(tea.KeyRight))
	drawn(usage, 120, 36)
	if mode, ok := usage.mode.(ModeSessionUsageReport); ok {
		mode.form.Focus(UsageControlRows)
	}
	usage.HandleKey(key(tea.KeyHome))
	drawn(usage, 120, 36)
	// Disclosure keys on a role row, with the list focused, must not expand
	// a session.
	usage.HandleKey(key(tea.KeyRight))
	usage.HandleKey(key(tea.KeyEnter))
	if mode := usage.mode.(ModeSessionUsageReport); len(mode.expandedSessions) != 0 || mode.selectedRow != 0 || !mode.form.IsFocused(UsageControlRows) {
		t.Fatal("disclosure keys on the first role changed the selection or the focus")
	}
	// The heading is not selectable: Up from the first role leaves the list.
	usage.HandleKey(key(tea.KeyUp))
	if mode := usage.mode.(ModeSessionUsageReport); len(mode.expandedSessions) != 0 || mode.selectedRow != 0 {
		t.Fatal("Up changed the first role selection")
	}
	// Up focused Weekly Pace; collapse it again, as the scenarios below expect.
	usage.HandleKey(key(tea.KeyLeft))
	if mode, ok := usage.mode.(ModeSessionUsageReport); ok {
		mode.form.Focus(UsageControlRows)
	}
	usage.HandleKey(key(tea.KeyEnd))
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyHome))
	drawn(usage, 120, 36)
	roleRows := 0
	for _, role := range report.AgentUsage {
		roleRows += 1 + len(role.Models)
	}
	for range roleRows {
		usage.HandleKey(key(tea.KeyDown))
		drawn(usage, 120, 36)
	}
	if !hasLine(drawn(usage, 120, 36), "▸ Write release notes") {
		t.Fatal("Down did not reach the first collapsed session")
	}
	if mode := usage.mode.(ModeSessionUsageReport); mode.selectedRow != roleRows {
		t.Fatalf("selected row %d, want first session %d; key %#v", mode.selectedRow, roleRows, mode.selectedKey)
	}
	usage.HandleKey(key(tea.KeyRight))
	if expanded := drawn(usage, 120, 36); !hasLine(expanded, "▾ Write release notes") {
		t.Fatalf("Right did not expand the session:\n%s", strings.Join(expanded, "\n"))
	}
	usage.HandleKey(key(tea.KeyLeft))
	if !hasLine(drawn(usage, 120, 36), "▸ Write release notes") {
		t.Fatal("Left did not collapse the session")
	}
	usage.HandleKey(key(tea.KeyEnter))
	if !hasLine(drawn(usage, 120, 36), "▾ Write release notes") {
		t.Fatal("Enter did not expand the session")
	}
	usage.HandleKey(key(' '))
	screen = drawn(usage, 120, 36)
	sessionY := locate("▸ Write release notes")
	pressAt(uv.Pos(slices.Index([]rune(screen[sessionY]), '▸'), sessionY))
	if !hasLine(drawn(usage, 120, 36), "▾ Write release notes") {
		t.Fatal("a click did not expand the session")
	}
	usage.HandleKey(key(tea.KeyLeft))
	drawn(usage, 120, 36)
	// Hard-won: #1501: a wrapped fixed header clipped models and crowded out sessions.
	if mode, ok := usage.mode.(ModeSessionUsageReport); ok {
		mode.form.Focus(UsageControlRows)
	}
	usage.HandleKey(key(tea.KeyHome))
	// Scroll past the role rows to the sessions.
	for range roleRows {
		usage.HandleKey(key(tea.KeyDown))
		drawn(usage, 120, 36)
	}
	appendDialogRender(&output, "Usage Dashboard All with sessions", 120, 36, drawn(usage, 120, 36))
	appendDialogRender(&output, "Usage narrow session list", 70, 22, drawn(usage, 70, 22))
	usage.HandleKey(key(tea.KeyHome))
	for range roleRows {
		usage.HandleKey(key(tea.KeyDown))
		drawn(usage, 70, 22)
	}
	appendDialogRender(&output, "Usage narrow last role", 70, 22, drawn(usage, 70, 22))
	usage.HandleKey(key(tea.KeyHome))
	for range 3 {
		usage.HandleKey(key(tea.KeyDown))
	}
	appendDialogRender(&output, "Usage by role rows", 120, 36, drawn(usage, 120, 36))
	appendDialogRender(&output, "Usage by role rows narrow", 72, 36, drawn(usage, 72, 36))
	usage.HandleKey(key(tea.KeyHome))
	if mode, ok := usage.mode.(ModeSessionUsageReport); ok {
		mode.form.Focus(UsageControlProvider)
	}
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyEnter))
	appendDialogRender(&output, "Usage provider dropdown", 120, 36, drawn(usage, 120, 36))
	usage.HandleKey(key(tea.KeyEnd))
	refreshed := usageReportCopy(report)
	refreshed.ProfileProviders["deepseek"] = "DeepSeek"
	usage.ApplySessionUsageResult(first, refreshed, nil)
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyEnter))
	providerRequest, query, _ := usage.SessionUsageRequest()
	if query.Provider == nil || *query.Provider != "OpenAI" {
		t.Fatalf("provider %v", query.Provider)
	}
	if query.Profile != nil {
		t.Fatalf("profile %v", query.Profile)
	}
	if providerRequest == first {
		t.Fatal("choosing a provider asks under a new request")
	}
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyTab))
	usage.HandleKey(key(tea.KeyEnter))
	appendDialogRender(&output, "Usage profile dropdown", 120, 36, drawn(usage, 120, 36))
	usage.HandleKey(key(tea.KeyDown))
	usage.HandleKey(key(tea.KeyEnter))
	profileRequest, query, _ := usage.SessionUsageRequest()
	if query.Provider == nil || *query.Provider != "OpenAI" {
		t.Fatalf("provider %v", query.Provider)
	}
	if query.Profile == nil || *query.Profile != "codex" {
		t.Fatalf("profile %v", query.Profile)
	}
	// The old All result cannot replace the filtered loading state.
	usage.ApplySessionUsageResult(first, report, nil)
	if mode, ok := usage.mode.(ModeSessionUsageReport); !ok || mode.report != nil {
		t.Fatal("the old All result replaced the filtered loading state")
	}
	codexReport := usageReportCopy(report)
	codexReport.ProfileUsage = slices.DeleteFunc(codexReport.ProfileUsage, func(usage core.ProfileUsageEstimate) bool {
		return usage.Profile == nil || *usage.Profile != "codex"
	})
	codexReport.QuotaUsage = slices.DeleteFunc(codexReport.QuotaUsage, func(quota core.ProfileQuotaUsage) bool {
		return quota.Profile != "codex"
	})
	codexSession := report.Sessions[1]
	codexSession.Models = slices.DeleteFunc(slices.Clone(codexSession.Models), func(model core.ModelUsageEstimate) bool {
		return model.Model != nil && *model.Model == "claude-opus-5-5"
	})
	codexReport.Sessions = []core.SessionUsageEstimate{codexSession}
	codexReport.AgentUsage = []core.AgentUsageEstimate{
		roleModel(core.UsageAgentRolePrimary, codexModels[1]),
		roleModel(core.UsageAgentRoleOrchestrator, splitSol(10_000_000_000)),
		{
			Role:         core.UsageAgentRoleSubtle,
			Models:       []core.ModelUsageEstimate{splitSol(10_000_000_000), deepseekFlash},
			CostUsdTicks: core.KnownCost(10_000_000_000),
		},
		roleModel(core.UsageAgentRoleStraightforward, splitSol(5_000_000_000)),
		roleModel(core.UsageAgentRoleOracle, splitSol(5_000_000_000)),
		{Role: core.UsageAgentRoleReviewer, Models: []core.ModelUsageEstimate{}, CostUsdTicks: core.KnownCost(0)},
		roleModel(core.UsageAgentRoleSubagent, codexModels[3]),
		roleModel(core.UsageAgentRoleUnclassifiedSubagent, codexModels[4]),
	}
	usage.ApplySessionUsageResult(profileRequest, codexReport, nil)
	// Hard-won: #1501: unknown totals hid the known per-model sums in both views.
	appendDialogRender(&output, "Usage Codex with session models", 120, 36, drawn(usage, 120, 36))
	// Clicking the first bar with cost selects its hour, and the rows reload.
	lines = drawn(usage, 120, 36)
	baseRow := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "$0 ") })
	if baseRow < 0 {
		t.Fatal("no graph base row")
	}
	column := slices.Index([]rune(lines[baseRow]), '▂')
	nextColumn := slices.Index([]rune(lines[baseRow]), '▆')
	if column < 0 || nextColumn < 0 {
		t.Fatalf("no ▂ or ▆ bar on the graph base row %q", lines[baseRow])
	}
	pitch := nextColumn - column
	click := func(usage *DashboardState, position uv.Position, modifiers tea.KeyMod) {
		for _, kind := range []tea.MouseMsg{dialogsLeftDown, dialogsLeftUp} {
			mouse := mouseAt(kind, position).Mouse()
			mouse.Mod = modifiers
			usage.HandleMouse(mouseLike(kind, mouse))
		}
	}
	at := func(index int) uv.Position { return uv.Pos(column+(index-2)*pitch, baseRow) }
	hour := func(index int64) int64 { return (490_000 + index) * core.HourMs }
	// expectSelected checks the selected hours: nil for All, otherwise the
	// set of the given bars (an empty set selects no hours).
	expectSelected := func(query core.SessionUsageQuery, indexes []int64) {
		t.Helper()
		if indexes == nil {
			if query.HourStartsMs != nil {
				t.Fatalf("hours %v, want all", *query.HourStartsMs)
			}
			return
		}
		want := make([]int64, 0, len(indexes))
		for _, index := range indexes {
			want = append(want, hour(index))
		}
		want = []int64(core.NewUsageHours(want...))
		if query.HourStartsMs == nil || !slices.Equal([]int64(*query.HourStartsMs), want) {
			t.Fatalf("hours %v, want %v", query.HourStartsMs, want)
		}
	}
	request := func() core.SessionUsageQuery {
		_, query, _ := usage.SessionUsageRequest()
		return query
	}
	click(usage, at(2), 0)
	hourRequest, query, _ := usage.SessionUsageRequest()
	expectSelected(query, []int64{2})
	hourReport := usageReportCopy(codexReport)
	for index := range hourReport.QuotaUsage {
		hourReport.QuotaUsage[index].ConsumedBasisPoints = u64(125)
		hourReport.QuotaUsage[index].Partial = true
	}
	usage.ApplySessionUsageResult(hourRequest, hourReport, nil)
	appendDialogRender(&output, "Usage one hour selected", 120, 36, drawn(usage, 120, 36))
	// A plain click on the only selected hour returns to all hours.
	click(usage, at(2), 0)
	expectSelected(request(), nil)
	click(usage, at(2), 0)
	click(usage, at(7), tea.ModCtrl)
	multiRequest, query, _ := usage.SessionUsageRequest()
	expectSelected(query, []int64{2, 7})
	usage.ApplySessionUsageResult(multiRequest, codexReport, nil)
	appendDialogRender(&output, "Usage discontiguous hours selected", 120, 36, drawn(usage, 120, 36))
	// The text golden cannot show bar colors, so check both selected bars and the gap.
	colored := newDialogsTerminal(120, 36)
	colored.draw(usage)
	styleAt := func(index int) *uv.Style {
		position := at(index)
		return &colored.buffer.CellAt(position.X, position.Y).Style
	}
	if !styleAt(2).Equal(styleAt(7)) {
		t.Fatal("the two selected bars are drawn differently")
	}
	if styleAt(2).Equal(styleAt(3)) {
		t.Fatal("the gap between the selected bars is drawn as selected")
	}
	// Shift retains the Ctrl-click anchor while replacing the range.
	click(usage, at(5), tea.ModShift)
	expectSelected(request(), []int64{5, 6, 7})
	click(usage, at(3), tea.ModShift)
	expectSelected(request(), []int64{3, 4, 5, 6, 7})
	click(usage, at(9), tea.ModCtrl|tea.ModShift)
	rangeRequest, query, _ := usage.SessionUsageRequest()
	expectSelected(query, []int64{3, 4, 5, 6, 7, 8, 9})
	usage.ApplySessionUsageResult(rangeRequest, codexReport, nil)
	appendDialogRender(&output, "Usage range added", 120, 36, drawn(usage, 120, 36))
	// Deselecting the only selected hour returns to All.
	click(usage, at(2), 0)
	click(usage, at(2), tea.ModCtrl)
	emptyRequest, query, _ := usage.SessionUsageRequest()
	expectSelected(query, nil)
	emptyReport := usageReportCopy(codexReport)
	emptyReport.CostUsdTicks = core.KnownCost(0)
	emptyReport.AgentUsage = []core.AgentUsageEstimate{}
	emptyReport.ProfileUsage = []core.ProfileUsageEstimate{}
	emptyReport.Sessions = slices.Clone(codexReport.Sessions)
	for index := range emptyReport.Sessions {
		emptyReport.Sessions[index].CostUsdTicks = core.KnownCost(0)
		emptyReport.Sessions[index].Models = []core.ModelUsageEstimate{}
		emptyReport.Sessions[index].Coverage = core.UsageCoverage{}
	}
	for index := range emptyReport.QuotaUsage {
		emptyReport.QuotaUsage[index].ConsumedBasisPoints = u64(0)
		emptyReport.QuotaUsage[index].Partial = false
	}
	usage.ApplySessionUsageResult(emptyRequest, emptyReport, nil)
	appendDialogRender(&output, "Usage all hours after deselection", 120, 36, drawn(usage, 120, 36))
	usage.HandleKey(key(tea.KeyEnter))
	expectSelected(request(), nil)
	// Ctrl from All starts with every displayed graph hour.
	click(usage, at(2), tea.ModCtrl)
	var everyOther []int64
	for index := range int64(24) {
		if index != 2 {
			everyOther = append(everyOther, index)
		}
	}
	expectSelected(request(), everyOther)
	usage.HandleKey(key(tea.KeyEnter))
	// A first Shift-click after reset establishes a new anchor.
	click(usage, at(7), tea.ModShift)
	expectSelected(request(), []int64{7})
	click(usage, at(2), 0)
	// The arrow keys move from the clicked bar to its neighbour; Enter goes
	// back to all hours.
	usage.HandleKey(key(tea.KeyLeft))
	expectSelected(request(), []int64{1})
	// Holding an arrow past the oldest hour stays on it instead of clearing
	// the choice.
	for range 30 {
		usage.HandleKey(key(tea.KeyLeft))
	}
	expectSelected(request(), []int64{0})
	usage.HandleKey(key(tea.KeyEnter))
	if query := request(); query.HourStartMs != nil {
		t.Fatalf("hour %d", *query.HourStartMs)
	}
	expectSelected(request(), nil)
	// Enter resets the cursor immediately, even before another render.
	usage.HandleKey(key(tea.KeyLeft))
	expectSelected(request(), []int64{22})
	usage.HandleKey(key(tea.KeyEnter))

	// A refreshed graph can expire selected hours and their range anchor.
	reportLoaded := func() bool {
		t.Helper()
		dialog, ok := usage.mode.(ModeSessionUsageReport)
		if !ok {
			t.Fatalf("mode %T", usage.mode)
		}
		return dialog.report != nil
	}
	currentRequest := func() uint64 {
		generation, _, _ := usage.SessionUsageRequest()
		return generation
	}
	oldest := uv.Pos(column-2*pitch, baseRow)
	roll := func(report core.SessionUsageReport, newestHour int64) core.SessionUsageReport {
		hours := slices.Clone(report.Hours[1:])
		newest := hours[len(hours)-1]
		newest.StartMs = hour(newestHour)
		report.Hours = append(hours, newest)
		return report
	}
	click(usage, at(2), 0)
	click(usage, oldest, tea.ModCtrl)
	oldRequest, query, _ := usage.SessionUsageRequest()
	expectSelected(query, []int64{0, 2})
	rolled := roll(usageReportCopy(codexReport), 24)
	usage.ApplySessionUsageResult(oldRequest, rolled, nil)
	replacement, query, _ := usage.SessionUsageRequest()
	if replacement == oldRequest {
		t.Fatal("expiring a selected hour asks again under a new request")
	}
	expectSelected(query, []int64{2})
	if reportLoaded() {
		t.Fatal("the report with expired hours was applied")
	}
	usage.ApplySessionUsageResult(oldRequest, codexReport, nil)
	if reportLoaded() {
		t.Fatal("a stale report was applied")
	}
	usage.ApplySessionUsageResult(replacement, rolled, nil)
	if currentRequest() != replacement || !reportLoaded() {
		t.Fatal("the replacement report was not applied")
	}
	drawn(usage, 120, 36)
	// The expired anchor is cleared: Shift establishes a new singleton.
	click(usage, at(2), tea.ModShift)
	expectSelected(request(), []int64{3})
	click(usage, oldest, tea.ModCtrl)
	expectSelected(request(), []int64{1, 3})
	// Expiring the last member returns to all hours.
	click(usage, oldest, 0)
	oldRequest, _, _ = usage.SessionUsageRequest()
	rolled = roll(rolled, 25)
	usage.ApplySessionUsageResult(oldRequest, rolled, nil)
	replacement, query, _ = usage.SessionUsageRequest()
	if replacement == oldRequest {
		t.Fatal("expiring the last selected hour asks again under a new request")
	}
	expectSelected(query, nil)
	if reportLoaded() {
		t.Fatal("the report with the expired hour was applied")
	}
	usage.ApplySessionUsageResult(replacement, rolled, nil)
	if currentRequest() != replacement {
		t.Fatal("the replacement request changed")
	}
	drawn(usage, 120, 36)
	click(usage, oldest, 0)
	expectSelected(request(), []int64{2})
	usage.HandleKey(key(tea.KeyEnter))
	allRequest, _, _ := usage.SessionUsageRequest()
	usage.ApplySessionUsageResult(allRequest, codexReport, nil)
	// The full dashboard requires 60 columns; render the modal by itself to
	// exercise hidden-hour mapping at a width where bars actually disappear.
	narrowBuffer := uv.NewBuffer(28, 36)
	renderModal(chat.NewFrame(narrowBuffer), narrowBuffer.Bounds(), usage)
	narrow := bufferLines(narrowBuffer)
	if !slices.ContainsFunc(narrow, func(line string) bool { return strings.Contains(line, "Provider OpenAI ▾") }) {
		t.Fatalf("no stacked Provider filter in the narrow dialog:\n%s", strings.Join(narrow, "\n"))
	}
	if !slices.ContainsFunc(narrow, func(line string) bool { return strings.Contains(line, "Profile codex ▾") }) {
		t.Fatalf("no stacked Profile filter in the narrow dialog:\n%s", strings.Join(narrow, "\n"))
	}
	narrowRow := slices.IndexFunc(narrow, func(line string) bool { return strings.Contains(line, "$0 ") })
	if narrowRow < 0 {
		t.Fatal("no narrow graph base row")
	}
	lastBar := -1
	for index, glyph := range []rune(narrow[narrowRow]) {
		if strings.ContainsRune("▁▂▃▄▅▆▇█░", glyph) {
			lastBar = index
		}
	}
	if lastBar < 0 {
		t.Fatal("no bar in the narrow graph")
	}
	click(usage, uv.Pos(lastBar, narrowRow), 0)
	expectSelected(request(), []int64{23})
	usage.HandleKey(key(tea.KeyEnter))
	drawn(usage, 120, 36)
	usage.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	usage.HandleKey(key(' '))
	weeklyRequest, query, _ := usage.SessionUsageRequest()
	if !query.IncludeSuspended {
		t.Fatal("Space includes suspended sessions")
	}
	suspended := codexReport
	suspendedSession := codexReport.Sessions[0]
	suspendedSession.Suspended = true
	suspended.Sessions = []core.SessionUsageEstimate{suspendedSession}
	usage.ApplySessionUsageResult(weeklyRequest, suspended, nil)
	appendDialogRender(&output, "Usage weekly including suspended", 120, 36, drawn(usage, 120, 36))
	// A short terminal drops the graph and keeps the rows.
	appendDialogRender(&output, "Usage short terminal", 70, 17, drawn(usage, 70, 17))
	usage.ApplySessionUsageResult(weeklyRequest, core.SessionUsageReport{}, errors.New("test store unavailable"))
	appendDialogRender(&output, "Usage report failure", 120, 36, drawn(usage, 120, 36))
	if mode, ok := usage.mode.(ModeSessionUsageReport); ok {
		mode.form.Focus(UsageControlProvider)
	}
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyEnter))
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyUp))
	usage.HandleKey(key(tea.KeyEnter))
	anthropicRequest, query, _ := usage.SessionUsageRequest()
	if query.Provider == nil || *query.Provider != "Anthropic" {
		t.Fatalf("provider %v", query.Provider)
	}
	if query.Profile != nil {
		t.Fatalf("profile %v", query.Profile)
	}
	refreshed = usageReportCopy(report)
	maps.DeleteFunc(refreshed.ProfileProviders, func(_, name string) bool { return name == "Anthropic" })
	usage.ApplySessionUsageResult(anthropicRequest, refreshed, nil)
	fallbackRequest, query, _ := usage.SessionUsageRequest()
	if fallbackRequest == anthropicRequest {
		t.Fatal("dropping the chosen provider asks again under a new request")
	}
	if query.Provider != nil {
		t.Fatalf("provider %v", query.Provider)
	}
	if mode, ok := usage.mode.(ModeSessionUsageReport); !ok || mode.report != nil {
		t.Fatal("the report of a provider that is gone was applied")
	}
	drawn(usage, 120, 36)
	usage.HandleKey(key(tea.KeyEscape))
	if _, _, ok := usage.SessionUsageRequest(); ok {
		t.Fatal("closing the report ends its request")
	}
	usage.DispatchCommand(CommandIdSessionUsageReport)
	reopened, _, _ := usage.SessionUsageRequest()
	if weeklyRequest == reopened {
		t.Fatal("a reopened report asks under a new request")
	}
	usage.ApplySessionUsageResult(weeklyRequest, report, nil)
	if mode, ok := usage.mode.(ModeSessionUsageReport); !ok || mode.report != nil {
		t.Fatal("a stale result replaced the reopened report")
	}
	usage.HandleKey(key(tea.KeyEscape))

	// The first new session asks the binary to read the host's Git identity;
	// asking again while that read runs starts nothing more.
	identity := dashboardWithSession(runningSession())
	identity.RequireGitIdentityCheck()
	action = identity.DispatchCommand(CommandIdNewSessionWizard)
	fmt.Fprintf(&output, "new session before the Git identity check: %s\n", dialogsDebugAction(action))
	action = identity.DispatchCommand(CommandIdNewSessionWizard)
	fmt.Fprintf(&output, "new session while the check runs: %s\n", dialogsDebugAction(action))
	fmt.Fprintf(&output, "notice while the check runs: %s\n", dialogsDebugNotice(identity))
	adaName := "Ada Lovelace"
	identity.ApplyGitIdentityCheck(client.GitIdentity{Name: &adaName}, nil)
	for _, character := range "ada.example.com" {
		identity.HandleKey(key(character))
	}
	appendDialogRender(&output, "Git identity with the email typed", 100, 24, drawn(identity, 100, 24))
	action = identity.HandleKey(key(tea.KeyEnter))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	action = identity.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "escape while saving: %s\n", dialogsDebugAction(action))
	appendDialogRender(&output, "Git identity saving", 100, 24, drawn(identity, 100, 24))
	identity.ApplyGitIdentitySave(client.GitIdentity{}, errors.New("Git email \"ada.example.com\" needs an @"))
	appendDialogRender(&output, "Git identity save failure keeps the fields", 100, 24, drawn(identity, 100, 24))
	action = identity.HandleKey(key(tea.KeyEnter))
	fmt.Fprintf(&output, "action: %s\n", dialogsDebugAction(action))
	adaEmail := "ada@example.com"
	identity.ApplyGitIdentitySave(client.GitIdentity{Name: &adaName, Email: &adaEmail}, nil)
	followup := identity.TakeGitIdentityFollowup()
	fmt.Fprintf(&output, "follow-up after saving: %s\n", dialogsDebugOptionalAction(followup))
	fmt.Fprintf(&output, "notice after saving: %s\n", dialogsDebugNotice(identity))
	if _, ok := identity.mode.(ModeNew); !ok {
		t.Fatalf("mode %T", identity.mode)
	}
	if action := identity.DispatchCommand(CommandIdNewSessionWizard); reflect.DeepEqual(action, DashboardActionCheckGitIdentity{}) {
		t.Fatal("a settled identity is not checked again")
	}

	skipped := dashboardWithSession(runningSession())
	skipped.RequireGitIdentityCheck()
	skipped.DispatchCommand(CommandIdNewSessionWizard)
	skipped.ApplyGitIdentityCheck(client.GitIdentity{}, nil)
	action = skipped.HandleKey(key(tea.KeyEscape))
	fmt.Fprintf(&output, "skip: %s\n", dialogsDebugAction(action))
	followup = skipped.TakeGitIdentityFollowup()
	fmt.Fprintf(&output, "follow-up after skipping: %s\n", dialogsDebugOptionalAction(followup))
	fmt.Fprintf(&output, "notice after skipping: %s\n", dialogsDebugNotice(skipped))
	if _, ok := skipped.mode.(ModeNew); !ok {
		t.Fatalf("mode %T", skipped.mode)
	}

	// A launch that bypasses the new-session key waits for the same check,
	// and runs even when the user moved on before the answer came back.
	launch := dashboardWithSession(runningSession())
	launch.RequireGitIdentityCheck()
	recipe := DashboardActionGoLaunch{Recipe: core.GoRecipe{
		ProfileID:        "codex",
		TargetID:         "localhost",
		AdditionalMounts: []core.AdditionalMount{},
	}}
	action = launch.GateLaunchOnGitIdentity(recipe)
	fmt.Fprintf(&output, "fast-start launch before the check: %s\n", dialogsDebugAction(action))
	launch.DispatchCommand(CommandIdSessionUsageReport)
	launch.ApplyGitIdentityCheck(client.GitIdentity{}, nil)
	if followup := launch.TakeGitIdentityFollowup(); !reflect.DeepEqual(followup, recipe) {
		t.Fatalf("follow-up %#v", followup)
	}
	fmt.Fprintf(&output, "notice when the check finds no identity behind another dialog: %s\n", dialogsDebugNotice(launch))

	core.AssertGolden(t, "testdata", "dashboard-dialogs", strings.TrimRight(output.String(), "\n"))
}

func TestGoldenTuiWebViewerDialog(t *testing.T) {
	var output strings.Builder
	url := "https://example.test/auth/login?token=secret"
	qr, err := renderQR(url)
	if err != nil {
		t.Fatalf("QR code: %v", err)
	}
	var qrRows []string
	for _, line := range dialogsLines(qr) {
		qrRows = append(qrRows, strings.ReplaceAll(line, " ", "·"))
	}
	width := 0
	if len(qrRows) > 0 {
		width = utf8.RuneCountInString(qrRows[0])
	}
	appendDialogRender(&output, "QR module map; · marks a light module", width, len(qrRows), qrRows)

	noQR := webDialogLoading()
	noQR.loading = false
	viewerURL, viewerCode, fallback := "http://127.0.0.1:37650", "022160", "automatic Tailscale detection is disabled"
	noQR.viewerURL, noQR.viewerCode, noQR.fallbackReason = &viewerURL, &viewerCode, &fallback
	appendDialogRender(&output, "access details without QR", 140, 40, drawWebDialog(&noQR, 140, 40))

	longURL := "https://a-very-long-machine-name.some-tailnet.ts.net:37650/viewer"
	longQR, err := renderQR(longURL)
	if err != nil {
		t.Fatalf("QR code: %v", err)
	}
	wrapped := webDialogLoading()
	wrapped.loading = false
	wrapped.viewerURL, wrapped.viewerCode, wrapped.qr = &longURL, &viewerCode, &longQR
	appendDialogRender(&output, "long URL wrapped with QR", 60, 40, drawWebDialog(&wrapped, 60, 40))

	conflict := failedWebDashboard()
	dialog := dialogsWebDialog(t, conflict)
	for _, size := range [][2]int{{140, 40}, {80, 24}, {60, 20}} {
		appendDialogRender(
			&output,
			"port conflict and recovery actions",
			size[0],
			size[1],
			drawWebDialog(dialog, size[0], size[1]),
		)
	}

	core.AssertGolden(t, "testdata", "tui-web-viewer-dialog", strings.TrimRight(output.String(), "\n"))
}

func TestGoldenTuiContainerEditorDetails(t *testing.T) {
	var output strings.Builder

	cachedSession := runningSession()
	cachedSession.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	maxSize := "1000GB"
	cachedSession.BuildCache = &core.SessionBuildCache{
		Host:      "ssh:morannon",
		Directory: "/mnt/nvme/mbx",
		MaxSize:   &maxSize,
	}
	cached := dashboardWithSession(cachedSession)
	openContainerEditor(t, cached)
	appendDialogRender(&output, "session build cache", 120, 40, drawn(cached, 120, 40))

	containerEditor(t, cached).cpus = chat.TextInputFromValue("1.5")
	for containerEditor(t, cached).focused() != ContainerEditFocusSave {
		cached.HandleKey(key(tea.KeyTab))
	}
	cached.HandleKey(key(tea.KeyEnter))
	appendDialogRender(&output, "invalid fractional CPUs", 120, 40, drawn(cached, 120, 40))

	uncached := dashboardWithSession(runningSession())
	openContainerEditor(t, uncached)
	appendDialogRender(&output, "session without build cache", 120, 40, drawn(uncached, 120, 40))

	mounted := dashboardWithContainerSession()
	openContainerEditor(t, mounted)
	appendDialogRender(&output, "container settings can replace the container", 100, 40, drawn(mounted, 100, 40))

	mounted.CancelModal()
	mounted.FocusSessions()
	mounted.SetContainerUpgradeSessions(map[string]struct{}{"session-1": {}})
	selectedImage := "sha256:selected"
	preview := core.ContainerUpgradePreview{
		SessionID:         "session-1",
		SourceContainerID: "existing-container",
		Warning:           core.ContainerUpgradeWarning,
		CurrentImage:      "ghcr.io/brokkai/mjolnir/session-base:2.51.0",
		CurrentImageID:    "sha256:previous",
		TargetImageID:     &selectedImage,
		TargetImage:       "ghcr.io/brokkai/mjolnir/session-base:2.52.0",
		Available:         true,
		RetainedMounts:    []string{"/workspace", "/cache", "/tmp"},
	}
	if action := mounted.DispatchCommand(CommandIdRestartSession); !reflect.DeepEqual(action, DashboardActionPreviewContainerUpgrade{
		SessionID:   "session-1",
		UpgradeOnly: false,
	}) {
		t.Fatalf("restart: %#v", action)
	}
	mounted.ShowContainerUpgradePreview(preview, false)
	appendDialogRender(
		&output,
		"Restart keeps its environment; container upgrade is a separate choice",
		120,
		32,
		drawn(mounted, 120, 32),
	)
	if action := mounted.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Enter: %#v", action)
	}
	if _, ok := mounted.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T", mounted.mode)
	}
	mounted.ShowContainerUpgradePreview(preview, false)
	drawn(mounted, 120, 32)
	mounted.HandleKey(key(tea.KeyRight))
	if action := mounted.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionRestartSession{
		SessionID:                      "session-1",
		AcknowledgeContainerRecreation: false,
	}) {
		t.Fatalf("Restart agent: %#v", action)
	}
	mounted.ShowContainerUpgradePreview(preview, true)
	appendDialogRender(
		&output,
		"Explicit upgrade discloses image versions, retained storage, and writable-layer loss",
		120,
		32,
		drawn(mounted, 120, 32),
	)
	mounted.HandleKey(key(tea.KeyRight))
	if action := mounted.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionUpgradeContainer{
		Request: core.ContainerUpgradeRequest{Selection: preview, AcknowledgeWritableLayerLoss: true},
	}) {
		t.Fatalf("Upgrade: %#v", action)
	}
	mounted.SetContainerUpgradeSessions(map[string]struct{}{})
	if action := mounted.DispatchCommand(CommandIdRestartSession); !reflect.DeepEqual(action, DashboardActionRestartSession{
		SessionID:                      "session-1",
		AcknowledgeContainerRecreation: false,
	}) {
		t.Fatalf("restart: %#v", action)
	}

	core.AssertGolden(t, "testdata", "tui-container-editor-details", output.String())
}

func TestGoldenTuiImportConfirmation(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowImportProgress("Chosen session")
	dashboard.ShowImportBundleConfirmation(
		[]string{"/work/repo — 1 tracked change · 2 untracked paths"},
		nil,
		[]string{"/tmp/mj-golden-scratch"},
		[]string{"/work/repo-main — the import uses /work/repo"},
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true},
		"/work/repo",
	)
	lines := drawn(dashboard, 120, 30)
	var output strings.Builder
	appendDialogRender(&output, "scratch repository and other checkout excluded from workspace", 120, 30, lines)
	dashboard.ShowImportProgress("Imported session")
	dashboard.HandleKey(key(tea.KeyEscape))
	if _, ok := dashboard.mode.(ModeConfirm); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	dashboard.ShowImportRegistration()
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Esc: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeImporting); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	appendDialogRender(&output, "daemon registration cannot be cancelled", 120, 30, drawn(dashboard, 120, 30))
	dashboard.ShowImportUpload()
	if mode, ok := dashboard.mode.(ModeImporting); !ok || !mode.cancellable {
		t.Fatal("the upload can be cancelled")
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	if _, ok := dashboard.mode.(ModeConfirm); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	dashboard.ShowImportRegistration()
	if action := dashboard.HandleKey(key(tea.KeyEscape)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Esc: %#v", action)
	}
	if mode, ok := dashboard.mode.(ModeImporting); !ok || mode.cancellable {
		t.Fatal("registration cannot be cancelled")
	}
	core.AssertGolden(t, "testdata", "tui-import-confirmation", output.String())
}

func TestGoldenTuiCheckpointOriginDialog(t *testing.T) {
	appendState := func(output *strings.Builder, label string, terminal *dialogsTerminal, width, height int) {
		cursor := terminal.cursor
		buffer := terminal.buffer
		lines := bufferLines(buffer)
		appendDialogRender(output, label, width, height, lines)

		area := buffer.Bounds()
		sourceRow := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Source:") })
		if sourceRow < 0 {
			t.Fatal("source field row")
		}
		background := func(x, y int) chat.Color {
			return chat.CellStyle(buffer.CellAt(x, y)).Bg
		}
		fieldX := area.Min.X + cellColumn(lines[sourceRow], "Source:") + 8
		sourceY := area.Min.Y + sourceRow
		sourceFocused := background(fieldX, sourceY) == chat.Field(true).Bg
		buttonRow := slices.IndexFunc(lines, func(line string) bool {
			return strings.Contains(line, " Cancel ") && strings.Contains(line, " Check origin ")
		})
		if buttonRow < 0 {
			t.Fatal("origin action row")
		}
		buttonY := area.Min.Y + buttonRow
		cancelX := area.Min.X + cellColumn(lines[buttonRow], "Cancel")
		checkX := area.Min.X + cellColumn(lines[buttonRow], "Check origin")
		selection := chat.ThemePalette().Selection
		buttonsSelected := background(cancelX, buttonY) == selection && background(checkX, buttonY) == selection
		if sourceFocused {
			fmt.Fprintf(output, "cursor: (%d, %d)\n", cursor.X, cursor.Y)
		} else {
			fmt.Fprintln(output, "cursor: hidden")
		}
		fmt.Fprintf(output, "source field focused: %t\n", sourceFocused)
		fmt.Fprintf(output, "both actions selected: %t\n", buttonsSelected)
		fmt.Fprintf(output, "Cancel action focused: %t\n", background(cancelX, buttonY) == chat.ThemePalette().Accent)
	}

	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowRepositoryOriginDialog(
		"session-1",
		"bifrost",
		"b41dc78",
		"https://github.com/BrokkAi/bifrost.git",
		"BrokkAi/bifrost-dev",
		DashboardActionNone{},
	)
	terminal := newDialogsTerminal(100, 24)
	terminal.draw(dashboard)
	var output strings.Builder
	appendState(&output, "focused replacement source", terminal, 100, 24)

	dashboard.HandleKey(key(tea.KeyTab))
	terminal.draw(dashboard)
	appendState(&output, "focus moves to origin actions", terminal, 100, 24)

	// A full commit ID wraps, and the reason a replacement was rejected stays
	// in view however little of the rest fits.
	commit := strings.Repeat("0123456789", 4)
	dashboard.ShowRepositoryOriginDialog(
		"session-1",
		"bifrost",
		commit,
		"https://github.com/BrokkAi/bifrost.git",
		"BrokkAi/bifrost-dev",
		DashboardActionNone{},
	)
	rejected := "That origin does not contain checkpoint base " + commit + "."
	dashboard.ApplyRepositoryOriginFailure("bifrost", rejected)
	terminal.draw(dashboard)
	appendState(&output, "rejected origin", terminal, 100, 24)

	dashboard.ApplyRepositoryOriginFailure("bifrost",
		"could not check configured source \"https://github.com/BrokkAi/bifrost-nope.git\": remote: Repository not found.\n"+
			"fatal: repository 'https://github.com/BrokkAi/bifrost-nope.git/' not found")
	terminal = newDialogsTerminal(60, 15)
	terminal.draw(dashboard)
	appendState(&output, "two-line Git error on a short terminal", terminal, 60, 15)

	terminal = newDialogsTerminal(60, 12)
	terminal.draw(dashboard)
	appendState(&output, "Git error cut off on a shorter terminal", terminal, 60, 12)

	for range 2 {
		dashboard.HandleMouse(tea.MouseWheelMsg{X: 20, Y: 5, Button: tea.MouseWheelDown})
	}
	terminal.draw(dashboard)
	appendState(&output, "wheel reaches the end of the error", terminal, 60, 12)

	dashboard.HandleKey(key(tea.KeyPgDown))
	terminal.draw(dashboard)
	appendState(&output, "Page Down reaches the repository details", terminal, 60, 12)

	dashboard.ApplyRepositoryOriginFailure("bifrost", rejected)
	terminal.draw(dashboard)
	appendState(&output, "a new error returns to the top", terminal, 60, 12)

	core.AssertGolden(t, "testdata", "tui-checkpoint-origin-dialog", output.String())
}

func dialogsResumeLaunch() DashboardActionResumeSession {
	return DashboardActionResumeSession{
		WorkspaceID:      core.DefaultWorkspaceID,
		SessionID:        "session-1",
		ProfileID:        "codex-1",
		TargetTemplateID: "podman",
	}
}

func dialogsRepositoryOrigin(t *testing.T, dashboard *DashboardState) *RepositoryOriginDialog {
	t.Helper()
	mode, ok := dashboard.mode.(ModeRepositoryOrigin)
	if !ok {
		t.Fatalf("expected repository origin dialog, got %T", dashboard.mode)
	}
	return mode.RepositoryOriginDialog
}

func TestMissingCheckpointHistoryDialogAcceptsAReplacementOrigin(t *testing.T) {
	launch := dialogsResumeLaunch()
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowRepositoryOriginDialog(
		"session-1",
		"bifrost",
		"b41dc78",
		"https://github.com/BrokkAi/bifrost.git",
		"BrokkAi/bifrost",
		launch,
	)
	dashboard.HandlePaste("BrokkAi/bifrost-dev\n")

	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionReplaceResumeRepositoryOrigin{
		SessionID:    "session-1",
		RepositoryID: "bifrost",
		Replacement:  "BrokkAi/bifrost-dev",
		Launch:       launch,
	}) {
		t.Fatalf("Enter: %#v", action)
	}
	if commit := dialogsRepositoryOrigin(t, dashboard).missingCommit; commit != "b41dc78" {
		t.Fatalf("missing commit %q", commit)
	}

	dashboard.ApplyRepositoryOriginFailure("bifrost", "That origin does not contain checkpoint base b41dc78.")
	dialog := dialogsRepositoryOrigin(t, dashboard)
	if focused, ok := dialog.form.Focused(); !ok || focused != DialogControlField {
		t.Fatalf("focused %v, %t", focused, ok)
	}
	if dialog.error == nil || *dialog.error != "That origin does not contain checkpoint base b41dc78." {
		t.Fatalf("error %v", dialog.error)
	}
}

// The replacement origin may be a URL or `owner/repo`, so completion is
// offered only while the text reads as a path on this machine.
func TestRepositoryOriginCompletesLocalPaths(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowRepositoryOriginDialog(
		"session-1",
		"bifrost",
		"b41dc78",
		"https://github.com/BrokkAi/bifrost.git",
		"BrokkAi/bifrost",
		dialogsResumeLaunch(),
	)
	complete := dialogsControlKey(' ')

	dashboard.HandlePaste("BrokkAi/bifrost-dev")
	if action := dashboard.HandleKey(complete); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("complete: %#v", action)
	}

	dialogsRepositoryOrigin(t, dashboard).replacement.SetValue("/srv/b")
	if action := dashboard.HandleKey(complete); !reflect.DeepEqual(action, DashboardActionCompletePath{
		Host:   core.CompletionHostLocal{},
		Kind:   core.CompletionKindDirectories,
		Prefix: "/srv/b",
	}) {
		t.Fatalf("complete: %#v", action)
	}
	context := dashboard.PathInputContext()
	dashboard.ApplyPathCompletions(context, "/srv/b", core.PathCompletion{
		Candidates: []string{"/srv/bifrost/", "/srv/bridge/"},
	}, nil)
	if !dialogsRepositoryOrigin(t, dashboard).replacement.IsCompleting() {
		t.Fatal("the completions open")
	}

	dashboard.HandleKey(key(tea.KeyEnter))
	if replacement := dialogsRepositoryOrigin(t, dashboard).replacement.Value(); replacement != "/srv/bifrost/" {
		t.Fatalf("replacement %q", replacement)
	}
}

// Hard-won: bda82985: Notice rows shifted when an age exceeded the fixed eight-cell column.
func TestTheNoticeLogAgeColumnKeepsMessagesAlignedPastOneMinute(t *testing.T) {
	ages := noticeLogAges([]uint64{44, 77, 3_700})
	for _, age := range ages {
		if utf8.RuneCountInString(age) != utf8.RuneCountInString(ages[0]) {
			t.Fatalf("%q", ages)
		}
		if !strings.HasSuffix(age, "ago ") {
			t.Fatalf("%q", ages)
		}
	}
	if !strings.HasPrefix(strings.TrimLeft(ages[0], " "), "44s") {
		t.Fatalf("%q", ages)
	}
}

func TestLaunchFailureSurvivesNoticesAndRetriesOriginalSettingsOnce(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	retry := DashboardActionCreateSession{
		WorkspaceID:      "original-workspace",
		ProfileID:        "codex",
		BundleID:         "project",
		TargetTemplateID: "docker",
	}
	dashboard.ShowLaunchFailure("upload failed", retry)
	dashboard.SetNotice("Quota refreshed")
	terminal := newDialogsTerminal(90, 25)
	terminal.draw(dashboard)
	text := terminal.text()
	for _, wanted := range []string{"Launch failed", "upload failed", "Retry launch"} {
		if !strings.Contains(text, wanted) {
			t.Fatalf("missing %q", wanted)
		}
	}
	dashboard.HandleKey(key(tea.KeyRight))
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, retry) {
		t.Fatalf("Retry launch: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeConfirm); ok {
		t.Fatal("the retry closes the dialog")
	}
}

// A launch refused finally before its session was registered has neither a
// retry nor a failed session to select: the dialog offers Dismiss and
// Settings and says to follow the refusal's guidance.
func TestFinalLaunchFailureOffersNoRetryAndNoFailedSessionToSelect(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowFinalLaunchFailure("Per-session EC2 targets were removed.")
	terminal := newDialogsTerminal(90, 25)
	terminal.draw(dashboard)
	text := terminal.text()
	for _, wanted := range []string{"Launch failed", "Per-session EC2 targets were removed.", "follow the guidance below", "Settings"} {
		if !strings.Contains(text, wanted) {
			t.Fatalf("missing %q:\n%s", wanted, text)
		}
	}
	for _, unwanted := range []string{"Retry launch", "select the failed session"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("offers %q:\n%s", unwanted, text)
		}
	}
	dashboard.HandleKey(key(tea.KeyRight))
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardActionNone{}) {
		t.Fatalf("Settings: %#v", action)
	}
	if _, ok := dashboard.mode.(ModeSetup); !ok {
		t.Fatalf("mode %T, want Settings", dashboard.mode)
	}
}

func TestSuspendSafeFixEntersPendingStateAndRefreshRequiresConfirmation(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	requestID := uint64(77)
	dialog := newConfirmDialog(ConfirmationSuspendSession{
		SessionID:          "session-1",
		RequestID:          requestID,
		ChildWarningTitles: []string{},
		CanPrompt:          true,
	})
	dashboard.mode = ModeConfirm{&dialog}
	dashboard.ApplySuspendPreflight(requestID, core.SuspendPreflight{
		SessionID: "session-1",
		Blockers: []core.SuspendBlocker{{
			Kind:   "hidden_tracked_edits",
			Paths:  []string{"file"},
			Remedy: "Clear flags.",
		}},
	})
	_ = drawn(dashboard, 100, 28)
	action := dashboard.HandleKey(key('f'))
	if !reflect.DeepEqual(action, DashboardAction(DashboardActionResolveSuspendBlockers{SessionID: "session-1", RequestID: requestID})) {
		t.Fatalf("%#v", action)
	}
	pending := func() ConfirmationSuspendSession {
		t.Helper()
		confirm, ok := dashboard.mode.(ModeConfirm)
		if !ok {
			t.Fatalf("mode %#v", dashboard.mode)
		}
		suspend, ok := confirm.confirmation.(ConfirmationSuspendSession)
		if !ok {
			t.Fatalf("%#v", confirm.confirmation)
		}
		return suspend
	}
	if suspend := pending(); !suspend.ResolvingBlockers || suspend.ConfirmingHistoryOnly ||
		suspend.Preflight != nil {
		t.Fatalf("%+v", suspend)
	}
	action = dashboard.ApplySuspendPreflight(requestID, core.SuspendPreflight{SessionID: "session-1"})
	if !reflect.DeepEqual(action, DashboardAction(DashboardActionNone{})) {
		t.Fatalf("%#v", action)
	}
	if suspend := pending(); suspend.ResolvingBlockers || suspend.ConfirmingHistoryOnly ||
		suspend.Preflight == nil {
		t.Fatalf("%+v", suspend)
	}
	confirm, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatal("confirmation")
	}
	if buttons := confirmationButtons(confirm.confirmation); !reflect.DeepEqual(buttons, []string{"Cancel", "Suspend"}) {
		t.Fatalf("%#v", buttons)
	}
}

func TestSuspendHistoryOnlyRequiresSecondConfirmationAndBackReturnsToBlockers(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	confirmation := ConfirmationSuspendSession{
		SessionID:          "session-1",
		RequestID:          77,
		ChildWarningTitles: []string{"child"},
		Preflight: &core.SuspendPreflight{
			Blockers: []core.SuspendBlocker{{
				Kind:   "hidden_tracked_edits",
				Paths:  []string{"file"},
				Remedy: "Clear flags",
			}},
			Interrupting: true,
		},
		CanPrompt: true,
	}
	dashboard.activateConfirmationButton(confirmation, 0)
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %#v", dashboard.mode)
	}
	index := slices.Index(confirmationButtons(confirmation), "Suspend (history only)…")
	if index < 0 {
		t.Fatalf("%q", confirmationButtons(confirmation))
	}
	if action := dashboard.activateConfirmationButton(confirmation, index); !reflect.DeepEqual(action, DashboardAction(DashboardActionNone{})) {
		t.Fatalf("%#v", action)
	}
	rendered := strings.Join(drawn(dashboard, 100, 28), " ")
	if !strings.Contains(rendered, "Discard workspace Git changes") || strings.Contains(rendered, "Save a recovery copy") {
		t.Fatal(rendered)
	}
	current := func(what string) Confirmation {
		t.Helper()
		confirm, ok := dashboard.mode.(ModeConfirm)
		if !ok {
			t.Fatalf("%s: mode %#v", what, dashboard.mode)
		}
		return confirm.confirmation
	}
	if buttons := confirmationButtons(current("confirmation")); !reflect.DeepEqual(buttons, []string{"Back", "Suspend with history only"}) {
		t.Fatalf("%q", buttons)
	}
	dashboard.activateConfirmationButton(current("confirmation"), 0)
	if !slices.Contains(confirmationButtons(current("blockers")), "Suspend (history only)…") {
		t.Fatalf("%q", confirmationButtons(current("blockers")))
	}
	dashboard.activateConfirmationButton(current("blockers"), index)
	action := dashboard.activateConfirmationButton(current("confirmation"), 1)
	want := DashboardAction(DashboardActionSuspend{
		SessionID: "session-1",
		Consent:   core.SuspendConsent{HistoryOnly: true},
	})
	if !reflect.DeepEqual(action, want) {
		t.Fatalf("%#v", action)
	}
}

func TestUsageTimelineRangeAndProviderInteractions(t *testing.T) {
	usage := dashboardWithSession(runningSession())
	usage.beginSessionUsageReport(nil)
	first, _, ok := usage.SessionUsageRequest()
	if !ok {
		t.Fatal("the usage report asks for its rows")
	}
	hours := make([]core.HourlyUsage, 24)
	for i := range hours {
		hours[i] = core.HourlyUsage{
			StartMs:           (490_000 + int64(i)) * core.HourMs,
			KnownCostUsdTicks: 10_000_000_000,
			HasUnknownCost:    false,
		}
	}
	u64 := func(value uint64) *uint64 { return &value }
	u32 := func(value uint32) *uint32 { return &value }
	report := core.SessionUsageReport{
		SinceMs: hours[0].StartMs,
		UntilMs: hours[23].StartMs + core.HourMs,
		Hours:   slices.Clone(hours),
		ProfileProviders: map[string]string{
			"codex":      "OpenAI",
			"payg-codex": "OpenAI",
		},
		QuotaUsage: []core.ProfileQuotaUsage{{
			Profile:             "codex",
			ConsumedBasisPoints: u64(2000),
			CoveredSeconds:      u64(86_400),
			Partial:             false,
			MonthlyPriceUsd:     u32(100),
		}},
		QuotaProjections: []core.ProfileQuotaProjection{{
			ProfileID:        "codex",
			WindowLabel:      "5h",
			IsShortWindow:    true,
			RemainingPercent: 1,
		}},
		RoleChanges: []core.RoleAssignmentChange{{
			ID:          1,
			ChangedAtMs: hours[8].StartMs + 1234,
			Summary:     "Reviewers changed",
		}},
		CostUsdTicks: core.KnownCost(0),
	}
	// timelineReportCopy is report.clone(): the lists are its own.
	timelineReportCopy := func(report core.SessionUsageReport) core.SessionUsageReport {
		report.Hours = slices.Clone(report.Hours)
		report.QuotaUsage = slices.Clone(report.QuotaUsage)
		report.QuotaProjections = slices.Clone(report.QuotaProjections)
		report.ProfileRoleUsage = slices.Clone(report.ProfileRoleUsage)
		report.RoleChanges = slices.Clone(report.RoleChanges)
		return report
	}
	usage.ApplySessionUsageResult(first, timelineReportCopy(report), nil)
	contains := func(screen []string, needle string) bool {
		return slices.ContainsFunc(screen, func(line string) bool { return strings.Contains(line, needle) })
	}
	screen := drawn(usage, 120, 36)
	if !contains(screen, "▲①") {
		t.Fatalf("no change marker:\n%s", strings.Join(screen, "\n"))
	}
	row := func(text string) int {
		t.Helper()
		index := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, text) })
		if index < 0 {
			t.Fatalf("missing %q:\n%s", text, strings.Join(screen, "\n"))
		}
		return index
	}
	blank := func(line string) bool { return strings.Trim(line, " │") == "" }
	totalY, paceRowY, sessionsY := row("Total "), row("Weekly Pace"), row("No sessions match")
	if paceRowY != totalY+2 {
		t.Fatalf("Weekly Pace at %d, Total at %d", paceRowY, totalY)
	}
	if !blank(screen[paceRowY-1]) || !blank(screen[sessionsY-1]) {
		t.Fatalf("no section gaps:\n%s", strings.Join(screen, "\n"))
	}
	noPaceReport := timelineReportCopy(report)
	noPaceReport.QuotaUsage[0].ConsumedBasisPoints = u64(0)
	usage.ApplySessionUsageResult(first, noPaceReport, nil)
	screen = drawn(usage, 120, 36)
	paceY := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, "▾ Weekly Pace") })
	if paceY < 0 {
		t.Fatalf("no Weekly Pace heading:\n%s", strings.Join(screen, "\n"))
	}
	paceX := slices.Index([]rune(screen[paceY]), '▾')
	for _, kind := range []tea.MouseMsg{dialogsLeftDown, dialogsLeftUp} {
		usage.HandleMouse(mouseAt(kind, uv.Pos(paceX, paceY)))
	}
	if collapsed := drawn(usage, 120, 36); !contains(collapsed, "▸ Weekly Pace · Forecast: OpenAI unmeasured") {
		t.Fatalf("provider pace did not collapse:\n%s", strings.Join(collapsed, "\n"))
	}
	usage.HandleKey(key(tea.KeyRight))
	usage.ApplySessionUsageResult(first, timelineReportCopy(report), nil)
	screen = drawn(usage, 120, 36)
	providerY := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, "▸") })
	if providerY < 0 {
		t.Fatalf("no provider row:\n%s", strings.Join(screen, "\n"))
	}
	providerX := slices.Index([]rune(screen[providerY]), '▸')
	click := func(usage *DashboardState, position uv.Position, down, up tea.KeyMod) {
		for _, step := range []struct {
			kind tea.MouseMsg
			mods tea.KeyMod
		}{{dialogsLeftDown, down}, {dialogsLeftUp, up}} {
			mouse := mouseAt(step.kind, position).Mouse()
			mouse.Mod = step.mods
			usage.HandleMouse(mouseLike(step.kind, mouse))
		}
	}
	usage.HandleMouse(mouseAt(tea.MouseWheelMsg{Button: tea.MouseWheelDown}, uv.Pos(providerX, providerY)))
	if !contains(drawn(usage, 120, 36), "▸") {
		t.Fatal("a wheel scroll over the provider rows hid them")
	}
	click(usage, uv.Pos(providerX, providerY), 0, 0)
	screen = drawn(usage, 120, 36)
	if !contains(screen, "External / untracked") {
		t.Fatalf("the provider did not expand:\n%s", strings.Join(screen, "\n"))
	}
	if contains(screen, "1% left") {
		t.Fatalf("the five-hour window counted as the tank:\n%s", strings.Join(screen, "\n"))
	}
	usage.HandleKey(key(tea.KeyLeft))
	screen = drawn(usage, 120, 36)
	if contains(screen, "External / untracked") {
		t.Fatalf("Left did not collapse the provider:\n%s", strings.Join(screen, "\n"))
	}
	withRoles := timelineReportCopy(report)
	withRoles.ProfileRoleUsage = nil
	codex := "codex"
	modelA := "model-a"
	for _, entry := range []struct {
		role core.UsageAgentRole
		cost uint64
	}{{core.UsageAgentRolePrimary, 3}, {core.UsageAgentRoleReviewer, 1}} {
		withRoles.ProfileRoleUsage = append(withRoles.ProfileRoleUsage, core.ProfileRoleUsageEstimate{
			Profile: &codex,
			Role:    entry.role,
			Models: []core.ModelUsageEstimate{{
				Model:        &modelA,
				CostUsdTicks: core.KnownCost(entry.cost),
			}},
			CostUsdTicks: core.KnownCost(entry.cost),
		})
	}
	usage.ApplySessionUsageResult(first, withRoles, nil)
	drawn(usage, 120, 36)
	click(usage, uv.Pos(providerX, providerY), 0, 0)
	expanded := drawn(usage, 120, 36)
	if !slices.ContainsFunc(expanded, func(line string) bool {
		return strings.Contains(line, "Primary agents") && strings.Contains(line, "105%") && strings.Contains(line, "75% share")
	}) {
		t.Fatalf("no primary role row:\n%s", strings.Join(expanded, "\n"))
	}
	if !slices.ContainsFunc(expanded, func(line string) bool {
		return strings.Contains(line, "Reviewers") && strings.Contains(line, "35%") && strings.Contains(line, "25% share")
	}) {
		t.Fatalf("no reviewer role row:\n%s", strings.Join(expanded, "\n"))
	}
	// Hard-won: review-group-3e97d4ef: usage-billed turns stole subscription pace.
	mixed := timelineReportCopy(report)
	mixed.QuotaUsage = append(mixed.QuotaUsage, core.ProfileQuotaUsage{Profile: "payg-codex", NoAllowance: true})
	mixed.ProfileRoleUsage = nil
	for _, entry := range []struct {
		profile string
		role    core.UsageAgentRole
		cost    uint64
	}{{"codex", core.UsageAgentRolePrimary, 3}, {"payg-codex", core.UsageAgentRoleReviewer, 1}} {
		profile := entry.profile
		mixed.ProfileRoleUsage = append(mixed.ProfileRoleUsage, core.ProfileRoleUsageEstimate{
			Profile:      &profile,
			Role:         entry.role,
			Models:       []core.ModelUsageEstimate{{CostUsdTicks: core.KnownCost(entry.cost)}},
			CostUsdTicks: core.KnownCost(entry.cost),
		})
	}
	usage.ApplySessionUsageResult(first, timelineReportCopy(mixed), nil)
	mixedScreen := drawn(usage, 120, 36)
	if !slices.ContainsFunc(mixedScreen, func(line string) bool {
		return strings.Contains(line, "Primary agents") && strings.Contains(line, "140%")
	}) {
		t.Fatalf("no subscription primary pace:\n%s", strings.Join(mixedScreen, "\n"))
	}
	if !slices.ContainsFunc(mixedScreen, func(line string) bool {
		return strings.Contains(line, "Reviewers") && strings.Contains(line, "0%") && strings.Contains(line, "25% share")
	}) {
		t.Fatalf("no usage-billed reviewer row:\n%s", strings.Join(mixedScreen, "\n"))
	}
	mixed.QuotaUsage[0] = core.ProfileQuotaUsage{Profile: "codex", NoAllowance: true}
	mixed.QuotaProjections = nil
	usage.ApplySessionUsageResult(first, timelineReportCopy(mixed), nil)
	paygScreen := drawn(usage, 120, 36)
	if !slices.ContainsFunc(paygScreen, func(line string) bool {
		return strings.Contains(line, "Primary agents") && strings.Contains(line, "payg") && strings.Contains(line, "┄")
	}) {
		t.Fatalf("no payg primary row:\n%s", strings.Join(paygScreen, "\n"))
	}
	usage.HandleKey(key(tea.KeyLeft))
	usage.ApplySessionUsageResult(first, timelineReportCopy(report), nil)
	screen = drawn(usage, 120, 36)
	changeY := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, "Reviewers changed") })
	if changeY < 0 {
		t.Fatalf("no role change row:\n%s", strings.Join(screen, "\n"))
	}
	changeX := slices.Index([]rune(screen[changeY]), '①')
	if changeX < 0 {
		t.Fatalf("no badge on %q", screen[changeY])
	}
	click(usage, uv.Pos(changeX, changeY), 0, 0)
	starts := func(from, through int) core.UsageHours {
		var values []int64
		for _, hour := range hours[from : through+1] {
			values = append(values, hour.StartMs)
		}
		return core.NewUsageHours(values...)
	}
	expectHours := func(query core.SessionUsageQuery, want core.UsageHours) {
		t.Helper()
		if query.HourStartsMs == nil || !slices.Equal(*query.HourStartsMs, want) {
			t.Fatalf("hours %v, want %v", query.HourStartsMs, want)
		}
	}
	generation, query, _ := usage.SessionUsageRequest()
	expectHours(query, starts(8, 23))
	usage.ApplySessionUsageResult(generation, timelineReportCopy(report), nil)
	screen = drawn(usage, 120, 36)
	barY := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, "$0 ") })
	if barY < 0 {
		t.Fatalf("no graph base row:\n%s", strings.Join(screen, "\n"))
	}
	barX := slices.Index([]rune(screen[barY]), '█')
	if barX < 0 {
		t.Fatalf("no bar on %q", screen[barY])
	}
	const pitch = 4
	at := func(i int) uv.Position { return uv.Pos(barX+i*pitch, barY) }
	click(usage, at(2), 0, 0)
	generation, _, _ = usage.SessionUsageRequest()
	usage.ApplySessionUsageResult(generation, timelineReportCopy(report), nil)
	drawn(usage, 120, 36)
	click(usage, at(5), tea.ModShift, 0)
	generation, query, _ = usage.SessionUsageRequest()
	expectHours(query, starts(2, 5))
	usage.ApplySessionUsageResult(generation, timelineReportCopy(report), nil)
	drawn(usage, 120, 36)
	usage.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModShift})
	generation, query, _ = usage.SessionUsageRequest()
	expectHours(query, starts(2, 6))
	usage.ApplySessionUsageResult(generation, timelineReportCopy(report), nil)
	drawn(usage, 120, 36)
	usage.HandleMouse(mouseAt(dialogsLeftDown, at(3)))
	usage.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, at(9)))
	if current, _, _ := usage.SessionUsageRequest(); current != generation {
		t.Fatalf("a drag reloaded before the release: %d, want %d", current, generation)
	}
	usage.HandleMouse(mouseAt(dialogsLeftUp, at(9)))
	after, query, _ := usage.SessionUsageRequest()
	if after != generation+1 {
		t.Fatalf("generation %d, want %d", after, generation+1)
	}
	expectHours(query, starts(3, 9))
}

// A drag across the hour chart only previews its range; releasing outside
// the chart discards the preview without touching the report query.
// Hard-won: review-group-e0d8539b: the drag mutated the live query, and a release off the chart still committed it.
func TestUsageHourDragReleasedOutsideTheChartKeepsTheQuery(t *testing.T) {
	usage := dashboardWithSession(runningSession())
	usage.beginSessionUsageReport(nil)
	first, _, _ := usage.SessionUsageRequest()
	hours := make([]core.HourlyUsage, 24)
	for i := range hours {
		hours[i] = core.HourlyUsage{
			StartMs:           (490_000 + int64(i)) * core.HourMs,
			KnownCostUsdTicks: 10_000_000_000,
			HasUnknownCost:    false,
		}
	}
	report := core.SessionUsageReport{
		SinceMs:      hours[0].StartMs,
		UntilMs:      hours[23].StartMs + core.HourMs,
		Hours:        slices.Clone(hours),
		CostUsdTicks: core.KnownCost(0),
	}
	usage.ApplySessionUsageResult(first, report, nil)
	screen := drawn(usage, 120, 36)
	barY := slices.IndexFunc(screen, func(line string) bool { return strings.Contains(line, "$0 ") })
	if barY < 0 {
		t.Fatalf("no graph base row:\n%s", strings.Join(screen, "\n"))
	}
	barX := slices.Index([]rune(screen[barY]), '█')
	if barX < 0 {
		t.Fatalf("no bar on %q", screen[barY])
	}
	const pitch = 4
	at := func(i int) uv.Position { return uv.Pos(barX+i*pitch, barY) }
	usage.HandleMouse(mouseAt(dialogsLeftDown, at(2)))
	usage.HandleMouse(mouseAt(dialogsLeftUp, at(2)))
	generation, query, _ := usage.SessionUsageRequest()
	if query.HourStartsMs == nil {
		t.Fatal("no hour selected")
	}
	selected := slices.Clone(*query.HourStartsMs)
	if want := core.NewUsageHours(hours[2].StartMs); !slices.Equal(selected, want) {
		t.Fatalf("selected %v, want %v", selected, want)
	}
	usage.ApplySessionUsageResult(generation, report, nil)
	drawn(usage, 120, 36)

	usage.HandleMouse(mouseAt(dialogsLeftDown, at(3)))
	usage.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, at(9)))
	during, query, _ := usage.SessionUsageRequest()
	if during != generation {
		t.Fatalf("a drag must not reload the report: %d, want %d", during, generation)
	}
	if query.HourStartsMs == nil || !slices.Equal(*query.HourStartsMs, selected) {
		t.Fatalf("a drag previews its range without changing the query: %v", query.HourStartsMs)
	}
	usage.HandleMouse(mouseAt(dialogsLeftUp, uv.Pos(at(9).X, barY+5)))
	after, query, _ := usage.SessionUsageRequest()
	if after != generation {
		t.Fatalf("a release outside the chart commits nothing: %d, want %d", after, generation)
	}
	if query.HourStartsMs == nil || !slices.Equal(*query.HourStartsMs, selected) {
		t.Fatalf("hours %v, want %v", query.HourStartsMs, selected)
	}
}

// Exhaustion ahead of the reset is a warning even at a "safe" weekly pace.
// Hard-won: review-group-e0d8539b: "dry in ..." at pace ≤ 105% rendered like "on pace · safe".
func TestUsageDryForecastAtASafePaceIsStyledAsAWarning(t *testing.T) {
	usage := dashboardWithSession(runningSession())
	usage.beginSessionUsageReport(nil)
	first, _, _ := usage.SessionUsageRequest()
	now := int64(core.EpochSeconds())
	u64 := func(value uint64) *uint64 { return &value }
	u32 := func(value uint32) *uint32 { return &value }
	resets := now + 3*86_400
	report := core.SessionUsageReport{
		ProfileProviders: map[string]string{
			"claude": "Anthropic",
			"codex":  "OpenAI",
		},
		QuotaUsage: []core.ProfileQuotaUsage{
			// Anthropic sorts ahead of OpenAI so OpenAI is not the selected
			// row (row 0) whose selection highlight overrides cell
			// foreground.
			{Profile: "claude", ConsumedBasisPoints: u64(5_000), CoveredSeconds: u64(604_800), Partial: false, MonthlyPriceUsd: u32(100)},
			{Profile: "codex", ConsumedBasisPoints: u64(10_000), CoveredSeconds: u64(604_800), Partial: false, MonthlyPriceUsd: u32(100)},
		},
		QuotaProjections: []core.ProfileQuotaProjection{{
			ProfileID:            "codex",
			WindowLabel:          "Week",
			IsShortWindow:        false,
			RemainingPercent:     10,
			ResetsAtEpochSeconds: &resets,
		}},
		CostUsdTicks: core.KnownCost(0),
	}
	usage.ApplySessionUsageResult(first, report, nil)
	terminal := newDialogsTerminal(120, 36)
	terminal.draw(usage)
	position := point(bufferLines(terminal.buffer), "dry in")
	if got, want := chat.CellStyle(terminal.buffer.CellAt(position.X, position.Y)).Fg, chat.ThemePalette().Warning; got != want {
		t.Fatalf("dry forecast foreground %v, want %v", got, want)
	}
}

// Hard-won: #1765: retrying an interrupt refusal must preserve the user's consent.
func TestSuspendInterruptConfirmationPreservesConsentAndShortcuts(t *testing.T) {
	consent := core.SuspendConsent{
		DiscardUntracked: true, AbortOperations: true,
		HistoryOnly: true,
	}
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.ShowSuspendInterruptConfirmation("session-1", "pass --interrupt", consent)
	terminal := newDialogsTerminal(120, 30)
	terminal.draw(dashboard)
	text := strings.Join(bufferLines(terminal.buffer), "")
	for _, expected := range []string{"pass --interrupt", "Cancel", "Retry", "Interrupt & suspend"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("%q missing from %s", expected, text)
		}
	}
	if action := dashboard.HandleKey(key('c')); !reflect.DeepEqual(action, DashboardAction(DashboardActionNone{})) {
		t.Fatalf("%#v", action)
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %#v", dashboard.mode)
	}
	dashboard.ShowSuspendInterruptConfirmation("session-1", "pass --interrupt", consent)
	if action := dashboard.HandleKey(key('r')); !reflect.DeepEqual(action, DashboardAction(DashboardActionSuspend{
		SessionID: "session-1",
		Consent:   consent,
	})) {
		t.Fatalf("%#v", action)
	}
	dashboard.ShowSuspendInterruptConfirmation("session-1", "pass --interrupt", consent)
	interrupting := consent
	interrupting.Interrupt = true
	if action := dashboard.HandleKey(key('i')); !reflect.DeepEqual(action, DashboardAction(DashboardActionSuspend{
		SessionID: "session-1",
		Consent:   interrupting,
	})) {
		t.Fatalf("%#v", action)
	}
}

// Hard-won: #1765: history-only confirmation leaves interrupt unset so active work prompts explicitly.
func TestSuspendHistoryOnlyConfirmationRequiresExplicitInterrupt(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dialog := newConfirmDialog(ConfirmationSuspendSession{
		SessionID:             "session-1",
		RequestID:             1,
		ChildWarningTitles:    []string{},
		Preflight:             &core.SuspendPreflight{Interrupting: true},
		CanPrompt:             true,
		ConfirmingHistoryOnly: true,
	})
	dashboard.mode = ModeConfirm{&dialog}
	dashboard.HandleKey(key(tea.KeyRight))
	if action := dashboard.HandleKey(key(tea.KeyEnter)); !reflect.DeepEqual(action, DashboardAction(DashboardActionSuspend{
		SessionID: "session-1",
		Consent:   core.SuspendConsent{Interrupt: false, HistoryOnly: true},
	})) {
		t.Fatalf("%#v", action)
	}
}

// Hard-won: #1765: untracked files need explicit discard consent.
func TestSuspendConfirmsDiscardAndAbortWithoutInterrupt(t *testing.T) {
	operation := core.GitOperation{Kind: core.GitOperationKindMerge}
	preflight := core.SuspendPreflight{
		Untracked: []core.UntrackedPath{{
			Path: "secret",
		}},
		KeepDirs:     []core.KeepDir{{Title: "This session"}},
		Operations:   []core.GitOperation{operation},
		Interrupting: true,
	}
	dashboard := dashboardWithSession(runningSession())
	dialog := newConfirmDialog(ConfirmationSuspendSession{
		SessionID:          "session-1",
		RequestID:          1,
		ChildWarningTitles: []string{},
		Preflight:          &preflight,
		CanPrompt:          true,
	})
	dashboard.mode = ModeConfirm{&dialog}
	dashboard.HandleKey(key(tea.KeyRight))
	suspend, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionSuspend)
	if !ok {
		t.Fatal("expected suspend after confirmation")
	}
	consent := suspend.Consent
	if !consent.DiscardUntracked || !consent.AbortOperations {
		t.Fatalf("%#v", consent)
	}
	if consent.Interrupt || consent.WithoutCheckpoint || consent.HistoryOnly {
		t.Fatalf("%#v", consent)
	}
}

func suspendWithKeep(t *testing.T) (*DashboardState, *DashboardActionListKeep) {
	t.Helper()
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	id := suspendPreflightRequest(t, d.DispatchCommand(CommandIdSuspendSession), "session-1")
	a := d.ApplySuspendPreflight(id, core.SuspendPreflight{SessionID: "session-1", KeepDirs: []core.KeepDir{{SessionID: "session-1", Title: "This session", Path: "/repo/.mj/keep/session-1"}}})
	drawn(d, 80, 24)
	return d, a.(*DashboardActionListKeep)
}

func TestSuspendKeepDropsLateListings(t *testing.T) {
	d, first := suspendWithKeep(t)
	d.HandleKey(key(tea.KeyTab))
	d.HandleKey(key(tea.KeyLeft))
	if first.Context.Err() == nil {
		t.Fatal("left directory without cancelling request")
	}
	second := d.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep)
	d.ApplyKeepListing(first, wiretypes.SessionListing{}, errors.New("stale"))
	if lines := strings.Join(drawn(d, 80, 24), "\n"); !strings.Contains(lines, "Loading…") || strings.Contains(lines, "stale") {
		t.Fatal(lines)
	}
	d.HandleKey(key(tea.KeyEscape))
	d.ApplyKeepListing(second, wiretypes.SessionListing{}, errors.New("closed"))
	if second.Context.Err() == nil || !isDashboardMode(d) {
		t.Fatal("listing survived closing the dialog")
	}
}

func TestSuspendKeepRepeatedNameAcrossPages(t *testing.T) {
	d, first := suspendWithKeep(t)
	total := uint64(102)
	duplicate := wiretypes.ListedEntry{Name: "twice.txt", Kind: wiretypes.ListedKindFile}
	d.ApplyKeepListing(first, wiretypes.SessionListing{Entries: []wiretypes.ListedEntry{duplicate}, Total: &total}, nil)
	at := point(drawn(d, 80, 24), "... and 101 more")
	more := paneControlsClick(d, at).(*DashboardActionListKeep)
	d.ApplyKeepListing(more, wiretypes.SessionListing{Entries: []wiretypes.ListedEntry{duplicate, {Name: "once.txt", Kind: wiretypes.ListedKindFile}}, Total: &total}, nil)
	lines := strings.Join(drawn(d, 80, 24), "\n")
	if strings.Count(lines, "twice.txt") != 1 || !strings.Contains(lines, "once.txt") || !strings.Contains(lines, "... and 99 more") {
		t.Fatal(lines)
	}
	d.HandleKey(key(tea.KeyEnd))
	next := d.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep)
	if next.Offset != 3 || next.Limit != 100 {
		t.Fatalf("wrong page after duplicate: %#v", next)
	}
	d.CancelModal()
}

func TestSuspendKeepOpensNamesThatAreNotUTF8(t *testing.T) {
	d, first := suspendWithKeep(t)
	total := uint64(3)
	entry := func(encoded string) wiretypes.ListedEntry {
		return wiretypes.ListedEntry{Name: "bad\uFFFD", EncodedPath: first.Path + "/bad" + encoded, Kind: wiretypes.ListedKindDirectory}
	}
	d.ApplyKeepListing(first, wiretypes.SessionListing{Entries: []wiretypes.ListedEntry{entry("%FE"), entry("%FF"), entry("%")}, Total: &total}, nil)
	if lines := strings.Join(drawn(d, 80, 24), "\n"); !strings.Contains(lines, `"bad\xfe"/`) || !strings.Contains(lines, `"bad\xff"/`) || strings.Count(lines, "bad\uFFFD/") != 1 {
		t.Fatal(lines)
	}
	d.HandleKey(key(tea.KeyTab))
	d.HandleKey(key(tea.KeyEnd))
	// A path that does not decode never opens the directory that reads the same.
	if opened, ok := d.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep); ok {
		t.Fatalf("%q", opened.Path)
	}
	if lines := strings.Join(drawn(d, 80, 24), "\n"); !strings.Contains(lines, "invalid URL escape") {
		t.Fatal(lines)
	}
	d.HandleKey(key(tea.KeyUp))
	if opened := d.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep); opened.Path != first.Path+"/bad\xff" {
		t.Fatalf("%q", opened.Path)
	}
	if lines := strings.Join(drawn(d, 80, 24), "\n"); !strings.Contains(lines, `This session/"bad\xff"/`) {
		t.Fatal(lines)
	}
	d.CancelModal()
}

func TestSuspendKeepFailureAllowsRetryAndSuspend(t *testing.T) {
	d, first := suspendWithKeep(t)
	failure := errors.New("listing failed")
	d.ApplyKeepListing(first, wiretypes.SessionListing{}, failure)
	if lines := strings.Join(drawn(d, 80, 24), "\n"); !strings.Contains(lines, "listing failed") || !strings.Contains(lines, "Retry") {
		t.Fatal(lines)
	}
	d.HandleKey(key(tea.KeyTab))
	retry := d.HandleKey(key(tea.KeyEnter)).(*DashboardActionListKeep)
	if retry.Path != first.Path || retry.Offset != 0 || retry.Limit != 30 {
		t.Fatalf("retry: %#v", retry)
	}
	d.ApplyKeepListing(retry, wiretypes.SessionListing{}, failure)
	lines := drawn(d, 60, 12)
	clicked := clickDialogLabel(d, lines, "Retry").(*DashboardActionListKeep)
	if clicked.Path != first.Path || clicked.Offset != 0 {
		t.Fatalf("clicked retry: %#v", clicked)
	}
	d.ApplyKeepListing(clicked, wiretypes.SessionListing{}, failure)
	// The list still has the focus; the button's letter works from there.
	if a, ok := d.HandleKey(key('d')).(DashboardActionSuspend); !ok || a.SessionID != "session-1" {
		t.Fatalf("listing failure prevented suspend: %#v", a)
	}
}

func TestLateTargetTestResultAfterRetry(t *testing.T) {
	for _, how := range []string{"cancel", "reopen"} {
		t.Run(how, func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			d.beginTargetActions()
			start := func() DashboardActionTestTarget {
				return clickDialogLabel(d, drawn(d, 120, 34), "Test").(DashboardActionTestTarget)
			}
			first := start()
			var cancel DashboardAction
			if how == "cancel" {
				cancel = d.cancelTargetTest()
			} else {
				cancel = d.HandleKey(key(tea.KeyEscape))
				d.beginTargetActions()
			}
			if cancel != (DashboardActionCancelTargetTest{Run: first.Run}) {
				t.Fatalf("cancel action = %#v", cancel)
			}
			second := start()
			d.ApplyTargetTest(first.Run, nil, errors.New("machine request cancelled"))
			if !d.targetTestRunning() || d.mode.(ModeTargetActions).result != nil {
				t.Fatal("cancelled test displaced the retry")
			}
			d.ApplyTargetTest(second.Run, nil, nil)
			result := d.mode.(ModeTargetActions).result
			if d.targetTestRunning() || result == nil || result.targetID != "podman" || result.failure != nil {
				t.Fatalf("retry result = %#v", result)
			}
		})
	}
}

func TestConfigReloadDuringTargetRename(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.beginTargetActions()
	rename := func() {
		clickDialogLabel(d, drawn(d, 120, 34), "Rename")
		if editor := d.mode.(ModeConfigId); editor.oldID != "podman" {
			t.Fatalf("renaming %q", editor.oldID)
		}
	}
	rename()
	added := config()
	added.Targets["alpha"] = added.Targets["podman"]
	d.installConfig(added)
	d.HandleKey(key(tea.KeyEscape))
	rename()

	removed := config()
	removed.Targets["alpha"] = removed.Targets["podman"]
	delete(removed.Targets, "podman")
	openSettingsFromLaunchFailure(t, d)
	d.SetupSaved(setupDialogMut(d.mode).generation, removed, false, nil)
	dialog := d.mode.(ModeTargetActions)
	if dialog.targetIndex != 0 || !slices.Equal(dialog.targetIDs, []string{"alpha"}) || !dialog.form.IsFocused(DialogControlTargetList) {
		t.Fatalf("stale rename destination: %#v", dialog.TargetActionsDialog)
	}
}

func TestConfigReloadDuringTargetTest(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.beginTargetActions()
	run := clickDialogLabel(d, drawn(d, 120, 34), "Test").(DashboardActionTestTarget)
	openSettingsFromLaunchFailure(t, d)
	empty := config()
	clear(empty.Targets)
	d.SetConfig(empty)
	d.ApplyTargetTest(run.Run, nil, nil)
	d.HandleKey(key(tea.KeyEscape))
	dialog := d.mode.(ModeTargetActions)
	if len(dialog.targetIDs) != 0 || dialog.testing != nil || dialog.result == nil || dialog.result.targetID != run.TargetID {
		t.Fatalf("lost test result on empty list: %#v", dialog.TargetActionsDialog)
	}
	d.installConfig(config())
	if dialog.targetIDs[dialog.targetIndex] != run.TargetID {
		t.Fatalf("target list failed to repopulate: %v", dialog.targetIDs)
	}
}

func TestConfigReloadRemovesProfileBeingRenamed(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.mode = ModeConfigId{&ConfigIdEditor{kind: ConfigEntryKindProfile, oldID: "claude-1"}}
	updated := config()
	delete(updated.Profiles, "claude-1")
	d.installConfig(updated)
	if !isMode[ModeDashboard](d.mode) {
		t.Fatalf("removed profile still editable: %T", d.mode)
	}
}
