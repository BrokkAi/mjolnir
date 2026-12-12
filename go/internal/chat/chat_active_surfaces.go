// Port of mj-chat/src/chat/active/surfaces.rs.

package chat

import (
	"log/slog"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// cancelDictation stops any dictation thread. The thread reports Finished,
// which clears the view's voice state, so this only asks it to stop.
func (c *ActiveChat) cancelDictation() {
	cancel := c.voiceCancel
	c.voiceCancel = nil
	if cancel == nil {
		return
	}
	if err := cancel.Send(VoiceCommandCancel); err != nil {
		slog.Debug("dictation worker already stopped", "error", err)
	}
}

// DrawIn draws the transcript and the composer into regions, for a host that
// owns the rest of the frame.
//
// promptFocused says whether the composer owns the keyboard; only then does
// it draw a cursor and an accent border. transcriptFocused says the
// transcript owns it, which gives its border the accent instead.
// transcriptSelected says the selection engine still owns a selection on the
// transcript, so its row space has to stay frozen for this frame.
func (c *ActiveChat) DrawIn(frame *Frame, regions ChatRegions, promptFocused bool, transcriptFocused bool, transcriptSelected bool) {
	c.selectElicitationSurface(ElicitationSurfaceConversation)
	renderIn(frame, c.ChatState, regions, promptFocused, transcriptFocused, transcriptSelected)
	c.dispatchToolDetails()
}

func (c *ActiveChat) selectElicitationSurface(surface ElicitationSurface) {
	if c.elicitation != nil {
		c.elicitation.selectSurface(surface)
	}
}

// HasPendingElicitationInput: accepted form input and answer delivery retain
// their result owner.
func (c *ActiveChat) HasPendingElicitationInput() bool {
	return (c.elicitation != nil && c.composerRuntime.pasteInFlight) || c.hasPendingElicitationAnswers()
}

func (c *ActiveChat) HasElicitation() bool {
	return c.elicitation != nil
}

// ElicitationInputAvailableIn: eligibility follows the dialog's rendered
// interior, across surfaces.
func (c *ActiveChat) ElicitationInputAvailableIn(surface ElicitationSurface) bool {
	return c.elicitation != nil && c.elicitation.wasRenderedIn(surface)
}

// ElicitationHandlesWheelIn is whether the wheel notch would scroll something
// in the form drawn on surface; false lets it scroll what is behind the form.
func (c *ActiveChat) ElicitationHandlesWheelIn(surface ElicitationSurface, wheel tea.MouseWheelMsg) bool {
	return c.elicitation != nil && c.elicitation.handlesWheelIn(surface, wheel)
}

func (c *ActiveChat) ElicitationComponentHandlesMouseIn(surface ElicitationSurface, mouse tea.Mouse) bool {
	return c.elicitation != nil && c.elicitation.componentHandlesMouseIn(surface, mouse.X, mouse.Y)
}

// AbsorbsPriorityHandoffClick preserves nearby non-option clicks for the
// existing dialog burst guard. Form options and editors remain actionable.
func (c *ActiveChat) AbsorbsPriorityHandoffClick(x, y int, now time.Time) bool {
	return c.elicitation != nil && c.elicitation.burstClick(ElicitationSurfaceNotification, x, y, now) == burstClickAbsorb
}

// CancelElicitationPointerIn releases a presentation that navigation stopped
// displaying, while leaving capture in the other presentation untouched.
func (c *ActiveChat) CancelElicitationPointerIn(surface ElicitationSurface) {
	if c.elicitation != nil {
		c.elicitation.cancelPointerIn(surface)
	}
}

func (c *ActiveChat) ElicitationPointerSurface() (ElicitationSurface, bool) {
	if c.elicitation == nil {
		var none ElicitationSurface
		return none, false
	}
	return c.elicitation.pointerSurface()
}

// SelectElicitationRequest ensures the chat's active elicitation matches
// requestID (when non-empty), switching from another pending request if
// needed while preserving any unsent draft on the displaced request. It
// resolves daemon-prefixed reviewer IDs (`review.<role>.<inner>`) against
// both the reviewer child's own pending list (raw `<inner>`) and the reviewed
// parent's review metadata (`role` + `<inner>`), and never reopens a request
// whose answer is already in flight.
func (c *ActiveChat) SelectElicitationRequest(requestID string) bool {
	c.reconcileSubmittedElicitation()
	if requestID == "" {
		return c.elicitation != nil
	}
	reviewerRole, reviewerInner, isReviewer := wiretypes.ParseReviewerQuestionID(requestID)
	if c.elicitation != nil {
		openID := c.elicitation.request().ID
		if !c.elicitationIsReviewers {
			if openID == requestID || (isReviewer && openID == reviewerInner) {
				return !c.elicitationAnswerSubmitted(openID)
			}
		} else if openID == requestID ||
			(isReviewer && c.elicitationRole != nil && *c.elicitationRole == reviewerRole && openID == reviewerInner) {
			return !c.reviewerAnswerSubmitted(c.elicitationRole, c.elicitation.request())
		}
	}
	matched, matchedReviewer, matchedRole := c.pendingElicitationForID(requestID)

	if matched == nil {
		return false
	}
	if prev := c.elicitationDraft(); prev != nil {
		identity := prev.identity()
		c.deferredElicitationDrafts = slices.DeleteFunc(c.deferredElicitationDrafts, func(saved ChatElicitationDraft) bool {
			return saved.identity().equal(identity)
		})
		c.deferredElicitationDrafts = append(c.deferredElicitationDrafts, *prev)
	}
	c.elicitation = newElicitationDialog(*matched)
	c.elicitationIsReviewers = matchedReviewer
	c.elicitationRole = matchedRole
	c.applyDeferredElicitationDraft()
	c.applyDeferredFormResults()
	return true
}

// pendingElicitationForID resolves a published ID in the same order as selection.
func (c *ActiveChat) pendingElicitationForID(requestID string) (*core.ElicitationRequest, bool, *string) {
	reviewerRole, reviewerInner, isReviewer := wiretypes.ParseReviewerQuestionID(requestID)
	var matched *core.ElicitationRequest
	matchedReviewer := false
	var matchedRole *string
	for index := range c.pendingElicitations {
		req := c.pendingElicitations[index]
		if req.ID == requestID || (isReviewer && req.ID == reviewerInner) {
			if c.elicitationAnswerSubmitted(req.ID) {
				return nil, false, nil
			}
			matched = &req
			break
		}
	}
	if matched == nil {
		for index := range c.turnReviews {
			for _, question := range c.turnReviews[index].pendingElicitations() {
				role := question.Role
				matchesID := question.Request.ID == requestID ||
					(isReviewer && role == reviewerRole && question.Request.ID == reviewerInner)
				if !matchesID || core.IsPlanReviewID(question.Request.ID) {
					continue
				}
				if c.reviewerAnswerSubmitted(&role, &question.Request) {
					return nil, false, nil
				}
				req := question.Request
				matched = &req
				matchedReviewer = true
				matchedRole = &role
				break
			}
			if matched != nil {
				break
			}
		}
	}
	return matched, matchedReviewer, matchedRole
}

// ElicitationHeight: the chat, including reviewer routing, owns which form
// is current.
func (c *ActiveChat) ElicitationHeight(width int) (int, bool) {
	if c.elicitation == nil {
		return 0, false
	}
	return c.elicitation.naturalHeight(width), true
}

// DrawElicitationIn draws the current form without making another draft or
// response path.
func (c *ActiveChat) DrawElicitationIn(frame *Frame, area uv.Rectangle, focused bool) FrameSurfaces {
	c.selectElicitationSurface(ElicitationSurfaceNotification)
	surfaces := NewFrameSurfaces()
	if c.elicitation != nil {
		renderElicitationIn(frame, c.elicitation, &surfaces, area, focused)
	}
	return surfaces
}

// ElicitationCardHeight is the borderless form's natural height.
func (c *ActiveChat) ElicitationCardHeight(width int) (int, bool) {
	if c.elicitation == nil {
		return 0, false
	}
	return max(c.elicitation.naturalHeight(width+2)-2, 0), true
}

// ElicitationCardMinimum is the borderless form height needed for input,
// validation feedback and an action.
func (c *ActiveChat) ElicitationCardMinimum(width int) (int, bool) {
	if c.elicitation == nil {
		return 0, false
	}
	return c.elicitation.cardMinimum(width), true
}

// ElicitationIsToolPermission reports the selected request's type.
func (c *ActiveChat) ElicitationIsToolPermission() bool {
	return c.elicitation != nil && c.elicitation.req.ToolPermission != nil
}

// DrawElicitationCardIn draws the same form body without a nested border.
func (c *ActiveChat) DrawElicitationCardIn(frame *Frame, area uv.Rectangle, focused bool) FrameSurfaces {
	c.selectElicitationSurface(ElicitationSurfaceNotification)
	surfaces := NewFrameSurfaces()
	if d := c.elicitation; d != nil {
		frame.RenderWidget(Clear{}, area)
		rendered := area
		d.view.renderedArea = &rendered
		d.view.form.BeginFrame()
		renderElicitationBody(frame, d, &surfaces, area, focused, elicitationFocusContent(d), d.currentQuestion, nil)
		d.finishSurface()
	}
	return surfaces
}

// ElicitationMessageText is the logical text whose row space this form
// exposes for selection.
func (c *ActiveChat) ElicitationMessageText() (string, bool) {
	if c.elicitation == nil {
		return "", false
	}
	return c.elicitation.promptText(), true
}

func (c *ActiveChat) ElicitationSelectionTextIn(surface ElicitationSurface, selection *SelectionRange) (string, bool) {
	c.selectElicitationSurface(surface)
	return c.ElicitationSelectionText(selection)
}

func (c *ActiveChat) AutoscrollElicitationIn(surface ElicitationSurface, direction int) {
	c.selectElicitationSurface(surface)
	c.AutoscrollSelection(SurfaceIdElicitationMessage{}, direction)
}

func (c *ActiveChat) ElicitationMinimumHeight(width int) (int, bool) {
	if c.elicitation == nil {
		return 0, false
	}
	return c.elicitation.minimumHeight(width), true
}

// FooterCommandAreas is the visible host footer commands, indexed through
// the supplied chords then functions, with the text drawn in each area. The
// text can differ from the supplied hint: the first surviving chord carries
// the chord prefix.
func (c *ActiveChat) FooterCommandAreas() []FooterCommandArea {
	return slices.Clone(c.footerCommandAreas)
}

// AutoscrollSelection scrolls the surface a drag is holding against one of
// its edges. direction is negative for up and positive for down.
func (c *ActiveChat) AutoscrollSelection(surface SurfaceId, direction int) {
	rows := mouseScrollRows
	switch surface.(type) {
	case SurfaceIdTranscript:
		if direction < 0 {
			c.scrollHistoryUp(mouseScrollRows)
		} else {
			c.scrollHistoryDown(mouseScrollRows)
		}
	case SurfaceIdElicitationMessage:
		if direction < 0 {
			c.scrollElicitationMessage(-rows)
		} else {
			c.scrollElicitationMessage(rows)
		}
	default:
	}
}

// ElicitationPreviewOption names an option in the request, independently of layout.
type ElicitationPreviewOption struct{ Field, Option int }

// ElicitationPreviewRender holds the private rendering and its option rows.
type ElicitationPreviewRender struct {
	Buffer  *uv.Buffer
	Message []string
	Focus   []Line
	Options map[int]ElicitationPreviewOption
	Actions map[int]bool
}

// ElicitationPreviewDraft snapshots the matching open or deferred draft.
func ElicitationPreviewDraft(request core.ElicitationRequest, active *ActiveChat, requestID string) *ElicitationDraft {
	if active == nil {
		return nil
	}
	role, inner, reviewer := wiretypes.ParseReviewerQuestionID(requestID)
	if current := active.elicitation; current != nil {
		matches := current.req.ID == requestID || (reviewer && current.req.ID == inner && (!active.elicitationIsReviewers || active.elicitationRole != nil && *active.elicitationRole == role))
		if matches && current.req.Equal(&request) {
			draft := current.draft()
			return &draft
		}
	}
	matched, isReviewer, matchedRole := active.pendingElicitationForID(requestID)
	if matched == nil || !matched.Equal(&request) {
		return nil
	}
	identity := ElicitationIdentity{request: request, reviewer: isReviewer, reviewerRole: matchedRole}
	for i := range active.deferredElicitationDrafts {
		draft := &active.deferredElicitationDrafts[i]
		if draft.identity().equal(identity) {
			result := draft.form.clone()
			return &result
		}
	}
	return nil
}

// ElicitationPreview renders a private snapshot without interactive controls.
func ElicitationPreview(request core.ElicitationRequest, draft *ElicitationDraft, width int) *ElicitationPreviewRender {
	d := newElicitationDialog(request)
	if draft != nil {
		if restored := elicitationDialogFromDraft(request, *draft); restored != nil {
			d = restored
		}
	}

	message := NewParagraph(RawText(d.promptText())).WithWrap(Wrap{Trim: true}).WrappedTextRows(width)
	if len(message) == 0 {
		message = []string{""}
	}
	height := len(d.actionRows(width)) + 1
	result := &ElicitationPreviewRender{Buffer: uv.NewBuffer(width, height), Message: message, Options: make(map[int]ElicitationPreviewOption), Actions: make(map[int]bool)}
	surfaces := NewFrameSurfaces()
	renderElicitationBody(NewFrame(result.Buffer), d, &surfaces, uv.Rect(0, 0, width, height), false, elicitationFocusContent(d), d.currentQuestion, result)
	return result
}

// GuardElicitationPreviewClick protects a preview click's handoff to the live
// form. The guard is about where the pointer is, not what the request says, so
// it holds even when the live form already shows a newer copy of the request.
func (c *ActiveChat) GuardElicitationPreviewClick(requestID string, x, y int, now time.Time) bool {
	if !c.SelectElicitationRequest(requestID) {
		return false
	}
	d := c.elicitation
	d.selectSurface(ElicitationSurfaceNotification)
	d.view.lastOptionClick = &optionClick{field: -1, option: -1, column: x, row: y, at: now}
	return true
}

// PickElicitationPreviewOption applies an option from the preview's request.
func (c *ActiveChat) PickElicitationPreviewOption(requestID string, request core.ElicitationRequest, option ElicitationPreviewOption, x, y int, now time.Time) bool {
	if !c.SelectElicitationRequest(requestID) {
		return false
	}
	d := c.elicitation
	if !d.req.Equal(&request) {
		return false
	}
	for index, display := range d.displayFields {
		count, selectable := selectOptionCount(&d.req.Fields[display.field])
		if display.field != option.Field || !selectable || !previewOption(display, count, option.Option) {
			continue
		}
		d.selectSurface(ElicitationSurfaceNotification)
		d.focusControl(index)
		d.selectOption(option.Option)
		d.pickOption(display, option.Option)
		d.view.lastOptionClick = &optionClick{field: index, option: option.Option, column: x, row: y, at: now}
		return true
	}
	return false
}
