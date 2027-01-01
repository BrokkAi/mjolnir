// Port of mj-tui/src/ui_requests.rs.
//
// Applying dashboard requests an agent made on the person's behalf (`mj ui`).
//
// A request is input, like a keypress: it goes through the same methods and
// DashboardActions the person's own keys use, so it can only do what they
// could. One that would cover or replace an open dialog waits until the
// dialog closes, rather than discarding what the person was doing.

package tui

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// heldUIRequests is how many requests may wait behind an open dialog. Older
// ones are dropped first: the newest is what the person asked for last.
const heldUIRequests = 8

// ApplyUIRequest applies one request now, or holds it behind the open dialog
// and the requests already waiting, so requests always apply in the order
// made.
func (d *DashboardState) ApplyUIRequest(request wiretypes.UiRequest) DashboardAction {
	// A pane size touches nothing the person is working in, so it never
	// waits.
	_, paneSize := request.Action.(wiretypes.UiActionPaneSize)
	waits := !paneSize && (len(d.heldUIRequests) > 0 || !d.uiRequestReady(request.Action))
	if !waits {
		return d.runUIRequest(&request)
	}
	if d.ModalOpen() {
		who, name := d.uiRequester(&request)
		d.SetNotice(l10n.F("%s asked to change the dashboard; that happens when this dialog closes.", who), name)
	}
	d.heldUIRequests = append(d.heldUIRequests, request)
	for len(d.heldUIRequests) > heldUIRequests {
		d.heldUIRequests = d.heldUIRequests[1:]
	}
	return DashboardActionNone{}
}

// TakeUIFollowup applies the oldest waiting request, once it can apply; nil
// when none can.
func (d *DashboardState) TakeUIFollowup() DashboardAction {
	if len(d.heldUIRequests) == 0 || !d.uiRequestReady(d.heldUIRequests[0].Action) {
		return nil
	}
	request := d.heldUIRequests[0]
	d.heldUIRequests = d.heldUIRequests[1:]
	return d.runUIRequest(&request)
}

// uiRequestReady reports whether action can apply without covering or
// replacing something the person has open. Staged settings join an open
// Settings unless the person is typing a value, searching, or saving there.
func (d *DashboardState) uiRequestReady(action wiretypes.UiAction) bool {
	switch action.(type) {
	case wiretypes.UiActionPaneSize:
		return true
	case wiretypes.UiActionStageSettings:
		if setup, ok := d.mode.(ModeSetup); ok {
			return setup.acceptsStagedEdits() && d.awayDialog() == nil
		}
		return !d.ModalOpen()
	default:
		return !d.ModalOpen()
	}
}

func (d *DashboardState) runUIRequest(request *wiretypes.UiRequest) DashboardAction {
	switch action := request.Action.(type) {
	case wiretypes.UiActionPaneSize:
		var pane SupportPane
		var label string
		switch action.Pane {
		case wiretypes.UiPaneSessions:
			pane, label = SupportPaneSessions, l10n.T("Sessions")
		case wiretypes.UiPaneTargets:
			pane, label = SupportPaneTargets, l10n.T("Targets")
		default:
			pane, label = SupportPaneQuota, l10n.T("Profiles")
		}
		var sizeLabel string
		switch action.Size {
		case core.PaneSizeMinimized:
			sizeLabel = l10n.Tc("pane size", "minimized")
		case core.PaneSizeStandard:
			sizeLabel = l10n.Tc("pane size", "standard")
		default:
			sizeLabel = l10n.Tc("pane size", "maximized")
		}
		d.SetPaneSize(pane, action.Size)
		who, name := d.uiRequester(request)
		d.SetNotice(l10n.F("%s set the %s pane to %s.", who, label, sizeLabel), name)
		return DashboardActionNone{}
	case wiretypes.UiActionStageSettings:
		return d.stageRequestedSettings(request)
	case wiretypes.UiActionShowSession:
		session := d.state.Get().Sessions.GetShared(action.SessionID)
		if session == nil {
			who, name := d.uiRequester(request)
			d.SetNotice(l10n.F(
				"%s asked to show session %s, which this dashboard does not list.", who, action.SessionID,
			), name)
			return DashboardActionNone{}
		}
		workspaceID := session.WorkspaceID
		// The main area is one viewport, so a requested placement beside or
		// below the conversation collapses to showing the session in it.
		return d.focusSessionAnywhere(workspaceID, action.SessionID)
	}
	return DashboardActionNone{}
}

// uiRequester is who asked, as the notice names them: the subject that
// begins each of the notices above, with the session name it contains (zero
// when none) so the notice bar can keep its short ID.
func (d *DashboardState) uiRequester(request *wiretypes.UiRequest) (string, chat.SessionName) {
	if request.FromSessionID != nil {
		if session := d.state.Get().Sessions.GetShared(*request.FromSessionID); session != nil {
			name := d.sessionName(session)
			return l10n.F("The agent in %s", name.FitDisambiguated(NoticeNameCells, TruncateSummary)), name
		}
	}
	return l10n.T("An agent"), chat.SessionName{}
}

func (d *DashboardState) stageRequestedSettings(request *wiretypes.UiRequest) DashboardAction {
	action, ok := request.Action.(wiretypes.UiActionStageSettings)
	if !ok {
		return DashboardActionNone{}
	}
	who, name := d.uiRequester(request)
	listed := make([]string, 0, len(action.Edits))
	for _, edit := range action.Edits {
		listed = append(listed, edit.Dotted()+" = "+uiRequestValueText(edit.Value))
	}
	notice := l10n.F(
		"%s staged %s. Review and press Save to keep, or Esc to discard.", who, strings.Join(listed, ", "),
	)
	if err := d.beginStagedSettings(action.Edits, notice); err != nil {
		d.SetNotice(l10n.F("%s asked to change settings, but %v", who, err), name)
	}
	return DashboardActionNone{}
}

// uiRequestValueText is serde_json::Value's Display: compact JSON with object
// keys sorted, as serde_json's default map keeps them, and `<`, `>` and `&`
// left literal.
func uiRequestValueText(value json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	var parsed any
	if err := decoder.Decode(&parsed); err != nil {
		return string(value)
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(parsed); err != nil {
		return string(value)
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}
