// Port of mj-session-runtime/src/github_credential.rs.

// The GitHub credential of the person running the daemon: a token from the
// environment, or the GitHub CLI's login.

package sessionruntime

import (
	"context"
	"time"
)

// GithubTokenSource is where the controller's GitHub credential came from, so
// an error about a rejected token can name the setting to fix.
type GithubTokenSource int

const (
	GithubTokenSourceGhTokenEnv GithubTokenSource = iota
	GithubTokenSourceGithubTokenEnv
	GithubTokenSourceGhCli
)

func (s GithubTokenSource) String() string {
	panic("unported: mj-session-runtime/src/github_credential.rs GithubTokenSource::fmt")
}

type GithubCredential struct {
	Token  string
	Source GithubTokenSource
}

// String is Rust's Debug: it never prints the token.
func (c GithubCredential) String() string {
	panic("unported: mj-session-runtime/src/github_credential.rs GithubCredential::fmt")
}

// GhAuthTokenTimeout: `gh auth token` reads local state; a keychain prompt or
// a wedged credential helper must not hold the caller, and the bounded runner
// kills it on expiry.
const GhAuthTokenTimeout = 5 * time.Second

func ControllerGithubToken(ctx context.Context) (string, bool) {
	panic("unported: mj-session-runtime/src/github_credential.rs controller_github_token")
}

func ControllerGithubCredential(ctx context.Context) (*GithubCredential, bool) {
	panic("unported: mj-session-runtime/src/github_credential.rs controller_github_credential")
}

// UsableGithubToken: a token travels in an HTTP header and a git credential
// line, so only visible ASCII qualifies; a stray control or non-ASCII byte is
// no token.
func UsableGithubToken(token string) (string, bool) {
	panic("unported: mj-session-runtime/src/github_credential.rs usable_github_token")
}
