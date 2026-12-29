// Port of mj-daemon/src/daemon/ui_requests.rs.

// Dashboard requests made on the person's behalf (`mj ui`).
//
// The daemon only checks a request and publishes it in the runtime feed;
// each attached dashboard applies it as input. The dashboard stays the one
// owner of its layout and of any Settings draft, and nothing here writes the
// configuration: staged settings wait for the person to save them.

package daemon

import (
	"fmt"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// How many recent requests the feed carries. A dashboard applies only the
// requests newer than the ones present when it attached, so this bounds
// memory rather than delivery.
const retainedUIRequests int = 16

// Rust derives: Default
type uiRequestBoard struct {
	incarnation string
	nextID      uint64
	retained    []wiretypes.UiRequest
}

func (u *uiRequestBoard) published() []wiretypes.UiRequest {
	// A present empty list, as the Rust Vec is.
	return append([]wiretypes.UiRequest{}, u.retained...)
}

// Check a request against the current sessions and configuration, then
// publish it to every attached dashboard.
func (r *RuntimeState) requestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, error) {
	switch action := body.Action.(type) {
	case wiretypes.UiActionPaneSize:
	case wiretypes.UiActionShowSession:
		if _, known := r.SessionRecord(action.SessionID); !known {
			return wiretypes.UiRequestReceipt{}, wiretypes.UiRequestRefusalInvalid{
				Reason: fmt.Sprintf("there is no session %s; list them with `%s`", action.SessionID, core.MjCommand("sessions")),
			}
		}
	case wiretypes.UiActionStageSettings:
		// The same staging the dashboard will do, on the configuration
		// it holds now, so a mistake is reported to the agent here.
		draft := WithConfigOf(r, func(config *core.Config) any {
			_, draft := client.DraftOpen(config)
			return draft
		})
		if _, err := client.StageAll(&draft, action.Edits); err != nil {
			return wiretypes.UiRequestReceipt{}, wiretypes.UiRequestRefusalInvalid{Reason: err.Error()}
		}
	}
	r.pruneDeadClients()
	dashboards := func() int {
		attached := r.attachmentsField.Lock()
		defer r.attachmentsField.Unlock()
		return len(*attached)
	}()
	if dashboards == 0 {
		return wiretypes.UiRequestReceipt{}, wiretypes.UiRequestRefusalNoDashboard{}
	}
	id, err := func() (uint64, error) {
		board := r.uiRequests.Lock()
		defer r.uiRequests.Unlock()
		if board.incarnation == "" {
			incarnation, err := core.NewCommandID("ui-requests")
			if err != nil {
				return 0, wiretypes.UiRequestRefusalInvalid{Reason: errorChainText(err)}
			}
			board.incarnation = incarnation
		}
		board.nextID++
		board.retained = append(board.retained, wiretypes.UiRequest{
			Incarnation:   board.incarnation,
			ID:            board.nextID,
			FromSessionID: body.FromSessionID,
			Action:        body.Action,
		})
		if excess := len(board.retained) - retainedUIRequests; excess > 0 {
			board.retained = slices.Clone(board.retained[excess:])
		}
		return board.nextID, nil
	}()
	if err != nil {
		return wiretypes.UiRequestReceipt{}, err
	}
	r.publishRevision()
	return wiretypes.UiRequestReceipt{ID: id, Dashboards: dashboards}, nil
}
