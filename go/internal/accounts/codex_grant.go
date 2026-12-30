package accounts

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RefreshCodexGrant renews a Codex profile's ChatGPT login ahead of its
// expiry (#1874). The daemon is the only refresher: session copies carry no
// refresh token. Like RefreshClaudeGrant it runs apart from the usage probe,
// so a profile that is disabled, or held by a usage rate limit, still has its
// grant renewed while a session's copy depends on it.
//
// A probe of an enabled profile renews the same login through
// refreshCodexChatGPT. Both decide from the file under the credential guard
// and the refusal record, so whichever runs second finds a current login and
// does nothing.
func RefreshCodexGrant(ctx context.Context, request *QuotaRefreshRequest, gate *core.Gate) GrantCheck {
	return refreshCodexGrant(ctx, request, gate, CodexLauncherHost)
}

func refreshCodexGrant(ctx context.Context, request *QuotaRefreshRequest, gate *core.Gate, launcher CodexLauncher) GrantCheck {
	if _, chatGPT := request.CodexSource.(core.CodexQuotaSourceChatGptLogin); request.Harness != core.HarnessKindCodex || !chatGPT {
		return GrantCheckNotApplicable{}
	}
	started := time.Now()
	logger := slog.Default()
	environment := maps.Clone(request.Environment)
	if environment == nil {
		environment = map[string]string{}
	}
	credentialPath := core.HarnessAuthenticationMarker(core.HarnessKindCodex, request.SourceHome)
	failed := func(cause string, err error) GrantCheck {
		slog.Debug("could not refresh the Codex login",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(err.Error()),
		)
		return GrantCheckFailed{Cause: cause, Detail: "could not refresh the Codex login: " + err.Error()}
	}

	rule, _ := core.HarnessKindCodex.RefreshRule()
	dueAfter := func(facts *core.GrantFacts) *int64 {
		dueAt, ok := core.RefreshDueAt(rule, facts)
		if !ok {
			return nil
		}
		return &dueAt
	}
	// Most checks find the login current. They read it without the guard and
	// without preparing a program; a due login is decided again under the
	// guard.
	// The refusal record's version is taken before the read: observe clears a
	// refusal only if nothing newer was recorded since the version was seen.
	slot := slotRecord(core.HarnessKindCodex, credentialPath)
	earlySeen := slot.version()
	// A login whose grant was refused is not renewed again until it changes,
	// so neither is a program prepared for it.
	if early, err := readCodexGrant(credentialPath); err == nil {
		if refusal := slot.observe(earlySeen, &early); refusal != nil {
			slog.Debug("renewal waits for the Codex login to change",
				"profile_id", quotaDisplay(request.ProfileID),
				"error", quotaDisplay(refusal.Error()),
			)
			return GrantCheckFailed{Cause: "refused", Detail: "renewal waits for the Codex login to change: " + refusal.Error()}
		}
		if !codexLoginNeedsRefresh(&early, time.Now().UnixMilli()) {
			return GrantCheckWaiting{DueAtMs: dueAfter(&early)}
		}
	}

	// The program is prepared before the guard is taken: an installation can
	// download, and nothing else waits on the guard for that.
	prepared, err := launcher.prepare(ctx, environment)
	if err != nil {
		return failed("refresh", err)
	}
	defer func() { prepared.release() }()
	guard, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindCodex, credentialPath)
	if err != nil {
		return failed("login_source", err)
	}
	defer guard.Release()

	seen := slot.version()
	facts, err := readCodexGrant(credentialPath)
	if err != nil {
		return failed("login_source", err)
	}
	if refusal := slot.observe(seen, &facts); refusal != nil {
		slog.Debug("renewal waits for the Codex login to change",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(refusal.Error()),
		)
		return GrantCheckFailed{Cause: "refused", Detail: "renewal waits for the Codex login to change: " + refusal.Error()}
	}
	if !codexLoginNeedsRefresh(&facts, time.Now().UnixMilli()) {
		return GrantCheckWaiting{DueAtMs: dueAfter(&facts)}
	}

	// A refresh token is spent before the new login is persisted, so the
	// exchange must not be cut short: the daemon's handoff waits for it once
	// it has begun, and is not delayed by one that has not.
	admission, err := gate.EnterUnlessDraining("Codex login renewal")
	if err != nil {
		slog.Debug("deferring the Codex login renewal until after the daemon handoff", "error", quotaDisplay(err.Error()))
		return GrantCheckDeferred{}
	}
	defer admission.Release()

	// Once admitted, the exchange is not cancelled with ctx: a cancellation
	// could stop the app-server after it spent the refresh token and before
	// it saved the new login. codexUsageRequestTimeout still bounds it.
	var client *CodexUsageClient
	failure := refreshLoginWithCacheRoot(context.WithoutCancel(ctx), logger, &client, request.Cwd, environment, launcher, &prepared)
	if client != nil {
		defer client.Shutdown(context.WithoutCancel(ctx), logger)
	}
	if failure != nil {
		if failure.refused && facts.RefreshFingerprint != nil {
			// Only a refusal of the grant this check started from is recorded:
			// a login another process replaced meanwhile is a new grant.
			after, readErr := readCodexGrant(credentialPath)
			if readErr == nil && quotaEqualOptional(after.RefreshFingerprint, facts.RefreshFingerprint) {
				slot.refuse(facts.RefreshFingerprint, errors.New(failure.Reason))
			}
		}
		slog.Debug("could not refresh the Codex login ahead of expiry",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(failure.Detail),
		)
		cause := "refresh"
		if failure.refused {
			cause = "refused"
		}
		return GrantCheckFailed{Cause: cause, Detail: "could not refresh the Codex login: " + failure.Reason}
	}
	slot.clear()
	renewed, err := readCodexGrant(credentialPath)
	if err != nil {
		return failed("login_source", err)
	}
	slog.Info("refreshed the Codex login",
		"profile_id", quotaDisplay(request.ProfileID),
		"elapsed_ms", time.Since(started).Milliseconds(),
	)
	// The credential sync pushes the renewed login to sessions.
	return GrantCheckRenewed{DueAtMs: dueAfter(&renewed)}
}
