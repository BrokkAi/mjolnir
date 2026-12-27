// Port of mj-controller/src/controller/github_tokens.rs.

// The controller's GitHub credentials, read from its configuration and
// records by `crate::github_app`.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

// ManagedCheckoutGithubToken is the token Git uses for a managed checkout's
// origin, given token, the session's: bare checkouts use the target's Git
// login unless the user explicitly configured a session token. Never forward
// the daemon's own gh login.
func ManagedCheckoutGithubToken(github core.GithubConfig, token core.GithubTokenSource) core.GithubTokenSource {
	if github.SessionTokenPath == nil || token == nil {
		return core.FixedGithubToken(nil)
	}
	return token
}

// lazySessionGithubToken looks up the session's token at most once, on
// first use. Parallel fetches of one operation share it.
func (c *Controller) lazySessionGithubToken(ctx context.Context, sessionID string) core.GithubTokenSource {
	return core.GithubTokenSource(func() (*string, error) {
		return c.githubTokenForSessionOption(ctx, sessionID)
	}).Once()
}

// Resume can replace the project and config before provisioning needs
// credentials. Resolve against the selection made before those changes.
func snapshotSessionGithubToken(ctx context.Context, config core.Config, state core.StateState, sessionID string) core.GithubTokenSource {
	return core.GithubTokenSource(func() (*string, error) {
		return sessionruntime.TokenForSession(ctx, &config, &state, sessionID)
	}).Once()
}

func credentialStateForSession(record core.SessionRecord) core.StateState {
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	return state
}

// optionalToken is Rust's `Result<Option<String>>` for a token.
func optionalToken(token *string, err error) (string, bool, error) {
	if err != nil || token == nil {
		return "", false, err
	}
	return *token, true, nil
}
