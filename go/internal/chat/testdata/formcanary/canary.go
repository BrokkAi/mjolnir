// Package formcanary is compiled by TestFormAndDialogCoresStayInChat to see
// what a downstream package pays for declaring a chat.Form and chat.Dialog
// of its own control-id types. It must use every Form and Dialog method and
// the generic control renderers, so each shell is instantiated here.
package formcanary

import (
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

// CanaryNamed and CanaryStruct stand for the control-id types screens
// declare: a named integer and a kind-plus-row struct.
type CanaryNamed uint8

type CanaryStruct struct {
	Kind uint8
	Row  uint64
}

// UseForm uses every Form method with id.
func UseForm[K comparable](form *chat.Form[K], id K, other K) any {
	form.BeginUpdate()
	form.BeginFrame()
	_ = form.Viewport(uv.Rect(0, 0, 10, 10), 20, nil)
	form.RevealFocused()
	form.SetFieldUsesVerticalKeys(id, true)
	form.SetDefaultAction(id)
	form.SetListActivation(id, chat.ListActivationSingleClick)
	form.SetListKeepsPageKeys(id)
	form.SetActivates(id, other)
	_ = form.Shows(id)
	_ = form.ShowsRow(id, 0)
	form.SetListContents(id, []string{"a"})
	form.SetListIdentity(id, "a")
	form.SetSharedListIdentity(id, "a")
	form.Register(id, chat.ControlKindButton{}, uv.Rect(0, 0, 1, 1), true)
	form.RegisterDismiss(uv.Rect(0, 0, 1, 1), true)
	form.RegisterColumns(id, uv.Rect(0, 0, 4, 1), 0, [][2]int{{0, 2}}, true)
	form.Declare(id, chat.ControlKindButton{})
	form.DeclareWithEnabled(other, chat.ControlKindButton{}, true)
	form.SetRowEnabled(id, nil)
	form.ResetGeometry()
	form.EndFrame(id)
	form.Focus(other)
	form.Clear()
	_, _ = form.Focused()
	_, _ = form.ControlArea(id)
	_, _ = form.Selected(id)
	form.SetSelected(id, 0)
	_ = form.ListOffset(id)
	_ = form.Contains(0, 0)
	_ = form.IsDefaultAction(id)
	_ = form.IsEnabled(id)
	_ = form.IsFocused(id)
	_ = form.IsArmed(id)
	_ = form.DismissIsArmed()
	_ = form.CapturesPointer()
	form.CancelPointer()
	clone := form.Clone()
	_ = form.Equal(&clone)
	_ = form.String()
	var event tea.Msg
	_ = form.Handle(event)
	return form.HandleAt(event, time.Time{})
}

// UseDialog uses every Dialog method with id.
func UseDialog[K comparable](dialog *chat.Dialog[K], id K, other K) any {
	dialog.TrackDraft([]string{"a"})
	dialog.TrackDraftPart("a", nil)
	dialog.SetEscapeAction(&id)
	dialog.SetDismissalScope(id, "a")
	dialog.ForgetDraftPart("a")
	_ = dialog.SubmissionPending()
	dialog.SetSubmissionPending(true)
	dialog.SetConfirmationMessage(nil)
	dialog.SetDirty(true)
	dialog.ResetDraft()
	dialog.SetDismissalEnabled(true)
	dialog.SetDismissActions([]K{id})
	dialog.SetActionRole(id, chat.ActionRolePrimary)
	buttons := []chat.ButtonSpec[K]{{ID: id, Label: "a", Enabled: true}}
	var frame *chat.Frame
	area := uv.Rect(0, 0, 10, 3)
	dialog.RenderActions(frame, area, buttons)
	dialog.RenderActionsAligned(frame, area, buttons, chat.RowAlignRight)
	dialog.RenderActionsStacked(frame, area, buttons, chat.ColumnAlignRight)
	dialog.RenderActionsInert(frame, area, buttons)
	_ = dialog.SplitActions(area, buttons)
	dialog.RenderActionsStackedInert(frame, area, buttons, chat.ColumnAlignRight)
	dialog.SetSubmit(id, other)
	dialog.SetMenu(true)
	dialog.SetBounds(area)
	dialog.CancelPointer()
	_ = dialog.ConfirmationOpen()
	_ = dialog.RequestDismissal(chat.InteractionCancel[K]{})
	var event tea.Msg
	_ = dialog.WithholdsInput(event)
	_ = dialog.Handle(event)
	dialog.RenderConfirmation(frame, area, nil)
	dialog.DeclareActions([]chat.DialogAction[K]{{ID: id, Label: "a", Role: chat.ActionRoleCancel, Enabled: true}})
	clone := dialog.Clone()
	_ = dialog.Equal(&clone)
	return UseForm(&dialog.Form, id, other)
}

// UseControls uses the generic control renderers with id.
func UseControls[K comparable](frame *chat.Frame, form *chat.Form[K], id K) {
	area := uv.Rect(0, 0, 10, 3)
	buttons := []chat.ButtonSpec[K]{{ID: id, Label: "a", Enabled: true}}
	var input chat.TextInput
	var path chat.PathInput
	var combo chat.ComboBoxState[K]
	rows := []chat.Line{chat.RawLine("a")}
	chat.ButtonRender(frame, area, "a", true, form, id)
	chat.ButtonRenderAligned(frame, area, "a", true, form, id, chat.AlignmentLeft)
	chat.ButtonRowRender(frame, area, buttons, form)
	chat.ButtonRowRenderAligned(frame, area, buttons, form, chat.RowAlignRight)
	_ = chat.ButtonColumnWidth(buttons)
	_ = chat.ButtonColumnSplit(area, buttons)
	chat.ButtonColumnRender(frame, area, buttons, form)
	chat.ButtonColumnRenderAligned(frame, area, buttons, form, chat.ColumnAlignLeft)
	chat.TextFieldRender(frame, area, &input, form, id)
	chat.TextFieldRenderUnderlined(frame, area, &input, form, id)
	chat.TextFieldRenderMultiline(frame, area, &input, true, true, form, id)
	chat.TextFieldRenderInline(frame, area, &input, false, true, form, id)
	chat.PathFieldRender(frame, area, &path, form, id)
	chat.PathFieldRenderWithin(frame, area, area, &path, form, id)
	chat.CheckboxRender(frame, area, "a", true, true, form, id)
	_, _, _ = chat.ComboBoxRender(frame, area, area, "a", rows, 0, true, true, "a", chat.PopupSideBelow, 8, form, id)
	chat.ChoiceListRender(frame, area, rows, 0, form, id)
	chat.ChoiceListRenderWindowed(frame, area, 1, 0, func(int) chat.Line { return rows[0] }, form, id)
	chat.ChoiceListRenderWrapped(frame, area, rows, nil, 0, 0, form, id)
	chat.ChoiceListRenderWithRows(frame, area, rows, 0, nil, nil, form, id)
	chat.TabStripRender(frame, area, []string{"a"}, 0, form, id)
	chat.TabStripRenderEnabled(frame, area, []string{"a"}, 0, true, form, id)
	_ = chat.DismissibleModalTitle(form, area, "a", chat.Style{}, true)
	_ = combo.Route(chat.InteractionCancel[K]{})
}

// Instantiations are what the canary compiles: both id types, so the shapes
// are the ones real callers instantiate.
func Instantiations() {
	var frame *chat.Frame
	named := chat.NewDialog[CanaryNamed]()
	structured := chat.NewDialog[CanaryStruct]()
	namedForm := chat.NewForm[CanaryNamed]()
	structForm := chat.NewForm[CanaryStruct]()
	UseDialog(&named, 1, 2)
	UseDialog(&structured, CanaryStruct{1, 1}, CanaryStruct{1, 2})
	UseForm(&namedForm, 1, 2)
	UseForm(&structForm, CanaryStruct{1, 1}, CanaryStruct{1, 2})
	UseControls(frame, &namedForm, 1)
	UseControls(frame, &structForm, CanaryStruct{1, 1})
}
