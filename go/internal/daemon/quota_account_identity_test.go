package daemon

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// agyAccount drives one Antigravity profile through the daemon's own steps:
// a scan builds the request (QuotaRefreshProfiles), the publication adopts
// its cache identity and is seeded from the store, and each check is saved
// and published. Restart empties the publications and keeps the store.
type agyAccount struct {
	t       *testing.T
	home    string
	config  controller.Controller
	reports accounts.QuotaReportMap
}

func newAgyAccount(t *testing.T) *agyAccount {
	config := core.DefaultConfig()
	home := t.TempDir()
	config.Profiles = map[string]core.HarnessProfile{"agy": core.NewHarnessProfile(core.HarnessKindAntigravity, home)}
	return &agyAccount{t: t, home: home, config: controller.Controller{Config: config}, reports: accounts.QuotaReportMap{}}
}

// signIn writes a synthetic login file; an empty email names no account. The
// tokens differ per call, as after a token refresh or another sign-in.
func (a *agyAccount) signIn(email, token string) {
	path := core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, a.home)
	named := ""
	if email != "" {
		named = fmt.Sprintf(`"id_token_email":%q,`, email)
	}
	login := fmt.Sprintf(`{%s"token":{"access_token":"access-%s","refresh_token":"refresh-%s","expiry":"2099-01-01T00:00:00Z"}}`, named, token, token)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		a.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(login), 0o600); err != nil {
		a.t.Fatal(err)
	}
}

func (a *agyAccount) request() accounts.QuotaRefreshRequest {
	return QuotaRefreshProfiles(&a.config)[0]
}

// adopt is policy.reconcilePublications for the one profile.
func (a *agyAccount) adopt() accounts.QuotaReportPublication {
	request := a.request()
	for _, id := range reconcileQuotaPublications(&a.reports, map[string]string{"agy": request.CacheIdentity()}) {
		publication := a.reports[id]
		if err := restoreQuotaPublication(&publication); err != nil {
			a.t.Fatal(err)
		}
		a.reports[id] = publication
	}
	return a.reports["agy"]
}

func (a *agyAccount) restart() accounts.QuotaReportPublication {
	a.reports = accounts.QuotaReportMap{}
	return a.adopt()
}

func (a *agyAccount) check(report wiretypes.ProfileQuota) accounts.QuotaReportPublication {
	report.ProfileID, report.Harness, report.RefreshedAtEpochSeconds = "agy", core.HarnessKindAntigravity, core.EpochSeconds()
	request := a.request()
	if err := store.SaveQuotaReport(request.CacheIdentity(), &report); err != nil {
		a.t.Fatal(err)
	}
	if !publishQuotaOutcome(&a.reports, &accounts.QuotaRefreshOutcome{CacheIdentity: request.CacheIdentity(), Report: report}) {
		a.t.Fatal("the check was not published")
	}
	return a.reports["agy"]
}

func agyWindows(remaining uint8, resetsAt *int64) []wiretypes.QuotaWindow {
	return []wiretypes.QuotaWindow{{Label: "Gemini", RemainingPercent: &remaining, ResetsAtEpochSeconds: resetsAt}}
}

// Hard-won: #2250: after a sign-in to another account in the same profile, the old account's last good reading, reset times and "verification required" link survived the new account's first failed check and a restart
func TestAntigravityAccountStateFollowsTheAccountNotTheProfile(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::quota_account_identity::tests") {
		return
	}
	resetsAt := int64(core.EpochSeconds()) + 7200
	page, timeout := "https://accounts.google.com/v3/signin/continue", "timed out"
	// Each case has its own home, so its own keys in the one store.
	for _, c := range []struct {
		name, email string
		kept        bool // whether the second login is still the first one's account
	}{
		{"another account", "b@example.test", false},
		{"login naming no account", "", false},
		{"token refresh of the same account", "a@example.test", true}, // control
	} {
		for _, refusal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/refusal=%t", c.name, refusal), func(t *testing.T) {
				a := newAgyAccount(t)
				a.signIn("a@example.test", "1")
				a.adopt()
				if refusal {
					a.check(wiretypes.ProfileQuota{Windows: []wiretypes.QuotaWindow{}, Error: &timeout, AccountVerificationURL: &page})
				} else {
					a.check(wiretypes.ProfileQuota{Windows: agyWindows(3, &resetsAt)})
				}
				a.signIn(c.email, "2")
				a.adopt()
				failed := a.check(wiretypes.ProfileQuota{Windows: []wiretypes.QuotaWindow{}, Error: &timeout})
				restarted := a.restart()
				if live := failed.Report.AccountVerificationURL != nil; refusal && live != c.kept {
					t.Errorf("after the failed check, A's verification link kept = %t, want %t", live, c.kept)
				}
				if restored := restarted.Report != nil; refusal && restored != c.kept {
					t.Errorf("after a restart, A's refusal kept = %t, want %t", restored, c.kept)
				}
				if !refusal {
					// A timeout must not let scheduling use the last good reading of another account.
					if trusted := accounts.SchedulingReport(&failed, int64(core.EpochSeconds())) != nil; trusted != c.kept {
						t.Errorf("after the failed check, scheduling trusts A's reading = %t, want %t", trusted, c.kept)
					}
					if restored := restarted.LastGood != nil; restored != c.kept {
						t.Errorf("after a restart, A's last good kept = %t, want %t", restored, c.kept)
					}
					// A later good reading without a reset time gets one only from the same account.
					a.check(wiretypes.ProfileQuota{Windows: agyWindows(90, nil)})
					request := a.request()
					cached, err := store.LoadQuotaCache(request.CacheIdentity())
					if err != nil || cached == nil {
						t.Fatalf("stored reading = %+v, %v", cached, err)
					}
					if merged := cached.Windows[0].ResetsAtEpochSeconds != nil; merged != c.kept {
						t.Errorf("A's reset time merged into the new reading = %t, want %t", merged, c.kept)
					}
				}
			})
		}
	}
}

// Hard-won: #2250: state stored under the key that named no account was restored for whichever account signed in next
func TestStateStoredWithoutAnAccountIsNotRestoredForANamedAntigravityAccount(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::quota_account_identity::tests") {
		return
	}
	a := newAgyAccount(t)
	a.signIn("a@example.test", "1")
	request := a.request()
	// The key before the fix: configuration and home, no account.
	environment := map[string]any{}
	for key, value := range request.Environment {
		environment[key] = value
	}
	configuration, err := jsonvalue.Marshal([]any{request.ProfileID, string(request.Harness), environment})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	hash.Write(configuration)
	hash.Write([]byte(request.SourceHome))
	hash.Write([]byte{0})
	resetsAt := int64(core.EpochSeconds()) + 7200
	good := wiretypes.ProfileQuota{ProfileID: "agy", Harness: core.HarnessKindAntigravity, Windows: agyWindows(3, &resetsAt), RefreshedAtEpochSeconds: core.EpochSeconds()}
	if err := store.SaveQuotaReport(core.LowerHex(hash.Sum(nil)), &good); err != nil {
		t.Fatal(err)
	}
	if restored := a.restart(); restored.LastGood != nil {
		t.Errorf("a named account restores the reading stored under the old key: %+v", restored.LastGood.Windows)
	}
	a.signIn("", "2")
	if restored := a.restart(); restored.LastGood != nil {
		t.Error("an unidentified account restores a reading from the old key")
	}
}

// Removing an unidentified Antigravity login must not leave the profile on
// that login's key, where a failed probe and a restart would restore its
// verification refusal.
func TestASignedOutAntigravityProfileDoesNotKeepAnUnidentifiedLoginsRefusal(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::quota_account_identity::tests") {
		return
	}
	page, timeout := "https://accounts.google.com/v3/signin/continue", "timed out"
	a := newAgyAccount(t)
	a.signIn("", "1")
	unidentified := a.request()
	a.adopt()
	a.check(wiretypes.ProfileQuota{Windows: []wiretypes.QuotaWindow{}, Error: &timeout, AccountVerificationURL: &page})

	// A login that cannot be read keeps the slot of the login the last scan saw.
	marker := core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, a.home)
	if err := os.WriteFile(marker, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := a.request()
	if !unreadable.LoginUnreadable() {
		t.Fatal("a malformed login was not reported as unreadable")
	}
	unreadable.KeepLoginOnReadError([]accounts.QuotaRefreshRequest{unidentified})
	if unreadable.LoginUnreadable() || unreadable.CacheIdentity() != unidentified.CacheIdentity() {
		t.Fatal("an unreadable login did not keep the slot of the unidentified login")
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	signedOut := a.request()
	signedOut.KeepLoginOnReadError([]accounts.QuotaRefreshRequest{unidentified})
	if signedOut.CacheIdentity() == unidentified.CacheIdentity() {
		t.Fatal("a signed-out profile shares the key of an unidentified login")
	}
	a.adopt()
	var manager accounts.QuotaManager
	result := manager.StartProbe(signedOut)(t.Context())
	defer result.Discard(t.Context())
	report := result.Outcome.Report
	if result.Outcome.SourceChanged || report.Error == nil || !strings.Contains(*report.Error, "not signed in") {
		t.Fatalf("the signed-out probe did not fail as signed out: %+v", result.Outcome)
	}
	if !publishQuotaOutcome(&a.reports, &result.Outcome) {
		t.Fatal("the signed-out probe was not published")
	}
	if a.reports["agy"].Report.AccountVerificationURL != nil {
		t.Error("the failed probe of the signed-out profile carried the old verification link")
	}
	if restarted := a.restart(); restarted.Report != nil && restarted.Report.AccountVerificationURL != nil {
		t.Error("a restart restored the old refusal for the signed-out profile")
	}

	// Control: the unidentified login still owns its refusal.
	a.signIn("", "2")
	if restarted := a.restart(); restarted.Report == nil || restarted.Report.AccountVerificationURL == nil {
		t.Error("the unidentified login lost its refusal")
	}
}

func TestQuotaPublicationRestoresBorrowedVerificationOwner(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::quota_account_identity::tests") {
		return
	}
	a := newAgyAccount(t)
	a.signIn("", "1")
	a.adopt()
	owner, other := "A", "B"
	page, refusal, timeout := "https://example.test/verify", "verification required", "timeout"
	reset := int64(core.EpochSeconds()) + 7200
	a.check(wiretypes.ProfileQuota{AccountIdentityHash: &owner, Windows: agyWindows(70, &reset)})
	a.check(wiretypes.ProfileQuota{Error: &refusal, AccountVerificationURL: &page, Windows: agyWindows(42, nil)})
	a.check(wiretypes.ProfileQuota{Error: &timeout})

	checkOwner := func(report *wiretypes.ProfileQuota) {
		t.Helper()
		if report == nil || report.AccountVerificationURL == nil || *report.AccountVerificationURL != page ||
			report.AccountIdentityHash != nil || report.BorrowedAccountIdentityHash == nil || *report.BorrowedAccountIdentityHash != owner {
			t.Fatalf("expected anonymous verification refusal with owner A, got %+v", report)
		}
	}
	checkOwner(a.restart().Report)
	checkOwner(a.check(wiretypes.ProfileQuota{Error: &timeout}).Report)
	if a.check(wiretypes.ProfileQuota{Error: &timeout, AccountIdentityHash: &other}).Report.AccountVerificationURL != nil {
		t.Fatal("B inherited A's verification link")
	}
	if a.restart().Report != nil {
		t.Fatal("restart restored A's refusal after B's check")
	}
}
