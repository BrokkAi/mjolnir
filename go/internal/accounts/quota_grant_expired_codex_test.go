//go:build unix

package accounts

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The Codex twin of the Claude test: a scheduled grant check of a ChatGPT
// login that expired with no refresh token is final evidence that the logins a
// session failed on cannot be renewed. A login that is merely not renewable now
// (unexpired without a refresh token, an API key, signed out) is not, a
// transient failure is not, and a replaced login ends it. Every case answers
// from the plain read, so no program is prepared.
func TestAnExpiredCodexLoginWithoutARefreshTokenIsTerminalEvidenceOfTheGrantCheck(t *testing.T) {
	rejected := map[string]struct{}{"rejected": {}}
	var publication QuotaReportPublication
	observe := func(check func(home string) GrantCheck, home string) bool {
		publication.ObserveGrant("codex", core.HarnessKindCodex, check(home), rejected)
		return publication.TerminallyRefused("rejected")
	}
	check := func(home string) GrantCheck {
		request := codexQuotaRequest(home, nil)
		return refreshCodexGrant(t.Context(), &request, core.NewGate(), rejected, codexGrantLauncher(home), time.Minute)
	}
	login := func(expiresIn time.Duration, authMode string) string {
		home := t.TempDir()
		writeCodexLogin(t, home, expiresIn, 2*time.Hour, authMode, "")
		return home
	}
	expired := login(-time.Minute, "chatgpt")
	if got, ok := check(expired).(GrantCheckFailed); !ok || got.Cause != GrantCauseExpired {
		t.Fatalf("an expired login with nothing to renew it is %#v", got)
	}
	if !observe(check, expired) {
		t.Fatal("an expired login with nothing to renew it is not terminal evidence")
	}
	if publication.LoginError == nil {
		t.Fatal("the person is not told the login cannot be renewed")
	}
	if observe(check, login(time.Hour, "chatgpt")) {
		t.Fatal("an unexpired login without a refresh token is terminal evidence")
	}
	// An API-key login can carry the JWT of an earlier ChatGPT login: it names
	// no expiry, because nothing signs in with that token.
	if observe(check, login(-time.Minute, "apikey")) {
		t.Fatal("an API-key login with a leftover expired token is terminal evidence")
	}
	if observe(check, t.TempDir()) {
		t.Fatal("a signed-out profile is terminal evidence")
	}
	if !observe(check, expired) {
		t.Fatal("the expired login is not terminal evidence again")
	}
	// The person signs in again: the evidence ends.
	writeCodexLogin(t, expired, time.Hour, time.Minute, "chatgpt", "")
	if observe(check, expired) {
		t.Fatal("a replaced login stays terminal evidence")
	}
}

// A renewal that failed for a transient reason (here the program is missing)
// is not final: the login might renew on the next check.
func TestATransientCodexRenewalFailureIsNotTerminalEvidenceOfTheGrantCheck(t *testing.T) {
	home := t.TempDir()
	writeCodexAuth(t, home, time.Minute, 2*time.Hour)
	request := codexQuotaRequest(home, nil)
	rejected := map[string]struct{}{"rejected": {}}
	check := refreshCodexGrant(t.Context(), &request, core.NewGate(), rejected, codexLauncherProgram(filepath.Join(home, "missing")), time.Minute)
	failed, ok := check.(GrantCheckFailed)
	if !ok || failed.Cause != "refresh" {
		t.Fatalf("the check is %#v, want a failed renewal", check)
	}
	var publication QuotaReportPublication
	publication.ObserveGrant("codex", core.HarnessKindCodex, check, rejected)
	if publication.TerminallyRefused("rejected") {
		t.Fatal("a transient renewal failure is terminal evidence")
	}
}
