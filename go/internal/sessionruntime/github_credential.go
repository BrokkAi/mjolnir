// Port of mj-session-runtime/src/github_credential.rs.

// The GitHub credential of the person running the daemon: a token from the
// environment, or the GitHub CLI's login.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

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

// ControllerGithubCredential is for optional authentication, including
// anonymous requests that can retry with a login. Delivery needs the error
// from lookupGithubCredential so a failed lookup cannot remove a token.
func ControllerGithubCredential(ctx context.Context) (*GithubCredential, bool) {
	credential, _ := lookupGithubCredential(ctx)
	return credential, credential != nil
}

// Watch polls, update checks and session delivery all use the same host login.
var hostGithubFailures core.FailureLog

func lookupGithubCredential(ctx context.Context) (*GithubCredential, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credential, err := readGithubCredential(ctx)
	if err == nil {
		hostGithubFailures.Succeeded()
	} else if ctx.Err() == nil && !core.IsPreparationCancelled(err) {
		slog.Log(ctx, hostGithubFailures.Level(err), "GitHub credential lookup failed; existing session tokens are unchanged", "error", err)
	}
	return credential, err
}

func readGithubCredential(ctx context.Context) (*GithubCredential, error) {
	for _, candidate := range []struct {
		name   string
		source GithubTokenSource
	}{
		{"GH_TOKEN", GithubTokenSourceGhTokenEnv},
		{"GITHUB_TOKEN", GithubTokenSourceGithubTokenEnv},
	} {
		if value, present := os.LookupEnv(candidate.name); present {
			if token, usable := UsableGithubToken(value); usable {
				return &GithubCredential{Token: token, Source: candidate.source}, nil
			}
		}
	}
	// A missing token may need a second local query. Bound both together.
	ctx, cancel := context.WithTimeout(ctx, GhAuthTokenTimeout)
	defer cancel()
	command := exec.Command("gh", "auth", "token", "--hostname", "github.com")
	output, err := core.RunBounded(ctx, command, 64*1024, GhAuthTokenTimeout)
	if errors.Is(err, exec.ErrNotFound) && githubCLIAbsent() {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("gh auth token: %w", err)
	}
	if !output.Status.Success() {
		if ghMissing(output, "no oauth token found for github.com", "no oauth token") {
			return nil, checkGithubLogout(ctx, command.Path)
		}
		return nil, fmt.Errorf("gh auth token: %s", client.ExitStatusDisplay(output.Status))
	}
	token, usable := UsableGithubToken(string(output.Stdout))
	if !usable {
		return nil, fmt.Errorf("gh auth token returned an empty or invalid token")
	}
	return &GithubCredential{Token: token, Source: GithubTokenSourceGhCli}, nil
}

// LookPath skips inaccessible and non-executable entries too. Check each
// candidate for broken links, including those in the PATH directory itself.
func githubCLIAbsent() bool {
	for candidate := range core.ProgramPathCandidates("gh", os.Getenv("PATH")) {
		present, err := core.DirectoryPresent(candidate)
		if present || (err != nil && !errors.Is(err, syscall.ENOTDIR)) {
			return false
		}
	}
	return true
}

// gh auth token also reports no token when the keyring is inaccessible.
// Only withdraw when gh confirms there is no configured account either.
func checkGithubLogout(ctx context.Context, gh string) error {
	command := exec.Command(gh, "config", "get", "user", "--host", "github.com")
	output, err := core.RunBounded(ctx, command, 64*1024, GhAuthTokenTimeout)
	if err != nil {
		return fmt.Errorf("gh config get user: %w", err)
	}
	if ghMissing(output, `could not find key "user"`) {
		return nil
	}
	if !output.Status.Success() {
		return fmt.Errorf("gh config get user: %s", client.ExitStatusDisplay(output.Status))
	}
	return fmt.Errorf("gh auth token returned no token for the configured github.com account")
}

func ghMissing(output core.ProcessOutput, diagnostics ...string) bool {
	return output.Status.ExitCode() == 1 && len(output.Stdout) == 0 && slices.Contains(diagnostics, strings.TrimSpace(string(output.Stderr)))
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
