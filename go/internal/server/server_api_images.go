// Port of mj-server/src/server/api/images.rs.
//
// The session image build routes (`/api/v1/images/...`), served from the
// ImageBuilds the options hold.

package server

import (
	"context"
	"net/http"
)

// imagesStart is `POST /api/v1/images/build`: it starts a build. Extractors:
// Json<client.ImageRequest>; it answers a client.ImageStarted, or an
// *apiError.
func imagesStart(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/images.rs start")
}

// imagesStatus is `POST /api/v1/images/status`: it reports on the images.
// Extractors: Json<client.ImageRequest>.
func imagesStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/images.rs status")
}

// imagesFollowQuery is the query of the follow route.
type imagesFollowQuery struct {
	Offset int `json:"offset" serde:"default"`
}

// imagesFollow is `GET /api/v1/images/operations/{id}`: the operation's log from an
// offset. Extractors: Path<String>, Query<FollowQuery>.
func imagesFollow(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/images.rs follow")
}

// imagesCancel is `DELETE /api/v1/images/operations/{id}`. Extractors: Path<String>.
func imagesCancel(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/images.rs cancel")
}
