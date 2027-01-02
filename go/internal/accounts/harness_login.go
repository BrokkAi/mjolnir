// Port of mj-accounts/src/harness_login.rs.

// Harness login driver shared by the local CLI and daemon terminal sessions.
// The ACP sign-in it tries first is in harness_login_acp_login.go (Unix
// only, as in Rust); the platform parts of the driver are in
// harness_login_unix.go and harness_login_windows.go.

package accounts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// initializeTimeout is how long a freshly installed bridge gets to answer
// `initialize`.
const initializeTimeout = 180 * time.Second

// LoginOptions are the options for the harness login driver. The zero value
// is Rust's Default.
type LoginOptions struct {
	SetupToken bool
	CLI        bool
	Method     *string
}

// Login runs login with the caller's terminal standard streams. Call it in
// a terminal-owning process, never directly on the daemon event loop. It
// returns the login command's exit code. sites is where the profile's
// sessions can run (Config.SessionSites).
func Login(ctx context.Context, profileID string, profile *core.HarnessProfile, sites []core.SessionSite, options LoginOptions) (int, error) {
	profile, err := profile.WithLocalHome()
	if err != nil {
		return 0, fmt.Errorf("profile %q: %w", profileID, err)
	}
	// A profile that no session signs in to has no login to run, so none of
	// its files are read. Vibe's sign-in is Mjolnir's own.
	configuredProgram, arguments, err := core.LoginCommand(profile, sites)
	if err != nil && profile.Kind != core.HarnessKindVibe {
		return 0, fmt.Errorf("profile %q: %w", profileID, err)
	}
	if options.SetupToken {
		if err := storeClaudeSetupToken(ctx, os.Stdout, profileID, profile, sites); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if profile.Kind == core.HarnessKindVibe {
		return 0, loginVibe(ctx, profileID, profile, options)
	}
	// OpenCode keeps its logins in its database, so its fingerprint is the
	// logins read from there, and a live session reloads to take them up.
	_, stored := profile.AuthScheme().(core.AuthSchemeNativeLoginStore)
	before, err := profileCredentialFingerprint(profile)
	if err != nil {
		return 0, err
	}
	plan, signedIn, err := prepareLogin(ctx, profileID, profile, options, before, stored)
	if err != nil {
		return 0, err
	}
	if signedIn {
		return 0, nil
	}
	defer plan.release()

	environment := plan.environment(profile)
	arguments = plan.arguments(profile, arguments, environment)
	program := plan.program(configuredProgram, environment)
	fmt.Printf("Running `%s %s` against %s.\n", program, strings.Join(arguments, " "), profile.Home)
	if core.PreparationCancellation(ctx).Err() != nil {
		return 0, errors.New("login cancelled")
	}
	var removed []string
	if !profile.Kind.KeepsLoginInHome(core.HarnessHostCurrent()) {
		removed = append(removed, profile.Kind.HomeEnv())
	}
	if profile.Kind == core.HarnessKindCopilot {
		// Copilot keeps a login in an OS credential store when it finds
		// one, where sessions cannot read it, and `copilot login` takes a
		// token from these variables instead of signing in.
		settings, changed, err := core.CopilotStoreLoginInHome(profile.Home)
		if err != nil {
			return 0, fmt.Errorf("profile %q: %w", profileID, err)
		}
		if changed {
			fmt.Println(l10n.F("Set storeTokenPlaintext in %s, so Copilot CLI keeps this login in config.json, where Mjolnir sessions read it.", settings))
		}
		removed = append(removed, "COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN")
	}
	command := loginCommand(program, arguments, loginInheritedEnvironment(profile.Kind, environment, removed))
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := core.SpawnChild(command); err != nil {
		return 0, fmt.Errorf("run `%s %s` for profile %s: %w",
			program, strings.Join(arguments, " "), profileID, loginSpawnError(err, program, profile.Kind, profileID))
	}
	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	cancellation := core.PreparationCancellation(ctx)
	var waitErr error
	select {
	case waitErr = <-waited:
	case <-cancellation.Done():
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return 0, fmt.Errorf("stop login command: %w", err)
		}
		<-waited //nolint:errcheck // the wait reports the kill above
		return 0, errors.New("login cancelled")
	case <-ctx.Done():
		_ = command.Process.Kill()
		<-waited //nolint:errcheck // the wait reports the kill above
		return 0, ctx.Err()
	}
	var exit *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exit) {
		return 0, waitErr
	}

	if err := reportLoginChange(profileID, profile, before, stored); err != nil {
		return 0, err
	}
	code := command.ProcessState.ExitCode()
	if code < 0 {
		code = 1
	}
	return code, nil
}

func configuredLoginEnvironment(profile *core.HarnessProfile) map[string]string {
	environment := maps.Clone(profile.Environment.Resolved(core.ThisMachineOS()))
	if environment == nil {
		environment = map[string]string{}
	}
	profile.Kind.ConfigureProfileHomeEnvironment(profile.Home, core.HarnessHostCurrent(), environment)
	return environment
}

// loginAmbientEnvironment is this process's environment, its variables that
// are not UTF-8 left out (Rust's `std::env::vars_os` filtered through
// `into_string`), with overrides layered over it.
func loginAmbientEnvironment(overrides map[string]string) map[string]string {
	ambient := slices.DeleteFunc(os.Environ(), func(entry string) bool { return !utf8.ValidString(entry) })
	return core.LayerEnvironmentForTarget(ambient, core.ThisMachineOS(), overrides)
}

// loginEnvironmentList is environment as exec.Cmd.Env takes it, sorted. An
// empty map is a non-nil empty list, so nothing is inherited.
func loginEnvironmentList(environment map[string]string) []string {
	list := make([]string, 0, len(environment))
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		list = append(list, name+"="+environment[name])
	}
	return list
}

// loginInheritedEnvironment is this process's environment with environment
// layered over it, and removed and the variables a sign-in of kind withholds
// (loginWithheldVariables) taken out (Rust's `envs` and `env_remove` on an
// inheriting Command).
func loginInheritedEnvironment(kind core.HarnessKind, environment map[string]string, removed []string) []string {
	removed = append(slices.Clip(removed), loginWithheldVariables(kind)...)
	return core.ChildEnvironmentForTarget(os.Environ(), environment, removed, core.ThisMachineOS())
}

// loginWithheldVariables are the variables a sign-in of kind runs without,
// whether the profile or this process's environment sets them. Claude Code
// ignores its own login once one of its cloud provider switches is on, and
// a sign-in is for the sessions that use that login (#2647).
func loginWithheldVariables(kind core.HarnessKind) []string {
	if kind == core.HarnessKindClaude {
		return core.ClaudeCloudProviderVariables
	}
	return nil
}

// loginCommand is program run with args in exactly the environment list
// environment. A program named without a directory is looked up on that
// environment's PATH, as the child would look it up, not on this
// process's; one found nowhere fails to start with exec.ErrNotFound.
func loginCommand(program string, args []string, environment []string) *exec.Cmd {
	command := exec.Command(program, args...)
	command.Env = environment
	if strings.ContainsRune(program, '/') || strings.ContainsRune(program, filepath.Separator) {
		command.Path = program
		command.Err = nil
		return command
	}
	path, _ := core.LookupEnvironment(core.LayerEnvironmentForTarget(environment, core.ThisMachineOS()), "PATH")
	if found, ok := core.LookPathIn(program, path); ok {
		command.Path = found
		command.Err = nil
		return command
	}
	command.Err = &exec.Error{Name: program, Err: exec.ErrNotFound}
	return command
}

// CredentialObservation keeps discovery inputs comparable without retaining
// secrets. Only Credentials identifies a change of login for warnings.
type CredentialObservation struct {
	Credentials string
	Environment [32]byte
	Endpoints   [32]byte
	Observable  bool
}

// ProfileCredentialFingerprint identifies the credentials discovery can use
// on this machine. Observable means a profile key is supplied or a native
// login can be tracked, even when the login is missing or unreadable.
// Read errors (including a locked Keychain) do not establish a change.
func ProfileCredentialFingerprint(ctx context.Context, profileID string, profile *core.HarnessProfile) (CredentialObservation, error) {
	// Each discovery worker starts with a fresh login environment. The
	// daemon's process-wide Resolve cache cannot see later shell exports.
	return ProfileCredentialFingerprintWithEnv(ctx, profileID, profile, harnessinstall.Discover)
}

// ProfileCredentialFingerprintWithEnv uses the login environment of the
// supplied probe. Synthetic probes can run without starting a login shell.
func ProfileCredentialFingerprintWithEnv(ctx context.Context, profileID string, profile *core.HarnessProfile, discoverEnv func(context.Context) (map[string]string, error)) (CredentialObservation, error) {
	if err := ctx.Err(); err != nil {
		return CredentialObservation{}, err
	}
	baseEnv, err := discoverEnv(ctx)
	if err != nil {
		return CredentialObservation{Environment: profileEnvironmentDigest(profile)}, err
	}
	security := core.NewCancellableProcessExecutor(new(atomic.Bool)).
		WithCancellation(ctx).WithDeadline(KeychainReadTimeout)
	return profileCredentialDigest(ctx, profileID, profile, core.HarnessHostCurrent(), security, baseEnv)
}

func profileCredentialDigest(ctx context.Context, profileID string, profile *core.HarnessProfile, host core.HarnessHost, security core.CommandExecutor, baseEnv map[string]string) (CredentialObservation, error) {
	if err := ctx.Err(); err != nil {
		return CredentialObservation{}, err
	}
	profile, err := profile.WithLocalHome()
	if err != nil {
		return CredentialObservation{}, err
	}
	// Discovery layers the profile over the worker's login environment.
	site := core.LaunchSite{OS: core.ThisMachineOS(), Environment: baseEnv}
	env := profile.EnvironmentAt(site)
	profile.ExcludeHarnessEnvironment(env)
	tokens, endpoints := discoveryEnvironment(profile, site, env)
	observation := CredentialObservation{Environment: profileEnvironmentDigest(profile), Endpoints: environmentDigest(endpoints)}
	observation.Credentials, observation.Observable, err = discoveryCredentials(ctx, profileID, profile, host, security, site, env, tokens)
	return observation, err
}

// EnvironmentChanged detects switches away from an external login without
// reading a native credential store.
func (o CredentialObservation) EnvironmentChanged(profile core.HarnessProfile) bool {
	return o.Environment != profileEnvironmentDigest(&profile)
}

func profileEnvironmentDigest(profile *core.HarnessProfile) [32]byte {
	return environmentDigest(profile.EnvironmentAt(core.ProfileOnlySite(core.ThisMachineOS())))
}

func environmentDigest(env map[string]string) (digest [32]byte) {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(env)) {
		value := env[name]
		// Prefix both fields with byte lengths, including for multiline values.
		_, _ = fmt.Fprintf(h, "%d:%s%d:%s", len(name), name, len(value), value)
	}
	copy(digest[:], h.Sum(nil))
	return digest
}

// Keep endpoint changes out of the rejected login's warning identity.
// Only variables the harness reads can wake discovery. The rest of the
// shell environment can change on every invocation.
func discoveryEnvironment(profile *core.HarnessProfile, site core.LaunchSite, env map[string]string) (tokens []string, endpoints map[string]string) {
	var names []string
	switch profile.Kind {
	case core.HarnessKindGrok:
		names = []string{core.GrokChatProxyBaseURLEnv, core.GrokCursorBackendURLEnv, core.GrokCursorAPIEndpointEnv}
	case core.HarnessKindAntigravity:
		names = []string{core.AntigravityCloudCodeURLEnv}
	case core.HarnessKindClaude:
		names = []string{core.ClaudeBaseURLEnv, core.ClaudeGatewayEnv}
	case core.HarnessKindKimi:
		names = []string{kimiBaseURLEnv, kimiCodeOAuthHostEnv}
		if _, ok := kimiNonempty(env, kimiCodeOAuthHostEnv); !ok {
			names = append(names, kimiOAuthHostEnv)
		}
	case core.HarnessKindDsh:
		names = []string{"DEEPSEEK_BASE_URL", "DEEPSEEK_MODEL", "DSH_ACP_MODELS"}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		names = []string{core.MuseMintBaseURLEnv, core.MuseAuthBaseURLEnv}
	case core.HarnessKindCodex:
		names = []string{core.OpenAIBaseURLEnv}
		for _, name := range core.CodexCredentialEnvironment {
			if name != core.OpenAIBaseURLEnv {
				tokens = append(tokens, name)
			}
		}
	case core.HarnessKindOpenCode:
		// The provider inventory mixes credentials with routing settings.
		// A home can also substitute arbitrary variables in a provider URL.
		names = []string{"AWS_REGION", "AZURE_RESOURCE_NAME", "CLOUDFLARE_ACCOUNT_ID", "CLOUDFLARE_GATEWAY_ID",
			"DATABRICKS_HOST", "GOOGLE_VERTEX_LOCATION", "GOOGLE_VERTEX_PROJECT", "INFOMANIAK_PRODUCT_ID",
			"NEON_AI_GATEWAY_BASE_URL", "SNOWFLAKE_ACCOUNT", "WATSONX_AI_PROJECT_ID"}
		const content = "OPENCODE_CONFIG_CONTENT"
		inline, _ := core.LookupEnvironmentForTarget(env, content, site.OS)
		logins, references := profile.OpencodeEnvironmentInputs(site, inline)
		for _, name := range logins {
			if !slices.Contains(names, name) {
				tokens = append(tokens, name)
			}
		}
		names = append(names, content)
		names = append(names, references...)
	case core.HarnessKindMcode, core.HarnessKindCopilot, core.HarnessKindVibe:
		return nil, nil
	}
	endpoints = make(map[string]string)
	for _, name := range names {
		if value, ok := core.LookupEnvironmentForTarget(env, name, site.OS); ok && !core.HarnessWithholds(name, site) {
			endpoints[name] = value
		}
	}
	return tokens, endpoints
}

func discoveryCredentials(ctx context.Context, profileID string, profile *core.HarnessProfile, host core.HarnessHost, security core.CommandExecutor, site core.LaunchSite, env map[string]string, tokens []string) (string, bool, error) {
	// OpenCode can use both stored logins and environment keys. Claude
	// can send multiple tokens. Hash each value under its own variable
	// name, in the order the harness's credential resolver provides.
	var parts []string
	addVariables := func(names ...string) {
		for _, name := range names {
			value, ok := core.LookupEnvironmentForTarget(env, name, site.OS)
			if !ok {
				continue
			}
			parts = append(parts, name+"="+core.CredentialFingerprint([]byte(value)))
		}
	}
authentication:
	switch scheme := profile.AuthSchemeAt(nil, site).(type) {
	case core.AuthSchemeApiKey:
		// An ambient key is outside the profile's control.
		if !profile.SuppliesAPIKey(scheme.EnvKey, core.ProfileOnlySite(site.OS)) {
			return "", false, nil
		}
		addVariables(scheme.EnvKey)
	case core.AuthSchemeInlineApiKey:
		if key, ok := profile.CodexProviderAPIKey(site); ok {
			return core.CredentialFingerprint([]byte(key)), true, nil
		}
		return "", false, nil
	case core.AuthSchemeNativeLogin, core.AuthSchemeNativeLoginStore:
		// Resolve login overrides before opening the native store. Endpoint
		// overrides (CLOUD_CODE_URL, GROK_CLI_CHAT_PROXY_BASE_URL) keep it.
		supplied := func(name string) (string, bool) {
			value, ok := core.LookupEnvironmentForTarget(env, name, site.OS)
			return value, ok && strings.TrimSpace(value) != ""
		}
		switch profile.Kind {
		case core.HarnessKindClaude:
			auth, hasToken := core.ClaudeEnvironmentAuthFromForTarget(env, site.OS)
			// Staging supplies the saved setup token over an inherited OAuth
			// token, but never over a token set by the profile itself.
			inheritedOAuth := slices.Contains(auth.Tokens, core.ClaudeOauthTokenEnv) &&
				profile.OriginAt(core.ClaudeOauthTokenEnv, site).Origin == core.ValueOriginTarget
			if !hasToken || inheritedOAuth {
				if token, stored, err := core.ReadClaudeOauthToken(core.ClaudeOauthTokenPath(profileID)); err == nil && stored {
					return core.CredentialFingerprint([]byte(token)), true, nil
				}
			}
			if hasToken {
				addVariables(auth.Tokens...)
				break authentication
			}
			if _, mac := profile.Kind.LoginStore(host, profile.Home).(core.HarnessLoginStoreMacKeychain); mac {
				login, err := ReadClaudeKeychainLogin(security)
				if ctx.Err() != nil {
					return "", true, ctx.Err()
				}
				if err != nil {
					return "", true, err
				}
				switch login := login.(type) {
				case KeychainLoginPresent:
					return core.CredentialFingerprint(login.Login), true, nil
				case KeychainLoginMissing:
					return "", true, nil
				case KeychainLoginUnreadable:
					return "", true, fmt.Errorf("read Claude login from the macOS Keychain: security exited with status %d", login.Status)
				}
			}
		case core.HarnessKindKimi:
			if key, ok := supplied(core.KimiAPIKeyEnv); ok {
				return core.CredentialFingerprint([]byte(strings.TrimSpace(key))), true, nil
			}
		case core.HarnessKindGrok:
			// An external provider command, auth file or local auth the
			// harness resolves itself is outside the profile's control.
			for _, name := range []string{core.GrokAuthProviderCommandEnv, core.GrokAuthPathEnv, core.GrokLocalAuthEnv} {
				if _, ok := supplied(name); ok {
					return "", false, nil
				}
			}
			// Supplied tokens beat the saved login.
			for _, name := range []string{core.GrokAuthEnv, core.GrokCursorAPIKeyEnv} {
				if token, ok := supplied(name); ok {
					return core.CredentialFingerprint([]byte(token)), true, nil
				}
			}
		case core.HarnessKindAntigravity:
			if _, ok := supplied(core.AntigravityADCAuthEnv); ok {
				return "", false, nil
			}
			if _, ok := supplied(core.AntigravityLLMGatewayURLEnv); ok {
				return "", false, nil
			}
		case core.HarnessKindCodex, core.HarnessKindOpenCode, core.HarnessKindMuse, core.HarnessKindMuseNative,
			core.HarnessKindDsh, core.HarnessKindMcode, core.HarnessKindCopilot, core.HarnessKindVibe:
			// Environment tokens can supplement the saved login below.
		}
		var stored *string
		var err error
		switch profile.Kind {
		case core.HarnessKindKimi:
			auth, resolveErr := KimiRuntimeAuthResolve(profile.Home, env)
			if resolveErr != nil {
				return "", true, resolveErr
			}
			stored, err = credentialFileFingerprint(profile.Kind, auth.CredentialsPath)
		case core.HarnessKindGrok:
			var hasLogin bool
			stored, hasLogin, err = grokCredentialFileFingerprint(core.HarnessAuthenticationMarker(profile.Kind, profile.Home))
			if err == nil && !hasLogin {
				// Grok Build falls back to CURSOR_AUTH_TOKEN when auth.json is
				// absent or holds no saved login, such as `{}`.
				if token, ok := supplied(core.GrokCursorAuthTokenEnv); ok {
					fingerprint := core.GrokCursorAuthTokenEnv + "=" + core.CredentialFingerprint([]byte(token))
					stored = &fingerprint
				}
			}
		default:
			stored, err = profileCredentialFingerprint(profile)
		}
		if err != nil {
			return "", true, err
		}
		if stored != nil {
			parts = append(parts, *stored)
		}
		addVariables(tokens...)
	case core.AuthSchemeAws, core.AuthSchemeCloudProvider, core.AuthSchemeNoAuthentication:
		return "", false, nil
	}
	if len(parts) == 0 {
		return "", true, nil
	}
	return core.CredentialFingerprint([]byte(strings.Join(parts, "\n"))), true, nil
}

// profileCredentialFingerprint is the credential fingerprint a login is
// expected to change; nil when the profile holds no login. The login is the
// harness's own, whatever this machine would read from the profile instead.
func profileCredentialFingerprint(profile *core.HarnessProfile) (*string, error) {
	if profile.Kind.KeepsLoginsInDatabase() {
		logins, err := ProfileLogins(profile)
		if err != nil {
			return nil, err
		}
		if logins == nil {
			return nil, nil
		}
		fingerprint := core.CredentialFingerprint(logins)
		return &fingerprint, nil
	}
	return credentialFileFingerprint(profile.Kind, core.HarnessAuthenticationMarker(profile.Kind, profile.Home))
}

func credentialFileFingerprint(kind core.HarnessKind, path string) (*string, error) {
	snapshot, _, err := core.ReadCredentialFile(kind, path)
	if err != nil {
		return nil, err
	}
	if !snapshot.Present {
		return nil, nil
	}
	return &snapshot.Fingerprint, nil
}

// grokCredentialFileFingerprint is the fingerprint of Grok Build's saved
// login file, nil when the file is absent. hasLogin is false when the file is
// absent, blank, or an empty JSON object: Grok Build then has no saved login
// and falls back to CURSOR_AUTH_TOKEN.
func grokCredentialFileFingerprint(path string) (stored *string, hasLogin bool, err error) {
	snapshot, data, err := core.ReadCredentialFile(core.HarnessKindGrok, path)
	if err != nil {
		return nil, false, err
	}
	if !snapshot.Present {
		return nil, false, nil
	}
	fingerprint := snapshot.Fingerprint
	if len(bytes.TrimSpace(data)) == 0 {
		return &fingerprint, false, nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) == nil && object != nil && len(object) == 0 {
		return &fingerprint, false, nil
	}
	return &fingerprint, true, nil
}

func reportLoginChange(profileID string, profile *core.HarnessProfile, before *string, stored bool) error {
	after, err := profileCredentialFingerprint(profile)
	if err != nil {
		return err
	}
	switch {
	case after != nil && !quotaEqualOptional(after, before) && stored:
		fmt.Printf("Credentials updated for profile %s. Live sessions reload with them within about a minute, once idle, while the Mjolnir daemon is running.\n", profileID)
	case after != nil && !quotaEqualOptional(after, before):
		fmt.Printf("Credentials updated for profile %s. Live sessions pick them up within about a minute while the Mjolnir daemon is running.\n", profileID)
	default:
		fmt.Printf("Credentials for profile %s are unchanged.\n", profileID)
	}
	return nil
}

// loginSpawnError says which program is missing and how to get it, rather
// than the bare "No such file or directory" the operating system reports.
func loginSpawnError(err error, program string, kind core.HarnessKind, profileID string) error {
	if !core.IsProgramNotFound(err) {
		return err
	}
	return fmt.Errorf(
		"`%s` is not installed or is not on PATH, so the %s login cannot run. %s, then run `%s` again.",
		program, kind.DisplayName(), kind.InstallAdvice(), core.MjCommand("login --profile "+profileID),
	)
}

// storeClaudeSetupToken mints a long-lived Claude subscription token and
// stores it for the profile.
//
// Claude Code has no early-refresh command, and its `/login` grant rotates:
// a container copy that reaches expiry at the same instant as the host
// spends a single-use refresh token the host has already spent, and the
// container's turn dies. `claude setup-token` mints a one-year token that
// never rotates, and Claude Code reads it from `CLAUDE_CODE_OAUTH_TOKEN`
// ahead of the credentials file, so there is nothing left to race.
func storeClaudeSetupToken(ctx context.Context, out io.Writer, profileID string, profile *core.HarnessProfile, sites []core.SessionSite) error {
	if profile.Kind != core.HarnessKindClaude {
		return fmt.Errorf("--setup-token applies to Claude profiles only; profile %s is a %s profile", profileID, profile.Kind.DisplayName())
	}
	tokenPath := core.ClaudeOauthTokenPath(profileID)
	// The sign-in is interactive and its token cannot be minted twice for
	// free, so a path the write would refuse stops the login before it.
	if err := core.PrepareClaudeOauthTokenPath(tokenPath); err != nil {
		return fmt.Errorf("cannot store a setup token for profile %s, so `claude setup-token` did not run: %w", profileID, err)
	}

	_, _ = fmt.Fprintf(out, "Running `claude setup-token` against %s.\n", profile.Home)
	program, environment, release := setupTokenProgram(ctx, profile)
	defer release()
	command := loginCommand(program, []string{"setup-token"}, loginInheritedEnvironment(core.HarnessKindClaude, environment, nil))
	output, err := core.RunCapturingStdoutCancellable(ctx, command)
	if err != nil {
		return loginSpawnError(err, program, core.HarnessKindClaude, profileID)
	}
	if !output.Status.Success() {
		return fmt.Errorf("`claude setup-token` exited with %s for profile %s", loginExitStatus(output.Status), profileID)
	}

	stdout, err := loginFromUTF8(output.Stdout)
	if err != nil {
		return fmt.Errorf("`claude setup-token` printed non-UTF-8 output: %w", err)
	}
	token, ok := extractSetupToken(stdout)
	if !ok {
		return fmt.Errorf("`claude setup-token` printed no token for profile %s", profileID)
	}
	if err := core.WriteClaudeOauthToken(tokenPath, []byte(token)); err != nil {
		return err
	}

	// Claude Code 2.1.354 prefers ANTHROPIC_API_KEY, its file descriptor and
	// ANTHROPIC_AUTH_TOKEN to CLAUDE_CODE_OAUTH_TOKEN, and reports
	// ANTHROPIC_AUTH_TOKEN as "oauth_token" as well, so the check runs with
	// the minted token as the only credential in the environment (#2844).
	verifyEnvironment := maps.Clone(environment)
	core.SetEnvironmentForTarget(verifyEnvironment, core.ClaudeOauthTokenEnv, token, core.ThisMachineOS())
	competing := slices.DeleteFunc(slices.Clone(core.ClaudeEnvironmentLoginVariables), func(name string) bool {
		return name == core.ClaudeOauthTokenEnv
	})
	command = loginCommand(program, []string{"auth", "status", "--json"}, loginInheritedEnvironment(core.HarnessKindClaude, verifyEnvironment, competing))
	verified, err := core.RunCapturingStdoutCancellable(ctx, command)
	if err != nil {
		return fmt.Errorf("run `claude auth status`: %w", err)
	}
	if !verified.Status.Success() {
		return fmt.Errorf(
			"the stored token did not authenticate: `claude auth status` exited with %s. The token is at %s; remove it to go back to the synced credentials file.",
			loginExitStatus(verified.Status), tokenPath,
		)
	}
	switch method := reportedAuthMethod(verified.Stdout); method {
	case "oauth_token":
	case "":
		return fmt.Errorf(
			"`claude auth status` did not say which credential it used, so the stored token is unconfirmed. The token is at %s; remove it to go back to the synced credentials file.",
			tokenPath,
		)
	default:
		return fmt.Errorf(
			"Claude Code authenticated with %q rather than the stored token. The token is at %s; remove it to go back to the synced credentials file.",
			method, tokenPath,
		)
	}

	_, _ = fmt.Fprintf(out, "Stored a long-lived Claude token for profile %s at %s.\n", profileID, tokenPath)
	for _, line := range setupTokenReach(profile, sites) {
		_, _ = fmt.Fprintln(out, line)
	}
	return nil
}

// setupTokenReach says where new and resumed sessions of profile use the
// stored setup token, and where a credential of their launch environment
// goes ahead of it: the cloud provider switch or the gateway token that
// core.ClaudeEnvironmentAuthFromForTarget finds at the site, as the launch
// does, or else every token variable set there. Claude Code sends
// ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN ahead of the stored token, and
// the launch keeps the environment's own CLAUDE_CODE_OAUTH_TOKEN in its
// place, so each one keeps sessions off it (#2864). The login leaves those
// settings as they are (#2844).
func setupTokenReach(profile *core.HarnessProfile, sites []core.SessionSite) []string {
	if len(sites) == 0 {
		sites = []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}
	}
	var lines, unaffected []string
	for _, site := range sites {
		environment := profile.EnvironmentAt(site.LaunchSite)
		auth, ok := core.ClaudeEnvironmentAuthFromForTarget(environment, site.OS)
		if !ok {
			unaffected = append(unaffected, site.TargetIDs...)
			continue
		}
		// Only the site that stands for this machine when no runtime takes
		// a session names no target, and it is then the only site.
		where := "of this profile"
		if len(site.TargetIDs) > 0 {
			where = "on " + strings.Join(site.TargetIDs, ", ")
		}
		var credentials []string
		switch {
		case auth.Kind != core.ClaudeEnvironmentAuthToken:
			credentials = []string{auth.Switch}
		case auth.Switch != "":
			// Gateway mode sends its token and no other.
			credentials = auth.Tokens
		default:
			credentials = core.ClaudeTokenVariablesSetForTarget(environment, site.OS)
		}
		for _, credential := range credentials {
			lines = append(lines, fmt.Sprintf("Sessions %s have %s set, which goes ahead of the stored token; this login left it unchanged.", where, credential))
		}
	}
	switch {
	case len(lines) == 0:
		lines = append(lines, fmt.Sprintf("New and resumed sessions of this profile run with %s set, so they no longer race the host over a rotating login.", core.ClaudeOauthTokenEnv))
	case len(unaffected) > 0:
		lines = append(lines, fmt.Sprintf("New and resumed sessions on %s run with %s set, so they no longer race the host over a rotating login.", strings.Join(unaffected, ", "), core.ClaudeOauthTokenEnv))
	}
	return lines
}

// reportedAuthMethod is how `claude auth status --json` says it
// authenticated; empty when it does not say.
//
// Exit code alone proves little: `claude auth status` reports success for
// any value of `CLAUDE_CODE_OAUTH_TOKEN`. What is worth confirming is that
// Claude Code read the variable and gave it precedence, which the reported
// method says. Claude Code 2.1.354 always reports one, "none" included, so
// output without it confirms nothing.
func reportedAuthMethod(stdout []byte) string {
	var payload map[string]any
	if json.Unmarshal(stdout, &payload) != nil {
		return ""
	}
	method, _ := payload["authMethod"].(string)
	return method
}

// extractSetupToken is the token in `claude setup-token` output.
//
// The command prints instructions as well as the token, so the last
// whitespace-free `sk-ant-oat01-` line wins. A future format that stops
// using that prefix still leaves the token as the last thing printed, so the
// last non-empty line is the fallback.
func extractSetupToken(stdout string) (string, bool) {
	var candidates []string
	for _, line := range strings.Split(stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			candidates = append(candidates, line)
		}
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		if strings.HasPrefix(candidates[i], "sk-ant-oat01-") && !strings.ContainsFunc(candidates[i], unicode.IsSpace) {
			return candidates[i], true
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	return candidates[len(candidates)-1], true
}

// loginFromUTF8 is Rust's `String::from_utf8`, failing with the text of
// Rust's Utf8Error ("invalid utf-8 sequence of 1 bytes from index 3",
// "incomplete utf-8 byte sequence from index 3").
func loginFromUTF8(text []byte) (string, error) {
	index := 0
	for index < len(text) {
		first := text[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return "", fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(text) {
				return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := text[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return string(text), nil
}
