// Port of mj-server/src/server/api/images.rs.
//
// The session image build routes (`/api/v1/images/...`), served from the
// ImageBuilds the options hold.

package server

import (
	"context"
	"math"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// imagesStart is `POST /api/v1/images/build`: it starts a build. Extractors:
// Json<client.ImageRequest>; it answers a client.ImageStarted, or an
// *apiError.
func imagesStart(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ImageRequest](r, true)
	if err != nil {
		return nil, err
	}
	started, err := state.imageBuilds.Start(request, false, state.shutdown)
	if err != nil {
		return nil, apiErrorBadRequest(err.Error())
	}
	return JSONResponse(http.StatusOK, started), nil
}

// imagesStatus is `POST /api/v1/images/status`: it reports on the images.
// Extractors: Json<client.ImageRequest>.
func imagesStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ImageRequest](r, true)
	if err != nil {
		return nil, err
	}
	started, err := state.imageBuilds.Start(request, true, state.shutdown)
	if err != nil {
		return nil, apiErrorBadRequest(err.Error())
	}
	return JSONResponse(http.StatusOK, started), nil
}

// imagesFollowQuery is the query of the follow route.
type imagesFollowQuery struct {
	Offset uint64 `json:"offset" serde:"default"`
}

// imagesFollow is `GET /api/v1/images/operations/{id}`: the operation's log from an
// offset. Extractors: Path<String>, Query<FollowQuery>.
func imagesFollow(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	id := r.PathValue("id")
	query, err := ExtractQuery[imagesFollowQuery](r, false)
	if err != nil {
		return nil, err
	}
	// A shutdown that comes first wins over a follow that has something to
	// answer with, as the Rust `biased` select does.
	if state.shutdown.Err() != nil {
		return nil, ApiFailureHandoff()
	}
	followCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(state.shutdown, cancel)
	defer stop()
	offset := int(min(query.Offset, uint64(math.MaxInt)))
	result, err := state.imageBuilds.Follow(followCtx, id, offset)
	if state.shutdown.Err() != nil {
		return nil, ApiFailureHandoff()
	}
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	if result == nil {
		return nil, ApiFailureNotFoundf("unknown image operation; its daemon may have been replaced")
	}
	return JSONResponse(http.StatusOK, result), nil
}

// imagesCancel is `DELETE /api/v1/images/operations/{id}`. Extractors: Path<String>.
func imagesCancel(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if state.imageBuilds.Cancel(r.PathValue("id")) {
		return StatusResponse(http.StatusNoContent), nil
	}
	return nil, newApiErrorf(http.StatusNotFound, "unknown image operation")
}
