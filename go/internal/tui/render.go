// Port of mj-tui/src/render.rs.
//
// Dashboard rendering: pane layout, session tables, capacity, quotas, footer.
// The submodules (render/capacity.rs, render/footer.rs, render/quota_pools.rs,
// render/quotas.rs, render/sessions.rs) are the render_*.go files beside this
// one; Rust re-exports their items into `crate::render`, which in package tui
// they already are. Rust's ratatui Table is render_table_widget.go.
//
// The test-only `render` (draws the combined surface with no conversation)
// is declared with the tests, as renderRender, because it calls the combined
// surface's test-only entry point.
package tui

import (
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// sessionTableChromeHeight is the rows a bordered table spends outside its
// body: two borders and the header row.
const sessionTableChromeHeight = 3

// sessionActionsHeight is one fixed row at the top of Sessions for Create
// and Resume.
const sessionActionsHeight = 1

// takeSelectionRecenter reports whether this pane requested that its
// selected row be visible again, and consumes the request. Sessions and
// Targets request this on keyboard movement; Quota also uses it when its
// selected identity moves during a refresh.
func takeSelectionRecenter(dashboard *DashboardState, focus Focus) bool {
	if dashboard.recenterOnSelection != nil && *dashboard.recenterOnSelection == focus {
		dashboard.recenterOnSelection = nil
		return true
	}
	return false
}

// renderModal draws the active modal over the dashboard already on the
// frame. Each modal clears its own centered rect, so the panes stay visible
// around it.
//
// The registry moves out for the call because the modal renderers read the
// rest of the dashboard while they register their own surfaces.
func renderModal(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState) {
	dashboard.prepareDialogState()
	surfaces := dashboard.frameSurfaces
	dashboard.frameSurfaces = chat.FrameSurfaces{}
	if dialog := dashboard.awayDialog(); dialog != nil {
		operatorAwayRender(frame, area, dashboard, dialog, &surfaces)
		dashboard.frameSurfaces = surfaces
		return
	}
	switch mode := dashboard.mode.(type) {
	case ModeNew:
		renderNewWizard(frame, area, dashboard, mode.NewWizard, &surfaces)
	case ModeResume:
		renderResumeWizard(frame, area, dashboard, mode.ResumeWizard, &surfaces)
	case ModeResumeDialog:
		renderResumeDialog(frame, area, dashboard, mode.ResumeDialog, &surfaces)
	case ModeRepositoryOrigin:
		renderRepositoryOrigin(frame, area, mode.RepositoryOriginDialog, &surfaces)
	case ModeMissingDirectory:
		renderMissingDirectory(frame, area, mode.MissingDirectoryDialog, &surfaces)
	case ModeConfigId:
		renderConfigIDEditor(frame, area, mode.ConfigIdEditor, &surfaces)
	case ModeTargetActions:
		renderTargetActions(frame, area, dashboard, mode.TargetActionsDialog, &surfaces)
	case ModeWeb:
		renderWebDialog(frame, area, mode.WebDialog, &surfaces)
	case ModeWorkspaceManager:
		renderWorkspaceManager(frame, area, mode.WorkspaceManager, &surfaces)
	case ModeRename:
		renderRenameEditor(frame, area, mode.RenameEditor, &surfaces)
	case ModeChangedFiles:
		renderChangedFiles(frame, area, dashboard, mode.ChangedFilesDialog, &surfaces)
	case ModeSessionCpuReport:
		renderSessionCpuReport(frame, area, dashboard, mode.SessionCpuReportDialog, &surfaces)
	case ModeSessionUsageReport:
		sessionUsageReportRender(frame, area, mode.SessionUsageDialog, &surfaces)
	case ModeNoticeLog:
		renderNoticeLog(frame, area, dashboard, mode.NoticeLogDialog, &surfaces)
	case ModeEditContainer:
		renderContainerEditor(frame, area, mode.ContainerEditor, &surfaces)
	case ModeGitIdentity:
		renderGitIdentityDialog(frame, area, mode.GitIdentityDialog, &surfaces)
	case ModeImporting:
		renderImportProgress(frame, area, mode.ImportProgress, &surfaces)
	case ModeConfirmImportBundle:
		renderImportBundleConfirmation(frame, area, mode.ImportBundleConfirmation, &surfaces)
	case ModeConfirm:
		renderConfirmation(frame, area, dashboard, mode.ConfirmDialog, &surfaces)
	case ModePalette:
		renderPalette(frame, area, dashboard, mode.CommandPalette, &surfaces)
	case ModeSetup:
		renderSetup(frame, area, dashboard, mode.SetupDialog, &surfaces)
	case ModeWelcome:
		renderWelcome(frame, area, dashboard, mode.WelcomeDialog, &surfaces)
	case ModeDashboard:
	}
	dashboard.renderDialogConfirmation(frame, area, &surfaces)
	dashboard.frameSurfaces = surfaces
}

// minimumTerminalWidth is the width from which the Sessions sidebar sits
// beside the conversation. Below it, down to [narrowTerminalWidth], the
// sidebar stacks above.
const minimumTerminalWidth = 80

// narrowTerminalWidth is the narrowest frame the dashboard draws at all.
const narrowTerminalWidth = 60

// TerminalSizeRequirement is which dimension of the terminal is too small,
// and the size it needs.
//
//sumtype:decl
type TerminalSizeRequirement interface {
	isTerminalSizeRequirement()
}

// TerminalSizeRequirementWidth needs at least Value columns.
type TerminalSizeRequirementWidth struct{ Value int }

// TerminalSizeRequirementHeight needs at least Value rows.
type TerminalSizeRequirementHeight struct{ Value int }

func (TerminalSizeRequirementWidth) isTerminalSizeRequirement()  {}
func (TerminalSizeRequirementHeight) isTerminalSizeRequirement() {}

// OnlyTooSmallShown reports whether the last frame's "Terminal too small" is
// all there is to see, so input would act on something the person cannot see.
// An open dialog is still drawn over the height notice; over the width notice
// only the away dialog is.
func (d *DashboardState) OnlyTooSmallShown() bool {
	switch d.tooSmall.(type) {
	case TerminalSizeRequirementWidth:
		return d.awayDialog() == nil
	case TerminalSizeRequirementHeight:
		return !d.componentModalOpen()
	default:
		return false
	}
}

// renderTerminalTooSmall replaces the dashboard with a centered notice saying
// how much larger the terminal must be.
func renderTerminalTooSmall(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, requirement TerminalSizeRequirement) {
	dashboard.tooSmall = requirement
	var instructions []chat.Line
	switch requirement := requirement.(type) {
	case TerminalSizeRequirementWidth:
		instructions = []chat.Line{
			chat.RawLine(l10n.Count(requirement.Value, "Need at least %d column.", "Need at least %d columns.", requirement.Value)),
			chat.RawLine(l10n.F("Current width: %d.", area.Dx())),
		}
	case TerminalSizeRequirementHeight:
		instructions = []chat.Line{chat.RawLine(l10n.Count(requirement.Value,
			"Increase height to at least %d row (currently %d).",
			"Increase height to at least %d rows (currently %d).", requirement.Value, area.Dy()))}
	}
	frame.RenderWidget(chat.Clear{}, area)
	lines := append([]chat.Line{chat.StyledLine(l10n.T("Terminal too small"), chat.Style{}.Bold())}, instructions...)
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(lines...)).WithAlignment(chat.AlignmentCenter), area)
}
