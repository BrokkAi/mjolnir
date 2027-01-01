// Port of mj-core/src/credentials.rs.

// Harness credential interpretation and convergence.
//
// Hel clones a profile's harness credentials into every session's isolated
// home. Rotating OAuth refresh tokens make those copies diverge: the first
// copy to refresh invalidates the grant every other copy still holds. This
// module owns the one interpretation of credential files Hel has, plus the
// background service that reconciles the controller-side canonical copy with
// each live session's copy in both directions.
//
// The same reconcile loop also pushes each profile's synced skills trees
// (see skills) into live sessions. Skills are not secrets and do not rotate,
// so they converge in one direction only: the canonical home wins.
//
// Credential bytes travel only in worker request and response frames. They
// never enter the durable event stream or a checkpoint archive. Fingerprints
// and freshness timestamps are not secret and may appear in logs.

package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/tailscale/hujson"
)

// MaxCredentialBytes bounds a credential file. Credential files are small
// JSON or YAML documents. The cap keeps a hostile or corrupt worker from
// making the controller buffer an arbitrary payload.
const MaxCredentialBytes = 1024 * 1024

// MaxGithubTokenBytes bounds a GitHub token. GitHub tokens are opaque but
// small. Keeping a separate, tight bound avoids treating the live CLI
// credential as a general-purpose secret transport.
const MaxGithubTokenBytes = 4 * 1024

// SyncInterval is how often the coordinator reconciles every profile with
// its live sessions.
const SyncInterval = 60 * time.Second

func CredentialFingerprint(bytes []byte) string {
	sum := sha256.Sum256(bytes)
	return LowerHex(sum[:])
}

// ClaudeEnvironmentAuthKind names how Claude is configured to authenticate
// outside its native login.
type ClaudeEnvironmentAuthKind int

const (
	ClaudeEnvironmentAuthToken ClaudeEnvironmentAuthKind = iota
	ClaudeEnvironmentAuthAWS
	ClaudeEnvironmentAuthExternalProvider
)

// ClaudeEnvironmentAuth is how Claude is configured to authenticate outside
// its native login.
type ClaudeEnvironmentAuth struct {
	Kind ClaudeEnvironmentAuthKind
	// Tokens are the environment variables whose tokens Claude Code sends,
	// in ClaudeTokenVariables order, for ClaudeEnvironmentAuthToken.
	Tokens []string
	// Switch is the cloud provider switch that selected the provider, for
	// ClaudeEnvironmentAuthAWS and ClaudeEnvironmentAuthExternalProvider,
	// and CLAUDE_CODE_USE_GATEWAY for a ClaudeEnvironmentAuthToken in gateway
	// mode.
	Switch string
	// Provider is the cloud provider's name as a person reads it, for
	// ClaudeEnvironmentAuthExternalProvider.
	Provider string
	// AWS describes the selected provider for ClaudeEnvironmentAuthAWS.
	AWS AuthSchemeAws
}

// ClaudeEnvironmentAuthFrom is ClaudeEnvironmentAuthFromForTarget for a
// harness on this machine.
func ClaudeEnvironmentAuthFrom(environment map[string]string) (ClaudeEnvironmentAuth, bool) {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	return ClaudeEnvironmentAuthFromForTarget(environment, target)
}

// claudeCloudProviders are Claude Code's cloud provider switches, in the
// order Claude Code 2.1.354 prefers them when several are on: any one
// turned on makes it use that provider instead of its own login or a token.
// Measured with `claude auth status --json` and `claude -p`, one and two
// switches at a time (#2705).
var claudeCloudProviders = []ClaudeEnvironmentAuth{
	{Kind: ClaudeEnvironmentAuthAWS, Switch: "CLAUDE_CODE_USE_BEDROCK", AWS: bedrock},
	{Kind: ClaudeEnvironmentAuthExternalProvider, Switch: "CLAUDE_CODE_USE_FOUNDRY", Provider: "Microsoft Foundry"},
	{Kind: ClaudeEnvironmentAuthAWS, Switch: "CLAUDE_CODE_USE_ANTHROPIC_AWS", AWS: anthropicAWS},
	{Kind: ClaudeEnvironmentAuthExternalProvider, Switch: "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD", Provider: "Claude Platform on Google Cloud"},
	{Kind: ClaudeEnvironmentAuthAWS, Switch: "CLAUDE_CODE_USE_MANTLE", AWS: mantle},
	{Kind: ClaudeEnvironmentAuthExternalProvider, Switch: "CLAUDE_CODE_USE_VERTEX", Provider: "Google Vertex AI"},
}

// ClaudeCloudProviderVariables are the names of claudeCloudProviders'
// switches.
var ClaudeCloudProviderVariables = func() []string {
	names := make([]string, 0, len(claudeCloudProviders))
	for _, provider := range claudeCloudProviders {
		names = append(names, provider.Switch)
	}
	return names
}()

// ClaudeAWSAPIKeyVariables are the keys print compaction may inherit.
// Each invocation receives only its selected provider's key.
var ClaudeAWSAPIKeyVariables = func() []string {
	var names []string
	for _, provider := range claudeCloudProviders {
		if provider.Kind == ClaudeEnvironmentAuthAWS && !slices.Contains(names, provider.AWS.APIKey) {
			names = append(names, provider.AWS.APIKey)
		}
	}
	return names
}()

// ClaudeTokenVariables are the variables Claude Code 2.1.354 reads a token
// from in place of its own login, in the order it prefers them.
// ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN go ahead of
// CLAUDE_CODE_OAUTH_TOKEN, but neither goes ahead of the other: when both
// are set, Claude Code sends both, the key as `x-api-key` and the token as
// `Authorization: Bearer`. Measured with `claude -p` against a local
// listener, two and three variables at a time (#2864).
var ClaudeTokenVariables = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", ClaudeOauthTokenEnv}

// ClaudeTokenVariablesSetForTarget are the ClaudeTokenVariables that
// environment sets to a non-blank value on target, in that order.
func ClaudeTokenVariablesSetForTarget(environment map[string]string, target SshHostOs) []string {
	var names []string
	for _, name := range ClaudeTokenVariables {
		if value, ok := LookupEnvironmentForTarget(environment, name, target); ok && strings.TrimSpace(value) != "" {
			names = append(names, name)
		}
	}
	return names
}

// ClaudeEnvironmentLoginVariables are every variable through which Claude
// Code 2.1.354 authenticates without its own login: ClaudeTokenVariables,
// the file descriptors it reads an API key or an OAuth token from, and
// ClaudeCloudProviderVariables. Gateway mode needs ANTHROPIC_AUTH_TOKEN, so
// taking these out turns it off as well.
var ClaudeEnvironmentLoginVariables = slices.Concat(
	ClaudeTokenVariables,
	[]string{"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR", "CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR"},
	ClaudeCloudProviderVariables,
)

// GrokLoginEnvironment are the variables through which Grok Build 1.0.112
// uses a login other than the one saved in its home, hides that login, or
// asks for billing somewhere else. Asking `grok agent stdio` for billing
// with a saved login and one variable at a time showed them: GROK_AUTH holds
// a login record, GROK_AUTH_PATH names another login file, GROK_LOCAL_AUTH
// hides the saved login, and GROK_CLI_CHAT_PROXY_BASE_URL moves the billing
// request. XAI_API_KEY is not among them: Grok Build reports billing for a
// grok.com login only.
var GrokLoginEnvironment = []string{GrokAuthEnv, GrokAuthPathEnv, GrokLocalAuthEnv, GrokChatProxyBaseURLEnv}

// AntigravityLoginEnvironment are the variables through which agy 1.6.1
// answers `/usage` for something other than the login saved in its home.
// Asking `agy -p /usage` for quota with a saved login, a local server and one
// variable at a time showed them: AGY_ADC_AUTH replaces the saved login with
// Google's application default credentials, AGY_LLM_GATEWAY_URL switches agy
// to an LLM gateway that reports no allowances, and CLOUD_CODE_URL sends the
// quota request to another Code Assist server. Gemini and Google API keys,
// credential file paths and project names changed nothing.
var AntigravityLoginEnvironment = []string{AntigravityADCAuthEnv, AntigravityLLMGatewayURLEnv, AntigravityCloudCodeURLEnv}

// Login and endpoint overrides shared by harnesses and discovery.
const (
	ClaudeBaseURLEnv            = "ANTHROPIC_BASE_URL"
	ClaudeGatewayEnv            = "CLAUDE_CODE_USE_GATEWAY"
	GrokChatProxyBaseURLEnv     = "GROK_CLI_CHAT_PROXY_BASE_URL"
	AntigravityCloudCodeURLEnv  = "CLOUD_CODE_URL"
	KimiAPIKeyEnv               = "KIMI_API_KEY"
	GrokAuthEnv                 = "GROK_AUTH"
	GrokAuthPathEnv             = "GROK_AUTH_PATH"
	GrokLocalAuthEnv            = "GROK_LOCAL_AUTH"
	AntigravityADCAuthEnv       = "AGY_ADC_AUTH"
	AntigravityLLMGatewayURLEnv = "AGY_LLM_GATEWAY_URL"
)

// ClaudeEnvironmentAuthFromForTarget is how Claude Code on target
// authenticates given environment, when not with its own login: gateway
// mode, else the first cloud provider switch that is on, else the tokens
// that are set: ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN, or
// CLAUDE_CODE_OAUTH_TOKEN when neither is (ClaudeTokenVariables).
//
// Gateway mode is CLAUDE_CODE_USE_GATEWAY on beside a non-blank
// ANTHROPIC_BASE_URL and ANTHROPIC_AUTH_TOKEN. Claude Code 2.1.354 then
// sends every request to the gateway with ANTHROPIC_AUTH_TOKEN, whatever
// cloud provider switch or other token is set; without the URL or the
// token, the switch changes nothing. Measured with `claude auth status
// --json` and `claude -p` (#2856).
func ClaudeEnvironmentAuthFromForTarget(environment map[string]string, target SshHostOs) (ClaudeEnvironmentAuth, bool) {
	tokens := ClaudeTokenVariablesSetForTarget(environment, target)
	url, _ := LookupEnvironmentForTarget(environment, ClaudeBaseURLEnv, target)
	if claudeSwitchOn(environment, ClaudeGatewayEnv, target) && strings.TrimSpace(url) != "" && slices.Contains(tokens, "ANTHROPIC_AUTH_TOKEN") {
		return ClaudeEnvironmentAuth{Kind: ClaudeEnvironmentAuthToken, Tokens: []string{"ANTHROPIC_AUTH_TOKEN"}, Switch: ClaudeGatewayEnv}, true
	}
	for _, provider := range claudeCloudProviders {
		if claudeSwitchOn(environment, provider.Switch, target) {
			return provider, true
		}
	}
	if len(tokens) == 0 {
		return ClaudeEnvironmentAuth{}, false
	}
	// CLAUDE_CODE_OAUTH_TOKEN comes last and is sent only alone.
	if len(tokens) > 1 {
		tokens = slices.DeleteFunc(tokens, func(name string) bool { return name == ClaudeOauthTokenEnv })
	}
	return ClaudeEnvironmentAuth{Kind: ClaudeEnvironmentAuthToken, Tokens: tokens}, true
}

// ClaudeCredentialsBlockingSetupToken are the variables of environment that
// keep Claude Code on target off a stored setup token
// (workerstaging.ApplyClaudeSetupToken): every cloud provider switch that is
// on and every token variable set. ClaudeEnvironmentAuthFromForTarget says
// which of them wins now; this is what must go for sessions to use the
// stored token. With all of them removed it finds nothing, gateway mode
// included, since that needs ANTHROPIC_AUTH_TOKEN; any one left keeps
// sessions off the stored token, because the launch keeps the environment's
// own CLAUDE_CODE_OAUTH_TOKEN in its place (#2864). Empty when sessions use
// the stored token.
func ClaudeCredentialsBlockingSetupToken(environment map[string]string, target SshHostOs) []string {
	var names []string
	for _, provider := range claudeCloudProviders {
		if claudeSwitchOn(environment, provider.Switch, target) {
			names = append(names, provider.Switch)
		}
	}
	return append(names, ClaudeTokenVariablesSetForTarget(environment, target)...)
}

// claudeSwitchOn is whether Claude Code reads the switch name as on: its
// trimmed value, case-insensitively, is 1, true, yes or on.
func claudeSwitchOn(environment map[string]string, name string, target SshHostOs) bool {
	value, ok := LookupEnvironmentForTarget(environment, name, target)
	if !ok {
		return false
	}
	switch ASCIILowercase(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ClaudeOauthLoginPath is the staged OAuth login for a launch using native
// OAuth.
func ClaudeOauthLoginPath(environment map[string]string) (string, bool) {
	if _, ok := ClaudeEnvironmentAuthFrom(environment); ok {
		return "", false
	}
	home, ok := LookupEnvironment(environment, HarnessKindClaude.HomeEnv())
	if !ok {
		return "", false
	}
	return HarnessAuthenticationMarker(HarnessKindClaude, home), true
}

// ClaudeAccessTokenFingerprint is the identity of the access token itself.
// Stripping a refresh token or rewriting the JSON cannot authorize recovery
// of a prompt that used the same login.
func ClaudeAccessTokenFingerprint(bytes []byte) (string, bool) {
	login, _ := jsonvalue.Parse(bytes)
	return accessTokenFingerprint(jvString(jvPointer(login, "/claudeAiOauth/accessToken")))
}

// CodexAccessTokenFingerprint identifies a failed login across stripped and canonical files.
func CodexAccessTokenFingerprint(bytes []byte) (string, bool) {
	login, _ := jsonvalue.Parse(bytes)
	return accessTokenFingerprint(codexChatGPTAccessToken(login))
}

func codexAuthMode(bytes []byte) *string {
	login, _ := jsonvalue.Parse(bytes)
	return codexAuthModeFromJSON(login)
}

func codexAuthModeFromJSON(login any) *string {
	mode, ok := jvString(jvGet(login, "auth_mode"))
	if !ok {
		return nil
	}
	return &mode
}

func codexAPIKeyLogin(login any) bool {
	mode, _ := CodexLoginFromFile(CustodyLoginFilePresent{AuthMode: codexAuthModeFromJSON(login)})
	return mode == CodexLoginApiKey
}

func codexChatGPTAccessToken(login any) (string, bool) {
	if codexAPIKeyLogin(login) {
		return "", false
	}
	return jvString(jvPointer(login, "/tokens/access_token"))
}

func accessTokenFingerprint(token string, ok bool) (string, bool) {
	if !ok || token == "" {
		return "", false
	}
	return CredentialFingerprint([]byte(token)), true
}

type GithubTokenSnapshot struct {
	Present     bool
	Fingerprint string
}

func GithubTokenSnapshotAbsent() GithubTokenSnapshot {
	return GithubTokenSnapshot{}
}

func GithubTokenSnapshotOf(token string) GithubTokenSnapshot {
	return GithubTokenSnapshot{Present: true, Fingerprint: CredentialFingerprint([]byte(token))}
}

// validateOpaqueToken is the one reading of an opaque single-line secret,
// shared by every token file Hel stores so the limits and the rejections
// cannot drift apart.
func validateOpaqueToken(label string, limit int, bytes []byte) (string, error) {
	if len(bytes) == 0 {
		return "", fmt.Errorf("%s is empty", label)
	}
	if len(bytes) > limit {
		return "", fmt.Errorf("%s is above the %d byte limit", label, limit)
	}
	if !utf8.Valid(bytes) {
		return "", fmt.Errorf("%s is not valid UTF-8", label)
	}
	token := strings.TrimSpace(string(bytes))
	if token == "" || strings.ContainsFunc(token, unicode.IsSpace) {
		return "", fmt.Errorf("%s must be non-empty and contain no whitespace", label)
	}
	return token, nil
}

// refuseSymlinkedToken refuses a token file that is a symbolic link.
// Following one would let whatever created it choose where the secret is
// read from or written to.
func refuseSymlinkedToken(label, path string) error {
	if info, err := os.Lstat(path); err == nil && ModeIsLink(info.Mode()) {
		return fmt.Errorf("%s destination %s is a symbolic link", label, path)
	}
	return nil
}

func ValidateGithubToken(bytes []byte) (string, error) {
	return validateOpaqueToken("GitHub token", MaxGithubTokenBytes, bytes)
}

// ReadGithubToken reads the token at path; a missing file is an absent
// snapshot and a nil token.
func ReadGithubToken(path string) (GithubTokenSnapshot, *string, error) {
	bytes, stored, err := readTokenFile("GitHub token", path)
	if err != nil {
		return GithubTokenSnapshot{}, nil, err
	}
	if !stored {
		return GithubTokenSnapshotAbsent(), nil, nil
	}
	token, err := ValidateGithubToken(bytes)
	if err != nil {
		return GithubTokenSnapshot{}, nil, err
	}
	return GithubTokenSnapshotOf(token), &token, nil
}

func WriteGithubToken(path string, bytes []byte) (GithubTokenSnapshot, error) {
	token, err := ValidateGithubToken(bytes)
	if err != nil {
		return GithubTokenSnapshot{}, err
	}
	if err := refuseSymlinkedToken("GitHub token", path); err != nil {
		return GithubTokenSnapshot{}, err
	}
	if err := AtomicWriteExisting(path, []byte(token+"\n")); err != nil {
		return GithubTokenSnapshot{}, err
	}
	return GithubTokenSnapshotOf(token), nil
}

func RemoveGithubToken(path string) error {
	if err := refuseSymlinkedToken("GitHub token", path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove GitHub token %s: %w", path, err)
	}
	return nil
}

// MaxClaudeOauthTokenBytes bounds a Claude setup token, which is opaque and
// single-line, like the GitHub token.
const MaxClaudeOauthTokenBytes = 4 * 1024

// ClaudeOauthTokenEnv is the variable Claude Code reads a long-lived OAuth
// token from. It takes precedence over the `/login` credentials file and is
// honoured by the Agent SDK, so a worker started with it never touches the
// rotating grant.
const ClaudeOauthTokenEnv = "CLAUDE_CODE_OAUTH_TOKEN"

const claudeOauthTokenLabel = "Claude setup token"

// ClaudeOauthTokenPath is where a profile's long-lived Claude setup token
// lives on the controller.
//
// It sits beside the configuration rather than inside the profile home, so
// profile staging never copies it into a session home or a container.
func ClaudeOauthTokenPath(profileID string) string {
	return filepath.Join(CurrentConfigLayout().ProfilesDir(), profileID, "claude-oauth-token")
}

// ClaudeSetupTokenStored is whether profileID has a setup token stored that
// a launch can read. A launch goes on without one it cannot read
// (workerstaging.ApplyClaudeSetupToken).
func ClaudeSetupTokenStored(profileID string) bool {
	_, stored, err := ReadClaudeOauthToken(ClaudeOauthTokenPath(profileID))
	return err == nil && stored
}

func ValidateClaudeOauthToken(bytes []byte) (string, error) {
	return validateOpaqueToken(claudeOauthTokenLabel, MaxClaudeOauthTokenBytes, bytes)
}

// ReadClaudeOauthToken is the stored setup token, or false when the profile
// has none.
func ReadClaudeOauthToken(path string) (string, bool, error) {
	bytes, stored, err := readTokenFile(claudeOauthTokenLabel, path)
	if err != nil || !stored {
		return "", false, err
	}
	token, err := ValidateClaudeOauthToken(bytes)
	if err != nil {
		return "", false, err
	}
	return token, true, nil
}

func WriteClaudeOauthToken(path string, bytes []byte) error {
	token, err := ValidateClaudeOauthToken(bytes)
	if err != nil {
		return err
	}
	return writeTokenFile(claudeOauthTokenLabel, path, token)
}

// PrepareClaudeOauthTokenPath is prepareTokenPath for a Claude setup token.
func PrepareClaudeOauthTokenPath(path string) error {
	return prepareTokenPath(claudeOauthTokenLabel, path)
}

// prepareTokenPath runs every step of writeTokenFile that needs no token: it
// creates the directory, checks what is at the path, stages and removes a
// file beside it, and syncs the directory. A sign-in that mints the token
// runs it first, so it stops before it starts when one of those steps fails.
// Only the final rename over the path is left to the write.
func prepareTokenPath(label, path string) error {
	if err := prepareTokenFile(label, path); err != nil {
		return err
	}
	scratch, err := stageReplacement(path, nil, LeftoverScratch)
	if err != nil {
		return fmt.Errorf("%s directory %s does not accept new files: %w", label, filepath.Dir(path), err)
	}
	if err := os.Remove(scratch); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s directory %s does not let files be removed: %w", label, filepath.Dir(path), err)
	}
	// SyncDirectory's error names the directory.
	return SyncDirectory(filepath.Dir(path))
}

// readTokenFile is the token in a token file Mjolnir keeps, or false when
// there is none. The file ends the token with one line end, which is not
// part of the token, so the token's size limit applies without it.
func readTokenFile(label, path string) ([]byte, bool, error) {
	if err := refuseSymlinkedToken(label, path); err != nil {
		return nil, false, err
	}
	fileKind, content, err := ReadRegularFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read %s %s: %w", label, path, err)
	}
	if fileKind == RegularFileNotRegular {
		return nil, false, fmt.Errorf("%s %s is not a regular file", label, path)
	}
	return bytes.TrimSuffix(content, []byte("\n")), fileKind != RegularFileAbsent, nil
}

// writeTokenFile replaces a token file Mjolnir keeps, readable by its owner
// only.
func writeTokenFile(label, path, token string) error {
	if err := prepareTokenFile(label, path); err != nil {
		return err
	}
	return AtomicWriteExisting(path, []byte(token+"\n"))
}

// prepareTokenFile creates the owner-only directory of a token file and
// refuses what writeTokenFile's rename must not or cannot replace: a
// symbolic link, which would let whatever created it choose where the secret
// goes, and a directory. Any other file there, readable or not, is replaced.
func prepareTokenFile(label, path string) error {
	directory, ok := credentialParent(path)
	if !ok {
		return fmt.Errorf("%s path has no directory", label)
	}
	if err := CreateCredentialDirectory(directory); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("inspect %s destination %s: %w", label, path, err)
	case ModeIsLink(info.Mode()):
		return fmt.Errorf("%s destination %s is a symbolic link", label, path)
	case info.IsDir():
		return fmt.Errorf("%s destination %s is a directory", label, path)
	}
	return nil
}

// CredentialFreshness is epoch milliseconds describing how current a
// credential copy is. Higher wins when two copies of the same grant differ.
//
// Key structure confirmed against real files on a developer machine:
//   - Claude `~/.claude/.credentials.json`: `{ "claudeAiOauth": {
//     "accessToken", "refreshToken", "expiresAt", "refreshTokenExpiresAt",
//     "scopes", "subscriptionType", "rateLimitTier" } }`. `expiresAt` is a
//     13-digit number, so already epoch milliseconds.
//   - Codex `~/.codex/auth.json`: `{ "auth_mode", "tokens": {
//     "access_token", "refresh_token", "id_token", "account_id" },
//     "last_refresh" }`. `last_refresh` is an RFC3339 string with fractional
//     seconds and a `Z` suffix.
//   - Kimi `~/.kimi-code/credentials/kimi-code.json`: `{ "access_token",
//     "refresh_token", "expires_at", "expires_in", "scope", "token_type" }`.
//     `expires_at` is a 10-digit number, so epoch seconds.
//   - Grok `~/.grok/auth.json`: an object keyed by `"<issuer>::<uuid>"`, each
//     value holding `{ "key", "refresh_token", "expires_at", ... }`.
//     `expires_at` is an RFC3339 string with nanosecond precision and a `Z`
//     suffix. A file may hold several grants, so the latest expiry wins.
//
// Anything unparseable is unknown rather than a guess.
func CredentialFreshness(kind HarnessKind, bytes []byte) (int64, bool) {
	json, err := jsonvalue.Parse(bytes)
	if err != nil {
		return 0, false
	}
	return kind.CredentialFreshnessMs(json)
}

// CredentialExpiry is epoch milliseconds at which the stored access token
// stops working, for the harnesses Hel can refresh ahead of that deadline.
//
// This is not CredentialFreshness. Freshness orders two copies of the same
// grant; expiry says when the grant runs out. Claude states the same number
// for both, but Codex orders copies by `last_refresh` and expires by the
// `exp` claim of the access token in `tokens.access_token`. Grok has no
// proactive-refresh path, so it reports nothing here.
//
// Anything unparseable is unknown rather than a guess.
func CredentialExpiry(kind HarnessKind, bytes []byte) (int64, bool) {
	json, err := jsonvalue.Parse(bytes)
	if err != nil {
		return 0, false
	}
	return kind.CredentialExpiryMs(json)
}

// CopiesOmitRefreshToken is whether the credential copies this host hands to
// a harness process omit the refresh token, so the daemon stays the grant's
// only refresher.
//
// Claude Code refreshes five minutes before `expiresAt`, under a lock that
// covers only its own config directory. Every copy that carries the rotating
// single-use refresh token can therefore spend it, and a refresh inside a
// copy nobody pulls back leaves the host holding a spent token (#1490).
// Without the key, Claude Code never refreshes or writes the file and
// rereads a replaced one by modification time.
//
// Codex does the same inside its five-minute window, under a lock that covers
// only its own home. With an empty refresh token it never writes `auth.json`:
// it rereads a replaced file and adopts it, and a refresh it does attempt
// posts the empty token, which spends nothing (#1874).
//
// The same on every host. Where the host's own login lives is
// HarnessKind.LoginStore's business (on macOS it is the Keychain, which the
// sync reads and the refresher renews); the copies are files either way.
//
// CredentialCopyForHarness and CredentialHoldsRefreshToken give each of these
// harnesses its own form of a copy without the grant.
func (kind HarnessKind) CopiesOmitRefreshToken() bool {
	return kind == HarnessKindClaude || kind == HarnessKindCodex
}

// CredentialCopyForHarness is the bytes of a credential copy without the
// refresh token, in the form the harness accepts. Callers decide whether a
// copy is stripped (HarnessKind.CopiesOmitRefreshToken).
//
//   - Claude: `claudeAiOauth.refreshToken` is removed, never set to `""`,
//     which Claude Code reads as "login ended".
//   - Codex: `tokens.refresh_token` becomes `""` and keeps its place. Codex
//     0.170.0 rejects a missing key or `null`, and accepts `""`, which it
//     writes itself for tokens supplied from outside.
//
// A login without a grant (an ended login, an API-key login), another
// harness, and a document that is not the harness's JSON shape are returned
// unchanged.
func CredentialCopyForHarness(kind HarnessKind, bytes []byte) []byte {
	if !CredentialHoldsRefreshToken(kind, bytes) {
		return bytes
	}
	json, err := jsonvalue.Parse(bytes)
	if err != nil {
		return bytes
	}
	document, ok := json.(jsonvalue.Object)
	if !ok {
		return bytes
	}
	switch kind {
	case HarnessKindClaude:
		member, ok := document.Get("claudeAiOauth")
		if !ok {
			return bytes
		}
		oauth, ok := member.(jsonvalue.Object)
		if !ok {
			return bytes
		}
		// serde_json's Map::remove with preserve_order is a swap remove.
		oauth.SwapDelete("refreshToken")
		document.Set("claudeAiOauth", oauth)
	case HarnessKindCodex:
		member, ok := document.Get("tokens")
		if !ok {
			return bytes
		}
		tokens, ok := member.(jsonvalue.Object)
		if !ok {
			return bytes
		}
		tokens.Set("refresh_token", "")
		document.Set("tokens", tokens)
	default:
		return bytes
	}
	stripped, err := jsonvalue.Marshal(document)
	if err != nil {
		return bytes
	}
	return stripped
}

// CredentialHoldsRefreshToken is whether a credential carries a refresh token
// its holder could spend: Claude's `claudeAiOauth.refreshToken`, Codex's
// `tokens.refresh_token`. An empty string is the "login ended" marker for
// Claude and the stripped form for Codex, not a token. Other harnesses report
// none here.
func CredentialHoldsRefreshToken(kind HarnessKind, bytes []byte) bool {
	var pointer string
	switch kind {
	case HarnessKindClaude:
		pointer = "/claudeAiOauth/refreshToken"
	case HarnessKindCodex:
		pointer = "/tokens/refresh_token"
	default:
		return false
	}
	json, err := jsonvalue.Parse(bytes)
	if err != nil {
		return false
	}
	token, ok := jvString(jvPointer(json, pointer))
	return ok && token != ""
}

// CredentialAdoptableAsCanonical reports whether the login can stand alone
// on the host. Codex API keys need no refresh grant.
func CredentialAdoptableAsCanonical(kind HarnessKind, body []byte) bool {
	if !kind.CopiesOmitRefreshToken() || CredentialHoldsRefreshToken(kind, body) {
		return true
	}
	if kind != HarnessKindCodex {
		return false
	}
	login, err := jsonvalue.Parse(body)
	if err != nil {
		return false
	}
	key, _ := jvString(jvPointer(login, "/OPENAI_API_KEY"))
	mode, _ := jvString(jvPointer(login, "/auth_mode"))
	tokens, _ := jvPointer(login, "/tokens")
	return key != "" && mode != "chatgpt" && tokens == nil
}

// museLoginExpiryMs reads Muse's Meta login access-token expiry, recorded in
// epoch seconds. A refresh moves it forward, so it both orders copies and
// says when the login runs out. A stored API key has none.
func museLoginExpiryMs(json any) (int64, bool) {
	seconds, ok := jvInt64(jvPointer(json, "/providers/meta/expires_at"))
	if !ok {
		return 0, false
	}
	return credentialCheckedMillis(seconds)
}

// CredentialFreshnessMs reads CredentialFreshness out of this harness's own
// credential JSON (a jsonvalue value).
func (kind HarnessKind) CredentialFreshnessMs(json any) (int64, bool) {
	switch kind {
	case HarnessKindAntigravity:
		token, _ := jvGet(json, "token")
		expiry, ok := jvString(jvGet(token, "expiry"))
		if !ok {
			return 0, false
		}
		return credentialRFC3339Millis(expiry)
	case HarnessKindClaude:
		oauth, _ := jvGet(json, "claudeAiOauth")
		return ClaudeOAuthExpiresAtMs(oauth)
	case HarnessKindCodex:
		lastRefresh, ok := jvString(jvGet(json, "last_refresh"))
		if !ok {
			return 0, false
		}
		return credentialRFC3339Millis(lastRefresh)
	case HarnessKindKimi:
		seconds, ok := jvInt64(jvGet(json, "expires_at"))
		if !ok {
			return 0, false
		}
		return credentialCheckedMillis(seconds)
	case HarnessKindMuse, HarnessKindMuseNative:
		return museLoginExpiryMs(json)
	case HarnessKindGrok:
		grants, ok := json.(jsonvalue.Object)
		if !ok {
			return 0, false
		}
		var latest int64
		found := false
		for _, key := range grants.Keys() {
			grant, _ := grants.Get(key)
			expiresAt, ok := jvString(jvGet(grant, "expires_at"))
			if !ok {
				continue
			}
			if expiry, ok := credentialRFC3339Millis(expiresAt); ok && (!found || expiry > latest) {
				latest, found = expiry, true
			}
		}
		return latest, found
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindMcode, HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		// OpenCode's logins live in its database, which no copy orders, and DSH
		// has no login. Copilot's `config.json` records a token with no
		// refresh or expiry to order copies by.
		return 0, false
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(kind)))
}

// ClaudeOAuthExpiresAtMs is the `expiresAt` of a Claude login's
// `claudeAiOauth` object (a jsonvalue value), in epoch milliseconds. It is the
// one reading of that field: a JSON integer, or a string holding one.
// Anything else is unknown.
func ClaudeOAuthExpiresAtMs(oauth any) (int64, bool) {
	value, ok := jvGet(oauth, "expiresAt")
	if text, isText := value.(string); isText {
		number, err := strconv.ParseInt(text, 10, 64)
		return number, err == nil
	}
	return jvInt64(value, ok)
}

// CredentialExpiryMs reads CredentialExpiry out of this harness's own
// credential JSON (a jsonvalue value).
func (kind HarnessKind) CredentialExpiryMs(json any) (int64, bool) {
	switch kind {
	case HarnessKindClaude:
		oauth, _ := jvGet(json, "claudeAiOauth")
		return ClaudeOAuthExpiresAtMs(oauth)
	case HarnessKindCodex:
		token, ok := codexChatGPTAccessToken(json)
		if !ok {
			return 0, false
		}
		return jwtExpiryMillis(token)
	case HarnessKindKimi:
		seconds, ok := jvInt64(jvGet(json, "expires_at"))
		if !ok {
			return 0, false
		}
		return credentialCheckedMillis(seconds)
	case HarnessKindMuse, HarnessKindMuseNative:
		return museLoginExpiryMs(json)
	case HarnessKindGrok, HarnessKindOpenCode, HarnessKindDsh, HarnessKindAntigravity, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		// None of the others has a proactive-refresh path, so none reports an
		// expiry Hel would act on: each refreshes its own tokens on demand.
		return 0, false
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(kind)))
}

// NativeLoginCommand is the harness CLI's own interactive login command.
//
// Verified against the locally installed CLIs with `--help`: `codex login`,
// `claude auth login` (there is no bare `claude login`), `kimi login`,
// `grok login`, `muse login`, and `opencode auth login`.
func (kind HarnessKind) NativeLoginCommand() (string, []string) {
	var arguments []string
	switch kind {
	case HarnessKindClaude, HarnessKindOpenCode:
		arguments = []string{"auth", "login"}
	case HarnessKindCodex, HarnessKindKimi, HarnessKindGrok, HarnessKindMuse, HarnessKindMuseNative,
		HarnessKindCopilot, HarnessKindRiver:
		arguments = []string{"login"}
	case HarnessKindDsh, HarnessKindMcode, HarnessKindVibe:
		// dsh-acp has no login; its profiles authenticate with an API key,
		// so LoginCommand refuses before this is reached.
		arguments = []string{}
	case HarnessKindAntigravity:
		arguments = []string{"acp", "--login", "--disable-telemetry"}
	}
	return kind.CLIBinaryName(), arguments
}

// jwtExpiryMillis is the `exp` claim of a JWT, in epoch milliseconds.
//
// Only the payload is read, and only for its expiry. The signature is the
// issuer's business; Hel never accepts the token on anyone's behalf, so there
// is nothing here for a forged claim to unlock beyond an early refresh.
func jwtExpiryMillis(token string) (int64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return 0, false
	}
	expiry, ok := jvInt64(jvGet(jwtObject(parts[1]), "exp"))
	if !ok {
		return 0, false
	}
	return credentialCheckedMillis(expiry)
}

// jwtObject decodes a header or payload. These unverified values are
// hints for refresh and cache partitioning only, never authorization.
func jwtObject(encoded string) jsonvalue.Object {
	// Go's decoder skips newlines, which Rust's base64 refuses.
	if strings.ContainsAny(encoded, "\r\n") {
		return nil
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil
	}
	value, err := jsonvalue.Parse(decoded)
	if err != nil {
		return nil
	}
	object, _ := value.(jsonvalue.Object)
	return object
}

// QuotaLoginAccount is the account a parsed login file names, read without
// any network call: Codex's ChatGPT workspace and member, or Antigravity's
// lowercased email. It only tells logins in one profile home apart. Every
// other harness, a Codex API-key login, and a login with no well-formed,
// nonblank identifier give false ("unknown").
func QuotaLoginAccount(kind HarnessKind, login any) (string, bool) {
	switch kind {
	case HarnessKindCodex:
		if codexAPIKeyLogin(login) {
			return "", false
		}
		return codexQuotaLoginAccount(login)
	case HarnessKindAntigravity:
		if email, ok := nonblankLoginString(jvGet(login, "id_token_email")); ok {
			return normalizedLoginEmail(email)
		}
		claims := identityJWTClaims(jvGet(login, "id_token"))
		if email, ok := nonblankLoginString(jvGet(claims, "email")); ok {
			return normalizedLoginEmail(email)
		}
	default:
		return "", false
	}
	return "", false
}

// Members can have separate allowances in the same workspace. Without
// a workspace, only the explicit ChatGPT user ID identifies a login.
func codexQuotaLoginAccount(login any) (string, bool) {
	const auth = "/https:~1~1api.openai.com~1auth/"
	tokens := [...]jsonvalue.Object{
		identityJWTClaims(jvPointer(login, "/tokens/id_token")),
		identityJWTClaims(jvPointer(login, "/tokens/access_token")),
	}
	claim := func(pointer string) string {
		for _, claims := range tokens {
			if value, ok := nonblankLoginString(jvPointer(claims, pointer)); ok {
				return value
			}
		}
		return ""
	}
	account, ok := nonblankLoginString(jvPointer(login, "/tokens/account_id"))
	if !ok {
		account = claim(auth + "chatgpt_account_id")
	}
	member := claim(auth + "chatgpt_user_id")
	if account == "" && member == "" {
		return "", false
	}
	if member == "" {
		member = claim("/sub")
	}
	var email string
	if member == "" {
		text, _ := jvString(jvGet(tokens[0], "email"))
		email, _ = normalizedLoginEmail(text)
	}
	// Quote each opaque component so scope and field boundaries are unambiguous.
	return fmt.Sprintf("%q %q %q", account, member, email), true
}

func nonblankLoginString(value any, ok bool) (string, bool) {
	text, ok := jvString(value, ok)
	return text, ok && strings.TrimSpace(text) != ""
}

func identityJWTClaims(value any, ok bool) jsonvalue.Object {
	token, ok := jvString(value, ok)
	if !ok {
		return nil
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[2] == "" || jwtObject(parts[0]) == nil || strings.ContainsAny(parts[2], "\r\n") {
		return nil
	}
	if _, err := base64.RawURLEncoding.Strict().DecodeString(parts[2]); err != nil {
		return nil
	}
	return jwtObject(parts[1])
}

// normalizedLoginEmail trims and ASCII-lowercases an address, so an email
// and the same address in a legacy ID token agree. Anything other than one
// local part, one "@" and one domain, with no space or control character,
// is refused.
func normalizedLoginEmail(email string) (string, bool) {
	email = strings.TrimSpace(email)
	local, domain, found := strings.Cut(email, "@")
	if !found || local == "" || domain == "" || strings.Contains(domain, "@") ||
		strings.ContainsFunc(email, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", false
	}
	return ASCIILowercase(email), true
}

// credentialRFC3339Millis parses an RFC 3339 timestamp as chrono's
// parse_from_rfc3339 does, in epoch milliseconds.
func credentialRFC3339Millis(text string) (int64, bool) {
	instant, ok := ParseChronoRFC3339(text)
	if !ok {
		return 0, false
	}
	return instant.UnixMilli(), true
}

// ValidateCredentialPayload rejects anything that is not a plausible
// credential document before it replaces a canonical file or lands in a
// session home.
func ValidateCredentialPayload(kind HarnessKind, bytes []byte) error {
	if len(bytes) == 0 {
		return errors.New("credential payload is empty")
	}
	if len(bytes) > MaxCredentialBytes {
		return fmt.Errorf("credential payload is %d bytes, above the %d byte limit", len(bytes), MaxCredentialBytes)
	}
	if !utf8.Valid(bytes) {
		return errors.New("credential payload is not valid UTF-8")
	}
	if _, ok := credentialJSON(kind, bytes); !ok {
		return errors.New("credential payload is not JSON")
	}
	return nil
}

// credentialJSON is a harness's credential file as plain JSON, or false when
// it is not JSON. Copilot CLI's `config.json` opens with `//` comment lines
// ("User settings belong in settings.json." and "This file is managed
// automatically.") before its JSON object, so comments are dropped first for
// Copilot. Every other harness's file is plain JSON.
func credentialJSON(kind HarnessKind, bytes []byte) ([]byte, bool) {
	if kind == HarnessKindCopilot {
		standard, err := hujson.Standardize(slices.Clone(bytes))
		if err != nil {
			return nil, false
		}
		bytes = standard
	}
	return bytes, json.Valid(bytes)
}

// CredentialIsJSON reports whether bytes are a harness's credential file
// parsed as that harness writes it (CopilotConfigHasLogin's comment lines
// included).
func CredentialIsJSON(kind HarnessKind, bytes []byte) bool {
	_, ok := credentialJSON(kind, bytes)
	return ok
}

// CopilotConfigHasLogin reports whether a Copilot CLI `config.json` holds a
// stored login: a non-empty `authTokens` object, which `copilot login` writes
// when it does not use an OS credential store. The file exists without one
// from Copilot's first launch on.
func CopilotConfigHasLogin(bytes []byte) bool {
	standard, ok := credentialJSON(HarnessKindCopilot, bytes)
	if !ok {
		return false
	}
	var config struct {
		AuthTokens map[string]json.RawMessage `json:"authTokens"`
	}
	return json.Unmarshal(standard, &config) == nil && len(config.AuthTokens) > 0
}

// CopilotStoreLoginInHome makes Copilot CLI in home keep its login in
// home's `config.json`, where sessions read it, instead of an OS credential
// store: it sets `storeTokenPlaintext` in home's `settings.json`, keeping
// the file's comments. It returns the settings file and whether it changed.
func CopilotStoreLoginInHome(home string) (string, bool, error) {
	path := filepath.Join(home, "settings.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		data = []byte("{}\n")
	} else if err != nil {
		return path, false, err
	}
	settings, err := hujson.Parse(data)
	if err != nil {
		return path, false, fmt.Errorf("parse %s: %w", path, err)
	}
	standard := settings.Clone()
	standard.Standardize()
	var current struct {
		StoreTokenPlaintext bool `json:"storeTokenPlaintext"`
	}
	if err := json.Unmarshal(standard.Pack(), &current); err != nil {
		return path, false, fmt.Errorf("parse %s: %w", path, err)
	}
	if current.StoreTokenPlaintext {
		return path, false, nil
	}
	if err := settings.Patch([]byte(`[{"op":"add","path":"/storeTokenPlaintext","value":true}]`)); err != nil {
		return path, false, fmt.Errorf("set storeTokenPlaintext in %s: %w", path, err)
	}
	if err := CreateCredentialDirectory(home); err != nil {
		return path, false, err
	}
	return path, true, AtomicWriteExisting(path, settings.Pack())
}

// LoginStatus is how a profile's harness login stands. It serializes as
// serde's externally tagged enum: `"SignedIn"`, or `{"NotRequired":"..."}`.
//
//sumtype:decl
type LoginStatus interface {
	isLoginStatus()
	// Label is short text for a settings row, without a trailing period.
	Label() string
}

// LoginStatusSignedIn: a credential the harness can start from is present.
type LoginStatusSignedIn struct{}

// LoginStatusExpired: a credential is present but its recorded expiry has
// passed. The harness may still refresh it on the next turn.
type LoginStatusExpired struct{}

// LoginStatusSignedOut: this profile uses a harness login and no credential
// is present.
type LoginStatusSignedOut struct{}

// LoginStatusNotRequired: this profile authenticates without an interactive
// harness login.
type LoginStatusNotRequired struct{ Detail string }

// LoginStatusUnknown: the status could not be read, or the harness keeps it
// somewhere this process cannot inspect.
type LoginStatusUnknown struct{ Detail string }

func (LoginStatusSignedIn) isLoginStatus()    {}
func (LoginStatusExpired) isLoginStatus()     {}
func (LoginStatusSignedOut) isLoginStatus()   {}
func (LoginStatusNotRequired) isLoginStatus() {}
func (LoginStatusUnknown) isLoginStatus()     {}

func (LoginStatusSignedIn) Label() string      { return l10n.T("signed in") }
func (LoginStatusExpired) Label() string       { return l10n.T("credential expired") }
func (LoginStatusSignedOut) Label() string     { return l10n.T("signed out") }
func (s LoginStatusNotRequired) Label() string { return s.Detail }
func (s LoginStatusUnknown) Label() string     { return s.Detail }

func (LoginStatusSignedIn) MarshalJSON() ([]byte, error)  { return []byte(`"SignedIn"`), nil }
func (LoginStatusExpired) MarshalJSON() ([]byte, error)   { return []byte(`"Expired"`), nil }
func (LoginStatusSignedOut) MarshalJSON() ([]byte, error) { return []byte(`"SignedOut"`), nil }

func (s LoginStatusNotRequired) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"NotRequired": s.Detail})
}

func (s LoginStatusUnknown) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"Unknown": s.Detail})
}

// UnmarshalLoginStatus decodes serde's externally tagged LoginStatus.
func UnmarshalLoginStatus(data []byte) (LoginStatus, error) {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		switch text {
		case "SignedIn":
			return LoginStatusSignedIn{}, nil
		case "Expired":
			return LoginStatusExpired{}, nil
		case "SignedOut":
			return LoginStatusSignedOut{}, nil
		case "NotRequired", "Unknown":
			return nil, fmt.Errorf("invalid type: unit variant, expected newtype variant")
		}
		return nil, fmt.Errorf("unknown variant `%s`, expected one of `SignedIn`, `Expired`, `SignedOut`, `NotRequired`, `Unknown`", text)
	}
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return nil, fmt.Errorf("invalid type: expected enum LoginStatus: %w", err)
	}
	if len(tagged) != 1 {
		return nil, errors.New("invalid type: map, expected map with a single key")
	}
	for variant, body := range tagged {
		switch variant {
		case "SignedIn", "Expired", "SignedOut":
			if string(bytes.TrimSpace(body)) != "null" {
				return nil, errors.New("invalid type: expected unit variant")
			}
			return UnmarshalLoginStatus([]byte(strconv.Quote(variant)))
		case "NotRequired", "Unknown":
			var detail string
			if err := json.Unmarshal(body, &detail); err != nil {
				return nil, err
			}
			if variant == "NotRequired" {
				return LoginStatusNotRequired{Detail: detail}, nil
			}
			return LoginStatusUnknown{Detail: detail}, nil
		default:
			return nil, fmt.Errorf("unknown variant `%s`, expected one of `SignedIn`, `Expired`, `SignedOut`, `NotRequired`, `Unknown`", variant)
		}
	}
	return nil, errors.New("invalid type: expected enum LoginStatus")
}

type CredentialSnapshot struct {
	Present          bool
	Fingerprint      string
	FreshnessEpochMs *int64
}

func CredentialSnapshotAbsent() CredentialSnapshot {
	return CredentialSnapshot{}
}

func CredentialSnapshotOf(kind HarnessKind, bytes []byte) CredentialSnapshot {
	snapshot := CredentialSnapshot{Present: true, Fingerprint: CredentialFingerprint(bytes)}
	if freshness, ok := CredentialFreshness(kind, bytes); ok {
		snapshot.FreshnessEpochMs = &freshness
	}
	return snapshot
}

// Equal compares snapshots by value, as Rust's PartialEq does.
func (s CredentialSnapshot) Equal(other CredentialSnapshot) bool {
	if (s.FreshnessEpochMs == nil) != (other.FreshnessEpochMs == nil) {
		return false
	}
	if s.FreshnessEpochMs != nil && *s.FreshnessEpochMs != *other.FreshnessEpochMs {
		return false
	}
	return s.Present == other.Present && s.Fingerprint == other.Fingerprint
}

type SyncAction int

const (
	// SyncActionPush installs the canonical copy into the session.
	SyncActionPush SyncAction = iota
	// SyncActionPull adopts the session's copy as canonical.
	SyncActionPull
	// SyncActionNone: the copies already agree, or nothing can be decided.
	SyncActionNone
)

// Reconcile decides which way a profile's canonical copy and one session's
// copy converge.
//
// When both sides are present, differ, and neither reports freshness, Hel
// refuses to guess: file modification times are not a reliable proxy for
// grant age across a container boundary.
func Reconcile(canonical, session *CredentialSnapshot) SyncAction {
	switch {
	case !canonical.Present && !session.Present:
		return SyncActionNone
	case canonical.Present && !session.Present:
		return SyncActionPush
	case !canonical.Present && session.Present:
		return SyncActionPull
	case canonical.Fingerprint == session.Fingerprint:
		return SyncActionNone
	}
	switch c, s := canonical.FreshnessEpochMs, session.FreshnessEpochMs; {
	case c != nil && s != nil && *c > *s:
		return SyncActionPush
	case c != nil && s != nil && *s > *c:
		return SyncActionPull
	case c != nil && s == nil:
		return SyncActionPush
	case c == nil && s != nil:
		return SyncActionPull
	}
	return SyncActionNone
}

// ReadCredentialFile reads a credential file, treating "not there" as a
// snapshot rather than an error. A directory or unreadable file is an error
// worth surfacing.
func ReadCredentialFile(kind HarnessKind, path string) (CredentialSnapshot, []byte, error) {
	fileKind, bytes, err := ReadRegularFile(path)
	if err != nil {
		return CredentialSnapshot{}, nil, fmt.Errorf("read credentials %s: %w", path, err)
	}
	if fileKind == RegularFileAbsent {
		return CredentialSnapshotAbsent(), []byte{}, nil
	}
	if fileKind == RegularFileNotRegular {
		return CredentialSnapshot{}, nil, fmt.Errorf("credentials %s are not a regular file", path)
	}
	return CredentialSnapshotOf(kind, bytes), bytes, nil
}

// WriteCredentialFile replaces a credential file without exposing a partial
// write or widening its permissions. Refuses a symlinked destination so a
// compromised session home cannot redirect the write.
func WriteCredentialFile(kind HarnessKind, path string, bytes []byte) error {
	if _, err := prepareCredentialWrite(kind, path, bytes); err != nil {
		return err
	}
	return AtomicWriteExisting(path, bytes)
}

// AtomicWriteSecret prepares the path for a secret kept in a shared
// directory, such as the configuration directory containing secrets.toml.
func AtomicWriteSecret(path string, body []byte) error {
	if err := CreateCredentialDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return AtomicWriteExisting(path, body)
}

// CreateCredentialDirectory creates missing directories owner-only and
// syncs the path on its filesystem without changing an existing shared home.
func CreateCredentialDirectory(directory string) error {
	_, err := prepareCredentialDirectory(directory, false)
	return err
}

func prepareCredentialWrite(kind HarnessKind, path string, bytes []byte) (string, error) {
	if err := ValidateCredentialPayload(kind, bytes); err != nil {
		return "", err
	}
	if err := refuseSymlinkedToken("credential", path); err != nil {
		return "", err
	}
	parent, private := credentialParent(path)
	if !private {
		parent = "." // A bare filename doesn't make the working directory private.
	}
	return prepareCredentialDirectory(parent, private)
}

// A concurrent creator can have made any ancestor visible without syncing
// it. Sync the resolved chain on every call, including the directory
// that contains a symlinked home's real entry.
func prepareCredentialDirectory(directory string, restrict bool) (string, error) {
	if err := CreateOwnerOnlyDirectory(directory); err != nil {
		return "", err
	}
	// A private directory left at 0300 needs read permission for fsync.
	if restrict && runtime.GOOS != "windows" {
		if err := os.Chmod(directory, 0o700); err != nil {
			return "", fmt.Errorf("restrict permissions on %s: %w", directory, err)
		}
	}
	canonical, err := Canonicalize(directory)
	if err != nil {
		return "", fmt.Errorf("resolve credential directory %s: %w", directory, err)
	}
	if err := syncCredentialPath(directory, canonical); err != nil {
		return "", err
	}
	return canonical, nil
}

// A symlink's entry belongs to its containing directory, which can be
// outside the resolved credential tree. Follow the spellings of link
// targets too: a target can itself name another link.
func syncCredentialPath(directory, canonical string) error {
	visited := make(map[string]struct{})
	if err := syncDirectoryChain(canonical, true, visited); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil // No directory fsync.
	}
	absolute, err := AbsolutePath(directory)
	if err != nil || absolute == canonical {
		return err
	}
	seen := make(map[string]struct{})
	pending := []string{absolute}
	for len(pending) > 0 {
		path := strings.TrimRight(pending[len(pending)-1], "/")
		pending = pending[:len(pending)-1]
		if path == "" {
			path = "/"
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		resolved, err := Canonicalize(path)
		if err != nil {
			return err
		}
		if err := syncDirectoryChain(resolved, false, visited); err != nil {
			return err
		}
		if path == resolved {
			continue // The rest of this spelling is the physical chain.
		}
		parent, ok := pathParent(path)
		if !ok {
			continue
		}
		pending = append(pending, parent)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if ModeIsLink(info.Mode()) {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			// Keep .. until after the links before it have been followed.
			target, err = AbsolutePath(PathPush(parent, target))
			if err != nil {
				return err
			}
			pending = append(pending, target)
		}
	}
	return nil
}

// authFailurePhrases are full-phrase markers that a harness rejected the
// session's credentials. Kept tight on purpose: a false positive costs one
// redundant sync and one notice, but a noisy list would train operators to
// ignore both.
var authFailurePhrases = [9]string{
	"oauth session expired and could not be refreshed",
	"please run /login",
	"authorization grant is invalid",
	// Codex, when its refresh token is rejected (R14-1): "Your access token
	// could not be refreshed. Please log out and sign in again."
	"access token could not be refreshed",
	"log out and sign in again",
	// OpenAI, when it refuses an API key (#1160): "401 Unauthorized:
	// Incorrect API key provided: sk-...".
	"incorrect api key provided",
	// Kimi, when its stored OAuth token is refused (#1132): "Stored token for
	// \"kimi-code\" was rejected; re-login required." Its error name,
	// `OAuthUnauthorizedError`, is an identifier below.
	"re-login required",
	// Hel's own marker for a turn the bridge failed with ACP `auth_required`.
	// The bridge's wording ("Authentication required") is too generic to
	// match.
	"acp auth_required",
	// Codex ACP can refuse workspace routing while loading a parked session.
	"workspace routing discovery unauthorized (401)",
}

// authFailureIdentifiers are machine-readable authentication errors, which
// must match as complete identifiers. This avoids treating paths such as
// `authentication_error_status_code` as auth failures while still
// recognizing the codes in JSON and diagnostics.
var authFailureIdentifiers = [3]string{
	"authentication_error",
	"invalid_grant",
	"oauthunauthorizederror",
}

func containsASCIIIdentifier(text, identifier string) bool {
	isIdentifierByte := func(b byte) bool {
		return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
	}
	for offset := 0; offset+len(identifier) <= len(text); {
		found := strings.Index(text[offset:], identifier)
		if found < 0 {
			return false
		}
		start := offset + found
		end := start + len(identifier)
		if (start == 0 || !isIdentifierByte(text[start-1])) && (end == len(text) || !isIdentifierByte(text[end])) {
			return true
		}
		offset = end
	}
	return false
}

func containsAuthFailureSignature(text string) bool {
	normalized := ASCIILowercase(text)
	for _, phrase := range authFailurePhrases {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	for _, identifier := range authFailureIdentifiers {
		if containsASCIIIdentifier(normalized, identifier) {
			return true
		}
	}
	return false
}

func AuthFailureSignature(kind HarnessKind, text string) bool {
	return containsAuthFailureSignature(text)
}

// TextReportsAuthFailure is AuthFailureSignature for text whose harness is
// not known, such as a failed turn's recorded reason.
func TextReportsAuthFailure(text string) bool {
	return containsAuthFailureSignature(text)
}

// authFailureErrorKinds are error kinds a harness names beside a failed turn
// when the provider rejected its login. Codex sends `codexErrorInfo:
// "unauthorized"` (R14-1), and a turn's diagnostic keeps that kind as its
// code. Matched against the code only, never against free text, where "401
// Unauthorized" is common.
var authFailureErrorKinds = [1]string{AuthFailureKind}

// TurnDiagnosticReportsAuthFailure is whether a failed turn's diagnostic
// says the provider rejected the session's login: by its error kind, or by
// an auth failure phrase in its message. A usage limit is never one, as in
// the worker's warning label.
func TurnDiagnosticReportsAuthFailure(diagnostic *TurnDiagnostic) bool {
	if diagnostic.IsUsageLimit() {
		return false
	}
	if diagnostic.Code != nil {
		code := *diagnostic.Code
		if code == acpErrorCodeText(acp.ErrorCodeAuthRequired) {
			return true
		}
		for _, kind := range authFailureErrorKinds {
			if credentialsASCIIEqualFold(code, kind) {
				return true
			}
		}
	}
	return containsAuthFailureSignature(diagnostic.Message)
}

type CredentialSyncReason string

const (
	CredentialSyncReasonAuthenticationFailure CredentialSyncReason = "authentication_failure"
	CredentialSyncReasonEmptyPromptResponse   CredentialSyncReason = "empty_prompt_response"
)

// UnmarshalJSON accepts only the reasons serde accepts.
func (r *CredentialSyncReason) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch reason := CredentialSyncReason(text); reason {
	case CredentialSyncReasonAuthenticationFailure, CredentialSyncReasonEmptyPromptResponse:
		*r = reason
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `authentication_failure` or `empty_prompt_response`", text)
}

// CredentialSyncSignal decodes with serde's deny_unknown_fields.
type CredentialSyncSignal struct {
	Ordinal uint64               `json:"ordinal"`
	Reason  CredentialSyncReason `json:"reason"`
	// LoginFingerprint is the hash of the Claude or Codex access token the failed turn used
	// (the turn diagnostic's `login_fingerprint`). nil when the failure
	// carries none: a warning, a worker that predates the field, or a harness
	// without a token hash.
	//
	// Never serialized: an older client's copy of this struct denies unknown
	// fields and would fail to decode the session view. The daemon passes it
	// in-process only.
	LoginFingerprint *string `json:"-"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (s *CredentialSyncSignal) UnmarshalJSON(data []byte) error {
	var fields struct {
		Ordinal *uint64               `json:"ordinal"`
		Reason  *CredentialSyncReason `json:"reason"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	if fields.Ordinal == nil {
		return errors.New("missing field `ordinal`")
	}
	if fields.Reason == nil {
		return errors.New("missing field `reason`")
	}
	*s = CredentialSyncSignal{Ordinal: *fields.Ordinal, Reason: *fields.Reason}
	return nil
}

type CredentialSyncCause struct {
	SessionID string
	Ordinal   uint64
	Reason    CredentialSyncReason
	// LoginFingerprint is the failed turn's Claude or Codex access-token hash, as in
	// CredentialSyncSignal.
	LoginFingerprint *string
}

// CredentialSyncCauseForFailedTurn is the cause a turn that failed on its
// login gives, or nil.
func CredentialSyncCauseForFailedTurn(sessionID string, turn *MaterializedTurnOutcome) *CredentialSyncCause {
	if !TurnFailedOnLogin(turn) {
		return nil
	}
	cause := &CredentialSyncCause{
		SessionID: sessionID,
		Ordinal:   turn.CompletedOrdinal,
		Reason:    CredentialSyncReasonAuthenticationFailure,
	}
	if turn.Diagnostic != nil && turn.Diagnostic.LoginFingerprint != nil {
		fingerprint := *turn.Diagnostic.LoginFingerprint
		cause.LoginFingerprint = &fingerprint
	}
	return cause
}

// ReadLoginUnderNativeLock runs read while holding the native lock every
// writer of the profile's login takes (the renewer holds it for its whole
// exchange with the provider), so a renewal in progress finishes first and
// read sees the login it wrote. False when the lock could not be taken
// within lockWait: the answer is unknown, never a reading of a login that is
// about to change.
func ReadLoginUnderNativeLock[T any](ctx context.Context, kind HarnessKind, store *HarnessLoginStore, lockWait time.Duration, read func() T) (T, bool) {
	var zero T
	marker, err := (*store).LockMarker()
	if err != nil {
		slog.Warn("could not find the login's lock directory", "error", err)
		return zero, false
	}
	guard, err := CredentialWriteGuardAcquireWithin(ctx, kind, marker, lockWait)
	if err != nil {
		slog.Info("could not take the login lock; the login's identity is unknown", "error", err)
		return zero, false
	}
	value, err := SpawnBlockingIn(ctx, func() T {
		defer guard.Release()
		return read()
	}).Join(ctx)
	if err != nil {
		slog.Warn("the locked login read stopped", "error", err)
		return zero, false
	}
	return value, true
}

// AuthenticationVerdict is what an authentication failure means, decided
// once against the profile's current login (#1547). Every consumer (the
// push, the refusal, the notice) reads this answer instead of comparing
// logins on its own snapshot.
type AuthenticationVerdict int

const (
	// AuthenticationVerdictLoginRenewed: the failed token is no longer the
	// profile's: the login was renewed under the session. The current login
	// is pushed and the turn retries.
	AuthenticationVerdictLoginRenewed AuthenticationVerdict = iota
	// AuthenticationVerdictCurrentLoginRefused: the failed token is still
	// the profile's current one: the provider refused the current login.
	AuthenticationVerdictCurrentLoginRefused
	// AuthenticationVerdictUnknown: either side's token identity is missing.
	// Never grounds for a refusal.
	AuthenticationVerdictUnknown
)

// ClassifyAuthenticationFailure answers: is the access token that failed
// still the profile's current access token?
func ClassifyAuthenticationFailure(failedToken, currentToken *string) AuthenticationVerdict {
	switch {
	case failedToken == nil || currentToken == nil:
		return AuthenticationVerdictUnknown
	case *failedToken == *currentToken:
		return AuthenticationVerdictCurrentLoginRefused
	default:
		return AuthenticationVerdictLoginRenewed
	}
}

// RelayEventLoginFingerprint is the failed turn's access-token hash, when
// this event is a failed prompt.
func RelayEventLoginFingerprint(event *RelayEvent) (string, bool) {
	diagnostic, ok := relayEventFailedPromptDiagnostic(event)
	if !ok || !TurnDiagnosticReportsAuthFailure(diagnostic) || diagnostic.LoginFingerprint == nil {
		return "", false
	}
	return *diagnostic.LoginFingerprint, true
}

// RelayEventCredentialSyncReason detects a reason for immediate credential
// reconciliation only in relay observations originating from the harness:
// its warnings, its agent text, and the diagnostic of a turn it failed.
// Durable prompt commands are deliberately excluded, so user text cannot
// trigger a sync.
//
// The failed turn counts on its own because the worker leaves out a warning
// that only repeats the harness's last agent message (R14-1).
func RelayEventCredentialSyncReason(event *RelayEvent) (CredentialSyncReason, bool) {
	if diagnostic, ok := relayEventFailedPromptDiagnostic(event); ok {
		if TurnDiagnosticReportsAuthFailure(diagnostic) {
			return CredentialSyncReasonAuthenticationFailure, true
		}
		return "", false
	}
	switch observation := event.Observation.(type) {
	case RelayObservationWarning:
		return relayWarningCredentialSyncReason(observation.Message)
	case *RelayObservationWarning:
		return relayWarningCredentialSyncReason(observation.Message)
	case RelayObservationSessionUpdate:
		return sessionUpdateCredentialSyncReason(&observation.Update)
	case *RelayObservationSessionUpdate:
		return sessionUpdateCredentialSyncReason(&observation.Update)
	default:
		return "", false
	}
}

func EventsReportAuthFailure(kind HarnessKind, events []RelayEvent) bool {
	for index := range events {
		if reason, ok := RelayEventCredentialSyncReason(&events[index]); ok &&
			reason == CredentialSyncReasonAuthenticationFailure {
			return true
		}
	}
	return false
}

// LoginCommand builds the harness's own interactive login command for a
// profile whose sessions run at sites (Config.SessionSites), or says why
// signing in helps none of them (HarnessProfile.SignInScheme).
//
// Verified against the locally installed CLIs with `--help`: `codex login`,
// `claude auth login` (there is no bare `claude login`), `kimi login`,
// `grok login`, and `muse login`.
func LoginCommand(profile *HarnessProfile, sites []SessionSite) (string, []string, error) {
	if profile.Kind == HarnessKindRiver {
		if err := profile.ValidateRiverProfile(); err != nil {
			return "", nil, err
		}
	}
	scheme, _ := profile.SignInScheme(sites)
	switch scheme := scheme.(type) {
	case AuthSchemeApiKey:
		return "", nil, fmt.Errorf("this profile authenticates with the %s API key, from its `environment` entry, a runtime's environment or the environment Mjolnir started with, so it has no interactive login", scheme.EnvKey)
	case AuthSchemeInlineApiKey:
		return "", nil, errors.New("this profile inlines its provider API key in its Codex `config.toml`, so it has no interactive login")
	case AuthSchemeAws:
		return "", nil, fmt.Errorf("this profile authenticates with %s, so it has no interactive login", scheme.Provider)
	case AuthSchemeCloudProvider:
		return "", nil, fmt.Errorf("this profile authenticates with %s, so it has no interactive login", scheme.Provider)
	case AuthSchemeNoAuthentication:
		return "", nil, errors.New("this profile's built-in provider does not require an interactive login")
	case AuthSchemeDaemon, AuthSchemeNativeLogin, AuthSchemeNativeLoginStore:
		command, arguments := NativeLoginCommand(profile)
		return command, arguments, nil
	}
	panic(fmt.Sprintf("unclassified auth scheme %T", scheme))
}

// NativeLoginCommand is the harness CLI's own login command, ignoring how
// the profile actually authenticates.
//
// Setup discovery uses this to find an installed CLI before any profile
// exists, where "this profile needs no login" is not a useful answer: it
// only wants the program name to run `--version` against.
func NativeLoginCommand(profile *HarnessProfile) (string, []string) {
	command, arguments := profile.Kind.NativeLoginCommand()
	return command, append(arguments, profile.Kind.HomeCLIArgs(profile.Home)...)
}

// CredentialSyncTarget is one live session the coordinator may reconcile
// with its profile.
type CredentialSyncTarget struct {
	SessionID string
	ProfileID string
	Harness   HarnessKind
	// ProfileHome is the controller-side canonical home for the profile.
	ProfileHome string
	// SkillSources is the canonical user skills sources on the controller
	// host.
	SkillSources SkillSources
	// SkipsLoginFileSync is true when the profile has no harness login file
	// to synchronize. Such a profile has no credential file to exchange with
	// the session, so only skills and the GitHub token are reconciled.
	SkipsLoginFileSync bool
	// AwsCredentials is the host AWS chain provisioned into this isolated
	// session, when selected.
	AwsCredentials *AwsCredentialSource
	// SyncGithubToken is whether the sync keeps the session's GitHub token
	// current. It is false only for a session created without GitHub
	// credentials; local sessions receive the token too.
	SyncGithubToken bool
	// Github is the controller-owned source for this session's GitHub
	// credential. Included in target identity so a reload invalidates
	// obsolete reconciliation.
	Github GithubConfig
	// HostOS is the system of the session's host, whose name rules decide
	// how a profile signs in there.
	HostOS SshHostOs
	// SkillsScope is the target-derived availability of the host CLI skill.
	SkillsScope SkillsScope
	// Spec is the reconnect command for the session's worker proxy.
	Spec CommandSpec
}

// Equal compares targets by value, as Rust's PartialEq does.
func (t *CredentialSyncTarget) Equal(other *CredentialSyncTarget) bool {
	return credentialsValueEqual(reflect.ValueOf(*t), reflect.ValueOf(*other))
}

type CredentialSyncAction int

const (
	// CredentialSyncActionPushed: the canonical copy replaced the session's
	// copy.
	CredentialSyncActionPushed CredentialSyncAction = iota
	// CredentialSyncActionPulled: the session's fresher copy became
	// canonical.
	CredentialSyncActionPulled
	// CredentialSyncActionSkillsPushed: the canonical skills trees replaced
	// the session's trees. Skills sync is push-only: the controller-side
	// profile home stays authoritative.
	CredentialSyncActionSkillsPushed
	// CredentialSyncActionGithubTokenPushed: the controller's current GitHub
	// token replaced the session copy.
	CredentialSyncActionGithubTokenPushed
	// CredentialSyncActionGithubTokenRemoved: a stale session token was
	// removed because the controller has none.
	CredentialSyncActionGithubTokenRemoved
	// CredentialSyncActionAwsCredentialsPushed: the controller's AWS
	// credentials replaced the session's. This is not a harness login: a
	// worker holding a rejected login has nothing to retry with after it.
	CredentialSyncActionAwsCredentialsPushed
	// CredentialSyncActionAwsCredentialsRemoved: the session's AWS
	// credentials were withdrawn, because the profile requires role-scoped
	// credentials and none could be issued.
	CredentialSyncActionAwsCredentialsRemoved
	// CredentialSyncActionSlopcopLoginPushed: the host's slopcop login
	// replaced the session copy.
	CredentialSyncActionSlopcopLoginPushed
	// CredentialSyncActionSlopcopLoginRemoved: the session copy was removed
	// because the host is signed out.
	CredentialSyncActionSlopcopLoginRemoved
)

// SyncStep is one of the independent steps of one session's sync. Each
// fails on its own, and a result can say that a step is fine again only if
// it checked that step. Steps are ordered as declared.
type SyncStep int

const (
	// SyncStepSession is not a step: the session's whole sync failed (its
	// connection, say) before any step ran. Reported without a step.
	SyncStepSession SyncStep = iota
	// SyncStepAws is the AWS credentials, renewed by the
	// session's own task.
	SyncStepAws
	SyncStepHarnessLogin
	SyncStepSkills
	SyncStepGithubToken
	SyncStepSlopcop
)

// StepFailure is one step that failed while the others ran.
type StepFailure struct {
	Step SyncStep
	// Detail is what failed, beginning with the step's name.
	Detail string
}

type CredentialSyncOutcome struct {
	SessionID string
	// CurrentAccessToken is the hash of the access token in the profile's
	// login as this sync read it (Claude only). With the failed turn's hash
	// it decides what an authentication failure means; see
	// ClassifyAuthenticationFailure.
	CurrentAccessToken *string
	// UnchangedLogin is the login that initially matched the failing
	// session without any credential mutation. Refusal evidence must refer to
	// this observation, never to a later reading of the profile's login.
	UnchangedLogin LoginFingerprint
	// Actions and Failure are Rust's `outcome: Result<Vec<_>, String>`:
	// every action taken for the session, or (Failure set) why the reconcile
	// failed. An empty action list means the copies already agreed.
	Actions []CredentialSyncAction
	Failure *string
	// StepFailures are steps of the sync that failed while the others ran,
	// such as the AWS credentials. Actions then still lists what the other
	// steps did, so their work is counted and reported.
	StepFailures []StepFailure
}

// FailureText is the step failures as one line, for a log or a test.
func (o *CredentialSyncOutcome) FailureText() (string, bool) {
	if len(o.StepFailures) == 0 {
		return "", false
	}
	details := make([]string, len(o.StepFailures))
	for index, failure := range o.StepFailures {
		details[index] = failure.Detail
	}
	return strings.Join(details, "; "), true
}

// CredentialSyncResult is reported to the UI loops only when something
// happened: an action was taken, a session failed, or an on-demand sync
// finished with nothing to do.
type CredentialSyncResult struct {
	ProfileID string
	// Trigger is the session event that asked for an immediate sync, when
	// any.
	Trigger *CredentialSyncCause
	// Failure: the whole reconcile stopped before it could report
	// per-session outcomes. Kept separate so the failure is reported, never
	// dropped.
	Failure *string
	// Partial: the result covers only the sessions in Outcomes (one session's
	// AWS renewal), not the whole profile: a failure it does not mention is
	// not thereby over.
	Partial  bool
	Outcomes []CredentialSyncOutcome
}

// CredentialSyncFailure is one failure CredentialSyncResult.Failures lists.
type CredentialSyncFailure struct {
	SessionID string
	// Step is nil for a session whose whole sync failed.
	Step   *SyncStep
	Detail string
}

// AuthenticationVerdict is what the triggering authentication failure
// meant, from the profile's login as this sync read it. False when the sync
// was not triggered by an authentication failure or did not reach the
// triggering session.
func (r *CredentialSyncResult) AuthenticationVerdict() (AuthenticationVerdict, bool) {
	cause := r.Trigger
	if cause == nil || cause.Reason != CredentialSyncReasonAuthenticationFailure {
		return 0, false
	}
	for _, outcome := range r.Outcomes {
		if outcome.SessionID == cause.SessionID {
			return ClassifyAuthenticationFailure(cause.LoginFingerprint, outcome.CurrentAccessToken), true
		}
	}
	return 0, false
}

func (r *CredentialSyncResult) PushedTo(sessionID string) bool {
	for _, outcome := range r.Outcomes {
		if outcome.SessionID == sessionID && outcome.Failure == nil &&
			slices.Contains(outcome.Actions, CredentialSyncActionPushed) {
			return true
		}
	}
	return false
}

// Failures is every failure, with the step it belongs to (nil for a session
// whose whole sync failed).
func (r *CredentialSyncResult) Failures() []CredentialSyncFailure {
	failures := []CredentialSyncFailure{}
	for _, outcome := range r.Outcomes {
		if outcome.Failure != nil {
			failures = append(failures, CredentialSyncFailure{SessionID: outcome.SessionID, Detail: *outcome.Failure})
		}
		for _, failure := range outcome.StepFailures {
			entry := CredentialSyncFailure{SessionID: outcome.SessionID, Detail: failure.Detail}
			if failure.Step != SyncStepSession {
				step := failure.Step
				entry.Step = &step
			}
			failures = append(failures, entry)
		}
	}
	return failures
}

// Actions is the number of sessions that took at least one action of any
// kind.
func (r *CredentialSyncResult) Actions() int {
	count := 0
	for _, outcome := range r.Outcomes {
		if outcome.Failure == nil && len(outcome.Actions) > 0 {
			count++
		}
	}
	return count
}

// CredentialSessions is the number of sessions whose harness credentials
// were pushed or pulled.
func (r *CredentialSyncResult) CredentialSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionPushed || action == CredentialSyncActionPulled
	})
}

// SkillsSessions is the number of sessions whose skills trees were replaced.
func (r *CredentialSyncResult) SkillsSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionSkillsPushed
	})
}

func (r *CredentialSyncResult) GithubTokenPushedSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionGithubTokenPushed
	})
}

func (r *CredentialSyncResult) GithubTokenRemovedSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionGithubTokenRemoved
	})
}

func (r *CredentialSyncResult) SlopcopLoginPushedSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionSlopcopLoginPushed
	})
}

func (r *CredentialSyncResult) SlopcopLoginRemovedSessions() int {
	return r.countActions(func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionSlopcopLoginRemoved
	})
}

func (r *CredentialSyncResult) countActions(wanted func(CredentialSyncAction) bool) int {
	count := 0
	for _, outcome := range r.Outcomes {
		if outcome.Failure == nil && slices.ContainsFunc(outcome.Actions, wanted) {
			count++
		}
	}
	return count
}

// RejectedLogins is the profiles whose own stored login the provider has
// refused.
//
// The credential sync is what learns it: a session reported an auth failure,
// the sync reached that session, and the profile's copy was no fresher than
// the session's, so there was nothing to push that could help.
//
// A Claude refusal is recorded for exactly one access token: the failed
// turn's token, and only when it is still the profile's current token
// (ClassifyAuthenticationFailure). It ends when the profile's token differs,
// so a renewal, `mj login`, or a fresher copy pulled from another session
// clears it, and a failure of an older token never records one. Other
// harnesses report no token identity, so their refusal still holds while the
// whole login file is unchanged.
//
// The zero value is empty and ready to use.
type RejectedLogins struct {
	profiles   map[string]rejectedLoginProfile
	failures   map[string]map[uint64]*loginFailure
	deliveries map[string]*loginDelivery
	// rejections is what a worker read back from a rejected install, by
	// session. A fact about one login on one target, apart from the delivery
	// entry: a new generation of the same target replaces the entry and keeps
	// this.
	rejections map[string]*installRejection
	heldLogins map[string]workerView
	// published is the one copy of the targets the coordinator consumed
	// last: what every pass takes its targets from and what every entry
	// change is judged against. Nil before the first.
	published *TargetPublication
	// OnChange fires (while the holder's lock may be held) whenever stored
	// login-refusal, delivery, or verdict-relevant worker state changes.
	OnChange func()
}

func (r *RejectedLogins) notifyChanged() {
	if r.OnChange != nil {
		r.OnChange()
	}
}

func rejectedLoginStringPtrEqual(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// TargetPublication is one consumed publication of the credential targets,
// indexed by session. Each session's stamp is the generation at which its
// target took its present value; it carries over a publication that leaves
// the target unchanged.
type TargetPublication struct {
	generation uint64
	// targets are in published order.
	targets []CredentialSyncTarget
	// sessions is each session's position in targets and its stamp.
	sessions map[string]publishedSession
}

type publishedSession struct {
	position int
	stamp    uint64
}

// TargetPublicationUnpublished is a publication of targets no coordinator
// consumed (a pass run directly): generation 0.
func TargetPublicationUnpublished(targets []CredentialSyncTarget) *TargetPublication {
	return stampedTargetPublication(0, targets, func(*CredentialSyncTarget) uint64 { return 0 })
}

func stampedTargetPublication(
	generation uint64,
	targets []CredentialSyncTarget,
	stamp func(*CredentialSyncTarget) uint64,
) *TargetPublication {
	sessions := make(map[string]publishedSession, len(targets))
	for position := range targets {
		sessions[targets[position].SessionID] = publishedSession{
			position: position,
			stamp:    stamp(&targets[position]),
		}
	}
	return &TargetPublication{generation: generation, targets: targets, sessions: sessions}
}

func (p *TargetPublication) Generation() uint64 { return p.generation }

func (p *TargetPublication) Targets() []CredentialSyncTarget { return p.targets }

// PassTargetOf is a target of this publication as a pass holds it. A target
// the publication does not list (a test's) is at generation 0.
func (p *TargetPublication) PassTargetOf(target *CredentialSyncTarget) PassTarget {
	return PassTarget{Target: target, Generation: p.sessions[target.SessionID].stamp}
}

// PassTarget is the session's target and stamp, when it is in this
// publication.
func (p *TargetPublication) PassTarget(sessionID string) (PassTarget, bool) {
	session, ok := p.sessions[sessionID]
	if !ok {
		return PassTarget{}, false
	}
	return PassTarget{Target: &p.targets[session.position], Generation: session.stamp}, true
}

// PassTarget is a target as a pass holds it: the target and the generation it
// was taken at.
type PassTarget struct {
	Target     *CredentialSyncTarget
	Generation uint64
}

// PassTargetUnpublished is a target of no consumed publication.
func PassTargetUnpublished(target *CredentialSyncTarget) PassTarget {
	return PassTarget{Target: target, Generation: 0}
}

func (p PassTarget) stamped() Stamped[CredentialSyncTarget] {
	return Stamped[CredentialSyncTarget]{Target: p.Target, Generation: p.Generation}
}

// rejectedLoginProfile is the login a profile's refusal was recorded for:
// Rust's (HarnessKind, PathBuf, LoginFingerprint).
type rejectedLoginProfile struct {
	kind     HarnessKind
	marker   string
	identity LoginFingerprint
}

// LoginFingerprint is the identity of a login. It serializes as serde's
// snake_case externally tagged enum: `{"access_token":"..."}` or
// `{"file":"..."}`. Its variants are comparable, so two LoginFingerprint
// values compare with ==.
//
//sumtype:decl
type LoginFingerprint interface {
	isLoginFingerprint()
	Hash() string
}

type LoginFingerprintAccessToken struct{ Value string }

type LoginFingerprintFile struct{ Value string }

func (LoginFingerprintAccessToken) isLoginFingerprint() {}
func (LoginFingerprintFile) isLoginFingerprint()        {}

func (f LoginFingerprintAccessToken) Hash() string { return f.Value }
func (f LoginFingerprintFile) Hash() string        { return f.Value }

// LoginIdentity names a present login consistently across host and session.
// A Claude login without a token has no identity. Codex also supports API keys.
func LoginIdentity(kind HarnessKind, data []byte) LoginFingerprint {
	if kind == HarnessKindClaude {
		token, ok := ClaudeAccessTokenFingerprint(data)
		if !ok {
			return nil
		}
		return LoginFingerprintAccessToken{Value: token}
	}
	if kind == HarnessKindCodex {
		if token, ok := CodexAccessTokenFingerprint(data); ok {
			return LoginFingerprintAccessToken{Value: token}
		}
	}
	return LoginFingerprintFile{Value: LoginCopyFingerprint(kind, data)}
}

func (f LoginFingerprintAccessToken) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"access_token": f.Value})
}

func (f LoginFingerprintFile) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"file": f.Value})
}

// UnmarshalLoginFingerprint decodes serde's externally tagged
// LoginFingerprint.
func UnmarshalLoginFingerprint(data []byte) (LoginFingerprint, error) {
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return nil, fmt.Errorf("invalid type: expected enum LoginFingerprint: %w", err)
	}
	if len(tagged) != 1 {
		return nil, errors.New("invalid type: map, expected map with a single key")
	}
	for variant, body := range tagged {
		var value string
		switch variant {
		case "access_token", "file":
			if err := json.Unmarshal(body, &value); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown variant `%s`, expected `access_token` or `file`", variant)
		}
		if variant == "access_token" {
			return LoginFingerprintAccessToken{Value: value}, nil
		}
		return LoginFingerprintFile{Value: value}, nil
	}
	return nil, errors.New("invalid type: expected enum LoginFingerprint")
}

// LoginCopyFingerprint is the fingerprint of the login file a session holds
// for the profile login bytes: of the copy CredentialCopyForHarness makes, which
// is the file itself where copies keep the refresh token.
func LoginCopyFingerprint(kind HarnessKind, bytes []byte) string {
	return CredentialFingerprint(CredentialCopyForHarness(kind, bytes))
}

// LoginFingerprintReadFile is the identity of the login at marker, or nil
// when there is none.
func LoginFingerprintReadFile(kind HarnessKind, marker string) (LoginFingerprint, error) {
	login, _, err := LoginReadFile(kind, marker)
	return login, err
}

// LoginReadFile is LoginFingerprintReadFile with the login's expiry in epoch
// milliseconds, read from the same bytes. The expiry is nil when the login
// names none or is identified by file.
func LoginReadFile(kind HarnessKind, marker string) (LoginFingerprint, *int64, error) {
	snapshot, bytes, err := ReadCredentialFile(kind, marker)
	if err != nil {
		return nil, nil, err
	}
	if !snapshot.Present {
		return nil, nil, nil
	}
	identity := LoginIdentity(kind, bytes)
	if _, ok := identity.(LoginFingerprintAccessToken); ok {
		if expiry, ok := CredentialExpiry(kind, bytes); ok {
			return identity, &expiry, nil
		}
	}
	return identity, nil, nil
}

// LoginMatchingWakeEvidence compares both historical file identities against
// the same reading that determines the current identity.
func LoginMatchingWakeEvidence(kind HarnessKind, marker string, staged LoginFingerprintFile) (LoginFingerprint, error) {
	snapshot, data, err := ReadCredentialFile(kind, marker)
	if err != nil || !snapshot.Present {
		return nil, err
	}
	if staged.Value == snapshot.Fingerprint || staged.Value == LoginCopyFingerprint(kind, data) {
		return staged, nil
	}
	return LoginIdentity(kind, data), nil
}

// LoginFailureVerdict is the one verdict on a failed turn. Its variants are
// comparable, so two verdicts compare with ==.
//
//sumtype:decl
type LoginFailureVerdict interface {
	isLoginFailureVerdict()
}

type LoginFailureVerdictDeciding struct{}

type LoginFailureVerdictRefused struct{}

type LoginFailureVerdictRenewed struct{}

// LoginFailureVerdictRetryOwed: the login was renewed and the worker still
// owes the retry, and the new login is arriving or already held: its next
// prompt ends this failure.
type LoginFailureVerdictRetryOwed struct{}

type LoginFailureVerdictUnrefused struct{ Reason string }

func (LoginFailureVerdictDeciding) isLoginFailureVerdict()  {}
func (LoginFailureVerdictRefused) isLoginFailureVerdict()   {}
func (LoginFailureVerdictRenewed) isLoginFailureVerdict()   {}
func (LoginFailureVerdictRetryOwed) isLoginFailureVerdict() {}
func (LoginFailureVerdictUnrefused) isLoginFailureVerdict() {}

type loginFailure struct {
	profileID   string
	fingerprint *string
	// conclusion is nil until a sync concludes this failure.
	conclusion loginConclusion
}

//sumtype:decl
type loginConclusion interface {
	verdict() LoginFailureVerdict
}

type loginConclusionRefused struct{ identity LoginFingerprint }

type loginConclusionDelivered struct{ renewed bool }

type loginConclusionRenewed struct{}

type loginConclusionUnrefused struct{ reason string }

func (loginConclusionRefused) verdict() LoginFailureVerdict { return LoginFailureVerdictRefused{} }

func (c loginConclusionDelivered) verdict() LoginFailureVerdict {
	if c.renewed {
		return LoginFailureVerdictRenewed{}
	}
	return LoginFailureVerdictUnrefused{Reason: "credential reconciliation refreshed this session's login"}
}

func (loginConclusionRenewed) verdict() LoginFailureVerdict { return LoginFailureVerdictRenewed{} }

func (c loginConclusionUnrefused) verdict() LoginFailureVerdict {
	return LoginFailureVerdictUnrefused{Reason: c.reason}
}

func (f *loginFailure) matches(profileID string, cause *CredentialSyncCause) bool {
	if f.profileID != profileID || (f.fingerprint == nil) != (cause.LoginFingerprint == nil) {
		return false
	}
	return f.fingerprint == nil || *f.fingerprint == *cause.LoginFingerprint
}

// LoginDeliveryState is the current profile login's delivery to a live
// session. Its variants are comparable.
//
//sumtype:decl
type LoginDeliveryState interface {
	isLoginDeliveryState()
}

type LoginDeliveryStatePending struct{}

type LoginDeliveryStateConcluded struct{ Reason string }

func (LoginDeliveryStatePending) isLoginDeliveryState()   {}
func (LoginDeliveryStateConcluded) isLoginDeliveryState() {}

func loginDeliveryStateWorkerHoldsCurrentLogin() LoginDeliveryState {
	return LoginDeliveryStateConcluded{Reason: "worker reports holding the current login"}
}

// WorkerPublication is what a connected worker's latest publication carried.
// A worker that never reports a login (older than protocol 69, or its
// credential read failed) still publishes, with Held unknown.
type WorkerPublication struct {
	legacyCodexFile bool
	Held            *string
	// RetryIntent is the rejected login the worker still owes a retry for.
	RetryIntent *string
	// ObservedThrough is the relay ordinal the published view had applied.
	ObservedThrough uint64
}

func (p *WorkerPublication) SetProtocol(protocol *uint32) {
	p.legacyCodexFile = protocol == nil || *protocol < RelayCodexTokenIdentityProtocol
}

func NewWorkerPublication(held, retryIntent *string, observedThrough uint64) WorkerPublication {
	return WorkerPublication{Held: held, RetryIntent: retryIntent, ObservedThrough: observedThrough}
}

// workerView is a registry entry, which exists exactly while the worker is
// connected and has published since it connected; "nothing published yet"
// is the absent entry, and "published without a login" is held nil. The two
// never share a representation.
type workerView struct {
	legacyCodexFile bool
	profileID       string
	held            *string
	retryIntent     *string
	observedThrough uint64
}

type loginDelivery struct {
	copyFingerprint string
	target          CredentialSyncTarget
	// generation is the generation target was taken at.
	generation  uint64
	fingerprint string
	state       LoginDeliveryState
}

// installRejection: a worker that read back a different login already tried
// this one. The same requested login is not reinstalled unless the held copy
// changes.
type installRejection struct {
	target          CredentialSyncTarget
	copyFingerprint string
	readBack        CredentialSnapshot
}

// DeliveryState is the delivery state of the session's login, or nil.
func (r *RejectedLogins) DeliveryState(profileID, sessionID string) LoginDeliveryState {
	delivery, ok := r.deliveries[sessionID]
	if !ok || delivery.target.ProfileID != profileID {
		return nil
	}
	return delivery.state
}

// HeldLoginFingerprint is the worker's latest acknowledged login, from the
// same registry that decides if delivery is pending.
func (r *RejectedLogins) HeldLoginFingerprint(profileID, sessionID string) (string, bool) {
	held, ok := r.heldLogins[sessionID]
	if !ok || held.profileID != profileID || held.held == nil {
		return "", false
	}
	return *held.held, true
}

// ConsumeTargets: the coordinator consumed a publication of the credential
// targets. It is the only way the registry learns whose session each is, and
// the one copy passes take their targets from.
func (r *RejectedLogins) ConsumeTargets(targets []CredentialSyncTarget) *TargetPublication {
	previous := r.published
	generation := uint64(1)
	if previous != nil {
		generation = previous.generation + 1
	}
	// A session whose target is the one the previous publication held keeps
	// its stamp; any other, including one that left and came back, takes the
	// new generation.
	publication := stampedTargetPublication(generation, targets, func(target *CredentialSyncTarget) uint64 {
		if previous != nil {
			if held, ok := previous.PassTarget(target.SessionID); ok && held.Target.Equal(target) {
				return held.Generation
			}
		}
		return generation
	})
	r.published = publication
	return publication
}

// mayChange is whether pass may make change to its session's entry:
// DeliveryEntryUpdate, the one rule.
func (r *RejectedLogins) mayChange(change DeliveryChange, pass PassTarget) bool {
	current := CurrentTarget[CredentialSyncTarget]{Kind: CurrentTargetKindUnknown}
	if r.published != nil {
		current = CurrentTarget[CredentialSyncTarget]{Kind: CurrentTargetKindNotTarget}
		if held, ok := r.published.PassTarget(pass.Target.SessionID); ok {
			current = CurrentTarget[CredentialSyncTarget]{Kind: CurrentTargetKindTarget, Target: held.stamped()}
		}
	}
	var entry *Stamped[CredentialSyncTarget]
	if delivery, ok := r.deliveries[pass.Target.SessionID]; ok {
		entry = &Stamped[CredentialSyncTarget]{Target: &delivery.target, Generation: delivery.generation}
	}
	return DeliveryEntryUpdate(change, entry, current, pass.stamped(), (*CredentialSyncTarget).Equal) == EntryUpdateReplace
}

// holds compares the identity reported by the worker's protocol in either
// arrival order. Install rejections always refer to a specific copy.
func (v workerView) holds(target *CredentialSyncTarget, fingerprint, copyFingerprint string) bool {
	if v.profileID != target.ProfileID || v.held == nil {
		return false
	}
	if target.Harness == HarnessKindCodex && v.legacyCodexFile {
		fingerprint = copyFingerprint
	}
	return fingerprint != "" && *v.held == fingerprint
}

func (r *RejectedLogins) StartDelivery(pass PassTarget, fingerprint, copyFingerprint string) {
	if !r.mayChange(DeliveryChangeRegister, pass) {
		return
	}
	target := pass.Target
	var state LoginDeliveryState = LoginDeliveryStatePending{}
	if r.heldLogins[target.SessionID].holds(target, fingerprint, copyFingerprint) {
		state = loginDeliveryStateWorkerHoldsCurrentLogin()
	}
	// The rejection is evidence about one copy on one target. It stays while
	// both are the ones it was recorded for, whatever the generation and
	// whatever the worker holds: a worker that rejected this copy and kept
	// another with the same token still reports that token, which says
	// nothing about this copy. It goes when the copy or the target changes.
	keptRejection := r.rejections[target.SessionID].matches(target, copyFingerprint)
	if !keptRejection {
		delete(r.rejections, target.SessionID)
	}
	if _, pending := state.(LoginDeliveryStatePending); pending && keptRejection {
		if delivery, ok := r.deliveries[target.SessionID]; ok &&
			delivery.target.Equal(target) && delivery.fingerprint == fingerprint {
			// The entry follows the new generation and keeps its state.
			// Only a pending registration gets here: when the worker already
			// holds the login, the entry is replaced below.
			delivery.generation = pass.Generation
			return
		}
	}
	r.putDelivery(pass, fingerprint, copyFingerprint, state)
}

// SettleDelivery: the pass has no login to deliver to this session (the
// profile syncs no login file). The session's entry is replaced even when it
// belongs to another profile the session has left, so a wait that reads it
// for that profile ends.
func (r *RejectedLogins) SettleDelivery(pass PassTarget, reason string) {
	if r.mayChange(DeliveryChangeRegister, pass) {
		delete(r.rejections, pass.Target.SessionID)
		r.putDelivery(pass, "", "", LoginDeliveryStateConcluded{Reason: reason})
	}
}

// ConcludeDelivery: a pass records what became of its install: two writes
// with different owners. The delivery status goes to the pass's own entry
// only; an entry that is no longer the pass's is left alone. The worker's
// read-back, when it rejected the install, is a fact about one copy on one
// target, so it is kept unless the consumed publication gives the session
// another target, whatever the generation or whose entry it is now: a pass
// that registered a new generation before the reply arrived, or a session that
// is out of the list when the reply arrives and comes back unchanged, still
// does not send the login again. The caller checked the copy against the current profile.
func (r *RejectedLogins) ConcludeDelivery(pass PassTarget, fingerprint, copyFingerprint string, state LoginDeliveryState, readBack *CredentialSnapshot) {
	// Registration can advance to another copy of the same login between
	// the profile read and taking the registry lock.
	if d := r.deliveries[pass.Target.SessionID]; d != nil && d.target.Equal(pass.Target) && d.fingerprint == fingerprint && d.copyFingerprint != "" && d.copyFingerprint != copyFingerprint {
		return
	}
	if readBack != nil && copyFingerprint != "" && r.isNotRetargeted(pass.Target) {
		if r.rejections == nil {
			r.rejections = map[string]*installRejection{}
		}
		r.rejections[pass.Target.SessionID] = &installRejection{
			target:          *pass.Target,
			copyFingerprint: copyFingerprint,
			readBack:        *readBack,
		}
	}
	if r.mayChange(DeliveryChangeConclude, pass) {
		r.putDelivery(pass, fingerprint, copyFingerprint, state)
	}
}

// isNotRetargeted: the consumed publication does not give this target's
// session another target. A session that is not in it has no target to
// contradict this one, and may come back with it unchanged.
func (r *RejectedLogins) isNotRetargeted(target *CredentialSyncTarget) bool {
	if r.published == nil {
		return true
	}
	current, ok := r.published.PassTarget(target.SessionID)
	return !ok || current.Target.Equal(target)
}

func (r *RejectedLogins) putDelivery(pass PassTarget, fingerprint, copyFingerprint string, state LoginDeliveryState) {
	if r.deliveries == nil {
		r.deliveries = map[string]*loginDelivery{}
	}
	prev, hadPrev := r.deliveries[pass.Target.SessionID]
	r.deliveries[pass.Target.SessionID] = &loginDelivery{
		target:          *pass.Target,
		generation:      pass.Generation,
		fingerprint:     fingerprint,
		copyFingerprint: copyFingerprint,
		state:           state,
	}
	if !hadPrev || prev.target.ProfileID != pass.Target.ProfileID || prev.fingerprint != fingerprint || prev.state != state {
		r.notifyChanged()
	}
}

// RecordDelivery replaces the entry whatever it is, at generation 0.
// Production changes an entry only through the methods above; this is for
// fixtures.
func (r *RejectedLogins) RecordDelivery(target *CredentialSyncTarget, fingerprint, copyFingerprint string, state LoginDeliveryState, readBack *CredentialSnapshot) {
	delete(r.rejections, target.SessionID)
	if readBack != nil && copyFingerprint != "" {
		if r.rejections == nil {
			r.rejections = map[string]*installRejection{}
		}
		r.rejections[target.SessionID] = &installRejection{
			target:          *target,
			copyFingerprint: copyFingerprint,
			readBack:        *readBack,
		}
	}
	r.putDelivery(PassTargetUnpublished(target), fingerprint, copyFingerprint, state)
}

func (r *installRejection) matches(target *CredentialSyncTarget, copyFingerprint string) bool {
	return r != nil && r.target.Equal(target) && r.copyFingerprint != "" && r.copyFingerprint == copyFingerprint
}

func (r *RejectedLogins) DeliveryMismatch(target *CredentialSyncTarget, copyFingerprint string, held *CredentialSnapshot) bool {
	rejection := r.rejections[target.SessionID]
	return rejection.matches(target, copyFingerprint) && rejection.readBack.Equal(*held)
}

// ObserveWorker publishes and acknowledges under the same registry lock that
// registers deliveries. A report that arrives first is evidence for the next
// one. A nil publication means the worker disconnected or the actor retired.
//
// The worker's retry intent and the ordinal its view had applied arrive with
// the held login, from the one published view, so the hold's inputs (held
// login, retry intent, delivery state) share this registry's lock.
func (r *RejectedLogins) ObserveWorker(profileID, sessionID string, publication *WorkerPublication) {
	// No publication: the worker disconnected or the actor retired.
	if publication == nil {
		if _, existed := r.heldLogins[sessionID]; existed {
			delete(r.heldLogins, sessionID)
			r.notifyChanged()
		}
		return
	}
	if r.heldLogins == nil {
		r.heldLogins = map[string]workerView{}
	}
	prev, hadPrev := r.heldLogins[sessionID]
	next := workerView{
		legacyCodexFile: publication.legacyCodexFile,
		profileID:       profileID,
		held:            credentialsCloneString(publication.Held),
		retryIntent:     credentialsCloneString(publication.RetryIntent),
		observedThrough: publication.ObservedThrough,
	}
	r.heldLogins[sessionID] = next
	// Only treat observedThrough advancement as a verdict change when the
	// session has an active authentication failure waiting on it, so steady
	// transcript streaming does not trigger report wakes.
	changed := !hadPrev || prev.profileID != next.profileID ||
		!rejectedLoginStringPtrEqual(prev.held, next.held) ||
		!rejectedLoginStringPtrEqual(prev.retryIntent, next.retryIntent) ||
		(prev.observedThrough != next.observedThrough && len(r.failures[sessionID]) > 0)
	if publication.Held != nil {
		if delivery, ok := r.deliveries[sessionID]; ok &&
			next.holds(&delivery.target, delivery.fingerprint, delivery.copyFingerprint) &&
			delivery.state == LoginDeliveryState(LoginDeliveryStatePending{}) {
			delivery.state = loginDeliveryStateWorkerHoldsCurrentLogin()
			changed = true
		}
	}
	if changed {
		r.notifyChanged()
	}
}

func (r *RejectedLogins) RetainHeldLogins(keep func(string) bool) {
	removed := false
	for id := range r.heldLogins {
		if !keep(id) {
			delete(r.heldLogins, id)
			removed = true
		}
	}
	if removed {
		r.notifyChanged()
	}
}

func (r *RejectedLogins) RetainDeliveries(exists func(string) bool) {
	removed := false
	for id := range r.deliveries {
		if !exists(id) {
			delete(r.deliveries, id)
			removed = true
		}
	}
	for id := range r.rejections {
		if !exists(id) {
			delete(r.rejections, id)
		}
	}
	if removed {
		r.notifyChanged()
	}
	r.RetainHeldLogins(exists)
}

// UnreadableDelivery: the pass could not read the profile's login. A pass
// for the session's current target at its current generation registers first,
// readable or not: it records that on its own entry, keeping what the entry
// saved (a rejected install); and when the entry is not its own (the session
// left the list and came back, at a new generation) it replaces it with a
// concluded one, so a wait on the old entry ends.
func (r *RejectedLogins) UnreadableDelivery(pass PassTarget, reason string) {
	if r.mayChange(DeliveryChangeConclude, pass) {
		if delivery, ok := r.deliveries[pass.Target.SessionID]; ok {
			next := LoginDeliveryStateConcluded{Reason: reason}
			if delivery.state != next {
				delivery.state = next
				r.notifyChanged()
			}
		}
	} else if r.mayChange(DeliveryChangeRegister, pass) {
		r.putDelivery(pass, "", "", LoginDeliveryStateConcluded{Reason: reason})
	}
}

// EndDelivery: a pass records on its own entry that its delivery ended,
// keeping what the entry saved (a rejected install). An entry that is no
// longer the pass's is left alone.
func (r *RejectedLogins) EndDelivery(pass PassTarget, fingerprint *string, copyFingerprint, reason string) {
	if !r.mayChange(DeliveryChangeConclude, pass) {
		return
	}
	delivery, ok := r.deliveries[pass.Target.SessionID]
	if ok && (fingerprint == nil || delivery.fingerprint == *fingerprint && delivery.copyFingerprint == copyFingerprint) {
		next := LoginDeliveryStateConcluded{Reason: reason}
		if delivery.state != next {
			delivery.state = next
			r.notifyChanged()
		}
	}
}

// Accept records that the poller accepted a reconciliation for this
// failure. A later turn supersedes it even when the worker used the same
// token for both.
func (r *RejectedLogins) Accept(profileID string, cause *CredentialSyncCause) {
	if cause.Reason != CredentialSyncReasonAuthenticationFailure {
		return
	}
	if r.failures == nil {
		r.failures = map[string]map[uint64]*loginFailure{}
	}
	session, ok := r.failures[cause.SessionID]
	if !ok {
		session = map[uint64]*loginFailure{}
		r.failures[cause.SessionID] = session
	}
	if _, ok := session[cause.Ordinal]; !ok {
		session[cause.Ordinal] = &loginFailure{
			profileID:   profileID,
			fingerprint: credentialsCloneString(cause.LoginFingerprint),
		}
		r.notifyChanged()
	}
}

// WasAccepted: an authentication event can arrive as both a relay signal
// and a completed turn. Both have the same ordinal.
func (r *RejectedLogins) WasAccepted(sessionID string, ordinal uint64) bool {
	_, ok := r.failures[sessionID][ordinal]
	return ok
}

// Supersede: a preceding failure cannot be used to report a later turn.
// Warnings after a terminal failure have their own ordinals and leave it
// intact.
func (r *RejectedLogins) Supersede(sessionID string, ordinal uint64) {
	session, ok := r.failures[sessionID]
	if !ok {
		return
	}
	removed := false
	for previous := range session {
		if previous < ordinal {
			delete(session, previous)
			removed = true
		}
	}
	if len(session) == 0 {
		delete(r.failures, sessionID)
	}
	if removed {
		r.notifyChanged()
	}
}

// RetainFailures: a sync finishing after removal cannot revive a retired
// decision.
func (r *RejectedLogins) RetainFailures(keep func(string) bool) {
	removed := false
	for id := range r.failures {
		if !keep(id) {
			delete(r.failures, id)
			removed = true
		}
	}
	if removed {
		r.notifyChanged()
	}
	r.RetainDeliveries(keep)
}

// Observe takes in one finished sync of a configured profile.
func (r *RejectedLogins) Observe(result *CredentialSyncResult, profile *HarnessProfile) {
	r.Conclude(result, profile)
}

// Conclude records the reconciliation's own observation. A notice describes
// that observation, while a later projection revalidates a refusal against
// the login the profile holds then. A nil profile is one no longer
// configured; a nil verdict means the result concluded no accepted failure.
func (r *RejectedLogins) Conclude(result *CredentialSyncResult, profile *HarnessProfile) LoginFailureVerdict {
	cause := result.Trigger
	if cause == nil || cause.Reason != CredentialSyncReasonAuthenticationFailure {
		return nil
	}
	changed := false
	defer func() {
		if changed {
			r.notifyChanged()
		}
	}()
	conclusion := r.syncConclusion(result, cause, profile)
	if refused, ok := conclusion.(loginConclusionRefused); ok && profile != nil {
		entry := rejectedLoginProfile{
			kind:     profile.Kind,
			marker:   HarnessAuthenticationMarker(profile.Kind, profile.Home),
			identity: refused.identity,
		}
		if existing, ok := r.profiles[result.ProfileID]; !ok || existing != entry {
			slog.Info("credential reconciliation found the profile's login refused",
				"profile_id", result.ProfileID, "session_id", cause.SessionID)
			if r.profiles == nil {
				r.profiles = map[string]rejectedLoginProfile{}
			}
			r.profiles[result.ProfileID] = entry
			changed = true
		}
	}
	failure, ok := r.failures[cause.SessionID][cause.Ordinal]
	if !ok || !failure.matches(result.ProfileID, cause) {
		return nil
	}
	verdict := conclusion.verdict()
	failure.conclusion = conclusion
	changed = true
	return verdict
}

func (r *RejectedLogins) syncConclusion(result *CredentialSyncResult, cause *CredentialSyncCause, profile *HarnessProfile) loginConclusion {
	unrefused := func(reason string) loginConclusion { return loginConclusionUnrefused{reason: reason} }
	if result.Failure != nil {
		return unrefused(*result.Failure)
	}
	if profile == nil {
		return unrefused("the profile is no longer configured")
	}
	if profile.Kind.KeepsLoginsInDatabase() {
		return unrefused("this profile stores its login in a database")
	}
	// Only targets using a login file can return login evidence. Reading the
	// profile again here would check a different login or config.
	var reached *CredentialSyncOutcome
	for index := range result.Outcomes {
		if result.Outcomes[index].SessionID == cause.SessionID {
			reached = &result.Outcomes[index]
			break
		}
	}
	if reached == nil {
		return unrefused("credential reconciliation did not reach this session")
	}
	if reached.Failure != nil {
		return unrefused(*reached.Failure)
	}
	for _, failure := range reached.StepFailures {
		if failure.Step == SyncStepHarnessLogin || failure.Step == SyncStepSession {
			return unrefused(failure.Detail)
		}
	}
	verdict := ClassifyAuthenticationFailure(cause.LoginFingerprint, reached.CurrentAccessToken)
	if slices.ContainsFunc(reached.Actions, func(action CredentialSyncAction) bool {
		return action == CredentialSyncActionPushed || action == CredentialSyncActionPulled
	}) {
		return loginConclusionDelivered{
			renewed: profile.Kind == HarnessKindClaude && verdict == AuthenticationVerdictLoginRenewed,
		}
	}
	if profile.Kind == HarnessKindClaude && verdict == AuthenticationVerdictLoginRenewed {
		return loginConclusionRenewed{}
	}
	if reached.UnchangedLogin == nil {
		return unrefused("credential reconciliation found no unchanged login")
	}
	if profile.Kind != HarnessKindClaude {
		// Any login other than the failed token is a renewal. Without a
		// token, the unchanged file itself is the evidence.
		if cause.LoginFingerprint != nil && reached.UnchangedLogin != LoginFingerprint(LoginFingerprintAccessToken{Value: *cause.LoginFingerprint}) {
			return loginConclusionRenewed{}
		}
		return loginConclusionRefused{identity: reached.UnchangedLogin}
	}
	if cause.LoginFingerprint != nil && verdict == AuthenticationVerdictCurrentLoginRefused {
		return loginConclusionRefused{identity: LoginFingerprintAccessToken{Value: *cause.LoginFingerprint}}
	}
	return unrefused("credential reconciliation could not identify the failed login")
}

// FailureVerdict is the one verdict on a failed turn. The worker's held
// login, its retry intent and the delivery state are all read from this
// registry, which records them under one lock, so a delivery conclusion is
// never paired with an older view. No evidence for the session is unknown,
// never a hold; actorConnected says evidence is on its way.
func (r *RejectedLogins) FailureVerdict(profileID string, cause *CredentialSyncCause, current LoginFingerprint, actorConnected bool) LoginFailureVerdict {
	failure, ok := r.failures[cause.SessionID][cause.Ordinal]
	if !ok || !failure.matches(profileID, cause) {
		return LoginFailureVerdictUnrefused{Reason: "credential reconciliation has no result for this turn"}
	}
	facts := holdFacts{
		failed:         failure.fingerprint,
		conclusion:     failure.conclusion,
		delivery:       r.DeliveryState(profileID, cause.SessionID),
		actorConnected: actorConnected,
		causeOrdinal:   cause.Ordinal,
		current:        current,
	}
	if view, ok := r.heldLogins[cause.SessionID]; ok {
		facts.view = &viewFacts{
			observedThrough: view.observedThrough,
			sameProfile:     view.profileID == profileID,
			held:            view.held,
			retryIntent:     view.retryIntent,
		}
	}
	return holdVerdict(&facts)
}

func (r *RejectedLogins) WakeVerdict(staged LoginFingerprint, current LoginFingerprint) LoginFailureVerdict {
	return StagedLoginVerdict(staged, current)
}

// Refusal is why a new session on this profile would fail to sign in, while
// its login is still the one the provider refused.
func (r *RejectedLogins) Refusal(profileID string) (string, bool) {
	words, ok := r.RefusalWords(profileID)
	return words.English(), ok
}

func (r *RejectedLogins) RefusalWords(profileID string) (l10n.Message, bool) {
	entry, ok := r.profiles[profileID]
	if !ok {
		return l10n.Message{}, false
	}
	// This only re-checks a refusal that a reconciliation already
	// established, and its callers run concurrently, so it reads the login
	// without waiting for the native lock: during a renewal it can only keep
	// a refusal a moment longer, never create one.
	current, err := LoginFingerprintReadFile(entry.kind, entry.marker)
	if err != nil {
		current = nil
	}
	if r.WakeVerdict(entry.identity, current) != LoginFailureVerdict(LoginFailureVerdictRefused{}) {
		return l10n.Message{}, false
	}
	return LoginInvalidWords(profileID), true
}

type SyncTrigger struct {
	ProfileID string
	Cause     *CredentialSyncCause
}

// CredentialSyncHandle is the handle the UI loops keep. Publishing targets
// and asking for an immediate sync are both non-blocking.
type CredentialSyncHandle struct {
	Targets  *async.WatchCell[[]CredentialSyncTarget]
	Triggers *async.Unbounded[SyncTrigger]
}

func (h *CredentialSyncHandle) SetTargets(targets []CredentialSyncTarget) {
	current := h.Targets.Borrow()
	if !credentialsValueEqual(reflect.ValueOf(current), reflect.ValueOf(targets)) {
		h.Targets.SendReplace(targets)
	}
}

// SyncProfileNow reconciles one profile now instead of waiting for the next
// cycle. False when the coordinator has stopped.
func (h *CredentialSyncHandle) SyncProfileNow(profileID string, cause *CredentialSyncCause) bool {
	if err := h.Triggers.Send(SyncTrigger{ProfileID: profileID, Cause: cause}); err != nil {
		slog.Debug("credential sync request dropped because its coordinator stopped",
			"profile_id", profileID, "error", err)
		return false
	}
	return true
}

func ProfilesWithTargets(targets []CredentialSyncTarget) []string {
	profiles := []string{}
	for _, target := range targets {
		if !slices.Contains(profiles, target.ProfileID) {
			profiles = append(profiles, target.ProfileID)
		}
	}
	slices.Sort(profiles)
	return profiles
}

func Enqueue(queue *[]SyncTrigger, trigger SyncTrigger) {
	if trigger.Cause == nil && slices.ContainsFunc(*queue, func(queued SyncTrigger) bool {
		return queued.ProfileID == trigger.ProfileID
	}) {
		return
	}
	*queue = append(*queue, trigger)
}

// HarnessWithheldGithubEnvironment is the GitHub token variables the worker
// removes from every harness's environment, whichever layer sets them and
// whatever the session's GitHub credential policy: in a session, GitHub
// credentials reach only the session's own `gh` and Git launchers. A
// credential-free session also removes CredentialFreeWithheldGithubEnvironment.
var HarnessWithheldGithubEnvironment = [2]string{"GH_TOKEN", "GITHUB_TOKEN"}

// CredentialFreeWithheldGithubEnvironment is the GitHub Enterprise token
// variables the worker removes from a harness's environment only in a session
// that withholds GitHub credentials (LaunchSite.NoGithubCredentials). Other
// sessions keep them, so GitHub Enterprise `gh` use works there.
var CredentialFreeWithheldGithubEnvironment = [2]string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// HarnessWithholds reports whether the worker removes name from the
// environment of the harness at site: one of HarnessWithheldGithubEnvironment
// anywhere, or of CredentialFreeWithheldGithubEnvironment where the session
// withholds GitHub credentials. Names match under the site's rules: exact on
// POSIX, without regard to case on Windows, as RemoveEnvironmentForTarget
// matches them.
func HarnessWithholds(name string, site LaunchSite) bool {
	return withholdsAmong(HarnessWithheldGithubEnvironment[:], name, site.OS) ||
		site.NoGithubCredentials && withholdsAmong(CredentialFreeWithheldGithubEnvironment[:], name, site.OS)
}

func withholdsAmong(withheld []string, name string, target SshHostOs) bool {
	return slices.ContainsFunc(withheld, func(withheld string) bool {
		return name == withheld || target.IsWindows() && strings.EqualFold(name, withheld)
	})
}

// RemoveHarnessWithheldEnvironment removes HarnessWithheldGithubEnvironment
// from a harness's environment on this machine.
func RemoveHarnessWithheldEnvironment(environment map[string]string) {
	for _, name := range HarnessWithheldGithubEnvironment {
		RemoveEnvironmentForTarget(environment, name, ThisMachineOS())
	}
}

// GithubAuthenticationEnvironment is the authentication variables understood
// by GitHub CLI on github.com and enterprise hosts: everything a
// credential-free session withholds from its harness.
var GithubAuthenticationEnvironment = [4]string{
	HarnessWithheldGithubEnvironment[0],
	HarnessWithheldGithubEnvironment[1],
	CredentialFreeWithheldGithubEnvironment[0],
	CredentialFreeWithheldGithubEnvironment[1],
}

// RemoveGithubAuthenticationEnvironment removes them: a credential-free
// launch does so after environment composition.
func RemoveGithubAuthenticationEnvironment(environment map[string]string) {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	RemoveGithubAuthenticationEnvironmentForTarget(environment, target)
}

func RemoveGithubAuthenticationEnvironmentForTarget(environment map[string]string, target SshHostOs) {
	for _, name := range GithubAuthenticationEnvironment {
		RemoveEnvironmentForTarget(environment, name, target)
	}
}

// credentialParent is path's directory, or false when path has none (Rust's
// `path.parent().filter(|parent| !parent.as_os_str().is_empty())`).
func credentialParent(path string) (string, bool) {
	directory, _ := filepath.Split(path)
	if directory == "" {
		return "", false
	}
	return filepath.Dir(path), true
}

// credentialCheckedMillis is seconds in milliseconds, or false when that
// overflows (Rust's `checked_mul(1000)`).
func credentialCheckedMillis(seconds int64) (int64, bool) {
	if seconds > math.MaxInt64/1000 || seconds < math.MinInt64/1000 {
		return 0, false
	}
	return seconds * 1000, true
}

// credentialsASCIIEqualFold is Rust's eq_ignore_ascii_case.
func credentialsASCIIEqualFold(left, right string) bool {
	return len(left) == len(right) && ASCIILowercase(left) == ASCIILowercase(right)
}

func credentialsCloneString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// relayEventFailedPromptDiagnostic is the diagnostic of a completed prompt
// that carries one.
func relayEventFailedPromptDiagnostic(event *RelayEvent) (*TurnDiagnostic, bool) {
	var completed RelayObservationCommandCompleted
	switch observation := event.Observation.(type) {
	case RelayObservationCommandCompleted:
		completed = observation
	case *RelayObservationCommandCompleted:
		completed = *observation
	default:
		return nil, false
	}
	var prompt RelayCommandOutcomePrompt
	switch outcome := completed.Outcome.(type) {
	case RelayCommandOutcomePrompt:
		prompt = outcome
	case *RelayCommandOutcomePrompt:
		prompt = *outcome
	default:
		return nil, false
	}
	return prompt.Diagnostic, prompt.Diagnostic != nil
}

func relayWarningCredentialSyncReason(message string) (CredentialSyncReason, bool) {
	if containsAuthFailureSignature(message) {
		return CredentialSyncReasonAuthenticationFailure, true
	}
	if strings.Contains(message, PromptEmptyResponseMarker) {
		return CredentialSyncReasonEmptyPromptResponse, true
	}
	return "", false
}

func sessionUpdateCredentialSyncReason(update *acpschema.SessionUpdate) (CredentialSyncReason, bool) {
	switch {
	case update.AgentMessageChunk != nil:
		content := update.AgentMessageChunk.Content
		if content.Text != nil && containsAuthFailureSignature(content.Text.Text) {
			return CredentialSyncReasonAuthenticationFailure, true
		}
	case update.SessionInfoUpdate != nil:
		// A bridge's typed failure record, here one that arrived outside a
		// turn; a failed turn's record reaches the turn's diagnostic.
		if failure := SessionFailureFromMeta(update.SessionInfoUpdate.Meta); failure != nil {
			diagnostic := TurnDiagnosticFromSessionFailure(failure)
			if TurnDiagnosticReportsAuthFailure(&diagnostic) {
				return CredentialSyncReasonAuthenticationFailure, true
			}
		}
	}
	return "", false
}

// ValueEqual compares two values as Rust's derived PartialEq does (see
// credentialsValueEqual). Only for types that hold no functions or channels,
// which have no value equality.
func ValueEqual(left, right any) bool {
	return credentialsValueEqual(reflect.ValueOf(left), reflect.ValueOf(right))
}

// credentialsValueEqual compares two values as Rust's derived PartialEq
// does: field by field and element by element, with a nil slice or map equal
// to an empty one, and pointers compared by what they point to.
func credentialsValueEqual(left, right reflect.Value) bool {
	if left.Type() != right.Type() {
		return false
	}
	switch left.Kind() {
	case reflect.Slice, reflect.Array:
		if left.Len() != right.Len() {
			return false
		}
		for index := range left.Len() {
			if !credentialsValueEqual(left.Index(index), right.Index(index)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if left.Len() != right.Len() {
			return false
		}
		for _, key := range left.MapKeys() {
			other := right.MapIndex(key)
			if !other.IsValid() || !credentialsValueEqual(left.MapIndex(key), other) {
				return false
			}
		}
		return true
	case reflect.Pointer, reflect.Interface:
		if left.IsNil() || right.IsNil() {
			return left.IsNil() == right.IsNil()
		}
		return credentialsValueEqual(left.Elem(), right.Elem())
	case reflect.Struct:
		for index := range left.NumField() {
			if !credentialsValueEqual(left.Field(index), right.Field(index)) {
				return false
			}
		}
		return true
	case reflect.Bool:
		return left.Bool() == right.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return left.Int() == right.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return left.Uint() == right.Uint()
	case reflect.Float32, reflect.Float64:
		return left.Float() == right.Float()
	case reflect.String:
		return left.String() == right.String()
	default:
		// Functions and channels have no value equality; Rust's types hold none.
		return false
	}
}

// CopiedLoginRelativePath is where a copied native login which may rotate a
// grant lives in a staged home, or false when the harness has none. Paths
// come from the harness configuration; database exports are push-only.
func CopiedLoginRelativePath(kind HarnessKind) (string, bool) {
	switch kind {
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindVibe, HarnessKindRiver:
		return "", false
	default:
		return kind.CredentialFileName(), true
	}
}

// HarvestableLoginBytes reports whether a staged login can become the profile login.
func HarvestableLoginBytes(kind HarnessKind, bytes []byte) (bool, error) {
	if _, ok := CopiedLoginRelativePath(kind); !ok {
		return false, nil
	}
	if err := ValidateCredentialPayload(kind, bytes); err != nil {
		return false, err
	}
	return CredentialAdoptableAsCanonical(kind, bytes), nil
}

// ReadStagedOwnership returns the marker if the worker has one.
func ReadStagedOwnership(workerRoot string) ([]byte, error) {
	ownership, err := os.ReadFile(filepath.Join(workerRoot, "ownership.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read worker ownership: %w", err)
	}
	return ownership, nil
}

// ReadStagedLogin reads both files for the remote Windows probe.
func ReadStagedLogin(workerRoot string, kind HarnessKind, home string) (ownership, login []byte, err error) {
	ownership, err = ReadStagedOwnership(workerRoot)
	if err != nil {
		return nil, nil, err
	}
	login, err = ReadCopiedLogin(kind, home)
	return ownership, login, err
}

// ReadCopiedLogin reads only a copied regular file, never a shared login or
// linked home. Nil without an error when there is none.
func ReadCopiedLogin(kind HarnessKind, home string) ([]byte, error) {
	relative, ok := CopiedLoginRelativePath(kind)
	if !ok {
		return nil, nil
	}
	path := home
	components := append([]string{""}, strings.Split(relative, "/")...)
	absent := func(err error) bool {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	for index, component := range components {
		if index > 0 {
			path = filepath.Join(path, component)
		}
		last := index == len(components)-1
		metadata, err := os.Lstat(path)
		switch {
		case err == nil && ModeIsLink(metadata.Mode()):
			return nil, nil
		case err == nil && !last && !metadata.IsDir():
			return nil, nil
		case err == nil && last && !metadata.Mode().IsRegular():
			return nil, nil
		case err == nil:
		case absent(err):
			return nil, nil
		default:
			return nil, err
		}
	}
	fileKind, bytes, err := ReadRegularFile(path)
	if absent(err) || (err == nil && fileKind != RegularFileBytes) {
		return nil, nil
	}
	return bytes, err
}

// ReadHarvestableCopiedLogin: a retired source must still hold a refresh
// grant when its harness strips grants from ordinary copies. Destination
// copies may legitimately be stripped.
func ReadHarvestableCopiedLogin(kind HarnessKind, home string) ([]byte, error) {
	bytes, err := ReadCopiedLogin(kind, home)
	if err != nil || bytes == nil {
		return nil, err
	}
	harvestable, err := HarvestableLoginBytes(kind, bytes)
	if err != nil || !harvestable {
		return nil, err
	}
	return bytes, nil
}

// PendingRetiredLogin is the daemon-owned authority for one Move's copied
// source login.
type PendingRetiredLogin struct {
	OperationID     string
	SourceProfileID string
	HarnessKind     HarnessKind
	StoreID         string
}

// RetiredLoginSnapshot is a secret, connection-only retired login. Never put
// this in relay observations. Bytes serialize as standard base64.
type RetiredLoginSnapshot struct {
	ID                string      `json:"id"`
	ProfileID         string      `json:"profile_id"`
	Harness           HarnessKind `json:"harness"`
	StoreID           string      `json:"store_id"`
	LoginRelativePath string      `json:"login_relative_path"`
	Bytes             []byte      `json:"bytes"`
}

func (s RetiredLoginSnapshot) MarshalJSON() ([]byte, error) {
	type plain RetiredLoginSnapshot
	return json.Marshal(struct {
		plain
		Bytes string `json:"bytes"`
	}{plain: plain(s), Bytes: base64.StdEncoding.EncodeToString(s.Bytes)})
}

// UnmarshalJSON refuses what serde refuses: a missing or null field, a key
// that differs from the field name in case (serde ignores it, so the field
// is then missing), and bytes that are not canonical standard base64
// (padding required, no line breaks, zero trailing bits).
func (s *RetiredLoginSnapshot) UnmarshalJSON(data []byte) error {
	members, err := serdeStructMembers(data, "RetiredLoginSnapshot")
	if err != nil {
		return err
	}
	var snapshot RetiredLoginSnapshot
	var text string
	for _, field := range []struct {
		name string
		into any
	}{
		{"id", &snapshot.ID},
		{"profile_id", &snapshot.ProfileID},
		{"harness", &snapshot.Harness},
		{"store_id", &snapshot.StoreID},
		{"login_relative_path", &snapshot.LoginRelativePath},
		{"bytes", &text},
	} {
		if err := serdeStructMember(members, field.name, field.into, true); err != nil {
			return err
		}
	}
	bytes, err := retiredLoginBase64Decode(text)
	if err != nil {
		return err
	}
	snapshot.Bytes = bytes
	*s = snapshot
	return nil
}

// retiredLoginBase64Decode is the base64 crate's STANDARD engine: padded,
// canonical (zero trailing bits), and with no whitespace, which Go's
// decoder would otherwise skip.
func retiredLoginBase64Decode(text string) ([]byte, error) {
	if index := strings.IndexAny(text, "\r\n"); index >= 0 {
		return nil, fmt.Errorf("Invalid symbol %d, offset %d.", text[index], index)
	}
	return base64.StdEncoding.Strict().DecodeString(text)
}

// serdeStructMembers reads the members of a JSON object that serde decodes
// into the struct named name, refusing null and any other non-object.
func serdeStructMembers(data []byte, name string) (map[string]json.RawMessage, error) {
	if bytesIsNull(data) {
		return nil, fmt.Errorf("invalid type: null, expected struct %s", name)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	return members, nil
}

// serdeStructMember decodes the member named exactly name into into. A
// null member is refused, as serde refuses null for a field that is not an
// Option; an absent one is refused when required (no #[serde(default)]).
func serdeStructMember(members map[string]json.RawMessage, name string, into any, required bool) error {
	raw, ok := members[name]
	if !ok {
		if required {
			return missingField(name)
		}
		return nil
	}
	if bytesIsNull(raw) {
		return fmt.Errorf("invalid type: null for field `%s`", name)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("field `%s`: %w", name, err)
	}
	return nil
}

// String is Rust's Debug, which leaves the login out.
func (s RetiredLoginSnapshot) String() string { //l10n:ignore debug form for logs and test failures
	return fmt.Sprintf("RetiredLoginSnapshot { id: %s, profile_id: %s, harness: %s, .. }",
		RustDebugString(s.ID), RustDebugString(s.ProfileID), HarnessKindDebug(s.Harness))
}

// GoString keeps %#v from printing the login.
func (s RetiredLoginSnapshot) GoString() string { return s.String() }

// RetiredLoginPageRawBytes: two MiB raw plus JSON metadata expands to at most
// about 2.7 MiB in base64, leaving ample envelope room under the documented
// 8 MiB relay frame.
const RetiredLoginPageRawBytes = MaxFrameBytes / 4

func bytesIsNull(data []byte) bool { return string(bytes.TrimSpace(data)) == "null" }
