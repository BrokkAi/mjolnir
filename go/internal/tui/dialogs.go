// Port of mj-tui/src/dialogs.rs.
//
// Modal dialogs: session import, confirmations, and the rename editor.
//
// Rust keeps each dialog's form in a RefCell so rendering through `&self`
// can update it; Go methods take pointers, so the form is a plain
// chat.Dialog value and each dialog's Clone deep-copies it, as Rust's derived
// Clone does. Cell fields are plain values for the same reason.
//
// The submodules are dialogs_render.go, dialogs_container.go and
// dialogs_git_identity.go.

package tui

import (
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const importStallWarningAfter = 10 * time.Second

// DialogControl is a stable control identity used by the standard dashboard
// dialogs.
//
// Each dialog owns its own chat.Dialog, so the shared identities can be
// reused across modes while retaining focus and pointer state during
// redraws. Rust's data-carrying ConfirmButton(usize) variant is
// DialogControlConfirmButton(index): the indices after every unit variant,
// so the identity stays a comparable value.
type DialogControl int

const (
	DialogControlField DialogControl = iota
	DialogControlCancel
	DialogControlSave
	DialogControlPrimary
	DialogControlTargetList
	DialogControlTargetRename
	DialogControlTargetTest
	DialogControlTargetSettings
	DialogControlImportManagedWorktree
	DialogControlImportCancel
	DialogControlImportContinue
	DialogControlWebRetry
	DialogControlWebAnotherPort
	DialogControlWebInspect
	DialogControlWebNextProcess
	DialogControlWebStop
	DialogControlWebConfirmStop
	DialogControlWebCancelStop
	DialogControlChangedFilesRefresh
	DialogControlChangedFilesClose
	DialogControlNoticeLogClose
	DialogControlSessionCpuReportTabs
	DialogControlSessionCpuReportRows
	DialogControlSessionCpuReportHourly
	DialogControlSessionCpuReportRecent
	DialogControlSessionCpuReportClose
	DialogControlKeep
	DialogControlRestoreEdits
	// dialogControlConfirmButtonBase is ConfirmButton(0); ConfirmButton(n)
	// follows it.
	dialogControlConfirmButtonBase
)

// DialogControlConfirmButton is the confirmation button at index, Cancel
// first (Rust's DialogControl::ConfirmButton(usize)).
func DialogControlConfirmButton(index int) DialogControl {
	return dialogControlConfirmButtonBase + DialogControl(index)
}

// confirmButtonIndex is the index of a ConfirmButton control, false for
// every other control.
func (c DialogControl) confirmButtonIndex() (int, bool) {
	if c < dialogControlConfirmButtonBase {
		return 0, false
	}
	return int(c - dialogControlConfirmButtonBase), true
}

// ImportSessionOption is one native harness session the import list offers.
type ImportSessionOption struct {
	NativeSessionID string
	Title           string
	// Cwd is the working directory the harness recorded, as `cwd` shows it on
	// this machine. ProjectDirectory is its display form.
	Cwd               string
	ProjectDirectory  string
	Details           string
	UnavailableReason *string
	// MissingGitRepo says the reason is that Cwd is in no Git repository. The
	// resume dialog chooses its button by this fact, not by matching the
	// reason's text, which is in the language of the process that scanned.
	MissingGitRepo bool
	// LastActivityMs is when the harness last wrote this session's file, in
	// epoch milliseconds. The resume dialog sorts hel records and native
	// sessions against each other and renders their activity in one column,
	// so the raw instant travels alongside the details.
	LastActivityMs int64
	// NativelyArchived is archived inside the harness itself; only Codex
	// reports this. Hel mirrors it one way and never writes the harness home
	// back.
	NativelyArchived bool
}

// ImportScan is where one profile's native session scan stands. Completion
// is its own state, so a result that carries no counts cannot read as "not
// started". The variants are ImportScanPending, ImportScanRunning,
// ImportScanDone and ImportScanFailed.
//
//sumtype:decl
type ImportScan interface{ isImportScan() }

// ImportScanPending: the scan has not reported anything yet. It is also what
// a profile option with no Scan reads as.
type ImportScanPending struct{}

// ImportScanRunning: the scan has looked at Scanned of Total sessions.
type ImportScanRunning struct{ Scanned, Total int }

// ImportScanDone: the scan finished having covered Total sessions.
type ImportScanDone struct{ Total int }

// ImportScanFailed: the scan ended with this error.
type ImportScanFailed struct{ Message string }

func (ImportScanPending) isImportScan() {}
func (ImportScanRunning) isImportScan() {}
func (ImportScanDone) isImportScan()    {}
func (ImportScanFailed) isImportScan()  {}

// ImportProfileOption is one profile's native sessions in the import list.
type ImportProfileOption struct {
	ProfileID   string
	HarnessKind core.HarnessKind
	Sessions    []ImportSessionOption
	// Scan is the profile's scan state; nil reads as ImportScanPending.
	Scan ImportScan
}

// scanState is the profile's Scan, with the zero value read as Pending.
func (p *ImportProfileOption) scanState() ImportScan {
	if p.Scan == nil {
		return ImportScanPending{}
	}
	return p.Scan
}

// NoticeLogDialog is the notice log: the last notices the footer showed,
// newest first, so a burst of background failures that overwrote each other
// can still be read.
type NoticeLogDialog struct {
	// scroll is the first wrapped line drawn.
	scroll int
	// maxScroll is the largest useful scroll, measured by the renderer at its
	// width.
	maxScroll int
	form      chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *NoticeLogDialog) Clone() NoticeLogDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

// SessionCpuReportDialog is the CPU-by-session report.
type SessionCpuReportDialog struct {
	// machineKey is the selected machine's identity, which survives CPU
	// re-sorting and tab list changes.
	machineKey *string
	// selectedSessionID is the selected session's identity, which survives
	// live CPU re-sorting.
	selectedSessionID *string
	// selectedRow is used to choose the nearest row if the selected session
	// leaves the report.
	selectedRow int
	// metric is the figure the report shows, sorts by and totals.
	metric CpuMetric
	form   chat.Dialog[DialogControl]
}

// newSessionCpuReportDialog is SessionCpuReportDialog::new: the default
// report with the session rows focused.
func newSessionCpuReportDialog() SessionCpuReportDialog {
	dialog := SessionCpuReportDialog{form: chat.NewDialog[DialogControl]()}
	dialog.form.Focus(DialogControlSessionCpuReportRows)
	return dialog
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *SessionCpuReportDialog) Clone() SessionCpuReportDialog {
	clone := *d
	if d.machineKey != nil {
		key := *d.machineKey
		clone.machineKey = &key
	}
	if d.selectedSessionID != nil {
		id := *d.selectedSessionID
		clone.selectedSessionID = &id
	}
	clone.form = d.form.Clone()
	return clone
}

// ChangedFilesDialog is the changed-files overlay for one session. The data
// lives on the dashboard (`gitStatus`), so a probe that answers while the
// overlay is open, or after it closed, lands in the same place.
type ChangedFilesDialog struct {
	sessionID string
	form      chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *ChangedFilesDialog) Clone() ChangedFilesDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

// RenameEditor renames one session.
type RenameEditor struct {
	sessionID string
	// sessionName is the name the Sessions list shows, which the dialog
	// names it by.
	sessionName string
	title       chat.TextInput
	form        chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (e *RenameEditor) Clone() RenameEditor {
	clone := *e
	clone.form = e.form.Clone()
	return clone
}

// ConfigEntryKind is what a ConfigIdEditor renames.
type ConfigEntryKind int

const (
	ConfigEntryKindProfile ConfigEntryKind = iota
	ConfigEntryKindTarget
)

// ConfigIdEditor renames a profile or target id.
type ConfigIdEditor struct {
	// returnTo is the target actions dialog the rename was opened from, which
	// a cancelled rename returns to; nil when it was opened directly.
	returnTo *TargetActionsDialog
	kind     ConfigEntryKind
	oldID    string
	value    chat.TextInput
	form     chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form and the return dialog are copied,
// not shared.
func (e *ConfigIdEditor) Clone() ConfigIdEditor {
	clone := *e
	if e.returnTo != nil {
		parent := e.returnTo.Clone()
		clone.returnTo = &parent
	}
	clone.form = e.form.Clone()
	return clone
}

// targetTestResult is Rust's `(String, Result<(), String>)`: the target a
// test ran on and its outcome.
type targetTestResult struct {
	warnings []string
	targetID string
	// failure is the error text; nil when the target was ready.
	failure *string
	// cancelled marks a test the person cancelled; it then names no target
	// and has no failure.
	cancelled bool
}

// TargetActionsDialog lists the configured targets with rename, test and
// settings actions.
type TargetActionsDialog struct {
	targetIDs   []string
	targetIndex int
	form        chat.Dialog[DialogControl]
	testing     *DashboardActionTestTarget
	result      *targetTestResult
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *TargetActionsDialog) Clone() TargetActionsDialog {
	clone := *d
	clone.targetIDs = append([]string(nil), d.targetIDs...)
	clone.form = d.form.Clone()
	return clone
}

// WebDialog shows how to reach the web viewer, or why it could not start.
type WebDialog struct {
	decisionID, artifactID string
	loading                bool
	viewerURL              *string
	viewerCode             *string
	fallbackReason         *string
	message                *string
	qr                     *string
	failedAddress          *netip.AddrPort
	portConflict           bool
	inspecting             bool
	listeners              []client.WebListenerProcess
	listenerIndex          int
	inspectionMessage      *string
	confirmStop            *client.WebListenerProcess
	form                   chat.Dialog[DialogControl]
}

// webDialogLoading is WebDialog::loading: the dialog while the viewer
// starts.
func webDialogLoading() WebDialog {
	return WebDialog{
		loading: true,
		form:    dialogForm([]DialogControl{DialogControlWebRetry}, DialogControlWebRetry),
	}
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *WebDialog) Clone() WebDialog {
	clone := *d
	clone.listeners = append([]client.WebListenerProcess(nil), d.listeners...)
	clone.form = d.form.Clone()
	return clone
}

// buttonRows is the dialog's footer: one row of buttons per line.
func (d *WebDialog) buttonRows() [][]chat.ButtonSpec[DialogControl] {
	if d.confirmStop != nil {
		return [][]chat.ButtonSpec[DialogControl]{{
			{ID: DialogControlWebCancelStop, Label: l10n.T("Cancel"), Enabled: true},
			{ID: DialogControlWebConfirmStop, Label: l10n.T("Stop and retry"), Enabled: true},
		}}
	}
	if d.loading || d.failedAddress == nil {
		// One empty row: the footer keeps its height while nothing is
		// actionable.
		return [][]chat.ButtonSpec[DialogControl]{nil}
	}
	rows := [][]chat.ButtonSpec[DialogControl]{{
		{ID: DialogControlWebAnotherPort, Label: l10n.T("Use another port"), Enabled: !d.inspecting},
		{ID: DialogControlWebRetry, Label: l10n.T("Retry"), Enabled: !d.inspecting},
	}}
	if d.listenerIndex >= 0 && d.listenerIndex < len(d.listeners) {
		process := d.listeners[d.listenerIndex]
		buttons := []chat.ButtonSpec[DialogControl]{{
			ID:      DialogControlWebStop,
			Label:   l10n.T("Stop server…"),
			Enabled: process.StopDisabledReason == nil,
		}}
		if len(d.listeners) > 1 {
			buttons = append(buttons, chat.ButtonSpec[DialogControl]{ID: DialogControlWebNextProcess, Label: l10n.T("Next process"), Enabled: true})
		}
		rows = append(rows, buttons)
	}
	var footer []chat.ButtonSpec[DialogControl]
	if d.portConflict {
		footer = append(footer, chat.ButtonSpec[DialogControl]{ID: DialogControlWebInspect, Label: l10n.T("Inspect port"), Enabled: !d.inspecting})
	}
	rows = append(rows, footer)
	return rows
}

func (d *WebDialog) defaultControl() DialogControl {
	switch {
	case d.confirmStop != nil:
		return DialogControlWebCancelStop
	case d.failedAddress != nil && !d.loading && !d.inspecting:
		return DialogControlWebAnotherPort
	default:
		return DialogControlWebRetry
	}
}

func (d *WebDialog) resetForm() {
	var controls []DialogControl
	for _, row := range d.buttonRows() {
		for _, button := range row {
			controls = append(controls, button.ID)
		}
	}
	d.form = dialogForm(controls, d.defaultControl())
}

// RepositoryOriginDialog asks for a replacement origin when the configured
// source lacks a checkpoint's base commit.
type RepositoryOriginDialog struct {
	previous            Mode
	preflightGeneration uint64
	sessionID           string
	repositoryID        string
	missingCommit       string
	archivedOrigin      string
	configuredOrigin    string
	submitting          bool
	replacement         chat.PathInput
	error               *string
	form                chat.Dialog[DialogControl]
	launch              DashboardAction
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *RepositoryOriginDialog) Clone() RepositoryOriginDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

// Confirmation is what a confirmation dialog asks about. One struct per Rust
// variant; a nil DashboardAction or Mode field is Rust's None.
//
//sumtype:decl
type Confirmation interface {
	isConfirmation()
}

type ConfirmationRepairRepositoryRemotes struct {
	Action   DashboardAction
	Repairs  []core.LocalRemoteRepair
	Previous Mode
}

type ConfirmationConfigurationRepair struct {
	SessionID string
	Error     string
	Previous  Mode
}

type ConfirmationLaunchFailed struct {
	Error string
	// Retry is the launch to retry; nil when there is none.
	Retry DashboardAction
	// Final is a launch the daemon refused finally: the same settings
	// cannot succeed, so the dialog offers no retry and says to follow the
	// refusal's guidance instead.
	Final bool
	// Kept is a final refusal of a session the daemon had registered, which
	// stays as a failed session for the person to remove.
	Kept     bool
	Previous Mode
}

// ConfirmationImportFailed is a session import that stopped with an error.
// The person was waiting on the import dialog, so the reason stays on screen
// until dismissed rather than going only to the footer.
type ConfirmationImportFailed struct {
	Error    string
	Previous Mode
}

// ConfirmationDismiss is a standard modal dismissal that may need to protect
// an in-memory draft or a running operation. The held mode is restored by
// the safe answer.
type ConfirmationDismiss struct {
	Mode   Mode
	Intent DismissalIntent
}

type ConfirmationInstallMbx struct {
	Generation uint64
	// Key is a serde_json::Value in the settings form (see client's
	// settings.go).
	Key            any
	MachineID      string
	Machine        core.Machine
	Host           string
	Upgrading      bool
	ProfileFile    string
	ProfileWarning *string
	ManualPathLine *string
	Previous       Mode
}

type ConfirmationCloseFailed struct {
	SessionID string
	Error     string
	Previous  Mode
}

// ConfirmationSuspendInterrupt is a suspension the worker refused because a
// turn was running: wait and retry, or interrupt it and suspend now.
type ConfirmationSuspendInterrupt struct {
	SessionID string
	Error     string
	Consent   core.SuspendConsent
	Previous  Mode
}

type ConfirmationSuspendSession struct {
	// A late refusal can interrupt another dialog.
	Previous  Mode
	SessionID string
	RequestID uint64
	// ChildWarningTitles lists the titles (or IDs) for the unfinished
	// children in the preflight.
	ChildWarningTitles  []string
	Preflight           *core.SuspendPreflight
	ViewingAllUntracked bool
	keep                *keepBrowser
	// CanPrompt says whether the session can take a prompt asking it to fix
	// its blockers (it is neither stopped nor lost).
	CanPrompt bool
	// ResolvingBlockers is set while Mjolnir fixes the safe blockers.
	ResolvingBlockers bool
	// Interrupt carries explicit consent from an earlier Suspend attempt.
	Interrupt bool
	// ConfirmingHistoryOnly is the second step of a history-only suspend.
	ConfirmingHistoryOnly bool
}

// ConfirmationInterruptWork is stop or restart asked for while the agent is
// mid-turn. An idle session stops without asking; this exists for the one
// case a mis-click costs work in progress.
type ConfirmationInterruptWork struct {
	SessionID string
	Restart   bool
}

type ConfirmationRestartAgent struct {
	SessionID    string
	Interrupting bool
}

type ConfirmationRestartContainer struct {
	SessionID   string
	Preview     core.ContainerUpgradePreview
	UpgradeOnly bool
}

// ConfirmationInterruptAll is Interrupt all, with what was running when it
// opened. The targets are found again on confirm, since turns end while the
// dialog is open.
type ConfirmationInterruptAll struct {
	SessionID        string
	ParentRunning    bool
	SubagentsRunning int
}

type ConfirmationForceDestroy struct {
	SessionID string
}

type ConfirmationDestroyStopped struct {
	SessionID string
	// Previous is the resume dialog to return to, so confirming or cancelling
	// destruction leaves the user where they were; nil when the confirmation
	// did not come from one.
	Previous Mode
}

// ConfirmationRecoverFailed is Enter on a failed session. Opening its
// conversation and recovering it are both reasonable answers, and recovery
// replaces the target, so the surface asks rather than guessing.
type ConfirmationRecoverFailed struct {
	SessionID string
	Error     *string
	// Recoverable says whether an environment can be repaired or a verified
	// archive restored.
	Recoverable  bool
	RetryLaunch  bool
	DestroyOnly  bool
	RetryUpgrade bool
	// Refusal is why Resume refuses the recovery copy an unrecoverable
	// session holds, empty when it holds none.
	Refusal string
}

// ConfirmationConvertRawCheckout is a resume that moves a local checkout into
// an isolated workspace. The preflight already produced the receipt and the
// preview; this asks the person to agree to what travels before anything is
// stopped.
type ConfirmationConvertRawCheckout struct {
	Launch   DashboardAction
	Receipt  core.ResumeRepositorySourceReceipt
	Preview  core.RawConversionPreview
	Previous Mode
}

// ConfirmationRecoverMove is a Move that left a verified checkpoint or a
// ready destination that needs an explicit same-destination retry. Resume
// with the source settings is deliberately hidden while queue admission may
// already have run.
type ConfirmationRecoverMove struct {
	Operation core.MoveOperation
}

func (ConfirmationRepairRepositoryRemotes) isConfirmation() {}
func (ConfirmationConfigurationRepair) isConfirmation()     {}
func (ConfirmationLaunchFailed) isConfirmation()            {}
func (ConfirmationImportFailed) isConfirmation()            {}
func (ConfirmationDismiss) isConfirmation()                 {}
func (ConfirmationInstallMbx) isConfirmation()              {}
func (ConfirmationCloseFailed) isConfirmation()             {}
func (ConfirmationSuspendInterrupt) isConfirmation()        {}
func (ConfirmationSuspendSession) isConfirmation()          {}
func (ConfirmationInterruptWork) isConfirmation()           {}
func (ConfirmationRestartAgent) isConfirmation()            {}
func (ConfirmationRestartContainer) isConfirmation()        {}
func (ConfirmationInterruptAll) isConfirmation()            {}
func (ConfirmationForceDestroy) isConfirmation()            {}
func (ConfirmationDestroyStopped) isConfirmation()          {}
func (ConfirmationRecoverFailed) isConfirmation()           {}
func (ConfirmationConvertRawCheckout) isConfirmation()      {}
func (ConfirmationRecoverMove) isConfirmation()             {}

// DismissalIntent is what a ConfirmationDismiss protects.
type DismissalIntent int

const (
	DismissalIntentDiscardSetup DismissalIntent = iota
	DismissalIntentCancelImport
)

// ConfirmDialog is a confirmation dialog and its persistent standard-control
// state.
type ConfirmDialog struct {
	confirmation Confirmation
	// Only prompts that can launch the draft beneath them expire with it.
	preflightGeneration *uint64
	// sessionName is the name the Sessions list shows for the session the
	// confirmation is about. The body names the session by it, and falls back
	// to the id when it is nil.
	sessionName *string
	form        chat.Dialog[DialogControl]
}

// updatePrevious replaces the mode the confirmation returns to, if it has one,
// with what update makes of it.
func (d *ConfirmDialog) updatePrevious(visit modeUpdate) {
	update := func(previous Mode) Mode { return visit(previous, d.preflightGeneration) }
	switch c := d.confirmation.(type) {
	case ConfirmationDismiss:
		c.Mode = update(c.Mode)
		d.confirmation = c
	case ConfirmationRepairRepositoryRemotes:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationConfigurationRepair:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationLaunchFailed:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationImportFailed:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationInstallMbx:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationCloseFailed:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationSuspendSession:
		if c.Previous != nil {
			c.Previous = update(c.Previous)
			d.confirmation = c
		}
	case ConfirmationSuspendInterrupt:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationConvertRawCheckout:
		c.Previous = update(c.Previous)
		d.confirmation = c
	case ConfirmationDestroyStopped:
		c.Previous = update(c.Previous)
		d.confirmation = c
	default:
	}
}

// newConfirmDialog is ConfirmDialog::new.
func newConfirmDialog(confirmation Confirmation) ConfirmDialog {
	return ConfirmDialog{
		form:         confirmationForm(confirmation),
		confirmation: confirmation,
	}
}

// namingSession names the session in the body by name rather than by its
// id.
func (d ConfirmDialog) namingSession(name string) ConfirmDialog {
	d.sessionName = &name
	return d
}

// refreshForm rebuilds the dialog's button focus state after confirmation
// changes its buttons (for example when suspend preflight arrives).
func (d *ConfirmDialog) refreshForm() {
	d.form = confirmationForm(d.confirmation)
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *ConfirmDialog) Clone() ConfirmDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

// ImportProgress is the dialog shown while a session import runs.
type ImportProgress struct {
	cancellable  bool
	sessionTitle string
	step         int
	total        *int
	message      string
	lastUpdated  time.Time
	form         chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (p *ImportProgress) Clone() ImportProgress {
	clone := *p
	clone.form = p.form.Clone()
	return clone
}

// ImportBundleConfirmation asks where an imported session's project lives
// and whether to give it an isolated checkout.
type ImportBundleConfirmation struct {
	projectRoot           chat.TextInput
	managedWorktree       core.ManagedWorktreeOptions
	createManagedWorktree bool
	dirtyGitRoots         []string
	omittedNonGitDirs     []string
	scratchGitRoots       []string
	leftOutCheckouts      []string
	form                  chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (c *ImportBundleConfirmation) Clone() ImportBundleConfirmation {
	clone := *c
	clone.form = c.form.Clone()
	return clone
}

func dialogForm(controls []DialogControl, initial DialogControl) chat.Dialog[DialogControl] {
	form := chat.NewDialog[DialogControl]()
	for _, id := range controls {
		var kind chat.ControlKind
		switch id {
		case DialogControlField:
			kind = chat.ControlKindTextField{}
		case DialogControlTargetList:
			kind = chat.ControlKindChoiceList{Len: 0, Selected: 0}
		case DialogControlImportManagedWorktree, DialogControlRestoreEdits:
			kind = chat.ControlKindCheckbox{}
		default:
			kind = chat.ControlKindButton{}
		}
		form.Declare(id, kind)
	}
	form.EndFrame(initial)
	return form
}

func confirmationForm(confirmation Confirmation) chat.Dialog[DialogControl] {
	buttons := confirmationButtons(confirmation)
	form := chat.NewDialog[DialogControl]()
	if c, ok := confirmation.(ConfirmationSuspendSession); ok && c.keep != nil {
		form.Declare(DialogControlKeep, c.keep.control())
	}
	for index := range buttons {
		form.Declare(DialogControlConfirmButton(index), chat.ControlKindButton{})
	}
	initial := initialConfirmationButton(confirmation, buttons)
	form.EndFrame(DialogControlConfirmButton(initial))
	return form
}

func (d *TargetActionsDialog) canAct() bool {
	return d.testing == nil && d.targetIndex >= 0 && d.targetIndex < len(d.targetIDs)
}

func syncTargetActionsForm(dialog *TargetActionsDialog) {
	form := &dialog.form
	form.Declare(DialogControlTargetList, chat.ControlKindChoiceList{
		Len:      len(dialog.targetIDs),
		Selected: dialog.targetIndex,
		Identity: chat.ListKeys(dialog.targetIDs...),
	})
	// Rename, Test and Settings wait for a running test: the dialog on screen
	// is the only place its result can land, and the only place it can be
	// cancelled.
	form.DeclareWithEnabled(DialogControlTargetRename, chat.ControlKindButton{}, dialog.canAct())
	form.DeclareWithEnabled(DialogControlTargetTest, chat.ControlKindButton{}, dialog.canAct())
	form.DeclareWithEnabled(DialogControlTargetSettings, chat.ControlKindButton{}, dialog.canAct())
	form.EndFrame(DialogControlTargetList)
}

// TextPromptOutcome is what one event did to a text-prompt dialog: a modal
// holding a single text field with Cancel and Save.
type TextPromptOutcome int

const (
	// TextPromptOutcomeCancel is Esc or Cancel. The dialog's owner decides
	// where the cancel goes.
	TextPromptOutcomeCancel TextPromptOutcome = iota
	// TextPromptOutcomeEdited means the dialog stays open, whether or not the
	// event changed the value.
	TextPromptOutcomeEdited
	// TextPromptOutcomeRejected is Save pressed on an empty value. The notice
	// is already set; the dialog stays open.
	TextPromptOutcomeRejected
	// TextPromptOutcomeSubmit is Save pressed on a value the dialog can act
	// on. The owner builds its own action from it.
	TextPromptOutcomeSubmit
)

func clearDialogFormGeometry(form *chat.Dialog[DialogControl]) {
	// Keep declarations available for keyboard input while the modal is
	// clipped, but discard hitboxes and any in-flight mouse gesture.
	form.CancelPointer()
	form.ResetGeometry()
}

func nestedRepositoryCheckpointFailure(message string) bool {
	return strings.Contains(message, core.NestedRepositoryCheckpointError)
}

// confirmationSessionID is Confirmation::session_id: the session this
// confirmation is about, when it is about one.
func confirmationSessionID(confirmation Confirmation) (string, bool) {
	switch c := confirmation.(type) {
	case ConfirmationConfigurationRepair:
		return c.SessionID, true
	case ConfirmationCloseFailed:
		return c.SessionID, true
	case ConfirmationSuspendInterrupt:
		return c.SessionID, true
	case ConfirmationSuspendSession:
		return c.SessionID, true
	case ConfirmationInterruptWork:
		return c.SessionID, true
	case ConfirmationRestartContainer:
		return c.SessionID, true
	case ConfirmationRestartAgent:
		return c.SessionID, true
	case ConfirmationInterruptAll:
		return c.SessionID, true
	case ConfirmationForceDestroy:
		return c.SessionID, true
	case ConfirmationDestroyStopped:
		return c.SessionID, true
	case ConfirmationRecoverFailed:
		return c.SessionID, true
	default:
		return "", false
	}
}

// confirmDialog is a confirmation dialog that names its session by the title
// the user sees in the session list, with the id only when the record is
// gone.
func (d *DashboardState) confirmDialog(confirmation Confirmation) ConfirmDialog {
	var name *string
	if sessionID, ok := confirmationSessionID(confirmation); ok {
		if session := d.SessionRecord(sessionID); session != nil {
			listed := sessionName(session)
			name = &listed
		}
	}
	dialog := newConfirmDialog(confirmation)
	if name != nil {
		return dialog.namingSession(*name)
	}
	return dialog
}

func (d *DashboardState) ApplyWebAccess(access client.WebViewerAccess) string {
	current, ok := openMode[ModeWeb](d.mode)
	if !ok {
		return ""
	}
	if _, starting := access.(client.WebViewerAccessStarting); starting {
		current.loading = true
		current.resetForm()
		return ""
	}
	dialog := webDialogLoading()
	// Recovering the viewer from this dialog still opens the image.
	dialog.decisionID, dialog.artifactID = current.decisionID, current.artifactID
	dialog.loading = false
	link := ""
	switch access := access.(type) {
	case client.WebViewerAccessStarting:
		panic("web access starting is handled above")
	case client.WebViewerAccessReady:
		// The image opens once. The dialog stays, because a browser that is
		// not signed in to the viewer needs the code shown here.
		if current.artifactID != "" {
			link = decisionImageURL(access.ViewerURL, current.decisionID, current.artifactID)
			dialog.decisionID, dialog.artifactID = "", ""
		}
		viewerURL, viewerCode := access.ViewerURL, access.ViewerCode
		dialog.viewerURL = &viewerURL
		dialog.viewerCode = &viewerCode
		dialog.fallbackReason = dialogsCloneString(access.FallbackReason)
		if access.QrLoginURL != nil {
			qr, err := renderQR(*access.QrLoginURL)
			if err != nil {
				reason := err.Error()
				dialog.fallbackReason = &reason
			} else {
				dialog.qr = &qr
			}
		}
	case client.WebViewerAccessFailed:
		address, message := access.Address, access.Message
		dialog.failedAddress = &address
		dialog.portConflict = access.PortConflict
		dialog.message = &message
	case client.WebViewerAccessUnavailable:
		message := access.Message
		dialog.message = &message
	}
	dialog.resetForm()
	*current.WebDialog = dialog
	return link
}

// dialogsCloneString is a copy of an optional string, so the copy owns its value
// as Rust's moved Option<String> does.
func dialogsCloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// ApplyWebListeners takes the processes found listening on the web viewer's
// port, or the error that stopped the inspection.
func (d *DashboardState) ApplyWebListeners(processes []client.WebListenerProcess, err error) {
	current, ok := openMode[ModeWeb](d.mode)
	if !ok {
		return
	}
	dialog := current.WebDialog
	dialog.inspecting = false
	if err == nil {
		dialog.inspectionMessage = nil
		if len(processes) == 0 {
			message := l10n.T("No visible listener was found. It may have exited, or your account may not have permission to inspect it. Retry or use another port.")
			dialog.inspectionMessage = &message
		}
		dialog.listeners = processes
		dialog.listenerIndex = 0
	} else {
		message := client.FailureText(err)
		dialog.inspectionMessage = &message
	}
	dialog.resetForm()
}

func (d *DashboardState) ApplyWebError(message string) {
	current, ok := openMode[ModeWeb](d.mode)
	if !ok {
		return
	}
	dialog := current.WebDialog
	dialog.loading = false
	dialog.confirmStop = nil
	inspection := message
	dialog.inspectionMessage = &inspection
	if dialog.failedAddress == nil {
		dialog.message = &message
	}
	dialog.resetForm()
}

func (d *DashboardState) handleWebEvent(event tea.Msg, dialog WebDialog) DashboardAction {
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	var action DashboardAction = DashboardActionNone{}
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		if dialog.confirmStop != nil {
			dialog.confirmStop = nil
			dialog.resetForm()
		} else {
			d.CancelModal()
			return DashboardActionCancelWebAccess{}
		}
	case chat.InteractionActivate[DialogControl]:
		switch {
		case interaction.ID == DialogControlWebRetry && !dialog.loading:
			action = DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryRetry{}}
		case interaction.ID == DialogControlWebAnotherPort && !dialog.loading:
			action = DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryAnotherPort{}}
		case interaction.ID == DialogControlWebInspect && !dialog.inspecting:
			dialog.inspecting = true
			dialog.inspectionMessage = nil
			dialog.listeners = dialog.listeners[:0]
			dialog.resetForm()
			action = DashboardActionInspectWebListener{}
		case interaction.ID == DialogControlWebNextProcess && len(dialog.listeners) > 0:
			dialog.listenerIndex = (dialog.listenerIndex + 1) % len(dialog.listeners)
		case interaction.ID == DialogControlWebStop:
			if dialog.listenerIndex >= 0 && dialog.listenerIndex < len(dialog.listeners) {
				process := dialog.listeners[dialog.listenerIndex]
				if process.StopDisabledReason == nil {
					dialog.confirmStop = &process
					dialog.resetForm()
				}
			}
		case interaction.ID == DialogControlWebCancelStop:
			dialog.confirmStop = nil
			dialog.resetForm()
		case interaction.ID == DialogControlWebConfirmStop:
			if process := dialog.confirmStop; process != nil {
				dialog.confirmStop = nil
				action = DashboardActionRecoverWebViewer{Recovery: client.WebViewerRecoveryStopAndRetry{Process: *process}}
			}
		}
	}
	if _, recovering := action.(DashboardActionRecoverWebViewer); recovering {
		dialog.loading = true
		dialog.inspectionMessage = nil
		dialog.resetForm()
	}
	d.mode = ModeWeb{&dialog}
	return action
}

// selectedQuotaProfile is the profile the Profiles pane's selected row stands
// for; false when the row stands for several.
func (d *DashboardState) selectedQuotaProfile() (string, bool) {
	switch row := d.selectedQuotaRow().(type) {
	case QuotaRowLane:
		return row.ID, true
	case QuotaRowProfile:
		return row.ID, true
	case QuotaRowPool:
		for _, provider := range d.quotaPools() {
			for _, pool := range provider.Pools {
				if pool.Key == row.Key && len(pool.Members) == 1 {
					return pool.Members[0].ID, true
				}
			}
		}
	case QuotaRowProviderText:
		for _, provider := range d.quotaPools() {
			if provider.Provider == row.Provider && len(provider.Text) == 1 {
				return provider.Text[0].ID, true
			}
		}
	}
	return "", false
}

// selectedVerificationURL is the page where the selected profile's account
// must be verified, if the pane shows one that waits for it.
func (d *DashboardState) selectedVerificationURL() (string, bool) {
	if d.PaneSize(SupportPaneQuota) == core.PaneSizeMinimized {
		return "", false
	}
	id, ok := d.selectedQuotaProfile()
	if !ok || d.quotas[id].AccountVerificationURL == nil {
		return "", false
	}
	return *d.quotas[id].AccountVerificationURL, true
}

func (d *DashboardState) beginProfileRename() {
	oldID, found := d.selectedQuotaProfile()
	if !found {
		d.beginSettingsSection("profiles", nil)
		return
	}
	d.mode = ModeConfigId{&ConfigIdEditor{
		kind:  ConfigEntryKindProfile,
		value: chat.TextInputFromValue(oldID).WithMaxChars(64),
		oldID: oldID,
		form: dialogForm(
			[]DialogControl{DialogControlField, DialogControlCancel, DialogControlSave},
			DialogControlField,
		),
	}}
}

func (d *DashboardState) beginTargetActions() {
	var preferred *string
	capacityKeys := slices.Sorted(maps.Keys(d.capacityDetails))
	if d.capacityIndex >= 0 && d.capacityIndex < len(capacityKeys) {
		if detail := d.capacityDetails[capacityKeys[d.capacityIndex]]; len(detail.Reading.TargetIDs) > 0 {
			first := detail.Reading.TargetIDs[0]
			preferred = &first
		}
	}
	targetIDs := availabilityTargetKeys(d.config.Get())
	targetIndex := 0
	if preferred != nil {
		if index := slices.Index(targetIDs, *preferred); index >= 0 {
			targetIndex = index
		}
	}
	dialog := &TargetActionsDialog{
		targetIDs:   targetIDs,
		targetIndex: targetIndex,
		form:        chat.NewDialog[DialogControl](),
	}
	syncTargetActionsForm(dialog)
	d.mode = ModeTargetActions{dialog}
}

// A target rename retains the same list that Escape will return to.
func (d *DashboardState) reconcileConfigDialog() {
	d.underOverlays(func() {
		config := d.config.Get()
		var dialog *TargetActionsDialog
		switch mode := d.mode.(type) {
		case ModeTargetActions:
			dialog = mode.TargetActionsDialog
		case ModeConfigId:
			dialog = mode.returnTo
			_, exists := config.Profiles[mode.oldID]
			if mode.kind == ConfigEntryKindTarget {
				_, exists = config.Targets[mode.oldID]
			}
			if !exists {
				d.cancelConfigRename(dialog)
				d.SetFailureNotice(l10n.F("%s is no longer available.", mode.oldID))
			}
		default:
			return
		}
		if dialog == nil {
			return
		}
		ids := availabilityTargetKeys(config)
		if slices.Equal(ids, dialog.targetIDs) {
			return
		}
		index := -1
		if len(dialog.targetIDs) > 0 {
			index = slices.Index(ids, dialog.targetIDs[dialog.targetIndex])
		}
		if index < 0 {
			// A focused action must not carry over to a different target.
			dialog.form = chat.NewDialog[DialogControl]()
			index = min(dialog.targetIndex, max(len(ids)-1, 0))
		}
		dialog.targetIDs = ids
		dialog.targetIndex = index
		syncTargetActionsForm(dialog)
	})
}

func (d *DashboardState) cancelConfigRename(parent *TargetActionsDialog) {
	if parent != nil {
		d.mode = ModeTargetActions{parent}
	} else {
		d.CancelModal()
	}
}

// targetTestRunning says whether the target-actions dialog is running a test
// right now.
//
// The cancel command answers over this dialog, which is the one modal it is
// allowed through, so both the availability gate and the dispatch arm ask
// this question.
func (d *DashboardState) targetTestRunning() bool {
	mode, ok := d.mode.(ModeTargetActions)
	return ok && mode.testing != nil
}

// cancelTargetTest cancels the target test the dialog is running, if there
// is one; nil when there is none.
func (d *DashboardState) cancelTargetTest() DashboardAction {
	mode, ok := d.mode.(ModeTargetActions)
	if !ok || mode.testing == nil {
		return nil
	}
	dialog := mode.TargetActionsDialog
	run := dialog.testing.Run
	dialog.testing = nil
	dialog.result = &targetTestResult{cancelled: true}
	syncTargetActionsForm(dialog)
	return DashboardActionCancelTargetTest{Run: run}
}

func (d *DashboardState) handleTargetActionsEvent(event tea.Msg, dialog TargetActionsDialog) DashboardAction {
	// Preserve the convenient Up/Down target selection from the old surface
	// while letting the form own the selection metadata.
	if press, ok := event.(tea.KeyPressMsg); ok && !press.IsRepeat {
		switch chat.KeyPressCode(press) {
		case tea.KeyUp, tea.KeyDown, 'j', 'k':
			if !dialog.form.IsFocused(DialogControlTargetList) {
				dialog.form.Focus(DialogControlTargetList)
			}
		}
	}
	// The field's kind carries its popup state, so it is re-declared on every
	// event before the form reads keys against it.
	result := dialog.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		d.CancelModal()
		if dialog.testing != nil {
			return DashboardActionCancelTargetTest{Run: dialog.testing.Run}
		}
	case chat.InteractionSelect[DialogControl]:
		if interaction.ID != DialogControlTargetList {
			d.mode = ModeTargetActions{&dialog}
			break
		}
		dialog.targetIndex = min(interaction.Index, max(len(dialog.targetIDs)-1, 0))
		d.mode = ModeTargetActions{&dialog}
	case chat.InteractionActivate[DialogControl]:
		if !dialog.canAct() {
			d.mode = ModeTargetActions{&dialog}
			return DashboardActionNone{}
		}
		targetID := dialog.targetIDs[dialog.targetIndex]
		switch interaction.ID {
		case DialogControlTargetSettings:
			d.mode = ModeTargetActions{&dialog}
			d.beginSettingsSection("targets", &targetID)
			return DashboardActionNone{}
		case DialogControlTargetRename:
			parent := dialog
			d.mode = ModeConfigId{&ConfigIdEditor{
				kind:     ConfigEntryKindTarget,
				returnTo: &parent,
				value:    chat.TextInputFromValue(targetID).WithMaxChars(64),
				oldID:    targetID,
				form: dialogForm(
					[]DialogControl{DialogControlField, DialogControlCancel, DialogControlSave},
					DialogControlField,
				),
			}}
			return DashboardActionNone{}
		case DialogControlTargetTest:
			d.targetTestRun++
			testing := DashboardActionTestTarget{TargetID: targetID, Run: d.targetTestRun}
			dialog.testing = &testing
			dialog.result = nil
			syncTargetActionsForm(&dialog)
			d.mode = ModeTargetActions{&dialog}
			return testing
		default:
			d.mode = ModeTargetActions{&dialog}
		}
	default:
		d.mode = ModeTargetActions{&dialog}
	}
	return DashboardActionNone{}
}

// handleTextPromptEvent routes one event through a text-prompt dialog: the
// single text field, Cancel, and Save with the empty-value check both dialogs
// make. The caller keeps what only it knows: where a cancel goes and what a
// submitted value means.
func (d *DashboardState) handleTextPromptEvent(form *chat.Dialog[DialogControl], value *chat.TextInput, event tea.Msg, emptyMessage string) TextPromptOutcome {
	result := form.Handle(event)
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		return TextPromptOutcomeCancel
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlCancel:
			return TextPromptOutcomeCancel
		case DialogControlField, DialogControlSave:
			if strings.TrimSpace(value.Value()) == "" {
				d.notices.Set(emptyMessage)
				return TextPromptOutcomeRejected
			}
			return TextPromptOutcomeSubmit
		default:
		}
	case chat.InteractionEdit[DialogControl]:
		if interaction.ID == DialogControlField {
			chat.TextFieldApply(value, interaction.Edit)
			return TextPromptOutcomeEdited
		}
	}
	return TextPromptOutcomeEdited
}

func (d *DashboardState) handleConfigIDEvent(event tea.Msg, editor ConfigIdEditor) DashboardAction {
	outcome := d.handleTextPromptEvent(&editor.form, &editor.value, event, l10n.T("Configuration ID cannot be empty."))
	switch outcome {
	case TextPromptOutcomeCancel:
		d.cancelConfigRename(editor.returnTo)
	case TextPromptOutcomeEdited, TextPromptOutcomeRejected:
		d.mode = ModeConfigId{&editor}
	case TextPromptOutcomeSubmit:
		d.CancelModal()
		switch editor.kind {
		case ConfigEntryKindTarget:
			return DashboardActionRenameTarget{OldID: editor.oldID, NewID: editor.value.IntoValue()}
		default:
			return DashboardActionRenameProfile{OldID: editor.oldID, NewID: editor.value.IntoValue()}
		}
	}
	return DashboardActionNone{}
}

// ApplyTargetTest ignores results from cancelled runs, even after a retry.
func (d *DashboardState) ApplyTargetTest(run uint64, warnings []string, err error) {
	mode, ok := openMode[ModeTargetActions](d.mode)
	if !ok || mode.testing == nil || mode.testing.Run != run {
		return
	}
	dialog := mode.TargetActionsDialog
	result := &targetTestResult{targetID: dialog.testing.TargetID}
	for _, warning := range warnings {
		result.warnings = append(result.warnings, core.SanitizeTerminalLine(warning))
	}
	dialog.testing = nil
	if err != nil {
		failure := client.FailureText(err)
		result.failure = &failure
	}
	dialog.result = result
	dialog.form.RevealTop()
	syncTargetActionsForm(dialog)
}

func (d *RepositoryOriginDialog) updatePrevious(update modeUpdate) {
	d.previous = update(d.previous, &d.preflightGeneration)
}

func (d *DashboardState) ShowRepositoryOriginDialog(sessionID string, repositoryID string, missingCommit string, archivedOrigin string, configuredOrigin string, launch DashboardAction) {
	d.underOverlays(func() {
		// This dialog is a result of the resume check. Moving the generation on
		// ends the check, so any other result sent under it is dropped instead of
		// replacing this dialog or launching behind it.
		d.invalidateSessionPreflight()
		d.mode = ModeRepositoryOrigin{&RepositoryOriginDialog{
			previous:            d.mode,
			preflightGeneration: d.SessionPreflightGeneration(),
			sessionID:           sessionID,
			repositoryID:        repositoryID,
			missingCommit:       missingCommit,
			archivedOrigin:      archivedOrigin,
			replacement:         chat.NewPathInput(),
			configuredOrigin:    configuredOrigin,
			form: dialogForm(
				[]DialogControl{DialogControlField, DialogControlCancel, DialogControlPrimary},
				DialogControlField,
			),
			launch: launch,
		}}
	})
}

func (d *DashboardState) ApplyRepositoryOriginFailure(repositoryID string, message string) {
	if mode, ok := openMode[ModeRepositoryOrigin](d.mode); ok && mode.repositoryID == repositoryID {
		mode.submitting = false
		mode.error = &message
		mode.form.Focus(DialogControlField)
		mode.form.RevealTop()
	}
}

func (d *DashboardState) handleRepositoryOriginEvent(event tea.Msg, dialog RepositoryOriginDialog) DashboardAction {
	// The field's kind carries its popup state, so it is re-declared on every
	// event before the form reads keys against it.
	dialog.form.Declare(DialogControlField, dialog.replacement.ControlKind())
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	action, interaction, consumed := routePathCompletion(d, &dialog, result.Action)
	d.mode = ModeRepositoryOrigin{&dialog}
	if consumed {
		return action
	}
	switch interaction := interaction.(type) {
	case chat.InteractionCancel[DialogControl]:
		d.CancelModal()
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlCancel:
			d.CancelModal()
		case DialogControlField, DialogControlPrimary:
			if dialog.submitting {
				break
			}
			if strings.TrimSpace(dialog.replacement.Value()) == "" {
				message := l10n.T("Enter the repository's new origin.")
				dialog.error = &message
				dialog.form.Focus(DialogControlField)
				dialog.form.RevealTop()
			} else {
				dialog.error = nil
				dialog.submitting = true
				return DashboardActionReplaceResumeRepositoryOrigin{
					SessionID:    dialog.sessionID,
					RepositoryID: dialog.repositoryID,
					Replacement:  dialog.replacement.String(),
					Launch:       dialog.launch,
				}
			}
		default:
		}
	case chat.InteractionEdit[DialogControl]:
		if !dialog.submitting && interaction.ID == DialogControlField {
			if chat.PathFieldApply(&dialog.replacement, interaction.Edit) == chat.EditOutcomeChanged {
				dialog.error = nil
			}
		}
	}
	return DashboardActionNone{}
}

// ShowLaunchFailure keeps launch errors independent of the transient shared
// status line. retry is the launch to retry, nil when there is none.
//
// The status line still said "Launching … via …" after a failure, since
// only a successful launch replaced it (launch finding R13-8). The failure
// replaces it now, with the dialog's own first sentence, while the details
// stay in the dialog.
func (d *DashboardState) ShowLaunchFailure(message string, retry DashboardAction) {
	d.showLaunchFailure(ConfirmationLaunchFailed{Error: message, Retry: retry})
}

// ShowFinalLaunchFailure is ShowLaunchFailure for a launch the daemon
// refused finally (core.Refusal.Final): the same launch cannot succeed, so
// there is nothing to retry.
func (d *DashboardState) ShowFinalLaunchFailure(message string) {
	d.showLaunchFailure(ConfirmationLaunchFailed{Error: message, Final: true})
}

// ShowFinalSessionLaunchFailure is ShowFinalLaunchFailure for a session the
// daemon registered before it refused the launch finally: the failed session
// stays, offers no Retry launch, and is there to remove.
func (d *DashboardState) ShowFinalSessionLaunchFailure(message string) {
	d.showLaunchFailure(ConfirmationLaunchFailed{Error: message, Final: true, Kept: true})
}

func (d *DashboardState) showLaunchFailure(failure ConfirmationLaunchFailed) {
	d.SetFailureNotice(l10n.T("The session could not start."))
	d.openForRetry(failure.Retry, func(previous Mode) Confirmation {
		failure.Previous = previous
		return failure
	})
}

// ShowImportFailure reports a failed import in a dialog that stays until
// dismissed. The footer gets only a short failure line; the details stay in
// the dialog.
func (d *DashboardState) ShowImportFailure(message string) {
	d.SetFailureNotice(l10n.T("The session import failed."))
	previous := d.mode
	dialog := newConfirmDialog(ConfirmationImportFailed{Error: message, Previous: previous})
	d.mode = ModeConfirm{&dialog}
}

func (d *DashboardState) ShowRemoteRepairConfirmation(bundleID string, repairs []core.LocalRemoteRepair, retry DashboardAction) {
	action := DashboardActionRepairRepositoryRemotes{
		BundleID: bundleID,
		Repairs:  slices.Clone(repairs),
		Retry:    retry,
	}
	d.openForRetry(retry, func(previous Mode) Confirmation {
		return ConfirmationRepairRepositoryRemotes{Action: action, Repairs: repairs, Previous: previous}
	})
}

// A submitted launch has no wizard left. Its prompt goes on top and
// survives changes to any draft the person has opened since.
func (d *DashboardState) openForRetry(retry DashboardAction, prompt func(Mode) Confirmation) {
	if _, check := retry.(DashboardActionPreflightCreateSession); check {
		d.underOverlays(func() { d.confirmPreflight(prompt(d.mode)) })
		return
	}
	dialog := newConfirmDialog(prompt(d.mode))
	d.mode = ModeConfirm{&dialog}
}

func (d *DashboardState) confirmPreflight(prompt Confirmation) {
	dialog := newConfirmDialog(prompt)
	dialog.preflightGeneration = new(d.SessionPreflightGeneration())
	d.mode = ModeConfirm{&dialog}
}

// ShowCloseFailure shows the recovery choices after a checkpointed close
// could not finish.
func (d *DashboardState) ShowCloseFailure(sessionID string, message string) {
	previous := d.mode
	dialog := d.confirmDialog(ConfirmationCloseFailed{SessionID: sessionID, Error: message, Previous: previous})
	d.mode = ModeConfirm{&dialog}
}

// ShowSuspendBlocker returns a blocker found during Suspend to the same
// confirmation as the workspace check.
func (d *DashboardState) ShowSuspendBlocker(sessionID string, blocker core.SuspendBlocker, interrupt bool) {
	dialog := d.confirmDialog(ConfirmationSuspendSession{
		SessionID: sessionID,
		Previous:  d.mode,
		Interrupt: interrupt,
		Preflight: &core.SuspendPreflight{SessionID: sessionID, Blockers: []core.SuspendBlocker{blocker}},
	})
	d.mode = ModeConfirm{&dialog}
}

// ShowSuspendInterruptConfirmation offers to interrupt the running turn a
// refused suspension ran into.
func (d *DashboardState) ShowSuspendInterruptConfirmation(sessionID string, message string, consent core.SuspendConsent) {
	previous := d.mode
	dialog := d.confirmDialog(ConfirmationSuspendInterrupt{SessionID: sessionID, Error: message, Consent: consent, Previous: previous})
	d.mode = ModeConfirm{&dialog}
}

func (d *DashboardState) ShowImportProgress(sessionTitle string) {
	d.mode = ModeImporting{&ImportProgress{
		cancellable:  true,
		sessionTitle: sessionTitle,
		step:         1,
		message:      l10n.T("Locating native session…"),
		lastUpdated:  time.Now(),
		form:         dialogForm([]DialogControl{DialogControlCancel}, DialogControlCancel),
	}}
}

func (d *DashboardState) ShowImportUpload() {
	d.showImportPhase(true, l10n.T("Uploading archive…"))
}

func (d *DashboardState) ShowImportRegistration() {
	// An upload-cancel confirmation cannot outlive that upload phase.
	d.showImportPhase(false, l10n.T("Registering on the daemon — cannot be cancelled."))
}

func (d *DashboardState) showImportPhase(cancellable bool, message string) {
	d.inMode(isImport, func() {
		progress, ok := openMode[ModeImporting](d.mode)
		if !ok {
			return
		}
		progress.cancellable = cancellable
		progress.message = message
		progress.lastUpdated = time.Now()
		d.mode = progress
	})
}

// isImport says whether mode belongs to an import: its progress, the question
// it asks, or the confirmation that cancels it.
func isImport(mode Mode) bool {
	switch mode := mode.(type) {
	case ModeImporting, ModeConfirmImportBundle:
		return true
	case ModeConfirm:
		dismiss, ok := mode.confirmation.(ConfirmationDismiss)
		return ok && dismiss.Intent == DismissalIntentCancelImport
	default:
		return false
	}
}

// UpdateImportProgress records an import step; total is nil while unknown.
func (d *DashboardState) UpdateImportProgress(step int, total *int, message string) {
	progress, ok := openMode[ModeImporting](d.mode)
	if !ok {
		return
	}
	progress.step = step
	progress.total = total
	progress.message = message
	progress.lastUpdated = time.Now()
}

// ShowImportBundleConfirmation asks what an import needs to know, in place of
// the import's progress. It reports false, asking nothing, when the person has
// left the import: another screen must not be replaced by its question.
func (d *DashboardState) ShowImportBundleConfirmation(dirtyGitRoots []string, omittedNonGitDirs []string, scratchGitRoots []string, leftOutCheckouts []string, managedWorktree core.ManagedWorktreeOptions, recordedRoot string) bool {
	form := dialogForm(
		[]DialogControl{DialogControlField, DialogControlImportCancel, DialogControlImportContinue},
		DialogControlImportContinue,
	)
	if managedWorktree.Available {
		form.DeclareWithEnabled(DialogControlImportManagedWorktree, chat.ControlKindCheckbox{}, true)
	}
	return d.inMode(isImport, func() {
		d.mode = ModeConfirmImportBundle{&ImportBundleConfirmation{
			projectRoot:           chat.TextInputFromValue(recordedRoot),
			managedWorktree:       managedWorktree,
			createManagedWorktree: managedWorktree.DefaultCreate,
			dirtyGitRoots:         dirtyGitRoots,
			omittedNonGitDirs:     omittedNonGitDirs,
			scratchGitRoots:       scratchGitRoots,
			leftOutCheckouts:      leftOutCheckouts,
			form:                  form,
		}}
	})
}

// ShowRawConversionConfirmation asks before a resume moves a local checkout
// into an isolated workspace. Cancelling returns to the wizard the preflight
// was started from.
func (d *DashboardState) ShowRawConversionConfirmation(launch DashboardAction, receipt core.ResumeRepositorySourceReceipt, preview core.RawConversionPreview) {
	d.underOverlays(func() {
		// This confirmation is a result of the resume check. Moving the
		// generation on ends the check, so any other result sent under it is
		// dropped instead of opening a second confirmation over this one.
		d.invalidateSessionPreflight()
		d.confirmPreflight(ConfirmationConvertRawCheckout{
			Launch:   launch,
			Receipt:  receipt,
			Preview:  preview,
			Previous: d.mode,
		})
	})
}

// FinishImport closes the import, on screen or under a confirmation. Whatever
// else is open stays: the person may have left the import already.
func (d *DashboardState) FinishImport() {
	d.inMode(isImport, d.CancelModal)
}

func (d *DashboardState) handleImportProgressEvent(event tea.Msg, progress ImportProgress) DashboardAction {
	result := progress.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	cancel := false
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		cancel = true
	case chat.InteractionActivate[DialogControl]:
		cancel = interaction.ID == DialogControlCancel
	}
	if cancel && progress.cancellable {
		dialog := newConfirmDialog(ConfirmationDismiss{
			Mode:   ModeImporting{&progress},
			Intent: DismissalIntentCancelImport,
		})
		d.mode = ModeConfirm{&dialog}
		return DashboardActionNone{}
	}
	d.mode = ModeImporting{&progress}
	return DashboardActionNone{}
}

func (d *DashboardState) beginRename() {
	session := d.selectedSession()
	if session == nil {
		return
	}
	given, _ := session.GivenName()
	d.mode = ModeRename{&RenameEditor{
		sessionID:   session.ID,
		sessionName: sessionName(session),
		title:       chat.TextInputFromValue(given).WithMaxChars(64),
		form: dialogForm(
			[]DialogControl{DialogControlField, DialogControlCancel, DialogControlSave},
			DialogControlField,
		),
	}}
}

func (d *DashboardState) beginNoticeLog() {
	d.mode = ModeNoticeLog{&NoticeLogDialog{form: chat.NewDialog[DialogControl]()}}
}

func (d *DashboardState) handleNoticeLogEvent(event tea.Msg, dialog NoticeLogDialog) DashboardAction {
	last := dialog.maxScroll
	if press, ok := event.(tea.KeyPressMsg); ok {
		scroll, scrolled := 0, true
		switch chat.KeyPressCode(press) {
		case tea.KeyDown, 'j':
			scroll = dialog.scroll + 1
		case tea.KeyUp, 'k':
			scroll = max(dialog.scroll-1, 0)
		case tea.KeyPgDown:
			scroll = dialog.scroll + 10
		case tea.KeyPgUp:
			scroll = max(dialog.scroll-10, 0)
		case tea.KeyHome:
			scroll = 0
		case tea.KeyEnd:
			scroll = last
		default:
			scrolled = false
		}
		if scrolled {
			dialog.scroll = min(scroll, last)
			d.recordEventHandled()
			d.mode = ModeNoticeLog{&dialog}
			return DashboardActionNone{}
		}
	}
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		d.CancelModal()
	case chat.InteractionActivate[DialogControl]:
		if interaction.ID == DialogControlNoticeLogClose {
			d.CancelModal()
		} else {
			d.mode = ModeNoticeLog{&dialog}
		}
	default:
		d.mode = ModeNoticeLog{&dialog}
	}
	return DashboardActionNone{}
}

func (d *DashboardState) handleSessionCpuReportEvent(event tea.Msg, dialog SessionCpuReportDialog) DashboardAction {
	groups := reportGroups(d, dialog.metric)
	groupIndex, hasGroup := reconcileSessionCpuReport(d, &dialog, groups)
	dialog.form.DeclareWithEnabled(DialogControlSessionCpuReportTabs, chat.ControlKindTabs{Len: len(groups), Selected: groupIndex, Identity: cpuTabIdentity(groups)}, hasGroup)
	if dialog.form.IsEnabled(DialogControlSessionCpuReportRows) {
		var kind chat.ControlKindChoiceList
		if hasGroup {
			kind = groups[groupIndex].listKind(dialog.selectedRow)
		}
		dialog.form.DeclareWithEnabled(DialogControlSessionCpuReportRows, kind, hasGroup)
	}
	if press, ok := event.(tea.KeyPressMsg); ok {
		code := chat.KeyPressCode(press)
		tabStep := 0
		switch code {
		case tea.KeyLeft:
			tabStep = -1
		case tea.KeyRight:
			tabStep = 1
		}
		if tabStep != 0 && len(groups) > 1 && dialog.form.Shows(DialogControlSessionCpuReportTabs) {
			current := 0
			if hasGroup {
				current = groupIndex
			}
			count := len(groups)
			next := ((current+tabStep)%count + count) % count
			switchSessionCpuReportTab(&dialog, groups, next)
			d.recordEventHandled()
			d.mode = ModeSessionCpuReport{&dialog}
			return DashboardActionNone{}
		}
		rowDelta, hasDelta := 0, true
		switch code {
		case tea.KeyDown, 'j':
			rowDelta = 1
		case tea.KeyUp, 'k':
			rowDelta = -1
		case tea.KeyPgDown:
			rowDelta = 10
		case tea.KeyPgUp:
			rowDelta = -10
		case tea.KeyHome:
			rowDelta = math.MinInt
		case tea.KeyEnd:
			rowDelta = math.MaxInt
		default:
			hasDelta = false
		}
		// The row keys and Enter act on the session list, so they wait for a
		// frame with room for it.
		rows := dialog.form.Shows(DialogControlSessionCpuReportRows)
		if hasDelta && hasGroup && rows {
			moveSessionCpuReportSelection(&dialog, &groups[groupIndex], rowDelta)
			d.recordEventHandled()
			d.mode = ModeSessionCpuReport{&dialog}
			return DashboardActionNone{}
		}
		if code == tea.KeyEnter {
			focused, isFocused := dialog.form.Focused()
			switch {
			case isFocused && focused == DialogControlSessionCpuReportTabs:
				dialog.form.Focus(DialogControlSessionCpuReportRows)
				d.recordEventHandled()
				d.mode = ModeSessionCpuReport{&dialog}
				return DashboardActionNone{}
			case isFocused && (focused == DialogControlSessionCpuReportClose ||
				focused == DialogControlSessionCpuReportHourly ||
				focused == DialogControlSessionCpuReportRecent):
			case !isFocused || focused == DialogControlSessionCpuReportRows:
				if dialog.selectedSessionID != nil && rows {
					sessionID := *dialog.selectedSessionID
					d.recordEventHandled()
					return d.focusSessionFromCPUReport(sessionID)
				}
			}
		}
	}
	result := dialog.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		d.CancelModal()
	case chat.InteractionSelect[DialogControl]:
		switch interaction.ID {
		case DialogControlSessionCpuReportTabs:
			switchSessionCpuReportTab(&dialog, groups, interaction.Index)
		case DialogControlSessionCpuReportRows:
			if hasGroup {
				selectSessionCpuReportRow(&dialog, &groups[groupIndex], interaction.Index)
			}
		default:
		}
		d.mode = ModeSessionCpuReport{&dialog}
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlSessionCpuReportClose:
			d.CancelModal()
			return DashboardActionNone{}
		case DialogControlSessionCpuReportHourly:
			dialog.metric = CpuMetricHourly
		case DialogControlSessionCpuReportRecent:
			dialog.metric = CpuMetricRecent
		case DialogControlSessionCpuReportTabs:
			dialog.form.Focus(DialogControlSessionCpuReportRows)
		case DialogControlSessionCpuReportRows:
			selection, ok := dialog.form.Selected(DialogControlSessionCpuReportRows)
			if !ok {
				selection = dialog.selectedRow
			}
			if hasGroup {
				selectSessionCpuReportRow(&dialog, &groups[groupIndex], selection)
			}
			if dialog.selectedSessionID != nil {
				return d.focusSessionFromCPUReport(*dialog.selectedSessionID)
			}
		default:
		}
		d.mode = ModeSessionCpuReport{&dialog}
	default:
		d.mode = ModeSessionCpuReport{&dialog}
	}
	return DashboardActionNone{}
}

// beginChangedFiles opens the changed-files overlay for the selected session
// and asks the host to read its checkout, so the list is fresh even when a
// row was probed a while ago.
func (d *DashboardState) beginChangedFiles() DashboardAction {
	session := d.selectedSession()
	if session == nil {
		return DashboardActionNone{}
	}
	sessionID := session.ID
	d.mode = ModeChangedFiles{&ChangedFilesDialog{
		sessionID: sessionID,
		form:      chat.NewDialog[DialogControl](),
	}}
	return d.requestGitProbe(sessionID)
}

func (d *DashboardState) handleChangedFilesEvent(event tea.Msg, dialog ChangedFilesDialog) DashboardAction {
	if press, ok := event.(tea.KeyPressMsg); ok {
		rows := 0
		switch chat.KeyPressCode(press) {
		case tea.KeyDown, 'j':
			rows = 1
		case tea.KeyUp, 'k':
			rows = -1
		case tea.KeyPgDown:
			rows = 10
		case tea.KeyPgUp:
			rows = -10
		case 'r':
			sessionID := dialog.sessionID
			d.mode = ModeChangedFiles{&dialog}
			return d.requestGitProbe(sessionID)
		}
		if rows != 0 {
			dialog.form.ScrollViewport(rows)
			d.recordEventHandled()
			d.mode = ModeChangedFiles{&dialog}
			return DashboardActionNone{}
		}
	}
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		d.CancelModal()
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlChangedFilesClose:
			d.CancelModal()
		case DialogControlChangedFilesRefresh:
			sessionID := dialog.sessionID
			d.mode = ModeChangedFiles{&dialog}
			return d.requestGitProbe(sessionID)
		default:
			d.mode = ModeChangedFiles{&dialog}
		}
	default:
		d.mode = ModeChangedFiles{&dialog}
	}
	return DashboardActionNone{}
}

func (d *DashboardState) handleRenameEvent(event tea.Msg, editor RenameEditor) DashboardAction {
	outcome := d.handleTextPromptEvent(&editor.form, &editor.title, event, l10n.T("Session name cannot be empty."))
	switch outcome {
	case TextPromptOutcomeCancel:
		d.CancelModal()
	case TextPromptOutcomeEdited:
		d.mode = ModeRename{&editor}
	case TextPromptOutcomeRejected:
		// Put the caret back where the missing name has to be typed.
		editor.form.Focus(DialogControlField)
		d.mode = ModeRename{&editor}
	case TextPromptOutcomeSubmit:
		d.CancelModal()
		return DashboardActionRenameSession{SessionID: editor.sessionID, Title: editor.title.IntoValue()}
	}
	return DashboardActionNone{}
}

func (d *DashboardState) handleImportBundleEvent(event tea.Msg, confirmation ImportBundleConfirmation) DashboardAction {
	result := confirmation.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		return DashboardActionConfirmImportBundle{ProjectRoot: confirmation.projectRoot.Value()}
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlImportCancel:
			return DashboardActionConfirmImportBundle{ProjectRoot: confirmation.projectRoot.Value()}
		case DialogControlImportContinue:
			create := confirmation.managedWorktree.Available && confirmation.createManagedWorktree
			return DashboardActionConfirmImportBundle{
				CreateManagedWorktree: &create,
				ProjectRoot:           confirmation.projectRoot.Value(),
				Accepted:              true,
			}
		default:
		}
		d.mode = ModeConfirmImportBundle{&confirmation}
	case chat.InteractionToggle[DialogControl]:
		if interaction.ID == DialogControlImportManagedWorktree && confirmation.managedWorktree.Available {
			confirmation.createManagedWorktree = !confirmation.createManagedWorktree
		}
		d.mode = ModeConfirmImportBundle{&confirmation}
	case chat.InteractionEdit[DialogControl]:
		if interaction.ID == DialogControlField {
			chat.TextFieldApply(&confirmation.projectRoot, interaction.Edit)
		}
		d.mode = ModeConfirmImportBundle{&confirmation}
	default:
		d.mode = ModeConfirmImportBundle{&confirmation}
	}
	return DashboardActionNone{}
}

func (d *DashboardState) handleConfirmationEvent(event tea.Msg, dialog ConfirmDialog) DashboardAction {
	if c, ok := dialog.confirmation.(ConfirmationSuspendSession); ok && c.keep != nil {
		// Component dispatch takes the modal out of d.mode. Restore it so
		// CancelModal can cancel the listing on every dismissal path.
		d.mode = ModeConfirm{&dialog}
	}
	if c, ok := dialog.confirmation.(ConfirmationSuspendSession); ok && c.keep != nil && !c.keep.hidden {
		b := c.keep
		dialog.form.Declare(DialogControlKeep, b.control())
		focused := dialog.form.IsFocused(DialogControlKeep)
		if press, ok := event.(tea.KeyPressMsg); ok {
			switch code := chat.KeyPressCode(press); code {
			case tea.KeyUp, tea.KeyDown:
				// Don't let a list boundary move Enter onto a destructive button.
				if focused && ((code == tea.KeyUp && b.current().selected == 0) || (code == tea.KeyDown && b.current().selected == b.rows()-1)) {
					d.lastEventConsumed = true
					return DashboardActionNone{}
				}
			case tea.KeyTab:
				d.lastEventConsumed = true
				if focused {
					dialog.form.Focus(DialogControlConfirmButton(0))
				} else {
					dialog.form.Focus(DialogControlKeep)
				}
				return DashboardActionNone{}
			case tea.KeyLeft, tea.KeyBackspace:
				if focused {
					d.lastEventConsumed = true
					b.up()
					return DashboardActionNone{}
				}
			}
		}
	}
	// Every button has a letter, derived from its label by
	// confirmationAccelerators, so a confirmation never needs Tab.
	if press, ok := event.(tea.KeyPressMsg); ok {
		letter, modifiers := chat.NormalizeKey(chat.KeyPressCode(press), press.Mod)
		if modifiers&(tea.ModCtrl|tea.ModAlt) == 0 && chat.IsCharKeyCode(letter) {
			if letter == 'v' || letter == 'V' {
				if suspend, ok := dialog.confirmation.(ConfirmationSuspendSession); ok {
					suspend.ViewingAllUntracked = !suspend.ViewingAllUntracked
					dialog.confirmation = suspend
					d.mode = ModeConfirm{&dialog}
					return DashboardActionNone{}
				}
			}
			buttons := confirmationButtons(dialog.confirmation)
			accelerators := confirmationAccelerators(buttons)
			lower := letter
			if 'A' <= lower && lower <= 'Z' {
				lower += 'a' - 'A'
			}
			if index := slices.Index(accelerators, lower); index >= 0 {
				return d.activateConfirmationButton(dialog.confirmation, index)
			}
		}
	}
	// The field's kind carries its popup state, so it is re-declared on every
	// event before the form reads keys against it.
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[DialogControl]:
		switch confirmation := dialog.confirmation.(type) {
		case ConfirmationDismiss:
			d.restoreDismissedMode(confirmation.Mode)
		case ConfirmationRepairRepositoryRemotes:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationConfigurationRepair:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationLaunchFailed:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationImportFailed:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationInstallMbx:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationConvertRawCheckout:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationCloseFailed:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationSuspendSession:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationSuspendInterrupt:
			d.restoreDismissedMode(confirmation.Previous)
		case ConfirmationDestroyStopped:
			d.restoreDismissedMode(confirmation.Previous)
		default:
			d.CancelModal()
		}
	case chat.InteractionSelect[DialogControl]:
		if interaction.ID == DialogControlKeep {
			dialog.confirmation.(ConfirmationSuspendSession).keep.current().selected = interaction.Index
		}
		d.mode = ModeConfirm{&dialog}
	case chat.InteractionActivate[DialogControl]:
		if interaction.ID == DialogControlKeep {
			b := dialog.confirmation.(ConfirmationSuspendSession).keep
			b.current().selected, _ = dialog.form.Selected(DialogControlKeep)
			d.mode = ModeConfirm{&dialog}
			return b.open()
		}

		if index, ok := interaction.ID.confirmButtonIndex(); ok {
			return d.activateConfirmationButton(dialog.confirmation, index)
		}
		d.mode = ModeConfirm{&dialog}
	default:
		d.mode = ModeConfirm{&dialog}
	}
	return DashboardActionNone{}
}

// activateConfirmationButton runs the button at index of
// confirmationButtons, where index 0 is always Cancel.
func (d *DashboardState) activateConfirmationButton(confirmation Confirmation, index int) DashboardAction {
	switch c := confirmation.(type) {
	case ConfirmationConfigurationRepair:
		d.restoreDismissedMode(c.Previous)
		switch index {
		case 1:
			return DashboardActionOpen{SessionID: c.SessionID}
		case 2:
			d.BeginSetup()
		}
		return DashboardActionNone{}
	case ConfirmationRepairRepositoryRemotes:
		d.restoreDismissedMode(c.Previous)
		if index == 1 {
			return c.Action
		}
		return DashboardActionNone{}
	case ConfirmationImportFailed:
		d.restoreDismissedMode(c.Previous)
		return DashboardActionNone{}
	case ConfirmationLaunchFailed:
		d.restoreDismissedMode(c.Previous)
		switch {
		case (c.Retry != nil && index == 2) || (c.Retry == nil && index == 1):
			d.BeginSetup()
			return DashboardActionNone{}
		case index == 1:
			var retry DashboardAction = DashboardActionNone{}
			if c.Retry != nil {
				retry = c.Retry
			}
			// A retried restore holds its archive as the wizard's Resume does,
			// so reopening the archive cannot start a second restore beside
			// it.
			if restore, ok := retry.(DashboardActionRestoreArchivedSession); ok && !d.claimArchiveRestore(restore.WikiID) {
				return DashboardActionNone{}
			}
			return retry
		}
		return DashboardActionNone{}
	case ConfirmationInstallMbx:
		d.restoreDismissedMode(c.Previous)
		if index == 1 {
			return DashboardActionInstallMbx{
				Generation: c.Generation,
				Key:        c.Key,
				MachineID:  c.MachineID,
				Machine:    c.Machine,
			}
		}
		return DashboardActionNone{}
	case ConfirmationDismiss:
		switch index {
		case 0:
			return d.restoreDismissedMode(c.Mode)
		case 1:
			d.mode = c.Mode
			d.CancelModal()
			if c.Intent == DismissalIntentCancelImport {
				return DashboardActionCancelImport{}
			}
			return DashboardActionNone{}
		}
	case ConfirmationConvertRawCheckout:
		if index == 1 {
			d.CancelModal()
			return DashboardActionConfirmRawConversion{Launch: c.Launch, Receipt: c.Receipt}
		}
		return d.restoreDismissedMode(c.Previous)
	case ConfirmationForceDestroy:
		if index == 1 {
			d.CancelModal()
			return DashboardActionForceDestroy{SessionID: c.SessionID}
		}
	case ConfirmationDestroyStopped:
		d.restoreDismissedMode(c.Previous)
		if index == 1 {
			return DashboardActionDestroyStopped{SessionID: c.SessionID}
		}
		return DashboardActionNone{}
	case ConfirmationSuspendInterrupt:
		d.restoreDismissedMode(c.Previous)
		if index == 0 {
			return DashboardActionNone{}
		}
		consent := c.Consent
		if index == 2 {
			consent.Interrupt = true
		}
		return DashboardActionSuspend{SessionID: c.SessionID, Consent: consent}
	case ConfirmationCloseFailed:
		d.restoreDismissedMode(c.Previous)
		switch index {
		case 1:
			return DashboardActionSuspend{SessionID: c.SessionID, Consent: core.SuspendConsent{}}
		case 2:
			return DashboardActionSuspend{SessionID: c.SessionID, Consent: core.SuspendConsent{
				WithoutCheckpoint:   true,
				ConfirmNoCheckpoint: true,
			}}
		default:
			return DashboardActionNone{}
		}
	case ConfirmationSuspendSession:
		if c.ConfirmingHistoryOnly {
			switch index {
			case 1:
				d.restoreDismissedMode(c.Previous)
				return DashboardActionSuspend{SessionID: c.SessionID, Consent: core.SuspendConsent{HistoryOnly: true, Interrupt: c.Interrupt}}
			case 0:
				c.ConfirmingHistoryOnly = false
				dialog := newConfirmDialog(c)
				d.mode = ModeConfirm{&dialog}
				return DashboardActionNone{}
			}
		}
		if index == 0 {
			return d.restoreDismissedMode(c.Previous)
		}
		if preflight := c.Preflight; preflight != nil && preflight.HasBlockers() {
			fixable := preflight.HasAutoFixableBlockers()
			promptIndex := 1
			if fixable {
				promptIndex = 2
			}
			switch {
			case fixable && index == 1:
				if c.keep != nil {
					c.keep.stop()
				}
				dialog := newConfirmDialog(ConfirmationSuspendSession{
					SessionID:          c.SessionID,
					RequestID:          c.RequestID,
					ChildWarningTitles: c.ChildWarningTitles,
					CanPrompt:          c.CanPrompt,
					ResolvingBlockers:  true,
				})
				d.mode = ModeConfirm{&dialog}
				return DashboardActionResolveSuspendBlockers{SessionID: c.SessionID, RequestID: c.RequestID}
			case c.CanPrompt && index == promptIndex:
				d.restoreDismissedMode(c.Previous)
				return DashboardActionPromptSession{SessionID: c.SessionID, Text: core.FormatBlockerCleanupPrompt(preflight.Blockers)}
			}
			c.ConfirmingHistoryOnly = true
			dialog := newConfirmDialog(c)
			d.mode = ModeConfirm{&dialog}
			return DashboardActionNone{}
		}
		if index == 1 && c.Preflight != nil && !c.Preflight.HasBlockers() {
			d.restoreDismissedMode(c.Previous)
			consent := c.Preflight.ShownConsent()
			return DashboardActionSuspend{SessionID: c.SessionID, Consent: consent}
		}
	case ConfirmationRestartAgent:
		if index == 1 {
			d.CancelModal()
			return DashboardActionRestartSession{SessionID: c.SessionID}
		}
	case ConfirmationRestartContainer:
		if !c.UpgradeOnly && index == 1 {
			d.CancelModal()
			return DashboardActionRestartSession{SessionID: c.SessionID}
		}
		upgradeIndex := 2
		if c.UpgradeOnly {
			upgradeIndex = 1
		}
		if index == upgradeIndex {
			d.CancelModal()
			return DashboardActionUpgradeContainer{Request: core.ContainerUpgradeRequest{
				Selection:                    c.Preview,
				AcknowledgeWritableLayerLoss: true,
			}}
		}
	case ConfirmationInterruptWork:
		if index == 1 {
			d.CancelModal()
			if c.Restart {
				return DashboardActionRestartSession{SessionID: c.SessionID}
			}
			return DashboardActionSuspend{SessionID: c.SessionID, Consent: core.SuspendConsent{Interrupt: true}}
		}
	case ConfirmationInterruptAll:
		if index == 1 {
			d.CancelModal()
			return DashboardActionInterruptAll{SessionID: c.SessionID}
		}
	case ConfirmationRecoverFailed:
		switch index {
		case 1:
			d.CancelModal()
			d.focus = FocusPrompt
			return DashboardActionOpen{SessionID: c.SessionID}
		case 2:
			d.CancelModal()
			switch {
			case c.DestroyOnly:
				dialog := d.confirmDialog(ConfirmationForceDestroy{SessionID: c.SessionID})
				d.mode = ModeConfirm{&dialog}
				return DashboardActionNone{}
			case c.RetryUpgrade:
				return DashboardActionPreviewContainerUpgrade{SessionID: c.SessionID, UpgradeOnly: true}
			}
			return d.BeginResumeFor(c.SessionID)
		}
	case ConfirmationRecoverMove:
		switch index {
		case 2:
			d.CancelModal()
			return DashboardActionRetryMove{Operation: c.Operation}
		case 3:
			d.CancelModal()
			return DashboardActionResumeMove{Operation: c.Operation}
		case 4:
			if c.Operation.AwaitsWorkerReload() && !c.Operation.QueueAdmissionStarted {
				d.CancelModal()
				return DashboardActionCancelMove{SessionID: c.Operation.Selection.SessionID, OperationID: c.Operation.OperationID}
			}
		}
	}
	d.CancelModal()
	return DashboardActionNone{}
}

func (d *DashboardState) restoreDismissedMode(mode Mode) DashboardAction {
	if mode == nil {
		d.CancelModal()
		return DashboardActionNone{}
	}
	d.mode = mode
	return DashboardActionNone{}
}

// focusedPathInput is CompletesPaths::focused_path_input. The replacement
// origin may be a URL, so it completes only while it reads as a path on the
// controller.
func (d *RepositoryOriginDialog) focusedPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	if d.submitting || !d.form.IsFocused(DialogControlField) || !core.LooksLikePath(d.replacement.Value()) {
		return nil, nil, 0, false
	}
	return &d.replacement, core.CompletionHostLocal{}, core.CompletionKindDirectories, true
}

// dismissUnfocusedCompletions is CompletesPaths::dismiss_unfocused_completions.
func (d *RepositoryOriginDialog) dismissUnfocusedCompletions() {
	if !d.form.IsFocused(DialogControlField) {
		d.replacement.DismissCompletion()
	}
}

// reconcileSessionCpuReport settles the report's machine tab and selected row
// against the current groups, returning the selected group's index (false
// when there are no groups).
func reconcileSessionCpuReport(dashboard *DashboardState, dialog *SessionCpuReportDialog, groups []MachineReport) (int, bool) {
	if len(groups) == 0 {
		dialog.machineKey = nil
		dialog.selectedSessionID = nil
		dialog.selectedRow = 0
		return 0, false
	}

	rememberedKey := dialog.machineKey
	dashboardSelection, hasDashboardSelection := dashboard.SelectedSessionID()
	groupIndex := -1
	if rememberedKey != nil {
		groupIndex = slices.IndexFunc(groups, func(group MachineReport) bool { return group.key == *rememberedKey })
	}
	if groupIndex < 0 && rememberedKey == nil && hasDashboardSelection {
		groupIndex = slices.IndexFunc(groups, func(group MachineReport) bool {
			return slices.Contains(group.sessionIDs, dashboardSelection)
		})
	}
	if groupIndex < 0 {
		groupIndex = 0
	}
	group := &groups[groupIndex]
	key := group.key
	dialog.machineKey = &key

	previousRow := dialog.selectedRow
	storedSelection := dialog.selectedSessionID
	rowIndex := -1
	if storedSelection != nil {
		rowIndex = slices.Index(group.sessionIDs, *storedSelection)
	}
	if rowIndex < 0 && storedSelection == nil && hasDashboardSelection {
		rowIndex = slices.Index(group.sessionIDs, dashboardSelection)
	}
	if rowIndex < 0 {
		rowIndex = min(previousRow, max(len(group.sessionIDs)-1, 0))
	}
	dialog.selectedSessionID = nil
	if rowIndex < len(group.sessionIDs) {
		selected := group.sessionIDs[rowIndex]
		dialog.selectedSessionID = &selected
	}
	dialog.selectedRow = rowIndex
	dialog.form.SetSelected(DialogControlSessionCpuReportRows, rowIndex)
	return groupIndex, true
}

func switchSessionCpuReportTab(dialog *SessionCpuReportDialog, groups []MachineReport, index int) {
	if index < 0 || index >= len(groups) {
		return
	}
	group := &groups[index]
	key := group.key
	dialog.machineKey = &key
	dialog.selectedRow = 0
	dialog.selectedSessionID = nil
	if len(group.sessionIDs) > 0 {
		first := group.sessionIDs[0]
		dialog.selectedSessionID = &first
	}
	dialog.form.SetSelected(DialogControlSessionCpuReportRows, 0)
	dialog.form.Focus(DialogControlSessionCpuReportRows)
}

// moveSessionCpuReportSelection moves the selected row by delta, where
// math.MinInt and math.MaxInt (Rust's isize::MIN and isize::MAX) jump to the
// first and last rows.
func moveSessionCpuReportSelection(dialog *SessionCpuReportDialog, group *MachineReport, delta int) {
	last := max(len(group.sessionIDs)-1, 0)
	var selected int
	switch {
	case delta == math.MinInt:
		selected = 0
	case delta == math.MaxInt:
		selected = last
	case delta < 0:
		selected = max(dialog.selectedRow+delta, 0)
	default:
		selected = min(dialog.selectedRow+delta, last)
	}
	selectSessionCpuReportRow(dialog, group, selected)
}

func selectSessionCpuReportRow(dialog *SessionCpuReportDialog, group *MachineReport, index int) {
	if index < 0 || index >= len(group.sessionIDs) {
		return
	}
	sessionID := group.sessionIDs[index]
	dialog.selectedRow = index
	dialog.selectedSessionID = &sessionID
	dialog.form.SetSelected(DialogControlSessionCpuReportRows, index)
	dialog.form.Focus(DialogControlSessionCpuReportRows)
}

// ShowContainerUpgradePreview asks about the restart or upgrade that preview is
// for, once its check has answered.
func (d *DashboardState) ShowContainerUpgradePreview(preview core.ContainerUpgradePreview, upgradeOnly bool) {
	if !preview.Available {
		if upgradeOnly {
			d.SetNotice(l10n.T("The container already uses the selected image."))
		} else {
			d.ShowNormalRestart(preview.SessionID)
		}
		return
	}
	d.showRestartQuestion(preview.SessionID, ConfirmationRestartContainer{
		SessionID:   preview.SessionID,
		Preview:     preview,
		UpgradeOnly: upgradeOnly,
	})
}

func (d *DashboardState) ShowNormalRestart(sessionID string) {
	interrupting := d.hasActiveWork(sessionID)
	d.showRestartQuestion(sessionID, ConfirmationRestartAgent{SessionID: sessionID, Interrupting: interrupting})
}

// showRestartQuestion opens question unless the person has opened something
// else since they chose the command. Then a notice says that nothing was
// restarted and which command asks again. It is a failure's, as what is open
// can be a failure that has just taken the bar, which drops other notices.
func (d *DashboardState) showRestartQuestion(sessionID string, question Confirmation) {
	if d.openLate(func() {
		dialog := newConfirmDialog(question)
		d.mode = ModeConfirm{&dialog}
	}) {
		return
	}
	name := FitSessionName(d.state.Get().SessionNoticeName(sessionID), NoticeNameCells)
	container, _ := question.(ConfirmationRestartContainer)
	switch {
	case container.Preview.Settings != nil:
		// Only the preview holds the new settings: another upgrade question
		// would be about the stored ones.
		d.SetFailureNotice(l10n.F("The container settings of %s were not saved: they need the container recreated. Choose Container settings again.", name))
	case container.UpgradeOnly:
		d.SetFailureNotice(l10n.F("The container upgrade of %s needs your confirmation. Choose Upgrade container again.", name))
	default:
		d.SetFailureNotice(l10n.F("The restart of %s needs your confirmation. Choose Restart agent again.", name))
	}
}

func (g *MachineReport) listKind(selected int) chat.ControlKindChoiceList {
	return chat.ControlKindChoiceList{Len: len(g.sessionIDs), Selected: selected, Identity: chat.ListKeys(g.key, string(chat.ListKeys(g.sessionIDs...)))}
}
