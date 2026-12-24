// Port of mj-tui/src/widgets.rs.

// Small drawing primitives shared by the dashboard, dialogs, and wizards.
//
// Modal geometry is shared with the chat view, so it lives in package chat.
// Rust re-exports those helpers here so `crate::widgets` stays the single
// import site for dashboard code; Go has no re-exports, so these are thin
// wrappers (and a type alias) over chat's functions, and calling chat's
// directly is equally correct.

package tui

import (
	"math"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Truncate is chat's Truncate (`mj_chat::components::Truncate`).
type Truncate = chat.Truncate

// TruncateSummary and TruncatePlain are Rust's `Truncate::SUMMARY` and
// `Truncate::PLAIN`, re-exported with the type.
var (
	TruncateSummary = chat.TruncateSummary
	TruncatePlain   = chat.TruncatePlain
)

// truncateToCells is chat's TruncateToCells.
func truncateToCells(text string, width int, options Truncate) string {
	return chat.TruncateToCells(text, width, options)
}

// borderedContent is chat's BorderedContent.
func borderedContent(area uv.Rectangle) uv.Rectangle {
	return chat.BorderedContent(area)
}

// centeredModal is chat's CenteredModal.
func centeredModal(frame *chat.Frame, surfaces *chat.FrameSurfaces, widthPercent, height int, area uv.Rectangle) uv.Rectangle {
	return chat.CenteredModal(frame, surfaces, widthPercent, height, area)
}

// centeredModalFixed is chat's CenteredModalFixed.
func centeredModalFixed(frame *chat.Frame, surfaces *chat.FrameSurfaces, width, height int, area uv.Rectangle) uv.Rectangle {
	return chat.CenteredModalFixed(frame, surfaces, width, height, area)
}

// centeredRect is chat's CenteredRect.
func centeredRect(widthPercent, height int, area uv.Rectangle) uv.Rectangle {
	return chat.CenteredRect(widthPercent, height, area)
}

// dismissibleModalTitle is chat's DismissibleModalTitle.
func dismissibleModalTitle[K comparable](form *chat.Form[K], popup uv.Rectangle, title string, titleStyle chat.Style, enabled bool) chat.Line {
	return chat.DismissibleModalTitle(form, popup, title, titleStyle, enabled)
}

// modalArea is chat's ModalArea.
func modalArea(area uv.Rectangle) uv.Rectangle {
	return chat.ModalArea(area)
}

// popupInnerWidth is the width inside the border of a popup of widthPercent.
func popupInnerWidth(widthPercent int, area uv.Rectangle) int {
	return max(centeredRect(widthPercent, 1, area).Dx()-2, 0)
}

// popupHeight is the height of a popup that shows every wrapped line of
// paragraph, and at least nominal rows for it, above controls rows and inside
// a border.
func popupHeight(paragraph *chat.Paragraph, widthPercent, nominal, controls int, area uv.Rectangle) int {
	// Rust's height is a u16 and saturates there.
	wrapped := min(paragraph.LineCount(popupInnerWidth(widthPercent, area)), math.MaxUint16)
	return max(nominal, wrapped) + controls + 2
}

// renderScrollingModal draws a modal's border and background and returns the
// scrolling body inside it. While the body does not fit, Page Up and Page Down
// scroll it and the bottom border says so. The modal's background resets the
// colors of what it covers, so everything inside is drawn after it.
func renderScrollingModal[K comparable](frame *chat.Frame, form *chat.Dialog[K], popup uv.Rectangle, title chat.Line, body uv.Rectangle, rows int, focused *chat.RowRange) chat.FormViewport {
	viewport := form.Viewport(body, rows, focused)
	modal := chat.Modal().WithTitle(title)
	if form.PageViewport() {
		modal = modal.WithTitleBottom(chat.StyledLine(" "+l10n.T("PgUp/PgDn scroll")+" ", chat.Muted()))
	}
	frame.RenderWidget(modal, popup)
	return viewport
}

// renderViewportText draws the part of paragraph that viewport shows, when its
// height wrapped rows start at content row start.
func renderViewportText(frame *chat.Frame, viewport chat.FormViewport, paragraph chat.Paragraph, start, height int) {
	if rect := viewport.Row(start, height); rect.Dy() > 0 {
		frame.RenderWidget(paragraph.WithScroll(max(viewport.Offset()-start, 0), 0), rect)
	}
}

// formatResourceBytes is core's FormatResourceBytes.
func formatResourceBytes(bytes uint64) string {
	return core.FormatResourceBytes(bytes)
}
