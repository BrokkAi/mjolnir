package chat

import (
	"reflect"
	"testing"
	"unsafe"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

type boxedNamedInt int
type boxedNamedString string
type boxedStructID struct {
	kind uint8
	row  uint64
}

// Form and Dialog box their control ids for the non-generic cores, so the
// ids that are easy to lose on the way in and out (the zero value, the empty
// string, a nil interface, a struct) must still be real, distinct controls.
func TestFormAndDialogRoundTripIDsThroughTheBoxedCores(t *testing.T) {
	t.Run("uint8 zero", func(t *testing.T) { checkBoxedIDs[uint8](t, 0, 1, 2, 9) })
	t.Run("named int negative", func(t *testing.T) { checkBoxedIDs[boxedNamedInt](t, -1, 0, 7, 9) })
	t.Run("named string empty", func(t *testing.T) { checkBoxedIDs[boxedNamedString](t, "", "b", "c", "d") })
	t.Run("struct", func(t *testing.T) {
		checkBoxedIDs(t, boxedStructID{}, boxedStructID{1, 2}, boxedStructID{1, 3}, boxedStructID{2, 0})
	})
	t.Run("interface with nil", func(t *testing.T) { checkBoxedIDs[any](t, nil, 1, "1", 1.5) })
}

func checkBoxedIDs[K comparable](t *testing.T, a, b, c, undeclared K) {
	t.Helper()
	buttons := []ButtonSpec[K]{
		{ID: a, Label: "A", Enabled: true},
		{ID: b, Label: "B", Enabled: true},
		{ID: c, Label: "C", Enabled: true},
	}
	dialog := NewDialog[K]()
	dialog.DeclareActions([]DialogAction[K]{
		{ID: b, Label: "B", Role: ActionRoleCancel, Enabled: true},
		{ID: c, Label: "C", Role: ActionRolePrimary, Enabled: true},
	})
	dialog.Declare(a, ControlKindTextField{})
	dialog.SetSubmit(a, c)
	dialog.EndFrame(a)
	form := &dialog.Form
	requireFocused(t, form, a)
	if !form.IsFocused(a) || !form.IsEnabled(a) || form.IsEnabled(undeclared) || form.IsFocused(undeclared) {
		t.Fatal("a declared zero-ish id is not a control, or an undeclared id is")
	}
	if _, ok := form.Selected(undeclared); ok {
		t.Fatal("an undeclared id has a selection")
	}

	// Rendering registers the same ids the declarations made: a click lands
	// on the control drawn there.
	terminal := newComponentTerminal(40, 3)
	input := NewTextInput()
	terminal.draw(func(frame *Frame) {
		dialog.BeginFrame()
		TextFieldRender(frame, uv.Rect(0, 1, 20, 1), &input, &dialog.Form, a)
		dialog.RenderActionsAligned(frame, uv.Rect(0, 0, 40, 1), buttons[1:], RowAlignLeft)
		dialog.EndFrame(a)
	})
	if area, ok := form.ControlArea(c); !ok || area.Empty() {
		t.Fatal("rendering did not register the primary action")
	}
	if _, ok := form.ControlArea(undeclared); ok {
		t.Fatal("an undeclared id has an area")
	}

	// A text field submits through SetSubmit to the primary action.
	requireAction(t, dialog.Handle(key(tea.KeyEnter)).Action, Interaction[K](InteractionActivate[K]{ID: c}))
	dialog.Focus(b)
	requireFocused(t, form, b)
	dialog.Focus(c)
	requireFocused(t, form, c)
	if form.IsFocused(b) {
		t.Fatal("two controls are focused")
	}

	// Focus order follows declaration, with Shift-Tab undoing Tab.
	dialog.Focus(a)
	dialog.Handle(key(tea.KeyTab))
	requireFocused(t, form, b)
	dialog.Handle(chord(tea.KeyTab, tea.ModShift))
	requireFocused(t, form, a)

	// Dismissal through a dirty draft asks first, and the answer carries the
	// original action back out with its id intact.
	dialog.TrackDraft([]string{"original"})
	dialog.TrackDraft([]string{"edited"})
	dialog.Focus(b)
	requireAction(t, dialog.Handle(key(tea.KeyEnter)).Action, nil)
	if !dialog.ConfirmationOpen() {
		t.Fatal("dismissing a dirty draft did not ask")
	}
	dialog.Handle(key(tea.KeyRight))
	requireAction(t, dialog.Handle(key(tea.KeyEnter)).Action, Interaction[K](InteractionActivate[K]{ID: b}))
	if dialog.ConfirmationOpen() {
		t.Fatal("discarding left the prompt open")
	}

	// A copy equals its original until either changes.
	clone := dialog.Clone()
	if !dialog.Equal(&clone) {
		t.Fatal("a clone differs from its original")
	}
	clone.SetEscapeAction(&c)
	if dialog.Equal(&clone) {
		t.Fatal("a dialog with an escape action equals one without")
	}
	requireFocused(t, &clone.Form, b)
}

// The cores hold no K, so without a phantom K field Form[K1] and Form[K2]
// would be convertible, and a conversion would unbox ids as the wrong type.
func TestFormAndDialogInstantiationsStayDistinctTypes(t *testing.T) {
	if unsafe.Sizeof(Form[int]{}) != unsafe.Sizeof(formCore{}) {
		t.Fatal("the phantom field changed Form's size")
	}
	if unsafe.Sizeof(Dialog[int]{}) != unsafe.Sizeof(Form[int]{})+unsafe.Sizeof(dialogCore{}) {
		t.Fatal("the phantom field changed Dialog's size")
	}
	pairs := [][2]reflect.Type{
		{reflect.TypeFor[Form[int]](), reflect.TypeFor[Form[string]]()},
		{reflect.TypeFor[Form[int]](), reflect.TypeFor[Form[boxedNamedInt]]()},
		{reflect.TypeFor[*Form[int]](), reflect.TypeFor[*Form[string]]()},
		{reflect.TypeFor[*Form[int]](), reflect.TypeFor[*Form[boxedNamedInt]]()},
		{reflect.TypeFor[Dialog[int]](), reflect.TypeFor[Dialog[string]]()},
		{reflect.TypeFor[Dialog[int]](), reflect.TypeFor[Dialog[boxedNamedInt]]()},
		{reflect.TypeFor[*Dialog[int]](), reflect.TypeFor[*Dialog[string]]()},
		{reflect.TypeFor[*Dialog[int]](), reflect.TypeFor[*Dialog[boxedNamedInt]]()},
	}
	for _, pair := range pairs {
		if pair[0].ConvertibleTo(pair[1]) || pair[1].ConvertibleTo(pair[0]) {
			t.Errorf("%v and %v are convertible", pair[0], pair[1])
		}
	}
}

// Interaction's methods have value receivers, so a caller can hand
// RequestDismissal a pointer to Cancel or Activate. It is the caller's own
// action: returned on a clean dismissal, held and replayed after a discard,
// and never taken for a scoped Activate.
func TestRequestDismissalPassesPointerInteractionsThrough(t *testing.T) {
	for name, action := range map[string]Interaction[uint8]{
		"cancel":       &InteractionCancel[uint8]{},
		"activate":     &InteractionActivate[uint8]{ID: 2},
		"nil cancel":   (*InteractionCancel[uint8])(nil),
		"nil activate": (*InteractionActivate[uint8])(nil),
	} {
		t.Run(name, func(t *testing.T) {
			clean := dialogEditor()
			if got := clean.RequestDismissal(action); !got.Consumed || got.Action != action {
				t.Fatalf("clean dismissal = %#v, want the supplied action", got)
			}

			dirty := dialogEditor()
			dirty.TrackDraft([]string{"edited"})
			// A scope that is clean does not excuse a pointer Activate.
			dirty.TrackDraftPart("other", []string{"x"})
			dirty.SetDismissalScope(2, "other")
			if got := dirty.RequestDismissal(action); !got.Consumed || got.Action != nil {
				t.Fatalf("dirty dismissal = %#v, want handled", got)
			}
			if !dirty.ConfirmationOpen() {
				t.Fatal("dirty dismissal did not ask")
			}
			dirty.Handle(key(tea.KeyRight))
			if got := dirty.Handle(key(tea.KeyEnter)); !got.Consumed || got.Action != action {
				t.Fatalf("discard = %#v, want the supplied action replayed", got)
			}
		})
	}
}
