// Port of mj-session-runtime/src/github_credential.rs.

// The GitHub credential of the person running the daemon: a token from the
// environment, or the GitHub CLI's login.

package sessionruntime

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GithubTokenSource is where the controller's GitHub credential came from, so
// an error about a rejected token can name the setting to fix.
type GithubTokenSource int

const (
	GithubTokenSourceGhTokenEnv GithubTokenSource = iota
	GithubTokenSourceGithubTokenEnv
	GithubTokenSourceGhCli
)

func (s GithubTokenSource) String() string { //l10n:ignore an environment variable or command name
	switch s {
	case GithubTokenSourceGhTokenEnv:
		return "GH_TOKEN"
	case GithubTokenSourceGithubTokenEnv:
		return "GITHUB_TOKEN"
	default:
		return "the GitHub CLI login"
	}
}

// debug is Rust's derived Debug of the source.
func (s GithubTokenSource) debug() string {
	switch s {
	case GithubTokenSourceGhTokenEnv:
		return "GhTokenEnv"
	case GithubTokenSourceGithubTokenEnv:
		return "GithubTokenEnv"
	default:
		return "GhCli"
	}
}

type GithubCredential struct {
	Token  string
	Source GithubTokenSource
}

// String is Rust's Debug: it never prints the token.
func (c GithubCredential) String() string { //l10n:ignore debug form for logs and test failures
	return fmt.Sprintf("GithubCredential { token: \"<redacted>\", source: %s }", c.Source.debug())
}

// GoString keeps `%#v` from printing the token as well.
func (c GithubCredential) GoString() string { return c.String() }

// GhAuthTokenTimeout: `gh auth token` reads local state; a keychain prompt or
// a wedged credential helper must not hold the caller, and the bounded runner
// kills it on expiry.
const GhAuthTokenTimeout = 5 * time.Second

func ControllerGithubToken(ctx context.Context) (string, bool) {
	credential, ok := ControllerGithubCredential(ctx)
	if !ok {
		return "", false
	}
	return credential.Token, true
}

func ControllerGithubCredential(ctx context.Context) (*GithubCredential, bool) {
	for _, candidate := range []struct {
		name   string
		source GithubTokenSource
	}{
		{"GH_TOKEN", GithubTokenSourceGhTokenEnv},
		{"GITHUB_TOKEN", GithubTokenSourceGithubTokenEnv},
	} {
		if value, present := os.LookupEnv(candidate.name); present {
			if token, usable := UsableGithubToken(value); usable {
				return &GithubCredential{Token: token, Source: candidate.source}, true
			}
		}
	}
	command := exec.Command("gh", "auth", "token", "--hostname", "github.com")
	output, err := core.RunBounded(ctx, command, 64*1024, GhAuthTokenTimeout)
	if err != nil {
		slog.Debug("could not query the GitHub CLI for a token", "error", err.Error())
		return nil, false
	}
	if !output.Status.Success() {
		slog.Debug("GitHub CLI did not return an authenticated token", "status", client.ExitStatusDisplay(output.Status))
		return nil, false
	}
	if !utf8.Valid(output.Stdout) {
		slog.Debug("GitHub CLI returned a non-UTF-8 token", "error", "invalid utf-8 sequence")
		return nil, false
	}
	token, usable := UsableGithubToken(string(output.Stdout))
	if !usable {
		slog.Debug("GitHub CLI returned an empty or invalid token")
		return nil, false
	}
	return &GithubCredential{Token: token, Source: GithubTokenSourceGhCli}, true
}

// UsableGithubToken: a token travels in an HTTP header and a git credential
// line, so only visible ASCII qualifies; a stray control or non-ASCII byte is
// no token.
func UsableGithubToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	for index := 0; index < len(token); index++ {
		if token[index] < 0x21 || token[index] > 0x7e {
			return "", false
		}
	}
	return token, true
}
