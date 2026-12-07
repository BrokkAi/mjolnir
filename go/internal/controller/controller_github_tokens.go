// Port of mj-controller/src/controller/github_tokens.rs.

// The controller's GitHub credentials, read from its configuration and
// records by `crate::github_app`.

package controller

import (
	"context"
)

// Reject a new bundle before admitting its session when its repositories
// resolve to more than one App installation.
func (c *Controller) ValidateGithubBundleInstallations(ctx context.Context, bundleID string) error {
	panic("unported: mj-controller/src/controller/github_tokens.rs Controller::validate_github_bundle_installations")
}

// Resolve this session's GitHub credential, using the App installation
// selected by its accepted repository bundle.
func (c *Controller) GithubTokenForSession(ctx context.Context, sessionID string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/github_tokens.rs Controller::github_token_for_session")
}

func (c *Controller) GithubTokenForRepository(ctx context.Context, owner string, repo string, sessionID string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/github_tokens.rs Controller::github_token_for_repository")
}

func (c *Controller) githubTokenForRepositoryPreflight(ctx context.Context, sessionID string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/github_tokens.rs Controller::github_token_for_repository_preflight")
}
