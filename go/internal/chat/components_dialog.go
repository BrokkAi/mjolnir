// Port of mj-chat/src/components/dialog.rs.

package chat

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Shared dialog interaction, draft protection, and presentation.

// ActionRole is the meaning of an action, independent of its label and
// position.
type ActionRole int

const (
	ActionRoleCancel ActionRole = iota
	ActionRoleBack
	ActionRoleSecondary
	ActionRolePrimary
)

// DialogAction is a dialog action declared once for keyboard behavior and
// presentation.
type DialogAction[K comparable] struct {
	ID      K
	Label   string
	Role    ActionRole
	Enabled bool
}

// Dialog is persistent dialog state. Domain drafts and I/O remain with the
// screen.
//
// The embedded Form is Rust's `Deref<Target = Form<K>>`: every form method
// is available on the dialog. Create one with [NewDialog].
//
// Like [Form], Dialog is the typed face of a non-generic core (dialogCore),
// so its behavior is compiled once in this package and not once per id type
// in every package that declares a Dialog.
type Dialog[K comparable] struct {
	Form[K]
	core dialogCore
}

// NewDialog creates a dialog with no controls.
func NewDialog[K comparable]() Dialog[K] {
	form := NewForm[K]()
	form.core.keysNeedRoom = true
	return Dialog[K]{Form: form, core: newDialogCore()}
}

// boxKeys boxes ids for the core.
func boxKeys[K comparable](keys []K) []any {
	boxed := make([]any, len(keys))
	for i, key := range keys {
		boxed[i] = key
	}
	return boxed
}

// boxOptionalKey boxes an optional id for the core, copying it so the core
// does not alias the caller's storage.
func boxOptionalKey[K comparable](key *K) *any {
	if key == nil {
		return nil
	}
	boxed := any(*key)
	return &boxed
}

// TrackDraft compares editable values only. Call before handling edits and
// after rendering.
func (d *Dialog[K]) TrackDraft(values []string) {
	d.core.trackDraftPart("draft", values)
}

// TrackDraftPart tracks lazily populated editor fields without treating
// navigation as an edit.
func (d *Dialog[K]) TrackDraftPart(name string, values []string) {
	d.core.trackDraftPart(name, values)
}

// SetEscapeAction chooses the innermost editor action for Escape and its
// close control; nil restores Escape's own dismissal.
func (d *Dialog[K]) SetEscapeAction(action *K) {
	d.core.escapeAction = boxOptionalKey(action)
}

// SetDismissalScope says which draft part dismissing through action
// discards.
func (d *Dialog[K]) SetDismissalScope(action K, part string) {
	d.core.setDismissalScope(action, part)
}

// ForgetDraftPart stops tracking a draft part.
func (d *Dialog[K]) ForgetDraftPart(part string) {
	d.core.forgetDraftPart(part)
}

// SubmissionPending prevents duplicate submission while a supervised
// operation is pending.
func (d *Dialog[K]) SubmissionPending() bool {
	return d.core.submissionPending
}

// SetSubmissionPending records whether a submission is in flight.
func (d *Dialog[K]) SetSubmissionPending(pending bool) {
	d.core.submissionPending = pending
}

// SetConfirmationMessage says in the discard prompt which changes it
// discards. Without one the prompt says only that the changes have not been
// saved.
func (d *Dialog[K]) SetConfirmationMessage(message *string) {
	d.core.confirmationMessage = message
}

// SetDirty overrides whether the draft has unsaved changes.
func (d *Dialog[K]) SetDirty(dirty bool) {
	d.core.dirty = dirty
}

// ResetDraft starts a new editor baseline after a successful save or a
// change of task.
func (d *Dialog[K]) ResetDraft() {
	d.core.baselines = nil
	d.core.dirty = false
}

// SetDismissalEnabled locks dismissal only while the owning operation
// cannot be rolled back.
func (d *Dialog[K]) SetDismissalEnabled(enabled bool) {
	d.core.dismissalEnabled = enabled
}

// SetDismissActions sets the actions that dismiss the dialog.
func (d *Dialog[K]) SetDismissActions(actions []K) {
	d.core.dismissActions = boxKeys(actions)
}

// SetActionRole declares the role of an action.
func (d *Dialog[K]) SetActionRole(id K, role ActionRole) {
	d.core.setActionRole(&d.Form.core, id, role)
}

// RenderActions renders actions in the declared semantic order with the
// shared button geometry.
func (d *Dialog[K]) RenderActions(frame *Frame, area uv.Rectangle, buttons []ButtonSpec[K]) {
	d.RenderActionsAligned(frame, area, buttons, RowAlignLeft)
}

// RenderActionsAligned draws the action row packed against align, in the
// same role order.
func (d *Dialog[K]) RenderActionsAligned(frame *Frame, area uv.Rectangle, buttons []ButtonSpec[K], align RowAlign) {
	d.core.renderActionsAligned(frame, area, &d.Form.core, buttonSpecs(buttons), align)
}

// RenderActionsStacked draws the action column packed against align, in the
// same role order.
func (d *Dialog[K]) RenderActionsStacked(frame *Frame, area uv.Rectangle, buttons []ButtonSpec[K], align ColumnAlign) {
	d.core.renderActionsStacked(frame, area, &d.Form.core, buttonSpecs(buttons), align)
}

// RenderActionsInert draws the action row without registering hitboxes.
//
// The row counterpart of [Dialog.RenderActionsStackedInert], for a page
// that stays visible behind a popup.
func (d *Dialog[K]) RenderActionsInert(frame *Frame, area uv.Rectangle, buttons []ButtonSpec[K]) {
	d.core.renderActionsInert(frame, area, &d.Form.core, buttonSpecs(buttons))
}

// SplitActions splits area into the page body and the action column beside
// it.
//
// Prefer this to [ButtonColumnSplit] so the column is sized from the same
// labels the stack renders, including a pending rewrite.
func (d *Dialog[K]) SplitActions(area uv.Rectangle, buttons []ButtonSpec[K]) ColumnSplit {
	return d.core.splitActions(area, &d.Form.core, buttonSpecs(buttons))
}

// RenderActionsStackedInert draws the action column without registering
// hitboxes.
//
// A page that stays visible behind a popup mirrors its stack through this
// so the controls keep their places, while a click on the overlay covering
// them cannot reach a control behind it.
func (d *Dialog[K]) RenderActionsStackedInert(frame *Frame, area uv.Rectangle, buttons []ButtonSpec[K], align ColumnAlign) {
	d.core.renderActionsStackedInert(frame, area, &d.Form.core, buttonSpecs(buttons), align)
}

// SetSubmit declares which action Enter in a single-line field invokes.
func (d *Dialog[K]) SetSubmit(field K, action K) {
	d.core.setSubmit(field, action)
}

// SetMenu says whether the dialog is a command menu: a command menu closes
// when clicked outside its frame; forms do not.
func (d *Dialog[K]) SetMenu(menu bool) {
	d.core.menu = menu
}

// SetBounds records the dialog's frame for outside-click detection.
func (d *Dialog[K]) SetBounds(bounds uv.Rectangle) {
	d.core.bounds = bounds
}

// CancelPointer cancels captured gestures in the form and the discard
// prompt.
func (d *Dialog[K]) CancelPointer() {
	d.Form.CancelPointer()
	d.core.confirmation.CancelPointer()
}

// ConfirmationOpen reports whether the discard prompt is open.
func (d *Dialog[K]) ConfirmationOpen() bool {
	return d.core.confirmationOpen()
}

// WithholdsInput reports whether event is a key or a paste for a focused
// control that the terminal is too short to show. The owner must drop it: it
// would change something the user cannot see. Tab and Escape are never
// withheld, and neither is anything before the first frame.
func (d *Dialog[K]) WithholdsInput(event tea.Msg) bool {
	return d.core.withholdsInput(&d.Form.core, event)
}

// RequestDismissal passes both explicit Cancel actions and Escape through
// the draft protection.
func (d *Dialog[K]) RequestDismissal(action Interaction[K]) EventResult[Interaction[K]] {
	return resultOf[K](d.core.requestDismissal(&d.Form.core, actionOf(action)))
}

// Handle routes an event to the discard prompt when it is open, otherwise
// to the form, applying the dialog's escape, submit, and dismissal rules.
func (d *Dialog[K]) Handle(event tea.Msg) EventResult[Interaction[K]] {
	return d.HandleAt(event, time.Now())
}

// HandleAt is Handle at an explicit time. It keeps a dialog's rules in force
// for a caller with its own clock: the embedded Form's HandleAt skips them.
func (d *Dialog[K]) HandleAt(event tea.Msg, now time.Time) EventResult[Interaction[K]] {
	return resultOf[K](d.core.handle(&d.Form.core, event, now))
}

// RenderConfirmation draws the reusable discard prompt above the owning
// dialog without losing its focus.
func (d *Dialog[K]) RenderConfirmation(frame *Frame, area uv.Rectangle, surfaces *FrameSurfaces) {
	d.core.renderConfirmation(frame, area, surfaces)
}

// DeclareActions declares the dialog's actions with their roles and enabled
// states.
func (d *Dialog[K]) DeclareActions(actions []DialogAction[K]) {
	boxed := make([]dialogAction, len(actions))
	for i, action := range actions {
		boxed[i] = dialogAction{id: action.ID, role: action.Role, enabled: action.Enabled}
	}
	d.core.declareActions(&d.Form.core, boxed)
}

// Clone copies the dialog, cloning its forms (Rust's derived Clone).
func (d *Dialog[K]) Clone() Dialog[K] {
	return Dialog[K]{Form: d.Form.Clone(), core: d.core.clone()}
}

// Equal compares two dialogs field by field (Rust's derived PartialEq).
func (d *Dialog[K]) Equal(other *Dialog[K]) bool {
	return d.Form.Equal(&other.Form) && d.core.equal(&other.core)
}

// DialogShell is the common modal layout that keeps actions out of the
// scrolling body.
type DialogShell struct{}

// DialogLayout is the body, status row, and action row of a dialog.
type DialogLayout struct {
	Body    uv.Rectangle
	Status  uv.Rectangle
	Actions uv.Rectangle
}

// DialogShellPaddedInner leaves one cell of padding inside the top and side
// borders, none at the bottom. Reserve a status row with
// `DialogShellLayout(inner, 1)` for the gap above actions.
func DialogShellPaddedInner(popup uv.Rectangle) uv.Rectangle {
	inner := RectInner(popup, Margin{Horizontal: 2, Vertical: 1})
	top := min(inner.Dy(), 1)
	return uv.Rect(inner.Min.X, inner.Min.Y+top, inner.Dx(), inner.Dy()-top)
}

// DialogShellLayout splits inner into the body, statusRows of status, and
// one action row.
func DialogShellLayout(inner uv.Rectangle, statusRows int) DialogLayout {
	height := inner.Dy()
	footer := min(height, 1)
	status := min(statusRows, max(height-footer, 0))
	bodyHeight := max(height-(footer+status), 0)
	x, y, width := inner.Min.X, inner.Min.Y, inner.Dx()
	return DialogLayout{
		Body:    uv.Rect(x, y, width, bodyHeight),
		Status:  uv.Rect(x, y+bodyHeight, width, status),
		Actions: uv.Rect(x, y+bodyHeight+status, width, footer),
	}
}

// DialogShellHints is the footer hint line for a command menu (commands) or
// a selection list.
func DialogShellHints(commands bool) Line {
	glyphs := ThemeGlyphs()
	arrows, separator := glyphs.ArrowsVertical, glyphs.FooterSeparator
	// Each hint starts with its key, as a footer hint does.
	hints := []string{arrows + " " + l10n.T("select"), l10n.T("Double-click/Enter opens"), l10n.T("Tab moves"), l10n.T("Esc back")}
	if commands {
		hints = []string{arrows + " " + l10n.T("browse"), l10n.T("Click/Enter runs"), l10n.T("Tab moves"), l10n.T("Esc closes")}
	}
	return StyledLine(" "+strings.Join(hints, separator)+" ", Muted())
}
