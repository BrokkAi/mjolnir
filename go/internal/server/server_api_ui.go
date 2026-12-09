// Port of mj-server/src/server/api/ui.rs.
//
// `POST /api/v1/ui/requests`: change what the person's dashboard shows (`mj ui`).
//
// The request is checked and published to the attached dashboards, which apply
// it as input. Settings are only staged; the person saves them, so a
// bearer-token caller still cannot write the configuration.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// requestUI is `POST /api/v1/ui/requests`. Extractors:
// Json<client.UiRequestBody>; it answers a client.UiRequestReceipt, or the
// refusal the backend gives as an ApiFailure.
func requestUI(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	body, err := ExtractJSON[wiretypes.UiRequestBody](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	receipt, refusal := backend.RequestUI(body)
	switch refusal := refusal.(type) {
	case nil:
		return JSONResponse(http.StatusOK, receipt), nil
	case wiretypes.UiRequestRefusalInvalid:
		return nil, ApiFailureBadRequest(refusal.String())
	default:
		// UiRequestRefusalNoDashboard: nobody is looking.
		return nil, ApiFailureConflict(refusal.String())
	}
}
