// Decision Card responses (#1889). Go-only: the Rust dashboard has no
// Decision Cards.

package cli

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// dashboardIoUpdateDecisionResponse is the daemon's answer to one card
// response. commandID ties it to the submission the card is waiting on.
type dashboardIoUpdateDecisionResponse struct {
	decisionID string
	commandID  string
	err        error
}

func (dashboardIoUpdateDecisionResponse) isDashboardIoUpdate() {}

func spawnDecisionQuestion(action tui.DashboardActionAskDecisionQuestion, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) {
	spawnDecisionResponseWith(action.DecisionID, action.CommandID, updates, tracker, func(ctx context.Context) error {
		_, err := actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (client.DecisionResponse, error) {
			return api.AskDecisionQuestion(ctx, action.SessionID, action.DecisionID, action.RequestID, action.Question)
		})
		return err
	})
}

// spawnDecisionResponse sends a card response off the event loop.
func spawnDecisionResponse(
	action tui.DashboardActionRespondDecision,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnDecisionResponseWith(action.DecisionID, action.CommandID, updates, tracker, func(ctx context.Context) error {
		_, err := actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (struct{}, error) {
			_, err := api.RespondDecision(ctx, action.SessionID, action.DecisionID, action.Kind, action.OptionID, action.Note)
			return struct{}{}, err
		})
		return err
	})
}

// spawnDecisionResponseWith runs respond off the caller's thread and
// reports its outcome on updates.
func spawnDecisionResponseWith(
	decisionID, commandID string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
	respond func(ctx context.Context) error,
) {
	spawnCriticalAsync(
		tracker,
		l10n.T("answering a decision card"),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) { return struct{}{}, respond(ctx) },
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateDecisionResponse{decisionID: decisionID, commandID: commandID, err: err}
		},
	)
}

func (c *dashboardContext) applyDecisionResponse(update dashboardIoUpdateDecisionResponse) {
	applyDecisionResponse(c.dashboard, update)
}

func applyDecisionResponse(dashboard *tui.DashboardState, update dashboardIoUpdateDecisionResponse) {
	if !dashboard.DecisionResponseFinished(update.decisionID, update.commandID, update.err) && update.err != nil {
		// The card is gone or was answered again; the failure still belongs
		// to someone.
		dashboard.SetNotice(l10n.F("Could not answer a decision card: %s", client.FailureText(update.err)))
	}
}
