// Tests ported from mj-chat/src/components/dialog.rs.

package chat

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

func dialogEditor() Dialog[uint8] {
	dialog := NewDialog[uint8]()
	dialog.Declare(1, ControlKindTextField{})
	dialog.DeclareActions([]DialogAction[uint8]{
		{ID: 2, Label: "Cancel", Role: ActionRoleCancel, Enabled: true},
		{ID: 3, Label: "Save", Role: ActionRolePrimary, Enabled: true},
	})
	dialog.SetSubmit(1, 3)
	dialog.EndFrame(1)
	dialog.TrackDraft([]string{"original"})
	return dialog
}

func requireFocused[K comparable](t *testing.T, form *Form[K], want K) {
	t.Helper()
	if got, ok := form.Focused(); !ok || got != want {
		t.Fatalf("focused = %v (%t), want %v", got, ok, want)
	}
}

func requireAction[K comparable](t *testing.T, got Interaction[K], want Interaction[K]) {
	t.Helper()
	if !interactionsEqual(got, want) {
		t.Fatalf("action = %s, want %s", debugInteraction(got), debugInteraction(want))
	}
}

func TestDismissalProtectsDraftAndRestoresFieldFocus(t *testing.T) {
	dialog := dialogEditor()
	dialog.TrackDraft([]string{"edited"})
	requireAction(t, dialog.Handle(key(tea.KeyEscape)).Action, nil)
	if !dialog.ConfirmationOpen() {
		t.Fatal("escape on a dirty draft does not ask")
	}
	requireAction(t, dialog.Handle(key(tea.KeyEnter)).Action, nil)
	if dialog.ConfirmationOpen() {
		t.Fatal("keep editing leaves the prompt open")
	}
	requireFocused(t, &dialog.Form, 1)
	dialog.Handle(key(tea.KeyEscape))
	dialog.Handle(key(tea.KeyRight))
	requireAction[uint8](t, dialog.Handle(key(tea.KeyEnter)).Action, InteractionCancel[uint8]{})
}

func TestRevertingChangesClosesWithoutAPromptAndCancelButtonUsesSameGuard(t *testing.T) {
	dialog := dialogEditor()
	dialog.TrackDraft([]string{"edited"})
	dialog.Focus(2)
	dialog.Handle(key(tea.KeyEnter))
	if !dialog.ConfirmationOpen() {
		t.Fatal("cancel on a dirty draft does not ask")
	}
	dialog.Handle(key(tea.KeyEscape))
	dialog.TrackDraft([]string{"original"})
	requireAction[uint8](t, dialog.Handle(key(tea.KeyEnter)).Action, InteractionActivate[uint8]{ID: 2})
}

func TestChildDismissalDoesNotDiscardTheParentDraft(t *testing.T) {
	dialog := dialogEditor()
	dialog.Declare(4, ControlKindButton{})
	dialog.SetDismissActions([]uint8{2, 4})
	child := uint8(4)
	dialog.SetEscapeAction(&child)
	dialog.SetDismissalScope(4, "child")
	dialog.TrackDraftPart("child", []string{"unchanged"})
	dialog.TrackDraft([]string{"edited parent"})
	requireAction[uint8](t, dialog.Handle(key(tea.KeyEscape)).Action, InteractionActivate[uint8]{ID: 4})
	dialog.SetEscapeAction(nil)
	dialog.Handle(key(tea.KeyEscape))
	if !dialog.ConfirmationOpen() {
		t.Fatal("escape without the child scope does not protect the parent draft")
	}
}

func TestDiscardActionsRemainVisibleOnASmallTerminal(t *testing.T) {
	dialog := dialogEditor()
	dialog.TrackDraft([]string{"changed"})
	dialog.Handle(key(tea.KeyEscape))
	terminal := newComponentTerminal(45, 12)
	terminal.draw(func(frame *Frame) {
		surfaces := NewFrameSurfaces()
		dialog.RenderConfirmation(frame, frame.Area(), &surfaces)
	})
	text := terminal.content()
	if !strings.Contains(text, "Keep editing") {
		t.Fatalf("Keep editing missing from %q", text)
	}
	if !strings.Contains(text, "Discard") {
		t.Fatalf("Discard missing from %q", text)
	}
}

// interactionsEqual compares two optional interactions as Rust's derived
// PartialEq does.
func interactionsEqual[K comparable](a, b Interaction[K]) bool {
	return formActionsEqual(actionOf(a), actionOf(b))
}

// #2633: the owner drops input that a form withholds, so the form must not
// withhold it from a control because an earlier frame, page or list was drawn.
func TestADialogWithholdsInputOnlyFromAControlItsLastFrameHadNoRowFor(t *testing.T) {
	const field, button, path = uint8(1), uint8(2), uint8(3)
	dialog := NewDialog[uint8]()
	want := func(when string, withheld bool) {
		t.Helper()
		if got := dialog.WithholdsInput(key('x')); got != withheld {
			t.Fatalf("%s: withheld %t, want %t", when, got, withheld)
		}
	}
	declare := func(id uint8, kind ControlKind) {
		dialog.BeginUpdate()
		dialog.Declare(id, kind)
		dialog.Declare(button, ControlKindButton{})
		dialog.EndFrame(id)
	}
	draw := func(id uint8, kind ControlKind, area uv.Rectangle) {
		dialog.ResetGeometry()
		dialog.BeginFrame()
		dialog.Register(id, kind, area, true)
		dialog.Register(button, ControlKindButton{}, uv.Rect(0, 9, 5, 1), true)
		dialog.EndFrame(id)
	}
	row, noRow := uv.Rect(0, 0, 5, 1), uv.Rectangle{}

	declare(field, ControlKindTextField{})
	want("before the first frame", false)
	draw(field, ControlKindTextField{}, noRow)
	want("no row", true)
	declare(field, ControlKindTextField{})
	want("no row, declared again for the next event", true)
	if clone := dialog.Clone(); !clone.WithholdsInput(key('x')) {
		t.Fatal("a copy of the dialog takes the input")
	}
	declare(path, ControlKindPathField{})
	want("another page in the same form", false)
	declare(field, ControlKindTextField{})
	want("the first page again", false)
	draw(field, ControlKindTextField{}, row)
	want("a row", false)
	dialog.ResetGeometry()
	want("nothing drawn", true)
	declare(path, ControlKindPathField{})
	want("another page after nothing was drawn", false)
	draw(path, ControlKindPathField{}, row)
	declare(path, ControlKindPathField{Len: 4, Expanded: true})
	want("a list that grew since the frame", false)

	body := uv.Rect(0, 0, 5, 2)
	scroll := func(area uv.Rectangle, place func(FormViewport) uv.Rectangle) {
		dialog.ResetGeometry()
		dialog.BeginFrame()
		viewport := dialog.Viewport(area, 8, nil)
		dialog.Register(path, ControlKindPathField{}, place(viewport), true)
		dialog.Register(button, ControlKindButton{}, uv.Rect(0, 9, 5, 1), true)
		dialog.EndFrame(path)
	}
	lastRow := func(viewport FormViewport) uv.Rectangle { return viewport.Row(7, 1) }
	scroll(body, lastRow)
	want("scrolled out of a body with rows", false)
	scroll(uv.Rect(0, 0, 5, 0), lastRow)
	want("a body without rows", true)
	scroll(body, func(viewport FormViewport) uv.Rectangle {
		visible := viewport.Row(0, 1)
		return uv.Rect(visible.Max.X, visible.Min.Y, 0, 1)
	})
	want("a label that leaves its field no cells in the body", true)
	for name, outside := range map[string]uv.Rectangle{
		"no rows below the body":   uv.Rect(0, 2, 5, 0),
		"no cells below the body":  uv.Rect(5, 2, 0, 1),
		"no rows beside the body":  uv.Rect(5, 0, 5, 0),
		"nothing drawn at its row": noRow,
	} {
		scroll(body, func(FormViewport) uv.Rectangle { return outside })
		want(name, true)
	}

	// Enter and Space would act on the hidden control. Its other keys may be the
	// dialog's own, so they pass unless the dialog shows no control at all.
	for name, kind := range map[string]ControlKind{
		"button": ControlKindButton{}, "checkbox": ControlKindCheckbox{}, "tabs": ControlKindTabs{Len: 2}, "list": ControlKindChoiceList{Len: 2},
	} {
		for _, other := range []uv.Rectangle{row, noRow} {
			dialog = NewDialog[uint8]()
			dialog.BeginFrame()
			dialog.Register(button, kind, noRow, true)
			dialog.Register(field, ControlKindTextField{}, other, true)
			dialog.EndFrame(button)
			want(fmt.Sprintf("a hidden %s beside a field at %v", name, other), other.Empty())
			if !dialog.WithholdsInput(key(tea.KeyEnter)) || !dialog.WithholdsInput(key(' ')) {
				t.Fatalf("a hidden %s beside a field at %v takes Enter or Space", name, other)
			}
			if dialog.WithholdsInput(key(tea.KeyTab)) || dialog.WithholdsInput(key(tea.KeyEscape)) {
				t.Fatalf("a hidden %s beside a field at %v withholds Tab or Escape", name, other)
			}
		}
	}

	// A body without rows withholds them too: the dialog's own use of Delete may
	// act on what that body does not show.
	for rows, withheld := range map[int]bool{0: true, 1: false} {
		dialog = NewDialog[uint8]()
		dialog.BeginFrame()
		dialog.Viewport(uv.Rect(0, 0, 5, rows), 8, nil)
		dialog.Register(field, ControlKindButton{}, uv.Rect(5, 0, 5, 0), true)
		dialog.Register(button, ControlKindButton{}, uv.Rect(0, 9, 5, 1), true)
		dialog.EndFrame(field)
		if got := dialog.WithholdsInput(key(tea.KeyDelete)); got != withheld {
			t.Fatalf("Delete at a hidden button beside a body of %d rows: withheld %t, want %t", rows, got, withheld)
		}
	}

	// A row of buttons scrolls to the focused one, so Tab and Enter work
	// without a frame between them.
	buttons := []ButtonSpec[uint8]{{ID: 1, Label: "First", Enabled: true}, {ID: 2, Label: "Second", Enabled: true}}
	frame := NewFrame(uv.NewBuffer(20, 4))
	for name, render := range map[string]func(uv.Rectangle){
		"row":    func(area uv.Rectangle) { ButtonRowRender(frame, area, buttons, &dialog.Form) },
		"column": func(area uv.Rectangle) { ButtonColumnRender(frame, area, buttons, &dialog.Form) },
	} {
		for _, area := range []uv.Rectangle{uv.Rect(0, 0, 6, 1), uv.Rect(0, 0, 6, 0)} {
			dialog = NewDialog[uint8]()
			dialog.BeginFrame()
			render(area)
			dialog.EndFrame(1)
			dialog.Handle(key(tea.KeyTab))
			want(fmt.Sprintf("Tab to a button in a %s of height %d", name, area.Dy()), area.Dy() == 0)
		}
	}
}
