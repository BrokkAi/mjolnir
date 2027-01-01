// Port of mj-accounts/src/quota.rs.

// One-pane quota collection for Mjolnir harness profiles.

package accounts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	// chrono-tz carries the IANA zone database; so does the Go build, so a
	// host without zoneinfo still reads a reset stated in a named zone.
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The quota types and labels this module re-exports from mj-client (Rust's
// `pub use mj_client::quota::{...}`).
type (
	ProfileQuota = wiretypes.ProfileQuota
	QuotaWindow  = wiretypes.QuotaWindow
)

const (
	APILabel         = wiretypes.APILabel
	IdleLabel        = wiretypes.IdleLabel
	NotReportedLabel = wiretypes.NotReportedLabel
)

// ProjectsExhaustion re-exports client.ProjectsExhaustion.
func ProjectsExhaustion(window *wiretypes.QuotaWindow, now uint64) bool {
	return wiretypes.ProjectsExhaustion(window, now)
}

// The Codex quota source types this module re-exports from mj-core (Rust's
// `pub use mj_core::config::{CodexQuotaSource, ProviderCredential}`).
type (
	CodexQuotaSource   = core.CodexQuotaSource
	ProviderCredential = core.ProviderCredential
)

// RetryAfterHeader re-exports core.RetryAfterHeader (Rust's
// `pub use mj_core::retry_after::retry_after_header`).
func RetryAfterHeader(headers http.Header) (time.Duration, bool) {
	return core.RetryAfterHeader(headers)
}

// SurfaceQuotaReport clones a daemon report for a user-facing quota surface,
// retaining only unscoped windows, Claude's Fable allowance and Antigravity's
// pools. Internal selection and health keep the complete report.
func SurfaceQuotaReport(report *wiretypes.ProfileQuota) wiretypes.ProfileQuota {
	visible := *report
	if report.Harness == core.HarnessKindAntigravity {
		visible.Windows = slices.Clone(report.Windows)
		return visible
	}
	fableWeekly := report.FableWeeklyWindow()
	visible.Windows = make([]wiretypes.QuotaWindow, 0, len(report.Windows)+1)
	for _, window := range report.Windows {
		if window.ModelScope == nil {
			visible.Windows = append(visible.Windows, window)
		}
	}
	if fableWeekly != nil {
		visible.Windows = append(visible.Windows, *fableWeekly)
	}
	return visible
}

// QuotaAccountIdentity returns the opaque key of the account or shared login
// a profile's quota comes from, or nil when that cannot be known. Profiles
// with the same key read one quota, so user-facing quota bars merge them.
// Meta's response names the account when it reports one; otherwise the Muse
// adapters share one login when they point at one home.
func QuotaAccountIdentity(profile *core.HarnessProfile, report *wiretypes.ProfileQuota) *string {
	if report != nil && report.AccountIdentityHash != nil {
		return report.AccountIdentityHash
	}
	if profile == nil {
		return nil
	}
	return quotaSourceIdentity(profile.Kind, profile.Home)
}

// quotaSourceIdentity is the fallback shared identity of a profile's quota
// source: the canonical home holding the login that both Muse adapters read.
func quotaSourceIdentity(kind core.HarnessKind, home string) *string {
	if !kind.IsMuse() || home == "" {
		return nil
	}
	if expanded, err := core.ExpandLocal(home); err == nil {
		home = expanded
	}
	hash := wiretypes.HashAccountIdentity(core.HarnessKindMuse, gateKey(home))
	return &hash
}

type QuotaRefreshRequest struct {
	ProfileID   string
	Harness     core.HarnessKind
	AuthScheme  core.AuthScheme
	SourceHome  string
	Environment map[string]string
	Cwd         string
	// CodexSource is where a Codex profile's quota comes from. Other
	// harnesses ignore it.
	CodexSource core.CodexQuotaSource
	// OpencodeUsagePriced is whether an OpenCode profile signs in through an
	// environment-supplied provider key rather than a login OpenCode itself
	// stores, so it is billed by usage the way Dsh and a Codex custom
	// provider are. Other harnesses ignore it.
	OpencodeUsagePriced bool
	// The scan freezes this value. CacheIdentity must never consult the
	// live file when comparing a running request with its replacement.
	loginHash string
}

// KindMayNeedManagedQuotaHarness is whether a quota check for this harness
// can call the managed installer at all (a host harness or the pinned
// Antigravity), decided from the kind alone, before reading any profile
// file. Whether one profile does (QuotaRefreshRequest.RunsHostHarness) also
// depends on its login and provider. Rust declares it on Unix only.
func KindMayNeedManagedQuotaHarness(kind core.HarnessKind) bool {
	switch kind {
	case core.HarnessKindCodex, core.HarnessKindGrok, core.HarnessKindClaude, core.HarnessKindAntigravity:
		return true
	default:
		return false
	}
}

// CacheIdentity hashes the request's configuration, never writing
// credentials into the cache key.
func (r *QuotaRefreshRequest) CacheIdentity() string {
	hash := sha256.New()
	// serde_json writes the (profile id, harness, environment) tuple as an
	// array, the environment's keys in order.
	environment := make(map[string]any, len(r.Environment))
	for key, value := range r.Environment {
		environment[key] = value
	}
	configuration, err := jsonvalue.Marshal([]any{r.ProfileID, string(r.Harness), environment})
	if err != nil {
		panic(fmt.Sprintf("serializable profile: %v", err))
	}
	hash.Write(configuration)
	hash.Write([]byte(r.SourceHome))
	switch source := r.CodexSource.(type) {
	case core.CodexQuotaSourceChatGptLogin:
	case core.CodexQuotaSourceProvider:
		hash.Write([]byte(source.Value.Host))
		hash.Write([]byte(source.Value.APIKey))
	case core.CodexQuotaSourceUsagePriced:
		hash.Write([]byte("usage-priced\x00"))
		hash.Write([]byte(source.Provider))
	case core.CodexQuotaSourceUnreadable:
		hash.Write([]byte("unreadable\x00"))
	}
	if r.OpencodeUsagePriced {
		hash.Write([]byte{1})
	} else {
		hash.Write([]byte{0})
	}
	if r.UsesQuotaLogin() {
		// Even a login with no account field gets a new key. The old
		// unscoped row may belong to anyone who signed in here (#2250).
		hash.Write([]byte("login\x00" + r.loginHash))
	}
	return core.LowerHex(hash.Sum(nil))
}

// RunsHostHarness is whether this profile's check or login renewal would
// call `quota_harness::locate`: the question the daemon's prewarm asks, so
// it installs nothing a check would not. It reads the Claude login file, so
// call it off any event loop. Claude's decision is runsCLI; Codex and Grok
// resolve their program before reading any login, so the kind and Codex's
// ChatGPT source decide. Rust declares it on Unix only.
func (r *QuotaRefreshRequest) RunsHostHarness() bool {
	if !KindMayNeedManagedQuotaHarness(r.Harness) {
		return false
	}
	switch r.Harness {
	case core.HarnessKindClaude:
		return r.AuthScheme.UsesNativeLoginFile() && runsCLI(r.SourceHome)
	case core.HarnessKindCodex:
		_, chatGPT := r.CodexSource.(core.CodexQuotaSourceChatGptLogin)
		return chatGPT
	default:
		// Grok and Antigravity resolve their program before reading any
		// login.
		return true
	}
}

// QuotaRefreshRequestForProfile builds the request for one configured
// profile. The harness home environment is composed here so every caller
// asks for quota the same way, and so a provider key is read from exactly
// one place.
func QuotaRefreshRequestForProfile(profileID string, profile *core.HarnessProfile, cwd string) QuotaRefreshRequest {
	environment := maps.Clone(profile.Environment.Resolved(core.ThisMachineOS()))
	if environment == nil {
		environment = map[string]string{}
	}
	profile.Kind.ConfigureProfileHomeEnvironment(profile.Home, core.HarnessHostCurrent(), environment)
	// A profile with no stored OpenCode login is usage-priced exactly when
	// the environment supplies a provider key (`mj doctor` and the sign-in
	// status recognize the same signal,
	// HarnessProfile.OpencodeEnvironmentLogins). A profile with a stored
	// login is usage-priced too when every stored credential is itself a
	// plain API key (`value.type == "key"`, whether exported from the
	// environment or typed into `opencode auth login`); any stored OAuth
	// login, for this provider or another, leaves billing unknown, because
	// OpenCode's own login database does not say which credential the
	// session actually uses.
	opencodeUsagePriced := false
	if profile.Kind == core.HarnessKindOpenCode {
		logins, err := ProfileLogins(profile)
		switch {
		case err != nil:
		case logins == nil:
			opencodeUsagePriced = len(profile.OpencodeEnvironmentLogins(core.ProfileOnlySite(core.ThisMachineOS()))) != 0
		default:
			parsed, err := jsonvalue.Parse(logins)
			items, isArray := parsed.([]any)
			if err == nil && isArray {
				opencodeUsagePriced = true
				for _, login := range items {
					value, _ := quotaJSONGet(login, "value")
					kind, _ := quotaJSONGet(value, "type")
					if text, ok := kind.(string); !ok || text != "key" {
						opencodeUsagePriced = false
						break
					}
				}
			}
		}
	}
	request := QuotaRefreshRequest{
		ProfileID:           profileID,
		Harness:             profile.Kind,
		AuthScheme:          profile.AuthScheme(),
		SourceHome:          profile.Home,
		Environment:         environment,
		Cwd:                 cwd,
		CodexSource:         core.CodexQuotaSourceOfProfile(*profile),
		OpencodeUsagePriced: opencodeUsagePriced,
	}
	login, err := request.readQuotaLogin()
	if err != nil {
		login = unreadableQuotaLogin
	}
	request.loginHash = login
	return request
}

// DefaultRateLimitHold is how long a profile's probes are held when the
// provider answers 429 without saying how long.
const DefaultRateLimitHold = 15 * time.Minute

// RateLimited is a provider's 429 (too many requests). Carried, as
// *RateLimited, as the error of a failed probe so the refresh can turn it
// into a hold.
type RateLimited struct {
	RetryAfter *time.Duration
}

func (*RateLimited) Error() string { return "rate limited" }

// AccountVerificationRequired is a provider's refusal to serve an account
// until its owner verifies it at URL. Carried, as
// *AccountVerificationRequired, as the error of a failed probe so the refresh
// can report the page. Its text leaves the page out: the page names the
// account and changes between checks, so it belongs in neither the log nor
// the comparison that logs a failure once.
type AccountVerificationRequired struct {
	URL string
}

func (*AccountVerificationRequired) Error() string { return "account verification required" }

// RateLimitHold is the hold for a 429: what the provider asked for, kept
// between one minute and six hours so a bad header can neither spin the
// poller nor park a profile for days.
func RateLimitHold(retryAfter *time.Duration) time.Duration {
	hold := DefaultRateLimitHold
	if retryAfter != nil {
		hold = *retryAfter
	}
	return min(max(hold, time.Minute), 6*time.Hour)
}

// QuotaRefreshInterval is how often each profile's quota is read again.
const QuotaRefreshInterval = 10 * time.Minute

// RefusedCheckSchedule is, for a check refused at attempt: when the
// provider's hold ends, and when the next check runs. A refused check does
// not shorten the regular cadence: the next one is an interval after this
// attempt, or the hold's end if later.
func RefusedCheckSchedule(attempt uint64, retryAfter *time.Duration) (until uint64, nextCheck uint64) {
	until = attempt + uint64(RateLimitHold(retryAfter)/time.Second)
	nextCheck = max(until, attempt+uint64(QuotaRefreshInterval/time.Second))
	return until, nextCheck
}

// HoldReport is what to publish after a probe was rate limited: the last
// good reading with the hold attached, so its numbers and age stay visible.
// With no good reading to keep, the rate-limit report itself.
func HoldReport(previous *wiretypes.ProfileQuota, limited wiretypes.ProfileQuota) wiretypes.ProfileQuota {
	if previous == nil || previous.Error != nil || previous.ConflictsWithAccount(&limited) {
		return limited
	}
	good := *previous
	good.Windows = slices.Clone(previous.Windows)
	good.RateLimitedUntilEpochSeconds = limited.RateLimitedUntilEpochSeconds
	good.NextCheckAtEpochSeconds = limited.NextCheckAtEpochSeconds
	return good
}

type QuotaRefreshOutcome struct {
	// CacheIdentity is captured from the request that produced this outcome.
	CacheIdentity      string
	Report             wiretypes.ProfileQuota
	CredentialsChanged bool
	// SourceChanged means this check saw a different login from the
	// request. Only a new source scan can adopt that login.
	SourceChanged bool
}

// QuotaReportPublication is one profile's authoritative quota publication.
// A nil Report means that its current identity has not completed a check
// yet.
type QuotaReportPublication struct {
	// LoginError is the renewal failure, independent of the usage API
	// result.
	LoginError        *string
	LoginErrorHarness core.HarnessKind
	// RefusedLogins are the access-token hashes the last grant check
	// concluded, for good, cannot be renewed (ObserveGrant). Sorted, and
	// replaced as a whole, never edited, so copies of a publication share it.
	// A publication for another identity starts without them.
	RefusedLogins []string
	// BlockedSessions is how many sessions wait on that expired login with no
	// other profile to move to (the failover owner is its one writer).
	BlockedSessions int
	CacheIdentity   string
	// Report is the latest probe, including a failure. Display surfaces keep
	// showing that failure through EffectiveReport.
	Report *wiretypes.ProfileQuota
	// LastGood is the newest probe with no error. Scheduling uses this when
	// Report failed, so a network error cannot turn a known-exhausted
	// profile into Unknown. Seeded from `quota_reset_cache` and updated only
	// when a probe succeeds.
	LastGood *wiretypes.ProfileQuota
}

// ObserveGrant takes in one grant check of the profile. rejectedLogins are
// the access-token hashes the check covered, the logins a session's turn
// failed on. It reports whether the publication changed.
//
// LoginError is what people see, and it follows any failed check after a
// rejection. The terminal refusal is a separate fact for the automatic
// failover: only a check that concluded for good that the login cannot be
// renewed (Cause "refused": the provider refused it; "expired": it expired
// with no refresh token) that covered rejected logins records them, and every
// other outcome ends it. A transient failure ("refresh", "login_source"), a deferral, a wait or
// a renewal never concludes that a login is expired.
func (p *QuotaReportPublication) ObserveGrant(profileID string, harness core.HarnessKind, check GrantCheck, rejectedLogins map[string]struct{}) bool {
	var loginError *string
	var terminal []string
	if len(rejectedLogins) > 0 {
		failed := false
		switch check := check.(type) {
		case GrantCheckFailed:
			failed = true
			if check.Cause == GrantCauseRefused || check.Cause == GrantCauseExpired {
				terminal = slices.Sorted(maps.Keys(rejectedLogins))
			}
		case GrantCheckWaiting:
			failed = check.DueAtMs == nil
		default:
		}
		if failed {
			message := wiretypes.RefusedLoginMessage(profileID)
			loginError = &message
		}
	}
	if loginError == nil {
		harness = ""
	}
	changed := false
	if !(p.LoginErrorHarness == harness && (p.LoginError == nil) == (loginError == nil) && (loginError == nil || *p.LoginError == *loginError)) {
		p.LoginError = loginError
		p.LoginErrorHarness = harness
		changed = true
	}
	if !slices.Equal(p.RefusedLogins, terminal) {
		p.RefusedLogins = terminal
		changed = true
	}
	return changed
}

// GrantCauseRefused is the GrantCheckFailed.Cause of a check whose renewal
// the provider refused: the login is not renewed again until it changes.
const GrantCauseRefused = "refused"

// GrantCauseExpired is the GrantCheckFailed.Cause of a check that found the
// login's access token expired with no refresh token: nothing renews it until
// the person signs in again. It is final, like GrantCauseRefused.
const GrantCauseExpired = "expired"

// TerminallyRefused says whether the last grant check concluded that the
// login whose access-token hash is fingerprint cannot be renewed.
func (p *QuotaReportPublication) TerminallyRefused(fingerprint string) bool {
	return slices.Contains(p.RefusedLogins, fingerprint)
}

// ExpiredLogin says whether the last grant check concluded that a login
// the profile's sessions failed on cannot be renewed.
func (p *QuotaReportPublication) ExpiredLogin() bool {
	return len(p.RefusedLogins) > 0
}

// SetBlockedSessions records how many sessions wait on the expired login for
// want of another profile to move to, and reports whether it changed. The
// daemon's failover owner is its one writer.
func (p *QuotaReportPublication) SetBlockedSessions(count int) bool {
	if p.BlockedSessions == count {
		return false
	}
	p.BlockedSessions = count
	return true
}

// ExpiredLoginBlockedSessions is how many sessions wait on the profile's
// confirmed expired login; 0 when the login is not confirmed expired, so a
// count left from before a recovery never shows. It is the one place the
// count shown to people is decided.
func (p *QuotaReportPublication) ExpiredLoginBlockedSessions() int {
	if !p.ExpiredLogin() {
		return 0
	}
	return p.BlockedSessions
}

func (p *QuotaReportPublication) EffectiveReport(profileID string) *wiretypes.ProfileQuota {
	var report wiretypes.ProfileQuota
	switch {
	case p.Report != nil:
		report = *p.Report
		report.Windows = slices.Clone(p.Report.Windows)
	case p.LoginError == nil:
		return nil
	default:
		harness := p.LoginErrorHarness
		if harness == "" {
			harness = core.HarnessKindClaude
		}
		report = wiretypes.ProfileQuota{
			ProfileID:               profileID,
			Harness:                 harness,
			Windows:                 []wiretypes.QuotaWindow{},
			RefreshedAtEpochSeconds: core.EpochSeconds(),
		}
	}
	if p.LoginError != nil {
		message := *p.LoginError
		report.Error = &message
	}
	report.BlockedSessions = p.ExpiredLoginBlockedSessions()
	return &report
}

// VerificationRefusal is why no new work may use the profile while its
// provider wants the account verified.
func (p *QuotaReportPublication) VerificationRefusal(profileID string) (string, bool) {
	words, ok := p.VerificationRefusalWords(profileID)
	return words.English(), ok
}

func (p *QuotaReportPublication) VerificationRefusalWords(profileID string) (l10n.Message, bool) {
	if p.Report == nil || p.Report.AccountVerificationURL == nil {
		return l10n.Message{}, false
	}
	return l10n.Msg("the provider requires account verification; run `%s` for the link", core.MjCommand("quota "+core.MjProfileOption(profileID))), true
}

// Older launch refusals can contain this account hold as a nested message.
var _ = l10n.Msg("the provider requires account verification; run `mj quota --profile %s` for the link", "")

type QuotaReportMap = map[string]QuotaReportPublication

// ProbeResult owns a completed check's client until FinishProbe takes it.
type ProbeResult struct {
	Outcome QuotaRefreshOutcome
	client  *CodexUsageClient
}

// Discard stops any client not taken by FinishProbe.
func (r *ProbeResult) Discard(ctx context.Context) {
	if client := r.client; client != nil {
		r.client = nil
		client.Shutdown(ctx, slog.Default())
	}
}

// FailedCheck gives a task that ended without a result a report of its own.
func FailedCheck(request *QuotaRefreshRequest, failure string) ProbeResult {
	return ProbeResult{Outcome: QuotaRefreshOutcome{
		CacheIdentity: request.CacheIdentity(),
		Report:        failureReport(request.ProfileID, request.Harness, failure, core.EpochSeconds(), nil),
	}}
}

// refusedSchedule is the hold and next check of a check the provider
// refused.
type refusedSchedule struct {
	until     uint64
	nextCheck uint64
}

// failureReport is the report of a check that failed with failure. schedule
// is the hold and next check of a check the provider refused.
func failureReport(profileID string, harness core.HarnessKind, failure string, refreshedAtEpochSeconds uint64, schedule *refusedSchedule) wiretypes.ProfileQuota {
	report := wiretypes.ProfileQuota{
		ProfileID:               profileID,
		Harness:                 harness,
		Windows:                 []wiretypes.QuotaWindow{},
		Error:                   &failure,
		RefreshedAtEpochSeconds: refreshedAtEpochSeconds,
	}
	if schedule != nil {
		report.RateLimitedUntilEpochSeconds = &schedule.until
		report.NextCheckAtEpochSeconds = &schedule.nextCheck
	}
	return report
}

// QuotaManager's zero value is ready to use (Rust's Default).
type QuotaManager struct {
	codexClients map[string]*CodexUsageClient
	reports      map[string]wiretypes.ProfileQuota
	cacheRoot    *string
}

func (m *QuotaManager) Reports() map[string]wiretypes.ProfileQuota {
	return m.reports
}

// Report is the latest report for one profile, if there is one.
func (m *QuotaManager) Report(profileID string) *wiretypes.ProfileQuota {
	report, ok := m.reports[profileID]
	if !ok {
		return nil
	}
	return &report
}

// Seed adopts a report read from the store, so the profile counts as probed
// at the report's time.
func (m *QuotaManager) Seed(report wiretypes.ProfileQuota) {
	if m.reports == nil {
		m.reports = map[string]wiretypes.ProfileQuota{}
	}
	m.reports[report.ProfileID] = report
}

// Forget forgets a profile's report and stops its cached client, for a
// profile whose configuration changed. The client's `codex app-server` was
// started with the old home and environment.
func (m *QuotaManager) Forget(ctx context.Context, profileID string) {
	delete(m.reports, profileID)
	if client, ok := m.codexClients[profileID]; ok {
		delete(m.codexClients, profileID)
		client.Shutdown(ctx, slog.Default())
	}
}

// RetainProfiles keeps only the profiles in keep: it drops the reports of
// the others and stops their cached clients.
func (m *QuotaManager) RetainProfiles(ctx context.Context, keep map[string]struct{}) {
	for profileID := range m.reports {
		if _, kept := keep[profileID]; !kept {
			delete(m.reports, profileID)
		}
	}
	m.stopClientsOutsideBatch(ctx, keep)
}

// StartProbe starts one profile's check without holding the manager. The
// returned function is the check: the caller runs it on its own goroutine.
// It owns the profile's cached client until FinishProbe takes it back, so the
// caller keeps one check per profile at a time.
//
// Probes run concurrently, so Rust ties a quota client's log lines to its
// profile with a `quota_probe` span carrying `profile_id`. Go has no span:
// the check hands a logger carrying `profile_id` down instead, and every
// line the check writes in this package that does not name the profile
// itself is written through it.
func (m *QuotaManager) StartProbe(request QuotaRefreshRequest) func(ctx context.Context) ProbeResult {
	codexClient := m.codexClients[request.ProfileID]
	delete(m.codexClients, request.ProfileID)
	cacheRoot := m.cacheRoot
	return func(ctx context.Context) ProbeResult {
		logger := slog.With("profile_id", quotaDisplay(request.ProfileID))
		outcome, codexClient := refreshProfileWithCacheRoot(ctx, logger, request, codexClient, cacheRoot)
		return ProbeResult{Outcome: outcome, client: codexClient}
	}
}

// FinishProbe applies a check StartProbe started: it keeps its client, holds
// a rate-limited profile at its last reading, and records the report.
func (m *QuotaManager) FinishProbe(result *ProbeResult) {
	report := &result.Outcome.Report
	previous := m.Report(report.ProfileID)
	if report.RateLimitedUntilEpochSeconds != nil {
		*report = HoldReport(previous, *report)
	}
	// Preserve the provider's hold even if logging panics. The caller
	// still owns the client until we finish applying the result.
	m.Seed(*report)
	logQuotaChange(previous, report)
	if result.client != nil {
		if m.codexClients == nil {
			m.codexClients = map[string]*CodexUsageClient{}
		}
		m.codexClients[report.ProfileID] = result.client
		result.client = nil
	}
}

// stopClientsOutsideBatch stops the cached clients whose profiles are not in
// keep. Every batch carries the whole configured set, so a client left over
// from an earlier batch belongs to a profile the configuration no longer
// has. Each one owns a live `codex app-server` child that nothing would ever
// hand back to a refresh again, so it would run until the controller exits.
func (m *QuotaManager) stopClientsOutsideBatch(ctx context.Context, keep map[string]struct{}) {
	for profileID := range m.codexClients {
		if _, kept := keep[profileID]; !kept {
			m.Forget(ctx, profileID)
			slog.Info("stopped the quota client of a removed profile", "profile_id", profileID)
		}
	}
}

func (m *QuotaManager) Shutdown(ctx context.Context) {
	clients := m.codexClients
	m.codexClients = nil
	for _, client := range clients {
		client.Shutdown(ctx, slog.Default())
	}
}

// logQuotaChange logs why a profile's quota could not be read, and when it
// can be read again.
//
// A failed probe becomes the report's `error`, and the panes show only a
// short label for it ("unavailable", "login expired", "rate limited"), so
// without this line the reason was recorded nowhere (R12-2). A profile that
// keeps failing the same way is logged once, not on every refresh.
func logQuotaChange(previous *wiretypes.ProfileQuota, report *wiretypes.ProfileQuota) {
	if report.RateLimitedUntilEpochSeconds != nil {
		until := *report.RateLimitedUntilEpochSeconds
		// A hold is logged once, when it starts. The provider's hold and the
		// next scheduled check differ when the hold is shorter than the
		// regular interval.
		if previous == nil || previous.RateLimitedUntilEpochSeconds == nil || *previous.RateLimitedUntilEpochSeconds != until {
			now := core.EpochSeconds()
			nextCheck, ok := report.NextCheckAt()
			if !ok {
				nextCheck = until
			}
			slog.Info("the provider rate limited the quota probe; holding this profile's probes",
				"profile_id", quotaDisplay(report.ProfileID),
				"harness", report.Harness.DisplayName(),
				"provider_hold_seconds", quotaSaturatingSubUint64(until, now),
				"next_check_in_seconds", quotaSaturatingSubUint64(nextCheck, now),
			)
		}
		return
	}
	var previousError *string
	if previous != nil {
		previousError = previous.Error
	}
	switch {
	case report.Error != nil && (previousError == nil || *previousError != *report.Error):
		shownAs, _ := report.ErrorLabel()
		slog.Info("could not read the profile's quota",
			"profile_id", quotaDisplay(report.ProfileID),
			"harness", report.Harness.DisplayName(),
			"shown_as", shownAs,
			"error", *report.Error,
		)
	case report.Error == nil && previousError != nil:
		slog.Info("the profile's quota can be read again",
			"profile_id", quotaDisplay(report.ProfileID),
			"harness", report.Harness.DisplayName(),
		)
	}
}

// quotaDisplay is a log field value written as Rust's tracing writes a `%`
// (Display) field: as it is, not quoted as a string field is.
type quotaDisplay string

func (d quotaDisplay) String() string { return string(d) }

// GrantCheck is what the daemon's early grant refresh (Claude or Codex)
// decided for one profile.
//
//sumtype:decl
type GrantCheck interface {
	isGrantCheck()
}

// GrantCheckNotApplicable: not a profile whose grant the daemon renews
// (a harness whose copies keep their refresh token, or a profile that does
// not sign in with the harness's own login).
type GrantCheckNotApplicable struct{}

// GrantCheckWaiting: nothing to do now. DueAtMs is when the grant
// needs renewing, from the login as it is now (after a renewal, the new
// one). Nil when the login is missing, holds no refresh token, or states no
// expiry.
type GrantCheckWaiting struct{ DueAtMs *int64 }

// GrantCheckDeferred: a handoff is draining admission; the next daemon
// checks the login.
type GrantCheckDeferred struct{}

// GrantCheckRenewed: a replacement is ready for immediate credential
// delivery.
type GrantCheckRenewed struct{ DueAtMs *int64 }

// GrantCheckFailed: the refresh failed. The renewal loop reports it
// once per change of Cause, so a login that keeps failing is not logged on
// every attempt.
type GrantCheckFailed struct {
	// Cause is which step failed: "login_source", "refresh", "refused" or
	// "expired".
	Cause string
	// Detail is the failure as it is logged.
	Detail string
}

func (GrantCheckNotApplicable) isGrantCheck() {}
func (GrantCheckWaiting) isGrantCheck()       {}
func (GrantCheckDeferred) isGrantCheck()      {}
func (GrantCheckRenewed) isGrantCheck()       {}
func (GrantCheckFailed) isGrantCheck()        {}

// RefreshClaudeGrant renews a Claude profile's grant ahead of its expiry
// (#1490). The daemon is the only refresher: session copies carry no refresh
// token. This is the decision's one owner and runs apart from the usage
// probe, so a 429 hold on the usage API never postpones it.
func RefreshClaudeGrant(ctx context.Context, request *QuotaRefreshRequest, nowMs int64, launcher ClaudeLauncher, gate *core.Gate, rejectedLogins map[string]struct{}) GrantCheck {
	if request.Harness != core.HarnessKindClaude || !request.AuthScheme.UsesNativeLoginFile() {
		return GrantCheckNotApplicable{}
	}
	environment := maps.Clone(request.Environment)
	if environment == nil {
		environment = map[string]string{}
	}
	// A Keychain login is renewed by Claude Code on this host, never in a
	// container: the image cannot write the Keychain. A host that cannot run
	// Claude Code fails visibly in RefreshGrantIfDue.
	source, err := LoginSourceOfProfile(request.SourceHome)
	if err != nil {
		slog.Debug("could not find the Claude login",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(err.Error()),
		)
		return GrantCheckFailed{Cause: "login_source", Detail: "could not find the Claude login: " + err.Error()}
	}
	// No deadline and no cancellation: a started login exchange runs to its
	// own end (see runClaudeRefresh).
	executor := core.ProcessExecutor{}
	refresh, err := RefreshGrantIfDue(ctx, source, environment, executor, launcher, gate, GrantRefreshTrigger{
		NowMs:          nowMs,
		RejectedLogins: rejectedLogins,
	})
	if err != nil {
		slog.Debug("could not refresh the Claude login",
			"profile_id", quotaDisplay(request.ProfileID),
			"error", quotaDisplay(err.Error()),
		)
		return GrantCheckFailed{Cause: "refresh", Detail: "could not refresh the Claude login: " + err.Error()}
	}
	switch refresh := refresh.(type) {
	case GrantRefreshNotRefreshable:
		return GrantCheckWaiting{}
	case GrantRefreshExpired:
		// Final: only signing in again helps, so a session that failed on
		// this login has nothing to wait for (ObserveGrant).
		return GrantCheckFailed{Cause: GrantCauseExpired, Detail: "the Claude login expired and holds no refresh token to renew it"}
	case GrantRefreshDeferred:
		// Due, but a handoff is waiting: the next daemon decides again.
		return GrantCheckDeferred{}
	case GrantRefreshRefused:
		// The provider refused this login's refresh token: it is not sent
		// again until the stored login changes. Nothing is published from it;
		// a session that is refused on the login is told, as it always was.
		slog.Debug("renewal waits for the Claude login to change",
			"profile_id", quotaDisplay(request.ProfileID),
			"refusal", quotaDisplay(refresh.Kind.describe()),
		)
		return GrantCheckFailed{Cause: GrantCauseRefused, Detail: "renewal waits for the Claude login to change: " + refresh.Kind.describe()}
	case GrantRefreshCurrent:
		dueAt := refresh.DueAtMs
		return GrantCheckWaiting{DueAtMs: &dueAt}
	case GrantRefreshRenewed:
		expires := "None"
		var dueAt *int64
		if refresh.ExpiresAtMs != nil {
			expires = fmt.Sprintf("Some(%d)", *refresh.ExpiresAtMs)
			due := GrantDueAt(*refresh.ExpiresAtMs)
			dueAt = &due
		}
		slog.Info("refreshed the Claude login",
			"profile_id", quotaDisplay(request.ProfileID),
			"new_expires_at_ms", quotaDisplay(expires),
			"refreshed_by_this_daemon", refresh.ByThisCall,
		)
		// The credential sync pushes the renewed login to sessions.
		return GrantCheckRenewed{DueAtMs: dueAt}
	}
	panic(fmt.Sprintf("unknown grant refresh %T", refresh))
}

// minimaxProfileQuota is an mcode profile's quota report from the M Plan
// windows (Rust's `minimax_profile_quota`).
func minimaxProfileQuota(profileID string, refreshedAtEpochSeconds uint64, windows []wiretypes.QuotaWindow) wiretypes.ProfileQuota {
	if windows == nil {
		windows = []wiretypes.QuotaWindow{}
	}
	return wiretypes.ProfileQuota{
		ProfileID:               profileID,
		Harness:                 core.HarnessKindMcode,
		Windows:                 windows,
		RefreshedAtEpochSeconds: refreshedAtEpochSeconds,
	}
}

// refreshProfileWithCacheRoot runs one profile's quota check. logger is the
// check's (see QuotaManager.StartProbe): the lines below that name no profile
// of their own go through it.
func refreshProfileWithCacheRoot(ctx context.Context, logger *slog.Logger, request QuotaRefreshRequest, codexClient *CodexUsageClient, cacheRoot *string) (QuotaRefreshOutcome, *CodexUsageClient) {
	return refreshProfileWithGate(ctx, logger, request, codexClient, cacheRoot, core.UpgradeGate())
}

func refreshProfileWithGate(ctx context.Context, logger *slog.Logger, request QuotaRefreshRequest, codexClient *CodexUsageClient, cacheRoot *string, gate *core.Gate) (QuotaRefreshOutcome, *CodexUsageClient) {
	cacheIdentity := request.CacheIdentity()
	var credentialPath string
	if request.Harness == core.HarnessKindKimi {
		runtime, err := KimiRuntimeAuthResolve(request.SourceHome, request.Environment)
		if err != nil {
			slog.Warn("could not resolve Kimi Code credentials",
				"profile_id", quotaDisplay(request.ProfileID),
				"error", quotaDisplay(err.Error()),
			)
			credentialPath = core.HarnessAuthenticationMarker(request.Harness, request.SourceHome)
		} else {
			credentialPath = runtime.CredentialsPath
		}
	} else {
		credentialPath = core.HarnessAuthenticationMarker(request.Harness, request.SourceHome)
	}
	// Only the ChatGPT login uses a Codex app-server. A client cached while
	// the profile used it is stopped here rather than handed back.
	if _, chatGPT := request.CodexSource.(core.CodexQuotaSourceChatGptLogin); !chatGPT && codexClient != nil {
		codexClient.Shutdown(ctx, logger)
		codexClient = nil
	}
	credentialBefore, credentialBeforeErr := readQuotaMarker(credentialPath)
	if err := request.checkQuotaLogin(credentialBefore, credentialBeforeErr); err != nil {
		return rejectedQuotaProbe(ctx, logger, &request, codexClient, err)
	}
	profileID, harness, sourceHome, cwd := request.ProfileID, request.Harness, request.SourceHome, request.Cwd
	environment := maps.Clone(request.Environment)
	if environment == nil {
		environment = map[string]string{}
	}
	refreshedAtEpochSeconds := uint64(max(time.Now().Unix(), 0))
	// A service that publishes no quota endpoint bills by usage, so there is
	// no allowance to report. Saying "API" rather than raising an error
	// keeps the dashboard from showing the profile as unavailable and lets
	// the utility ranker treat it as healthy, which matches how it actually
	// behaves.
	labelled := func(label string) wiretypes.ProfileQuota {
		return wiretypes.ProfileQuota{
			ProfileID:               profileID,
			Harness:                 harness,
			Windows:                 []wiretypes.QuotaWindow{},
			Extra:                   &label,
			RefreshedAtEpochSeconds: refreshedAtEpochSeconds,
		}
	}
	usagePriced := func() wiretypes.ProfileQuota { return labelled(APILabel) }
	// A harness that never shares its quota has nothing to probe and nothing
	// that failed, so it says `n/a` instead of reading as unavailable.
	notReported := func() wiretypes.ProfileQuota { return labelled(NotReportedLabel) }
	reading := func(windows []wiretypes.QuotaWindow) wiretypes.ProfileQuota {
		if windows == nil {
			windows = []wiretypes.QuotaWindow{}
		}
		return wiretypes.ProfileQuota{
			ProfileID:               profileID,
			Harness:                 harness,
			Windows:                 windows,
			RefreshedAtEpochSeconds: refreshedAtEpochSeconds,
		}
	}

	var report wiretypes.ProfileQuota
	var reportSource store.QuotaReportSource
	var err error
	switch harness {
	// A Codex profile that authenticates with an API key against a custom
	// provider has no ChatGPT login to refresh and no ChatGPT rate-limit
	// windows to read. Its quota, when the provider publishes one, comes
	// from the provider's own endpoint.
	case core.HarnessKindCodex:
		switch source := request.CodexSource.(type) {
		case core.CodexQuotaSourceProvider:
			if !ServesQuota(source.Value.Host) {
				report = usagePriced()
				break
			}
			var windows []ZaiUsageWindow
			windows, err = ZaiUsageQuery(ctx, source.Value.Host, source.Value.APIKey)
			if err == nil {
				quotaWindows := make([]wiretypes.QuotaWindow, 0, len(windows))
				for _, window := range windows {
					remaining := window.RemainingPercent
					quotaWindows = append(quotaWindows, wiretypes.QuotaWindow{
						Label:                window.Label,
						RemainingPercent:     &remaining,
						Used:                 window.Used,
						Limit:                window.Limit,
						Resets:               quotaFormatResetLocalSecondsOf(window.ResetsAt),
						ResetsAtEpochSeconds: window.ResetsAt,
					})
				}
				report = reading(quotaWindows)
			}
		case core.CodexQuotaSourceUsagePriced:
			report = usagePriced()
		case core.CodexQuotaSourceUnreadable:
			err = fmt.Errorf("could not read the Codex configuration: %s", source.Value)
		default:
			var codex CodexUsageReport
			codex, err = refreshCodexChatGPT(ctx, logger, &codexClient, &request, credentialPath, cacheRoot, gate)
			if err == nil {
				var windows []wiretypes.QuotaWindow
				for _, window := range []*CodexUsageWindow{codex.Primary, codex.Secondary} {
					if window == nil {
						continue
					}
					remaining := window.RemainingPercent
					windows = append(windows, wiretypes.QuotaWindow{
						Label:                window.Label,
						RemainingPercent:     &remaining,
						DurationSeconds:      window.DurationSeconds,
						Resets:               quotaFormatResetLocalSecondsOf(window.ResetsAt),
						ResetsAtEpochSeconds: window.ResetsAt,
					})
				}
				report = reading(windows)
				report.PaidCredits = codex.PaidCredits
				report.MonthlyPriceUsd = codex.MonthlyPriceUsd
				report.BankedResets = codex.BankedResets
				report.AccountIdentityHash = codex.AccountIdentityHash
			}
		}
	case core.HarnessKindClaude:
		// Bedrock, Vertex AI and Foundry bill through the cloud account and
		// have no Claude subscription allowance.
		if !request.AuthScheme.UsesNativeLoginFile() {
			report = usagePriced()
			break
		}
		var claude ClaudeUsageReport
		claude, err = ClaudeUsageQuery(ctx, logger, sourceHome, environment)
		if err != nil {
			var limited ClaudeUsageErrorRateLimited
			if errors.As(err, &limited) {
				err = &RateLimited{RetryAfter: limited.RetryAfter}
			} else {
				err = errors.New(err.Error())
			}
			break
		}
		var windows []wiretypes.QuotaWindow
		claudeWindow := func(label string, window *ClaudeUsageWindow, scope *string) wiretypes.QuotaWindow {
			remaining := window.RemainingPercent
			quotaWindow := wiretypes.QuotaWindow{
				Label:            label,
				RemainingPercent: &remaining,
				DurationSeconds:  window.DurationSeconds,
				ModelScope:       scope,
			}
			if window.ResetContext != nil {
				quotaWindow.Resets = NormalizeResetText(*window.ResetContext)
				quotaWindow.ResetsAtEpochSeconds = NormalizeResetEpochSeconds(*window.ResetContext)
			}
			return quotaWindow
		}
		if claude.FiveHour != nil {
			windows = append(windows, claudeWindow("5H", claude.FiveHour, nil))
		}
		if claude.Week != nil {
			windows = append(windows, claudeWindow("Week", claude.Week, nil))
		}
		for _, scoped := range claude.ScopedWeeks {
			labelScope := scoped.Scope
			if first, size := utf8.DecodeRuneInString(labelScope); size > 0 && 'a' <= first && first <= 'z' {
				labelScope = string(first-'a'+'A') + labelScope[size:]
			}
			scope := scoped.Scope
			windows = append(windows, claudeWindow(fmt.Sprintf("Week (%s)", labelScope), &scoped.Window, &scope))
		}
		report = reading(windows)
		report.PaidCredits = claude.PaidCredits
		report.MonthlyPriceUsd = claude.MonthlyPriceUsd
		report.BankedResets = claude.BankedResets
		report.AccountIdentityHash = claude.AccountIdentityHash
	case core.HarnessKindKimi:
		var windows []wiretypes.QuotaWindow
		var extra *string
		windows, extra, err = queryKimi(ctx, sourceHome, environment)
		if err == nil {
			report = reading(windows)
			report.Extra = extra
		}
	// Grok Build publishes no HTTP quota endpoint. Its own usage view polls
	// an ACP billing extension, and so does Mjolnir.
	case core.HarnessKindGrok:
		var grok GrokUsageReport
		grok, err = GrokUsageQuery(ctx, logger, cwd, environment)
		if err != nil {
			err = errors.New(err.Error())
			break
		}
		remaining := grok.RemainingPercent()
		report = reading([]wiretypes.QuotaWindow{{
			Label:            grok.PeriodLabel,
			RemainingPercent: &remaining,
			// Grok Build reports a share of the allowance, not the credit
			// amounts behind it.
			Resets:               quotaFormatResetLocalSecondsOf(grok.ResetsAt),
			ResetsAtEpochSeconds: grok.ResetsAt,
		}})
		report.AccountIdentityHash = grok.AccountIdentityHash
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		var muse MuseUsageReport
		muse, err = MuseUsageQuery(ctx, logger, sourceHome, environment)
		if err != nil {
			break
		}
		reportSource.LegacyHomeHash = quotaSourceIdentity(harness, sourceHome)
		var windows []wiretypes.QuotaWindow
		switch usage := muse.Usage.(type) {
		case MuseUsageOpen:
			for _, window := range usage.Value {
				remaining := window.RemainingPercent
				windows = append(windows, wiretypes.QuotaWindow{
					Label:                window.Label,
					RemainingPercent:     &remaining,
					DurationSeconds:      window.DurationSeconds,
					Resets:               quotaFormatResetLocalSecondsOf(window.ResetsAt),
					ResetsAtEpochSeconds: window.ResetsAt,
				})
			}
		case MuseUsageIdle:
			windows = museIdleWindows(cacheIdentity, profileID, refreshedAtEpochSeconds, muse.AccountIdentityHash, reportSource.LegacyHomeHash)
			reportSource.BorrowedWeek = len(windows) != 0
		}
		report = reading(windows)
		report.AccountIdentityHash = muse.AccountIdentityHash
		report.Extra = muse.Note
		if report.Extra == nil && len(windows) == 0 {
			idle := IdleLabel
			report.Extra = &idle
		}
	// OpenCode reads no allowance from any provider: rate-limit headers
	// reach it only on failed requests. A profile signed in through an
	// environment-supplied provider key (OpenRouter and the like) is still
	// billed by usage even though OpenCode never shares it, so it gets the
	// same `API` label as Dsh rather than reading as unavailable.
	case core.HarnessKindOpenCode:
		if request.OpencodeUsagePriced {
			report = usagePriced()
		} else {
			report = notReported()
		}
	// dsh-acp talks to DeepSeek's API, which bills by usage.
	case core.HarnessKindDsh:
		report = usagePriced()
	// Copilot CLI's premium-request allowance is not read yet.
	case core.HarnessKindCopilot, core.HarnessKindVibe, core.HarnessKindRiver:
		report = notReported()
	case core.HarnessKindMcode:
		var windows []wiretypes.QuotaWindow
		windows, err = MinimaxUsageQuery(ctx, environment)
		if err == nil {
			report = minimaxProfileQuota(profileID, refreshedAtEpochSeconds, windows)
		}
	case core.HarnessKindAntigravity:
		var windows []wiretypes.QuotaWindow
		windows, err = antigravityUsageQuery(ctx, sourceHome, environment, credentialBefore)
		if err == nil {
			report = reading(windows)
		}
	default:
		err = fmt.Errorf("unknown harness %q", harness)
	}
	credentialAfter, credentialAfterErr := readQuotaMarker(credentialPath)
	credentialsChanged := false
	switch {
	case credentialBeforeErr == nil && credentialAfterErr == nil:
		credentialsChanged = (credentialBefore == nil) != (credentialAfter == nil) || !bytes.Equal(credentialBefore, credentialAfter)
	default:
		failure := credentialBeforeErr
		if failure == nil {
			failure = credentialAfterErr
		}
		logger.Warn("could not fingerprint quota credentials",
			"path", quotaDisplay(credentialPath),
			"error", quotaDisplay(failure.Error()),
		)
	}
	// Do this before saving even a failure. A 429 could otherwise borrow
	// the previous account's windows, or a refusal could survive a restart.
	failure := request.checkQuotaLogin(credentialAfter, credentialAfterErr)
	if errors.Is(err, errQuotaLoginChanged) {
		failure = err
	}
	if failure != nil {
		outcome, client := rejectedQuotaProbe(ctx, logger, &request, codexClient, failure)
		outcome.CredentialsChanged = credentialsChanged
		return outcome, client
	}
	if err != nil {
		var schedule *refusedSchedule
		var limited *RateLimited
		if errors.As(err, &limited) {
			until, nextCheck := RefusedCheckSchedule(refreshedAtEpochSeconds, limited.RetryAfter)
			schedule = &refusedSchedule{until: until, nextCheck: nextCheck}
		}
		report = failureReport(profileID, harness, err.Error(), refreshedAtEpochSeconds, schedule)
		var verification *AccountVerificationRequired
		if errors.As(err, &verification) {
			report.AccountVerificationURL = &verification.URL
		}
	}
	// Only refresh attempts reach this point, not reports adopted from the
	// daemon's reset cache. A reader can still reuse its recent provider
	// data. Persist failures before the manager substitutes old windows for
	// display. Only the daemon owns the writer; other callers leave
	// persistence to it.
	if store.DatabaseWriterInstalled() {
		owner, err := store.SaveQuotaReportWithSource(cacheIdentity, &report, reportSource)
		if err == nil {
			report.BorrowedAccountIdentityHash = owner
		} else {
			slog.Warn("could not preserve quota history and reset times",
				"profile_id", quotaDisplay(report.ProfileID),
				"error", quotaDisplay(err.Error()),
			)
		}
	} else {
		slog.Debug("this process has no database writer; leaving quota history and reset times to the daemon",
			"profile_id", quotaDisplay(report.ProfileID),
		)
	}
	return QuotaRefreshOutcome{
		CacheIdentity:      cacheIdentity,
		Report:             report,
		CredentialsChanged: credentialsChanged,
	}, codexClient
}

// refreshCodexChatGPT lets the grant refresher renew first. The usage
// probe never starts on a login due for renewal.
func refreshCodexChatGPT(ctx context.Context, logger *slog.Logger, codexClient **CodexUsageClient, request *QuotaRefreshRequest, credentialPath string, cacheRoot *string, gate *core.Gate) (CodexUsageReport, error) {
	launcher, grantLauncher := CodexLauncherHost, CodexLauncherManaged
	// Only tests set a cache root: they run the managed installation's
	// entrypoint under it directly.
	if cacheRoot != nil {
		launcher = codexLauncherProgram(filepath.Join(core.ManagedHarnessInstallDir(*cacheRoot, core.HarnessKindCodex), core.CodexCLIEntrypoint))
		grantLauncher = launcher
	}
	environment := maps.Clone(request.Environment)
	if environment == nil {
		environment = map[string]string{}
	}
	switch check := refreshCodexGrant(ctx, request, gate, nil, grantLauncher, codexUsageRequestTimeout).(type) {
	case GrantCheckDeferred:
		return CodexUsageReport{}, errors.New("Codex login renewal deferred until after the daemon handoff")
	case GrantCheckFailed:
		return CodexUsageReport{}, errors.New(check.Detail)
	case GrantCheckWaiting, GrantCheckRenewed, GrantCheckNotApplicable:
	}

	// A cached process may have loaded a different login, or stayed signed
	// out after a failed rotation (#1224). Only a cached process can need
	// replacement. Release its lease and guard before preparing the new one.
	poll := func() (CodexUsageReport, error, bool) {
		var prepared *quotaProgram
		cached := *codexClient
		if cached != nil {
			prepared = cached.preparedProgram(launcher)
		}
		if prepared == nil {
			program, err := launcher.prepare(ctx, environment)
			if err != nil {
				return CodexUsageReport{}, err, false
			}
			prepared = program
		}
		defer func() { prepared.release() }()
		guard, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindCodex, credentialPath)
		if err != nil {
			return CodexUsageReport{}, err, false
		}
		defer guard.Release()
		slot := slotRecord(core.HarnessKindCodex, credentialPath)
		seen := slot.version()
		facts, err := readCodexGrant(credentialPath, nil)
		if err != nil {
			return CodexUsageReport{}, err, false
		}
		if facts.loginHash != request.loginHash {
			return CodexUsageReport{}, errQuotaLoginChanged, false
		}
		refusedErr := slot.observe(seen, &facts.GrantFacts)
		if cached != nil && (!cached.matchesLauncher(launcher) || !quotaEqualOptional(cached.refreshFingerprint, facts.RefreshFingerprint)) {
			cached.Shutdown(ctx, logger)
			*codexClient = nil
			return CodexUsageReport{}, nil, true
		}
		// Initialization and a quota read can both cause implicit refreshes,
		// so even a check outside our renewal window must honor the record.
		if refusedErr != nil {
			return CodexUsageReport{}, refusedErr, false
		}
		// The probe never starts app-server on a due login: a different
		// login may have been saved since the grant check.
		if codexLoginNeedsRefresh(&facts.GrantFacts, time.Now().UnixMilli()) {
			return CodexUsageReport{}, errors.New("the Codex login is due for renewal, so the quota check waits for it"), false
		}
		// Record a refusal only if the stored grant stayed unchanged across
		// the stopped child's RPC; a native Codex login can swap auth.json
		// under auth.json.lock mid-call, and recording across a change could
		// poison a newly saved valid login.
		recordRefusal := func(refuseErr error) {
			if facts.RefreshFingerprint == nil {
				return
			}
			after, readErr := readCodexGrant(credentialPath, nil)
			if readErr == nil && quotaEqualOptional(after.RefreshFingerprint, facts.RefreshFingerprint) {
				slot.refuse(facts.RefreshFingerprint, refuseErr)
			}
		}
		status := refreshWithCacheRoot(ctx, logger, codexClient, request.Cwd, environment, launcher, &prepared)
		if *codexClient != nil {
			(*codexClient).refreshFingerprint = facts.RefreshFingerprint
		}
		switch status := status.(type) {
		case CodexUsageStatusAvailable:
			return status.Report, nil, false
		case CodexUsageStatusUnavailable:
			err := errors.New(status.Reason)
			if status.refused {
				recordRefusal(err)
			} else if cached != nil && *codexClient == nil && status.suspectCachedRefusal {
				return CodexUsageReport{}, err, true
			}
			return CodexUsageReport{}, err, false
		}
		panic(fmt.Sprintf("unknown Codex usage status %T", status))
	}
	report, err, replace := poll()
	if replace {
		report, err, _ = poll()
	}
	return report, err
}

// museIdleWindows takes the week only from recent observations. The reset
// cache can veto a carry when an anonymous idle probe relayed another
// account's week, even after the last named probe aged out of history.
func museIdleWindows(identity, profileID string, now uint64, account, legacyHome *string) []wiretypes.QuotaWindow {
	if !store.DatabaseWriterInstalled() {
		return nil
	}
	history, err := store.LoadQuotaHistorySince(identity, profileID, idleHistorySince(now))
	if err != nil {
		slog.Warn("could not read the stored quota probes", "profile_id", profileID, "error", quotaDisplay(err.Error()))
		return nil
	}
	windows := idleWindows(history, now, account, legacyHome)
	if len(windows) != 0 && account != nil {
		cached, err := store.LoadQuotaCache(identity)
		if err != nil {
			slog.Warn("could not read the owner of the cached Muse week", "profile_id", profileID, "error", quotaDisplay(err.Error()))
			return nil
		}
		if museAccountChanged(cached, account, legacyHome) {
			return nil
		}
	}
	return windows
}

type codexGrant struct {
	core.GrantFacts
	loginHash   string
	accessToken *string
}

// readCodexGrant reads the expiry and the grant from the same locked snapshot.
// A missing file still permits app-server to use its own login store.
func readCodexGrant(marker string, rejected map[string]struct{}) (codexGrant, error) {
	body, err := readQuotaMarker(marker)
	if err != nil {
		return codexGrant{}, errors.New("Codex credentials are unavailable")
	}
	if body == nil {
		return codexGrant{}, nil
	}
	document, err := jsonvalue.Parse(body)
	if _, ok := document.(jsonvalue.Object); err != nil || !ok {
		return codexGrant{}, errors.New("Codex credentials are invalid")
	}
	var expiry, refreshed *int64
	if value, ok := core.HarnessKindCodex.CredentialExpiryMs(document); ok {
		expiry = &value
	}
	if value, ok := core.HarnessKindCodex.CredentialFreshnessMs(document); ok {
		refreshed = &value
	}
	token, _ := jvStr(jvPointer(document, "tokens", "refresh_token"))
	facts := codexGrantFacts(expiry, refreshed, core.CredentialHoldsRefreshToken(core.HarnessKindCodex, body))
	facts.RefreshFingerprint = refreshFingerprint(token)
	login := quotaLoginDocumentHash(core.HarnessKindCodex, document)
	grant := codexGrant{GrantFacts: facts, loginHash: login}
	if access, _ := jvStr(jvPointer(document, "tokens", "access_token")); access != "" {
		grant.accessToken = &access
	}
	if len(rejected) > 0 {
		fp, ok := core.CodexAccessTokenFingerprint(body)
		if _, found := rejected[fp]; ok && found {
			grant.Refusal = core.RefreshRefusalRefused
		}
	}
	return grant, nil
}

// codexGrantFacts: a login is refreshable only while it holds a refresh token.
// One with externally supplied tokens (`"refresh_token": ""`) expires and is
// replaced from outside; an exchange for it would only fail.
func codexGrantFacts(expiry, refreshed *int64, refreshable bool) core.GrantFacts {
	facts := core.GrantFacts{Refreshable: refreshable, ExpiresAtMs: expiry, AccessPresent: true}
	if expiry != nil && refreshed != nil {
		lifetime := core.SaturatingSubInt64(*expiry, *refreshed)
		facts.LifetimeMs = &lifetime
	}
	return facts
}

// codexLoginExpired: the login holds no refresh token and its access token has
// expired, so nothing renews it until the person signs in again. Without an
// expiry (no file, API-key mode, a token that names none) it is never expired.
func codexLoginExpired(facts *core.GrantFacts, nowMs int64) bool {
	return !facts.Refreshable && facts.ExpiresAtMs != nil && *facts.ExpiresAtMs <= nowMs
}

func codexLoginNeedsRefresh(facts *core.GrantFacts, now int64) bool {
	rule, _ := core.HarnessKindCodex.RefreshRule()
	_, exchange := core.RefreshDecisionOf(rule, facts, now, core.RefreshAdmissionOpen, facts).(core.RefreshDecisionExchange)
	return exchange
}

func queryKimi(ctx context.Context, home string, environment map[string]string) ([]wiretypes.QuotaWindow, *string, error) {
	runtime, err := KimiRuntimeAuthResolve(home, maps.Clone(environment))
	if err != nil {
		return nil, nil, err
	}
	httpClient := &http.Client{Timeout: 10 * time.Second}
	usageURL := runtime.BaseURL + "/usages"
	var response *http.Response
	if apiKey, ok := core.LookupEnvironment(environment, "KIMI_API_KEY"); ok && strings.TrimSpace(apiKey) != "" {
		response, err = fetchBearer(ctx, httpClient, usageURL, strings.TrimSpace(apiKey))
	} else {
		response, err = fetchBearerWithAuthRetry(ctx, httpClient, usageURL, func(ctx context.Context, force bool, rejectedToken *string) (string, error) {
			return EnsureFreshKimiToken(ctx, httpClient, &runtime, force, rejectedToken)
		})
	}
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		limited := &RateLimited{}
		if retryAfter, ok := core.RetryAfterHeader(response.Header); ok {
			limited.RetryAfter = &retryAfter
		}
		return nil, nil, limited
	}
	if !quotaStatusSuccess(response.StatusCode) {
		return nil, nil, fmt.Errorf("Kimi Code quota returned HTTP %s", quotaHTTPStatus(response.StatusCode))
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("decode Kimi Code quota: %w", err)
	}
	payload, err := jsonvalue.Parse(body)
	if err != nil {
		return nil, nil, fmt.Errorf("decode Kimi Code quota: %w", err)
	}
	windows, extra := parseKimiUsage(payload)
	return windows, extra, nil
}

const kimiOauthClientID = "17e5f671-d194-4dfb-9706-5516cb48c098"

// kimiCredentials is Kimi Code's stored OAuth pair. Each field also accepts
// its camelCase alias when decoding; encoding writes the snake_case names in
// this order, as serde does.
type kimiCredentials struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    int64  `json:"expires_at"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// UnmarshalJSON decodes as serde's derive does: `access_token` is required,
// the others default, each snake_case name also accepts its camelCase alias,
// and a name given twice (directly and by alias) or a null value is an
// error.
func (c *kimiCredentials) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("invalid type: null, expected struct KimiCredentials")
	}
	decoded := kimiCredentials{}
	for _, field := range []struct {
		name, alias string
		target      any
		required    bool
	}{
		{"access_token", "accessToken", &decoded.AccessToken, true},
		{"refresh_token", "refreshToken", &decoded.RefreshToken, false},
		{"expires_at", "expiresAt", &decoded.ExpiresAt, false},
		{"scope", "", &decoded.Scope, false},
		{"token_type", "tokenType", &decoded.TokenType, false},
		{"expires_in", "expiresIn", &decoded.ExpiresIn, false},
	} {
		raw, present := fields[field.name]
		if field.alias != "" {
			if aliased, hasAlias := fields[field.alias]; hasAlias {
				if present {
					return fmt.Errorf("duplicate field `%s`", field.name)
				}
				raw, present = aliased, true
			}
		}
		if !present {
			if field.required {
				return fmt.Errorf("missing field `%s`", field.name)
			}
			continue
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("invalid type: null for field `%s`", field.name)
		}
		if err := json.Unmarshal(raw, field.target); err != nil {
			return err
		}
	}
	*c = decoded
	return nil
}

// differsFrom is whether this is a different pair from other. A refresh
// rotates the access token, the refresh token and the expiry together, so
// those three fields are what tells two pairs apart; the rest only describes
// them.
func (c *kimiCredentials) differsFrom(other *kimiCredentials) bool {
	return c.AccessToken != other.AccessToken ||
		c.RefreshToken != other.RefreshToken ||
		c.ExpiresAt != other.ExpiresAt
}

// grantFacts is what a refresher knows about this pair. The login's own
// arithmetic counts seconds: `expires_at == 0` names no expiry.
func (c *kimiCredentials) grantFacts(refusal core.RefreshRefusal) core.GrantFacts {
	var expiresAtMs *int64
	if c.ExpiresAt != 0 {
		ms := saturatingMulSeconds(c.ExpiresAt)
		expiresAtMs = &ms
	}
	lifetime := saturatingMulSeconds(c.ExpiresIn)
	return core.GrantFacts{
		Refreshable:        true,
		ExpiresAtMs:        expiresAtMs,
		LifetimeMs:         &lifetime,
		Refusal:            refusal,
		AccessPresent:      true,
		RefreshFingerprint: refreshFingerprint(c.RefreshToken),
	}
}

func readKimiCredentials(ctx context.Context, path string) (kimiCredentials, error) {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return kimiCredentials{}, fmt.Errorf("Kimi Code credentials are unavailable: %w", err)
	}
	var credentials kimiCredentials
	if err := json.Unmarshal(bytes, &credentials); err != nil {
		return kimiCredentials{}, fmt.Errorf("Kimi Code credentials are invalid: %w", err)
	}
	if credentials.AccessToken == "" {
		return kimiCredentials{}, errors.New("Kimi Code access token is missing")
	}
	return credentials, nil
}

// fetchBearerWithAuthRetry asks authenticate for a token, and once more
// with force set and the refused token when the server answers 401.
func fetchBearerWithAuthRetry(ctx context.Context, httpClient *http.Client, url string, authenticate func(ctx context.Context, force bool, rejectedToken *string) (string, error)) (*http.Response, error) {
	token, err := authenticate(ctx, false, nil)
	if err != nil {
		return nil, err
	}
	response, err := fetchBearer(ctx, httpClient, url, token)
	if err != nil || response.StatusCode != http.StatusUnauthorized {
		return response, err
	}
	response.Body.Close()
	refreshed, err := authenticate(ctx, true, &token)
	if err != nil {
		return nil, err
	}
	return fetchBearer(ctx, httpClient, url, refreshed)
}

func fetchBearer(ctx context.Context, httpClient *http.Client, url string, token string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("query quota: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("query quota: %w", err)
	}
	return response, nil
}

// EnsureFreshKimiToken hands back a usable Kimi Code access token,
// refreshing the stored pair when it is stale or when the server rejected
// it. The refresh runs under the lock the Kimi Code CLI also takes, and the
// pair is re-read once the lock is held, so a refresh another process just
// finished is used instead of spending its new refresh token again.
func EnsureFreshKimiToken(ctx context.Context, httpClient *http.Client, auth *KimiRuntimeAuth, force bool, rejectedToken *string) (string, error) {
	rule, ok := core.HarnessKindKimi.RefreshRule()
	if !ok {
		return "", errors.New("Kimi logins are refreshed ahead of expiry")
	}
	// Kimi counts seconds. Each decision is judged at the moment its login was
	// read: the wait for the lock can outlast the margin.
	nowMs := func() int64 { return saturatingMulSeconds(time.Now().Unix()) }
	slot := slotRecord(core.HarnessKindKimi, auth.CredentialsPath)
	seen := slot.version()
	initial, err := readKimiCredentials(ctx, auth.CredentialsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			slot.signedOut(seen)
		}
		return "", err
	}
	initialRefusal := core.RefreshRefusalNone
	if force {
		initialRefusal = core.RefreshRefusalRefused
	}
	first := initial.grantFacts(initialRefusal)
	refusedErr := slot.observe(seen, &first)
	switch core.RefreshDecisionOf(rule, &first, nowMs(), core.RefreshAdmissionOpen, nil).(type) {
	case core.RefreshDecisionWait:
		return initial.AccessToken, nil
	case core.RefreshDecisionRefused:
		if force && rejectedToken != nil && *rejectedToken != initial.AccessToken {
			return initial.AccessToken, nil
		}
		return "", refusedErr
	case core.RefreshDecisionLock:
	case core.RefreshDecisionDefer, core.RefreshDecisionReuse, core.RefreshDecisionExchange:
		return "", errors.New("the Kimi Code refresh decision skipped the lock")
	}

	// Held until this function returns.
	refreshLock, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindKimi, auth.CredentialsPath)
	if err != nil {
		return "", err
	}
	defer refreshLock.Release()
	seen = slot.version()
	active, err := readKimiCredentials(ctx, auth.CredentialsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			slot.signedOut(seen)
		}
		return "", err
	}
	lockedMs := nowMs()
	changedWhileWaiting := active.differsFrom(&initial)
	// A refusal names the token the server rejected; a login that has changed
	// since is another process's renewal.
	refusal := core.RefreshRefusalNone
	switch {
	case !force:
	case changedWhileWaiting || (rejectedToken != nil && *rejectedToken != active.AccessToken):
		refusal = core.RefreshRefusalSuperseded
	default:
		refusal = core.RefreshRefusalRefused
	}
	activeFacts := active.grantFacts(refusal)
	refusedErr = slot.observe(seen, &activeFacts)
	switch core.RefreshDecisionOf(rule, &first, lockedMs, core.RefreshAdmissionOpen, &activeFacts).(type) {
	case core.RefreshDecisionExchange:
	case core.RefreshDecisionRefused:
		return "", refusedErr
	case core.RefreshDecisionWait, core.RefreshDecisionReuse:
		return active.AccessToken, nil
	case core.RefreshDecisionLock, core.RefreshDecisionDefer:
		return "", errors.New("the Kimi Code refresh decision did not follow the lock")
	}
	if active.RefreshToken == "" {
		return "", errors.New("Kimi Code refresh token is missing; run `kimi login`")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, auth.OAuthHost+"/api/oauth/token", strings.NewReader(quotaFormEncode([][2]string{
		{"client_id", kimiOauthClientID},
		{"grant_type", "refresh_token"},
		{"refresh_token", active.RefreshToken},
	})))
	if err != nil {
		return "", fmt.Errorf("refresh Kimi Code access token: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := httpClient.Do(request)
	if err != nil {
		return "", fmt.Errorf("refresh Kimi Code access token: %w", err)
	}
	defer response.Body.Close()
	if !quotaStatusSuccess(response.StatusCode) {
		status := response.StatusCode
		// A replacement another process wrote is checked before anything else
		// is read from the response.
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			recovery, err := readKimiCredentials(ctx, auth.CredentialsPath)
			if err != nil {
				return "", err
			}
			if recovery.RefreshToken != active.RefreshToken && recovery.AccessToken != "" {
				return recovery.AccessToken, nil
			}
		}
		failure := fmt.Errorf("Kimi Code token refresh returned HTTP %s", quotaHTTPStatus(status))
		switch status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			// Only a complete answer can refuse the grant; a failed or
			// oversized read says nothing about it.
			answer, readErr := io.ReadAll(io.LimitReader(response.Body, core.MaxCredentialBytes+1))
			if readErr == nil && len(answer) <= core.MaxCredentialBytes && refusedGrant(status, answer) {
				slot.refuse(activeFacts.RefreshFingerprint, failure)
			}
		}
		return "", failure
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("decode Kimi Code token refresh: %w", err)
	}
	payload, err := jsonvalue.Parse(body)
	if err != nil {
		return "", fmt.Errorf("decode Kimi Code token refresh: %w", err)
	}
	accessToken, err := requiredString(payload, "access_token", "Kimi Code token refresh")
	if err != nil {
		return "", err
	}
	refreshToken, err := requiredString(payload, "refresh_token", "Kimi Code token refresh")
	if err != nil {
		return "", err
	}
	expiresIn, ok := int64(0), false
	if value, present := quotaJSONGet(payload, "expires_in"); present {
		expiresIn, ok = valueI64(value)
	}
	if !ok || expiresIn <= 0 {
		return "", errors.New("Kimi Code token refresh is missing expires_in")
	}
	scope, _ := quotaJSONGetString(payload, "scope")
	tokenType, ok := quotaJSONGetString(payload, "token_type")
	if !ok {
		tokenType = "Bearer"
	}
	refreshed := kimiCredentials{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    time.Now().Unix() + expiresIn,
		Scope:        scope,
		TokenType:    tokenType,
		ExpiresIn:    expiresIn,
	}
	if err := saveKimiCredentials(auth.CredentialsPath, &refreshed); err != nil {
		return "", err
	}
	return refreshed.AccessToken, nil
}

func saveKimiCredentials(path string, credentials *kimiCredentials) error {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	// Encode ends the document with the newline Rust appends.
	if err := encoder.Encode(credentials); err != nil {
		return err
	}
	if err := core.AtomicWriteExisting(path, body.Bytes()); err != nil {
		return fmt.Errorf("save refreshed Kimi Code credentials: %w", err)
	}
	return nil
}

func requiredString(payload any, key string, contextText string) (string, error) {
	if value, ok := quotaJSONGetString(payload, key); ok && value != "" {
		return value, nil
	}
	return "", fmt.Errorf("%s is missing %s", contextText, key)
}

func parseKimiUsage(payload any) ([]wiretypes.QuotaWindow, *string) {
	var windows []wiretypes.QuotaWindow
	labels := map[string]bool{}
	if summary, ok := quotaJSONGet(payload, "usage"); ok {
		if window := parseKimiWindow(summary, "Weekly limit"); window != nil {
			labels[window.Label] = true
			windows = append(windows, *window)
		}
	}
	if limits, ok := quotaJSONGet(payload, "limits"); ok {
		if items, ok := limits.([]any); ok {
			for index, item := range items {
				detail, ok := quotaJSONGet(item, "detail")
				if !ok {
					detail = item
				}
				fallback := kimiLimitLabel(item, index)
				if window := parseKimiWindow(detail, fallback); window != nil && !labels[window.Label] {
					labels[window.Label] = true
					windows = append(windows, *window)
				}
			}
		}
	}
	if usages, ok := quotaJSONGet(payload, "usages"); ok {
		if usages, ok := usages.(jsonvalue.Object); ok {
			// `limits[]` carries absolute counts while `usages` carries
			// ratios for the same windows. Keep the more precise absolute row
			// when both name the same window.
			for _, ratio := range []struct {
				keys  []string
				label string
			}{
				{[]string{"limit_5h"}, "5H"},
				{[]string{"limit_7d"}, "Week"},
				{[]string{"limit_month_total", "month_total"}, "Month"},
				{[]string{"limit_month_code", "month_code"}, "Month code"},
			} {
				var value any
				found := false
				for _, key := range ratio.keys {
					if value, found = usages.Get(key); found {
						break
					}
				}
				if !found {
					continue
				}
				if window := parseKimiRatioWindow(value, ratio.label); window != nil && !labels[window.Label] {
					labels[window.Label] = true
					windows = append(windows, *window)
				}
			}
		}
	}
	var extra *string
	if amount, ok := quotaJSONPointer(payload, "/boosterWallet/balance/amountLeft"); ok {
		if value, ok := valueI64(amount); ok {
			text := fmt.Sprintf("booster %d remaining", value/1_000_000)
			extra = &text
		}
	}
	return windows, extra
}

func kimiLimitLabel(item any, index int) string {
	var duration *int64
	if value, ok := quotaJSONPointer(item, "/window/duration"); ok {
		if parsed, ok := valueI64(value); ok {
			duration = &parsed
		}
	}
	if duration == nil {
		if value, ok := quotaJSONGet(item, "duration"); ok {
			if parsed, ok := valueI64(value); ok {
				duration = &parsed
			}
		}
	}
	var unitValue any
	unitFound := false
	for _, lookup := range []func() (any, bool){
		func() (any, bool) { return quotaJSONPointer(item, "/window/timeUnit") },
		func() (any, bool) { return quotaJSONPointer(item, "/window/time_unit") },
		func() (any, bool) { return quotaJSONGet(item, "timeUnit") },
		func() (any, bool) { return quotaJSONGet(item, "time_unit") },
	} {
		if unitValue, unitFound = lookup(); unitFound {
			break
		}
	}
	unit := ""
	if unitFound {
		if text, ok := unitValue.(string); ok {
			unit = quotaASCIIUpper(text)
		}
	}
	if duration != nil {
		seconds := *duration
		switch unit {
		case "TIME_UNIT_MINUTE", "MINUTE", "MINUTES":
			seconds = core.SaturatingMulInt64(seconds, 60)
		case "TIME_UNIT_HOUR", "HOUR", "HOURS":
			seconds = core.SaturatingMulInt64(seconds, 3_600)
		case "TIME_UNIT_DAY", "DAY", "DAYS":
			seconds = core.SaturatingMulInt64(seconds, 86_400)
		}
		switch seconds {
		case 18_000:
			return "5H"
		case 604_800:
			return "Week"
		}
	} else if index == 0 {
		return "5H"
	}
	return fmt.Sprintf("Limit #%d", index+1)
}

func parseKimiWindow(value any, fallback string) *wiretypes.QuotaWindow {
	var limit, used *int64
	if field, ok := quotaJSONGet(value, "limit"); ok {
		if parsed, ok := valueI64(field); ok {
			limit = &parsed
		}
	}
	if field, ok := quotaJSONGet(value, "used"); ok {
		if parsed, ok := valueI64(field); ok {
			used = &parsed
		}
	}
	if used == nil {
		if field, ok := quotaJSONGet(value, "remaining"); ok {
			if remaining, ok := valueI64(field); ok && limit != nil {
				difference := *limit - remaining
				used = &difference
			}
		}
	}
	if used == nil && limit == nil {
		return nil
	}
	providerLabel := fallback
	name, ok := quotaJSONGet(value, "name")
	if !ok {
		name, ok = quotaJSONGet(value, "title")
	}
	if ok {
		if text, isText := name.(string); isText {
			providerLabel = text
		}
	}
	window := &wiretypes.QuotaWindow{
		Label: canonicalKimiLabel(providerLabel),
		Used:  used,
		Limit: limit,
	}
	if reset, ok := kimiResetValue(value); ok {
		window.Resets = normalizeKimiReset(reset)
		window.ResetsAtEpochSeconds = kimiResetEpochSeconds(reset)
	}
	if used != nil && limit != nil && *limit > 0 {
		remaining := uint8(100 - min(max(*used, 0), *limit)*100 / *limit)
		window.RemainingPercent = &remaining
	}
	return window
}

func parseKimiRatioWindow(value any, label string) *wiretypes.QuotaWindow {
	field, ok := quotaJSONGet(value, "used_ratio")
	if !ok {
		field, ok = quotaJSONGet(value, "usedRatio")
	}
	if !ok {
		return nil
	}
	usedRatio, ok := valueF64(field)
	if !ok || math.IsInf(usedRatio, 0) || math.IsNaN(usedRatio) {
		return nil
	}
	usedRatio = min(max(usedRatio, 0), 1)
	usedPercent := quotaF64ToUint8(min(max(math.Ceil(float64(usedRatio*100)), 0), 100))
	remaining := 100 - usedPercent
	window := &wiretypes.QuotaWindow{
		Label:            label,
		RemainingPercent: &remaining,
	}
	if reset, ok := kimiResetValue(value); ok {
		window.Resets = normalizeKimiReset(reset)
		window.ResetsAtEpochSeconds = kimiResetEpochSeconds(reset)
	}
	return window
}

func canonicalKimiLabel(label string) string {
	lowercase := core.ASCIILowercase(label)
	switch {
	case strings.Contains(lowercase, "5h") || strings.Contains(lowercase, "5-hour") || strings.Contains(lowercase, "5 hour"):
		return "5H"
	case strings.Contains(lowercase, "week") || strings.Contains(lowercase, "7d"):
		return "Week"
	case strings.Contains(lowercase, "month") && strings.Contains(lowercase, "code"):
		return "Month code"
	case strings.Contains(lowercase, "month"):
		return "Month"
	default:
		return label
	}
}

// kimiResetValue is the first reset field present in value, null included.
func kimiResetValue(value any) (any, bool) {
	for _, key := range []string{"resetAt", "reset_at", "resetTime", "reset_time"} {
		if reset, ok := quotaJSONGet(value, key); ok {
			return reset, true
		}
	}
	return nil, false
}

// valueI64 is an integer, or a string holding one.
func valueI64(value any) (int64, bool) {
	if number, ok := quotaJSONI64(value); ok {
		return number, true
	}
	if text, ok := value.(string); ok {
		number, err := strconv.ParseInt(text, 10, 64)
		return number, err == nil
	}
	return 0, false
}

// valueF64 is a number, or a string holding one.
func valueF64(value any) (float64, bool) {
	if number, ok := quotaJSONF64(value); ok {
		return number, true
	}
	if text, ok := value.(string); ok {
		return quotaParseF64(text)
	}
	return 0, false
}

func normalizeKimiReset(value any) *string {
	if epoch, ok := quotaJSONF64(value); ok {
		if label := FormatResetLocal(epoch); label != nil {
			return label
		}
	}
	if text, ok := value.(string); ok {
		return NormalizeResetText(text)
	}
	return nil
}

func kimiResetEpochSeconds(value any) *int64 {
	if epoch, ok := quotaJSONF64(value); ok {
		seconds := quotaEpochSeconds(epoch)
		return &seconds
	}
	if text, ok := value.(string); ok {
		return NormalizeResetEpochSeconds(text)
	}
	return nil
}

// quotaEpochSeconds reads a Unix timestamp given in seconds or milliseconds
// as whole seconds, truncated toward zero.
func quotaEpochSeconds(epoch float64) int64 {
	if math.Abs(epoch) >= 1_000_000_000_000 {
		return quotaF64ToInt64(math.Trunc(epoch / 1000))
	}
	return quotaF64ToInt64(math.Trunc(epoch))
}

// FormatResetLocal formats a Unix reset timestamp as wall-clock time in the
// machine's local time zone. Accepts seconds or milliseconds and rejects
// non-finite or out-of-range values.
func FormatResetLocal(epoch float64) *string {
	if math.IsInf(epoch, 0) || math.IsNaN(epoch) {
		return nil
	}
	local, ok := quotaLocalTimestamp(quotaEpochSeconds(epoch))
	if !ok {
		return nil
	}
	label := formatResetLabel(local)
	return &label
}

// quotaLocalTimestamp is the instant seconds after the epoch in the local
// zone's offset at that instant (Rust's `Local.timestamp_opt(seconds, 0)`
// then `fixed_offset()`); false outside chrono's representable dates.
func quotaLocalTimestamp(seconds int64) (time.Time, bool) {
	if seconds < core.ChronoMinUnix || seconds > core.ChronoMaxUnix {
		return time.Time{}, false
	}
	local := time.Unix(seconds, 0).In(time.Local)
	_, offset := local.Zone()
	fixed := local.In(time.FixedZone("", offset))
	if year := fixed.Year(); year < core.ChronoMinYear || year > core.ChronoMaxYear {
		return time.Time{}, false
	}
	return fixed, true
}

func FormatResetLocalSeconds(epoch int64) *string {
	return FormatResetLocal(float64(epoch))
}

// NormalizeResetText normalizes a provider's textual reset value to the
// compact 24-hour form used by the dashboard. A time-only value is the next
// occurrence of that wall-clock time; Claude Code uses this shape for its
// five-hour window.
func NormalizeResetText(value string) *string {
	reset, ok := NormalizeResetAt(value, quotaLocalFixedNow())
	if !ok {
		return nil
	}
	label := formatResetLabel(reset)
	return &label
}

func NormalizeResetEpochSeconds(value string) *int64 {
	reset, ok := NormalizeResetAt(value, quotaLocalFixedNow())
	if !ok {
		return nil
	}
	seconds := reset.Unix()
	return &seconds
}

// NormalizeResetAt reads a provider's reset text against now. now carries a
// fixed offset (Rust's DateTime<FixedOffset>): a reset without its own zone
// is placed in now's offset, not in a zone with daylight-saving rules.
func NormalizeResetAt(value string, now time.Time) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if index := strings.LastIndexByte(value, '('); index >= 0 {
		clock, zone := value[:index], value[index+1:]
		name, closed := strings.CutSuffix(zone, ")")
		if !closed {
			return time.Time{}, false
		}
		location, ok := quotaLoadZone(strings.TrimSpace(name))
		if !ok {
			return time.Time{}, false
		}
		parsed, ok := NormalizeResetAt(strings.TrimSpace(clock), quotaFixed(now.In(location)))
		if !ok {
			return time.Time{}, false
		}
		year, month, day := parsed.Date()
		hour, minute, second := parsed.Clock()
		reset, ok := quotaZoneLocal(location, year, month, day, hour, minute, second, parsed.Nanosecond())
		if !ok {
			return time.Time{}, false
		}
		return quotaFixed(reset), true
	}
	if index := strings.LastIndexByte(value, ' '); index >= 0 {
		clock, offset := value[:index], value[index+1:]
		if strings.HasPrefix(offset, "+") || strings.HasPrefix(offset, "-") {
			seconds, ok := quotaParseFixedOffset(offset)
			if !ok {
				return time.Time{}, false
			}
			return NormalizeResetAt(clock, now.In(time.FixedZone("", seconds)))
		}
	}
	if clock, ok := strings.CutSuffix(value, " UTC"); ok {
		return NormalizeResetAt(clock, now.In(time.FixedZone("", 0)))
	}
	if clock, ok := strings.CutSuffix(value, " GMT"); ok {
		return NormalizeResetAt(clock, now.In(time.FixedZone("", 0)))
	}
	if epoch, ok := quotaParseF64(value); ok {
		return quotaLocalTimestamp(quotaEpochSeconds(epoch))
	}
	if timestamp, ok := core.ParseChronoRFC3339(value); ok {
		return quotaFixed(timestamp.In(time.Local)), true
	}

	value = strings.TrimPrefix(value, "at ")
	value, _, _ = strings.Cut(value, "(")
	value = strings.TrimRight(strings.TrimSpace(value), ",")

	// Claude has used both `Aug 14 at 4am` and `Aug 14, 4am` across
	// releases. Keep the provider punctuation out of the date/time parsers.
	date, clock, dated := strings.Cut(value, " at ")
	if !dated {
		date, clock, dated = strings.Cut(value, ",")
		clock = strings.TrimSpace(clock)
	}
	if dated {
		hour, minute, ok := quotaParseClock(strings.TrimSpace(clock))
		if !ok {
			return time.Time{}, false
		}
		date = strings.TrimRight(strings.TrimSpace(date), ",")
		var year int
		var month time.Month
		var day int
		switch core.ASCIILowercase(date) {
		case "today":
			year, month, day = now.Date()
		case "tomorrow":
			year, month, day = now.AddDate(0, 0, 1).Date()
		default:
			year, month, day, ok = quotaParseMonthDay(strings.ReplaceAll(date, ",", ""), now.Year())
			if !ok {
				return time.Time{}, false
			}
		}
		return time.Date(year, month, day, hour, minute, 0, 0, now.Location()), true
	}

	hour, minute, ok := quotaParseClock(value)
	if !ok {
		return time.Time{}, false
	}
	year, month, day := now.Date()
	reset := time.Date(year, month, day, hour, minute, 0, 0, now.Location())
	if !reset.After(now) {
		reset = time.Date(year, month, day+1, hour, minute, 0, 0, now.Location())
	}
	return reset, true
}

// quotaFixed is t in the fixed offset its zone has at that instant (Rust's
// `fixed_offset()`).
func quotaFixed(t time.Time) time.Time {
	_, offset := t.Zone()
	return t.In(time.FixedZone("", offset))
}

// quotaLoadZone is an IANA zone by name, as chrono-tz parses one: neither the
// empty name (UTC to Go) nor "Local" names a zone.
func quotaLoadZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" {
		return nil, false
	}
	location, err := time.LoadLocation(name)
	return location, err == nil
}

// quotaZoneLocal is the one instant whose wall clock in location is the
// given one (Rust's `from_local_datetime(..).single()`): false when the
// clock falls in a gap or, at a fold, names two instants.
func quotaZoneLocal(location *time.Location, year int, month time.Month, day, hour, minute, second, nanosecond int) (time.Time, bool) {
	naive := time.Date(year, month, day, hour, minute, second, nanosecond, time.UTC)
	var found []time.Time
	offsets := map[int]bool{}
	for _, probe := range []time.Duration{-24 * time.Hour, 0, 24 * time.Hour} {
		_, offset := naive.Add(probe).In(location).Zone()
		if offsets[offset] {
			continue
		}
		offsets[offset] = true
		candidate := naive.Add(-time.Duration(offset) * time.Second).In(location)
		cy, cm, cd := candidate.Date()
		ch, cmin, cs := candidate.Clock()
		if cy == year && cm == month && cd == day && ch == hour && cmin == minute && cs == second &&
			!slices.ContainsFunc(found, candidate.Equal) {
			found = append(found, candidate)
		}
	}
	if len(found) != 1 {
		return time.Time{}, false
	}
	return found[0], true
}

// quotaParseFixedOffset reads a `±HH:MM`, `±HHMM` or `±HH MM` offset as
// chrono's FixedOffset parses one (text after the minutes is ignored).
func quotaParseFixedOffset(text string) (int, bool) {
	if text == "" {
		return 0, false
	}
	negative := false
	switch text[0] {
	case '+':
	case '-':
		negative = true
	default:
		return 0, false
	}
	text = text[1:]
	digits := func(text string) (int, bool) {
		if len(text) < 2 || text[0] < '0' || text[0] > '9' || text[1] < '0' || text[1] > '9' {
			return 0, false
		}
		return int(text[0]-'0')*10 + int(text[1]-'0'), true
	}
	hours, ok := digits(text)
	if !ok {
		return 0, false
	}
	text = strings.TrimLeftFunc(text[2:], func(r rune) bool { return r == ':' || unicode.IsSpace(r) })
	minutes, ok := digits(text)
	if !ok || minutes > 59 {
		return 0, false
	}
	seconds := hours*3600 + minutes*60
	if seconds >= 86_400 {
		return 0, false
	}
	if negative {
		seconds = -seconds
	}
	return seconds, true
}

// quotaParseClock reads a wall-clock time as Claude and Kimi print one:
// `4:49pm`, `4pm`, `16:49` (Rust tries chrono's `%I:%M%P`, `%I%P` and
// `%H:%M` after writing a bare `4pm` as `4:00pm`).
func quotaParseClock(value string) (int, int, bool) {
	value = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, core.ASCIILowercase(value))
	for _, suffix := range []string{"am", "pm"} {
		if hour, ok := strings.CutSuffix(value, suffix); ok {
			if !strings.Contains(hour, ":") {
				value = hour + ":00" + suffix
			}
			break
		}
	}
	// number reads one or two digits.
	number := func(text string) (int, string, bool) {
		end := 0
		for end < len(text) && end < 2 && text[end] >= '0' && text[end] <= '9' {
			end++
		}
		if end == 0 {
			return 0, text, false
		}
		parsed, _ := strconv.Atoi(text[:end])
		return parsed, text[end:], true
	}
	meridiem := func(text string) (bool, bool) {
		switch text {
		case "am":
			return false, true
		case "pm":
			return true, true
		}
		return false, false
	}
	twelveHour := func(hour int, pm bool) int {
		hour %= 12
		if pm {
			hour += 12
		}
		return hour
	}
	// %I:%M%P
	if hour, rest, ok := number(value); ok && hour >= 1 && hour <= 12 {
		if rest, ok := strings.CutPrefix(rest, ":"); ok {
			if minute, rest, ok := number(rest); ok && minute <= 59 {
				if pm, ok := meridiem(rest); ok {
					return twelveHour(hour, pm), minute, true
				}
			}
		}
	}
	// %I%P
	if hour, rest, ok := number(value); ok && hour >= 1 && hour <= 12 {
		if pm, ok := meridiem(rest); ok {
			return twelveHour(hour, pm), 0, true
		}
	}
	// %H:%M
	if hour, rest, ok := number(value); ok && hour <= 23 {
		if rest, ok := strings.CutPrefix(rest, ":"); ok {
			if minute, rest, ok := number(rest); ok && minute <= 59 && rest == "" {
				return hour, minute, true
			}
		}
	}
	return 0, 0, false
}

// quotaParseMonthDay reads `Aug 14` or `August 14` (chrono's `%b %e` with
// year appended), case-insensitively; false for a date that does not exist.
func quotaParseMonthDay(text string, year int) (int, time.Month, int, bool) {
	lower := core.ASCIILowercase(text)
	for month := time.January; month <= time.December; month++ {
		long := strings.ToLower(month.String())
		rest, ok := strings.CutPrefix(lower, long)
		if !ok {
			rest, ok = strings.CutPrefix(lower, long[:3])
		}
		if !ok {
			continue
		}
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		end := 0
		for end < len(rest) && end < 2 && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if end == 0 || strings.TrimLeftFunc(rest[end:], unicode.IsSpace) != "" {
			return 0, 0, 0, false
		}
		day, _ := strconv.Atoi(rest[:end])
		if day < 1 || time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Day() != day {
			return 0, 0, 0, false
		}
		return year, month, day, true
	}
	return 0, 0, 0, false
}

// formatResetLabel is the pure formatter split from local-zone discovery for
// deterministic tests.
func formatResetLabel(reset time.Time) string {
	return reset.Format("15:04 Jan 2")
}

// quotaLocalFixedNow is the current time in the local zone's present offset
// (Rust's `Local::now().fixed_offset()`).
func quotaLocalFixedNow() time.Time {
	now := time.Now()
	_, offset := now.Zone()
	return now.In(time.FixedZone("", offset))
}

// quotaASCIIUpper is Rust's str::to_ascii_uppercase.
func quotaASCIIUpper(text string) string {
	return strings.Map(func(r rune) rune {
		if 'a' <= r && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}, text)
}

// quotaSaturatingSubUint64 is Rust's u64::saturating_sub.
func quotaSaturatingSubUint64(a, b uint64) uint64 {
	if b > a {
		return 0
	}
	return a - b
}

// quotaF64ToInt64 is Rust's `f64 as i64`: saturating, NaN as zero.
func quotaF64ToInt64(value float64) int64 {
	switch {
	case math.IsNaN(value):
		return 0
	case value >= math.MaxInt64:
		return math.MaxInt64
	case value <= math.MinInt64:
		return math.MinInt64
	}
	return int64(value)
}

// quotaF64ToUint8 is Rust's `f64 as u8`: saturating, NaN as zero.
func quotaF64ToUint8(value float64) uint8 {
	switch {
	case math.IsNaN(value) || value <= 0:
		return 0
	case value >= math.MaxUint8:
		return math.MaxUint8
	}
	return uint8(value)
}

// quotaParseF64 is Rust's `str::parse::<f64>`: decimal text with an
// optional sign and exponent, `inf`, `infinity` or `nan`; a magnitude past
// f64's range is infinity rather than an error.
func quotaParseF64(text string) (float64, bool) {
	body := text
	if strings.HasPrefix(body, "+") || strings.HasPrefix(body, "-") {
		body = body[1:]
	}
	if strings.ContainsRune(body, '_') || strings.HasPrefix(core.ASCIILowercase(body), "0x") {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return value, true
		}
		return 0, false
	}
	return value, true
}

func quotaEqualOptional[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// quotaFormatResetLocalSecondsOf is FormatResetLocalSeconds of an optional
// reset.
func quotaFormatResetLocalSecondsOf(epoch *int64) *string {
	if epoch == nil {
		return nil
	}
	return FormatResetLocalSeconds(*epoch)
}

// quotaStatusSuccess is http::StatusCode::is_success.
func quotaStatusSuccess(status int) bool { return status >= 200 && status < 300 }

// quotaHTTPStatus is the Display of an http::StatusCode: the code and its
// canonical reason, which for a few codes is worded differently from
// net/http's.
func quotaHTTPStatus(status int) string {
	reason := http.StatusText(status)
	switch status {
	case http.StatusNonAuthoritativeInfo:
		reason = "Non Authoritative Information"
	case http.StatusRequestEntityTooLarge:
		reason = "Payload Too Large"
	case http.StatusRequestURITooLong:
		reason = "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		reason = "Range Not Satisfiable"
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}

// quotaFormEncode writes pairs in order as reqwest's `.form()` does
// (application/x-www-form-urlencoded, as the url crate serializes it).
func quotaFormEncode(pairs [][2]string) string {
	encode := func(text string) string {
		var out strings.Builder
		for _, b := range []byte(text) {
			switch {
			case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9',
				b == '*', b == '-', b == '.', b == '_':
				out.WriteByte(b)
			case b == ' ':
				out.WriteByte('+')
			default:
				fmt.Fprintf(&out, "%%%02X", b)
			}
		}
		return out.String()
	}
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		parts[i] = encode(pair[0]) + "=" + encode(pair[1])
	}
	return strings.Join(parts, "&")
}

// The JSON accessors below read a value decoded by jsonvalue.Parse as
// serde_json's Value accessors do.

// quotaJSONGet is Value::get with a key: the member of an object.
func quotaJSONGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// quotaJSONGetString is `value.get(key).and_then(Value::as_str)`.
func quotaJSONGetString(value any, key string) (string, bool) {
	member, _ := quotaJSONGet(value, key)
	text, ok := member.(string)
	return text, ok
}

// quotaJSONPointer is Value::pointer.
func quotaJSONPointer(value any, pointer string) (any, bool) {
	if pointer == "" {
		return value, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch current := value.(type) {
		case jsonvalue.Object:
			member, ok := current.Get(token)
			if !ok {
				return nil, false
			}
			value = member
		case []any:
			if strings.HasPrefix(token, "+") || (strings.HasPrefix(token, "0") && len(token) != 1) {
				return nil, false
			}
			index, err := strconv.ParseUint(token, 10, 64)
			if err != nil || index >= uint64(len(current)) {
				return nil, false
			}
			value = current[index]
		default:
			return nil, false
		}
	}
	return value, true
}

// quotaJSONIndex is serde_json's `value[key]`: the member, or null.
func quotaJSONIndex(value any, key string) any {
	member, _ := quotaJSONGet(value, key)
	return member
}

// quotaJSONI64 is Value::as_i64.
func quotaJSONI64(value any) (int64, bool) {
	number, ok := value.(int64)
	return number, ok
}

// quotaJSONU64 is Value::as_u64.
func quotaJSONU64(value any) (uint64, bool) {
	switch number := value.(type) {
	case int64:
		return uint64(number), number >= 0
	case uint64:
		return number, true
	}
	return 0, false
}

// quotaJSONF64 is Value::as_f64.
func quotaJSONF64(value any) (float64, bool) {
	switch number := value.(type) {
	case int64:
		return float64(number), true
	case uint64:
		return float64(number), true
	case float64:
		return number, true
	}
	return 0, false
}
