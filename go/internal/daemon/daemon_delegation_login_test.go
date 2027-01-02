package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
)

// The policy is the one writer of a profile's publication: a renewal the
// provider refused for good, for a check that covered the rejected login, is
// recorded and ends with the next outcome; the failover owner's blocked
// sessions are published as their count, and the profile's first blocked
// session of an expired login is told to the user once.
func TestAnExpiredLoginPublishesItsBlockedSessionsAndNoticesOnce(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	p, setProfile := quotaExtraTestPolicy(t)
	setProfile(t.TempDir(), true, false)
	quotaExtraScan(t, p)
	if len(p.batch.Profiles) != 1 {
		t.Fatalf("the scan lists %d profiles, want 1", len(p.batch.Profiles))
	}
	request := p.batch.Profiles[0]
	quotaExtraAnswer(p, request)
	publication := func() accounts.QuotaReportPublication {
		reports := p.reports.Lock()
		defer p.reports.Unlock()
		return (*reports)["x"]
	}
	notices := func() []string {
		held := p.state.notices.Lock()
		defer p.state.notices.Unlock()
		var texts []string
		for _, notice := range *held {
			texts = append(texts, notice.notice.Text)
		}
		return texts
	}
	// What every surface shows: the published quota snapshot's report.
	published := func() int {
		board := p.state.quota.Lock()
		defer p.state.quota.Unlock()
		return board.snapshot.Get().Reports["x"].BlockedSessions
	}
	rejected := map[string]struct{}{"failed-token": {}}
	p.batch.RejectedLogins = map[string]map[string]struct{}{"x": rejected}

	evidence := p.state.loginEvidence.Load()
	p.Quota(QuotaUpdateGrant{Request: request, Check: accounts.GrantCheckFailed{Cause: "refresh"}, RejectedLogins: rejected})
	if held := publication(); held.ExpiredLogin() {
		t.Fatal("a transient renewal failure expired the login")
	}
	p.Quota(QuotaUpdateGrant{Request: request, Check: accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused}, RejectedLogins: rejected})
	held := publication()
	if !held.TerminallyRefused("failed-token") {
		t.Fatalf("the refusal was not recorded: %v", held.RefusedLogins)
	}
	if p.state.loginEvidence.Load() == evidence {
		t.Fatal("the publication changed without a note for the failover owner")
	}

	before := len(notices())
	p.LoginBlocked(loginBlockedUpdate{profile: "x", sessions: []string{"s1", "s2"}})
	if got := publication().BlockedSessions; got != 2 {
		t.Fatalf("blocked sessions = %d, want 2", got)
	}
	if got := published(); got != 2 {
		t.Fatalf("published blocked sessions = %d, want 2", got)
	}
	told := notices()[before:]
	if len(told) != 1 || !strings.Contains(told[0], "2 sessions") || !strings.Contains(told[0], "login --profile x") {
		t.Fatalf("notices = %q", told)
	}
	p.LoginBlocked(loginBlockedUpdate{profile: "x", sessions: []string{"s1"}})
	if got := publication().BlockedSessions; got != 1 || len(notices()) != before+1 {
		t.Fatalf("blocked sessions = %d after %d notices", got, len(notices())-before)
	}
	// A publication replaced for the profile keeps the owner's report.
	reports := p.reports.Lock()
	p.publishReports(*reports, "x")
	p.reports.Unlock()
	if got := publication().BlockedSessions; got != 1 {
		t.Fatalf("blocked sessions after a publication = %d, want 1", got)
	}

	due := int64(1)
	p.Quota(QuotaUpdateGrant{Request: request, Check: accounts.GrantCheckRenewed{DueAtMs: &due}, RejectedLogins: rejected})
	if held := publication(); held.ExpiredLogin() {
		t.Fatal("a renewal left the login expired")
	}
	p.LoginBlocked(loginBlockedUpdate{profile: "x"})
	if got := publication().BlockedSessions; got != 0 {
		t.Fatalf("blocked sessions = %d, want 0", got)
	}
	if got := published(); got != 0 {
		t.Fatalf("published blocked sessions = %d, want 0", got)
	}
}
