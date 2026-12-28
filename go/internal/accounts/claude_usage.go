// Port of mj-accounts/src/claude_usage.rs.

// Claude Code quota polling, OAuth renewal, and `/usage` parsing.
//
// The Claude ACP agent exposes token usage over ACP, but the subscription
// quota shown by Claude Code lives behind its local `/usage` command. Keep
// this module independent from the UI state machine so the parser can be
// tested against captured command output without spawning `claude`.

package accounts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const usageTimeout = 20 * time.Second

// cliUsageTimeout is how long macOS lets Claude Code's own `/usage` run. It
// is the bound the whole check ran under before the login exchange stopped
// sharing it.
const cliUsageTimeout = 60 * time.Second

const usageURL = "https://api.anthropic.com/api/oauth/usage"

// usageUserAgent: the reset-grant endpoint uses the CLI surface to determine
// eligibility.
const usageUserAgent = "claude-cli/2.1.283 (external, cli)"

// LoginExpired is the quota-row copy when the stored Claude OAuth access
// token is past `expiresAt`.
const LoginExpired = "login expired"

type ClaudeUsageReport struct {
	MonthlyPriceUsd *uint32
	PaidCredits     *wiretypes.PaidCredits
	BankedResets    *uint64
	FiveHour        *ClaudeUsageWindow
	Week            *ClaudeUsageWindow
	ScopedWeeks     []ClaudeScopedWeek
	// AccountIdentityHash is a PII-free hash of the Anthropic account
	// behind the OAuth login, when the profile endpoint was read, used to
	// coalesce profiles sharing a login.
	AccountIdentityHash *string
}

// ClaudeScopedWeek is one model-scoped weekly window, by its lowercase
// scope name (Rust's `(String, ClaudeUsageWindow)` pair).
type ClaudeScopedWeek struct {
	Scope  string
	Window ClaudeUsageWindow
}

type ClaudeUsageWindow struct {
	RemainingPercent uint8
	DurationSeconds  *int64
	// ResetContext is the text following `reset` in Claude Code output,
	// without the word itself.
	ResetContext *string
}

// ClaudeUsageError is why a Claude usage query or login renewal failed.
// Every variant is an error whose text is Rust's Display.
//
//sumtype:decl
type ClaudeUsageError interface {
	error
	isClaudeUsageError()
}

type ClaudeUsageErrorTimedOut struct{}
type ClaudeUsageErrorNotSignedIn struct{}
type ClaudeUsageErrorLoginExpired struct{}
type ClaudeUsageErrorRefresh struct{ Value string }

// ClaudeUsageErrorRefreshRefused: the provider refused the refresh token:
// HTTP 400, 401 or 403 from the exchange, or Claude Code's warning that the
// token was consumed. The same token is not sent again until the stored login
// changes.
type ClaudeUsageErrorRefreshRefused struct {
	Kind  RefusalKind
	Value string
}
type ClaudeUsageErrorQuery struct{ Value string }
type ClaudeUsageErrorParse struct{}

// ClaudeUsageErrorRateLimited: the endpoint answered 429. RetryAfter is what
// `Retry-After` asked for, when it said.
type ClaudeUsageErrorRateLimited struct{ RetryAfter *time.Duration }

func (ClaudeUsageErrorTimedOut) isClaudeUsageError()       {}
func (ClaudeUsageErrorNotSignedIn) isClaudeUsageError()    {}
func (ClaudeUsageErrorLoginExpired) isClaudeUsageError()   {}
func (ClaudeUsageErrorRefresh) isClaudeUsageError()        {}
func (ClaudeUsageErrorRefreshRefused) isClaudeUsageError() {}
func (ClaudeUsageErrorQuery) isClaudeUsageError()          {}
func (ClaudeUsageErrorParse) isClaudeUsageError()          {}
func (ClaudeUsageErrorRateLimited) isClaudeUsageError()    {}

func (ClaudeUsageErrorTimedOut) Error() string    { return "claude /usage timed out" }
func (ClaudeUsageErrorNotSignedIn) Error() string { return "Claude Code is not signed in" }
func (ClaudeUsageErrorLoginExpired) Error() string {
	return LoginExpired
}
func (e ClaudeUsageErrorRefresh) Error() string { return "refresh Claude login: " + e.Value }
func (e ClaudeUsageErrorRefreshRefused) Error() string {
	return "refresh Claude login: " + e.Value
}
func (e ClaudeUsageErrorQuery) Error() string { return "query Claude usage: " + e.Value }
func (ClaudeUsageErrorParse) Error() string   { return "could not parse claude /usage output" }
func (ClaudeUsageErrorRateLimited) Error() string {
	return "rate limited"
}

// queriesThroughCLI is whether the usage query asks the CLI directly:
// macOS, where the login lives in the Keychain.
func queriesThroughCLI() bool {
	return runtime.GOOS == "darwin"
}

// runsCLI is whether a usage query or grant renewal for the profile at home
// can resolve the `claude` program: always where the query goes through the
// CLI, otherwise only with a stored login that has a refresh token (the one
// renewal that needs the CLI; without one, queryWithRuntime and
// RefreshGrantIfDue finish without it). Reads the login file. Rust declares
// it on Unix only.
func runsCLI(home string) bool {
	if queriesThroughCLI() {
		return true
	}
	bytes, err := os.ReadFile(filepath.Join(home, ".credentials.json"))
	if err != nil {
		return false
	}
	credentials, err := jsonvalue.Parse(bytes)
	return err == nil && oauthHasRefreshToken(credentials)
}

// ClaudeUsageQuery queries the same OAuth usage endpoint as Claude Code's
// interactive `/usage`, except on macOS, where Claude Code is asked
// directly.
//
// The endpoint is authenticated with the access token from the profile
// home's `.credentials.json`. On macOS that file does not exist: Claude Code
// keeps the credentials in the Keychain, where only Claude Code itself reads
// them. The API has no token to send there, so its print-mode `/usage`
// output is the only quota macOS can report.
func ClaudeUsageQuery(ctx context.Context, logger *slog.Logger, home string, environment map[string]string) (ClaudeUsageReport, error) {
	if queriesThroughCLI() {
		program, err := ClaudeLauncherManaged{}.locate(ctx, environment)
		if err != nil {
			return ClaudeUsageReport{}, err
		}
		executor := core.CancellableProcessExecutorWithTimeout(cliUsageTimeout)
		cancel := executor.CancelOnDrop()
		defer cancel.Cancel()
		report, err := queryCLIWith(ctx, environment, executor, program)
		if err != nil {
			return ClaudeUsageReport{}, err
		}
		source := LoginSourceKeychain{
			LockMarker: filepath.Join(home, ".credentials.json"),
			Security:   executor,
		}
		credentials, err := readClaudeLogin(ctx, source)
		if err != nil {
			logger.Warn("Claude subscription price unavailable", "error", quotaDisplay(err.Error()))
		} else {
			report.MonthlyPriceUsd = monthlyPriceUsd(credentials)
		}
		return report, nil
	}
	// The login exchange runs under no deadline of mj's and survives this
	// call being cancelled: see runClaudeRefresh.
	return queryWithRuntime(ctx, logger, home, environment, usageURL, core.ProcessExecutor{}, ClaudeLauncherManaged{})
}

// ClaudeLauncher is where a host renewal gets its `claude`.
//
//sumtype:decl
type ClaudeLauncher interface {
	isClaudeLauncher()
	// locate resolves the program, installing the pinned Claude Code when
	// this host has none yet. A failure says why no `claude` can run, so it
	// is reported on every renewal that needs it.
	locate(ctx context.Context, environment map[string]string) (claudeProgram, error)
}

// ClaudeLauncherManaged is this host's Claude Code, or the pinned
// installation prepared by the same resolver as bare workers.
type ClaudeLauncherManaged struct{}

// ClaudeLauncherProgram is a program chosen by the caller (tests).
type ClaudeLauncherProgram struct{ Value string }

func (ClaudeLauncherManaged) isClaudeLauncher() {}
func (ClaudeLauncherProgram) isClaudeLauncher() {}

func (ClaudeLauncherManaged) locate(ctx context.Context, environment map[string]string) (claudeProgram, error) {
	program, err := locate(ctx, core.HarnessKindClaude, environment)
	if err != nil {
		return claudeProgram{}, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	return *program, nil
}

func (l ClaudeLauncherProgram) locate(ctx context.Context, environment map[string]string) (claudeProgram, error) {
	command, err := commandText(l.Value)
	if err != nil {
		return claudeProgram{}, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	return claudeProgram{command: command, environment: map[string]string{}}, nil
}

type claudeProgram = quotaProgram

// admitRenewal admits one login renewal, which the daemon's handoff waits
// for once it has begun: Anthropic spends the refresh token before
// `claude auth login` persists the new one, so the exchange must not be cut
// short. Refused while a handoff is waiting; the next daemon redoes the
// renewal from the file.
func admitRenewal(gate *core.Gate) (*core.UpgradeWork, error) {
	work, err := gate.EnterUnlessDraining("Claude login renewal")
	if err != nil {
		return nil, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	return work, nil
}

// queryCLIWith reads the quota out of Claude Code's own `/usage` output.
func queryCLIWith(ctx context.Context, environment map[string]string, executor core.CommandExecutor, program claudeProgram) (ClaudeUsageReport, error) {
	output, err := runClaudeUsage(ctx, environment, executor, "read Claude usage", program)
	if err != nil {
		return ClaudeUsageReport{}, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	// Claude Code reports a missing login on stdout and exits zero, so both
	// streams are read before the status is judged.
	text := strings.ToValidUTF8(string(output.Stdout), "�") + strings.ToValidUTF8(string(output.Stderr), "�")
	// A report that parses is the answer. Classifying first would let the
	// free-form sections below the windows decide the result: a skill or MCP
	// server whose name happens to contain "unauthorized" is not a login
	// failure.
	if output.Status == 0 {
		if report := parseCLIUsage(text); report != nil {
			return *report, nil
		}
	}
	if isAuthenticationError(text) {
		return ClaudeUsageReport{}, ClaudeUsageErrorNotSignedIn{}
	}
	if output.Status != 0 {
		return ClaudeUsageReport{}, ClaudeUsageErrorQuery{Value: fmt.Sprintf("claude /usage exited with status %d", output.Status)}
	}
	return ClaudeUsageReport{}, ClaudeUsageErrorParse{}
}

func queryWithRuntime(ctx context.Context, logger *slog.Logger, home string, environment map[string]string, usageEndpoint string, executor core.CommandExecutor, launcher ClaudeLauncher) (ClaudeUsageReport, error) {
	httpClient := &http.Client{Timeout: usageTimeout}
	// The slot's owner reads the stored login: it alone classifies it, so a
	// sign-out seen here ends the refusal record, and a read that fails keeps
	// it. It also renews a login that expired, so the probe acts only on what
	// the owner returned.
	found, err := renewLogin(
		ctx,
		LoginSourceFile{Home: home},
		ClaudeReasonUsage{RejectedToken: nil},
		core.EpochMillis(),
		environment,
		executor,
		launcher,
		core.UpgradeGate(),
	)
	if err != nil {
		return ClaudeUsageReport{}, err
	}
	// Whether this probe has already spent the refresh token: the owner's own
	// answer, so the retry below can exchange only when it has not.
	var credentials any
	exchanged := false
	switch found := found.(type) {
	case ClaudeFoundRenewed:
		credentials, exchanged = found.Credentials, found.ByThisCall
	case ClaudeFoundCurrent:
		credentials = found.Credentials
	case ClaudeFoundNotRefreshable:
		credentials = found.Credentials
	case ClaudeFoundNotSignedIn:
		return ClaudeUsageReport{}, ClaudeUsageErrorNotSignedIn{}
	case ClaudeFoundExpired:
		// Expired and nothing to renew it with: no request to the endpoint.
		return ClaudeUsageReport{}, ClaudeUsageErrorLoginExpired{}
	case ClaudeFoundDeferred:
		return ClaudeUsageReport{}, ClaudeUsageErrorRefresh{Value: "the login renewal waits for the daemon handoff"}
	case ClaudeFoundRefused:
		return ClaudeUsageReport{}, ClaudeUsageErrorRefreshRefused{Kind: found.Kind, Value: found.Kind.describe()}
	}
	// The login the owner returned is used as it is: if its token has expired
	// meanwhile, the endpoint's 401 or 403 says so, and the retry renews at
	// most once per probe.
	token, err := storedAccessToken(credentials)
	if err != nil {
		return ClaudeUsageReport{}, err
	}
	report, err := queryAPI(ctx, logger, httpClient, usageEndpoint, token, credentials)
	if _, expired := err.(ClaudeUsageErrorLoginExpired); expired && !exchanged && oauthHasRefreshToken(credentials) {
		return refreshAndRetry(ctx, logger, httpClient, usageEndpoint, home, environment, executor, &token, launcher)
	}
	return report, err
}

func queryAPI(ctx context.Context, logger *slog.Logger, httpClient *http.Client, usageEndpoint string, token string, credentials any) (ClaudeUsageReport, error) {
	endpoint, err := url.Parse(usageEndpoint)
	if err != nil {
		return ClaudeUsageReport{}, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	if endpoint.RawQuery != "" {
		endpoint.RawQuery += "&"
	}
	endpoint.RawQuery += "cedar_ember=1"
	payload, err := queryOauthJSON(ctx, httpClient, endpoint, token, usageTimeout, nil)
	if err != nil {
		return ClaudeUsageReport{}, err
	}
	report := parseAPIUsage(logger, payload)
	if report == nil {
		return ClaudeUsageReport{}, ClaudeUsageErrorParse{}
	}
	report.MonthlyPriceUsd = monthlyPriceUsd(credentials)
	if extra, ok := quotaJSONGet(payload, "extra_usage"); ok {
		if enabled, _ := quotaJSONGet(extra, "is_enabled"); enabled == true {
			accountIdentityHash, credits, err := queryPaidCredits(ctx, httpClient, usageEndpoint, token, extra)
			report.AccountIdentityHash = accountIdentityHash
			if err != nil {
				logger.Warn("Claude paid-credit balance unavailable", "error", quotaDisplay(err.Error()))
			} else {
				report.PaidCredits = &credits
			}
		}
	}
	return *report, nil
}

func queryOauthJSON(ctx context.Context, httpClient *http.Client, endpoint *url.URL, token string, timeout time.Duration, organization *string) (any, error) {
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	request.Header.Set("User-Agent", usageUserAgent)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	request.Header.Set("anthropic-version", "2023-06-01")
	if organization != nil {
		request.Header.Set("x-organization-uuid", *organization)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		if claudeIsTimeout(err) {
			return nil, ClaudeUsageErrorTimedOut{}
		}
		return nil, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, ClaudeUsageErrorLoginExpired{}
	case response.StatusCode == http.StatusTooManyRequests:
		limited := ClaudeUsageErrorRateLimited{}
		if retryAfter, ok := RetryAfterHeader(response.Header); ok {
			limited.RetryAfter = &retryAfter
		}
		return nil, limited
	case !quotaStatusSuccess(response.StatusCode):
		return nil, ClaudeUsageErrorQuery{Value: "HTTP " + quotaHTTPStatus(response.StatusCode)}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		if claudeIsTimeout(err) {
			return nil, ClaudeUsageErrorTimedOut{}
		}
		return nil, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	payload, err := jsonvalue.Parse(body)
	if err != nil {
		return nil, ClaudeUsageErrorQuery{Value: err.Error()}
	}
	return payload, nil
}

// claudeIsTimeout is reqwest's Error::is_timeout.
func claudeIsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// queryPaidCredits is the wallet balance plus the account identity from the
// profile answer. The identity is returned whenever the profile read
// succeeded, even if the wallet read failed afterwards.
func queryPaidCredits(ctx context.Context, httpClient *http.Client, usageEndpoint string, token string, extra any) (*string, wiretypes.PaidCredits, error) {
	invalid := ClaudeUsageErrorQuery{Value: "invalid paid-credit balance or spending cap"}
	endpoint, err := url.Parse(usageEndpoint)
	if err != nil {
		return nil, wiretypes.PaidCredits{}, invalid
	}
	endpoint.Path, endpoint.RawPath, endpoint.RawQuery, endpoint.ForceQuery = "/api/oauth/profile", "", "", false
	profile, err := queryOauthJSON(ctx, httpClient, endpoint, token, 5*time.Second, nil)
	if err != nil {
		return nil, wiretypes.PaidCredits{}, err
	}
	accountIdentityHash := accountIdentityHashAt(profile, core.HarnessKindClaude, "/account/uuid", "/organization/uuid", "/account/email")
	credits, err := func() (wiretypes.PaidCredits, error) {
		uuid, _ := quotaJSONPointer(profile, "/organization/uuid")
		organization, ok := uuid.(string)
		if !ok || organization == "" {
			return wiretypes.PaidCredits{}, invalid
		}
		endpoint.Path = "/api/oauth/organizations/" + organization + "/prepaid/credits"
		endpoint.RawPath = "/api/oauth/organizations/" + claudePathSegment(organization) + "/prepaid/credits"
		wallet, err := queryOauthJSON(ctx, httpClient, endpoint, token, 5*time.Second, &organization)
		if err != nil {
			return wiretypes.PaidCredits{}, err
		}
		amount, _ := quotaJSONGet(wallet, "amount")
		balance, ok := quotaJSONF64(amount)
		if !ok {
			return wiretypes.PaidCredits{}, invalid
		}
		limit, hasLimit := quotaJSONGet(extra, "monthly_limit")
		switch {
		case hasLimit && limit != nil:
			cap, ok := quotaJSONF64(limit)
			if !ok {
				return wiretypes.PaidCredits{}, invalid
			}
			spent, _ := quotaJSONGet(extra, "used_credits")
			used, ok := quotaJSONF64(spent)
			if !ok {
				return wiretypes.PaidCredits{}, invalid
			}
			balance = min(balance, cap-used)
		case !hasLimit:
			return wiretypes.PaidCredits{}, invalid
		}
		spend, spendOK := quotaJSONGetString(extra, "currency")
		funds, fundsOK := quotaJSONGetString(wallet, "currency")
		if spendOK && fundsOK && core.ASCIILowercase(spend) != core.ASCIILowercase(funds) {
			return wiretypes.PaidCredits{}, ClaudeUsageErrorQuery{Value: "paid-credit currencies disagree"}
		}
		credits := wiretypes.NewPaidCreditsLimited(balance)
		if credits == nil {
			return wiretypes.PaidCredits{}, invalid
		}
		return *credits, nil
	}()
	return accountIdentityHash, credits, err
}

// claudePathSegment percent-encodes one path segment as the url crate's
// `path_segments_mut().push` does for an http URL.
func claudePathSegment(segment string) string {
	var out strings.Builder
	for _, b := range []byte(segment) {
		if b < 0x20 || b >= 0x7F || strings.IndexByte(" \"#<>?`{}/%\\", b) >= 0 {
			fmt.Fprintf(&out, "%%%02X", b)
		} else {
			out.WriteByte(b)
		}
	}
	return out.String()
}

func refreshAndRetry(ctx context.Context, logger *slog.Logger, httpClient *http.Client, usageEndpoint string, home string, environment map[string]string, executor core.CommandExecutor, rejectedToken *string, launcher ClaudeLauncher) (ClaudeUsageReport, error) {
	// The usage query renews through the same owner as the daemon's scheduled
	// check: one function per login slot may spend this refresh token.
	found, err := renewLogin(
		ctx,
		LoginSourceFile{Home: home},
		ClaudeReasonUsage{RejectedToken: rejectedToken},
		core.EpochMillis(),
		environment,
		executor,
		launcher,
		core.UpgradeGate(),
	)
	if err != nil {
		return ClaudeUsageReport{}, err
	}
	var credentials any
	switch found := found.(type) {
	case ClaudeFoundRenewed:
		credentials = found.Credentials
	case ClaudeFoundCurrent:
		// Not due after all: another process replaced the login first.
		credentials = found.Credentials
	case ClaudeFoundNotSignedIn:
		return ClaudeUsageReport{}, ClaudeUsageErrorNotSignedIn{}
	case ClaudeFoundNotRefreshable, ClaudeFoundExpired:
		return ClaudeUsageReport{}, ClaudeUsageErrorRefresh{Value: "the login has no refresh token to renew"}
	case ClaudeFoundDeferred:
		return ClaudeUsageReport{}, ClaudeUsageErrorRefresh{Value: "the login renewal waits for the daemon handoff"}
	case ClaudeFoundRefused:
		return ClaudeUsageReport{}, ClaudeUsageErrorRefreshRefused{Kind: found.Kind, Value: found.Kind.describe()}
	}
	token, err := storedAccessToken(credentials)
	if err != nil {
		return ClaudeUsageReport{}, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	return queryAPI(ctx, logger, httpClient, usageEndpoint, token, credentials)
}

// GrantRefreshLead: Claude access tokens last 8 hours (observed: `expiresAt`
// is the issue time plus 8 h). The daemon refreshes when less than half of
// that remains, which leaves every session copy, none of which can refresh,
// 4 hours of valid token while no daemon runs (#1490).
const GrantRefreshLead = core.ClaudeGrantRefreshLead

// GrantDueAt is when a login expiring at expiresAtMs is due for renewal.
func GrantDueAt(expiresAtMs int64) int64 {
	dueAt, ok := core.RefreshDueAt(claudeRefreshRule(), &core.GrantFacts{
		Refreshable:   true,
		ExpiresAtMs:   &expiresAtMs,
		Refusal:       core.RefreshRefusalNone,
		AccessPresent: true,
	})
	if !ok {
		return math.MaxInt64
	}
	return dueAt
}

func claudeRefreshRule() core.RefreshRule {
	rule, ok := core.HarnessKindClaude.RefreshRule()
	if !ok {
		panic("Claude logins are refreshed ahead of expiry")
	}
	return rule
}

// GrantRefresh is what RefreshGrantIfDue found.
//
//sumtype:decl
type GrantRefresh interface {
	isGrantRefresh()
}

// GrantRefreshNotRefreshable: nothing to refresh: no login here, or it
// carries no refresh token.
type GrantRefreshNotRefreshable struct{}

// GrantRefreshCurrent: enough lifetime remains. The login becomes due at
// this epoch time.
type GrantRefreshCurrent struct{ DueAtMs int64 }

// GrantRefreshDeferred: due, but a daemon handoff is waiting. The renewal
// did not start; the next daemon decides again from the file.
type GrantRefreshDeferred struct{}

// GrantRefreshRefused: the provider refused this login's refresh token, now
// or on an earlier check. It is not sent again until the stored login
// changes.
type GrantRefreshRefused struct{ Kind RefusalKind }

// GrantRefreshRenewed: the login was renewed, by this call or by another
// daemon that held the native lock first. ExpiresAtMs is the new expiry.
type GrantRefreshRenewed struct {
	ByThisCall  bool
	ExpiresAtMs *int64
}

func (GrantRefreshNotRefreshable) isGrantRefresh() {}
func (GrantRefreshCurrent) isGrantRefresh()        {}
func (GrantRefreshDeferred) isGrantRefresh()       {}
func (GrantRefreshRefused) isGrantRefresh()        {}
func (GrantRefreshRenewed) isGrantRefresh()        {}

type GrantRefreshTrigger struct {
	NowMs int64
	// RejectedLogins is the identity of the access token used by the
	// authentication-failed turn.
	RejectedLogins map[string]struct{}
}

// RefreshGrantIfDue renews the profile's login when refused or when less
// than GrantRefreshLead remains, under the native locks with a reread, so
// only one of several daemons sharing the home exchanges the refresh token.
// This is the grant's only refresher: copies handed to harnesses carry no
// refresh token. The decision does not consult the usage API's rate-limit
// hold, which covers usage requests only.
func RefreshGrantIfDue(ctx context.Context, source LoginSource, environment map[string]string, executor core.CommandExecutor, launcher ClaudeLauncher, gate *core.Gate, trigger GrantRefreshTrigger) (GrantRefresh, error) {
	found, err := renewLogin(
		ctx,
		source,
		ClaudeReasonScheduled{RejectedLogins: trigger.RejectedLogins},
		trigger.NowMs,
		environment,
		executor,
		launcher,
		gate,
	)
	if err != nil {
		return nil, err
	}
	switch found := found.(type) {
	case ClaudeFoundNotSignedIn, ClaudeFoundNotRefreshable, ClaudeFoundExpired:
		return GrantRefreshNotRefreshable{}, nil
	case ClaudeFoundCurrent:
		return GrantRefreshCurrent{DueAtMs: found.DueAtMs}, nil
	case ClaudeFoundDeferred:
		return GrantRefreshDeferred{}, nil
	case ClaudeFoundRefused:
		return GrantRefreshRefused{Kind: found.Kind}, nil
	case ClaudeFoundRenewed:
		var expiresAt *int64
		if oauth, ok := quotaJSONGet(found.Credentials, "claudeAiOauth"); ok {
			if expires, ok := oauthExpiresAt(oauth); ok {
				expiresAt = &expires
			}
		}
		return GrantRefreshRenewed{ByThisCall: found.ByThisCall, ExpiresAtMs: expiresAt}, nil
	}
	panic(fmt.Sprintf("unclassified renewal result %T", found))
}

// ClaudeRenewReason is why a renewal is asked for: it sets the rule and the
// evidence of refusal.
//
//sumtype:decl
type ClaudeRenewReason interface {
	isClaudeRenewReason()
}

// ClaudeReasonScheduled is the daemon's scheduled check: due ahead of
// expiry, or when a session's turn was refused on this login.
type ClaudeReasonScheduled struct {
	RejectedLogins map[string]struct{}
}

// ClaudeReasonUsage: a usage request found the login expired or refused.
type ClaudeReasonUsage struct {
	RejectedToken *string
}

func (ClaudeReasonScheduled) isClaudeRenewReason() {}
func (ClaudeReasonUsage) isClaudeRenewReason()     {}

// ClaudeFound is what the renewal owner found.
//
//sumtype:decl
type ClaudeFound interface {
	isClaudeFound()
}

// ClaudeFoundNotSignedIn: the login is confirmed missing: a sign-out, which
// ends the slot's refusal record.
type ClaudeFoundNotSignedIn struct{}

// ClaudeFoundNotRefreshable: this process cannot renew the login (no refresh
// token, or no expiry to go by) and its access token has not expired. It is
// the login as the owner read it.
type ClaudeFoundNotRefreshable struct{ Credentials any }

// ClaudeFoundExpired: the login holds no refresh token and its access token
// has expired, by the one expiry rule (oauthAccessToken): nothing can renew
// it, and it is no use to ask the endpoint.
type ClaudeFoundExpired struct{}

type ClaudeFoundCurrent struct {
	DueAtMs     int64
	Credentials any
}

type ClaudeFoundDeferred struct{}

type ClaudeFoundRenewed struct {
	ByThisCall  bool
	Credentials any
}

type ClaudeFoundRefused struct{ Kind RefusalKind }

func (ClaudeFoundNotSignedIn) isClaudeFound()    {}
func (ClaudeFoundNotRefreshable) isClaudeFound() {}
func (ClaudeFoundExpired) isClaudeFound()        {}
func (ClaudeFoundCurrent) isClaudeFound()        {}
func (ClaudeFoundDeferred) isClaudeFound()       {}
func (ClaudeFoundRenewed) isClaudeFound()        {}
func (ClaudeFoundRefused) isClaudeFound()        {}

// RefusalKind is how the provider refused a refresh token: RefusalKindHTTP
// or RefusalKindSignInPolicy. Variants are comparable values.
//
//sumtype:decl
type RefusalKind interface {
	isRefusalKind()
	// describe is what the usage error and the log say, without anything the
	// provider sent.
	describe() string
}

// RefusalKindHTTP: the token exchange answered this HTTP status: 400, 401 or
// 403. The status alone does not say why (a spent or revoked grant, and a
// rejected client ID, answer alike).
type RefusalKindHTTP struct{ Status uint16 }

// RefusalKindSignInPolicy: the exchange succeeded and the organization's
// sign-in policy refused the new login, which consumed the refresh token.
type RefusalKindSignInPolicy struct{}

func (RefusalKindHTTP) isRefusalKind()         {}
func (RefusalKindSignInPolicy) isRefusalKind() {}

func (k RefusalKindHTTP) describe() string {
	switch k.Status {
	case 400:
		return "the provider refused the refresh token (HTTP 400)"
	case 401:
		return "the provider refused the refresh token (HTTP 401)"
	}
	return "the provider refused the refresh token (HTTP 403)"
}

func (RefusalKindSignInPolicy) describe() string {
	return "the provider's sign-in policy refused the renewed login, which consumed the refresh token"
}

// claudeSlot is a login slot: who may renew it, and the one record of it. The
// record is the refresh token the provider refused, and how; it lives in this
// process's memory, so a restarted daemon (an upgrade that fixed a client ID,
// say) tries once more and records it again.
type claudeSlot struct {
	// owner is held by whoever is renewing. The hold moves into the
	// goroutine that runs `claude auth login`, so the renewal outlives a
	// caller that is cancelled, and its outcome is recorded before the slot
	// is free.
	owner  chan struct{}
	mutex  sync.Mutex
	record claudeRecord
}

// claudeRecord is the refusal record, with a version that grows on every
// change. A reader that observes the stored login snapshots the version first
// and may change the record afterwards only if the version is still the one
// it saw: an observation that another change overtook (a refusal recorded
// for a newer login while this read was in flight) cannot change the record.
// The lock is held for the snapshot and the compare-and-change, never across
// a read of the login.
type claudeRecord struct {
	refused *claudeRefusal
	version uint64
}

type claudeRefusal struct {
	fingerprint uint64
	kind        RefusalKind
}

func newClaudeSlot() *claudeSlot {
	return &claudeSlot{owner: make(chan struct{}, 1)}
}

// lockOwner takes the slot's renewal hold; the returned function gives it up.
func (s *claudeSlot) lockOwner(ctx context.Context) (func(), error) {
	select {
	case s.owner <- struct{}{}:
		return func() { <-s.owner }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *claudeSlot) version() uint64 {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.record.version
}

// refused is the refusal as it stands now: the token and how it was refused,
// read together so an answer built from it agrees with itself.
func (s *claudeSlot) refused() *claudeRefusal {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.record.refused == nil {
		return nil
	}
	refused := *s.record.refused
	return &refused
}

// setRefused sets the record, whatever it was: for the exchange's own outcome
// and for tests. Every change bumps the version.
func (s *claudeSlot) setRefused(refused *claudeRefusal) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.record.refused = refused
	s.record.version++
}

// endRecordOnSignOut: a login confirmed missing ends the record, if nothing
// changed it since seen, the version before the read.
func (s *claudeSlot) endRecordOnSignOut(seen uint64) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.record.version == seen && s.record.refused != nil {
		s.record.refused = nil
		s.record.version++
	}
}

// endRecordIfLoginChanged: a changed login is not the one that was refused:
// the record ends, if nothing changed it since seen, the version before the
// read.
func (s *claudeSlot) endRecordIfLoginChanged(seen uint64, current *uint64) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.record.version == seen && s.record.refused != nil &&
		(current == nil || *current != s.record.refused.fingerprint) {
		s.record.refused = nil
		s.record.version++
	}
}

// recordOutcome is what the exchange left: a refusal is recorded against the
// token that was spent, a success ends the record, and a failure that is not
// a refusal (a network error, a server error) leaves it as it was.
func (s *claudeSlot) recordOutcome(output core.CommandOutput, executeErr error, spent *uint64) {
	if executeErr != nil {
		return
	}
	switch err := refreshOutcome(output).(type) {
	case nil:
		s.setRefused(nil)
	case ClaudeUsageErrorRefreshRefused:
		if spent != nil {
			s.setRefused(&claudeRefusal{fingerprint: *spent, kind: err.Kind})
		} else {
			s.setRefused(nil)
		}
	default:
	}
}

var (
	claudeSlotsMutex sync.Mutex
	claudeSlots      = map[string]*claudeSlot{}
)

// slotRecord is the slot's record, keyed by the canonical directory of its
// credential file, the one LockSlot names: two profile ids on one home share
// it. Holding its lock is holding the slot's renewal: the daemon has one
// place that can spend a Claude refresh token, whichever path asked.
func slotRecord(source LoginSource) *claudeSlot {
	directory := filepath.Dir(source.marker())
	canonical, err := core.EvalSymlinks(directory)
	if err != nil {
		canonical = directory
	}
	key := canonical
	if spec, err := core.LockSlot(core.HarnessKindClaude, canonical); err == nil {
		key = spec.Home
	}
	claudeSlotsMutex.Lock()
	defer claudeSlotsMutex.Unlock()
	slot, ok := claudeSlots[key]
	if !ok {
		slot = newClaudeSlot()
		claudeSlots[key] = slot
	}
	return slot
}

// renewLogin is the slot's only renewer: finds the slot, then renewSlot does
// the work.
func renewLogin(ctx context.Context, source LoginSource, reason ClaudeRenewReason, nowMs int64, environment map[string]string, executor core.CommandExecutor, launcher ClaudeLauncher, gate *core.Gate) (ClaudeFound, error) {
	// nowMs was sampled by the caller just before this call: the time since
	// is counted from here, so a wait for the slot is counted too.
	started := time.Now()
	slot := slotRecord(source)
	return renewSlot(ctx, slot, source, reason, claudeClock{nowMs: nowMs, started: started}, environment, executor, launcher, gate)
}

// claudeClock is the caller's reading of the clock, and how long ago it was
// taken.
type claudeClock struct {
	nowMs   int64
	started time.Time
}

// now is the time by the caller's clock plus the time since it was read.
func (c claudeClock) now() int64 {
	return core.SaturatingAddInt64(c.nowMs, time.Since(c.started).Milliseconds())
}

// renewSlot is the one owner of exchange decisions: all callers, the
// scheduled check and the usage query, go through here. It reads the stored
// login and decides with no exclusive hold; only a verdict that needs an
// exchange (due, and not refused) takes the slot, then the native locks,
// rereads, decides again under them, exchanges, and records the outcome. A
// read that needs no exchange does not wait for a renewal that is running: a
// probe that finds a valid access token uses it, which is as good as it was
// when that renewal began.
func renewSlot(ctx context.Context, slot *claudeSlot, source LoginSource, reason ClaudeRenewReason, clock claudeClock, environment map[string]string, executor core.CommandExecutor, launcher ClaudeLauncher, gate *core.Gate) (ClaudeFound, error) {
	var rule core.RefreshRule
	switch reason.(type) {
	case ClaudeReasonScheduled:
		rule = claudeRefreshRule()
	case ClaudeReasonUsage:
		rule = core.RefreshRuleAtExpiry
	}
	// Whether this process could spend the login, and when it is due. A
	// refresh token the login lacks, or (for the scheduled check) an expiry it
	// does not name, leaves nothing to renew.
	facts := func(credentials any, atMs int64, refused *uint64) core.GrantFacts {
		var expiresAt *int64
		if oauth, ok := quotaJSONGet(credentials, "claudeAiOauth"); ok {
			if expires, ok := oauthExpiresAt(oauth); ok {
				expiresAt = &expires
			}
		}
		token, tokenErr := oauthAccessToken(credentials, atMs)
		accessRefused := false
		usage := false
		switch reason := reason.(type) {
		case ClaudeReasonScheduled:
			if tokenErr == nil {
				_, accessRefused = reason.RejectedLogins[core.CredentialFingerprint([]byte(token))]
			}
		case ClaudeReasonUsage:
			usage = true
			accessRefused = tokenErr != nil || (reason.RejectedToken != nil && *reason.RejectedToken == token)
		}
		refusal := core.RefreshRefusalNone
		if accessRefused {
			refusal = core.RefreshRefusalRefused
		}
		access, _ := quotaJSONPointer(credentials, "/claudeAiOauth/accessToken")
		accessText, _ := access.(string)
		return core.GrantFacts{
			Refreshable:        oauthHasRefreshToken(credentials) && (expiresAt != nil || usage),
			ExpiresAtMs:        expiresAt,
			Refusal:            refusal,
			AccessPresent:      accessText != "",
			RefreshFingerprint: exchangeFingerprint(credentials),
			RefusedFingerprint: refused,
		}
	}
	refusalFingerprint := func(record *claudeRefusal) *uint64 {
		if record == nil {
			return nil
		}
		return &record.fingerprint
	}
	refusalKind := func(record *claudeRefusal) RefusalKind {
		if record == nil {
			return RefusalKindHTTP{Status: 0}
		}
		return record.kind
	}
	// The record's own short lock covers its changes; the exclusive hold is
	// for exchanging. The version is taken before the read: what this read saw
	// may change the record only if nothing else has since. A login confirmed
	// missing is a sign-out: the record of its refusal ends with it. A read
	// that merely failed keeps the record, because the refused token may still
	// be stored.
	seen := slot.version()
	credentials, present, err := source.readStored(ctx)
	if err != nil {
		return nil, err
	}
	if !present {
		slot.endRecordOnSignOut(seen)
		return ClaudeFoundNotSignedIn{}, nil
	}
	// Every decision is judged at the moment of the read it uses, after any
	// wait for the slot and for the locks.
	firstMs := clock.now()
	slot.endRecordIfLoginChanged(seen, facts(credentials, firstMs, nil).RefreshFingerprint)
	// One read of the record serves the decision and the answer built from it.
	record := slot.refused()
	first := facts(credentials, firstMs, refusalFingerprint(record))
	switch decision := core.RefreshDecisionOf(rule, &first, firstMs, core.RefreshAdmissionOpen, nil).(type) {
	case core.RefreshDecisionWait:
		if decision.DueAtMs == nil {
			return unrenewable(credentials, firstMs), nil
		}
		return ClaudeFoundCurrent{DueAtMs: *decision.DueAtMs, Credentials: credentials}, nil
	case core.RefreshDecisionRefused:
		return ClaudeFoundRefused{Kind: refusalKind(record)}, nil
	case core.RefreshDecisionReuse:
		// A usage request takes a login it can use as it finds it.
		return ClaudeFoundRenewed{ByThisCall: false, Credentials: credentials}, nil
	case core.RefreshDecisionLock:
	case core.RefreshDecisionDefer, core.RefreshDecisionExchange:
		return nil, ClaudeUsageErrorRefresh{Value: "the renewal decision skipped the lock"}
	}
	// An exchange is needed: now the exclusive hold, for the rest of the step.
	releaseOwner, err := slot.lockOwner(ctx)
	if err != nil {
		return nil, err
	}
	held := &renewal{ownership: releaseOwner}
	defer held.release()
	// Find a runnable `claude` first: with none, say so on every attempt
	// rather than strip copies nothing can renew.
	program, err := launcher.locate(ctx, environment)
	if err != nil {
		return nil, err
	}
	held.program = program
	// Admission covers the exchange only, from here until the new login is
	// persisted (it moves into the exchange with the locks). A waiting handoff
	// is not delayed by a renewal that has not begun.
	admission, err := admitRenewal(gate)
	if err != nil {
		slog.Debug("deferring the Claude login renewal until after the daemon handoff", "error", quotaDisplay(err.Error()))
		// The gate refused: the decision names the deferral.
		switch core.RefreshDecisionOf(rule, &first, clock.now(), core.RefreshAdmissionDraining, nil).(type) {
		case core.RefreshDecisionDefer:
			return ClaudeFoundDeferred{}, nil
		default:
			return nil, err
		}
	}
	handedOff := false
	defer func() {
		if !handedOff {
			admission.Release()
		}
	}()
	locks, err := source.lock(ctx)
	if err != nil {
		return nil, err
	}
	held.locks = locks
	seen = slot.version()
	active, present, err := source.readStored(ctx)
	if err != nil {
		return nil, err
	}
	if !present {
		// Signed out while this check waited for the lock.
		slot.endRecordOnSignOut(seen)
		return ClaudeFoundNotSignedIn{}, nil
	}
	// The waits for the slot and for the lock took time: the reread login is
	// judged at the moment it was read, not at the moment the check began, and
	// a renewal that held the slot meanwhile may have changed it.
	lockedMs := clock.now()
	slot.endRecordIfLoginChanged(seen, facts(active, lockedMs, nil).RefreshFingerprint)
	record = slot.refused()
	locked := facts(active, lockedMs, refusalFingerprint(record))
	switch core.RefreshDecisionOf(rule, &first, lockedMs, core.RefreshAdmissionOpen, &locked).(type) {
	case core.RefreshDecisionWait:
		return unrenewable(active, lockedMs), nil
	case core.RefreshDecisionReuse:
		// Another daemon or Claude Code renewed it while this one waited.
		return ClaudeFoundRenewed{ByThisCall: false, Credentials: active}, nil
	case core.RefreshDecisionRefused:
		return ClaudeFoundRefused{Kind: refusalKind(record)}, nil
	case core.RefreshDecisionExchange:
	case core.RefreshDecisionLock, core.RefreshDecisionDefer:
		return nil, ClaudeUsageErrorRefresh{Value: "the renewal decision did not follow the lock"}
	}
	spent := locked.RefreshFingerprint
	// The slot and the native locks move into the renewal goroutine, which
	// keeps them through the reread and the outcome; admission goes to the
	// exchange subprocess alone and ends when it is reaped.
	held.slot = slot
	held.spent = spent
	handedOff = true
	credentials, err = renewLocked(ctx, active, source, environment, executor, held.take(), admission)
	switch err := err.(type) {
	case nil:
		return ClaudeFoundRenewed{ByThisCall: true, Credentials: credentials}, nil
	case ClaudeUsageErrorRefreshRefused:
		// The provider refused the token; the exchange already recorded it.
		if spent != nil {
			slog.Warn("the provider refused the Claude refresh token; it is not sent again until the login changes", "error", quotaDisplay(err.Value))
			return ClaudeFoundRefused{Kind: err.Kind}, nil
		}
		return nil, err
	default:
		return nil, err
	}
}

// LoginSource is where the login a renewal works on is kept, and how Claude
// Code is told to find it. Built from core.HarnessKind.LoginStore.
//
//sumtype:decl
type LoginSource interface {
	isLoginSource()
	// marker is the credential file whose directory names the slot and
	// carries its locks.
	marker() string
	// lock takes the native refresh locks every writer of this login takes.
	lock(ctx context.Context) (*core.CredentialWriteGuard, error)
	// readStored is the login as it is stored, told apart from a login that
	// could not be read: present is false only when it is confirmed missing
	// (no credential file, or no Keychain item), which is a sign-out. A read
	// that failed, an unreadable Keychain or a document that does not parse
	// is an error: the stored login may be there still. A Keychain that cannot
	// be read is never "not signed in" either: a renewal spends the refresh
	// token, and one started on a login that merely could not be read would
	// lose the grant.
	readStored(ctx context.Context) (credentials any, present bool, err error)
	// configureEnvironment sets the variables `claude auth login` needs to
	// find this login.
	configureEnvironment(environment map[string]string)
	// confineCommand points a Keychain renewal at the item the daemon reads
	// and writes. An inherited `CLAUDE_CONFIG_DIR` would rename the item, and
	// a `USER` from the profile's environment would change its account
	// (Claude Code names the account after `USER`): either way the renewed
	// login would land where nothing reads it, after the old refresh token
	// was spent.
	confineCommand(command *core.CommandSpec)
}

// LoginSourceFile is `<home>/.credentials.json`, with `CLAUDE_CONFIG_DIR`
// pointing at Home.
type LoginSourceFile struct{ Home string }

// LoginSourceKeychain is the macOS Keychain item every profile shares.
// `claude auth login` must run with `CLAUDE_CONFIG_DIR` unset, which is the
// only way it writes that item. LockMarker is the credential file under
// `~/.claude` whose directory carries the locks Claude Code itself takes;
// Security reads the item.
type LoginSourceKeychain struct {
	LockMarker string
	Security   core.CommandExecutor
}

func (LoginSourceFile) isLoginSource()     {}
func (LoginSourceKeychain) isLoginSource() {}

// LoginSourceOfProfile is where the Claude profile at home keeps its login on
// this host, for the scheduled renewal. A Keychain login names its slot by
// the credential file under `~/.claude`, whatever profile asked.
func LoginSourceOfProfile(home string) (LoginSource, error) {
	store := core.HarnessKindClaude.LoginStore(core.HarnessHostCurrent(), home)
	switch store := store.(type) {
	case core.HarnessLoginStoreMacKeychain:
		marker, err := store.LockMarker()
		if err != nil {
			return nil, ClaudeUsageErrorRefresh{Value: fmt.Sprintf("could not find where Claude Code locks the Keychain login: %s", err)}
		}
		// `security` can wait on a Keychain prompt; the same bound as the
		// other host lookups. A login exchange runs under no deadline.
		return LoginSourceKeychain{
			LockMarker: marker,
			Security:   core.NewBoundedProcessExecutor(KeychainReadTimeout),
		}, nil
	case core.HarnessLoginStoreFile:
		return LoginSourceFile{Home: home}, nil
	}
	panic(fmt.Sprintf("unclassified login store %T", store))
}

func (s LoginSourceFile) marker() string { return filepath.Join(s.Home, ".credentials.json") }

func (s LoginSourceKeychain) marker() string { return s.LockMarker }

func (s LoginSourceFile) lock(ctx context.Context) (*core.CredentialWriteGuard, error) {
	return claudeLock(ctx, s.marker())
}

func (s LoginSourceKeychain) lock(ctx context.Context) (*core.CredentialWriteGuard, error) {
	return claudeLock(ctx, s.marker())
}

func claudeLock(ctx context.Context, marker string) (*core.CredentialWriteGuard, error) {
	guard, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindClaude, marker)
	if err != nil {
		return nil, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	return guard, nil
}

func claudeStoredLoginNotJSON() error {
	return ClaudeUsageErrorRefresh{Value: "the stored Claude login is not valid JSON"}
}

func (s LoginSourceFile) readStored(ctx context.Context) (any, bool, error) {
	bytes, err := os.ReadFile(s.marker())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, ClaudeUsageErrorRefresh{Value: fmt.Sprintf("could not read the stored Claude login: %s", claudeIOErrorKind(err))}
	}
	credentials, err := jsonvalue.Parse(bytes)
	if err != nil {
		return nil, false, claudeStoredLoginNotJSON()
	}
	return credentials, true, nil
}

// claudeIOErrorKind names a read failure as Rust's io::ErrorKind Debug form
// does, for the kinds a credential file read meets.
func claudeIOErrorKind(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "PermissionDenied"
	case errors.Is(err, fs.ErrNotExist):
		return "NotFound"
	case errors.Is(err, syscall.EISDIR):
		return "IsADirectory"
	}
	return "Other"
}

func (s LoginSourceKeychain) readStored(ctx context.Context) (any, bool, error) {
	login, err := ReadClaudeKeychainLogin(s.Security)
	if err != nil {
		return nil, false, ClaudeUsageErrorRefresh{Value: err.Error()}
	}
	switch login := login.(type) {
	case KeychainLoginMissing:
		return nil, false, nil
	case KeychainLoginUnreadable:
		return nil, false, ClaudeUsageErrorRefresh{Value: fmt.Sprintf(
			"the macOS Keychain could not be read (security exited with status %d); unlock it and the renewal will be retried",
			login.Status,
		)}
	case KeychainLoginPresent:
		credentials, err := jsonvalue.Parse(login.Login)
		if err != nil {
			return nil, false, claudeStoredLoginNotJSON()
		}
		return credentials, true, nil
	}
	return nil, false, ClaudeUsageErrorRefresh{Value: fmt.Sprintf("unknown Keychain login %T", login)}
}

// readClaudeLogin is the login as it is now; a login that is not there is "not
// signed in".
func readClaudeLogin(ctx context.Context, source LoginSource) (any, error) {
	credentials, present, err := source.readStored(ctx)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, ClaudeUsageErrorNotSignedIn{}
	}
	return credentials, nil
}

func (s LoginSourceFile) configureEnvironment(environment map[string]string) {
	core.SetEnvironmentForTarget(environment, "CLAUDE_CONFIG_DIR", s.Home, core.ThisMachineOS())
}

func (LoginSourceKeychain) configureEnvironment(environment map[string]string) {
	delete(environment, "CLAUDE_CONFIG_DIR")
}

func (LoginSourceFile) confineCommand(*core.CommandSpec) {}

func (LoginSourceKeychain) confineCommand(command *core.CommandSpec) {
	delete(command.Env, "CLAUDE_CONFIG_DIR")
	command.EnvRemove = append(command.EnvRemove, "CLAUDE_CONFIG_DIR")
	command.EnvRemove = slices.DeleteFunc(command.EnvRemove, func(name string) bool { return name == "USER" })
	if command.Env == nil {
		command.Env = map[string]string{}
	}
	command.Env["USER"] = ClaudeKeychainAccount()
}

// claudeExchangeRequest is what `claude auth login` is sent for a stored
// login, in the form the command receives it. One function builds it, for the
// command and for the fingerprint, so the two cannot disagree.
type claudeExchangeRequest struct {
	refreshToken string
	// scopes are joined as the command takes them.
	scopes string
	// clientID: an empty client ID selects Claude's default and overrides an
	// ambient ID belonging to another account's automation; an omitted one is
	// the same value.
	clientID string
}

func exchangeRequestOf(credentials any) (claudeExchangeRequest, error) {
	oauth := quotaJSONIndex(credentials, "claudeAiOauth")
	refresh, ok := quotaJSONIndex(oauth, "refreshToken").(string)
	if !ok || refresh == "" {
		return claudeExchangeRequest{}, ClaudeUsageErrorRefresh{Value: "stored refresh token is missing"}
	}
	var scopes []string
	if items, ok := quotaJSONIndex(oauth, "scopes").([]any); ok && len(items) != 0 {
		for _, item := range items {
			scope, ok := item.(string)
			if !ok || scope == "" {
				scopes = nil
				break
			}
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		return claudeExchangeRequest{}, ClaudeUsageErrorRefresh{Value: "stored OAuth scopes are missing or invalid"}
	}
	clientID, _ := quotaJSONIndex(oauth, "clientId").(string)
	return claudeExchangeRequest{refreshToken: refresh, scopes: strings.Join(scopes, " "), clientID: clientID}, nil
}

// environment is the variables the command carries the request in.
func (r claudeExchangeRequest) environment() [3][2]string {
	return [3][2]string{
		{"CLAUDE_CODE_OAUTH_REFRESH_TOKEN", r.refreshToken},
		{"CLAUDE_CODE_OAUTH_SCOPES", r.scopes},
		{"CLAUDE_CODE_OAUTH_CLIENT_ID", r.clientID},
	}
}

// fingerprint is what the slot's refusal record is keyed on, so "the stored
// login changed" covers any change that alters what the exchange sends (a
// corrected `clientId` with the same token) and nothing that does not.
func (r claudeExchangeRequest) fingerprint() uint64 {
	var lines []string
	for _, entry := range r.environment() {
		lines = append(lines, entry[0]+"="+entry[1])
	}
	return core.RefreshTokenFingerprint(strings.Join(lines, "\x00"))
}

func exchangeFingerprint(credentials any) *uint64 {
	request, err := exchangeRequestOf(credentials)
	if err != nil {
		return nil
	}
	fingerprint := request.fingerprint()
	return &fingerprint
}

// unrenewable is the owner's answer for a login nothing can renew: expired,
// or not.
func unrenewable(credentials any, atMs int64) ClaudeFound {
	if oauthHasRefreshToken(credentials) {
		return ClaudeFoundNotRefreshable{Credentials: credentials}
	}
	if _, err := oauthAccessToken(credentials, atMs); err != nil {
		if _, expired := err.(ClaudeUsageErrorLoginExpired); expired {
			return ClaudeFoundExpired{}
		}
	}
	return ClaudeFoundNotRefreshable{Credentials: credentials}
}

// renewal is what one login renewal holds from before its first lock until
// its result is fixed: the native locks, the slot's ownership and the
// installation of the `claude` it runs. The handoff admission is not here: it
// covers only the exchange subprocess (runClaudeRefresh). release gives all
// up (Rust's Drop); take hands them to a new owner.
type renewal struct {
	locks *core.CredentialWriteGuard
	// ownership is the slot's hold, released last: after the outcome is
	// recorded.
	ownership func()
	slot      *claudeSlot
	// spent is the fingerprint of the refresh token the exchange spends.
	spent   *uint64
	program claudeProgram
}

func (r *renewal) release() {
	if r.locks != nil {
		r.locks.Release()
		r.locks = nil
	}
	r.program.release()
	r.program = claudeProgram{}
	if r.ownership != nil {
		r.ownership()
		r.ownership = nil
	}
}

// take moves what r holds into a new renewal, leaving r holding nothing.
func (r *renewal) take() *renewal {
	moved := *r
	*r = renewal{}
	return &moved
}

// renewLocked runs `claude auth login` with the stored refresh token and
// returns the credentials it left, failing when the access token did not
// change.
//
// Deciding (done by the caller), exchanging, rereading the stored login and
// recording the outcome are one serialized step: a goroutine that owns the
// slot, the native locks and the admission through all of them, and lets go
// only after the result is fixed, so the value returned is always the reread
// made under the lock, never a read after it was released. That goroutine
// also runs to its end if the caller is cancelled.
func renewLocked(ctx context.Context, active any, source LoginSource, environment map[string]string, executor core.CommandExecutor, held *renewal, admission *core.UpgradeWork) (any, error) {
	type renewed struct {
		credentials any
		err         error
	}
	done := make(chan renewed, 1)
	go func() {
		var result renewed
		func() {
			defer func() {
				if failure := async.CapturePanic(recover()); failure != nil {
					slog.Error("Claude login renewal panicked", "panic", failure.Error(), "stack", failure.Stack)
					result = renewed{err: ClaudeUsageErrorRefresh{Value: fmt.Sprintf("worker failed: %v", failure)}}
				}
			}()
			credentials, err := renewUnderLock(context.WithoutCancel(ctx), active, source, environment, executor, held, admission)
			result = renewed{credentials: credentials, err: err}
		}()
		done <- result
	}()
	select {
	case result := <-done:
		return result.credentials, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func renewUnderLock(ctx context.Context, active any, source LoginSource, environment map[string]string, executor core.CommandExecutor, held *renewal, admission *core.UpgradeWork) (any, error) {
	defer held.release()
	var before *string
	if token, ok := quotaJSONPointer(active, "/claudeAiOauth/accessToken"); ok {
		if text, ok := token.(string); ok {
			before = &text
		}
	}
	environment = maps.Clone(environment)
	if environment == nil {
		environment = map[string]string{}
	}
	source.configureEnvironment(environment)
	refreshErr := runClaudeRefresh(active, source, environment, executor, held, admission)
	// Still holding the slot and the locks: what the exchange produced is read
	// before anything else can replace it.
	return judgeRenewedLogin(ctx, source, before, refreshErr)
}

// judgeRenewedLogin is what the stored login says about the exchange that
// just ran.
func judgeRenewedLogin(ctx context.Context, source LoginSource, before *string, refreshErr error) (any, error) {
	credentials, err := readClaudeLogin(ctx, source)
	if err != nil {
		if refreshErr != nil {
			return nil, refreshErr
		}
		return nil, err
	}
	token, err := oauthAccessToken(credentials, core.EpochMillis())
	if err != nil {
		if refreshErr != nil {
			return nil, refreshErr
		}
		return nil, ClaudeUsageErrorRefresh{Value: fmt.Sprintf("Claude auth login left no usable access token: %s", err)}
	}
	if !core.ExchangeRenewed(before, token) {
		if refreshErr != nil {
			return nil, refreshErr
		}
		return nil, ClaudeUsageErrorRefresh{Value: "Claude auth login did not renew the access token"}
	}
	return credentials, nil
}

// runClaudeUsage reads Claude's quota, on macOS, through its Keychain-aware
// CLI.
func runClaudeUsage(ctx context.Context, environment map[string]string, executor core.CommandExecutor, purpose string, program claudeProgram) (core.CommandOutput, error) {
	command := core.NewCommandSpec(program.command, []string{"-p", "/usage", "--no-session-persistence"}).UntilOwnerExits()
	command.Purpose = purpose
	command.Env = core.LayerEnvironmentForTarget(nil, core.ThisMachineOS(), environment, program.environment)
	// The saved login's usage is wanted, and a token or a cloud provider
	// switch would make Claude Code answer for that instead (#2824).
	command.EnvRemove = slices.Clone(core.ClaudeEnvironmentLoginVariables)
	type executed struct {
		output core.CommandOutput
		err    error
	}
	done := make(chan executed, 1)
	go func() {
		var result executed
		func() {
			defer func() {
				if failure := async.CapturePanic(recover()); failure != nil {
					slog.Error("Claude usage query panicked", "panic", failure.Error(), "stack", failure.Stack)
					result = executed{err: fmt.Errorf("worker failed: %v", failure)}
				}
			}()
			output, err := executor.Execute(&command)
			result = executed{output: output, err: err}
		}()
		// The installation stays leased until the child has been reaped.
		program.release()
		done <- result
	}()
	select {
	case result := <-done:
		return result.output, result.err
	case <-ctx.Done():
		return core.CommandOutput{}, ctx.Err()
	}
}

// runClaudeRefresh runs `claude auth login` with the stored refresh token. It
// owns admission: the handoff admission covers this subprocess alone, and ends
// when the executor has reaped its child.
func runClaudeRefresh(credentials any, source LoginSource, environment map[string]string, executor core.CommandExecutor, held *renewal, admission *core.UpgradeWork) error {
	request, err := exchangeRequestOf(credentials)
	if err != nil {
		admission.Release()
		return err
	}
	for _, entry := range request.environment() {
		core.SetEnvironmentForTarget(environment, entry[0], entry[1], core.ThisMachineOS())
	}
	program := held.program
	command := core.NewCommandSpec(program.command, []string{"auth", "login"})
	command.Env = core.LayerEnvironmentForTarget(nil, core.ThisMachineOS(), environment, program.environment)
	// The exchange renews the saved login, so no token or cloud provider
	// switch may stand in for it (#2824). The refresh token's own variables
	// are not among them.
	command.EnvRemove = slices.Clone(core.ClaudeEnvironmentLoginVariables)
	source.confineCommand(&command)
	command.Purpose = "refresh Claude login"
	command.SensitiveOutput = true
	// Once the child starts it runs to its own end. Anthropic spends the
	// refresh token on the first request, so a kill (a mj deadline, or the
	// caller being cancelled) before the new login is written loses the
	// grant. Claude Code bounds its own network steps: the token request
	// (`fn(30000, ...)` in `Npe`, CC 2.1.321) and the profile lookup after
	// it (`fn(1e4, ...)`) each time out. The executor therefore has no
	// deadline and no cancellation, and the lock wait is counted apart
	// (`ClaudeRefreshLockWait`). For the same reason the command is not
	// marked UntilOwnerExits: it must survive a crash of the daemon.
	//
	// The locks and the installation are held until the executor has reaped
	// its child. The handoff admission ends here: the reread that follows (on
	// macOS a `security` call that can wait on a Keychain prompt) is not
	// bounded daemon work and the next daemon can repeat it. A handoff
	// finishing then leaves the in-memory record behind with the old daemon;
	// the new one starts with none and rereads the stored login.
	var output core.CommandOutput
	var executeErr error
	func() {
		defer func() {
			if failure := async.CapturePanic(recover()); failure != nil {
				slog.Error("Claude login refresh command panicked", "panic", failure.Error(), "stack", failure.Stack)
				output, executeErr = core.CommandOutput{}, ClaudeUsageErrorRefresh{Value: fmt.Sprintf("worker failed: %v", failure)}
			}
		}()
		output, executeErr = executor.Execute(&command)
		// Record the outcome here, still holding the locks and the slot, so
		// it is recorded whether or not anyone is still waiting for it.
		held.slot.recordOutcome(output, executeErr, held.spent)
	}()
	admission.Release()
	if executeErr != nil {
		if _, isUsage := executeErr.(ClaudeUsageError); isUsage {
			return executeErr
		}
		return ClaudeUsageErrorRefresh{Value: executeErr.Error()}
	}
	return successfulRefreshOutput(output)
}

func successfulRefreshOutput(output core.CommandOutput) error {
	return refreshOutcome(output)
}

// refreshOutcome is the exchange's result as an error: nil for a clean exit,
// RefreshRefused when the provider refused the token, Refresh otherwise.
func refreshOutcome(output core.CommandOutput) error {
	if output.Status == 0 {
		return nil
	}
	var category *claudeFailureCategory
	for _, stream := range [][]byte{output.Stderr, output.Stdout} {
		if found, ok := claudeRefreshFailureCategory(stream); ok {
			category = &found
			break
		}
	}
	detail := ""
	if category != nil {
		detail = ": " + category.text
	}
	message := fmt.Sprintf("Claude auth login exited with status %d%s", output.Status, detail)
	if category != nil && category.refusal != nil {
		return ClaudeUsageErrorRefreshRefused{Kind: category.refusal, Value: message}
	}
	return ClaudeUsageErrorRefresh{Value: message}
}

// claudeFailureCategory is what Claude Code's failed `auth login` said, as
// fixed text.
type claudeFailureCategory struct {
	text string
	// refusal is set when the provider refused the refresh token: it is not
	// retried.
	refusal RefusalKind
}

// claudeRefreshFailureCategory classifies a failed refresh-token login by its
// output. Claude Code 2.1.326 (the pin) writes `Couldn't log in:
// ${error.message}`; for the provider's 4xx answers the message is `Request
// failed with status code N`, whatever the OAuth error code (a spent grant and
// a rejected client ID alike), which it does not print. Only 400, 401 and 403
// are refusals; a 5xx, DNS or connection failure is retried at the interval. A
// host-installed CLI that is older prints `Login failed: ` or `AxiosError: ` in
// front of the same messages, and is read alike. The one grant-specific text is
// the warning appended when the exchange worked and the organization refused
// the new login. Evidence:
// `.agents/docs/login-model/claude-refresh-failure-output.md`.
func claudeRefreshFailureCategory(bytes []byte) (claudeFailureCategory, bool) {
	// Axios can also dump request bodies containing tokens: never return
	// captured text. Match complete status messages so token text or e.g. 4010
	// is not a status.
	http := func(status uint16, text string) claudeFailureCategory {
		return claudeFailureCategory{text: text, refusal: RefusalKindHTTP{Status: status}}
	}
	network := func(text string) claudeFailureCategory { return claudeFailureCategory{text: text} }
	for _, line := range claudeLines(core.LossyUTF8(bytes)) {
		line = strings.TrimSpace(line)
		var message string
		var matched bool
		for _, prefix := range []string{"Couldn't log in: ", "Login failed: ", "AxiosError: "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				message, matched = rest, true
				break
			}
		}
		if matched {
			switch {
			case message == "Request failed with status code 400":
				return http(400, "HTTP 400 rejection"), true
			case message == "Request failed with status code 401":
				return http(401, "HTTP 401 rejection"), true
			case message == "Request failed with status code 403":
				return http(403, "HTTP 403 rejection"), true
			case strings.HasPrefix(message, "getaddrinfo ENOTFOUND ") || strings.HasPrefix(message, "getaddrinfo EAI_AGAIN "):
				return network("DNS lookup failure"), true
			case strings.HasPrefix(message, "connect ECONNREFUSED "):
				return network("network connection refused"), true
			}
		}
		// Native auth login appends this fixed warning after a post-exchange
		// policy refusal. The surrounding organization details stay private.
		if line == "The refresh token in CLAUDE_CODE_OAUTH_REFRESH_TOKEN was used for this attempt and cannot be used again; issue a new one to retry." {
			return claudeFailureCategory{
				text:    "native sign-in policy refusal after token exchange",
				refusal: RefusalKindSignInPolicy{},
			}, true
		}
	}
	return claudeFailureCategory{}, false
}

// claudeLines is Rust's str::lines: split at `\n`, drop a `\r` before it,
// and no empty line after a final newline.
func claudeLines(text string) []string {
	var lines []string
	for text != "" {
		line, rest, newline := strings.Cut(text, "\n")
		if newline {
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}

// storedAccessToken is the login's access token, whatever its expiry: the
// decision about expiry belongs to the renewal owner and the endpoint.
func storedAccessToken(credentials any) (string, error) {
	oauth, ok := quotaJSONGet(credentials, "claudeAiOauth")
	if !ok {
		return "", ClaudeUsageErrorNotSignedIn{}
	}
	token, ok := quotaJSONGetString(oauth, "accessToken")
	if !ok || token == "" {
		return "", ClaudeUsageErrorNotSignedIn{}
	}
	return token, nil
}

func oauthAccessToken(credentials any, nowMs int64) (string, error) {
	token, err := storedAccessToken(credentials)
	if err != nil {
		return "", err
	}
	oauth := quotaJSONIndex(credentials, "claudeAiOauth")
	if expiresAt, ok := oauthExpiresAt(oauth); ok && expiresAt <= nowMs {
		return "", ClaudeUsageErrorLoginExpired{}
	}
	return token, nil
}

func oauthExpiresAt(oauth any) (int64, bool) {
	value, ok := quotaJSONGet(oauth, "expiresAt")
	if !ok {
		return 0, false
	}
	return valueI64(value)
}

func oauthHasRefreshToken(credentials any) bool {
	token, _ := quotaJSONPointer(credentials, "/claudeAiOauth/refreshToken")
	text, ok := token.(string)
	return ok && text != ""
}

// monthlyPriceUsd is the monthly list price, deliberately independent of the
// advertised usage multipliers: Max's weekly allowance does not scale with
// its five-hour one.
func monthlyPriceUsd(credentials any) *uint32 {
	tier, _ := quotaJSONPointer(credentials, "/claudeAiOauth/rateLimitTier")
	var price uint32
	switch tier {
	case "default_claude_max_5x":
		price = 100
	case "default_claude_max_20x":
		price = 200
	case "default_claude_pro":
		price = 20
	default:
		return nil
	}
	return &price
}

func parseAPIUsage(logger *slog.Logger, payload any) *ClaudeUsageReport {
	var fiveHour, week *ClaudeUsageWindow
	var scopedWeeks []ClaudeScopedWeek
	sevenDays := int64(7 * 24 * 60 * 60)

	if limits, ok := quotaJSONGet(payload, "limits"); ok && claudeIsArray(limits) {
		for _, limit := range limits.([]any) {
			kind, ok := quotaJSONGetString(limit, "kind")
			if !ok {
				continue
			}
			window := apiWindow(limit, "percent")
			if window == nil {
				continue
			}
			switch kind {
			case "session":
				fiveHours := int64(5 * 60 * 60)
				window.DurationSeconds = &fiveHours
				fiveHour = window
			case "weekly_all":
				window.DurationSeconds = &sevenDays
				week = window
			case "weekly_scoped":
				if scope := apiScopeName(limit); scope != nil {
					window.DurationSeconds = &sevenDays
					scopedWeeks = append(scopedWeeks, ClaudeScopedWeek{Scope: *scope, Window: *window})
				}
			}
		}
	} else {
		legacy := func(key string) *ClaudeUsageWindow {
			value, ok := quotaJSONGet(payload, key)
			if !ok || value == nil {
				return nil
			}
			return apiWindow(value, "utilization")
		}
		fiveHour = legacy("five_hour")
		if window := legacy("seven_day"); window != nil {
			window.DurationSeconds = &sevenDays
			week = window
		}
		if window := legacy("seven_day_fable"); window != nil {
			window.DurationSeconds = &sevenDays
			scopedWeeks = append(scopedWeeks, ClaudeScopedWeek{Scope: "fable", Window: *window})
		}
	}

	extraEnabled, _ := quotaJSONPointer(payload, "/extra_usage/is_enabled")
	if fiveHour == nil && week == nil && len(scopedWeeks) == 0 && extraEnabled != true {
		return nil
	}
	if scopedWeeks == nil {
		scopedWeeks = []ClaudeScopedWeek{}
	}
	return &ClaudeUsageReport{
		BankedResets: parseBankedResets(logger, payload, core.EpochMillis()/1000),
		FiveHour:     fiveHour,
		Week:         week,
		ScopedWeeks:  scopedWeeks,
	}
}

func claudeIsArray(value any) bool {
	_, ok := value.([]any)
	return ok
}

func parseBankedResets(logger *slog.Logger, payload any, now int64) *uint64 {
	block, ok := quotaJSONGet(payload, "cedar_ember")
	if !ok || block == nil {
		return nil
	}
	parsed := func() (uint64, bool) {
		eligibleValue, ok := quotaJSONGet(block, "eligible")
		if !ok {
			return 0, false
		}
		eligible, ok := eligibleValue.(bool)
		if !ok {
			return 0, false
		}
		if !eligible {
			return 0, true
		}
		grantsValue, ok := quotaJSONGet(block, "grants")
		if !ok {
			return 0, false
		}
		grants, ok := grantsValue.([]any)
		if !ok {
			return 0, false
		}
		var total uint64
		for _, grant := range grants {
			left, ok := quotaJSONGet(grant, "resets_left")
			if !ok {
				return 0, false
			}
			remaining, ok := quotaJSONU64(left)
			if !ok {
				return 0, false
			}
			// timestamp is false for a malformed value; a missing or null
			// one is no time (nil).
			timestamp := func(key string) (*int64, bool) {
				value, ok := quotaJSONGet(grant, key)
				if !ok || value == nil {
					return nil, true
				}
				text, ok := value.(string)
				if !ok {
					return nil, false
				}
				date, ok := core.ParseChronoRFC3339(text)
				if !ok {
					return nil, false
				}
				seconds := date.Unix()
				return &seconds, true
			}
			start, ok := timestamp("starts_at")
			if !ok {
				return 0, false
			}
			if start != nil && *start > now {
				continue
			}
			end, ok := timestamp("ends_at")
			if !ok {
				return 0, false
			}
			if end != nil && *end <= now {
				continue
			}
			// A banked reset can require reaching a limit before use.
			// `usable_now` is not the balance of unused resets.
			if total > math.MaxUint64-remaining {
				return 0, false
			}
			total += remaining
		}
		return total, true
	}
	total, ok := parsed()
	if !ok {
		logger.Warn("Claude usage returned malformed reset-grant metadata")
		return nil
	}
	return &total
}

func apiWindow(value any, percentKey string) *ClaudeUsageWindow {
	percent, ok := quotaJSONGet(value, percentKey)
	if !ok {
		return nil
	}
	used, ok := quotaJSONF64(percent)
	if !ok {
		return nil
	}
	window := &ClaudeUsageWindow{
		RemainingPercent: 100 - quotaF64ToUint8(min(max(math.Round(used), 0), 100)),
	}
	if reset, ok := quotaJSONGetString(value, "resets_at"); ok {
		window.ResetContext = &reset
	}
	return window
}

// parseCLIUsage scrapes `claude -p /usage` for the two windows the quota row
// shows.
//
// The command prints one line per window, each naming its own percentage:
//
//	Current session: 6% used · resets Sep 18 at 6:20pm (Europe/Paris)
//	Current week (all models): 30% used · resets Sep 20 at 1:59pm (Europe/Paris)
//	Current week (Fable): 40% used · resets Sep 20 at 2pm (Europe/Paris)
//
// The sections below those quote unrelated percentages ("57% of your usage
// was at >150k context", "Top skills: /code-review 3%"), so only a line whose
// label is one of the windows is read, and only when the number is followed
// by `used`. A percentage that means something else is worth reporting as
// unparsed rather than reporting backwards.
func parseCLIUsage(output string) *ClaudeUsageReport {
	var fiveHour, week *ClaudeUsageWindow
	scopedWeeks := []ClaudeScopedWeek{}
	sevenDays := int64(7 * 24 * 60 * 60)

	for _, line := range claudeLines(stripANSI(output)) {
		label, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		label = core.ASCIILowercase(strings.TrimSpace(label))
		if label != "current session" && !strings.HasPrefix(label, "current week") {
			continue
		}
		window := cliWindow(rest)
		if window == nil {
			continue
		}
		switch {
		case label == "current session":
			fiveHours := int64(5 * 60 * 60)
			window.DurationSeconds = &fiveHours
			fiveHour = window
		case label == "current week (all models)" || label == "current week":
			window.DurationSeconds = &sevenDays
			week = window
		default:
			scope, ok := strings.CutPrefix(label, "current week (")
			if !ok {
				continue
			}
			scope, ok = strings.CutSuffix(scope, ")")
			if !ok {
				continue
			}
			window.DurationSeconds = &sevenDays
			scopedWeeks = append(scopedWeeks, ClaudeScopedWeek{Scope: scope, Window: *window})
		}
	}

	if fiveHour == nil && week == nil && len(scopedWeeks) == 0 {
		return nil
	}
	return &ClaudeUsageReport{FiveHour: fiveHour, Week: week, ScopedWeeks: scopedWeeks}
}

// cliWindow is one window from the text after a `/usage` line's label.
func cliWindow(rest string) *ClaudeUsageWindow {
	usedText, tail, ok := strings.Cut(strings.TrimLeftFunc(rest, unicode.IsSpace), "%")
	if !ok {
		return nil
	}
	used, ok := quotaParseF64(strings.TrimSpace(usedText))
	if !ok {
		return nil
	}
	if !strings.HasPrefix(strings.TrimLeftFunc(tail, unicode.IsSpace), "used") {
		return nil
	}
	window := &ClaudeUsageWindow{
		RemainingPercent: 100 - quotaF64ToUint8(min(max(math.Round(used), 0), 100)),
	}
	if _, context, ok := strings.Cut(tail, "resets "); ok {
		if context = strings.TrimSpace(context); context != "" {
			window.ResetContext = &context
		}
	}
	return window
}

// stripANSI removes SGR escapes: Claude Code paints `/usage` for a terminal,
// so its output can carry them even in print mode.
func stripANSI(input string) string {
	var output strings.Builder
	output.Grow(len(input))
	for len(input) > 0 {
		character, size := utf8.DecodeRuneInString(input)
		input = input[size:]
		if character != '\x1b' {
			output.WriteRune(character)
			continue
		}
		// CSI sequences end at their final byte; anything else ends at the
		// next character.
		next, size := utf8.DecodeRuneInString(input)
		if size == 0 {
			continue
		}
		input = input[size:]
		if next != '[' {
			continue
		}
		for len(input) > 0 {
			character, size := utf8.DecodeRuneInString(input)
			input = input[size:]
			if character < utf8.RuneSelf && (character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z') {
				break
			}
		}
	}
	return output.String()
}

func isAuthenticationError(detail string) bool {
	lower := core.ASCIILowercase(detail)
	for _, needle := range []string{
		"not logged in",
		"not signed in",
		"unauthenticated",
		"unauthorized",
		"please log in",
		"please login",
		"invalid api key",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func apiScopeName(value any) *string {
	name, ok := quotaJSONPointer(value, "/scope/model/display_name")
	if !ok {
		return nil
	}
	text, ok := name.(string)
	if !ok {
		return nil
	}
	lower := core.ASCIILowercase(text)
	return &lower
}
