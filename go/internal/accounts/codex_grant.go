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
func RefreshCodexGrant(ctx context.Context, request *QuotaRefreshRequest, gate *core.Gate, rejected map[string]struct{}) GrantCheck {
	return refreshCodexGrant(ctx, request, gate, rejected, CodexLauncherManaged, codexUsageRequestTimeout)
}

func refreshCodexGrant(ctx context.Context, request *QuotaRefreshRequest, gate *core.Gate, rejected map[string]struct{}, launcher CodexLauncher, timeout time.Duration) GrantCheck {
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

	// Final, as for Claude: only signing in again helps, so a session that
	// failed on this login has nothing to wait for (ObserveGrant).
	expired := GrantCheckFailed{Cause: GrantCauseExpired, Detail: "the Codex login expired and holds no refresh token to renew it"}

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
	if early, err := readCodexGrant(credentialPath, rejected); err == nil {
		if refusal := slot.observe(earlySeen, &early.GrantFacts); refusal != nil {
			slog.Debug("renewal waits for the Codex login to change",
				"profile_id", quotaDisplay(request.ProfileID),
				"error", quotaDisplay(refusal.Error()),
			)
			return GrantCheckFailed{Cause: GrantCauseRefused, Detail: "renewal waits for the Codex login to change: " + refusal.Error()}
		}
		if codexLoginExpired(&early.GrantFacts, time.Now().UnixMilli()) {
			return expired
		}
		if !codexLoginNeedsRefresh(&early.GrantFacts, time.Now().UnixMilli()) {
			return GrantCheckWaiting{DueAtMs: dueAfter(&early.GrantFacts)}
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
	facts, err := readCodexGrant(credentialPath, rejected)
	if err != nil {
		return failed("login_source", err)
	}
	if refusal := slot.observe(seen, &facts.GrantFacts); refusal != nil {
		slog.Debug("renewal waits for the Codex login to change",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(refusal.Error()),
		)
		return GrantCheckFailed{Cause: GrantCauseRefused, Detail: "renewal waits for the Codex login to change: " + refusal.Error()}
	}
	if codexLoginExpired(&facts.GrantFacts, time.Now().UnixMilli()) {
		return expired
	}
	if !codexLoginNeedsRefresh(&facts.GrantFacts, time.Now().UnixMilli()) {
		return GrantCheckWaiting{DueAtMs: dueAfter(&facts.GrantFacts)}
	}

	var client *CodexUsageClient
	failure := codexPrepareClient(ctx, logger, &client, request.Cwd, environment, launcher, &prepared, timeout)
	if failure != nil {
		return failed("refresh", failure)
	}
	defer func() {
		if client != nil {
			client.Shutdown(context.WithoutCancel(ctx), logger)
		}
	}()
	// A refresh token is spent before the new login is persisted, so the
	// exchange must not be cut short: the daemon's handoff waits for it once
	// it has begun, and is not delayed by one that has not.
	admission, err := gate.EnterUnlessDraining("Codex login renewal")
	if err != nil {
		slog.Debug("deferring the Codex login renewal until after the daemon handoff", "error", quotaDisplay(err.Error()))
		return GrantCheckDeferred{}
	}
	func() {
		defer admission.Release()
		failure = codexRunRefreshToken(logger, &client)
	}()
	after, readErr := readCodexGrant(credentialPath, nil)
	if readErr == nil && after.accessToken != nil && core.ExchangeRenewed(facts.accessToken, *after.accessToken) {
		slot.clear()
		slog.Info("refreshed the Codex login", "profile_id", quotaDisplay(request.ProfileID), "elapsed_ms", time.Since(started).Milliseconds())
		return GrantCheckRenewed{DueAtMs: dueAfter(&after.GrantFacts)}
	}
	if failure != nil {
		if failure.refused && facts.RefreshFingerprint != nil {
			// Only a refusal of the grant this check started from is recorded:
			// a login another process replaced meanwhile is a new grant.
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
			cause = GrantCauseRefused
		}
		return GrantCheckFailed{Cause: cause, Detail: "could not refresh the Codex login: " + failure.Reason}
	}
	return failed("refresh", errors.New("Codex login refresh did not renew the access token"))
}
