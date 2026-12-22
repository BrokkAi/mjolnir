package accounts

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const vibeBrowserAuth = "browser-auth-delegated"

type vibeSignInAttempt struct {
	AttemptID string    `json:"attemptId"`
	ExpiresAt time.Time `json:"expiresAt"`
	SignInURL string    `json:"signInUrl"`
}

func loginVibe(ctx context.Context, id string, profile *core.HarnessProfile, options LoginOptions) (err error) {
	keyName, _ := profile.Kind.APIKeyVariable()
	// An entry in the profile's environment wins over the key in its home.
	_, configured := profile.Environment.Sources()[keyName]
	if options.CLI || options.Method != nil {
		return l10n.NewError("Use `mj login --profile %[1]s` without --cli or --method to create a %[2]s key through Mistral sign-in.", id, keyName)
	}
	profileHome, err := core.ExpandLocal(profile.Home)
	if err != nil {
		return err
	}
	oldKey, err := core.ReadVibeHomeKey(profileHome)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	stop := context.AfterFunc(core.PreparationCancellation(ctx), cancel)
	defer stop()

	home, err := os.MkdirTemp("", "mj-vibe-login-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, core.RemoveOwnedDirAllChecked(home)) }()
	isolated := *profile
	isolated.Home = home
	located, environment, err := locatedLogin(ctx, &isolated)
	if err != nil {
		return err
	}
	defer located.Release()

	// Sign-in uses the default Mistral console from an empty home. Inherited
	// Vibe settings can select another provider, console, or credential store.
	maps.DeleteFunc(environment, func(name, _ string) bool {
		return strings.EqualFold(name, keyName) || strings.HasPrefix(strings.ToUpper(name), "VIBE_")
	})
	environment[profile.Kind.HomeEnv()] = home
	environment["VIBE_CLI_OIDC_ENABLED"] = "0"
	environment["VIBE_TEST_DISABLE_KEYRING"] = "1"
	environment["VIBE_DISABLE_EXTERNAL_MONITORING"] = "1"

	command := loginCommand(located.Command, located.Args, loginEnvironmentList(environment))
	command.Dir = home
	child, err := core.SupervisedPipeChildSpawn(command)
	if err != nil {
		return fmt.Errorf("start managed vibe-acp for sign-in: %w", err)
	}
	defer child.Close()
	defer func() {
		// Closing the connection may already have made Vibe exit. The
		// process's exit status is immaterial after the ACP result.
		_, _ = child.Terminate(context.WithoutCancel(ctx))
	}()
	connection := acp.Connect(child.TakeStdout(), child.TakeStdin(), nil, nil)
	defer connection.Close() //nolint:errcheck // Close always returns nil
	attempt, err := startVibeSignIn(ctx, connection)
	if err != nil {
		return err
	}
	if oldKey != nil && strings.TrimSpace(*oldKey) != "" {
		fmt.Println(l10n.F("This profile's .env already has %s. Signing in replaces it. Copy it first if you still need it, because Mistral does not show a key again.", keyName))
	}
	if configured {
		fmt.Println(l10n.F("This profile now takes %[1]s from [profiles.%[2]s.environment] in config.toml. After sign-in Mjolnir removes that entry, so the new key is used. A key in secrets.toml stays there; copy a key written in config.toml first if you still need it.", keyName, id))
	}
	fmt.Println(l10n.T("Open this link in your browser to sign in to Mistral and approve the request."))
	fmt.Println(attempt.SignInURL)

	wait, endWait := context.WithDeadline(ctx, attempt.ExpiresAt)
	defer endWait()
	var completed struct {
		Meta map[string]struct {
			Status string `json:"status"`
		} `json:"_meta"`
	}
	if err := connection.Call(wait, "authenticate", vibeAuthenticate(map[string]string{
		"action": "complete", "attemptId": attempt.AttemptID,
	}), &completed); err != nil || completed.Meta[vibeBrowserAuth].Status != "completed" {
		switch {
		case ctx.Err() != nil:
			return l10n.NewError("Mistral sign-in cancelled.")
		case errors.Is(wait.Err(), context.DeadlineExceeded):
			return l10n.NewError("The Mistral sign-in link expired. Run `mj login --profile %s` for a new link.", id)
		case err != nil:
			return l10n.NewError("Mistral did not complete sign-in (%s).", vibeSignInErrorDetail(err))
		default:
			return l10n.NewError("Mistral did not complete sign-in. Check the browser and run `mj login --profile %s` to try again.", id)
		}
	}
	if ctx.Err() != nil {
		return l10n.NewError("Mistral sign-in cancelled.")
	}
	key, err := core.ReadVibeHomeKey(home)
	if err != nil {
		return err
	}
	if key == nil || strings.TrimSpace(*key) == "" {
		return l10n.NewError("Vibe did not save %s after sign-in.", keyName)
	}
	if err := saveVibeKey(id, profile, profileHome, oldKey, keyName, *key); err != nil {
		return err
	}
	fmt.Println(l10n.F("Saved the Mistral API key for profile %s.", id))
	return nil
}

// saveVibeKey makes the profile use key. Approval can take minutes, so the
// profile is checked again and changed under one hold of the configuration
// lock, which also orders two sign-ins: when its settings or the key in its
// home are no longer the ones the person was told about, nothing is saved.
func saveVibeKey(id string, started *core.HarnessProfile, home string, oldKey *string, keyName, key string) error {
	config, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer guard.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	currentKey, err := core.ReadVibeHomeKey(home)
	if err != nil {
		return err
	}
	latest, exists := config.Profiles[id]
	entry, configured := latest.Environment.Sources()[keyName]
	if !exists || latest.Kind != started.Kind || latest.Home != started.Home || entry != started.Environment.Sources()[keyName] ||
		!reserveOptionalEqual(currentKey, oldKey) {
		return l10n.NewError("Profile %[1]s changed while you were signing in, so the new key was not saved. Run `mj login --profile %[1]s` again. You can delete the unused key in Mistral's console.", id)
	}
	if err := core.WriteVibeHomeKey(home, key); err != nil {
		return err
	}
	if !configured {
		return nil
	}
	if _, _, err := core.ConfigUpdateLocked(guard, func(config *core.Config) (struct{}, error) {
		profile := config.Profiles[id]
		profile.Environment = profile.Environment.Clone()
		profile.Environment.Remove(keyName)
		config.Profiles[id] = profile
		return struct{}{}, nil
	}); err != nil {
		return l10n.NewError("Saved the new key in the profile home, but could not remove %[1]s from [profiles.%[2]s.environment], which the profile still uses (%[3]s). Run `mj login --profile %[2]s` again.", keyName, id, err)
	}
	return nil
}

// vibeAuthenticate is one step of the delegated sign-in. Vibe reads the step
// only from `_meta`: it ignores other members, and without an action starts
// another sign-in.
func vibeAuthenticate(step map[string]string) map[string]any {
	return map[string]any{"methodId": vibeBrowserAuth, "_meta": step}
}

type vibeAuthMethod struct {
	ID string `json:"id"`
}

func startVibeSignIn(ctx context.Context, connection *acp.Connection) (vibeSignInAttempt, error) {
	initCtx, finishInit := context.WithTimeout(ctx, initializeTimeout)
	defer finishInit()
	var initialized struct {
		ProtocolVersion int              `json:"protocolVersion"`
		AuthMethods     []vibeAuthMethod `json:"authMethods"`
	}
	if err := connection.Call(initCtx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"_meta": map[string]bool{vibeBrowserAuth: true},
		},
	}, &initialized); err != nil {
		return vibeSignInAttempt{}, l10n.NewError("Managed vibe-acp could not initialize Mistral sign-in (%s).", vibeSignInErrorDetail(err))
	}
	if initialized.ProtocolVersion != 1 ||
		!slices.ContainsFunc(initialized.AuthMethods, func(method vibeAuthMethod) bool { return method.ID == vibeBrowserAuth }) {
		return vibeSignInAttempt{}, l10n.NewError("Managed vibe-acp did not offer Mistral browser sign-in.")
	}

	var started struct {
		Meta map[string]vibeSignInAttempt `json:"_meta"`
	}
	if err := connection.Call(ctx, "authenticate", vibeAuthenticate(map[string]string{"action": "start"}), &started); err != nil {
		return vibeSignInAttempt{}, l10n.NewError("Vibe could not start Mistral sign-in (%s).", vibeSignInErrorDetail(err))
	}
	attempt := started.Meta[vibeBrowserAuth]
	link, err := url.Parse(attempt.SignInURL)
	if err != nil || link.Scheme != "https" || link.Hostname() != "console.mistral.ai" || link.User != nil ||
		attempt.AttemptID == "" || !attempt.ExpiresAt.After(time.Now()) {
		return vibeSignInAttempt{}, l10n.NewError("Vibe returned an invalid Mistral sign-in attempt.")
	}
	return attempt, nil
}

// Vibe reports browser sign-in failures as a user-facing RPC message. The
// protocol error's data and the bridge's stderr are diagnostic channels.
func vibeSignInErrorDetail(err error) string {
	var rpcError *acp.RPCError
	if errors.As(err, &rpcError) {
		return rpcError.Message
	}
	return err.Error()
}
