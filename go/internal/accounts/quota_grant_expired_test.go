//go:build !darwin

package accounts

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A scheduled grant check of a login that expired with no refresh token is
// final evidence that the logins a session failed on cannot be renewed; a
// login that is merely not renewable now (unexpired without a refresh token,
// or signed out) is not, and a login that is replaced ends it.
func TestAnExpiredLoginWithoutARefreshTokenIsTerminalEvidenceOfTheGrantCheck(t *testing.T) {
	const profile = "claude1"
	rejected := map[string]struct{}{"rejected": {}}
	check := func(home string) GrantCheck {
		request := QuotaRefreshRequest{
			Harness: core.HarnessKindClaude, ProfileID: profile,
			AuthScheme: core.AuthSchemeNativeLogin{}, SourceHome: home,
		}
		return RefreshClaudeGrant(t.Context(), &request, core.EpochMillis(), ClaudeLauncherProgram{Value: "claude"}, core.NewGate(), rejected)
	}
	var publication QuotaReportPublication
	observe := func(home string) bool {
		publication.ObserveGrant(profile, core.HarnessKindClaude, check(home), rejected)
		return publication.TerminallyRefused("rejected")
	}
	expired := t.TempDir()
	claudeWriteCredentials(t, expired, claudeCredentials("expired", nil, 1))
	if !observe(expired) {
		t.Fatal("an expired login with nothing to renew it is not terminal evidence")
	}
	if publication.LoginError == nil {
		t.Fatal("the person is not told the login cannot be renewed")
	}
	unexpired := t.TempDir()
	claudeWriteCredentials(t, unexpired, claudeCredentials("fresh", nil, core.EpochMillis()+claudeOneHourMs))
	if observe(unexpired) {
		t.Fatal("an unexpired login without a refresh token is terminal evidence")
	}
	if !observe(expired) {
		t.Fatal("the expired login is not terminal evidence again")
	}
	if observe(t.TempDir()) {
		t.Fatal("a signed-out profile is terminal evidence")
	}
	if !observe(expired) {
		t.Fatal("the expired login is not terminal evidence again")
	}
	// The person signs in again: the evidence ends.
	claudeWriteCredentials(t, expired, claudeCredentials("signed-in-again", nil, core.EpochMillis()+claudeOneHourMs))
	if observe(expired) {
		t.Fatal("a replaced login stays terminal evidence")
	}
}
