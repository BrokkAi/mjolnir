// Port of mj-controller/src/controller/github_tokens.rs.

// The controller's GitHub credentials, read from its configuration and
// records by `crate::github_app`.

package controller

import (
	"context"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Reject a new bundle before admitting its session when its repositories
// resolve to more than one App installation.
func (c *Controller) ValidateGithubBundleInstallations(ctx context.Context, bundleID string) error {
	// A typed nil pointer must not become a non-nil error.
	if selection := sessionruntime.ValidateBundleInstallations(ctx, &c.Config, bundleID); selection != nil {
		return selection
	}
	return nil
}

// Resolve this session's GitHub credential, using the App installation
// selected by its accepted repository bundle.
func (c *Controller) GithubTokenForSession(ctx context.Context, sessionID string) (string, bool, error) {
	return optionalToken(sessionruntime.TokenForSession(ctx, &c.Config, &c.State, sessionID))
}

func (c *Controller) GithubTokenForRepository(ctx context.Context, owner string, repo string, sessionID string) (string, bool, error) {
	return optionalToken(sessionruntime.TokenForRepository(ctx, &c.Config, &c.State, owner, repo, sessionID))
}

// githubTokenSource gives a repository fetch the session's GitHub token
// when the fetch uses one. The fetch decides (fetchUsesGithubToken), so a
// preflight that fetches nothing over GitHub HTTPS never looks a token up
// (#2923).
type githubTokenSource func() (*string, error)

func (source githubTokenSource) once() githubTokenSource { return sync.OnceValues(source) }

// lazySessionGithubToken looks up the session's token at most once, on
// first use. Parallel fetches of one operation share it.
func (c *Controller) lazySessionGithubToken(ctx context.Context, sessionID string) githubTokenSource {
	return githubTokenSource(func() (*string, error) {
		return c.githubTokenForSessionOption(ctx, sessionID)
	}).once()
}

// fixedGithubToken is a token the caller already resolved, or nil for none.
func fixedGithubToken(token *string) githubTokenSource {
	return func() (*string, error) { return token, nil }
}

// optionalToken is Rust's `Result<Option<String>>` for a token.
func optionalToken(token *string, err error) (string, bool, error) {
	if err != nil || token == nil {
		return "", false, err
	}
	return *token, true, nil
}
