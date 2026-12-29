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
	if options.CLI || options.Method != nil {
		return l10n.NewError("Use `%[1]s` without --cli or --method to create a %[2]s key through Mistral sign-in.", core.MjCommand("login --profile "+id), keyName)
	}
	profileHome, err := core.ExpandLocal(profile.Home)
	if err != nil {
		return err
	}
	// The sign-in is interactive and the key it creates is lost with the
	// temporary home, so a path the write would refuse stops the login
	// before it.
	if err := core.PrepareVibeSignInKeyPath(profileHome); err != nil {
		return l10n.NewError("Mjolnir cannot store a Mistral key for profile %[1]s, so Mistral sign-in did not start (%[2]s).", id, err)
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	stop := context.AfterFunc(core.PreparationCancellation(ctx), cancel)
	defer stop()

	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, privateStage.Release()) }()
	home := privateStage.Path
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
	child, err := core.SupervisedPipeChildSpawnUntilOwnerExits(command)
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
			return l10n.NewError("The Mistral sign-in link expired. Run `%s` for a new link.", core.MjCommand("login --profile "+id))
		case err != nil:
			return l10n.NewError("Mistral did not complete sign-in (%s).", vibeSignInErrorDetail(err))
		default:
			return l10n.NewError("Mistral did not complete sign-in. Check the browser and run `%s` to try again.", core.MjCommand("login --profile "+id))
		}
	}
	if ctx.Err() != nil {
		return l10n.NewError("Mistral sign-in cancelled.")
	}
	key, err := core.VibeIssuedKey(home)
	if err != nil {
		return err
	}
	if err := core.WriteVibeSignInKey(profileHome, key); err != nil {
		return err
	}
	fmt.Println(l10n.F("Saved the Mistral API key for profile %s.", id))
	fmt.Println(l10n.F("The profile now uses this key ahead of any other %[1]s. To stop using it, delete %[2]s.", keyName, core.VibeSignInKeyPath(profileHome)))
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
