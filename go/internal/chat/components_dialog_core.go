// The non-generic implementation of [Dialog]; see formCore for why.

package chat

import (
	"reflect"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// dialogActionRole pairs a control with its declared role.
type dialogActionRole struct {
	id   any
	role ActionRole
}

// dialogDismissalScope names the draft part an action dismisses.
type dialogDismissalScope struct {
	id   any
	part string
}

// dialogSubmit says which action Enter in a single-line field invokes.
type dialogSubmit struct {
	field  any
	action any
}

// draftBaseline is the saved values of one named draft part and whether the
// current values differ from them.
type draftBaseline struct {
	name    string
	values  []string
	changed bool
}

// dialogCore is [Dialog]'s state and behavior with control ids boxed in
// anys. It operates on the dialog's formCore, which each method that needs
// the form takes as an argument.
//
// Every method a [Dialog] shell calls is //go:noinline so its body is
// compiled once, in this package, and not again in every package that
// declares a Dialog: the compiler inlines small functions across packages,
// and an inlined body would be instantiated at the caller.
type dialogCore struct {
	dismissActions    []any
	actionRoles       []dialogActionRole
	escapeAction      *any
	dismissalScopes   []dialogDismissalScope
	submit            []dialogSubmit
	baselines         []draftBaseline
	dirty             bool
	dismissalEnabled  bool
	submissionPending bool
	// pendingDismissal is the dismissal waiting on the discard prompt; the
	// zero action when the prompt is closed.
	pendingDismissal formAction
	confirmation     formCore
	// confirmationMessage is what the discard prompt says will be lost,
	// when the owner can say more than "your changes".
	confirmationMessage *string
	menu                bool
	bounds              uv.Rectangle
}

func newDialogCore() dialogCore {
	return dialogCore{
		dismissalEnabled: true,
		confirmation:     newDialogFormCore(),
	}
}

//go:noinline
func (d *dialogCore) trackDraftPart(name string, values []string) {
	index := slices.IndexFunc(d.baselines, func(baseline draftBaseline) bool { return baseline.name == name })
	if index >= 0 {
		d.baselines[index].changed = !slices.Equal(d.baselines[index].values, values)
	} else {
		d.baselines = append(d.baselines, draftBaseline{name: name, values: values})
	}
	d.dirty = slices.ContainsFunc(d.baselines, func(baseline draftBaseline) bool { return baseline.changed })
}

//go:noinline
func (d *dialogCore) setDismissalScope(action any, part string) {
	d.dismissalScopes = slices.DeleteFunc(d.dismissalScopes, func(scope dialogDismissalScope) bool { return scope.id == action })
	d.dismissalScopes = append(d.dismissalScopes, dialogDismissalScope{id: action, part: part})
}

//go:noinline
func (d *dialogCore) forgetDraftPart(part string) {
	d.baselines = slices.DeleteFunc(d.baselines, func(baseline draftBaseline) bool { return baseline.name == part })
	d.dirty = slices.ContainsFunc(d.baselines, func(baseline draftBaseline) bool { return baseline.changed })
}

//go:noinline
func (d *dialogCore) setActionRole(form *formCore, id any, role ActionRole) {
	d.actionRoles = slices.DeleteFunc(d.actionRoles, func(entry dialogActionRole) bool { return entry.id == id })
	d.actionRoles = append(d.actionRoles, dialogActionRole{id: id, role: role})
	if role == ActionRolePrimary {
		form.SetDefaultAction(id)
	}
}

//go:noinline
func (d *dialogCore) renderActionsAligned(frame *Frame, area uv.Rectangle, form *formCore, buttons []buttonSpec, align RowAlign) {
	ordered := d.orderedActions(form, buttons)
	buttonRowRenderAligned(frame, area, ordered, form, align)
}

//go:noinline
func (d *dialogCore) renderActionsStacked(frame *Frame, area uv.Rectangle, form *formCore, buttons []buttonSpec, align ColumnAlign) {
	ordered := d.orderedActions(form, buttons)
	buttonColumnRenderAligned(frame, area, ordered, form, align)
}

//go:noinline
func (d *dialogCore) renderActionsInert(frame *Frame, area uv.Rectangle, form *formCore, buttons []buttonSpec) {
	ButtonRowRenderInert(frame, area, actionLabels(d.orderedActions(form, buttons)))
}

//go:noinline
func (d *dialogCore) splitActions(area uv.Rectangle, form *formCore, buttons []buttonSpec) ColumnSplit {
	return buttonColumnSplit(area, d.orderedActions(form, buttons))
}

//go:noinline
func (d *dialogCore) renderActionsStackedInert(frame *Frame, area uv.Rectangle, form *formCore, buttons []buttonSpec, align ColumnAlign) {
	ButtonColumnRenderInert(frame, area, actionLabels(d.orderedActions(form, buttons)), align)
}

// actionLabels returns the labels of buttons in order.
func actionLabels(buttons []buttonSpec) []string {
	labels := make([]string, 0, len(buttons))
	for _, button := range buttons {
		labels = append(labels, button.Label)
	}
	return labels
}

// orderedActions applies the pending-submission rewrite and returns the
// semantic order, mutating the caller-owned boxed slice in place.
//
// Every action layout reads this, so a stacked column and a row cannot
// disagree about labels or order.
func (d *dialogCore) orderedActions(form *formCore, buttons []buttonSpec) []buttonSpec {
	ordered := buttons
	if d.submissionPending {
		for i := range ordered {
			if form.IsDefaultAction(ordered[i].ID) {
				ordered[i].Label = l10n.T("Working…")
				if ASCII() {
					ordered[i].Label = strings.ReplaceAll(ordered[i].Label, "…", "..")
				}
				ordered[i].Enabled = false
			}
		}
	}
	rank := func(id any) int {
		role := ActionRoleSecondary
		if index := slices.IndexFunc(d.actionRoles, func(entry dialogActionRole) bool { return entry.id == id }); index >= 0 {
			role = d.actionRoles[index].role
		} else if form.IsDefaultAction(id) {
			role = ActionRolePrimary
		} else if slices.Contains(d.dismissActions, id) {
			role = ActionRoleCancel
		}
		switch role {
		case ActionRoleCancel:
			return 0
		case ActionRoleBack:
			return 1
		case ActionRoleSecondary:
			return 2
		default:
			return 3
		}
	}
	// Rust's sort_by_key is stable.
	slices.SortStableFunc(ordered, func(a, b buttonSpec) int { return rank(a.ID) - rank(b.ID) })
	return ordered
}

//go:noinline
func (d *dialogCore) setSubmit(field any, action any) {
	d.submit = slices.DeleteFunc(d.submit, func(entry dialogSubmit) bool { return entry.field == field })
	d.submit = append(d.submit, dialogSubmit{field: field, action: action})
}

//go:noinline
func (d *dialogCore) confirmationOpen() bool {
	return d.pendingDismissal.kind != actionNone
}

//go:noinline
func (d *dialogCore) withholdsInput(form *formCore, event tea.Msg) bool {
	return !d.confirmationOpen() && form.withholdsInput(event)
}

//go:noinline
func (d *dialogCore) requestDismissal(form *formCore, action formAction) formResult {
	if !d.dismissalEnabled {
		return formHandled()
	}
	dirty := d.dirty
	if action.kind == actionActivate {
		index := slices.IndexFunc(d.dismissalScopes, func(scope dialogDismissalScope) bool { return scope.id == action.id })
		if index >= 0 {
			scope := d.dismissalScopes[index].part
			dirty = slices.ContainsFunc(d.baselines, func(baseline draftBaseline) bool {
				return baseline.name == scope && baseline.changed
			})
		}
	}
	if !dirty {
		return formWith(action)
	}
	form.CancelPointer()
	d.pendingDismissal = action
	d.confirmation = newDialogFormCore()
	d.confirmation.Declare(false, ControlKindButton{})
	d.confirmation.Declare(true, ControlKindButton{})
	d.confirmation.EndFrame(false)
	return formHandled()
}

//go:noinline
func (d *dialogCore) handle(form *formCore, event tea.Msg, now time.Time) formResult {
	if d.confirmationOpen() {
		result := d.confirmation.HandleAt(event, now)
		switch result.action.kind {
		case actionActivate:
			if discard, _ := result.action.id.(bool); discard {
				d.dirty = false
				pending := d.pendingDismissal
				d.pendingDismissal = formAction{}
				return formResult{consumed: true, action: pending}
			}
			d.pendingDismissal = formAction{}
		case actionCancel:
			d.pendingDismissal = formAction{}
		default:
		}
		// The confirmation owns every event while it is open, so an
		// unrecognized one is consumed rather than reaching the form behind
		// it.
		return formHandled()
	}
	if kind, button, x, y := classifyMouse(event); kind != mouseKindNone &&
		d.menu &&
		d.bounds.Dx() > 0 &&
		!pointIn(x, y, d.bounds) &&
		kind == mouseKindDown && button == tea.MouseLeft {
		form.CancelPointer()
		return formWith(formAction{kind: actionCancel})
	}
	result := form.HandleAt(event, now)
	if result.action.kind == actionCancel && d.escapeAction != nil {
		result.action = formAction{kind: actionActivate, id: *d.escapeAction}
	}
	if result.action.kind == actionActivate {
		index := slices.IndexFunc(d.submit, func(entry dialogSubmit) bool { return entry.field == result.action.id })
		if index >= 0 {
			target := d.submit[index].action
			if form.IsEnabled(target) && form.Shows(target) {
				result.action = formAction{kind: actionActivate, id: target}
			} else {
				result.action = formAction{}
			}
		}
	}
	cancel := result.action.kind == actionCancel
	isActivate := result.action.kind == actionActivate
	if cancel || (isActivate && slices.Contains(d.dismissActions, result.action.id)) {
		return d.requestDismissal(form, result.action)
	}
	if d.submissionPending && isActivate {
		return formHandled()
	}
	switch result.action.kind {
	case actionEdit, actionSelect, actionToggle:
		d.submissionPending = false
	default:
	}
	return result
}

//go:noinline
func (d *dialogCore) renderConfirmation(frame *Frame, area uv.Rectangle, surfaces *FrameSurfaces) {
	if !d.confirmationOpen() {
		return
	}
	popup := CenteredModalFixed(frame, surfaces, 56, 7, area)
	block := Modal().WithTitle(RawLine(" " + l10n.T("Discard unsaved changes?") + " "))
	inner := block.Inner(popup)
	frame.RenderWidget(block, popup)
	layout := DialogShellLayout(inner, 1)
	message := l10n.T("Your changes have not been saved.")
	if d.confirmationMessage != nil {
		message = *d.confirmationMessage
	}
	frame.RenderWidget(NewParagraph(RawText(message)).WithWrap(Wrap{Trim: false}), layout.Body)
	d.confirmation.BeginFrame()
	buttonRowRender(frame, layout.Actions, []buttonSpec{
		{ID: false, Label: l10n.T("Keep editing"), Enabled: true},
		{ID: true, Label: l10n.T("Discard"), Enabled: true},
	}, &d.confirmation)
	d.confirmation.EndFrame(false)
}

// dialogAction is [DialogAction] with the id boxed.
type dialogAction struct {
	id      any
	role    ActionRole
	enabled bool
}

//go:noinline
func (d *dialogCore) declareActions(form *formCore, actions []dialogAction) {
	d.dismissActions = d.dismissActions[:0]
	for _, action := range actions {
		d.setActionRole(form, action.id, action.role)
		form.DeclareWithEnabled(action.id, ControlKindButton{}, action.enabled)
		if action.role == ActionRoleCancel {
			d.dismissActions = append(d.dismissActions, action.id)
		}
		if action.role == ActionRolePrimary {
			form.SetDefaultAction(action.id)
		}
	}
}

//go:noinline
func (d *dialogCore) clone() dialogCore {
	baselines := make([]draftBaseline, 0, len(d.baselines))
	for _, baseline := range d.baselines {
		baselines = append(baselines, draftBaseline{name: baseline.name, values: slices.Clone(baseline.values), changed: baseline.changed})
	}
	var confirmationMessage *string
	if d.confirmationMessage != nil {
		message := *d.confirmationMessage
		confirmationMessage = &message
	}
	return dialogCore{
		dismissActions:      slices.Clone(d.dismissActions),
		actionRoles:         slices.Clone(d.actionRoles),
		escapeAction:        optionalKey(d.escapeAction),
		dismissalScopes:     slices.Clone(d.dismissalScopes),
		submit:              slices.Clone(d.submit),
		baselines:           baselines,
		dirty:               d.dirty,
		dismissalEnabled:    d.dismissalEnabled,
		submissionPending:   d.submissionPending,
		pendingDismissal:    d.pendingDismissal,
		confirmation:        d.confirmation.Clone(),
		confirmationMessage: confirmationMessage,
		menu:                d.menu,
		bounds:              d.bounds,
	}
}

//go:noinline
func (d *dialogCore) equal(other *dialogCore) bool {
	baselinesEqual := slices.EqualFunc(d.baselines, other.baselines, func(a, b draftBaseline) bool {
		return a.name == b.name && slices.Equal(a.values, b.values) && a.changed == b.changed
	})
	messagesEqual := (d.confirmationMessage == nil) == (other.confirmationMessage == nil) &&
		(d.confirmationMessage == nil || *d.confirmationMessage == *other.confirmationMessage)
	return slices.Equal(d.dismissActions, other.dismissActions) &&
		slices.Equal(d.actionRoles, other.actionRoles) &&
		optionalKeysEqual(d.escapeAction, other.escapeAction) &&
		slices.Equal(d.dismissalScopes, other.dismissalScopes) &&
		slices.Equal(d.submit, other.submit) &&
		baselinesEqual &&
		d.dirty == other.dirty &&
		d.dismissalEnabled == other.dismissalEnabled &&
		d.submissionPending == other.submissionPending &&
		formActionsEqual(d.pendingDismissal, other.pendingDismissal) &&
		d.confirmation.Equal(&other.confirmation) &&
		messagesEqual &&
		d.menu == other.menu &&
		d.bounds == other.bounds
}

// formActionsEqual compares two optional interactions as Rust's derived
// PartialEq does. A field edit holding a key press compares the presses.
func formActionsEqual(a, b formAction) bool {
	if a.kind == actionNone || b.kind == actionNone {
		return a.kind == b.kind
	}
	return reflect.DeepEqual(a, b)
}
