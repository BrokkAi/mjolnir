// Port of mj-chat/src/components/scope.rs (Form).

package chat

import (
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

// Form is a persistent, screen-local collection of interactive controls.
//
// Controls retain their identity when a screen redraws. Call
// [Form.BeginFrame], register controls in visual order while rendering, and
// finish with [Form.EndFrame]. The focus tree is rebuilt from the
// registrations and keeps the focused control when possible.
//
// The zero value is not ready for use; create one with [NewForm]. Copy a
// form with [Form.Clone]: a plain copy shares its controls' focus state.
//
// Form is only the typed face of formCore. Each control id is boxed on the
// way in and unboxed on the way out, so the implementation is compiled once
// in this package instead of once per id type in every package that uses a
// Form.
type Form[K comparable] struct {
	// Preserve type separation between distinct K instantiations without
	// changing size or comparability.
	_    [0]*K
	core formCore
}

// NewForm creates an empty form.
func NewForm[K comparable]() Form[K] {
	return Form[K]{core: newFormCore()}
}

// keyOf unboxes a control id the core returned. The core only returns ids it
// was given, so the assertion holds; a nil id (an interface K that was nil)
// unboxes to K's zero value.
func keyOf[K comparable](id any) K {
	key, _ := id.(K)
	return key
}

// interactionOf is the typed [Interaction] a core action stands for; nil for
// no action.
func interactionOf[K comparable](action formAction) Interaction[K] {
	switch action.kind {
	case actionActivate:
		return InteractionActivate[K]{ID: keyOf[K](action.id)}
	case actionToggle:
		return InteractionToggle[K]{ID: keyOf[K](action.id)}
	case actionSelect:
		return InteractionSelect[K]{ID: keyOf[K](action.id), Index: action.index}
	case actionComboBoxCommit:
		return InteractionComboBoxCommit[K]{ID: keyOf[K](action.id), Index: action.index}
	case actionComboBoxDismiss:
		return InteractionComboBoxDismiss[K]{ID: keyOf[K](action.id)}
	case actionComplete:
		return InteractionComplete[K]{ID: keyOf[K](action.id)}
	case actionPathCommit:
		return InteractionPathCommit[K]{ID: keyOf[K](action.id), Index: action.index}
	case actionPathDismiss:
		return InteractionPathDismiss[K]{ID: keyOf[K](action.id)}
	case actionEdit:
		return InteractionEdit[K]{ID: keyOf[K](action.id), Edit: action.edit}
	case actionCancel:
		return InteractionCancel[K]{}
	case actionOpaque:
		interaction, _ := action.opaque.(Interaction[K])
		return interaction
	default:
	}
	return nil
}

// actionOf is the core action for a typed [Interaction]; the inverse of
// [interactionOf].
func actionOf[K comparable](interaction Interaction[K]) formAction {
	switch interaction := interaction.(type) {
	case InteractionActivate[K]:
		return formAction{kind: actionActivate, id: interaction.ID}
	case InteractionToggle[K]:
		return formAction{kind: actionToggle, id: interaction.ID}
	case InteractionSelect[K]:
		return formAction{kind: actionSelect, id: interaction.ID, index: interaction.Index}
	case InteractionComboBoxCommit[K]:
		return formAction{kind: actionComboBoxCommit, id: interaction.ID, index: interaction.Index}
	case InteractionComboBoxDismiss[K]:
		return formAction{kind: actionComboBoxDismiss, id: interaction.ID}
	case InteractionComplete[K]:
		return formAction{kind: actionComplete, id: interaction.ID}
	case InteractionPathCommit[K]:
		return formAction{kind: actionPathCommit, id: interaction.ID, index: interaction.Index}
	case InteractionPathDismiss[K]:
		return formAction{kind: actionPathDismiss, id: interaction.ID}
	case InteractionEdit[K]:
		return formAction{kind: actionEdit, id: interaction.ID, edit: interaction.Edit}
	case InteractionCancel[K]:
		return formAction{kind: actionCancel}
	case nil:
		return formAction{}
	}
	// A pointer to one of the above: Dialog treats it as the caller's own
	// action, neither a Cancel nor an Activate, and hands it back unchanged.
	return formAction{kind: actionOpaque, opaque: interaction}
}

// resultOf is the typed event result for a core result.
func resultOf[K comparable](result formResult) EventResult[Interaction[K]] {
	return EventResult[Interaction[K]]{Consumed: result.consumed, Action: interactionOf[K](result.action)}
}

// BeginUpdate begins a metadata update between frames, preserving the drawn
// hitboxes.
//
// The dismiss control stays active. Only rendering registers it, so
// deactivating it here would leave the title bar's × unclickable for every
// event handled between two frames. Whether it may be used is
// dismissEnabled, which the owning dialog sets during the same update.
func (f *Form[K]) BeginUpdate() {
	f.core.BeginUpdate()
}

// BeginFrame marks the start of a render pass. Registrations from the
// previous pass are hidden.
func (f *Form[K]) BeginFrame() {
	f.core.BeginFrame()
}

// Viewport lays out this form's scrolling body. Focus changes reveal the
// entire half-open content row block; ordinary redraws preserve wheel
// scrolling.
func (f *Form[K]) Viewport(area uv.Rectangle, contentHeight int, focusedBlock *RowRange) FormViewport {
	return f.core.Viewport(area, contentHeight, focusedBlock)
}

// PageViewport gives Page Up and Page Down to the scrolling body when it does
// not fit its area, and reports whether it did, so the caller can name the
// keys. Call it after Viewport in each frame. The wheel scrolls the body
// without this call. Lists in the form lose their page keys while it applies.
func (f *Form[K]) PageViewport() bool {
	return f.core.PageViewport()
}

// RevealFocused reveals the focused block on the next layout, even if focus
// did not change. Use after validation adds error or help rows beneath an
// existing field.
func (f *Form[K]) RevealFocused() {
	f.core.RevealFocused()
}

// ScrollViewport moves the scrolling body by rows, up when negative, for a
// dialog with keys of its own for it.
func (f *Form[K]) ScrollViewport(rows int) {
	f.core.ScrollViewport(rows)
}

// RevealTop scrolls the body to its first row on the next layout, whatever
// has focus. Use for a message placed above the controls.
func (f *Form[K]) RevealTop() {
	f.core.RevealTop()
}

// SetFieldUsesVerticalKeys reserves vertical arrows for a field's editor or
// screen-owned history. TextField and PathField register TextInput's
// capability automatically; custom history owners set this after rendering
// and during declaration.
func (f *Form[K]) SetFieldUsesVerticalKeys(id K, usesVerticalKeys bool) {
	f.core.SetFieldUsesVerticalKeys(id, usesVerticalKeys)
}

// SetDefaultAction marks the primary action without moving keyboard focus.
func (f *Form[K]) SetDefaultAction(id K) {
	f.core.SetDefaultAction(id)
}

// IsDefaultAction reports whether id is the primary action.
func (f *Form[K]) IsDefaultAction(id K) bool {
	return f.core.IsDefaultAction(id)
}

// SetListActivation chooses command-menu or selection-list activation for a
// declared control.
func (f *Form[K]) SetListActivation(id K, activation ListActivation) {
	f.core.SetListActivation(id, activation)
}

// SetActivates says that activating id acts on target, as a Run button or a
// search field runs the command selected in a list. Enter then works while
// the last frame showed target, even if it had no room for id.
func (f *Form[K]) SetActivates(id K, target K) {
	f.core.SetActivates(id, target)
}

// SetListKeepsPageKeys gives Page Up and Page Down to a declared list while it
// has the focus this frame, for a list drawn beside a scrolling body.
func (f *Form[K]) SetListKeepsPageKeys(id K) {
	f.core.SetListKeepsPageKeys(id)
}

// SetListContents identifies list contents independently of selection
// styling and redraws. Changing the items invalidates any gesture begun
// against the old items.
func (f *Form[K]) SetListContents(id K, contents []string) {
	f.core.SetListContents(id, contents)
}

// SetListIdentity identifies domain items when distinct items can have
// identical visible labels.
func (f *Form[K]) SetListIdentity(id K, identity string) {
	f.core.SetSharedListIdentity(id, identity)
}

// SetSharedListIdentity is SetListIdentity for an identity the caller
// computed elsewhere and shares with the control. Rust skips the text
// comparison when it is the same Arc<str>; a Go string equal to itself
// compares by pointer first, so the one method serves both.
func (f *Form[K]) SetSharedListIdentity(id K, identity string) {
	f.core.SetSharedListIdentity(id, identity)
}

// Shows reports whether the last frame showed id; a control with no frame yet
// counts as shown. A dialog that acts on a control itself rather than through
// the form's routing asks this first: unlike the focused control, which the
// next frame scrolls to, a control such a key acts on stays where it is.
func (f *Form[K]) Shows(id K) bool {
	return f.core.Shows(id)
}

// ShowsRow reports whether a key may act on item of list id: the list is
// shown and, once a frame has drawn it, item's row is in the window that
// frame showed. A dialog that picks an item by a shortcut asks this first.
func (f *Form[K]) ShowsRow(id K, item int) bool {
	return f.core.ShowsRow(id, item)
}

// ControlArea returns the last registered hitbox area for id, if present.
func (f *Form[K]) ControlArea(id K) (uv.Rectangle, bool) {
	return f.core.ControlArea(id)
}

// Register registers a control with its exact drawn hitbox.
func (f *Form[K]) Register(id K, kind ControlKind, area uv.Rectangle, enabled bool) {
	f.core.Register(id, kind, area, enabled)
}

// RegisterDismiss registers the non-focusable upper-left dismissal target
// for a modal.
//
// The target is independent of regular controls so a footer Cancel button
// can retain its own hitbox and keyboard focus.
func (f *Form[K]) RegisterDismiss(area uv.Rectangle, enabled bool) {
	f.core.RegisterDismiss(area, enabled)
}

// RegisterColumns registers a row of side-by-side columns the caller drew
// inside area, such as the bars of a chart. A click anywhere in area over a
// column's [start, end) screen span selects it, and the left and right
// arrows move the selection, the way they move a tab strip's.
func (f *Form[K]) RegisterColumns(id K, area uv.Rectangle, selected int, columns [][2]int, enabled bool) {
	f.core.RegisterColumns(id, area, selected, columns, enabled)
}

// Declare declares a control for event handling before its first render.
//
// The declaration uses a zero geometry; a later render registration should
// replace it.
func (f *Form[K]) Declare(id K, kind ControlKind) {
	f.core.Declare(id, kind)
}

// DeclareWithEnabled declares a control for event handling with an explicit
// enabled state.
func (f *Form[K]) DeclareWithEnabled(id K, kind ControlKind, enabled bool) {
	f.core.DeclareWithEnabled(id, kind, enabled)
}

// Clear removes all active controls while retaining their stable identities
// for future frames.
func (f *Form[K]) Clear() {
	f.core.Clear()
}

// SetRowEnabled updates choice availability after a background result
// without waiting for another render or invalidating the list's hitboxes.
func (f *Form[K]) SetRowEnabled(id K, enabled []bool) {
	f.core.SetRowEnabled(id, enabled)
}

// ResetGeometry clears hitboxes and cursor maps while retaining
// declarations and focus identities.
func (f *Form[K]) ResetGeometry() {
	f.core.ResetGeometry()
}

// EndFrame rebuilds the focus tree and repairs focus after controls
// appeared or disappeared.
func (f *Form[K]) EndFrame(initial K) {
	f.core.EndFrame(initial)
}

// Focused returns the focused control, if any.
func (f *Form[K]) Focused() (K, bool) {
	id, ok := f.core.Focused()
	return keyOf[K](id), ok
}

// Focus requests focus for a stable control id.
func (f *Form[K]) Focus(id K) {
	f.core.Focus(id)
}

// ControlAt returns the topmost control at a point, using the same ordering as mouse dispatch.
func (f *Form[K]) ControlAt(x, y int) (K, bool) {
	hit, ok := f.core.hit(x, y)
	if !ok || hit.kind != pointerHitControl {
		var zero K
		return zero, false
	}
	return keyOf[K](hit.id), true
}

// Contains reports whether the given point is in any active control hitbox.
func (f *Form[K]) Contains(x, y int) bool {
	return f.core.Contains(x, y)
}

// Handle handles keyboard and mouse input for the form.
func (f *Form[K]) Handle(event tea.Msg) EventResult[Interaction[K]] {
	return resultOf[K](f.core.Handle(event))
}

// HandleAt handles input with an explicit monotonic time, also useful for
// deterministic tests.
func (f *Form[K]) HandleAt(event tea.Msg, now time.Time) EventResult[Interaction[K]] {
	return resultOf[K](f.core.HandleAt(event, now))
}

// WheelScrolls reports whether a wheel notch at (x, y) would scroll something
// in the form, in the direction of button (tea.MouseWheelUp or
// tea.MouseWheelDown). A form at the end of what it scrolls answers false, so
// its owner can let the notch scroll what lies beyond.
func (f *Form[K]) WheelScrolls(button tea.MouseButton, x, y int) bool {
	return f.core.wheelScrolls(button == tea.MouseWheelUp, x, y)
}

// CapturesPointer reports whether a mouse control owns a press/release
// gesture.
func (f *Form[K]) CapturesPointer() bool {
	return f.core.CapturesPointer()
}

// CancelPointer cancels a captured mouse gesture.
func (f *Form[K]) CancelPointer() {
	f.core.CancelPointer()
}

// IsEnabled reports whether the control is declared and accepts keyboard
// focus.
func (f *Form[K]) IsEnabled(id K) bool {
	return f.core.IsEnabled(id)
}

// IsFocused reports whether a control currently has input focus.
func (f *Form[K]) IsFocused(id K) bool {
	return f.core.IsFocused(id)
}

// IsArmed reports whether a control currently owns a mouse press/release
// gesture.
func (f *Form[K]) IsArmed(id K) bool {
	return f.core.IsArmed(id)
}

// DismissIsArmed reports whether the modal dismissal target owns an active
// press.
func (f *Form[K]) DismissIsArmed() bool {
	return f.core.DismissIsArmed()
}

// Selected returns the current selection metadata for a list, combobox, or
// tab strip.
func (f *Form[K]) Selected(id K) (int, bool) {
	return f.core.Selected(id)
}

// ListOffset returns the first display row currently visible for a choice
// list.
func (f *Form[K]) ListOffset(id K) int {
	return f.core.ListOffset(id)
}

// SetSelected updates selection metadata immediately, allowing batched key
// events before redraw.
func (f *Form[K]) SetSelected(id K, selected int) {
	f.core.SetSelected(id, selected)
}

// Clone copies the form for a draft: the focused control carries over, a
// physical pointer gesture does not.
func (f *Form[K]) Clone() Form[K] {
	return Form[K]{core: f.core.Clone()}
}

// Equal compares the active controls' identities, areas, enabled states and
// kinds, and the focused control.
func (f *Form[K]) Equal(other *Form[K]) bool {
	return f.core.Equal(&other.core)
}

// String renders the form's Debug summary.
func (f *Form[K]) String() string {
	return f.core.String()
}
