// Port of mj-server/src/server/api/github.rs.

package server

import (
	"context"
	"net/http"
)

// githubToken is `GET /api/v1/github-token`: a currently valid installation
// access token. Extractors: RawQuery (see parseGithubTokenQuery).
func githubToken(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/github.rs github_token")
}

func parseGithubTokenQuery(rawQuery *string) (GithubTokenQuery, error) {
	panic("unported: mj-server/src/server/api/github.rs parse_github_token_query")
}
