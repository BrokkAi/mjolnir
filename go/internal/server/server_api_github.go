// Port of mj-server/src/server/api/github.rs.

package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// githubToken is `GET /api/v1/github-token`: a currently valid installation
// access token. Extractors: RawQuery (see parseGithubTokenQuery).
func githubToken(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := parseGithubTokenQuery(ExtractRawQuery(r))
	if err != nil {
		return nil, err
	}
	var owner *string
	var repositories [][2]string
	if query.Owner != nil {
		if len(query.Repo) > 0 {
			return nil, ApiFailureBadRequest("choose --owner or one or more --repo values, not both")
		}
		trimmed := strings.TrimSpace(*query.Owner)
		if !core.ValidGithubOwnerLogin(trimmed) {
			return nil, ApiFailureBadRequest("owner must be a valid GitHub owner login")
		}
		owner = &trimmed
	} else {
		if len(query.Repo) == 0 {
			return nil, ApiFailureBadRequest("supply --owner or at least one --repo OWNER/NAME")
		}
		repositories = make([][2]string, 0, len(query.Repo))
		for _, repository := range query.Repo {
			repoOwner, name, ok := core.GithubOwnerRepo(repository)
			if !ok || repoOwner+"/"+name != repository {
				return nil, ApiFailureBadRequest("repo values must use OWNER/NAME form")
			}
			repositories = append(repositories, [2]string{repoOwner, name})
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	token, err := backend.GithubToken(ctx, owner, repositories)
	if err != nil {
		return nil, ApiFailureUnavailable(fmt.Sprintf("could not retrieve a GitHub App token: %v", err))
	}
	return JSONResponse(http.StatusOK, GithubTokenResponse{Token: token}), nil
}

// parseGithubTokenQuery reads the raw query pairs as `form_urlencoded` does:
// `owner` once, `repo` any number of times, nothing else.
func parseGithubTokenQuery(rawQuery *string) (GithubTokenQuery, error) {
	var query GithubTokenQuery
	raw := ""
	if rawQuery != nil {
		raw = *rawQuery
	}
	for _, pair := range parseFormPairs(raw) {
		key, value := pair[0], pair[1]
		switch {
		case key == "owner" && query.Owner == nil:
			query.Owner = &value
		case key == "owner":
			return GithubTokenQuery{}, ApiFailureBadRequest("owner may be supplied only once")
		case key == "repo":
			query.Repo = append(query.Repo, value)
		default:
			return GithubTokenQuery{}, ApiFailureBadRequest("unsupported GitHub token query field")
		}
	}
	return query, nil
}
